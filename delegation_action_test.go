package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func exampleReview() delegationAction {
	return delegationAction{Action: "approve", Target: "example/sample#7", Revision: strings.Repeat("a", 40)}
}

// No credential, external command, release operation or actual review.
type fakeReviewAuthority struct {
	scope   delegationAction
	verify  func(*reviewGrant) error
	current func(*reviewGate)
	ack     func(reviewGrant) (reviewBinding, error)
	calls   atomic.Int32
}

func (f *fakeReviewAuthority) binding(id string) reviewBinding {
	return reviewBinding{ID: id, Scope: f.scope, Identity: "reviewer", Policy: "policy-v1"}
}

func (f *fakeReviewAuthority) VerifyOperatorGrant(id string) (reviewGrant, error) {
	g := reviewGrant{Binding: f.binding(id), Expires: time.Now().Add(time.Minute)}
	if f.verify != nil {
		err := f.verify(&g)
		return g, err
	}
	return g, nil
}

func (f *fakeReviewAuthority) Current(id string, _ delegationAction) (reviewGate, error) {
	g := reviewGate{Binding: f.binding(id), Allowed: true, CredentialsReady: true}
	if f.current != nil {
		f.current(&g)
	}
	return g, nil
}

func (f *fakeReviewAuthority) Approve(g reviewGrant) (reviewBinding, error) {
	f.calls.Add(1)
	if f.ack != nil {
		return f.ack(g)
	}
	return g.Binding, nil
}

func testReview(t *testing.T, key string) Delegation {
	t.Helper()
	return mustCreateDelegation(t, DelegationRequest{Goal: exampleReview().goal(), Key: key, CreatedBy: actionCreator})
}

func submitReview(key, old string) (string, error) {
	a := exampleReview()
	args := []string{"action", a.Action, a.Target, a.Revision, "--key", key}
	if old != "" {
		args = append(args, "--supersedes", old)
	}
	var out bytes.Buffer
	env := &fakeCoordinatorEnv{env: map[string]string{layerEnv: layerDesk}}
	if err := deskSubCmd(rpcDelegatedConfig(), env.cli(), args, &out); err != nil {
		return "", err
	}
	id, _, _ := strings.Cut(out.String(), " ")
	return id, validDelegationID(id)
}

func withdrawQueued(id string) error {
	_, err := CancelWorkRun(WorkCancelRequest{V: qmpVersion, TargetID: id, TargetKind: WorkCancelTargetRun, IdempotencyKey: "cancel-" + id}, WorkWriteOptions{Caller: deskWorkCaller()})
	return err
}

// Exercise the real supervisor and store, but hold the fake model behind a
// file barrier. Measure delivery, not just the socket acknowledging enqueue.
func TestDelegationActionLatency(t *testing.T) {
	h := newExecHarness(t)
	admitted, release := make(chan time.Time, 1), make(chan struct{})
	f := &fakeReviewAuthority{scope: exampleReview(), current: func(*reviewGate) { admitted <- time.Now(); <-release }}
	h.opts.Reviews = f
	h.start()
	defer h.release()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	busy := mustCreateDelegation(t, DelegationRequest{Goal: "unrelated work HOLD"})
	mustEnqueue(t, busy)
	execEventually(t, "busy coordinator", func() bool { return execStatus(t).Busy && h.deliveries(busy.ID) == 1 })

	start := time.Now()
	ordinary := mustCreateDelegation(t, DelegationRequest{Goal: "ordinary request"})
	withdraw := mustCreateDelegation(t, DelegationRequest{Goal: "withdraw ordinary request"})
	mustEnqueue(t, ordinary)
	mustEnqueue(t, withdraw)
	fast := time.Now()
	id, err := submitReview("one", "")
	if err != nil {
		t.Fatal(err)
	}
	returned := time.Since(fast)
	select {
	case at := <-admitted:
		t.Logf("Desk returned in %v; Layer 2 reached independent preflight in %v", returned, at.Sub(fast))
	case <-time.After(3 * time.Second):
		t.Fatal("action waited on busy coordinator")
	}
	a := exampleReview()
	if r, err := coordinatorExecCall(coordinatorExecRequest{Op: "enqueue_action", DelegationID: id, Action: &a}); err != nil || !r.Deduped {
		t.Fatalf("duplicate preflight: %+v, %v", r, err)
	}
	cancelAt := time.Now()
	if err := withdrawQueued(id); err != nil {
		t.Fatal(err)
	}
	t.Logf("out-of-band cancellation recorded in %v", time.Since(cancelAt))
	d, err := GetDelegation(id)
	if err != nil || !d.Canceled || !execStatus(t).Busy {
		t.Fatalf("not canceled while held: %+v, %v", d, err)
	}
	unblock()
	time.Sleep(time.Until(start.Add(150 * time.Millisecond)))
	if h.deliveries(ordinary.ID) != 0 || h.deliveries(withdraw.ID) != 0 {
		t.Fatal("ordinary queue advanced through the barrier")
	}
	h.release()
	execEventually(t, "ordinary request and withdrawal", func() bool { return h.deliveries(withdraw.ID) == 1 })
	for _, d := range []Delegation{ordinary, withdraw} {
		r, err := loadCoordinatorExecReceipt(d.ID)
		if err != nil || r.SentAt.IsZero() {
			t.Fatalf("ordinary delivery: %+v, %v", r, err)
		}
		t.Logf("%s sent after %v", d.Goal, r.SentAt.Sub(start))
	}
	if h.deliveries(id) != 0 || f.calls.Load() != 0 {
		t.Fatal("withdrawn review ran")
	}
}

func TestDelegationActionSupersedesOnce(t *testing.T) {
	h := newExecHarness(t)
	hold := mustCreateDelegation(t, DelegationRequest{Goal: "HOLD"})
	old := mustCreateDelegation(t, DelegationRequest{Goal: "superseded ordinary request"})
	a := exampleReview()
	a.Supersedes = old.ID
	f := &fakeReviewAuthority{scope: a}
	h.opts.Reviews = f
	// Let the model hold an unrelated turn before it can take the old request.
	h.start()
	defer h.release()
	execEventually(t, "busy", func() bool { return h.deliveries(hold.ID) == 1 && execStatus(t).Busy })
	id, err := submitReview("replacement", old.ID)
	if err != nil {
		t.Fatal(err)
	}
	execEventually(t, "replacement done", func() bool { return delegationState(t, id) == DelegationDone })
	if again, err := submitReview("replacement", old.ID); err != nil || again != id {
		t.Fatalf("duplicate: %q %v", again, err)
	}
	if _, err := submitReview("competitor", old.ID); err == nil {
		t.Fatal("two replacements won")
	}
	if _, err := submitReview("replacement", hold.ID); !errors.Is(err, errDelegationKeyConflict) {
		t.Fatalf("key drift: %v", err)
	}
	h.release()
	execEventually(t, "queue drained", func() bool { return execStatus(t).Pending == 0 && !execStatus(t).Busy })
	d, err := GetDelegation(old.ID)
	if err != nil || !d.Canceled || h.deliveries(old.ID) != 0 || h.deliveries(id) != 0 || f.calls.Load() != 1 {
		t.Fatalf("supersession: %+v, %v; calls=%d", d, err, f.calls.Load())
	}
}

func TestDelegationActionCommitRace(t *testing.T) {
	setupWorkWriteTestState(t)
	a := exampleReview()
	d := testReview(t, "race")
	f := &fakeReviewAuthority{scope: a, ack: func(g reviewGrant) (reviewBinding, error) {
		if withdrawQueued(d.ID) == nil {
			t.Error("cancellation claimed success after commit")
		}
		return reviewBinding{}, io.ErrUnexpectedEOF
	}}
	s := coordinatorExec{opts: coordinatorExecOptions{Reviews: f}}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if err := s.runAction(d.ID, a); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := s.runAction(d.ID, a); err != nil {
		t.Fatal(err)
	}
	got, err := GetDelegation(d.ID)
	if err != nil || got.Summary != uncertainReview || got.State != DelegationBlocked || f.calls.Load() != 1 {
		t.Fatalf("lost ACK: %+v, %v, calls=%d", got, err, f.calls.Load())
	}
}

func TestDelegationActionRefusals(t *testing.T) {
	for name, modify := range map[string]func(*fakeReviewAuthority){
		"quoted": func(f *fakeReviewAuthority) {
			f.verify = func(*reviewGrant) error { return errors.New("not operator provenance") }
		},
		"expired": func(f *fakeReviewAuthority) {
			f.verify = func(g *reviewGrant) error { g.Expires = time.Now(); return nil }
		},
		"reused": func(f *fakeReviewAuthority) {
			f.verify = func(g *reviewGrant) error { g.Binding.ID = "other"; return nil }
		},
		"release":        func(f *fakeReviewAuthority) { f.scope.Action = "merge" },
		"other-target":   func(f *fakeReviewAuthority) { f.scope.Target = "example/sample#8" },
		"other-revision": func(f *fakeReviewAuthority) { f.scope.Revision = strings.Repeat("b", 40) },
		"head-drift": func(f *fakeReviewAuthority) {
			f.current = func(g *reviewGate) { g.Binding.Scope.Revision = strings.Repeat("b", 40) }
		},
		"identity":   func(f *fakeReviewAuthority) { f.current = func(g *reviewGate) { g.Binding.Identity = "other" } },
		"policy":     func(f *fakeReviewAuthority) { f.current = func(g *reviewGate) { g.Binding.Policy = "policy-v2" } },
		"human":      func(f *fakeReviewAuthority) { f.current = func(g *reviewGate) { g.HumanOnly = true } },
		"credential": func(f *fakeReviewAuthority) { f.current = func(g *reviewGate) { g.CredentialsReady = false } },
		"denied":     func(f *fakeReviewAuthority) { f.current = func(g *reviewGate) { g.Allowed = false } },
	} {
		t.Run(name, func(t *testing.T) {
			setupWorkWriteTestState(t)
			d := testReview(t, "request")
			f := &fakeReviewAuthority{scope: exampleReview()}
			modify(f)
			s := coordinatorExec{opts: coordinatorExecOptions{Reviews: f}}
			if err := s.runAction(d.ID, exampleReview()); err != nil || delegationState(t, d.ID) != DelegationBlocked || f.calls.Load() != 0 {
				t.Fatalf("err=%v, calls=%d", err, f.calls.Load())
			}
		})
	}
}

func TestDelegationActionNoAuthorityOrReplay(t *testing.T) {
	h := newExecHarness(t)
	queued := testReview(t, "interrupted")
	started := testReview(t, "unknown")
	if _, err := ReplyDelegation(queued.ID, DelegationReply{State: DelegationDone, Summary: "approved", By: coordinatorExecActor}, time.Now(), nil); err == nil {
		t.Fatal("accepted model reply as scoped outcome")
	}
	if _, _, err := TransitionDelegationIf(started.ID, DelegationQueued, DelegationRunning, "intent", coordinatorExecActor, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.start()
	for _, d := range []Delegation{queued, started} {
		if delegationState(t, d.ID) != DelegationBlocked {
			t.Fatal("recovered as new work")
		}
	}
	if _, err := submitReview("no-grant", ""); err == nil || !strings.Contains(err.Error(), missingReviewAuthority) {
		t.Fatalf("missing blocker: %v", err)
	}
	d := testReview(t, "no-grant")
	if !d.Deduped || d.State != DelegationBlocked || d.Summary != missingReviewAuthority || len(h.prompts()) != 0 {
		t.Fatalf("no grant: %+v; prompts: %v", d, h.prompts())
	}
	a := exampleReview()
	quote := mustCreateDelegation(t, DelegationRequest{Goal: a.goal(), CreatedBy: "operator", Key: "quote"})
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "enqueue_action", DelegationID: quote.ID, Action: &a}); err == nil {
		t.Fatal("goal accepted as action")
	}
	for _, args := range [][]string{
		{"merge", a.Target, a.Revision, "--key", "x"},
		{"approve", a.Target, "short", "--key", "x"},
		{"approve", a.Target, a.Revision},
		{"approve", a.Target, a.Revision, "--key", "x", "--key", "y"},
		{"approve", a.Target, a.Revision, "--key", "x", "--supersedes", d.ID, "--supersedes", quote.ID},
		{"approve", a.Target, a.Revision, "--key", "x", "--wait"},
		{"approve", a.Target, a.Revision, "--key", "x", "--by", "operator"},
	} {
		if err := deskActionCmd(rpcDelegatedConfig(), (&fakeCoordinatorEnv{}).cli(), args, io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestDelegationActionWithdrawBeforeDispatch(t *testing.T) {
	setupWorkWriteTestState(t)
	d := testReview(t, "cancel-first")
	if err := withdrawQueued(d.ID); err != nil {
		t.Fatal(err)
	}
	f := &fakeReviewAuthority{scope: exampleReview(), verify: func(*reviewGrant) error { t.Fatal("canceled work reached verification"); return nil }}
	s := coordinatorExec{opts: coordinatorExecOptions{Reviews: f}}
	if err := s.runAction(d.ID, exampleReview()); err != nil || f.calls.Load() != 0 {
		t.Fatalf("canceled dispatch: %v", err)
	}
}

func TestDelegationActionPromptIntentFence(t *testing.T) {
	setupWorkWriteTestState(t)
	for _, cancelFirst := range []bool{true, false} {
		d := mustCreateDelegation(t, DelegationRequest{Goal: "ordinary queued work"})
		r := coordinatorExecReceipt{DelegationID: d.ID, State: execReceiptPending}
		writeExecReceipt(t, r)
		if cancelFirst {
			if err := withdrawQueued(d.ID); err != nil {
				t.Fatal(err)
			}
		}
		r.State = execReceiptIntent
		if err := publishDelegationIntent(&r); err != nil {
			t.Fatal(err)
		}
		if cancelFirst && r.State != execReceiptSkipped {
			t.Fatal("canceled during startup but delivered")
		}
		if !cancelFirst && (r.State != execReceiptIntent || withdrawQueued(d.ID) == nil) {
			t.Fatal("canceled after intent, before ACK")
		}
	}
}

// A queued delegation waiting for a task coordinator lane, tasked or (with
// untasked lanes) not, leaves the queue as soon as it is canceled, while the
// lanes are full and busy, and is never started.
func TestDelegationCancelWhileWaitingForLane(t *testing.T) {
	h := laneHarness(t, 1)
	h.opts.UntaskedLanes = true
	h.start()
	busy := mustCreateDelegation(t, DelegationRequest{Goal: "long task HOLD-a", Bead: "t-a"})
	tasked := mustCreateDelegation(t, DelegationRequest{Goal: "waits for a lane", Bead: "t-b"})
	untasked := mustCreateDelegation(t, DelegationRequest{Goal: "untasked, waits for a lane"})
	for _, d := range []Delegation{busy, tasked, untasked} {
		mustEnqueue(t, d)
	}
	execEventually(t, "the only lane is busy", func() bool {
		l, ok := laneFor(t, "t-a")
		return ok && l.Busy && execStatus(t).Pending == 2
	})
	for i, d := range []Delegation{tasked, untasked} {
		at := time.Now()
		if err := withdrawQueued(d.ID); err != nil {
			t.Fatal(err)
		}
		elapsed := time.Since(at)
		st := execStatus(t)
		if l, ok := laneFor(t, "t-a"); !ok || !l.Busy || st.Pending != 1-i {
			t.Fatalf("after canceling %s: %+v", d.ID, st)
		}
		if r, err := loadCoordinatorExecReceipt(d.ID); err != nil || r.State != execReceiptSkipped {
			t.Fatalf("receipt %+v, %v", r, err)
		}
		t.Logf("%s left the queue in %v while the lane was busy", d.Goal, elapsed)
	}
	parkDelegation(t, busy.ID)
	h.releaseHold("a")
	execEventually(t, "every lane ends", func() bool { return len(lanesNow(t)) == 0 && execStatus(t).Pending == 0 })
	time.Sleep(100 * time.Millisecond)
	for _, d := range []Delegation{tasked, untasked} {
		got, err := GetDelegation(d.ID)
		if err != nil || !got.Canceled || len(h.deliveredBy(d.ID)) != 0 {
			t.Fatalf("%s: %+v, %v, delivered to %v", d.ID, got, err, h.deliveredBy(d.ID))
		}
	}
}

// Cancellation that lands while a lane is starting the delegation (its pi
// spawned, the prompt not yet committed) wins: the lane stands down without
// prompting it. One that lands after the intent is refused.
func TestDelegationCancelRacesLaneStart(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "gate")
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h := laneHarness(t, 1, "QM_FAKE_PI_LANE_GATE="+gate)
	h.start()
	d := mustCreateDelegation(t, DelegationRequest{Goal: "starting when canceled", Bead: "t-a"})
	mustEnqueue(t, d)
	execEventually(t, "the lane is starting", func() bool {
		_, err := os.Stat(coordinatorExecTaskLeasePath("t-a"))
		_, ok := laneFor(t, "t-a")
		return err == nil && ok
	})
	if err := withdrawQueued(d.ID); err != nil {
		t.Fatalf("cancel during lane start: %v", err)
	}
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "the lane stands down", func() bool {
		_, err := os.Stat(coordinatorExecTaskLeasePath("t-a"))
		return len(lanesNow(t)) == 0 && errors.Is(err, os.ErrNotExist)
	})
	r, err := loadCoordinatorExecReceipt(d.ID)
	if err != nil || r.State != execReceiptSkipped || len(h.deliveredBy(d.ID)) != 0 {
		t.Fatalf("receipt %+v, %v; delivered to %v", r, err, h.deliveredBy(d.ID))
	}

	// A second delegation on the task now gets a lane and is prompted;
	// canceling it then is refused.
	next := mustCreateDelegation(t, DelegationRequest{Goal: "runs HOLD-n", Bead: "t-a"})
	mustEnqueue(t, next)
	execEventually(t, "the next delegation is delivered", func() bool { return len(h.deliveredBy(next.ID)) == 1 })
	if err := withdrawQueued(next.ID); err == nil {
		t.Fatal("canceled a delegation a lane already prompted")
	}
	parkDelegation(t, next.ID)
	h.releaseHold("n")
	execEventually(t, "lanes end", func() bool { return len(lanesNow(t)) == 0 })
}

// Concurrent cancellation and delivery intent: exactly one wins, every time.
func TestDelegationCancelIntentFenceConcurrent(t *testing.T) {
	setupWorkWriteTestState(t)
	canceled, delivered := 0, 0
	for i := range 40 {
		d := mustCreateDelegation(t, DelegationRequest{Goal: "contended queued work", Bead: "t-x"})
		writeExecReceipt(t, coordinatorExecReceipt{DelegationID: d.ID, State: execReceiptPending})
		r := coordinatorExecReceipt{DelegationID: d.ID, State: execReceiptIntent}
		var cancelErr, intentErr error
		var wg sync.WaitGroup
		wg.Go(func() { cancelErr = withdrawQueued(d.ID) })
		wg.Go(func() {
			// Spread the intent across the cancellation's own work so both
			// orders occur.
			time.Sleep(time.Duration(i%10) * 150 * time.Microsecond)
			intentErr = publishDelegationIntent(&r)
		})
		wg.Wait()
		if intentErr != nil {
			t.Fatal(intentErr)
		}
		got, err := GetDelegation(d.ID)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case cancelErr == nil && got.Canceled && r.State == execReceiptSkipped:
			canceled++
		case cancelErr != nil && !got.Canceled && r.State == execReceiptIntent:
			delivered++
		default:
			t.Fatalf("both or neither won: cancel=%v canceled=%v receipt=%s", cancelErr, got.Canceled, r.State)
		}
	}
	t.Logf("cancellation won %d, delivery %d", canceled, delivered)
}
