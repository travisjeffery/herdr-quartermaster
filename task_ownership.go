package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Task ownership: while a task coordinator runs, it owns its task. The
// supervisor records that in the lane's lease, <exec>/tasks/<hash>.json
// (coordinator_lanes.go). taskOwnershipFence refuses a Layer 2 caller that
// is not that task coordinator when it dispatches, tells, closes or replies
// on the task, so the main coordinator session and other task coordinators
// leave it alone. Workers, the desk and the operator are not fenced.
//
// The lease is a local file, not a Postgres row: the supervisor and every
// coordinator command run on one machine, so the file is authoritative
// there (docs/design/coordinator-per-task.md).

var errTaskOwned = errors.New("a task coordinator owns this task")

// coordinatorTaskEnv names the task a task coordinator's pi owns.
const coordinatorTaskEnv = "QUARTERMASTER_COORDINATOR_TASK"

// taskLeaseStartGrace is how long a lease recorded before its pi started
// counts as live.
const taskLeaseStartGrace = 2 * time.Minute

// liveTaskLease reports whether l's task coordinator is still running.
func liveTaskLease(l execTaskLease, now time.Time) bool {
	if l.PID > 0 {
		return sameProcess(l.PID, l.PIDStart)
	}
	return !l.StartedAt.IsZero() && now.Sub(l.StartedAt) < taskLeaseStartGrace
}

// readTaskLeases reads every lease file, skipping unreadable ones.
func readTaskLeases() []execTaskLease {
	entries, err := os.ReadDir(coordinatorExecTasksDir())
	if err != nil {
		return nil
	}
	var out []execTaskLease
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(coordinatorExecTasksDir(), e.Name()))
		if err != nil {
			continue
		}
		var l execTaskLease
		if json.Unmarshal(b, &l) == nil && l.Task != "" {
			out = append(out, l)
		}
	}
	return out
}

// taskOwner is the live lease on task, if any.
func taskOwner(task string, now time.Time) (execTaskLease, bool) {
	var l execTaskLease
	if rpcLoad(coordinatorExecTaskLeasePath(task), &l) != nil || l.Task != task || !liveTaskLease(l, now) {
		return execTaskLease{}, false
	}
	return l, true
}

// delegationOwner is the live lease whose task coordinator holds
// delegation id, if any.
func delegationOwner(id string, now time.Time) (execTaskLease, bool) {
	for _, l := range readTaskLeases() {
		if l.DelegationID == id && liveTaskLease(l, now) {
			return l, true
		}
	}
	return execTaskLease{}, false
}

// taskOwnershipFence refuses what (a command, for the message) on task
// when a task coordinator other than the caller owns it.
func taskOwnershipFence(getenv func(string) string, what, task string) error {
	if task == "" || !layer2Caller(getenv) {
		return nil
	}
	l, ok := taskOwner(task, time.Now())
	if !ok || strings.TrimSpace(getenv(coordinatorTaskEnv)) == l.Task {
		return nil
	}
	return ownedRefusal(getenv, what, l)
}

// delegationOwnershipFence is taskOwnershipFence for a command that names
// a delegation.
func delegationOwnershipFence(getenv func(string) string, what, id string) error {
	if id == "" || !layer2Caller(getenv) {
		return nil
	}
	l, ok := delegationOwner(id, time.Now())
	if !ok || strings.TrimSpace(getenv(coordinatorTaskEnv)) == l.Task {
		return nil
	}
	return ownedRefusal(getenv, what, l)
}

func ownedRefusal(getenv func(string) string, what string, l execTaskLease) error {
	who := "the main coordinator"
	if own := strings.TrimSpace(getenv(coordinatorTaskEnv)); own != "" {
		who = "the task coordinator for " + own
	}
	return fmt.Errorf("%w: `quartermaster %s` refused for %s: the task coordinator for %s (delegation %s, since %s) owns it, and inbox updates about it go there. Leave the task to it; it ends when its turn does (`quartermaster coordinator status --json` lists exec.task_coordinators)",
		errTaskOwned, what, who, l.Task, l.DelegationID, l.StartedAt.UTC().Format("15:04Z"))
}
