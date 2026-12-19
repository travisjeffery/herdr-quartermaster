package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
)

// Intake: the ticker starts eligible open backlog tasks by rule (issue #425).
//
// [intake] is off by default. When enabled, a tick hook runs one pass every
// interval: it lists the open, unassigned tasks, keeps those that pass the
// fixed eligibility guards below and match one of the ordered
// [[intake.rules]], and starts up to per_pass of them, in rule order, then
// priority, then oldest first, while fewer than max_active tasks have a
// working worker (and, with max_open set, fewer than max_open tasks intake
// started are still open). Every start goes through the autonomy dial as any
// other dispatch the operator did not make: the dispatch class for the task
// (3 with next, 5 without, higher for a role's class) against the task's
// level as the dial sets it, with the ticker as the actor, then the
// [autonomy.budget] dispatches budget, then dispatch's own check.
//
// The always-on guards (not configurable): status open with no assignee; no
// open blocker, not deferred, not snoozed; no needs: label and no held lock:
// label; a non-empty "## Acceptance" section (the verifier's criteria); not a
// parent with open children; no schedule:* label and not a chained
// role:rollout task (they have their own dispatchers); not already labelled
// auto-dispatched or intake-failed.
//
// A dispatch that fails puts the task in backoff for an hour; the third
// failure labels it intake-failed and raises one intake_failed inbox item.
// The pass's state (last pass, per-task failures) lives in intake.json in the
// state directory, written under intake.lock; nothing is written while intake
// is off. Every outcome is journaled under kind "intake".

const (
	intakeStateFile = "intake.json"
	intakeLockFile  = "intake.lock"

	// intakeAutoLabel marks a task the ticker started on its own; intake
	// never starts a task that carries it, and neither should anyone else
	// (the coordinator guide's double-dispatch rule).
	intakeAutoLabel = "auto-dispatched"
	// intakeFailedLabel marks a task whose intake dispatch failed
	// intakeMaxFailures times; intake leaves it alone until it is removed.
	intakeFailedLabel = "intake-failed"
	// intakeRuleLabel + <rule> records which rule started a task.
	intakeRuleLabel = "intake:"

	// intakeActor is who an intake start is by: never the operator.
	intakeActor = "ticker"

	intakeDefaultMaxActive = 4
	intakeDefaultPerPass   = 1
	intakeDefaultInterval  = 5 * time.Minute
	intakeMinInterval      = time.Minute
	intakeBackoff          = time.Hour
	intakeMaxFailures      = 3
	// intakeMaxRuleLevel is the highest level a rule may give: 8 and 9 are
	// leased levels only the operator sets.
	intakeMaxRuleLevel = 7

	// journalIntake is an intake pass outcome.
	journalIntake = "intake"

	intakeStarted = "started"
	intakeSkipped = "skipped"
	intakeDenied  = "denied"
	intakeFailed  = "failed"
	// intakeLevelFailed is a start whose rule level could not be given.
	intakeLevelFailed = "level_failed"
	// intakeEligible is a dry-run row the pass would consider but not
	// start this time (per_pass or capacity reached first).
	intakeEligible = "eligible"
	// intakeWouldStart is a dry-run row the next pass would start.
	intakeWouldStart = "would_start"
)

// intakeRuleNameRE is a rule name: it becomes the intake:<name> label.
var intakeRuleNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// intakeReservedLabels are labels a rule's add_labels may not put on a task:
// the ones that change the dial's class or level for it, pick another
// dispatcher, or are intake's own.
var intakeReservedLabels = []string{LabelNext, LabelAutonomous, LabelSupervised, intakeAutoLabel, intakeFailedLabel}

var intakeReservedPrefixes = []string{levelLabel, scheduleLabel, roleLabel, rolloutTargetLabel, intakeRuleLabel}

// IntakeConfig is [intake].
type IntakeConfig struct {
	Enabled bool `toml:"enabled"`
	// MaxActive: start nothing while this many tasks have a working worker
	// (mid-turn or starting up; not idle, done, blocked or parked), however
	// they were started. Default 4.
	MaxActive int `toml:"max_active"`
	// MaxOpen: start nothing while this many non-closed tasks carry intake's
	// auto-dispatched label. Unset (0) is no limit.
	MaxOpen int `toml:"max_open"`
	// PerPass is how many tasks one pass starts at most. Default 1.
	PerPass int `toml:"per_pass"`
	// Interval is how often the ticker runs a pass. Default 5m, at least 1m.
	Interval string `toml:"interval"`
	// Rules are tried in order; a task takes the first one it matches, and
	// a task matching none is never started.
	Rules []IntakeRule `toml:"rules"`
}

// IntakeRule is one [[intake.rules]] entry.
type IntakeRule struct {
	Name string `toml:"name"`
	// Labels must all be on the task.
	Labels []string `toml:"labels"`
	// Repos are [repos] keys (or the default repo's directory name) the
	// task belongs to.
	Repos []string `toml:"repos"`
	// Types are issue types; a task with none counts as a task.
	Types []string `toml:"types"`
	// MaxPriority: priority at most this number (0 is highest).
	MaxPriority *int `toml:"max_priority"`
	// MinAge: created at least this long ago (Go duration, or Nd / Nw).
	MinAge string `toml:"min_age"`
	// ExcludeLabels: none of these may be on the task.
	ExcludeLabels []string `toml:"exclude_labels"`
	// Role is the dispatch role; default the task's own role: label, else
	// implementer.
	Role string `toml:"role"`
	// Agent is the worker agent; default the role's agent, else
	// worker_agent.
	Agent string `toml:"agent"`
	// AddLabels go on the task before it is dispatched.
	AddLabels []string `toml:"add_labels"`
	// Level, 0 to 7, caps the tasks this rule starts: once dispatched, a
	// task gets its own level autonomy:<n>, the lower of Level and what the
	// dial gives it then. It never raises a level, and the dispatch itself
	// is checked against the dial before the cap.
	Level *int `toml:"level"`
}

func (c IntakeConfig) maxActive() int {
	if c.MaxActive > 0 {
		return c.MaxActive
	}
	return intakeDefaultMaxActive
}

func (c IntakeConfig) perPass() int {
	if c.PerPass > 0 {
		return c.PerPass
	}
	return intakeDefaultPerPass
}

func (c IntakeConfig) interval() time.Duration {
	if d, err := parseIntakeInterval(c.Interval); err == nil && d > 0 {
		return d
	}
	return intakeDefaultInterval
}

func parseIntakeInterval(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return intakeDefaultInterval, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d < intakeMinInterval {
		return 0, fmt.Errorf("[intake] interval %q: want a Go duration of at least %s, such as 5m", raw, intakeMinInterval)
	}
	return d, nil
}

func (r IntakeRule) minAge() time.Duration {
	if strings.TrimSpace(r.MinAge) == "" {
		return 0
	}
	d, _ := parseSnoozeDuration(r.MinAge)
	return d
}

// validateIntake checks [intake] and its rules on load, whether or not intake
// is enabled, so a rule set can be tried with the dry run before it is on.
func (c Config) validateIntake(md *toml.MetaData) error {
	ic := c.Intake
	if md != nil {
		for _, k := range md.Undecoded() {
			if len(k) > 1 && k[0] == "intake" {
				if k[1] == "rules" && len(k) > 2 {
					return fmt.Errorf("[[intake.rules]] unknown key %q", strings.Join(k[2:], "."))
				}
				return fmt.Errorf("[intake] unknown key %q", strings.Join(k[1:], "."))
			}
		}
	}
	defined := func(key string) bool { return md != nil && md.IsDefined("intake", key) }
	if ic.MaxActive < 0 || (defined("max_active") && ic.MaxActive < 1) {
		return fmt.Errorf("[intake] max_active %d must be at least 1", ic.MaxActive)
	}
	if ic.MaxOpen < 0 || (defined("max_open") && ic.MaxOpen < 1) {
		return fmt.Errorf("[intake] max_open %d must be at least 1 (leave it out for no limit)", ic.MaxOpen)
	}
	if ic.PerPass < 0 || (defined("per_pass") && ic.PerPass < 1) {
		return fmt.Errorf("[intake] per_pass %d must be at least 1", ic.PerPass)
	}
	if _, err := parseIntakeInterval(ic.Interval); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i, r := range ic.Rules {
		where := fmt.Sprintf("[[intake.rules]] #%d", i+1)
		name := strings.TrimSpace(r.Name)
		if name == "" {
			return fmt.Errorf("%s: name is required", where)
		}
		where = fmt.Sprintf("[[intake.rules]] %q", r.Name)
		if !intakeRuleNameRE.MatchString(r.Name) {
			return fmt.Errorf("%s: name must match %s (it becomes the %s<name> label)", where, intakeRuleNameRE, intakeRuleLabel)
		}
		if seen[r.Name] {
			return fmt.Errorf("%s: duplicate rule name", where)
		}
		seen[r.Name] = true
		if len(r.Labels) == 0 && len(r.Repos) == 0 && len(r.Types) == 0 && r.MaxPriority == nil {
			return fmt.Errorf("%s: needs at least one of labels, repos, types or max_priority (a rule without one would match the whole backlog)", where)
		}
		for _, field := range []struct {
			name string
			vals []string
		}{{"labels", r.Labels}, {"repos", r.Repos}, {"types", r.Types}, {"exclude_labels", r.ExcludeLabels}, {"add_labels", r.AddLabels}} {
			for _, v := range field.vals {
				if strings.TrimSpace(v) == "" || strings.TrimSpace(v) != v {
					return fmt.Errorf("%s: %s has an empty or padded entry %q", where, field.name, v)
				}
			}
		}
		for _, repo := range r.Repos {
			if _, ok := c.Repos[repo]; !ok && repo != c.defaultRepoKey() {
				return fmt.Errorf("%s: repos entry %q is not a [repos] key", where, repo)
			}
		}
		if r.MaxPriority != nil && (*r.MaxPriority < 0 || *r.MaxPriority > 4) {
			return fmt.Errorf("%s: max_priority %d must be between 0 and 4", where, *r.MaxPriority)
		}
		if r.Level != nil && (*r.Level < 0 || *r.Level > intakeMaxRuleLevel) {
			return fmt.Errorf("%s: level %d must be between 0 and %d", where, *r.Level, intakeMaxRuleLevel)
		}
		if strings.TrimSpace(r.MinAge) != "" {
			if _, err := parseSnoozeDuration(r.MinAge); err != nil {
				return fmt.Errorf("%s: min_age %q: want a positive duration such as 24h, 3d or 1w", where, r.MinAge)
			}
		}
		if r.Role != "" {
			if _, err := c.resolveRole(r.Role); err != nil {
				return fmt.Errorf("%s: role: %w", where, err)
			}
		}
		if r.Agent != "" && r.Agent != "auto" && !validKinds[r.Agent] {
			return fmt.Errorf("%s: agent %q (%s)", where, r.Agent, kindList("auto"))
		}
		for _, l := range r.AddLabels {
			if slices.Contains(intakeReservedLabels, l) || slices.ContainsFunc(intakeReservedPrefixes, func(p string) bool { return strings.HasPrefix(l, p) }) {
				return fmt.Errorf("%s: add_labels may not add %q: it would change the task's dial class or level, its dispatcher, or intake's own marks", where, l)
			}
		}
	}
	return nil
}

// defaultRepoKey is the repo key of a task with no repo: label.
func (c Config) defaultRepoKey() string {
	if c.Repo == "" {
		return ""
	}
	return filepath.Base(filepath.Clean(c.Repo))
}

// IntakeState is intake.json.
type IntakeState struct {
	Version  int                        `json:"version"`
	LastPass *IntakePassRecord          `json:"last_pass,omitempty"`
	Tasks    map[string]IntakeTaskState `json:"tasks,omitempty"`
}

// IntakePassRecord is what the last pass did.
type IntakePassRecord struct {
	At time.Time `json:"at"`
	// Live is how many non-closed tasks had a working worker (see
	// intakeWorkerWorking). Before max_open it counted every task with any
	// worker; the key is kept so an older intake.json still loads.
	Live int `json:"live"`
	// MaxActive is the max_active the pass ran with (0 in an older record).
	MaxActive int `json:"max_active,omitempty"`
	// Open is how many non-closed tasks carried intake's auto-dispatched
	// label, and MaxOpen the max_open the pass ran with (0: no limit).
	Open    int           `json:"open,omitempty"`
	MaxOpen int           `json:"max_open,omitempty"`
	Started []IntakeStart `json:"started,omitempty"`
	// Skipped says why the pass started nothing before looking at tasks:
	// at capacity, or the worker list was incomplete.
	Skipped string `json:"skipped,omitempty"`
}

// IntakeStart is one task a pass started.
type IntakeStart struct {
	Task  string `json:"task"`
	Rule  string `json:"rule"`
	Level int    `json:"level"`
	Class int    `json:"class"`
	// GivenLevel is the level a rule with level gave the task once it was
	// dispatched (see IntakeRule.Level); unset when the rule sets none or
	// the label could not be written.
	GivenLevel *int `json:"given_level,omitempty"`
}

// IntakeTaskState is a task's failure backoff, and the last denial
// journaled for it (so a standing denial is journaled once, not every pass).
type IntakeTaskState struct {
	Failures    int       `json:"failures,omitempty"`
	LastFailure time.Time `json:"last_failure,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	RetryAt     time.Time `json:"retry_at,omitzero"`
	Alerted     bool      `json:"alerted,omitempty"`
	Denied      string    `json:"denied,omitempty"`
}

func intakeStatePath() string { return filepath.Join(stateDir(), intakeStateFile) }
func intakeLockPath() string  { return filepath.Join(stateDir(), intakeLockFile) }

// loadIntakeState reads intake.json; a missing file is an empty state, a
// corrupt one an error (fail closed: a lost failure count could retry a
// broken task forever).
func loadIntakeState() (IntakeState, error) {
	st := IntakeState{Version: 1, Tasks: map[string]IntakeTaskState{}}
	b, err := os.ReadFile(intakeStatePath())
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("read %s: %w", intakeStatePath(), err)
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return IntakeState{}, fmt.Errorf("parse %s: %w", intakeStatePath(), err)
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Tasks == nil {
		st.Tasks = map[string]IntakeTaskState{}
	}
	return st, nil
}

func saveIntakeState(st IntakeState) error {
	st.Version = 1
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(intakeStatePath(), append(b, '\n'))
}

// withIntakeLock holds intake.lock while fn runs on intake.json, and writes
// it back when fn says it changed.
func withIntakeLock(fn func(*IntakeState) (dirty bool, err error)) error {
	if err := os.MkdirAll(stateDir(), 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(intakeLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
	st, err := loadIntakeState()
	if err != nil {
		return err
	}
	dirty, err := fn(&st)
	if dirty {
		if serr := saveIntakeState(st); serr != nil {
			return errors.Join(err, serr)
		}
	}
	return err
}

// IntakeEnv is what a pass reads and changes, so tests run it on fakes.
type IntakeEnv struct {
	nonClosed func() ([]Task, error)
	agents    func() (map[string]Agent, bool, error)
	show      func(id string) (Task, error)
	setLabel  func(id, label string, on bool) error
	note      func(id, text string) error
	dispatch  func(id string, opts DispatchOpts) (string, error)
	event     func(Event) error
	journal   func(journalRecord) error
	autonomy  func() (autonomyState, bool, error)
	readJrn   func(since time.Time) ([]journalRecord, error)
	snoozes   func() SnoozeState
	now       func() time.Time
	logf      func(string, ...any)

	// setLevel gives a task its own level, as `quartermaster autonomy
	// level N <task>` does.
	setLevel func(id string, n int) error
}

func liveIntakeEnv(cfg Config, h Herdr, bd Tasks) IntakeEnv {
	hh := h.on(cfg.coordSocket())
	return IntakeEnv{
		nonClosed: cfg.readTasks().NonClosed,
		agents: func() (map[string]Agent, bool, error) {
			list, complete, err := hh.observedAgents()
			if err != nil {
				return nil, false, err
			}
			out := map[string]Agent{}
			for _, a := range list {
				if a.Name != "" {
					out[a.Name] = a
				}
			}
			return out, complete, nil
		},
		show:     bd.Show,
		setLabel: bd.SetLabel,
		note:     bd.Note,
		dispatch: func(id string, opts DispatchOpts) (string, error) {
			return dispatch(cfg, hh, id, opts)
		},
		setLevel: func(id string, n int) error {
			_, err := setLevel(cfg, liveAutonomyEnv(cfg, h), id, n, 0, intakeActor, time.Now())
			return err
		},
		event:   writeEvent,
		journal: appendJournal,
		autonomy: func() (autonomyState, bool, error) {
			s, err := loadAutonomy()
			return s, autonomyStopped(), err
		},
		readJrn: readJournal,
		snoozes: loadSnoozeState,
		now:     time.Now,
	}
}

func (e IntakeEnv) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

func (e IntakeEnv) record(r journalRecord) {
	if e.journal == nil {
		return
	}
	if err := e.journal(r); err != nil && e.logf != nil {
		e.logf("intake: journal: %v", err)
	}
}

// IntakeDecision is what intake makes of one open, unassigned task.
type IntakeDecision struct {
	Task     string `json:"task"`
	Title    string `json:"title"`
	Priority int    `json:"priority"`
	// Rule is the rule the task matched, if it got that far.
	Rule string `json:"rule,omitempty"`
	// Outcome is would_start or eligible for a task that passes every
	// guard and a rule, denied for one the dial refuses, and skipped (with
	// the first reason) for the rest. A pass records started or failed.
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	Level   *int   `json:"level,omitempty"`
	Class   *int   `json:"class,omitempty"`
	// GivenLevel is the level the task gets once started, when its rule
	// sets level: the lower of the rule's and Level.
	GivenLevel *int `json:"given_level,omitempty"`

	ruleIdx int
	task    Task
	why     string
}

// intakeView is one pass's read of the backlog.
type intakeView struct {
	cfg      Config
	env      IntakeEnv
	live     map[string]bool
	children map[string]int
	holders  []Task
	snoozes  SnoozeState
	state    IntakeState
	now      time.Time
}

func newIntakeView(cfg Config, env IntakeEnv, tasks []Task, st IntakeState, now time.Time) intakeView {
	v := intakeView{cfg: cfg, env: env, live: map[string]bool{}, children: openChildCounts(tasks), state: st, now: now}
	for _, b := range tasks {
		if b.Status == StatusClosed {
			continue
		}
		v.live[b.ID] = true
		if b.Status == StatusInProgress {
			v.holders = append(v.holders, b)
		}
	}
	if env.snoozes != nil {
		v.snoozes = env.snoozes()
	}
	return v
}

// considered reports whether intake looks at b at all: open and unassigned.
func intakeConsidered(b Task) bool {
	return b.Status == StatusOpen && strings.TrimSpace(b.Assignee) == ""
}

// guard is the first always-on guard b fails, "" when it passes them all
// except the acceptance section, which needs the description (see
// acceptance).
func (v intakeView) guard(b Task) string {
	if !intakeConsidered(b) {
		if b.Status != StatusOpen {
			return "status is " + b.Status
		}
		return "assigned to " + b.Assignee
	}
	switch {
	case b.HasLabel(intakeAutoLabel):
		return "already labelled " + intakeAutoLabel
	case b.HasLabel(intakeFailedLabel):
		return "labelled " + intakeFailedLabel + " (remove the label to let intake try it again)"
	}
	for _, l := range b.Labels {
		if strings.HasPrefix(l, scheduleLabel) {
			return "has " + l + " (schedules dispatch their own tasks)"
		}
	}
	if _, chained, err := isChainedRolloutTask(v.cfg, b); err != nil {
		return "role: " + err.Error()
	} else if chained {
		return "a chained role:rollout task (the blocker wakeup dispatches it)"
	}
	for _, l := range b.Labels {
		if strings.HasPrefix(l, needsLabel) {
			return "has " + l + " (dispatch refuses it without --force)"
		}
	}
	if _, conflicts, err := heldResourceLocksFor(b, v.holders); err != nil {
		return err.Error()
	} else if len(conflicts) > 0 {
		return "lock held: " + formatResourceLockConflicts(conflicts)
	}
	if blockers := waitsOn(b, v.live); len(blockers) > 0 {
		return "blocked by " + strings.Join(blockers, ", ")
	}
	if b.DeferUntil != nil && v.now.Before(*b.DeferUntil) {
		return "deferred until " + b.DeferUntil.UTC().Format(time.RFC3339)
	}
	if e, ok := v.snoozes.activeFor(b, v.now); ok {
		return "snoozed until " + e.Until.UTC().Format(time.RFC3339)
	}
	if n := v.children[b.ID]; n > 0 {
		return fmt.Sprintf("a parent with %d open child task(s)", n)
	}
	return ""
}

// match is the index of the first rule b matches, -1 for none, and why.
func (v intakeView) match(b Task) (int, string) {
	for i, r := range v.cfg.Intake.Rules {
		if why, ok := v.matchRule(r, b); ok {
			return i, why
		}
	}
	return -1, ""
}

func (v intakeView) matchRule(r IntakeRule, b Task) (string, bool) {
	var why []string
	for _, l := range r.Labels {
		if !b.HasLabel(l) {
			return "", false
		}
	}
	if len(r.Labels) > 0 {
		why = append(why, "labels "+strings.Join(r.Labels, ","))
	}
	for _, l := range r.ExcludeLabels {
		if b.HasLabel(l) {
			return "", false
		}
	}
	if len(r.Repos) > 0 {
		name, known := v.cfg.repoName(b)
		if !known {
			return "", false // a repo: label naming no [repos] key matches no repo
		}
		key := name
		if key == "" {
			key = v.cfg.defaultRepoKey()
		}
		if !slices.Contains(r.Repos, key) {
			return "", false
		}
		why = append(why, "repo "+key)
	}
	if len(r.Types) > 0 {
		typ := b.Type
		if typ == "" {
			typ = "task"
		}
		if !slices.Contains(r.Types, typ) {
			return "", false
		}
		why = append(why, "type "+typ)
	}
	if r.MaxPriority != nil {
		if b.Priority > *r.MaxPriority {
			return "", false
		}
		why = append(why, fmt.Sprintf("P%d<=P%d", b.Priority, *r.MaxPriority))
	}
	if min := r.minAge(); min > 0 {
		if b.CreatedAt.IsZero() || v.now.Sub(b.CreatedAt) < min {
			return "", false
		}
		why = append(why, "created "+age(b.CreatedAt, v.now)+" ago")
	}
	return strings.Join(why, ", "), true
}

// acceptance is how many criteria b's "## Acceptance" section has, reading
// the description from the store when the listing left it out.
func (v intakeView) acceptance(b Task) (Task, int, error) {
	if strings.TrimSpace(b.Description) == "" && v.env.show != nil {
		full, err := v.env.show(b.ID)
		if err != nil {
			return b, 0, err
		}
		b.Description = full.Description
	}
	return b, len(acceptanceCriteria(b.Description)), nil
}

// decide runs every guard and the rules on b.
func (v intakeView) decide(b Task) IntakeDecision {
	d := IntakeDecision{Task: b.ID, Title: b.Title, Priority: b.Priority, Outcome: intakeSkipped, ruleIdx: -1, task: b}
	if why := v.guard(b); why != "" {
		d.Reason = why
		return d
	}
	idx, why := v.match(b)
	if idx < 0 {
		d.Reason = "no rule matched"
		return d
	}
	d.ruleIdx, d.Rule = idx, v.cfg.Intake.Rules[idx].Name
	full, n, err := v.acceptance(b)
	if err != nil {
		d.Reason = "cannot read the task: " + err.Error()
		return d
	}
	d.task = full
	if n == 0 {
		d.Reason = "no " + acceptHeading + " section with criteria (nothing to verify)"
		return d
	}
	if ts, ok := v.state.Tasks[b.ID]; ok && ts.Failures > 0 && v.now.Before(ts.RetryAt) {
		d.Reason = fmt.Sprintf("in failure backoff until %s after %d %s: %s", ts.RetryAt.UTC().Format(time.RFC3339), ts.Failures, plural(ts.Failures, "failure"), shortTitle(ts.LastError, 120))
		return d
	}
	d.Outcome = intakeEligible
	d.why = fmt.Sprintf("%s; ready, %d acceptance criteria", why, n)
	return d
}

// plan decides every open, unassigned task: eligible ones first in start
// order (rule order, priority, oldest created), then the rest by priority.
func (v intakeView) plan(tasks []Task) []IntakeDecision {
	var out []IntakeDecision
	for _, b := range tasks {
		if !intakeConsidered(b) {
			continue
		}
		out = append(out, v.decide(b))
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		ae, be := a.Outcome == intakeEligible, b.Outcome == intakeEligible
		if ae != be {
			return ae
		}
		if ae && a.ruleIdx != b.ruleIdx {
			return a.ruleIdx < b.ruleIdx
		}
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		if !a.task.CreatedAt.Equal(b.task.CreatedAt) {
			return a.task.CreatedAt.Before(b.task.CreatedAt)
		}
		return a.Task < b.Task
	})
	return out
}

// intakeLabelsFor is b as it will be dispatched: with the rule's labels,
// auto-dispatched and intake:<rule>. It returns the labels it adds.
func intakeLabelsFor(b Task, r IntakeRule) (Task, []string) {
	var added []string
	want := append(slices.Clone(r.AddLabels), intakeAutoLabel, intakeRuleLabel+r.Name)
	labels := slices.Clone(b.Labels)
	for _, l := range want {
		if !slices.Contains(labels, l) {
			labels = append(labels, l)
			added = append(added, l)
		}
	}
	b.Labels = labels
	return b, added
}

// intakeDial is the dial check an intake start takes: the dispatch class
// for b with role (and a role's spend class), against b's level as the dial
// sets it (own or global level, max, leases, autonomy off, its breaker), with
// the ticker as the actor, then the dispatch budget. It reads but never
// journals; dispatch's own check journals the pass.
//
// The level is the dial's as written, without the automated human-approval
// floor that raises an unbounded task's level for approval checks: an
// unselected task needs the dial at 5 before the ticker starts it on its own,
// as a scheduled dispatch reads the standing dial too.
func intakeDial(cfg Config, env IntakeEnv, b Task, r IntakeRule, now time.Time) (bool, int, int, string) {
	role, err := cfg.resolveRoleForTask(b, r.Role)
	if err != nil {
		return false, 0, maxStanding, err.Error()
	}
	cls, _, err := cfg.dispatchAutonomyClass(b, role)
	if err != nil {
		return false, 0, maxStanding, err.Error()
	}
	if role.Name == roleAutoresearch {
		spend := strings.TrimSpace(cfg.Autoresearch.DefaultSpendUSD)
		if spend == "" {
			return false, 0, classSpendUnknown, fmt.Sprintf("%v: role:autoresearch needs [autoresearch] default_spend_usd (unbounded spend is class %d)", errNotAutonomous, classSpendUnknown)
		}
		sc, err := spendClass(spend)
		if err != nil {
			return false, 0, classSpendUnknown, "autoresearch spend: " + err.Error()
		}
		cls = max(cls, sc)
	}
	if env.autonomy == nil {
		return false, 0, cls, "autonomy state unavailable"
	}
	s, stopped, err := env.autonomy()
	if err != nil {
		return false, 0, cls, "cannot read autonomy state: " + err.Error()
	}
	lvl, why := cfg.Autonomy.level(s, b, stopped, now)
	if cfg.autonomyDisabled(stopped) && lvl > stopCap {
		lvl, why = stopCap, "autonomy is off (`quartermaster autonomy on`)"
	}
	if _, err := cfg.allow(b.ID, intakeActor, "intake dispatch", cls, lvl, why); err != nil {
		return false, lvl, cls, err.Error()
	}
	if env.readJrn == nil {
		return false, lvl, cls, "journal unavailable"
	}
	recs, err := env.readJrn(now.Add(-budgetWindow))
	if err != nil {
		return false, lvl, cls, "cannot read autonomy journal: " + err.Error()
	}
	if spent := budgetSpent(cfg.Autonomy.Budget, recs, b.ID, cls, "dispatch"); spent != "" {
		return false, lvl, cls, fmt.Sprintf("%v: %s", errNotAutonomous, spent)
	}
	return true, lvl, cls, ""
}

// intakeWorkerWorking reports whether a is mid-turn: neither at rest
// (agentReady: idle or done) nor blocked at a prompt (a parked native worker
// is listed as blocked), the same split the fresh-handoff check draws. A
// worker still starting up has no settled status yet and counts as working,
// so a task a pass just started is not read as free capacity by the next.
func intakeWorkerWorking(a *Agent) bool {
	return a != nil && !agentReady(a) && a.Status != "blocked"
}

// intakeWorking counts the non-closed tasks whose worker is working.
func intakeWorking(tasks []Task, agents map[string]Agent) int {
	n := 0
	for _, b := range tasks {
		if b.Status == StatusClosed {
			continue
		}
		if a, ok := agents[agentName(b.ID)]; ok && intakeWorkerWorking(&a) {
			n++
		}
	}
	return n
}

// intakeOpen counts the non-closed tasks intake started: those carrying its
// auto-dispatched label.
func intakeOpen(tasks []Task) int {
	n := 0
	for _, b := range tasks {
		if b.Status != StatusClosed && b.HasLabel(intakeAutoLabel) {
			n++
		}
	}
	return n
}

// intakeCapacitySkip is why a pass with this many working tasks and this
// many open intake starts starts nothing, "" when there is room.
func intakeCapacitySkip(working, maxActive, open, maxOpen int) string {
	var why []string
	if working >= maxActive {
		why = append(why, fmt.Sprintf("%d of max_active %d tasks have a working worker", working, maxActive))
	}
	if maxOpen > 0 && open >= maxOpen {
		why = append(why, fmt.Sprintf("%d of max_open %d tasks intake started are still open", open, maxOpen))
	}
	if len(why) == 0 {
		return ""
	}
	return "at capacity: " + strings.Join(why, "; ")
}

// intakeRoom is how many tasks a pass may start: per_pass, less what
// max_active and max_open leave.
func intakeRoom(perPass, working, maxActive, open, maxOpen int) int {
	room := min(perPass, maxActive-working)
	if maxOpen > 0 {
		room = min(room, maxOpen-open)
	}
	return max(room, 0)
}

// IntakeReport is a dry run's or a pass's result.
type IntakeReport struct {
	Enabled bool      `json:"enabled"`
	DryRun  bool      `json:"dry_run,omitempty"`
	At      time.Time `json:"at"`
	// Live is how many non-closed tasks have a working worker.
	Live      int  `json:"live"`
	LiveKnown bool `json:"live_known"`
	MaxActive int  `json:"max_active"`
	// Open is how many non-closed tasks intake started; MaxOpen is 0 for
	// no limit.
	Open    int              `json:"open"`
	MaxOpen int              `json:"max_open,omitempty"`
	PerPass int              `json:"per_pass"`
	Skipped string           `json:"skipped,omitempty"`
	Started []IntakeStart    `json:"started"`
	Tasks   []IntakeDecision `json:"tasks"`

	// lastPass is when the pass that ran last ran: this one, or the one an
	// interval skip deferred to.
	lastPass time.Time
}

// intakeDryRun is what the next pass would start, and why every other open,
// unassigned task would not be. It writes nothing, and works with intake off.
func intakeDryRun(cfg Config, env IntakeEnv) (IntakeReport, error) {
	now := env.clock()
	ic := cfg.Intake
	rep := IntakeReport{Enabled: ic.Enabled, DryRun: true, At: now, MaxActive: ic.maxActive(), MaxOpen: ic.MaxOpen, PerPass: ic.perPass(), Started: []IntakeStart{}}
	if env.nonClosed == nil {
		return rep, errors.New("task reader unavailable")
	}
	tasks, err := env.nonClosed()
	if err != nil {
		return rep, err
	}
	st, err := loadIntakeState()
	if err != nil {
		return rep, err
	}
	v := newIntakeView(cfg, env, tasks, st, now)
	rep.Tasks = v.plan(tasks)
	rep.Open = intakeOpen(tasks)
	if env.agents != nil {
		if agents, complete, err := env.agents(); err == nil && complete {
			rep.Live, rep.LiveKnown = intakeWorking(tasks, agents), true
		}
	}
	if !rep.LiveKnown {
		rep.Skipped = "the worker list is unavailable or incomplete; a pass starts nothing then"
	} else {
		rep.Skipped = intakeCapacitySkip(rep.Live, rep.MaxActive, rep.Open, rep.MaxOpen)
	}
	room := intakeRoom(rep.PerPass, rep.Live, rep.MaxActive, rep.Open, rep.MaxOpen)
	if rep.Skipped != "" {
		room = 0
	}
	for i := range rep.Tasks {
		d := &rep.Tasks[i]
		if d.Outcome != intakeEligible {
			continue
		}
		r := cfg.Intake.Rules[d.ruleIdx]
		cand, _ := intakeLabelsFor(d.task, r)
		ok, lvl, cls, reason := intakeDial(cfg, env, cand, r, now)
		d.Level, d.Class = &lvl, &cls
		if ok {
			d.GivenLevel = intakeGivenLevel(r, lvl)
		}
		switch {
		case !ok:
			d.Outcome, d.Reason = intakeDenied, reason
		case room > 0:
			d.Outcome, d.Reason = intakeWouldStart, d.why
			room--
		default:
			d.Reason = d.why
		}
	}
	return rep, nil
}

// intakeOpts are how a pass was asked for.
type intakeOpts struct {
	// respectInterval skips the pass when the last one was less than an
	// interval ago (the ticker); `intake run` passes now.
	respectInterval bool
}

// runIntakePass runs one pass over tasks (the non-closed tasks) with agents
// (the live workers by name). It does nothing while intake is off.
func runIntakePass(cfg Config, env IntakeEnv, tasks []Task, agents map[string]Agent, agentsComplete bool, o intakeOpts) (IntakeReport, error) {
	ic := cfg.Intake
	now := env.clock()
	rep := IntakeReport{Enabled: ic.Enabled, At: now, MaxActive: ic.maxActive(), MaxOpen: ic.MaxOpen, PerPass: ic.perPass(), Started: []IntakeStart{}}
	if !ic.Enabled {
		return rep, errors.New("intake is off ([intake] enabled = false); `quartermaster intake` shows what it would start")
	}
	err := withIntakeLock(func(st *IntakeState) (bool, error) {
		if o.respectInterval && st.LastPass != nil && now.Sub(st.LastPass.At) < ic.interval() && !now.Before(st.LastPass.At) {
			rep.Skipped = "the last pass was less than an interval ago"
			rep.lastPass = st.LastPass.At
			return false, nil
		}
		rep.lastPass = now
		rep.Open = intakeOpen(tasks)
		pass := &IntakePassRecord{At: now, MaxActive: rep.MaxActive, Open: rep.Open, MaxOpen: rep.MaxOpen}
		prevSkip := ""
		if st.LastPass != nil {
			prevSkip = st.LastPass.Skipped
		}
		st.LastPass = pass
		v := newIntakeView(cfg, env, tasks, *st, now)
		pruneIntakeState(st, v)
		if !agentsComplete {
			pass.Skipped = "the worker list is incomplete"
		} else {
			rep.LiveKnown = true
			rep.Live = intakeWorking(tasks, agents)
			pass.Live = rep.Live
			pass.Skipped = intakeCapacitySkip(rep.Live, rep.MaxActive, rep.Open, rep.MaxOpen)
		}
		if pass.Skipped != "" {
			rep.Skipped = pass.Skipped
			if pass.Skipped != prevSkip {
				env.record(journalRecord{At: now, Kind: journalIntake, Class: -1, Action: intakeSkipped, Text: "intake pass started nothing: " + pass.Skipped})
			}
			return true, nil
		}
		rep.Tasks = v.plan(tasks)
		room := intakeRoom(rep.PerPass, rep.Live, rep.MaxActive, rep.Open, rep.MaxOpen)
		started := 0
		for i := range rep.Tasks {
			if started >= room {
				break
			}
			d := &rep.Tasks[i]
			if d.Outcome != intakeEligible {
				continue
			}
			if intakeStart(cfg, env, st, v, d, now) {
				started++
				pass.Started = append(pass.Started, IntakeStart{Task: d.Task, Rule: d.Rule, Level: *d.Level, Class: *d.Class, GivenLevel: d.GivenLevel})
			}
		}
		rep.Started = slices.Clone(pass.Started)
		if rep.Started == nil {
			rep.Started = []IntakeStart{}
		}
		return true, nil
	})
	return rep, err
}

// pruneIntakeState drops what it kept for tasks intake no longer considers.
func pruneIntakeState(st *IntakeState, v intakeView) {
	for id := range st.Tasks {
		if !v.live[id] {
			delete(st.Tasks, id)
		}
	}
}

// intakeStart starts one eligible task, re-reading it first, and records
// the outcome in d and st. It reports whether a worker was started.
func intakeStart(cfg Config, env IntakeEnv, st *IntakeState, v intakeView, d *IntakeDecision, now time.Time) bool {
	r := cfg.Intake.Rules[d.ruleIdx]
	// The listing may be a pass old: re-read the task and run every guard
	// on what it is now.
	if env.show != nil {
		fresh, err := env.show(d.Task)
		if err != nil {
			d.Outcome, d.Reason = intakeSkipped, "cannot read the task: "+err.Error()
			return false
		}
		again := v.decide(fresh)
		if again.Outcome != intakeEligible || again.ruleIdx != d.ruleIdx {
			d.Outcome, d.Reason = intakeSkipped, again.Reason
			if again.Reason == "" {
				d.Reason = "it now matches rule " + again.Rule
			}
			return false
		}
		d.task, d.why = again.task, again.why
	}
	cand, added := intakeLabelsFor(d.task, r)
	ok, lvl, cls, reason := intakeDial(cfg, env, cand, r, now)
	d.Level, d.Class = &lvl, &cls
	if !ok {
		intakeDeny(env, st, d, cls, reason, now)
		return false
	}
	rollback := func() {
		for _, l := range added {
			if env.setLabel != nil {
				if err := env.setLabel(d.Task, l, false); err != nil && env.logf != nil {
					env.logf("intake: %s: remove %s: %v", d.Task, l, err)
				}
			}
		}
	}
	var labelErr error
	if env.setLabel == nil {
		labelErr = errors.New("label writer unavailable")
	} else {
		for i, l := range added {
			if err := env.setLabel(d.Task, l, true); err != nil {
				labelErr = fmt.Errorf("label %s: %w", l, err)
				added = added[:i]
				break
			}
		}
	}
	if labelErr != nil {
		rollback()
		intakeFail(env, st, d, cls, labelErr, now)
		return false
	}
	if env.dispatch == nil {
		rollback()
		intakeFail(env, st, d, cls, errors.New("dispatcher unavailable"), now)
		return false
	}
	msg, err := env.dispatch(d.Task, DispatchOpts{Kind: r.Agent, Role: r.Role, By: intakeActor})
	if err != nil {
		rollback()
		if errors.Is(err, errNotAutonomous) {
			intakeDeny(env, st, d, cls, err.Error(), now)
			return false
		}
		intakeFail(env, st, d, cls, err, now)
		return false
	}
	delete(st.Tasks, d.Task)
	d.Outcome, d.Reason = intakeStarted, d.why
	// Only now, with the worker started, does the rule's level go on: the
	// dispatch was checked against the dial as it stood before the cap.
	given := ""
	if g := intakeGivenLevel(r, lvl); g != nil {
		if err := intakeGiveLevel(env, d.task, *g); err != nil {
			intakeLevelFail(env, d, r, lvl, cls, *g, err, now)
		} else {
			d.GivenLevel = g
			given = fmt.Sprintf("; given level %d (rule level %d)", *g, *r.Level)
		}
	}
	note := fmt.Sprintf("AUTO: [%s L%d C%d] dispatched by intake rule %s%s — %s", intakeActor, lvl, cls, r.Name, given, d.why)
	if env.note != nil {
		if err := env.note(d.Task, note); err != nil && env.logf != nil {
			env.logf("intake: note %s: %v", d.Task, err)
		}
	}
	text := fmt.Sprintf("intake rule %s started %s (%s)%s: %s", r.Name, d.Task, shortTitle(d.Title, 60), given, d.why)
	if msg != "" {
		text += " — " + shortTitle(msg, 100)
	}
	env.record(journalRecord{At: now, Kind: journalIntake, Task: d.Task, Class: cls, Action: intakeStarted, Pass: true, Text: text})
	return true
}

// intakeGivenLevel is the level a task r starts gets, nil when r sets none:
// the lower of r's level and dial, the level the dial gives the task. A
// rule never raises a level.
func intakeGivenLevel(r IntakeRule, dial int) *int {
	if r.Level == nil {
		return nil
	}
	n := min(*r.Level, dial)
	return &n
}

// intakeGiveLevel gives b its own level n through setLevel, the path
// `quartermaster autonomy level` takes. A task whose own level is already n
// keeps its label. When setLevel fails after the label went on (a worker
// notice that could not be delivered, say), the task is re-read and the
// label that is there counts.
func intakeGiveLevel(env IntakeEnv, b Task, n int) error {
	if own, ok := ownLevel(b); ok && own == n {
		return nil
	}
	if env.setLevel == nil {
		return errors.New("level writer unavailable")
	}
	err := env.setLevel(b.ID, n)
	if err == nil {
		return nil
	}
	if env.show != nil {
		if fresh, serr := env.show(b.ID); serr == nil && fresh.HasLabel(levelLabel+strconv.Itoa(n)) {
			if own, ok := ownLevel(fresh); ok && own == n {
				if env.logf != nil {
					env.logf("intake: %s: level %d set, but: %v", b.ID, n, err)
				}
				return nil
			}
		}
	}
	return err
}

// intakeLevelFail records a rule level that could not be given to a task
// whose worker is already running: a note on the task, a journal record
// and one inbox item, since the worker runs at the dial's level.
func intakeLevelFail(env IntakeEnv, d *IntakeDecision, r IntakeRule, dial, cls, n int, err error, now time.Time) {
	text := fmt.Sprintf("intake rule %s started %s but could not give it level %d (%s%d): %v; its worker is running at the dial's level %d", r.Name, d.Task, n, levelLabel, n, err, dial)
	if env.note != nil {
		if nerr := env.note(d.Task, text); nerr != nil && env.logf != nil {
			env.logf("intake: note %s: %v", d.Task, nerr)
		}
	}
	env.record(journalRecord{At: now, Kind: journalIntake, Task: d.Task, Class: cls, Action: intakeLevelFailed, Text: text})
	if env.event != nil {
		summary := fmt.Sprintf("intake started %s (%s) under rule %s but could not set %s%d: %s. Its worker is running at the dial's level %d; set the level with `quartermaster autonomy level %d %s`.",
			d.Task, shortTitle(d.Title, 60), r.Name, levelLabel, n, shortTitle(err.Error(), 200), dial, n, d.Task)
		if eerr := env.event(Event{Task: d.Task, Kind: EventIntakeFailed, Summary: summary, At: now, Clears: &InboxCondition{Kind: compatEventTaskClosed, Task: d.Task}}); eerr != nil && env.logf != nil {
			env.logf("intake: %s: inbox: %v", d.Task, eerr)
		}
	}
}

// intakeDeny records a dial refusal: in the journal once per reason, and
// never in the inbox.
func intakeDeny(env IntakeEnv, st *IntakeState, d *IntakeDecision, cls int, reason string, now time.Time) {
	d.Outcome, d.Reason = intakeDenied, reason
	ts := st.Tasks[d.Task]
	if ts.Denied == reason {
		return
	}
	ts.Denied = reason
	st.Tasks[d.Task] = ts
	env.record(journalRecord{At: now, Kind: journalIntake, Task: d.Task, Class: cls, Action: intakeDenied, Text: fmt.Sprintf("intake rule %s held %s: %s", d.Rule, d.Task, reason)})
}

// intakeFail counts a failed start: an hour's backoff, and at
// intakeMaxFailures the intake-failed label and one inbox item.
func intakeFail(env IntakeEnv, st *IntakeState, d *IntakeDecision, cls int, err error, now time.Time) {
	ts := st.Tasks[d.Task]
	ts.Failures++
	ts.LastFailure = now
	ts.LastError = err.Error()
	ts.RetryAt = now.Add(intakeBackoff)
	ts.Denied = ""
	d.Outcome = intakeFailed
	d.Reason = fmt.Sprintf("dispatch failed (%d of %d): %v", ts.Failures, intakeMaxFailures, err)
	env.record(journalRecord{At: now, Kind: journalIntake, Task: d.Task, Class: cls, Action: intakeFailed, Text: fmt.Sprintf("intake rule %s could not start %s (failure %d of %d): %v", d.Rule, d.Task, ts.Failures, intakeMaxFailures, err)})
	if ts.Failures >= intakeMaxFailures && !ts.Alerted {
		if env.setLabel != nil {
			if lerr := env.setLabel(d.Task, intakeFailedLabel, true); lerr != nil && env.logf != nil {
				env.logf("intake: %s: label %s: %v", d.Task, intakeFailedLabel, lerr)
			}
		}
		if env.event != nil {
			summary := fmt.Sprintf("intake could not start %s (%s) after %d tries; labelled %s, so intake leaves it alone until the label is removed. Last error: %s",
				d.Task, shortTitle(d.Title, 60), ts.Failures, intakeFailedLabel, shortTitle(err.Error(), 200))
			if eerr := env.event(Event{Task: d.Task, Kind: EventIntakeFailed, Summary: summary, At: now, Clears: &InboxCondition{Kind: compatEventTaskClosed, Task: d.Task}}); eerr != nil && env.logf != nil {
				env.logf("intake: %s: inbox: %v", d.Task, eerr)
			}
		}
		ts.Alerted = true
	}
	st.Tasks[d.Task] = ts
}

// intakeLast is when the ticker last ran a pass, so ticks between passes
// read nothing.
var intakeLast atomic.Int64

// readIntakeInputs reads the tasks and the worker list a pass counts
// capacity from, as they are now. `quartermaster intake run` and the
// ticker's pass share it.
func readIntakeInputs(env IntakeEnv) ([]Task, map[string]Agent, bool, error) {
	if env.nonClosed == nil || env.agents == nil {
		return nil, nil, false, errors.New("task or worker reader unavailable")
	}
	tasks, err := env.nonClosed()
	if err != nil {
		return nil, nil, false, err
	}
	agents, complete, err := env.agents()
	if err != nil {
		return nil, nil, false, fmt.Errorf("list workers: %w", err)
	}
	return tasks, agents, complete, nil
}

// intakeTickerEnv builds a pass's env from the ticker; tests replace it.
var intakeTickerEnv = func(t Ticker) IntakeEnv {
	env := liveIntakeEnv(t.cfg, t.herdr, t.tasks)
	if t.log != nil {
		env.logf = t.log.Printf
	}
	return env
}

func init() {
	registerTickHook(tickHook{Name: "intake.pass", Run: intakeTickHook})
}

// intakeTickHook runs a pass every interval while intake is on.
func intakeTickHook(t Ticker, p tickPass) error {
	ic := t.cfg.Intake
	if !ic.Enabled {
		return nil
	}
	last := intakeLast.Load()
	if last != 0 && p.Now.Sub(time.Unix(0, last)) < ic.interval() && !p.Now.Before(time.Unix(0, last)) {
		return nil
	}
	env := intakeTickerEnv(t)
	now := p.Now
	env.now = func() time.Time { return now }
	// Capacity is counted from a fresh read, not the pass's opening
	// snapshot: schedules and rollouts dispatch earlier in the same pass,
	// and a task a schedule just created is not in the snapshot at all.
	tasks, agents, complete, err := readIntakeInputs(env)
	var rep IntakeReport
	if err == nil {
		rep, err = runIntakePass(t.cfg, env, tasks, agents, complete, intakeOpts{respectInterval: true})
	}
	if err != nil {
		// Try again next interval, not every tick.
		intakeLast.Store(now.UnixNano())
		return fmt.Errorf("intake: %w", err)
	}
	if !rep.lastPass.IsZero() {
		intakeLast.Store(rep.lastPass.UnixNano())
	}
	if env.logf != nil {
		for _, s := range rep.Started {
			env.logf("intake: rule %s started %s", s.Rule, s.Task)
		}
	}
	return nil
}

// IntakeStatus is `quartermaster intake status`.
type IntakeStatus struct {
	Enabled  bool   `json:"enabled"`
	Interval string `json:"interval"`
	// MaxActive and MaxOpen are the limits as configured now (MaxOpen 0: no
	// limit); the last pass records the ones it ran with.
	MaxActive int                    `json:"max_active"`
	MaxOpen   int                    `json:"max_open,omitempty"`
	LastPass  *IntakePassRecord      `json:"last_pass,omitempty"`
	Backoff   []IntakeBackoffSummary `json:"backoff"`
}

// IntakeBackoffSummary is a task in failure backoff, or given up on.
type IntakeBackoffSummary struct {
	Task      string    `json:"task"`
	Failures  int       `json:"failures"`
	RetryAt   time.Time `json:"retry_at"`
	LastError string    `json:"last_error"`
	GivenUp   bool      `json:"given_up,omitempty"`
}

func intakeStatusOf(cfg Config, now time.Time) (IntakeStatus, error) {
	st, err := loadIntakeState()
	if err != nil {
		return IntakeStatus{}, err
	}
	out := IntakeStatus{Enabled: cfg.Intake.Enabled, Interval: cfg.Intake.interval().String(), MaxActive: cfg.Intake.maxActive(), MaxOpen: cfg.Intake.MaxOpen, LastPass: st.LastPass, Backoff: []IntakeBackoffSummary{}}
	ids := make([]string, 0, len(st.Tasks))
	for id := range st.Tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		ts := st.Tasks[id]
		if ts.Failures == 0 {
			continue
		}
		given := ts.Failures >= intakeMaxFailures
		if !given && !now.Before(ts.RetryAt) {
			continue
		}
		out.Backoff = append(out.Backoff, IntakeBackoffSummary{Task: id, Failures: ts.Failures, RetryAt: ts.RetryAt, LastError: ts.LastError, GivenUp: given})
	}
	return out, nil
}

// intakeLevelText renders a decision's level and class, and the level a
// rule with level would give the task: L5 C5 -> L4.
func intakeLevelText(d IntakeDecision) string {
	if d.Level == nil || d.Class == nil {
		return "-"
	}
	out := "L" + strconv.Itoa(*d.Level) + " C" + strconv.Itoa(*d.Class)
	if d.GivenLevel != nil {
		out += " -> L" + strconv.Itoa(*d.GivenLevel)
	}
	return out
}

// intakeGivenText is ", given L<n>" for a start its rule gave a level.
func intakeGivenText(s IntakeStart) string {
	if s.GivenLevel == nil {
		return ""
	}
	return ", given L" + strconv.Itoa(*s.GivenLevel)
}
