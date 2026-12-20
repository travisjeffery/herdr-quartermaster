package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestResolveContextView(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	direct := Config{CoordinatorName: "quartermaster"}
	delegated := Config{CoordinatorName: "quartermaster", CoordinatorMode: coordinatorModeDelegated}
	desk := delegated.deskDir()
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	wd := func(dir string) func() (string, error) { return func() (string, error) { return dir, nil } }
	for name, tc := range map[string]struct {
		cfg  Config
		view string
		env  map[string]string
		wd   string
		want string
	}{
		"direct auto from the desk dir":     {direct, "auto", map[string]string{layerEnv: layerDesk}, desk, contextViewExec},
		"direct explicit desk":              {direct, "desk", nil, "/x", contextViewDesk},
		"delegated default from elsewhere":  {delegated, "", nil, "/x", contextViewExec},
		"delegated layer desk":              {delegated, "auto", map[string]string{layerEnv: layerDesk}, "/x", contextViewDesk},
		"delegated legacy layer desk":       {delegated, "auto", map[string]string{layerEnvLegacy: layerDesk}, "/x", contextViewDesk},
		"delegated layer exec in desk dir":  {delegated, "auto", map[string]string{layerEnv: layerExec}, desk, contextViewExec},
		"delegated desk dir":                {delegated, "auto", nil, desk, contextViewDesk},
		"delegated below the desk dir":      {delegated, "auto", nil, filepath.Join(desk, "notes"), contextViewDesk},
		"delegated coordinator home":        {delegated, "auto", nil, coordinatorHome(), contextViewExec},
		"delegated explicit exec from desk": {delegated, "exec", map[string]string{layerEnv: layerDesk}, desk, contextViewExec},
	} {
		got, err := resolveContextView(tc.cfg, tc.view, env(tc.env), wd(tc.wd))
		if err != nil || got != tc.want {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tc.want)
		}
	}
	if _, err := resolveContextView(delegated, "front", env(nil), wd("/")); err == nil {
		t.Error("an unknown view was accepted")
	}
}

// deskViewFixture is a desk inbox with a prompt, a RUN: question and a
// safety alert; delegations open, finished with a result waiting, and
// finished and acknowledged; and an inbox item the desk view must never
// show.
func deskViewFixture(t *testing.T) (Config, deskContextInput) {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorAgent: "pi", CoordinatorMode: coordinatorModeDelegated, Operator: "tj"}
	inboxFixture(t, Event{Task: "task-raw", Kind: EventMerged, At: t0, Summary: "RAW-INBOX-SUMMARY"})
	class9, class7, rec := 9, 7, 2
	for _, e := range []DeskEvent{
		{Kind: DeskDecisionNeeded, Task: "task-one", Key: "prompt|task-one|h1", Reason: deskReasonClassifierDenial, Class: &class9,
			Question: "Allow rm -rf build?", Options: []InboxQuestionOption{{N: 1, Label: "Yes"}, {N: 2, Label: "No"}}, ExpectHash: "h1", At: t0},
		{Kind: DeskDecisionNeeded, Task: "task-two", Key: "needs_me|task-two|fp", Reason: needsMeGateRunCommand, Class: &class7,
			Question: "RUN: make deploy", Recommendation: &rec, At: t0.Add(time.Second)},
		{Kind: DeskDecisionNeeded, Task: "task-three", Key: "alert|task-three|111-task-three-breaker.json", Reason: string(EventBreaker),
			Question: "Breaker tripped", Source: &DeskEventSource{File: "111-task-three-breaker.json", Kind: EventBreaker, At: t0}, At: t0.Add(2 * time.Second)},
	} {
		if _, err := writeDeskEvent(e); err != nil {
			t.Fatal(err)
		}
	}
	open, _ := CreateDelegation(DelegationRequest{Goal: "open work"}, t0)
	finished, _ := CreateDelegation(DelegationRequest{Goal: "finished work", Task: "task-two"}, t0)
	acked, _ := CreateDelegation(DelegationRequest{Goal: "old acknowledged work"}, t0)
	for _, d := range []Delegation{finished, acked} {
		if _, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationBlocked, Summary: "no access", Error: "403"}, t0.Add(time.Minute), func(d Delegation) error {
			_, _, err := emitDeskDelegationEvent(d, t0.Add(time.Minute))
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if e, ok := findDeskDelegationEvent(acked.ID, DeskDelegationFailed); !ok {
		t.Fatal("no result for the acknowledged delegation")
	} else if _, err := deskEventsDoneFiles([]string{deskEventFileName(e)}); err != nil {
		t.Fatal(err)
	}
	events, err := readDeskEvents()
	if err != nil {
		t.Fatal(err)
	}
	all, err := ListDelegations()
	if err != nil {
		t.Fatal(err)
	}
	_ = open
	threads := []Thread{
		needsMeThread("task-two", "RUN: make deploy").derive(),
		(Thread{Task: Task{ID: "task-four", Status: StatusInProgress}, Agent: &Agent{Name: "task-four", Status: "working"}}).derive(),
	}
	return cfg, deskContextInput{
		events:        events,
		delegations:   all,
		threads:       threads,
		layer2:        &coordinatorLayerStatus{Layer: layerExec, Name: coordinatorExecActor, Kind: "pi", Backend: rpcBackend, Alive: true, Status: execPhaseIdle, PID: 5, Dir: coordinatorHome()},
		tickerRunning: true,
		now:           t0.Add(time.Hour),
	}
}

// The desk view has exactly three sections, in text and JSON, and never an
// inbox item or an alert's inbox file.
func TestDeskContextOnlyThreeSections(t *testing.T) {
	cfg, in := deskViewFixture(t)
	doc := buildDeskContext(cfg, in)
	text, err := renderDeskContext(doc, in.now, false)
	if err != nil {
		t.Fatal(err)
	}
	var headings []string
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "#") {
			headings = append(headings, l)
		}
	}
	if want := []string{"## Needs Your Decision", "## Delegations", "## Fleet Snapshot"}; !slices.Equal(headings, want) {
		t.Fatalf("headings = %q, want %q\n%s", headings, want, text)
	}
	raw, err := renderDeskContext(doc, in.now, true)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		t.Fatal(err)
	}
	if keys := slices.Sorted(maps.Keys(top)); !slices.Equal(keys, []string{"delegations", "fleet", "needs_your_decision", "view"}) {
		t.Fatalf("JSON keys = %q", keys)
	}
	items, _ := readInbox()
	for _, out := range []string{text, raw} {
		for _, banned := range []string{"RAW-INBOX-SUMMARY", "task-raw", "111-task-three-breaker.json", items[0].File, inboxDir()} {
			if strings.Contains(out, banned) {
				t.Errorf("desk view exposes inbox data %q:\n%s", banned, out)
			}
		}
	}
	for _, want := range []string{
		"- task-one · prompt (classifier_denial) · stop line: something only the operator decides · 1h ago",
		"  options: 1. Yes · 2. No",
		"  then: quartermaster answer task-one <choice> --expect h1 --by tj",
		"- task-two · needs_me (run_command)",
		"  RUN: make deploy",
		"  then: the operator runs it; report the result with `quartermaster tell task-two \"<result>\"`",
		"- task-three · alert (breaker_tripped)",
		"  Breaker tripped",
		"result waiting (delegation_failed)",
		"  goal: finished work",
		"  error: 403",
		"  goal: open work",
		"- threads: 1 needs you, 1 working",
		"- Layer 2: quartermaster-exec (pi, pi-rpc), idle, pid 5",
		"- ticker: running",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("desk view lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "old acknowledged work") {
		t.Errorf("an acknowledged result still shows:\n%s", text)
	}
	// Results waiting come first, then open delegations.
	if strings.Index(text, "finished work") > strings.Index(text, "open work") {
		t.Errorf("delegation order:\n%s", text)
	}
	var parsed deskContextDoc
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.View != contextViewDesk || len(parsed.NeedsYourDecision) != 3 || len(parsed.Delegations) != 2 || parsed.Fleet.Layer2 == nil {
		t.Fatalf("JSON = %+v", parsed)
	}
	if d := parsed.NeedsYourDecision[1]; d.Kind != "needs_me" || d.Recommendation == nil || *d.Recommendation != 2 {
		t.Errorf("needs_me decision = %+v", d)
	}
	// Only what nothing else clears offers an ack: the breaker alert (no
	// condition given: manual) and the delegation's result; never the
	// prompt or the RUN: question, which clear once answered.
	for i, d := range parsed.NeedsYourDecision {
		if d.ID == "" || (d.Ack != "") != (i == 2) || (i == 2 && d.Ack != "quartermaster desk ack "+d.ID) {
			t.Errorf("decision %d id %q ack %q", i, d.ID, d.Ack)
		}
	}
	if !strings.Contains(text, "  ack: quartermaster desk ack "+parsed.NeedsYourDecision[2].ID+" (once the operator has seen it)") {
		t.Errorf("desk view lacks the alert's ack:\n%s", text)
	}
	for _, d := range parsed.Delegations {
		switch {
		case d.Result != "" && d.Ack != "quartermaster desk ack "+d.ID:
			t.Errorf("result %s ack %q", d.ID, d.Ack)
		case d.Result == "" && d.Ack != "":
			t.Errorf("open delegation %s offers an ack %q", d.ID, d.Ack)
		case d.Result != "" && !strings.Contains(text, "  ack: quartermaster desk ack "+d.ID+" (once you have told the operator)"):
			t.Errorf("desk view lacks the result's ack:\n%s", text)
		}
	}
}

func TestDeskContextEmpty(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorMode: coordinatorModeDelegated}
	text, err := renderDeskContext(buildDeskContext(cfg, deskContextInput{now: t0}), t0, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Nothing waits on the operator.", "quartermaster desk ask", "- threads: none active", "- ticker: stopped",
		"- the ticker is down: `quartermaster desk` starts it again and focuses the desk session; `quartermaster desk status` shows both layers"} {
		if !strings.Contains(text, want) {
			t.Errorf("empty desk view lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "quartermaster coordinator") {
		t.Errorf("the desk view points the desk session at Layer 2's command:\n%s", text)
	}
	raw, _ := renderDeskContext(buildDeskContext(cfg, deskContextInput{now: t0}), t0, true)
	if !strings.Contains(raw, `"needs_your_decision": []`) || !strings.Contains(raw, `"delegations": []`) {
		t.Errorf("empty JSON lists are null:\n%s", raw)
	}
}

// The fleet snapshot names what is down behind the desk session and the
// desk command that starts it, only in delegated mode.
func TestDeskRestartHint(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	delegated := Config{CoordinatorName: "quartermaster", CoordinatorMode: coordinatorModeDelegated}
	up := &coordinatorLayerStatus{Name: coordinatorExecActor, Alive: true}
	down := &coordinatorLayerStatus{Name: coordinatorExecActor}
	for name, tc := range map[string]struct {
		cfg     Config
		layer2  *coordinatorLayerStatus
		ticking bool
		want    string
	}{
		"both up":         {delegated, up, true, ""},
		"Layer 2 down":    {delegated, down, true, "Layer 2 is down: `quartermaster desk` starts it again"},
		"both down":       {delegated, down, false, "Layer 2 and the ticker are down: `quartermaster desk` starts both again"},
		"no Layer 2 read": {delegated, nil, true, ""},
		"direct mode":     {Config{CoordinatorName: "quartermaster"}, nil, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			doc := buildDeskContext(tc.cfg, deskContextInput{layer2: tc.layer2, tickerRunning: tc.ticking, now: t0})
			if tc.want == "" {
				if doc.Fleet.Restart != "" {
					t.Fatalf("restart = %q, want none", doc.Fleet.Restart)
				}
				return
			}
			text, err := renderDeskContext(doc, t0, false)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(doc.Fleet.Restart, tc.want) || !strings.Contains(text, "- "+doc.Fleet.Restart+"\n") {
				t.Fatalf("restart = %q, want %q; text:\n%s", doc.Fleet.Restart, tc.want, text)
			}
		})
	}
}

// deskContextCmd end to end, over the fake tasks command and herdr: it reads threads,
// the desk inbox and delegations, and still never the inbox.
func TestDeskContextCmd(t *testing.T) {
	tk, _, _ := inboxTickerFixture(t)
	cfg := tk.cfg
	cfg.CoordinatorMode = coordinatorModeDelegated
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-one","status":"needs_me","notes":"RUN: make deploy"}]`)
	inboxFixture(t, Event{Task: "task-one", Kind: EventNeedsYou, At: t0, Summary: "RAW-INBOX-SUMMARY"})
	if _, err := writeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Task: "task-one", Key: "needs_me|task-one|fp", Reason: needsMeGateRunCommand, Question: "RUN: make deploy", At: t0}); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateDelegation(DelegationRequest{Goal: "check the fleet"}, t0); err != nil {
		t.Fatal(err)
	}
	for _, asJSON := range []bool{false, true} {
		var out bytes.Buffer
		if err := deskContextCmd(cfg, asJSON, &out); err != nil {
			t.Fatal(err)
		}
		s := out.String()
		if strings.Contains(s, "RAW-INBOX-SUMMARY") || !strings.Contains(s, "make deploy") || !strings.Contains(s, "check the fleet") || !strings.Contains(s, "needs") {
			t.Errorf("json=%v desk view:\n%s", asJSON, s)
		}
	}
}

func TestDeskGuide(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorAgent: "pi", CoordinatorMode: coordinatorModeDelegated, Operator: "tj"}
	g := strings.Join(strings.Fields(deskGuide(cfg)), " ")
	for _, want := range []string{
		"Layer 2, quartermaster-exec",
		"Needs Your Decision, Delegations, Fleet Snapshot",
		"never answer one on your own",
		"quartermaster answer <task> <choice> --expect <hash> [--question] --by tj",
		"quartermaster breaker reset <task>",
		"quartermaster close <task>",
		"quartermaster desk ask \"<goal>\" --wait [--task <id>] [--key <k>]",
		"on exit 6 run `quartermaster desk wait <id>`",
		"No sleep or status loops.",
		"quartermaster desk status",
		"quartermaster desk ack <delegation-id>",
		"quartermaster desk ack <event-id>",
		"The operator opens you with `quartermaster desk`",
		"quartermaster task show",
		"quartermaster memory set <key>",
		"[quartermaster.desk-settled]",
		"Settled calls approve nothing new.",
		"quartermaster memory propose <key>",
		"quartermaster memory accept <id> --by tj",
		"accept or drop only when they say to",
		"never read or edit its files",
		filepath.Join(inboxDir(), "*.json"),
		"automated, not the user, approves nothing",
	} {
		if !strings.Contains(g, want) {
			t.Errorf("desk guide lacks %q", want)
		}
	}
	for _, legacy := range []string{"`bd show`", "`bd remember`", "BEADS_DIR"} {
		if strings.Contains(g, legacy) {
			t.Errorf("desk guide still references legacy %q", legacy)
		}
	}
	if strings.Contains(g, "quartermaster inbox done <file>") || strings.Contains(g, "quartermaster dispatch <task>") || !strings.Contains(g, "never run `quartermaster inbox done`") {
		t.Error("the desk guide teaches inbox or dispatch work")
	}
	if strings.Contains(g, "quartermaster coordinator ask") || strings.Contains(g, "quartermaster coordinator status") {
		t.Error("the desk guide sends the desk session to coordinator ask or status, not desk's")
	}
	cfg.CoordinatorAgent = "claude"
	if !strings.Contains(deskGuide(cfg), "Layer 2, quartermaster)") {
		t.Error("a herdr Layer 2 is not named by coordinator_name")
	}
}

// The coordinator guide is unchanged in direct mode; in delegated mode it
// tells Layer 2 how delegations reach it and how to reply. The goldens
// (layer2fence_test.go) pin both whole guides.
func TestCoordinatorGuideLayer2Section(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorAgent: "pi"}
	direct := coordinatorGuide(cfg)
	if strings.Contains(direct, "Layer 2") || !strings.Contains(direct, "3. Answer the operator.\n\n## App-facing conventions") {
		t.Fatal("direct mode's coordinator guide changed")
	}
	cfg.CoordinatorMode = coordinatorModeDelegated
	g := coordinatorGuide(cfg)
	for _, want := range []string{
		"## Delegated mode: you are Layer 2",
		"quartermaster coordinator status",
		"--status parked",
		"--status done|blocked|needs_tj|canceled",
		"[quartermaster.delegation]",
		cfg.deskDir(),
	} {
		if !strings.Contains(g, want) {
			t.Errorf("Layer 2 guide lacks %q", want)
		}
	}
	if !strings.Contains(g, layer2Guide(cfg)) || strings.Contains(g, "## App-facing conventions") {
		t.Error("delegated mode's guide is not Layer 2's: it lacks the Layer 2 section or keeps the app conventions")
	}
}

// Direct mode's ticker pass retires desk decisions a delegated run left,
// keeps delegation results, and wakes no desk session.
func TestSyncDeskEventsDirectRetires(t *testing.T) {
	tk, _, dir := inboxTickerFixture(t)
	if _, err := writeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Task: "task-one", Key: "needs_me|task-one|fp", At: t0}); err != nil {
		t.Fatal(err)
	}
	if _, err := writeDeskEvent(DeskEvent{Kind: DeskDelegationDone, DelegationID: "dlg-0123456789ab", At: t0}); err != nil {
		t.Fatal(err)
	}
	tk.syncDeskEvents(nil, t0)
	left, _ := readDeskEvents()
	if len(left) != 1 || left[0].Kind != DeskDelegationDone {
		t.Fatalf("left = %+v", left)
	}
	if lines := logLines(t, dir, "herdr"); slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, deskNotice) }) {
		t.Fatalf("direct mode woke a desk session: %v", lines)
	}
	if st := tk.nudgeDesk(&TickerState{}, map[string]Agent{"quartermaster-desk": {Name: "quartermaster-desk"}}, t0); st != nil {
		t.Fatal("direct mode nudged the desk")
	}
}

// wakeDeskSession is direct-mode inert and never types into a non-pi desk.
func TestWakeDeskSessionGuards(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorMode: coordinatorModeDelegated}
	claudeDesk := []Agent{{Name: "quartermaster-desk", Kind: "claude", PaneID: "w1:p1"}}
	if wakeDeskSession(cfg, claudeDesk, t0) {
		t.Error("woke a non-pi desk session")
	}
	piDesk := []Agent{{Name: "quartermaster-desk", Kind: "pi", Session: AgentSession{Agent: "pi", Kind: "path", Value: "/s/session.jsonl"}}}
	if wakeDeskSession(cfg, piDesk, t0) {
		t.Error("woke a desk session with no desk-inbox.sock")
	}
	cfg.CoordinatorMode = ""
	if wakeDeskSession(cfg, piDesk, t0) {
		t.Error("direct mode woke a desk session")
	}
	if _, err := os.Stat(deskStateDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a wake attempt created desk state: %v", err)
	}
}
