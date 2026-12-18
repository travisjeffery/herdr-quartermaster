package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func laneTestOptions(env fakeDeskDaemonEnv, lanes int, extraEnv ...string) deskDaemonOptions {
	opts := env.options(extraEnv...)
	opts.ParallelLanes = lanes
	return opts
}

func submitParallel(t *testing.T, client *DeskDaemonClient, id, text string) DeskInputRecord {
	t.Helper()
	rec, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: id, ClientID: "web-1", Text: text, Mode: deskInputModeParallel})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// lanePromptsFor returns the prompts the fake pis received whose operator
// message (after any header) is text.
func lanePromptsFor(t *testing.T, env fakeDeskDaemonEnv, text string) []string {
	t.Helper()
	var out []string
	for _, m := range env.promptMessages(t) {
		if m == text || strings.HasSuffix(m, "\n\n"+text) {
			out = append(out, m)
		}
	}
	return out
}

func TestDeskInputModeValidation(t *testing.T) {
	off := &deskDaemon{opts: deskDaemonOptions{ParallelLanes: 0}}
	on := &deskDaemon{opts: deskDaemonOptions{ParallelLanes: 15}}
	for _, mode := range []string{"", deskInputModeQueue} {
		if err := off.validDeskInputMode(mode); err != nil {
			t.Fatalf("mode %q with lanes off: %v", mode, err)
		}
		if err := on.validDeskInputMode(mode); err != nil {
			t.Fatalf("mode %q with lanes on: %v", mode, err)
		}
	}
	if err := on.validDeskInputMode(deskInputModeParallel); err != nil {
		t.Fatalf("parallel with lanes on: %v", err)
	}
	var de *DeskDaemonError
	if err := off.validDeskInputMode(deskInputModeParallel); !errors.As(err, &de) || de.Code != DeskDaemonCodeBadRequest || !strings.Contains(de.Message, "parallel_lanes = 0") {
		t.Fatalf("parallel with lanes off = %v, want a bad request naming parallel_lanes", err)
	}
	if err := on.validDeskInputMode("sideways"); !errors.As(err, &de) || de.Code != DeskDaemonCodeBadRequest || !strings.Contains(de.Message, "want queue, parallel or none") {
		t.Fatalf("unknown mode = %v", err)
	}
}

func TestConfigDeskParallelLanes(t *testing.T) {
	load := func(t *testing.T, desk string) (Config, error) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("repo = \"/tmp/repo\"\n[desk]\n"+desk), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig()
	}
	for desk, want := range map[string]int{"": 15, "parallel_lanes = 0\n": 0, "parallel_lanes = 3\n": 3, "parallel_lanes = 64\n": 64} {
		cfg, err := load(t, desk)
		if err != nil {
			t.Fatalf("%q: %v", desk, err)
		}
		if got := cfg.Desk.parallelLanes(); got != want {
			t.Fatalf("%q: parallel lanes = %d, want %d", desk, got, want)
		}
	}
	for _, bad := range []string{"parallel_lanes = -1\n", "parallel_lanes = 65\n"} {
		if _, err := load(t, bad); err == nil || !strings.Contains(err.Error(), "parallel_lanes") {
			t.Fatalf("%q err = %v", bad, err)
		}
	}
}

func TestDeskDaemonParallelLanesCapQueueAndFoldBack(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, laneTestOptions(env, deskParallelLanesDefault))
	ctx := context.Background()

	const n = deskParallelLanesDefault + 2
	for i := range n {
		rec := submitParallel(t, client, fmt.Sprintf("par-%02d", i), fmt.Sprintf("HOLD lane work %02d", i))
		if rec.Mode != deskInputModeParallel || !strings.HasPrefix(rec.Lane, "lane-") {
			t.Fatalf("admitted parallel input = mode %q lane %q", rec.Mode, rec.Lane)
		}
	}
	var st DeskDaemonStatus
	waitDeskCondition(t, "15 lanes running and 2 queued", func() bool {
		var err error
		if st, err = client.Status(ctx); err != nil {
			return false
		}
		if st.ParallelRunning > deskParallelLanesDefault {
			t.Fatalf("%d lanes running past the cap of %d", st.ParallelRunning, deskParallelLanesDefault)
		}
		return st.ParallelRunning == deskParallelLanesDefault && st.ParallelQueued == 2
	})
	if st.ParallelCap != deskParallelLanesDefault || st.PendingInputs != 0 || len(st.ParallelInputs) != deskParallelLanesDefault {
		t.Fatalf("status = cap %d pending %d parallel inputs %v", st.ParallelCap, st.PendingInputs, st.ParallelInputs)
	}
	for i := range n {
		if want := fmt.Sprintf("par-%02d", i); i < deskParallelLanesDefault != slices.Contains(st.ParallelInputs, want) {
			t.Fatalf("running lanes %v: input %s running = %v, want the oldest first", st.ParallelInputs, want, !(i < deskParallelLanesDefault))
		}
	}

	// The main lane is not blocked by busy lanes, and the waiting parallel
	// inputs never fall into it.
	submitDeskTurn(t, client, "main-1", "main lane ping")
	if st, _ = client.Status(ctx); st.ParallelQueued != 2 || st.Busy {
		t.Fatalf("after a main turn: queued %d busy %v", st.ParallelQueued, st.Busy)
	}

	if err := os.WriteFile(env.holdPath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		rec := waitDeskInputState(t, client, fmt.Sprintf("par-%02d", i), DeskInputCompleted)
		if rec.TurnID == "" || rec.SessionID == "" || !strings.HasPrefix(rec.Lane, "lane-") {
			t.Fatalf("completed lane input = %+v", rec)
		}
	}
	waitDeskCondition(t, "lanes idle", func() bool {
		st, err := client.Status(ctx)
		return err == nil && st.ParallelRunning == 0 && st.ParallelQueued == 0
	})

	// Each lane ran in its own pi with QM_DESK_LANE naming it, started like
	// the main child (same fixed prompt), and got the lane header.
	lanes := map[string]bool{}
	var fixed []string
	for _, rec := range env.readLog(t) {
		if rec["event"] != "start" {
			continue
		}
		fixed = append(fixed, fmt.Sprint(rec["fixed"]))
		if l, _ := rec["lane"].(string); l != "" {
			lanes[l] = true
		}
	}
	if len(lanes) != n {
		t.Fatalf("lane pis = %d distinct lanes, want %d", len(lanes), n)
	}
	for _, f := range fixed[1:] {
		if f != fixed[0] {
			t.Fatalf("a lane pi's fixed prompt differs from the main child's:\n%s\nvs\n%s", f, fixed[0])
		}
	}
	if got := lanePromptsFor(t, env, "HOLD lane work 03"); len(got) != 1 || !strings.HasPrefix(got[0], deskDaemonCarryTag+"\nThis model session is a parallel desk lane") {
		t.Fatalf("lane prompt = %q", got)
	}

	// The next main prompt carries what the lanes did, once.
	submitDeskTurn(t, client, "main-2", "main after lanes")
	got := lanePromptsFor(t, env, "main after lanes")
	if len(got) != 1 || !strings.HasPrefix(got[0], deskDaemonLanesTag) {
		t.Fatalf("main prompt after lanes = %q", got)
	}
	for i := range n {
		if want := fmt.Sprintf("reply: HOLD lane work %02d", i); !strings.Contains(got[0], want) {
			t.Fatalf("main prompt lacks lane result %q:\n%s", want, got[0])
		}
	}
	if f, err := loadDeskFoldback(); err != nil || len(f.Results) != 0 {
		t.Fatalf("fold-back after the main lane read it = %+v, %v", f, err)
	}
	submitDeskTurn(t, client, "main-3", "main again")
	if got := lanePromptsFor(t, env, "main again"); len(got) != 1 || strings.Contains(got[0], deskDaemonLanesTag) {
		t.Fatalf("lane results carried twice: %q", got)
	}

	// The timeline tags every lane event with its lane.
	snap, err := client.Snapshot(ctx, 2000)
	if err != nil {
		t.Fatal(err)
	}
	laneTurns := 0
	for _, ev := range snap.Events {
		if strings.HasPrefix(ev.InputID, "par-") && ev.Lane == "" {
			t.Fatalf("lane event without a lane: %+v", ev)
		}
		if ev.Kind == DeskUIEventTurnStart && ev.Lane != "" {
			laneTurns++
		}
		if ev.InputID == "main-1" && ev.Lane != "" {
			t.Fatalf("main event tagged with a lane: %+v", ev)
		}
	}
	if laneTurns != n {
		t.Fatalf("lane turns in the timeline = %d, want %d", laneTurns, n)
	}
}

func TestDeskDaemonParallelRefusedWhenLanesOff(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, laneTestOptions(env, 0))
	_, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: "par-off", Text: "x", Mode: deskInputModeParallel})
	var de *DeskDaemonError
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeBadRequest {
		t.Fatalf("parallel submit with lanes off = %v", err)
	}
	if _, err := loadDeskInput("par-off"); err == nil {
		t.Fatal("a refused parallel input was stored")
	}
}

func TestDeskDaemonFoldBackSurvivesRestart(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, stop := startTestDeskDaemon(t, laneTestOptions(env, 2))
	submitParallel(t, client, "par-a", "check task t-1")
	waitDeskInputState(t, client, "par-a", DeskInputCompleted)
	stop()

	if f, err := loadDeskFoldback(); err != nil || len(f.Results) != 1 || f.Results[0].InputID != "par-a" {
		t.Fatalf("persisted fold-back = %+v, %v", f, err)
	}
	client, _ = startTestDeskDaemon(t, laneTestOptions(env, 2))
	submitDeskTurn(t, client, "main-1", "what happened")
	got := lanePromptsFor(t, env, "what happened")
	if len(got) != 1 || !strings.HasPrefix(got[0], deskDaemonLanesTag) || !strings.Contains(got[0], "reply: check task t-1") {
		t.Fatalf("main prompt after restart = %q", got)
	}
}

func TestDeskDaemonReconcilesParallelInputsOnStartup(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	if err := rpcPrivateDir(deskDaemonDir()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	write := func(id, text, state string) {
		t.Helper()
		rec := DeskInputRecord{
			InputID: id, Text: text, PayloadSHA256: deskInputPayloadHash(text), Mode: deskInputModeParallel,
			Lane: "lane-" + id, State: state, AdmittedAt: now, UpdatedAt: now,
		}
		if state != DeskInputAdmitted {
			rec.SentAt = now
			rec.RPCRequestID = "desk-lane-" + id
		}
		if err := saveDeskInput(rec); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Millisecond)
	}
	write("par-new", "never sent lane", DeskInputAdmitted)
	write("par-flight", "lane in flight", DeskInputInFlight)
	write("par-accepted", "lane accepted", DeskInputAccepted)

	client, _ := startTestDeskDaemon(t, laneTestOptions(env, 2))
	if rec := waitDeskInputState(t, client, "par-new", DeskInputCompleted); rec.Lane != "lane-par-new" {
		t.Fatalf("requeued lane input = %+v", rec)
	}
	for _, id := range []string{"par-flight", "par-accepted"} {
		if rec := waitDeskInputState(t, client, id, DeskInputUncertain); rec.Error == "" {
			t.Fatalf("%s uncertain without a reason", id)
		}
	}
	if got := lanePromptsFor(t, env, "lane in flight"); len(got) != 0 {
		t.Fatalf("an in-flight lane input was resent: %q", got)
	}
	if got := lanePromptsFor(t, env, "never sent lane"); len(got) != 1 || !strings.HasPrefix(got[0], deskDaemonCarryTag+"\nThis model session is a parallel desk lane") {
		t.Fatalf("requeued lane input ran as %q, want once in a lane", got)
	}
}

func TestDeskDaemonParallelInputRejectedWhenLanesTurnedOff(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	if err := rpcPrivateDir(deskDaemonDir()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := saveDeskInput(DeskInputRecord{InputID: "par-old", Text: "old lane", PayloadSHA256: deskInputPayloadHash("old lane"), Mode: deskInputModeParallel, Lane: "lane-x", State: DeskInputAdmitted, AdmittedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	client, _ := startTestDeskDaemon(t, laneTestOptions(env, 0))
	if rec := waitDeskInputState(t, client, "par-old", DeskInputRejected); !strings.Contains(rec.Error, "parallel_lanes = 0") {
		t.Fatalf("rejected = %+v", rec)
	}
	submitDeskTurn(t, client, "main-1", "main ping")
	if got := lanePromptsFor(t, env, "old lane"); len(got) != 0 {
		t.Fatalf("a parallel input fell into the main lane: %q", got)
	}
}

func TestDeskDaemonMainRotationNotBlockedByLanes(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, laneTestOptions(env, 2))
	ctx := context.Background()
	before, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	submitParallel(t, client, "par-hold", "HOLD long lane")
	waitDeskInputState(t, client, "par-hold", DeskInputAccepted)

	st, err := client.Rotate(ctx, before.Generation, true, "manual")
	if err != nil {
		t.Fatalf("rotate with a lane busy: %v", err)
	}
	waitDeskCondition(t, "main rotated", func() bool {
		st, err = client.Status(ctx)
		return err == nil && st.Phase == deskDaemonPhaseIdle && st.SessionID != before.SessionID
	})
	if st.ParallelRunning != 1 {
		t.Fatalf("lane after main rotation: running %d", st.ParallelRunning)
	}
	submitDeskTurn(t, client, "main-1", "main during lane")
	if err := os.WriteFile(env.holdPath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitDeskInputState(t, client, "par-hold", DeskInputCompleted)
}

func TestDeskDaemonStopMarksRunningLaneUncertain(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, stop := startTestDeskDaemon(t, laneTestOptions(env, 2, "QM_DESK_FAKE_PI_EOF_EXIT=1"))
	submitParallel(t, client, "par-hold", "HOLD cut off")
	waitDeskInputState(t, client, "par-hold", DeskInputAccepted)
	stop()
	rec, err := loadDeskInput("par-hold")
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != DeskInputUncertain || !strings.Contains(rec.Error, "stopped while the parallel lane was running") {
		t.Fatalf("lane input after stop = %s %q", rec.State, rec.Error)
	}
	// It is held, never resent, after a restart.
	client, _ = startTestDeskDaemon(t, laneTestOptions(env, 2))
	submitDeskTurn(t, client, "main-1", "after restart")
	if got := lanePromptsFor(t, env, "HOLD cut off"); len(got) != 1 {
		t.Fatalf("lane input sent %d times, want once", len(got))
	}
}

func TestDeskDaemonLaneCrashMidTurnIsUncertain(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, laneTestOptions(env, 2))
	submitParallel(t, client, "par-crash", "CRASH-MID-TURN lane")
	rec := waitDeskInputState(t, client, "par-crash", DeskInputUncertain)
	if !strings.Contains(rec.Error, "exited before its turn settled") {
		t.Fatalf("crashed lane error = %q", rec.Error)
	}
	st, err := client.Status(context.Background())
	if err != nil || !st.Alive || st.Phase != deskDaemonPhaseIdle {
		t.Fatalf("daemon after a lane crash = %+v, %v", st, err)
	}
}

func TestDeskTaskLockContention(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	release, err := lockDeskTasks("lane-a", []string{"t-1"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var second error
	start := time.Now()
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, second = lockDeskTasks("lane-b", []string{"t-2", "t-1"}, 150*time.Millisecond)
	}()
	wg.Wait()
	if second == nil || second.Error() != "task t-1 is being changed by another desk lane; retry after it finishes" {
		t.Fatalf("second lane = %v", second)
	}
	if waited := time.Since(start); waited < 150*time.Millisecond {
		t.Fatalf("gave up after %s, before the wait", waited)
	}
	// The failed attempt released t-2, and t-1 frees once released.
	r2, err := lockDeskTasks("lane-c", []string{"t-2"}, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("t-2 still held after a failed attempt: %v", err)
	}
	r2()
	got := make(chan error, 1)
	go func() {
		r, err := lockDeskTasks("lane-b", []string{"t-1"}, 5*time.Second)
		if err == nil {
			r()
		}
		got <- err
	}()
	time.Sleep(100 * time.Millisecond)
	release()
	if err := <-got; err != nil {
		t.Fatalf("waiting lane after release: %v", err)
	}
}

func TestRegisteredCommandTakesTaskLockOnlyInDeskLane(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	defer func(d time.Duration) { deskTaskLockWait = d }(deskTaskLockWait)
	deskTaskLockWait = 100 * time.Millisecond

	ran := 0
	var laneInRun string
	cmd := registeredCommand{
		Name:      "close",
		LockTasks: deskLaneTaskLocks["close"],
		Run: func(env commandEnv, args []string) error {
			ran++
			laneInRun = os.Getenv(deskLaneEnv)
			return nil
		},
	}
	args := []string{"t-7", "--reason", "done"}

	release, err := lockDeskTasks("lane-other", []string{"t-7"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// Outside a desk lane nothing is locked.
	t.Setenv(deskLaneEnv, "")
	if err := runRegisteredCommand(Config{}, Herdr{}, "close", cmd, args); err != nil || ran != 1 {
		t.Fatalf("outside a lane: err %v ran %d", err, ran)
	}
	t.Setenv(deskLaneEnv, "lane-x")
	err = runRegisteredCommand(Config{}, Herdr{}, "close", cmd, args)
	if err == nil || err.Error() != "task t-7 is being changed by another desk lane; retry after it finishes" || ran != 1 {
		t.Fatalf("in a lane against a held lock: err %v ran %d", err, ran)
	}
	release()
	if err := runRegisteredCommand(Config{}, Herdr{}, "close", cmd, args); err != nil || ran != 2 {
		t.Fatalf("in a lane after release: err %v ran %d", err, ran)
	}
	if laneInRun != "" {
		t.Fatalf("the command ran with %s=%q; what it starts must not be taken for the lane", deskLaneEnv, laneInRun)
	}
	// The lock was released when the command returned.
	r, err := lockDeskTasks("lane-other", []string{"t-7"}, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("lock still held after the command: %v", err)
	}
	r()
}

func TestDeskLaneTaskLocksNameChangedTasks(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		args []string
		want []string
	}{
		{"close", []string{"t-1", "--reason", "done"}, []string{"t-1"}},
		{"close", []string{"--reason", "done", "t-1"}, []string{"t-1"}},
		{"dispatch", []string{"t-2", "--agent", "pi"}, []string{"t-2"}},
		{"answer", []string{"t-3", "2", "--expect", "abc"}, []string{"t-3"}},
		{"resolve", []string{"t-4"}, []string{"t-4"}},
		{"resume", []string{"t-5", "t-6"}, []string{"t-5", "t-6"}},
		{"autonomy", []string{"level", "5", "t-7", "t-8"}, []string{"t-7", "t-8"}},
		{"autonomy", []string{"level", "5"}, nil},
		{"autonomy", []string{"grant", "t-9"}, []string{"t-9"}},
		{"autonomy", []string{"check", "t-9", "--class", "3"}, nil},
		{"task", []string{"update", "t-10", "--status", "blocked"}, []string{"t-10"}},
		{"task", []string{"close", "t-11", "--reason", "x"}, []string{"t-11"}},
		{"task", []string{"dep", "add", "t-12", "t-13"}, []string{"t-12"}},
		{"task", []string{"note", "t-14", "text"}, nil},
		{"task", []string{"show", "t-15"}, nil},
		{"bd-compat", []string{"update", "t-16", "--status", "open"}, []string{"t-16"}},
		{"bd-compat", []string{"show", "t-17"}, nil},
	} {
		lock := deskLaneTaskLocks[tc.cmd]
		if lock == nil {
			t.Fatalf("%s has no task lock", tc.cmd)
		}
		if got := lock(tc.args); !slices.Equal(got, tc.want) {
			t.Errorf("%s %v locks %v, want %v", tc.cmd, tc.args, got, tc.want)
		}
	}
	for name := range deskLaneTaskLocks {
		c, ok := lookupCommand(name)
		if !ok || c.LockTasks == nil {
			t.Errorf("registered %s has no LockTasks", name)
		}
	}
	if _, ok := deskLaneTaskLocks["note"]; ok {
		t.Error("notes are not locked")
	}
}

func TestDeskMetricsSkipsLaneTranscriptRecords(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Format(time.RFC3339Nano)
	main := `{"_quartermaster":{"at":"` + at + `"},"type":"agent_start"}`
	lane := `{"_quartermaster":{"at":"` + at + `","lane":"lane-1"},"type":"agent_start"}`
	if _, ok := parseDeskTranscriptLine([]byte(main), time.Time{}); !ok {
		t.Fatal("main lane record skipped")
	}
	if ev, ok := parseDeskTranscriptLine([]byte(lane), time.Time{}); ok {
		t.Fatalf("lane record read as the main lane's: %+v", ev)
	}
}

func TestDeskAttachLaneTurnDoesNotMakeMainBusy(t *testing.T) {
	m := newDeskAttachModelWithKeybinds("tui-1", false, deskAttachKeybindEmacs)
	m.ApplyLiveEvent(DeskUIEvent{Seq: 1, StreamID: "s", Kind: DeskUIEventTurnStart, TurnID: "turn-l", InputID: "par-1", Lane: "lane-1"})
	if m.busy {
		t.Fatal("a lane turn made the main lane busy")
	}
	m.ApplyLiveEvent(DeskUIEvent{Seq: 2, StreamID: "s", Kind: DeskUIEventTurnStart, TurnID: "turn-m", InputID: "in-1"})
	m.ApplyLiveEvent(DeskUIEvent{Seq: 3, StreamID: "s", Kind: DeskUIEventTurnEnd, TurnID: "turn-l", InputID: "par-1", Lane: "lane-1"})
	if !m.busy {
		t.Fatal("a lane's turn end cleared the main lane's busy")
	}
}

func TestDeskDaemonLaneRecordsHandoff(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	opts := laneTestOptions(env, 2)
	opts.EndTurnAtHandoff = true
	opts.HandoffPoll = time.Hour
	client, _ := startTestDeskDaemon(t, opts)
	submitParallel(t, client, "par-del", "DELEGATE d-lane1 ship it")
	waitDeskInputState(t, client, "par-del", DeskInputCompleted)
	b, err := os.ReadFile(deskDaemonHandoffsPath())
	if err != nil || !strings.Contains(string(b), "d-lane1") || !strings.Contains(string(b), "ship it") {
		t.Fatalf("handoffs after a lane delegated = %s, %v", b, err)
	}
}

func TestDeskLaneEnvDoesNotReachLayer2(t *testing.T) {
	t.Setenv(deskLaneEnv, deskLaneMain)
	for _, kv := range coordinatorExecEnv(Config{}) {
		if strings.HasPrefix(kv, deskLaneEnv+"=") {
			t.Fatalf("exec env carries %s", kv)
		}
	}
	if !rpcProtectedEnvKey(deskLaneEnv) {
		t.Fatalf("rpc workers inherit %s", deskLaneEnv)
	}
}
