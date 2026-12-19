package main

import (
	"flag"
	"strings"
)

// Names for a task after step B2 of GitHub issue 434. Writers use only these:
// JSON keys (internal/compatjson), flags, the worker environment, key=value
// output and the single-string values below. The old names in compat_names.go
// survive only where a reader meets something already written — a state
// file, a stored payload, an environment a pane from an earlier build still
// carries — and in the digest view, which hashes the old spelling so stored
// digests keep naming the same content.
const (
	taskKey  = "task"  // JSON key, query parameter and flag name
	tasksKey = "tasks" // JSON key and flag name
	// envTask names the worker's task. Workers are started with it alone;
	// readers still accept the old variable, because a pane started by an
	// earlier build carries only that one.
	envTask       = "QUARTERMASTER_TASK"
	envTaskAssign = envTask + "="
	taskKVLine    = "task=%s\n"    // key=value output
	taskStatusKV  = "task_status=" // key=value output
)

// Values that cannot be written under two names at once. B1 kept writers on
// the old spelling while readers learned both; B2 switches the writers, and
// readers and filters go on accepting either for what is already stored.
const (
	eventTaskClosed      = "task_closed"             // inbox clear-condition kind
	reasonTaskClosed     = "task-closed"             // event reason
	opTaskClose          = "task.close"              // plan op and job effect kind
	opTaskHold           = "task.hold"               // plan op and job effect kind
	opTaskResume         = "task.resume"             // plan op and job effect kind
	kindTaskNote         = "task_note"               // receipt source
	ownTaskScope         = "own_task"                // error detail key
	taskScopeCode        = "task_scope"              // error detail field
	outsideTaskScope     = "outside_task_scope"      // error reason
	invalidWorkerTaskEnv = "invalid_worker_task_env" // error reason
	invalidSpecTaskCode  = "invalid_spec_task"       // corruption code
)

// wireValuePairs are the single-string values B2 switched, old spelling
// first. A reader that compares a stored value with one of these must take
// either spelling; a filter must match either.
var wireValuePairs = [][2]string{
	{compatEventTaskClosed, eventTaskClosed},
	{compatReasonTaskClosed, reasonTaskClosed},
	{compatOpTaskClose, opTaskClose},
	{compatOpTaskHold, opTaskHold},
	{compatOpTaskResume, opTaskResume},
	{compatKindTaskNote, kindTaskNote},
	{compatScopeOwnTask, ownTaskScope},
	{compatTaskScope, taskScopeCode},
	{compatOutsideTaskScope, outsideTaskScope},
	{compatInvalidWorkerTaskEnv, invalidWorkerTaskEnv},
	{compatInvalidSpecTask, invalidSpecTaskCode},
}

// isTaskClosedKind reports whether kind is the task-closed clear condition
// under either spelling. Stored inbox items carry whichever spelling the
// build that wrote them used, so this stays a two-spelling reader.
func isTaskClosedKind(kind string) bool {
	return kind == compatEventTaskClosed || kind == eventTaskClosed
}

// newWireValue maps a switched value's old spelling to the one writers use
// now, leaving anything else as it is. A reader that normalizes what it read
// (a plan op, a state file being rewritten) goes through this, so what it
// stores next carries the new spelling.
func newWireValue(v string) string {
	for _, p := range wireValuePairs {
		if v == p[0] {
			return p[1]
		}
	}
	return v
}

// oldWireValue is newWireValue backwards, for the digest view alone: a plan
// hashes with its ops in the spelling every stored plan was digested under,
// so switching the writer does not orphan an approval bound to that digest.
func oldWireValue(v string) string {
	for _, p := range wireValuePairs {
		if v == p[1] {
			return p[0]
		}
	}
	return v
}

// wireValueSpellings is every spelling a filter for v must match: both when
// v is a switched value under either name, just v otherwise. The event log
// holds kinds from builds on both sides of B2, and a filter naming one
// spelling means the kind, not the build that wrote it. Prefixes are left
// alone — task.* already names a large family of its own, so expanding
// the old prefix onto it would answer a question nobody asked.
func wireValueSpellings(v string) []string {
	for _, p := range wireValuePairs {
		if v == p[0] || v == p[1] {
			return []string{p[0], p[1]}
		}
	}
	return []string{v}
}

// canonicalPlanOp maps a plan op to the spelling writers use now, so a plan
// read from before B2 is stored again with task.hold rather than the old op.
func canonicalPlanOp(op string) string { return newWireValue(op) }

// workerTaskEnv is the worker's task from the environment: QUARTERMASTER_TASK,
// else the old variable a pane from an earlier build still carries, trimmed;
// "" when neither is set.
func workerTaskEnv(getenv func(string) string) string {
	if v := strings.TrimSpace(getenv(envTask)); v != "" {
		return v
	}
	return strings.TrimSpace(getenv(compatEnvTask))
}

// isTaskEnvName reports whether name is the worker-task variable under
// either spelling. Scrubbers need both: dropping only the current name would
// let a stale old one through, and the reader above still accepts it.
func isTaskEnvName(name string) bool {
	return name == envTask || name == compatEnvTask
}

// taskEnvAssigns is the environment entry that starts a worker on task id.
func taskEnvAssigns(id string) []string {
	return []string{envTaskAssign + id}
}

// taskEnvShell is taskEnvAssigns for a shell command line, the value quoted.
func taskEnvShell(id string) string {
	return envTaskAssign + shellQuote(id)
}

// The old --bead and --beads flags are gone rather than kept as aliases. A
// flag is not a file on disk: nothing stored names one, and the callers that
// could have (systemd units, harness hooks, config.toml command templates,
// schedules, dotfiles and ~/.local/bin) were checked before this step and
// none of them passes either flag. Help has documented --task since B1, so a
// person or an agent typing the old name gets the flag package's error and
// the usage text beside it.

// taskFlag is --task.
func taskFlag(fs *flag.FlagSet, usage string) *string {
	return fs.String(taskKey, "", usage)
}

// tasksFlag is --tasks.
func tasksFlag(fs *flag.FlagSet, usage string) *string {
	return fs.String(tasksKey, "", usage)
}
