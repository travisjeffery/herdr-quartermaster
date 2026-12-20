package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

var backlogT0 = time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

const backlogDay = 24 * time.Hour

// fakeBacklog is a backlog, a worker list and the sources that hold tasks
// open, all in memory.
type fakeBacklog struct {
	t        *testing.T
	now      time.Time
	tasks    []Task
	agents   map[string]Agent
	complete bool

	snooze   SnoozeState
	holds    map[string]bool
	timers   map[string]bool
	watches  map[string]bool
	breakers map[string]autonomyBreaker
	prs      map[string]PR
	// touchOnShow, when set, makes a re-read return the task touched just
	// now: someone noted it during the pass.
	touchOnShow map[string]bool
	// touchBeforeClose touches the task after the re-read and before the
	// close: the guarded close must see it.
	touchBeforeClose map[string]bool
	closeErr         map[string]error

	closed  map[string]string // id → reason
	events  []Event
	journal []journalRecord
}

func newFakeBacklog(t *testing.T) *fakeBacklog {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	return &fakeBacklog{
		t: t, now: backlogT0, agents: map[string]Agent{}, complete: true,
		snooze: SnoozeState{Version: 1, Tasks: map[string]SnoozeEntry{}},
		holds:  map[string]bool{}, timers: map[string]bool{}, watches: map[string]bool{}, breakers: map[string]autonomyBreaker{}, prs: map[string]PR{},
		touchOnShow: map[string]bool{}, touchBeforeClose: map[string]bool{}, closeErr: map[string]error{}, closed: map[string]string{},
	}
}

func (f *fakeBacklog) find(id string) *Task {
	for i := range f.tasks {
		if f.tasks[i].ID == id {
			return &f.tasks[i]
		}
	}
	return nil
}

func (f *fakeBacklog) nonClosed() []Task {
	var out []Task
	for _, b := range f.tasks {
		if b.Status != StatusClosed {
			c := b
			c.Labels = slices.Clone(b.Labels)
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeBacklog) env() BacklogEnv {
	return BacklogEnv{
		nonClosed: func() ([]Task, error) { return f.nonClosed(), nil },
		closed: func(since time.Time) ([]Task, error) {
			var out []Task
			for _, b := range f.tasks {
				if b.Status == StatusClosed && !b.ClosedAt.Before(since) {
					out = append(out, b)
				}
			}
			return out, nil
		},
		agents: func() (map[string]Agent, bool, error) { return f.agents, f.complete, nil },
		show: func(id string) (Task, error) {
			b := f.find(id)
			if b == nil {
				return Task{}, fmt.Errorf("no task %s", id)
			}
			if f.touchOnShow[id] {
				b.UpdatedAt = f.now
			}
			return *b, nil
		},
		close: func(read Task, reason string) error {
			id := read.ID
			if err := f.closeErr[id]; err != nil {
				return err
			}
			b := f.find(id)
			if b == nil {
				return fmt.Errorf("no task %s", id)
			}
			if f.touchBeforeClose[id] {
				b.UpdatedAt = f.now
			}
			// As the store's guarded close: only while it is as read.
			if b.Status != read.Status || !b.UpdatedAt.Equal(read.UpdatedAt) {
				return fmt.Errorf("%w: task %s changed since it was read", store.ErrConflict, id)
			}
			f.closed[id] = reason
			b.Status, b.ClosedAt, b.CloseReason, b.UpdatedAt = StatusClosed, f.now, reason, f.now
			b.Notes = strings.TrimPrefix(b.Notes+"\nClosed: "+reason, "\n")
			return nil
		},
		event:    func(e Event) error { f.events = append(f.events, e); return nil },
		journal:  func(r journalRecord) error { f.journal = append(f.journal, r); return nil },
		snoozes:  func() (SnoozeState, error) { return f.snooze, nil },
		holds:    func() (map[string]bool, error) { return f.holds, nil },
		timers:   func() (map[string]bool, error) { return f.timers, nil },
		watches:  func() (map[string]bool, error) { return f.watches, nil },
		breakers: func() (map[string]autonomyBreaker, error) { return f.breakers, nil },
		prs:      func() map[string]PR { return f.prs },
		now:      func() time.Time { return f.now },
	}
}

// pass runs one pass now, as `backlog run` does.
func (f *fakeBacklog) pass(cfg Config) BacklogReport {
	f.t.Helper()
	rep, err := runBacklogPass(cfg, f.env(), f.nonClosed(), f.agents, f.complete, backlogOpts{})
	if err != nil {
		f.t.Fatalf("pass: %v", err)
	}
	return rep
}

// untouched is an open task last touched age before now.
func (f *fakeBacklog) untouched(id string, age time.Duration) *Task {
	at := f.now.Add(-age)
	f.tasks = append(f.tasks, Task{ID: id, Title: "Task " + id, Status: StatusOpen, Priority: 2, Type: "task", CreatedAt: at.Add(-backlogDay), UpdatedAt: at, Notes: "first note\nsecond note"})
	return &f.tasks[len(f.tasks)-1]
}

func backlogCfg() Config {
	cfg := defaultConfig()
	cfg.Backlog = BacklogConfig{}
	return cfg
}

func outcomeOf(t *testing.T, rep BacklogReport, id string) BacklogDecision {
	t.Helper()
	for _, d := range rep.Tasks {
		if d.Task == id {
			return d
		}
	}
	t.Fatalf("no decision for %s in %+v", id, rep.Tasks)
	return BacklogDecision{}
}

func TestBacklogExpiresUntouchedTaskOnlyAfterItsNotice(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	f.untouched("t-old", 70*backlogDay)
	f.untouched("t-new", 3*backlogDay)

	// The first pass on an install only warns: the old task goes on notice
	// for warn_before, nothing closes, and one inbox item says so.
	rep := f.pass(cfg)
	if !rep.Warning || rep.Expired != 0 || rep.OnNotice != 1 || rep.Noticed != 1 || rep.Fresh != 1 || len(f.closed) != 0 {
		t.Fatalf("first pass = %+v, closed %v; want a warning pass with t-old on notice and nothing closed", rep, f.closed)
	}
	d := outcomeOf(t, rep, "t-old")
	if d.Outcome != backlogOnNotice || d.ExpiresAt == nil || !d.ExpiresAt.Equal(backlogT0.Add(7*backlogDay)) {
		t.Fatalf("t-old = %+v; want on notice until %s", d, backlogT0.Add(7*backlogDay))
	}
	if len(f.events) != 1 || f.events[0].Kind != EventBacklogNotice || f.events[0].Task != "" || !strings.Contains(f.events[0].Summary, "nothing expired yet") || !strings.Contains(f.events[0].Summary, "quartermaster backlog") {
		t.Fatalf("events = %+v; want one backlog_notice saying nothing expired yet", f.events)
	}

	// Still on notice an hour, and a day short of a week, later.
	for _, at := range []time.Duration{time.Hour, 6 * backlogDay} {
		f.now = backlogT0.Add(at)
		rep = f.pass(cfg)
		if rep.Warning || rep.Expired != 0 || rep.Noticed != 0 || len(f.closed) != 0 {
			t.Fatalf("pass at +%s = %+v, closed %v; want t-old still on notice", at, rep, f.closed)
		}
	}
	if len(f.events) != 1 {
		t.Fatalf("events = %d; a pass that notices nothing new raises nothing", len(f.events))
	}

	// After its week on notice, it expires: closed with a note saying it
	// expired and how to bring it back.
	f.now = backlogT0.Add(7 * backlogDay)
	rep = f.pass(cfg)
	if rep.Expired != 1 || outcomeOf(t, rep, "t-old").Outcome != backlogExpired {
		t.Fatalf("pass after notice = %+v; want t-old expired", rep)
	}
	reason := f.closed["t-old"]
	for _, want := range []string{backlogExpiredPrefix + "untouched for 2 months", "quartermaster task reopen t-old", "history"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("close reason %q; want it to contain %q", reason, want)
		}
	}
	if b := f.find("t-old"); !isExpiredClose(*b) || !strings.Contains(b.Notes, "first note\nsecond note\nClosed: expired: ") {
		t.Fatalf("t-old = %+v; want an expired close whose note follows its history", *b)
	}
	if _, ok := f.closed["t-new"]; ok {
		t.Fatal("t-new expired; it was touched three days ago")
	}
	st, err := loadBacklogState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Notices["t-old"]; ok || st.LastPass == nil || !slices.Equal(st.LastPass.Expired, []string{"t-old"}) {
		t.Fatalf("state = %+v; want t-old off notice and recorded as expired", st)
	}
	if !slices.ContainsFunc(f.journal, func(r journalRecord) bool {
		return r.Kind == journalBacklog && r.Task == "t-old" && r.Action == backlogExpired
	}) {
		t.Fatalf("journal = %+v; want the expiry journaled", f.journal)
	}
}

// TestBacklogKeepsWhatHoldsTasksOpen is one subtest per thing that keeps
// a task from expiring, each against the same untouched control task that
// does expire.
func TestBacklogKeepsWhatHoldsTasksOpen(t *testing.T) {
	cases := []struct {
		name string
		// setup makes t-kept, untouched 70 days, held open.
		setup func(f *fakeBacklog, b *Task)
		// want is in its kept reason; "" means it is fresh, not kept.
		want   string
		config func(*BacklogConfig)
	}{
		{name: "held by a HOLD", setup: func(f *fakeBacklog, b *Task) { f.holds[b.ID] = true }, want: "held"},
		{name: "held by the hold label", setup: func(f *fakeBacklog, b *Task) { b.Labels = []string{"hold"} }, want: "held: labelled hold"},
		{name: "held by a keep_labels label", setup: func(f *fakeBacklog, b *Task) { b.Labels = []string{"someday"} }, want: "held: labelled someday",
			config: func(c *BacklogConfig) { c.KeepLabels = []string{"someday"} }},
		{name: "held by a tripped circuit breaker", setup: func(f *fakeBacklog, b *Task) {
			f.breakers[b.ID] = autonomyBreaker{At: backlogT0, Reason: "3 failed checks"}
		}, want: "paused by a circuit breaker (3 failed checks)"},
		{name: "paused", setup: func(f *fakeBacklog, b *Task) { b.Status = "paused" }, want: ""},
		{name: "snoozed", setup: func(f *fakeBacklog, b *Task) {
			b.Status = StatusNeedsMe
			f.snooze.Tasks[b.ID] = SnoozeEntry{Until: backlogT0.Add(30 * backlogDay), CreatedAt: b.UpdatedAt, TaskUpdated: b.UpdatedAt}
		}, want: "snoozed until"},
		{name: "scheduled by a schedule label", setup: func(f *fakeBacklog, b *Task) { b.Labels = []string{"schedule:nightly"} }, want: "scheduled (schedule:nightly)"},
		{name: "deferred", setup: func(f *fakeBacklog, b *Task) {
			at := backlogT0.Add(20 * backlogDay)
			b.DeferUntil = &at
		}, want: "deferred until"},
		{name: "a pending timer", setup: func(f *fakeBacklog, b *Task) { f.timers[b.ID] = true }, want: "a timer is pending"},
		{name: "an active watch", setup: func(f *fakeBacklog, b *Task) { f.watches[b.ID] = true }, want: "a watch is active"},
		{name: "blocked status", setup: func(f *fakeBacklog, b *Task) { b.Status = StatusBlocked }, want: ""},
		{name: "blocked by an open task", setup: func(f *fakeBacklog, b *Task) {
			b.Dependencies = []Dependency{{DependsOn: "t-blocker", Type: "blocks"}}
			f.tasks = append(f.tasks, Task{ID: "t-blocker", Status: StatusInProgress, UpdatedAt: backlogT0})
		}, want: "blocked by t-blocker"},
		{name: "blocking open work", setup: func(f *fakeBacklog, b *Task) {
			f.tasks = append(f.tasks, Task{ID: "t-waiter", Status: StatusInProgress, UpdatedAt: backlogT0, Dependencies: []Dependency{{DependsOn: b.ID, Type: "blocks"}}})
		}, want: "blocks t-waiter"},
		{name: "a parent with an open child", setup: func(f *fakeBacklog, b *Task) {
			f.tasks = append(f.tasks, Task{ID: "t-child", Status: StatusInProgress, UpdatedAt: backlogT0, Parent: b.ID})
		}, want: "a parent with 1 open child"},
		{name: "a live worker", setup: func(f *fakeBacklog, b *Task) {
			f.agents[agentName(b.ID)] = Agent{Name: agentName(b.ID), Status: "idle"}
		}, want: "a worker is on it"},
		{name: "rolling out", setup: func(f *fakeBacklog, b *Task) { b.Labels = []string{LabelRollingOut} }, want: "rolling out"},
		{name: "an open PR", setup: func(f *fakeBacklog, b *Task) { f.prs[b.ID] = PR{Number: 7, State: "OPEN"} }, want: "its PR #7 is open"},
		{name: "in progress", setup: func(f *fakeBacklog, b *Task) { b.Status = StatusInProgress }, want: ""},
		{name: "touched recently", setup: func(f *fakeBacklog, b *Task) { b.UpdatedAt = backlogT0.Add(-10 * backlogDay) }, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeBacklog(t)
			cfg := backlogCfg()
			if tc.config != nil {
				tc.config(&cfg.Backlog)
			}
			f.untouched("t-control", 70*backlogDay)
			f.untouched("t-kept", 70*backlogDay)
			tc.setup(f, f.find("t-kept"))

			f.pass(cfg) // the warning pass
			f.now = backlogT0.Add(7 * backlogDay)
			rep := f.pass(cfg)
			if _, ok := f.closed["t-control"]; !ok {
				t.Fatalf("control did not expire: %+v", rep)
			}
			if reason, ok := f.closed["t-kept"]; ok {
				t.Fatalf("t-kept expired (%q); it is %s", reason, tc.name)
			}
			if tc.want != "" {
				if d := outcomeOf(t, rep, "t-kept"); d.Outcome != backlogKept || !strings.Contains(d.Reason, tc.want) {
					t.Fatalf("t-kept = %+v; want kept: %q", d, tc.want)
				}
			}
			st, err := loadBacklogState()
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := st.Notices["t-kept"]; ok {
				t.Fatal("a task held open was put on notice")
			}
		})
	}
}

func TestBacklogTouchEndsTheNotice(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	b := f.untouched("t-1", 70*backlogDay)
	f.pass(cfg)
	// Someone notes it while it is on notice.
	b.UpdatedAt = backlogT0.Add(3 * backlogDay)
	f.now = backlogT0.Add(7 * backlogDay)
	rep := f.pass(cfg)
	if len(f.closed) != 0 || rep.Fresh != 1 {
		t.Fatalf("pass = %+v, closed %v; a touched task is fresh again", rep, f.closed)
	}
	st, _ := loadBacklogState()
	if len(st.Notices) != 0 {
		t.Fatalf("notices = %+v; the touch ends the notice", st.Notices)
	}
}

func TestBacklogRereadsBeforeClosing(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	f.untouched("t-1", 70*backlogDay)
	f.pass(cfg)
	f.now = backlogT0.Add(7 * backlogDay)
	f.touchOnShow["t-1"] = true
	rep := f.pass(cfg)
	if len(f.closed) != 0 {
		t.Fatalf("closed %v; the task was touched during the pass", f.closed)
	}
	if d := outcomeOf(t, rep, "t-1"); d.Outcome != backlogKept || d.Reason != "touched during the pass" {
		t.Fatalf("t-1 = %+v", d)
	}
}

func TestBacklogGuardedCloseKeepsATaskTouchedAtTheLastMoment(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	f.untouched("t-1", 70*backlogDay)
	f.pass(cfg)
	f.now = backlogT0.Add(7 * backlogDay)
	f.touchBeforeClose["t-1"] = true
	rep := f.pass(cfg)
	if len(f.closed) != 0 {
		t.Fatalf("closed %v; the task was touched between the re-read and the close", f.closed)
	}
	if d := outcomeOf(t, rep, "t-1"); d.Outcome != backlogKept || d.Reason != "touched during the pass" {
		t.Fatalf("t-1 = %+v", d)
	}
	if st, _ := loadBacklogState(); len(st.Notices) != 0 {
		t.Fatalf("notices = %+v; the touch ends the notice", st.Notices)
	}
}

func TestBacklogWarningNamesQuestionsWaitingOnTheOperator(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	f.untouched("t-1", 70*backlogDay)
	f.untouched("t-ask", 70*backlogDay).Status = StatusNeedsMe
	f.pass(cfg)
	if len(f.events) != 1 || !strings.Contains(f.events[0].Summary, "2 tasks untouched") || !strings.Contains(f.events[0].Summary, "1 of them is needs_me, waiting on the operator") {
		t.Fatalf("events = %+v; want the warning to name the question waiting on the operator", f.events)
	}
}

func TestBacklogGapStartsTheNoticeAgain(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	f.untouched("t-1", 70*backlogDay)
	f.pass(cfg)
	// Twenty days without a pass (expiry off, or the ticker down): the next
	// pass warns again rather than closing at once.
	f.now = backlogT0.Add(20 * backlogDay)
	rep := f.pass(cfg)
	if !rep.Warning || len(f.closed) != 0 || len(f.events) != 2 {
		t.Fatalf("pass after a gap = %+v, closed %v, events %d; want a second warning pass", rep, f.closed, len(f.events))
	}
	f.now = backlogT0.Add(26 * backlogDay)
	if f.pass(cfg); len(f.closed) != 0 {
		t.Fatal("expired before a full notice after the gap")
	}
	f.now = backlogT0.Add(27 * backlogDay)
	if f.pass(cfg); len(f.closed) != 1 {
		t.Fatal("did not expire after a full notice")
	}
}

func TestBacklogDryRunWritesNothing(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	f.untouched("t-old", 70*backlogDay)
	f.untouched("t-held", 70*backlogDay).Labels = []string{"hold"}

	rep, err := backlogDryRun(cfg, f.env())
	if err != nil {
		t.Fatal(err)
	}
	if !rep.DryRun || !rep.Warning || outcomeOf(t, rep, "t-old").Outcome != backlogOnNotice || outcomeOf(t, rep, "t-held").Outcome != backlogKept {
		t.Fatalf("dry run = %+v; want t-old going on notice and t-held kept", rep)
	}
	if _, err := os.Stat(filepath.Join(stateDir(), backlogStateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run wrote %s (err %v)", backlogStateFile, err)
	}

	// Once the notice has run, the dry run says what the next pass expires,
	// and still closes nothing.
	f.pass(cfg)
	f.now = backlogT0.Add(7 * backlogDay)
	rep, err = backlogDryRun(cfg, f.env())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Expired != 1 || outcomeOf(t, rep, "t-old").Outcome != backlogWouldExpire || len(f.closed) != 0 {
		t.Fatalf("dry run = %+v, closed %v; want t-old would expire and nothing closed", rep, f.closed)
	}
	var out bytes.Buffer
	if err := backlogCmd(cfg, f.env(), nil, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"backlog dry run (expiry on)", "1 would expire", "t-old", "would expire", "2 months", "held: labelled hold", "quartermaster task reopen"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("dry run text missing %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := backlogCmd(cfg, f.env(), []string{"--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var doc BacklogReport
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || !doc.DryRun || len(doc.Tasks) != 2 {
		t.Fatalf("dry run JSON = %s (err %v)", out.String(), err)
	}
	if len(f.closed) != 0 {
		t.Fatal("the dry run closed a task")
	}
}

func TestBacklogIncompleteWorkerListExpiresNothing(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	f.untouched("t-1", 70*backlogDay)
	f.pass(cfg)
	f.now = backlogT0.Add(7 * backlogDay)
	f.complete = false
	rep := f.pass(cfg)
	if len(f.closed) != 0 || rep.Skipped == "" {
		t.Fatalf("pass = %+v, closed %v; an incomplete worker list expires nothing", rep, f.closed)
	}
}

func TestBacklogFailedCloseStaysOnNotice(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	f.untouched("t-1", 70*backlogDay)
	f.pass(cfg)
	f.now = backlogT0.Add(7 * backlogDay)
	f.closeErr["t-1"] = errors.New("store down")
	rep := f.pass(cfg)
	if d := outcomeOf(t, rep, "t-1"); d.Outcome != backlogFailed || !strings.Contains(d.Reason, "store down") {
		t.Fatalf("t-1 = %+v", d)
	}
	delete(f.closeErr, "t-1")
	f.now = f.now.Add(time.Hour)
	if f.pass(cfg); len(f.closed) != 1 {
		t.Fatal("the next pass did not retry the expiry")
	}
}

func TestBacklogOffRunsNothing(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	off := false
	cfg.Backlog.Expire = &off
	f.untouched("t-1", 70*backlogDay)
	backlogTickerEnv = func(Ticker) BacklogEnv { return f.env() }
	backlogLast.Store(0)
	t.Cleanup(func() {
		backlogTickerEnv = func(t Ticker) BacklogEnv { return liveBacklogEnv(t.cfg, t.herdr) }
		backlogLast.Store(0)
	})
	if err := backlogTickHook(Ticker{cfg: cfg}, tickPass{Now: f.now, AllTasks: f.nonClosed(), Agents: f.agents, AgentsComplete: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(stateDir(), backlogStateFile)); !errors.Is(err, os.ErrNotExist) || len(f.events) != 0 {
		t.Fatalf("expiry off wrote state (%v) or raised %d events", err, len(f.events))
	}
	if _, err := runBacklogPass(cfg, f.env(), f.nonClosed(), f.agents, true, backlogOpts{}); err == nil {
		t.Fatal("a pass ran with expiry off")
	}
}

func TestBacklogTickHookRunsHourly(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	f.untouched("t-1", 70*backlogDay)
	backlogTickerEnv = func(Ticker) BacklogEnv { return f.env() }
	backlogLast.Store(0)
	t.Cleanup(func() {
		backlogTickerEnv = func(t Ticker) BacklogEnv { return liveBacklogEnv(t.cfg, t.herdr) }
		backlogLast.Store(0)
	})
	tick := func(at time.Time) {
		t.Helper()
		f.now = at
		if err := backlogTickHook(Ticker{cfg: cfg}, tickPass{Now: at, AllTasks: f.nonClosed(), Agents: f.agents, AgentsComplete: true}); err != nil {
			t.Fatal(err)
		}
	}
	tick(backlogT0)
	st, _ := loadBacklogState()
	if !st.Checked.Equal(backlogT0) || len(st.Notices) != 1 {
		t.Fatalf("state after the first tick = %+v", st)
	}
	tick(backlogT0.Add(10 * time.Minute))
	if st, _ = loadBacklogState(); !st.Checked.Equal(backlogT0) {
		t.Fatalf("a tick within the hour ran a pass: %+v", st)
	}
	tick(backlogT0.Add(7 * backlogDay))
	if len(f.closed) != 1 {
		t.Fatalf("closed %v; the hook should expire t-1 after its notice", f.closed)
	}
}

func TestBacklogStatusListsRecentExpiries(t *testing.T) {
	f := newFakeBacklog(t)
	cfg := backlogCfg()
	f.untouched("t-1", 70*backlogDay)
	f.tasks = append(f.tasks, Task{ID: "t-done", Status: StatusClosed, ClosedAt: backlogT0, CloseReason: "shipped"})
	f.pass(cfg)
	f.now = backlogT0.Add(7 * backlogDay)
	f.pass(cfg)
	var out bytes.Buffer
	if err := backlogCmd(cfg, f.env(), []string{"status"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"backlog expiry: on", "expired 1", "expired in the last 30 days (1)", "t-1", "quartermaster task reopen"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("status missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "t-done") {
		t.Fatalf("status lists a task that finished, not expired:\n%s", out.String())
	}
}

func TestBacklogConfigValidation(t *testing.T) {
	repoDir := t.TempDir()
	load := func(t *testing.T, body string) (Config, error) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(fmt.Sprintf("repo = %q\n\n", repoDir)+body), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig()
	}
	cfg, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if bc := cfg.Backlog; !bc.enabled() || bc.expireAfter() != 60*backlogDay || bc.warnBefore() != 7*backlogDay || !slices.Equal(bc.keepLabels(), []string{"hold"}) {
		t.Fatalf("default backlog = %+v", bc)
	}
	cfg, err = load(t, "[backlog]\nexpire = false\nexpire_after = \"12w\"\nwarn_before = \"10d\"\nkeep_labels = [\"someday\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	if bc := cfg.Backlog; bc.enabled() || bc.expireAfter() != 84*backlogDay || bc.warnBefore() != 10*backlogDay || !slices.Equal(bc.keepLabels(), []string{"hold", "someday"}) {
		t.Fatalf("configured backlog = %+v", bc)
	}
	for _, tc := range []struct{ name, body, want string }{
		{"unknown key", "[backlog]\nexpire_afer = \"60d\"\n", `[backlog] unknown key "expire_afer"`},
		{"window too short", "[backlog]\nexpire_after = \"3d\"\n", "expire_after"},
		{"bad window", "[backlog]\nexpire_after = \"soon\"\n", "expire_after"},
		{"notice too short", "[backlog]\nwarn_before = \"1h\"\n", "warn_before"},
		{"notice too long", "[backlog]\nexpire_after = \"10d\"\nwarn_before = \"7d\"\n", "at most half"},
		{"padded label", "[backlog]\nkeep_labels = [\" x\"]\n", "keep_labels"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := load(t, tc.body); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestBacklogWords(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{time.Hour, "less than a day"}, {backlogDay, "a day"}, {5 * backlogDay, "5 days"}, {20 * backlogDay, "2 weeks"},
		{60 * backlogDay, "8 weeks"}, {75 * backlogDay, "2 months"}, {400 * backlogDay, "a year"}, {800 * backlogDay, "2 years"},
	} {
		if got := durationWords(tc.d); got != tc.want {
			t.Errorf("durationWords(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
	now := backlogT0
	b := Task{ID: "t-1", Status: StatusOpen, UpdatedAt: now.Add(-55 * backlogDay)}
	notices := map[string]BacklogNotice{"t-1": {Since: now.Add(-2 * backlogDay), Touched: b.UpdatedAt, ExpiresAt: now.Add(5 * backlogDay)}}
	if got := taskAging(b, notices, now); got != "untouched for 7 weeks · expires in 5 days unless touched" {
		t.Fatalf("taskAging on notice = %q", got)
	}
	if got := taskAging(b, nil, now); got != "untouched for 7 weeks" {
		t.Fatalf("taskAging = %q", got)
	}
	b.UpdatedAt = now.Add(-time.Hour)
	if got := taskAging(b, notices, now); got != "touched today" {
		t.Fatalf("taskAging after a touch = %q; a stale notice must not show", got)
	}
	closed := Task{ID: "t-2", Status: StatusClosed, ClosedAt: now, CloseReason: backlogExpiredPrefix + "untouched"}
	if got := taskAging(closed, nil, now); !strings.Contains(got, "quartermaster task reopen t-2") {
		t.Fatalf("taskAging expired = %q", got)
	}
	if got := formatTaskShowAt(Task{ID: "t-3", Status: StatusOpen, UpdatedAt: now.Add(-20 * backlogDay)}, nil, now); !strings.Contains(got, "\nuntouched for 2 weeks\n") {
		t.Fatalf("task show:\n%s", got)
	}
}

func TestDigestFoldsExpiriesIntoOneLine(t *testing.T) {
	now := backlogT0
	prev := digestState{At: now.Add(-time.Hour), Tasks: map[string]Section{}}
	var closed []Task
	for i := range 5 {
		closed = append(closed, Task{ID: fmt.Sprintf("t-%d", i), Title: fmt.Sprintf("Old idea %d", i), Status: StatusClosed, ClosedAt: now.Add(-time.Minute),
			CloseReason: backlogExpiredPrefix + "untouched for 9 weeks with nothing holding it open."})
	}
	closed = append(closed, Task{ID: "t-done", Title: "Shipped thing", Status: StatusClosed, ClosedAt: now.Add(-time.Minute), CloseReason: "merged #1"})
	open := Task{ID: "t-soon", Title: "Waiting idea", Status: StatusOpen, Type: "task", UpdatedAt: now.Add(-55 * backlogDay), CreatedAt: now.Add(-56 * backlogDay)}
	notices := map[string]BacklogNotice{"t-soon": {Since: now.Add(-30 * time.Minute), Touched: open.UpdatedAt, ExpiresAt: now.Add(7 * backlogDay)}}
	in := digestInputs{cfg: defaultConfig(), open: []Task{open}, closed: closed, agents: map[string]Agent{}, prs: map[string]DigestPR{}, branch: map[string]string{}, notices: notices}
	d, _ := buildDigestFor(in, prev, in.cfg, now)

	var expiredLines, closedLines, noticeLines []string
	for _, c := range d.Changes() {
		switch {
		case strings.HasPrefix(c, "expired: "):
			expiredLines = append(expiredLines, c)
		case strings.HasPrefix(c, "closed: "):
			closedLines = append(closedLines, c)
		case strings.HasPrefix(c, "on notice: "):
			noticeLines = append(noticeLines, c)
		}
	}
	if len(expiredLines) != 1 || !strings.Contains(expiredLines[0], "5 untouched tasks closed on their own (t-0, t-1, t-2 and 2 more)") || !strings.Contains(expiredLines[0], "quartermaster backlog status") {
		t.Fatalf("expired lines = %q; want one folded line", expiredLines)
	}
	if len(closedLines) != 1 || !strings.Contains(closedLines[0], "t-done") {
		t.Fatalf("closed lines = %q; a finished task keeps its own line", closedLines)
	}
	if len(noticeLines) != 1 || !strings.Contains(noticeLines[0], "1 untouched task expires") {
		t.Fatalf("notice lines = %q", noticeLines)
	}
	text := renderDigest(d)
	if !strings.Contains(text, "expires in 7 days unless touched") || !strings.Contains(text, "_1 task on notice") || !strings.Contains(d.headline(), "1 expiring") {
		t.Fatalf("digest text:\n%s", text)
	}
	raw, err := renderDigestJSON(d)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Summary  digestSummaryJSON   `json:"summary"`
		Expired  []digestExpiredJSON `json:"expired"`
		Expiring []digestItemJSON    `json:"expiring"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Expired) != 5 || doc.Summary.Expired != 5 || doc.Expired[0].Reason == "" || len(doc.Expiring) != 1 || doc.Expiring[0].ExpiresAt == nil || doc.Summary.Expiring != 1 {
		t.Fatalf("digest JSON = %s; want the full expired and expiring lists", raw)
	}
}

func TestBacklogReReadsSnoozeBeforeClosing(t *testing.T) {
	f := newFakeBacklog(t)
	now := f.now
	b := Task{ID: "t-snoozed-mid-pass", Title: "Snoozed mid-pass", Status: StatusOpen, Type: "task", CreatedAt: now.Add(-65 * backlogDay), UpdatedAt: now.Add(-61 * backlogDay)}
	f.tasks = []Task{b}
	if err := saveBacklogState(BacklogState{
		Checked: now.Add(-time.Hour),
		Notices: map[string]BacklogNotice{
			b.ID: {Since: now.Add(-8 * backlogDay), Touched: b.UpdatedAt, ExpiresAt: now.Add(-time.Hour)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	env := f.env()
	origShow := env.show
	env.show = func(id string) (Task, error) {
		// Simulate a snooze committed after newBacklogView snapshotted snoozes,
		// without bumping the task's UpdatedAt.
		f.snooze = SnoozeState{Version: 1, Tasks: map[string]SnoozeEntry{b.ID: {Until: now.Add(2 * backlogDay)}}}
		return origShow(id)
	}
	rep, err := runBacklogPass(defaultConfig(), env, f.nonClosed(), nil, true, backlogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.closed) != 0 || rep.Expired != 0 || rep.Kept != 1 {
		t.Fatalf("rep = %+v, closed=%v; want kept=1 and not closed", rep, f.closed)
	}
}

func TestBacklogFailsClosedOnSnoozeReadError(t *testing.T) {
	f := newFakeBacklog(t)
	now := f.now
	b := Task{ID: "t-snooze-err", Title: "Snooze read fails", Status: StatusOpen, Type: "task", CreatedAt: now.Add(-65 * backlogDay), UpdatedAt: now.Add(-61 * backlogDay)}
	f.tasks = []Task{b}
	if err := saveBacklogState(BacklogState{
		Checked: now.Add(-time.Hour),
		Notices: map[string]BacklogNotice{
			b.ID: {Since: now.Add(-8 * backlogDay), Touched: b.UpdatedAt, ExpiresAt: now.Add(-time.Hour)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	env := f.env()
	env.snoozes = func() (SnoozeState, error) {
		return SnoozeState{}, errors.New("snooze store unavailable")
	}
	rep, err := runBacklogPass(defaultConfig(), env, f.nonClosed(), nil, true, backlogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.closed) != 0 || rep.Expired != 0 || rep.Skipped == "" {
		t.Fatalf("rep = %+v, closed=%v; want pass skipped and nothing closed", rep, f.closed)
	}
}

func TestDigestIncludesReopenedExpiries(t *testing.T) {
	now := backlogT0
	prev := digestState{At: now.Add(-time.Hour), Tasks: map[string]Section{}, Auto: map[string]int{}}
	reopened := Task{
		ID:        "t-reopened",
		Title:     "Came back",
		Status:    StatusOpen,
		Priority:  2,
		Type:      "task",
		CreatedAt: now.Add(-70 * backlogDay),
		UpdatedAt: now.Add(-10 * time.Minute),
		Notes:     "Closed: " + backlogExpiredPrefix + "untouched for 9 weeks with nothing holding it open.\nReopened: still matters\nAUTO: [worker] resumed after reopen",
	}
	stillClosed := Task{
		ID:          "t-closed",
		Title:       "Stayed closed",
		Status:      StatusClosed,
		Priority:    3,
		ClosedAt:    now.Add(-20 * time.Minute),
		CloseReason: backlogExpiredPrefix + "untouched for 9 weeks with nothing holding it open.",
	}
	journal := []journalRecord{
		{At: now.Add(-30 * time.Minute), Kind: journalBacklog, Task: reopened.ID, Action: backlogExpired, Text: "expired t-reopened (Came back): untouched for 9 weeks"},
		{At: now.Add(-20 * time.Minute), Kind: journalBacklog, Task: stillClosed.ID, Action: backlogExpired, Text: "expired t-closed (Stayed closed): untouched for 9 weeks"},
	}
	in := digestInputs{
		cfg:     defaultConfig(),
		open:    []Task{reopened},
		closed:  []Task{stillClosed},
		journal: journal,
		agents:  map[string]Agent{},
		prs:     map[string]DigestPR{},
		branch:  map[string]string{},
	}
	d, _ := buildDigestFor(in, prev, in.cfg, now)

	var expiredLines []string
	for _, c := range d.Changes() {
		if strings.HasPrefix(c, "expired: ") {
			expiredLines = append(expiredLines, c)
		}
	}
	if len(expiredLines) != 1 || !strings.Contains(expiredLines[0], "2 untouched tasks closed on their own") || !strings.Contains(expiredLines[0], "t-reopened") || !strings.Contains(expiredLines[0], "t-closed") {
		t.Fatalf("expired lines = %q; want both reopened and still-closed expiries", expiredLines)
	}
	raw, err := renderDigestJSON(d)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Summary digestSummaryJSON   `json:"summary"`
		Expired []digestExpiredJSON `json:"expired"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Expired) != 2 || doc.Summary.Expired != 2 {
		t.Fatalf("digest JSON expired = %+v (summary=%d); want 2", doc.Expired, doc.Summary.Expired)
	}
	text := renderDigest(d)
	if !strings.Contains(text, "resumed after reopen") {
		t.Fatalf("digest text missing non-routine AUTO step on reopened task:\n%s", text)
	}
}
