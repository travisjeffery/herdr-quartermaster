package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseDeskRoute(t *testing.T) {
	for _, tc := range []struct {
		text string
		want *deskRoute // nil: not routed
	}{
		{"status", &deskRoute{Kind: deskRouteStatus, Args: []string{"context", "--view", "desk"}}},
		{"  Status?  ", &deskRoute{Kind: deskRouteStatus, Args: []string{"context", "--view", "desk"}}},
		{"ack dlg-1 20261216T000000Z-alert", &deskRoute{Kind: deskRouteAck, IDs: []string{"dlg-1", "20261216T000000Z-alert"}}},
		{"answer task-2 2", &deskRoute{Kind: deskRouteAnswer, Target: "task-2", Choice: 2}},
		{"answer quartermaster-exec 1", &deskRoute{Kind: deskRouteAnswer, Target: layer2Target, Choice: 1}},
		{`close task-3 --reason "shipped, PR merged and verified"`, &deskRoute{Kind: deskRouteClose, Target: "task-3", Args: []string{"close", "task-3", "--reason", "shipped, PR merged and verified"}}},
		{"close task-3 --reason=done   twice", &deskRoute{Kind: deskRouteClose, Target: "task-3", Args: []string{"close", "task-3", "--reason", "done twice"}}},
		{"CLOSE task-3 --reason 'superseded by task-4'", &deskRoute{Kind: deskRouteClose, Target: "task-3", Args: []string{"close", "task-3", "--reason", "superseded by task-4"}}},

		// Prose, pi's own commands and anything context-dependent go to the model.
		{"", nil},
		{"status please", nil},
		{"what's the status?", nil},
		{"/status", nil},
		{"status\nand then close task-3", nil},
		{"2", nil},
		{"yes", nil},
		{"option 2", nil},
		{"ack", nil},
		{"ack --all", nil},
		{"ack ../x", nil},
		{"ack " + strings.Repeat("a ", deskRouteAckMax+1), nil},
		{"answer task-2", nil},
		{"answer task-2 2 and tell it to hurry", nil},
		{"answer task-2 0", nil},
		{"answer task-2 two", nil},
		{"answer ../task 1", nil},
		{"close task-3", nil},
		{"close task-3 once the PR merges", nil},
		{"close the loop on task-3 --reason done", nil},
		{"close task-3 --reason", nil},
		{`close task-3 --reason "done" --by worker`, nil},
		{`close task-3 --reason ""`, nil},
		{"close quartermaster-exec --reason done", nil},
	} {
		got, ok := parseDeskRoute(tc.text)
		switch {
		case tc.want == nil && ok:
			t.Errorf("parseDeskRoute(%q) = %+v, want no route", tc.text, got)
		case tc.want != nil && !ok:
			t.Errorf("parseDeskRoute(%q) not routed, want %+v", tc.text, *tc.want)
		case tc.want != nil && (got.Kind != tc.want.Kind || got.Target != tc.want.Target || got.Choice != tc.want.Choice ||
			!slices.Equal(got.Args, tc.want.Args) || !slices.Equal(got.IDs, tc.want.IDs)):
			t.Errorf("parseDeskRoute(%q) = %+v, want %+v", tc.text, got, *tc.want)
		}
	}
	// A delegation's result comes back as an automated input carrying the
	// operator's request; it is the model's to answer, whatever was asked.
	result := formatDeskHandoffResult(deskHandoff{Delegation: "dlg-1", Request: "status"}, Delegation{ID: "dlg-1", State: DelegationDone, Terminal: true}, "status")
	if got, ok := parseDeskRoute(result); ok {
		t.Errorf("delegation result input routed as %+v, want the model", got)
	}
}

// A routed answer runs exactly the command the desk guide shows the model
// for that decision, so it needs exactly the approval that command needs.
func TestDeskRouteAnswerIsTheDeskHintCommand(t *testing.T) {
	cfg := defaultConfig()
	r := &deskRouter{operator: cfg.operatorName()}
	class := 4
	opts := []InboxQuestionOption{{N: 1, Label: "Approve"}, {N: 2, Label: "Deny"}}
	for _, e := range []DeskEvent{
		{Kind: DeskDecisionNeeded, Bead: "task-1", Key: deskDecisionKey("prompt", "task-1", "h1"), ExpectHash: "h1", Class: &class, Options: opts},
		{Kind: DeskDecisionNeeded, Bead: "task-2", Key: deskDecisionKey("needs_me", "task-2", "fp"), ExpectHash: "h2", Options: opts, Question: "Ship it?"},
		{Kind: DeskDecisionNeeded, Target: layer2Target, Key: deskDecisionKey(layer2DecisionKind, layer2Target, "h3"), ExpectHash: "h3", Options: opts},
	} {
		want := strings.Replace(deskAnswerHint(cfg, deskDecisionKind(e), e), "<choice>", "2", 1)
		got := "quartermaster " + strings.Join(r.answerArgs(e, 2), " ")
		if got != want {
			t.Errorf("routed answer for %s = %q, want the desk hint %q", e.Key, got, want)
		}
	}
	rt, ok := parseDeskRoute(`close task-3 --reason "shipped"`)
	if !ok {
		t.Fatal("close not parsed")
	}
	if rt, ok = r.resolve(rt); !ok || strings.Join(rt.Args, " ") != "close task-3 --reason shipped --by "+cfg.operatorName() {
		t.Fatalf("routed close = %q (%v), want the desk guide's close by the operator", rt.Args, ok)
	}
}

func TestDeskRouterResolve(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir()) // an unknown ack id checks the archive
	class := 3
	two := []InboxQuestionOption{{N: 1, Label: "Yes"}, {N: 2, Label: "No"}}
	needsMe := func(bead, hash string) DeskEventItem {
		return DeskEventItem{DeskEvent: DeskEvent{Kind: DeskDecisionNeeded, Bead: bead, Key: deskDecisionKey("needs_me", bead, hash), ExpectHash: hash, Options: two}}
	}
	items := []DeskEventItem{
		needsMe("task-q", "hq"),
		{DeskEvent: DeskEvent{Kind: DeskDecisionNeeded, Bead: "task-p", Key: deskDecisionKey("prompt", "task-p", "hp"), ExpectHash: "hp", Class: &class, Options: two}},
		// agent_blocked is not answered with a choice, so task-p's prompt is the only card.
		{DeskEvent: DeskEvent{Kind: DeskDecisionNeeded, Bead: "task-p", Key: deskDecisionKey("agent_blocked", "task-p", "")}},
		{DeskEvent: DeskEvent{Kind: DeskDecisionNeeded, Bead: "task-run", Key: deskDecisionKey("needs_me", "task-run", "r"), ExpectHash: "hr", Options: two, Question: "RUN: make deploy"}},
		{DeskEvent: DeskEvent{Kind: DeskDecisionNeeded, Bead: "task-free", Key: deskDecisionKey("needs_me", "task-free", "f"), ExpectHash: "hf", Question: "What should the title be?"}},
		needsMe("task-two", "h1"),
		needsMe("task-two", "h2"),
		{DeskEvent: DeskEvent{Kind: DeskDelegationDone, DelegationID: "dlg-done", Bead: "task-d"}, File: "20261216T000000.000000001Z-delegation_done.json"},
	}
	r := &deskRouter{operator: "op", events: func() ([]DeskEventItem, error) { return items, nil }}
	resolve := func(text string) ([]string, bool) {
		rt, ok := parseDeskRoute(text)
		if !ok {
			t.Fatalf("%q did not parse", text)
		}
		rt, ok = r.resolve(rt)
		return rt.Args, ok
	}
	for text, want := range map[string]string{
		"answer task-q 2": "answer task-q 2 --question --expect hq --by op",
		"answer task-p 1": "answer task-p 1 --expect hp --class 3 --by op",
	} {
		if got, ok := resolve(text); !ok || strings.Join(got, " ") != want {
			t.Errorf("resolve(%q) = %q (%v), want %q", text, got, ok, want)
		}
	}
	for _, text := range []string{
		"answer task-q 3",    // no such option
		"answer task-none 1", // no card
		"answer task-run 1",  // a RUN: command is the operator's to run
		"answer task-free 1", // a free-text question
		"answer task-two 1",  // two cards: which one?
		"ack nope-1",         // nothing pending by that id
		"ack dlg-done nope-1",
	} {
		if got, ok := resolve(text); ok {
			t.Errorf("resolve(%q) = %q, want it sent to the model", text, got)
		}
	}
	if _, ok := resolve("ack dlg-done"); !ok {
		t.Error("ack of a pending delegation result not routed")
	}

	if _, ok := resolve("close task-q --reason done"); !ok {
		t.Error("close not routed")
	}
	// With self-host passkeys a Web UI close needs a fresh passkey; a typed
	// one goes to the model as before, while answers keep their own
	// passkey check at the answer boundary.
	r.closePasskey = true
	if _, ok := resolve("close task-q --reason done"); ok {
		t.Error("close routed under self_host_webauthn, want the model")
	}
	if _, ok := resolve("answer task-q 2"); !ok {
		t.Error("answer not routed under self_host_webauthn")
	}
	r.closePasskey = false

	r.authoritative = true
	for _, text := range []string{"answer task-q 2", "close task-q --reason done"} {
		if _, ok := resolve(text); ok {
			t.Errorf("resolve(%q) routed under authoritative_v2, want the model", text)
		}
	}
	if _, ok := resolve("status"); !ok {
		t.Error("status not routed under authoritative_v2")
	}
}

func TestConfigDeskRouteInputs(t *testing.T) {
	load := func(t *testing.T, desk string) Config {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("repo = \"/tmp/repo\"\n[desk]\n"+desk), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := load(t, "")
	on := deskDaemonOptions{Env: []string{"A=1"}, Dir: "/desk"}.withRouter(cfg)
	if on.Router == nil || on.Router.operator != cfg.operatorName() || on.Router.run == nil || on.Router.closePasskey {
		t.Fatalf("default router = %+v, want on, by the operator", on.Router)
	}
	cfg.Tap.SelfHostWebAuthn = true
	if pk := (deskDaemonOptions{}).withRouter(cfg); pk.Router == nil || !pk.Router.closePasskey {
		t.Fatalf("router under self_host_webauthn = %+v, want close sent to the model", pk.Router)
	}
	if off := (deskDaemonOptions{}).withRouter(load(t, "route_inputs = false\n")); off.Router != nil {
		t.Fatal("route_inputs = false still routes")
	}
}

// fakeDeskRoute stands in for running quartermaster.
type fakeDeskRoute struct {
	mu      sync.Mutex
	calls   [][]string
	out     string
	err     error
	release chan struct{} // non-nil: run waits for it (or for cancellation)
	started chan struct{}
}

func newFakeDeskRoute(out string, err error) *fakeDeskRoute {
	return &fakeDeskRoute{out: out, err: err, started: make(chan struct{}, 16)}
}

func (f *fakeDeskRoute) run(ctx context.Context, args []string) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, slices.Clone(args))
	release := f.release
	f.mu.Unlock()
	f.started <- struct{}{}
	if release != nil {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-release:
		}
	}
	return f.out, f.err
}

func (f *fakeDeskRoute) Calls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func routedDeskOptions(env fakeDeskDaemonEnv, f *fakeDeskRoute) deskDaemonOptions {
	opts := env.options()
	opts.Router = &deskRouter{operator: "op", run: f.run}
	return opts
}

// waitRoutedTurn waits for inputID's turn to end and returns its timeline.
func waitRoutedTurn(t *testing.T, client *DeskDaemonClient, inputID string) []DeskUIEvent {
	t.Helper()
	var evs []DeskUIEvent
	waitDeskCondition(t, inputID+" turn end", func() bool {
		snap, err := client.Snapshot(context.Background(), 500)
		if err != nil {
			return false
		}
		evs = nil
		ended := false
		for _, ev := range snap.Events {
			if ev.InputID == inputID {
				evs = append(evs, ev)
				ended = ended || ev.Kind == DeskUIEventTurnEnd
			}
		}
		return ended
	})
	return evs
}

// assertRoutedTurn checks a routed input's timeline reads as a normal turn,
// marked as handled without a model call, with reply as its answer.
func assertRoutedTurn(t *testing.T, evs []DeskUIEvent, reply string, failed bool) {
	t.Helper()
	var kinds []string
	for _, ev := range evs {
		k := ev.Kind
		if ev.InputState != "" {
			k += ":" + ev.InputState
		}
		kinds = append(kinds, k)
	}
	want := []string{
		DeskUIEventInputAdmitted + ":" + DeskInputAdmitted,
		DeskUIEventInputState + ":" + DeskInputInFlight,
		DeskUIEventTurnStart,
		DeskUIEventAssistantMessage,
		DeskUIEventInputState + ":" + DeskInputCompleted,
		DeskUIEventTurnEnd,
	}
	if !slices.Equal(kinds, want) {
		t.Fatalf("routed timeline = %q, want %q", kinds, want)
	}
	turn := evs[2].TurnID
	if !strings.HasPrefix(turn, deskRouteTurnPrefix) {
		t.Fatalf("routed turn id %q, want prefix %q", turn, deskRouteTurnPrefix)
	}
	for _, ev := range evs[1:] {
		if ev.TurnID != turn {
			t.Fatalf("%s turn id %q, want %q", ev.Kind, ev.TurnID, turn)
		}
	}
	for _, ev := range []DeskUIEvent{evs[1], evs[2], evs[3], evs[5]} {
		if ev.Reason != deskRouteReason {
			t.Fatalf("%s reason %q, want %q", ev.Kind, ev.Reason, deskRouteReason)
		}
	}
	msg := evs[3]
	if msg.Role != "assistant" || msg.Provider != deskRouteProvider || msg.Model != deskRouteModel || msg.Text != reply || msg.Error != failed {
		t.Fatalf("routed reply = %+v, want %q (error %v) from %s/%s", msg, reply, failed, deskRouteProvider, deskRouteModel)
	}
}

func assertNoModelCall(t *testing.T, env fakeDeskDaemonEnv) {
	t.Helper()
	for _, rec := range env.readLog(t) {
		if rec["type"] == "prompt" || rec["type"] == "steer" {
			t.Fatalf("routed input reached the model: %v", rec["type"])
		}
	}
}

func TestDeskDaemonRoutesStatusWithoutModel(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	f := newFakeDeskRoute("## Needs Your Decision\n\nNothing waits on the operator.\n", nil)
	opts := routedDeskOptions(env, f)
	opts.Disposable = true
	client, _ := startTestDeskDaemon(t, opts)
	ctx := context.Background()

	in := DeskSubmitInput{InputID: "inp-status", ClientID: "web-1", Text: "status"}
	rec, deduped, err := client.Submit(ctx, in)
	if err != nil || deduped || rec.State != DeskInputInFlight {
		t.Fatalf("submit = (%+v, %v, %v), want in flight", rec, deduped, err)
	}
	reply := "## Needs Your Decision\n\nNothing waits on the operator."
	assertRoutedTurn(t, waitRoutedTurn(t, client, in.InputID), reply, false)
	done := waitDeskInputState(t, client, in.InputID, DeskInputCompleted)
	if !strings.HasPrefix(done.TurnID, deskRouteTurnPrefix) || !done.SentAt.IsZero() {
		t.Fatalf("routed record = %+v, want a code turn and no model send", done)
	}
	if got := f.Calls(); len(got) != 1 || !slices.Equal(got[0], []string{"context", "--view", "desk"}) {
		t.Fatalf("ran %q, want the desk view", got)
	}
	// A retry returns the receipt and never runs the command again.
	if again, deduped, err := client.Submit(ctx, in); err != nil || !deduped || again.State != DeskInputCompleted {
		t.Fatalf("retry = (%+v, %v, %v), want the completed receipt", again, deduped, err)
	}
	if n := len(f.Calls()); n != 1 {
		t.Fatalf("retry ran the command again (%d runs)", n)
	}
	// The exchange is carried into the next fresh model session.
	c, err := loadDeskCarry()
	if err != nil || len(c.Exchanges) != 1 || c.Exchanges[0].Operator != "status" || c.Exchanges[0].Desk != reply {
		t.Fatalf("carry = %+v (%v), want the routed exchange", c, err)
	}
	assertNoModelCall(t, env)
}

func TestDeskDaemonRoutesAckWithoutModel(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	f := newFakeDeskRoute("", nil)
	client, _ := startTestDeskDaemon(t, routedDeskOptions(env, f))

	d, err := CreateDelegation(DelegationRequest{Goal: "check the canary", Bead: "task-1"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if d, err = ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, By: "coordinator", Summary: "canary green"}, t0, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := emitDeskDelegationEvent(d, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: "inp-ack", ClientID: "web-1", Text: "ack " + d.ID}); err != nil {
		t.Fatal(err)
	}
	assertRoutedTurn(t, waitRoutedTurn(t, client, "inp-ack"), "acknowledged "+d.ID+" ("+string(DeskDelegationDone)+")", false)
	snap, err := client.Snapshot(context.Background(), 500)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(snap.Events, func(ev DeskUIEvent) bool {
		return ev.Kind == DeskUIEventDeskAck && slices.Contains(ev.AckIDs, d.ID)
	}) {
		t.Fatal("routed ack emitted no desk_ack event")
	}
	items, err := readDeskEvents()
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(items, func(it DeskEventItem) bool { return it.DelegationID == d.ID }) {
		t.Fatal("routed ack left the result pending")
	}
	if got := f.Calls(); len(got) != 0 {
		t.Fatalf("ack ran %q, want the daemon's own ack", got)
	}
	assertNoModelCall(t, env)
}

func TestDeskDaemonRoutesAnswerWithoutModel(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	f := newFakeDeskRoute("answered task-2: 2 Hold; the bead is in_progress\n", nil)
	client, _ := startTestDeskDaemon(t, routedDeskOptions(env, f))
	class := 4
	if _, _, err := storeDeskEvent(DeskEvent{
		Kind: DeskDecisionNeeded, Bead: "task-2", Key: deskDecisionKey("needs_me", "task-2", "fp"), Class: &class,
		Question: "Roll out to the second region?", ExpectHash: "abc123",
		Options: []InboxQuestionOption{{N: 1, Label: "Roll out"}, {N: 2, Label: "Hold"}}, At: t0,
	}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: "inp-answer", ClientID: "tty-1", Text: "answer task-2 2"}); err != nil {
		t.Fatal(err)
	}
	assertRoutedTurn(t, waitRoutedTurn(t, client, "inp-answer"), "answered task-2: 2 Hold; the bead is in_progress", false)
	want := []string{"answer", "task-2", "2", "--question", "--expect", "abc123", "--by", "op"}
	if got := f.Calls(); len(got) != 1 || !slices.Equal(got[0], want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
	assertNoModelCall(t, env)
}

func TestDeskDaemonRoutesCloseWithoutModel(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	f := newFakeDeskRoute("closed task-3\n", nil)
	client, _ := startTestDeskDaemon(t, routedDeskOptions(env, f))

	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: "inp-close", ClientID: "web-1", Text: `close task-3 --reason "PR merged, canary verified"`}); err != nil {
		t.Fatal(err)
	}
	assertRoutedTurn(t, waitRoutedTurn(t, client, "inp-close"), "closed task-3", false)
	want := []string{"close", "task-3", "--reason", "PR merged, canary verified", "--by", "op"}
	if got := f.Calls(); len(got) != 1 || !slices.Equal(got[0], want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
	assertNoModelCall(t, env)
}

// A guard's refusal is the answer: the routed command is the model's, so
// it is refused exactly as the model's would be, and nothing retries it.
func TestDeskDaemonRoutedRefusalIsReported(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	f := newFakeDeskRoute("quartermaster: "+errCardPasskeyRequired.Error()+"\n", errors.New("exit status 1"))
	client, _ := startTestDeskDaemon(t, routedDeskOptions(env, f))
	if _, _, err := storeDeskEvent(DeskEvent{
		Kind: DeskDecisionNeeded, Bead: "task-pk", Key: deskDecisionKey("needs_me", "task-pk", "fp"),
		Question: "Approve the prod apply?", ExpectHash: tapPasskeyHashPrefix + "abc",
		Options: []InboxQuestionOption{{N: 1, Label: "Apply"}}, At: t0,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: "inp-pk", ClientID: "web-1", Text: "answer task-pk 1"}); err != nil {
		t.Fatal(err)
	}
	evs := waitRoutedTurn(t, client, "inp-pk")
	assertRoutedTurn(t, evs, "quartermaster: "+errCardPasskeyRequired.Error()+"\nexit status 1", true)
	if n := len(f.Calls()); n != 1 {
		t.Fatalf("refused answer ran %d times, want once", n)
	}
	assertNoModelCall(t, env)
}

func TestDeskDaemonUnmatchedInputsReachModelUnchanged(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	f := newFakeDeskRoute("", nil)
	client, _ := startTestDeskDaemon(t, routedDeskOptions(env, f))
	if _, _, err := storeDeskEvent(DeskEvent{
		Kind: DeskDecisionNeeded, Bead: "task-run", Key: deskDecisionKey("needs_me", "task-run", "r"),
		Question: "RUN: make deploy", At: t0,
	}); err != nil {
		t.Fatal(err)
	}
	texts := []string{
		"status please",
		"2",
		"answer task-9 1",   // no card on task-9
		"answer task-run 1", // a RUN: command is not answered with a choice
		"ack nope-1",        // nothing pending by that id
		"close task-3 once the PR merges",
	}
	for i, text := range texts {
		id := "inp-model-" + string(rune('a'+i))
		rec, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: id, ClientID: "web-1", Text: text})
		if err != nil || rec.State != DeskInputAdmitted {
			t.Fatalf("submit %q = (%+v, %v), want admitted for the model", text, rec, err)
		}
		waitDeskInputState(t, client, id, DeskInputCompleted)
	}
	prompts := env.promptMessages(t)
	if len(prompts) != len(texts) {
		t.Fatalf("model got %d prompts, want %d", len(prompts), len(texts))
	}
	for i, text := range texts {
		if !strings.HasSuffix(prompts[i], text) {
			t.Fatalf("prompt %d = %q, want it to end with the operator's text %q", i, prompts[i], text)
		}
	}
	if got := f.Calls(); len(got) != 0 {
		t.Fatalf("unmatched inputs ran %q", got)
	}
}

func TestDeskDaemonRoutesOnlyWhenIdle(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	f := newFakeDeskRoute("view", nil)
	client, _ := startTestDeskDaemon(t, routedDeskOptions(env, f))
	ctx := context.Background()
	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-hold", ClientID: "tty-1", Text: "HOLD long work"}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "turn running", func() bool { _, err := os.Stat(env.inTurnPath); return err == nil })
	rec, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-busy-status", ClientID: "tty-1", Text: "status"})
	if err != nil || rec.State != DeskInputAdmitted {
		t.Fatalf("status during a turn = (%+v, %v), want admitted for the model", rec, err)
	}
	if err := os.WriteFile(env.holdPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitDeskInputState(t, client, "inp-busy-status", DeskInputCompleted)
	if got := f.Calls(); len(got) != 0 {
		t.Fatalf("status during a model turn ran %q, want the model", got)
	}
	if prompts := env.promptMessages(t); !slices.ContainsFunc(prompts, func(p string) bool { return strings.HasSuffix(p, "status") }) {
		t.Fatalf("prompts %q, want status sent to the model", prompts)
	}
}

// A routed command holds the pump: a message sent while it runs waits,
// then reaches the model, so turns stay one at a time and in order.
func TestDeskDaemonRoutedCommandHoldsPump(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	f := newFakeDeskRoute("view", nil)
	f.release = make(chan struct{})
	client, _ := startTestDeskDaemon(t, routedDeskOptions(env, f))
	ctx := context.Background()
	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-r", ClientID: "web-1", Text: "status"}); err != nil {
		t.Fatal(err)
	}
	<-f.started
	rec, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-next", ClientID: "web-1", Text: "and then?"})
	if err != nil || rec.State != DeskInputAdmitted {
		t.Fatalf("submit during a routed command = (%+v, %v)", rec, err)
	}
	time.Sleep(200 * time.Millisecond)
	if prompts := env.promptMessages(t); len(prompts) != 0 {
		t.Fatalf("model prompted while a routed command ran: %q", prompts)
	}
	close(f.release)
	routed := waitRoutedTurn(t, client, "inp-r")
	waitDeskInputState(t, client, "inp-next", DeskInputCompleted)
	snap, err := client.Snapshot(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	var nextStart int64
	for _, ev := range snap.Events {
		if ev.Kind == DeskUIEventTurnStart && ev.InputID == "inp-next" {
			nextStart = ev.Seq
		}
	}
	if end := routed[len(routed)-1]; nextStart == 0 || end.Seq >= nextStart {
		t.Fatalf("model turn started at seq %d, routed turn ended at %d; want the routed turn first", nextStart, end.Seq)
	}
	if n := len(f.Calls()); n != 1 {
		t.Fatalf("routed command ran %d times", n)
	}
}

// A daemon that stops mid-command holds the input as uncertain and never
// runs it again.
func TestDeskDaemonStopMidRouteHoldsUncertain(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	f := newFakeDeskRoute("view", nil)
	f.release = make(chan struct{})
	client, stop := startTestDeskDaemon(t, routedDeskOptions(env, f))
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: "inp-cut", ClientID: "web-1", Text: "close task-3 --reason done"}); err != nil {
		t.Fatal(err)
	}
	<-f.started
	stop()
	rec, err := loadDeskInput("inp-cut")
	if err != nil || rec.State != DeskInputUncertain || !strings.Contains(rec.Error, "outcome is unknown") {
		t.Fatalf("cut-off routed input = (%+v, %v), want uncertain", rec, err)
	}

	client, _ = startTestDeskDaemon(t, routedDeskOptions(env, f))
	time.Sleep(200 * time.Millisecond)
	if ins, err := client.Inputs(context.Background(), "inp-cut"); err != nil || len(ins) != 1 || ins[0].State != DeskInputUncertain {
		t.Fatalf("after restart = (%+v, %v), want still uncertain", ins, err)
	}
	if n := len(f.Calls()); n != 1 {
		t.Fatalf("cut-off command ran %d times, want once", n)
	}
	assertNoModelCall(t, env)
}

func TestDeskDaemonRouterOffSendsEverythingToModel(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options()) // no Router: route_inputs = false
	rec, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: "inp-off", ClientID: "web-1", Text: "status"})
	if err != nil || rec.State != DeskInputAdmitted {
		t.Fatalf("submit = (%+v, %v), want admitted for the model", rec, err)
	}
	done := waitDeskInputState(t, client, "inp-off", DeskInputCompleted)
	if strings.HasPrefix(done.TurnID, deskRouteTurnPrefix) {
		t.Fatalf("router off still routed: %+v", done)
	}
	if prompts := env.promptMessages(t); len(prompts) != 1 || prompts[0] != "status" {
		t.Fatalf("prompts = %q, want status sent unchanged", prompts)
	}
}
