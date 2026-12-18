package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"syscall"
	"time"
)

// Per-task locks between desk lanes.
//
// The desk daemon runs its main lane and its parallel lanes
// (desk_daemon_lanes.go) side by side, each pi with QM_DESK_LANE naming its
// lane. While that is set, a quartermaster command that changes a task
// (registeredCommand.LockTasks) holds an exclusive flock on
// <state>/desk/locks/<task>.lock for as long as it runs, so two lanes never
// change one task at once. A command that cannot take its lock within
// deskTaskLockWait fails with an error saying to retry. Without
// QM_DESK_LANE nothing is locked: workers, the operator and the ticker run
// as before. Once a command holds its locks it drops QM_DESK_LANE from its
// own environment, so a quartermaster command or worker it starts is not
// taken for the lane and never waits on the locks its parent holds.

var (
	// deskTaskLockWait is how long a command waits for a task another lane
	// is changing; tests shorten it.
	deskTaskLockWait = 30 * time.Second
	deskTaskLockPoll = 50 * time.Millisecond
)

var deskTaskLockNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func deskTaskLocksDir() string { return filepath.Join(deskStateDir(), "locks") }

// deskTaskLockPath is a task's lock file; an ID unfit for a file name is
// named by its digest.
func deskTaskLockPath(id string) string {
	name := id
	if !deskTaskLockNameRE.MatchString(id) || name == "." || name == ".." {
		name = "sha256-" + sha256Hex([]byte(id))[:32]
	}
	return filepath.Join(deskTaskLocksDir(), name+".lock")
}

// errDeskTaskLocked is the error for a task another lane is changing.
func errDeskTaskLocked(id string) error {
	return fmt.Errorf("task %s is being changed by another desk lane; retry after it finishes", id)
}

// lockDeskTasks takes the lock of every task in ids, in sorted order so two
// commands locking the same tasks cannot deadlock, waiting up to wait for
// each. The returned func releases them all.
func lockDeskTasks(lane string, ids []string, wait time.Duration) (func(), error) {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	ids = slices.DeleteFunc(ids, func(id string) bool { return id == "" })
	if len(ids) == 0 {
		return func() {}, nil
	}
	if err := os.MkdirAll(deskTaskLocksDir(), 0o700); err != nil {
		return nil, err
	}
	var held []*os.File
	release := func() {
		for _, f := range slices.Backward(held) {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		}
	}
	deadline := time.Now().Add(wait)
	for _, id := range ids {
		f, err := os.OpenFile(deskTaskLockPath(id), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			release()
			return nil, err
		}
		for {
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil || !errors.Is(err, syscall.EWOULDBLOCK) || !time.Now().Before(deadline) {
				break
			}
			time.Sleep(min(deskTaskLockPoll, time.Until(deadline)))
		}
		if err != nil {
			_ = f.Close()
			release()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, errDeskTaskLocked(id)
			}
			return nil, fmt.Errorf("lock task %s: %w", id, err)
		}
		// Who holds it, for whoever looks at the file.
		if f.Truncate(0) == nil {
			_, _ = f.WriteAt(fmt.Appendf(nil, "lane=%s pid=%d at=%s\n", lane, os.Getpid(), time.Now().UTC().Format(time.RFC3339)), 0)
		}
		held = append(held, f)
	}
	return release, nil
}

// lockDeskLaneTasks takes c's task locks when this process runs in a desk
// lane, and drops the lane from the environment of anything it starts. It
// returns the release func (a no-op when nothing was locked).
func lockDeskLaneTasks(c registeredCommand, args []string, getenv func(string) string) (func(), error) {
	lane := getenv(deskLaneEnv)
	if lane == "" || c.LockTasks == nil {
		return func() {}, nil
	}
	ids := c.LockTasks(args)
	if len(ids) == 0 {
		return func() {}, nil
	}
	release, err := lockDeskTasks(lane, ids, deskTaskLockWait)
	if err != nil {
		return nil, err
	}
	_ = os.Unsetenv(deskLaneEnv)
	return release, nil
}

// deskLockSharedFlagTask is LockTasks for a command that parses the shared
// flags (genericflags.go) and names its task first.
func deskLockSharedFlagTask(name string) func([]string) []string {
	return func(args []string) []string {
		pos := deskSharedFlagPositionals(name, args)
		if len(pos) == 0 {
			return nil
		}
		return pos[:1]
	}
}

// deskLockSharedFlagTasks is LockTasks for a command that parses the shared
// flags and names one or more tasks.
func deskLockSharedFlagTasks(name string) func([]string) []string {
	return func(args []string) []string { return deskSharedFlagPositionals(name, args) }
}

func deskSharedFlagPositionals(name string, args []string) []string {
	_, fs := newGenericFlags(name)
	fs.SetOutput(io.Discard)
	pos, err := interspersed(fs, args)
	if err != nil {
		return nil
	}
	return pos
}

// deskLockAutonomyTasks is LockTasks for `quartermaster autonomy`: the
// tasks `level N <task>...`, `grant <task>` and `revoke <task>` change.
func deskLockAutonomyTasks(args []string) []string {
	pos := deskSharedFlagPositionals("autonomy", args)
	if len(pos) == 0 {
		return nil
	}
	switch pos[0] {
	case "level":
		if len(pos) > 2 {
			return pos[2:]
		}
	case "grant", "revoke":
		if len(pos) > 1 {
			return pos[1:2]
		}
	}
	return nil
}

// deskLockTaskCmdTasks is LockTasks for `quartermaster task`: the task its
// changing verbs name. Notes and reads are not locked.
func deskLockTaskCmdTasks(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	verb := args[0]
	switch verb {
	case "update", "claim", "unclaim", "status", "reopen", "close", "label", "dep":
	default:
		return nil
	}
	a, err := parseCLIArgs(args[1:], taskSpecFor(verb))
	if err != nil || len(a.pos) == 0 {
		return nil
	}
	if verb == "label" || verb == "dep" {
		// label add|remove <id> ..., dep add|remove <id> <depends-on>
		if len(a.pos) < 2 || a.pos[0] == "list" {
			return nil
		}
		return a.pos[1:2]
	}
	return a.pos[:1]
}

// deskLockBDCompatTasks is LockTasks for `quartermaster bd-compat`, what
// the bd shim runs: the task its changing verbs name.
func deskLockBDCompatTasks(args []string) []string {
	verb, rest := bdVerb(args)
	switch verb {
	case "update", "assign", "unclaim", "reopen", "close", "label", "dep":
	default:
		return nil
	}
	a, err := parseCLIArgs(rest, bdSpecFor(verb))
	if err != nil || len(a.pos) == 0 {
		return nil
	}
	if verb == "label" || verb == "dep" {
		if len(a.pos) < 2 || a.pos[0] == "list" {
			return nil
		}
		return a.pos[1:2]
	}
	return a.pos[:1]
}

// deskLaneTaskLocks is the LockTasks of each top-level command that
// changes a task's state or decisions; registerCommand applies it, so the
// whole set reads here. Notes, reads and delegation are not locked.
var deskLaneTaskLocks = map[string]func([]string) []string{
	"answer":    deskLockSharedFlagTask("answer"),
	"autonomy":  deskLockAutonomyTasks,
	"bd-compat": deskLockBDCompatTasks,
	"close":     deskLockSharedFlagTask("close"),
	"dispatch":  deskLockSharedFlagTask("dispatch"),
	"resolve":   deskLockSharedFlagTask("resolve"),
	"resume":    deskLockSharedFlagTasks("resume"),
	"task":      deskLockTaskCmdTasks,
}
