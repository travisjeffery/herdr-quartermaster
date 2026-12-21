package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

type sentNotice struct {
	task, text, key, kind string
	notAfter              time.Time
}

// invalidationFixture is one task with a live worker, a config the test can
// edit, a clock, and a recording sender.
type invalidationFixture struct {
	t       *testing.T
	cfg     Config
	cfgErr  error
	task    Task
	agent   *Agent
	now     time.Time
	sent    []sentNotice
	sendErr error
}

func newInvalidationFixture(t *testing.T) *invalidationFixture {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Repo = "/repos/app"
	cfg.Repos = map[string]string{"app": "/repos/app"}
	cfg.Profiles = ProfilesConfig{Groups: map[string]ProfileGroup{
		"own": {Repos: []string{"app"}, Text: "Merge it yourself once review passes."},
	}}
	return &invalidationFixture{
		t: t, cfg: cfg,
		task: Task{
			ID: "b-1", Title: "Build the thing", Status: StatusInProgress,
			Labels:      []string{"repo:app"},
			Description: "Build it well.\n\n## Acceptance\n- tests pass\n- docs updated\n",
		},
		agent: &Agent{Name: "b-1", Kind: "pi", Status: "working", PaneID: "w1:p1", Host: localHost},
		now:   time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
	}
}

func (f *invalidationFixture) env() invalidationEnv {
	return invalidationEnv{
		loadCfg: func() (Config, error) { return f.cfg, f.cfgErr },
		show: func(id string) (Task, error) {
			if id == f.task.ID {
				return f.task, nil
			}
			return Task{}, fmt.Errorf("%w: %s", errTaskNotFound, id)
		},
		send: func(task, text, key, kind string, notAfter time.Time) (string, error) {
			if f.sendErr != nil {
				return "", f.sendErr
			}
			f.sent = append(f.sent, sentNotice{task, text, key, kind, notAfter})
			return fmt.Sprintf("msg-%012d", len(f.sent)), nil
		},
		logf: f.t.Logf,
	}
}

// pass runs one ticker pass at the fixture's clock, with the worker live
// unless the test took it away.
func (f *invalidationFixture) pass() {
	f.t.Helper()
	th := Thread{Task: Task{ID: f.task.ID, Status: f.task.Status}, Agent: f.agent}
	if err := invalidationPass(f.env(), tickPass{Now: f.now, Threads: []Thread{th}, AgentsComplete: true}); err != nil {
		f.t.Fatalf("pass at %s: %v", f.now.Format(time.RFC3339), err)
	}
}

func (f *invalidationFixture) advance(d time.Duration) { f.now = f.now.Add(d) }

// settle runs the pass that notices a change and the one past its debounce.
func (f *invalidationFixture) settle() {
	f.pass()
	f.advance(invalidationDebounce)
	f.pass()
}

func TestInvalidationBaselineAndAcceptanceEdit(t *testing.T) {
	f := newInvalidationFixture(t)
	f.pass()
	f.advance(time.Hour)
	f.pass()
	if len(f.sent) != 0 {
		t.Fatalf("a baseline or an unchanged task sent %v", f.sent)
	}
	f.task.Description = "Build it well.\n\n## Acceptance\n- tests pass\n- docs updated\n- the migration is reversible\n"
	f.pass()
	if len(f.sent) != 0 {
		t.Fatal("the notice didn't wait out the debounce")
	}
	f.advance(invalidationDebounce - time.Second)
	f.pass()
	if len(f.sent) != 0 {
		t.Fatal("the notice went out early")
	}
	f.advance(time.Second)
	f.pass()
	if len(f.sent) != 1 {
		t.Fatalf("notices = %v", f.sent)
	}
	n := f.sent[0]
	if !strings.Contains(n.text, "Your task b-1 changed while you're working on it: its acceptance criteria.") ||
		!strings.Contains(n.text, "quartermaster show b-1") {
		t.Fatalf("notice = %q", n.text)
	}
	// Notice, not a copy: neither the new criterion nor the old text rides along.
	for _, leaked := range []string{"reversible", "Build it well", "tests pass"} {
		if strings.Contains(n.text, leaked) {
			t.Fatalf("the notice copies task text (%q): %q", leaked, n.text)
		}
	}
	if strings.Contains(n.text, "its description") {
		t.Fatal("an acceptance-only edit also read as a description edit")
	}
	// Told once: the same text is the new baseline.
	f.advance(time.Hour)
	f.pass()
	if len(f.sent) != 1 {
		t.Fatalf("told the worker again: %v", f.sent)
	}
}

func TestInvalidationNamesWhatChanged(t *testing.T) {
	f := newInvalidationFixture(t)
	f.pass()
	f.task.Title = "Build the other thing"
	f.task.Description = "Build it differently.\n\n## Acceptance\n- tests pass\n"
	f.settle()
	if len(f.sent) != 1 || !strings.Contains(f.sent[0].text,
		"its title, its description and its acceptance criteria.") {
		t.Fatalf("notices = %+v", f.sent)
	}
}

// A profile edit is invisible in the task, and in the ticker's own config,
// which hot-reloads only its worker backend. The pass reads the config
// fresh, so it sees the edit anyway.
func TestInvalidationProfileEdit(t *testing.T) {
	f := newInvalidationFixture(t)
	f.pass()
	g := f.cfg.Profiles.Groups["own"]
	g.Text = "Stop at the pull request from here on."
	f.cfg.Profiles.Groups["own"] = g
	f.settle()
	if len(f.sent) != 1 {
		t.Fatalf("notices = %v", f.sent)
	}
	n := f.sent[0].text
	if !strings.Contains(n, "the repository profile it resolves to") ||
		!strings.Contains(n, "quartermaster profile b-1") || !strings.Contains(n, `now "own"`) ||
		strings.Contains(n, "Stop at the pull request") {
		t.Fatalf("notice = %q", n)
	}
	// Moving the repo to another profile is a change too, even when the
	// paragraph it lands on says the same thing.
	f.cfg.Profiles.Groups = map[string]ProfileGroup{
		"careful": {Repos: []string{"app"}, Text: "Stop at the pull request from here on."},
	}
	f.settle()
	if len(f.sent) != 2 || !strings.Contains(f.sent[1].text, `now "careful"`) {
		t.Fatalf("notices = %+v", f.sent)
	}
}

// Repeated edits coalesce into one notice comparing what the worker knows
// with what is true now, and edits that never stop still produce one.
func TestInvalidationCoalescesRepeatedEdits(t *testing.T) {
	f := newInvalidationFixture(t)
	f.pass()
	for i := range 5 {
		f.task.Description = fmt.Sprintf("Draft %d.\n\n## Acceptance\n- tests pass\n- docs updated\n", i)
		f.pass()
		f.advance(20 * time.Second) // inside the debounce every time
	}
	if len(f.sent) != 0 {
		t.Fatalf("sent during the edits: %v", f.sent)
	}
	f.advance(invalidationDebounce)
	f.pass()
	if len(f.sent) != 1 {
		t.Fatalf("five edits produced %d notices", len(f.sent))
	}

	// An operator who keeps editing past the cap doesn't starve the worker.
	start := f.now
	for i := 0; f.now.Sub(start) < invalidationMaxWait; i++ {
		f.task.Description = fmt.Sprintf("Still drafting %d.\n\n## Acceptance\n- tests pass\n", i)
		f.pass()
		f.advance(30 * time.Second)
	}
	f.pass()
	if len(f.sent) != 2 {
		t.Fatalf("edits past the cap produced %d notices in all", len(f.sent))
	}
}

func TestInvalidationNoLiveWorkerGetsNothing(t *testing.T) {
	f := newInvalidationFixture(t)
	f.agent = nil
	f.pass()
	f.task.Description = "Changed with nobody on it.\n\n## Acceptance\n- other\n"
	f.settle()
	f.advance(time.Hour)
	f.pass()
	if len(f.sent) != 0 {
		t.Fatalf("told nobody: %v", f.sent)
	}
	if st, _ := loadInvalidationState(); len(st.Tasks) != 0 {
		t.Fatalf("kept state for a task with no worker: %+v", st)
	}
	// The worker that eventually starts reads the current text at dispatch,
	// so the edits it missed aren't news.
	f.agent = &Agent{Name: "b-1", Kind: "pi", Status: "working", PaneID: "w1:p1", Host: localHost}
	f.settle()
	if len(f.sent) != 0 {
		t.Fatalf("a fresh worker got a stale notice: %v", f.sent)
	}
}

// A replacement session read the current text itself, and a partial agent
// list doesn't prune the state of a worker it simply didn't see.
func TestInvalidationWorkerIdentity(t *testing.T) {
	f := newInvalidationFixture(t)
	f.pass()
	f.task.Description = "Changed.\n\n## Acceptance\n- other\n"
	f.pass()                 // pending, inside the debounce
	f.agent.PaneID = "w1:p9" // a shift replaced the session
	f.settle()
	if len(f.sent) != 0 {
		t.Fatalf("the replacement got the old worker's notice: %v", f.sent)
	}

	th := Thread{Task: Task{ID: "b-1", Status: StatusInProgress}}
	if err := invalidationPass(f.env(), tickPass{Now: f.now, Threads: []Thread{th}, AgentsComplete: false}); err != nil {
		t.Fatal(err)
	}
	if st, _ := loadInvalidationState(); len(st.Tasks) != 1 {
		t.Fatalf("a partial agent list pruned state: %+v", st)
	}
}

// A needs_me worker is waiting on an answer; the notice waits with it and
// goes out once the task is working again.
func TestInvalidationWaitsForInProgress(t *testing.T) {
	f := newInvalidationFixture(t)
	f.pass()
	f.task.Status = StatusNeedsMe
	f.task.Description = "Changed.\n\n## Acceptance\n- other\n"
	f.settle()
	f.advance(time.Hour)
	f.pass()
	if len(f.sent) != 0 {
		t.Fatalf("a needs_me worker got a notice: %v", f.sent)
	}
	f.task.Status = StatusInProgress
	f.pass()
	if len(f.sent) != 1 {
		t.Fatalf("the pending notice didn't go out: %v", f.sent)
	}
}

// An unreadable config skips the pass rather than treating every profile
// as changed, and a failed send keeps the pending change for the next pass
// under the same key.
func TestInvalidationFailuresKeepState(t *testing.T) {
	f := newInvalidationFixture(t)
	f.pass()
	f.cfgErr = errors.New("toml: line 3")
	th := Thread{Task: Task{ID: "b-1", Status: StatusInProgress}, Agent: f.agent}
	if err := invalidationPass(f.env(), tickPass{Now: f.now, Threads: []Thread{th}, AgentsComplete: true}); err == nil {
		t.Fatal("an unreadable config passed quietly")
	}
	f.cfgErr = nil
	f.task.Description = "Changed.\n\n## Acceptance\n- other\n"
	f.sendErr = errors.New("store down")
	f.pass()
	f.advance(invalidationDebounce)
	if err := invalidationPass(f.env(), tickPass{Now: f.now, Threads: []Thread{th}, AgentsComplete: true}); err == nil {
		t.Fatal("a failed send passed quietly")
	}
	f.sendErr = nil
	f.advance(15 * time.Second)
	f.pass()
	if len(f.sent) != 1 {
		t.Fatalf("the retry didn't send: %v", f.sent)
	}
	// The key and deadline are bound to the transition, not to the attempt.
	if !strings.HasPrefix(f.sent[0].key, "invalidation-") || !qmpKeyRE.MatchString(f.sent[0].key) {
		t.Fatalf("key = %q", f.sent[0].key)
	}
	if want := f.now.Add(-invalidationDebounce - 15*time.Second).Add(invalidationNotAfter); !f.sent[0].notAfter.Equal(want) {
		t.Fatalf("notAfter = %s, want %s", f.sent[0].notAfter, want)
	}
	// A corrupt state file re-baselines instead of failing every tick.
	if err := os.WriteFile(invalidationPath(), []byte("{nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if len(f.sent) != 1 {
		t.Fatalf("a corrupt state file sent a notice: %v", f.sent)
	}
}

// End to end through the ordinary queue: a running pi turn is steered with
// the notice at its next tool-call boundary, breaker check and note
// included, and a busy pane worker gets it held until it comes to rest.
func TestInvalidationNoticeSteersRunningPiWorker(t *testing.T) {
	f := newMsgFixture(t)
	f.piWorker("working")
	h := startHarness(t, "b-1") // its state directory is the store's from here
	h.send("idle false")
	h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && !v })
	f.task = Task{ID: "b-1", Title: "Build", Status: StatusInProgress,
		Description: "Build it.\n\n## Acceptance\n- tests pass\n"}
	cfg := defaultConfig()
	env := invalidationEnv{
		loadCfg: func() (Config, error) { return cfg, nil },
		show:    f.env.show,
		send:    invalidationSender(f.env),
		logf:    t.Logf,
	}
	now := f.now
	pass := func() {
		t.Helper()
		th := Thread{Task: Task{ID: "b-1", Status: StatusInProgress},
			Agent: &Agent{Name: "b-1", Kind: "pi", Status: "working", PaneID: "w1:p1", Host: localHost}}
		if err := invalidationPass(env, tickPass{Now: now, Threads: []Thread{th}, AgentsComplete: true}); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	f.task.Description = "Build it.\n\n## Acceptance\n- tests pass\n- the migration is reversible\n"
	pass()
	now = now.Add(invalidationDebounce)
	f.now = now
	pass()
	got, _ := h.next(func(m map[string]any) bool { return m["user"] != nil })
	if got["deliverAs"] != "steer" {
		t.Fatalf("pi got it as %v, not a steer", got["deliverAs"])
	}
	text := got["user"].(string)
	if !strings.Contains(text, "its acceptance criteria") || !strings.Contains(text, "quartermaster show b-1") ||
		strings.Contains(text, "reversible") {
		t.Fatalf("pi got %q", text)
	}
	if m := f.only(); m.State != messageDelivered || m.Transport != messageViaSocketSteer {
		t.Fatalf("record = %+v", m)
	}
	if len(f.checks) != 1 || f.checks[0] != "b-1 steer ticker" || len(f.notes) != 1 {
		t.Fatalf("checks %q, notes %q", f.checks, f.notes)
	}
}

func TestInvalidationNoticeHeldForBusyPane(t *testing.T) {
	f := newMsgFixture(t)
	f.agents["b-1"] = &Agent{Name: "b-1", Kind: "claude", PaneID: "w1:p1", Status: "working"}
	f.task = Task{ID: "b-1", Title: "Build", Status: StatusInProgress,
		Description: "Build it.\n\n## Acceptance\n- tests pass\n"}
	cfg := defaultConfig()
	env := invalidationEnv{
		loadCfg: func() (Config, error) { return cfg, nil },
		show:    f.env.show,
		send:    invalidationSender(f.env),
		logf:    t.Logf,
	}
	now := f.now
	pass := func(status string) {
		t.Helper()
		th := Thread{Task: Task{ID: "b-1", Status: StatusInProgress},
			Agent: &Agent{Name: "b-1", Kind: "claude", Status: status, PaneID: "w1:p1", Host: localHost}}
		if err := invalidationPass(env, tickPass{Now: now, Threads: []Thread{th}, AgentsComplete: true}); err != nil {
			t.Fatal(err)
		}
	}
	pass("working")
	f.task.Description = "Build it differently.\n\n## Acceptance\n- tests pass\n"
	pass("working")
	now = now.Add(invalidationDebounce)
	f.now = now
	pass("working")
	if m := f.only(); m.State != messageQueued {
		t.Fatalf("a busy pane worker wasn't held: %+v", m)
	}
	if len(f.typed) != 0 {
		t.Fatalf("typed into a busy pane: %q", f.typed)
	}
	// At rest, the ticker's message pass delivers it.
	f.agents["b-1"].Status = "idle"
	f.now = f.now.Add(10 * time.Minute)
	f.tick()
	if m := f.only(); m.State != messageDelivered || m.Transport != messageViaPane {
		t.Fatalf("record = %+v", m)
	}
	if len(f.typed) != 1 || !strings.Contains(f.typed[0], "its description") {
		t.Fatalf("typed = %q", f.typed)
	}
}

// The same transition can honestly happen twice. The idempotency key names
// the change, not only the fingerprints, or the second notice would meet
// the first one's key record with a different not-after and conflict on
// every tick instead of reaching the worker.
func TestInvalidationRepeatedTransitionGetsItsOwnKey(t *testing.T) {
	f := newInvalidationFixture(t)
	f.pass()
	original := f.task.Description
	edited := "Build it well.\n\n## Acceptance\n- tests pass\n- docs updated\n- the migration is reversible\n"
	f.task.Description = edited
	f.settle()
	f.advance(time.Hour)
	f.task.Description = original
	f.settle()
	f.advance(time.Hour)
	f.task.Description = edited
	f.settle()
	if len(f.sent) != 3 {
		t.Fatalf("notices = %v", f.sent)
	}
	if f.sent[0].key == f.sent[2].key {
		t.Fatalf("the repeated transition reused key %s with not-afters %s and %s",
			f.sent[0].key, f.sent[0].notAfter, f.sent[2].notAfter)
	}
	// A line before the first bullet is neither a parsed criterion nor
	// description outside the section; editing it still counts.
	f.advance(time.Hour)
	f.task.Description = strings.Replace(edited, "## Acceptance\n", "## Acceptance\nAll of these, on the real store:\n", 1)
	f.settle()
	if len(f.sent) != 4 || !strings.Contains(f.sent[3].text, "its acceptance criteria") {
		t.Fatalf("a preamble edit inside the acceptance section sent %v", f.sent[3:])
	}
}

// A change that waits needs_me past its whole notice window must still go
// out when the task works again, not fail on an expired not-after forever.
func TestInvalidationLongWaitStillDelivers(t *testing.T) {
	f := newInvalidationFixture(t)
	f.pass()
	f.task.Status = StatusNeedsMe
	f.task.Description = "Build it well.\n\n## Acceptance\n- tests pass\n- the migration is reversible\n"
	f.pass()
	f.advance(invalidationNotAfter + time.Hour)
	f.task.Status = StatusInProgress
	f.pass()
	if len(f.sent) != 1 {
		t.Fatalf("notices = %v", f.sent)
	}
	if !f.sent[0].notAfter.After(f.now) {
		t.Fatalf("not-after %s is not after %s", f.sent[0].notAfter, f.now)
	}
}
