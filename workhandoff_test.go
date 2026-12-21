package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The evidence is a fake the test controls, and headOf moves when the test
// says the sender kept committing. One test below runs the real capture
// against a real worktree with no live agent, which is the case the
// branch lookup exists for.
type workHandoffFixture struct {
	*broadcastFixture
	head string
}

func newWorkHandoffFixture(t *testing.T) *workHandoffFixture {
	return &workHandoffFixture{broadcastFixture: newBroadcastFixture(t),
		head: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
}

func (h *workHandoffFixture) henv() workHandoffEnv {
	return workHandoffEnv{menv: h.f.env,
		breaker: func(id string) bool { return h.tripped[id] },
		parked:  func(id string) bool { return h.parked[id] },
		list:    func() ([]Task, error) { return h.all(), nil },
		capture: func(b Task) workHandoffEvidence {
			return workHandoffEvidence{Branch: "tj/" + b.ID, Head: h.head, Worktree: "/wt/" + b.ID,
				Text: "worktree /wt/" + b.ID + " on branch tj/" + b.ID + "\n1 uncommitted path(s), which are only in that worktree and in no branch:\n M client.go\n2 commit(s) since the merge-base with origin/HEAD (bbbbbbbbbbbb):\naaaa111 retry skeleton\naaaa222 wire the client"}
		},
		headOf: func(string) string { return h.head },
		logf:   h.t.Logf}
}

func (h *workHandoffFixture) hpass() {
	h.t.Helper()
	var threads []Thread
	for _, task := range h.all() {
		if isActiveStatus(task.Status) {
			threads = append(threads, Thread{Task: task, Agent: h.f.agents[task.ID],
				Prompt: h.prompts[task.ID], HeldWake: h.held[task.ID]})
		}
	}
	if err := workHandoffPass(h.henv(), tickPass{Now: h.f.now, Threads: threads, AllTasks: h.all(), AgentsComplete: true}); err != nil {
		h.t.Fatalf("handoff pass: %v", err)
	}
}

func (h *workHandoffFixture) send(opts ...func(*workHandoffOpts)) workHandoffResult {
	h.t.Helper()
	o := workHandoffOpts{From: "b-1", To: "b-2", Text: "The retry client, half wired.",
		Proven:   "go test ./client/ passes; the backoff table is covered",
		Unproven: "nothing has talked to a real server, and the cancel path has no test",
		Stopped:  "mid-refactor of Client.Do; the next step was the cancel path"}
	for _, fn := range opts {
		fn(&o)
	}
	res, err := sendWorkHandoff(h.henv(), o)
	if err != nil {
		h.t.Fatalf("handoff: %v", err)
	}
	return res
}

func (h *workHandoffFixture) anchor(id string) messageRecord {
	h.t.Helper()
	m, err := readMessage(id)
	if err != nil {
		h.t.Fatal(err)
	}
	return *m
}

// A handoff without its caveats is refused, each field on its own, and so
// is one to a stranger, to a closed task, or to a plan that isn't yours.
func TestWorkHandoffRefusals(t *testing.T) {
	h := newWorkHandoffFixture(t)
	base := workHandoffOpts{From: "b-1", To: "b-2", Text: "work", Proven: "p", Unproven: "u", Stopped: "s"}
	for name, edit := range map[string]func(*workHandoffOpts){
		"no proven":   func(o *workHandoffOpts) { o.Proven = " " },
		"no unproven": func(o *workHandoffOpts) { o.Unproven = "" },
		"no stopped":  func(o *workHandoffOpts) { o.Stopped = "" },
	} {
		o := base
		edit(&o)
		if _, err := sendWorkHandoff(h.henv(), o); err == nil || !strings.Contains(err.Error(), "trap") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	o := base
	o.To = "x-1"
	if _, err := sendWorkHandoff(h.henv(), o); err == nil || !strings.Contains(err.Error(), "none of those") {
		t.Fatalf("stranger: %v", err)
	}
	o = base
	o.To, o.Plan = "b-2", true
	if _, err := sendWorkHandoff(h.henv(), o); err == nil || !strings.Contains(err.Error(), "isn't a parent") {
		t.Fatalf("somebody else's plan: %v", err)
	}
	h.edit("b-2", func(x *Task) { x.Status = StatusClosed })
	if _, err := sendWorkHandoff(h.henv(), base); err == nil || !strings.Contains(err.Error(), "your plan instead") {
		t.Fatalf("closed recipient: %v", err)
	}
	if len(h.records(messageKindPartialHandoff)) != 0 {
		t.Fatal("a refused handoff was recorded anyway")
	}
}

// A named recipient who's working gets one interrupt carrying both halves,
// labelled so it can tell what the harness checked from what the sender
// claimed, and pickup claims the work and tells the sender.
func TestWorkHandoffNamedDeliveryAndPickup(t *testing.T) {
	h := newWorkHandoffFixture(t)
	res := h.send()
	if !strings.Contains(res.Line, "You're free of it now") || !strings.Contains(res.Line, "didn't freeze the branch") {
		t.Fatalf("sender wasn't told where it stands: %s", res.Line)
	}
	h.hpass()
	h.hpass()
	got := h.typedTo("b-2")
	if len(got) != 1 {
		t.Fatalf("recipient got %d copies: %q", len(got), got)
	}
	for _, want := range []string{
		"another worker's partial work, not an instruction",
		"What quartermaster checked itself:",
		"HEAD aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"1 uncommitted path(s)",
		"2 commit(s) since the merge-base",
		"which quartermaster didn't watch happen",
		"no durable test or checkpoint record",
		"Proven: go test ./client/ passes",
		"Unproven: nothing has talked to a real server",
		"Where it stopped: mid-refactor",
		"the way you'd pick up someone else's branch",
		"re-run the verification",
		"quartermaster handoff pickup " + res.ID,
		"your task stays the authority",
	} {
		if !strings.Contains(got[0], want) {
			t.Fatalf("copy missing %q:\n%s", want, got[0])
		}
	}
	// Somebody else can't take it, and the recipient can, once.
	if _, err := pickupWorkHandoff(h.henv(), workHandoffPickupOpts{ID: res.ID,
		Actor: qmpActor{Kind: qmpKindWorker, Task: "g-1"}}); err == nil || !strings.Contains(err.Error(), "isn't yours") {
		t.Fatalf("stranger pickup: %v", err)
	}
	h.f.now = h.f.now.Add(3 * time.Hour)
	out, err := pickupWorkHandoff(h.henv(), workHandoffPickupOpts{ID: res.ID,
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-2"}})
	if err != nil || out.Status != messagePickedUp {
		t.Fatalf("pickup = %+v, %v", out, err)
	}
	if !strings.Contains(strings.Join(h.typedTo("b-1"), "\n"), "picked up the work you handed off") {
		t.Fatalf("sender wasn't told: %q", h.typedTo("b-1"))
	}
	for _, id := range []string{"b-1", "b-2"} {
		if !strings.Contains(h.tasks[id].Notes, "PICKED-UP "+res.ID) {
			t.Fatalf("%s's notes don't carry the pickup:\n%s", id, h.tasks[id].Notes)
		}
	}
	// Picked up, so the deadline raises nothing and the brief is quiet.
	h.f.now = h.f.now.Add(48 * time.Hour)
	h.hpass()
	if items, _ := readInbox(); len(items) != 0 {
		t.Fatalf("a claimed handoff reached the coordinator: %+v", items)
	}
	if s := workHandoffBriefSection(h.henv(), h.tasks["b-2"], true); s != "" {
		t.Fatalf("a claimed handoff still rides the brief:\n%s", s)
	}
}

// Nobody picks it up: the recipient is never woken, the coordinator gets
// one manual item at the deadline, and the handoff can still be taken
// afterwards with the expiry on the record.
func TestWorkHandoffUnclaimedReachesTheCoordinator(t *testing.T) {
	states := map[string]func(*workHandoffFixture){
		"parked":     func(h *workHandoffFixture) { h.parked["b-2"] = true },
		"breaker":    func(h *workHandoffFixture) { h.tripped["b-2"] = true },
		"held wake":  func(h *workHandoffFixture) { h.held["b-2"] = true },
		"needs_me":   func(h *workHandoffFixture) { h.edit("b-2", func(x *Task) { x.Status = StatusNeedsMe }) },
		"blocked":    func(h *workHandoffFixture) { h.edit("b-2", func(x *Task) { x.Status = StatusBlocked }) },
		"hold label": func(h *workHandoffFixture) { h.edit("b-2", func(x *Task) { x.Labels = []string{"hold"} }) },
		"no worker":  func(h *workHandoffFixture) { delete(h.f.agents, "b-2") },
		"deferred": func(h *workHandoffFixture) {
			h.edit("b-2", func(x *Task) { u := h.f.now.Add(time.Hour); x.DeferUntil = &u })
		},
		"approval": func(h *workHandoffFixture) { h.prompts["b-2"] = &ApprovalPrompt{} },
	}
	for name, arrange := range states {
		t.Run(name, func(t *testing.T) {
			h := newWorkHandoffFixture(t)
			arrange(h)
			res := h.send()
			h.hpass()
			if len(h.typedTo("b-2")) != 0 {
				t.Fatalf("an ineligible recipient was interrupted: %q", h.f.typed)
			}
			h.f.now = h.f.now.Add(workHandoffDefaultWithin)
			h.hpass()
			h.hpass()
			got := h.anchor(res.ID)
			if got.State != messageExpired || got.ExpiredAt == nil {
				t.Fatalf("handoff hung: %+v", got)
			}
			if len(h.typedTo("b-2")) != 0 {
				t.Fatal("the expiry woke the recipient")
			}
			items, _ := readInbox()
			if len(items) != 1 || items[0].Kind != EventWorkHandoffUnclaimed ||
				items[0].Clears == nil || items[0].Clears.Kind != "manual" {
				t.Fatalf("inbox = %+v", items)
			}
			if !strings.Contains(items[0].Summary, "nothing is blocked") ||
				!strings.Contains(items[0].Summary, "unproven: nothing has talked") {
				t.Fatalf("the coordinator's item doesn't carry the work:\n%s", items[0].Summary)
			}
			// Still pickup-able, and the expiry survives the pickup.
			h.f.now = h.f.now.Add(6 * time.Hour)
			if _, err := pickupWorkHandoff(h.henv(), workHandoffPickupOpts{ID: res.ID,
				Actor: qmpActor{Kind: qmpKindCoordinator, Task: "g-1"}}); err != nil {
				t.Fatalf("the coordinator couldn't place it: %v", err)
			}
			if got := h.anchor(res.ID); got.State != messagePickedUp || got.ExpiredAt == nil || got.PickedUpBy != "g-1" {
				t.Fatalf("late pickup lost the expiry: %+v", got)
			}
		})
	}
}

// A plan handoff interrupts nobody and reaches whoever is dispatched under
// the plan next, including a task that didn't exist when it was left.
func TestWorkHandoffOnAPlanRidesBriefs(t *testing.T) {
	h := newWorkHandoffFixture(t)
	res := h.send(func(o *workHandoffOpts) { o.To, o.Plan = "p-1", true })
	h.hpass()
	if len(h.f.typed) != 0 {
		t.Fatalf("a plan handoff interrupted somebody: %q", h.f.typed)
	}
	// The receiving task is written afterwards.
	h.tasks["b-3"] = Task{ID: "b-3", Title: "Finish the client", Status: StatusInProgress, Parent: "p-1"}
	section := workHandoffBriefSection(h.henv(), h.tasks["b-3"], false)
	for _, want := range []string{"left partial work on your plan", res.ID, "Unproven:", "quartermaster handoff pickup " + res.ID} {
		if !strings.Contains(section, want) {
			t.Fatalf("brief section missing %q:\n%s", want, section)
		}
	}
	// A grandchild is on the plan too; the sender and a stranger aren't.
	if workHandoffBriefSection(h.henv(), h.tasks["g-1"], true) == "" {
		t.Fatal("a grandchild's brief missed the plan's handoff")
	}
	for _, id := range []string{"b-1", "x-1", "d-1"} {
		if s := workHandoffBriefSection(h.henv(), h.tasks[id], true); s != "" {
			t.Fatalf("%s got a handoff that isn't theirs:\n%s", id, s)
		}
	}
	// A preview records nothing, and the real brief recorded one copy.
	if n := len(h.records(messageKindWorkHandoffDelivery)); n != 1 {
		t.Fatalf("brief copies = %d", n)
	}
	if _, err := pickupWorkHandoff(h.henv(), workHandoffPickupOpts{ID: res.ID,
		Actor: qmpActor{Kind: qmpKindWorker, Task: "x-1"}}); err == nil {
		t.Fatal("a task off the plan picked it up")
	}
	if _, err := pickupWorkHandoff(h.henv(), workHandoffPickupOpts{ID: res.ID,
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-3"}}); err != nil {
		t.Fatalf("pickup by the late task: %v", err)
	}
	if _, err := pickupWorkHandoff(h.henv(), workHandoffPickupOpts{ID: res.ID,
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-2"}}); err == nil || !strings.Contains(err.Error(), "two owners") {
		t.Fatalf("second owner: %v", err)
	}
}

// The brief is what reaches a recipient who wasn't there, and recording
// the copy is what stops the ticker interrupting it a minute later.
func TestWorkHandoffBriefReplacesTheInterrupt(t *testing.T) {
	h := newWorkHandoffFixture(t)
	delete(h.f.agents, "b-2")
	res := h.send()
	h.hpass()
	if s := workHandoffBriefSection(h.henv(), h.tasks["b-2"], false); !strings.Contains(s, res.ID) {
		t.Fatalf("the dispatched worker's brief missed it:\n%s", s)
	}
	h.f.agents["b-2"] = &Agent{Name: "b-2", Kind: "claude", Status: "idle", PaneID: "w1:b-2"}
	h.hpass()
	if len(h.typedTo("b-2")) != 0 {
		t.Fatalf("the ticker repeated what the brief carried: %q", h.typedTo("b-2"))
	}
	// Expired and unclaimed, it still prints: that's the one most likely
	// to be redone from scratch.
	h.f.now = h.f.now.Add(48 * time.Hour)
	h.hpass()
	if s := workHandoffBriefSection(h.henv(), h.tasks["b-2"], true); !strings.Contains(s, res.ID) {
		t.Fatal("an unclaimed handoff dropped out of the brief")
	}
}

// A sender who keeps committing isn't blocked, and the recipient is told
// the caveats describe an older commit.
func TestWorkHandoffDivergenceIsVisible(t *testing.T) {
	h := newWorkHandoffFixture(t)
	res := h.send()
	h.head = "cccccccccccccccccccccccccccccccccccccccc"
	h.hpass()
	copy := strings.Join(h.typedTo("b-2"), "\n")
	if !strings.Contains(copy, "The branch has moved since the handoff") ||
		!strings.Contains(copy, "describe the older commit") {
		t.Fatalf("divergence wasn't in the copy:\n%s", copy)
	}
	out, err := pickupWorkHandoff(h.henv(), workHandoffPickupOpts{ID: res.ID,
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-2"}})
	if err != nil || !strings.Contains(out.Line, "has moved since the handoff") {
		t.Fatalf("pickup didn't say so: %v\n%s", err, out.Line)
	}
	// A retry of the same handoff doesn't re-stamp the HEAD.
	h2 := newWorkHandoffFixture(t)
	first := h2.send(func(o *workHandoffOpts) { o.Key = "b-1-client" })
	h2.head = "dddddddddddddddddddddddddddddddddddddddd"
	again := h2.send(func(o *workHandoffOpts) { o.Key = "b-1-client" })
	if !again.Deduped || again.Handoff.Head != first.Handoff.Head {
		t.Fatalf("retry re-stamped the evidence: %+v then %+v", first.Handoff.Head, again.Handoff.Head)
	}
}

// The real evidence read, against a real worktree with no live agent
// anywhere near it: branch, HEAD, dirty files, commits since the
// merge-base, and the branch-with-no-worktree case.
func TestCaptureWorkHandoffEvidenceReadsARealWorktree(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(cwd string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", cwd}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(cwd, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cwd, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run(repo, "init", "-q", "-b", "main")
	write(repo, "a.go", "package a\n")
	run(repo, "add", "-A")
	run(repo, "commit", "-qm", "base")
	run(repo, "update-ref", "refs/remotes/origin/HEAD", "HEAD")
	wt := filepath.Join(dir, "wt")
	run(repo, "worktree", "add", "-q", "-b", "tj/b-1-client", wt)
	write(wt, "b.go", "package a\n")
	run(wt, "add", "-A")
	run(wt, "commit", "-qm", "retry skeleton")
	write(wt, "a.go", "package a // dirty\n")

	cfg := defaultConfig()
	cfg.Repo, cfg.BranchPrefix = repo, "tj/"
	task := Task{ID: "b-1", Title: "Client", Status: StatusInProgress}
	if got := branchFor(cfg.BranchPrefix, task); got != "tj/b-1-client" {
		t.Fatalf("branchFor = %q; the fixture's branch has to match it", got)
	}
	ev := captureWorkHandoffEvidence(cfg, task)
	if ev.Worktree != wt || ev.Head != run(wt, "rev-parse", "HEAD") || ev.Branch != "tj/b-1-client" {
		t.Fatalf("evidence = %+v", ev)
	}
	for _, want := range []string{"1 uncommitted path(s)", "a.go", "1 commit(s) since the merge-base", "retry skeleton"} {
		if !strings.Contains(ev.Text, want) {
			t.Fatalf("evidence missing %q:\n%s", want, ev.Text)
		}
	}
	// The worktree goes, as it does when a worker dies and something
	// cleans up. The branch still gives a HEAD and commits, and the
	// evidence stops claiming anything about uncommitted work.
	run(repo, "worktree", "remove", "--force", wt)
	ev = captureWorkHandoffEvidence(cfg, task)
	if ev.Worktree != "" || ev.Head == "" || !strings.Contains(ev.Text, "no worktree has it checked out") ||
		strings.Contains(ev.Text, "is clean") {
		t.Fatalf("branch-only evidence = %+v\n%s", ev, ev.Text)
	}
	// Nothing at all, which the recipient hears plainly.
	ev = captureWorkHandoffEvidence(cfg, Task{ID: "b-9", Title: "Gone"})
	if ev.Head != "" || !strings.Contains(ev.Text, "couldn't find the work") {
		t.Fatalf("missing work = %+v", ev)
	}
}

func TestWorkHandoffVerbsAndTheBriefExample(t *testing.T) {
	h := newWorkHandoffFixture(t)
	cfg := defaultConfig()
	for _, kind := range []string{roleImplementer, roleReviewer, roleInvestigator, roleRollout} {
		role, err := cfg.resolveRole(kind)
		if err != nil {
			t.Fatal(err)
		}
		brief := briefForRole(cfg, h.tasks["b-1"], role, "tj/b-1", "/tmp/wt", "/repos/app", "", "", "")
		for _, want := range []string{"quartermaster handoff <id>", "--proven", "--unproven", "--stopped",
			"Leaving work half-done?", "--for 4h", "Keep working"} {
			if !strings.Contains(brief, want) {
				t.Fatalf("%s brief missing %q", kind, want)
			}
		}
		if strings.Contains(brief, "date -u") {
			t.Fatalf("%s brief still computes a deadline in shell", kind)
		}
	}
	h.f.vars[envTask] = "b-1"
	var out bytes.Buffer
	if err := workHandoffCmd(h.henv(), []string{"b-2", "The retry client", "--proven", "tests pass",
		"--unproven", "cancel path", "--stopped", "mid-refactor"}, &out); err != nil {
		t.Fatalf("the brief's command failed: %v (%s)", err, out.String())
	}
	anchors := h.records(messageKindPartialHandoff)
	if len(anchors) != 1 || anchors[0].From.Task != "b-1" {
		t.Fatalf("anchors = %+v", anchors)
	}
	h.f.vars[envTask] = "b-2"
	out.Reset()
	if err := workHandoffCmd(h.henv(), []string{"pickup", anchors[0].ID}, &out); err != nil {
		t.Fatalf("pickup: %v (%s)", err, out.String())
	}
	out.Reset()
	if err := workHandoffCmd(h.henv(), []string{"list", "b-1"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "picked_up, b-1 → b-2") {
		t.Fatalf("list = %s", out.String())
	}
	if _, _, err := cancelMessage(h.f.env, anchors[0].ID, "operator"); err == nil || !strings.Contains(err.Error(), "partial-work handoff") {
		t.Fatalf("cancel anchor: %v", err)
	}
}

// --for and --not-after both work, they don't combine, and a --for retry
// a minute later is the same command rather than a key conflict.
func TestTellForAndNotAfter(t *testing.T) {
	f := newMsgFixture(t)
	f.agents["b-1"] = &Agent{Name: "b-1", Kind: "claude", PaneID: "w1:p1", Status: "working"}
	start := f.now
	if _, err := f.tell(messageSendOpts{Text: "correction", For: 4 * time.Hour, Key: "k-for", By: "coordinator"}); err != nil {
		t.Fatal(err)
	}
	m := f.only()
	if m.NotAfter == nil || !m.NotAfter.Equal(start.Add(4*time.Hour)) {
		t.Fatalf("--for deadline = %v, want %v", m.NotAfter, start.Add(4*time.Hour))
	}
	f.now = f.now.Add(time.Minute)
	if _, err := f.tell(messageSendOpts{Text: "correction", For: 4 * time.Hour, Key: "k-for", By: "coordinator"}); err != nil {
		t.Fatalf("a --for retry conflicted with itself: %v", err)
	}
	if got := f.only(); got.ID != m.ID || !got.NotAfter.Equal(*m.NotAfter) {
		t.Fatalf("retry moved the deadline: %+v", got)
	}
	// A different duration under the same key still conflicts.
	if _, err := f.tell(messageSendOpts{Text: "correction", For: 5 * time.Hour, Key: "k-for", By: "coordinator"}); err == nil {
		t.Fatal("the key didn't bind the duration")
	}
	// --not-after is unchanged, including its refusal of the past.
	until := f.now.Add(2 * time.Hour)
	if _, err := f.tell(messageSendOpts{Text: "absolute", NotAfter: until.UTC().Format(time.RFC3339), Key: "k-abs", By: "coordinator"}); err != nil {
		t.Fatalf("--not-after broke: %v", err)
	}
	if _, err := f.tell(messageSendOpts{Text: "both", For: time.Hour, NotAfter: until.UTC().Format(time.RFC3339)}); err == nil ||
		!strings.Contains(err.Error(), "both set the deadline") {
		t.Fatalf("both flags: %v", err)
	}
	for _, d := range []time.Duration{-time.Hour, 30 * time.Second, 31 * 24 * time.Hour} {
		if _, err := f.tell(messageSendOpts{Text: "bad", For: d}); err == nil {
			t.Fatalf("--for %s was accepted", d)
		}
	}
	if !tellMessageFlagged(messageSendOpts{For: time.Hour}) {
		t.Fatal("--for alone didn't make it a typed message")
	}
}

func TestWorkHandoffMetrics(t *testing.T) {
	now := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	mk := func(state string, plan bool, expired bool, pickupHours int) messageRecord {
		m := messageRecord{Kind: messageKindPartialHandoff, State: state, Plan: plan,
			CreatedAt: now.Add(-72 * time.Hour), From: &qmpActor{Kind: qmpKindWorker, Task: "b-1"}}
		if expired {
			at := m.CreatedAt.Add(24 * time.Hour)
			m.ExpiredAt = &at
		}
		if pickupHours > 0 {
			at := m.CreatedAt.Add(time.Duration(pickupHours) * time.Hour)
			m.SettledAt = &at
		}
		return m
	}
	recs := coordinationRecords{Messages: []messageRecord{
		mk(messagePickedUp, false, false, 3),
		mk(messagePickedUp, true, true, 30), // unclaimed first, then taken
		mk(messageExpired, true, true, 0),
		mk(messageOpen, false, false, 0),
		{Kind: messageKindWorkHandoffDelivery, CreatedAt: now.Add(-time.Hour),
			From: &qmpActor{Kind: qmpKindWorker, Task: "b-1"}},
	}}
	got := computeCoordinationMetrics(recs, nil, now.Add(-14*24*time.Hour), now)
	if got.HandoffsMade != 4 || got.HandoffsPlan != 2 || got.HandoffsPickedUp != 2 ||
		got.HandoffsExpired != 2 || got.HandoffsOpen != 1 || got.WorkerMessages != 0 {
		t.Fatalf("metrics = %+v", got)
	}
	if got.HandoffPickupHours.N != 2 || got.HandoffPickupHours.Max != 30 {
		t.Fatalf("time to pickup = %+v", got.HandoffPickupHours)
	}
	var sb strings.Builder
	renderCoordinationMetrics(&sb, *got, "2026-12-27")
	if !strings.Contains(sb.String(), "Partial-work handoffs: 4 made (2 left on a plan") ||
		!strings.Contains(sb.String(), "doing it again from scratch") {
		t.Fatalf("render:\n%s", sb.String())
	}
}
