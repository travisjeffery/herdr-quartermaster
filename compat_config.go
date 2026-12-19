package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// The configuration names step B1 of GitHub issue 434 left for later: the
// TOML keys tasks_dir and allowed_tasks, and the environment variables
// below (issue 447). The rule is B1's. A reader accepts either spelling and
// the new one wins, setting both to different values is an error wherever
// the read site can report one, and anything written for a process that
// might be an older build — or might be the legacy bd, whose own environment
// these two variables also are — carries both spellings with the same value.
// A site that scrubs or omits one spelling does the same to the other, or a
// stale value leaks through under the name nobody scrubbed. Nothing is
// dropped here; that belongs to a later step, and the bd shim to step C.
//
// B2's line through this file: BEADS_DIR and BEADS_ACTOR are bd's own
// environment, not quartermaster spellings of anything, so a writer whose
// process tree may still run bd — an agent pane, the verifier, the RPC and
// coordinator and desk builders, the bd subprocess itself, the process
// environment loadConfig sets — keeps pinning both names until step C takes
// bd away. What B2 drops is the old name where only quartermaster reads it:
// the service units and LaunchAgents, which loadConfig covers for any bd
// they spawn. The TOML writers already named only the current keys.
const (
	// envTasksDir is the tasks directory, beside compatEnvTasksDir. Only
	// loadConfig reads it, and only to decide what the process environment
	// should say: cfg.TasksDir is what quartermaster itself works from, and
	// the variable exists so bd and older builds find the same directory.
	envTasksDir       = "QUARTERMASTER_TASKS_DIR"
	envTasksDirAssign = envTasksDir + "="
	// envActor is who writes, beside compatEnvTasksActor.
	envActor       = "QUARTERMASTER_ACTOR"
	envActorAssign = envActor + "="
)

// The TOML spellings, for error messages. The struct tags in config.go are
// what the parser reads; compat_wire_test.go pins the two together.
const (
	tasksDirKey       = "tasks_dir"
	compatTasksDirKey = "beads_dir"
	allowedTasksKey   = "allowed_tasks"
	compatAllowedKey  = "allowed_beads"
)

func isTasksDirEnvName(name string) bool {
	return name == envTasksDir || name == compatEnvTasksDir
}

func isActorEnvName(name string) bool {
	return name == envActor || name == compatEnvTasksActor
}

// isConfigEnvName reports whether name is one of the four variables this
// file owns, under either spelling.
func isConfigEnvName(name string) bool {
	return isTasksDirEnvName(name) || isActorEnvName(name)
}

// envPair is one setting read from its new and old environment names: the
// new one when it's set, else the old one, and an error when both are set
// and disagree. An empty value counts as unset, since getenv can't tell the
// two apart. trim is for the actor, whose readers have always trimmed it; a
// directory is compared as written, because a path may end in a space.
func envPair(getenv func(string) string, newName, oldName string, trim bool) (string, error) {
	fresh, old := getenv(newName), getenv(oldName)
	if trim {
		fresh, old = strings.TrimSpace(fresh), strings.TrimSpace(old)
	}
	if fresh != "" && old != "" && fresh != old {
		return fresh, fmt.Errorf("%s=%q and %s=%q disagree; they name the same setting, so set one (the %s spelling is the current one)", newName, fresh, oldName, old, newName)
	}
	if fresh != "" {
		return fresh, nil
	}
	return old, nil
}

// tasksDirEnv is the tasks directory the environment names, "" when neither
// spelling is set.
func tasksDirEnv(getenv func(string) string) (string, error) {
	return envPair(getenv, envTasksDir, compatEnvTasksDir, false)
}

// actorEnv is the actor the environment names, trimmed, "" when neither
// spelling is set.
func actorEnv(getenv func(string) string) (string, error) {
	return envPair(getenv, envActor, compatEnvTasksActor, true)
}

// actorEnvValue is actorEnv for the readers that can't report an error:
// taskEnv.actor and Tasks.effectiveActor, whose callers want a name to write
// under and have nowhere to put a failure. loadConfig refuses a disagreeing
// pair before any command runs, so those two only meet one when they're
// called without a config load, and there the new spelling wins.
func actorEnvValue(getenv func(string) string) string {
	v, _ := actorEnv(getenv)
	return v
}

// checkConfigEnv refuses an environment whose two spellings of a setting
// disagree. loadConfig calls it, which is what makes the conflict an error
// for every command rather than only for the readers that return one.
func checkConfigEnv(getenv func(string) string) error {
	if _, err := tasksDirEnv(getenv); err != nil {
		return err
	}
	_, err := actorEnv(getenv)
	return err
}

// tasksDirEnvAssigns and actorEnvAssigns are the environment entries for one
// setting: the new variable and the old one, holding the same value, so an
// older build and bd both find what they look for.
func tasksDirEnvAssigns(dir string) []string {
	return []string{envTasksDirAssign + dir, compatEnvTasksDirAssign + dir}
}

func actorEnvAssigns(actor string) []string {
	return []string{envActorAssign + actor, compatEnvTasksActorAssign + actor}
}

// The same pairs for a shell command line, the value quoted.
func tasksDirEnvShell(dir string) string {
	q := shellQuote(dir)
	return envTasksDirAssign + q + " " + compatEnvTasksDirAssign + q
}

func actorEnvShell(actor string) string {
	q := shellQuote(actor)
	return envActorAssign + q + " " + compatEnvTasksActorAssign + q
}

// unsetTasksDirShell drops both spellings of the tasks directory from a
// pane's shell. Unsetting only the old one would leave a stale
// QUARTERMASTER_TASKS_DIR in a Postgres or remote pane, which is exactly the
// leak the unset exists to prevent.
const unsetTasksDirShell = "unset " + envTasksDir + " " + compatEnvTasksDir

// reconcileConfigNames folds the old TOML spellings onto the new fields and
// clears them, so nothing downstream has to know there were two and an
// encoded config names only the current keys. Both set and equal is fine,
// both set and different is an error naming both keys, and the new value
// stays in the field either way, for the callers that can't report the error
// (configureSummary, which only describes a config).
//
// md says whether tasks_dir was written at all, which the string alone
// can't: tasks_dir = "" beside a beads_dir with a path in it is a
// disagreement, not an absence. A nil md means the caller has no metadata,
// and then a non-empty TasksDir is the only evidence there is.
//
// Unknown keys aren't an issue here. loadConfig leaves most of them alone
// (only [store], [desk], [delegated], [reaper], [workers], [herdr],
// [intake], [logins], [autoresearch] and [verifier] fallback tables refuse
// what they don't take), so both spellings had to become real fields rather
// than something picked out of md.Undecoded.
func (c *Config) reconcileConfigNames(md *toml.MetaData) error {
	written := c.TasksDir != ""
	if md != nil {
		written = md.IsDefined(tasksDirKey)
	}
	if c.LegacyTasksDir != nil {
		old := *c.LegacyTasksDir
		c.LegacyTasksDir = nil
		switch {
		case !written:
			c.TasksDir = old
		case c.TasksDir != old:
			return fmt.Errorf("config.toml sets %s = %q and %s = %q, and they name the same directory; keep %s and remove %s", tasksDirKey, c.TasksDir, compatTasksDirKey, old, tasksDirKey, compatTasksDirKey)
		}
	}
	return c.Tap.reconcileConfigNames()
}

// reconcileConfigNames does the same for allowed_tasks in each
// [[tap.v1_remote_run_policies]] entry. An empty list decodes as an empty
// slice and an absent key leaves the slice nil, so presence needs no
// metadata here.
//
// The policy table is retired and validateRetiredTapV1Keys refuses any
// config that still has one, so this brings nothing back to life: the key
// decodes under both spellings and takes part in the conflict check, and a
// config that sets it still gets the retirement error. Decoding it is what
// keeps allowed_tasks from being a silently ignored unknown key in a table
// whose whole purpose is to fail loudly.
func (t *TapConfig) reconcileConfigNames() error {
	for i := range t.V1RemoteRunPolicies {
		p := &t.V1RemoteRunPolicies[i]
		if p.LegacyAllowedTasks == nil {
			continue
		}
		old := p.LegacyAllowedTasks
		p.LegacyAllowedTasks = nil
		switch {
		case p.AllowedTasks == nil:
			p.AllowedTasks = old
		case !slices.Equal(p.AllowedTasks, old):
			return fmt.Errorf("[[tap.v1_remote_run_policies]] entry %d sets %s = %q and %s = %q, and they name the same tasks; keep %s and remove %s", i+1, allowedTasksKey, p.AllowedTasks, compatAllowedKey, old, allowedTasksKey, compatAllowedKey)
		}
	}
	return nil
}

// envPairIn is one setting read from an environment list rather than from
// this process, the new spelling winning and the last entry for a name
// winning within it, the way exec deduplicates. The builders that assemble a
// child's environment use it to carry an inherited value over under both
// spellings: a directory that arrived as QUARTERMASTER_TASKS_DIR alone still
// has to reach bd as BEADS_DIR. A disagreement isn't an error here, because
// loadConfig already refused one in this process and a builder has nowhere
// to report it.
func envPairIn(environ []string, newName, oldName string, trim bool) string {
	var fresh, old string
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case newName:
			fresh = v
		case oldName:
			old = v
		}
	}
	if trim {
		fresh, old = strings.TrimSpace(fresh), strings.TrimSpace(old)
	}
	if fresh != "" {
		return fresh
	}
	return old
}

func tasksDirEnvIn(environ []string) string {
	return envPairIn(environ, envTasksDir, compatEnvTasksDir, false)
}

func actorEnvIn(environ []string) string {
	return envPairIn(environ, envActor, compatEnvTasksActor, true)
}

// withoutConfigEnv drops the entries named by drop from environ.
func withoutConfigEnv(environ []string, drop func(string) bool) []string {
	return slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return drop(k)
	})
}
