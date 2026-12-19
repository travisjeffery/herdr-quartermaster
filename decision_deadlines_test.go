package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDecisionsConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		cfg DecisionsConfig
		ok  bool
	}{
		{DecisionsConfig{}, true},
		{DecisionsConfig{DeadlineHours: 24}, true},
		{DecisionsConfig{DeadlineHours: 24, OnTimeout: "recommend"}, true},
		{DecisionsConfig{DeadlineHours: 24, OnTimeout: "park"}, true},
		{DecisionsConfig{DeadlineHours: -1}, false},
		{DecisionsConfig{DeadlineHours: decisionDeadlineMaxHours + 1}, false},
		{DecisionsConfig{DeadlineHours: 24, OnTimeout: "answer"}, false},
	} {
		if err := tc.cfg.validate(); (err == nil) != tc.ok {
			t.Errorf("%+v: err %v, want ok=%v", tc.cfg, err, tc.ok)
		}
	}
	if d := defaultConfig().Decisions; d.enabled() {
		t.Fatalf("deadlines are on by default: %+v", d)
	}
	// Off, the ticker hook does nothing at all.
	if err := decisionDeadlineTickHook(Ticker{cfg: defaultConfig()}, tickPass{Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

const deadlineQuestion = `QUESTION: Retry the flaky job? Recommendation: 1 — it is a known flake.
OPTIONS:
1. Retry it
2. Investigate first
CLASS: 1 — rerun CI`

// deadlineFixture is one needs_me question in the store, opened in the
// ledger long ago, with the answer path driven against fakes.
type deadlineFixture struct {
	rt      *pgRuntime
	f       *fakeQuestion
	id      string
	snoozed map[string]SnoozeEntry
	now     time.Time
}

func newDeadlineFixture(t *testing.T, notes string) *deadlineFixture {
	t.Helper()
	store := newStorePGTestEnv(t)
	rt, ok, err := openRuntimePG(context.Background())
	if err != nil || !ok {
		t.Fatalf("openRuntimePG = %v, %v", ok, err)
	}
	fx := &deadlineFixture{rt: rt, f: newFakeQuestion("idle"), snoozed: map[string]SnoozeEntry{}, now: time.Now().UTC()}
	fx.f.task.ID = store.create(t, "Flaky job")
	fx.f.agent.Name = fx.f.task.ID
	fx.f.task.Notes = notes
	q, ok := parseNeedsMeQuestion(notes)
	if !ok {
		t.Fatal("fixture question does not parse")
	}
	kind := decisionKindDecide
	if q.isCritical() {
		kind = decisionKindCritical
	}
	fx.id = decisionID(decisionLineage(), kind, fx.f.task.ID, q.Hash)
	if _, _, err := reconcileDecisions(context.Background(), rt, []openDecision{{ID: fx.id, Kind: kind, Task: fx.f.task.ID, Subject: q.Hash, Class: q.ClassN, Question: "Retry?"}}, false, fx.now.Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	return fx
}

func (fx *deadlineFixture) env(onTimeout string) deadlineEnv {
	cfg := defaultConfig()
	cfg.Decisions = DecisionsConfig{DeadlineHours: 24, OnTimeout: onTimeout}
	penv := fx.f.env()
	penv.cfg = cfg
	return deadlineEnv{
		cfg:    cfg,
		prompt: penv,
		show:   func(string) (Task, error) { return fx.f.task, nil },
		snooze: func(id string, e SnoozeEntry, _ time.Time) error { fx.snoozed[id] = e; return nil },
	}
}

func (fx *deadlineFixture) run(t *testing.T, env deadlineEnv) int {
	t.Helper()
	n, err := runDecisionDeadlines(context.Background(), fx.rt, env, fx.now)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (fx *deadlineFixture) outcome(t *testing.T) string {
	t.Helper()
	var outcome string
	if err := fx.rt.appDB.Pool().QueryRow(context.Background(), `SELECT deadline_outcome FROM qm_core.decisions WHERE id = $1`, fx.id).Scan(&outcome); err != nil {
		t.Fatal(err)
	}
	return outcome
}

func TestDecisionDeadlineParks(t *testing.T) {
	fx := newDeadlineFixture(t, deadlineQuestion)
	env := fx.env(decisionTimeoutPark)
	if n := fx.run(t, env); n != 1 {
		t.Fatalf("fired %d", n)
	}
	e, ok := fx.snoozed[fx.f.task.ID]
	if !ok || !strings.Contains(e.Reason, "decision deadline") || !e.Until.After(fx.now.Add(23*time.Hour)) {
		t.Fatalf("snooze = %+v %v", e, ok)
	}
	if len(fx.f.notes) != 0 || fx.f.task.Status != StatusNeedsMe {
		t.Fatalf("parking answered: %q", fx.f.notes)
	}
	if !strings.HasPrefix(fx.outcome(t), "parked until") {
		t.Fatalf("outcome = %q", fx.outcome(t))
	}
	// Once per opening.
	delete(fx.snoozed, fx.f.task.ID)
	if n := fx.run(t, env); n != 0 || len(fx.snoozed) != 0 {
		t.Fatalf("fired again: %d", n)
	}
}

func TestDecisionDeadlineTakesTheRecommendationOnlyThroughTheGate(t *testing.T) {
	fx := newDeadlineFixture(t, deadlineQuestion)
	if n := fx.run(t, fx.env(decisionTimeoutRecommend)); n != 1 {
		t.Fatalf("fired %d", n)
	}
	if fx.f.task.Status != StatusInProgress || len(fx.f.notes) != 1 {
		t.Fatalf("not answered: status %s notes %q", fx.f.task.Status, fx.f.notes)
	}
	note := fx.f.notes[0]
	if !strings.Contains(note, "NEEDS_ME ANSWERED: 1 Retry it") || !strings.Contains(note, "by coordinator via decision deadline") || !strings.Contains(note, "AUTO: [coordinator") || !strings.Contains(note, "fired on a decision deadline") {
		t.Fatalf("answer note = %q", note)
	}
	if len(fx.f.told) != 1 {
		t.Fatalf("worker not prompted: %q", fx.f.told)
	}
	if got := decisionStateOf(t, fx.rt, fx.id); got != decisionAnswered {
		t.Fatalf("ledger = %s", got)
	}
}

func TestDecisionDeadlineLeavesWhatTheGateRefuses(t *testing.T) {
	for name, notes := range map[string]string{
		"class 8":           strings.Replace(deadlineQuestion, "CLASS: 1 — rerun CI", "CLASS: 8 — production", 1),
		"declared stop":     strings.Replace(deadlineQuestion, "CLASS: 1 — rerun CI", "STOP: money", 1),
		"screened stop":     strings.Replace(deadlineQuestion, "Retry the flaky job?", "Delete the production bucket?", 1),
		"no recommendation": strings.Replace(deadlineQuestion, " Recommendation: 1 — it is a known flake.", "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			fx := newDeadlineFixture(t, notes)
			if n := fx.run(t, fx.env(decisionTimeoutRecommend)); n != 1 {
				t.Fatalf("fired %d", n)
			}
			if len(fx.f.notes) != 0 || fx.f.task.Status != StatusNeedsMe {
				t.Fatalf("answered what the gate refuses: %q", fx.f.notes)
			}
			if !strings.HasPrefix(fx.outcome(t), "skipped:") {
				t.Fatalf("outcome = %q", fx.outcome(t))
			}
		})
	}
}

// A CRITICAL question has no deadline at all: it is never parked out of
// the queue nor answered.
func TestDecisionDeadlineNeverTouchesACriticalQuestion(t *testing.T) {
	for _, mode := range []string{decisionTimeoutPark, decisionTimeoutRecommend} {
		fx := newDeadlineFixture(t, strings.Replace(deadlineQuestion, "QUESTION: Retry", "QUESTION: CRITICAL: Retry", 1))
		if n := fx.run(t, fx.env(mode)); n != 0 || len(fx.snoozed) != 0 || len(fx.f.notes) != 0 {
			t.Fatalf("%s: a CRITICAL question was acted on: %d %v %q", mode, n, fx.snoozed, fx.f.notes)
		}
	}
}

// The deadline takes the recommended option, not the first one.
func TestDecisionDeadlineTakesTheRecommendedOption(t *testing.T) {
	fx := newDeadlineFixture(t, strings.Replace(deadlineQuestion, "Recommendation: 1 — it is a known flake.", "Recommendation: 2 — look first.", 1))
	if n := fx.run(t, fx.env(decisionTimeoutRecommend)); n != 1 || len(fx.f.notes) != 1 || !strings.Contains(fx.f.notes[0], "NEEDS_ME ANSWERED: 2 Investigate first") {
		t.Fatalf("answered %d %q", n, fx.f.notes)
	}
}

// A cancel and a firing cannot both win: once claimed, the deadline cannot
// be canceled, and once canceled it cannot be claimed.
func TestDecisionDeadlineClaimAndCancelExcludeEachOther(t *testing.T) {
	ctx := context.Background()
	fx := newDeadlineFixture(t, deadlineQuestion)
	if ok, err := claimDeadline(ctx, fx.rt, fx.id, fx.now); err != nil || !ok {
		t.Fatalf("claim = %v %v", ok, err)
	}
	if ok, _ := cancelDecisionDeadline(ctx, fx.rt, fx.id, "tj", fx.now); ok {
		t.Fatal("canceled a deadline that was already firing")
	}
	if ok, _ := claimDeadline(ctx, fx.rt, fx.id, fx.now); ok {
		t.Fatal("claimed twice")
	}
	fx = newDeadlineFixture(t, deadlineQuestion)
	if ok, _ := cancelDecisionDeadline(ctx, fx.rt, fx.id, "tj", fx.now); !ok {
		t.Fatal("cancel failed")
	}
	if ok, _ := claimDeadline(ctx, fx.rt, fx.id, fx.now); ok {
		t.Fatal("claimed a canceled deadline")
	}
	// A transient failure gives the claim back.
	fx = newDeadlineFixture(t, deadlineQuestion)
	env := fx.env(decisionTimeoutRecommend)
	fx.f.agent.Status = "working"
	if n := fx.run(t, env); n != 0 {
		t.Fatalf("fired with the worker busy: %d", n)
	}
	fx.f.agent.Status = "idle"
	if n := fx.run(t, env); n != 1 || len(fx.f.notes) != 1 {
		t.Fatalf("not retried after the worker settled: %d %q", n, fx.f.notes)
	}
}

func TestDecisionDeadlineCanceledOrChangedDoesNothing(t *testing.T) {
	fx := newDeadlineFixture(t, deadlineQuestion)
	ok, err := cancelDecisionDeadline(context.Background(), fx.rt, fx.id, "tj via desk", fx.now)
	if err != nil || !ok {
		t.Fatalf("cancel = %v, %v", ok, err)
	}
	if again, _ := cancelDecisionDeadline(context.Background(), fx.rt, fx.id, "tj", fx.now); again {
		t.Fatal("canceled twice")
	}
	if n := fx.run(t, fx.env(decisionTimeoutRecommend)); n != 0 || len(fx.f.notes) != 0 {
		t.Fatalf("a canceled deadline fired: %d %q", n, fx.f.notes)
	}

	fx = newDeadlineFixture(t, deadlineQuestion)
	fx.f.task.Notes = strings.Replace(deadlineQuestion, "Retry the flaky job?", "Retry the flaky job now?", 1)
	if n := fx.run(t, fx.env(decisionTimeoutRecommend)); n != 1 || len(fx.f.notes) != 0 || fx.outcome(t) != "skipped: the question changed" {
		t.Fatalf("a changed question: %d %q %q", n, fx.f.notes, fx.outcome(t))
	}
}

func TestDecisionDeadlineShowsInTheSnapshot(t *testing.T) {
	fx := newDeadlineFixture(t, deadlineQuestion)
	for _, mode := range []string{decisionTimeoutPark, decisionTimeoutRecommend} {
		s := &tapServer{fullCfg: fx.env(mode).cfg, env: fx.env(mode).prompt}
		c := &Catchup{Actions: []CatchupAction{{ID: fx.id, Task: fx.f.task.ID, Kind: decisionKindDecide, Recommendation: 1, RecommendationLabel: "Retry it"}, {ID: "dec-000000000000", Kind: decisionKindPlan}}}
		s.attachDecisionDeadlines(context.Background(), c)
		dl := c.Actions[0].Deadline
		if dl == nil || dl.OnTimeout != mode || dl.At.After(fx.now) || c.Actions[1].Deadline != nil {
			t.Fatalf("%s: deadline = %+v", mode, dl)
		}
		if mode == decisionTimeoutRecommend && (dl.Default != 1 || dl.DefaultLabel != "Retry it") {
			t.Fatalf("recommend default = %+v", dl)
		}
	}
	// A question the gate would refuse shows no default under recommend,
	// and still parks under park.
	fx.f.task.Notes = strings.Replace(deadlineQuestion, "CLASS: 1 — rerun CI", "CLASS: 8 — production", 1)
	q8, _ := parseNeedsMeQuestion(fx.f.task.Notes)
	id8 := decisionID(decisionLineage(), decisionKindDecide, fx.f.task.ID, q8.Hash)
	if _, _, err := reconcileDecisions(context.Background(), fx.rt, []openDecision{{ID: id8, Kind: decisionKindDecide, Task: fx.f.task.ID, Subject: q8.Hash, Class: 8}}, false, fx.now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[string]bool{decisionTimeoutRecommend: false, decisionTimeoutPark: true} {
		s := &tapServer{fullCfg: fx.env(mode).cfg, env: fx.env(mode).prompt}
		c := &Catchup{Actions: []CatchupAction{{ID: id8, Task: fx.f.task.ID, Kind: decisionKindDecide, Recommendation: 1}}}
		s.attachDecisionDeadlines(context.Background(), c)
		if (c.Actions[0].Deadline != nil) != want {
			t.Fatalf("%s on a class 8 question: deadline %+v", mode, c.Actions[0].Deadline)
		}
	}
	// Off: nothing.
	s := &tapServer{fullCfg: defaultConfig()}
	c := &Catchup{Actions: []CatchupAction{{ID: fx.id, Task: fx.f.task.ID, Kind: decisionKindDecide}}}
	s.attachDecisionDeadlines(context.Background(), c)
	if c.Actions[0].Deadline != nil {
		t.Fatal("a deadline with deadlines off")
	}
}

func TestDeskCancelsADecisionDeadline(t *testing.T) {
	fx := newDeadlineFixture(t, deadlineQuestion)
	s := newTestDeskTapServer(t, fx.env(decisionTimeoutPark).cfg, "iphone181", nil)
	post := func(body string, h http.Header) int {
		rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/decisions/"+fx.id+"/deadline", strings.NewReader(body), h, tapPhoneAddr)
		return rec.Code
	}
	if code := post(`{"action":"cancel"}`, tapGuardHeaders("Origin", "https://evil.example", "Content-Type", "application/json", tapDeskCSRFHeader, tapDeskCSRFValue)); code != http.StatusForbidden {
		t.Fatalf("cross-origin = %d", code)
	}
	if code := post(`{"action":"fire"}`, deskMutationHeaders()); code != http.StatusBadRequest {
		t.Fatalf("other action = %d", code)
	}
	if code := post(`{"action":"cancel"}`, deskMutationHeaders()); code != http.StatusOK {
		t.Fatalf("cancel = %d", code)
	}
	if code := post(`{"action":"cancel"}`, deskMutationHeaders()); code != http.StatusNotFound {
		t.Fatalf("cancel again = %d", code)
	}
	if n := fx.run(t, fx.env(decisionTimeoutPark)); n != 0 || len(fx.snoozed) != 0 {
		t.Fatalf("a canceled deadline fired: %d", n)
	}
}

// A parked question comes back as the same decision, withdrawn and reopened
// by the reconcile; its deadline does not fire again.
func TestDecisionDeadlineFiresOncePerDecision(t *testing.T) {
	fx := newDeadlineFixture(t, deadlineQuestion)
	env := fx.env(decisionTimeoutPark)
	if n := fx.run(t, env); n != 1 {
		t.Fatalf("fired %d", n)
	}
	q, _ := parseNeedsMeQuestion(deadlineQuestion)
	open := []openDecision{{ID: fx.id, Kind: decisionKindDecide, Task: fx.f.task.ID, Subject: q.Hash, Class: 1}}
	ctx := context.Background()
	if _, w, err := reconcileDecisions(ctx, fx.rt, nil, true, fx.now.Add(-25*time.Hour)); err != nil || w != 1 {
		t.Fatalf("withdraw: %d %v", w, err)
	}
	if o, _, err := reconcileDecisions(ctx, fx.rt, open, true, fx.now.Add(-25*time.Hour)); err != nil || o != 1 {
		t.Fatalf("reopen: %d %v", o, err)
	}
	delete(fx.snoozed, fx.f.task.ID)
	if n := fx.run(t, env); n != 0 || len(fx.snoozed) != 0 {
		t.Fatalf("fired again after reopening: %d", n)
	}
}
