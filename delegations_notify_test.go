package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// A finished delegation's desk result is recorded exactly once, whichever
// process finishes it and wherever that process dies.

// pendingResults lists the pending desk results for a delegation.
func pendingResults(t *testing.T, id string) []DeskEventItem {
	t.Helper()
	items, err := readDeskEvents()
	if err != nil {
		t.Fatal(err)
	}
	var out []DeskEventItem
	for _, it := range items {
		if deskDelegationResult(it.Kind) && it.DelegationID == id {
			out = append(out, it)
		}
	}
	return out
}

// TestDelegationReplyCrashHelper is a replying process (`coordinator reply`
// or quartermaster-exec) that dies at QM_DLG_CRASH: in its terminal hook
// before it writes anything (after_terminal: the terminal state is durable,
// nothing else), or once the hook wrote the desk result, before the
// notified marker (after_hook).
func TestDelegationReplyCrashHelper(t *testing.T) {
	point := os.Getenv("QM_DLG_CRASH")
	if point == "" {
		t.Skip("run by TestDelegationResultSurvivesReplyCrash")
	}
	// TestMain clears the state dir variables; the parent's comes separately.
	t.Setenv("QUARTERMASTER_STATE_DIR", os.Getenv("QM_DLG_CRASH_STATE"))
	_, err := ReplyDelegation(os.Getenv("QM_DLG_CRASH_ID"), DelegationReply{State: DelegationDone, Summary: "shipped", Beads: []string{"b-1"}, By: "coordinator"}, time.Time{}, func(d Delegation) error {
		if point == "after_hook" {
			if _, _, err := emitDeskDelegationEvent(d, time.Time{}); err != nil {
				t.Fatal(err)
			}
		}
		os.Exit(3)
		return nil
	})
	t.Fatalf("the hook should have exited the process: %v", err)
}

// crashReply runs a real replying process on id and lets it die at point.
func crashReply(t *testing.T, id, point string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDelegationReplyCrashHelper$")
	cmd.Env = append(os.Environ(), "QM_DLG_CRASH="+point, "QM_DLG_CRASH_STATE="+stateDir(), "QM_DLG_CRASH_ID="+id)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("helper: %v\n%s", err, out)
	}
}

func TestDelegationResultSurvivesReplyCrash(t *testing.T) {
	for point, before := range map[string]int{"after_terminal": 0, "after_hook": 1} {
		t.Run(point, func(t *testing.T) {
			delegationStateDir(t)
			d := mustCreateDelegation(t, DelegationRequest{Goal: "ship it", Bead: "b-1"})
			crashReply(t, d.ID, point)
			got, err := GetDelegation(d.ID)
			if err != nil || !got.Terminal || got.State != DelegationDone || got.Notified {
				t.Fatalf("after the crash: %+v, %v; want done and not notified", got, err)
			}
			if n := len(pendingResults(t, d.ID)); n != before {
				t.Fatalf("after the crash: %d desk results, want %d", n, before)
			}
			// The ticker's passes record it once, however many run.
			for range 3 {
				if _, err := notifyDelegationResults(t0); err != nil {
					t.Fatal(err)
				}
			}
			results := pendingResults(t, d.ID)
			if len(results) != 1 {
				t.Fatalf("%d desk results after the ticker's passes, want 1: %+v", len(results), results)
			}
			r := results[0]
			if r.Kind != DeskDelegationDone || r.Summary != "shipped" || r.Bead != "b-1" || r.Question != "ship it" {
				t.Fatalf("result = %+v", r)
			}
			// Named for the delegation and its outcome.
			if want := fmt.Sprintf("%d-%s-%s.json", r.At.UnixNano(), d.ID, DeskDelegationDone); r.File != want {
				t.Fatalf("result named %s, want %s", r.File, want)
			}
			if got, _ := GetDelegation(d.ID); !got.Notified {
				t.Fatalf("not notified after the ticker's pass: %+v", got)
			}
			// A retried reply records nothing more.
			again, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "shipped"}, time.Time{}, func(fd Delegation) error {
				_, _, err := emitDeskDelegationEvent(fd, time.Time{})
				return err
			})
			if err != nil || !again.Deduped || len(pendingResults(t, d.ID)) != 1 {
				t.Fatalf("retried reply: %+v, %v, %d results", again, err, len(pendingResults(t, d.ID)))
			}
		})
	}
}

// A hook that failed (the desk inbox unwritable, say) is retried by the
// ticker, which writes the one result; an archived result is never written
// again; and a cancel outside `coordinator reply` reaches the desk too.
func TestNotifyDelegationResults(t *testing.T) {
	delegationStateDir(t)
	failed := mustCreateDelegation(t, DelegationRequest{Goal: "hook fails"})
	if _, err := ReplyDelegation(failed.ID, DelegationReply{State: DelegationBlocked, Summary: "no access", Error: "403"}, time.Time{}, func(Delegation) error {
		return errors.New("desk inbox unwritable")
	}); err == nil || !strings.Contains(err.Error(), "the ticker retries it") {
		t.Fatalf("failed hook: %v", err)
	}
	archived := mustCreateDelegation(t, DelegationRequest{Goal: "already archived"})
	d, err := ReplyDelegation(archived.ID, DelegationReply{State: DelegationNeedsTJ, Summary: "which region?"}, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	e, wrote, err := emitDeskDelegationEvent(d, t0)
	if err != nil || !wrote {
		t.Fatalf("emit: %v, %v", wrote, err)
	}
	if _, err := deskEventsDoneFiles([]string{deskEventFileName(e)}); err != nil {
		t.Fatal(err)
	}
	canceled := mustCreateDelegation(t, DelegationRequest{Goal: "canceled elsewhere"})
	if _, err := CancelDelegation(canceled.ID, "never mind", "desk", time.Time{}); err != nil {
		t.Fatal(err)
	}
	open := mustCreateDelegation(t, DelegationRequest{Goal: "still running"})

	wrote2, err := notifyDelegationResults(t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(wrote2) != 2 {
		t.Fatalf("wrote %v; want the failed hook's and the cancel's results", wrote2)
	}
	if r := pendingResults(t, failed.ID); len(r) != 1 || r[0].Kind != DeskDelegationFailed || r[0].Reason != DelegationBlocked {
		t.Fatalf("failed hook's result = %+v", r)
	}
	if r := pendingResults(t, canceled.ID); len(r) != 1 || r[0].Reason != "canceled" {
		t.Fatalf("cancel's result = %+v", r)
	}
	if r := pendingResults(t, archived.ID); len(r) != 0 {
		t.Fatalf("an archived result was written again: %+v", r)
	}
	if r := pendingResults(t, open.ID); len(r) != 0 {
		t.Fatalf("an open delegation got a result: %+v", r)
	}
	for _, id := range []string{failed.ID, archived.ID, canceled.ID} {
		if got, _ := GetDelegation(id); !got.Notified {
			t.Errorf("%s not notified: %+v", id, got)
		}
	}
	if got, _ := GetDelegation(open.ID); got.Notified || got.Terminal {
		t.Errorf("open delegation touched: %+v", got)
	}
	if again, err := notifyDelegationResults(t0); err != nil || len(again) != 0 {
		t.Fatalf("second pass wrote %v, %v", again, err)
	}
	if _, ran, err := NotifyDelegation(open.ID, func(Delegation) error { return errors.New("must not run") }); err != nil || ran {
		t.Fatalf("NotifyDelegation on an open delegation: ran %v, %v", ran, err)
	}
}

// The ticker's sweep racing replies to the same delegation still records
// one result: both run the hook under the delegation's lock.
func TestNotifyDelegationRacesReplyOnce(t *testing.T) {
	delegationStateDir(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "race the sweep"})
	hook := func(fd Delegation) error {
		_, _, err := emitDeskDelegationEvent(fd, time.Time{})
		return err
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if i%2 == 0 {
				_, err = ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "done"}, time.Time{}, hook)
			} else {
				_, err = notifyDelegationResults(time.Time{})
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := len(pendingResults(t, d.ID)); n != 1 {
		t.Fatalf("%d results, want 1", n)
	}
	events, _ := readDelegationEvents(d.ID)
	notified := 0
	for _, e := range events {
		if e.Notified {
			notified++
		}
	}
	if notified != 1 {
		t.Fatalf("%d notified markers, want 1", notified)
	}
}

// Each delegated ticker pass records a finished delegation's missing
// result, and wakes nobody it shouldn't; direct mode leaves it alone.
func TestTickerRecordsUnnotifiedDelegationResult(t *testing.T) {
	tk, st, _ := inboxTickerFixture(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "ship it"})
	if _, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "shipped"}, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	if r := pendingResults(t, d.ID); len(r) != 0 {
		t.Fatalf("direct mode recorded %+v", r)
	}
	tk.cfg.CoordinatorMode = coordinatorModeDelegated
	for range 2 {
		if err := tk.once(st); err != nil {
			t.Fatal(err)
		}
	}
	if r := pendingResults(t, d.ID); len(r) != 1 || r[0].Kind != DeskDelegationDone {
		t.Fatalf("delegated passes recorded %+v, want one delegation_done", r)
	}
	if got, _ := GetDelegation(d.ID); !got.Notified {
		t.Fatalf("not notified: %+v", got)
	}
}
