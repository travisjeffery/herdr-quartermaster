package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// The whole path on a real store: an answer records why, a desk turn reads
// it back with the proposals waiting, and accepting one writes the memory in
// the same transaction that settles the proposal.
func TestDeskSettledAndMemoryProposalsOnPostgres(t *testing.T) {
	env := newStorePGTestEnv(t)
	ctx := context.Background()
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok {
		t.Fatalf("openRuntimePG = %v, %v", ok, err)
	}
	task := env.create(t, "Ship the canary")

	// Answered before the ticker opened it, so the answer path has to carry
	// the question as well as the reason.
	if err := recordDecisionAnswered(decisionOutcome{
		Kind: decisionKindDecide, Task: task, Subject: "abcd1234",
		Question: "Ship to all regions or one first?", Answer: "2 One region first",
		Reason: "the alerts are unproven\nso prove them somewhere small", By: "alice", Via: "board",
	}); err != nil {
		t.Fatal(err)
	}
	// An acknowledgement settles nothing anybody refers back to.
	if err := recordDecisionAnswered(decisionOutcome{Kind: decisionKindResult, Subject: "dlg-1", Answer: "acknowledged", By: "desk", Via: "desk ack"}); err != nil {
		t.Fatal(err)
	}

	p, err := rt.tasks.ProposeMemory(ctx, store.MemoryProposal{
		Key: "rollout-regions", Value: "Prove the alerts in one region before the rest.",
		Reason: "overrode shipping everywhere at once", ProposedBy: "desk",
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.ID == "" || p.Status != store.MemoryProposalPending || p.CreatedAt.IsZero() {
		t.Fatalf("proposal = %+v", p)
	}
	if _, err := rt.tasks.RecallMemory(ctx, "rollout-regions"); err == nil {
		t.Fatal("proposing wrote a memory")
	}

	block := deskSettledBlock(time.Now())
	for _, want := range []string{deskSettledTag, task, "Ship to all regions or one first?",
		"2 One region first (by alice)", "why: the alerts are unproven so prove them somewhere small",
		p.ID, "Prove the alerts in one region before the rest."} {
		if !strings.Contains(block, want) {
			t.Fatalf("settled block lacks %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "acknowledged") {
		t.Fatalf("an acknowledgement crowded the settled block:\n%s", block)
	}
	// Outside the window it isn't recent any more.
	if got, err := recentAnsweredDecisions(ctx, rt, time.Now().Add(time.Hour), 10); err != nil || len(got) != 0 {
		t.Fatalf("decisions after the window = %+v, %v", got, err)
	}

	accepted, err := rt.tasks.ResolveMemoryProposal(ctx, p.ID, true, "alice")
	if err != nil || accepted.Status != store.MemoryProposalAccepted || accepted.ResolvedBy != "alice" || accepted.ResolvedAt.IsZero() {
		t.Fatalf("accept = %+v, %v", accepted, err)
	}
	if v, err := rt.tasks.RecallMemory(ctx, "rollout-regions"); err != nil || v != p.Value {
		t.Fatalf("accepted memory = %q, %v", v, err)
	}
	if _, err := rt.tasks.ResolveMemoryProposal(ctx, p.ID, false, "alice"); err == nil {
		t.Fatal("an accepted proposal was dropped afterwards")
	}
	if got := deskSettledBlock(time.Now()); strings.Contains(got, p.ID) {
		t.Fatalf("an accepted proposal still waits in the block:\n%s", got)
	}

	// A dropped one stays on the record, which is what stops the same
	// correction coming back in other words.
	d, err := rt.tasks.ProposeMemory(ctx, store.MemoryProposal{Key: "fridays", Value: "Never merge on a Friday."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.tasks.ResolveMemoryProposal(ctx, d.ID, false, "alice"); err != nil {
		t.Fatal(err)
	}
	all, err := rt.tasks.ListMemoryProposals(ctx, "", 10)
	if err != nil || len(all) != 2 || all[0].ID != d.ID || all[0].Status != store.MemoryProposalDropped {
		t.Fatalf("proposals = %+v, %v", all, err)
	}
	if _, ok := findMemoryDuplicate("merging", "Don't merge on Fridays.", nil, all); !ok {
		t.Fatal("a dropped proposal didn't deduplicate a restatement")
	}
}
