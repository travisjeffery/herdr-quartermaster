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
)

var intakeT0 = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

const intakeAcceptance = "Do the thing.\n\n## Acceptance\n- the thing is done\n- the test passes\n"

// fakeIntake is a backlog, a worker list, the dial's state and a
// dispatcher, all in memory.
type fakeIntake struct {
	t        *testing.T
	now      time.Time
	tasks    []Task
	agents   map[string]Agent
	complete bool

	autoState   autonomyState
	stopped     bool
	snooze      SnoozeState
	jrn         []journalRecord // everything journaled: intake records and dispatch checks
	events      []Event
	notes       map[string][]string
	labelOps    []string
	dispatched  []string
	dispatchOps []DispatchOpts
	// dispatchErr, when set, fails dispatching that task.
	dispatchErr map[string]error
	// labelsAtDispatch are each dispatched task's labels when it was
	// dispatched.
	labelsAtDispatch map[string][]string
	// levelCalls are the levels setLevel was asked for, as id=n; levelErr,
	// when set, fails setLevel for that task before it writes anything.
	levelCalls []string
	levelErr   map[string]error
}

func newFakeIntake(t *testing.T) *fakeIntake {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	return &fakeIntake{
		t: t, now: intakeT0, agents: map[string]Agent{}, complete: true,
		notes: map[string][]string{}, dispatchErr: map[string]error{}, labelsAtDispatch: map[string][]string{},
		levelErr: map[string]error{},
		snooze:   SnoozeState{Version: 1, Tasks: map[string]SnoozeEntry{}},
	}
}

func (f *fakeIntake) find(id string) *Task {
	for i := range f.tasks {
		if f.tasks[i].ID == id {
			return &f.tasks[i]
		}
	}
	return nil
}

func (f *fakeIntake) env() IntakeEnv {
	env := f.baseEnv()
	// setLevel is the real one, `quartermaster autonomy level`'s path, on
	// the fake's tasks.
	env.setLevel = func(id string, n int) error {
		f.levelCalls = append(f.levelCalls, fmt.Sprintf("%s=%d", id, n))
		if err := f.levelErr[id]; err != nil {
			return err
		}
		_, err := setLevel(defaultConfig(), autonomyEnv{show: env.show, setLabel: env.setLabel, note: env.note}, id, n, 0, intakeActor, f.now)
		return err
	}
	return env
}

func (f *fakeIntake) baseEnv() IntakeEnv {
	return IntakeEnv{
		nonClosed: func() ([]Task, error) { return slices.Clone(f.tasks), nil },
		agents:    func() (map[string]Agent, bool, error) { return f.agents, f.complete, nil },
		show: func(id string) (Task, error) {
			if b := f.find(id); b != nil {
				c := *b
				c.Labels = slices.Clone(b.Labels)
				return c, nil
			}
			return Task{}, fmt.Errorf("no task %s", id)
		},
		setLabel: func(id, label string, on bool) error {
			b := f.find(id)
			if b == nil {
				return fmt.Errorf("no task %s", id)
			}
			if on {
				f.labelOps = append(f.labelOps, "+"+id+":"+label)
				if !slices.Contains(b.Labels, label) {
					b.Labels = append(b.Labels, label)
				}
			} else {
				f.labelOps = append(f.labelOps, "-"+id+":"+label)
				b.Labels = slices.DeleteFunc(b.Labels, func(l string) bool { return l == label })
			}
			return nil
		},
		note: func(id, text string) error {
			f.notes[id] = append(f.notes[id], text)
			return nil
		},
		dispatch: func(id string, o DispatchOpts) (string, error) {
			if o.By != intakeActor {
				f.t.Errorf("dispatch %s by %q, want %q", id, o.By, intakeActor)
			}
			if err := f.dispatchErr[id]; err != nil {
				return "", err
			}
			// What dispatch's own check journals when it passes.
			f.jrn = append(f.jrn, journalRecord{At: f.now, Kind: journalCheck, Task: id, Class: 3, Action: "dispatch", Pass: true})
			b := f.find(id)
			f.labelsAtDispatch[id] = slices.Clone(b.Labels)
			b.Status, b.Assignee = StatusInProgress, "claude"
			f.agents[agentName(id)] = Agent{Name: agentName(id)}
			f.dispatched = append(f.dispatched, id)
			f.dispatchOps = append(f.dispatchOps, o)
			return "started worker", nil
		},
		event: func(e Event) error {
			f.events = append(f.events, e)
			return nil
		},
		journal: func(r journalRecord) error {
			f.jrn = append(f.jrn, r)
			return nil
		},
		autonomy: func() (autonomyState, bool, error) { return f.autoState, f.stopped, nil },
		readJrn: func(since time.Time) ([]journalRecord, error) {
			var out []journalRecord
			for _, r := range f.jrn {
				if !r.At.Before(since) {
					out = append(out, r)
				}
			}
			return out, nil
		},
		snoozes: func() SnoozeState { return f.snooze },
		now:     func() time.Time { return f.now },
	}
}

// pass runs one pass now.
func (f *fakeIntake) pass(cfg Config) IntakeReport {
	f.t.Helper()
	rep, err := runIntakePass(cfg, f.env(), slices.Clone(f.tasks), f.agents, f.complete, intakeOpts{})
	if err != nil {
		f.t.Fatalf("pass: %v", err)
	}
	return rep
}

func (f *fakeIntake) intakeRecords(action string) []journalRecord {
	var out []journalRecord
	for _, r := range f.jrn {
		if r.Kind == journalIntake && (action == "" || r.Action == action) {
			out = append(out, r)
		}
	}
	return out
}

func intakeTask(id string, labels ...string) Task {
	return Task{
		ID: id, Title: "task " + id, Status: StatusOpen, Priority: 2, Type: "task",
		CreatedAt: intakeT0.Add(-48 * time.Hour), UpdatedAt: intakeT0.Add(-48 * time.Hour),
		Description: intakeAcceptance, Labels: labels,
	}
}

func intakeConfig(t *testing.T, level int, rules ...IntakeRule) Config {
	t.Helper()
	cfg := defaultConfig()
	cfg.Repo = filepath.Join(t.TempDir(), "main")
	cfg.Repos = map[string]string{"app": t.TempDir(), "docs": t.TempDir()}
	cfg.Autonomy.Level = level
	cfg.Autonomy.Max = 7
	cfg.Autonomy.Budget = BudgetConfig{}
	cfg.Intake = IntakeConfig{Enabled: true, MaxActive: 4, PerPass: 1, Rules: rules}
	return cfg
}

func intP(n int) *int { return &n }

func selectedRule() IntakeRule { return IntakeRule{Name: "selected", Labels: []string{LabelNext}} }

func decisionFor(t *testing.T, rep IntakeReport, id string) IntakeDecision {
	t.Helper()
	for _, d := range rep.Tasks {
		if d.Task == id {
			return d
		}
	}
	t.Fatalf("no decision for %s in %+v", id, rep.Tasks)
	return IntakeDecision{}
}

func TestIntakeConfigValidation(t *testing.T) {
	repoDir, appDir := t.TempDir(), t.TempDir()
	load := func(t *testing.T, body string) (Config, error) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		head := fmt.Sprintf("repo = %q\n\n[repos]\napp = %q\n\n", repoDir, appDir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(head+body), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig()
	}

	t.Run("absent is off with defaults", func(t *testing.T) {
		cfg, err := load(t, "")
		if err != nil {
			t.Fatal(err)
		}
		ic := cfg.Intake
		if ic.Enabled || ic.maxActive() != 4 || ic.perPass() != 1 || ic.interval() != 5*time.Minute || len(ic.Rules) != 0 {
			t.Fatalf("default intake = %+v (max_active %d, per_pass %d, interval %s)", ic, ic.maxActive(), ic.perPass(), ic.interval())
		}
	})

	t.Run("a full config loads", func(t *testing.T) {
		cfg, err := load(t, `
[intake]
enabled = true
max_active = 3
per_pass = 2
interval = "10m"

[[intake.rules]]
name = "selected"
labels = ["next"]
repos = ["app"]
types = ["task", "bug"]
max_priority = 2
min_age = "24h"
exclude_labels = ["hold"]
role = "implementer"
agent = "claude"
add_labels = ["review:required"]

[[intake.rules]]
name = "bugs"
types = ["bug"]
level = 0
`)
		if err != nil {
			t.Fatal(err)
		}
		ic := cfg.Intake
		if !ic.Enabled || ic.maxActive() != 3 || ic.perPass() != 2 || ic.interval() != 10*time.Minute || len(ic.Rules) != 2 {
			t.Fatalf("intake = %+v", ic)
		}
		r := ic.Rules[0]
		if r.Name != "selected" || r.MaxPriority == nil || *r.MaxPriority != 2 || r.minAge() != 24*time.Hour || r.Agent != "claude" || !slices.Equal(r.AddLabels, []string{"review:required"}) || r.Level != nil {
			t.Fatalf("rule = %+v", r)
		}
		if l := ic.Rules[1].Level; l == nil || *l != 0 {
			t.Fatalf("rule bugs level = %v, want 0", l)
		}
	})

	t.Run("max_open loads, and defaults to no limit", func(t *testing.T) {
		cfg, err := load(t, "[intake]\nmax_open = 3\n")
		if err != nil || cfg.Intake.MaxOpen != 3 {
			t.Fatalf("max_open = %d (err %v), want 3", cfg.Intake.MaxOpen, err)
		}
		cfg, err = load(t, "[intake]\nenabled = true\n")
		if err != nil || cfg.Intake.MaxOpen != 0 {
			t.Fatalf("default max_open = %d (err %v), want 0 (no limit)", cfg.Intake.MaxOpen, err)
		}
	})

	refusals := []struct {
		name, body, want string
	}{
		{"no selector", "[[intake.rules]]\nname = \"all\"\nexclude_labels = [\"hold\"]\n", "needs at least one of labels, repos, types or max_priority"},
		{"empty name", "[[intake.rules]]\nname = \"\"\nlabels = [\"next\"]\n", "name is required"},
		{"duplicate name", "[[intake.rules]]\nname = \"a\"\nlabels = [\"next\"]\n\n[[intake.rules]]\nname = \"a\"\ntypes = [\"bug\"]\n", "duplicate rule name"},
		{"unknown intake key", "[intake]\nenabeld = true\n", `[intake] unknown key "enabeld"`},
		{"unknown rule key", "[[intake.rules]]\nname = \"a\"\nlabels = [\"next\"]\nlabel = \"x\"\n", `[[intake.rules]] unknown key "label"`},
		{"bad interval", "[intake]\ninterval = \"soon\"\n", "[intake] interval"},
		{"interval under a minute", "[intake]\ninterval = \"30s\"\n", "[intake] interval"},
		{"bad min_age", "[[intake.rules]]\nname = \"a\"\nlabels = [\"next\"]\nmin_age = \"yesterday\"\n", "min_age"},
		{"max_active 0", "[intake]\nmax_active = 0\n", "max_active 0 must be at least 1"},
		{"max_active negative", "[intake]\nmax_active = -1\n", "max_active -1 must be at least 1"},
		{"per_pass 0", "[intake]\nper_pass = 0\n", "per_pass 0 must be at least 1"},
		{"max_open 0", "[intake]\nmax_open = 0\n", "max_open 0 must be at least 1"},
		{"max_open negative", "[intake]\nmax_open = -2\n", "max_open -2 must be at least 1"},
		{"unknown repo", "[[intake.rules]]\nname = \"a\"\nrepos = [\"nope\"]\n", "not a [repos] key"},
		{"add_labels next", "[[intake.rules]]\nname = \"a\"\ntypes = [\"bug\"]\nadd_labels = [\"next\"]\n", "add_labels may not add \"next\""},
		{"add_labels autonomy", "[[intake.rules]]\nname = \"a\"\ntypes = [\"bug\"]\nadd_labels = [\"autonomy:7\"]\n", "add_labels may not add"},
		{"unknown role", "[[intake.rules]]\nname = \"a\"\ntypes = [\"bug\"]\nrole = \"wizard\"\n", "unknown role"},
		{"unknown agent", "[[intake.rules]]\nname = \"a\"\ntypes = [\"bug\"]\nagent = \"robot\"\n", "agent \"robot\""},
		{"bad priority", "[[intake.rules]]\nname = \"a\"\nmax_priority = 9\n", "max_priority 9"},
		{"level 8", "[[intake.rules]]\nname = \"a\"\ntypes = [\"bug\"]\nlevel = 8\n", "level 8 must be between 0 and 7"},
		{"level negative", "[[intake.rules]]\nname = \"a\"\ntypes = [\"bug\"]\nlevel = -1\n", "level -1 must be between 0 and 7"},
		{"label-unsafe name", "[[intake.rules]]\nname = \"Big Rule\"\nlabels = [\"next\"]\n", "name must match"},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(t, tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestIntakeOffRunsNothingAndWritesNothing(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, selectedRule())
	cfg.Intake.Enabled = false
	f.tasks = []Task{intakeTask("t-1", LabelNext)}
	intakeTickerEnv = func(Ticker) IntakeEnv { return f.env() }
	intakeLast.Store(0)
	t.Cleanup(func() {
		intakeTickerEnv = func(t Ticker) IntakeEnv { return liveIntakeEnv(t.cfg, t.herdr, t.tasks) }
		intakeLast.Store(0)
	})

	if err := intakeTickHook(Ticker{cfg: cfg}, tickPass{Now: f.now, AllTasks: f.tasks, Agents: f.agents, AgentsComplete: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := runIntakePass(cfg, f.env(), f.tasks, f.agents, true, intakeOpts{}); err == nil || !strings.Contains(err.Error(), "intake is off") {
		t.Fatalf("pass with intake off = %v, want refused", err)
	}
	var out bytes.Buffer
	if err := intakeCmd(cfg, f.env(), []string{"run"}, &out); err == nil || !strings.Contains(err.Error(), "intake is off") {
		t.Fatalf("intake run with intake off = %v, want refused", err)
	}
	for _, p := range []string{intakeStatePath(), intakeLockPath()} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s exists with intake off (err %v)", p, err)
		}
	}
	if len(f.dispatched) != 0 || len(f.jrn) != 0 || len(f.events) != 0 || len(f.labelOps) != 0 {
		t.Fatalf("intake off did work: dispatched %v journal %v events %v labels %v", f.dispatched, f.jrn, f.events, f.labelOps)
	}

	// The dry run still reports, and still writes nothing.
	out.Reset()
	if err := intakeCmd(cfg, f.env(), []string{"--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var rep IntakeReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("dry run JSON: %v\n%s", err, out.String())
	}
	if rep.Enabled || !rep.DryRun || len(rep.Tasks) != 1 || rep.Tasks[0].Outcome != intakeWouldStart || rep.Tasks[0].Rule != "selected" {
		t.Fatalf("dry run = %+v", rep)
	}
	out.Reset()
	if err := intakeCmd(cfg, f.env(), nil, &out); err != nil || !strings.Contains(out.String(), "t-1") || !strings.Contains(out.String(), intakeWouldStart) {
		t.Fatalf("dry run text = %q (err %v)", out.String(), err)
	}
	for _, p := range []string{intakeStatePath(), intakeLockPath()} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s exists after a dry run (err %v)", p, err)
		}
	}
	if len(f.dispatched) != 0 || len(f.jrn) != 0 {
		t.Fatalf("dry run did work: %v %v", f.dispatched, f.jrn)
	}
}

// The ticker with no [intake] (the default) writes no intake state.
func TestIntakeDefaultTickerPassWritesNoState(t *testing.T) {
	tk, st, _ := inboxTickerFixture(t)
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"t-1","title":"x","status":"open","labels":["next"],"description":"## Acceptance\n- done\n"}]`)
	if tk.cfg.Intake.Enabled {
		t.Fatal("intake is on by default")
	}
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{intakeStatePath(), intakeLockPath()} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s exists after a default tick (err %v)", p, err)
		}
	}
}

func TestIntakeAlwaysOnGuards(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, IntakeRule{Name: "all-tasks", Types: []string{"task"}})
	future := intakeT0.Add(time.Hour)
	past := intakeT0.Add(-time.Hour)

	ok := intakeTask("ok")
	inProgress := intakeTask("in-progress")
	inProgress.Status = StatusInProgress
	assigned := intakeTask("assigned")
	assigned.Assignee = "someone"
	blocked := intakeTask("blocked")
	blocked.Dependencies = []Dependency{{DependsOn: "in-progress", Type: "blocks"}}
	closedBlocker := intakeTask("closed-blocker")
	closedBlocker.Dependencies = []Dependency{{DependsOn: "gone", Type: "blocks"}}
	deferred := intakeTask("deferred")
	deferred.DeferUntil = &future
	wasDeferred := intakeTask("was-deferred")
	wasDeferred.DeferUntil = &past
	snoozed := intakeTask("snoozed")
	f.snooze.Tasks["snoozed"] = SnoozeEntry{Until: future, CreatedAt: intakeT0.Add(-time.Minute)}
	noAcceptance := intakeTask("no-acceptance")
	noAcceptance.Description = "Do the thing."
	emptyAcceptance := intakeTask("empty-acceptance")
	emptyAcceptance.Description = "Do the thing.\n\n## Acceptance\n\n## Notes\n- not a criterion\n"
	parent := intakeTask("parent")
	child := intakeTask("child", LabelNext)
	child.Parent = "parent"
	child.Status = StatusBlocked
	holder := intakeTask("holder", resourceLockLabel+"db")
	holder.Status = StatusInProgress
	locked := intakeTask("locked", resourceLockLabel+"db")
	freeLock := intakeTask("free-lock", resourceLockLabel+"cache")
	rollout := intakeTask("rollout", roleLabel+roleRollout, rolloutTargetLabel+"org/app/dev")

	f.tasks = []Task{
		ok, inProgress, assigned, blocked, closedBlocker, deferred, wasDeferred, snoozed,
		noAcceptance, emptyAcceptance, parent, child, holder, locked, freeLock, rollout,
		intakeTask("auto", intakeAutoLabel),
		intakeTask("failed", intakeFailedLabel),
		intakeTask("scheduled", scheduleLabel+"nightly"),
		intakeTask("needs", needsLabel+"gpu"),
	}
	rep, err := intakeDryRun(cfg, f.env())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range rep.Tasks {
		if d.Task == "in-progress" || d.Task == "assigned" || d.Task == "holder" || d.Task == "child" {
			t.Fatalf("%s is not an open, unassigned task but was considered: %+v", d.Task, d)
		}
	}
	want := map[string]string{
		"blocked":          "blocked by in-progress",
		"deferred":         "deferred until",
		"snoozed":          "snoozed until",
		"no-acceptance":    "no ## Acceptance section",
		"empty-acceptance": "no ## Acceptance section",
		"parent":           "a parent with 1 open child",
		"locked":           "lock held",
		"rollout":          "chained role:rollout",
		"auto":             "already labelled auto-dispatched",
		"failed":           "labelled intake-failed",
		"scheduled":        "has schedule:nightly",
		"needs":            "has needs:gpu",
	}
	for id, reason := range want {
		d := decisionFor(t, rep, id)
		if d.Outcome != intakeSkipped || !strings.Contains(d.Reason, reason) {
			t.Errorf("%s: %s %q, want skipped %q", id, d.Outcome, d.Reason, reason)
		}
	}
	for _, id := range []string{"ok", "closed-blocker", "was-deferred", "free-lock"} {
		if d := decisionFor(t, rep, id); d.Outcome != intakeWouldStart && d.Outcome != intakeEligible {
			t.Errorf("%s: %s %q, want eligible", id, d.Outcome, d.Reason)
		}
	}

	// A pass with room for everything starts only the eligible tasks.
	cfg.Intake.MaxActive, cfg.Intake.PerPass = 50, 50
	f.pass(cfg)
	slices.Sort(f.dispatched)
	if want := []string{"closed-blocker", "free-lock", "ok", "was-deferred"}; !slices.Equal(f.dispatched, want) {
		t.Fatalf("dispatched %v, want %v", f.dispatched, want)
	}
}

// The listing can leave the description out; intake reads the task for it.
func TestIntakeReadsDescriptionForAcceptance(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, selectedRule())
	full := intakeTask("t-1", LabelNext)
	f.tasks = []Task{full}
	listed := full
	listed.Description = ""
	rep, err := runIntakePass(cfg, f.env(), []Task{listed}, f.agents, true, intakeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Started) != 1 || rep.Started[0].Task != "t-1" {
		t.Fatalf("started %+v, want t-1 (description read from the store)", rep.Started)
	}
}

func TestIntakeRuleFields(t *testing.T) {
	type tc struct {
		name    string
		rule    IntakeRule
		match   []Task
		nomatch []Task
	}
	old := intakeTask("old", "x")
	young := intakeTask("young", "x")
	young.CreatedAt = intakeT0.Add(-time.Hour)
	unknownAge := intakeTask("unknown-age", "x")
	unknownAge.CreatedAt = time.Time{}
	p1 := intakeTask("p1", "x")
	p1.Priority = 1
	p3 := intakeTask("p3", "x")
	p3.Priority = 3
	bug := intakeTask("bug", "x")
	bug.Type = "bug"
	untyped := intakeTask("untyped", "x")
	untyped.Type = ""
	epic := intakeTask("epic", "x")
	epic.Type = "epic"
	cases := []tc{
		{"labels all present", IntakeRule{Name: "r", Labels: []string{"a", "b"}},
			[]Task{intakeTask("ab", "a", "b", "c")}, []Task{intakeTask("a-only", "a"), intakeTask("none")}},
		{"repos", IntakeRule{Name: "r", Repos: []string{"app", "main"}},
			[]Task{intakeTask("in-app", repoLabel+"app"), intakeTask("default-repo")},
			[]Task{intakeTask("in-docs", repoLabel+"docs"), intakeTask("unknown-repo", repoLabel+"nope")}},
		{"types", IntakeRule{Name: "r", Types: []string{"task", "bug"}},
			[]Task{bug, untyped, intakeTask("task")}, []Task{epic}},
		{"max_priority", IntakeRule{Name: "r", MaxPriority: intP(2)},
			[]Task{p1, intakeTask("p2")}, []Task{p3}},
		{"min_age", IntakeRule{Name: "r", Labels: []string{"x"}, MinAge: "24h"},
			[]Task{old}, []Task{young, unknownAge}},
		{"exclude_labels", IntakeRule{Name: "r", Labels: []string{"x"}, ExcludeLabels: []string{"hold"}},
			[]Task{intakeTask("go", "x")}, []Task{intakeTask("held", "x", "hold")}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeIntake(t)
			cfg := intakeConfig(t, 7, c.rule)
			v := newIntakeView(cfg, f.env(), nil, IntakeState{}, intakeT0)
			for _, b := range c.match {
				if idx, _ := v.match(b); idx != 0 {
					t.Errorf("%s does not match %+v", b.ID, c.rule)
				}
			}
			for _, b := range c.nomatch {
				if idx, _ := v.match(b); idx != -1 {
					t.Errorf("%s matches %+v", b.ID, c.rule)
				}
			}
		})
	}

	t.Run("role agent and add_labels", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, IntakeRule{Name: "rev", Labels: []string{LabelNext}, Role: roleInvestigator, Agent: "codex", AddLabels: []string{"review:required", "triaged"}})
		f.tasks = []Task{intakeTask("t-1", LabelNext, "triaged")}
		f.pass(cfg)
		if len(f.dispatchOps) != 1 || f.dispatchOps[0].Role != roleInvestigator || f.dispatchOps[0].Kind != "codex" {
			t.Fatalf("dispatch opts = %+v", f.dispatchOps)
		}
		got := f.labelsAtDispatch["t-1"]
		for _, l := range []string{"review:required", "triaged", intakeAutoLabel, intakeRuleLabel + "rev"} {
			if !slices.Contains(got, l) {
				t.Errorf("labels at dispatch %v lack %s", got, l)
			}
		}
		if slices.Contains(f.labelOps, "+t-1:triaged") {
			t.Errorf("re-added a label the task had: %v", f.labelOps)
		}
	})

	t.Run("role and agent default", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		f.tasks = []Task{intakeTask("t-1", LabelNext)}
		f.pass(cfg)
		if len(f.dispatchOps) != 1 || f.dispatchOps[0].Role != "" || f.dispatchOps[0].Kind != "" {
			t.Fatalf("dispatch opts = %+v, want the task's own role and the default agent", f.dispatchOps)
		}
	})
}

func TestIntakeFirstMatchAndOrder(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7,
		IntakeRule{Name: "bugs", Types: []string{"bug"}},
		IntakeRule{Name: "selected", Labels: []string{LabelNext}},
	)
	bug := intakeTask("bug-next", LabelNext)
	bug.Type = "bug"
	bug.Priority = 3
	early := intakeTask("next-early", LabelNext)
	early.CreatedAt = intakeT0.Add(-72 * time.Hour)
	late := intakeTask("next-late", LabelNext)
	high := intakeTask("next-high", LabelNext)
	high.Priority = 0
	high.CreatedAt = intakeT0.Add(-time.Hour)
	f.tasks = []Task{late, high, early, bug, intakeTask("other")}

	rep, err := intakeDryRun(cfg, f.env())
	if err != nil {
		t.Fatal(err)
	}
	if d := decisionFor(t, rep, "bug-next"); d.Rule != "bugs" {
		t.Fatalf("bug-next took rule %q, want the first match, bugs", d.Rule)
	}
	if d := decisionFor(t, rep, "other"); d.Rule != "" || d.Reason != "no rule matched" {
		t.Fatalf("other = %+v, want no rule matched", d)
	}
	var order []string
	for _, d := range rep.Tasks {
		if d.Rule != "" {
			order = append(order, d.Task)
		}
	}
	// Rule order first (bugs before selected, whatever the priority), then
	// priority, then oldest.
	if want := []string{"bug-next", "next-high", "next-early", "next-late"}; !slices.Equal(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}

	cfg.Intake.PerPass, cfg.Intake.MaxActive = 4, 10
	f.pass(cfg)
	if want := []string{"bug-next", "next-high", "next-early", "next-late"}; !slices.Equal(f.dispatched, want) {
		t.Fatalf("dispatched %v, want %v", f.dispatched, want)
	}
	if got := f.labelsAtDispatch["bug-next"]; !slices.Contains(got, intakeRuleLabel+"bugs") {
		t.Fatalf("bug-next labels %v, want intake:bugs", got)
	}
}

func TestIntakeDial(t *testing.T) {
	t.Run("a next task starts at level 3", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 3, selectedRule())
		f.tasks = []Task{intakeTask("t-1", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].Level != 3 || rep.Started[0].Class != 3 {
			t.Fatalf("started %+v, want t-1 at L3 C3", rep.Started)
		}
		notes := f.notes["t-1"]
		if len(notes) != 1 || !strings.HasPrefix(notes[0], "AUTO: [ticker L3 C3] dispatched by intake rule selected — labels next") {
			t.Fatalf("notes = %q", notes)
		}
		if recs := f.intakeRecords(intakeStarted); len(recs) != 1 || recs[0].Task != "t-1" || recs[0].Class != 3 || !recs[0].Pass {
			t.Fatalf("journal = %+v", f.intakeRecords(""))
		}
	})

	t.Run("an unselected task needs level 5", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 4, IntakeRule{Name: "bugs", Types: []string{"bug"}})
		b := intakeTask("bug-1")
		b.Type = "bug"
		f.tasks = []Task{b}
		rep := f.pass(cfg)
		if len(rep.Started) != 0 || len(f.dispatched) != 0 {
			t.Fatalf("started %+v at level 4", rep.Started)
		}
		d := decisionFor(t, rep, "bug-1")
		if d.Outcome != intakeDenied || !strings.Contains(d.Reason, "class 5") {
			t.Fatalf("decision = %+v, want denied at class 5", d)
		}
		recs := f.intakeRecords(intakeDenied)
		if len(recs) != 1 || recs[0].Class != 5 || !strings.Contains(recs[0].Text, "class 5") {
			t.Fatalf("denied records = %+v", recs)
		}
		if len(f.events) != 0 {
			t.Fatalf("a denial raised inbox items: %+v", f.events)
		}
		// A standing denial is journaled once, not every pass.
		f.now = f.now.Add(10 * time.Minute)
		f.pass(cfg)
		if recs := f.intakeRecords(intakeDenied); len(recs) != 1 {
			t.Fatalf("denial journaled %d times, want once", len(recs))
		}
		if b := f.find("bug-1"); slices.Contains(b.Labels, intakeAutoLabel) {
			t.Fatalf("denied task was labelled: %v", b.Labels)
		}

		cfg.Autonomy.Level = 5
		f.now = f.now.Add(10 * time.Minute)
		rep = f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].Class != 5 || rep.Started[0].Level != 5 {
			t.Fatalf("started %+v at level 5, want bug-1 C5", rep.Started)
		}
	})

	t.Run("a task's own level is the dial's", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		f.tasks = []Task{intakeTask("t-1", LabelNext, levelLabel+"2")}
		if rep := f.pass(cfg); len(rep.Started) != 0 {
			t.Fatalf("started %+v at autonomy:2", rep.Started)
		}
	})

	t.Run("autonomy off starts nothing", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		f.stopped = true
		f.tasks = []Task{intakeTask("t-1", LabelNext), intakeTask("t-2", LabelNext)}
		cfg.Intake.PerPass = 2
		rep := f.pass(cfg)
		if len(rep.Started) != 0 || len(f.dispatched) != 0 {
			t.Fatalf("started %+v with autonomy off", rep.Started)
		}
		if d := decisionFor(t, rep, "t-1"); d.Outcome != intakeDenied || !strings.Contains(d.Reason, "autonomy is off") {
			t.Fatalf("decision = %+v", d)
		}
	})

	t.Run("autonomy disabled in config starts nothing", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		off := false
		cfg.Autonomy.Enabled = &off
		f.tasks = []Task{intakeTask("t-1", LabelNext)}
		if rep := f.pass(cfg); len(rep.Started) != 0 {
			t.Fatalf("started %+v with [autonomy] enabled = false", rep.Started)
		}
	})

	t.Run("a tripped breaker holds its task", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		f.autoState.Breakers = map[string]autonomyBreaker{"t-1": {At: intakeT0, Reason: "loop"}}
		f.tasks = []Task{intakeTask("t-1", LabelNext)}
		if rep := f.pass(cfg); len(rep.Started) != 0 {
			t.Fatalf("started %+v with a tripped breaker", rep.Started)
		}
	})

	t.Run("an exhausted dispatch budget stops further starts that hour", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Autonomy.Budget.Dispatches = 2
		cfg.Intake.PerPass, cfg.Intake.MaxActive = 5, 10
		// One dispatch already this hour.
		f.jrn = append(f.jrn, journalRecord{At: intakeT0.Add(-30 * time.Minute), Kind: journalCheck, Task: "earlier", Class: 3, Action: "dispatch", Pass: true})
		f.tasks = []Task{intakeTask("t-1", LabelNext), intakeTask("t-2", LabelNext), intakeTask("t-3", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].Task != "t-1" {
			t.Fatalf("started %+v, want only t-1 before the budget ran out", rep.Started)
		}
		if d := decisionFor(t, rep, "t-2"); d.Outcome != intakeDenied || !strings.Contains(d.Reason, "dispatches in the last hour") {
			t.Fatalf("t-2 = %+v, want denied by the budget", d)
		}
		// Later in the same hour: still nothing.
		f.now = intakeT0.Add(20 * time.Minute)
		if rep := f.pass(cfg); len(rep.Started) != 0 {
			t.Fatalf("started %+v within the hour", rep.Started)
		}
		// Once the window has passed, starts resume.
		f.now = intakeT0.Add(61 * time.Minute)
		if rep := f.pass(cfg); len(rep.Started) != 2 {
			t.Fatalf("started %+v after the hour, want 2 (budget 2)", rep.Started)
		}
	})

	t.Run("dispatch's own refusal is a denial, not a failure", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		f.tasks = []Task{intakeTask("t-1", LabelNext)}
		f.dispatchErr["t-1"] = fmt.Errorf("%w: refused", errNotAutonomous)
		rep := f.pass(cfg)
		if d := decisionFor(t, rep, "t-1"); d.Outcome != intakeDenied {
			t.Fatalf("decision = %+v", d)
		}
		st, _ := loadIntakeState()
		if st.Tasks["t-1"].Failures != 0 {
			t.Fatalf("a dial refusal counted as a failure: %+v", st.Tasks["t-1"])
		}
		if b := f.find("t-1"); slices.Contains(b.Labels, intakeAutoLabel) || slices.Contains(b.Labels, intakeRuleLabel+"selected") {
			t.Fatalf("labels not rolled back: %v", b.Labels)
		}
	})
}

func TestIntakeRuleLevel(t *testing.T) {
	ownLevels := func(b *Task) []string {
		var out []string
		for _, l := range b.Labels {
			if strings.HasPrefix(l, levelLabel) {
				out = append(out, l)
			}
		}
		return out
	}

	t.Run("caps an unselected task below the dial after a class 5 dispatch", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 5, IntakeRule{Name: "work", Types: []string{"bug"}, Level: intP(4)})
		b := intakeTask("bug-1")
		b.Type = "bug"
		f.tasks = []Task{b}
		rep := f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].Class != 5 || rep.Started[0].Level != 5 || rep.Started[0].GivenLevel == nil || *rep.Started[0].GivenLevel != 4 {
			t.Fatalf("started %+v, want bug-1 dispatched at L5 C5 and given L4", rep.Started)
		}
		if got := ownLevels(f.find("bug-1")); !slices.Equal(got, []string{levelLabel + "4"}) {
			t.Fatalf("level labels = %v, want [autonomy:4]", got)
		}
		// The level goes on after the dispatch, not before it.
		if got := f.labelsAtDispatch["bug-1"]; slices.ContainsFunc(got, func(l string) bool { return strings.HasPrefix(l, levelLabel) }) {
			t.Fatalf("labels at dispatch %v already carry a level", got)
		}
		notes := f.notes["bug-1"]
		auto := notes[len(notes)-1]
		if !strings.HasPrefix(auto, "AUTO: [ticker L5 C5] dispatched by intake rule work; given level 4 (rule level 4) — ") {
			t.Fatalf("AUTO note = %q", auto)
		}
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "autonomy level 4 set by ticker") }) {
			t.Fatalf("notes %q lack setLevel's audit note", notes)
		}
		recs := f.intakeRecords(intakeStarted)
		if len(recs) != 1 || !strings.Contains(recs[0].Text, "given level 4") {
			t.Fatalf("started records = %+v", recs)
		}
		if len(f.events) != 0 {
			t.Fatalf("inbox items %+v for a clean start", f.events)
		}
	})

	t.Run("never raises: the dial's lower level is given", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 3, IntakeRule{Name: "selected", Labels: []string{LabelNext}, Level: intP(4)})
		f.tasks = []Task{intakeTask("t-1", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].GivenLevel == nil || *rep.Started[0].GivenLevel != 3 {
			t.Fatalf("started %+v, want t-1 given L3", rep.Started)
		}
		if got := ownLevels(f.find("t-1")); !slices.Equal(got, []string{levelLabel + "3"}) {
			t.Fatalf("level labels = %v, want [autonomy:3]", got)
		}
	})

	t.Run("a lower own level is kept", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, IntakeRule{Name: "selected", Labels: []string{LabelNext}, Level: intP(4)})
		f.tasks = []Task{intakeTask("t-1", LabelNext, levelLabel+"3")}
		rep := f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].GivenLevel == nil || *rep.Started[0].GivenLevel != 3 {
			t.Fatalf("started %+v, want t-1 kept at L3", rep.Started)
		}
		if got := ownLevels(f.find("t-1")); !slices.Equal(got, []string{levelLabel + "3"}) {
			t.Fatalf("level labels = %v, want [autonomy:3]", got)
		}
		if len(f.levelCalls) != 0 {
			t.Fatalf("setLevel called %v for a task already at its level", f.levelCalls)
		}
		// autonomy:2 is below a class 3 dispatch, so a pass never starts
		// it; given a start, the rule leaves it alone too.
		two := intakeTask("t-2", LabelNext, levelLabel+"2")
		g := intakeGivenLevel(cfg.Intake.Rules[0], 2)
		if g == nil || *g != 2 {
			t.Fatalf("given level = %v, want 2", g)
		}
		if err := intakeGiveLevel(IntakeEnv{}, two, *g); err != nil {
			t.Fatalf("keeping autonomy:2 wrote a label: %v", err)
		}
	})

	t.Run("a higher own level is lowered to the rule's", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, IntakeRule{Name: "selected", Labels: []string{LabelNext}, Level: intP(4)})
		f.tasks = []Task{intakeTask("t-1", LabelNext, levelLabel+"6")}
		rep := f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].Level != 6 || rep.Started[0].GivenLevel == nil || *rep.Started[0].GivenLevel != 4 {
			t.Fatalf("started %+v, want t-1 dispatched at L6 and given L4", rep.Started)
		}
		if got := ownLevels(f.find("t-1")); !slices.Equal(got, []string{levelLabel + "4"}) {
			t.Fatalf("level labels = %v, want [autonomy:4]", got)
		}
	})

	t.Run("a failed level write after dispatch still counts as started", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 5, IntakeRule{Name: "work", Types: []string{"bug"}, Level: intP(4)})
		b := intakeTask("bug-1")
		b.Type = "bug"
		f.tasks = []Task{b}
		f.levelErr["bug-1"] = errors.New("store locked")
		rep := f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].GivenLevel != nil || len(f.dispatched) != 1 {
			t.Fatalf("started %+v (dispatched %v), want bug-1 started with no level given", rep.Started, f.dispatched)
		}
		bb := f.find("bug-1")
		if got := ownLevels(bb); len(got) != 0 || !slices.Contains(bb.Labels, intakeAutoLabel) {
			t.Fatalf("labels = %v, want intake's labels kept and no level", bb.Labels)
		}
		if !slices.ContainsFunc(f.notes["bug-1"], func(n string) bool {
			return strings.Contains(n, "could not give it level 4") && strings.Contains(n, "store locked") && strings.Contains(n, "dial's level 5")
		}) {
			t.Fatalf("notes = %q", f.notes["bug-1"])
		}
		if recs := f.intakeRecords(intakeLevelFailed); len(recs) != 1 || recs[0].Task != "bug-1" || !strings.Contains(recs[0].Text, "store locked") {
			t.Fatalf("level_failed records = %+v", f.intakeRecords(""))
		}
		if recs := f.intakeRecords(intakeFailed); len(recs) != 0 {
			t.Fatalf("a started task journaled a failed start: %+v", recs)
		}
		if len(f.events) != 1 || f.events[0].Kind != EventIntakeFailed || f.events[0].Task != "bug-1" || !strings.Contains(f.events[0].Summary, "dial's level 5") {
			t.Fatalf("events = %+v, want one inbox item", f.events)
		}
		st, _ := loadIntakeState()
		if st.Tasks["bug-1"].Failures != 0 {
			t.Fatalf("a started task counted a failure: %+v", st.Tasks["bug-1"])
		}
	})

	t.Run("a label that went on despite an error counts", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 5, IntakeRule{Name: "selected", Labels: []string{LabelNext}, Level: intP(4)})
		f.tasks = []Task{intakeTask("t-1", LabelNext)}
		env := f.env()
		real := env.setLevel
		env.setLevel = func(id string, n int) error {
			if err := real(id, n); err != nil {
				return err
			}
			return errors.New("tell t-1: pane gone")
		}
		rep, err := runIntakePass(cfg, env, slices.Clone(f.tasks), f.agents, f.complete, intakeOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Started) != 1 || rep.Started[0].GivenLevel == nil || *rep.Started[0].GivenLevel != 4 || len(f.events) != 0 {
			t.Fatalf("started %+v, events %+v", rep.Started, f.events)
		}
	})

	t.Run("dry run shows the level each task would get", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 5, IntakeRule{Name: "work", Types: []string{"bug"}, Level: intP(4)}, selectedRule())
		b := intakeTask("bug-1")
		b.Type = "bug"
		f.tasks = []Task{b, intakeTask("t-1", LabelNext)}
		rep, err := intakeDryRun(cfg, f.env())
		if err != nil {
			t.Fatal(err)
		}
		d := decisionFor(t, rep, "bug-1")
		if d.Outcome != intakeWouldStart || d.GivenLevel == nil || *d.GivenLevel != 4 || intakeLevelText(d) != "L5 C5 -> L4" {
			t.Fatalf("bug-1 = %+v (%s)", d, intakeLevelText(d))
		}
		if d := decisionFor(t, rep, "t-1"); d.GivenLevel != nil || intakeLevelText(d) != "L5 C3" {
			t.Fatalf("t-1, whose rule sets no level = %+v (%s)", d, intakeLevelText(d))
		}
		var out bytes.Buffer
		writeIntakeReport(&out, cfg, rep)
		if !strings.Contains(out.String(), "L5 C5 -> L4") {
			t.Fatalf("dry run text lacks the given level:\n%s", out.String())
		}
		if len(f.levelCalls) != 0 || len(f.dispatched) != 0 {
			t.Fatalf("dry run wrote: levels %v, dispatched %v", f.levelCalls, f.dispatched)
		}
	})

	t.Run("a rule without level gives none", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 5, selectedRule())
		f.tasks = []Task{intakeTask("t-1", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].GivenLevel != nil || len(f.levelCalls) != 0 || len(ownLevels(f.find("t-1"))) != 0 {
			t.Fatalf("started %+v, level calls %v", rep.Started, f.levelCalls)
		}
	})
}

func TestIntakeCapacity(t *testing.T) {
	t.Run("max_active", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Intake.MaxActive, cfg.Intake.PerPass = 2, 5
		busy := intakeTask("busy-1")
		busy.Status = StatusInProgress
		busy2 := intakeTask("busy-2")
		busy2.Status = StatusNeedsMe
		f.agents[agentName("busy-1")] = Agent{Name: agentName("busy-1")}
		f.agents[agentName("busy-2")] = Agent{Name: agentName("busy-2")}
		f.agents["coordinator"] = Agent{Name: "coordinator"} // not a task's worker
		f.tasks = []Task{busy, busy2, intakeTask("t-1", LabelNext), intakeTask("t-2", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 0 || rep.Live != 2 || !strings.Contains(rep.Skipped, "at capacity") {
			t.Fatalf("pass = %+v, want nothing at capacity", rep)
		}
		if recs := f.intakeRecords(intakeSkipped); len(recs) != 1 {
			t.Fatalf("skipped records = %+v", recs)
		}
		f.now = f.now.Add(10 * time.Minute)
		f.pass(cfg)
		if recs := f.intakeRecords(intakeSkipped); len(recs) != 1 {
			t.Fatalf("a standing capacity skip journaled %d times, want once", len(recs))
		}

		// One worker gone: room for one, whatever per_pass says.
		delete(f.agents, agentName("busy-2"))
		f.now = f.now.Add(10 * time.Minute)
		rep = f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].Task != "t-1" {
			t.Fatalf("started %+v, want t-1 only", rep.Started)
		}
	})

	t.Run("an incomplete worker list starts nothing", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		f.complete = false
		f.tasks = []Task{intakeTask("t-1", LabelNext)}
		if rep := f.pass(cfg); len(rep.Started) != 0 || !strings.Contains(rep.Skipped, "incomplete") {
			t.Fatalf("pass = %+v", rep)
		}
	})

	t.Run("per_pass", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Intake.MaxActive, cfg.Intake.PerPass = 10, 2
		f.tasks = []Task{intakeTask("t-1", LabelNext), intakeTask("t-2", LabelNext), intakeTask("t-3", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 2 {
			t.Fatalf("started %+v, want 2", rep.Started)
		}
		if d := decisionFor(t, rep, "t-3"); d.Outcome != intakeEligible {
			t.Fatalf("t-3 = %+v, want left eligible", d)
		}
	})

	t.Run("a denied task does not use up per_pass", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 3, IntakeRule{Name: "any", MaxPriority: intP(4)})
		unselected := intakeTask("a-unselected")
		unselected.Priority = 0
		f.tasks = []Task{unselected, intakeTask("b-next", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].Task != "b-next" {
			t.Fatalf("started %+v, want b-next after a-unselected was denied", rep.Started)
		}
	})
}

func TestIntakeFailureBackoff(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, IntakeRule{Name: "selected", Labels: []string{LabelNext}, AddLabels: []string{"review:required"}})
	f.tasks = []Task{intakeTask("t-1", LabelNext)}
	f.dispatchErr["t-1"] = errors.New("worktree: disk full")

	rep := f.pass(cfg)
	if d := decisionFor(t, rep, "t-1"); d.Outcome != intakeFailed || !strings.Contains(d.Reason, "disk full") {
		t.Fatalf("decision = %+v", d)
	}
	b := f.find("t-1")
	for _, l := range []string{intakeAutoLabel, intakeRuleLabel + "selected", "review:required"} {
		if slices.Contains(b.Labels, l) {
			t.Fatalf("failed start left %s on the task: %v", l, b.Labels)
		}
	}
	st, err := loadIntakeState()
	if err != nil {
		t.Fatal(err)
	}
	if ts := st.Tasks["t-1"]; ts.Failures != 1 || !ts.RetryAt.Equal(intakeT0.Add(time.Hour)) {
		t.Fatalf("state = %+v", ts)
	}

	// Within the hour it is skipped.
	f.now = intakeT0.Add(30 * time.Minute)
	rep = f.pass(cfg)
	if d := decisionFor(t, rep, "t-1"); d.Outcome != intakeSkipped || !strings.Contains(d.Reason, "failure backoff") {
		t.Fatalf("decision in backoff = %+v", d)
	}
	var out bytes.Buffer
	if err := intakeCmd(cfg, f.env(), []string{"status"}, &out); err != nil || !strings.Contains(out.String(), "t-1") || !strings.Contains(out.String(), "disk full") {
		t.Fatalf("status = %q (err %v)", out.String(), err)
	}

	// Two more failures, an hour apart: labelled and one inbox item.
	for i := 2; i <= 3; i++ {
		f.now = f.now.Add(61 * time.Minute)
		f.pass(cfg)
	}
	if n := len(f.intakeRecords(intakeFailed)); n != 3 {
		t.Fatalf("%d failed records, want 3", n)
	}
	if b := f.find("t-1"); !slices.Contains(b.Labels, intakeFailedLabel) {
		t.Fatalf("labels after 3 failures = %v", b.Labels)
	}
	if len(f.events) != 1 || f.events[0].Kind != EventIntakeFailed || f.events[0].Task != "t-1" || f.events[0].Clears == nil {
		t.Fatalf("events = %+v, want one intake_failed", f.events)
	}

	// From then on intake leaves it alone: no more tries, no more items.
	f.now = f.now.Add(2 * time.Hour)
	rep = f.pass(cfg)
	if d := decisionFor(t, rep, "t-1"); d.Outcome != intakeSkipped || !strings.Contains(d.Reason, intakeFailedLabel) {
		t.Fatalf("decision = %+v", d)
	}
	if len(f.events) != 1 || len(f.intakeRecords(intakeFailed)) != 3 {
		t.Fatalf("further work after giving up: events %d, failed %d", len(f.events), len(f.intakeRecords(intakeFailed)))
	}

	// A success clears the count.
	g := newFakeIntake(t)
	g.tasks = []Task{intakeTask("t-2", LabelNext)}
	g.dispatchErr["t-2"] = errors.New("flaky")
	g.pass(cfg)
	delete(g.dispatchErr, "t-2")
	g.now = g.now.Add(61 * time.Minute)
	if rep := g.pass(cfg); len(rep.Started) != 1 {
		t.Fatalf("retry after backoff started %+v", rep.Started)
	}
	if st, _ := loadIntakeState(); st.Tasks["t-2"].Failures != 0 {
		t.Fatalf("failure count kept after a success: %+v", st.Tasks["t-2"])
	}
}

// A task that changed since the listing is checked again before it starts.
func TestIntakeRereadsTaskBeforeStarting(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, selectedRule())
	listed := intakeTask("t-1", LabelNext)
	now := listed
	now.Assignee = "someone"
	f.tasks = []Task{now}
	rep, err := runIntakePass(cfg, f.env(), []Task{listed}, f.agents, true, intakeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Started) != 0 || len(f.dispatched) != 0 {
		t.Fatalf("started %+v after the task was assigned", rep.Started)
	}
}

func TestIntakeTickHookRunsEveryInterval(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, selectedRule())
	cfg.Intake.Interval = "5m"
	cfg.Intake.MaxActive = 10
	intakeTickerEnv = func(Ticker) IntakeEnv { return f.env() }
	intakeLast.Store(0)
	t.Cleanup(func() {
		intakeTickerEnv = func(t Ticker) IntakeEnv { return liveIntakeEnv(t.cfg, t.herdr, t.tasks) }
		intakeLast.Store(0)
	})
	tick := func(at time.Time) {
		t.Helper()
		f.now = at
		if err := intakeTickHook(Ticker{cfg: cfg}, tickPass{Now: at, AllTasks: slices.Clone(f.tasks), Agents: f.agents, AgentsComplete: true}); err != nil {
			t.Fatal(err)
		}
	}
	f.tasks = []Task{intakeTask("t-1", LabelNext)}
	tick(intakeT0)
	if len(f.dispatched) != 1 {
		t.Fatalf("first tick dispatched %v", f.dispatched)
	}
	f.tasks = append(f.tasks, intakeTask("t-2", LabelNext))
	tick(intakeT0.Add(time.Minute))
	if len(f.dispatched) != 1 {
		t.Fatalf("a tick within the interval dispatched %v", f.dispatched)
	}
	// A restarted ticker (no in-memory gate) still honours the last pass.
	intakeLast.Store(0)
	tick(intakeT0.Add(2 * time.Minute))
	if len(f.dispatched) != 1 {
		t.Fatalf("a restarted ticker within the interval dispatched %v", f.dispatched)
	}
	tick(intakeT0.Add(6 * time.Minute))
	if len(f.dispatched) != 2 {
		t.Fatalf("the next interval dispatched %v", f.dispatched)
	}
	st, err := intakeStatusOf(cfg, f.now)
	if err != nil || st.LastPass == nil || len(st.LastPass.Started) != 1 || st.LastPass.Started[0].Task != "t-2" {
		t.Fatalf("status = %+v (err %v)", st, err)
	}
}

// The pass counts capacity from a fresh read, not the ticker's opening
// snapshot: a task a schedule created and dispatched earlier in the same
// pass is not in the snapshot, but its worker counts toward max_active.
func TestIntakeTickHookCountsCapacityFromAFreshRead(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, selectedRule())
	cfg.Intake.MaxActive = 1
	intakeTickerEnv = func(Ticker) IntakeEnv { return f.env() }
	intakeLast.Store(0)
	t.Cleanup(func() {
		intakeTickerEnv = func(t Ticker) IntakeEnv { return liveIntakeEnv(t.cfg, t.herdr, t.tasks) }
		intakeLast.Store(0)
	})
	f.tasks = []Task{intakeTask("t-1", LabelNext)}
	snapshot := tickPass{Now: intakeT0, AllTasks: slices.Clone(f.tasks), Agents: map[string]Agent{}, AgentsComplete: true}

	// What a schedule dispatch earlier in the pass leaves behind: a new
	// task, in progress, with a live worker.
	scheduled := intakeTask("sched-1")
	scheduled.Status = StatusInProgress
	f.tasks = append(f.tasks, scheduled)
	f.agents = map[string]Agent{agentName(scheduled.ID): {Name: agentName(scheduled.ID)}}
	if err := intakeTickHook(Ticker{cfg: cfg}, snapshot); err != nil {
		t.Fatal(err)
	}
	if len(f.dispatched) != 0 {
		t.Fatalf("intake started %v past max_active 1", f.dispatched)
	}
	st, err := intakeStatusOf(cfg, intakeT0)
	if err != nil || st.LastPass == nil || st.LastPass.Live != 1 || !strings.Contains(st.LastPass.Skipped, "at capacity") {
		t.Fatalf("status = %+v (err %v)", st, err)
	}

	// With no worker in the fresh read either, the next pass starts one.
	f.tasks = []Task{intakeTask("t-1", LabelNext)}
	f.agents = map[string]Agent{}
	next := intakeT0.Add(cfg.Intake.interval() + time.Minute)
	f.now = next
	snapshot.Now = next
	if err := intakeTickHook(Ticker{cfg: cfg}, snapshot); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.dispatched, []string{"t-1"}) {
		t.Fatalf("dispatched %v, want [t-1]", f.dispatched)
	}
}

// A failed fresh read, or an incomplete worker list, starts nothing.
func TestIntakeTickHookStartsNothingWithoutAFreshRead(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, selectedRule())
	f.tasks = []Task{intakeTask("t-1", LabelNext)}
	snapshot := tickPass{Now: intakeT0, AllTasks: slices.Clone(f.tasks), Agents: map[string]Agent{}, AgentsComplete: true}
	t.Cleanup(func() {
		intakeTickerEnv = func(t Ticker) IntakeEnv { return liveIntakeEnv(t.cfg, t.herdr, t.tasks) }
		intakeLast.Store(0)
	})

	intakeLast.Store(0)
	intakeTickerEnv = func(Ticker) IntakeEnv {
		env := f.env()
		env.agents = func() (map[string]Agent, bool, error) { return nil, false, errors.New("herdr down") }
		return env
	}
	if err := intakeTickHook(Ticker{cfg: cfg}, snapshot); err == nil || !strings.Contains(err.Error(), "herdr down") {
		t.Fatalf("failed read: %v", err)
	}

	intakeLast.Store(0)
	f.complete = false
	intakeTickerEnv = func(Ticker) IntakeEnv { return f.env() }
	if err := intakeTickHook(Ticker{cfg: cfg}, snapshot); err != nil {
		t.Fatal(err)
	}
	if len(f.dispatched) != 0 {
		t.Fatalf("started %v without a fresh, complete read", f.dispatched)
	}
}

func TestIntakeRunAndStatusCommands(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, selectedRule())
	f.tasks = []Task{intakeTask("t-1", LabelNext)}
	var out bytes.Buffer
	if err := intakeCmd(cfg, f.env(), []string{"run", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var rep IntakeReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if len(rep.Started) != 1 || rep.Started[0].Task != "t-1" || rep.Started[0].Rule != "selected" {
		t.Fatalf("run = %+v", rep)
	}
	out.Reset()
	if err := intakeCmd(cfg, f.env(), []string{"status", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var st IntakeStatus
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !st.Enabled || st.LastPass == nil || len(st.LastPass.Started) != 1 || len(st.Backoff) != 0 {
		t.Fatalf("status = %+v", st)
	}
	out.Reset()
	if err := intakeCmd(cfg, f.env(), []string{"status"}, &out); err != nil || !strings.Contains(out.String(), "started t-1 by rule selected (L7 C3)") {
		t.Fatalf("status text = %q (err %v)", out.String(), err)
	}
	if err := intakeCmd(cfg, f.env(), []string{"bogus"}, &out); err == nil {
		t.Fatal("intake bogus succeeded")
	}
}

func TestIntakeCorruptStateFailsClosed(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, selectedRule())
	f.tasks = []Task{intakeTask("t-1", LabelNext)}
	if err := os.WriteFile(intakeStatePath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runIntakePass(cfg, f.env(), f.tasks, f.agents, true, intakeOpts{}); err == nil {
		t.Fatal("pass ran over a corrupt intake.json")
	}
	if len(f.dispatched) != 0 {
		t.Fatalf("dispatched %v", f.dispatched)
	}
}

// max_active counts tasks whose worker is working, not every task with a
// worker (issue #433).
func TestIntakeMaxActiveCountsWorkingWorkers(t *testing.T) {
	busy := func(f *fakeIntake, id, status string) Task {
		b := intakeTask(id)
		b.Status = StatusInProgress
		f.agents[agentName(id)] = Agent{Name: agentName(id), Status: status}
		return b
	}

	t.Run("workers at rest leave room", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Intake.MaxActive = 2
		f.tasks = []Task{busy(f, "idle-1", "idle"), busy(f, "idle-2", "idle"), busy(f, "done-1", "done"), busy(f, "blocked-1", "blocked"), intakeTask("t-1", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 1 || rep.Started[0].Task != "t-1" || rep.Live != 0 || rep.Skipped != "" {
			t.Fatalf("pass = %+v, want t-1 started with none working", rep)
		}
	})

	t.Run("two working workers fill max_active 2", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Intake.MaxActive = 2
		f.tasks = []Task{busy(f, "w-1", "working"), busy(f, "w-2", "working"), busy(f, "idle-1", "idle"), intakeTask("t-1", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 0 || rep.Live != 2 || !strings.Contains(rep.Skipped, "2 of max_active 2 tasks have a working worker") {
			t.Fatalf("pass = %+v, want nothing at capacity", rep)
		}
		st, err := intakeStatusOf(cfg, f.now)
		if err != nil || st.LastPass == nil || st.LastPass.Live != 2 || st.LastPass.MaxActive != 2 || !strings.Contains(st.LastPass.Skipped, "max_active") {
			t.Fatalf("status = %+v (err %v)", st, err)
		}
	})

	t.Run("one working worker leaves room for one", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Intake.MaxActive, cfg.Intake.PerPass = 2, 5
		f.tasks = []Task{busy(f, "w-1", "working"), busy(f, "idle-1", "idle"), intakeTask("t-1", LabelNext), intakeTask("t-2", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 1 || rep.Live != 1 {
			t.Fatalf("pass = %+v, want one start", rep)
		}
	})

	t.Run("a starting-up worker counts as working", func(t *testing.T) {
		for _, status := range []string{"starting", "unknown", ""} {
			f := newFakeIntake(t)
			cfg := intakeConfig(t, 7, selectedRule())
			cfg.Intake.MaxActive = 1
			f.tasks = []Task{busy(f, "s-1", status), intakeTask("t-1", LabelNext)}
			if rep := f.pass(cfg); len(rep.Started) != 0 || rep.Live != 1 {
				t.Fatalf("status %q: pass = %+v, want the starting worker counted", status, rep)
			}
		}
		// A task the last pass started is working on the next one.
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Intake.MaxActive = 1
		f.tasks = []Task{intakeTask("t-1", LabelNext), intakeTask("t-2", LabelNext)}
		if rep := f.pass(cfg); len(rep.Started) != 1 {
			t.Fatalf("first pass = %+v", rep)
		}
		f.agents[agentName("t-1")] = Agent{Name: agentName("t-1"), Status: "starting"}
		if rep := f.pass(cfg); len(rep.Started) != 0 || rep.Live != 1 {
			t.Fatalf("second pass = %+v, want t-1 counted as working", rep)
		}
	})

	t.Run("dry run counts working workers", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Intake.MaxActive = 2
		f.tasks = []Task{busy(f, "idle-1", "idle"), busy(f, "idle-2", "idle"), intakeTask("t-1", LabelNext)}
		rep, err := intakeDryRun(cfg, f.env())
		if err != nil || rep.Live != 0 || rep.Skipped != "" || decisionFor(t, rep, "t-1").Outcome != intakeWouldStart {
			t.Fatalf("dry run = %+v (err %v)", rep, err)
		}
	})
}

// max_open caps the tasks intake started that are still open (issue #433).
func TestIntakeMaxOpen(t *testing.T) {
	started := func(id string) Task {
		b := intakeTask(id, intakeAutoLabel, intakeRuleLabel+"selected")
		b.Status, b.Assignee = StatusInProgress, "claude"
		return b
	}

	t.Run("at max_open starts nothing whatever the working count", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Intake.MaxActive, cfg.Intake.MaxOpen = 10, 3
		closed := started("c-1")
		closed.Status = StatusClosed
		f.tasks = []Task{started("o-1"), started("o-2"), started("o-3"), closed, intakeTask("t-1", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 0 || rep.Live != 0 || rep.Open != 3 || !strings.Contains(rep.Skipped, "3 of max_open 3 tasks intake started are still open") || strings.Contains(rep.Skipped, "max_active") {
			t.Fatalf("pass = %+v, want nothing at max_open", rep)
		}
		st, err := intakeStatusOf(cfg, f.now)
		if err != nil || st.LastPass == nil || st.LastPass.Open != 3 || st.LastPass.MaxOpen != 3 || st.MaxOpen != 3 {
			t.Fatalf("status = %+v (err %v)", st, err)
		}
		dry, err := intakeDryRun(cfg, f.env())
		if err != nil || dry.Open != 3 || !strings.Contains(dry.Skipped, "max_open") || decisionFor(t, dry, "t-1").Outcome != intakeEligible {
			t.Fatalf("dry run = %+v (err %v)", dry, err)
		}
	})

	t.Run("never starts past max_open within a pass", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Intake.MaxActive, cfg.Intake.MaxOpen, cfg.Intake.PerPass = 10, 3, 5
		f.tasks = []Task{started("o-1"), intakeTask("t-1", LabelNext), intakeTask("t-2", LabelNext), intakeTask("t-3", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 2 {
			t.Fatalf("started %+v, want 2 (max_open 3 with 1 open)", rep.Started)
		}
		dry, err := intakeDryRun(cfg, f.env())
		if err != nil || dry.Open != 3 || !strings.Contains(dry.Skipped, "max_open") {
			t.Fatalf("dry run after = %+v (err %v)", dry, err)
		}
	})

	t.Run("unset is no limit", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Intake.MaxActive = 10
		f.tasks = []Task{started("o-1"), started("o-2"), started("o-3"), started("o-4"), intakeTask("t-1", LabelNext)}
		if rep := f.pass(cfg); len(rep.Started) != 1 || rep.Open != 4 {
			t.Fatalf("pass = %+v", rep)
		}
	})

	t.Run("both limits hit name both", func(t *testing.T) {
		f := newFakeIntake(t)
		cfg := intakeConfig(t, 7, selectedRule())
		cfg.Intake.MaxActive, cfg.Intake.MaxOpen = 1, 1
		f.agents[agentName("o-1")] = Agent{Name: agentName("o-1"), Status: "working"}
		f.tasks = []Task{started("o-1"), intakeTask("t-1", LabelNext)}
		rep := f.pass(cfg)
		if len(rep.Started) != 0 || !strings.Contains(rep.Skipped, "max_active 1") || !strings.Contains(rep.Skipped, "max_open 1") {
			t.Fatalf("pass = %+v", rep)
		}
	})
}

// The dry run, the pass and `intake status` print both counts.
func TestIntakeReportsBothCounts(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, selectedRule())
	cfg.Intake.MaxActive, cfg.Intake.MaxOpen = 3, 2
	w := intakeTask("w-1", intakeAutoLabel)
	w.Status = StatusInProgress
	f.agents[agentName("w-1")] = Agent{Name: agentName("w-1"), Status: "working"}
	f.tasks = []Task{w, intakeTask("t-1", LabelNext)}

	var out bytes.Buffer
	if err := intakeCmd(cfg, f.env(), nil, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "1 of max_active 3 tasks have a working worker; 1 of max_open 2 intake starts open") {
		t.Fatalf("dry run text = %q", out.String())
	}
	out.Reset()
	if err := intakeCmd(cfg, f.env(), []string{"--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var rep IntakeReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep.Live != 1 || rep.MaxActive != 3 || rep.Open != 1 || rep.MaxOpen != 2 {
		t.Fatalf("dry run json = %+v (err %v)\n%s", rep, err, out.String())
	}
	out.Reset()
	if err := intakeCmd(cfg, f.env(), []string{"run"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "of max_open 2") || !strings.Contains(out.String(), "started t-1") {
		t.Fatalf("run text = %q", out.String())
	}
	out.Reset()
	if err := intakeCmd(cfg, f.env(), []string{"status"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "1 of max_active 3 tasks had a working worker; 1 of max_open 2 intake starts open") {
		t.Fatalf("status text = %q", out.String())
	}

	cfg.Intake.MaxOpen = 0
	out.Reset()
	if err := intakeCmd(cfg, f.env(), nil, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "2 intake starts open (no max_open)") {
		t.Fatalf("dry run text without max_open = %q", out.String())
	}
}

// An intake.json written before max_open still loads and still runs.
func TestIntakeOldStateFileLoads(t *testing.T) {
	f := newFakeIntake(t)
	cfg := intakeConfig(t, 7, selectedRule())
	old := `{
  "version": 1,
  "last_pass": {
    "at": "2026-06-15T11:00:00Z",
    "live": 4,
    "skipped": "at capacity: 4 of max_active 4 tasks have a live worker"
  },
  "tasks": {
    "t-9": {"failures": 1, "last_failure": "2026-06-15T11:30:00Z", "last_error": "boom", "retry_at": "2026-06-15T12:30:00Z"}
  }
}
`
	if err := os.WriteFile(intakeStatePath(), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := intakeStatusOf(cfg, f.now)
	if err != nil || st.LastPass == nil || st.LastPass.Live != 4 || st.LastPass.MaxActive != 0 || len(st.Backoff) != 1 {
		t.Fatalf("status = %+v (err %v)", st, err)
	}
	var out bytes.Buffer
	if err := intakeCmd(cfg, f.env(), []string{"status"}, &out); err != nil || !strings.Contains(out.String(), "4 of max_active 4 tasks had a working worker") {
		t.Fatalf("status text = %q (err %v)", out.String(), err)
	}
	f.tasks = []Task{intakeTask("t-1", LabelNext)}
	if rep := f.pass(cfg); len(rep.Started) != 1 {
		t.Fatalf("pass over an old intake.json = %+v", rep)
	}
}
