package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// coordTest is a signal or lease command environment over a fresh state
// directory, with beads, workers and the clock faked.
type coordTest struct {
	t      *testing.T
	now    time.Time
	beads  map[string]Bead
	vars   map[string]string
	watch  WatchEnv
	tells  *[]string
	notes  *[]string
	agents map[string]Agent
}

func newCoordTest(t *testing.T) *coordTest {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	ct := &coordTest{t: t, now: t0, vars: map[string]string{}, agents: map[string]Agent{}, beads: map[string]Bead{
		"task-a": {ID: "task-a", Title: "Deploy the app", Status: StatusInProgress},
		"task-b": {ID: "task-b", Title: "Smoke-test the app", Status: StatusInProgress},
		"task-c": {ID: "task-c", Title: "Apply the stack", Status: StatusInProgress},
	}}
	ct.watch, ct.notes, ct.tells = testWatchEnv(t, &ct.now, ct.beads)
	show := ct.watch.Show
	ct.watch.Show = func(id string) (Bead, error) {
		b, err := show(id)
		if err != nil {
			return b, fmt.Errorf("%w: %s", errBeadNotFound, id)
		}
		return b, nil
	}
	ct.watch.AgentFor = func(b Bead) (*Agent, error) {
		if a, ok := ct.agents[agentName(b.ID)]; ok {
			return &a, nil
		}
		return nil, nil
	}
	return ct
}

// as runs as bead's worker from now on ("" for the coordinator).
func (ct *coordTest) as(bead string) *coordTest {
	ct.vars["QUARTERMASTER_BEAD"] = bead
	return ct
}

func (ct *coordTest) env(out *bytes.Buffer) coordCmdEnv {
	return coordCmdEnv{Cfg: defaultConfig(), Watch: ct.watch, Getenv: func(k string) string { return ct.vars[k] }, Stdout: out}
}

// exitCodeOf is the status main() would exit with for err.
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	if qe, ok := asQMPError(err); ok {
		return qe.ExitCode()
	}
	return 1
}

// run runs `quartermaster <cmd> args...` and returns its stdout and exit
// status.
func (ct *coordTest) run(cmd string, args ...string) (string, int, error) {
	ct.t.Helper()
	var out bytes.Buffer
	var err error
	switch cmd {
	case "signal":
		err = signalCmd(ct.env(&out), args)
	case "lease":
		err = leaseCmd(ct.env(&out), args)
	default:
		ct.t.Fatalf("unknown command %q", cmd)
	}
	return out.String(), exitCodeOf(err), err
}

// ok runs a command that must succeed and decodes its --json output.
func (ct *coordTest) ok(v any, cmd string, args ...string) {
	ct.t.Helper()
	out, code, err := ct.run(cmd, append(args, "--json")...)
	if code != 0 {
		ct.t.Fatalf("%s %q exited %d: %v\n%s", cmd, args, code, err, out)
	}
	if v != nil {
		if err := json.Unmarshal([]byte(out), v); err != nil {
			ct.t.Fatalf("%s %q printed %q: %v", cmd, args, out, err)
		}
	}
}

// fails runs a command that must fail with code and exit, and returns its
// error envelope.
func (ct *coordTest) fails(code qmpCode, cmd string, args ...string) qmpError {
	ct.t.Helper()
	out, exit, _ := ct.run(cmd, append(args, "--json")...)
	var env struct {
		V     int      `json:"v"`
		Error qmpError `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		ct.t.Fatalf("%s %q printed %q (exit %d), not an error envelope", cmd, args, out, exit)
	}
	if env.V != qmpVersion || env.Error.Code != code || exit != qmpCatalog[code].Exit {
		ct.t.Fatalf("%s %q = exit %d %+v, want %s (exit %d)", cmd, args, exit, env, code, qmpCatalog[code].Exit)
	}
	return env.Error
}

// pass runs one watch pass the way the ticker does.
func (ct *coordTest) pass() []watchCheckOutcome {
	ct.t.Helper()
	var threads []Thread
	for _, b := range ct.beads {
		if isActiveStatus(b.Status) {
			th := Thread{Bead: b}
			if a, ok := ct.agents[agentName(b.ID)]; ok {
				th.Agent = &a
			}
			threads = append(threads, th)
		}
	}
	outcomes, err := runWatchesPass(defaultConfig(), ct.watch, threads, ct.agents, "", false)
	if err != nil {
		ct.t.Fatal(err)
	}
	return outcomes
}

func (ct *coordTest) idle(bead string) {
	ct.agents[agentName(bead)] = Agent{Name: agentName(bead), Kind: "pi", Status: "idle", PaneID: "w1:" + bead}
}

func (ct *coordTest) working(bead string) {
	ct.agents[agentName(bead)] = Agent{Name: agentName(bead), Kind: "pi", Status: "working", PaneID: "w1:" + bead}
}

// The acceptance case: a wait registered for task-b on task-a/deploy =
// verified wakes task-b's idle worker exactly once, after verified and not
// after started, with the wake naming the signal's id.
func TestSignalWaitWakesWaiterOnce(t *testing.T) {
	ct := newCoordTest(t)
	ct.idle("task-b")

	var wait signalWaitOut
	ct.as("task-b").ok(&wait, "signal", "wait", "task-a/deploy", "--value", "verified")
	if wait.State != "waiting" || wait.Watch == "" || wait.Waiter != "task-b" || wait.Current != nil {
		t.Fatalf("wait = %+v", wait)
	}

	var started signalOut
	ct.as("task-a").ok(&started, "signal", "emit", "deploy", "started", "--evidence", "https://github.com/example/app/actions/runs/1")
	ct.pass()
	if len(*ct.tells) != 0 {
		t.Fatalf("woken by started: %q", *ct.tells)
	}

	var verified signalOut
	ct.now = ct.now.Add(time.Minute)
	ct.as("task-a").ok(&verified, "signal", "emit", "deploy", "verified", "--note", "Pods are on the new image.")
	if verified.Seq != started.Seq+1 || !qmpValidID(qmpIDSignal, verified.ID) {
		t.Fatalf("verified = %+v after %+v", verified, started)
	}
	ct.pass()
	if len(*ct.tells) != 1 {
		t.Fatalf("tells = %q, want one", *ct.tells)
	}
	tell := (*ct.tells)[0]
	for _, want := range []string{"task-b@task-b:", watchWakeHeaderPrefix, verified.ID, "task-a/deploy is verified", "seq 2"} {
		if !strings.Contains(tell, want) {
			t.Errorf("wake %q lacks %q", tell, want)
		}
	}
	if strings.Contains(tell, "new image") {
		t.Errorf("the wake carries the signal's note: %q", tell)
	}

	// Later passes and later values wake nobody again.
	ct.as("task-a").ok(nil, "signal", "emit", "deploy", "verified")
	for range 3 {
		ct.now = ct.now.Add(time.Minute)
		ct.pass()
	}
	if len(*ct.tells) != 1 {
		t.Fatalf("tells = %q, want exactly one", *ct.tells)
	}
	// The waiter has it; the coordinator's inbox hears nothing.
	if items, err := readInbox(); err != nil || len(items) != 0 {
		t.Fatalf("inbox = %+v, %v", items, err)
	}
	if len(*ct.notes) != 1 || !strings.HasPrefix(strings.TrimPrefix((*ct.notes)[0], "task-b: "), "WATCH TRIGGERED ["+wait.Watch+"]") {
		t.Fatalf("notes = %q", *ct.notes)
	}
}

// A wait for a value the signal already holds returns at once and
// registers nothing; waiting twice wakes once.
func TestSignalWaitSatisfiedAndDeduped(t *testing.T) {
	ct := newCoordTest(t)
	ct.as("task-a").ok(nil, "signal", "emit", "deploy", "verified")

	var wait signalWaitOut
	ct.as("task-b").ok(&wait, "signal", "wait", "task-a/deploy", "--value", "verified,stopped")
	if wait.State != "satisfied" || wait.Current == nil || wait.Current.Value != "verified" || wait.Watch != "" {
		t.Fatalf("wait = %+v", wait)
	}
	if _, err := os.Stat(watchesPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a satisfied wait wrote the watch store: %v", err)
	}

	var first, second signalWaitOut
	ct.as("task-b").ok(&first, "signal", "wait", "task-a/deploy", "--value", "rolled-back")
	ct.as("task-b").ok(&second, "signal", "wait", "task-a/deploy", "--value", "rolled-back")
	if first.Watch == "" || second.Watch != first.Watch || first.Existing || !second.Existing {
		t.Fatalf("waits = %+v then %+v, want one watch", first, second)
	}
	ws, err := loadWatches()
	if err != nil || len(ws) != 1 || ws[0].Kind != WatchKindSignal || ws[0].Params.Signal.AfterSeq != 1 || ws[0].OnTrigger != WatchOnTriggerWake {
		t.Fatalf("watches = %+v, %v", ws, err)
	}

	// A wait without --value is woken by the next value, whatever it is.
	var anyWait signalWaitOut
	ct.as("task-c").ok(&anyWait, "signal", "wait", "task-a/deploy")
	if anyWait.State != "waiting" {
		t.Fatalf("wait any = %+v", anyWait)
	}
	ct.idle("task-c")
	ct.pass()
	if len(*ct.tells) != 0 {
		t.Fatalf("woken by the value set before the wait: %q", *ct.tells)
	}
	ct.as("task-a").ok(nil, "signal", "emit", "deploy", "started")
	ct.pass()
	if len(*ct.tells) != 1 || !strings.HasPrefix((*ct.tells)[0], "task-c@") {
		t.Fatalf("tells = %q", *ct.tells)
	}
}

// A met wait whose waiter is busy stays active, without rewriting the watch
// store, and wakes it once it is at rest; a waiter that cannot be woken
// (needs_me) is recorded for the coordinator instead.
func TestSignalWaitDefersWhileWorking(t *testing.T) {
	ct := newCoordTest(t)
	ct.working("task-b")
	ct.as("task-b").ok(nil, "signal", "wait", "task-a/deploy", "--value", "verified")
	ct.as("task-a").ok(nil, "signal", "emit", "deploy", "verified")
	before, err := os.ReadFile(watchesPath())
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		ct.now = ct.now.Add(15 * time.Second)
		ct.pass()
	}
	after, _ := os.ReadFile(watchesPath())
	if len(*ct.tells) != 0 || !bytes.Equal(before, after) {
		t.Fatalf("busy worker: tells %q, store changed %v", *ct.tells, !bytes.Equal(before, after))
	}
	ct.idle("task-b")
	ct.pass()
	ct.pass()
	if len(*ct.tells) != 1 {
		t.Fatalf("tells = %q, want one once at rest", *ct.tells)
	}

	// needs_me: nobody to wake, so it triggers and the inbox says why.
	nm := ct.beads["task-c"]
	nm.Status = StatusNeedsMe
	ct.beads["task-c"] = nm
	ct.as("task-c").ok(nil, "signal", "wait", "task-a/deploy", "--value", "stopped")
	ct.as("task-a").ok(nil, "signal", "emit", "deploy", "stopped")
	ct.pass()
	items, err := readInbox()
	if err != nil || len(items) != 1 || items[0].Bead != "task-c" || !strings.Contains(items[0].Summary, "worker not prompted (bead is needs_me)") {
		t.Fatalf("inbox = %+v, %v", items, err)
	}
	if len(*ct.tells) != 1 {
		t.Fatalf("a needs_me worker was prompted: %q", *ct.tells)
	}
}

// The ticker's own pass wakes the waiter.
func TestSignalWaitThroughTicker(t *testing.T) {
	tk, st, _ := inboxTickerFixture(t)
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-a","status":"in_progress"},{"id":"task-b","status":"in_progress"}]`)
	t.Setenv("FAKE_LOCAL_AGENTS", `[{"name":"task-b","agent":"pi","agent_status":"idle","pane_id":"w1:p2"}]`)
	now := time.Now().UTC()
	beads := map[string]Bead{"task-a": {ID: "task-a", Status: StatusInProgress}, "task-b": {ID: "task-b", Status: StatusInProgress}}
	env, _, tells := testWatchEnv(t, &now, beads)
	tk.watchEnv = &env
	ce := coordCmdEnv{Cfg: tk.cfg, Watch: env, Stdout: &bytes.Buffer{}, Getenv: func(k string) string {
		if k == "QUARTERMASTER_BEAD" {
			return "task-b"
		}
		return ""
	}}
	if err := signalCmd(ce, []string{"wait", "task-a/deploy", "--value", "verified"}); err != nil {
		t.Fatal(err)
	}
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	ce.Getenv = func(string) string { return "" }
	var out bytes.Buffer
	ce.Stdout = &out
	if err := signalCmd(ce, []string{"emit", "deploy", "verified", "--bead", "task-a", "--json"}); err != nil {
		t.Fatal(err)
	}
	var sig signalRecord
	if err := json.Unmarshal(out.Bytes(), &sig); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := tk.once(st); err != nil {
			t.Fatal(err)
		}
	}
	if len(*tells) != 1 || !strings.Contains((*tells)[0], sig.ID) {
		t.Fatalf("tells = %q, want one naming %s", *tells, sig.ID)
	}
	// The emit is the coordinator's (no worker bead), stamped as such.
	if sig.By == nil || sig.By.Kind != qmpKindCoordinator || sig.Source != signalAsserted {
		t.Fatalf("signal = %+v", sig)
	}
}

func TestSignalEmitGetList(t *testing.T) {
	ct := newCoordTest(t)
	var s1, s2 signalOut
	ct.as("task-a").ok(&s1, "signal", "emit", "deploy", "started",
		"--evidence", "https://github.com/example/app/actions/runs/7",
		"--evidence", "https://github.com/example/app/pull/41",
		"--evidence", "commit:0F1E2D3C")
	if s1.Seq != 1 || s1.Bead != "task-a" || s1.V != qmpVersion || s1.By == nil || s1.By.Kind != qmpKindWorker || s1.By.Bead != "task-a" {
		t.Fatalf("emit = %+v", s1)
	}
	wantEv := []signalEvidence{{Kind: "run", URL: "https://github.com/example/app/actions/runs/7"}, {Kind: "pr", URL: "https://github.com/example/app/pull/41"}, {Kind: "commit", SHA: "0f1e2d3c"}}
	if b1, b2 := mustJSON(t, s1.Evidence), mustJSON(t, wantEv); !bytes.Equal(b1, b2) {
		t.Fatalf("evidence = %s, want %s", b1, b2)
	}
	ct.as("task-a").ok(&s2, "signal", "emit", "deploy", "verified")
	ct.as("task-a").ok(nil, "signal", "emit", "pr", "merged")
	ct.as("task-c").ok(nil, "signal", "emit", "apply", "done")

	var got signalRecord
	ct.ok(&got, "signal", "get", "task-a/deploy")
	if got.ID != s2.ID || got.Value != "verified" || got.Seq != 2 {
		t.Fatalf("get = %+v", got)
	}
	var hist struct {
		V       int            `json:"v"`
		History []signalRecord `json:"history"`
	}
	ct.ok(&hist, "signal", "get", "task-a/deploy", "--history")
	if len(hist.History) != 2 || hist.History[0].ID != s1.ID || hist.V != qmpVersion {
		t.Fatalf("history = %+v", hist)
	}
	var list struct {
		Signals []signalRecord `json:"signals"`
	}
	ct.ok(&list, "signal", "list")
	var addrs []string
	for _, s := range list.Signals {
		addrs = append(addrs, s.Addr()+"="+s.Value)
	}
	if strings.Join(addrs, " ") != "task-a/deploy=verified task-a/pr=merged task-c/apply=done" {
		t.Fatalf("list = %q", addrs)
	}
	ct.ok(&list, "signal", "list", "--bead", "task-c")
	if len(list.Signals) != 1 {
		t.Fatalf("list --bead = %+v", list)
	}
	out, code, _ := ct.run("signal", "get", "task-a/deploy")
	if code != 0 || !strings.HasPrefix(out, "task-a/deploy = verified  seq 2  asserted by worker task-a") {
		t.Fatalf("get = %d %q", code, out)
	}

	// Refusals: each changes nothing.
	ct.fails(qmpNotFound, "signal", "get", "task-a/missing")
	ct.fails(qmpInvalidRequest, "signal", "get", "no-slash")
	ct.fails(qmpInvalidRequest, "signal", "emit", "Deploy", "verified")
	ct.fails(qmpInvalidRequest, "signal", "emit", "deploy", "Verified Now")
	ct.fails(qmpInvalidRequest, "signal", "emit", "deploy", "verified", "--evidence", "file:///etc/passwd")
	ct.fails(qmpInvalidRequest, "signal", "emit", "deploy", "verified", "--evidence", "commit:xyz")
	ct.fails(qmpInvalidRequest, "signal", "emit", "deploy", "verified", "--note", "a\x00b")
	ct.fails(qmpInvalidRequest, "signal", "emit", "deploy", "verified", "--bead", "../etc")
	ct.fails(qmpInvalidRequest, "signal", "frob")
	notMine := ct.as("task-a").fails(qmpNotAuthorized, "signal", "emit", "deploy", "verified", "--bead", "task-b")
	if notMine.Details["own_bead"] != "task-a" {
		t.Fatalf("not_authorized = %+v", notMine)
	}
	ct.as("").fails(qmpInvalidRequest, "signal", "emit", "deploy", "verified")
	if h, _ := readSignalHistory("task-a", "deploy"); len(h) != 2 {
		t.Fatalf("a refused emit was recorded: %+v", h)
	}
	if _, err := os.Stat(filepath.Join(signalsDir(), "task-b")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused emit made a directory: %v", err)
	}
}

// A keyed emit runs once: the same key and request returns the first value
// deduped; the same key with another value is key_conflict.
func TestSignalEmitIdempotent(t *testing.T) {
	ct := newCoordTest(t).as("task-a")
	var first, again signalOut
	ct.ok(&first, "signal", "emit", "deploy", "verified", "--key", "deploy-verified-1")
	ct.ok(&again, "signal", "emit", "deploy", "verified", "--key", "deploy-verified-1")
	if !again.Deduped || again.ID != first.ID || again.Seq != first.Seq {
		t.Fatalf("again = %+v, first %+v", again, first)
	}
	ct.fails(qmpKeyConflict, "signal", "emit", "deploy", "stopped", "--key", "deploy-verified-1")
	ct.fails(qmpInvalidRequest, "signal", "emit", "deploy", "stopped", "--key", "-bad")
	if h, _ := readSignalHistory("task-a", "deploy"); len(h) != 1 {
		t.Fatalf("history = %+v", h)
	}
	// One signal.set event, in the journal.
	recs, err := readJournal(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range recs {
		if r.Kind == journalQMP && r.Action == qmpEventSignalSet {
			n++
			if !strings.Contains(r.Text, first.ID) {
				t.Fatalf("event = %s", r.Text)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d signal.set events, want 1", n)
	}
}

// Concurrent emits of one signal each get their own seq.
func TestSignalConcurrentEmitsSerialize(t *testing.T) {
	newCoordTest(t)
	const n = 12
	errs := make(chan error, n)
	for i := range n {
		go func() {
			_, _, err := emitSignal(signalEmitRequest{Bead: "task-a", Name: "deploy", Value: []string{"started", "verified"}[i%2]}, nil, t0)
			errs <- err
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	hist, err := readSignalHistory("task-a", "deploy")
	if err != nil || len(hist) != n {
		t.Fatalf("history = %d, %v", len(hist), err)
	}
	for i, s := range hist {
		if s.Seq != int64(i+1) {
			t.Fatalf("seq %d at line %d", s.Seq, i)
		}
	}
}

// The signal store's files are private, and a line cut short is skipped.
func TestSignalStorePrivateAndTolerant(t *testing.T) {
	ct := newCoordTest(t).as("task-a")
	ct.ok(nil, "signal", "emit", "deploy", "started")
	for path, want := range map[string]os.FileMode{signalsDir(): 0o700, filepath.Join(signalsDir(), "task-a"): 0o700, signalPath("task-a", "deploy"): 0o600} {
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s: %v %v, want %o", path, fi.Mode().Perm(), err, want)
		}
	}
	f, err := os.OpenFile(signalPath("task-a", "deploy"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"v":1,"id":"sig-0000000`)
	_ = f.Close()
	var s signalOut
	ct.ok(&s, "signal", "emit", "deploy", "verified")
	if s.Seq != 2 {
		t.Fatalf("seq after a cut line = %d", s.Seq)
	}
}

// The registered command exits with the catalog's status through main.
func TestSignalCommandRegistered(t *testing.T) {
	cmdRegistryConfig(t)
	t.Setenv("QUARTERMASTER_BEAD", "")
	if err := run([]string{"signal", "emit", "deploy", "verified", "--bead", "task-a"}); err != nil {
		t.Fatal(err)
	}
	if s, err := latestSignal("task-a", "deploy"); err != nil || s == nil || s.Value != "verified" {
		t.Fatalf("latest = %+v, %v", s, err)
	}
	err := run([]string{"signal", "get", "task-a/other"})
	if exitCodeOf(err) != qmpExitNotFound {
		t.Fatalf("get missing = %v (exit %d)", err, exitCodeOf(err))
	}
	t.Setenv("QUARTERMASTER_BEAD", "task-b")
	if err := run([]string{"signal", "emit", "deploy", "verified", "--bead", "task-a"}); exitCodeOf(err) != qmpExitNotPermitted {
		t.Fatalf("a worker emitting for another bead = %v", err)
	}
}

// Waiting again waits from now: a value set before the re-wait, which it
// found does not hold, wakes nobody.
func TestSignalRewaitWaitsFromNow(t *testing.T) {
	ct := newCoordTest(t)
	ct.working("task-b")
	var first signalWaitOut
	ct.as("task-b").ok(&first, "signal", "wait", "task-a/deploy", "--value", "verified")
	ct.as("task-a").ok(nil, "signal", "emit", "deploy", "verified")
	ct.pass() // met, but task-b is busy: deferred
	ct.as("task-a").ok(nil, "signal", "emit", "deploy", "stopped")
	var again signalWaitOut
	ct.as("task-b").ok(&again, "signal", "wait", "task-a/deploy", "--value", "verified")
	if again.State != "waiting" || again.Watch != first.Watch || !again.Existing {
		t.Fatalf("re-wait = %+v", again)
	}
	ws, _ := loadWatches()
	if len(ws) != 1 || ws[0].Params.Signal.AfterSeq != 2 {
		t.Fatalf("watch = %+v", ws)
	}
	ct.idle("task-b")
	ct.pass()
	if len(*ct.tells) != 0 {
		t.Fatalf("woken by a value set before the re-wait: %q", *ct.tells)
	}
	var v signalOut
	ct.as("task-a").ok(&v, "signal", "emit", "deploy", "verified")
	ct.pass()
	if len(*ct.tells) != 1 || !strings.Contains((*ct.tells)[0], v.ID) {
		t.Fatalf("tells = %q, want one naming %s", *ct.tells, v.ID)
	}
}

// A worker's process claiming to be the operator still acts only for its
// own bead; the operator outside a worker acts for any.
func TestSignalOwnBeadDespiteOperatorClaim(t *testing.T) {
	ct := newCoordTest(t)
	e := ct.as("task-a").fails(qmpNotAuthorized, "signal", "emit", "deploy", "verified", "--bead", "task-b", "--by", "human")
	if e.Details["own_bead"] != "task-a" {
		t.Fatalf("refusal = %+v", e)
	}
	ct.as("task-a").fails(qmpNotAuthorized, "lease", "acquire", "iac:x", "--bead", "task-b", "--by", "human")
	var s signalOut
	ct.as("task-a").ok(&s, "signal", "emit", "deploy", "verified", "--by", "human")
	if s.Bead != "task-a" || s.By.Kind != qmpKindOperator {
		t.Fatalf("operator claim in a worker = %+v", s)
	}
	ct.as("").ok(&s, "signal", "emit", "deploy", "verified", "--bead", "task-b", "--by", "human")
	if s.Bead != "task-b" {
		t.Fatalf("operator = %+v", s)
	}
}

// A worker that cannot be looked up is not waited on: the wake triggers,
// and the coordinator hears it did not land.
func TestSignalWaitLookupFailureTriggers(t *testing.T) {
	ct := newCoordTest(t)
	ct.watch.AgentFor = func(Bead) (*Agent, error) { return nil, errors.New("herdr unreachable") }
	ct.as("task-b").ok(nil, "signal", "wait", "task-a/deploy", "--value", "verified")
	ct.as("task-a").ok(nil, "signal", "emit", "deploy", "verified")
	ct.pass()
	items, err := readInbox()
	if err != nil || len(items) != 1 || !strings.Contains(items[0].Summary, "worker lookup failed: herdr unreachable") {
		t.Fatalf("inbox = %+v, %v", items, err)
	}
	ws, _ := loadWatches()
	if len(ws) != 1 || ws[0].Status != WatchStatusTriggered {
		t.Fatalf("watch = %+v", ws)
	}
}

// Evidence from a caller other than the CLI holds to the CLI's shapes.
func TestSignalEvidenceValidatedForEveryCaller(t *testing.T) {
	newCoordTest(t)
	for _, ev := range []signalEvidence{
		{Kind: "pr", URL: "https://github.com/example/app/actions/runs/1"},
		{Kind: "url", URL: "file:///etc/passwd"},
		{Kind: "commit", SHA: "not-a-sha"},
		{Kind: "commit", SHA: "0f1e2d3c", URL: "https://example.com"},
		{Kind: "tap", URL: "https://example.com"},
	} {
		_, _, err := emitSignal(signalEmitRequest{Bead: "task-a", Name: "deploy", Value: "verified", Evidence: []signalEvidence{ev}}, nil, t0)
		if qe, ok := asQMPError(err); !ok || qe.Code != qmpInvalidRequest {
			t.Errorf("evidence %+v = %v", ev, err)
		}
	}
	if _, _, err := emitSignal(signalEmitRequest{Bead: "task-a", Name: "deploy", Value: "verified", Source: signalObserved,
		Evidence: []signalEvidence{{Kind: "run", URL: "https://github.com/example/app/actions/runs/1"}, {Kind: "commit", SHA: "0f1e2d3c"}}}, nil, t0); err != nil {
		t.Fatal(err)
	}
}
