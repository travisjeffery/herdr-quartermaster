package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func handoffTestOptions(env fakeDeskDaemonEnv) deskDaemonOptions {
	opts := disposableTestOptions(env)
	opts.EndTurnAtHandoff = true
	opts.HandoffPoll = 50 * time.Millisecond
	return opts
}

// handoffPrompts returns the prompts pi was sent that bring a delegation's
// result back.
func handoffPrompts(t *testing.T, env fakeDeskDaemonEnv) []string {
	t.Helper()
	var out []string
	for _, m := range env.promptMessages(t) {
		if strings.Contains(m, deskHandoffResultTag) {
			out = append(out, m)
		}
	}
	return out
}

func readDeskHandoffFile(t *testing.T) deskHandoffFile {
	t.Helper()
	var f deskHandoffFile
	if err := rpcLoad(deskDaemonHandoffsPath(), &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// The acceptance path: with the flag on, a delegated prompt's turn ends at
// the hand-off, a prompt sent while the delegation runs is answered at
// once, and each time the delegation parks or finishes the daemon starts a
// turn carrying the operator's request and the result.
func TestDeskDaemonEndsTurnAtHandoffAndResumesOnResult(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	d, err := CreateDelegation(DelegationRequest{Goal: "ship the retry fix", CreatedBy: "desk"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	client, _ := startTestDeskDaemon(t, handoffTestOptions(env))

	const request = "please ship the retry fix"
	submitDeskTurn(t, client, "inp-h1", "DELEGATE "+d.ID+" "+request)
	if cur, err := GetDelegation(d.ID); err != nil || cur.Terminal || cur.State == DelegationParked {
		t.Fatalf("hand-off turn waited on the delegation: %+v, %v", cur, err)
	}
	if f := readDeskHandoffFile(t); len(f.Pending) != 1 || f.Pending[0].Delegation != d.ID || !strings.Contains(f.Pending[0].Request, request) {
		t.Fatalf("pending hand-offs = %+v", f.Pending)
	}

	// The delegation is still running: the next prompt is not held for it.
	submitDeskTurn(t, client, "inp-h2", "what else is open")
	if cur, err := GetDelegation(d.ID); err != nil || cur.Terminal {
		t.Fatalf("delegation finished before the second prompt was answered: %+v, %v", cur, err)
	}
	if n := len(handoffPrompts(t, env)); n != 0 {
		t.Fatalf("%d result turns before any result", n)
	}

	// Parked: a turn relays what it waits on, with the request.
	if _, err := TransitionDelegation(d.ID, DelegationParked, "waits on the operator: which region first", "coordinator", time.Now()); err != nil {
		t.Fatal(err)
	}
	parked, err := GetDelegation(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	parkedInput, _ := deskHandoffResultInput(deskHandoff{}, parked)
	rec := waitDeskInputState(t, client, parkedInput, DeskInputCompleted)
	if rec.ClientID != deskHandoffClientID {
		t.Fatalf("parked result input client = %q", rec.ClientID)
	}

	// Finished: another turn, with the result and the same request.
	if _, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "shipped the retry fix in PR 12", By: "coordinator"}, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	waitDeskInputState(t, client, "handoff-"+d.ID+"-done", DeskInputCompleted)

	prompts := handoffPrompts(t, env)
	if len(prompts) != 2 {
		t.Fatalf("%d result turns, want 2 (parked, done):\n%s", len(prompts), strings.Join(prompts, "\n---\n"))
	}
	for i, want := range []string{"which region first", "shipped the retry fix in PR 12"} {
		p := prompts[i]
		if !strings.Contains(p, request) || !strings.Contains(p, want) || !strings.Contains(p, d.ID) || !strings.Contains(p, "approves nothing") {
			t.Errorf("result turn %d lacks the request, the result or the delegation:\n%s", i, p)
		}
	}
	if !strings.Contains(prompts[0], "is now parked") || !strings.Contains(prompts[1], "is now done") {
		t.Errorf("result turns do not name the state reached:\n%s", strings.Join(prompts, "\n---\n"))
	}
	// The watcher records an admitted result just after admitting it.
	waitDeskCondition(t, "hand-off settled", func() bool {
		f := readDeskHandoffFile(t)
		return len(f.Pending) == 0 && len(f.Answered) == 2
	})

	// Polls after the result bring nothing more.
	time.Sleep(6 * handoffTestOptions(env).HandoffPoll)
	if n := len(handoffPrompts(t, env)); n != 2 {
		t.Fatalf("%d result turns after settling, want 2", n)
	}
}

// With the flag off, the daemon notes no hand-off and starts no turn when a
// delegation finishes: the desk waits in `desk ask --wait`, as before.
func TestDeskDaemonHandoffOffStartsNoResultTurn(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	d, err := CreateDelegation(DelegationRequest{Goal: "ship it", CreatedBy: "desk"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	opts := disposableTestOptions(env)
	opts.HandoffPoll = 50 * time.Millisecond
	client, _ := startTestDeskDaemon(t, opts)
	submitDeskTurn(t, client, "inp-off", "DELEGATE "+d.ID+" ship it")
	if _, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "shipped", By: "coordinator"}, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(6 * opts.HandoffPoll)
	if n := len(env.promptMessages(t)); n != 1 {
		t.Fatalf("%d prompts, want only the operator's", n)
	}
	if _, err := os.Stat(deskDaemonHandoffsPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("hand-offs recorded with the flag off: %v", err)
	}
	ins, err := listDeskInputs()
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range ins {
		if in.ClientID == deskHandoffClientID {
			t.Fatalf("result input %s admitted with the flag off", in.InputID)
		}
	}
}

// A hand-off recorded before a restart still brings its result back, once.
func TestDeskDaemonHandoffSurvivesRestart(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	d, err := CreateDelegation(DelegationRequest{Goal: "rotate the key", CreatedBy: "desk"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationBlocked, Summary: "the vault is sealed", Error: "sealed", By: "coordinator"}, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if err := rpcPrivateDir(deskDaemonDir()); err != nil {
		t.Fatal(err)
	}
	asked := time.Now().Add(-time.Minute).UTC()
	if err := rpcSave(deskDaemonHandoffsPath(), deskHandoffFile{Pending: []deskHandoff{{Delegation: d.ID, Request: "rotate the signing key", At: asked, HandedAt: asked}}}); err != nil {
		t.Fatal(err)
	}
	client, _ := startTestDeskDaemon(t, handoffTestOptions(env))
	waitDeskInputState(t, client, "handoff-"+d.ID+"-blocked", DeskInputCompleted)
	prompts := handoffPrompts(t, env)
	if len(prompts) != 1 || !strings.Contains(prompts[0], "rotate the signing key") || !strings.Contains(prompts[0], "the vault is sealed") || !strings.Contains(prompts[0], "is now blocked") {
		t.Fatalf("result turns after restart:\n%s", strings.Join(prompts, "\n---\n"))
	}
	waitDeskCondition(t, "hand-off settled", func() bool { return len(readDeskHandoffFile(t).Pending) == 0 })
}

// The daemon reads hand-offs from what `desk ask` prints: the no-wait line
// names the delegation; the --wait line does not, since that turn answers
// with the result itself.
func TestDeskHandoffIDsMatchDeskAskOutput(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := rpcDelegatedConfig()
	f := &fakeCoordinatorEnv{execAlive: true, execStatus: coordinatorExecStatus{Alive: true, Phase: execPhaseIdle, PID: 7}, env: map[string]string{layerEnv: layerDesk}, wd: cfg.deskDir()}
	var out bytes.Buffer
	if err := deskSubCmd(cfg, f.cli(), []string{"ask", "ship", "it", "--key", "k1"}, &out); err != nil {
		t.Fatal(err)
	}
	if ids := deskHandoffIDs("$ quartermaster desk ask ...\n" + out.String()); len(ids) != 1 || ids[0] != f.enqueued[0] {
		t.Fatalf("hand-offs in %q = %v, want [%s]", out.String(), ids, f.enqueued[0])
	}
	// Asked again under its key: the same delegation.
	out.Reset()
	if err := deskSubCmd(cfg, f.cli(), []string{"ask", "ship", "it", "--key", "k1"}, &out); err != nil {
		t.Fatal(err)
	}
	if ids := deskHandoffIDs(out.String()); len(ids) != 1 || ids[0] != f.enqueued[0] {
		t.Fatalf("deduped hand-off in %q = %v", out.String(), ids)
	}
	out.Reset()
	_ = deskSubCmd(cfg, f.cli(), []string{"ask", "slow", "--wait", "--timeout", "20ms"}, &out)
	if !strings.Contains(out.String(), "delegated ") {
		t.Fatalf("--wait output = %q", out.String())
	}
	if ids := deskHandoffIDs(out.String()); len(ids) != 0 {
		t.Fatalf("--wait output read as a hand-off: %v", ids)
	}
}

func TestDeskHandoffResultInput(t *testing.T) {
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		h      deskHandoff
		d      Delegation
		want   string
		parked bool
	}{
		{"running", deskHandoff{}, Delegation{ID: "dlg-1", State: DelegationRunning}, "", false},
		{"parked", deskHandoff{}, Delegation{ID: "dlg-1", State: DelegationParked, UpdatedAt: at}, "handoff-dlg-1-parked-" + strconv.FormatInt(at.UnixNano(), 10), true},
		{"parked, already brought back", deskHandoff{Parked: at}, Delegation{ID: "dlg-1", State: DelegationParked, UpdatedAt: at}, "", false},
		{"parked again", deskHandoff{Parked: at}, Delegation{ID: "dlg-1", State: DelegationParked, UpdatedAt: at.Add(time.Hour)}, "handoff-dlg-1-parked-" + strconv.FormatInt(at.Add(time.Hour).UnixNano(), 10), true},
		{"done", deskHandoff{Parked: at}, Delegation{ID: "dlg-1", State: DelegationDone, Terminal: true}, "handoff-dlg-1-done", false},
		{"needs_tj", deskHandoff{}, Delegation{ID: "dlg-1", State: DelegationNeedsTJ, Terminal: true}, "handoff-dlg-1-needs_tj", false},
		{"canceled", deskHandoff{}, Delegation{ID: "dlg-1", State: DelegationBlocked, Terminal: true, Canceled: true}, "handoff-dlg-1-canceled", false},
	}
	for _, tc := range cases {
		id, parked := deskHandoffResultInput(tc.h, tc.d)
		if id != tc.want || !parked.IsZero() != tc.parked {
			t.Errorf("%s: input %q parked %v, want %q parked %v", tc.name, id, parked, tc.want, tc.parked)
		}
		if id != "" && validDeskInputID(id) != nil {
			t.Errorf("%s: %q is not a valid input id", tc.name, id)
		}
	}
	long := strings.Repeat("x", 90)
	if id, _ := deskHandoffResultInput(deskHandoff{}, Delegation{ID: long, State: DelegationDone, Terminal: true}); validDeskInputID(id) != nil || !strings.HasPrefix(id, "handoff-") {
		t.Errorf("an id too long for an input id gives %q", id)
	}
}

// A result turn that hands work off again carries the operator's original
// request, not the automated prompt it was sent.
func TestDeskHandoffRequestThroughResultTurn(t *testing.T) {
	asked := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	s := &deskDaemon{}
	s.handoff.file.Answered = []deskHandoffAnswer{{Input: "handoff-dlg-1-done", Request: "fix the flaky deploy", Images: 1, At: asked}}
	h := s.handoffRequestLocked([]string{"handoff-dlg-1-done"})
	if h.Request != "fix the flaky deploy" || h.Images != 1 || !h.At.Equal(asked) {
		t.Fatalf("request through a result turn = %+v", h)
	}
	p := formatDeskHandoffResult(h, Delegation{ID: "dlg-2", State: DelegationDone, Terminal: true}, "dlg-2 done: redeployed")
	for _, want := range []string{deskHandoffResultTag + "\n", "approves nothing", "dlg-2", "is now done", "[operator 2026-12-16T09:00:00Z]\nfix the flaky deploy\n", "[1 image attachment(s) not carried]", "[result]\ndlg-2 done: redeployed"} {
		if !strings.Contains(p, want) {
			t.Errorf("result prompt lacks %q:\n%s", want, p)
		}
	}
}

func TestDeskGuideEndTurnAtHandoff(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", "/state")
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorAgent: "pi", CoordinatorMode: coordinatorModeDelegated, Operator: "tj"}
	waitGuide := deskGuide(cfg)

	off := false
	for _, desk := range []DeskConfig{{Daemon: false}, {Daemon: true, EndTurnAtHandoff: &off}} {
		c := cfg
		c.Desk = desk
		if g := deskGuide(c); g != waitGuide {
			t.Errorf("desk %+v: guide differs from the waiting one:\n%s", desk, g)
		}
	}
	if !strings.Contains(waitGuide, "quartermaster desk ask \"<goal>\" --wait") || !strings.Contains(waitGuide, "- A finished wait prints the result") {
		t.Errorf("the waiting guide lost its wait:\n%s", waitGuide)
	}

	cfg.Desk = DeskConfig{Daemon: true} // on by default with the daemon
	g := deskGuide(cfg)
	for _, want := range []string{
		"quartermaster desk ask \"<goal>\" [--task <id>] [--key <k>]`, tell the operator, and end your turn; never wait or poll.",
		"`" + deskHandoffResultTag + "` turn with the request; answer that. It prints the result",
		"quartermaster desk ack <delegation-id>",
	} {
		if !strings.Contains(g, want) {
			t.Errorf("guide lacks %q:\n%s", want, g)
		}
	}
	if strings.Contains(g, "--wait [") || strings.Contains(g, "desk wait <id>") {
		t.Errorf("the hand-off guide still waits:\n%s", g)
	}
	// The same budget context_fix_test.go gives the desk guide, which grew
	// when a turn started carrying settled calls and the desk learned to
	// propose a correction instead of storing one.
	if len(g) > 3750 {
		t.Errorf("hand-off guide is %d bytes, over the desk guide's 3750-byte budget", len(g))
	}
}

func TestDeskConfigEndTurnAtHandoff(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		desk DeskConfig
		want bool
	}{
		{DeskConfig{}, false},
		{DeskConfig{EndTurnAtHandoff: &on}, false}, // no daemon, no result turn
		{DeskConfig{Daemon: true}, true},
		{DeskConfig{Daemon: true, EndTurnAtHandoff: &on}, true},
		{DeskConfig{Daemon: true, EndTurnAtHandoff: &off}, false},
	} {
		if got := tc.desk.endTurnAtHandoff(); got != tc.want {
			t.Errorf("%+v: endTurnAtHandoff = %v, want %v", tc.desk, got, tc.want)
		}
	}
}
