package main

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

type Config struct {
	Headless     HeadlessConfig     `toml:"headless"`
	RPCRetention RPCRetentionConfig `toml:"rpc_retention"`

	Repo string `toml:"repo"`
	// TasksDir is the legacy bd database directory, repo/.beads when unset.
	// Postgres doesn't use it, but bd and older builds still find the
	// directory through it. LegacyTasksDir is its old spelling, beads_dir:
	// reconcileConfigNames folds it on here and clears it at load, so nothing
	// else reads it (compat_config.go, issue 447).
	TasksDir       string  `toml:"tasks_dir"`
	LegacyTasksDir *string `toml:"beads_dir"` // compat: issue 447
	// Operator names the human operator in user-facing messages, audit notes,
	// and --by authorization checks (defaults to "human"). "human", "operator",
	// and legacy "TJ" are always accepted as operator aliases.
	Operator         string `toml:"operator"`
	BranchPrefix     string `toml:"branch_prefix"`
	BaseBranch       string `toml:"base_branch"`
	WorkerAgent      string `toml:"worker_agent"`
	WorkerBackend    string `toml:"worker_backend"` // empty/herdr (default), or pi-rpc; local workers only
	CoordinatorAgent string `toml:"coordinator_agent"`
	CoordinatorName  string `toml:"coordinator_name"`
	// CoordinatorHarness picks what runs the delegated background
	// coordinator (Layer 2): "claude", a Claude Code session in a herdr pane
	// whatever coordinator_agent is (coordinator_claude.go), or "pi", which
	// leaves it to coordinator_agent and [delegated] exec_backend as before
	// (the pi-rpc supervisor when coordinator_agent is pi). A loaded config
	// that sets neither gets "claude" only when coordinator_agent is claude
	// (defaultCoordinatorHarness).
	CoordinatorHarness string `toml:"coordinator_harness"`
	// CoordinatorMode selects the coordinator topology. "" or "direct" (the
	// default) runs one interactive coordinator that reads the whole inbox.
	// "delegated" puts a desk session in front of a background coordinator:
	// the background coordinator works the inbox, and the desk session hears
	// only human-gated decisions and delegation results (deskevents.go,
	// pidesk.go). [delegated] holds that mode's settings.
	CoordinatorMode string `toml:"coordinator_mode"`
	// DelegatedConfig is [delegated]; Delegated() is the mode check.
	DelegatedConfig DelegatedConfig `toml:"delegated"`
	// Desk is [desk]: opt-in settings for the supervised background desk
	// daemon. Unset by default so the in-process Pi desk TUI stays unchanged.
	Desk        DeskConfig `toml:"desk"`
	TickSeconds int        `toml:"tick_seconds"`
	// GHSeconds is how often the ticker polls GitHub PRs and Actions runs
	// (default 60s; positive values clamp to >=30s; explicit 0 disables
	// periodic gh polling).
	GHSeconds    int `toml:"gh_seconds"`
	ghSecondsSet bool
	// Forge selects the git forge integration: "github" (or "", the default
	// for backwards compatibility), "none" (disabled), or "auto" (enables
	// GitHub per repository when its origin remote points at GitHub).
	Forge string `toml:"forge"`
	// A pane must have been idle this long before the ticker types into it:
	// on Herdr 0.9.1 a prompt merges with whatever the user has half-typed.
	IdleSeconds int  `toml:"idle_seconds"`
	Nudge       bool `toml:"nudge"`
	// PromptDebounceSeconds is how long a worker approval/question prompt
	// must keep showing before the ticker surfaces it to the inbox; a prompt
	// that clears sooner (a judge transient) never surfaces. 0 disables the
	// debounce: prompts surface on the tick they are first seen.
	PromptDebounceSeconds int `toml:"prompt_debounce_seconds"`
	// ReviewBumpHours is how long an open, non-draft, green, mergeable
	// REVIEW_REQUIRED PR with zero unresolved review threads may stay on the
	// same head SHA without a new human review before the ticker emits one
	// bounded review_bump inbox reminder. 0 disables review_bump reminders.
	ReviewBumpHours int `toml:"review_bump_hours"`
	// IgnoreChecks lists advisory or report-only CI check names or
	// case-insensitive glob patterns (path.Match syntax) excluded from PR
	// failure/pending readiness evaluation. Empty by default (fail closed:
	// nothing is ignored unless explicitly configured).
	IgnoreChecks []string `toml:"ignore_checks"`
	// Tracker selects the external issue tracker integration: "none" (disabled),
	// "linear", or "" (unset: enables Linear only when linear_prefixes or
	// linear_workspace is configured, disabled otherwise).
	Tracker string `toml:"tracker"`
	// Only keys with these team prefixes count as Linear issues when Linear
	// tracking is enabled; empty accepts any key outside a small denylist.
	LinearPrefixes []string `toml:"linear_prefixes"`
	// LinearWorkspace is the workspace in Linear's URLs (linear.app/<it>/...),
	// for opening an issue from the board when its task links none.
	LinearWorkspace string `toml:"linear_workspace"`
	// VerifyMinutes is how often the ticker re-checks stale tasks for work
	// that is already done; 0 turns it off. Each pass rebuilds only what
	// changed since the last, and each task in full once a day.
	VerifyMinutes int `toml:"verify_minutes"`
	// StaleDays is how long a task goes untouched before verify checks it.
	StaleDays int `toml:"stale_days"`
	// NeedsMeParkedDays is how long an agentless, non-critical needs_me task
	// may go untouched before views group it under Parked / Dormant instead of
	// Active (default 7; 0 disables age-based parking).
	NeedsMeParkedDays *int `toml:"needs_me_parked_days"`
	// VerifyMax caps the GitHub calls a verify pass makes beyond its probes.
	VerifyMax int `toml:"verify_max"`
	// GHMinRemaining skips a verify pass while fewer GitHub GraphQL points
	// than this are left: the hourly limit is shared with every agent.
	GHMinRemaining int `toml:"gh_min_remaining"`
	// HerdrSocket is the herdr server the coordinator runs on. The ticker
	// always talks to it, whichever server's plugin startup launched it.
	HerdrSocket string `toml:"herdr_socket"`

	// Repos are named repositories a task selects with a repo:<name> label;
	// Repo is the default.
	Repos map[string]string `toml:"repos"`

	// RepoPrefixes optionally maps a [repos] key to a short human-context task
	// ID prefix alias (for example `herdr-quartermaster = "qm"`). Aliases are
	// normalized to lowercase [a-z0-9-] starting with an ASCII letter [a-z] so
	// generated task IDs remain valid agent names. Prefixes are human context
	// only and are never parsed back into repo keys; routing always uses
	// explicit repo:<key> labels.
	RepoPrefixes map[string]string `toml:"repo_prefixes"`

	// Schedule is how dispatch picks a host when none is given; only
	// "manual" (local unless --host or a host: label) exists so far.
	Schedule string `toml:"schedule"`
	// Hosts are the machines workers run on ([hosts.<name>]); local is
	// implicit.
	Hosts map[string]HostConfig `toml:"hosts"`
	// RepoNeeds are host labels every task in a repo needs, by repo name.
	RepoNeeds map[string][]string `toml:"repo_needs"`
	// Slot derivation defaults for every host; see Config.slots.
	CoresPerWorker  int `toml:"cores_per_worker"`
	RAMPerWorkerGiB int `toml:"ram_per_worker_gib"`
	ReserveGiB      int `toml:"reserve_gib"`

	// CoordinatorRules are extra lines appended to the coordinator guide's
	// rules, one bullet each.
	CoordinatorRules []string `toml:"coordinator_rules"`

	// Agents holds per-kind settings ([agents.muse]), for workers and the
	// coordinator alike.
	Agents map[string]AgentConfig `toml:"agents"`

	// Roles configures named worker roles ([roles.<name>]); built-in presets
	// (implementer, reviewer, investigator, rollout, autoresearch) are always
	// available with calibrated effort/thinking defaults and can be overridden
	// here (roles.go, docs/roles.md).
	Roles map[string]RoleConfig `toml:"roles"`

	// Profiles is the standing guidance a repo's work gets, as prose that
	// rides in the brief; see docs/design/task-authority.md. A repo nobody
	// lists gets the careful default.
	Profiles ProfilesConfig `toml:"profiles,omitempty"`

	// Targets names what infrastructure targets are (production, dev), for
	// `gate plan` and rollout status. It grants nothing.
	Targets TargetsConfig `toml:"targets"`

	// Verifier checks in-scope tasks before `quartermaster close` closes
	// them; see accept.go.
	Verifier VerifierConfig `toml:"verifier"`

	// Tap serves signed one-time approval links on the tailnet, so the operator can
	// answer a worker's approval prompt from a phone; see tap.go and
	// docs/approval-taps.md. Off unless [tap] enabled is set.
	Tap TapConfig `toml:"tap"`

	// Watches configures declarative per-task watches (`quartermaster watch`);
	// see watch.go and docs/watches.md. Command probes fail closed unless
	// [watches] allow_cmd = true is set.
	Watches WatchesConfig `toml:"watches"`

	// Desktop configures event-driven desktop notifications (`notify-send`)
	// delivered by the ticker; see desktop.go and docs/desktop-alerts.md.
	Desktop DesktopConfig `toml:"desktop"`

	// Notify configures opt-in generic outbound notification sinks
	// ([[notify.webhooks]] and [[notify.commands]]) for ticker milestones,
	// and blockers; see notify.go and
	// docs/notifications.md. Empty/disabled by default.
	Notify NotifyConfig `toml:"notify"`

	// StallRetry configures bounded automatic recovery when a pi worker stops
	// a turn on a transient ACP stall error (stallretry.go).
	StallRetry StallRetryConfig `toml:"stall_retry"`

	// QuotaResume configures automatic model fallback and quota-reset
	// resume (quotaresume.go).
	QuotaResume QuotaResumeConfig `toml:"quota_resume"`

	// OrphanFinish configures the bounded periodic finisher sweep for agentless
	// merged and completed rolling-out tasks (orphanfinish.go).
	OrphanFinish OrphanFinishConfig `toml:"orphan_finish"`

	// Reaper configures automatic closing of finished and long-idle Herdr
	// worker panes and cleanup of stale agy ACP sidecars (panereap.go).
	Reaper ReaperConfig `toml:"reaper"`

	// HerdrWorkers configures how workers use herdr panes: headless Claude
	// sessions by default, with panes opened on demand (workers.go).
	HerdrWorkers HerdrConfig `toml:"herdr"`

	// Workers bounds how much context a worker session carries
	// (workers.go, pi_compact.go).
	Workers WorkersConfig `toml:"workers"`

	// CIRerun configures bounded automatic reruns of failed GitHub Actions jobs
	// when a tracked PR fails solely on transient infrastructure flakes
	// (cirerun.go).
	CIRerun CIRerunConfig `toml:"ci_rerun"`

	// Review configures implementer <-> reviewer ping-pong behavior, including
	// optional round caps, automatic pre-PR / new-head triggering, and
	// path-based security-review role routing (reviewloop.go,
	// docs/workflow-delivery-loop.md).
	Review ReviewConfig `toml:"review"`

	// Merge configures merge readiness exceptions (merge_policy.go).
	Merge MergeConfig `toml:"merge"`

	// Autoresearch configures constraint-gated pi-autoresearch campaigns
	// (role:autoresearch, pinned extension path, iteration bounds, and
	// bench-cpu lock defaults; autoresearch.go, docs/roles.md).
	Autoresearch AutoresearchConfig `toml:"autoresearch"`

	// Schedules configures standing recurring scheduled missions
	// ([schedules.<name>]; schedule.go, docs/schedules.md).
	Schedules map[string]ScheduleConfig `toml:"schedules"`

	// [distill] is retired: distillation is the baked distill skill
	// (skills/distill/SKILL.md). A config that still has the table loads and
	// its keys are ignored.
	// Decisions holds optional deadlines on decisions (decision_deadlines.go).
	Decisions DecisionsConfig `toml:"decisions"`

	// Intake lets the ticker start eligible backlog tasks by rule
	// ([intake]; intake.go, docs/intake.md). Off by default.
	Intake IntakeConfig `toml:"intake"`

	// Backlog lets untouched backlog tasks expire on their own after a
	// warning ([backlog]; backlog.go, docs/backlog.md). On by default.
	Backlog BacklogConfig `toml:"backlog"`

	// Logins lists logins a helper task may complete when a task's RUN:
	// note matches one exactly ([[logins]]; logins.go, docs/logins.md).
	// None by default: every RUN: stays with the operator.
	Logins []LoginConfig `toml:"logins"`
	// Login holds settings shared by every [[logins]] entry ([login]).
	Login LoginSettings `toml:"login"`

	// Worktrees configures local copy-on-write (CoW) worktree creation via
	// git-coworktree and safe CoW-reflink cloning of gitignored dependency
	// directories ([worktrees]; coworktree.go, docs/configuration.md).
	Worktrees WorktreesConfig `toml:"worktrees"`

	// Authority configures opt-in single-authority wait governance and
	// separate-custody operator provenance ([authority]). Disabled by default.
	Authority WaitAuthorityConfig `toml:"authority"`

	// Store configures the dedicated PostgreSQL persistence backend
	// ([store] backend = "postgres") and optional path/socket overrides.
	Store StoreConfig `toml:"store"`
}

// StoreConfig is [store] in config.toml. Setting backend = "postgres" routes
// Quartermaster persistence through the dedicated local PostgreSQL cluster
// created by `quartermaster store init`. Legacy Dolt/MySQL Tasks backends
// ("legacy", "dolt", "mysql", "beads") are retired and rejected fail-closed.
type StoreConfig struct {
	Backend   string `toml:"backend"`
	DataDir   string `toml:"data_dir"`
	PGData    string `toml:"pgdata"`
	ConfigDir string `toml:"config_dir"`
	BackupDir string `toml:"backup_dir"`
	SocketDir string `toml:"socket_dir"`
	Database  string `toml:"database"`
	Port      int    `toml:"port"`
	// AuthorityWitnessDir is deprecated and ignored: the store no longer has
	// an authority witness. It is still accepted so older configs load.
	AuthorityWitnessDir string `toml:"authority_witness_dir"`
}

// isRetiredStoreBackend reports whether v names a retired legacy Dolt/MySQL
// Tasks store backend.
func isRetiredStoreBackend(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case storeBackendLegacy, "dolt", "mysql", compatTasksKey:
		return true
	default:
		return false
	}
}

func retiredStoreBackendErr(source, raw string) error {
	return fmt.Errorf("%w: %s=%q has been retired (legacy Dolt/MySQL `bd` backend removed); use %q", store.ErrInvalidInput, source, raw, storeBackendPG)
}

// effectiveBackend returns "postgres" when configured, or "" when unset.
func (s StoreConfig) effectiveBackend() string {
	if s.Backend == storeBackendPG {
		return storeBackendPG
	}
	return ""
}

// pathFlags converts optional [store] path/connection overrides into the
// storePathFlags used by store path resolution.
func (s StoreConfig) pathFlags() storePathFlags {
	db := strings.TrimSpace(s.Database)
	if db == "" {
		db = storeDefaultDatabase
	}
	port := s.Port
	if port <= 0 {
		port = storeDefaultPort
	}
	return storePathFlags{
		dataDir:   strings.TrimSpace(s.DataDir),
		pgData:    strings.TrimSpace(s.PGData),
		configDir: strings.TrimSpace(s.ConfigDir),
		backupDir: strings.TrimSpace(s.BackupDir),
		socketDir: strings.TrimSpace(s.SocketDir),
		database:  db,
		port:      port,
	}
}

// resolvedStoreBackend resolves the active backend with QUARTERMASTER_STORE
// taking precedence over [store] backend. Both [store] backend and
// QUARTERMASTER_STORE are validated so retired legacy Dolt/MySQL backends
// always fail closed.
func (c Config) resolvedStoreBackend(getenv func(string) string) (string, error) {
	if c.Store.Backend != "" && c.Store.Backend != storeBackendPG {
		if isRetiredStoreBackend(c.Store.Backend) {
			return "", retiredStoreBackendErr("[store] backend", c.Store.Backend)
		}
		return "", fmt.Errorf("%w: [store] backend=%q: want %q", store.ErrInvalidInput, c.Store.Backend, storeBackendPG)
	}
	if getenv != nil {
		if raw := strings.TrimSpace(getenv(storeBackendEnv)); raw != "" {
			switch strings.ToLower(raw) {
			case storeBackendPG:
				return storeBackendPG, nil
			default:
				if isRetiredStoreBackend(raw) {
					return "", retiredStoreBackendErr(storeBackendEnv, raw)
				}
				return "", fmt.Errorf("%w: %s=%q: want %q", store.ErrInvalidInput, storeBackendEnv, raw, storeBackendPG)
			}
		}
	}
	return c.Store.Backend, nil
}

// isPostgresStore reports whether the resolved backend for c is "postgres".
func (c Config) isPostgresStore(getenv func(string) string) bool {
	b, err := c.resolvedStoreBackend(getenv)
	return err == nil && b == storeBackendPG
}

func validateStoreConfigPath(field, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if strings.TrimSpace(raw) != raw {
		return "", fmt.Errorf("[store] %s %q must not have surrounding whitespace", field, raw)
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("[store] %s contains NUL byte", field)
	}
	expanded := filepath.Clean(expandHome(raw))
	if !filepath.IsAbs(expanded) {
		return "", fmt.Errorf("[store] %s %q must be an absolute path or start with ~/", field, raw)
	}
	return expanded, nil
}

func (c *Config) validateStore(md *toml.MetaData) error {
	if md != nil {
		for _, k := range md.Undecoded() {
			if len(k) > 1 && k[0] == "store" {
				return fmt.Errorf("[store] unknown setting %q", strings.Join(k[1:], "."))
			}
		}
	}
	switch c.Store.Backend {
	case "", storeBackendPG:
	default:
		if isRetiredStoreBackend(c.Store.Backend) {
			return retiredStoreBackendErr("[store] backend", c.Store.Backend)
		}
		return fmt.Errorf("[store] unknown backend %q (only %q is supported)", c.Store.Backend, storeBackendPG)
	}
	var err error
	if c.Store.DataDir, err = validateStoreConfigPath("data_dir", c.Store.DataDir); err != nil {
		return err
	}
	if c.Store.PGData, err = validateStoreConfigPath("pgdata", c.Store.PGData); err != nil {
		return err
	}
	if c.Store.ConfigDir, err = validateStoreConfigPath("config_dir", c.Store.ConfigDir); err != nil {
		return err
	}
	if c.Store.BackupDir, err = validateStoreConfigPath("backup_dir", c.Store.BackupDir); err != nil {
		return err
	}
	if c.Store.SocketDir, err = validateStoreConfigPath("socket_dir", c.Store.SocketDir); err != nil {
		return err
	}
	if c.Store.Database != "" {
		if strings.TrimSpace(c.Store.Database) != c.Store.Database || !storeDBNameRE.MatchString(c.Store.Database) {
			return fmt.Errorf("[store] invalid database %q", c.Store.Database)
		}
	}
	portDefined := md != nil && md.IsDefined("store", "port")
	if (portDefined || c.Store.Port != 0) && (c.Store.Port < 1 || c.Store.Port > 65535) {
		return fmt.Errorf("[store] port %d must be between 1 and 65535", c.Store.Port)
	}
	if c.Store.SocketDir != "" {
		port := c.Store.Port
		if port <= 0 {
			port = storeDefaultPort
		}
		sock := filepath.Join(c.Store.SocketDir, fmt.Sprintf(".s.PGSQL.%d", port))
		if len(sock) > maxSocketPath {
			return fmt.Errorf("[store] socket_dir %q yields Unix socket path %q (%d bytes > limit %d)", c.Store.SocketDir, sock, len(sock), maxSocketPath)
		}
	}
	return nil
}

// validateRepoPrefixes validates and normalizes [repo_prefixes] aliases so
// every entry targets a configured [repos] key and normalizes to a bounded
// lowercase [a-z][a-z0-9-]* prefix valid for Herdr agent names.
func (c *Config) validateRepoPrefixes() error {
	if len(c.RepoPrefixes) == 0 {
		return nil
	}
	normalized := make(map[string]string, len(c.RepoPrefixes))
	for _, repoKey := range slices.Sorted(maps.Keys(c.RepoPrefixes)) {
		raw := c.RepoPrefixes[repoKey]
		if strings.TrimSpace(repoKey) == "" || strings.TrimSpace(repoKey) != repoKey {
			return fmt.Errorf("[repo_prefixes] invalid repo key %q", repoKey)
		}
		if _, ok := c.Repos[repoKey]; !ok {
			return fmt.Errorf("[repo_prefixes] unknown repo %q (must match a key in [repos])", repoKey)
		}
		if strings.ContainsAny(raw, "\r\n\x00") {
			return fmt.Errorf("[repo_prefixes] %s alias %q contains invalid control characters", repoKey, raw)
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return fmt.Errorf("[repo_prefixes] %s alias %q must normalize to lowercase [a-z0-9-] starting with an ASCII letter (max %d bytes)", repoKey, raw, store.MaxTaskIDPrefixLen)
		}
		if len(trimmed) > store.MaxTaskIDPrefixLen {
			return fmt.Errorf("[repo_prefixes] %s alias %q exceeds max %d bytes", repoKey, raw, store.MaxTaskIDPrefixLen)
		}
		cand := strings.ReplaceAll(strings.ToLower(trimmed), "_", "-")
		norm := store.NormalizeTaskIDPrefix(trimmed)
		if norm == "" || cand != norm || len(norm) > store.MaxTaskIDPrefixLen || !herdrNameRE.MatchString(norm) {
			return fmt.Errorf("[repo_prefixes] %s alias %q must normalize to lowercase [a-z0-9-] starting with an ASCII letter (max %d bytes)", repoKey, raw, store.MaxTaskIDPrefixLen)
		}
		normalized[repoKey] = norm
	}
	c.RepoPrefixes = normalized
	return nil
}

// repoIDPrefix returns the normalized [repo_prefixes] alias for repoKey, or ""
// when none is configured.
func (c Config) repoIDPrefix(repoKey string) string {
	if repoKey == "" || len(c.RepoPrefixes) == 0 {
		return ""
	}
	raw, ok := c.RepoPrefixes[repoKey]
	if !ok {
		return ""
	}
	norm := store.NormalizeTaskIDPrefix(raw)
	if norm == "" || len(norm) > store.MaxTaskIDPrefixLen || !herdrNameRE.MatchString(norm) {
		return ""
	}
	return norm
}

// resolveTaskIDPrefix picks the TaskCreateInput.IDPrefix for task creation:
//  1. explicit --prefix when non-empty
//  2. [repo_prefixes] alias for explicit repoKey when set (leaving "" when
//     unaliased so TaskStore derives from repo:<key> and preserves same-repo
//     dotted child IDs)
//  3. when repoKey is empty (primary/default repo), [repo_prefixes] alias for
//     defaultRepoKey(c), else defaultRepoKey(c), else "" (TaskStore falls back
//     to "t").
//
// Routing never parses this prefix back into a repo key; routing always reads
// explicit repo:<key> labels.
func (c Config) resolveTaskIDPrefix(explicitPrefix, repoKey string) string {
	if strings.TrimSpace(explicitPrefix) != "" {
		return explicitPrefix
	}
	if repoKey != "" {
		return c.repoIDPrefix(repoKey)
	}
	defKey := defaultRepoKey(c)
	if defKey == "" {
		return ""
	}
	if alias := c.repoIDPrefix(defKey); alias != "" {
		return alias
	}
	return defKey
}

const (
	coordinatorModeDirect    = "direct"
	coordinatorModeDelegated = "delegated"
	// execBackendHerdr runs the delegated background coordinator in a herdr
	// pane; rpcBackend ("pi-rpc") runs it as a headless pi child.
	execBackendHerdr = "herdr"
	// defaultEscalatePromptSeconds is how long a worker's live approval prompt
	// is left to the background coordinator before it reaches the desk.
	defaultEscalatePromptSeconds = 60
	// defaultEscalateNeedsMeSeconds is how long a needs_me question the
	// background coordinator may answer stays with it before the desk hears.
	defaultEscalateNeedsMeSeconds = 900
	// herdrNameMax bounds a herdr agent name.
	herdrNameMax = 32
)

var herdrNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// DelegatedConfig is [delegated] in config.toml: the settings of
// coordinator_mode = "delegated". Every field is optional, and the section
// is inert in direct mode (it is still validated, so a typo fails at load).
type DelegatedConfig struct {
	// DeskAgent is the agent kind the desk session runs (default: the
	// coordinator_agent).
	DeskAgent string `toml:"desk_agent"`
	// DeskThinking optionally overrides the desk session's thinking/effort
	// level ("inherit" clears any coordinator thinking/effort setting).
	DeskThinking string `toml:"desk_thinking"`
	// DeskEffort is an alias for DeskThinking; set at most one.
	DeskEffort string `toml:"desk_effort"`
	// DeskName is the desk session's herdr agent name (default:
	// <coordinator_name>-desk). The background coordinator keeps
	// coordinator_name.
	DeskName string `toml:"desk_name"`
	// ExecBackend runs the background coordinator: "pi-rpc", a headless pi
	// child (the default when coordinator_agent is pi), or "herdr", a herdr
	// pane (the default for every other agent kind).
	ExecBackend     string `toml:"exec_backend"`
	ContextHeadroom int    `toml:"context_headroom_tokens"` // 0: min(8192, 20% of the effective window)
	// CompactAtTokens is the context size past which the background
	// coordinator's supervisor asks pi to compact between turns (default
	// 100000; negative leaves compaction to pi's own threshold).
	CompactAtTokens int `toml:"compact_at_tokens"`
	// DisposableMainSessions starts a fresh main background-coordinator
	// model session after each settled main turn. It only applies when
	// TaskCoordinators is above 0, so delegation work itself stays in the
	// short-lived task lanes. Off by default.
	DisposableMainSessions bool `toml:"disposable_main_sessions"`
	// QueueInbox holds inbox updates until the background coordinator's
	// turn settles, as before, instead of steering them into the running
	// turn (default false: steer).
	QueueInbox bool `toml:"queue_inbox"`
	// TaskCoordinators is how many task coordinators the pi-rpc background
	// coordinator may run at once: short pi sessions that each work one
	// delegation on one task, beside the main coordinator
	// (docs/design/coordinator-per-task.md). Default 0: off, and every
	// delegation goes to the one coordinator session as before.
	TaskCoordinators int `toml:"task_coordinators"`
	// ParkedOnMain leaves inbox items about a task with a parked delegation
	// to the main coordinator session, as before, instead of resuming a
	// task coordinator for that delegation (default false: resume). Only
	// matters with task_coordinators above 0.
	ParkedOnMain bool `toml:"parked_on_main"`
	// UntaskedLanes runs a delegation that names no task in a task
	// coordinator of its own as well, so the main coordinator session only
	// routes: inbox wakes, recovery and answers (default false: the main
	// session works untasked delegations). Only matters with
	// task_coordinators above 0.
	UntaskedLanes bool `toml:"untasked_lanes"`
	// DeskDir is the desk session's working directory (default
	// <state>/desk): an absolute path or one starting with ~/.
	DeskDir string `toml:"desk_dir"`
	// EscalatePromptSeconds is how long a worker's live approval prompt is
	// left to the background coordinator, which may answer a routine one, before it reaches the desk session as decision_needed. The clock
	// starts once the prompt has outlasted prompt_debounce_seconds. A prompt
	// counting down to an automatic deny escalates at once; 0 escalates every
	// prompt once debounced. Default 60.
	EscalatePromptSeconds *int `toml:"escalate_prompt_seconds"`
	// EscalateNeedsMeSeconds is how long a needs_me question the background
	// coordinator may answer stays unanswered before it reaches the desk
	// anyway. Questions only the operator may answer (RUN:, CRITICAL:, a
	// stop line, missing evidence) escalate at once; 0
	// escalates every question at once. Default 900.
	EscalateNeedsMeSeconds *int `toml:"escalate_needs_me_seconds"`
}

const (
	deskKeybindsDefault = "default"
	deskKeybindsEmacs   = "emacs"
	deskKeybindsVim     = "vim"
)

// DeskConfig is [desk] in config.toml: opt-in settings for the supervised
// background desk daemon. Omitting [desk] keeps the default in-process Pi
// desk TUI unchanged.
type DeskConfig struct {
	// Daemon opts into the supervised background desk daemon when explicitly
	// started or attached (default false).
	Daemon bool `toml:"daemon"`
	// ContextHeadroom optionally reserves tokens for desk daemon context
	// accounting (0 uses the default reserve).
	ContextHeadroom int `toml:"context_headroom_tokens"`
	// CompactAtTokens is the context size past which the desk daemon asks
	// pi to compact between turns (default 100000; negative leaves
	// compaction to pi's own threshold). Unused while DisposableSessions is
	// on.
	CompactAtTokens int `toml:"compact_at_tokens"`
	// DisposableSessions rotates the desk daemon to a fresh model session
	// after each settled turn and carries only the last few exchanges into
	// the next prompt (default true; false keeps one long session that
	// compacts at compact_at_tokens).
	DisposableSessions *bool `toml:"disposable_sessions"`
	// RotateIdleSeconds waits this long after a settled turn, with nothing
	// queued, before a disposable rotation (default 0: at once).
	RotateIdleSeconds int `toml:"rotate_idle_seconds"`
	// QueueInput holds a message sent during a desk turn until the turn
	// settles, as before, instead of steering it into the running turn
	// (default false: steer).
	QueueInput bool `toml:"queue_input"`
	// EndTurnAtHandoff has the desk daemon's desk end its turn when it
	// delegates, and starts a new turn with the operator's request and the
	// result once the delegation parks or finishes (default true; false
	// keeps the turn open in `desk ask --wait`).
	EndTurnAtHandoff *bool `toml:"end_turn_at_handoff"`
	// ParallelLanes caps how many "parallel" desk inputs the desk daemon
	// runs at once, each in its own short-lived model session beside the
	// main conversation (desk_daemon_lanes.go); more wait in a parallel
	// queue. Default 15; 0 turns parallel lanes off.
	ParallelLanes *int `toml:"parallel_lanes"`
	// RouteInputs answers the desk daemon's exact commands (status, ack,
	// answer, close; desk_route.go) in code, without a model call (default
	// true; false sends every message to the model).
	RouteInputs *bool `toml:"route_inputs"`
	// InboxSocket optionally lets the supervised desk daemon serve the
	// desk-inbox.sock wakeup channel when no in-process Pi desk TUI owns it
	// (default false).
	InboxSocket bool `toml:"inbox_socket"`
	// Keybinds selects the composer editor keybind mode for `quartermaster desk
	// attach`: "emacs" (default, preserving readline-style shortcuts), "vim"
	// (modal NORMAL/INSERT editing), or "default" (standard line editing).
	Keybinds string `toml:"keybinds"`
	// ResponsesOnly starts `quartermaster desk attach` in responses-only mode,
	// hiding thinking lines and tool-execution rows while retaining all
	// underlying segments in memory. Defaults to true when omitted; set false
	// to opt in to full activity by default.
	ResponsesOnly *bool `toml:"responses_only"`
	// MetricsSessions lets `quartermaster desk metrics` read the agents'
	// session records: token totals by role and session, and the desk's
	// busy time from before its event log. Defaults to true when omitted;
	// false reports from the desk's inputs and event log alone.
	MetricsSessions *bool `toml:"metrics_sessions"`
}

func (d DeskConfig) metricsSessions() bool {
	return d.MetricsSessions == nil || *d.MetricsSessions
}

// parallelLanes is the effective [desk] parallel_lanes.
func (d DeskConfig) parallelLanes() int {
	if d.ParallelLanes == nil {
		return deskParallelLanesDefault
	}
	return *d.ParallelLanes
}

func (d DeskConfig) disposableSessions() bool {
	return d.DisposableSessions == nil || *d.DisposableSessions
}

// endTurnAtHandoff is whether the desk ends its turn at a delegation
// hand-off. Only the daemon starts the result turn, so it needs daemon.
func (d DeskConfig) endTurnAtHandoff() bool {
	return d.Daemon && (d.EndTurnAtHandoff == nil || *d.EndTurnAtHandoff)
}

func (d DeskConfig) routeInputs() bool {
	return d.RouteInputs == nil || *d.RouteInputs
}

func (d DeskConfig) responsesOnly() bool {
	if d.ResponsesOnly == nil {
		return true
	}
	return *d.ResponsesOnly
}

func (d DeskConfig) keybindsMode() string {
	switch d.Keybinds {
	case "", deskKeybindsEmacs:
		return deskKeybindsEmacs
	case deskKeybindsDefault:
		return deskKeybindsDefault
	case deskKeybindsVim:
		return deskKeybindsVim
	default:
		return deskKeybindsEmacs
	}
}

func (c Config) validateDesk(md *toml.MetaData) error {
	if md != nil {
		for _, k := range md.Undecoded() {
			if len(k) > 1 && k[0] == "desk" {
				return fmt.Errorf("[desk] unknown setting %q", strings.Join(k[1:], "."))
			}
		}
	}
	if c.Desk.ContextHeadroom < 0 || c.Desk.ContextHeadroom > 1<<24 {
		return errors.New("[desk] context_headroom_tokens must be between 0 and 16777216")
	}
	if err := validateCompactAt("[desk]", c.Desk.CompactAtTokens); err != nil {
		return err
	}
	if c.Desk.RotateIdleSeconds < 0 || c.Desk.RotateIdleSeconds > 86400 {
		return errors.New("[desk] rotate_idle_seconds must be between 0 and 86400")
	}
	if n := c.Desk.parallelLanes(); n < 0 || n > deskParallelLanesMax {
		return fmt.Errorf("[desk] parallel_lanes must be between 0 and %d", deskParallelLanesMax)
	}
	switch c.Desk.Keybinds {
	case "", deskKeybindsDefault, deskKeybindsEmacs, deskKeybindsVim:
	default:
		return fmt.Errorf("[desk] unknown keybinds %q (default, emacs, or vim)", c.Desk.Keybinds)
	}
	return nil
}

// coordinatorMode is the effective mode: direct unless delegated is set.
func (c Config) coordinatorMode() string {
	if c.CoordinatorMode == "" {
		return coordinatorModeDirect
	}
	return c.CoordinatorMode
}

// Delegated reports coordinator_mode = "delegated": the one mode check.
// Everything the desk layer adds (desk events, desk wakeups, the desk
// session, Layer 2, delegations) is behind it, and with it false every path
// behaves exactly as before delegated mode existed.
func (c Config) Delegated() bool { return c.CoordinatorMode == coordinatorModeDelegated }

// delegated is Delegated under its first name, kept only for callers in
// files other work is still changing; new code calls Delegated.
func (c Config) delegated() bool { return c.Delegated() }

// deskAgent is the agent kind of the delegated desk session.
func (c Config) deskAgent() string {
	if c.DelegatedConfig.DeskAgent != "" {
		return c.DelegatedConfig.DeskAgent
	}
	return c.CoordinatorAgent
}

// deskName is the delegated desk session's herdr agent name.
func (c Config) deskName() string {
	if c.DelegatedConfig.DeskName != "" {
		return c.DelegatedConfig.DeskName
	}
	return c.CoordinatorName + "-desk"
}

// execBackend is how the delegated background coordinator runs.
func (c Config) execBackend() string {
	if c.DelegatedConfig.ExecBackend != "" {
		return c.DelegatedConfig.ExecBackend
	}
	if c.claudeLayer2() {
		return execBackendHerdr
	}
	if c.CoordinatorAgent == "pi" {
		return rpcBackend
	}
	return execBackendHerdr
}

// deskDir is the delegated desk session's working directory.
func (c Config) deskDir() string {
	if c.DelegatedConfig.DeskDir != "" {
		return expandHome(c.DelegatedConfig.DeskDir)
	}
	return filepath.Join(stateDir(), "desk")
}

// escalatePromptAfter is how long a live approval prompt stays with the
// background coordinator before it escalates to the desk session.
func (c Config) escalatePromptAfter() time.Duration {
	if p := c.DelegatedConfig.EscalatePromptSeconds; p != nil {
		return time.Duration(max(*p, 0)) * time.Second
	}
	return defaultEscalatePromptSeconds * time.Second
}

// escalateNeedsMeAfter is the deadline for a needs_me question the
// background coordinator may answer, before the desk hears of it.
func (c Config) escalateNeedsMeAfter() time.Duration {
	if p := c.DelegatedConfig.EscalateNeedsMeSeconds; p != nil {
		return time.Duration(max(*p, 0)) * time.Second
	}
	return defaultEscalateNeedsMeSeconds * time.Second
}

// validateCoordinatorMode fails closed on an unknown coordinator_mode and on
// invalid [delegated] settings, whichever mode is selected. Omitting both
// leaves the configuration exactly as it was before delegated mode existed.
func (c Config) validateCoordinatorMode(md *toml.MetaData) error {
	switch c.CoordinatorMode {
	case "", coordinatorModeDirect, coordinatorModeDelegated:
	default:
		return fmt.Errorf("unknown coordinator_mode %q (%s or %s)", c.CoordinatorMode, coordinatorModeDirect, coordinatorModeDelegated)
	}
	if md != nil {
		for _, k := range md.Undecoded() {
			if len(k) > 1 && k[0] == "delegated" {
				return fmt.Errorf("[delegated] unknown setting %q", strings.Join(k[1:], "."))
			}
		}
	}
	d := c.DelegatedConfig
	if d.ContextHeadroom < 0 || d.ContextHeadroom > 1<<24 {
		return errors.New("[delegated] context_headroom_tokens must be between 0 and 16777216")
	}
	if err := validateCompactAt("[delegated]", d.CompactAtTokens); err != nil {
		return err
	}
	if d.TaskCoordinators < 0 || d.TaskCoordinators > maxTaskCoordinators {
		return fmt.Errorf("[delegated] task_coordinators must be between 0 (off) and %d", maxTaskCoordinators)
	}
	if d.DeskAgent != "" && (strings.TrimSpace(d.DeskAgent) != d.DeskAgent || strings.ContainsAny(d.DeskAgent, " \t\r\n/\\\x00")) {
		return fmt.Errorf("[delegated] desk_agent %q must be an agent kind such as pi or claude", d.DeskAgent)
	}
	if _, _, err := validateThinkingPair("[delegated]", c.deskAgent(), "desk_thinking", d.DeskThinking, "desk_effort", d.DeskEffort); err != nil {
		return err
	}
	switch c.CoordinatorHarness {
	case "", coordinatorHarnessClaude, coordinatorHarnessPi:
	default:
		return fmt.Errorf("unknown coordinator_harness %q (%s or %s)", c.CoordinatorHarness, coordinatorHarnessClaude, coordinatorHarnessPi)
	}
	if c.CoordinatorHarness == coordinatorHarnessClaude && d.ExecBackend == rpcBackend {
		return fmt.Errorf("[delegated] exec_backend %q runs pi; coordinator_harness is %q (set coordinator_harness = %q to keep the pi-rpc supervisor)", rpcBackend, coordinatorHarnessClaude, coordinatorHarnessPi)
	}
	switch d.ExecBackend {
	case "", execBackendHerdr:
	case rpcBackend:
		if c.CoordinatorAgent != "pi" {
			return fmt.Errorf("[delegated] exec_backend %q runs pi only; coordinator_agent is %q (use %q)", rpcBackend, c.CoordinatorAgent, execBackendHerdr)
		}
	default:
		return fmt.Errorf("[delegated] unknown exec_backend %q (%s or %s)", d.ExecBackend, rpcBackend, execBackendHerdr)
	}
	if d.DeskName != "" || c.Delegated() {
		if err := c.validateDeskName(); err != nil {
			return err
		}
	}
	if d.DeskDir != "" {
		if err := validateDeskDir(d.DeskDir); err != nil {
			return err
		}
	}
	if p := d.EscalateNeedsMeSeconds; p != nil && *p < 0 {
		return fmt.Errorf("[delegated] escalate_needs_me_seconds %d is negative; use 0 to escalate needs_me questions at once", *p)
	}
	if p := d.EscalatePromptSeconds; p != nil && *p < 0 {
		return fmt.Errorf("[delegated] escalate_prompt_seconds %d is negative; use 0 to escalate approval prompts at once", *p)
	}
	return nil
}

// validateDeskName checks the effective desk session name: a configured
// desk_name, or in delegated mode the default derived from coordinator_name.
func (c Config) validateDeskName() error {
	name := c.deskName()
	if len(name) > herdrNameMax || !herdrNameRE.MatchString(name) {
		return fmt.Errorf("[delegated] desk_name %q must start with a lowercase letter and hold only lowercase letters, digits, '-' or '_' (at most %d); set desk_name", name, herdrNameMax)
	}
	if name == c.CoordinatorName {
		return fmt.Errorf("[delegated] desk_name %q must differ from coordinator_name", name)
	}
	return nil
}

func validateDeskDir(raw string) error {
	if strings.TrimSpace(raw) != raw {
		return fmt.Errorf("[delegated] desk_dir %q must not have surrounding whitespace", raw)
	}
	if strings.ContainsRune(raw, 0) {
		return errors.New("[delegated] desk_dir contains NUL byte")
	}
	dir := filepath.Clean(expandHome(raw))
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("[delegated] desk_dir %q must be an absolute path or start with ~/", raw)
	}
	if dir == filepath.Clean(coordinatorHome()) {
		return fmt.Errorf("[delegated] desk_dir %q must differ from the coordinator's home %s", raw, coordinatorHome())
	}
	return nil
}

// ScheduleConfig is one [schedules.<name>] table in config.toml: a standing
// recurring mission evaluated by the ticker and `quartermaster schedule`.
type ScheduleConfig struct {
	// Enabled pauses the schedule when explicitly false (defaults to true when
	// the table is present).
	Enabled *bool `toml:"enabled"`
	// Cron is a standard 5-field cron expression (min hour dom mon dow)
	// supporting *, */N, a-b, a-b/N, and comma lists. Mutually exclusive with Every.
	Cron string `toml:"cron"`
	// Every is a positive Go duration string >= 1m (e.g. "24h", "6h").
	// Mutually exclusive with Cron.
	Every string `toml:"every"`
	// Timezone is an optional IANA timezone name (defaults to local TZ when empty).
	Timezone string `toml:"timezone"`
	// Repo is an optional repository key from [repos]; adds repo:<name> label.
	Repo string `toml:"repo"`
	// Title is the task title created when this schedule fires (required).
	Title string `toml:"title"`
	// Description is optional inline task description text.
	Description string `toml:"description"`
	// DescriptionFile is an optional ~-expanded file path whose contents are
	// added to the task description.
	DescriptionFile string `toml:"description_file"`
	// Role is an optional built-in or configured [roles.<name>] role; adds
	// role:<name> label.
	Role string `toml:"role"`
	// Agent is an optional worker agent override (claude, codex, muse, pi, agy, auto).
	Agent string `toml:"agent"`
	// Priority is the task priority 0-4 (defaults to 2).
	Priority *int `toml:"priority"`
	// Labels are optional extra task labels; Quartermaster always adds
	// schedule:<name>.
	Labels []string `toml:"labels"`
	// Lock is an optional shared resource lock name; adds lock:<name> label.
	Lock string `toml:"lock"`
	// AutoDispatch controls whether firing also dispatches the created task.
	// Default false creates an open task and emits schedule_created; true
	// also dispatches it, because the schedule itself is the authorization.
	// A tripped circuit breaker or a failed dispatch leaves it open.
	AutoDispatch bool `toml:"auto_dispatch"`
}

func (s ScheduleConfig) enabled() bool { return desktopBool(s.Enabled, true) }

func (s ScheduleConfig) effectivePriority() int {
	if s.Priority == nil {
		return 2
	}
	return *s.Priority
}

func (s ScheduleConfig) requiredRole() (string, bool) {
	role := s.Role
	for _, lbl := range s.Labels {
		roleName, ok := strings.CutPrefix(lbl, roleLabel)
		if !ok {
			continue
		}
		if roleName == "" {
			return "", false
		}
		if role != "" && role != roleName {
			return "", false
		}
		role = roleName
	}
	return role, true
}

func (s ScheduleConfig) requiredRepo() (string, bool) {
	repo := s.Repo
	for _, lbl := range s.Labels {
		repoName, ok := strings.CutPrefix(lbl, repoLabel)
		if !ok {
			continue
		}
		if repoName == "" {
			return "", false
		}
		if repo != "" && repo != repoName {
			return "", false
		}
		repo = repoName
	}
	return repo, true
}

func (s ScheduleConfig) location() (*time.Location, error) {
	if s.Timezone == "" {
		return time.Local, nil
	}
	if strings.TrimSpace(s.Timezone) != s.Timezone {
		return nil, fmt.Errorf("invalid timezone %q (must not have surrounding whitespace)", s.Timezone)
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", s.Timezone, err)
	}
	return loc, nil
}

// validateSchedules fails closed on invalid [schedules.<name>] tables at
// config load.
func (c Config) validateSchedules() error {
	for _, name := range slices.Sorted(maps.Keys(c.Schedules)) {
		if name == "" || strings.TrimSpace(name) != name || !roleNameRE.MatchString(name) {
			return fmt.Errorf("[schedules.%s] invalid schedule name (must match ^[a-z0-9][a-z0-9_-]*$)", name)
		}
		sc := c.Schedules[name]
		scope := fmt.Sprintf("[schedules.%s]", name)
		hasCron := strings.TrimSpace(sc.Cron) != ""
		hasEvery := strings.TrimSpace(sc.Every) != ""
		if hasCron == hasEvery {
			return fmt.Errorf("%s set exactly one of cron or every", scope)
		}
		if hasCron {
			if _, err := parseCron(sc.Cron); err != nil {
				return fmt.Errorf("%s cron: %w", scope, err)
			}
		}
		if hasEvery {
			if _, err := parseScheduleEvery(sc.Every); err != nil {
				return fmt.Errorf("%s every: %w", scope, err)
			}
		}
		if _, err := sc.location(); err != nil {
			return fmt.Errorf("%s %w", scope, err)
		}
		if sc.Repo != "" {
			if strings.TrimSpace(sc.Repo) != sc.Repo {
				return fmt.Errorf("%s repo %q must not have surrounding whitespace", scope, sc.Repo)
			}
			if _, ok := c.Repos[sc.Repo]; !ok {
				return fmt.Errorf("%s unknown repo %q (configure it under [repos])", scope, sc.Repo)
			}
		}
		if strings.TrimSpace(sc.Title) == "" {
			return fmt.Errorf("%s title is required", scope)
		}
		if strings.ContainsAny(sc.Title, "\r\n") {
			return fmt.Errorf("%s title must be a single line", scope)
		}
		if sc.DescriptionFile != "" && strings.TrimSpace(sc.DescriptionFile) == "" {
			return fmt.Errorf("%s description_file must not be whitespace-only", scope)
		}
		if sc.Role != "" {
			if _, err := c.resolveRole(sc.Role); err != nil {
				return fmt.Errorf("%s role %q: %w", scope, sc.Role, err)
			}
		}
		if sc.Agent != "" && sc.Agent != "auto" && !validKinds[sc.Agent] {
			return fmt.Errorf("%s unknown agent %q (%s)", scope, sc.Agent, kindList("auto"))
		}
		if sc.Priority != nil && (*sc.Priority < 0 || *sc.Priority > 4) {
			return fmt.Errorf("%s priority %d must be 0-4", scope, *sc.Priority)
		}
		if sc.Lock != "" {
			if err := validateResourceLockName(sc.Lock); err != nil {
				return fmt.Errorf("%s lock: %w", scope, err)
			}
		}
		seenRepo := sc.Repo
		seenRole := sc.Role
		for _, lbl := range sc.Labels {
			if lbl == "" || strings.TrimSpace(lbl) != lbl || strings.ContainsAny(lbl, ", \t\r\n") {
				return fmt.Errorf("%s invalid label %q (must be non-empty without commas or whitespace)", scope, lbl)
			}
			if strings.HasPrefix(lbl, scheduleLabel) {
				return fmt.Errorf("%s label %q is not allowed (%s labels are managed automatically)", scope, lbl, scheduleLabel)
			}
			if strings.HasPrefix(lbl, levelLabel) || lbl == LabelAutonomous || lbl == LabelSupervised {
				return fmt.Errorf("%s label %q is not allowed: levels are gone, and the schedule description says what the mission may do", scope, lbl)
			}
			if lockName, ok := strings.CutPrefix(lbl, resourceLockLabel); ok {
				if err := validateResourceLockName(lockName); err != nil {
					return fmt.Errorf("%s label %q: %w", scope, lbl, err)
				}
			}
			if repoKey, ok := strings.CutPrefix(lbl, repoLabel); ok {
				if _, known := c.Repos[repoKey]; !known {
					return fmt.Errorf("%s label %q references unknown repo %q", scope, lbl, repoKey)
				}
				if seenRepo != "" && seenRepo != repoKey {
					return fmt.Errorf("%s label %q conflicts with repo %q", scope, lbl, seenRepo)
				}
				seenRepo = repoKey
			}
			if roleName, ok := strings.CutPrefix(lbl, roleLabel); ok {
				if _, err := c.resolveRole(roleName); err != nil {
					return fmt.Errorf("%s label %q: %w", scope, lbl, err)
				}
				if seenRole != "" && seenRole != roleName {
					return fmt.Errorf("%s label %q conflicts with role %q", scope, lbl, seenRole)
				}
				seenRole = roleName
			}
		}
	}
	return nil
}

// DesktopConfig is [desktop]: controls event-driven desktop notifications
// delivered via notify-send. Omitted booleans default to true (on);
// cooldown_seconds defaults to 60 (0 disables cooldown).
type DesktopConfig struct {
	// Enabled turns ticker desktop notifications on or off (default true).
	Enabled *bool `toml:"enabled"`
	// PRMerged notifies when a tracked PR merges (default true).
	PRMerged *bool `toml:"pr_merged"`
	// PRGreen notifies when an open non-draft PR's checks are green and it is
	// awaiting review (default false). Green is usually seconds ahead of
	// ready to merge, so as a card of its own it mostly repeats the next
	// one; the feed, the desk updates and the digest still carry it.
	PRGreen *bool `toml:"pr_green"`
	// PRReady notifies when an open PR becomes ready to merge (default true).
	PRReady *bool `toml:"pr_ready"`
	// NeedsMe notifies when a task enters needs_me or a worker hits an
	// approval prompt (default true).
	NeedsMe *bool `toml:"needs_me"`
	// Blocked notifies when a task enters blocked status (default true).
	Blocked *bool `toml:"blocked"`
	// Quota notifies once when a provider's quota is projected to run out
	// before its window resets at the current pace (default true).
	Quota *bool `toml:"quota"`
	// NeedsMeSummary includes the task ID and a concise 1-line sanitized
	// summary on needs_me notifications (default true). Set false for fixed
	// generic wording with no task ID or note summary.
	NeedsMeSummary *bool `toml:"needs_me_summary"`
	// TaskDone notifies when a task the ticker was following closes without
	// a merged PR already announced for it (default true). Work that never
	// opens a PR -- a report, an investigation, a runbook -- otherwise
	// finishes in silence.
	TaskDone *bool `toml:"task_done"`
	// QuietHours holds desktop and browser notifications during a local
	// window written "23:00-07:30" (empty, the default, never holds).
	// Nothing is dropped: work still waiting at the end of the window
	// arrives as one coalesced card, and anything resolved overnight
	// doesn't arrive at all. The daemon's own Do Not Disturb still applies
	// on top of this, and webhook/command sinks aren't held, because they
	// feed the operator's automation rather than their attention.
	QuietHours string `toml:"quiet_hours"`
	// CooldownSeconds is the minimum interval between desktop notifications
	// so bursts coalesce into one alert (default 60; 0 disables cooldown).
	CooldownSeconds *int `toml:"cooldown_seconds"`
}

func desktopBool(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func (c DesktopConfig) enabled() bool               { return desktopBool(c.Enabled, true) }
func (c DesktopConfig) notifyPRMerged() bool        { return c.enabled() && desktopBool(c.PRMerged, true) }
func (c DesktopConfig) notifyPRGreen() bool         { return c.enabled() && desktopBool(c.PRGreen, false) }
func (c DesktopConfig) notifyPRReady() bool         { return c.enabled() && desktopBool(c.PRReady, true) }
func (c DesktopConfig) notifyNeedsMe() bool         { return c.enabled() && desktopBool(c.NeedsMe, true) }
func (c DesktopConfig) notifyBlocked() bool         { return c.enabled() && desktopBool(c.Blocked, true) }
func (c DesktopConfig) notifyQuota() bool           { return c.enabled() && desktopBool(c.Quota, true) }
func (c DesktopConfig) notifyTaskDone() bool        { return c.enabled() && desktopBool(c.TaskDone, true) }
func (c DesktopConfig) includeNeedsMeSummary() bool { return desktopBool(c.NeedsMeSummary, true) }

func (c DesktopConfig) allowsMilestone(reason string) bool {
	switch reason {
	case "pr_merged":
		return c.notifyPRMerged()
	case "pr_green":
		return c.notifyPRGreen()
	case "pr_ready":
		return c.notifyPRReady()
	case notifyReasonTaskDone:
		return c.notifyTaskDone()
	case desktopReasonQuotaPark, desktopReasonModelAuth:
		return c.notifyQuota()
	default:
		return false
	}
}

// quietWindow is [desktop] quiet_hours as minutes after local midnight.
type quietWindow struct{ from, until int }

func parseQuietHours(raw string) (quietWindow, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return quietWindow{}, false, nil
	}
	parts := strings.Split(raw, "-")
	if len(parts) != 2 {
		return quietWindow{}, false, fmt.Errorf("[desktop] quiet_hours %q: write it as \"23:00-07:30\"", raw)
	}
	var out [2]int
	for i, part := range parts {
		t, err := time.Parse("15:04", strings.TrimSpace(part))
		if err != nil {
			return quietWindow{}, false, fmt.Errorf("[desktop] quiet_hours %q: %q isn't a time like \"23:00\"", raw, strings.TrimSpace(part))
		}
		out[i] = t.Hour()*60 + t.Minute()
	}
	if out[0] == out[1] {
		return quietWindow{}, false, fmt.Errorf("[desktop] quiet_hours %q starts and ends at the same time; leave it empty for no quiet hours", raw)
	}
	return quietWindow{from: out[0], until: out[1]}, true, nil
}

// quietAt reports whether now falls in the configured quiet window, in
// now's own location. A window that crosses midnight ("23:00-07:30") is
// the ordinary case. An unparsable value never holds a notification here:
// config validation refuses it at load, so reaching this with one means a
// caller built the config by hand, and silence is the worse failure.
func (c DesktopConfig) quietAt(now time.Time) bool {
	w, ok, err := parseQuietHours(c.QuietHours)
	if !ok || err != nil {
		return false
	}
	at := now.Hour()*60 + now.Minute()
	if w.from < w.until {
		return at >= w.from && at < w.until
	}
	return at >= w.from || at < w.until
}

func (c DesktopConfig) cooldown() time.Duration {
	if c.CooldownSeconds == nil {
		return time.Minute
	}
	if *c.CooldownSeconds <= 0 {
		return 0
	}
	return time.Duration(*c.CooldownSeconds) * time.Second
}

func (c Config) validateDesktop() error {
	if c.Desktop.CooldownSeconds != nil && *c.Desktop.CooldownSeconds < 0 {
		return fmt.Errorf("[desktop] cooldown_seconds %d is negative; use 0 to disable cooldown", *c.Desktop.CooldownSeconds)
	}
	_, _, err := parseQuietHours(c.Desktop.QuietHours)
	return err
}

const (
	defaultReaperFinishedGrace   = 10 * time.Minute
	defaultReaperIdleTTL         = 30 * time.Minute
	defaultReaperSidecarTTL      = 6 * time.Hour
	defaultReaperSidecarInterval = 5 * time.Minute
)

// ReaperConfig is [reaper]: configures automatic closing of finished and
// long-idle Herdr worker panes and cleanup of stale agy ACP sidecars.
// Closing a pane ends only the terminal; worktrees, branches, task state, and
// on-disk agent session transcripts remain intact for `quartermaster resume`.
type ReaperConfig struct {
	// Enabled turns automatic pane and sidecar reaping on or off (default true).
	Enabled *bool `toml:"enabled"`
	// FinishedGrace is how long a finished pane (closed task, merged PR, or
	// completed/superseded helper/review task) stays open before the ticker
	// closes it (default "10m"; "0s" closes on the next eligible sweep).
	FinishedGrace string `toml:"finished_grace"`
	// IdleTTL is how long an idle/done pane belonging to an open task
	// (needs_me, blocked, or idle/done in_progress/open) may sit at rest
	// before the ticker closes it (default "30m"; "0s" disables idle-TTL
	// reaping while keeping finished-pane reaping active).
	IdleTTL string `toml:"idle_ttl"`
	// ReapNeedsMe enables idle-TTL reaping of idle panes for needs_me tasks
	// (default true).
	ReapNeedsMe *bool `toml:"reap_needs_me"`
	// ReapBlocked enables idle-TTL reaping of idle panes for blocked tasks
	// (default true).
	ReapBlocked *bool `toml:"reap_blocked"`
	// ReapIdle enables idle-TTL reaping of idle/done panes for in_progress
	// and open tasks with no active delivery/prompt (default true).
	ReapIdle *bool `toml:"reap_idle"`
	// ReapOnClose closes eligible unfocused idle/done Herdr panes during
	// `quartermaster close` and `quartermaster resolve` (default true).
	ReapOnClose *bool `toml:"reap_on_close"`
	// SidecarTTL is how long a stale idle/orphaned `agy acp --gemini-dir`
	// sidecar process may sit before the reaper sends SIGTERM and clears a
	// stale antigravity-keyring-unavailable sentinel (default "6h"; "0s"
	// disables sidecar cleanup).
	SidecarTTL string `toml:"sidecar_ttl"`
	// SidecarInterval is how often the ticker sweeps for untracked closed
	// panes and stale agy ACP sidecars (default "5m"; "0s" disables periodic
	// sidecar sweeps).
	SidecarInterval string `toml:"sidecar_interval"`
}

func (c ReaperConfig) enabled() bool     { return desktopBool(c.Enabled, true) }
func (c ReaperConfig) reapNeedsMe() bool { return c.enabled() && desktopBool(c.ReapNeedsMe, true) }
func (c ReaperConfig) reapBlocked() bool { return c.enabled() && desktopBool(c.ReapBlocked, true) }
func (c ReaperConfig) reapIdle() bool    { return c.enabled() && desktopBool(c.ReapIdle, true) }
func (c ReaperConfig) reapOnClose() bool { return c.enabled() && desktopBool(c.ReapOnClose, true) }

func parseReaperDuration(raw string, def time.Duration) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return def, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("negative duration %q", raw)
	}
	return d, nil
}

func (c ReaperConfig) finishedGrace() time.Duration {
	d, err := parseReaperDuration(c.FinishedGrace, defaultReaperFinishedGrace)
	if err != nil {
		return defaultReaperFinishedGrace
	}
	return d
}

func (c ReaperConfig) idleTTL() time.Duration {
	d, err := parseReaperDuration(c.IdleTTL, defaultReaperIdleTTL)
	if err != nil {
		return defaultReaperIdleTTL
	}
	return d
}

func (c ReaperConfig) sidecarTTL() time.Duration {
	d, err := parseReaperDuration(c.SidecarTTL, defaultReaperSidecarTTL)
	if err != nil {
		return defaultReaperSidecarTTL
	}
	return d
}

func (c ReaperConfig) sidecarInterval() time.Duration {
	d, err := parseReaperDuration(c.SidecarInterval, defaultReaperSidecarInterval)
	if err != nil {
		return defaultReaperSidecarInterval
	}
	return d
}

func (c Config) validateReaper(md *toml.MetaData) error {
	if md != nil {
		for _, k := range md.Undecoded() {
			if len(k) > 1 && k[0] == "reaper" {
				return fmt.Errorf("[reaper] unknown setting %q", strings.Join(k[1:], "."))
			}
		}
	}
	if _, err := parseReaperDuration(c.Reaper.FinishedGrace, defaultReaperFinishedGrace); err != nil {
		return fmt.Errorf("[reaper] finished_grace %q: want a non-negative duration such as 10m (0s for immediate)", c.Reaper.FinishedGrace)
	}
	if _, err := parseReaperDuration(c.Reaper.IdleTTL, defaultReaperIdleTTL); err != nil {
		return fmt.Errorf("[reaper] idle_ttl %q: want a non-negative duration such as 30m (0s to disable)", c.Reaper.IdleTTL)
	}
	if _, err := parseReaperDuration(c.Reaper.SidecarTTL, defaultReaperSidecarTTL); err != nil {
		return fmt.Errorf("[reaper] sidecar_ttl %q: want a non-negative duration such as 6h (0s to disable)", c.Reaper.SidecarTTL)
	}
	if _, err := parseReaperDuration(c.Reaper.SidecarInterval, defaultReaperSidecarInterval); err != nil {
		return fmt.Errorf("[reaper] sidecar_interval %q: want a non-negative duration such as 5m (0s to disable)", c.Reaper.SidecarInterval)
	}
	return nil
}

// HerdrConfig is the [herdr] section: whether local Claude workers run
// headless or in a pane, and how many worker panes stay open.
type HerdrConfig struct {
	// Workers is "headless" (claude -p, a pane only on demand; the default
	// in a loaded config) or "pane" (an interactive pane per worker). Other
	// agent kinds and remote hosts always get a pane.
	Workers string `toml:"workers"`
	// MaxPanes caps open worker panes; opening one more closes the least
	// recently used idle one first (default 6; 0 means no cap).
	MaxPanes *int `toml:"max_panes"`
	// Workspace labels the herdr workspace worker panes open in, one tab per
	// worker (default "quartermaster workers").
	Workspace string `toml:"workspace"`
	// IdleClose is how long a worker pane stays open after its session
	// stopped with nothing pending before the ticker closes it (default
	// "10m"; "0s" disables idle closing).
	IdleClose string `toml:"idle_close"`
}

const (
	herdrWorkersHeadless  = "headless"
	herdrWorkersPane      = "pane"
	defaultHerdrMaxPanes  = 6
	defaultHerdrWorkspace = "quartermaster workers"
	defaultHerdrIdleClose = 10 * time.Minute
)

// headless reports whether local Claude workers run headless. An empty value
// (a Config built in code rather than loaded) keeps panes.
func (c HerdrConfig) headless() bool { return c.Workers == herdrWorkersHeadless }

func (c HerdrConfig) maxPanes() int {
	if c.MaxPanes == nil {
		return defaultHerdrMaxPanes
	}
	return max(*c.MaxPanes, 0)
}

func (c HerdrConfig) workspace() string {
	if w := strings.TrimSpace(c.Workspace); w != "" {
		return w
	}
	return defaultHerdrWorkspace
}

func (c HerdrConfig) idleClose() time.Duration {
	d, err := parseReaperDuration(c.IdleClose, defaultHerdrIdleClose)
	if err != nil {
		return defaultHerdrIdleClose
	}
	return d
}

// WorkersConfig is the [workers] section: the context budget for worker
// sessions.
type WorkersConfig struct {
	// FreshContext keeps worker sessions near ContextBudgetTokens (default
	// true). A headless Claude Code worker compacts at the budget while it
	// runs and starts a fresh session, with a shift handoff, when it is
	// resumed past it; a pi-rpc worker gets the same handoff at the next
	// prompt admitted at rest. false leaves each harness to its own window.
	FreshContext *bool `toml:"fresh_context"`
	// ContextBudgetTokens is the context size a worker session may reach
	// before it is rotated (default 200000; at least 100000,
	// Claude Code's smallest auto-compact window).
	ContextBudgetTokens int `toml:"context_budget_tokens"`
}

const (
	defaultWorkerContextBudget = 200_000
	minWorkerContextBudget     = 100_000
)

func (w WorkersConfig) freshContext() bool { return w.FreshContext == nil || *w.FreshContext }

// contextBudget is the budget in tokens, or 0 when fresh_context is off.
func (w WorkersConfig) contextBudget() int {
	switch {
	case !w.freshContext():
		return 0
	case w.ContextBudgetTokens <= 0:
		return defaultWorkerContextBudget
	default:
		return w.ContextBudgetTokens
	}
}

func (c Config) validateWorkers(md *toml.MetaData) error {
	if md != nil {
		for _, k := range md.Undecoded() {
			if len(k) > 1 && k[0] == "workers" {
				return fmt.Errorf("[workers] unknown setting %q", strings.Join(k[1:], "."))
			}
		}
	}
	if v := c.Workers.ContextBudgetTokens; v != 0 && (v < minWorkerContextBudget || v > 1<<24) {
		return fmt.Errorf("[workers] context_budget_tokens must be 0 (default %d) or between %d and 16777216", defaultWorkerContextBudget, minWorkerContextBudget)
	}
	return nil
}

func (c Config) validateHerdr(md *toml.MetaData) error {
	if md != nil {
		for _, k := range md.Undecoded() {
			if len(k) > 1 && k[0] == "herdr" {
				return fmt.Errorf("[herdr] unknown setting %q", strings.Join(k[1:], "."))
			}
		}
	}
	h := c.HerdrWorkers
	switch h.Workers {
	case "", herdrWorkersHeadless, herdrWorkersPane:
	default:
		return fmt.Errorf("[herdr] workers %q: want %q or %q", h.Workers, herdrWorkersHeadless, herdrWorkersPane)
	}
	if h.MaxPanes != nil && *h.MaxPanes < 0 {
		return fmt.Errorf("[herdr] max_panes %d is negative; use 0 for no cap", *h.MaxPanes)
	}
	if _, err := parseReaperDuration(h.IdleClose, defaultHerdrIdleClose); err != nil {
		return fmt.Errorf("[herdr] idle_close %q: want a non-negative duration such as 10m (0s to disable)", h.IdleClose)
	}
	return nil
}

func (c Config) validateIgnoreChecks() error {
	for _, raw := range c.IgnoreChecks {
		if strings.TrimSpace(raw) == "" {
			return errors.New("ignore_checks contains an empty pattern")
		}
		if _, err := path.Match(strings.ToLower(raw), ""); err != nil {
			return fmt.Errorf("ignore_checks pattern %q: %w", raw, err)
		}
	}
	return nil
}

const defaultReviewSecurityRole = "security-review"

// ReviewConfig is [review] in config.toml: optional settings for
// implementer <-> reviewer ping-pong loops and path-based security-review
// role routing.
type ReviewConfig struct {
	// MaxRounds caps implementer <-> reviewer ping-pong rounds before
	// escalating to needs_me. 0 (the default) means uncapped; positive values
	// enforce a hard cap after that many rounds.
	MaxRounds int `toml:"max_rounds"`
	// SecurityPaths lists repository-relative glob patterns (supporting **
	// across directories and path.Match segment wildcards, e.g. "**/auth/**",
	// "**/iam/**", "**/.github/workflows/**", "**/migrations/**"). When any
	// changed file in a review diff matches one of these patterns, `review
	// request --spawn` selects SecurityRole if configured, else reviewer.
	SecurityPaths []string `toml:"security_paths"`
	// SecurityRole names the role selected when a diff matches SecurityPaths
	// and that role is configured (default "security-review"). Falls back to
	// "reviewer" when the role is not configured.
	SecurityRole string `toml:"security_role"`
	// AutoTrigger controls whether review:required implementer tasks
	// automatically invoke `review request --spawn` on a new clean head commit
	// (default true when unset).
	AutoTrigger *bool `toml:"auto_trigger"`
	// ReviewerMode selects who reviews a round after the first: "persistent"
	// (the default) reuses the linked reviewer task, "fresh" spawns a new
	// reviewer for every round and hands it a prompt without the prior
	// findings, and "experiment" assigns each task to one arm or the other by
	// a hash of its id so both run against the same week's work. Verdicts stay
	// pinned to exact heads under all three. See docs/reviewer-experiment.md.
	ReviewerMode string `toml:"reviewer_mode"`
	// FreshReviewerUntil ends a fresh or experiment window on its own, as a
	// YYYY-MM-DD date (the end of that day, local) or an RFC 3339 time. Rounds
	// after it are persistent again and the journal says why, so an experiment
	// nobody remembers to stop still stops.
	FreshReviewerUntil string `toml:"fresh_reviewer_until"`
	// FreshReviewerMaxPerLoop caps the reviewers one loop can spawn before it
	// reuses the last one (default 6). A loop that keeps failing review
	// shouldn't keep buying reviewers.
	FreshReviewerMaxPerLoop int `toml:"fresh_reviewer_max_per_loop"`
}

func (c ReviewConfig) effectiveMaxRounds() int {
	if c.MaxRounds > 0 {
		return c.MaxRounds
	}
	return defaultReviewMaxRounds
}

func (c ReviewConfig) effectiveSecurityRole() string {
	if c.SecurityRole != "" {
		return c.SecurityRole
	}
	return defaultReviewSecurityRole
}

func (c ReviewConfig) autoTriggerEnabled() bool {
	return desktopBool(c.AutoTrigger, true)
}

func splitGlobSegments(raw string) []string {
	s := filepath.ToSlash(raw)
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	s = strings.TrimLeft(s, "/")
	var segs []string
	for _, part := range strings.Split(s, "/") {
		if part == "" {
			continue
		}
		if part == "**" && len(segs) > 0 && segs[len(segs)-1] == "**" {
			continue
		}
		segs = append(segs, part)
	}
	return segs
}

func validateReviewPathGlob(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("[review] security_paths contains an empty pattern")
	}
	if strings.TrimSpace(raw) != raw {
		return fmt.Errorf("[review] security_paths pattern %q must not have surrounding whitespace", raw)
	}
	segs := splitGlobSegments(raw)
	if len(segs) == 0 {
		return fmt.Errorf("[review] security_paths pattern %q contains no path segments", raw)
	}
	for _, seg := range segs {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("[review] security_paths pattern %q: %w", raw, err)
		}
	}
	return nil
}

// matchPathGlob matches a repository-relative file path against a glob pattern
// supporting "**" (zero or more path segments) and path.Match segment wildcards.
func matchPathGlob(pattern, filePath string) bool {
	if validateReviewPathGlob(pattern) != nil {
		return false
	}
	patSegs := splitGlobSegments(pattern)
	pathSegs := splitGlobSegments(strings.TrimSpace(filePath))
	if len(patSegs) == 0 || len(pathSegs) == 0 {
		return false
	}
	m, n := len(patSegs), len(pathSegs)
	next := make([]bool, n+1)
	curr := make([]bool, n+1)
	next[n] = true
	for i := m - 1; i >= 0; i-- {
		clear(curr)
		if patSegs[i] == "**" {
			curr[n] = next[n]
			for j := n - 1; j >= 0; j-- {
				curr[j] = next[j] || curr[j+1]
			}
		} else {
			for j := n - 1; j >= 0; j-- {
				if ok, err := path.Match(patSegs[i], pathSegs[j]); err == nil && ok {
					curr[j] = next[j+1]
				}
			}
		}
		next, curr = curr, next
	}
	return next[0]
}

func (c Config) validateReview() error {
	r := c.Review
	if r.MaxRounds < 0 {
		return fmt.Errorf("[review] max_rounds %d is negative", r.MaxRounds)
	}
	if r.SecurityRole != "" {
		if strings.TrimSpace(r.SecurityRole) != r.SecurityRole || !roleNameRE.MatchString(r.SecurityRole) {
			return fmt.Errorf("[review] invalid security_role %q (must match ^[a-z0-9][a-z0-9_-]*$)", r.SecurityRole)
		}
	}
	for _, raw := range r.SecurityPaths {
		if err := validateReviewPathGlob(raw); err != nil {
			return err
		}
	}
	switch strings.ToLower(strings.TrimSpace(r.ReviewerMode)) {
	case "", reviewerModePersistent, reviewerModeFresh, reviewerModeExperiment:
	default:
		return fmt.Errorf("[review] reviewer_mode %q (want persistent, fresh or experiment)", r.ReviewerMode)
	}
	if _, err := parseFreshReviewerUntil(r.FreshReviewerUntil, time.Local); err != nil {
		return err
	}
	if r.FreshReviewerMaxPerLoop < 0 {
		return fmt.Errorf("[review] fresh_reviewer_max_per_loop %d is negative", r.FreshReviewerMaxPerLoop)
	}
	return nil
}

const (
	defaultNotifyTimeoutSeconds  = 5
	maxNotifyTimeoutSeconds      = 30
	defaultNotifyCooldownSeconds = 30
)

// notifyReasonTaskDone is a task that closed with no merged PR announced
// for it. desktopReasonDelegationStalled (boardhealth.go) joins the feed
// kinds here too: it always reached the desktop, but the feed dropped it,
// so a browser or a webhook never heard that work had stopped.
const notifyReasonTaskDone = "task_done"

var notifyAllEvents = []string{
	"pr_merged",
	"pr_green",
	"pr_ready",
	"needs_me",
	"blocked",
	"worker_blocked",
	notifyReasonTaskDone,
	desktopReasonDelegationStalled,
	desktopReasonQuotaPark,
	desktopReasonModelAuth,
	"inbox_runner",
}

var notifyKnownEvents = map[string]bool{
	"pr_merged":                    true,
	"pr_green":                     true,
	"pr_ready":                     true,
	"needs_me":                     true,
	"blocked":                      true,
	"worker_blocked":               true,
	notifyReasonTaskDone:           true,
	desktopReasonDelegationStalled: true,
	desktopReasonQuotaPark:         true,
	desktopReasonModelAuth:         true,
	// inbox_runner is the retired headless inbox runner's event: nothing
	// raises it now, and an older config that subscribes to it still loads.
	"inbox_runner": true,
}

// notifyFeedOnlyEvents are kinds the event feed records that a sink cannot
// subscribe to by name: a decision batch goes to every sink subscribed to
// needs_me (decision_batch.go). Kept out of notifyKnownEvents so sink
// subscriptions and `quartermaster notify status` are unchanged.
var notifyFeedOnlyEvents = map[string]bool{
	decisionBatchEvent: true,
}

// isNotifyFeedEvent reports whether kind is one the event feed keeps: a
// subscribable notify event or a feed-only one.
func isNotifyFeedEvent(kind string) bool {
	return notifyKnownEvents[kind] || notifyFeedOnlyEvents[kind]
}

// NotifyConfig is [notify] in config.toml: opt-in generic outbound notification
// sinks (webhooks and commands). Empty/disabled by default so upgrading changes
// nothing until configured.
type NotifyConfig struct {
	// Enabled turns configured outbound notification sinks on or off
	// (default true when at least one sink is configured).
	Enabled *bool `toml:"enabled"`
	// PrivateDesktop submits generic attention notices only to the local OS.
	PrivateDesktop bool                  `toml:"private_desktop"`
	Webhooks       []NotifyWebhookConfig `toml:"webhooks"`
	Commands       []NotifyCommandConfig `toml:"commands"`
}

// NotifyWebhookConfig is one [[notify.webhooks]] sink.
type NotifyWebhookConfig struct {
	Name            string            `toml:"name"`
	URL             string            `toml:"url"`
	URLEnv          string            `toml:"url_env"`
	Headers         map[string]string `toml:"headers"`
	HeaderEnvs      map[string]string `toml:"header_envs"`
	Events          []string          `toml:"events"`
	Format          string            `toml:"format"`
	TimeoutSeconds  *int              `toml:"timeout_seconds"`
	CooldownSeconds *int              `toml:"cooldown_seconds"`
}

// NotifyCommandConfig is one [[notify.commands]] sink.
type NotifyCommandConfig struct {
	Name            string   `toml:"name"`
	Argv            []string `toml:"argv"`
	Events          []string `toml:"events"`
	TimeoutSeconds  *int     `toml:"timeout_seconds"`
	CooldownSeconds *int     `toml:"cooldown_seconds"`
}

func (c NotifyConfig) hasSinks() bool {
	return c.PrivateDesktop || len(c.Webhooks) > 0 || len(c.Commands) > 0
}
func (c NotifyConfig) enabled() bool { return c.hasSinks() && desktopBool(c.Enabled, true) }

func notifyTimeout(p *int) time.Duration {
	if p == nil || *p <= 0 {
		return defaultNotifyTimeoutSeconds * time.Second
	}
	secs := min(*p, maxNotifyTimeoutSeconds)
	return time.Duration(secs) * time.Second
}

func notifyCooldown(p *int) time.Duration {
	if p == nil {
		return defaultNotifyCooldownSeconds * time.Second
	}
	if *p <= 0 {
		return 0
	}
	return time.Duration(*p) * time.Second
}

func notifyEffectiveEvents(events []string) []string {
	if events == nil {
		return slices.Clone(notifyAllEvents)
	}
	seen := make(map[string]bool, len(events))
	out := make([]string, 0, len(events))
	for _, ev := range events {
		if !seen[ev] {
			seen[ev] = true
			out = append(out, ev)
		}
	}
	return out
}

func (w NotifyWebhookConfig) effectiveFormat() string {
	if w.Format == "" {
		return "json"
	}
	return w.Format
}

func (w NotifyWebhookConfig) timeout() time.Duration    { return notifyTimeout(w.TimeoutSeconds) }
func (w NotifyWebhookConfig) cooldown() time.Duration   { return notifyCooldown(w.CooldownSeconds) }
func (w NotifyWebhookConfig) effectiveEvents() []string { return notifyEffectiveEvents(w.Events) }
func (w NotifyWebhookConfig) subscribes(event string) bool {
	return slices.Contains(w.effectiveEvents(), event)
}

func (c NotifyCommandConfig) timeout() time.Duration    { return notifyTimeout(c.TimeoutSeconds) }
func (c NotifyCommandConfig) cooldown() time.Duration   { return notifyCooldown(c.CooldownSeconds) }
func (c NotifyCommandConfig) effectiveEvents() []string { return notifyEffectiveEvents(c.Events) }
func (c NotifyCommandConfig) subscribes(event string) bool {
	return slices.Contains(c.effectiveEvents(), event)
}

var httpHeaderNameRE = regexp.MustCompile(`^[!#$%&'*+\-.^_` + "`" + `|~0-9A-Za-z]+$`)

func validateNotifyURL(raw string) (*url.URL, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, errors.New("URL must be non-empty without surrounding whitespace")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("invalid URL syntax")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		if scheme == "" {
			return nil, errors.New("URL must include http:// or https:// scheme")
		}
		return nil, fmt.Errorf("disallowed URL scheme %q (only http and https are allowed)", scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("URL must include a host")
	}
	return u, nil
}

func validateNotifySinkCommon(kind, name string, events []string, timeoutSec, cooldownSec *int, seen map[string]bool) error {
	if name == "" || strings.TrimSpace(name) != name {
		return fmt.Errorf("[notify.%s] name must be non-empty without surrounding whitespace", kind)
	}
	if seen[name] {
		return fmt.Errorf("[notify] duplicate sink name %q", name)
	}
	seen[name] = true
	if events != nil && len(events) == 0 {
		return fmt.Errorf("[notify.%s %q] events must not be empty (omit to subscribe to all events)", kind, name)
	}
	for _, ev := range events {
		if !notifyKnownEvents[ev] {
			return fmt.Errorf("[notify.%s %q] unknown event %q", kind, name, ev)
		}
	}
	if timeoutSec != nil && *timeoutSec < 0 {
		return fmt.Errorf("[notify.%s %q] timeout_seconds %d is negative", kind, name, *timeoutSec)
	}
	if cooldownSec != nil && *cooldownSec < 0 {
		return fmt.Errorf("[notify.%s %q] cooldown_seconds %d is negative; use 0 to disable cooldown", kind, name, *cooldownSec)
	}
	return nil
}

func (c Config) validateNotify() error {
	seen := make(map[string]bool, len(c.Notify.Webhooks)+len(c.Notify.Commands))
	if c.Notify.PrivateDesktop {
		if c.Desktop.enabled() {
			return errors.New("[notify] private_desktop requires [desktop] enabled = false to prevent duplicate or detailed desktop alerts")
		}
		seen[privateDesktopSinkName] = true
	}
	for _, w := range c.Notify.Webhooks {
		if err := validateNotifySinkCommon("webhooks", w.Name, w.Events, w.TimeoutSeconds, w.CooldownSeconds, seen); err != nil {
			return err
		}
		hasURL := strings.TrimSpace(w.URL) != ""
		hasURLEnv := strings.TrimSpace(w.URLEnv) != ""
		if hasURL == hasURLEnv {
			return fmt.Errorf("[notify.webhooks %q] set exactly one of url or url_env", w.Name)
		}
		if hasURL {
			if _, err := validateNotifyURL(w.URL); err != nil {
				return fmt.Errorf("[notify.webhooks %q] url: %v", w.Name, err)
			}
		}
		if hasURLEnv && !envNameRE.MatchString(w.URLEnv) {
			return fmt.Errorf("[notify.webhooks %q] invalid url_env %q", w.Name, w.URLEnv)
		}
		if w.Format != "" && w.Format != "json" && w.Format != "text" {
			return fmt.Errorf("[notify.webhooks %q] unknown format %q (want json or text)", w.Name, w.Format)
		}
		headerKeys := make(map[string]string, len(w.Headers)+len(w.HeaderEnvs))
		for k, v := range w.Headers {
			if !httpHeaderNameRE.MatchString(k) {
				return fmt.Errorf("[notify.webhooks %q] invalid header name %q", w.Name, k)
			}
			if strings.ContainsAny(v, "\r\n") {
				return fmt.Errorf("[notify.webhooks %q] header %q value must not contain CR or LF", w.Name, k)
			}
			canon := http.CanonicalHeaderKey(k)
			if prev, dup := headerKeys[canon]; dup {
				return fmt.Errorf("[notify.webhooks %q] duplicate header %q (conflicts with %q)", w.Name, k, prev)
			}
			headerKeys[canon] = k
		}
		for k, envVar := range w.HeaderEnvs {
			if !httpHeaderNameRE.MatchString(k) {
				return fmt.Errorf("[notify.webhooks %q] invalid header_envs header name %q", w.Name, k)
			}
			if !envNameRE.MatchString(envVar) {
				return fmt.Errorf("[notify.webhooks %q] header_envs[%q] invalid env var %q", w.Name, k, envVar)
			}
			canon := http.CanonicalHeaderKey(k)
			if prev, dup := headerKeys[canon]; dup {
				return fmt.Errorf("[notify.webhooks %q] header %q conflicts with %q", w.Name, k, prev)
			}
			headerKeys[canon] = k
		}
	}
	for _, cmd := range c.Notify.Commands {
		if err := validateNotifySinkCommon("commands", cmd.Name, cmd.Events, cmd.TimeoutSeconds, cmd.CooldownSeconds, seen); err != nil {
			return err
		}
		if len(cmd.Argv) == 0 || strings.TrimSpace(cmd.Argv[0]) == "" {
			return fmt.Errorf("[notify.commands %q] argv must be non-empty", cmd.Name)
		}
	}
	return nil
}

// TapRemoteRunPolicy is a retired [tap.v1_remote_run_policies] entry, kept
// only so a config that still has one is refused with a clear error.
type TapRemoteRunPolicy struct {
	Device       string   `toml:"device"`
	AllowGoal    bool     `toml:"allow_goal"`
	AllowedVerbs []string `toml:"allowed_verbs"` // subset of ["MERGE", "DISPATCH"]; CLOSE/ANSWER forbidden
	AllowCancel  bool     `toml:"allow_cancel"`
	// CancelTargetKinds restricts H3 object-specific cancel target kinds for
	// this device (subset of "run", "effect_slot", "pending_submission",
	// "message_delivery"). Defaults to ["run", "effect_slot"] when AllowCancel
	// is true. Human-answer / decision_presentation cancellation is never allowed.
	CancelTargetKinds []string `toml:"cancel_target_kinds"`
	// AllowedTasks optionally restricts run submissions and cancellations to an
	// explicit set of task IDs. Empty allows any task within the device's role.
	// LegacyAllowedTasks is its old spelling, allowed_beads, folded on here at
	// load (compat_config.go). The table stays retired either way.
	AllowedTasks       []string `toml:"allowed_tasks"`
	LegacyAllowedTasks []string `toml:"allowed_beads"` // compat: issue 447
	// CancelOwnOnly restricts POST /v1/runs/{id}/cancel to runs submitted by
	// this same device principal.
	CancelOwnOnly bool `toml:"cancel_own_only"`
}

// TapConfig is [tap]: the approval-tap endpoint the ticker runs. Devices are
// the Tailscale node names (the part before the tailnet domain) allowed to
// tap; a tap from anywhere else, this machine included, is refused. The
// listener binds this machine's Tailscale IPv4 only. Devices must be
// human-only: a worker host's tailnet_node is refused here and in
// ExclusiveNonAgentDevices (validateTapHumanOnlyDevices).
type TapConfig struct {
	Enabled bool     `toml:"enabled"`
	Port    int      `toml:"port"` // 0 takes defaultTapPort
	Devices []string `toml:"devices"`
	// Standalone hands the tap server to its own supervised service
	// (`quartermaster tap service install`, which runs `tap serve`): the
	// ticker then leaves the listener alone, so restarting either one never
	// restarts the other. False (default) keeps the server in the ticker.
	// The ticker reads it once, when it starts.
	Standalone bool `toml:"standalone"`
	// V1DecisionAnswerEnabled is retired with the /v1 decision write routes;
	// setting it fails config loading (validateRetiredTapV1Keys).
	V1DecisionAnswerEnabled bool `toml:"v1_decision_answer_enabled"`
	// ExclusiveNonAgentDevices names allowlisted Tailscale devices positively
	// verified to have exclusive non-agent operator custody (a subset of
	// Devices).
	ExclusiveNonAgentDevices []string `toml:"exclusive_non_agent_devices"`
	// V1RemoteRunsEnabled, V1RemoteRunAllowedVerbs and V1RemoteRunPolicies
	// are retired with the /v1 run write routes; setting any of them fails
	// config loading (validateRetiredTapV1Keys).
	V1RemoteRunsEnabled     bool                 `toml:"v1_remote_runs_enabled"`
	V1RemoteRunAllowedVerbs []string             `toml:"v1_remote_run_allowed_verbs"`
	V1RemoteRunPolicies     []TapRemoteRunPolicy `toml:"v1_remote_run_policies"`

	// TLS enables opt-in Tailscale HTTPS on the tap/desk listener (TLS >= 1.2).
	// When false (default), the listener serves HTTP on the Tailscale IPv4
	// address and all generated tap/desk URLs use http://. When true, the
	// server serves https:// using this node's Tailscale MagicDNS certificate
	// (via LocalAPI / tailscale cert, or explicit tls_cert_file + tls_key_file)
	// and fails closed at startup if no valid certificate can be loaded.
	TLS         bool   `toml:"tls"`
	TLSDomain   string `toml:"tls_domain"`    // optional MagicDNS hostname override
	TLSCertFile string `toml:"tls_cert_file"` // optional PEM certificate file (must pair with tls_key_file)
	TLSKeyFile  string `toml:"tls_key_file"`  // optional PEM private key file (must pair with tls_cert_file)

	// SelfHostWebAuthn enables the opt-in W3C WebAuthn (FIDO2 passkey) gate
	// for self-host browser access to /desk and approvals. Off by default:
	// checkSelfHostIP remains unconditionally fail-closed. Requires enabled =
	// true, tls = true, and at least one enrolled operator passkey in
	// <state>/tap/passkeys.json.
	SelfHostWebAuthn           bool   `toml:"self_host_webauthn"`
	SelfHostWebAuthnRPID       string `toml:"self_host_webauthn_rp_id"`       // optional RP ID override (defaults to TLS MagicDNS hostname)
	SelfHostWebAuthnSessionTTL string `toml:"self_host_webauthn_session_ttl"` // optional Go duration (default "8h", min "1m", max "24h")
	SelfHostWebAuthnRequireUV  bool   `toml:"self_host_webauthn_require_uv"`  // require User Verification (UV) in addition to User Presence (UP)
	// PasskeyPerDecision is when an unlocked self-host passkey session must
	// also sign each decision: "all" (every one), "critical" (default:
	// only the high-impact ones) or "session" (none: unlocking the session
	// is the one passkey; tap_passkey_policy.go).
	PasskeyPerDecision string `toml:"passkey_per_decision"`
}

func (c TapConfig) port() int {
	if c.Port == 0 {
		return defaultTapPort
	}
	return c.Port
}

const (
	defaultSelfHostWebAuthnSessionTTL = 8 * time.Hour
	minSelfHostWebAuthnSessionTTL     = 1 * time.Minute
	maxSelfHostWebAuthnSessionTTL     = 24 * time.Hour
)

func (c TapConfig) selfHostSessionTTL() time.Duration {
	raw := strings.TrimSpace(c.SelfHostWebAuthnSessionTTL)
	if raw == "" {
		return defaultSelfHostWebAuthnSessionTTL
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < minSelfHostWebAuthnSessionTTL || d > maxSelfHostWebAuthnSessionTTL {
		return defaultSelfHostWebAuthnSessionTTL
	}
	return d
}

func normalizeTapHostname(raw string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
}

func webAuthnRPIDMatchesHost(rpID, host string) bool {
	rpID = normalizeTapHostname(rpID)
	host = normalizeTapHostname(host)
	if rpID == "" || host == "" {
		return false
	}
	return host == rpID || strings.HasSuffix(host, "."+rpID)
}

func validateTapTLS(t TapConfig) error {
	certFile := strings.TrimSpace(t.TLSCertFile)
	keyFile := strings.TrimSpace(t.TLSKeyFile)
	if (certFile == "") != (keyFile == "") {
		return errors.New("[tap] tls_cert_file and tls_key_file must both be set together")
	}
	if certFile != "" && !t.TLS {
		return errors.New("[tap] tls_cert_file and tls_key_file require [tap] tls = true")
	}
	if rawDomain := strings.TrimSpace(t.TLSDomain); rawDomain != "" {
		if !t.TLS {
			return errors.New("[tap] tls_domain requires [tap] tls = true")
		}
		if !isMagicDNSHostname(normalizeTapHostname(rawDomain)) {
			return fmt.Errorf("[tap] tls_domain %q must be a valid fully qualified hostname", rawDomain)
		}
	}
	return nil
}

func validateTapSelfHostWebAuthn(t TapConfig) error {
	if t.SelfHostWebAuthn {
		if !t.Enabled {
			return errors.New("[tap] self_host_webauthn requires [tap] enabled = true")
		}
		if !t.TLS {
			return errors.New("[tap] self_host_webauthn requires [tap] tls = true")
		}
	}
	if rawRP := strings.TrimSpace(t.SelfHostWebAuthnRPID); rawRP != "" {
		if !t.SelfHostWebAuthn {
			return errors.New("[tap] self_host_webauthn_rp_id requires [tap] self_host_webauthn = true")
		}
		rp := normalizeTapHostname(rawRP)
		if !isMagicDNSHostname(rp) {
			return fmt.Errorf("[tap] self_host_webauthn_rp_id %q must be a valid domain name (not an IP address or URL)", rawRP)
		}
		if rawDomain := strings.TrimSpace(t.TLSDomain); rawDomain != "" && !webAuthnRPIDMatchesHost(rp, rawDomain) {
			return fmt.Errorf("[tap] self_host_webauthn_rp_id %q is not a valid domain suffix for tls_domain %q", rawRP, rawDomain)
		}
	}
	if rawTTL := strings.TrimSpace(t.SelfHostWebAuthnSessionTTL); rawTTL != "" {
		if !t.SelfHostWebAuthn {
			return errors.New("[tap] self_host_webauthn_session_ttl requires [tap] self_host_webauthn = true")
		}
		d, err := time.ParseDuration(rawTTL)
		if err != nil {
			return fmt.Errorf("[tap] self_host_webauthn_session_ttl %q is not a valid duration: %w", rawTTL, err)
		}
		if d < minSelfHostWebAuthnSessionTTL || d > maxSelfHostWebAuthnSessionTTL {
			return fmt.Errorf("[tap] self_host_webauthn_session_ttl %s must be between %s and %s", d, minSelfHostWebAuthnSessionTTL, maxSelfHostWebAuthnSessionTTL)
		}
	}
	if t.SelfHostWebAuthnRequireUV && !t.SelfHostWebAuthn {
		return errors.New("[tap] self_host_webauthn_require_uv requires [tap] self_host_webauthn = true")
	}
	return nil
}

func validateTapTLSAndWebAuthn(t TapConfig) error {
	if err := validateTapTLS(t); err != nil {
		return err
	}
	return validateTapSelfHostWebAuthn(t)
}

// validateRetiredTapV1Keys refuses the retired /v1 write-route keys. The
// routes they enabled (POST /v1/decisions/{id}/confirm and /answer, POST
// /v1/runs and POST /v1/runs/{id}/cancel) needed the retired authoritative_v2
// authority and only ever refused; they are no longer served. The keys stay
// decodable so a config that still sets them gets this error, not a silent
// no-op.
func validateRetiredTapV1Keys(t TapConfig) error {
	var key string
	switch {
	case t.V1DecisionAnswerEnabled:
		key = "v1_decision_answer_enabled"
	case t.V1RemoteRunsEnabled:
		key = "v1_remote_runs_enabled"
	case len(t.V1RemoteRunAllowedVerbs) > 0:
		key = "v1_remote_run_allowed_verbs"
	case len(t.V1RemoteRunPolicies) > 0:
		key = "v1_remote_run_policies"
	default:
		return nil
	}
	return fmt.Errorf("[tap] %s has been retired with the /v1 write routes, which needed the retired authoritative_v2 authority; remove it (the read-only /v1 routes need no setting)", key)
}

// validateTap fails closed: an enabled tap endpoint with no device allowlist
// would take a tap from any tailnet node holding a link.
func (c Config) validateTap() error {
	t := c.Tap
	if t.Port < 0 || t.Port > 65535 {
		return fmt.Errorf("[tap] port %d is out of range", t.Port)
	}
	switch t.PasskeyPerDecision {
	case "", passkeyPerDecisionAll, passkeyPerDecisionCritical, passkeyPerDecisionSession:
	default:
		return fmt.Errorf("[tap] passkey_per_decision %q must be %q, %q or %q", t.PasskeyPerDecision, passkeyPerDecisionAll, passkeyPerDecisionCritical, passkeyPerDecisionSession)
	}
	if err := validateTapTLSAndWebAuthn(t); err != nil {
		return err
	}
	if t.Enabled && len(t.Devices) == 0 && !t.SelfHostWebAuthn {
		return errors.New("[tap] enabled needs devices: the Tailscale node names allowed to tap (see `tailscale status`)")
	}
	if err := c.validateTapHumanOnlyDevices(); err != nil {
		return err
	}
	for _, d := range t.ExclusiveNonAgentDevices {
		short := nodeShortName(strings.TrimSpace(d))
		if short == "" {
			return errors.New("[tap] exclusive_non_agent_devices entries must be non-empty Tailscale node names")
		}
		if len(t.Devices) > 0 && !tapDeviceAllowed(t.Devices, short) {
			return fmt.Errorf("[tap] exclusive_non_agent_devices entry %q must also appear in [tap] devices", d)
		}
	}
	return validateRetiredTapV1Keys(t)
}

// validateTapHumanOnlyDevices refuses a worker host's tailnet node in [tap]
// devices or exclusive_non_agent_devices. A listed device is trusted as the
// operator, so both lists must name human-only devices that run no agents,
// and a worker host runs agents. It runs whether or not [tap] is enabled, so
// turning [tap] on later never activates an unchecked list. Static config only knows the
// nodes [hosts.<name>] tailnet_node names: passing proves nothing about a
// host without one, or about other devices (see docs/approval-taps.md).
func (c Config) validateTapHumanOnlyDevices() error {
	for _, list := range []struct {
		field   string
		entries []string
	}{
		{"devices", c.Tap.Devices},
		{"exclusive_non_agent_devices", c.Tap.ExclusiveNonAgentDevices},
	} {
		for _, d := range list.entries {
			if host, ok := c.workerHostOnNode(d); ok {
				return fmt.Errorf("[tap] %s entry %q is worker host %q's tailnet node (hosts.%s.tailnet_node = %q): worker hosts run agents, and [tap] devices must be human-only", list.field, d, host, host, c.Hosts[host].TailnetNode)
			}
		}
	}
	return nil
}

// WaitAuthorityConfig is [authority]. Only mode is read: unset or
// "local_store" (the same thing); "authoritative_v2" is retired and fails
// loading. The other keys configured custody for the retired mode and are
// accepted and ignored so older configs still load.
type WaitAuthorityConfig struct {
	Mode                  string                 `toml:"mode"`
	InstallationID        string                 `toml:"installation_id"`
	HistoryLineage        string                 `toml:"history_lineage"`
	Epoch                 uint64                 `toml:"epoch"`
	ConfiguredOperatorUID *uint32                `toml:"configured_operator_uid"`
	WorkerUIDs            []uint32               `toml:"worker_uids"`
	OperatorKeys          []OperatorKeyConfig    `toml:"operator_keys"`
	OperatorSockets       []OperatorSocketConfig `toml:"operator_sockets"`
}

// OperatorKeyConfig is a retired [[authority.operator_keys]] entry, decoded
// and ignored.
type OperatorKeyConfig struct {
	OperatorChannelID string `toml:"operator_channel_id"`
	Scope             string `toml:"scope"`
	Algorithm         string `toml:"algorithm"`
	PublicKeyHex      string `toml:"public_key_hex"`
	OperatorName      string `toml:"operator_name"`
}

// OperatorSocketConfig is a retired [[authority.operator_sockets]] entry,
// decoded and ignored.
type OperatorSocketConfig struct {
	OperatorChannelID string `toml:"operator_channel_id"`
	Scope             string `toml:"scope"`
	SocketPath        string `toml:"socket_path"`
	Mode              uint32 `toml:"mode"`
	OperatorName      string `toml:"operator_name"`
}

// retiredAuthorityModeErr refuses [authority] mode = "authoritative_v2". The
// mode never had a provisioned authority behind it: with it set, answers,
// operator closes and other operator writes only failed as unprovisioned. It
// is retired rather than ignored so a config that asks for it does not
// silently run without it.
func retiredAuthorityModeErr(raw string) error {
	return fmt.Errorf("[authority] mode = %q has been retired (it had no provisioned authority and only refused answers, operator closes and other operator writes); remove it or set %q", raw, WorkAuthorityLocalStore)
}

func (c Config) validateAuthority() error {
	mode := strings.TrimSpace(c.Authority.Mode)
	if mode == WorkAuthorityV2 {
		return retiredAuthorityModeErr(c.Authority.Mode)
	}
	if mode != "" && mode != WorkAuthorityLocalStore {
		return fmt.Errorf("[authority] unsupported mode %q (want %q or unset)", mode, WorkAuthorityLocalStore)
	}
	return nil
}

type AgentConfig struct {
	// Args go to the agent's own CLI on every start, dispatch and resume.
	Args []string `toml:"args"`
	// CoordinatorArgs replace Args when this kind runs the coordinator, such
	// as a different model from the workers'; unset uses Args.
	CoordinatorArgs []string `toml:"coordinator_args"`
	// Thinking optionally sets the default worker thinking/effort level for
	// this agent kind (overridden by a role's calibrated or configured level).
	Thinking string `toml:"thinking"`
	// Effort is an alias for Thinking; set at most one.
	Effort string `toml:"effort"`
	// CoordinatorThinking optionally sets the coordinator's thinking/effort
	// level ("inherit" clears any worker Thinking/Effort on the coordinator).
	CoordinatorThinking string `toml:"coordinator_thinking"`
	// CoordinatorEffort is an alias for CoordinatorThinking; set at most one.
	CoordinatorEffort string `toml:"coordinator_effort"`
	// BypassArgs are the arguments that turn this kind's own permission
	// checks off. Quartermaster never adds them; it only recognizes a worker
	// started with them before the dial left, so the ticker can relaunch it.
	// Unset takes the kind's default.
	BypassArgs []string `toml:"bypass_args"`
	// Env is "NAME=value" pairs exported in the agent's pane before it
	// starts, after the actor and tasks directory, on every host.
	Env []string `toml:"env"`
	// Ask (pi only) lists the bash commands, as regular expressions, that a
	// worker asks quartermaster about when a guard hook would ask the user,
	// instead of blocking them: the question shows in the inbox and
	// `quartermaster prompt`, and `quartermaster answer` answers it. Empty,
	// the default, asks about nothing. A hook's deny still blocks.
	Ask []string `toml:"ask"`
	// AskTimeout (pi only) is how long a worker waits for that answer before
	// it blocks the command anyway (default 10m).
	AskTimeout string `toml:"ask_timeout"`
	// The pi virtual-model router (pi/router.ts, docs/pi.md): the ordered
	// physical model chains quartermaster/worker-auto and
	// quartermaster/coordinator-auto route through (defaulting to
	// Antigravity Neon XHigh, then Claude, then OpenAI), optional per-model
	// :thinking suffixes (e.g. anthropic/claude-opus-5-5:high), global
	// switch/recover headroom thresholds (percent left in the tightest live
	// window), and optional per-provider threshold/recover overrides under
	// [agents.pi.router_providers.<provider>]. router_worker_model,
	// router_coordinator_model and router_fallback_model remain supported
	// for backward compatibility.
	RouterWorkerModels      []string                        `toml:"router_worker_models"`
	RouterCoordinatorModels []string                        `toml:"router_coordinator_models"`
	RouterWorkerModel       string                          `toml:"router_worker_model"`
	RouterCoordinatorModel  string                          `toml:"router_coordinator_model"`
	RouterFallbackModel     string                          `toml:"router_fallback_model"`
	RouterThreshold         *float64                        `toml:"router_threshold"`
	RouterRecover           *float64                        `toml:"router_recover"`
	RouterProviders         map[string]RouterProviderConfig `toml:"router_providers"`
	// RouterRoutineModels are the cheaper seats routine roles route through
	// first (docs/pi.md, "Budget"); the worker chain follows them as a last
	// resort. Unset, it is a built-in cheaper chain while the worker chain is
	// the default, and the configured worker chain itself otherwise, so a
	// hand-set worker chain keeps holding every worker.
	RouterRoutineModels []string `toml:"router_routine_models"`
	// RouterPin routes every quartermaster virtual model, for every role,
	// to this one physical model: it wins over the chains, the seats and the
	// budget, until it is cleared (`quartermaster router pin`/`unpin`).
	RouterPin string `toml:"router_pin"`
	// RouterBudget is [agents.pi.router_budget]: which roles keep frontier
	// seats and how much of each provider routine work leaves them.
	RouterBudget *RouterBudgetConfig `toml:"router_budget"`
}

// RouterBudgetConfig is [agents.pi.router_budget], the pi router's budget
// policy (docs/pi.md, "Budget").
type RouterBudgetConfig struct {
	// Enabled turns seats and pacing on (default true); false routes every
	// role through its worker or coordinator chain, as before the budget.
	Enabled *bool `toml:"enabled"`
	// FrontierRoles keep the worker and coordinator chains: review,
	// planning and verification. "coordinator" and "desk" name those
	// sessions; every other worker role is routine. Default coordinator,
	// desk, reviewer, investigator, rollout.
	FrontierRoles []string `toml:"frontier_roles"`
	// Reserve is the percent of each provider routine work leaves for the
	// frontier roles: routine work prefers a provider whose fresh reading is
	// above it and on pace to last until its window resets (default 40).
	Reserve *float64 `toml:"reserve"`
}

// RouterProviderConfig is [agents.pi.router_providers.<provider>]: optional
// per-provider headroom thresholds for the pi virtual-model router. Omitted
// bounds inherit [agents.pi] router_threshold / router_recover.
type RouterProviderConfig struct {
	Threshold *float64 `toml:"threshold"`
	Recover   *float64 `toml:"recover"`
}

// defaultAgentArgs apply to a kind when [agents.<kind>] args is unset. Muse's
// sandbox scrubs the environment (the tasks directory) and blocks gh's
// credentials, so a sandboxed Muse worker can't use bd or open a PR. Its :auto-review profile
// keeps the approval judge but lets the judge, not a human, decide, so an
// unattended worker doesn't wait on a prompt nobody is watching. agy's Auto
// mode is the same idea (a review judge for commands that would leave its
// sandbox); it is agy's own default, pinned here so a saved /config mode
// such as plan doesn't silently turn a worker into a planner.
var defaultAgentArgs = map[string][]string{
	"agy":  {"--mode", "auto"},
	"muse": {"--disable-sandbox", "--permission-profile", ":auto-review"},
	// pi: --approve trusts the worktree's own .pi resources, since a fresh
	// worktree has no saved trust decision to skip the prompt with. The
	// model is quartermaster's virtual auto model: Antigravity Neon XHigh
	// first, failing over through Claude and OpenAI on low quota or errors
	// (pi/router.ts). A physical --model in [agents.pi] args opts out.
	"pi": {"--approve", "--model", piWorkerVirtualModel},
}

// defaultCoordinatorArgs apply when a kind runs the coordinator and neither
// coordinator_args nor args is set.
var defaultCoordinatorArgs = map[string][]string{
	"pi": {"--approve", "--model", piCoordinatorVirtualModel},
}

// defaultBypassArgs are each kind's switch for its own permission checks,
// recognized so a worker started with them can be relaunched without.
var defaultBypassArgs = map[string][]string{
	"claude": {"--dangerously-skip-permissions"},
	"codex":  {"--dangerously-bypass-approvals-and-sandbox"},
}

// agentEnv is the shell command that exports what an agent's pane needs
// before it starts: the actor, so the agent acts as its kind, and the tasks
// directory where one still means something. Muse has nowhere of its own to
// set these, and its hooks and unsandboxed shell inherit the pane's
// environment.
//
// Under Postgres the tasks directory stays out, locally and remotely alike,
// and a stale one is unset rather than inherited. A remote host exports
// QUARTERMASTER_STORE=postgres and QUARTERMASTER_STORE_BUNDLE=/run/qm-secrets/pg
// for direct mTLS access instead.
func (c Config) agentEnv(kind string) string { return c.agentEnvOn(localHost, kind) }

func (c Config) agentEnvOn(host, kind string) string {
	backend, err := c.resolvedStoreBackend(os.Getenv)
	pg := err == nil && backend == storeBackendPG
	cmd := "export " + actorEnvShell(kind)
	switch {
	case host == localHost && pg:
		cmd = unsetTasksDirShell + " && " + cmd
	case host != localHost && pg && c.storeAccess(host) == storeAccessTailnetMTLS:
		cmd = unsetTasksDirShell + " && " + cmd + remoteStoreBundlePaneEnv()
	case c.TasksDir != "" && host == localHost && err == nil:
		cmd += " " + tasksDirEnvShell(c.TasksDir)
	}
	for _, e := range c.Agents[kind].Env {
		k, v, _ := strings.Cut(e, "=")
		if isConfigEnvName(k) {
			continue // validateAgents refuses these; don't trust a code-built config
		}
		cmd += " " + k + "=" + shellQuote(v)
	}
	return cmd
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (c Config) validateAgentThinking(kind string) error {
	a, ok := c.Agents[kind]
	if !ok {
		return nil
	}
	scope := fmt.Sprintf("[agents.%s]", kind)
	if _, _, err := validateThinkingPair(scope, kind, "thinking", a.Thinking, "effort", a.Effort); err != nil {
		return err
	}
	if _, _, err := validateThinkingPair(scope, kind, "coordinator_thinking", a.CoordinatorThinking, "coordinator_effort", a.CoordinatorEffort); err != nil {
		return err
	}
	return nil
}

func (c Config) validateDeskThinking(kind string) error {
	if _, _, err := validateThinkingPair("[delegated]", kind, "desk_thinking", c.DelegatedConfig.DeskThinking, "desk_effort", c.DelegatedConfig.DeskEffort); err != nil {
		return err
	}
	return c.validateAgentThinking(kind)
}

// validateAgents checks each [agents.<kind>] env entry is NAME=value with a
// name the shell can export unquoted. The actor and the tasks directory are
// quartermaster's to set, under either spelling: a remote pane must not get
// a tasks directory, and setting one spelling here would disagree with the
// other one quartermaster exports.
func (c Config) validateAgents() error {
	if c.WorkerBackend != "" && c.WorkerBackend != "herdr" && c.WorkerBackend != rpcBackend {
		return fmt.Errorf("unknown worker_backend %q (herdr or pi-rpc)", c.WorkerBackend)
	}
	if err := c.validatePiAsk(); err != nil {
		return err
	}
	if err := c.validatePiRouter(); err != nil {
		return err
	}
	for _, kind := range slices.Sorted(maps.Keys(c.Agents)) {
		if err := c.validateAgentThinking(kind); err != nil {
			return err
		}
		a := c.Agents[kind]
		for _, e := range a.Env {
			k, _, ok := strings.Cut(e, "=")
			if !ok || !envNameRE.MatchString(k) {
				return fmt.Errorf("[agents.%s] env: %q is not NAME=value", kind, e)
			}
			if isConfigEnvName(k) {
				return fmt.Errorf("[agents.%s] env: quartermaster sets %s itself", kind, k)
			}
		}
	}
	return nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// agentArgs is what a kind starts with: its configured args (else the
// default), any kind-level thinking/effort setting, its bypass args when
// bypass, then extra, such as a resume subcommand. Configured args go first
// because codex takes its root options before a subcommand.
func (c Config) agentArgs(kind string, extra ...string) []string {
	args := defaultAgentArgs[kind]
	var thinking string
	if a, ok := c.Agents[kind]; ok {
		if a.Args != nil {
			args = a.Args
		}
		if val, set := resolveThinkingPair(a.Thinking, a.Effort); set {
			thinking = val
		}
	}
	args = slices.Clone(args)
	if thinking != "" {
		args = setThinkingArg(kind, args, thinking)
	}
	return append(args, extra...)
}

func (c Config) coordinatorBaseArgs(kind string) []string {
	if a, ok := c.Agents[kind]; ok {
		if a.CoordinatorArgs != nil {
			return slices.Clone(a.CoordinatorArgs)
		}
		if a.Args != nil {
			return slices.Clone(a.Args)
		}
	}
	if defaultCoordinatorArgs[kind] != nil {
		return slices.Clone(defaultCoordinatorArgs[kind])
	}
	return slices.Clone(defaultAgentArgs[kind])
}

// coordinatorArgs is what a kind starts the coordinator with: its
// coordinator_args if set, else its default coordinator args when args is
// unset, else what a worker of that kind starts with, plus any configured
// coordinator thinking/effort setting. The coordinator never gets bypass args.
func (c Config) coordinatorArgs(kind string) []string {
	args := c.coordinatorBaseArgs(kind)
	if a, ok := c.Agents[kind]; ok {
		if coordVal, coordSet := resolveThinkingPair(a.CoordinatorThinking, a.CoordinatorEffort); coordSet {
			if coordVal != "" {
				args = setThinkingArg(kind, args, coordVal)
			}
		} else if a.CoordinatorArgs == nil {
			if workerVal, workerSet := resolveThinkingPair(a.Thinking, a.Effort); workerSet && workerVal != "" {
				args = setThinkingArg(kind, args, workerVal)
			}
		}
	}
	return args
}

// deskArgs is what a kind starts the delegated desk session with:
// coordinatorArgs unless [delegated] desk_thinking / desk_effort overrides
// (or clears via "inherit") the thinking/effort flag.
func (c Config) deskArgs(kind string) []string {
	if deskVal, deskSet := resolveThinkingPair(c.DelegatedConfig.DeskThinking, c.DelegatedConfig.DeskEffort); deskSet {
		args := c.coordinatorBaseArgs(kind)
		if deskVal != "" {
			args = setThinkingArg(kind, args, deskVal)
		}
		return args
	}
	return c.coordinatorArgs(kind)
}

func (c Config) bypassArgs(kind string) []string {
	if a, ok := c.Agents[kind]; ok && a.BypassArgs != nil {
		return a.BypassArgs
	}
	return defaultBypassArgs[kind]
}

const (
	defaultOperatorName   = "human"
	legacyOperatorAlias   = "TJ"
	defaultFallbackPrefix = "qm/"
)

var reservedOperatorNames = []string{
	"coordinator",
	"worker",
	"ticker",
	"inbox-runner",
	"dial",
	"reviewer",
}

// currentUsername resolves the current OS username for deriving the default
// branch_prefix; tests override it to cover arbitrary usernames and failures.
var currentUsername = func() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.Username, nil
}

// sanitizeBranchPrefix converts an OS username into a safe lowercase git
// branch prefix "<user>/", falling back to "qm/" when unavailable or empty.
func sanitizeBranchPrefix(username string) string {
	if idx := strings.LastIndexAny(username, `\/`); idx >= 0 {
		username = username[idx+1:]
	}
	username = strings.ToLower(strings.TrimSpace(username))
	var b strings.Builder
	for _, r := range username {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	s := b.String()
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", ".")
	}
	for {
		trimmed := strings.TrimRight(s, ".-")
		if strings.HasSuffix(trimmed, ".lock") {
			s = strings.TrimSuffix(trimmed, ".lock")
			continue
		}
		s = trimmed
		break
	}
	s = strings.Trim(s, ".-")
	if s == "" || s == "_" {
		return defaultFallbackPrefix
	}
	return s + "/"
}

func defaultBranchPrefix() string {
	name, err := currentUsername()
	if err != nil {
		return defaultFallbackPrefix
	}
	return sanitizeBranchPrefix(name)
}

// operatorName returns the configured human operator name, or "human" when
// operator is unset.
func (c Config) operatorName() string {
	if s := strings.TrimSpace(c.Operator); s != "" {
		return s
	}
	return defaultOperatorName
}

// isOperator reports whether by identifies the human operator. It accepts
// "human", "operator", the configured Operator (when non-empty), and the
// backwards-compatible legacy "TJ" alias.
func (c Config) isOperator(by string) bool {
	by = strings.TrimSpace(by)
	if by == "" {
		return false
	}
	if by == defaultOperatorName || by == "operator" || by == legacyOperatorAlias {
		return true
	}
	if op := strings.TrimSpace(c.Operator); op != "" && by == op {
		return true
	}
	return false
}

func (c Config) validateOperator() error {
	op := strings.TrimSpace(c.Operator)
	if op == "" {
		return nil
	}
	for _, r := range op {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("operator %q contains control characters", c.Operator)
		}
	}
	lower := strings.ToLower(op)
	if slices.Contains(reservedOperatorNames, lower) {
		return fmt.Errorf("operator %q conflicts with reserved automated actor name", op)
	}
	return nil
}

// answeredByOperatorActor reports whether line credits the human operator
// immediately after "[<hash>] by " (never matching trailing prose) and returns
// the matched actor token.
func (c Config) answeredByOperatorActor(line, hash string) (string, bool) {
	if hash == "" {
		return "", false
	}
	needle := "[" + hash + "] by "
	_, after, ok := strings.Cut(line, needle)
	if !ok {
		return "", false
	}
	if op := strings.TrimSpace(c.Operator); op != "" {
		if rest, ok := strings.CutPrefix(after, op); ok && isActorDelimiter(rest) {
			return op, true
		}
	}
	for _, alias := range []string{defaultOperatorName, "operator", legacyOperatorAlias} {
		if rest, ok := strings.CutPrefix(after, alias); ok && isActorDelimiter(rest) {
			return alias, true
		}
	}
	return "", false
}

func isActorDelimiter(rest string) bool {
	return rest == "" || rest[0] == ' ' || rest[0] == ':'
}

var activeOperator atomic.Pointer[string]

func setActiveOperator(op string) {
	op = strings.TrimSpace(op)
	if op == "" {
		activeOperator.Store(nil)
		return
	}
	activeOperator.Store(&op)
}

func activeOperatorName() string {
	if p := activeOperator.Load(); p != nil {
		return *p
	}
	return ""
}

// hasOperatorNotePrefix reports whether a task note starts with an operator
// prefix ("HUMAN ", "OPERATOR ", the configured operator, or legacy "TJ ").
func (c Config) hasOperatorNotePrefix(note string) bool {
	if strings.HasPrefix(note, "HUMAN ") || strings.HasPrefix(note, "human ") ||
		strings.HasPrefix(note, "OPERATOR ") || strings.HasPrefix(note, "operator ") ||
		strings.HasPrefix(note, legacyOperatorAlias+" ") {
		return true
	}
	if op := strings.TrimSpace(c.Operator); op != "" {
		if strings.HasPrefix(note, op+" ") || strings.HasPrefix(note, strings.ToUpper(op)+" ") {
			return true
		}
	}
	return false
}

func hasOperatorNotePrefix(note string) bool {
	return (Config{Operator: activeOperatorName()}).hasOperatorNotePrefix(note)
}

func defaultConfig() Config {
	return Config{
		BranchPrefix:          defaultBranchPrefix(),
		BaseBranch:            "main",
		WorkerAgent:           "claude",
		CoordinatorAgent:      "claude",
		CoordinatorName:       toolName,
		TickSeconds:           15,
		GHSeconds:             60,
		IdleSeconds:           60,
		Nudge:                 true,
		PromptDebounceSeconds: 90,
		ReviewBumpHours:       4,
		VerifyMinutes:         60,
		StaleDays:             3,
		VerifyMax:             20,
		GHMinRemaining:        1000,
		StallRetry:            StallRetryConfig{MaxRetries: defaultStallMaxRetries, BackoffSeconds: defaultStallBackoffSeconds},
		QuotaResume:           QuotaResumeConfig{MaxResumes: defaultQuotaMaxResumes, MaxPerTick: defaultQuotaMaxPerTick},
		OrphanFinish: OrphanFinishConfig{
			IntervalSeconds: defaultOrphanFinishIntervalSeconds,
			GraceSeconds:    defaultOrphanFinishGraceSeconds,
			MaxPerPass:      defaultOrphanFinishMaxPerPass,
		},
		CIRerun: CIRerunConfig{
			MaxReruns: defaultCIRerunMaxReruns,
		},
		Autoresearch: AutoresearchConfig{
			DefaultMaxIterations: defaultAutoresearchMaxIterations,
			MaxIterationsCap:     defaultAutoresearchMaxCap,
		},
	}
}

// toolName names the binary, the config and state dirs, the ticker and the
// coordinator. The tool was called flatcircle, kelpie before that, and
// shepherd before that; those names, newest first, are deprecated aliases and
// the places old config and state are migrated from.
const toolName = "quartermaster"

// shortName is toolName's short alias (~/.local/bin/qm, bin/qm): the same
// binary under another name, not a deprecated one.
const shortName = "qm"

var legacyNames = []string{"flatcircle", "kelpie", "shepherd"}

func isLegacyName(name string) bool { return slices.Contains(legacyNames, name) }

// envNames is the variable named after this tool and after each old name, so
// QUARTERMASTER_STATE_DIR, FLATCIRCLE_STATE_DIR, KELPIE_STATE_DIR and
// SHEPHERD_STATE_DIR all work.
func envNames(suffix string) []string {
	out := []string{strings.ToUpper(toolName) + "_" + suffix}
	for _, n := range legacyNames {
		out = append(out, strings.ToUpper(n)+"_"+suffix)
	}
	return out
}

// configBase is $XDG_CONFIG_HOME, else ~/.config, on every platform. herdr keeps
// its config and socket there on macOS too, where os.UserConfigDir would say
// ~/Library/Application Support.
func configBase() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(d) {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config")
}

func stateBase() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state")
}

func configDir() string {
	if d := envDir(envNames("CONFIG_DIR")...); d != "" {
		return d
	}
	return pickDir(configBase())
}

func stateDir() string {
	if d := envDir(envNames("STATE_DIR")...); d != "" {
		return d
	}
	return pickDir(stateBase())
}

func envDir(keys ...string) string {
	for _, k := range keys {
		if d := os.Getenv(k); d != "" {
			return d
		}
	}
	return ""
}

// pickDir is base/quartermaster, or the newest legacy dir under base while only
// that one exists (a migration that could not move it).
func pickDir(base string) string {
	dir := filepath.Join(base, toolName)
	if _, err := os.Stat(dir); err != nil {
		for _, n := range legacyNames {
			if fi, err := os.Stat(filepath.Join(base, n)); err == nil && fi.IsDir() {
				return filepath.Join(base, n)
			}
		}
	}
	return dir
}

// migrateDirs moves flatcircle's, kelpie's or shepherd's config and state to
// quartermaster's paths. Directories set through the environment are left
// where they are. Links left by earlier migrations (kelpie -> flatcircle,
// shepherd -> kelpie) keep working through the flatcircle link this one
// leaves.
func migrateDirs() []string {
	var out []string
	for _, d := range []struct{ env, base string }{{"CONFIG_DIR", configBase()}, {"STATE_DIR", stateBase()}} {
		if envDir(envNames(d.env)...) != "" {
			continue
		}
		// On macOS, config used to live under os.UserConfigDir
		// (~/Library/Application Support) before configBase.
		if old, err := os.UserConfigDir(); err == nil && d.env == "CONFIG_DIR" && old != d.base {
			for _, n := range append([]string{toolName}, legacyNames...) {
				out = append(out, migrateDir(filepath.Join(old, n), filepath.Join(d.base, toolName))...)
			}
		}
		for _, n := range legacyNames {
			out = append(out, migrateDir(filepath.Join(d.base, n), filepath.Join(d.base, toolName))...)
		}
	}
	return out
}

// migrateDir renames legacy to dir and leaves a symlink at legacy, so a
// process still using the old path (a running older ticker, an open
// coordinator) keeps reading and writing the same files. A rename keeps every
// file, open ones included; it is idempotent, and does nothing once dir exists
// or when legacy is missing or already a link.
func migrateDir(legacy, dir string) []string {
	fi, err := os.Lstat(legacy)
	if err != nil || !fi.IsDir() {
		return nil
	}
	if _, err := os.Lstat(dir); err == nil {
		return []string{fmt.Sprintf("both %s and %s exist; using %s, left %s alone", dir, legacy, dir, legacy)}
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return []string{fmt.Sprintf("could not create %s (%v); still using %s", filepath.Dir(dir), err, legacy)}
	}
	if err := os.Rename(legacy, dir); err != nil {
		return []string{fmt.Sprintf("could not move %s to %s (%v); still using %s", legacy, dir, err, legacy)}
	}
	if err := os.Symlink(dir, legacy); err != nil {
		return []string{fmt.Sprintf("moved %s to %s; no link left behind: %v", legacy, dir, err)}
	}
	return []string{fmt.Sprintf("moved %s to %s (linked from the old path)", legacy, dir)}
}

func loadConfig() (Config, error) {
	cfg, err := readConfigFile(filepath.Join(configDir(), "config.toml"))
	if err != nil {
		return cfg, err
	}
	// Keybindings and plugin actions run in the herdr server's environment,
	// which names no tasks directory; without this isolated non-Postgres test
	// setups would look in the wrong workspace. Under Postgres (or any
	// retired/invalid backend rejected above), leave it unset. A directory
	// the environment already names stands.
	if storeBackend, _ := cfg.resolvedStoreBackend(os.Getenv); storeBackend != storeBackendPG {
		dir := tasksDirEnv(os.Getenv)
		if dir == "" {
			dir = cfg.TasksDir
		}
		os.Setenv(envTasksDir, dir)
	}
	setActiveOperator(cfg.Operator)
	return cfg, nil
}

// readConfigFile decodes and validates the config at path without touching
// the process: no environment, no active operator. loadConfig is it plus
// those; `profile retire` uses it alone to prove an edited file loads before
// it replaces the real one.
func readConfigFile(path string) (Config, error) {
	cfg := defaultConfig()
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return cfg, err
	}
	if err := cfg.reconcileConfigNames(&md); err != nil {
		return cfg, err
	}
	cfg.ghSecondsSet = md.IsDefined("gh_seconds")
	if cfg.CoordinatorHarness == "" {
		// A loaded config whose coordinator_agent is claude runs Layer 2 as
		// a Claude Code session; any other keeps the coordinator_agent /
		// exec_backend resolution (coordinator_claude.go). A Config built in
		// code is left alone.
		cfg.CoordinatorHarness = defaultCoordinatorHarness(cfg)
	}
	if cfg.HerdrWorkers.Workers == "" {
		// A loaded config runs local Claude workers headless unless it says
		// otherwise; a Config built in code keeps panes.
		cfg.HerdrWorkers.Workers = herdrWorkersHeadless
	}
	if cfg.GHSeconds < 0 {
		return cfg, fmt.Errorf("gh_seconds %d is negative; use 0 to disable periodic gh polling", cfg.GHSeconds)
	}
	cfg.Operator = strings.TrimSpace(cfg.Operator)
	if err := cfg.validateOperator(); err != nil {
		return cfg, err
	}
	if err := cfg.validateForge(); err != nil {
		return cfg, err
	}
	if err := cfg.validateCoordinatorMode(&md); err != nil {
		return cfg, err
	}
	if err := cfg.validateDesk(&md); err != nil {
		return cfg, err
	}
	if err := cfg.validateTracker(); err != nil {
		return cfg, err
	}
	if err := retiredConfigError(&md); err != nil {
		return cfg, err
	}
	if err := cfg.Targets.validate(); err != nil {
		return cfg, err
	}
	cfg.Repo, cfg.TasksDir = expandHome(cfg.Repo), expandHome(cfg.TasksDir)
	cfg.HerdrSocket = expandHome(cfg.HerdrSocket)
	for name, path := range cfg.Repos {
		cfg.Repos[name] = expandHome(path)
	}
	for name, role := range cfg.Roles {
		if role.InstructionsFile != "" {
			role.InstructionsFile = expandHome(role.InstructionsFile)
			cfg.Roles[name] = role
		}
	}
	for name, sc := range cfg.Schedules {
		if sc.DescriptionFile != "" {
			sc.DescriptionFile = expandHome(sc.DescriptionFile)
			cfg.Schedules[name] = sc
		}
	}
	if err := cfg.validateHosts(); err != nil {
		return cfg, err
	}
	if err := cfg.validateAgents(); err != nil {
		return cfg, err
	}
	if err := cfg.validateReview(); err != nil {
		return cfg, err
	}
	if err := cfg.validateRoles(); err != nil {
		return cfg, err
	}
	if err := cfg.validateSchedules(); err != nil {
		return cfg, err
	}
	if err := cfg.Decisions.validate(); err != nil {
		return cfg, err
	}
	if err := cfg.validateIntake(&md); err != nil {
		return cfg, err
	}
	if err := cfg.validateBacklog(&md); err != nil {
		return cfg, err
	}
	if err := cfg.validateLogins(&md); err != nil {
		return cfg, err
	}
	if err := cfg.validateWorktrees(); err != nil {
		return cfg, err
	}
	if cfg.Worktrees.Directory != "" {
		cfg.Worktrees.Directory = expandHome(cfg.Worktrees.Directory)
	}
	if err := cfg.validateTap(); err != nil {
		return cfg, err
	}
	if err := cfg.validateAuthority(); err != nil {
		return cfg, err
	}
	if err := cfg.validateStore(&md); err != nil {
		return cfg, err
	}
	if _, err := cfg.resolvedStoreBackend(os.Getenv); err != nil {
		return cfg, err
	}
	if err := cfg.validateRepoPrefixes(); err != nil {
		return cfg, err
	}
	if err := cfg.validateProfiles(); err != nil {
		return cfg, err
	}
	if err := cfg.validateDesktop(); err != nil {
		return cfg, err
	}
	if err := cfg.validateNotify(); err != nil {
		return cfg, err
	}
	if cfg.Watches.MaxConcurrent < 0 {
		return cfg, fmt.Errorf("[watches] max_concurrent %d is negative", cfg.Watches.MaxConcurrent)
	}
	if cfg.PromptDebounceSeconds < 0 {
		return cfg, fmt.Errorf("prompt_debounce_seconds %d is negative; use 0 to disable the prompt debounce", cfg.PromptDebounceSeconds)
	}
	if cfg.ReviewBumpHours < 0 {
		return cfg, fmt.Errorf("review_bump_hours %d is negative; use 0 to disable review bump reminders", cfg.ReviewBumpHours)
	}
	if err := cfg.validateIgnoreChecks(); err != nil {
		return cfg, err
	}
	if cfg.NeedsMeParkedDays != nil && *cfg.NeedsMeParkedDays < 0 {
		return cfg, fmt.Errorf("needs_me_parked_days %d is negative; use 0 to disable age-based parking", *cfg.NeedsMeParkedDays)
	}
	if err := cfg.validateStallRetry(); err != nil {
		return cfg, err
	}
	if err := cfg.validateQuotaResume(); err != nil {
		return cfg, err
	}
	if err := cfg.validateOrphanFinish(); err != nil {
		return cfg, err
	}
	if err := cfg.validateReaper(&md); err != nil {
		return cfg, err
	}
	if err := cfg.validateHerdr(&md); err != nil {
		return cfg, err
	}
	if err := cfg.validateWorkers(&md); err != nil {
		return cfg, err
	}
	if err := cfg.validateCIRerun(); err != nil {
		return cfg, err
	}
	if err := cfg.validateMerge(); err != nil {
		return cfg, err
	}
	if cfg.Autoresearch.ExtensionPath != "" {
		cfg.Autoresearch.ExtensionPath = expandHome(cfg.Autoresearch.ExtensionPath)
	}
	if err := cfg.validateAutoresearch(&md); err != nil {
		return cfg, err
	}
	if cfg.Verifier.MCPConfig != "" {
		cfg.Verifier.MCPConfig = expandHome(cfg.Verifier.MCPConfig)
	}
	for i, p := range cfg.Verifier.DenyPaths {
		cfg.Verifier.DenyPaths[i] = expandHome(p)
	}
	for name, fc := range cfg.Verifier.FallbackConfig {
		if fc.MCPConfig != "" {
			fc.MCPConfig = expandHome(fc.MCPConfig)
		}
		for i, p := range fc.DenyPaths {
			fc.DenyPaths[i] = expandHome(p)
		}
		cfg.Verifier.FallbackConfig[name] = fc
	}
	// A key a fallback table does not take (command, fallback, max_rounds, a
	// typo) would otherwise be dropped without a word, and the fallback would
	// run without what it was meant to say.
	for _, k := range md.Undecoded() {
		if len(k) >= 4 && k[0] == "verifier" && k[1] == "fallback_config" {
			return cfg, fmt.Errorf("[verifier.fallback_config.%s]: unknown key %q (a fallback takes model, model_families, mode, minutes, env, allow_*, deny_* and mcp_config)", k[2], strings.Join(k[3:], "."))
		}
	}
	if err := cfg.Verifier.validate(); err != nil {
		return cfg, err
	}
	if cfg.Repo == "" {
		return cfg, errNoRepo
	}
	if cfg.TasksDir == "" {
		cfg.TasksDir = filepath.Join(cfg.Repo, compatTasksDirName)
	}
	return cfg, nil
}

var errNoRepo = errors.New("set repo in " + filepath.Join(configDir(), "config.toml") + ", or run `quartermaster configure --repo <path>`")

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, rest)
	}
	return p
}

const repoLabel = "repo:"

// repoName is the name a task's repo: label selects, "" for the default repo,
// and whether that name is configured.
func (c Config) repoName(b Task) (string, bool) {
	for _, l := range b.Labels {
		if name, ok := strings.CutPrefix(l, repoLabel); ok {
			_, known := c.Repos[name]
			return name, known
		}
	}
	return "", true
}

// repoFor is the repository a task's worktree, branch and PRs live in. Every
// per-task repo lookup goes through here so multi-repo support has one seam.
func (c Config) repoFor(b Task) string {
	if name, ok := c.repoName(b); ok && name != "" {
		return c.Repos[name]
	}
	return c.Repo
}

// allRepos is every repository quartermaster follows, for passes that are not about
// one task (PR listing, worktree sweeps).
func (c Config) allRepos() []string {
	repos := []string{filepath.Clean(c.Repo)}
	for _, name := range slices.Sorted(maps.Keys(c.Repos)) {
		if p := filepath.Clean(c.Repos[name]); !slices.Contains(repos, p) {
			repos = append(repos, p)
		}
	}
	return repos
}

// coordSocket is the socket of the herdr server the ticker follows: herdr_socket,
// or herdr's default server. Never the caller's HERDR_SOCKET_PATH: every server
// that loads the plugin runs startup, and a ticker on a server without the
// coordinator sees no agents.
func (c Config) coordSocket() string {
	if c.HerdrSocket != "" {
		return c.HerdrSocket
	}
	return defaultHerdrSocket()
}

const (
	forgeGitHub = "github"
	forgeNone   = "none"
	forgeAuto   = "auto"
)

func (c Config) validateForge() error {
	switch c.Forge {
	case "", forgeGitHub, forgeNone, forgeAuto:
		return nil
	default:
		return fmt.Errorf("unknown forge %q (github, none, or auto)", c.Forge)
	}
}

// forgeMode returns the normalized forge mode: "github" (default when unset),
// "none", or "auto". Unknown values fail closed as "none".
func (c Config) forgeMode() string {
	switch c.Forge {
	case "", forgeGitHub:
		return forgeGitHub
	case forgeNone:
		return forgeNone
	case forgeAuto:
		return forgeAuto
	default:
		return forgeNone
	}
}

// forgeEnabled reports whether GitHub forge integration may run (false when
// forge = "none").
func (c Config) forgeEnabled() bool {
	return c.forgeMode() != forgeNone
}

// isGitHubRemoteURL reports whether a git remote URL points to a GitHub host
// (github.com, ssh.github.com, or *.ghe.com). Local paths, file:// URLs, and
// non-GitHub hosts (GitLab, Bitbucket, Gerrit, etc.) return false.
func isGitHubRemoteURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	var host string
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return false
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "ssh", "git":
			host = u.Hostname()
		default:
			return false
		}
	} else {
		// SCP-like syntax: [user@]host:path (reject local paths with '/' or '\' before ':').
		colon := strings.IndexByte(s, ':')
		if colon <= 0 || colon == len(s)-1 {
			return false
		}
		left := s[:colon]
		if strings.ContainsAny(left, `/\`) {
			return false
		}
		if at := strings.LastIndexByte(left, '@'); at >= 0 {
			left = left[at+1:]
		}
		host = left
	}
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return host == "github.com" || host == "ssh.github.com" || (len(host) > len(".ghe.com") && strings.HasSuffix(host, ".ghe.com"))
}

// repoUsesGitHub reports whether repoDir should use GitHub forge integration:
// "github" (or "") -> true; "none" -> false; "auto" -> inspects `git remote
// get-url origin` for a GitHub host, returning false cleanly if absent or
// non-GitHub.
func (c Config) repoUsesGitHub(repoDir string) bool {
	switch c.forgeMode() {
	case forgeGitHub:
		return true
	case forgeNone:
		return false
	case forgeAuto:
		dir := strings.TrimSpace(expandHome(repoDir))
		if dir == "" {
			return false
		}
		out, err := gitRun(dir, "remote", "get-url", "origin")
		if err != nil {
			return false
		}
		return isGitHubRemoteURL(out)
	default:
		return false
	}
}

// githubRepos returns the configured repositories that use GitHub under c.Forge.
func (c Config) githubRepos() []string {
	switch c.forgeMode() {
	case forgeNone:
		return nil
	case forgeGitHub:
		return c.allRepos()
	case forgeAuto:
		var candidates []string
		if strings.TrimSpace(c.Repo) != "" {
			candidates = append(candidates, filepath.Clean(c.Repo))
		}
		for _, name := range slices.Sorted(maps.Keys(c.Repos)) {
			if strings.TrimSpace(c.Repos[name]) == "" {
				continue
			}
			if p := filepath.Clean(c.Repos[name]); !slices.Contains(candidates, p) {
				candidates = append(candidates, p)
			}
		}
		var out []string
		for _, repo := range candidates {
			if c.repoUsesGitHub(repo) {
				out = append(out, repo)
			}
		}
		return out
	default:
		return nil
	}
}

// anyRepoUsesGitHub reports whether at least one configured repository uses
// GitHub under c.Forge.
func (c Config) anyRepoUsesGitHub() bool {
	switch c.forgeMode() {
	case forgeGitHub:
		return true
	case forgeAuto:
		return len(c.githubRepos()) > 0
	default:
		return false
	}
}

// ghPollingEnabled reports whether periodic gh polling is enabled for at least
// one configured repository.
func (c Config) ghPollingEnabled() bool {
	return c.forgeEnabled() && c.ghEvery() > 0 && c.anyRepoUsesGitHub()
}

func (c Config) tick() time.Duration { return time.Duration(max(c.TickSeconds, 5)) * time.Second }
func (c Config) ghEvery() time.Duration {
	if c.ghSecondsSet && c.GHSeconds == 0 {
		return 0
	}
	if c.GHSeconds <= 0 {
		return 60 * time.Second
	}
	return time.Duration(max(c.GHSeconds, 30)) * time.Second
}
func (c Config) verifyEvery() time.Duration {
	return time.Duration(max(c.VerifyMinutes, 0)) * time.Minute
}
func (c Config) staleAge() time.Duration { return time.Duration(max(c.StaleDays, 0)) * 24 * time.Hour }

// needsMeParkedAfter is how long an agentless, non-critical needs_me task may
// go untouched before views classify it as Parked / Dormant. Unset defaults to
// defaultNeedsMeParkedDays (7d); 0 disables age-based parking.
func (c Config) needsMeParkedAfter() time.Duration {
	if c.NeedsMeParkedDays == nil {
		return defaultNeedsMeParkedDays * 24 * time.Hour
	}
	if *c.NeedsMeParkedDays <= 0 {
		return 0
	}
	return time.Duration(*c.NeedsMeParkedDays) * 24 * time.Hour
}
func (c Config) idle() time.Duration { return time.Duration(c.IdleSeconds) * time.Second }

// promptDebounce is the window a worker prompt must keep showing before it
// surfaces; 0 (or a zero Config that never went through defaultConfig)
// disables it.
func (c Config) promptDebounce() time.Duration {
	if c.PromptDebounceSeconds <= 0 {
		return 0
	}
	return time.Duration(c.PromptDebounceSeconds) * time.Second
}

// promptFlap is how long a prompt may go undetected (agent briefly not
// blocked, or its screen unreadable) without losing its debounce clock or
// its already-surfaced dedup: two ticks (30s at the default tick). A longer
// absence is a cleared prompt; the same prompt showing again after it is a
// new instance with a fresh window.
func (c Config) promptFlap() time.Duration { return 2 * c.tick() }

// reviewBumpAfter is how long a ready_for_review PR head may stay green and
// REVIEW_REQUIRED without a new human review before emitting one review_bump
// reminder; 0 (or a zero Config that never went through defaultConfig)
// disables it.
func (c Config) reviewBumpAfter() time.Duration {
	if c.ReviewBumpHours <= 0 {
		return 0
	}
	return time.Duration(c.ReviewBumpHours) * time.Hour
}

func instructionsPath() string { return filepath.Join(configDir(), "instructions.md") }

func readInstructions() string {
	b, err := os.ReadFile(instructionsPath())
	if err != nil {
		return ""
	}
	return string(b)
}

// validateCompactAt checks a compact_at_tokens setting: 0 (the default),
// negative (off), or a budget between minPiCompactAtTokens and 16Mi tokens.
func validateCompactAt(section string, v int) error {
	if v > 0 && (v < minPiCompactAtTokens || v > 1<<24) {
		return fmt.Errorf("%s compact_at_tokens must be 0 (default %d), negative (off), or between %d and 16777216", section, defaultPiCompactAtTokens, minPiCompactAtTokens)
	}
	return nil
}
