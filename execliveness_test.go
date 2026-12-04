package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// execTicker is a delegated-mode ticker whose background coordinator runs on
// pi-rpc, reaching quartermaster-exec through the live environment unless
// a test sets execEnv.
func execTicker() Ticker {
	cfg := delegatedConfig()
	cfg.CoordinatorAgent = "pi"
	cfg.Nudge = true
	return Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
}

func execCursor(at time.Time) string { return fmt.Sprintf("%019d", at.UnixNano()) }

// inboxNotices are the [quartermaster.inbox] notices the fake pi received.
func (h *execHarness) inboxNotices() []string {
	var out []string
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecInboxTag) {
			out = append(out, p)
		}
	}
	return out
}

func mustWriteEvent(t *testing.T, e Event) {
	t.Helper()
	if err := writeEvent(e); err != nil {
		t.Fatal(err)
	}
}

func TestTickerWakesCoordinatorExecOncePerCursor(t *testing.T) {
	h := newExecHarness(t)
	h.start()
	ticker := execTicker()
	st := &TickerState{}
	pass := func() { ticker.superviseCoordinatorExec(st, time.Now()) }

	first := time.Now().Add(-2 * time.Minute)
	mustWriteEvent(t, Event{Bead: "b-1", Kind: EventMerged, Summary: "merged", At: first})
	execEventually(t, "the exec watermark reaches the first item", func() bool {
		pass()
		return st.Exec != nil && st.Exec.LastNudge.Equal(first)
	})
	for range 5 {
		pass()
	}
	if got := h.inboxNotices(); len(got) != 1 || !strings.Contains(got[0], `"through":"`+execCursor(first)+`"`) || !strings.Contains(got[0], "Run `quartermaster context`") {
		t.Fatalf("inbox notices = %q, want one through the first item", got)
	}
	// Its own watermark: never the coordinator's or the desk session's.
	if !st.LastNudge.IsZero() || st.Desk != nil || st.Exec.Outage != nil {
		t.Fatalf("state after the wake = %+v", st)
	}

	// Two items between passes coalesce into one notice, through the newer.
	second := time.Now().Add(-time.Minute)
	third := second.Add(time.Second)
	mustWriteEvent(t, Event{Bead: "b-2", Kind: EventNeedsYou, Summary: "question", At: second})
	mustWriteEvent(t, Event{Bead: "b-3", Kind: EventFailing, Summary: "red", At: third})
	execEventually(t, "the exec watermark reaches the newest item", func() bool {
		pass()
		return st.Exec.LastNudge.Equal(third)
	})
	for range 3 {
		pass()
	}
	if got := h.inboxNotices(); len(got) != 2 || !strings.Contains(got[1], `"through":"`+execCursor(third)+`"`) {
		t.Fatalf("inbox notices = %q, want a second through the newest item", got)
	}

	// An item the headless inbox runner takes does not wake Layer 2.
	ticker.cfg.InboxRunner.Enabled, ticker.cfg.InboxRunner.SuppressInteractiveNudges = true, true
	mustWriteEvent(t, Event{Bead: "b-4", Kind: EventMerged, Summary: "merged", At: time.Now()})
	for range 3 {
		pass()
	}
	time.Sleep(100 * time.Millisecond)
	if got := h.inboxNotices(); len(got) != 2 || !st.Exec.LastNudge.Equal(third) {
		t.Fatalf("a suppressed item woke Layer 2: %q", got)
	}
	ticker.cfg.InboxRunner = defaultConfig().InboxRunner

	// While the inbox runner holds its lock, Layer 2 waits for it.
	lock, err := acquireInboxRunnerLock()
	if err != nil {
		t.Fatal(err)
	}
	fourth := time.Now()
	mustWriteEvent(t, Event{Bead: "b-5", Kind: EventNeedsYou, Summary: "another question", At: fourth})
	pass()
	time.Sleep(100 * time.Millisecond)
	if got := h.inboxNotices(); len(got) != 2 {
		t.Fatalf("Layer 2 woken while the inbox runner held its lock: %q", got)
	}
	lock.Close()
	execEventually(t, "the wake goes once the runner is done", func() bool {
		pass()
		return st.Exec.LastNudge.Equal(fourth)
	})
	if got := h.inboxNotices(); len(got) != 3 {
		t.Fatalf("inbox notices = %q, want 3", got)
	}
	if m, _ := loadCoordinatorExecMeta(); m.InboxThrough != execCursor(fourth) {
		t.Fatalf("exec.json inbox_through = %q", m.InboxThrough)
	}
}

// Through the whole ticker pass: a delegated pi-rpc tick wakes Layer 2.
func TestTickerOnceWakesCoordinatorExec(t *testing.T) {
	tk, st, _ := inboxTickerFixture(t)
	h := newExecHarness(t) // its short state dir: the control socket must fit
	h.start()
	tk.cfg.CoordinatorMode, tk.cfg.CoordinatorAgent, tk.cfg.Nudge = coordinatorModeDelegated, "pi", true
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-two","status":"in_progress"}]`)
	at := time.Now().Add(-time.Minute)
	mustWriteEvent(t, Event{Bead: "task-two", Kind: EventMerged, Summary: "merged", At: at})
	execEventually(t, "a tick wakes Layer 2 and records its acknowledgement", func() bool {
		if err := tk.once(st); err != nil {
			t.Fatal(err)
		}
		return st.Exec != nil && st.Exec.LastNudge.Equal(at)
	})
	if got := h.inboxNotices(); len(got) != 1 {
		t.Fatalf("inbox notices = %q", got)
	}
	if st.Exec.Outage != nil {
		t.Fatalf("a live Layer 2 recorded an outage: %+v", st.Exec.Outage)
	}
}

func TestCoordinatorExecAckVerification(t *testing.T) {
	delegationStateDir(t)
	now := time.Now()
	pendingAt, archivedAt := now.Add(-2*time.Minute), now.Add(-time.Minute)
	mustWriteEvent(t, Event{Bead: "b-1", Kind: EventMerged, At: pendingAt})
	mustWriteEvent(t, Event{Bead: "b-2", Kind: EventMerged, At: archivedAt})
	if n, err := inboxDone([]string{"b-2"}); err != nil || n != 1 {
		t.Fatalf("archive = %d, %v", n, err)
	}
	for _, tc := range []struct {
		name, ack string
		ok        bool
		want      time.Time
	}{
		{"pending event", execCursor(pendingAt), true, pendingAt},
		{"archived event", execCursor(archivedAt), true, archivedAt},
		{"no such event", execCursor(pendingAt.Add(time.Nanosecond)), false, time.Time{}},
		{"future", execCursor(now.Add(time.Hour)), false, time.Time{}},
		{"short", "12", false, time.Time{}},
		{"not digits", strings.Repeat("x", 19), false, time.Time{}},
		{"zero", strings.Repeat("0", 19), false, time.Time{}},
	} {
		w := &ExecWakeState{}
		if ok := acceptCoordinatorExecAck(w, tc.ack, now); ok != tc.ok || !w.LastNudge.Equal(tc.want) {
			t.Errorf("%s: accept %q = %v, watermark %v", tc.name, tc.ack, ok, w.LastNudge)
		}
	}
	// An ack at or behind the watermark is fine and changes nothing.
	w := &ExecWakeState{LastNudge: archivedAt}
	if !acceptCoordinatorExecAck(w, execCursor(pendingAt), now) || !w.LastNudge.Equal(archivedAt) {
		t.Fatalf("older ack moved the watermark to %v", w.LastNudge)
	}

	// The wake keeps its watermark on an error or an unverifiable ack.
	ticker := execTicker()
	var sent []string
	reply := func(through string) (string, bool, error) { return "", true, nil }
	ticker.execEnv = &coordinatorExecWatchEnv{
		probe: func() execHealth { return execHealth{Up: true} },
		notify: func(through string) (string, bool, error) {
			sent = append(sent, through)
			return reply(through)
		},
		enqueue: func(Delegation) (coordinatorExecReply, error) {
			t.Fatal("no delegation to hand over")
			return coordinatorExecReply{}, nil
		},
	}
	st := &TickerState{}
	for _, r := range []func(string) (string, bool, error){
		func(string) (string, bool, error) { return "", false, errCoordinatorExecDown },
		func(string) (string, bool, error) { return execCursor(now.Add(time.Hour)), false, nil },
		func(string) (string, bool, error) { return execCursor(pendingAt.Add(time.Nanosecond)), false, nil },
		func(string) (string, bool, error) { return "", true, nil }, // accepted, not yet delivered
	} {
		reply = r
		ticker.superviseCoordinatorExec(st, now)
		if !st.Exec.LastNudge.IsZero() {
			t.Fatalf("watermark advanced to %v without a verified ack", st.Exec.LastNudge)
		}
	}
	// An ack that never verifies is logged once, not every pass.
	var logged strings.Builder
	ticker.log = log.New(&logged, "", 0)
	bogus := execCursor(pendingAt.Add(2 * time.Nanosecond))
	reply = func(string) (string, bool, error) { return bogus, false, nil }
	for range 3 {
		ticker.superviseCoordinatorExec(st, now)
	}
	if n := strings.Count(logged.String(), "unverified acknowledgement"); n != 1 || st.Exec.UnverifiedAck != bogus {
		t.Fatalf("unverified ack logged %d times (state %q):\n%s", n, st.Exec.UnverifiedAck, logged.String())
	}
	ticker.log = log.New(io.Discard, "", 0)
	sent = sent[:4]
	reply = func(through string) (string, bool, error) { return through, false, nil }
	ticker.superviseCoordinatorExec(st, now)
	if !st.Exec.LastNudge.Equal(pendingAt) || st.Exec.UnverifiedAck != "" {
		t.Fatalf("watermark = %v (unverified %q), want %v", st.Exec.LastNudge, st.Exec.UnverifiedAck, pendingAt)
	}
	ticker.superviseCoordinatorExec(st, now)
	if len(sent) != 5 || slices.ContainsFunc(sent, func(s string) bool { return s != execCursor(pendingAt) }) {
		t.Fatalf("cursors sent = %v; want the pending item's until it was acknowledged, then none", sent)
	}
	// nudge = false: Layer 2 is not prompted.
	ticker.cfg.Nudge = false
	mustWriteEvent(t, Event{Bead: "b-3", Kind: EventMerged, At: now.Add(-time.Second)})
	ticker.superviseCoordinatorExec(st, now)
	if len(sent) != 5 {
		t.Fatalf("nudge = false still woke Layer 2: %v", sent)
	}
}

func TestCoordinatorExecHandsOverQueuedDelegations(t *testing.T) {
	h := newExecHarness(t)
	h.start()
	ticker := execTicker()
	st := &TickerState{}
	// Stored while the supervisor ran, but its hand-over never landed.
	lost := mustCreateDelegation(t, DelegationRequest{Goal: "never reached the supervisor"})
	taken := mustCreateDelegation(t, DelegationRequest{Goal: "handed over as usual"})
	mustEnqueue(t, taken)
	execEventually(t, "the ticker hands the lost delegation over", func() bool {
		ticker.superviseCoordinatorExec(st, time.Now())
		return delegationState(t, lost.ID) == DelegationRunning && delegationState(t, taken.ID) == DelegationRunning && !execStatus(t).Busy
	})
	for range 3 {
		ticker.superviseCoordinatorExec(st, time.Now())
	}
	if a, b := h.deliveries(lost.ID), h.deliveries(taken.ID); a != 1 || b != 1 {
		t.Fatalf("deliveries = %d and %d, want one each", a, b)
	}
}

// outageEvents are the pending quartermaster-exec outage decisions and
// inbox notices.
func outageEvents(t *testing.T) ([]DeskEventItem, []InboxItem) {
	t.Helper()
	desk, err := readDeskEvents()
	if err != nil {
		t.Fatal(err)
	}
	desk = slices.DeleteFunc(desk, func(d DeskEventItem) bool { return d.Reason != string(EventCoordinatorExecDown) })
	items, err := readInbox()
	if err != nil {
		t.Fatal(err)
	}
	items = slices.DeleteFunc(items, func(it InboxItem) bool { return it.Kind != EventCoordinatorExecDown })
	return desk, items
}

func TestCoordinatorExecOutageReportedOnce(t *testing.T) {
	h := newExecHarness(t)
	run := h.start()
	ticker := execTicker()
	st := &TickerState{}
	base := time.Now()
	ticker.superviseCoordinatorExec(st, base)
	if st.Exec == nil || st.Exec.Outage != nil {
		t.Fatalf("a live Layer 2 = %+v", st.Exec)
	}

	// pi dies with a delegation in flight: the supervisor fails.
	d := mustCreateDelegation(t, DelegationRequest{Goal: "CRASH-AFTER the prompt is saved"})
	mustEnqueue(t, d)
	if err := run.wait(t); err == nil || !strings.Contains(err.Error(), "pi exited") {
		t.Fatalf("serve after pi crashed = %v", err)
	}
	ticker.superviseCoordinatorExec(st, base.Add(time.Second))
	o := st.Exec.Outage
	if o == nil || o.Cause != execCauseFailed || !o.Since.Equal(base.Add(time.Second)) {
		t.Fatalf("outage = %+v", o)
	}
	if desk, items := outageEvents(t); len(desk) != 0 || len(items) != 0 {
		t.Fatalf("reported within the grace: %+v %+v", desk, items)
	}

	// Past the grace, with the delegation waiting: one desk decision.
	for i := range 4 {
		ticker.superviseCoordinatorExec(st, base.Add(execDownGrace+time.Duration(i+1)*time.Minute))
	}
	desk, items := outageEvents(t)
	if len(desk) != 1 || len(items) != 1 {
		t.Fatalf("outage reported as %d desk event(s), %d inbox notice(s); want one each", len(desk), len(items))
	}
	e := desk[0]
	if e.Kind != DeskDecisionNeeded || e.Bead != "" || !strings.Contains(e.Question, "quartermaster-exec") || !strings.Contains(e.Question, "failed: pi exited") ||
		!strings.Contains(e.Question, "1 open delegation(s)") || !strings.Contains(e.Question, "`quartermaster coordinator`") ||
		e.Source == nil || e.Source.File != items[0].File || e.Source.Kind != EventCoordinatorExecDown || !e.Source.At.Equal(items[0].At) {
		t.Fatalf("desk event = %+v (inbox notice %+v)", e, items[0])
	}
	if !slices.Contains(e.Evidence, "cause: failed") || !slices.Contains(e.Evidence, "transcript: "+coordinatorExecTranscriptPath()) {
		t.Fatalf("evidence = %q", e.Evidence)
	}
	// The desk router and its reconciliation leave it alone.
	if n, err := reconcileDeskEvents(nil, nil); err != nil || n != 0 {
		t.Fatalf("reconciliation archived %d, %v", n, err)
	}
	// Lost ticker state does not report it again.
	lost := &TickerState{}
	ticker.superviseCoordinatorExec(lost, base.Add(10*time.Minute))
	ticker.superviseCoordinatorExec(lost, base.Add(20*time.Minute))
	if desk, items := outageEvents(t); len(desk) != 1 || len(items) != 1 || lost.Exec.Outage == nil || lost.Exec.Outage.DeskFile != desk[0].File {
		t.Fatalf("after lost state: %d desk event(s), %d notice(s), outage %+v", len(desk), len(items), lost.Exec.Outage)
	}

	// Back up: the notices stay until it has stayed up execStableAfter.
	h.start()
	up := base.Add(30 * time.Minute)
	ticker.superviseCoordinatorExec(st, up)
	if st.Exec.Outage == nil || !st.Exec.Outage.Up.Equal(up) {
		t.Fatalf("outage once back up = %+v", st.Exec.Outage)
	}
	ticker.superviseCoordinatorExec(st, up.Add(execStableAfter/2))
	if desk, _ := outageEvents(t); len(desk) != 1 {
		t.Fatal("outage closed before Layer 2 stayed up")
	}
	ticker.superviseCoordinatorExec(st, up.Add(execStableAfter))
	if st.Exec.Outage != nil {
		t.Fatalf("outage still open after %s up: %+v", execStableAfter, st.Exec.Outage)
	}
	if desk, items := outageEvents(t); len(desk) != 0 || len(items) != 0 {
		t.Fatalf("outage notices still pending: %+v %+v", desk, items)
	}
	if done := deskFiles(t, deskEventsDoneDir()); len(done) != 1 || done[0] != e.File {
		t.Fatalf("desk archive = %v", done)
	}
}

// fakeExecEnv is a quartermaster-exec that is whatever *health says.
func fakeExecEnv(t *testing.T, health *execHealth, restart func() error) *coordinatorExecWatchEnv {
	return &coordinatorExecWatchEnv{
		probe:   func() execHealth { return *health },
		notify:  func(string) (string, bool, error) { return "", false, nil },
		enqueue: func(Delegation) (coordinatorExecReply, error) { return coordinatorExecReply{OK: true}, nil },
		restart: restart,
	}
}

// A ticker that lost its state while an outage stood still archives the
// outage's notices once quartermaster-exec has stayed up, and never wakes
// Layer 2 for its own outage notice.
func TestCoordinatorExecOutageAdoptedAfterLostState(t *testing.T) {
	delegationStateDir(t)
	ticker := execTicker()
	health := execHealth{Cause: execCauseCrashed, PID: 9, Active: 1}
	env := fakeExecEnv(t, &health, nil)
	var sent []string
	env.notify = func(through string) (string, bool, error) {
		sent = append(sent, through)
		return "", true, nil
	}
	ticker.execEnv = env
	base := time.Now().Add(-time.Hour)
	st := &TickerState{}
	ticker.superviseCoordinatorExec(st, base)
	ticker.superviseCoordinatorExec(st, base.Add(execDownGrace))
	desk, items := outageEvents(t)
	if len(desk) != 1 || len(items) != 1 {
		t.Fatalf("outage reported as %d desk event(s), %d notice(s)", len(desk), len(items))
	}

	// Back up, on a ticker that lost its state.
	health = execHealth{Up: true, Active: 1}
	st = &TickerState{}
	up := base.Add(2 * execDownGrace)
	ticker.superviseCoordinatorExec(st, up)
	if o := st.Exec.Outage; o == nil || o.DeskFile != desk[0].File || o.InboxFile != items[0].File || !o.Up.Equal(up) {
		t.Fatalf("adopted outage = %+v", o)
	}
	if len(sent) != 0 {
		t.Fatalf("Layer 2 woken for its own outage notice: %v", sent)
	}
	ticker.superviseCoordinatorExec(st, up.Add(execStableAfter))
	if st.Exec.Outage != nil {
		t.Fatalf("outage still open: %+v", st.Exec.Outage)
	}
	if desk, items := outageEvents(t); len(desk) != 0 || len(items) != 0 {
		t.Fatalf("outage notices still pending: %+v %+v", desk, items)
	}
	// Nothing pending: an up pass records no outage.
	ticker.superviseCoordinatorExec(st, up.Add(2*execStableAfter))
	if st.Exec.Outage != nil || len(sent) != 0 {
		t.Fatalf("after the outage: %+v, sent %v", st.Exec.Outage, sent)
	}
}

func TestCoordinatorExecRestartsBackOff(t *testing.T) {
	delegationStateDir(t)
	ticker := execTicker()
	health := execHealth{Cause: execCauseCrashed, PID: 4242, Generation: "g-1", Active: 1}
	base := time.Now()
	now := base
	var restarts []time.Duration
	fail := true
	ticker.execEnv = fakeExecEnv(t, &health, func() error {
		restarts = append(restarts, now.Sub(base))
		if fail {
			return errors.New("lease held")
		}
		return nil
	})
	st := &TickerState{}
	for i := 0; i <= 60; i++ { // 15 minutes of 15s ticks, down throughout
		now = base.Add(time.Duration(i) * 15 * time.Second)
		ticker.superviseCoordinatorExec(st, now)
		fail = i < 2
	}
	want := []time.Duration{0, 30 * time.Second, 90 * time.Second, 210 * time.Second, 450 * time.Second}
	if !slices.Equal(restarts, want) {
		t.Fatalf("restarts at %v, want %v", restarts, want)
	}
	o := st.Exec.Outage
	if o.Restarts != execRestartLimit || o.RestartError != "" {
		t.Fatalf("outage = %+v", o)
	}
	desk, _ := outageEvents(t)
	if len(desk) != 1 || !strings.Contains(desk[0].Question, "crashed: its supervisor (pid 4242) is gone") || !strings.Contains(desk[0].Question, "restarted it") {
		t.Fatalf("desk events = %+v", desk)
	}

	// Never restarted: stopped on purpose, never started, or still running.
	for _, cause := range []string{execCauseStopped, execCauseNotStarted, execCauseUnresponsive, execCauseStarting, execCauseStopping, execCauseUnknown} {
		health = execHealth{Cause: cause, Active: 1}
		restarts = nil
		st := &TickerState{}
		for i := range 10 {
			ticker.superviseCoordinatorExec(st, base.Add(time.Duration(i)*time.Minute))
		}
		if len(restarts) != 0 {
			t.Fatalf("%s restarted %d times", cause, len(restarts))
		}
	}
}

func TestCoordinatorExecOutageNeedsWaitingWork(t *testing.T) {
	delegationStateDir(t)
	ticker := execTicker()
	health := execHealth{Cause: execCauseFailed, Detail: "pi exited on its own", Active: 0}
	ticker.execEnv = fakeExecEnv(t, &health, nil)
	st := &TickerState{}
	base := time.Now().Add(-time.Hour)
	for i := range 5 {
		ticker.superviseCoordinatorExec(st, base.Add(time.Duration(i)*time.Minute))
	}
	if desk, items := outageEvents(t); len(desk) != 0 || len(items) != 0 {
		t.Fatalf("reported with nothing waiting: %+v %+v", desk, items)
	}
	// A suppressed item is the inbox runner's, not Layer 2's.
	ticker.cfg.InboxRunner.Enabled, ticker.cfg.InboxRunner.SuppressInteractiveNudges = true, true
	mustWriteEvent(t, Event{Bead: "b-1", Kind: EventMerged, At: base})
	ticker.superviseCoordinatorExec(st, base.Add(6*time.Minute))
	if desk, _ := outageEvents(t); len(desk) != 0 {
		t.Fatalf("reported for a suppressed item: %+v", desk)
	}
	mustWriteEvent(t, Event{Bead: "b-2", Kind: EventNeedsYou, At: base.Add(time.Second)})
	ticker.superviseCoordinatorExec(st, base.Add(7*time.Minute))
	desk, _ := outageEvents(t)
	if len(desk) != 1 || !strings.Contains(desk[0].Question, "failed: pi exited on its own") || !strings.Contains(desk[0].Question, "1 inbox item(s) wait") {
		t.Fatalf("desk events = %+v", desk)
	}
}

func TestCoordinatorExecRelapseReportedAtOnce(t *testing.T) {
	delegationStateDir(t)
	ticker := execTicker()
	health := execHealth{Cause: execCauseUnresponsive, PID: 7, Active: 2}
	ticker.execEnv = fakeExecEnv(t, &health, nil)
	st := &TickerState{}
	base := time.Now()
	// A socket that misses a pass now and then is not a crash loop.
	for i := range 4 {
		health.Up = i%2 == 1
		ticker.superviseCoordinatorExec(st, base.Add(time.Duration(i)*10*time.Second))
	}
	if desk, _ := outageEvents(t); len(desk) != 0 || st.Exec.Outage.Relapses != 1 {
		t.Fatalf("blips reported: %+v (outage %+v)", desk, st.Exec.Outage)
	}
	// Dying again after coming back is, and is reported without the grace.
	health = execHealth{Cause: execCauseCrashed, PID: 8, Active: 2}
	ticker.superviseCoordinatorExec(st, base.Add(40*time.Second))
	desk, _ := outageEvents(t)
	if len(desk) != 1 || !strings.Contains(desk[0].Question, "2 open delegation(s)") {
		t.Fatalf("relapse not reported: %+v", desk)
	}
}

func TestCoordinatorExecWatchInertOutsideDelegatedPiRPC(t *testing.T) {
	delegationStateDir(t)
	mustWriteEvent(t, Event{Bead: "b-1", Kind: EventNeedsYou, At: time.Now().Add(-time.Hour)})
	direct := execTicker()
	direct.cfg.CoordinatorMode = coordinatorModeDirect
	herdrBackend := execTicker()
	herdrBackend.cfg.DelegatedConfig.ExecBackend = execBackendHerdr
	nonPi := execTicker()
	nonPi.cfg.CoordinatorAgent = "claude"
	for name, ticker := range map[string]Ticker{"direct": direct, "herdr backend": herdrBackend, "non-pi coordinator": nonPi} {
		ticker.execEnv = &coordinatorExecWatchEnv{
			probe: func() execHealth { t.Fatalf("%s probed quartermaster-exec", name); return execHealth{} },
			notify: func(string) (string, bool, error) {
				t.Fatalf("%s woke quartermaster-exec", name)
				return "", false, nil
			},
			enqueue: func(Delegation) (coordinatorExecReply, error) {
				t.Fatalf("%s enqueued", name)
				return coordinatorExecReply{}, nil
			},
		}
		st := &TickerState{}
		for i := range 3 {
			ticker.superviseCoordinatorExec(st, time.Now().Add(time.Duration(i)*time.Hour))
		}
		if st.Exec != nil {
			t.Fatalf("%s recorded exec state %+v", name, st.Exec)
		}
		b, _ := json.Marshal(*st)
		if strings.Contains(string(b), `"exec"`) {
			t.Fatalf("%s state carries an exec key: %s", name, b)
		}
	}
	if _, err := os.Stat(deskStateDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an inert watch created %s: %v", deskStateDir(), err)
	}
}

func TestProbeCoordinatorExec(t *testing.T) {
	delegationStateDir(t)
	if h := probeCoordinatorExec(); h.Up || h.Cause != execCauseNotStarted || h.Active != 0 {
		t.Fatalf("no exec.json = %+v", h)
	}
	mustCreateDelegation(t, DelegationRequest{Goal: "open"})
	self, start := os.Getpid(), processStartTime(os.Getpid())
	dead := deadPID(t)
	for _, tc := range []struct {
		meta  coordinatorExecMeta
		cause string
	}{
		{coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseFailed, PID: dead, Error: "pi exited on its own: exit status 4"}, execCauseFailed},
		{coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseStopped, PID: dead}, execCauseStopped},
		{coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseBusy, PID: dead}, execCauseCrashed},
		{coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseIdle, PID: dead}, execCauseCrashed},
		{coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseStarting, PID: dead}, execCauseCrashed},
		{coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseStopping, PID: dead}, execCauseCrashed},
		{coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseIdle, PID: self, PIDStart: start}, execCauseUnresponsive},
		{coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseStarting, PID: self, PIDStart: start}, execCauseStarting},
		{coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseStopping, PID: self, PIDStart: start}, execCauseStopping},
		{coordinatorExecMeta{Backend: execBackendHerdr, Phase: execPhaseIdle, PID: self, PIDStart: start}, execCauseNotStarted},
	} {
		if err := saveCoordinatorExecMeta(tc.meta); err != nil {
			t.Fatal(err)
		}
		h := probeCoordinatorExec()
		if h.Up || h.Cause != tc.cause || h.Active != 1 {
			t.Errorf("%s/%d = %+v, want %s", tc.meta.Phase, tc.meta.PID, h, tc.cause)
		}
		if tc.cause == execCauseFailed && h.Detail != tc.meta.Error {
			t.Errorf("failed detail = %q", h.Detail)
		}
	}
	if err := os.WriteFile(coordinatorExecMetaPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if h := probeCoordinatorExec(); h.Cause != execCauseUnknown || h.Detail == "" {
		t.Fatalf("unreadable exec.json = %+v", h)
	}
}

// A live supervisor reads as up, one that is stopping as not.
func TestProbeCoordinatorExecLive(t *testing.T) {
	h := newExecHarness(t)
	h.start()
	if got := probeCoordinatorExec(); !got.Up || got.PID != os.Getpid() {
		t.Fatalf("live = %+v", got)
	}
	if err := stopCoordinatorExec(20 * time.Second); err != nil {
		t.Fatal(err)
	}
	if got := probeCoordinatorExec(); got.Up || got.Cause != execCauseStopped {
		t.Fatalf("after stop = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(h.state, "coordinator", "exec.json")); err != nil {
		t.Fatal(err)
	}
}

func TestExecRestartBackoff(t *testing.T) {
	for n, want := range map[int]time.Duration{0: 30 * time.Second, 1: 30 * time.Second, 2: time.Minute, 3: 2 * time.Minute, 5: 8 * time.Minute, 6: 10 * time.Minute, 50: 10 * time.Minute} {
		if got := execRestartBackoff(n); got != want {
			t.Errorf("backoff after restart %d = %s, want %s", n, got, want)
		}
	}
}
