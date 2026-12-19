package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// leaseTickPass runs the lease hook alone over the pass p, the way the
// ticker runs it after its other work.
func (ct *coordTest) leaseTick(p tickPass) {
	ct.t.Helper()
	env := ct.watch
	tk := Ticker{cfg: defaultConfig(), watchEnv: &env, log: log.New(io.Discard, "", 0)}
	if err := leaseTickHook(tk, p); err != nil {
		ct.t.Fatal(err)
	}
}

// tickPassOf is the pass the ticker would hand its hooks: the fixture's
// non-closed tasks and its workers, every agent listed.
func (ct *coordTest) tickPassOf() tickPass {
	p := tickPass{Now: ct.now, Agents: map[string]Agent{}, AgentsComplete: true}
	for _, b := range ct.tasks {
		if b.Status == StatusClosed {
			continue
		}
		p.AllTasks = append(p.AllTasks, b)
		if isActiveStatus(b.Status) {
			th := Thread{Task: b}
			if a, ok := ct.agents[agentName(b.ID)]; ok {
				th.Agent = &a
			}
			p.Threads = append(p.Threads, th)
		}
	}
	for k, a := range ct.agents {
		p.Agents[k] = a
	}
	return p
}

// The acceptance case: of two concurrent acquires of one resource, one
// holds it and the other exits 12 lease_held naming the holder and expiry.
func TestLeaseConcurrentAcquire(t *testing.T) {
	ct := newCoordTest(t)
	for round := range 10 {
		resource := "iac:x"
		if round > 0 {
			resource = "iac:x-" + string(rune('a'+round))
		}
		type result struct {
			task string
			out  string
			code int
		}
		results := make(chan result, 2)
		var start sync.WaitGroup
		start.Add(1)
		for _, task := range []string{"task-a", "task-b"} {
			go func() {
				start.Wait()
				var out bytes.Buffer
				e := coordCmdEnv{Cfg: defaultConfig(), Watch: ct.watch, Getenv: func(string) string { return "" }, Stdout: &out}
				err := leaseCmd(e, []string{"acquire", resource, "--task", task, "--ttl", "45m", "--purpose", "Stack apply, stage 1.", "--json"})
				results <- result{task, out.String(), exitCodeOf(err)}
			}()
		}
		start.Done()
		got := []result{<-results, <-results}
		var winner, loser result
		switch {
		case got[0].code == 0 && got[1].code == qmpExitConflict:
			winner, loser = got[0], got[1]
		case got[1].code == 0 && got[0].code == qmpExitConflict:
			winner, loser = got[1], got[0]
		default:
			t.Fatalf("round %d: exits %d and %d, want 0 and 12:\n%s\n%s", round, got[0].code, got[1].code, got[0].out, got[1].out)
		}
		var held leaseResult
		if err := json.Unmarshal([]byte(winner.out), &held); err != nil || held.Outcome != "acquired" || held.Holder.Task != winner.task || held.State != leaseHeld {
			t.Fatalf("winner printed %q (%v)", winner.out, err)
		}
		var env struct {
			Error qmpError `json:"error"`
		}
		if err := json.Unmarshal([]byte(loser.out), &env); err != nil {
			t.Fatalf("loser printed %q", loser.out)
		}
		e := env.Error
		holder, _ := e.Details["holder"].(map[string]any)
		if e.Code != qmpLeaseHeld || !e.Retryable || holder["task"] != winner.task || e.Details["lease"] != held.ID ||
			e.Details["expires_at"] != held.ExpiresAt.UTC().Format(time.RFC3339) || e.Details["purpose"] != "Stack apply, stage 1." ||
			!strings.Contains(e.Message, winner.task) || !strings.Contains(e.Message, held.ExpiresAt.UTC().Format(time.RFC3339)) {
			t.Fatalf("round %d: lease_held = %+v, holder %+v", round, e, held)
		}
	}
}

// The fencing token strictly rises across release, expiry and re-acquire,
// and survives the lease record being lost.
func TestLeaseFencingRises(t *testing.T) {
	ct := newCoordTest(t)
	var tokens []int64
	acquire := func(task string) leaseResult {
		t.Helper()
		var r leaseResult
		ct.as(task).ok(&r, "lease", "acquire", "iac:x", "--ttl", "10m")
		if r.Outcome != "acquired" {
			t.Fatalf("acquire = %+v", r)
		}
		tokens = append(tokens, r.Fencing)
		return r
	}
	l1 := acquire("task-a")
	var rel leaseResult
	ct.as("task-a").ok(&rel, "lease", "release", l1.ID)
	if rel.Outcome != "released" || rel.State != leaseReleased || rel.EndReason != leaseEndReleased {
		t.Fatalf("release = %+v", rel)
	}
	acquire("task-b")
	// The ticker expires it at its TTL.
	ct.now = ct.now.Add(11 * time.Minute)
	ct.leaseTick(ct.tickPassOf())
	if l, _ := showLease("iac:x"); l.State != leaseExpired || l.EndReason != leaseEndTTL {
		t.Fatalf("after TTL = %+v", l)
	}
	acquire("task-c")
	// Past its expiry before the ticker runs, it is taken all the same.
	ct.now = ct.now.Add(11 * time.Minute)
	acquire("task-a")
	// The lease record lost: the fence still rises.
	if err := os.Remove(filepath.Join(leaseDirFor("iac:x"), "lease.json")); err != nil {
		t.Fatal(err)
	}
	ct.now = ct.now.Add(11 * time.Minute)
	acquire("task-b")
	for i := 1; i < len(tokens); i++ {
		if tokens[i] <= tokens[i-1] {
			t.Fatalf("fencing tokens %v do not strictly rise", tokens)
		}
	}
	events, err := readLeaseEvents(leaseDirFor("iac:x"))
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Event)
	}
	if strings.Join(kinds, " ") != "acquired released acquired expired acquired expired acquired acquired" {
		t.Fatalf("events = %q", kinds)
	}
	// A fence that does not parse refuses rather than guess.
	if err := os.WriteFile(filepath.Join(leaseDirFor("iac:y"), "fence"), []byte("x\n"), 0o600); err == nil {
		t.Fatal("wrote a fence into a resource directory that does not exist")
	}
	_ = os.MkdirAll(leaseDirFor("iac:y"), 0o700)
	_ = os.WriteFile(filepath.Join(leaseDirFor("iac:y"), "fence"), []byte("x\n"), 0o600)
	if _, code, _ := ct.as("task-a").run("lease", "acquire", "iac:y"); code == 0 {
		t.Fatal("acquired over a corrupt fence")
	}
}

// The acceptance case: a lease whose holder's task closes is released on
// the next ticker pass, and the worker that asked with --wait is woken.
func TestLeaseHolderClosedReleasedAndWaiterWoken(t *testing.T) {
	tk, st, _ := inboxTickerFixture(t)
	now := time.Now().UTC()
	tasks := map[string]Task{
		"task-a": {ID: "task-a", Status: StatusInProgress},
		"task-b": {ID: "task-b", Status: StatusInProgress},
	}
	env, _, tells := testWatchEnv(t, &now, tasks)
	tk.watchEnv = &env
	tk.now = func() time.Time { return now }
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-a","status":"in_progress"},{"id":"task-b","status":"in_progress"}]`)
	t.Setenv("FAKE_LOCAL_AGENTS", `[{"name":"task-a","agent":"pi","agent_status":"working","pane_id":"w1:p1"},{"name":"task-b","agent":"pi","agent_status":"idle","pane_id":"w1:p2"}]`)
	run := func(task string, args ...string) (string, int) {
		t.Helper()
		var out bytes.Buffer
		e := coordCmdEnv{Cfg: tk.cfg, Watch: env, Stdout: &out, Getenv: func(k string) string {
			if k == "QUARTERMASTER_BEAD" {
				return task
			}
			return ""
		}}
		err := leaseCmd(e, append(args, "--json"))
		return out.String(), exitCodeOf(err)
	}
	out, code := run("task-a", "acquire", "iac:x", "--purpose", "Apply stage 1.")
	var held leaseResult
	if code != 0 || json.Unmarshal([]byte(out), &held) != nil {
		t.Fatalf("acquire = %d %s", code, out)
	}
	out, code = run("task-b", "acquire", "iac:x", "--wait")
	if code != qmpExitConflict || !strings.Contains(out, `"code":"lease_held"`) || !strings.Contains(out, `"watch":"`) {
		t.Fatalf("acquire --wait = %d %s", code, out)
	}
	// Asking again waits on the same watch.
	if out2, _ := run("task-b", "acquire", "iac:x", "--wait"); !strings.Contains(out2, "was already waiting") {
		t.Fatalf("second wait = %s", out2)
	}

	// A pass while the holder works changes nothing.
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	if l, _ := showLease("iac:x"); l.State != leaseHeld || len(*tells) != 0 {
		t.Fatalf("lease %+v, tells %q", l, *tells)
	}

	// task-a closes: the next pass releases its lease and wakes task-b.
	tasks["task-a"] = Task{ID: "task-a", Status: StatusClosed}
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-b","status":"in_progress"}]`)
	now = now.Add(15 * time.Second)
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	l, _ := showLease("iac:x")
	if l.State != leaseReleased || l.EndReason != leaseEndHolderClosed || l.EndedAt == nil {
		t.Fatalf("after the holder closed: %+v", l)
	}
	if len(*tells) != 1 || !strings.HasPrefix((*tells)[0], "task-b@") || !strings.Contains((*tells)[0], "iac:x is free") ||
		!strings.Contains((*tells)[0], held.ID) || strings.Contains((*tells)[0], "Apply stage 1") {
		t.Fatalf("tells = %q", *tells)
	}
	for range 2 {
		now = now.Add(15 * time.Second)
		if err := tk.once(st); err != nil {
			t.Fatal(err)
		}
	}
	if len(*tells) != 1 {
		t.Fatalf("woken again: %q", *tells)
	}
	// The waiter takes it, under a higher token.
	out, code = run("task-b", "acquire", "iac:x")
	var next leaseResult
	if code != 0 || json.Unmarshal([]byte(out), &next) != nil || next.Fencing <= held.Fencing {
		t.Fatalf("re-acquire = %d %s", code, out)
	}
	// Waiting again while task-a holds it, then taking it once free, the
	// wait is settled by the acquire and never wakes task-b.
	if _, code := run("task-b", "release", next.ID); code != 0 {
		t.Fatal(code)
	}
	if _, code := run("task-a", "acquire", "iac:x", "--task", "task-a"); code != 0 {
		t.Fatal(code)
	}
	if _, code := run("task-b", "acquire", "iac:x", "--wait"); code != qmpExitConflict {
		t.Fatal(code)
	}
	cur, _ := showLease("iac:x")
	if _, code := run("task-a", "release", cur.ID); code != 0 {
		t.Fatal(code)
	}
	if _, code := run("task-b", "acquire", "iac:x"); code != 0 {
		t.Fatal(code)
	}
	ws, _ := loadWatches()
	active := 0
	for _, w := range ws {
		if w.Status == WatchStatusActive {
			active++
		}
	}
	now = now.Add(15 * time.Second)
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	if active != 0 || len(*tells) != 1 {
		t.Fatalf("after taking it itself: %d active waits, tells %q", active, *tells)
	}
	// The release is in the journal as a protocol event.
	recs, _ := readJournal(time.Time{})
	found := false
	for _, r := range recs {
		found = found || (r.Kind == journalQMP && r.Action == qmpEventLeaseReleased && strings.Contains(r.Text, leaseEndHolderClosed))
	}
	if !found {
		t.Fatalf("no lease.released event in %+v", recs)
	}
}

// A holder whose worker is gone keeps its lease through the grace period,
// keeps it if the worker comes back, and loses it once gone past the grace.
// Tasks on another host or owned by the headless coordinator are never
// judged gone, and a missing task is.
func TestLeaseHolderLiveness(t *testing.T) {
	ct := newCoordTest(t)
	ct.as("task-a").ok(nil, "lease", "acquire", "iac:x", "--ttl", "2h")
	ct.leaseTick(ct.tickPassOf())
	l, _ := showLease("iac:x")
	if l.State != leaseHeld || l.HolderMissingSince == nil || !l.HolderMissingSince.Equal(ct.now) {
		t.Fatalf("first sight of a gone worker: %+v", l)
	}
	// Back within the grace: forgiven.
	ct.now = ct.now.Add(10 * time.Minute)
	ct.idle("task-a")
	ct.leaseTick(ct.tickPassOf())
	if l, _ = showLease("iac:x"); l.State != leaseHeld || l.HolderMissingSince != nil {
		t.Fatalf("worker back: %+v", l)
	}
	// Agents not all listed: nothing is decided.
	delete(ct.agents, agentName("task-a"))
	p := ct.tickPassOf()
	p.AgentsComplete = false
	ct.leaseTick(p)
	if l, _ = showLease("iac:x"); l.HolderMissingSince != nil {
		t.Fatalf("judged gone on a partial listing: %+v", l)
	}
	ct.leaseTick(ct.tickPassOf())
	ct.now = ct.now.Add(leaseHolderGrace - time.Second)
	ct.leaseTick(ct.tickPassOf())
	if l, _ = showLease("iac:x"); l.State != leaseHeld {
		t.Fatalf("released inside the grace: %+v", l)
	}
	ct.now = ct.now.Add(time.Second)
	ct.leaseTick(ct.tickPassOf())
	if l, _ = showLease("iac:x"); l.State != leaseReleased || l.EndReason != leaseEndHolderGone {
		t.Fatalf("past the grace: %+v", l)
	}

	// Another host's worker is not listed here: never judged gone.
	remote := ct.tasks["task-b"]
	remote.Labels = []string{hostLabel + "other-host"}
	ct.tasks["task-b"] = remote
	ct.as("task-b").ok(nil, "lease", "acquire", "iac:y", "--ttl", "2h")
	for range 3 {
		ct.now = ct.now.Add(leaseHolderGrace)
		ct.leaseTick(ct.tickPassOf())
	}
	if l, _ = showLease("iac:y"); l.State != leaseHeld || l.HolderMissingSince != nil {
		t.Fatalf("a remote holder was judged gone: %+v", l)
	}

	// A holder task that does not exist.
	ct.as("").ok(nil, "lease", "acquire", "iac:z", "--task", "task-ghost")
	ct.leaseTick(ct.tickPassOf())
	if l, _ = showLease("iac:z"); l.State != leaseReleased || l.EndReason != leaseEndHolderMissing {
		t.Fatalf("missing holder: %+v", l)
	}
}

func TestLeaseRenewReleaseShow(t *testing.T) {
	ct := newCoordTest(t)
	var l leaseResult
	ct.as("task-a").ok(&l, "lease", "acquire", "deploy:app", "--ttl", "20m", "--purpose", "Roll the app.")
	if !qmpValidID(qmpIDLease, l.ID) || l.TTLSeconds != 1200 || !l.ExpiresAt.Equal(t0.Add(20*time.Minute)) {
		t.Fatalf("acquire = %+v", l)
	}
	var again leaseResult
	ct.as("task-a").ok(&again, "lease", "acquire", "deploy:app")
	if again.Outcome != "already_held" || again.ID != l.ID || again.Fencing != l.Fencing {
		t.Fatalf("holder asking again = %+v", again)
	}

	ct.now = ct.now.Add(15 * time.Minute)
	var r leaseResult
	ct.as("task-a").ok(&r, "lease", "renew", l.ID)
	if r.Outcome != "renewed" || !r.ExpiresAt.Equal(ct.now.Add(20*time.Minute)) || r.Fencing != l.Fencing {
		t.Fatalf("renew = %+v", r)
	}
	ct.as("task-a").ok(&r, "lease", "renew", l.ID, "--ttl", "1h")
	if !r.ExpiresAt.Equal(ct.now.Add(time.Hour)) {
		t.Fatalf("renew --ttl = %+v", r)
	}
	ct.as("task-b").fails(qmpNotAuthorized, "lease", "renew", l.ID)
	ct.as("task-b").fails(qmpNotAuthorized, "lease", "release", l.ID)
	ct.as("task-a").fails(qmpNotAuthorized, "lease", "release", l.ID, "--task", "task-b")
	ct.as("task-a").fails(qmpInvalidRequest, "lease", "renew", l.ID, "--ttl", "48h")
	ct.as("task-a").fails(qmpInvalidRequest, "lease", "acquire", "IAC:Bad")
	ct.as("task-a").fails(qmpInvalidRequest, "lease", "acquire", "iac:x", "--ttl", "10s")
	ct.as("task-a").fails(qmpInvalidRequest, "lease", "release", "not-an-id")
	ct.as("task-a").fails(qmpNotFound, "lease", "release", "lse-000000000000")
	ct.fails(qmpNotFound, "lease", "show", "iac:never")

	var shown leaseRecord
	ct.ok(&shown, "lease", "show", "deploy:app")
	if shown.ID != l.ID || shown.Purpose != "Roll the app." {
		t.Fatalf("show = %+v", shown)
	}
	out, _, _ := ct.run("lease", "show")
	if !strings.HasPrefix(out, "deploy:app  held by task-a until ") || !strings.Contains(out, l.ID) {
		t.Fatalf("show all = %q", out)
	}

	ct.as("task-a").ok(&r, "lease", "release", l.ID)
	if r.Outcome != "released" {
		t.Fatalf("release = %+v", r)
	}
	ct.as("task-a").ok(&r, "lease", "release", l.ID)
	if r.Outcome != "already_ended" {
		t.Fatalf("release again = %+v", r)
	}
	ct.as("task-a").fails(qmpNotFound, "lease", "renew", l.ID)

	// An old id, once the resource has moved on, ends quietly for its
	// holder and is refused to anyone else.
	ct.as("task-b").ok(nil, "lease", "acquire", "deploy:app")
	ct.as("task-a").ok(&r, "lease", "release", l.ID)
	if r.Outcome != "already_ended" || r.Resource != "deploy:app" {
		t.Fatalf("release of a superseded id = %+v", r)
	}
	ct.as("task-c").fails(qmpNotAuthorized, "lease", "release", l.ID)
	ct.as("task-a").fails(qmpNotFound, "lease", "renew", l.ID)

	// A renew past expiry marks it expired and refuses.
	var b leaseResult
	ct.as("task-b").ok(&b, "lease", "show", "deploy:app")
	ct.now = ct.now.Add(31 * time.Minute)
	e := ct.as("task-b").fails(qmpNotFound, "lease", "renew", b.ID)
	if e.Details["state"] != leaseExpired {
		t.Fatalf("renew past expiry = %+v", e)
	}

	// A worker holds only for its own task.
	ct.as("task-a").fails(qmpNotAuthorized, "lease", "acquire", "iac:x", "--task", "task-b")
	ct.as("").fails(qmpInvalidRequest, "lease", "acquire", "iac:x")
}

// A keyed acquire runs once.
func TestLeaseAcquireIdempotent(t *testing.T) {
	ct := newCoordTest(t).as("task-a")
	var first, again leaseResult
	ct.ok(&first, "lease", "acquire", "ci:release", "--key", "release-ci-1")
	ct.ok(&again, "lease", "acquire", "ci:release", "--key", "release-ci-1")
	if !again.Deduped || again.ID != first.ID || again.Fencing != first.Fencing {
		t.Fatalf("again = %+v", again)
	}
	ct.fails(qmpKeyConflict, "lease", "acquire", "ci:other", "--key", "release-ci-1")
	// A refused keyed acquire leaves the key free.
	ct.as("task-b").fails(qmpLeaseHeld, "lease", "acquire", "ci:release", "--key", "b-1")
	ct.as("task-a").ok(nil, "lease", "release", first.ID)
	var b leaseResult
	ct.as("task-b").ok(&b, "lease", "acquire", "ci:release", "--key", "b-1")
	if b.Outcome != "acquired" || b.Deduped {
		t.Fatalf("b = %+v", b)
	}
}

// The registered command exits 12 through main for a held resource.
func TestLeaseCommandRegistered(t *testing.T) {
	cmdRegistryConfig(t)
	t.Setenv("QUARTERMASTER_BEAD", "")
	if err := run([]string{"lease", "acquire", "iac:x", "--task", "task-a"}); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"lease", "acquire", "iac:x", "--task", "task-b"})
	if exitCodeOf(err) != qmpExitConflict || !strings.Contains(err.Error(), "held by task-a") {
		t.Fatalf("second acquire = %v (exit %d)", err, exitCodeOf(err))
	}
}

// With no signals or leases, a ticker pass with the lease hook leaves the
// state directory byte-identical: the no-hook golden, less the fixture's
// signal and lease files, and no new directory.
func TestLeaseTickNoopWithoutLeases(t *testing.T) {
	withNoTickHooks(t)
	registerTickHook(tickHook{Name: "leases", Run: leaseTickHook})
	tk, st, _ := inboxTickerFixture(t)
	state := t.TempDir()
	copyStateTree(t, tickNoopFixture, state)
	for _, d := range []string{"signals", "leases"} {
		if err := os.RemoveAll(filepath.Join(state, d)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-one","title":"Bump the example chart","status":"in_progress"},{"id":"task-two","title":"Apply the example stack","status":"needs_me","notes":"QUESTION: Apply the plan, or hold?\nOPTIONS:\n1. Apply\n2. Hold\nCLASS: 6 — apply to a dev stack"}]`)
	tk.now = func() time.Time { return tickNoopNow }
	var wantDirs []string
	for _, d := range stateDirs(t, tickNoopGolden) {
		if d != "signals" && d != "leases" && !strings.HasPrefix(d, "signals/") && !strings.HasPrefix(d, "leases/") {
			wantDirs = append(wantDirs, d)
		}
	}
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	got := readStateTree(t, state)
	want := readStateTree(t, tickNoopGolden)
	for name := range want {
		if strings.HasPrefix(name, "signals/") || strings.HasPrefix(name, "leases/") {
			delete(want, name)
		}
	}
	for name, w := range want {
		if g, ok := got[name]; !ok || !compatOldEqual(g, w) {
			t.Errorf("%s changed or removed:\n got: %s\nwant: %s", name, g, w)
		}
	}
	for name := range got {
		if strings.HasPrefix(name, "events/") {
			continue
		}
		if _, ok := want[name]; !ok {
			t.Errorf("%s: the pass created it", name)
		}
	}
	var gotDirs []string
	for _, d := range stateDirs(t, state) {
		if d != "events" && !strings.HasPrefix(d, "events/") {
			gotDirs = append(gotDirs, d)
		}
	}
	if strings.Join(gotDirs, " ") != strings.Join(wantDirs, " ") {
		t.Errorf("directories = %q, want %q", gotDirs, wantDirs)
	}
}

// With the fixture's lease past its expiry, the same pass expires it.
func TestLeaseTickExpiresFixtureLease(t *testing.T) {
	withNoTickHooks(t)
	registerTickHook(tickHook{Name: "leases", Run: leaseTickHook})
	tk, st, _ := inboxTickerFixture(t)
	state := t.TempDir()
	copyStateTree(t, tickNoopFixture, state)
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	// The fixture names its lease directory by a short stand-in, not by
	// the resource's hash: a directory that does not match is left alone.
	before, err := os.ReadFile(filepath.Join(state, "leases", "0f1e2d3c", "lease.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := leaseDirFor("iac:example-stack")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lease.json"), before, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-one","status":"in_progress"}]`)
	tk.now = func() time.Time { return tickNoopNow }
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(filepath.Join(state, "leases", "0f1e2d3c", "lease.json")); !bytes.Equal(before, after) {
		t.Fatalf("a lease directory not named by its resource's hash was changed:\n%s", after)
	}
	l, err := showLease("iac:example-stack")
	if err != nil || l.State != leaseExpired || l.EndReason != leaseEndTTL || l.EndedAt == nil || !l.EndedAt.Equal(tickNoopNow) {
		t.Fatalf("lease = %+v, %v", l, err)
	}
	// A lease written without a fence file still bounds the next token.
	next, err := acquireLease(leaseAcquireRequest{Resource: "iac:example-stack", Task: "task-one"}, nil, tickNoopNow)
	if err != nil || next.Fencing != l.Fencing+1 {
		t.Fatalf("re-acquire = %+v, %v; want fencing %d", next, err, l.Fencing+1)
	}
}

// stateDirs is every directory under root, relative and sorted.
func stateDirs(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The lease store's files are private.
func TestLeaseStorePrivate(t *testing.T) {
	ct := newCoordTest(t).as("task-a")
	ct.ok(nil, "lease", "acquire", "iac:x")
	dir := leaseDirFor("iac:x")
	for path, want := range map[string]os.FileMode{leasesDir(): 0o700, dir: 0o700, filepath.Join(dir, "lease.json"): 0o600, filepath.Join(dir, "events.jsonl"): 0o600, filepath.Join(dir, "fence"): 0o600} {
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s: %v, want %o", path, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(leasesDir(), "iac:x")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a resource name reached a path")
	}
}

// A keyed repeat of an acquire whose lease has since ended reports it as it
// stands, and settles nothing: the task still waits.
func TestLeaseKeyedRepeatAfterRelease(t *testing.T) {
	ct := newCoordTest(t)
	var first leaseResult
	ct.as("task-a").ok(&first, "lease", "acquire", "iac:x", "--key", "a-apply-1")
	ct.as("task-a").ok(nil, "lease", "release", first.ID)
	ct.as("task-c").ok(nil, "lease", "acquire", "iac:x")
	ct.as("task-a").fails(qmpLeaseHeld, "lease", "acquire", "iac:x", "--wait")
	var again leaseResult
	ct.as("task-a").ok(&again, "lease", "acquire", "iac:x", "--key", "a-apply-1")
	if !again.Deduped || again.ID != first.ID || again.State != leaseReleased || again.EndReason != leaseEndReleased {
		t.Fatalf("keyed repeat = %+v", again)
	}
	out, _, _ := ct.as("task-a").run("lease", "acquire", "iac:x", "--key", "a-apply-1")
	if !strings.Contains(out, "it has since released") {
		t.Fatalf("keyed repeat = %q", out)
	}
	ws, _ := loadWatches()
	if len(ws) != 1 || ws[0].Status != WatchStatusActive {
		t.Fatalf("the wait was settled by a lease task-a does not hold: %+v", ws)
	}
	// A keyed repeat of a held lease shows it renewed.
	var held, renewed leaseResult
	ct.as("task-b").ok(&held, "lease", "acquire", "iac:y", "--key", "b-1")
	ct.now = ct.now.Add(time.Minute)
	ct.as("task-b").ok(&renewed, "lease", "renew", held.ID)
	ct.as("task-b").ok(&again, "lease", "acquire", "iac:y", "--key", "b-1")
	if !again.Deduped || !again.ExpiresAt.Equal(renewed.ExpiresAt) || again.State != leaseHeld {
		t.Fatalf("keyed repeat of a renewed lease = %+v", again)
	}
}

// A lease taken for a task whose worker was never seen is bounded by its
// TTL and its task, not judged gone; once the worker is seen, it is.
func TestLeaseHolderNeverSeen(t *testing.T) {
	ct := newCoordTest(t)
	var l leaseResult
	ct.as("").ok(&l, "lease", "acquire", "iac:x", "--task", "task-c", "--ttl", "3h")
	if l.HolderSeenAt != nil {
		t.Fatalf("seen at a coordinator's acquire: %+v", l)
	}
	for range 3 {
		ct.leaseTick(ct.tickPassOf())
		ct.now = ct.now.Add(leaseHolderGrace)
	}
	cur, _ := showLease("iac:x")
	if cur.State != leaseHeld || cur.HolderMissingSince != nil {
		t.Fatalf("a never-seen holder was judged gone: %+v", cur)
	}
	ct.idle("task-c")
	ct.leaseTick(ct.tickPassOf())
	if cur, _ = showLease("iac:x"); cur.HolderSeenAt == nil || !cur.HolderSeenAt.Equal(ct.now) {
		t.Fatalf("worker seen: %+v", cur)
	}
	delete(ct.agents, agentName("task-c"))
	ct.leaseTick(ct.tickPassOf())
	ct.now = ct.now.Add(leaseHolderGrace)
	ct.leaseTick(ct.tickPassOf())
	if cur, _ = showLease("iac:x"); cur.State != leaseReleased || cur.EndReason != leaseEndHolderGone {
		t.Fatalf("seen, then gone past the grace: %+v", cur)
	}
}
