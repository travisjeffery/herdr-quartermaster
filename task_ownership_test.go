package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func ownershipEnv(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func TestTaskOwnershipFence(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if err := os.MkdirAll(coordinatorExecTasksDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	main := ownershipEnv(map[string]string{layerEnv: layerExec})
	laneA := ownershipEnv(map[string]string{layerEnv: layerExec, coordinatorTaskEnv: "t-a"})
	laneB := ownershipEnv(map[string]string{layerEnv: layerExec, coordinatorTaskEnv: "t-b"})
	worker := ownershipEnv(map[string]string{"QUARTERMASTER_BEAD": "t-a"})
	human := ownershipEnv(nil)

	// Nobody owns t-a yet.
	if err := taskOwnershipFence(main, "dispatch", "t-a"); err != nil {
		t.Fatalf("unowned task: %v", err)
	}
	// A running task coordinator (this test process stands in for its pi).
	pid := os.Getpid()
	if err := saveTaskLease(execTaskLease{Task: "t-a", DelegationID: "dlg-a", PID: pid, PIDStart: processStartTime(pid), StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		getenv func(string) string
		refuse bool
	}{
		{"main coordinator", main, true},
		{"another task coordinator", laneB, true},
		{"the owner", laneA, false},
		{"a worker", worker, false},
		{"the operator", human, false},
	} {
		for _, what := range []string{"dispatch", "tell", "close"} {
			err := taskOwnershipFence(c.getenv, what, "t-a")
			if c.refuse != errors.Is(err, errTaskOwned) {
				t.Fatalf("%s %s on t-a: %v, want refused %v", c.name, what, err, c.refuse)
			}
		}
		err := delegationOwnershipFence(c.getenv, "coordinator reply", "dlg-a")
		if c.refuse != errors.Is(err, errTaskOwned) {
			t.Fatalf("%s reply to dlg-a: %v, want refused %v", c.name, err, c.refuse)
		}
	}
	err := taskOwnershipFence(laneB, "tell", "t-a")
	if !strings.Contains(err.Error(), "refused for the task coordinator for t-b") || !strings.Contains(err.Error(), "delegation dlg-a") {
		t.Fatalf("refusal: %v", err)
	}
	if err := taskOwnershipFence(main, "dispatch", "t-other"); err != nil {
		t.Fatalf("another task: %v", err)
	}
	if err := delegationOwnershipFence(main, "coordinator reply", "dlg-other"); err != nil {
		t.Fatalf("another delegation: %v", err)
	}

	// A lease whose pi is gone owns nothing.
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	if err := saveTaskLease(execTaskLease{Task: "t-a", DelegationID: "dlg-a", PID: gone.Process.Pid, PIDStart: "1", StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := taskOwnershipFence(main, "dispatch", "t-a"); err != nil {
		t.Fatalf("dead owner: %v", err)
	}
	// One recorded before its pi started owns the task for a short grace.
	if err := saveTaskLease(execTaskLease{Task: "t-a", DelegationID: "dlg-a", StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := taskOwnershipFence(main, "dispatch", "t-a"); !errors.Is(err, errTaskOwned) {
		t.Fatalf("starting owner: %v", err)
	}
	if err := saveTaskLease(execTaskLease{Task: "t-a", DelegationID: "dlg-a", StartedAt: time.Now().UTC().Add(-taskLeaseStartGrace - time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := taskOwnershipFence(main, "dispatch", "t-a"); err != nil {
		t.Fatalf("owner that never started: %v", err)
	}
}

func TestCoordinatorReplyRefusedOnAnotherTaskCoordinatorsDelegation(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	d := mustCreateDelegation(t, DelegationRequest{Goal: "ship a", Task: "t-a"})
	pid := os.Getpid()
	if err := saveTaskLease(execTaskLease{Task: "t-a", DelegationID: d.ID, PID: pid, PIDStart: processStartTime(pid), StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	env := coordinatorCLIEnv{getenv: ownershipEnv(map[string]string{layerEnv: layerExec}), now: time.Now}
	err := coordinatorSubCmd(Config{}, env, []string{"reply", d.ID, "--status", "done", "--summary", "shipped"}, io.Discard)
	if !errors.Is(err, errTaskOwned) {
		t.Fatalf("main coordinator reply = %v, want refused", err)
	}
	if got, _ := GetDelegation(d.ID); got.Terminal {
		t.Fatalf("refused reply still finished the delegation: %+v", got)
	}
}
