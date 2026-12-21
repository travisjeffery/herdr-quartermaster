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

// The fixture's agents get working directories, and touched is a map the
// test fills: cwd -> what git would have said. One test below runs the
// real gitTouched against a real checkout, so the fake isn't the only
// evidence.
type claimFixture struct {
	*broadcastFixture
	touched map[string]string
}

func newClaimFixture(t *testing.T) *claimFixture {
	b := newBroadcastFixture(t)
	c := &claimFixture{broadcastFixture: b, touched: map[string]string{}}
	for id, a := range b.f.agents {
		a.Cwd = "/wt/" + id
	}
	return c
}

func (c *claimFixture) cenv() claimEnv {
	return claimEnv{menv: c.f.env,
		breaker: func(id string) bool { return c.tripped[id] },
		parked:  func(id string) bool { return c.parked[id] },
		touched: func(cwd, file string) (string, bool) {
			what, ok := c.touched[cwd+" "+file]
			return what, ok
		},
		logf: c.t.Logf}
}

func (c *claimFixture) cpass() {
	c.t.Helper()
	var threads []Thread
	for _, task := range c.all() {
		if isActiveStatus(task.Status) {
			threads = append(threads, Thread{Task: task, Agent: c.f.agents[task.ID],
				Prompt: c.prompts[task.ID], HeldWake: c.held[task.ID]})
		}
	}
	if err := claimPass(c.cenv(), tickPass{Now: c.f.now, Threads: threads, AllTasks: c.all(), AgentsComplete: true}); err != nil {
		c.t.Fatalf("claim pass: %v", err)
	}
}

func (c *claimFixture) claim(opts ...func(*claimOpts)) claimResult {
	c.t.Helper()
	o := claimOpts{From: "b-1", Path: "internal/store/ops.go",
		Why: "the client needs a GetMessage the store doesn't expose"}
	for _, fn := range opts {
		fn(&o)
	}
	res, err := requestClaim(c.cenv(), o)
	if err != nil {
		c.t.Fatalf("claim: %v", err)
	}
	return res
}

func (c *claimFixture) lease(task, file string) leaseResult {
	c.t.Helper()
	by := qmpActor{Kind: qmpKindWorker, Task: task}
	res, err := acquireLease(leaseAcquireRequest{
		Resource: claimResource(c.f.env.cfg.repoFor(c.tasks[task]), file), Task: task,
		TTLSeconds: 7200, Purpose: file}, &by, c.f.now)
	if err != nil {
		c.t.Fatalf("lease: %v", err)
	}
	return res
}

func TestClaimRefusals(t *testing.T) {
	c := newClaimFixture(t)
	for _, tc := range []struct {
		name string
		o    claimOpts
		want string
	}{
		{"no why", claimOpts{From: "b-1", Path: "a.go"}, "can't make that call from a filename"},
		{"absolute", claimOpts{From: "b-1", Path: "/etc/a.go", Why: "W"}, "repository-relative"},
		{"escapes", claimOpts{From: "b-1", Path: "../a.go", Why: "W"}, "leaves the repository"},
		{"unrelated owner", claimOpts{From: "b-1", Path: "a.go", Why: "W", Owner: "x-1"}, "may claim against"},
		{"child owner", claimOpts{From: "b-1", Path: "a.go", Why: "W", Owner: "g-1"}, "may claim against"},
	} {
		if _, err := requestClaim(c.cenv(), tc.o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// Nobody owns it: the ticker checks first, asks nobody, and the claimant
// holds an ordinary lease with a fencing token.
func TestClaimUnownedFileIsGranted(t *testing.T) {
	c := newClaimFixture(t)
	res := c.claim()
	if !strings.Contains(res.Line, "don't edit internal/store/ops.go yet") {
		t.Fatalf("claim line = %s", res.Line)
	}
	c.cpass()
	got := c.anchor(res.ID)
	if got.State != messageGranted || got.LeaseID == "" || got.To.Task != "" {
		t.Fatalf("anchor = %+v", got)
	}
	l, err := showLease(got.Resource)
	if err != nil || l.Holder.Task != "b-1" || l.Fencing < 1 || !strings.Contains(l.Purpose, "internal/store/ops.go") {
		t.Fatalf("lease = %+v, %v", l, err)
	}
	if l.ExpiresAt.Sub(c.f.now) != claimDefaultFor {
		t.Fatalf("lease runs %s", l.ExpiresAt.Sub(c.f.now))
	}
	if len(c.records(messageKindClaimDelivery)) != 0 {
		t.Fatalf("somebody was asked about an unowned file")
	}
	if !strings.Contains(strings.Join(c.typedTo("b-1"), "\n"), "is yours") {
		t.Fatalf("claimant wasn't told: %+v", c.f.typed)
	}
	// A partial agent list resolves nothing, because it would call a
	// busy file unowned.
	c2 := newClaimFixture(t)
	res2 := c2.claim()
	if err := claimPass(c2.cenv(), tickPass{Now: c2.f.now, AllTasks: c2.all()}); err != nil {
		t.Fatal(err)
	}
	if got := c2.anchor(res2.ID); got.State != messageOpen {
		t.Fatalf("partial list settled it: %+v", got)
	}
}

// A lease wins over the claimant's guess, and releasing moves the lease
// with the fencing token rising.
func TestClaimLeaseHolderReleases(t *testing.T) {
	c := newClaimFixture(t)
	held := c.lease("b-2", "internal/store/ops.go")
	res := c.claim(func(o *claimOpts) { o.Owner = "p-1" }) // the claimant guessed wrong
	c.cpass()
	got := c.anchor(res.ID)
	if got.To.Task != "b-2" || !strings.Contains(got.Evidence, "holds lease "+held.ID) {
		t.Fatalf("owner = %+v", got)
	}
	typed := c.typedTo("b-2")
	if len(typed) != 1 {
		t.Fatalf("owner copies = %+v", typed)
	}
	for _, want := range []string{"hasn't touched it", "quartermaster claim release " + res.ID,
		"quartermaster claim keep " + res.ID, "--reason", "not an instruction"} {
		if !strings.Contains(typed[0], want) {
			t.Fatalf("copy missing %q:\n%s", want, typed[0])
		}
	}
	c.cpass()
	if len(c.typedTo("b-2")) != 1 {
		t.Fatalf("asked twice")
	}
	// Only the owner answers, and keeping needs its reason.
	if _, err := respondClaim(c.cenv(), claimRespondOpts{ID: res.ID,
		Actor: qmpActor{Kind: qmpKindWorker, Task: "x-1"}}); err == nil || !strings.Contains(err.Error(), "b-2's to answer") {
		t.Fatalf("bystander: %v", err)
	}
	if _, err := respondClaim(c.cenv(), claimRespondOpts{ID: res.ID, Keep: true,
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-2"}}); err == nil || !strings.Contains(err.Error(), "needs --reason") {
		t.Fatalf("reasonless keep: %v", err)
	}
	c.f.now = c.f.now.Add(7 * time.Minute)
	out, err := respondClaim(c.cenv(), claimRespondOpts{ID: res.ID,
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-2"}})
	if err != nil || out.Status != messageReleased {
		t.Fatalf("release = %+v, %v", out, err)
	}
	l, _ := showLease(got.Resource)
	if l.Holder.Task != "b-1" || l.Fencing <= held.Fencing || l.ID == held.ID {
		t.Fatalf("lease didn't move cleanly: %+v (was %+v)", l, held)
	}
	for _, id := range []string{"b-1", "b-2"} {
		if !strings.Contains(c.tasks[id].Notes, "CLAIM-RELEASED "+res.ID) {
			t.Fatalf("%s notes = %q", id, c.tasks[id].Notes)
		}
	}
	if items, _ := readInbox(); len(items) != 0 {
		t.Fatalf("an ordinary release escalated: %+v", items)
	}
}

// The common case: no lease anywhere, boundaries in task text. A dirty
// worktree decides who gets asked, and a release against a file the
// owner's task names surfaces to the coordinator.
func TestClaimDirtyWorktreeAndExplicitBoundary(t *testing.T) {
	c := newClaimFixture(t)
	c.touched["/wt/b-2 internal/store/ops.go"] = "has it dirty in its worktree"
	c.edit("b-2", func(x *Task) { x.Description = "Own internal/store/ops.go and the store interface." })
	res := c.claim()
	c.cpass()
	got := c.anchor(res.ID)
	if got.To.Task != "b-2" || !got.Boundary || !strings.Contains(got.Evidence, "dirty in its worktree") {
		t.Fatalf("owner = %+v", got)
	}
	if !strings.Contains(c.typedTo("b-2")[0], "the plan assigned it to you") {
		t.Fatalf("the owner wasn't told about its boundary:\n%s", c.typedTo("b-2")[0])
	}
	if _, err := respondClaim(c.cenv(), claimRespondOpts{ID: res.ID,
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-2"}}); err != nil {
		t.Fatal(err)
	}
	items, _ := readInbox()
	if len(items) != 1 || items[0].Kind != EventClaimBoundary ||
		!strings.Contains(items[0].Summary, "doesn't rewrite a plan") {
		t.Fatalf("boundary didn't surface: %+v", items)
	}
	if !strings.Contains(strings.Join(c.typedTo("b-1"), "\n"), "isn't in yours") {
		t.Fatalf("claimant wasn't warned about uncommitted work")
	}

	// Task text alone, when exactly one related task names the file.
	c2 := newClaimFixture(t)
	c2.edit("b-2", func(x *Task) { x.Description = "Own internal/store/ops.go." })
	res2 := c2.claim()
	c2.cpass()
	if got := c2.anchor(res2.ID); got.To.Task != "b-2" || !strings.Contains(got.Evidence, "only related task that names") {
		t.Fatalf("task-text owner = %+v", got)
	}
	// Two tasks naming it is a plan that doesn't say.
	c3 := newClaimFixture(t)
	c3.edit("b-2", func(x *Task) { x.Description = "Own internal/store/ops.go." })
	c3.edit("p-1", func(x *Task) { x.Description = "internal/store/ops.go is shared." })
	res3 := c3.claim()
	c3.cpass()
	if got := c3.anchor(res3.ID); got.State != messageGranted {
		t.Fatalf("ambiguous text picked an owner: %+v", got)
	}
}

func TestClaimKeptWithAReason(t *testing.T) {
	c := newClaimFixture(t)
	c.lease("b-2", "internal/store/ops.go")
	res := c.claim()
	c.cpass()
	out, err := respondClaim(c.cenv(), claimRespondOpts{ID: res.ID, Keep: true,
		Reason: "the interface is half-migrated; I'll be out after the next commit, about an hour",
		Actor:  qmpActor{Kind: qmpKindWorker, Task: "b-2"}})
	if err != nil || out.Status != messageKept {
		t.Fatalf("keep = %+v, %v", out, err)
	}
	l, _ := showLease(c.anchor(res.ID).Resource)
	if l.Holder.Task != "b-2" {
		t.Fatalf("keeping moved the lease: %+v", l)
	}
	typed := strings.Join(c.typedTo("b-1"), "\n")
	if !strings.Contains(typed, "half-migrated") || !strings.Contains(typed, "Don't edit the file") {
		t.Fatalf("claimant got:\n%s", typed)
	}
	// Settled, so the file can be claimed again later.
	if _, err := requestClaim(c.cenv(), claimOpts{From: "b-1", Path: "internal/store/ops.go", Why: "again"}); err != nil {
		t.Fatalf("reclaim after keep: %v", err)
	}
}

// A parked owner is never woken, and the claim still ends: expiry, one
// coordinator item, and the claimant told the file isn't theirs.
func TestClaimParkedOwnerExpiresWithoutBeingWoken(t *testing.T) {
	states := map[string]func(*claimFixture){
		"parked":     func(c *claimFixture) { c.parked["b-2"] = true },
		"breaker":    func(c *claimFixture) { c.tripped["b-2"] = true },
		"held wake":  func(c *claimFixture) { c.held["b-2"] = true },
		"needs_me":   func(c *claimFixture) { c.edit("b-2", func(x *Task) { x.Status = StatusNeedsMe }) },
		"blocked":    func(c *claimFixture) { c.edit("b-2", func(x *Task) { x.Status = StatusBlocked }) },
		"hold label": func(c *claimFixture) { c.edit("b-2", func(x *Task) { x.Labels = []string{"hold"} }) },
		"no worker":  func(c *claimFixture) { delete(c.f.agents, "b-2") },
		"deferred": func(c *claimFixture) {
			c.edit("b-2", func(x *Task) { u := c.f.now.Add(time.Hour); x.DeferUntil = &u })
		},
	}
	for name, arrange := range states {
		t.Run(name, func(t *testing.T) {
			c := newClaimFixture(t)
			c.lease("b-2", "internal/store/ops.go")
			arrange(c)
			res := c.claim()
			c.cpass()
			if len(c.typedTo("b-2")) != 0 {
				t.Fatalf("an ineligible owner was interrupted: %+v", c.f.typed)
			}
			c.f.now = c.f.now.Add(claimDefaultWithin)
			c.cpass()
			if got := c.anchor(res.ID); got.State != messageExpired {
				t.Fatalf("claim hung: %+v", got)
			}
			if len(c.typedTo("b-2")) != 0 {
				t.Fatalf("the expiry woke the owner")
			}
			items, _ := readInbox()
			if len(items) != 1 || items[0].Kind != EventClaimExpired {
				t.Fatalf("inbox = %+v", items)
			}
			if !strings.Contains(strings.Join(c.typedTo("b-1"), "\n"), "isn't yours") {
				t.Fatalf("claimant wasn't told")
			}
			// The lease is still the owner's: expiry never steals a file.
			l, _ := showLease(c.anchor(res.ID).Resource)
			if l.Holder.Task != "b-2" {
				t.Fatalf("expiry took the lease: %+v", l)
			}
		})
	}
}

func TestClaimTwoClaimantsAndClosures(t *testing.T) {
	c := newClaimFixture(t)
	c.lease("b-2", "internal/store/ops.go")
	res := c.claim()
	if _, err := requestClaim(c.cenv(), claimOpts{From: "p-1", Path: "internal/store/ops.go", Why: "me too"}); err == nil ||
		!strings.Contains(err.Error(), "one open claim a file") || !strings.Contains(err.Error(), res.ID) {
		t.Fatalf("second claimant: %v", err)
	}
	// An owner who closes grants it at once, well before the deadline.
	c.cpass()
	c.edit("b-2", func(x *Task) { x.Status = StatusClosed })
	c.f.now = c.f.now.Add(time.Minute)
	c.cpass()
	if got := c.anchor(res.ID); got.State != messageGranted || got.LeaseID == "" {
		t.Fatalf("closed owner = %+v", got)
	}

	c2 := newClaimFixture(t)
	c2.lease("b-2", "internal/store/ops.go")
	res2 := c2.claim()
	c2.cpass()
	c2.edit("b-1", func(x *Task) { x.Status = StatusClosed })
	c2.cpass()
	if got := c2.anchor(res2.ID); got.State != messageExpired {
		t.Fatalf("closed claimant = %+v", got)
	}
}

// The real git evidence, against a real checkout: dirty, committed on the
// branch, and untouched.
func TestGitTouchedReadsARealWorktree(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	write("a.go", "package a\n")
	write("b.go", "package a\n")
	write("c.go", "package a\n")
	run("add", "-A")
	run("commit", "-qm", "base")
	run("update-ref", "refs/remotes/origin/HEAD", "HEAD")
	run("checkout", "-qb", "tj/b-2")
	write("b.go", "package a // committed\n")
	run("commit", "-qam", "branch work")
	write("a.go", "package a // dirty\n")

	if what, ok := gitTouched(dir, "a.go"); !ok || !strings.Contains(what, "dirty") {
		t.Fatalf("dirty = %q, %v", what, ok)
	}
	if what, ok := gitTouched(dir, "b.go"); !ok || !strings.Contains(what, "commit on its branch") {
		t.Fatalf("committed = %q, %v", what, ok)
	}
	if _, ok := gitTouched(dir, "c.go"); ok {
		t.Fatalf("an untouched file counted as touched")
	}
	if _, ok := gitTouched("", "a.go"); ok {
		t.Fatalf("no worktree counted")
	}
}

func TestClaimVerbsAndTheBriefExample(t *testing.T) {
	c := newClaimFixture(t)
	cfg := defaultConfig()
	for _, kind := range []string{roleImplementer, roleReviewer, roleInvestigator, roleRollout} {
		role, err := cfg.resolveRole(kind)
		if err != nil {
			t.Fatal(err)
		}
		brief := briefForRole(cfg, c.tasks["b-1"], role, "tj/b-1", "/tmp/wt", "/repos/app", "", "", "")
		for _, want := range []string{"quartermaster claim <path>", "--why", "sibling's file",
			"checks leases/worktrees first", "Keep working"} {
			if !strings.Contains(brief, want) {
				t.Fatalf("%s brief missing %q", kind, want)
			}
		}
	}
	c.lease("b-2", "internal/store/ops.go")
	c.f.vars[envTask] = "b-1"
	var out bytes.Buffer
	if err := claimCmd(c.cenv(), []string{"internal/store/ops.go", "--why", "the client needs GetMessage"}, &out); err != nil {
		t.Fatalf("the brief's command failed: %v (%s)", err, out.String())
	}
	anchors := c.records(messageKindFileClaim)
	if len(anchors) != 1 || anchors[0].From.Task != "b-1" {
		t.Fatalf("anchors = %+v", anchors)
	}
	c.cpass()
	c.f.vars[envTask] = "b-2"
	out.Reset()
	if err := claimCmd(c.cenv(), []string{"release", anchors[0].ID}, &out); err != nil {
		t.Fatalf("release: %v (%s)", err, out.String())
	}
	out.Reset()
	if err := claimCmd(c.cenv(), []string{"list", "b-1"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "released, internal/store/ops.go") {
		t.Fatalf("list = %s", out.String())
	}
	if _, _, err := cancelMessage(c.f.env, anchors[0].ID, "operator"); err == nil || !strings.Contains(err.Error(), "file claim") {
		t.Fatalf("cancel anchor: %v", err)
	}
}

func TestClaimMetrics(t *testing.T) {
	now := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	mk := func(state string, boundary bool, minutes int) messageRecord {
		m := messageRecord{Kind: messageKindFileClaim, State: state, Boundary: boundary,
			CreatedAt: now.Add(-time.Hour), From: &qmpActor{Kind: qmpKindWorker, Task: "b-1"}}
		if minutes > 0 {
			at := m.CreatedAt.Add(time.Duration(minutes) * time.Minute)
			m.SettledAt = &at
		}
		return m
	}
	recs := coordinationRecords{Messages: []messageRecord{
		mk(messageGranted, false, 1), mk(messageReleased, true, 7), mk(messageKept, false, 13),
		mk(messageExpired, false, 30), mk(messageOpen, false, 0),
		{Kind: messageKindClaimDelivery, CreatedAt: now.Add(-time.Hour),
			From: &qmpActor{Kind: qmpKindWorker, Task: "b-1"}},
	}}
	got := computeCoordinationMetrics(recs, nil, now.Add(-14*24*time.Hour), now)
	if got.ClaimsMade != 5 || got.ClaimsGranted != 1 || got.ClaimsReleased != 1 || got.ClaimsKept != 1 ||
		got.ClaimsExpired != 1 || got.ClaimsOpen != 1 || got.ClaimsBoundaries != 1 || got.WorkerMessages != 0 {
		t.Fatalf("metrics = %+v", got)
	}
	if got.ClaimAnswerMinutes.N != 2 || got.ClaimAnswerMinutes.Max != 13 {
		t.Fatalf("time to answer should cover owners who answered: %+v", got.ClaimAnswerMinutes)
	}
	var sb strings.Builder
	renderCoordinationMetrics(&sb, *got, "2026-12-27")
	if !strings.Contains(sb.String(), "File claims: 5 made, 1 granted") {
		t.Fatalf("render:\n%s", sb.String())
	}
}
