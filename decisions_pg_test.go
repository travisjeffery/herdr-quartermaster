package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func decisionEventsOf(t *testing.T, rt *pgRuntime) []qmpEvent {
	t.Helper()
	snap, err := rt.readEventSnapshotMatching(context.Background(), 0, EventFilter{Kinds: []string{qmpEventDecisionOpened, qmpEventDecisionAnswered, qmpEventDecisionWithdrawn}}, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	return snap.Events
}

func decisionStateOf(t *testing.T, rt *pgRuntime, id string) string {
	t.Helper()
	state, found, err := loadDecision(context.Background(), rt, id)
	if err != nil || !found {
		t.Fatalf("decision %s: found=%v err=%v", id, found, err)
	}
	return state
}

func TestDecisionLedgerReconcilesAndRecordsOutcomes(t *testing.T) {
	env := newStorePGTestEnv(t)
	ctx := context.Background()
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok {
		t.Fatalf("openRuntimePG = %v, %v", ok, err)
	}
	lin := decisionLineage()
	if lin == "" {
		t.Fatal("no installation lineage")
	}
	task := env.create(t, "Ask something")
	other := env.create(t, "Ask again")
	q := openDecision{Kind: decisionKindDecide, Task: task, Subject: "abcd1234", Class: 3, Question: "Ship it?"}
	q.ID = decisionID(lin, q.Kind, q.Task, q.Subject)
	p := openDecision{Kind: decisionKindProposal, Subject: "dp-1", Class: -1, Question: "Add a rule"}
	p.ID = decisionID(lin, p.Kind, "", p.Subject)
	o := openDecision{Kind: decisionKindPlan, Task: other, Subject: strings.Repeat("e", 64), Class: 5, Question: "Approve plan?"}
	o.ID = decisionID(lin, o.Kind, o.Task, o.Subject)
	now := time.Now()

	step := func(name string, open []openDecision, withdraw bool, wantOpened, wantWithdrawn int) {
		t.Helper()
		opened, withdrawn, err := reconcileDecisions(ctx, rt, open, withdraw, now)
		if err != nil || opened != wantOpened || withdrawn != wantWithdrawn {
			t.Fatalf("%s: opened %d withdrawn %d err %v; want %d, %d", name, opened, withdrawn, err, wantOpened, wantWithdrawn)
		}
	}
	step("first pass", []openDecision{q, p, o}, true, 3, 0)
	step("same set again", []openDecision{q, p, o}, true, 0, 0)
	// A source that could not be read leaves its decisions out, and they
	// are not gone.
	step("incomplete set", []openDecision{q, o}, false, 0, 0)
	if got := decisionStateOf(t, rt, p.ID); got != decisionOpen {
		t.Fatalf("proposal after an incomplete pass = %s", got)
	}
	step("proposal gone", []openDecision{q, o}, true, 0, 1)
	if got := decisionStateOf(t, rt, p.ID); got != decisionWithdrawn {
		t.Fatalf("proposal after it went away = %s", got)
	}
	step("proposal back", []openDecision{q, p, o}, true, 1, 0)

	// The answer paths record through these.
	if err := recordDecisionAnswered(decisionOutcome{Kind: q.Kind, Task: task, Subject: q.Subject, Answer: "2 Ship it", By: "tj", Via: "tap (device phone)"}); err != nil {
		t.Fatal(err)
	}
	// A second answer does not rewrite the first.
	if err := recordDecisionAnswered(decisionOutcome{Kind: q.Kind, Task: task, Subject: q.Subject, Answer: "1 Hold", By: "coordinator", Via: "cli"}); err != nil {
		t.Fatal(err)
	}
	var answer, by, via string
	if err := rt.appDB.Pool().QueryRow(ctx, `SELECT answer, answered_by, via FROM qm_core.decisions WHERE id = $1`, q.ID).Scan(&answer, &by, &via); err != nil {
		t.Fatal(err)
	}
	if answer != "2 Ship it" || by != "tj" || via != "tap (device phone)" {
		t.Fatalf("recorded answer = %q by %q via %q", answer, by, via)
	}
	// A decision answered before the ticker saw it is inserted answered.
	early := decisionOutcome{Kind: decisionKindResult, Subject: "dlg-9", Answer: "acknowledged", By: "operator", Via: "desk"}
	if err := recordDecisionAnswered(early); err != nil {
		t.Fatal(err)
	}
	if got := decisionStateOf(t, rt, decisionID(lin, early.Kind, "", early.Subject)); got != decisionAnswered {
		t.Fatalf("early answer = %s", got)
	}
	// The answered question still showing for a moment is not reopened, and
	// going away afterwards does not withdraw it.
	step("answered still shown", []openDecision{q, p, o}, true, 0, 0)
	step("answered gone", []openDecision{p, o}, true, 0, 0)
	if got := decisionStateOf(t, rt, q.ID); got != decisionAnswered {
		t.Fatalf("answered question = %s", got)
	}
	// Closing a task answers what is open on it, except a delegation
	// result, which outlives its task and is still acknowledged.
	res := openDecision{Kind: decisionKindResult, Task: other, Subject: "dlg-1", Class: -1, Question: "Delegation completed."}
	res.ID = decisionID(lin, res.Kind, res.Task, res.Subject)
	step("result opened", []openDecision{p, o, res}, false, 1, 0)
	if err := recordTaskDecisionsAnswered(other, "closed", "tj", "close", "the work shipped"); err != nil {
		t.Fatal(err)
	}
	if got := decisionStateOf(t, rt, o.ID); got != decisionAnswered {
		t.Fatalf("plan on a closed task = %s", got)
	}
	if got := decisionStateOf(t, rt, res.ID); got != decisionOpen {
		t.Fatalf("delegation result on a closed task = %s", got)
	}
	if err := recordDecisionAnswered(decisionOutcome{Kind: res.Kind, Task: other, Subject: res.Subject, Answer: "acknowledged", By: "operator", Via: "desk"}); err != nil {
		t.Fatal(err)
	}

	// Each state change is one event, in the transaction that made it.
	var kinds []string
	for _, ev := range decisionEventsOf(t, rt) {
		kinds = append(kinds, ev.Kind+":"+ev.Subject.Task)
	}
	want := []string{
		"decision.opened:" + task, "decision.opened:", "decision.opened:" + other,
		"decision.withdrawn:", "decision.opened:",
		"decision.answered:" + task, "decision.answered:", "decision.opened:" + other,
		"decision.answered:" + other, "decision.answered:" + other,
	}
	if !slices.Equal(kinds, want) {
		t.Fatalf("decision events = %q\nwant %q", kinds, want)
	}

	answered, err := answeredDecisionsSince(ctx, rt, now.Add(-time.Minute), 10)
	if err != nil || len(answered) != 4 {
		t.Fatalf("answered since = %+v, %v", answered, err)
	}
}

// A suspended worker resumes on a decision.answered event that carries an
// answer receipt. The ledger's events carry none, and must never be taken
// for one: resuming stays tied to the worker's own answer records.
func TestDecisionLedgerEventsAreNotResumeReceipts(t *testing.T) {
	env := newStorePGTestEnv(t)
	task := env.create(t, "Suspended on a question")
	if err := recordDecisionAnswered(decisionOutcome{Kind: decisionKindDecide, Task: task, Subject: "feedbeef", Answer: "1 Yes", By: "tj", Via: "cli"}); err != nil {
		t.Fatal(err)
	}
	evs, err := readDecisionAnsweredEvents(task)
	if err != nil || len(evs) != 1 {
		t.Fatalf("decision.answered events for %s = %+v, %v", task, evs, err)
	}
	ev := evs[0]
	if _, ok := rpcParseInboxReceiptBytes("", ev.Data); ok {
		t.Fatalf("the ledger's event data parsed as a receipt: %s", ev.Data)
	}
	whole, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rpcParseInboxReceiptBytes("decision.json", whole); ok {
		t.Fatalf("the ledger's event parsed as a receipt: %s", whole)
	}
	// What resume matches on: none of it is there.
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"receipt", "obligation", "answer_text", "ran_line", "receipt_id", "decision_id", "obligation_id", "bead_id", "wait_question_hash"} {
		if _, has := data[key]; has {
			t.Errorf("decision.answered data carries %q: %s", key, ev.Data)
		}
	}
	// And the suspended-wait search finds nothing in it.
	susp := rpcSuspendRecord{TaskID: task, WaitQuestionHash: "feedbeef", WaitKind: rpcWaitKindQuestion}
	senv := rpcSuspendEnv{ReadDecisionEvents: readDecisionAnsweredEvents, InboxReceiptsDir: t.TempDir()}
	if cand, _, found, err := rpcFindMatchingReceipt(senv, susp, Task{ID: task, Status: StatusNeedsMe}); err != nil || found {
		t.Fatalf("a ledger event resumed a suspended wait: %+v found=%v err=%v", cand, found, err)
	}
}

// The ticker's reconcile reads the same snapshot the page does, built
// without links, and opens and withdraws decisions from it.
func TestDecisionReconcileFromTheDeskSnapshot(t *testing.T) {
	storeEnv := newStorePGTestEnv(t)
	ctx := context.Background()
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok {
		t.Fatalf("openRuntimePG = %v, %v", ok, err)
	}
	f := newFakeQuestion("idle")
	f.task.ID = storeEnv.create(t, "Roll out the change")
	f.task.Title = "Roll out the change"
	f.agent.Name = f.task.ID
	penv := f.env()
	s := &tapServer{
		env: penv,
		inbox: &tapInboxEnv{
			active:          func() ([]Task, error) { return []Task{f.task}, nil },
			agents:          func() ([]Agent, error) { return []Agent{*f.agent}, nil },
			loadState:       func() TickerState { return TickerState{} },
			loadSnooze:      func() SnoozeState { return SnoozeState{} },
			listDelegations: func() ([]Delegation, error) { return nil, nil },
		},
		now:     time.Now,
		logf:    func(string, ...any) {},
		noLinks: true,
	}
	q, _ := parseNeedsMeQuestion(questionNotes)
	id := decisionID(decisionLineage(), decisionKindDecide, f.task.ID, q.Hash)

	opened, withdrawn, err := reconcileDecisionsFrom(ctx, rt, s, time.Now())
	if err != nil || opened != 1 || withdrawn != 0 {
		t.Fatalf("first reconcile: opened %d withdrawn %d err %v", opened, withdrawn, err)
	}
	var kind, taskID, question string
	var class int
	if err := rt.appDB.Pool().QueryRow(ctx, `SELECT kind, COALESCE(task_id, ''), class, question FROM qm_core.decisions WHERE id = $1`, id).Scan(&kind, &taskID, &class, &question); err != nil {
		t.Fatal(err)
	}
	if kind != decisionKindDecide || taskID != f.task.ID || class != -1 || !strings.Contains(question, "Ship to all regions") {
		t.Fatalf("opened row = kind %q task %q class %d question %q", kind, taskID, class, question)
	}
	// A blocked worker whose prompt cannot be read makes the snapshot
	// partial: the question looks gone, but nothing is withdrawn.
	f.task.Status = StatusInProgress
	f.task.Notes = "carrying on"
	f.agent.Status = "blocked"
	opened, withdrawn, err = reconcileDecisionsFrom(ctx, rt, s, time.Now())
	if err != nil || opened != 0 || withdrawn != 0 || decisionStateOf(t, rt, id) != decisionOpen {
		t.Fatalf("partial reconcile: opened %d withdrawn %d err %v", opened, withdrawn, err)
	}
	f.agent.Status = "idle"
	// The worker took the question back: the decision went away unanswered.
	f.task.Status = StatusInProgress
	f.task.Notes = "carrying on"
	opened, withdrawn, err = reconcileDecisionsFrom(ctx, rt, s, time.Now())
	if err != nil || opened != 0 || withdrawn != 1 || decisionStateOf(t, rt, id) != decisionWithdrawn {
		t.Fatalf("second reconcile: opened %d withdrawn %d err %v", opened, withdrawn, err)
	}
}
