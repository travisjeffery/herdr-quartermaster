package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func disposableTestOptions(env fakeDeskDaemonEnv, extraEnv ...string) deskDaemonOptions {
	opts := env.options(extraEnv...)
	opts.Disposable = true
	return opts
}

// submitDeskTurn submits one input and waits until it completes and the
// daemon is idle again.
func submitDeskTurn(t *testing.T, client *DeskDaemonClient, id, text string) DeskInputRecord {
	t.Helper()
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: id, ClientID: "tui-1", Text: text}); err != nil {
		t.Fatal(err)
	}
	return waitDeskInputState(t, client, id, DeskInputCompleted)
}

// waitDeskRotatedFrom waits for a disposable rotation away from sessionID to
// finish and returns the status after it.
func waitDeskRotatedFrom(t *testing.T, client *DeskDaemonClient, sessionID string) DeskDaemonStatus {
	t.Helper()
	var got DeskDaemonStatus
	waitDeskCondition(t, "rotation away from "+sessionID, func() bool {
		st, err := client.Status(context.Background())
		if err != nil || !st.Alive || st.Phase != deskDaemonPhaseIdle || st.Rotation == nil || st.Rotation.Result != "ready" {
			return false
		}
		got = st
		return st.SessionID != sessionID && st.Rotation.OldSessionID == sessionID
	})
	return got
}

// deskSessionUserTexts reads the user messages pi persisted in a session
// file: what the model sees after its fixed prompt.
func deskSessionUserTexts(t *testing.T, file string) []string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var e struct {
			Type    string `json:"type"`
			Message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &e) == nil && e.Type == "message" && e.Message.Role == "user" {
			out = append(out, strings.Join(messageTexts(e.Message.Content), "\n"))
		}
	}
	return out
}

func (e fakeDeskDaemonEnv) count(t *testing.T, typ string) int {
	t.Helper()
	n := 0
	for _, rec := range e.readLog(t) {
		if rec["type"] == typ {
			n++
		}
	}
	return n
}

func TestDeskDaemonDisposableSessionsCarryRecentExchanges(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	// The desk guide pi reads from its working directory: part of the fixed
	// prompt every session must share.
	if err := os.MkdirAll(env.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.stateDir, "AGENTS.md"), []byte("# desk guide fixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Past the compaction budget on every turn: a disposable desk still
	// never asks pi to compact.
	opts := disposableTestOptions(env, "QM_DESK_FAKE_PI_TOKENS=60000")
	opts.CompactAt = 50000
	client, _ := startTestDeskDaemon(t, opts)
	st, err := client.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snapBefore, err := client.Snapshot(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}

	turns := []struct{ id, text string }{
		{"inp-d1", "first: what is open"},
		{"inp-d2", "second: show the deploy queue"},
		{"inp-d3", "third: who owns the canary"},
		{"inp-d4", "the canary flag for checkout is off"},
	}
	sessions := map[string]string{}
	for _, tc := range turns {
		rec := submitDeskTurn(t, client, tc.id, tc.text)
		if rec.SessionID != st.SessionID {
			t.Fatalf("%s ran in session %s, want the current session %s", tc.id, rec.SessionID, st.SessionID)
		}
		if prev, dup := sessions[rec.SessionID]; dup {
			t.Fatalf("%s and %s shared model session %s", prev, tc.id, rec.SessionID)
		}
		sessions[rec.SessionID] = tc.id
		st = waitDeskRotatedFrom(t, client, rec.SessionID)
		if st.Rotation.Reason != deskDaemonRotateDisposable || !st.Rotation.Fresh {
			t.Fatalf("rotation = %+v, want a fresh disposable rotation", st.Rotation)
		}
	}

	// A follow-up that only makes sense with the previous turn.
	follow := submitDeskTurn(t, client, "inp-d5", "enable it")
	if follow.SessionID != st.SessionID {
		t.Fatalf("follow-up ran in %s, want the fresh session %s", follow.SessionID, st.SessionID)
	}

	// The fresh session's whole conversation is one prompt: the carried
	// exchanges, then the operator's new message. Nothing else crossed over.
	users := deskSessionUserTexts(t, st.SessionFile)
	if len(users) != 1 {
		t.Fatalf("fresh session holds %d user messages, want 1", len(users))
	}
	prompt := users[0]
	if !strings.HasPrefix(prompt, deskDaemonCarryTag+"\n") || !strings.HasSuffix(prompt, "\n\nenable it") {
		t.Fatalf("follow-up prompt does not carry exchanges ahead of the new message:\n%s", prompt)
	}
	for _, want := range []string{
		turns[1].text, "reply: " + turns[1].text,
		turns[2].text, "reply: " + turns[2].text,
		turns[3].text, "reply: " + turns[3].text,
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("follow-up prompt is missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, turns[0].text) {
		t.Fatalf("follow-up prompt carried more than %d exchanges:\n%s", deskCarryExchanges, prompt)
	}
	if got := strings.Count(prompt, "\n[operator "); got != deskCarryExchanges {
		t.Fatalf("follow-up prompt carried %d exchanges, want %d", got, deskCarryExchanges)
	}
	if !deskSessionHasInput(st.SessionFile, "enable it") {
		t.Fatal("deskSessionHasInput cannot find the operator's text behind the carried exchanges")
	}

	// The fake pi resolves "enable it" only from what was carried into it.
	snap, err := client.Snapshot(context.Background(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	resolved := false
	rotations := 0
	for _, ev := range snap.Events {
		if ev.Kind == DeskUIEventAssistantMessage && ev.InputID == "inp-d5" && ev.Text == "enabling: "+turns[3].text {
			resolved = true
		}
		if ev.Kind == DeskUIEventSessionRotated && ev.Reason == deskDaemonRotateDisposable {
			rotations++
		}
	}
	if !resolved {
		t.Fatal("the follow-up did not resolve from the carried exchanges")
	}

	// The follow-up's own turn rotates too; the UI stream stays one stream.
	st = waitDeskRotatedFrom(t, client, follow.SessionID)
	if st.StreamID != snapBefore.StreamID {
		t.Fatalf("stream changed across rotations: %s -> %s", snapBefore.StreamID, st.StreamID)
	}
	if rotations < len(turns) {
		t.Fatalf("session_rotated markers = %d, want at least %d", rotations, len(turns))
	}

	// Every session pi started from the same fixed prompt, byte for byte.
	var fixed []string
	for _, rec := range env.readLog(t) {
		if rec["event"] == "start" {
			f, _ := rec["fixed"].(string)
			fixed = append(fixed, f)
		}
	}
	if len(fixed) < len(turns)+2 {
		t.Fatalf("pi started %d times, want at least %d", len(fixed), len(turns)+2)
	}
	if !strings.Contains(fixed[0], "# desk guide fixture") {
		t.Fatalf("fixed prompt fixture missing the guide: %q", fixed[0])
	}
	for i, f := range fixed[1:] {
		if f != fixed[0] {
			t.Fatalf("session %d fixed prompt differs:\n%q\nvs\n%q", i+1, f, fixed[0])
		}
	}

	if n := env.count(t, "compact"); n != 0 {
		t.Fatalf("a disposable desk asked pi to compact %d times", n)
	}
	if n := env.count(t, "get_session_stats"); n != 0 {
		t.Fatalf("a disposable desk sampled context size %d times", n)
	}
}

func TestDeskDaemonDisposableWaitsForQueuedInputAndIdleWindow(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	opts := disposableTestOptions(env)
	opts.RotateIdle = 2 * time.Second
	client, _ := startTestDeskDaemon(t, opts)
	ctx := context.Background()
	st0, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-hold", ClientID: "tui-1", Text: "HOLD long work"}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "turn running", func() bool { _, err := os.Stat(env.inTurnPath); return err == nil })
	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-next", ClientID: "tui-1", Text: "then this"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.holdPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	hold := waitDeskInputState(t, client, "inp-hold", DeskInputCompleted)
	next := waitDeskInputState(t, client, "inp-next", DeskInputCompleted)
	// Nothing rotates under a running turn or a queued input.
	if hold.SessionID != st0.SessionID || next.SessionID != st0.SessionID {
		t.Fatalf("inputs ran in %s and %s, want both in %s", hold.SessionID, next.SessionID, st0.SessionID)
	}
	if st, err := client.Status(ctx); err != nil || st.SessionID != st0.SessionID {
		t.Fatalf("rotated inside the idle window: %+v, %v", st, err)
	}

	st := waitDeskRotatedFrom(t, client, st0.SessionID)
	snap, err := client.Snapshot(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var settled, rotated time.Time
	for _, ev := range snap.Events {
		switch {
		case ev.Kind == DeskUIEventTurnEnd:
			settled = ev.At
		case ev.Kind == DeskUIEventSessionRotated && ev.NewSessionID == st.SessionID:
			rotated = ev.At
		}
	}
	if settled.IsZero() || rotated.IsZero() || rotated.Sub(settled) < opts.RotateIdle-100*time.Millisecond {
		t.Fatalf("rotated %s after the last turn settled, want at least %s", rotated.Sub(settled), opts.RotateIdle)
	}

	// No settled turn since that rotation: the fresh session stays.
	time.Sleep(opts.RotateIdle + 300*time.Millisecond)
	if got, err := client.Status(ctx); err != nil || got.SessionID != st.SessionID {
		t.Fatalf("rotated again without a turn: %+v, %v", got, err)
	}
}

func TestDeskDaemonDisposableResumesWhenFreshSessionFails(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	failFresh := filepath.Join(filepath.Dir(env.logPath), "fail-fresh")
	client, _ := startTestDeskDaemon(t, disposableTestOptions(env, "QM_DESK_FAKE_PI_FAIL_FRESH="+failFresh))
	ctx := context.Background()
	st0, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(failFresh, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	submitDeskTurn(t, client, "inp-f1", "first")
	var st DeskDaemonStatus
	waitDeskCondition(t, "failed rotation resumed the old session", func() bool {
		st, err = client.Status(ctx)
		return err == nil && st.Alive && st.Phase == deskDaemonPhaseIdle && st.Rotation != nil &&
			st.Rotation.Result == "ready" && st.Rotation.Reason == deskDaemonRotateDisposable && !st.Rotation.Fresh
	})
	if st.SessionID != st0.SessionID || st.Rotation.NewSessionID != st0.SessionID {
		t.Fatalf("after a failed fresh start the desk is on %s (rotation %+v), want the old session %s", st.SessionID, st.Rotation, st0.SessionID)
	}
	snap, err := client.Snapshot(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	noticed := false
	for _, ev := range snap.Events {
		if ev.Kind == DeskUIEventSessionRotated && ev.NewSessionID == ev.OldSessionID {
			t.Fatalf("a resumed session was reported as rotated: %+v", ev)
		}
		if ev.Kind == DeskUIEventDaemonNotice && ev.Reason == "rotation_failed" && ev.Error {
			noticed = true
		}
	}
	if !noticed {
		t.Fatal("no notice that the fresh session failed")
	}

	// The desk keeps working on the old session; once fresh sessions start
	// again, the next settled turn rotates.
	if err := os.Remove(failFresh); err != nil {
		t.Fatal(err)
	}
	rec := submitDeskTurn(t, client, "inp-f2", "second")
	if rec.SessionID != st0.SessionID {
		t.Fatalf("next input ran in %s, want the resumed session %s", rec.SessionID, st0.SessionID)
	}
	waitDeskRotatedFrom(t, client, st0.SessionID)
}

func TestDeskDaemonDisposableStopMidRotationFinishesOnNextStart(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	// pi takes 2 s to exit, so the stop lands while the old session is
	// being replaced.
	opts := disposableTestOptions(env, "QM_DESK_FAKE_PI_EXIT_DELAY=2s")
	client, stop := startTestDeskDaemon(t, opts)
	ctx := context.Background()
	st0, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	submitDeskTurn(t, client, "inp-s1", "the canary flag for checkout is off")
	waitDeskCondition(t, "rotation under way", func() bool {
		st, err := client.Status(ctx)
		return err == nil && st.Phase == deskDaemonPhaseRotating
	})
	stop()

	meta, err := loadDeskDaemonMeta()
	if err != nil {
		t.Fatal(err)
	}
	if r := meta.Rotation; r == nil || r.Result != "pending" || r.Reason != deskDaemonRotateDisposable || !r.Fresh || meta.SessionID != st0.SessionID {
		t.Fatalf("after a stop mid-rotation: session %s, rotation %+v; want a pending fresh disposable rotation from %s", meta.SessionID, meta.Rotation, st0.SessionID)
	}

	// The next start finishes the rotation rather than refusing it, and the
	// fresh session still gets the exchanges.
	client, _ = startTestDeskDaemon(t, opts)
	st, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.SessionID == st0.SessionID || st.Rotation == nil || st.Rotation.Result != "ready" || st.Rotation.OldSessionID != st0.SessionID {
		t.Fatalf("restart left session %s, rotation %+v; want the rotation from %s finished", st.SessionID, st.Rotation, st0.SessionID)
	}
	submitDeskTurn(t, client, "inp-s2", "enable it")
	users := deskSessionUserTexts(t, st.SessionFile)
	if len(users) != 1 || !strings.HasPrefix(users[0], deskDaemonCarryTag) || !strings.Contains(users[0], "the canary flag for checkout is off") {
		t.Fatalf("first prompt after the restart did not carry the exchange: %q", users)
	}
}

func TestDeskDaemonDisposableSlashPromptGoesBare(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, disposableTestOptions(env))
	rec := submitDeskTurn(t, client, "inp-c1", "the canary flag for checkout is off")
	st := waitDeskRotatedFrom(t, client, rec.SessionID)

	// pi expands a leading "/" (a command, skill or template) only at the
	// start of a message, so it goes without the carried exchanges.
	rec = submitDeskTurn(t, client, "inp-c2", "/skill:status")
	if users := deskSessionUserTexts(t, st.SessionFile); len(users) != 1 || strings.Contains(users[0], deskDaemonCarryTag) {
		t.Fatalf("slash prompt carried exchanges: %q", users)
	}
	st = waitDeskRotatedFrom(t, client, rec.SessionID)
	submitDeskTurn(t, client, "inp-c3", "enable it")
	users := deskSessionUserTexts(t, st.SessionFile)
	if len(users) != 1 || !strings.HasPrefix(users[0], deskDaemonCarryTag) ||
		!strings.Contains(users[0], "the canary flag for checkout is off") || !strings.Contains(users[0], "/skill:status") {
		t.Fatalf("next prompt did not carry both exchanges: %q", users)
	}
}

func TestDeskDaemonManualFreshRotationForgetsCarriedExchanges(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, disposableTestOptions(env))
	ctx := context.Background()
	rec := submitDeskTurn(t, client, "inp-m1", "alpha topic")
	st := waitDeskRotatedFrom(t, client, rec.SessionID)

	// The operator asks for a clean context: nothing crosses over, now or a
	// turn later.
	if _, err := client.Rotate(ctx, st.Generation, true, "context_clear"); err != nil {
		t.Fatal(err)
	}
	st = waitDeskRotatedFrom(t, client, st.SessionID)
	rec = submitDeskTurn(t, client, "inp-m2", "beta topic")
	if users := deskSessionUserTexts(t, st.SessionFile); len(users) != 1 || strings.Contains(users[0], deskDaemonCarryTag) {
		t.Fatalf("prompt after a manual fresh rotation carried exchanges: %q", users)
	}
	st = waitDeskRotatedFrom(t, client, rec.SessionID)
	submitDeskTurn(t, client, "inp-m3", "gamma topic")
	users := deskSessionUserTexts(t, st.SessionFile)
	if len(users) != 1 || !strings.Contains(users[0], "beta topic") || strings.Contains(users[0], "alpha topic") ||
		strings.Count(users[0], "\n[operator ") != 1 {
		t.Fatalf("carry after a manual fresh rotation = %q, want only the exchange since it", users)
	}
}

func TestClipDeskCarryText(t *testing.T) {
	if got := clipDeskCarryText("  short  ", 100); got != "short" {
		t.Fatalf("short text = %q", got)
	}
	long := strings.Repeat("a", 50) + strings.Repeat("é", 100) + "QUESTION?"
	got := clipDeskCarryText(long, 60)
	if !strings.HasPrefix(got, strings.Repeat("a", 20)) || !strings.HasSuffix(got, "QUESTION?") || !strings.Contains(got, "bytes omitted") {
		t.Fatalf("clipped = %q, want its start, an omission marker and its end", got)
	}
	if !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("clipped text is not valid UTF-8: %q", got)
	}
}

func TestConfigDeskDisposableSessions(t *testing.T) {
	load := func(t *testing.T, desk string) (Config, error) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("repo = \"/tmp/repo\"\n[desk]\n"+desk), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig()
	}
	for _, tc := range []struct {
		name       string
		desk       string
		wantOn     bool
		wantIdle   time.Duration
		wantBudget int
	}{
		{name: "default on", desk: "", wantOn: true},
		{name: "on with idle window", desk: "disposable_sessions = true\nrotate_idle_seconds = 5\ncompact_at_tokens = 90000\n", wantOn: true, wantIdle: 5 * time.Second},
		{name: "off keeps compaction", desk: "disposable_sessions = false\nrotate_idle_seconds = 5\n", wantBudget: defaultPiCompactAtTokens},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := load(t, tc.desk)
			if err != nil {
				t.Fatal(err)
			}
			opts := deskDaemonOptions{CompactAt: piCompactBudget(cfg.Desk.CompactAtTokens)}.withDisposable(cfg.Desk)
			if opts.Disposable != tc.wantOn || opts.RotateIdle != tc.wantIdle || opts.CompactAt != tc.wantBudget {
				t.Fatalf("options = disposable %v idle %s compact_at %d, want %v %s %d",
					opts.Disposable, opts.RotateIdle, opts.CompactAt, tc.wantOn, tc.wantIdle, tc.wantBudget)
			}
		})
	}
	if _, err := load(t, "rotate_idle_seconds = -1\n"); err == nil || !strings.Contains(err.Error(), "rotate_idle_seconds") {
		t.Fatalf("negative rotate_idle_seconds err = %v", err)
	}
}
