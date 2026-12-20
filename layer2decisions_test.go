package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestLayer2PiGuard(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	if out, err := exec.Command("node", "--test", "testdata/pi-layer2.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

var guardAskDialog = layer2Dialog{Method: "select", Title: fakeGuardAskTitle, Options: []string{"Yes, run it", "No, block it"}}

// A dialog is shown as any approval prompt: the guard's own lines, or a
// header naming Layer 2 for another extension's, with numbered options (none
// for text), under a hash that depends only on what it asks.
func TestLayer2DialogPrompt(t *testing.T) {
	p := guardAskDialog.prompt()
	if strings.Join(p.Lines, "|") != "pi guard asks: Bash command|kubectl delete ns scratch|this needs a human" || p.Choices() != "1 Yes, run it · 2 No, block it" || len(p.Hash) != 8 {
		t.Fatalf("guard ask prompt = %+v", p)
	}
	if !guardAskDialog.guardAsk() || (layer2Decision{Dialog: guardAskDialog}).reason() != deskReasonLayer2GuardAsk {
		t.Error("the guard's ask is not recognised as one")
	}
	again := layer2Dialog{Method: "select", Title: fakeGuardAskTitle + "\n", Options: guardAskDialog.Options}
	if again.prompt().Hash != p.Hash {
		t.Error("the same question hashed differently")
	}
	other := guardAskDialog
	other.Title = strings.Replace(other.Title, "scratch", "prod", 1)
	if other.prompt().Hash == p.Hash {
		t.Error("a different command hashed the same: an answer for one would release the other")
	}
	confirm := layer2Dialog{Method: "confirm", Title: "Clear session?", Message: "All messages will be lost."}
	cp := confirm.prompt()
	if strings.Join(cp.Lines, "|") != "Layer 2 (quartermaster-exec): an extension asks (confirm)|Clear session?|All messages will be lost." || cp.Choices() != "1 Yes · 2 No" {
		t.Fatalf("confirm prompt = %+v", cp)
	}
	if (layer2Decision{Dialog: confirm}).reason() != deskReasonLayer2Dialog {
		t.Error("another extension's confirm counted as the guard's ask")
	}
	if ip := (layer2Dialog{Method: "input", Title: "Name?"}).prompt(); len(ip.Options) != 0 {
		t.Fatalf("input prompt has options: %+v", ip)
	}
	for _, c := range []struct {
		d    layer2Dialog
		a    layer2Answer
		key  string
		want any
	}{
		{confirm, layer2Answer{Choice: 1, Label: "Yes"}, "confirmed", true},
		{confirm, layer2Answer{Choice: 2, Label: "No"}, "confirmed", false},
		{guardAskDialog, layer2Answer{Choice: 1, Label: "Yes, run it"}, "value", "Yes, run it"},
		{layer2Dialog{Method: "editor"}, layer2Answer{Text: "body"}, "value", "body"},
	} {
		r := c.a.response("ui-9", c.d)
		if r["type"] != "extension_ui_response" || r["id"] != "ui-9" || r[c.key] != c.want || r["cancelled"] != nil {
			t.Errorf("%s response = %v", c.d.Method, r)
		}
	}
}

// A dialog is pending until answered; the answer is given to its return
// once, within its time, and the next return asks again.
func TestTakeLayer2DialogLifecycle(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Now().UTC()
	d, replay, err := takeLayer2Dialog(guardAskDialog, "", now)
	if err != nil || replay != nil || d.Raised != 1 || d.Answer != nil || d.Hash != guardAskDialog.prompt().Hash {
		t.Fatalf("first raise = %+v %v %v", d, replay, err)
	}
	d, replay, err = takeLayer2Dialog(guardAskDialog, "", now.Add(time.Minute))
	if err != nil || replay != nil || d.Raised != 2 || !d.RaisedAt.Equal(now) {
		t.Fatalf("raised again = %+v %v %v", d, replay, err)
	}
	env := promptEnv{cfg: Config{Operator: "alice"}}
	if _, err := answerLayer2(env, "1", d.Hash, "alice", ""); err != nil {
		t.Fatal(err)
	}
	_, replay, err = takeLayer2Dialog(guardAskDialog, "", time.Now().UTC())
	if err != nil || replay == nil || replay.Choice != 1 || replay.Label != "Yes, run it" || replay.By != "alice" {
		t.Fatalf("return after the answer = %+v %v", replay, err)
	}
	d, replay, err = takeLayer2Dialog(guardAskDialog, "", time.Now().UTC())
	if err != nil || replay != nil || d.Answer != nil || d.Raised != 1 {
		t.Fatalf("the answer was given twice: %+v %+v %v", d, replay, err)
	}
	// An answer that ran out asks afresh.
	if _, err := answerLayer2(env, "2", d.Hash, "alice", ""); err != nil {
		t.Fatal(err)
	}
	d, replay, err = takeLayer2Dialog(guardAskDialog, "", time.Now().Add(layer2AnswerTTL+time.Minute))
	if err != nil || replay != nil || d.Answer != nil {
		t.Fatalf("an expired answer was given: %+v %+v %v", d, replay, err)
	}
}

// Only the operator answers Layer 2's question, once, by its hash; text for
// a dialog that takes text. The answer retires the desk event and is
// journaled.
func TestAnswerLayer2(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	env := promptEnv{cfg: Config{Operator: "alice"}}
	now := time.Now().UTC()
	d, _, err := takeLayer2Dialog(guardAskDialog, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raiseLayer2Decision(d, nil, now); err != nil {
		t.Fatal(err)
	}
	for _, by := range []string{"coordinator", "inbox-runner", ""} {
		if _, err := answerPromptVia(env, layer2Target, "1", d.Hash, by, ""); err == nil || !strings.Contains(err.Error(), "only alice answers") {
			t.Errorf("--by %q: err = %v", by, err)
		}
	}
	if _, err := answerPromptVia(env, layer2Target, "1", "0badc0de", "alice", ""); err == nil || !strings.Contains(err.Error(), "no question [0badc0de]") {
		t.Errorf("unknown hash: err = %v", err)
	}
	if _, err := answerPromptVia(env, layer2Target, "3", d.Hash, "alice", ""); err == nil {
		t.Error("an option the question lacks was taken")
	}
	msg, err := answerPromptVia(env, layer2Target, "yes", d.Hash, "alice", "tap (device iphone)")
	if err != nil || !strings.Contains(msg, "1. Yes, run it") {
		t.Fatalf("answer = %q %v", msg, err)
	}
	if _, err := answerPromptVia(env, layer2Target, "2", d.Hash, "alice", ""); err == nil || !strings.Contains(err.Error(), "already answered") {
		t.Errorf("second answer: err = %v", err)
	}
	if pending, _ := readDeskEvents(); len(pending) != 0 {
		t.Errorf("the desk event was not retired: %+v", pending)
	}
	recs, err := readJournal(time.Time{})
	if err != nil || len(recs) != 1 || recs[0].Task != layer2Target || recs[0].Kind != journalPrompt ||
		!strings.Contains(recs[0].Text, "LAYER2 ANSWERED: 1. Yes, run it to pi guard asks: Bash command: kubectl delete ns scratch ["+d.Hash+"] by alice via tap (device iphone)") {
		t.Fatalf("journal = %+v %v", recs, err)
	}

	input, _, err := takeLayer2Dialog(layer2Dialog{Method: "input", Title: "Branch name?"}, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := answerLayer2(env, "  ", input.Hash, "alice", ""); err == nil || !strings.Contains(err.Error(), "takes text") {
		t.Errorf("empty text: err = %v", err)
	}
	if _, err := answerLayer2(env, "release/2026-12", input.Hash, "alice", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := loadLayer2Decision(input.Hash); got.Answer == nil || got.Answer.Text != "release/2026-12" || got.Answer.Choice != 0 {
		t.Fatalf("text answer = %+v", got.Answer)
	}
}

// A decision reaches the desk once, bound to its hash, with how to answer
// it, and only Layer 2's target may stand in for a task.
func TestRaiseLayer2DecisionAndDeskView(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Now().UTC()
	d, _, _ := takeLayer2Dialog(guardAskDialog, "", now)
	tapped := 0
	tap := func(p ApprovalPrompt) []DeskTapLink {
		tapped++
		return []DeskTapLink{{Option: 1, Label: p.Options[0].Label, URL: "http://tap/1"}}
	}
	file, err := raiseLayer2Decision(d, tap, now)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := raiseLayer2Decision(d, tap, now.Add(time.Second)); err != nil || again != file || tapped != 1 {
		t.Fatalf("raised twice: %q %q %v (tap minted %d)", file, again, err, tapped)
	}
	items, _ := readDeskEvents()
	if len(items) != 1 {
		t.Fatalf("desk events = %+v", items)
	}
	e := items[0]
	if e.Kind != DeskDecisionNeeded || e.Target != layer2Target || e.Task != "" || e.ExpectHash != d.Hash || e.Key != "layer2|quartermaster-exec|"+d.Hash ||
		e.Reason != deskReasonLayer2GuardAsk || len(e.Options) != 2 || len(e.TapLinks) != 1 || !strings.HasPrefix(e.Question, "pi guard asks: Bash command\nkubectl delete") {
		t.Fatalf("desk event = %+v", e)
	}
	if !strings.Contains(file, "-quartermaster-exec-decision_needed.json") {
		t.Errorf("file name %q does not name Layer 2", file)
	}
	doc := buildDeskContext(Config{Operator: "alice"}, deskContextInput{events: items, now: now})
	if len(doc.NeedsYourDecision) != 1 {
		t.Fatalf("needs your decision = %+v", doc.NeedsYourDecision)
	}
	v := doc.NeedsYourDecision[0]
	if v.Kind != layer2DecisionKind || v.Target != layer2Target || v.Answer != "quartermaster answer quartermaster-exec <choice> --expect "+d.Hash+" --by alice" {
		t.Fatalf("decision view = %+v", v)
	}
	text, _ := renderDeskContext(doc, now, false)
	if !strings.Contains(text, "- quartermaster-exec · layer2 (layer2_guard_ask)") || !strings.Contains(text, "then: quartermaster answer quartermaster-exec") {
		t.Fatalf("desk view:\n%s", text)
	}
	for _, bad := range []DeskEvent{
		{Kind: DeskDecisionNeeded, Target: "someone-else", At: now},
		{Kind: DeskDecisionNeeded, Target: layer2Target, Task: "b-1", At: now},
	} {
		if _, err := writeDeskEvent(bad); err == nil {
			t.Errorf("wrote %+v", bad)
		}
	}
}

// The prompt and answer commands, the board and a tap reach Layer 2's
// questions through its target, as they reach a worker's prompt through its
// task.
func TestLayer2PromptRouting(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	env := promptEnv{cfg: Config{Operator: "alice"}}
	if _, _, _, err := workerPrompt(env, layer2Target); !errors.Is(err, errNoPrompt) {
		t.Fatalf("no question: err = %v", err)
	}
	now := time.Now().UTC()
	first, _, _ := takeLayer2Dialog(guardAskDialog, "", now)
	second, _, _ := takeLayer2Dialog(layer2Dialog{Method: "confirm", Title: "Push?"}, "", now.Add(time.Second))
	p, host, a, err := workerPrompt(env, layer2Target)
	if err != nil || p.Hash != first.Hash || host != localHost || a.Name != layer2Target || a.Status != "blocked" {
		t.Fatalf("workerPrompt = %+v %s %+v %v", p, host, a, err)
	}
	if p, _, _, err := promptFor(env, layer2Target, second.Hash); err != nil || p.Hash != second.Hash {
		t.Fatalf("promptFor second = %+v %v", p, err)
	}
	out, err := showPrompt(env, layer2Target)
	if err != nil || !strings.Contains(out, "["+first.Hash+"]") || !strings.Contains(out, "["+second.Hash+"]") ||
		!strings.Contains(out, "quartermaster answer quartermaster-exec <choice> --expect "+second.Hash+" --by alice") {
		t.Fatalf("prompt command:\n%s\n%v", out, err)
	}
	if _, err := answerLayer2(env, "2", first.Hash, "alice", ""); err != nil {
		t.Fatal(err)
	}
	if p, _, _, err := workerPrompt(env, layer2Target); err != nil || p.Hash != second.Hash {
		t.Fatalf("after answering the first, workerPrompt = %+v %v", p, err)
	}
	if _, _, _, err := promptFor(env, layer2Target, first.Hash); err == nil {
		t.Error("an answered question is still offered")
	}
}

// A tap link minted for Layer 2's question shows it and answers it, like a
// worker's prompt.
func TestTapAnswersLayer2Question(t *testing.T) {
	s := testTapServer(t, &fakePane{}, "iphone181")
	now := time.Now().UTC()
	d, _, err := takeLayer2Dialog(guardAskDialog, "", now)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := mintTapToken(s.secret, layer2Target, d.Hash, "1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	code, body := tapRequest(s, http.MethodGet, tok, tapPhoneAddr)
	if code != http.StatusOK || !strings.Contains(body, "kubectl delete ns scratch") || !strings.Contains(body, "Answer 1. Yes, run it") {
		t.Fatalf("confirm page = %d %q", code, body)
	}
	code, body = tapRequest(s, http.MethodPost, tok, tapPhoneAddr)
	if code != http.StatusOK || !strings.Contains(body, "Answered") {
		t.Fatalf("answer = %d %q", code, body)
	}
	got, _ := loadLayer2Decision(d.Hash)
	if got.Answer == nil || got.Answer.Choice != 1 || got.Answer.By != "human" || got.Answer.Via != "tap (device iphone181)" {
		t.Fatalf("answer = %+v", got.Answer)
	}
}

// The acceptance test with a fake pi: a guard ask Layer 2's pi raises is
// declined at once and becomes a decision_needed desk event bound to its
// hash; Layer 2 keeps taking delegations; the operator's answer is
// announced once and given to the same dialog's return, once.
func TestCoordinatorExecRoutesDialogsToTheDesk(t *testing.T) {
	h := newExecHarness(t)
	h.opts.OnDecision = func(d layer2Decision) error {
		_, err := raiseLayer2Decision(d, nil, time.Now().UTC())
		return err
	}
	h.start()
	hash := guardAskDialog.prompt().Hash
	response := func(id string) map[string]any {
		for _, r := range h.records() {
			if r["type"] == "extension_ui_response" && r["id"] == id {
				return r
			}
		}
		return nil
	}

	first := mustCreateDelegation(t, DelegationRequest{Goal: "clean up, which DIALOG asks about"})
	mustEnqueue(t, first)
	execEventually(t, "the guard's ask is declined", func() bool { return response("ui-guard-1") != nil })
	if r := response("ui-guard-1"); r["cancelled"] != true {
		t.Fatalf("response = %v", r)
	}
	execEventually(t, "it reaches the desk", func() bool { items, _ := readDeskEvents(); return len(items) == 1 })
	items, _ := readDeskEvents()
	if e := items[0]; e.Kind != DeskDecisionNeeded || e.Target != layer2Target || e.ExpectHash != hash || e.Key != layer2DeskKey(hash) {
		t.Fatalf("desk event = %+v", e)
	}
	execEventually(t, "the delegation runs", func() bool { return delegationState(t, first.ID) == DelegationRunning })
	st := execStatus(t)
	if st.Error != "" || !st.Alive {
		t.Fatalf("the dialog left the supervisor %+v", st)
	}
	// It records the session that asked, which is running, so neither the
	// view nor the ticker takes it for an orphan.
	if d, _ := loadLayer2Decision(hash); len(d.Sessions) != 1 || d.Sessions[0] != st.SessionFile || st.SessionFile == "" || readLayer2Liveness().orphaned(d) {
		t.Fatalf("decision sessions = %q, supervisor's %q, orphaned %v", d.Sessions, st.SessionFile, readLayer2Liveness().orphaned(d))
	}
	layer2LastOrphanSweep.Store(0)
	if err := layer2OrphanTickHook(Ticker{log: log.New(io.Discard, "", 0)}, tickPass{Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if d, _ := loadLayer2Decision(hash); d.Answer != nil {
		t.Fatalf("the ticker retired a running session's question: %+v", d.Answer)
	}

	// Layer 2 keeps taking delegations, and the same question raised again
	// is the same decision.
	second := mustCreateDelegation(t, DelegationRequest{Goal: "something else"})
	mustEnqueue(t, second)
	execEventually(t, "a later delegation runs", func() bool { return delegationState(t, second.ID) == DelegationRunning })
	third := mustCreateDelegation(t, DelegationRequest{Goal: "retry before any answer: DIALOG"})
	mustEnqueue(t, third)
	execEventually(t, "the second ask is declined", func() bool { r := response("ui-guard-2"); return r != nil && r["cancelled"] == true })
	if d, _ := loadLayer2Decision(hash); d.Raised != 2 {
		t.Fatalf("raised = %d, want 2", d.Raised)
	}
	if items, _ := readDeskEvents(); len(items) != 1 {
		t.Fatalf("the same question reached the desk twice: %+v", items)
	}

	// The operator answers; pi is told once it is idle.
	if _, err := answerLayer2(promptEnv{cfg: Config{}}, "1", hash, "human", "board"); err != nil {
		t.Fatal(err)
	}
	notices := func() []string {
		var out []string
		for _, p := range h.prompts() {
			if strings.HasPrefix(p, coordinatorExecAnswerTag) {
				out = append(out, p)
			}
		}
		return out
	}
	execEventually(t, "pi hears the answer", func() bool {
		d, _ := loadLayer2Decision(hash)
		return len(notices()) == 1 && d.Answer != nil && !d.Answer.Announced.IsZero()
	})
	if n := notices()[0]; !strings.Contains(n, `"hashes":["`+hash+`"]`) || !strings.Contains(n, "1. Yes, run it") || !strings.Contains(n, "approves nothing") {
		t.Fatalf("notice = %q", n)
	}
	if items, _ := readDeskEvents(); len(items) != 0 {
		t.Fatalf("the answered decision is still on the desk: %+v", items)
	}

	// Layer 2 retries: the same dialog gets the operator's answer, once.
	retry := mustCreateDelegation(t, DelegationRequest{Goal: "retry it: DIALOG"})
	mustEnqueue(t, retry)
	execEventually(t, "the retry is answered", func() bool { return response("ui-guard-3") != nil })
	if r := response("ui-guard-3"); r["value"] != "Yes, run it" || r["cancelled"] != nil {
		t.Fatalf("retry response = %v", r)
	}
	again := mustCreateDelegation(t, DelegationRequest{Goal: "once more: DIALOG"})
	mustEnqueue(t, again)
	execEventually(t, "a further ask is declined", func() bool { r := response("ui-guard-4"); return r != nil && r["cancelled"] == true })
	execEventually(t, "and put to the operator afresh", func() bool { items, _ := readDeskEvents(); return len(items) == 1 })
	if len(notices()) != 1 {
		t.Errorf("answers notices = %d, want 1", len(notices()))
	}
}

// A supervisor that starts after the operator answered tells pi then.
func TestCoordinatorExecAnnouncesAnswersGivenWhileDown(t *testing.T) {
	h := newExecHarness(t)
	now := time.Now().UTC()
	d, _, err := takeLayer2Dialog(guardAskDialog, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := answerLayer2(promptEnv{cfg: Config{}}, "2", d.Hash, "human", ""); err != nil {
		t.Fatal(err)
	}
	h.start()
	execEventually(t, "pi hears the answer", func() bool {
		got, _ := loadLayer2Decision(d.Hash)
		return got.Answer != nil && !got.Answer.Announced.IsZero()
	})
	n := 0
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecAnswerTag) {
			n++
			if !strings.Contains(p, "2. No, block it") {
				t.Errorf("notice = %q", p)
			}
		}
	}
	if n != 1 {
		t.Fatalf("notices = %d", n)
	}
}

// A dialog the supervisor cannot record is still declined, noted, and
// halts nothing.
func TestCoordinatorExecDeclinesWhenItCannotRecord(t *testing.T) {
	h := newExecHarness(t)
	h.opts.OnDecision = func(layer2Decision) error { return fmt.Errorf("desk unwritable: %w", fs.ErrPermission) }
	h.start()
	d := mustCreateDelegation(t, DelegationRequest{Goal: "DIALOG"})
	mustEnqueue(t, d)
	execEventually(t, "the dialog is declined", func() bool {
		for _, r := range h.records() {
			if r["type"] == "extension_ui_response" && r["id"] == "ui-guard-1" && r["cancelled"] == true {
				return true
			}
		}
		return false
	})
	execEventually(t, "the failure is noted", func() bool { return strings.Contains(execStatus(t).Error, "desk unwritable") })
	later := mustCreateDelegation(t, DelegationRequest{Goal: "next"})
	mustEnqueue(t, later)
	execEventually(t, "a later delegation still runs", func() bool { return delegationState(t, later.ID) == DelegationRunning })
}

// The board shows Layer 2's questions as one Needs You row blocked at the
// oldest, in the decision queue as a prompt, and A answers it as the
// operator, the next question then taking its place.
func TestBoardAnswersLayer2Questions(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Now().UTC()
	first, _, _ := takeLayer2Dialog(guardAskDialog, "", now)
	second, _, _ := takeLayer2Dialog(layer2Dialog{Method: "confirm", Title: "Push?"}, "", now.Add(time.Second))
	pending, _ := pendingLayer2Decisions()

	rows := buildRows(Config{}, boardData{Layer2: pending}, sortPriority)
	var row *boardRow
	for i := range rows {
		if rows[i].header == "" && rows[i].task.ID == layer2Target {
			row = &rows[i]
		}
	}
	if row == nil || row.group != GroupNeedsYou || row.agent == nil || row.agent.Status != "blocked" || !strings.Contains(row.line, "kubectl delete ns scratch (+1 more)") {
		t.Fatalf("Layer 2 row = %+v in %+v", row, rows)
	}
	if items, _ := buildQueueItems(rows, SnoozeState{}, now, false); len(items) != 1 || items[0].kind != queueKindPrompt {
		t.Fatalf("queue = %+v", items)
	}

	pEnv := promptEnv{cfg: Config{}}
	f := testFleet()
	env := f.env()
	env.layer2 = func() []layer2Decision { ds, _ := pendingLayer2Decisions(); return ds }
	env.readPrompt = func(id string) (ApprovalPrompt, error) {
		p, _, _, err := workerPrompt(pEnv, id)
		return p, err
	}
	env.answerPrompt = func(id, choice, expect string) (string, error) {
		return answerPromptVia(pEnv, id, choice, expect, "human", "board")
	}
	m := newBoard(Config{}, env, boardData{Tasks: f.tasks, Agents: f.agents, TasksAt: t0, Layer2: pending}, func() time.Time { return t0 })
	m.agentsAt, m.localAt, m.tasksTried = t0, t0, t0
	selectTask(t, m, layer2Target)
	press(t, m, "A", "1", "y")
	got, _ := loadLayer2Decision(first.Hash)
	if got.Answer == nil || got.Answer.Choice != 1 || got.Answer.By != "human" || got.Answer.Via != "board" {
		t.Fatalf("board answer = %+v (status %q)", got.Answer, m.status)
	}
	if p, _ := env.readPrompt(layer2Target); p.Hash != second.Hash {
		t.Fatalf("next question = %+v", p)
	}
}

// Spent answers leave the record after a week; pending questions stay.
func TestLayer2DecisionsPrune(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	old := time.Now().UTC().Add(-layer2DecisionKeep - time.Hour)
	spent := layer2Decision{Hash: "0000aaaa", Dialog: layer2Dialog{Method: "confirm", Title: "old"}, RaisedAt: old,
		Answer: &layer2Answer{Choice: 1, Label: "Yes", By: "human", At: old, Expires: old.Add(layer2AnswerTTL), Used: old}}
	waiting := layer2Decision{Hash: "0000bbbb", Dialog: layer2Dialog{Method: "confirm", Title: "still asks"}, RaisedAt: old}
	if err := withLayer2Decisions(func() error { return errors.Join(saveLayer2Decision(spent), saveLayer2Decision(waiting)) }); err != nil {
		t.Fatal(err)
	}
	if _, _, err := takeLayer2Dialog(guardAskDialog, "", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := loadLayer2Decision(spent.Hash); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a week-old spent answer stayed: %v", err)
	}
	if _, err := loadLayer2Decision(waiting.Hash); err != nil {
		t.Errorf("a pending question was pruned: %v", err)
	}
}

// `quartermaster tap links quartermaster-exec` mints fresh links for every
// waiting question with options, and points a text question at answer.
func TestLayer2TapLinksText(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	testTapOwnIP(t)
	cfg := Config{Tap: TapConfig{Enabled: true, Devices: []string{"iphone181"}}}
	if _, err := tapLinksText(cfg, promptEnv{cfg: cfg}, layer2Target, time.Now()); !errors.Is(err, errNoPrompt) {
		t.Fatalf("nothing waiting: err = %v", err)
	}
	now := time.Now().UTC()
	text, _, _ := takeLayer2Dialog(layer2Dialog{Method: "input", Title: "Branch name?"}, "", now)
	ask, _, _ := takeLayer2Dialog(guardAskDialog, "", now.Add(time.Second))
	out, err := tapLinksText(cfg, promptEnv{cfg: cfg}, layer2Target, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "["+text.Hash+"]") || !strings.Contains(out, `takes text: quartermaster answer quartermaster-exec "<text>" --expect `+text.Hash) ||
		!strings.Contains(out, "["+ask.Hash+"]") || !strings.Contains(out, "1 Yes, run it — http://100.78.70.17:") || !strings.Contains(out, "2 No, block it — http://") {
		t.Fatalf("tap links:\n%s", out)
	}
}

// Reconciliation archives a Layer 2 desk decision once its question is
// answered or gone, whatever path answered it, and keeps a waiting one.
func TestReconcileDeskEventsRetiresAnsweredLayer2Questions(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Now().UTC()
	waiting, _, _ := takeLayer2Dialog(guardAskDialog, "", now)
	answered, _, _ := takeLayer2Dialog(layer2Dialog{Method: "confirm", Title: "Push?"}, "", now)
	for _, d := range []layer2Decision{waiting, answered} {
		if _, err := raiseLayer2Decision(d, nil, now); err != nil {
			t.Fatal(err)
		}
	}
	gone := layer2Decision{Hash: "0000cccc", Dialog: layer2Dialog{Method: "confirm", Title: "gone"}}
	if _, err := raiseLayer2Decision(gone, nil, now); err != nil {
		t.Fatal(err)
	}
	// Answered without retiring its desk event, as a crash between the two would.
	if err := withLayer2Decisions(func() error {
		answered.Answer = &layer2Answer{Choice: 1, Label: "Yes", By: "human", At: now, Expires: now.Add(layer2AnswerTTL)}
		return saveLayer2Decision(answered)
	}); err != nil {
		t.Fatal(err)
	}
	n, err := reconcileDeskEvents(nil, nil)
	if err != nil || n != 2 {
		t.Fatalf("reconciled %d, %v; want 2", n, err)
	}
	items, _ := readDeskEvents()
	if len(items) != 1 || items[0].ExpectHash != waiting.Hash {
		t.Fatalf("left %+v", items)
	}
}
