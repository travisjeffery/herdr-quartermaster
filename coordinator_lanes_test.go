package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// laneHarness is an exec harness with up to lanes task coordinators.
func laneHarness(t *testing.T, lanes int, env ...string) *execHarness {
	t.Helper()
	h := newExecHarness(t, env...)
	h.opts.TaskCoordinators = lanes
	return h
}

// releaseHold ends the fake pi turns held by HOLD-<token>.
func (h *execHarness) releaseHold(token string) {
	h.t.Helper()
	if err := os.WriteFile(h.hold+"."+token, nil, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// deliveredBy is the PIDs of the fake pis that got delegation id's prompt.
func (h *execHarness) deliveredBy(id string) []int {
	var out []int
	for _, r := range h.records() {
		m, _ := r["message"].(string)
		if r["type"] == "prompt" && strings.HasPrefix(m, coordinatorExecDelegationTag) && strings.Contains(m, `"delegation_id":"`+id+`"`) {
			pid, _ := r["pid"].(float64)
			out = append(out, int(pid))
		}
	}
	return out
}

// messagesTo is the messages of type typ (prompt or steer) the fake pi pid
// read.
func (h *execHarness) messagesTo(pid int, typ string) []string {
	var out []string
	for _, r := range h.records() {
		if p, _ := r["pid"].(float64); int(p) == pid && r["type"] == typ {
			m, _ := r["message"].(string)
			out = append(out, m)
		}
	}
	return out
}

func lanesNow(t *testing.T) []execLaneStatus {
	t.Helper()
	return execStatus(t).TaskCoordinators
}

func laneFor(t *testing.T, task string) (execLaneStatus, bool) {
	t.Helper()
	for _, l := range lanesNow(t) {
		if l.Task == task {
			return l, true
		}
	}
	return execLaneStatus{}, false
}

func parkDelegation(t *testing.T, id string) {
	t.Helper()
	if _, err := TransitionDelegation(id, DelegationParked, "checkpoint: waiting on a worker", "test", time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func recoveryNotices(h *execHarness, pid int) []string {
	var out []string
	for _, p := range h.messagesTo(pid, "prompt") {
		if strings.HasPrefix(p, coordinatorExecRecoveryTag) {
			out = append(out, p)
		}
	}
	return out
}

func TestExecTaskCoordinatorsRunUnrelatedTasksInParallel(t *testing.T) {
	h := laneHarness(t, 2)
	h.start()
	mainPID := execStatus(t).ChildPID

	a := mustCreateDelegation(t, DelegationRequest{Goal: "ship task a HOLD-a", Bead: "t-a"})
	b := mustCreateDelegation(t, DelegationRequest{Goal: "ship task b HOLD-b", Bead: "t-b"})
	c := mustCreateDelegation(t, DelegationRequest{Goal: "ship task c HOLD-c", Bead: "t-c"})
	for _, d := range []Delegation{a, b, c} {
		mustEnqueue(t, d)
	}
	execEventually(t, "a and b run at once in their own task coordinators", func() bool {
		la, okA := laneFor(t, "t-a")
		lb, okB := laneFor(t, "t-b")
		return okA && okB && la.Busy && lb.Busy && delegationState(t, a.ID) == DelegationRunning && delegationState(t, b.ID) == DelegationRunning
	})
	pa, pb := h.deliveredBy(a.ID), h.deliveredBy(b.ID)
	if len(pa) != 1 || len(pb) != 1 || pa[0] == pb[0] || pa[0] == mainPID || pb[0] == mainPID {
		t.Fatalf("a went to %v, b to %v, main pi is %d: want two distinct task coordinators", pa, pb, mainPID)
	}
	p := h.messagesTo(pa[0], "prompt")[0]
	if !strings.Contains(p, coordinatorExecTaskTag+" You are the task coordinator for t-a") || !strings.Contains(p, "Focus bead: t-a") ||
		!strings.Contains(p, "quartermaster coordinator reply "+a.ID+" --status done") {
		t.Fatalf("task coordinator prompt:\n%s", p)
	}
	if r, _ := loadCoordinatorExecReceipt(a.ID); r.Lane != "t-a" || r.State != execReceiptAccepted || !strings.HasPrefix(r.SessionFile, coordinatorExecTaskSessionsDir()) {
		t.Fatalf("receipt for a = %+v", r)
	}
	var lease execTaskLease
	if err := rpcLoad(coordinatorExecTaskLeasePath("t-a"), &lease); err != nil || lease.DelegationID != a.ID || lease.PID != pa[0] {
		t.Fatalf("lease for t-a = %+v, %v", lease, err)
	}

	// The cap holds c back.
	time.Sleep(100 * time.Millisecond)
	if st := execStatus(t); len(st.TaskCoordinators) != 2 || st.Pending != 1 || len(h.deliveredBy(c.ID)) != 0 {
		t.Fatalf("status at the cap = %+v, c delivered to %v", st, h.deliveredBy(c.ID))
	}

	// The main pi takes a delegation with no task meanwhile.
	u := mustCreateDelegation(t, DelegationRequest{Goal: "a question with no task"})
	mustEnqueue(t, u)
	execEventually(t, "the main pi runs the untasked delegation", func() bool {
		return slices.Equal(h.deliveredBy(u.ID), []int{mainPID}) && delegationState(t, u.ID) == DelegationRunning
	})

	// a reports and ends: its task coordinator closes and c gets the lane.
	parkDelegation(t, a.ID)
	h.releaseHold("a")
	execEventually(t, "c starts once a's task coordinator ends", func() bool {
		_, okA := laneFor(t, "t-a")
		lc, okC := laneFor(t, "t-c")
		return !okA && okC && lc.Busy && len(h.deliveredBy(c.ID)) == 1
	})
	if _, err := os.Stat(coordinatorExecTaskLeasePath("t-a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("t-a lease after its task coordinator ended: %v", err)
	}
	if pc := h.deliveredBy(c.ID)[0]; pc == mainPID || pc == pa[0] || pc == pb[0] {
		t.Fatalf("c went to pid %d, want a new task coordinator", pc)
	}
	parkDelegation(t, b.ID)
	parkDelegation(t, c.ID)
	h.releaseHold("b")
	h.releaseHold("c")
	execEventually(t, "every task coordinator ends", func() bool { return len(lanesNow(t)) == 0 })
	if n := recoveryNotices(h, mainPID); len(n) != 0 {
		t.Fatalf("parked delegations were handed back: %q", n)
	}
	for _, d := range []Delegation{a, b, c, u} {
		if n := len(h.deliveredBy(d.ID)); n != 1 {
			t.Fatalf("%s delivered %d times", d.ID, n)
		}
	}
}

func TestExecTaskCoordinatorsSerializeOneTask(t *testing.T) {
	h := laneHarness(t, 2)
	h.start()
	mainPID := execStatus(t).ChildPID
	first := mustCreateDelegation(t, DelegationRequest{Goal: "first ask HOLD-a1", Bead: "t-a"})
	second := mustCreateDelegation(t, DelegationRequest{Goal: "second ask about the same task", Bead: "t-a"})
	mustEnqueue(t, first)
	mustEnqueue(t, second)
	execEventually(t, "the first ask runs", func() bool {
		l, ok := laneFor(t, "t-a")
		return ok && l.Busy && l.DelegationID == first.ID
	})
	time.Sleep(100 * time.Millisecond)
	if st := execStatus(t); len(st.TaskCoordinators) != 1 || st.Pending != 1 || len(h.deliveredBy(second.ID)) != 0 {
		t.Fatalf("a second ask on the same task did not wait: %+v, delivered to %v", st, h.deliveredBy(second.ID))
	}
	parkDelegation(t, first.ID)
	h.releaseHold("a1")
	execEventually(t, "the second ask runs once the first ends", func() bool { return len(h.deliveredBy(second.ID)) == 1 })
	p1, p2 := h.deliveredBy(first.ID)[0], h.deliveredBy(second.ID)[0]
	if p1 == p2 || p2 == mainPID {
		t.Fatalf("first in pid %d, second in %d, main %d: want a fresh task coordinator", p1, p2, mainPID)
	}
	// The second ends its turn without a reply: the main pi hears of it as
	// open work, by reference, not as a second delivery.
	execEventually(t, "the unreported delegation is handed to the main pi", func() bool {
		n := recoveryNotices(h, mainPID)
		return len(n) == 1 && strings.Contains(n[0], second.ID+" (bead t-a)") && len(lanesNow(t)) == 0 && !execStatus(t).Busy
	})
	if n := len(h.deliveredBy(second.ID)); n != 1 {
		t.Fatalf("second delivered %d times", n)
	}
}

// laneInboxFixture is a ReadInbox whose items a test changes.
type laneInboxFixture struct {
	mu    sync.Mutex
	items []InboxItem
}

func (f *laneInboxFixture) add(it InboxItem) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = append(f.items, it)
}

func (f *laneInboxFixture) read() ([]InboxItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.items), nil
}

func inboxAt(s int) (time.Time, string) {
	at := time.Date(2026, 12, 16, 15, 0, s, 0, time.UTC)
	return at, fmt.Sprintf("%019d", at.UnixNano())
}

func TestExecTaskCoordinatorGetsItsTasksInbox(t *testing.T) {
	h := laneHarness(t, 1)
	inbox := &laneInboxFixture{}
	h.opts.ReadInbox = inbox.read
	h.start()
	mainPID := execStatus(t).ChildPID
	d := mustCreateDelegation(t, DelegationRequest{Goal: "merge task a HOLD-a", Bead: "t-a"})
	mustEnqueue(t, d)
	execEventually(t, "the task coordinator runs", func() bool { l, ok := laneFor(t, "t-a"); return ok && l.Busy })
	lanePID := h.deliveredBy(d.ID)[0]
	mainInbox := func() []string {
		var out []string
		for _, p := range h.messagesTo(mainPID, "prompt") {
			if strings.HasPrefix(p, coordinatorExecInboxTag) {
				out = append(out, p)
			}
		}
		return out
	}

	// An update about the task alone goes to its task coordinator; the main
	// pi is not woken, and the cursor still moves on.
	at0, cur0 := inboxAt(0)
	inbox.add(InboxItem{Event: Event{Bead: "t-a", Kind: EventNeedsYou, Summary: "which option for a?", At: at0}, File: "fa.json"})
	if _, _, err := notifyCoordinatorExecInbox(cur0); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "the update is steered into the task coordinator", func() bool {
		s := h.messagesTo(lanePID, "steer")
		return len(s) == 1 && strings.Contains(s[0], "file: fa.json") && execStatus(t).InboxThrough == cur0
	})
	if got := mainInbox(); len(got) != 0 {
		t.Fatalf("main pi woken for its task coordinator's update: %q", got)
	}

	// A mixed update: the other task's item wakes the main pi, which is told
	// who owns t-a and does not see its item.
	at1, cur1 := inboxAt(1)
	inbox.add(InboxItem{Event: Event{Bead: "t-other", Kind: EventNeedsYou, Summary: "unrelated question", At: at1}, File: "fo.json"})
	if _, _, err := notifyCoordinatorExecInbox(cur1); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "the main pi gets the other item", func() bool {
		return len(mainInbox()) == 1 && execStatus(t).InboxThrough == cur1 && !execStatus(t).Busy
	})
	w := mainInbox()[0]
	if !strings.Contains(w, "file: fo.json") || strings.Contains(w, "fa.json") || !strings.Contains(w, "Task coordinators own t-a ("+d.ID+")") {
		t.Fatalf("main pi wake:\n%s", w)
	}
	parkDelegation(t, d.ID)
	h.releaseHold("a")
	execEventually(t, "the task coordinator ends", func() bool { return len(lanesNow(t)) == 0 })
	time.Sleep(100 * time.Millisecond)
	if got := mainInbox(); len(got) != 1 {
		t.Fatalf("main pi inbox prompts = %q; the steered item came back", got)
	}
}

func TestExecTaskCoordinatorUnusedSteerGoesToMain(t *testing.T) {
	h := laneHarness(t, 1, "QM_FAKE_PI_STRAND_STEER=1")
	inbox := &laneInboxFixture{}
	h.opts.ReadInbox = inbox.read
	h.start()
	mainPID := execStatus(t).ChildPID
	d := mustCreateDelegation(t, DelegationRequest{Goal: "merge task a HOLD-a", Bead: "t-a"})
	mustEnqueue(t, d)
	execEventually(t, "the task coordinator runs", func() bool { l, ok := laneFor(t, "t-a"); return ok && l.Busy })
	at0, cur0 := inboxAt(0)
	inbox.add(InboxItem{Event: Event{Bead: "t-a", Kind: EventNeedsYou, Summary: "which option for a?", At: at0}, File: "fa.json"})
	if _, _, err := notifyCoordinatorExecInbox(cur0); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "steered", func() bool { return len(h.messagesTo(h.deliveredBy(d.ID)[0], "steer")) == 1 })
	parkDelegation(t, d.ID)
	h.releaseHold("a")
	execEventually(t, "the unused item reaches the main pi", func() bool {
		for _, p := range h.messagesTo(mainPID, "prompt") {
			if strings.HasPrefix(p, coordinatorExecInboxTag) && strings.Contains(p, "file: fa.json") {
				return len(lanesNow(t)) == 0 && !execStatus(t).Busy
			}
		}
		return false
	})
}

func TestExecTaskCoordinatorCrashHandsBackWithoutReplay(t *testing.T) {
	h := laneHarness(t, 1)
	h.start()
	mainPID := execStatus(t).ChildPID
	d := mustCreateDelegation(t, DelegationRequest{Goal: "CRASH-AFTER the task coordinator saves it", Bead: "t-a"})
	mustEnqueue(t, d)
	execEventually(t, "the main pi hears of the crashed task coordinator's delegation", func() bool {
		n := recoveryNotices(h, mainPID)
		r, _ := loadCoordinatorExecReceipt(d.ID)
		return len(n) == 1 && strings.Contains(n[0], d.ID+" (bead t-a)") && r.State == execReceiptAccepted && r.Disposition == "recovered" &&
			r.Applied && delegationState(t, d.ID) == DelegationRunning && len(lanesNow(t)) == 0 && !execStatus(t).Busy
	})
	if by := h.deliveredBy(d.ID); len(by) != 1 || by[0] == mainPID {
		t.Fatalf("delivered to %v (main %d), want once to the task coordinator", by, mainPID)
	}
	if st := execStatus(t); !st.Alive || st.ChildPID != mainPID {
		t.Fatalf("the supervisor or main pi went down with the task coordinator: %+v", st)
	}
	if _, err := os.Stat(coordinatorExecTaskLeasePath("t-a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lease left behind: %v", err)
	}
}

func TestExecTaskCoordinatorRestartRecoversWithoutReplay(t *testing.T) {
	h := laneHarness(t, 1)
	run := h.start()
	running := mustCreateDelegation(t, DelegationRequest{Goal: "long task a HOLD-a", Bead: "t-a"})
	waiting := mustCreateDelegation(t, DelegationRequest{Goal: "task b waits for the lane", Bead: "t-b"})
	mustEnqueue(t, running)
	mustEnqueue(t, waiting)
	execEventually(t, "a runs, b waits at the cap", func() bool {
		l, ok := laneFor(t, "t-a")
		return ok && l.Busy && execStatus(t).Pending == 1
	})
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "stop"}); err != nil {
		t.Fatal(err)
	}
	// The stopping supervisor waits for the task coordinator's turn.
	time.Sleep(100 * time.Millisecond)
	select {
	case <-run.done:
		t.Fatal("the supervisor stopped mid-turn of a task coordinator")
	default:
	}
	h.releaseHold("a")
	if err := run.wait(t); err != nil {
		t.Fatalf("serve after stop = %v", err)
	}
	if _, err := os.Stat(coordinatorExecTaskLeasePath("t-a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lease after a clean stop: %v", err)
	}
	if r, _ := loadCoordinatorExecReceipt(waiting.ID); r.State != execReceiptPending {
		t.Fatalf("waiting receipt = %+v, want pending", r)
	}

	h.start()
	mainPID := execStatus(t).ChildPID
	execEventually(t, "the open delegation is announced and the waiting one runs once", func() bool {
		n := recoveryNotices(h, mainPID)
		return len(n) >= 1 && strings.Contains(n[0], running.ID+" (bead t-a)") && len(h.deliveredBy(waiting.ID)) == 1
	})
	if n := len(h.deliveredBy(running.ID)); n != 1 {
		t.Fatalf("running delegation delivered %d times across the restart", n)
	}
	if by := h.deliveredBy(waiting.ID); by[0] == mainPID {
		t.Fatal("after restart the waiting delegation went to the main pi, not a task coordinator")
	}
}

func TestExecTaskCoordinatorLeaseBlocksStart(t *testing.T) {
	h := laneHarness(t, 1)
	if err := saveTaskLease(execTaskLease{Task: "t-a", DelegationID: "dlg-000000000001", PID: os.Getpid(), PIDStart: processStartTime(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	if err := serveCoordinatorExec(context.Background(), h.opts); !errors.Is(err, errCoordinatorExecRunning) || !strings.Contains(err.Error(), "t-a") {
		t.Fatalf("serve with a live task coordinator = %v", err)
	}
	if err := removeTaskLease("t-a"); err != nil {
		t.Fatal(err)
	}
	if err := saveTaskLease(execTaskLease{Task: "t-b", DelegationID: "dlg-000000000002", PID: deadPID(t)}); err != nil {
		t.Fatal(err)
	}
	h.start()
	if _, err := os.Stat(coordinatorExecTaskLeasePath("t-b")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a dead task coordinator's lease survived a start: %v", err)
	}
}

func TestExecTaskCoordinatorsOffKeepsOneSession(t *testing.T) {
	h := newExecHarness(t)
	h.start()
	mainPID := execStatus(t).ChildPID
	a := mustCreateDelegation(t, DelegationRequest{Goal: "task a", Bead: "t-a"})
	b := mustCreateDelegation(t, DelegationRequest{Goal: "task b", Bead: "t-b"})
	mustEnqueue(t, a)
	mustEnqueue(t, b)
	execEventually(t, "both run in the main pi", func() bool {
		return slices.Equal(h.deliveredBy(a.ID), []int{mainPID}) && slices.Equal(h.deliveredBy(b.ID), []int{mainPID}) && !execStatus(t).Busy
	})
	if n := len(h.launches()); n != 1 {
		t.Fatalf("pi started %d times with task coordinators off", n)
	}
}

func TestExecTaskCoordinatorsInLayerStatus(t *testing.T) {
	cfg := defaultConfig()
	cfg.CoordinatorAgent = "pi"
	cfg.DelegatedConfig.ExecBackend = rpcBackend
	st := coordinatorExecStatus{Alive: true, Phase: execPhaseIdle, PID: 42, TaskCoordinators: []execLaneStatus{
		{Task: "t-a", DelegationID: "dlg-000000000001"}, {Task: "t-b", DelegationID: "dlg-000000000002"},
	}}
	x := layer2LayerStatus(cfg, nil, func() (coordinatorExecStatus, error) { return st, nil })
	if len(x.TaskCoordinators) != 2 || !strings.Contains(x.line(), "2 task coordinators (t-a, t-b)") {
		t.Fatalf("layer status = %+v, line %q", x, x.line())
	}
}

func TestExecTaskCoordinatorUnusedSteerSurvivesStop(t *testing.T) {
	h := laneHarness(t, 1, "QM_FAKE_PI_STRAND_STEER=1")
	inbox := &laneInboxFixture{}
	h.opts.ReadInbox = inbox.read
	run := h.start()
	d := mustCreateDelegation(t, DelegationRequest{Goal: "merge task a HOLD-a", Bead: "t-a"})
	mustEnqueue(t, d)
	execEventually(t, "the task coordinator runs", func() bool { l, ok := laneFor(t, "t-a"); return ok && l.Busy })
	at0, cur0 := inboxAt(0)
	inbox.add(InboxItem{Event: Event{Bead: "t-a", Kind: EventNeedsYou, Summary: "which option for a?", At: at0}, File: "fa.json"})
	if _, _, err := notifyCoordinatorExecInbox(cur0); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "steered and the cursor acknowledged", func() bool {
		return len(h.messagesTo(h.deliveredBy(d.ID)[0], "steer")) == 1 && execStatus(t).InboxThrough == cur0
	})
	parkDelegation(t, d.ID)
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "stop"}); err != nil {
		t.Fatal(err)
	}
	h.releaseHold("a")
	if err := run.wait(t); err != nil {
		t.Fatalf("serve after stop = %v", err)
	}
	if m, _ := loadCoordinatorExecMeta(); m.InboxThrough >= cur0 || m.InboxPending < cur0 {
		t.Fatalf("cursor after stop: through %s pending %s, want rewound before %s", m.InboxThrough, m.InboxPending, cur0)
	}
	h.start()
	mainPID := execStatus(t).ChildPID
	execEventually(t, "the main pi gets the unused item after restart", func() bool {
		for _, p := range h.messagesTo(mainPID, "prompt") {
			if strings.HasPrefix(p, coordinatorExecInboxTag) && strings.Contains(p, "file: fa.json") {
				return execStatus(t).InboxThrough == cur0
			}
		}
		return false
	})
}

func TestExecTaskCoordinatorResumesParkedDelegation(t *testing.T) {
	prev := resumeCooldown
	resumeCooldown = 0
	t.Cleanup(func() { resumeCooldown = prev })
	h := laneHarness(t, 1)
	h.opts.ResumeParked = true
	inbox := &laneInboxFixture{}
	h.opts.ReadInbox = inbox.read
	h.start()
	mainPID := execStatus(t).ChildPID
	mainInbox := func() []string {
		var out []string
		for _, p := range h.messagesTo(mainPID, "prompt") {
			if strings.HasPrefix(p, coordinatorExecInboxTag) {
				out = append(out, p)
			}
		}
		return out
	}

	d := mustCreateDelegation(t, DelegationRequest{Goal: "merge task a HOLD-a", Bead: "t-a"})
	mustEnqueue(t, d)
	execEventually(t, "the task coordinator runs", func() bool { l, ok := laneFor(t, "t-a"); return ok && l.Busy })
	first := h.deliveredBy(d.ID)[0]
	parkDelegation(t, d.ID)
	h.releaseHold("a")
	execEventually(t, "the task coordinator ends with the delegation parked", func() bool { return len(lanesNow(t)) == 0 })

	// An update about the parked task resumes it in a new task coordinator,
	// with the checkpoint and the item; the other task's item goes to the
	// main pi, which is told who owns t-a.
	at0, cur0 := inboxAt(0)
	inbox.add(InboxItem{Event: Event{Bead: "t-a", Kind: EventFinished, Summary: "worker on a finished", At: at0}, File: "fa.json"})
	inbox.add(InboxItem{Event: Event{Bead: "t-other", Kind: EventNeedsYou, Summary: "unrelated question", At: at0}, File: "fo.json"})
	if _, _, err := notifyCoordinatorExecInbox(cur0); err != nil {
		t.Fatal(err)
	}
	var resumed []string
	execEventually(t, "a task coordinator resumes t-a", func() bool {
		for _, r := range h.records() {
			m, _ := r["message"].(string)
			if pid, _ := r["pid"].(float64); r["type"] == "prompt" && strings.HasPrefix(m, coordinatorExecResumeTag) {
				if int(pid) == mainPID || int(pid) == first {
					t.Fatalf("resume prompt went to pid %d (main %d, first lane %d)", int(pid), mainPID, first)
				}
				resumed = append(resumed, m)
			}
		}
		return len(resumed) == 1
	})
	p := resumed[0]
	for _, want := range []string{`"delegation_id":"` + d.ID + `"`, "task coordinator for t-a", "merge task a", "Checkpoint when it parked", "checkpoint: waiting on a worker", "file: fa.json", "leave it parked: no reply"} {
		if !strings.Contains(p, want) {
			t.Fatalf("resume prompt lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "fo.json") {
		t.Fatalf("resume prompt carries another task's item:\n%s", p)
	}
	execEventually(t, "the main pi gets only the other item", func() bool {
		w := mainInbox()
		return len(w) == 1 && strings.Contains(w[0], "file: fo.json") && !strings.Contains(w[0], "fa.json") && execStatus(t).InboxThrough == cur0
	})
	execEventually(t, "the resumed task coordinator ends", func() bool { return len(lanesNow(t)) == 0 && !execStatus(t).Busy })
	if n := len(h.deliveredBy(d.ID)); n != 1 {
		t.Fatalf("delegation delivered %d times; a resume is not a delivery", n)
	}
	if n := recoveryNotices(h, mainPID); len(n) != 0 {
		t.Fatalf("a delegation left parked was handed back: %q", n)
	}
	runs, err := readTaskCoordinatorRuns(time.Time{})
	if err != nil || len(runs) != 2 || runs[0].Resumed || !runs[1].Resumed || runs[1].WaitingSince != at0 {
		t.Fatalf("recorded runs = %+v, %v; want the delivery, then the resume", runs, err)
	}
	for _, r := range runs {
		if r.Task != "t-a" || r.DelegationID != d.ID || r.Outcome != DelegationParked || r.HandedBack || r.StartedAt.IsZero() || r.EndedAt.Before(r.StartedAt) {
			t.Fatalf("run = %+v", r)
		}
	}

	// Within the cooldown after a lane closes, items go to the main pi.
	resumeCooldown = time.Hour
	at1, cur1 := inboxAt(1)
	inbox.add(InboxItem{Event: Event{Bead: "t-a", Kind: EventMerged, Summary: "a merged", At: at1}, File: "fa2.json"})
	if _, _, err := notifyCoordinatorExecInbox(cur1); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "the main pi gets the item in the cooldown", func() bool {
		w := mainInbox()
		return len(w) == 2 && strings.Contains(w[1], "file: fa2.json") && execStatus(t).InboxThrough == cur1
	})
	if len(resumed) != 1 || len(lanesNow(t)) != 0 {
		t.Fatalf("resumed again within the cooldown: lanes %+v", lanesNow(t))
	}
}

func TestExecTaskCoordinatorResumeOffLeavesParkedToMain(t *testing.T) {
	h := laneHarness(t, 1)
	inbox := &laneInboxFixture{}
	h.opts.ReadInbox = inbox.read
	h.start()
	mainPID := execStatus(t).ChildPID
	d := mustCreateDelegation(t, DelegationRequest{Goal: "merge task a HOLD-a", Bead: "t-a"})
	mustEnqueue(t, d)
	execEventually(t, "the task coordinator runs", func() bool { l, ok := laneFor(t, "t-a"); return ok && l.Busy })
	parkDelegation(t, d.ID)
	h.releaseHold("a")
	execEventually(t, "the task coordinator ends", func() bool { return len(lanesNow(t)) == 0 })
	at0, cur0 := inboxAt(0)
	inbox.add(InboxItem{Event: Event{Bead: "t-a", Kind: EventFinished, Summary: "worker on a finished", At: at0}, File: "fa.json"})
	if _, _, err := notifyCoordinatorExecInbox(cur0); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "the main pi gets the item", func() bool {
		for _, p := range h.messagesTo(mainPID, "prompt") {
			if strings.HasPrefix(p, coordinatorExecInboxTag) && strings.Contains(p, "file: fa.json") {
				return true
			}
		}
		return false
	})
	if len(lanesNow(t)) != 0 {
		t.Fatalf("resumed with resume off: %+v", lanesNow(t))
	}
}

func TestExecTaskCoordinatorsSerializeOnSharedResources(t *testing.T) {
	h := laneHarness(t, 3)
	res := map[string][]string{"t-a": {"lock:deploy-api"}, "t-b": {"lock:deploy-api", "rollout-target:prod"}, "t-c": {"rollout-target:staging"}}
	h.opts.TaskResources = func(task string) ([]string, error) { return res[task], nil }
	h.start()
	a := mustCreateDelegation(t, DelegationRequest{Goal: "deploy a HOLD-a", Bead: "t-a"})
	b := mustCreateDelegation(t, DelegationRequest{Goal: "deploy b HOLD-b", Bead: "t-b"})
	c := mustCreateDelegation(t, DelegationRequest{Goal: "deploy c HOLD-c", Bead: "t-c"})
	for _, d := range []Delegation{a, b, c} {
		mustEnqueue(t, d)
	}
	// a and c share nothing and run at once; b shares a's lock and waits,
	// though the cap has room.
	execEventually(t, "a and c run", func() bool {
		la, okA := laneFor(t, "t-a")
		lc, okC := laneFor(t, "t-c")
		return okA && okC && la.Busy && lc.Busy
	})
	time.Sleep(100 * time.Millisecond)
	if _, ok := laneFor(t, "t-b"); ok || len(h.deliveredBy(b.ID)) != 0 || execStatus(t).Pending != 1 {
		t.Fatalf("b started beside a, which holds the same lock: %+v", lanesNow(t))
	}
	if la, _ := laneFor(t, "t-a"); !slices.Equal(la.Resources, []string{"lock:deploy-api"}) {
		t.Fatalf("t-a status resources = %q", la.Resources)
	}
	// c ending does not free b; a ending does.
	parkDelegation(t, c.ID)
	h.releaseHold("c")
	execEventually(t, "c ends", func() bool { _, ok := laneFor(t, "t-c"); return !ok })
	time.Sleep(100 * time.Millisecond)
	if _, ok := laneFor(t, "t-b"); ok {
		t.Fatal("b started while a still holds the lock")
	}
	parkDelegation(t, a.ID)
	h.releaseHold("a")
	execEventually(t, "b runs once a ends", func() bool { l, ok := laneFor(t, "t-b"); return ok && l.Busy && len(h.deliveredBy(b.ID)) == 1 })
	parkDelegation(t, b.ID)
	h.releaseHold("b")
	execEventually(t, "every task coordinator ends", func() bool { return len(lanesNow(t)) == 0 })
}

func TestTaskResourcesFromLabels(t *testing.T) {
	if got := (func() []string {
		var out []string
		for name := range validBeadResourceLocks(Bead{ID: "x", Labels: []string{"lock:Deploy-API", "lock:", "rollout-target:prod", "other"}}) {
			out = append(out, name)
		}
		return out
	})(); len(got) != 1 || got[0] != "deploy-api" {
		t.Fatalf("lock names = %q", got)
	}
}

func TestExecUntaskedLanesKeepTheMainSessionARouter(t *testing.T) {
	h := laneHarness(t, 2)
	h.opts.UntaskedLanes = true
	h.start()
	mainPID := execStatus(t).ChildPID
	u := mustCreateDelegation(t, DelegationRequest{Goal: "a question with no task HOLD-u"})
	a := mustCreateDelegation(t, DelegationRequest{Goal: "ship a HOLD-a", Bead: "t-a"})
	mustEnqueue(t, u)
	mustEnqueue(t, a)
	key := untaskedLanePrefix + u.ID
	execEventually(t, "both run in task coordinators", func() bool {
		lu, okU := laneFor(t, key)
		la, okA := laneFor(t, "t-a")
		return okU && okA && lu.Busy && la.Busy
	})
	pu := h.deliveredBy(u.ID)
	if len(pu) != 1 || pu[0] == mainPID {
		t.Fatalf("untasked delegation went to %v, main pi %d: want its own task coordinator", pu, mainPID)
	}
	p := h.messagesTo(pu[0], "prompt")[0]
	if !strings.Contains(p, "short session for delegation "+u.ID+" only") || !strings.Contains(p, "It names no task") || strings.Contains(p, "Focus bead") {
		t.Fatalf("untasked lane prompt:\n%s", p)
	}
	if r, _ := loadCoordinatorExecReceipt(u.ID); r.Lane != key {
		t.Fatalf("receipt lane = %q, want %q", r.Lane, key)
	}
	// It ends unreported: the main pi hears of it by reference, as recovery.
	h.releaseHold("u")
	execEventually(t, "the open untasked delegation goes to the main pi", func() bool {
		n := recoveryNotices(h, mainPID)
		return len(n) == 1 && strings.Contains(n[0], u.ID)
	})
	if got := h.deliveredBy(u.ID); len(got) != 1 {
		t.Fatalf("untasked delegation delivered to %v", got)
	}
	parkDelegation(t, a.ID)
	h.releaseHold("a")
	execEventually(t, "every task coordinator ends", func() bool { return len(lanesNow(t)) == 0 })
}
