package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMain points every directory this tool could touch at a scratch home, so
// no test reaches the live config or state: HOME alone is not enough, since
// configBase prefers XDG_CONFIG_HOME, and an unisolated migration test
// once moved a live config dir. Tests that need other dirs set their own.
func TestMain(m *testing.M) {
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
	os.Setenv("HOME", home)
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	os.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	for _, k := range []string{"HERDR_BIN_PATH", "HERDR_SOCKET_PATH", "HERDR_SESSION", "BEADS_DIR"} {
		os.Unsetenv(k)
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
	os.RemoveAll(home)
	cleanupTmp()
	os.Exit(code)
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
	agents     []Agent
	execErr    error
	execAlive  bool
	ensured    int
	enqueued   []string
	onEnqueue  func(Delegation)
	started    int
	focused    []string
	woke       []time.Time
	env        map[string]string
	wd         string
	tail       []string
	execStatus coordinatorExecStatus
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
		execStatus: func() (coordinatorExecStatus, error) { return f.execStatus, nil },
		enqueue: func(d Delegation) (coordinatorExecReply, error) {
			f.enqueued = append(f.enqueued, d.ID)
			if f.onEnqueue != nil {
				f.onEnqueue(d)
			}
			return coordinatorExecReply{OK: true}, nil
		},
		startLayer2: func() (string, error) { f.started++; return "w9:p1", nil },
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
	if err := coordinatorSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "ship", "the", "thing", "--bead", "b-1", "--key", "k1"}, &out); err != nil {
		t.Fatal(err)
	}
	all, _ := ListDelegations()
	if len(all) != 1 || all[0].Goal != "ship the thing" || all[0].Bead != "b-1" || all[0].CreatedBy != "desk" || all[0].State != DelegationQueued {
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
	if err := coordinatorSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "ship the thing", "--bead", "b-1", "--key", "k1", "--json"}, &out); err != nil {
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
		"parked then timeout": {func(d Delegation) {
			_, _ = TransitionDelegation(d.ID, DelegationParked, "waiting on the operator", "coordinator", time.Time{})
		}, delegationExitTimeout},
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
		d, err := CreateDelegation(DelegationRequest{Goal: goal, Bead: "b-1"}, time.Time{})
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
	out, err := reply(d.ID, "--status", "done", "--summary", "shipped", "--beads", "b-1,b-2")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := GetDelegation(d.ID); got.State != DelegationDone || !got.Notified || !slices.Equal(got.Beads, []string{"b-1", "b-2"}) {
		t.Fatalf("done = %+v", got)
	}
	if results(DeskDelegationDone, d.ID) != 1 || len(f.woke) != 1 || !strings.Contains(out, "delegation_done") {
		t.Fatalf("results %d, woke %v, out %q", results(DeskDelegationDone, d.ID), f.woke, out)
	}
	if _, err := reply(d.ID, "--status", "done", "--summary", "shipped"); err != nil {
		t.Fatalf("repeat reply: %v", err)
	}
	if results(DeskDelegationDone, d.ID) != 1 || len(f.woke) != 1 {
		t.Fatalf("a repeated reply wrote %d results, woke %d times", results(DeskDelegationDone, d.ID), len(f.woke))
	}
	if _, err := reply(d.ID, "--status", "blocked", "--summary", "changed my mind"); !errors.Is(err, errDelegationTerminal) {
		t.Fatalf("a different outcome after done: %v", err)
	}

	for _, st := range []string{DelegationBlocked, DelegationNeedsTJ, "canceled"} {
		d := newDelegation("try " + st)
		if _, err := reply(d.ID, "--status", st, "--summary", "because"); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
		got, _ := GetDelegation(d.ID)
		if deskDelegationOutcome(got) != st || results(DeskDelegationFailed, d.ID) != 1 {
			t.Fatalf("%s: delegation %+v, %d failed results", st, got, results(DeskDelegationFailed, d.ID))
		}
		e, ok := findDeskDelegationEvent(d.ID, DeskDelegationFailed)
		if !ok || e.Reason != st || e.Question != "try "+st || e.Bead != "b-1" {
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
	if _, err := writeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Bead: "b-1", Key: "needs_me|b-1|x", At: t0}); err != nil {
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
