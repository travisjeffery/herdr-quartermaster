package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// The configuration names step B1 of GitHub issue 434 left for later: the
// TOML keys tasks_dir and allowed_tasks, and the environment variables below
// (issue 447).
//
// The two halves ended differently in step C, for a reason worth keeping
// straight. BEADS_DIR and BEADS_ACTOR were bd's own environment, never
// quartermaster spellings of anything, and an environment isn't a file on
// disk: every process that carries one was started by a build that could
// have set the current name instead. So nothing reads or writes them now,
// and a stale one in a pane or a settings file is simply ignored. The TOML
// keys stay, because a config file is stored: a reader accepts either
// spelling, the new one wins, and setting both to different values is an
// error wherever the read site can report one.
const (
	// envTasksDir is the tasks directory. Only loadConfig reads it, and only
	// to decide what the process environment should say: cfg.TasksDir is what
	// quartermaster itself works from.
	envTasksDir       = "QUARTERMASTER_TASKS_DIR"
	envTasksDirAssign = envTasksDir + "="
	// envActor is who writes.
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

// The name checks still take bd's old variables, because every caller is a
// scrubber or a validator. Nothing reads them, but leaving a stale
// BEADS_ACTOR=worker in a verifier's environment, or letting a config set
// one, would be a lie about who that process is.
func isTasksDirEnvName(name string) bool {
	return name == envTasksDir || name == compatEnvTasksDir
}

func isActorEnvName(name string) bool {
	return name == envActor || name == compatEnvTasksActor
}

// isConfigEnvName reports whether name is one of the variables this file owns,
// under either spelling.
func isConfigEnvName(name string) bool {
	return isTasksDirEnvName(name) || isActorEnvName(name)
}

// tasksDirEnv is the tasks directory the environment names, "" when it isn't
// set. A directory is taken as written, because a path may end in a space.
func tasksDirEnv(getenv func(string) string) string { return getenv(envTasksDir) }

// actorEnvValue is the actor the environment names, trimmed.
func actorEnvValue(getenv func(string) string) string {
	return strings.TrimSpace(getenv(envActor))
}

// tasksDirEnvAssigns and actorEnvAssigns are the environment entry for one
// setting.
func tasksDirEnvAssigns(dir string) []string { return []string{envTasksDirAssign + dir} }

func actorEnvAssigns(actor string) []string { return []string{envActorAssign + actor} }

// The same entries for a shell command line, the value quoted.
func tasksDirEnvShell(dir string) string { return envTasksDirAssign + shellQuote(dir) }

func actorEnvShell(actor string) string { return envActorAssign + shellQuote(actor) }

// unsetTasksDirShell drops the tasks directory from a pane's shell, so a
// stale one can't survive into a Postgres or remote pane. BEADS_DIR goes
// too: nothing here reads it, but a pane that inherited one from an agent's
// own settings would still show it to everything the agent runs, and the
// legacy tool is often still installed.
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

// envIn is one setting read from an environment list rather than from this
// process, the last entry for the name winning, the way exec deduplicates.
func envIn(environ []string, name string, trim bool) string {
	var out string
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			out = v
		}
	}
	if trim {
		out = strings.TrimSpace(out)
	}
	return out
}

func tasksDirEnvIn(environ []string) string { return envIn(environ, envTasksDir, false) }

func actorEnvIn(environ []string) string { return envIn(environ, envActor, true) }

// withoutConfigEnv drops the entries named by drop from environ.
func withoutConfigEnv(environ []string, drop func(string) bool) []string {
	return slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return drop(k)
	})
}
