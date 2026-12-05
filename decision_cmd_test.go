package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func decisionCmdEnv(out *strings.Builder, getenv func(string) string) commandEnv {
	return commandEnv{Cfg: defaultConfig(), Name: "decision", Stdout: out, Stderr: out, Getenv: getenv}
}

// decision is a registered command, not a case in main.go.
func TestDecisionCmdRegistered(t *testing.T) {
	c, ok := lookupCommand("decision")
	if !ok || c.Operator || !strings.Contains(c.Usage, "withdraw") {
		t.Fatalf("decision command = %+v, %v", c, ok)
	}
}

func TestDecisionCmdShowListWithdraw(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-50", StatusInProgress, "")
	prev := decisionCmdBeads
	decisionCmdBeads = f.beadEnv
	t.Cleanup(func() { decisionCmdBeads = prev })
	out := askCard(t, f, workerEnv("task-50"), `{"question":"Ship to all regions or one first?","class":6,"recommendation":{"option":2},"options":[{"label":"All regions"},{"label":"One region first"}]}`)
	ref := out.DecisionID + "@1"

	run := func(getenv func(string) string, args ...string) (string, error) {
		t.Helper()
		var b strings.Builder
		err := decisionCmd(decisionCmdEnv(&b, getenv), args)
		return b.String(), err
	}

	text, err := run(envOf(), "show", out.DecisionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"decision " + ref + " · open · bead task-50 · class 6",
		"question: Ship to all regions or one first?",
		"(1) o1 — All regions",
		"(2) o2 — One region first",
		"recommendation: o2",
		"asked by task-50's worker",
		"answer: quartermaster answer task-50 o2 --question --expect " + ref,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("show lacks %q:\n%s", want, text)
		}
	}
	// A bead id shows its open decision; --json is the record.
	raw, err := run(envOf(), "show", "task-50", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rec decisionRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil || rec.V != 1 || rec.ID != out.DecisionID || rec.State != decisionStateOpen {
		t.Fatalf("show --json = %s (%v)", raw, err)
	}
	if text, err := run(envOf(), "list"); err != nil || !strings.HasPrefix(text, ref+" open task-50 C6 ["+out.Hash+"]") {
		t.Fatalf("list = %q, %v", text, err)
	}

	// Only the asker, the coordinator or the operator may withdraw it.
	raw, err = run(workerEnv("task-99"), "withdraw", out.DecisionID, "--reason", "not mine", "--json")
	wantEnvelope(t, err, raw, qmpNotAuthorized, 14)
	raw, err = run(workerEnv("task-50"), "withdraw", out.DecisionID, "--json")
	wantEnvelope(t, err, raw, qmpInvalidRequest, 10)
	text, err = run(workerEnv("task-50"), "withdraw", out.DecisionID, "--reason", "decided to hold")
	if err != nil || !strings.Contains(text, "withdrew "+ref+" on task-50") {
		t.Fatalf("withdraw = %q, %v", text, err)
	}
	b, notes, _ := f.snapshot()
	last := notes[len(notes)-1]
	if !strings.HasPrefix(last, "DECISION WITHDRAWN: ") || !strings.Contains(last, ref) || !strings.HasSuffix(last, "by task-50's worker: decided to hold") || b.Status != StatusInProgress {
		t.Fatalf("notes %q, status %s", notes, b.Status)
	}
	got, _ := readDecision("task-50", out.DecisionID)
	if got.State != decisionStateWithdrawn || got.Reason != "decided to hold" || !got.projected() {
		t.Fatalf("withdrawn = %+v", got)
	}
	raw, err = run(workerEnv("task-50"), "withdraw", out.DecisionID, "--reason", "again", "--json")
	if d := wantEnvelope(t, err, raw, qmpDecisionNotOpen, 12); d["state"] != decisionStateWithdrawn {
		t.Fatalf("details = %+v", d)
	}
	// An answer to it is refused the same way.
	_, err = answerNeedsMeBy(f.promptEnv(), "task-50", "o1", "", ref, "human", "cli", "", -1)
	wantQMP(t, err, qmpDecisionNotOpen, 12)

	if text, err := run(envOf(), "list"); err != nil || text != "(no decisions)\n" {
		t.Fatalf("list after withdraw = %q, %v", text, err)
	}
	raw, err = run(envOf(), "list", "--all", "--json")
	var all []decisionRecord
	if err != nil || json.Unmarshal([]byte(raw), &all) != nil || len(all) != 1 || all[0].State != decisionStateWithdrawn {
		t.Fatalf("list --all --json = %s, %v", raw, err)
	}
	text, err = run(envOf(), "show", out.DecisionID)
	if err != nil || !strings.Contains(text, "withdrawn by task-50's worker") {
		t.Fatalf("show withdrawn = %q, %v", text, err)
	}

	raw, err = run(envOf(), "show", "dec-000000000000", "--json")
	wantEnvelope(t, err, raw, qmpNotFound, 11)
	_, err = run(envOf(), "show", "dec-000000000000")
	wantQMP(t, err, qmpNotFound, 11)
	if _, err := run(envOf(), "frobnicate"); err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("unknown subcommand = %v", err)
	}
}

// The operator withdraws by naming themself from outside a worker. A
// worker is bound to its own bead: naming the operator does not let it
// withdraw another bead's question.
func TestDecisionCmdWithdrawByOperator(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-51", StatusNeedsMe, questionNotes)
	prev := decisionCmdBeads
	decisionCmdBeads = f.beadEnv
	t.Cleanup(func() { decisionCmdBeads = prev })
	_, r, err := liveQuestionRecord(f.show, "task-51")
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err = decisionCmd(decisionCmdEnv(&out, workerEnv("task-99")), []string{"withdraw", r.ID, "--reason", "asked in the wrong bead", "--by", "human", "--json"})
	if d := wantEnvelope(t, err, out.String(), qmpNotAuthorized, 14); d["caller_bead"] != "task-99" {
		t.Fatalf("details = %+v", d)
	}
	if got, _ := readDecision("task-51", r.ID); got.State != decisionStateOpen {
		t.Fatalf("a refused withdrawal changed it: %+v", got)
	}
	out.Reset()
	if err := decisionCmd(decisionCmdEnv(&out, envOf()), []string{"withdraw", r.ID, "--reason", "asked in the wrong bead", "--by", "human"}); err != nil {
		t.Fatalf("operator withdraw: %v", err)
	}
	got, _ := readDecision("task-51", r.ID)
	if got.State != decisionStateWithdrawn || got.ClosedBy == nil || got.ClosedBy.Kind != qmpKindOperator || got.ClosedBy.Attestation.Level != qmpAttestClaimed {
		t.Fatalf("withdrawn = %+v", got)
	}
}
