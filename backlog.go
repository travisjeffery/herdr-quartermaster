package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Backlog expiry: open tasks age visibly, then expire on their own (issue
// #454).
//
// A backlog nobody prunes grows until nobody trusts it, and intake pulling
// from it then means little. So a task nobody has touched for expire_after
// (60 days by default), with nothing holding it open, closes itself with a
// note saying it expired and how to bring it back. Reopening restores it
// with its whole history: notes are append-only and the task row is never
// deleted.
//
// What holds a task open: it is held (a HOLD, a hold or keep_labels label,
// status paused, or a tripped circuit breaker), snoozed, scheduled (a schedule:* label, a defer_until
// still ahead, a pending timer, an active watch), blocked (status blocked or
// an open blocker), blocking open work, a parent with open children, being
// worked (in_progress, a live worker, rolling-out, an open PR on its
// branch), or touched within the window. Only open and needs_me tasks
// expire.
//
// Nothing expires without warning. A task goes on notice warn_before (7
// days by default) ahead of its expiry, and expires only once it has been on
// notice that long without being touched. The first pass on an install, and
// any pass after a gap longer than warn_before (expiry turned off, or the
// ticker down), only warns: it starts every notice afresh, expires nothing,
// and raises one backlog_notice inbox item. An install upgrading into this
// therefore gets a week's warning, in the digest and the inbox, before the
// first task closes.
//
// The ticker runs a pass hourly. State lives in backlog.json in the state
// directory, written under backlog.lock. Expiry closes are by the ticker,
// with a close reason starting "expired: "; they carry no AUTO: note, so the
// digest folds them into one line.

const (
	backlogStateFile = "backlog.json"
	backlogLockFile  = "backlog.lock"

	// backlogActor is who an expiry is by: never the operator.
	backlogActor = "ticker"
	// journalBacklog is a backlog pass outcome.
	journalBacklog = "backlog"

	// backlogExpiredPrefix starts an expired task's close reason: views and
	// the digest tell an expiry from finished work by it.
	backlogExpiredPrefix = "expired: "

	// backlogHoldLabel always holds a task open; [backlog] keep_labels adds
	// more.
	backlogHoldLabel = "hold"

	backlogDefaultExpireAfter = 60 * 24 * time.Hour
	backlogDefaultWarnBefore  = 7 * 24 * time.Hour
	backlogMinExpireAfter     = 7 * 24 * time.Hour
	backlogMinWarnBefore      = 24 * time.Hour
	backlogInterval           = time.Hour
	// backlogBulkNotice is how many tasks going on notice in one pass raise
	// an inbox item even when the pass is not a warning pass.
	backlogBulkNotice = 25

	backlogExpired     = "expired"
	backlogWouldExpire = "would_expire"
	backlogOnNotice    = "on_notice"
	backlogKept        = "kept"
	backlogFailed      = "failed"
)

// EventBacklogNotice is the one inbox item a warning pass raises: tasks went
// on notice and expire unless touched.
const EventBacklogNotice EventKind = "backlog_notice"

// BacklogConfig is [backlog].
type BacklogConfig struct {
	// Expire turns expiry on; default on. Off, no pass runs and no state is
	// written; `quartermaster backlog` still dry-runs, and tasks still show
	// their age.
	Expire *bool `toml:"expire"`
	// ExpireAfter is how long a task goes untouched before it expires:
	// 60d by default, at least 7d.
	ExpireAfter string `toml:"expire_after"`
	// WarnBefore is how long a task is on notice before it expires: 7d by
	// default, at least 1d and less than expire_after.
	WarnBefore string `toml:"warn_before"`
	// KeepLabels are labels that hold a task open, besides hold.
	KeepLabels []string `toml:"keep_labels"`
}

func (c BacklogConfig) enabled() bool { return c.Expire == nil || *c.Expire }

func (c BacklogConfig) expireAfter() time.Duration {
	if d, err := parseBacklogDuration(c.ExpireAfter); err == nil && d > 0 {
		return d
	}
	return backlogDefaultExpireAfter
}

func (c BacklogConfig) warnBefore() time.Duration {
	w := backlogDefaultWarnBefore
	if d, err := parseBacklogDuration(c.WarnBefore); err == nil && d > 0 {
		w = d
	}
	// A bad pair never reaches here past validation; clamp anyway so the
	// notice window is never wider than the expiry window.
	return min(w, c.expireAfter()/2)
}

// keepLabels are the labels that hold a task open.
func (c BacklogConfig) keepLabels() []string {
	out := []string{backlogHoldLabel}
	for _, l := range c.KeepLabels {
		if !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out
}

func parseBacklogDuration(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	return parseSnoozeDuration(raw)
}

// validateBacklog checks [backlog] on load.
func (c Config) validateBacklog(md *toml.MetaData) error {
	bc := c.Backlog
	if md != nil {
		for _, k := range md.Undecoded() {
			if len(k) > 1 && k[0] == "backlog" {
				return fmt.Errorf("[backlog] unknown key %q", strings.Join(k[1:], "."))
			}
		}
	}
	expire, warn := backlogDefaultExpireAfter, backlogDefaultWarnBefore
	if strings.TrimSpace(bc.ExpireAfter) != "" {
		d, err := parseSnoozeDuration(bc.ExpireAfter)
		if err != nil || d < backlogMinExpireAfter {
			return fmt.Errorf("[backlog] expire_after %q: want a duration of at least 7d, such as 60d or 8w", bc.ExpireAfter)
		}
		expire = d
	}
	if strings.TrimSpace(bc.WarnBefore) != "" {
		d, err := parseSnoozeDuration(bc.WarnBefore)
		if err != nil || d < backlogMinWarnBefore {
			return fmt.Errorf("[backlog] warn_before %q: want a duration of at least 1d, such as 7d", bc.WarnBefore)
		}
		warn = d
	}
	if warn*2 > expire {
		return fmt.Errorf("[backlog] warn_before %s must be at most half of expire_after %s", durationWords(warn), durationWords(expire))
	}
	for _, l := range bc.KeepLabels {
		if strings.TrimSpace(l) == "" || strings.TrimSpace(l) != l {
			return fmt.Errorf("[backlog] keep_labels has an empty or padded entry %q", l)
		}
	}
	return nil
}

// BacklogState is backlog.json.
type BacklogState struct {
	Version int `json:"version"`
	// Checked is when the last pass that read the backlog ran. A gap longer
	// than warn_before since it makes the next pass a warning pass.
	Checked  time.Time                `json:"checked,omitzero"`
	LastPass *BacklogPassRecord       `json:"last_pass,omitempty"`
	Notices  map[string]BacklogNotice `json:"notices,omitempty"`
}

// BacklogNotice is a task on notice: when it went on notice, the touch it
// was untouched since, and when it expires unless touched again.
type BacklogNotice struct {
	Since     time.Time `json:"since"`
	Touched   time.Time `json:"touched"`
	ExpiresAt time.Time `json:"expires_at"`
}

// BacklogPassRecord is what the last pass did.
type BacklogPassRecord struct {
	At      time.Time `json:"at"`
	Warning bool      `json:"warning,omitempty"`
	Skipped string    `json:"skipped,omitempty"`
	Noticed int       `json:"noticed,omitempty"`
	Notice  int       `json:"on_notice,omitempty"`
	Expired []string  `json:"expired,omitempty"`
	Failed  []string  `json:"failed,omitempty"`
}

func backlogStatePath() string { return filepath.Join(stateDir(), backlogStateFile) }
func backlogLockPath() string  { return filepath.Join(stateDir(), backlogLockFile) }

// loadBacklogState reads backlog.json; a missing file is an empty state, a
// corrupt one an error (fail closed: a pass that lost its notices would
// warn again rather than expire, but a reader should say so).
func loadBacklogState() (BacklogState, error) {
	st := BacklogState{Version: 1, Notices: map[string]BacklogNotice{}}
	b, err := os.ReadFile(backlogStatePath())
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("read %s: %w", backlogStatePath(), err)
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return BacklogState{}, fmt.Errorf("parse %s: %w", backlogStatePath(), err)
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Notices == nil {
		st.Notices = map[string]BacklogNotice{}
	}
	return st, nil
}

// loadBacklogNotices is the tasks on notice, for views; nil when there are
// none or the state can't be read.
func loadBacklogNotices() map[string]BacklogNotice {
	st, err := loadBacklogState()
	if err != nil || len(st.Notices) == 0 {
		return nil
	}
	return st.Notices
}

func saveBacklogState(st BacklogState) error {
	st.Version = 1
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(backlogStatePath(), append(b, '\n'))
}

// withBacklogLock holds backlog.lock while fn runs on backlog.json, and
// writes it back when fn says it changed.
func withBacklogLock(fn func(*BacklogState) (dirty bool, err error)) error {
	if err := os.MkdirAll(stateDir(), 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(backlogLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
	st, err := loadBacklogState()
	if err != nil {
		return err
	}
	dirty, err := fn(&st)
	if dirty {
		if serr := saveBacklogState(st); serr != nil {
			return errors.Join(err, serr)
		}
	}
	return err
}

// BacklogEnv is what a pass reads and changes, so tests run it on fakes.
type BacklogEnv struct {
	nonClosed func() ([]Task, error)
	// closed lists tasks closed since a time, for status.
	closed func(since time.Time) ([]Task, error)
	agents func() (map[string]Agent, bool, error)
	show   func(id string) (Task, error)
	// close closes b with reason only while it is still as read: a task
	// touched since fails with store.ErrConflict.
	close   func(b Task, reason string) error
	event   func(Event) error
	journal func(journalRecord) error
	snoozes func() (SnoozeState, error)
	// holds, timers and watches are the tasks with a HOLD, a pending timer
	// and an active watch.
	holds   func() (map[string]bool, error)
	timers  func() (map[string]bool, error)
	watches func() (map[string]bool, error)
	// breakers are the tasks whose automated steps a tripped circuit
	// breaker has paused; an expiry is one of those steps.
	breakers func() (map[string]autonomyBreaker, error)
	// prs is the ticker's last view of each task's branch PR.
	prs  func() map[string]PR
	now  func() time.Time
	logf func(string, ...any)
}

func liveBacklogEnv(cfg Config, h Herdr) BacklogEnv {
	hh := h.on(cfg.coordSocket())
	read := cfg.readTasks()
	writer := Tasks{dir: cfg.tasksDir(), actor: backlogActor}
	return BacklogEnv{
		nonClosed: read.NonClosed,
		closed: func(since time.Time) ([]Task, error) {
			return read.list("--status", StatusClosed, "--closed-after", since.UTC().Format(time.RFC3339))
		},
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
		show:    read.Show,
		close:   func(b Task, reason string) error { return closeExpiredTask(writer, b, reason) },
		event:   writeEvent,
		journal: appendJournal,
		snoozes: loadSnoozeStateChecked,
		holds:   heldTasks,
		timers: func() (map[string]bool, error) {
			list, err := listTimers(timerListFilter{})
			if err != nil {
				return nil, err
			}
			out := map[string]bool{}
			for _, t := range list {
				out[t.Task] = true
			}
			return out, nil
		},
		watches: func() (map[string]bool, error) {
			ws, err := loadWatches()
			if err != nil {
				return nil, err
			}
			out := map[string]bool{}
			for _, w := range ws {
				if w.Status == WatchStatusActive {
					out[w.Task] = true
				}
			}
			return out, nil
		},
		breakers: loadBreakers,
		prs:      func() map[string]PR { return loadState().PRs },
		now:      time.Now,
	}
}

// closeExpiredTask closes b as the ticker with reason, which the store
// records as a "Closed: <reason>" note, and only while b is still in the
// status and at the updated_at it was read with: a touch since keeps it
// open (store.ErrConflict). It is not `quartermaster close`: an expiry says
// nothing was finished, so there is nothing for a verifier to check, and
// reopening undoes it.
func closeExpiredTask(writer Tasks, b Task, reason string) error {
	rt, pg, err := openRuntimePG(context.Background())
	if err != nil {
		return err
	}
	if pg {
		return rt.tasks.CloseIfUntouched(context.Background(), b.ID, b.Status, b.UpdatedAt, backlogActor, reason)
	}
	_, err = writer.run("close", b.ID, "--reason", reason)
	return err
}

// heldTasks is every task with a HOLD (job.go).
func heldTasks() (map[string]bool, error) {
	out := map[string]bool{}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		hs, herr := rt.runs.ListTaskHolds(context.Background())
		if herr != nil {
			return nil, herr
		}
		for _, h := range hs {
			out[h.Task] = true
		}
		return out, nil
	}
	entries, err := os.ReadDir(jobHoldsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok && !e.IsDir() {
			out[id] = true
		}
	}
	return out, nil
}

func (e BacklogEnv) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

func (e BacklogEnv) record(r journalRecord) {
	if e.journal == nil {
		return
	}
	if err := e.journal(r); err != nil && e.logf != nil {
		e.logf("backlog: journal: %v", err)
	}
}

// backlogView is one pass's read of everything that can hold a task open.
type backlogView struct {
	cfg      BacklogConfig
	now      time.Time
	live     map[string]bool
	children map[string]int
	blocking map[string][]string
	agents   map[string]Agent
	snoozes  SnoozeState
	holds    map[string]bool
	timers   map[string]bool
	watches  map[string]bool
	breakers map[string]autonomyBreaker
	prs      map[string]PR
}

// newBacklogView reads the holds, timers and watches. A source it can't
// read fails the view: a pass that can't see what holds a task open
// expires nothing.
func newBacklogView(cfg BacklogConfig, env BacklogEnv, tasks []Task, agents map[string]Agent, now time.Time) (backlogView, error) {
	v := backlogView{cfg: cfg, now: now, live: map[string]bool{}, children: openChildCounts(tasks), blocking: map[string][]string{}, agents: agents}
	for _, b := range tasks {
		if b.Status != StatusClosed {
			v.live[b.ID] = true
		}
	}
	for _, b := range tasks {
		if b.Status == StatusClosed {
			continue
		}
		for _, d := range b.Dependencies {
			if d.Type == "blocks" && v.live[d.DependsOn] {
				v.blocking[d.DependsOn] = append(v.blocking[d.DependsOn], b.ID)
			}
		}
	}
	var err error
	if env.snoozes != nil {
		if v.snoozes, err = env.snoozes(); err != nil {
			return v, fmt.Errorf("snoozes: %w", err)
		}
	}
	read := func(name string, f func() (map[string]bool, error)) (map[string]bool, error) {
		if f == nil {
			return nil, nil
		}
		m, err := f()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return m, nil
	}
	if v.holds, err = read("holds", env.holds); err != nil {
		return v, err
	}
	if v.timers, err = read("timers", env.timers); err != nil {
		return v, err
	}
	if v.watches, err = read("watches", env.watches); err != nil {
		return v, err
	}
	if env.breakers != nil {
		if v.breakers, err = env.breakers(); err != nil {
			return v, fmt.Errorf("circuit breakers: %w", err)
		}
	}
	if env.prs != nil {
		v.prs = env.prs()
	}
	return v, nil
}

// backlogTouched is when b was last touched: its last update, else its
// creation; zero when neither is known.
func backlogTouched(b Task) time.Time {
	if !b.UpdatedAt.IsZero() {
		return b.UpdatedAt
	}
	return b.CreatedAt
}

// keep is why b must not expire, "" when nothing holds it open. Recency is
// the caller's: keep is everything else.
func (v backlogView) keep(b Task) string {
	switch b.Status {
	case StatusOpen, StatusNeedsMe:
	case store.StatusPaused:
		return "held: paused"
	case StatusBlocked:
		return "blocked"
	case StatusInProgress:
		return "in progress"
	default:
		return "status " + b.Status
	}
	for _, l := range v.cfg.keepLabels() {
		if b.HasLabel(l) {
			return "held: labelled " + l
		}
	}
	if v.holds[b.ID] {
		return "held"
	}
	if br, ok := v.breakers[b.ID]; ok {
		return "held: paused by a circuit breaker (" + br.Reason + ")"
	}
	if e, ok := v.snoozes.activeFor(b, v.now); ok {
		return "snoozed until " + e.Until.Local().Format("Jan 2")
	}
	for _, l := range b.Labels {
		if strings.HasPrefix(l, scheduleLabel) {
			return "scheduled (" + l + ")"
		}
	}
	if b.DeferUntil != nil && v.now.Before(*b.DeferUntil) {
		return "deferred until " + b.DeferUntil.Local().Format("Jan 2")
	}
	if v.timers[b.ID] {
		return "a timer is pending on it"
	}
	if v.watches[b.ID] {
		return "a watch is active on it"
	}
	if blockers := waitsOn(b, v.live); len(blockers) > 0 {
		return "blocked by " + strings.Join(blockers, ", ")
	}
	if blocked := v.blocking[b.ID]; len(blocked) > 0 {
		return "blocks " + strings.Join(blocked, ", ")
	}
	if n := v.children[b.ID]; n > 0 {
		return fmt.Sprintf("a parent with %d open %s", n, plural(n, "child"))
	}
	if _, ok := v.agents[agentName(b.ID)]; ok {
		return "a worker is on it"
	}
	if b.HasLabel(LabelRollingOut) {
		return "rolling out"
	}
	if pr, ok := v.prs[b.ID]; ok && pr.State == "OPEN" {
		return fmt.Sprintf("its PR #%d is open", pr.Number)
	}
	return ""
}

// BacklogDecision is what a pass makes of one task past the notice line.
type BacklogDecision struct {
	Task      string    `json:"task"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	Priority  int       `json:"priority"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	// Untouched is how long it has gone untouched, in words.
	Untouched string `json:"untouched"`
	// Outcome is expired, failed, would_expire (a dry run), on_notice or
	// kept.
	Outcome string `json:"outcome"`
	// Reason is why a kept task is held open, or why an expiry failed.
	Reason    string     `json:"reason,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`

	task Task
}

// BacklogReport is a dry run's or a pass's result.
type BacklogReport struct {
	Enabled     bool      `json:"enabled"`
	DryRun      bool      `json:"dry_run,omitempty"`
	At          time.Time `json:"at"`
	ExpireAfter string    `json:"expire_after"`
	WarnBefore  string    `json:"warn_before"`
	// Warning is a pass that only warns: the first, or the first after a
	// gap longer than warn_before. In a dry run, the next pass will be one.
	Warning bool   `json:"warning,omitempty"`
	Skipped string `json:"skipped,omitempty"`
	// Counts by outcome; Fresh is tasks touched too recently to be on
	// notice, and Noticed the ones that went on notice in this pass.
	Expired  int               `json:"expired"`
	OnNotice int               `json:"on_notice"`
	Kept     int               `json:"kept"`
	Fresh    int               `json:"fresh"`
	Noticed  int               `json:"noticed"`
	Tasks    []BacklogDecision `json:"tasks"`

	lastPass time.Time
}

func newBacklogReport(cfg BacklogConfig, now time.Time, dry bool) BacklogReport {
	return BacklogReport{Enabled: cfg.enabled(), DryRun: dry, At: now, ExpireAfter: durationWords(cfg.expireAfter()), WarnBefore: durationWords(cfg.warnBefore()), Tasks: []BacklogDecision{}}
}

// backlogWarningPass reports whether a pass at now only warns: no pass has
// read the backlog yet, or none has for longer than warn_before.
func backlogWarningPass(cfg BacklogConfig, st BacklogState, now time.Time) bool {
	return st.Checked.IsZero() || now.Sub(st.Checked) > cfg.warnBefore()
}

// planBacklog decides every task in tasks against st as of now. It returns
// the report's decisions (would_expire, on_notice, kept) and the notices a
// pass leaves: a task past the notice line with nothing holding it goes on
// notice, or stays on it while untouched; every other notice is dropped. A
// warning pass starts every notice afresh and expires nothing.
func planBacklog(v backlogView, tasks []Task, st BacklogState, now time.Time, rep *BacklogReport) map[string]BacklogNotice {
	window, warn := v.cfg.expireAfter(), v.cfg.warnBefore()
	warning := backlogWarningPass(v.cfg, st, now)
	rep.Warning = warning
	notices := map[string]BacklogNotice{}
	for _, b := range tasks {
		if b.Status == StatusClosed {
			continue
		}
		touched := backlogTouched(b)
		if touched.IsZero() || now.Sub(touched) < window-warn {
			if b.Status == StatusOpen || b.Status == StatusNeedsMe {
				rep.Fresh++
			}
			continue
		}
		d := BacklogDecision{Task: b.ID, Title: b.Title, Status: b.Status, Priority: b.Priority, UpdatedAt: b.UpdatedAt, Untouched: durationWords(now.Sub(touched)), task: b}
		if why := v.keep(b); why != "" {
			if b.Status != StatusOpen && b.Status != StatusNeedsMe {
				continue // only open and needs_me tasks ever expire; the rest aren't backlog
			}
			d.Outcome, d.Reason = backlogKept, why
			rep.Kept++
			rep.Tasks = append(rep.Tasks, d)
			continue
		}
		n, ok := st.Notices[b.ID]
		if !ok || !n.Touched.Equal(touched) || warning {
			n = BacklogNotice{Since: now, Touched: touched}
			rep.Noticed++
		}
		n.ExpiresAt = touched.Add(window)
		if at := n.Since.Add(warn); at.After(n.ExpiresAt) {
			n.ExpiresAt = at
		}
		notices[b.ID] = n
		at := n.ExpiresAt
		d.ExpiresAt = &at
		if !warning && !now.Before(n.ExpiresAt) {
			d.Outcome = backlogWouldExpire
		} else {
			d.Outcome = backlogOnNotice
			rep.OnNotice++
		}
		rep.Tasks = append(rep.Tasks, d)
	}
	sortBacklogDecisions(rep.Tasks)
	return notices
}

var backlogOutcomeRank = map[string]int{backlogExpired: 0, backlogWouldExpire: 0, backlogFailed: 1, backlogOnNotice: 2, backlogKept: 3}

func sortBacklogDecisions(ds []BacklogDecision) {
	sort.SliceStable(ds, func(i, j int) bool {
		a, b := ds[i], ds[j]
		if ra, rb := backlogOutcomeRank[a.Outcome], backlogOutcomeRank[b.Outcome]; ra != rb {
			return ra < rb
		}
		if a.ExpiresAt != nil && b.ExpiresAt != nil && !a.ExpiresAt.Equal(*b.ExpiresAt) {
			return a.ExpiresAt.Before(*b.ExpiresAt)
		}
		ta, tb := backlogTouched(a.task), backlogTouched(b.task)
		if !ta.Equal(tb) {
			return ta.Before(tb)
		}
		return a.Task < b.Task
	})
}

// backlogDryRun is what the next pass would do. It writes nothing, and works
// with expiry off.
func backlogDryRun(cfg Config, env BacklogEnv) (BacklogReport, error) {
	bc := cfg.Backlog
	now := env.clock()
	rep := newBacklogReport(bc, now, true)
	if env.nonClosed == nil {
		return rep, errors.New("task reader unavailable")
	}
	tasks, err := env.nonClosed()
	if err != nil {
		return rep, err
	}
	st, err := loadBacklogState()
	if err != nil {
		return rep, err
	}
	agents, complete := map[string]Agent{}, false
	if env.agents != nil {
		if a, c, aerr := env.agents(); aerr == nil {
			agents, complete = a, c
		}
	}
	if !complete {
		rep.Skipped = "the worker list is unavailable or incomplete; a pass expires nothing then"
	}
	v, err := newBacklogView(bc, env, tasks, agents, now)
	if err != nil {
		return rep, err
	}
	planBacklog(v, tasks, st, now, &rep)
	if !complete {
		for i := range rep.Tasks {
			if rep.Tasks[i].Outcome == backlogWouldExpire {
				rep.Tasks[i].Outcome = backlogOnNotice
				rep.OnNotice++
			}
		}
	}
	for _, d := range rep.Tasks {
		if d.Outcome == backlogWouldExpire {
			rep.Expired++
		}
	}
	return rep, nil
}

// backlogOpts are how a pass was asked for.
type backlogOpts struct {
	// respectInterval skips the pass when the last one was less than an
	// interval ago (the ticker); `backlog run` passes now.
	respectInterval bool
}

// runBacklogPass runs one pass over tasks (the non-closed tasks) with agents
// (the live workers by name). It does nothing while expiry is off.
func runBacklogPass(cfg Config, env BacklogEnv, tasks []Task, agents map[string]Agent, agentsComplete bool, o backlogOpts) (BacklogReport, error) {
	bc := cfg.Backlog
	now := env.clock()
	rep := newBacklogReport(bc, now, false)
	if !bc.enabled() {
		return rep, errors.New("backlog expiry is off ([backlog] expire = false); `quartermaster backlog` shows what a pass would do")
	}
	err := withBacklogLock(func(st *BacklogState) (bool, error) {
		if o.respectInterval && !st.Checked.IsZero() && now.Sub(st.Checked) < backlogInterval && !now.Before(st.Checked) {
			rep.Skipped = "the last pass was less than an hour ago"
			rep.lastPass = st.Checked
			return false, nil
		}
		rep.lastPass = now
		pass := &BacklogPassRecord{At: now}
		prevSkip := ""
		if st.LastPass != nil {
			prevSkip = st.LastPass.Skipped
		}
		st.LastPass = pass
		skip := func(why string) (bool, error) {
			rep.Skipped, pass.Skipped = why, why
			if why != prevSkip {
				env.record(journalRecord{At: now, Kind: journalBacklog, Class: -1, Action: "skipped", Text: "backlog pass expired nothing: " + why})
			}
			return true, nil
		}
		if !agentsComplete {
			return skip("the worker list is incomplete, so a worker on a task could be missed")
		}
		v, err := newBacklogView(bc, env, tasks, agents, now)
		if err != nil {
			return skip("could not read what holds tasks open: " + err.Error())
		}
		st.Notices = planBacklog(v, tasks, *st, now, &rep)
		st.Checked = now
		pass.Warning, pass.Noticed = rep.Warning, rep.Noticed
		for i := range rep.Tasks {
			d := &rep.Tasks[i]
			if d.Outcome != backlogWouldExpire {
				continue
			}
			backlogExpire(env, v, st, d, now)
			switch d.Outcome {
			case backlogExpired:
				rep.Expired++
				pass.Expired = append(pass.Expired, d.Task)
			case backlogFailed:
				pass.Failed = append(pass.Failed, d.Task)
			case backlogKept:
				rep.Kept++
			case backlogOnNotice:
				rep.OnNotice++
			}
		}
		pass.Notice = len(st.Notices)
		sortBacklogDecisions(rep.Tasks)
		backlogAnnounce(bc, env, rep, st, now)
		return true, nil
	})
	return rep, err
}

// backlogExpire expires one task that would expire, re-reading it first:
// the listing may be a pass old, and a task touched, claimed or held since
// stays.
func backlogExpire(env BacklogEnv, v backlogView, st *BacklogState, d *BacklogDecision, now time.Time) {
	b := d.task
	if env.show != nil {
		fresh, err := env.show(d.Task)
		if err != nil {
			d.Outcome, d.Reason = backlogFailed, "cannot re-read it: "+err.Error()
			return
		}
		if !backlogTouched(fresh).Equal(backlogTouched(b)) || fresh.Status != b.Status {
			// Touched since the listing: not expired, and its notice ends.
			delete(st.Notices, d.Task)
			d.Outcome, d.Reason, d.ExpiresAt = backlogKept, "touched during the pass", nil
			return
		}
		if env.snoozes != nil {
			// Snoozes are stored separately without bumping updated_at, so
			// re-read them alongside the task before closing.
			snoozes, err := env.snoozes()
			if err != nil {
				d.Outcome, d.Reason = backlogFailed, "cannot read snoozes: "+err.Error()
				return
			}
			v.snoozes = snoozes
		}
		if why := v.keep(fresh); why != "" {
			delete(st.Notices, d.Task)
			d.Outcome, d.Reason, d.ExpiresAt = backlogKept, why, nil
			return
		}
		b = fresh
	}
	if env.close == nil {
		d.Outcome, d.Reason = backlogFailed, "task writer unavailable"
		return
	}
	reason := backlogExpiredReason(b, now)
	if err := env.close(b, reason); err != nil {
		if errors.Is(err, store.ErrConflict) {
			// Touched between the re-read and the close.
			delete(st.Notices, b.ID)
			d.Outcome, d.Reason, d.ExpiresAt = backlogKept, "touched during the pass", nil
			return
		}
		d.Outcome, d.Reason = backlogFailed, err.Error()
		env.record(journalRecord{At: now, Kind: journalBacklog, Task: b.ID, Class: -1, Action: backlogFailed, Text: fmt.Sprintf("could not expire %s: %v", b.ID, err)})
		return
	}
	delete(st.Notices, b.ID)
	d.Outcome, d.Reason = backlogExpired, ""
	env.record(journalRecord{At: now, Kind: journalBacklog, Task: b.ID, Class: -1, Action: backlogExpired, Pass: true,
		Text: fmt.Sprintf("expired %s (%s): untouched for %s", b.ID, shortTitle(b.Title, 60), d.Untouched)})
}

// backlogExpiredReason is an expired task's close reason, recorded as its
// "Closed: <reason>" note: that it expired, and how to bring it back.
func backlogExpiredReason(b Task, now time.Time) string {
	return fmt.Sprintf("%suntouched for %s with nothing holding it open. `quartermaster task reopen %s` brings it back with its history.",
		backlogExpiredPrefix, durationWords(now.Sub(backlogTouched(b))), b.ID)
}

// isExpiredClose reports whether b closed by expiring.
func isExpiredClose(b Task) bool {
	return b.Status == StatusClosed && strings.HasPrefix(strings.TrimSpace(b.CloseReason), backlogExpiredPrefix)
}

// backlogAnnounce raises the one inbox item a warning pass, or a pass that
// puts many tasks on notice at once, owes the operator, and journals the
// notices.
func backlogAnnounce(cfg BacklogConfig, env BacklogEnv, rep BacklogReport, st *BacklogState, now time.Time) {
	if rep.Noticed == 0 {
		return
	}
	first := time.Time{}
	for _, n := range st.Notices {
		if first.IsZero() || n.ExpiresAt.Before(first) {
			first = n.ExpiresAt
		}
	}
	text := fmt.Sprintf("%d untouched %s went on notice; the first expires %s unless touched", rep.Noticed, plural(rep.Noticed, "task"), first.Local().Format("Jan 2"))
	env.record(journalRecord{At: now, Kind: journalBacklog, Class: -1, Action: backlogOnNotice, Text: text})
	if !rep.Warning && rep.Noticed < backlogBulkNotice {
		return
	}
	if env.event == nil {
		return
	}
	why := "Backlog expiry"
	if rep.Warning {
		why = "Backlog expiry is on and this was its first pass (or the first in more than " + rep.WarnBefore + "), so nothing expired yet"
	}
	waiting := ""
	if n := backlogWaitingOnOperator(rep); n > 0 {
		// A question nobody answered closes too: say so, so it isn't silent.
		waiting = fmt.Sprintf(" %d of them %s needs_me, waiting on the operator; those questions close with them.", n, pluralVerbWord(n, "is", "are"))
	}
	summary := fmt.Sprintf("%s: %d %s untouched for %s or more went on notice.%s Nothing closes before %s; each expires unless touched. `quartermaster backlog` lists them. A note keeps one; so does a %q label or a snooze. [backlog] expire = false turns expiry off.",
		why, rep.Noticed, plural(rep.Noticed, "task"), durationWords(cfg.expireAfter()-cfg.warnBefore()), waiting, first.Local().Format("Mon Jan 2"), backlogHoldLabel)
	if err := env.event(Event{Kind: EventBacklogNotice, Summary: summary, At: now}); err != nil && env.logf != nil {
		env.logf("backlog: inbox: %v", err)
	}
}

// backlogWaitingOnOperator counts the tasks on notice that are needs_me.
func backlogWaitingOnOperator(rep BacklogReport) int {
	n := 0
	for _, d := range rep.Tasks {
		if d.Outcome == backlogOnNotice && d.Status == StatusNeedsMe {
			n++
		}
	}
	return n
}

func pluralVerbWord(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// backlogLast is when the ticker last ran a pass, so ticks between passes
// read nothing.
var backlogLast atomic.Int64

// backlogTickerEnv builds a pass's env from the ticker; tests replace it.
var backlogTickerEnv = func(t Ticker) BacklogEnv {
	env := liveBacklogEnv(t.cfg, t.herdr)
	if t.log != nil {
		env.logf = t.log.Printf
	}
	return env
}

func init() {
	registerTickHook(tickHook{Name: "backlog.expire", Run: backlogTickHook})
}

// backlogTickHook runs a pass every hour while expiry is on.
func backlogTickHook(t Ticker, p tickPass) error {
	if !t.cfg.Backlog.enabled() {
		return nil
	}
	last := backlogLast.Load()
	if last != 0 && p.Now.Sub(time.Unix(0, last)) < backlogInterval && !p.Now.Before(time.Unix(0, last)) {
		return nil
	}
	env := backlogTickerEnv(t)
	now := p.Now
	env.now = func() time.Time { return now }
	rep, err := runBacklogPass(t.cfg, env, p.AllTasks, p.Agents, p.AgentsComplete, backlogOpts{respectInterval: true})
	if err != nil {
		backlogLast.Store(now.UnixNano())
		return fmt.Errorf("backlog: %w", err)
	}
	if !rep.lastPass.IsZero() {
		backlogLast.Store(rep.lastPass.UnixNano())
	}
	if env.logf != nil && (rep.Expired > 0 || rep.Noticed > 0) {
		env.logf("backlog: expired %d, %d went on notice, %d on notice", rep.Expired, rep.Noticed, rep.OnNotice)
	}
	return nil
}

// durationWords is d in words a person reads at a glance: "less than a
// day", "a day", "5 days", "3 weeks", "4 months", "2 years".
func durationWords(d time.Duration) string {
	days := int(d / (24 * time.Hour))
	switch {
	case days < 1:
		return "less than a day"
	case days == 1:
		return "a day"
	case days < 14:
		return fmt.Sprintf("%d days", days)
	case days < 61:
		return fmt.Sprintf("%d weeks", days/7)
	case days < 365:
		return fmt.Sprintf("%d months", days/30)
	case days < 730:
		return "a year"
	default:
		return fmt.Sprintf("%d years", days/365)
	}
}

// expiryWords is when a task on notice expires, in words.
func expiryWords(at, now time.Time) string {
	d := at.Sub(now)
	days := int(math.Ceil(d.Hours() / 24))
	switch {
	case d <= 0:
		return "expires on the next pass unless touched"
	case days <= 1:
		return "expires within a day unless touched"
	default:
		return fmt.Sprintf("expires in %d days unless touched", days)
	}
}

// taskAging is a task's age in plain words: how long it has gone untouched,
// and, when it is on notice, when it expires. "" for a closed task or one
// with no known times.
func taskAging(b Task, notices map[string]BacklogNotice, now time.Time) string {
	if b.Status == StatusClosed {
		if isExpiredClose(b) {
			return "expired " + b.ClosedAt.Local().Format("Jan 2") + "; `quartermaster task reopen " + b.ID + "` brings it back"
		}
		return ""
	}
	touched := backlogTouched(b)
	if touched.IsZero() {
		return ""
	}
	age := now.Sub(touched)
	words := "touched today"
	if age >= 24*time.Hour {
		words = "untouched for " + durationWords(age)
	}
	if n, ok := notices[b.ID]; ok && n.Touched.Equal(touched) {
		words += " · " + expiryWords(n.ExpiresAt, now)
	}
	return words
}

// backlogExpiringNotice is the notice of a task still on it: b untouched
// since the notice started.
func backlogExpiringNotice(b Task, notices map[string]BacklogNotice) (BacklogNotice, bool) {
	if b.Status == StatusClosed {
		return BacklogNotice{}, false
	}
	n, ok := notices[b.ID]
	if !ok || !n.Touched.Equal(backlogTouched(b)) {
		return BacklogNotice{}, false
	}
	return n, true
}
