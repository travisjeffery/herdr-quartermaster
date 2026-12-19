package main

import (
	"flag"
	"fmt"
	"strings"
)

// New names for a task, step B1 of GitHub issue 434. Each stands beside the
// old name in compat_names.go: flags and environment variables are accepted
// under both, JSON is written under both and read from either (see
// internal/compatjson), and key=value output prints both.
const (
	taskKey  = "task"  // JSON key, query parameter and flag name
	tasksKey = "tasks" // JSON key and flag name
	// envTask names the worker's task. Workers are started with it and
	// with compatEnvTask, holding the same value; readers prefer it.
	envTask       = "QUARTERMASTER_TASK"
	envTaskAssign = envTask + "="
	taskKVLine    = "task=%s\n"    // key=value output, printed before the old line
	taskStatusKV  = "task_status=" // key=value output, printed before the old line
)

// Values that cannot be written under two names at once. Readers accept
// these beside the old spelling in compat_names.go; writers keep the old
// spelling until step B2 switches them.
const (
	eventTaskClosed      = "task_closed"             // event kind; written from B2
	reasonTaskClosed     = "task-closed"             // event reason; written from B2
	opTaskClose          = "task.close"              // plan op; written from B2
	opTaskHold           = "task.hold"               // plan op; written from B2
	opTaskResume         = "task.resume"             // plan op; written from B2
	kindTaskNote         = "task_note"               // receipt kind; written from B2
	taskScopeCode        = "task_scope"              // error code; written from B2
	outsideTaskScope     = "outside_task_scope"      // error code; written from B2
	invalidWorkerTaskEnv = "invalid_worker_task_env" // error code; written from B2
	invalidSpecTaskCode  = "invalid_spec_task"       // error code; written from B2
)


// isTaskClosedKind reports whether kind is the task-closed event kind under
// either spelling.
func isTaskClosedKind(kind string) bool {
	return kind == compatEventTaskClosed || kind == eventTaskClosed
}

// isTaskClosedReason reports whether reason is the task-closed event reason
// under either spelling.
func isTaskClosedReason(reason string) bool {
	return reason == compatReasonTaskClosed || reason == reasonTaskClosed
}

// canonicalPlanOp maps a plan op's new spelling to the old one the op table
// is keyed by, until B2 switches the table.
func canonicalPlanOp(op string) string {
	switch op {
	case opTaskClose:
		return compatOpTaskClose
	case opTaskHold:
		return compatOpTaskHold
	case opTaskResume:
		return compatOpTaskResume
	}
	return op
}

// canonicalWireValue maps a value that cannot be doubled (an event kind, a
// plan op, an error code, a reason) from its new spelling to the old one
// writers still use, so a reader or a filter accepts either.
func canonicalWireValue(v string) string {
	switch v {
	case eventTaskClosed:
		return compatEventTaskClosed
	case reasonTaskClosed:
		return compatReasonTaskClosed
	case kindTaskNote:
		return compatKindTaskNote
	case taskScopeCode:
		return compatTaskScope
	case outsideTaskScope:
		return compatOutsideTaskScope
	case invalidWorkerTaskEnv:
		return compatInvalidWorkerTaskEnv
	case invalidSpecTaskCode:
		return compatInvalidSpecTask
	}
	return canonicalPlanOp(v)
}

// workerTaskEnv is the worker's task from the environment: QUARTERMASTER_TASK,
// else the old QUARTERMASTER_BEAD, trimmed; "" when neither is set.
func workerTaskEnv(getenv func(string) string) string {
	if v := strings.TrimSpace(getenv(envTask)); v != "" {
		return v
	}
	return strings.TrimSpace(getenv(compatEnvTask))
}

// isTaskEnvName reports whether name is the worker-task variable under
// either spelling.
func isTaskEnvName(name string) bool {
	return name == envTask || name == compatEnvTask
}

// taskEnvAssigns are the environment entries that start a worker on task
// id: the new variable and the old one, holding the same value.
func taskEnvAssigns(id string) []string {
	return []string{envTaskAssign + id, compatEnvTaskAssign + id}
}

// taskEnvShell is taskEnvAssigns for a shell command line, the value quoted.
func taskEnvShell(id string) string {
	q := shellQuote(id)
	return envTaskAssign + q + " " + compatEnvTaskAssign + q
}

// aliasFlag is one name of a string flag that has two: the new one and the
// old one. Both write the same value; giving both with different values is
// an error.
type aliasFlag struct {
	st   *aliasFlagState
	name string
}

type aliasFlagState struct {
	val      string
	newName  string
	oldName  string
	givenNew *string
	givenOld *string
}

func (f *aliasFlag) String() string {
	if f == nil || f.st == nil {
		return ""
	}
	return f.st.val
}

func (f *aliasFlag) Set(s string) error {
	st := f.st
	other, mine, otherName := st.givenOld, &st.givenNew, st.oldName
	if f.name == st.oldName {
		other, mine, otherName = st.givenNew, &st.givenOld, st.newName
	}
	if other != nil && *other != s {
		return fmt.Errorf("--%s %q and --%s %q disagree; give one", f.name, s, otherName, *other)
	}
	v := s
	*mine = &v
	st.val = s
	return nil
}

// aliasStringFlag defines a string flag under newName and under its old
// name oldName, which keeps working but leaves the usage text.
func aliasStringFlag(fs *flag.FlagSet, newName, oldName, usage string) *string {
	st := &aliasFlagState{newName: newName, oldName: oldName}
	fs.Var(&aliasFlag{st, newName}, newName, usage)
	fs.Var(&aliasFlag{st, oldName}, oldName, "old name of --"+newName)
	// NewFlagSet installs a default Usage, so this replaces it outright;
	// no caller here sets one of its own.
	{
		fs.Usage = func() {
			if fs.Name() == "" {
				fmt.Fprintf(fs.Output(), "Usage:\n")
			} else {
				fmt.Fprintf(fs.Output(), "Usage of %s:\n", fs.Name())
			}
			printVisibleDefaults(fs)
		}
	}
	return &st.val
}

// taskFlag is --task, also accepted as --bead.
func taskFlag(fs *flag.FlagSet, usage string) *string {
	return aliasStringFlag(fs, taskKey, compatTaskKey, usage)
}

// tasksFlag is --tasks, also accepted as --beads.
func tasksFlag(fs *flag.FlagSet, usage string) *string {
	return aliasStringFlag(fs, tasksKey, compatTasksKey, usage)
}

// isOldAliasFlag reports whether f is the old name of a renamed flag.
func isOldAliasFlag(f *flag.Flag) bool {
	a, ok := f.Value.(*aliasFlag)
	return ok && a.st != nil && a.name == a.st.oldName
}

// printVisibleDefaults is fs.PrintDefaults without the old names of
// renamed flags.
func printVisibleDefaults(fs *flag.FlagSet) {
	vis := flag.NewFlagSet(fs.Name(), flag.ContinueOnError)
	vis.SetOutput(fs.Output())
	fs.VisitAll(func(f *flag.Flag) {
		if isOldAliasFlag(f) {
			return
		}
		if _, ok := f.Value.(*aliasFlag); ok {
			vis.String(f.Name, f.DefValue, f.Usage)
		} else {
			vis.Var(f.Value, f.Name, f.Usage)
		}
		vis.Lookup(f.Name).DefValue = f.DefValue
	})
	vis.PrintDefaults()
}
