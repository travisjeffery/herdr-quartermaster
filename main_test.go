package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/testleak"
)

// TestMain points every directory this tool could touch at a scratch home, so
// no test reaches the live config or state: HOME alone is not enough, since
// configBase prefers XDG_CONFIG_HOME, and an unisolated migration test
// once moved a live config dir. Tests that need other dirs set their own.
func TestMain(m *testing.M) {
	// First, so a killed run's supervisors and postgres clusters do not
	// outlive it; see internal/testleak.
	stopLeakWatch := testleak.Start()
	// Protocol fixtures are already isolated by their parent test. Avoid
	// replacing their private supervisor state, or writing Go's PASS to RPC.
	if os.Getenv("QM_FORK_SUPERVISOR") == "1" && os.Getenv("QM_RPC_CHILD") != "1" {
		TestRPCForkSupervisorProcess(nil)
	}
	if os.Getenv("QM_RPC_SUPERVISOR") == "1" && os.Getenv("QM_RPC_CHILD") != "1" {
		TestRPCSupervisorProcess(nil)
	}
	if os.Getenv("QM_RPC_CHILD") == "1" {
		TestRPCChildProcess(nil)
	}
	cleanupTmp := initFastTestTmpDir()
	home, err := os.MkdirTemp("", "quartermaster-test-home")
	if err != nil {
		cleanupTmp()
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	testleak.Track(home)
	os.Setenv("HOME", home)
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	os.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	os.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	// Both spellings of the tasks directory and the actor go, so a test run
	// from a worker's pane doesn't inherit that worker's identity, and
	// loadConfig doesn't refuse a pair the pane happened to carry.
	for _, k := range []string{"HERDR_BIN_PATH", "HERDR_SOCKET_PATH", "HERDR_SESSION", envTasksDir, compatEnvTasksDir, envActor, compatEnvTasksActor, storeBackendEnv} {
		os.Unsetenv(k)
	}
	// Tap URLs must never carry the live machine's MagicDNS name in a test:
	// by default MagicDNS is unavailable, so links fall back to the faked
	// tailnet address. Tests of the name set their own.
	tapOwnDNSName = func() (string, error) { return "", errors.New("MagicDNS is not faked in this test") }
	tapOwnCertDomains = func() ([]string, error) { return nil, errors.New("Tailscale CertDomains not faked in this test") }
	tapFetchTailscaleCert = func(context.Context, string) ([]byte, []byte, error) {
		return nil, nil, errors.New("Tailscale cert fetch not faked in this test")
	}
	if u := os.Getenv("QM_TEST_USERNAME"); u != "" {
		currentUsername = func() (string, error) { return u, nil }
	}
	for _, suffix := range []string{"CONFIG_DIR", "STATE_DIR"} {
		for _, k := range envNames(suffix) {
			os.Unsetenv(k)
		}
	}
	code := m.Run()
	closeRuntimeStores()
	os.RemoveAll(home)
	cleanupTmp()
	stopLeakWatch()
	os.Exit(code)
}

// setTasksDirEnv and setActorEnv set both spellings of a setting, the way
// quartermaster itself exports them. A test that sets only the old one would
// otherwise meet whatever the previous test's loadConfig left in the new one,
// and loadConfig refuses a pair that disagrees.
func setTasksDirEnv(tb testing.TB, dir string) {
	tb.Helper()
	tb.Setenv(envTasksDir, dir)
	tb.Setenv(compatEnvTasksDir, dir)
}

func setActorEnv(tb testing.TB, actor string) {
	tb.Helper()
	tb.Setenv(envActor, actor)
	tb.Setenv(compatEnvTasksActor, actor)
}

// A fresh install has no config yet; version and help must still work.
func TestRunVersionWithoutConfig(t *testing.T) {
	t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir())
	for _, arg := range []string{"version", "--version", "-V", "help"} {
		if err := run([]string{arg}); err != nil {
			t.Errorf("run(%q) = %v, want nil without a config", arg, err)
		}
	}
	if err := run([]string{"report"}); err == nil {
		t.Error("run(report) without a config succeeded, want errNoRepo")
	}
}

// fakeCoordinatorEnv is a coordinatorCLIEnv over fakes: Layer 2 alive,
// enqueue recorded (and run through onEnqueue), desk wakes recorded.
type fakeCoordinatorEnv struct {
	agents    []Agent
	execErr   error
	execAlive bool
	ensured   int
	enqueued  []string
	onEnqueue func(Delegation)
	started   int
	// startedAs records each herdr Layer 2 start as "<kind>,focus=<bool>".
	startedAs   []string
	tickers     int
	focused     []string
	woke        []time.Time
	env         map[string]string
	wd          string
	tail        []string
	execStatus  coordinatorExecStatus
	delegations []Delegation
}

func (f *fakeCoordinatorEnv) cli() coordinatorCLIEnv {
	return coordinatorCLIEnv{
		agents: func() ([]Agent, error) { return f.agents, nil },
		ensureExec: func(Config) (coordinatorExecStatus, error) {
			f.ensured++
			if f.execErr != nil {
				return coordinatorExecStatus{}, f.execErr
			}
			return coordinatorExecStatus{Alive: f.execAlive, Phase: execPhaseIdle, PID: 4242}, nil
		},
		execStatus:  func() (coordinatorExecStatus, error) { return f.execStatus, nil },
		delegations: func() ([]Delegation, error) { return f.delegations, nil },
		enqueue: func(d Delegation) (coordinatorExecReply, error) {
			f.enqueued = append(f.enqueued, d.ID)
			if f.onEnqueue != nil {
				f.onEnqueue(d)
			}
			return coordinatorExecReply{OK: true}, nil
		},
		startLayer2: func(kind string, focus bool) (string, error) {
			f.started++
			f.startedAs = append(f.startedAs, fmt.Sprintf("%s,focus=%t", kind, focus))
			return "w9:p1", nil
		},
		startTicker: func() error { f.tickers++; return nil },
		focus:       func(name string) error { f.focused = append(f.focused, name); return nil },
		tail:        func(int) ([]string, error) { return f.tail, nil },
		wakeDesk:    func(_ []Agent, at time.Time) bool { f.woke = append(f.woke, at); return true },
		getenv:      func(k string) string { return f.env[k] },
		getwd:       func() (string, error) { return f.wd, nil },
		poll:        5 * time.Millisecond,
		now:         time.Now,
	}
}

func rpcDelegatedConfig() Config {
	return Config{CoordinatorName: "quartermaster", CoordinatorAgent: "pi", CoordinatorMode: coordinatorModeDelegated}
}

// ask makes Layer 2 alive before it records anything: a quartermaster-exec
// that won't start leaves no delegation behind.
func TestCoordinatorAskEnsuresLayer2First(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	f := &fakeCoordinatorEnv{execErr: errors.New("pi: no credentials")}
	var out bytes.Buffer
	err := coordinatorSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "ship the thing"}, &out)
	if err == nil || !strings.Contains(err.Error(), "nothing was delegated") || !strings.Contains(err.Error(), "no credentials") {
		t.Fatalf("err = %v", err)
	}
	if all, _ := ListDelegations(); len(all) != 0 || len(f.enqueued) != 0 {
		t.Fatalf("delegations %+v, enqueued %v; want none", all, f.enqueued)
	}
	// A supervisor that answers but is not alive (stopping) counts as down.
	f = &fakeCoordinatorEnv{execAlive: false}
	if err := coordinatorSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "ship"}, &out); err == nil {
		t.Fatal("delegated to a Layer 2 that is not alive")
	}
	// A direct-mode coordinator still in herdr is refused, as by
	// `quartermaster coordinator`.
	f = &fakeCoordinatorEnv{execAlive: true, agents: []Agent{{Name: "quartermaster", PaneID: "w1:p1", Cwd: coordinatorHome()}}}
	if err := coordinatorSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "ship"}, &out); err == nil || f.ensured != 0 {
		t.Fatalf("err = %v, ensured %d; want a refusal before starting quartermaster-exec", err, f.ensured)
	}
}

func TestCoordinatorAskDirectModeRefuses(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	f := &fakeCoordinatorEnv{execAlive: true}
	err := coordinatorSubCmd(Config{CoordinatorName: "quartermaster", CoordinatorAgent: "pi"}, f.cli(), []string{"ask", "x"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "coordinator_mode") || f.ensured != 0 {
		t.Fatalf("err = %v, ensured %d", err, f.ensured)
	}
}

// ask records the delegation, hands it to quartermaster-exec, and dedupes a
// repeat under the same key.
func TestCoordinatorAskEnqueuesOnLayer2(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	f := &fakeCoordinatorEnv{execAlive: true}
	var out bytes.Buffer
	if err := coordinatorSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "ship", "the", "thing", "--task", "b-1", "--key", "k1"}, &out); err != nil {
		t.Fatal(err)
	}
	all, _ := ListDelegations()
	if len(all) != 1 || all[0].Goal != "ship the thing" || all[0].Task != "b-1" || all[0].CreatedBy != "desk" || all[0].State != DelegationQueued {
		t.Fatalf("delegations = %+v", all)
	}
	if !slices.Equal(f.enqueued, []string{all[0].ID}) || !strings.Contains(out.String(), "delegated "+all[0].ID+" to quartermaster-exec") {
		t.Fatalf("enqueued %v, out %q", f.enqueued, out.String())
	}
	// The pi-rpc Layer 2 ask made alive runs with the Layer 2 guide.
	if b, err := os.ReadFile(filepath.Join(coordinatorHome(), "AGENTS.md")); err != nil || string(b) != coordinatorGuide(rpcDelegatedConfig()) || !strings.Contains(string(b), "you are Layer 2") {
		t.Fatalf("coordinator home guide = %.80q, %v", b, err)
	}
	out.Reset()
	if err := coordinatorSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "ship the thing", "--task", "b-1", "--key", "k1", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Delegation Delegation  `json:"delegation"`
		Layer2     layer2State `json:"layer2"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc.Delegation.ID != all[0].ID || !doc.Delegation.Deduped || doc.Layer2.Name != coordinatorExecActor || !doc.Layer2.Alive {
		t.Fatalf("repeat = %s, %v", out.String(), err)
	}
	if again, _ := ListDelegations(); len(again) != 1 {
		t.Fatalf("a repeated key made %d delegations", len(again))
	}
}

// --wait maps how the delegation ended to the exit code.
func TestCoordinatorAskWaitExitCodes(t *testing.T) {
	for name, tc := range map[string]struct {
		finish func(Delegation)
		code   int
	}{
		"done": {func(d Delegation) {
			_, _ = ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "shipped"}, time.Time{}, nil)
		}, 0},
		"blocked": {func(d Delegation) {
			_, _ = ReplyDelegation(d.ID, DelegationReply{State: DelegationBlocked, Summary: "no access"}, time.Time{}, nil)
		}, delegationExitBlocked},
		"needs_tj": {func(d Delegation) {
			_, _ = ReplyDelegation(d.ID, DelegationReply{State: DelegationNeedsTJ, Summary: "which region?"}, time.Time{}, nil)
		}, delegationExitNeedsTJ},
		"canceled": {func(d Delegation) { _, _ = CancelDelegation(d.ID, "never mind", "desk", time.Time{}) }, delegationExitCanceled},
		"timeout":  {func(Delegation) {}, delegationExitTimeout},
		// Parked waits on the operator: the wait ends there.
		"parked": {func(d Delegation) {
			_, _ = TransitionDelegation(d.ID, DelegationParked, "waiting on the operator", "coordinator", time.Time{})
		}, delegationExitParked},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
			f := &fakeCoordinatorEnv{execAlive: true, onEnqueue: tc.finish}
			var out bytes.Buffer
			err := coordinatorSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "do it", "--wait", "--timeout", "100ms"}, &out)
			code := 0
			if err != nil {
				var ee *exitError
				if !errors.As(err, &ee) {
					t.Fatalf("err = %v, not an exit status", err)
				}
				code = ee.code
			}
			if code != tc.code {
				t.Fatalf("exit %d (%v), want %d; out %q", code, err, tc.code, out.String())
			}
		})
	}
}

// Over herdr, ask starts a missing Layer 2, then queues one notice for it,
// leaving a brief already queued for it alone.
func TestCoordinatorAskHerdrLayer2(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorAgent: "claude", CoordinatorMode: coordinatorModeDelegated}
	f := &fakeCoordinatorEnv{}
	if err := coordinatorSubCmd(cfg, f.cli(), []string{"ask", "first"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if f.started != 1 || f.ensured != 0 || len(f.enqueued) != 0 {
		t.Fatalf("started %d, ensured %d, enqueued %v", f.started, f.ensured, f.enqueued)
	}
	// The operator works in the desk session: ask starts Layer 2 unfocused,
	// as coordinator_agent.
	if !slices.Equal(f.startedAs, []string{",focus=false"}) {
		t.Fatalf("started as %q", f.startedAs)
	}
	notice := filepath.Join(outboxDir(), "quartermaster.md")
	if b, err := os.ReadFile(notice); err != nil || string(b) != layer2Notice || !strings.Contains(string(b), "quartermaster coordinator reply <id> --status parked|done|blocked|needs_tj|canceled") {
		t.Fatalf("queued notice = %q, %v", b, err)
	}
	if err := os.WriteFile(notice, []byte("first prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.agents = []Agent{{Name: "quartermaster", PaneID: "w1:p1", Cwd: coordinatorHome()}}
	if err := coordinatorSubCmd(cfg, f.cli(), []string{"ask", "second"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(notice); string(b) != "first prompt" || f.started != 1 {
		t.Fatalf("queued brief = %q, started %d", b, f.started)
	}
	if all, _ := ListDelegations(); len(all) != 2 {
		t.Fatalf("delegations = %d", len(all))
	}
}

// reply speaks the delegation vocabulary: parked keeps it open without a
// desk event; done, blocked, needs_tj and canceled finish it and record one
// delegation_done or delegation_failed, however often the reply repeats.
func TestCoordinatorReplyVocabulary(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := rpcDelegatedConfig()
	f := &fakeCoordinatorEnv{}
	newDelegation := func(goal string) Delegation {
		d, err := CreateDelegation(DelegationRequest{Goal: goal, Task: "b-1"}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	reply := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := coordinatorSubCmd(cfg, f.cli(), append([]string{"reply"}, args...), &out)
		return out.String(), err
	}
	results := func(kind DeskEventKind, id string) int {
		n := 0
		items, _ := readDeskEvents()
		for _, it := range items {
			if it.Kind == kind && it.DelegationID == id {
				n++
			}
		}
		return n
	}

	d := newDelegation("ship it")
	if _, err := reply(d.ID, "--status", "parked", "--summary", "waiting on the operator"); err != nil {
		t.Fatal(err)
	}
	if got, _ := GetDelegation(d.ID); got.State != DelegationParked || len(f.woke) != 0 {
		t.Fatalf("parked = %+v, woke %v", got, f.woke)
	}
	if items, _ := readDeskEvents(); len(items) != 0 {
		t.Fatalf("parked wrote desk events %+v", items)
	}
	const shipped = "Shipped both pull requests and closed their tasks."
	out, err := reply(d.ID, "--status", "done", "--summary", shipped, "--tasks", "b-1,b-2")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := GetDelegation(d.ID); got.State != DelegationDone || !got.Notified || !slices.Equal(got.Tasks, []string{"b-1", "b-2"}) {
		t.Fatalf("done = %+v", got)
	}
	if results(DeskDelegationDone, d.ID) != 1 || len(f.woke) != 1 || !strings.Contains(out, "delegation_done") {
		t.Fatalf("results %d, woke %v, out %q", results(DeskDelegationDone, d.ID), f.woke, out)
	}
	if _, err := reply(d.ID, "--status", "done", "--summary", shipped, "--tasks", "b-1"); err != nil {
		t.Fatalf("repeat reply: %v", err)
	}
	if results(DeskDelegationDone, d.ID) != 1 || len(f.woke) != 1 {
		t.Fatalf("a repeated reply wrote %d results, woke %d times", results(DeskDelegationDone, d.ID), len(f.woke))
	}
	if _, err := reply(d.ID, "--status", "blocked", "--summary", "Changed my mind about shipping it.", "--error", "withdrawn"); !errors.Is(err, errDelegationTerminal) {
		t.Fatalf("a different outcome after done: %v", err)
	}

	for st, args := range map[string][]string{
		DelegationBlocked: {"--summary", "Could not push: the remote refused it.", "--error", "push rejected"},
		DelegationNeedsTJ: {"--summary", "Which region should the cluster move to?"},
		"canceled":        {"--summary", "because"},
	} {
		d := newDelegation("try " + st)
		if _, err := reply(append([]string{d.ID, "--status", st}, args...)...); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
		got, _ := GetDelegation(d.ID)
		if deskDelegationOutcome(got) != st || results(DeskDelegationFailed, d.ID) != 1 {
			t.Fatalf("%s: delegation %+v, %d failed results", st, got, results(DeskDelegationFailed, d.ID))
		}
		e, ok := findDeskDelegationEvent(d.ID, DeskDelegationFailed)
		if !ok || e.Reason != st || e.Question != "try "+st || e.Task != "b-1" {
			t.Fatalf("%s: desk event %+v", st, e)
		}
		if st == "canceled" {
			if _, err := reply(d.ID, "--status", "canceled", "--summary", "because"); err != nil || results(DeskDelegationFailed, d.ID) != 1 {
				t.Fatalf("repeated cancel: %v, %d results", err, results(DeskDelegationFailed, d.ID))
			}
		}
	}
	d = newDelegation("bad status")
	for _, bad := range [][]string{{d.ID, "--status", "failed", "--summary", "x"}, {d.ID, "--status", "running", "--summary", "x"}, {d.ID, "--status", "parked"}, {d.ID}} {
		if _, err := reply(bad...); err == nil {
			t.Errorf("reply %q accepted", bad)
		}
	}
}

// The terminal hook is at least once: emitting a finished delegation's
// result twice records it once.
func TestEmitDeskDelegationEventIdempotent(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	d, _ := CreateDelegation(DelegationRequest{Goal: "g"}, time.Time{})
	d, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "ok"}, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, wrote, err := emitDeskDelegationEvent(d, t0)
	if err != nil || !wrote {
		t.Fatalf("first emit: %v, %v", wrote, err)
	}
	if _, err := deskEventsDoneFiles([]string{deskEventFileName(first)}); err != nil {
		t.Fatal(err)
	}
	again, wrote, err := emitDeskDelegationEvent(d, t0.Add(time.Minute))
	if err != nil || wrote || !again.At.Equal(first.At) {
		t.Fatalf("second emit wrote %v (%+v), %v; an archived result still counts", wrote, again, err)
	}
	open, _ := CreateDelegation(DelegationRequest{Goal: "open"}, time.Time{})
	if _, _, err := emitDeskDelegationEvent(open, t0); err == nil {
		t.Fatal("emitted a result for an open delegation")
	}
}

// status reports both layers, their directories, the delegations, the desk
// inbox and whether the caller's QUARTERMASTER_LAYER matches its directory.
func TestCoordinatorStatus(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := rpcDelegatedConfig()
	if _, err := CreateDelegation(DelegationRequest{Goal: "open work"}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := writeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Task: "b-1", Key: "needs_me|b-1|x", At: t0}); err != nil {
		t.Fatal(err)
	}
	f := &fakeCoordinatorEnv{
		agents:     []Agent{{Name: "quartermaster-desk", Kind: "pi", Status: "idle", PaneID: "w2:p1", Cwd: cfg.deskDir()}},
		execStatus: coordinatorExecStatus{Alive: true, Phase: execPhaseBusy, PID: 77, Pending: 1},
		env:        map[string]string{layerEnv: layerDesk},
		wd:         cfg.deskDir(),
	}
	var out bytes.Buffer
	if err := coordinatorSubCmd(cfg, f.cli(), []string{"status", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var doc coordinatorStatusDoc
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Mode != coordinatorModeDelegated || doc.Desk == nil || !doc.Desk.Alive || doc.Desk.CwdOK == nil || !*doc.Desk.CwdOK || doc.Desk.Layer != layerDesk {
		t.Fatalf("desk = %+v", doc.Desk)
	}
	if doc.Exec == nil || !doc.Exec.Alive || doc.Exec.Name != coordinatorExecActor || doc.Exec.PID != 77 || doc.Exec.Pending != 1 || doc.Exec.Layer != layerExec {
		t.Fatalf("exec = %+v", doc.Exec)
	}
	if len(doc.Delegations) != 1 || doc.Delegations[0].Events != nil || doc.DecisionsNeeded != 1 || doc.DelegationResults != 0 {
		t.Fatalf("delegations %+v, decisions %d", doc.Delegations, doc.DecisionsNeeded)
	}
	if !doc.Self.Aligned || doc.Self.CwdLayer != layerDesk || doc.Self.Layer != layerDesk {
		t.Fatalf("self = %+v", doc.Self)
	}
	// A desk-layer environment in the coordinator home is misaligned, and a
	// desk-named agent elsewhere is flagged.
	f.wd = coordinatorHome()
	f.agents[0].Cwd = "/elsewhere"
	out.Reset()
	if err := coordinatorSubCmd(cfg, f.cli(), []string{"status"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"mode: delegated", "report on one with: " + coordinatorReplyHint, "desk: quartermaster-desk (pi, herdr), idle, pane w2:p1, in /elsewhere, NOT its directory", "Layer 2: quartermaster-exec (pi, pi-rpc), busy, pid 77, 1 pending", "delegations: 1 active", "decisions waiting on the operator: 1", "NOT aligned"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, out.String())
		}
	}
}

// --exec shows quartermaster-exec's status and transcript, focuses a herdr
// Layer 2, and needs delegated mode.
func TestCoordinatorExecFlag(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	f := &fakeCoordinatorEnv{execStatus: coordinatorExecStatus{Alive: true, Phase: execPhaseIdle, PID: 9}, tail: []string{`{"type":"agent_end"}`}}
	var out bytes.Buffer
	if err := coordinatorExecCmd(rpcDelegatedConfig(), f.cli(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Layer 2: quartermaster-exec (pi, pi-rpc), idle, pid 9") || !strings.Contains(out.String(), `{"type":"agent_end"}`) {
		t.Fatalf("out = %q", out.String())
	}
	herdrCfg := Config{CoordinatorName: "quartermaster", CoordinatorAgent: "claude", CoordinatorMode: coordinatorModeDelegated}
	if err := coordinatorExecCmd(herdrCfg, f.cli(), io.Discard); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("missing herdr Layer 2: %v", err)
	}
	f.agents = []Agent{{Name: "quartermaster", PaneID: "w1:p1", Cwd: coordinatorHome()}}
	if err := coordinatorExecCmd(herdrCfg, f.cli(), io.Discard); err != nil || !slices.Equal(f.focused, []string{"quartermaster"}) {
		t.Fatalf("focus: %v, %v", err, f.focused)
	}
	if err := coordinatorExecCmd(Config{CoordinatorName: "quartermaster", CoordinatorAgent: "pi"}, f.cli(), io.Discard); err == nil {
		t.Fatal("--exec ran in direct mode")
	}
}

// Bare `coordinator` in delegated mode is Layer 2: over pi-rpc it starts the
// ticker, makes quartermaster-exec alive and shows it as --exec does; over
// herdr it starts a missing Layer 2 focused, as --agent when given, or
// focuses the running one. It never focuses the desk session, and a
// refusal starts nothing, the ticker included.
func TestCoordinatorLayer2Cmd(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	deskAgent := Agent{Name: "quartermaster-desk", PaneID: "w2:p1", Cwd: rpcDelegatedConfig().deskDir()}
	f := &fakeCoordinatorEnv{execAlive: true, agents: []Agent{deskAgent}, execStatus: coordinatorExecStatus{Alive: true, Phase: execPhaseIdle, PID: 9}, tail: []string{`{"type":"agent_end"}`}}
	var out bytes.Buffer
	if err := coordinatorLayer2Cmd(rpcDelegatedConfig(), f.cli(), "", &out); err != nil {
		t.Fatal(err)
	}
	if f.ensured != 1 || f.tickers != 1 || f.started != 0 || len(f.focused) != 0 {
		t.Fatalf("ensured %d, tickers %d, started %d, focused %v", f.ensured, f.tickers, f.started, f.focused)
	}
	if want := "Layer 2: quartermaster-exec (pi, pi-rpc), idle, pid 9, 0 pending, in " + coordinatorHome() + "\n{\"type\":\"agent_end\"}\n"; out.String() != want {
		t.Fatalf("out = %q, want %q", out.String(), want)
	}
	// --exec shows the same without starting anything.
	var exec bytes.Buffer
	if err := coordinatorExecCmd(rpcDelegatedConfig(), f.cli(), &exec); err != nil || exec.String() != out.String() || f.ensured != 1 {
		t.Fatalf("--exec = %q, %v; ensured %d", exec.String(), err, f.ensured)
	}
	if err := coordinatorLayer2Cmd(rpcDelegatedConfig(), f.cli(), "claude", io.Discard); err == nil || !strings.Contains(err.Error(), "always pi") || f.ensured != 1 {
		t.Fatalf("--agent claude over pi-rpc: %v, ensured %d", err, f.ensured)
	}
	down := &fakeCoordinatorEnv{execErr: errors.New("no credentials")}
	if err := coordinatorLayer2Cmd(rpcDelegatedConfig(), down.cli(), "", io.Discard); err == nil || !strings.Contains(err.Error(), "did not start: no credentials") {
		t.Fatalf("down: %v", err)
	}

	herdrCfg := Config{CoordinatorName: "quartermaster", CoordinatorAgent: "claude", CoordinatorMode: coordinatorModeDelegated}
	f = &fakeCoordinatorEnv{agents: []Agent{deskAgent}}
	out.Reset()
	if err := coordinatorLayer2Cmd(herdrCfg, f.cli(), "codex", &out); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.startedAs, []string{"codex,focus=true"}) || f.tickers != 1 || len(f.focused) != 0 || out.String() != "started Layer 2 (quartermaster) in w9:p1\n" {
		t.Fatalf("started as %q, tickers %d, focused %v, out %q", f.startedAs, f.tickers, f.focused, out.String())
	}
	f.agents = append(f.agents, Agent{Name: "quartermaster", Kind: "claude", PaneID: "w1:p1", Cwd: coordinatorHome()})
	out.Reset()
	if err := coordinatorLayer2Cmd(herdrCfg, f.cli(), "", &out); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.focused, []string{"quartermaster"}) || f.started != 1 || out.String() != "focused Layer 2 (quartermaster)\n" {
		t.Fatalf("focused %v, started %d, out %q", f.focused, f.started, out.String())
	}
	// An --agent a running Layer 2 isn't is said not to apply; its own kind
	// is no note.
	for kind, want := range map[string]string{
		"codex":  "focused Layer 2 (quartermaster); it was already running as claude, so --agent codex did not apply (exit it first to start it as codex)\n",
		"claude": "focused Layer 2 (quartermaster)\n",
	} {
		out.Reset()
		if err := coordinatorLayer2Cmd(herdrCfg, f.cli(), kind, &out); err != nil || out.String() != want || f.started != 1 {
			t.Fatalf("--agent %s: %v, out %q, started %d", kind, err, out.String(), f.started)
		}
	}
	// An agent named for Layer 2 outside the coordinator home is refused
	// before the ticker starts.
	f = &fakeCoordinatorEnv{agents: []Agent{{Name: "quartermaster", PaneID: "w1:p1", Cwd: "/elsewhere"}}}
	if err := coordinatorLayer2Cmd(herdrCfg, f.cli(), "", io.Discard); err == nil || !strings.Contains(err.Error(), "can't be Layer 2") || f.tickers != 0 || f.started != 0 || len(f.focused) != 0 {
		t.Fatalf("refusal: %v, tickers %d, started %d, focused %v", err, f.tickers, f.started, f.focused)
	}
	if err := coordinatorLayer2Cmd(Config{CoordinatorName: "quartermaster", CoordinatorAgent: "pi"}, f.cli(), "", io.Discard); err == nil || !strings.Contains(err.Error(), "coordinator_mode") {
		t.Fatalf("direct mode: %v", err)
	}
}

// `desk status` and `desk ask` are coordinator status and ask under the
// desk's name: the same report, the same delegation and exit codes, with
// usage and hints that name the desk command. reply stays Layer 2's.
func TestDeskSubCmdSharesCoordinatorPaths(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := rpcDelegatedConfig()
	if _, err := CreateDelegation(DelegationRequest{Goal: "open work"}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	f := &fakeCoordinatorEnv{execAlive: true, execStatus: coordinatorExecStatus{Alive: true, Phase: execPhaseIdle, PID: 7}, env: map[string]string{layerEnv: layerDesk}, wd: cfg.deskDir()}
	for _, args := range [][]string{{"status"}, {"status", "--json"}} {
		var desk, coord bytes.Buffer
		if err := deskSubCmd(cfg, f.cli(), args, &desk); err != nil {
			t.Fatal(err)
		}
		if err := coordinatorSubCmd(cfg, f.cli(), args, &coord); err != nil {
			t.Fatal(err)
		}
		if desk.String() != coord.String() || desk.Len() == 0 {
			t.Fatalf("desk %q differs from coordinator %q", desk.String(), coord.String())
		}
	}
	if err := deskSubCmd(cfg, f.cli(), []string{"status", "extra"}, io.Discard); err == nil || err.Error() != "usage: quartermaster desk status [--json]" {
		t.Fatalf("desk status usage: %v", err)
	}

	var out bytes.Buffer
	if err := deskSubCmd(cfg, f.cli(), []string{"ask", "ship", "it", "--task", "b-2", "--key", "k2"}, &out); err != nil {
		t.Fatal(err)
	}
	d, err := GetDelegation(f.enqueued[0])
	if err != nil || d.Goal != "ship it" || d.Task != "b-2" || d.CreatedBy != "desk" || f.ensured != 1 {
		t.Fatalf("delegation %+v, %v; ensured %d", d, err, f.ensured)
	}
	if !strings.Contains(out.String(), "delegated "+d.ID+" to quartermaster-exec") || !strings.Contains(out.String(), "follow it with `quartermaster desk status`") {
		t.Fatalf("out = %q", out.String())
	}
	// The same key through coordinator ask is the same delegation.
	out.Reset()
	if err := coordinatorSubCmd(cfg, f.cli(), []string{"ask", "ship it", "--task", "b-2", "--key", "k2", "--json"}, &out); err != nil || !strings.Contains(out.String(), d.ID) || !strings.Contains(out.String(), `"deduped": true`) {
		t.Fatalf("coordinator ask under the desk's key: %v, %s", err, out.String())
	}
	if err := deskSubCmd(cfg, f.cli(), []string{"ask"}, io.Discard); err == nil || !strings.HasPrefix(err.Error(), `usage: quartermaster desk ask "<goal>"`) {
		t.Fatalf("desk ask usage: %v", err)
	}
	// --wait exits as coordinator ask --wait does, and its timeout names desk wait.
	err = deskSubCmd(cfg, f.cli(), []string{"ask", "slow", "--wait", "--timeout", "50ms"}, io.Discard)
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != delegationExitTimeout || !strings.Contains(err.Error(), "waits again") || !strings.Contains(err.Error(), "`quartermaster desk wait dlg-") {
		t.Fatalf("desk ask --wait: %v", err)
	}
	if err := deskSubCmd(Config{CoordinatorName: "quartermaster", CoordinatorAgent: "pi"}, f.cli(), []string{"ask", "x"}, io.Discard); err == nil || !strings.Contains(err.Error(), `desk ask needs coordinator_mode = "delegated"`) {
		t.Fatalf("desk ask in direct mode: %v", err)
	}
	if deskSubcommands["reply"] || deskSubcommands["serve-exec"] {
		t.Fatal("desk takes Layer 2's subcommands")
	}
	if err := deskSubCmd(cfg, f.cli(), []string{"reply"}, io.Discard); err == nil || !strings.Contains(err.Error(), "`quartermaster coordinator reply`") {
		t.Fatalf("desk reply: %v", err)
	}
}

// Bare `desk` takes only --agent: a subcommand after flags, another
// argument or one of coordinator's flags is refused.
func TestDeskOpenArgsCheck(t *testing.T) {
	parse := func(args ...string) ([]string, *flag.FlagSet) {
		fs := flag.NewFlagSet("desk", flag.ContinueOnError)
		fs.String("agent", "", "")
		for _, name := range []string{"direct", "exec", "handoff", "handoff-show"} {
			fs.Bool(name, false, "")
		}
		fs.String("notes-file", "", "")
		fs.Bool("json", false, "")
		fs.String("by", "coordinator", "")
		pos, err := interspersed(fs, args)
		if err != nil {
			t.Fatal(err)
		}
		return pos, fs
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, ""},
		{[]string{"--agent", "claude"}, ""},
		{[]string{"--agent", "claude", "status"}, "put flags after the subcommand: quartermaster desk status"},
		{[]string{"open"}, `unknown desk command "open" (status, ask, action or ack)`},
		{[]string{"--exec"}, "desk takes only --agent, not --exec (`quartermaster coordinator` takes --direct, --exec and --handoff;"},
		{[]string{"--direct", "--handoff"}, "not --direct, --handoff ("},
		{[]string{"--json", "--agent", "pi", "--by", "tj"}, "not --by, --json ("},
	} {
		pos, fs := parse(tc.args...)
		err := deskOpenArgsCheck(pos, fs)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%q: err = %v, want %q", tc.args, err, tc.want)
		}
	}
}

// `quartermaster desk` end to end in direct mode: it fails closed naming
// coordinator_mode, and herdr hears nothing but the failure notification.
func TestRunDeskDirectModeFailsClosed(t *testing.T) {
	dir := t.TempDir()
	cfgDir, repo := filepath.Join(dir, "config"), filepath.Join(dir, "repo")
	for _, d := range []string{cfgDir, repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("repo = "+jsonString(repo)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(dir, "state"))
	bin, calls := fakeHerdrBin(t, dir, `[]`, "quartermaster")
	t.Setenv("HERDR_BIN_PATH", bin)
	err := run([]string{"desk"})
	if err == nil || !strings.Contains(err.Error(), `quartermaster desk needs coordinator_mode = "delegated"`) {
		t.Fatalf("err = %v", err)
	}
	for _, l := range strings.Split(strings.TrimSpace(herdrCalls(t, calls)), "\n") {
		if l != "" && !strings.HasPrefix(l, "notification show quartermaster: desk failed") {
			t.Errorf("herdr call in direct mode: %q", l)
		}
	}
	if _, err := os.Stat((Config{}).deskDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("direct mode created the desk directory: %v", err)
	}
	// Layer 2's reply is named as such before its flags fail to parse.
	if err := run([]string{"desk", "reply", "dlg-0123456789ab", "--status", "done"}); err == nil || !strings.Contains(err.Error(), "`quartermaster coordinator reply`") {
		t.Fatalf("desk reply: %v", err)
	}
}

// serve-exec refuses to run outside delegated mode over pi-rpc.
func TestCoordinatorServeExecNeedsDelegatedRPC(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	for _, cfg := range []Config{
		{CoordinatorName: "quartermaster", CoordinatorAgent: "pi"},
		{CoordinatorName: "quartermaster", CoordinatorAgent: "claude", CoordinatorMode: coordinatorModeDelegated},
	} {
		if err := coordinatorSubCmd(cfg, (&fakeCoordinatorEnv{}).cli(), []string{"serve-exec"}, io.Discard); err == nil || !strings.Contains(err.Error(), "quartermaster-exec runs only") {
			t.Errorf("%+v: %v", cfg, err)
		}
	}
	if !coordinatorSubcommands[coordinatorExecServeArgv()[1]] || coordinatorExecServeArgv()[0] != "coordinator" {
		t.Fatalf("serve argv %q is not a coordinator subcommand", coordinatorExecServeArgv())
	}
}

func TestExitErrorUnwraps(t *testing.T) {
	inner := errors.New("still running")
	var err error = &exitError{code: delegationExitTimeout, err: inner}
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 6 || !errors.Is(err, inner) || err.Error() != "still running" {
		t.Fatalf("exitError = %v", err)
	}
	if (&exitError{code: 3}).Error() != "exit status 3" {
		t.Fatal("bare exit status text")
	}
}

// quartermaster-exec's pi serves the exec layer even when the process that
// started it was the desk session, and its own finished delegations reach
// the desk inbox through the same idempotent hook as replies.
func TestCoordinatorExecServeOptions(t *testing.T) {
	dir := fakeTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	t.Setenv(layerEnv, layerDesk)
	cfg := defaultConfig()
	cfg.CoordinatorAgent, cfg.CoordinatorMode = "pi", coordinatorModeDelegated
	opts, err := coordinatorExecServeOptions(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Every supervisor start, the ticker's restarts included, leaves pi the
	// current coordinator guide with its Layer 2 section.
	for _, f := range []string{"AGENTS.md", "CLAUDE.md"} {
		if b, err := os.ReadFile(filepath.Join(coordinatorHome(), f)); err != nil || string(b) != coordinatorGuide(cfg) || !strings.Contains(string(b), "you are Layer 2") {
			t.Fatalf("%s = %.80q, %v", f, b, err)
		}
	}
	var layers []string
	for _, kv := range opts.Env {
		if k, v, _ := strings.Cut(kv, "="); k == layerEnv {
			layers = append(layers, v)
		}
	}
	if !slices.Equal(layers, []string{layerExec}) || !slices.Contains(opts.Env, layerEnvLegacy+"="+layerExec) {
		t.Fatalf("%s values %q in %q", layerEnv, layers, opts.Env)
	}
	d, _ := CreateDelegation(DelegationRequest{Goal: "refused five times"}, time.Time{})
	d, err = ReplyDelegation(d.ID, DelegationReply{State: DelegationBlocked, Summary: "pi refused"}, time.Time{}, opts.OnTerminal)
	if err != nil || !d.Notified {
		t.Fatalf("hook: %+v, %v", d, err)
	}
	if _, ok := findDeskDelegationEvent(d.ID, DeskDelegationFailed); !ok {
		t.Fatal("no delegation_failed for the supervisor's own ending")
	}
}

// Concurrent cancels record one delegation_failed: the result is written
// under the delegation's lock.
func TestCoordinatorReplyConcurrentCancel(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	d, err := CreateDelegation(DelegationRequest{Goal: "race"}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := rpcDelegatedConfig()
	errs := make(chan error, 8)
	for range 8 {
		go func() {
			errs <- coordinatorSubCmd(cfg, (&fakeCoordinatorEnv{}).cli(), []string{"reply", d.ID, "--status", "canceled", "--summary", "never mind"}, io.Discard)
		}()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	items, _ := readDeskEvents()
	for _, it := range items {
		if it.DelegationID == d.ID {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d results for one canceled delegation", n)
	}
}

// snapshotTree reads every file under dir, by path relative to it.
func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// `desk ack` acknowledges a delegation's results (by its id) and a desk item
// nothing else clears (by its event id), refuses a decision that waits on an
// answer or a live cause and a Layer 2 caller, and never reads or writes
// <state>/inbox.
func TestDeskAck(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := rpcDelegatedConfig()
	f := &fakeCoordinatorEnv{env: map[string]string{layerEnv: layerDesk}, wd: cfg.deskDir()}
	ack := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := deskSubCmd(cfg, f.cli(), append([]string{"ack"}, args...), &out)
		return out.String(), err
	}
	d, err := CreateDelegation(DelegationRequest{Goal: "ship it"}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := coordinatorSubCmd(cfg, f.cli(), []string{"reply", d.ID, "--status", "done", "--summary", "Shipped it and closed its task.", "--tasks", "b-1"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	// A notice nothing else clears (the fleet-wide lease-expired alert), a
	// needs_me question, and a dialog Layer 2's own pi raised.
	_, notice, err := storeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Key: "alert||1--lease_expired.json", Reason: string(EventLeaseExpired),
		Question: "lease expired", Source: &DeskEventSource{File: "1--lease_expired.json", Kind: EventLeaseExpired, At: t0}, Clears: &InboxCondition{Kind: "manual"}, At: t0})
	if err != nil {
		t.Fatal(err)
	}
	_, question, err := storeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Task: "b-1", Key: "needs_me|b-1|fp", Reason: needsMeGateRunCommand,
		Question: "RUN: make deploy", Clears: &InboxCondition{Kind: "needs_me", Task: "b-1", Key: "fp"}, At: t0})
	if err != nil {
		t.Fatal(err)
	}
	_, dialog, err := storeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Target: layer2Target, Key: layer2DeskKey("h1"), ExpectHash: "h1", Question: "Allow?", At: t0})
	if err != nil {
		t.Fatal(err)
	}
	// The inbox is Layer 2's: here it can be neither read nor written, and
	// it ends as it began.
	if err := writeEvent(Event{Task: "b-1", Kind: EventNeedsYou, At: t0, Summary: "raw"}); err != nil {
		t.Fatal(err)
	}
	inbox := snapshotTree(t, inboxDir())
	if err := os.Chmod(inboxDir(), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(inboxDir(), 0o700) })

	// One refused id fails the call, and nothing moves.
	if _, err := ack(d.ID, deskEventID(question)); err == nil || !strings.Contains(err.Error(), "it is b-1's live needs_me, and clears itself once it is answered or resolved") {
		t.Fatalf("ack of a needs_me question: %v", err)
	}
	if n := len(pendingResults(t, d.ID)); n != 1 {
		t.Fatalf("a refused call archived the delegation's result (%d pending)", n)
	}
	for args, want := range map[string]string{
		deskEventID(dialog): "waits on the operator's answer",
		"dlg-ffffffffffff":  "no pending desk event or delegation result",
		"../x":              "invalid desk event or delegation id",
	} {
		if _, err := ack(args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ack %s: %v, want %q", args, err, want)
		}
	}
	// A delegation id, and an event id given as its file name.
	out, err := ack(d.ID, notice)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "acknowledged "+d.ID+" (delegation_done)") || !strings.Contains(out, "acknowledged "+deskEventID(notice)+" (decision_needed)") {
		t.Fatalf("out = %q", out)
	}
	left, _ := readDeskEvents()
	if len(left) != 2 || left[0].File != question || left[1].File != dialog {
		t.Fatalf("pending after ack = %+v", left)
	}
	if done := deskFiles(t, deskEventsDoneDir()); len(done) != 2 {
		t.Fatalf("archive = %v", done)
	}
	// Again: already acknowledged.
	out, err = ack(d.ID, deskEventID(notice), "--json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Acknowledged []deskAck `json:"acknowledged"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc.Acknowledged) != 2 || !doc.Acknowledged[0].Already || !doc.Acknowledged[1].Already {
		t.Fatalf("repeat ack = %s, %v", out, err)
	}
	// The desk view lists neither now; the decisions left carry no ack.
	all, _ := ListDelegations()
	view := buildDeskContext(cfg, deskContextInput{events: left, delegations: all, now: t0})
	if len(view.Delegations) != 0 || len(view.NeedsYourDecision) != 2 {
		t.Fatalf("desk view after ack = %+v", view)
	}
	for _, v := range view.NeedsYourDecision {
		if v.Ack != "" || v.ID == "" {
			t.Errorf("decision %+v offers an ack", v)
		}
	}
	// Layer 2 may not acknowledge the desk's inbox.
	f.env[layerEnv] = layerExec
	if _, err := ack(deskEventID(notice)); err == nil || !strings.Contains(err.Error(), "desk ack is the desk session's") {
		t.Fatalf("Layer 2's ack: %v", err)
	}
	f.env[layerEnv] = layerDesk
	if _, err := ack(); err == nil || err.Error() != deskAckUsage {
		t.Fatalf("bare ack: %v", err)
	}
	if err := os.Chmod(inboxDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if after := snapshotTree(t, inboxDir()); !maps.Equal(after, inbox) {
		t.Fatalf("inbox changed: %v, was %v", after, inbox)
	}
}

// trackedShortTempDir is mkShortTempDir for a test, with the dir tracked so a
// killed run still stops the postgres cluster in it and removes it.
//
// The dir goes under pgFixtureBaseDir when it gives a short enough socket path,
// otherwise wherever mkShortTempDir puts it.
func trackedShortTempDir(prefix string, port int) (string, error) {
	if base := pgFixtureBaseDir(); base != "" {
		if dir, err := os.MkdirTemp(base, prefix); err == nil {
			sock := filepath.Join(dir, "s", fmt.Sprintf(".s.PGSQL.%d", port))
			if len(sock) <= maxSocketPath && os.Chmod(dir, 0o700) == nil {
				testleak.Track(dir)
				return dir, nil
			}
			_ = os.RemoveAll(dir)
		}
	}
	dir, err := mkShortTempDir(prefix, port)
	if err == nil {
		testleak.Track(dir)
	}
	return dir, err
}

// pgFixtureBaseDir is where store test clusters live: QM_PG_TEST_DIR if set,
// else a writable tmpfs (/dev/shm, then /tmp) with room for a few clusters,
// else "" for os.TempDir(). The store requires fsync=on, and on a disk-backed
// TMPDIR (QM_TEST_KEEP_TMPDIR=1) each cluster's initdb and commits wait on the
// disk; on tmpfs fsync costs nothing. Only the cluster dirs move; other
// scratch still honors QM_TEST_KEEP_TMPDIR.
var pgFixtureBaseDir = sync.OnceValue(func() string {
	if d := os.Getenv("QM_PG_TEST_DIR"); d != "" {
		return d
	}
	for _, cand := range []string{"/dev/shm", "/tmp"} {
		if !isExecTmpfsWithSpace(cand, 2<<30) {
			continue
		}
		if f, err := os.CreateTemp(cand, "qmpg-probe-*"); err == nil {
			name := f.Name()
			_ = f.Close()
			_ = os.Remove(name)
			return cand
		}
	}
	return ""
})
