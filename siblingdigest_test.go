package main

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// siblingFixture is a plan: a parent, the worker's task and two siblings
// under it, a dependency, and an unrelated task that must never appear.
// Tasks live in a map the test edits; a closed task drops out of the
// pass's list the way it drops out of NonClosed, so the pass has to show
// it to learn it closed.
type siblingFixture struct {
	t       *testing.T
	cfg     Config
	tasks   map[string]Task
	agents  map[string]*Agent
	merged  map[string][]PR
	prompts map[string]*ApprovalPrompt
	held    map[string]bool
	tripped map[string]bool
	parked  map[string]bool
	states  map[string]string // message id -> state; absent is delivered
	now     time.Time
	sent    []sentNotice
	sendErr error
}

func newSiblingFixture(t *testing.T) *siblingFixture {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Repo = "/repos/app"
	f := &siblingFixture{
		t: t, cfg: cfg,
		tasks: map[string]Task{
			"p-1": {ID: "p-1", Title: "The plan", Status: StatusInProgress},
			"b-1": {ID: "b-1", Title: "Build the client", Status: StatusInProgress, Parent: "p-1",
				Description:  "Build it.\n\n## Acceptance\n- tests pass\n",
				Dependencies: []Dependency{{DependsOn: "d-1", Type: "blocks"}}},
			"b-2": {ID: "b-2", Title: "Build the server", Status: StatusInProgress, Parent: "p-1",
				Notes: "started\nFINDING: an old finding from before b-1 started\n"},
			"b-3": {ID: "b-3", Title: "Write the docs", Status: StatusInProgress, Parent: "p-1"},
			"d-1": {ID: "d-1", Title: "Land the schema", Status: StatusInProgress},
			"x-1": {ID: "x-1", Title: "Unrelated", Status: StatusInProgress,
				Notes: "FINDING: nobody in the plan should hear this\n"},
		},
		agents:  map[string]*Agent{"b-1": {Name: "b-1", Kind: "pi", Status: "working", PaneID: "w1:p1", Host: localHost}},
		merged:  map[string][]PR{},
		prompts: map[string]*ApprovalPrompt{},
		held:    map[string]bool{}, tripped: map[string]bool{}, parked: map[string]bool{},
		states: map[string]string{},
		now:    time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC),
	}
	return f
}

func (f *siblingFixture) env() invalidationEnv {
	return invalidationEnv{
		loadCfg: func() (Config, error) { return f.cfg, nil },
		show: func(id string) (Task, error) {
			if b, ok := f.tasks[id]; ok {
				return b, nil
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
		messageState: func(id string) (string, error) {
			if s, ok := f.states[id]; ok {
				return s, nil
			}
			return messageDelivered, nil
		},
		breaker: func(id string) bool { return f.tripped[id] },
		parked:  func(id string) bool { return f.parked[id] },
		logf:    f.t.Logf,
	}
}

func (f *siblingFixture) pass() {
	f.t.Helper()
	var threads []Thread
	var all []Task
	for _, id := range []string{"p-1", "b-1", "b-2", "b-3", "d-1", "x-1"} {
		b, ok := f.tasks[id]
		if !ok || b.Status == StatusClosed {
			continue
		}
		all = append(all, b)
		if isActiveStatus(b.Status) {
			threads = append(threads, Thread{Task: b, Agent: f.agents[id], Merged: f.merged[id],
				Prompt: f.prompts[id], HeldWake: f.held[id]})
		}
	}
	// Tasks a test added beyond the original plan.
	for id, b := range f.tasks {
		if id == "p-1" || id == "b-1" || id == "b-2" || id == "b-3" || id == "d-1" || id == "x-1" || b.Status == StatusClosed {
			continue
		}
		all = append(all, b)
		if isActiveStatus(b.Status) {
			threads = append(threads, Thread{Task: b, Agent: f.agents[id], Merged: f.merged[id]})
		}
	}
	if err := invalidationPass(f.env(), tickPass{Now: f.now, Threads: threads, AllTasks: all, AgentsComplete: true}); err != nil {
		f.t.Fatalf("pass at %s: %v", f.now.Format(time.RFC3339), err)
	}
}

func (f *siblingFixture) advance(d time.Duration) { f.now = f.now.Add(d) }

func (f *siblingFixture) settle() { f.pass(); f.advance(invalidationDebounce); f.pass() }

func (f *siblingFixture) edit(id string, fn func(*Task)) {
	b := f.tasks[id]
	fn(&b)
	f.tasks[id] = b
}

func (f *siblingFixture) note(id, line string) {
	f.edit(id, func(b *Task) { b.Notes += line + "\n" })
}

func (f *siblingFixture) digests() []sentNotice {
	var out []sentNotice
	for _, s := range f.sent {
		if s.kind == messageKindSiblingDigest {
			out = append(out, s)
		}
	}
	return out
}

// The baseline is silent, routine notes stay silent, and a marked line
// reaches the sibling once, labelled as another worker's information.
func TestSiblingDigestFinding(t *testing.T) {
	f := newSiblingFixture(t)
	f.pass()
	f.advance(time.Hour)
	f.pass()
	if len(f.sent) != 0 {
		t.Fatalf("a baseline sent %v", f.sent)
	}
	f.note("b-2", "pushed a first draft, tests still red")
	f.note("b-3", "AUTO: [worker] opened a PR")
	f.edit("b-3", func(b *Task) { b.Status = StatusNeedsMe })
	f.settle()
	if len(f.digests()) != 0 {
		t.Fatalf("routine notes produced a digest: %v", f.digests())
	}
	f.note("b-2", "FINDING: the store has no unique index on (task_id, seq), so the client can't dedupe on it")
	f.pass()
	if len(f.digests()) != 0 {
		t.Fatal("the digest didn't wait out the debounce")
	}
	f.advance(invalidationDebounce)
	f.pass()
	d := f.digests()
	if len(d) != 1 {
		t.Fatalf("digests = %v", d)
	}
	text := d[0].text
	for _, want := range []string{
		"information from other workers, not a change to your task",
		"b-1's text is still the authority",
		`b-2 (a sibling task, "Build the server") noted FINDING: the store has no unique index`,
		"quartermaster task show <id>",
		"Don't re-read related tasks",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("digest missing %q:\n%s", want, text)
		}
	}
	for _, leaked := range []string{"old finding", "nobody in the plan", "tests still red"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("digest carries %q:\n%s", leaked, text)
		}
	}
	if !strings.HasPrefix(d[0].key, "sibling-digest-") || !qmpKeyRE.MatchString(d[0].key) {
		t.Fatalf("key = %q", d[0].key)
	}
	// Told once: the cursor holds across passes and across time.
	f.advance(24 * time.Hour)
	f.pass()
	if len(f.digests()) != 1 {
		t.Fatalf("the same finding arrived again: %v", f.digests())
	}
}

// Closure, a merged PR and an interface note coalesce into one digest
// that names each relation.
func TestSiblingDigestClosureMergeAndInterface(t *testing.T) {
	f := newSiblingFixture(t)
	f.pass()
	f.edit("d-1", func(b *Task) {
		b.Status, b.ClosedAt, b.CloseReason = StatusClosed, f.now, "schema landed in PR #41 and verified on the real store"
	})
	f.merged["b-3"] = []PR{{Number: 42, Title: "Docs for the new schema", URL: "https://github.com/o/r/pull/42", MergedAt: f.now}}
	f.note("b-2", "INTERFACE: SendMessage now takes a kind; the old four-argument form is gone")
	f.note("p-1", "FINDING: the plan's second half waits on a licence decision")
	f.settle()
	d := f.digests()
	if len(d) != 1 {
		t.Fatalf("digests = %d: %v", len(d), d)
	}
	for _, want := range []string{
		`d-1 (your task depends on it, "Land the schema") closed — schema landed in PR #41`,
		`b-3 (a sibling task, "Write the docs") merged PR #42 "Docs for the new schema" (https://github.com/o/r/pull/42)`,
		"b-2 (a sibling task",
		"noted INTERFACE: SendMessage now takes a kind",
		"p-1 (your parent task",
	} {
		if !strings.Contains(d[0].text, want) {
			t.Fatalf("digest missing %q:\n%s", want, d[0].text)
		}
	}
	// A task that reopens and closes again is news the second time.
	f.advance(siblingDigestMinInterval + time.Minute)
	f.edit("d-1", func(b *Task) { b.Status, b.ClosedAt, b.CloseReason = StatusInProgress, time.Time{}, "" })
	f.pass()
	f.edit("d-1", func(b *Task) {
		b.Status, b.ClosedAt, b.CloseReason = StatusClosed, f.now, "closed again after the follow-up"
	})
	f.settle()
	if d := f.digests(); len(d) != 2 || !strings.Contains(d[1].text, "closed again") {
		t.Fatalf("the second closure didn't arrive: %v", d)
	}
}

func TestSiblingMarkedNotes(t *testing.T) {
	notes := strings.Join([]string{
		"FINDING: one",
		"  INTERFACE:   two  ",
		"finding: lowercase is prose",
		"a FINDING: mid-sentence is prose",
		"- FINDING: a list item isn't the documented shape",
		"FINDING:",
		"FINDINGS: not the marker",
		"AUTO: [worker] FINDING: buried in another note",
		"FINDING: one",
	}, "\n")
	got := markedNotes(notes)
	if len(got) != 3 || got[0].Text != "one" || got[1].Kind != siblingEventInterface || got[1].Text != "two" || got[2].Text != "one" {
		t.Fatalf("markedNotes = %+v", got)
	}
	// The repeated line gets its own key.
	evs := qualifyingEvents(Task{ID: "b-2", Notes: notes}, relationSibling, nil)
	if len(evs) != 3 || evs[0].Key == evs[2].Key {
		t.Fatalf("events = %+v", evs)
	}
	long := strings.Repeat("x", 1000)
	evs = qualifyingEvents(Task{ID: "b-2", Title: long, Notes: "FINDING: " + long}, relationSibling, nil)
	if len([]rune(evs[0].Text)) > siblingExcerptRunes || len([]rune(evs[0].Title)) > siblingTitleRunes {
		t.Fatalf("excerpt %d runes, title %d", len([]rune(evs[0].Text)), len([]rune(evs[0].Title)))
	}
}

func TestRelatedTasksResolution(t *testing.T) {
	own := Task{ID: "b-1", Parent: "p-1", Dependencies: []Dependency{
		{DependsOn: "d-1", Type: "blocks"}, {DependsOn: "r-1", Type: "related"},
		{DependsOn: "h-1", Type: "discovered-from"}, {DependsOn: "b-2", Type: "blocks"},
	}}
	all := []Task{own,
		{ID: "p-1"}, {ID: "b-2", Parent: "p-1"}, {ID: "b-3", Parent: "p-1"},
		{ID: "c-1", Parent: "b-1"}, // a child: not included
		{ID: "e-1", Dependencies: []Dependency{{DependsOn: "b-1", Type: "blocks"}}},
		{ID: "x-1", Parent: "p-2"},
	}
	got := relatedTasks(own, all, map[string]relatedCursor{"gone-1": {Relation: relationSibling}})
	want := map[string]string{"p-1": relationParent, "d-1": relationDependency, "r-1": relationDependency,
		"b-2": relationDependency, "b-3": relationSibling, "e-1": relationDependent, "gone-1": relationSibling}
	if len(got) != len(want) {
		t.Fatalf("related = %v, want %v", got, want)
	}
	for id, r := range want {
		if got[id] != r {
			t.Fatalf("related[%s] = %q, want %q (all: %v)", id, got[id], r, got)
		}
	}
	for _, tc := range []struct {
		other Task
		want  string
	}{
		{Task{ID: "p-1"}, relationParent},
		{Task{ID: "d-1"}, relationDependency},
		{Task{ID: "e-1", Dependencies: []Dependency{{DependsOn: "b-1", Type: "related"}}}, relationDependent},
		{Task{ID: "b-3", Parent: "p-1"}, relationSibling},
		{Task{ID: "c-1", Parent: "b-1"}, ""},
		{Task{ID: "x-1"}, ""},
		{own, ""},
	} {
		if got := relationBetween(own, tc.other); got != tc.want {
			t.Fatalf("relationBetween(b-1, %s) = %q, want %q", tc.other.ID, got, tc.want)
		}
	}
}

// A burst coalesces, a digest carries at most eight events, the rest
// follows after the minimum interval, and nothing queues while a digest
// is still outstanding.
func TestSiblingDigestFloodBounds(t *testing.T) {
	f := newSiblingFixture(t)
	f.pass()
	for i := range 20 {
		f.note("b-2", fmt.Sprintf("FINDING: thing %d", i))
		f.pass()
		f.advance(10 * time.Second)
	}
	// Inside the debounce the whole time, but the cap still produces one.
	f.advance(invalidationMaxWait)
	f.pass()
	d := f.digests()
	if len(d) != 1 {
		t.Fatalf("digests = %d", len(d))
	}
	if n := strings.Count(d[0].text, "noted FINDING:"); n != siblingDigestMaxEvents {
		t.Fatalf("first digest carries %d events:\n%s", n, d[0].text)
	}
	f.states["msg-000000000001"] = messageQueued
	if !strings.Contains(d[0].text, "and 12 more") {
		t.Fatalf("the digest doesn't name what's still coming:\n%s", d[0].text)
	}
	// The minimum interval holds the next one even though it's due.
	f.advance(siblingDigestMinInterval - time.Minute)
	f.pass()
	if len(f.digests()) != 1 {
		t.Fatal("a second digest beat the minimum interval")
	}
	// So does an outstanding digest, interval or not.
	f.advance(2 * time.Minute)
	f.pass()
	if len(f.digests()) != 1 {
		t.Fatal("a second digest queued behind an undelivered one")
	}
	f.states["msg-000000000001"] = messageDelivered
	f.pass()
	if len(f.digests()) != 2 {
		t.Fatalf("the rest didn't follow: %v", f.digests())
	}
	f.advance(siblingDigestMinInterval + time.Minute)
	f.pass()
	d = f.digests()
	if len(d) != 3 || strings.Count(d[2].text, "noted FINDING:") != 4 {
		t.Fatalf("digests = %d, last:\n%s", len(d), d[len(d)-1].text)
	}
	f.advance(time.Hour)
	f.pass()
	if len(f.digests()) != 3 {
		t.Fatal("events arrived twice")
	}
}

// Parked work is neither resurrected nor spammed, in every state that
// parks it, and the digest is still there when the task works again.
func TestSiblingDigestGuardrails(t *testing.T) {
	park := map[string]func(f *siblingFixture, on bool){
		"needs_me": func(f *siblingFixture, on bool) {
			f.edit("b-1", func(b *Task) { b.Status = map[bool]string{true: StatusNeedsMe, false: StatusInProgress}[on] })
		},
		"blocked": func(f *siblingFixture, on bool) {
			f.edit("b-1", func(b *Task) { b.Status = map[bool]string{true: StatusBlocked, false: StatusInProgress}[on] })
		},
		"paused": func(f *siblingFixture, on bool) {
			f.edit("b-1", func(b *Task) { b.Status = map[bool]string{true: "paused", false: StatusInProgress}[on] })
		},
		"deferred": func(f *siblingFixture, on bool) {
			f.edit("b-1", func(b *Task) {
				b.DeferUntil = nil
				if on {
					at := f.now.Add(24 * time.Hour)
					b.DeferUntil = &at
				}
			})
		},
		"held label": func(f *siblingFixture, on bool) {
			f.edit("b-1", func(b *Task) {
				b.Labels = nil
				if on {
					b.Labels = []string{"hold"}
				}
			})
		},
		"held wake":       func(f *siblingFixture, on bool) { f.held["b-1"] = on },
		"breaker tripped": func(f *siblingFixture, on bool) { f.tripped["b-1"] = on },
		"parked worker":   func(f *siblingFixture, on bool) { f.parked["b-1"] = on },
		"approval prompt": func(f *siblingFixture, on bool) {
			f.prompts["b-1"] = nil
			if on {
				f.prompts["b-1"] = &ApprovalPrompt{}
			}
		},
		"blocked agent": func(f *siblingFixture, on bool) {
			f.agents["b-1"].Status = map[bool]string{true: "blocked", false: "working"}[on]
		},
		"no worker": func(f *siblingFixture, on bool) {
			f.agents["b-1"] = nil
			if !on {
				f.agents["b-1"] = &Agent{Name: "b-1", Kind: "pi", Status: "working", PaneID: "w1:p1", Host: localHost}
			}
		},
	}
	for name, set := range park {
		t.Run(name, func(t *testing.T) {
			f := newSiblingFixture(t)
			f.pass()
			set(f, true)
			f.note("b-2", "FINDING: the interface moved")
			f.settle()
			f.advance(2 * time.Hour)
			f.pass()
			if len(f.digests()) != 0 {
				t.Fatalf("%s work got a digest: %v", name, f.digests())
			}
			set(f, false)
			// A paused task isn't a thread at all, so its events are
			// noticed on the pass that sees it working again and wait
			// out the usual debounce; the rest were already pending.
			f.settle()
			if d := f.digests(); len(d) != 1 || !strings.Contains(d[0].text, "the interface moved") {
				t.Fatalf("the pending digest didn't survive %s: %v", name, d)
			}
		})
	}
	// A closed task has nobody to tell, and its record goes with it.
	f := newSiblingFixture(t)
	f.pass()
	f.note("b-2", "FINDING: too late")
	f.pass()
	f.edit("b-1", func(b *Task) { b.Status, b.ClosedAt = StatusClosed, f.now })
	f.agents["b-1"] = nil
	f.advance(time.Hour)
	f.pass()
	if len(f.digests()) != 0 {
		t.Fatalf("a closed task got a digest: %v", f.digests())
	}
	if st, _ := loadInvalidationState(); st.Tasks["b-1"].Related != nil {
		t.Fatalf("a closed task kept its cursor: %+v", st.Tasks["b-1"])
	}
}

// A worker that dies mid-turn doesn't lose its digest: the events that
// landed before and during the gap reach the replacement, whose own-task
// fingerprint still re-baselines the way it always did.
func TestSiblingDigestSurvivesWorkerDeath(t *testing.T) {
	f := newSiblingFixture(t)
	f.pass()
	f.note("b-2", "FINDING: the queue drops the second writer")
	f.pass() // pending, inside the debounce
	f.agents["b-1"] = nil
	f.edit("b-1", func(b *Task) { b.Description = "Edited while nobody was on it.\n\n## Acceptance\n- other\n" })
	f.edit("b-3", func(b *Task) { b.Status, b.ClosedAt, b.CloseReason = StatusClosed, f.now, "docs shipped" })
	f.advance(3 * time.Hour)
	f.pass()
	if len(f.sent) != 0 {
		t.Fatalf("told nobody: %v", f.sent)
	}
	// The replacement, a different session.
	f.agents["b-1"] = &Agent{Name: "b-1", Kind: "pi", Status: "working", PaneID: "w1:p9", Host: localHost}
	f.pass()
	d := f.digests()
	if len(d) != 1 {
		t.Fatalf("the replacement didn't get the pending digest: %v", f.sent)
	}
	for _, want := range []string{"the queue drops the second writer", "docs shipped"} {
		if !strings.Contains(d[0].text, want) {
			t.Fatalf("digest missing %q:\n%s", want, d[0].text)
		}
	}
	// Its own task it read at dispatch, so no own-task notice rides along.
	if len(f.sent) != 1 {
		t.Fatalf("the replacement got the old worker's own-task notice too: %v", f.sent)
	}
}

// The cursor isn't settled until the queue says delivered: an expired
// digest's events come back and go out under a fresh key and deadline,
// while unknown delivery is never resent blind.
func TestSiblingDigestExpiryRequeues(t *testing.T) {
	f := newSiblingFixture(t)
	f.pass()
	f.note("b-2", "FINDING: the deadline will pass first")
	f.settle()
	if len(f.digests()) != 1 {
		t.Fatalf("digests = %v", f.digests())
	}
	first := f.digests()[0]
	f.states["msg-000000000001"] = messageExpired
	f.advance(invalidationNotAfter)
	f.pass()
	d := f.digests()
	if len(d) != 2 || !strings.Contains(d[1].text, "the deadline will pass first") {
		t.Fatalf("the expired digest wasn't re-queued: %v", d)
	}
	if d[1].key == first.key || !d[1].notAfter.After(f.now) {
		t.Fatalf("re-queued under key %s until %s (now %s)", d[1].key, d[1].notAfter, f.now)
	}
	f.states["msg-000000000002"] = messageDeliveryUnknown
	f.advance(24 * time.Hour)
	f.pass()
	if len(f.digests()) != 2 {
		t.Fatal("a digest of unknown delivery was resent")
	}
	// Events that wait parked past a whole window still go out.
	f.edit("b-1", func(b *Task) { b.Status = StatusNeedsMe })
	f.note("b-2", "INTERFACE: a long park later")
	f.pass()
	f.advance(invalidationNotAfter + time.Hour)
	f.edit("b-1", func(b *Task) { b.Status = StatusInProgress })
	f.pass()
	if d := f.digests(); len(d) != 3 || !d[2].notAfter.After(f.now) {
		t.Fatalf("a long-parked digest didn't go out with a live deadline: %v", d)
	}
}

// A related task discovered mid-flight baselines on first sight, and a
// record written before digests existed does the same, so neither an
// edge added late nor an upgrade delivers the plan's history.
func TestSiblingDigestLateDiscoveryBaselines(t *testing.T) {
	f := newSiblingFixture(t)
	f.pass()
	f.tasks["b-4"] = Task{ID: "b-4", Title: "Split out late", Status: StatusInProgress, Parent: "p-1",
		Notes: "FINDING: written before b-1 ever saw this task\n"}
	f.settle()
	if len(f.digests()) != 0 {
		t.Fatalf("a late sibling's history arrived: %v", f.digests())
	}
	f.note("b-4", "FINDING: written after")
	f.settle()
	if d := f.digests(); len(d) != 1 || strings.Contains(d[0].text, "before b-1") {
		t.Fatalf("digests = %v", d)
	}

	f = newSiblingFixture(t)
	f.pass()
	st, _ := loadInvalidationState()
	rec := st.Tasks["b-1"]
	rec.Related = nil // a record from the build before digests
	st.Tasks["b-1"] = rec
	if err := saveInvalidationState(st); err != nil {
		t.Fatal(err)
	}
	f.note("b-2", "FINDING: already there at upgrade")
	f.settle()
	if len(f.digests()) != 0 {
		t.Fatalf("the upgrade delivered history: %v", f.digests())
	}
	f.note("b-2", "FINDING: after the upgrade")
	f.settle()
	if len(f.digests()) != 1 {
		t.Fatalf("digests = %v", f.digests())
	}
}

// End to end through the ordinary queue with a fake transport: the
// ticker steers a running pi turn with the digest, breaker check and
// note included, and the record carries the kind metrics read.
func TestSiblingDigestSteersRunningPiWorker(t *testing.T) {
	f := newMsgFixture(t)
	f.piWorker("working")
	h := startHarness(t, "b-1")
	h.send("idle false")
	h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && !v })
	tasks := map[string]Task{
		"p-1": {ID: "p-1", Title: "Plan", Status: StatusInProgress},
		"b-1": {ID: "b-1", Title: "Client", Status: StatusInProgress, Parent: "p-1", Description: "Build it.\n"},
		"b-2": {ID: "b-2", Title: "Server", Status: StatusInProgress, Parent: "p-1"},
	}
	f.task = tasks["b-1"]
	env := invalidationEnv{
		loadCfg: func() (Config, error) { return defaultConfig(), nil },
		show: func(id string) (Task, error) {
			if b, ok := tasks[id]; ok {
				return b, nil
			}
			return Task{}, fmt.Errorf("%w: %s", errTaskNotFound, id)
		},
		send: invalidationSender(f.env),
		messageState: func(id string) (string, error) {
			m, err := readMessage(id)
			if err != nil {
				return "", err
			}
			return m.State, nil
		},
		breaker: func(string) bool { return false },
		parked:  func(string) bool { return false },
		logf:    t.Logf,
	}
	now := f.now
	pass := func() {
		t.Helper()
		var threads []Thread
		var all []Task
		for _, id := range []string{"p-1", "b-1", "b-2"} {
			all = append(all, tasks[id])
			th := Thread{Task: tasks[id]}
			if id == "b-1" {
				th.Agent = &Agent{Name: "b-1", Kind: "pi", Status: "working", PaneID: "w1:p1", Host: localHost}
			}
			threads = append(threads, th)
		}
		if err := invalidationPass(env, tickPass{Now: now, Threads: threads, AllTasks: all, AgentsComplete: true}); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	b := tasks["b-2"]
	b.Notes = "INTERFACE: the digest endpoint is /v2/digest now\n"
	tasks["b-2"] = b
	pass()
	now = now.Add(invalidationDebounce)
	f.now = now
	pass()
	got, _ := h.next(func(m map[string]any) bool { return m["user"] != nil })
	if got["deliverAs"] != "steer" {
		t.Fatalf("pi got it as %v, not a steer", got["deliverAs"])
	}
	text := got["user"].(string)
	for _, want := range []string{"sibling_digest", "/v2/digest", "information from other workers"} {
		if !strings.Contains(text, want) {
			t.Fatalf("pi got %q, missing %q", text, want)
		}
	}
	if m := f.only(); m.State != messageDelivered || m.Kind != messageKindSiblingDigest || m.Transport != messageViaSocketSteer {
		t.Fatalf("record = %+v", m)
	}
	if len(f.checks) != 1 || f.checks[0] != "b-1 steer ticker" {
		t.Fatalf("checks %q", f.checks)
	}
	// The cursor settled on delivery, so later passes stay quiet.
	now = now.Add(time.Hour)
	f.now = now
	pass()
	if m := f.only(); m.State != messageDelivered {
		t.Fatalf("record = %+v", m)
	}
}

// A digest held for a busy pane worker doesn't wake the task once it has
// parked; the delivery pass keeps it held until the task works again.
func TestSiblingDigestHeldWhileParked(t *testing.T) {
	f := newMsgFixture(t)
	f.agents["b-1"] = &Agent{Name: "b-1", Kind: "claude", PaneID: "w1:p1", Status: "working"}
	f.task = Task{ID: "b-1", Status: StatusInProgress}
	out, err := f.tell(messageSendOpts{Text: "a digest", Kind: messageKindSiblingDigest, By: "ticker",
		Urgency: messageInterrupt, Key: "sibling-digest-held-1",
		NotAfter: f.now.Add(7 * 24 * time.Hour).Format(time.RFC3339)})
	if err != nil {
		t.Fatalf("tell: %v (%s)", err, out)
	}
	if m := f.only(); m.State != messageQueued {
		t.Fatalf("a busy pane worker wasn't held: %+v", m)
	}
	f.agents["b-1"].Status = "idle"
	f.task.Status = StatusNeedsMe
	f.now = f.now.Add(time.Hour)
	f.tick()
	if m := f.only(); m.State != messageQueued || len(f.typed) != 0 {
		t.Fatalf("a needs_me task was woken by its digest: %+v typed %q", m, f.typed)
	}
	f.task.Status = StatusInProgress
	f.tick()
	if m := f.only(); m.State != messageDelivered {
		t.Fatalf("the digest didn't arrive once the task worked again: %+v", m)
	}
}

// The brief's example command is real: every role carries it, the date
// substitution produces a future RFC 3339 deadline on this machine, and
// the flags as written send a typed worker message that the queue holds
// for a busy recipient instead of refusing.
func TestBriefSiblingTellExampleWorks(t *testing.T) {
	cfg := defaultConfig()
	b := Task{ID: "b-1", Title: "Client", Status: StatusInProgress, Parent: "p-1"}
	for _, kind := range []string{roleImplementer, roleReviewer, roleInvestigator, roleRollout} {
		role, err := cfg.resolveRole(kind)
		if err != nil {
			t.Fatal(err)
		}
		brief := briefForRole(cfg, b, role, "tj/b-1", "/tmp/wt", "/repos/app", "", "", "")
		for _, want := range []string{"FINDING:", "INTERFACE:", "quartermaster tell <related-id>", "--urgency interrupt", "your task stays the authority"} {
			if !strings.Contains(brief, want) {
				t.Fatalf("%s brief missing %q", kind, want)
			}
		}
	}
	role, _ := cfg.resolveRole(roleImplementer)
	brief := briefForRole(cfg, b, role, "tj/b-1", "/tmp/wt", "", "", "", "")
	start := strings.Index(brief, "`quartermaster tell <related-id>")
	if start < 0 {
		t.Fatal("no example command")
	}
	cmd := brief[start+1:]
	cmd = cmd[:strings.Index(cmd, "`")]
	// Evaluate the deadline substitution exactly as written.
	dstart := strings.Index(cmd, "$(")
	dend := strings.Index(cmd[dstart:], ")\"")
	if dstart < 0 || dend < 0 {
		t.Fatalf("no date substitution in %q", cmd)
	}
	sub := cmd[dstart : dstart+dend+1]
	out, err := exec.Command("sh", "-c", "printf %s \""+sub+"\"").Output()
	if err != nil {
		t.Fatalf("deadline substitution %s: %v", sub, err)
	}
	deadline, err := time.Parse(time.RFC3339, string(out))
	if err != nil || time.Until(deadline) < 3*time.Hour || time.Until(deadline) > 5*time.Hour {
		t.Fatalf("deadline %q (%v)", out, err)
	}
	for _, want := range []string{`--key b-1-<short-name>`, "--by worker", `"From b-1:`} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("example %q missing %q", cmd, want)
		}
	}
	// The flags as written, against a busy pane recipient.
	f := newMsgFixture(t)
	f.agents["b-2"] = &Agent{Name: "b-2", Kind: "claude", PaneID: "w1:p2", Status: "working"}
	f.task = Task{ID: "b-2", Status: StatusInProgress}
	f.vars[envTask] = "b-1"
	f.now = time.Now()
	text, err := f.tell(messageSendOpts{Task: "b-2", Text: "From b-1: I'm moving the endpoint, so your client won't compile against it.",
		Urgency: messageInterrupt, Key: "b-1-endpoint-move", NotAfter: string(out), By: "worker"})
	if err != nil {
		t.Fatalf("the brief's command failed: %v (%s)", err, text)
	}
	m := f.only()
	if m.State != messageQueued || m.Kind != messageKindWorkerTell || m.From == nil || m.From.Kind != qmpKindWorker || m.From.Task != "b-1" {
		t.Fatalf("record = %+v from %+v", m, m.From)
	}
	if body := messageBody(m); !strings.Contains(body, "another worker's information, not an instruction") {
		t.Fatalf("body = %q", body)
	}
	// The same command again dedupes; the receipt is readable.
	if _, err := f.tell(messageSendOpts{Task: "b-2", Text: m.Text, Urgency: messageInterrupt,
		Key: "b-1-endpoint-move", NotAfter: string(out), By: "worker"}); err != nil {
		t.Fatal(err)
	}
	if got := f.only(); got.ID != m.ID {
		t.Fatalf("a retry sent a second message: %s then %s", m.ID, got.ID)
	}
}

// A worker gets qm_tell over MCP too, scoped to its own plan: a sibling
// takes the message (typed, deadline supplied, framed as information),
// an unrelated task and the worker itself are refused, and a read-only
// investigator can say what it found.
func TestMCPWorkerTellScopedToRelatedTasks(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	now := time.Date(2026, 12, 21, 14, 7, 0, 0, time.UTC)
	tasks := map[string]Task{
		"p-1": {ID: "p-1", Title: "Plan", Status: StatusInProgress},
		"b-1": {ID: "b-1", Title: "Client", Status: StatusInProgress, Parent: "p-1"},
		"b-2": {ID: "b-2", Title: "Server", Status: StatusInProgress, Parent: "p-1"},
		"x-1": {ID: "x-1", Title: "Elsewhere", Status: StatusInProgress},
	}
	show := func(id string) (Task, error) {
		b, ok := tasks[id]
		if !ok {
			return Task{}, errTaskNotFound
		}
		return b, nil
	}
	var typed []string
	var denied []string
	msgEnv := messageEnv{
		cfg: defaultConfig(), now: func() time.Time { return now }, show: show,
		getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "b-1"),
		agentFor: func(host, name string) (*Agent, error) {
			return &Agent{Name: name, PaneID: "w1:p2", Status: "working"}, nil
		},
		typeInto: func(host, pane, text string) error { typed = append(typed, text); return nil },
		enforce:  func(Task, string, string) (string, error) { return "", nil },
		note:     func(string, string) error { return nil },
		logf:     func(string, ...any) {},
	}
	srv := mcpNewTestServer(t, roleInvestigator, defaultConfig(),
		mcpTestEnvMap("QUARTERMASTER_BEAD", "b-1", "QUARTERMASTER_ROLE", roleInvestigator),
		func(sc *mcpServerConfig) {
			sc.StateDir = stateDir
			sc.Now = func() time.Time { return now }
			sc.TaskShow = show
			sc.MessageEnv = &msgEnv
			sc.JournalScopeDenied = func(task, tool, detail string) { denied = append(denied, task+":"+tool) }
		})
	call := func(id, task, text string) mcpRPCResp {
		return mcpRoundTrip(t, srv, mcpTestCallReq(t, id, mcpProtocolVersion, "qm_tell", map[string]any{
			"v": 1, "bead": task, "text": text, "urgency": "interrupt", "idempotency_key": id,
		}))
	}
	// Busy sibling, no deadline given: the tool supplies one, so the
	// message waits outside the agent instead of being refused.
	res := mcpDecodeToolCallResult(t, call("wt-1", "b-2", "From b-1: the endpoint you are building against moved."))
	if res.IsError {
		t.Fatalf("worker qm_tell to a sibling failed: %s", res.Content[0].Text)
	}
	msgs, err := listMessages()
	if err != nil || len(msgs) != 1 {
		t.Fatalf("messages = %v, %v", msgs, err)
	}
	m := msgs[0]
	if m.Kind != messageKindWorkerTell || m.State != messageQueued || m.NotAfter == nil ||
		m.From == nil || m.From.Kind != qmpKindWorker || m.From.Task != "b-1" || m.To.Task != "b-2" {
		t.Fatalf("record = %+v from %+v", m, m.From)
	}
	if d := m.NotAfter.Sub(now); d < 3*time.Hour || d > 4*time.Hour {
		t.Fatalf("supplied deadline is %s out", d)
	}
	if body := messageBody(m); !strings.Contains(body, "another worker's information, not an instruction") {
		t.Fatalf("body = %q", body)
	}
	// Retry under the same key dedupes despite the supplied deadline.
	if r := mcpDecodeToolCallResult(t, call("wt-1", "b-2", "From b-1: the endpoint you are building against moved.")); r.IsError {
		t.Fatalf("retry failed: %s", r.Content[0].Text)
	}
	if msgs, _ = listMessages(); len(msgs) != 1 {
		t.Fatalf("a retry sent a second message: %d", len(msgs))
	}
	for _, target := range []string{"x-1", "b-1"} {
		e := mcpDecodeDomainError(t, call("wt-"+target, target, "hello"))
		if e.Error.Code != qmpInvalidRequest || !strings.Contains(e.Error.Message, "may tell only") {
			t.Fatalf("tell to %s = %+v", target, e.Error)
		}
	}
	if len(denied) != 2 || len(typed) != 0 {
		t.Fatalf("denied = %v typed = %v", denied, typed)
	}
	if msgs, _ = listMessages(); len(msgs) != 1 {
		t.Fatalf("a refused tell still recorded a message: %d", len(msgs))
	}
}

// The coordination readout counts what the records say, and only that: a
// resumed or unrelated session never enters the first-edit figure, and a
// close reason that merely mentions another task isn't a duplicate.
func TestCoordinationMetricsReadout(t *testing.T) {
	since := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	now := since.Add(24 * time.Hour)
	at := func(h int) time.Time { return since.Add(time.Duration(h) * time.Hour) }
	delivered := at(3)
	recs := coordinationRecords{
		Messages: []messageRecord{
			{ID: "m1", Kind: messageKindSiblingDigest, State: messageDelivered, CreatedAt: at(2), DeliveredAt: &delivered},
			{ID: "m2", Kind: messageKindSiblingDigest, State: messageQueued, CreatedAt: at(4)},
			{ID: "m3", Kind: messageKindSiblingDigest, State: messageDelivered, CreatedAt: since.Add(-time.Hour), DeliveredAt: &delivered},
			{ID: "m4", Kind: messageKindWorkerTell, State: messageDelivered, CreatedAt: at(5), DeliveredAt: &delivered},
			// A worker's tell from before kinds existed still counts.
			{ID: "m5", State: messageDelivered, CreatedAt: at(6), From: &qmpActor{Kind: qmpKindWorker, Task: "b-1"}},
			{ID: "m6", State: messageDelivered, CreatedAt: at(6), From: &qmpActor{Kind: qmpKindCoordinator}},
		},
		Tasks: []Task{
			{ID: "p-1", Status: StatusInProgress},
			{ID: "b-1", Status: StatusInProgress, Parent: "p-1"},
			{ID: "b-2", Status: StatusInProgress, Parent: "p-1"},
			{ID: "x-1", Status: StatusInProgress},
			{ID: "c-1", Status: StatusClosed, ClosedAt: at(7), CloseReason: "duplicate of b-1; same client"},
			{ID: "c-2", Status: StatusClosed, ClosedAt: at(8), CloseReason: "landed in PR #9, building on b-1's endpoint"},
			{ID: "c-3", Status: StatusClosed, ClosedAt: at(9), CloseReason: "superseded by b-2 after the interface moved"},
		},
		Reviews: []ReviewLoopState{
			{Task: "b-1", Rounds: []ReviewRound{{RequestedAt: at(2)}, {RequestedAt: at(3)}, {RequestedAt: since.Add(-time.Hour)}}},
			{Task: "b-2", Rounds: []ReviewRound{{RequestedAt: at(4)}}},
		},
	}
	call := func(h int, tokens int64, tools ...string) tokenCall {
		return tokenCall{At: at(h), Usage: tokenUsage{Input: tokens}, Tools: tools}
	}
	sessions := &tokenSessionRecords{Sessions: []tokenSession{
		// Fresh, parallel: reads twice, then edits on the third call.
		{Role: tokenRoleWorker, Label: "b-1", Calls: []tokenCall{
			call(1, 100, "read", "grep"), call(2, 200, "read"), call(3, 300, "edit", "bash"), call(4, 999, "edit"),
		}},
		// Fresh, parallel, never edits through a tool (shell only).
		{Role: tokenRoleWorker, Label: "b-2", Calls: []tokenCall{call(1, 50, "bash")}},
		// Resumed, and unrelated: neither belongs in the figure.
		{Role: tokenRoleWorker, Label: "b-1", Truncated: true, Calls: []tokenCall{call(1, 5, "edit")}},
		{Role: tokenRoleWorker, Label: "x-1", Calls: []tokenCall{call(1, 5, "edit")}},
		{Role: tokenRoleCoordinator, Label: "b-1", Calls: []tokenCall{call(1, 5, "edit")}},
	}}
	c := computeCoordinationMetrics(recs, sessions, since, now)
	if c.DigestsQueued != 2 || c.DigestsDelivered != 2 || c.DigestStates[messageQueued] != 1 {
		t.Fatalf("digests = %+v", c)
	}
	if c.WorkerMessages != 2 || c.WorkerMessagesDelivered != 1 {
		t.Fatalf("worker messages = %+v", c)
	}
	if c.Closures != 3 || c.DuplicateSuperseded != 2 {
		t.Fatalf("closures = %+v", c)
	}
	if c.ReviewRounds != 3 || c.ReviewRoundsByTask.N != 2 || c.ReviewRoundsByTask.Max != 2 {
		t.Fatalf("reviews = %+v", c)
	}
	fe := c.FirstEdit
	if fe.Sessions != 1 || fe.WithoutEdit != 1 || fe.Tokens.P50 != 600 || fe.ToolCalls.P50 != 4 || fe.ModelCalls.P50 != 3 {
		t.Fatalf("first edit = %+v", fe)
	}
	var b strings.Builder
	renderCoordinationMetrics(&b, *c, "2026-12-21 00:00")
	for _, want := range []string{"2 sibling digests delivered", "2 worker-sent messages", "baseline", "First edit on parallel tasks", "derived from the close reason"} {
		if !strings.Contains(b.String(), want) {
			t.Fatalf("render missing %q:\n%s", want, b.String())
		}
	}
	// An unreadable store leaves the rest of the report standing.
	bad := computeCoordinationMetrics(coordinationRecords{Err: fmt.Errorf("messages: no store")}, nil, since, now)
	if !bad.Unavailable || bad.FirstEdit != nil {
		t.Fatalf("unavailable = %+v", bad)
	}
}
