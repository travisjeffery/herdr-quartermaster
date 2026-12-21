package main

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func TestWeaknessNormalizationAndSummary(t *testing.T) {
	r := verifierResult{
		Verdict: "pass",
		Criteria: []criterionResult{
			{Criterion: "worker confirmed", Kind: "file", Source: "observed", Pass: true, Weak: "self-attesting\non two lines", Evidence: "note says ok"},
		},
		CriteriaWeak: &criteriaWeakness{
			Why:     "passing it\nonly proves the worker wrote a note",
			Suggest: []string{"- test passes", "* test passes", "", "  • binary embeds commit", "one", "two", "three", "four", "five", "six", "seven"},
		},
	}.normalizeWeakness()

	if !r.weakSet() {
		t.Fatal("expected weakSet() to be true")
	}
	if r.Criteria[0].Weak != "self-attesting on two lines" {
		t.Fatalf("unexpected criterion weak: %q", r.Criteria[0].Weak)
	}
	if !strings.Contains(r.Criteria[0].formatLine(), "[weak: self-attesting on two lines]") {
		t.Fatalf("missing weak tag in formatLine: %q", r.Criteria[0].formatLine())
	}
	if len(r.CriteriaWeak.Suggest) != weakSuggestMax {
		t.Fatalf("expected %d suggestions, got %d: %v", weakSuggestMax, len(r.CriteriaWeak.Suggest), r.CriteriaWeak.Suggest)
	}
	if r.CriteriaWeak.Suggest[0] != "test passes" || r.CriteriaWeak.Suggest[1] != "binary embeds commit" {
		t.Fatalf("unexpected normalized suggestions: %v", r.CriteriaWeak.Suggest)
	}
	sum := r.weaknessSummary()
	if !strings.Contains(sum, "criteria weak: passing it only proves the worker wrote a note") || !strings.Contains(sum, "(1) test passes") {
		t.Fatalf("unexpected weaknessSummary: %q", sum)
	}

	// Derived criteria never carry criteria_weak.
	derived := verifierResult{
		Verdict:      "pass",
		Derived:      true,
		Criteria:     []criterionResult{{Criterion: "a", Pass: true, Evidence: "ok"}},
		CriteriaWeak: &criteriaWeakness{Why: "should be dropped", Suggest: []string{"x"}},
	}.normalizeWeakness()
	if derived.weakSet() || derived.CriteriaWeak != nil {
		t.Fatalf("expected derived criteria_weak to be dropped, got %+v", derived.CriteriaWeak)
	}

	// Empty why drops criteria_weak.
	emptyWhy := verifierResult{
		Verdict:      "pass",
		Criteria:     []criterionResult{{Criterion: "a", Pass: true, Evidence: "ok"}},
		CriteriaWeak: &criteriaWeakness{Why: "   ", Suggest: []string{"x"}},
	}.normalizeWeakness()
	if emptyWhy.weakSet() || emptyWhy.CriteriaWeak != nil {
		t.Fatalf("expected empty why criteria_weak to be dropped, got %+v", emptyWhy.CriteriaWeak)
	}
}

func TestWeakOutcomeAndPrecedence(t *testing.T) {
	weakPassOut := `VERDICT {"verdict":"pass","criteria":[{"criterion":"worker confirmed it works","kind":"file","source":"observed","pass":true,"weak":"self-attesting","evidence":"worker note says done"}],"criteria_weak":{"why":"only checks that the worker said it works","suggest":["go test -run TestWeak ./... passes","quartermaster verifier dry-run exits with weak"]}}`

	t.Run("weak outcome closes nothing, spends no round, and ends fallback chain", func(t *testing.T) {
		f := &fakeClose{
			task:     Task{ID: "backend-ab12", Title: "t", Status: StatusInProgress, Description: "## Acceptance\n- worker confirmed it works\n"},
			outs:     []string{weakPassOut},
			fallback: map[string]fakeVerifierRun{"claude": {out: observedLiveOut}},
		}
		var stdout, stderr strings.Builder
		err := closeCommand(piWithClaudeFallback(), f.env(), f.task.ID, "done", "worker", true, &stdout, &stderr)
		if !errors.Is(err, errVerifyWeak) {
			t.Fatalf("expected errVerifyWeak, got %v", err)
		}
		if f.closed != "" || f.task.Status != StatusInProgress {
			t.Fatalf("expected task to stay open/in_progress, closed=%q status=%s", f.closed, f.task.Status)
		}
		if len(f.prompts) != 1 || len(f.fallbackRuns) != 0 {
			t.Fatalf("expected chain to stop after weak verdict without fallback, prompts=%d fallbacks=%d", len(f.prompts), len(f.fallbackRuns))
		}
		if len(f.journal) != 1 || f.journal[0].Kind != journalVerifyWeak {
			t.Fatalf("expected 1 verify_weak journal record, got %+v", f.journal)
		}
		if fails, _ := verifyRounds(f.journal, f.task.ID, time.Time{}); fails != 0 {
			t.Fatalf("expected 0 rounds spent, got %d", fails)
		}
		if len(f.notes) != 1 || !strings.HasPrefix(f.notes[0], "VERIFY: weak criteria [verifier]") || !strings.Contains(f.notes[0], "- go test -run TestWeak ./... passes") {
			t.Fatalf("unexpected notes: %q", f.notes)
		}
		var cr closeResult
		if jerr := json.Unmarshal([]byte(stdout.String()), &cr); jerr != nil {
			t.Fatalf("invalid json: %v\n%s", jerr, stdout.String())
		}
		if cr.Closed || cr.Verifier == nil || cr.Verifier.Outcome != verifierWeak || cr.Verifier.CriteriaWeak == nil {
			t.Fatalf("unexpected closeResult: %+v", cr)
		}
		if len(cr.Verifier.CriteriaWeak.Suggest) != 2 {
			t.Fatalf("unexpected criteria_weak: %+v", cr.Verifier.CriteriaWeak)
		}
	})

	t.Run("weak beats unverifiable", func(t *testing.T) {
		weakUnverifiableOut := `VERDICT {"verdict":"fail","criteria":[{"criterion":"live endpoint up","kind":"live","source":"observed","pass":false,"status":"policy_blocked","blocked_by":"command(curl)","weak":"unbounded","evidence":"blocked"}],"criteria_weak":{"why":"no observable threshold","suggest":["curl returns 200"]}}`
		f := &fakeClose{
			task:     noPRTask(),
			outs:     []string{weakUnverifiableOut},
			fallback: map[string]fakeVerifierRun{"claude": {out: observedLiveOut}},
		}
		err := closeTask(piWithClaudeFallback(), f.env(), f.task.ID, "done", "worker", io.Discard)
		if !errors.Is(err, errVerifyWeak) {
			t.Fatalf("expected weak to beat unverifiable, got %v", err)
		}
		if len(f.prompts) != 1 || len(f.fallbackRuns) != 0 {
			t.Fatalf("expected weak to end chain without fallback, prompts=%d fallbacks=%d", len(f.prompts), len(f.fallbackRuns))
		}
	})

	t.Run("evidence fail beats weak and reports weakness alongside", func(t *testing.T) {
		weakFailOut := `VERDICT {"verdict":"fail","criteria":[{"criterion":"unit test passes","kind":"file","source":"observed","pass":false,"status":"fail","weak":"narrow","evidence":"TestFoo failed"}],"criteria_weak":{"why":"only tests a stub","suggest":["integration test passes"]}}`
		f := &fakeClose{task: noPRTask(), outs: []string{weakFailOut}}
		var out strings.Builder
		err := closeTask(defaultConfig(), f.env(), f.task.ID, "done", "worker", &out)
		if !errors.Is(err, errVerifyFailed) {
			t.Fatalf("expected fail to beat weak, got %v", err)
		}
		if len(f.journal) != 1 || f.journal[0].Kind != journalVerify || f.journal[0].Pass {
			t.Fatalf("expected failed verify journal record, got %+v", f.journal)
		}
		if fails, _ := verifyRounds(f.journal, f.task.ID, time.Time{}); fails != 1 {
			t.Fatalf("expected 1 round spent, got %d", fails)
		}
		if !strings.Contains(out.String(), "Suggested criteria:") || !strings.Contains(out.String(), "integration test passes") {
			t.Fatalf("expected weakness printed alongside fail, got:\n%s", out.String())
		}
		if len(f.notes) == 0 || !strings.Contains(f.notes[0], "criteria weak: only tests a stub") {
			t.Fatalf("expected weakness in VERIFY: fail note, got %v", f.notes)
		}
	})

	t.Run("single weak criterion without criteria_weak passes", func(t *testing.T) {
		oneWeakPass := `VERDICT {"verdict":"pass","criteria":[{"criterion":"worker confirmed","kind":"file","source":"observed","pass":true,"weak":"self-attesting","evidence":"note ok"},{"criterion":"go test passes","kind":"file","source":"observed","pass":true,"evidence":"go test ./... ok"}]}`
		f := &fakeClose{
			task: Task{ID: "backend-ab12", Title: "t", Status: StatusInProgress, Description: "## Acceptance\n- worker confirmed\n- go test passes\n"},
			outs: []string{oneWeakPass},
		}
		var out strings.Builder
		if err := closeTask(defaultConfig(), f.env(), f.task.ID, "done", "worker", &out); err != nil {
			t.Fatalf("expected pass when criteria_weak is absent, got %v", err)
		}
		if f.closed == "" || !strings.Contains(out.String(), "[weak: self-attesting]") {
			t.Fatalf("expected closed with weak tag in output, closed=%q out=%s", f.closed, out.String())
		}
	})

	t.Run("empty-criteria fail and derived-only task ignore criteria_weak", func(t *testing.T) {
		emptyFailOut := `VERDICT {"verdict":"fail","criteria":[],"criteria_weak":{"why":"should not classify as weak","suggest":["x"]}}`
		f := &fakeClose{task: noPRTask(), outs: []string{emptyFailOut}}
		var stdout strings.Builder
		err := closeCommand(defaultConfig(), f.env(), f.task.ID, "done", "worker", true, &stdout, io.Discard)
		if !errors.Is(err, errVerifyFailed) {
			t.Fatalf("expected errVerifyFailed for empty-criteria fail, got %v", err)
		}
		var cr closeResult
		if jerr := json.Unmarshal([]byte(stdout.String()), &cr); jerr != nil {
			t.Fatalf("json: %v", jerr)
		}
		if cr.Verifier == nil || cr.Verifier.Outcome != verifierFail || cr.Verifier.CriteriaWeak != nil {
			t.Fatalf("expected fail with nil criteria_weak, got %+v", cr.Verifier)
		}

		noAcceptTask := Task{ID: "backend-ab12", Title: "t", Status: StatusInProgress, Description: "Goal without acceptance section"}
		derivedOmittedOut := `VERDICT {"verdict":"fail","criteria":[{"criterion":"derived check","kind":"file","source":"observed","pass":false,"status":"fail","evidence":"failed"}],"criteria_weak":{"why":"should be stripped","suggest":["y"]}}`
		f2 := &fakeClose{task: noAcceptTask, outs: []string{derivedOmittedOut}}
		var stdout2 strings.Builder
		err = closeCommand(defaultConfig(), f2.env(), noAcceptTask.ID, "done", "worker", true, &stdout2, io.Discard)
		if !errors.Is(err, errVerifyFailed) {
			t.Fatalf("expected errVerifyFailed, got %v", err)
		}
		var cr2 closeResult
		if jerr := json.Unmarshal([]byte(stdout2.String()), &cr2); jerr != nil {
			t.Fatalf("json: %v", jerr)
		}
		if cr2.Verifier == nil || cr2.Verifier.CriteriaWeak != nil {
			t.Fatalf("expected criteria_weak stripped when task has no ## Acceptance, got %+v", cr2.Verifier)
		}
	})
}

func TestWeakRepeatGuardAndSupersession(t *testing.T) {
	weakPassOut := `VERDICT {"verdict":"pass","criteria":[{"criterion":"worker confirmed","kind":"file","source":"observed","pass":true,"weak":"self-attesting","evidence":"ok"}],"criteria_weak":{"why":"self-attesting","suggest":["go test passes"]}}`
	f := &fakeClose{
		task: Task{ID: "backend-ab12", Title: "Fix bug", Status: StatusInProgress, Description: "Goal\n\n## Acceptance\n- worker confirmed\n"},
		outs: []string{weakPassOut, `VERDICT {"verdict":"pass","criteria":[{"criterion":"worker confirmed","kind":"file","source":"observed","pass":true,"evidence":"ok"},{"criterion":"go test passes","kind":"file","source":"observed","pass":true,"evidence":"go test ok"}]}`},
	}

	// 1. First close ends weak.
	if err := closeTask(defaultConfig(), f.env(), f.task.ID, "done", "worker", io.Discard); !errors.Is(err, errVerifyWeak) {
		t.Fatalf("first close: got %v", err)
	}
	// 2. Repeated close with unchanged title & description is refused without running verifier.
	var stdout, stderr strings.Builder
	err := closeCommand(defaultConfig(), f.env(), f.task.ID, "done", "worker", true, &stdout, &stderr)
	if !errors.Is(err, errVerifyWeak) {
		t.Fatalf("repeat close: got %v", err)
	}
	if len(f.prompts) != 1 {
		t.Fatalf("expected verifier not to run on repeat, prompts=%d", len(f.prompts))
	}
	var cr closeResult
	if jerr := json.Unmarshal([]byte(stdout.String()), &cr); jerr != nil {
		t.Fatalf("json: %v", jerr)
	}
	if cr.Verifier == nil || cr.Verifier.Outcome != "refused" {
		t.Fatalf("expected outcome refused, got %+v", cr.Verifier)
	}

	// 3. Attest close refuses a weak run.
	attestCfg := defaultConfig()
	attestCfg.Verifier.OnUnverifiable = onUnverifiableCoordinator
	if err := attestedClose(attestCfg, f.env(), func(string) string { return "" }, f.task.ID, "done", attestingActor, []byte(`{"criteria":[{"criterion":"x","evidence":"y","source":"z"}]}`), io.Discard); err == nil || !strings.Contains(err.Error(), "too weak") {
		t.Fatalf("expected attestedClose refusal on weak run, got %v", err)
	}

	// 4. Adding a criterion lets the verifier run again and pass.
	f.task.Description += "- go test passes\n"
	if err := closeTask(defaultConfig(), f.env(), f.task.ID, "done", "worker", io.Discard); err != nil {
		t.Fatalf("close after adding criterion: %v", err)
	}
	if f.closed == "" || len(f.prompts) != 2 {
		t.Fatalf("expected closed after 2 calls, closed=%q prompts=%d", f.closed, len(f.prompts))
	}

	// 5. passSuperseded, verifyInfraRun, unverifiableEscalated with journalVerifyWeak.
	recs := []journalRecord{
		{Kind: journalVerify, Task: "t1", Pass: true},
		{Kind: journalVerifyWeak, Task: "t1"},
	}
	if !passSuperseded(recs, "t1") {
		t.Fatal("expected passSuperseded to be true after verify_weak")
	}
	if n, alerted := verifyInfraRun([]journalRecord{{Kind: journalVerifyInfra, Task: "t1"}, {Kind: journalVerifyWeak, Task: "t1"}}, "t1"); n != 0 || alerted {
		t.Fatalf("expected verifyInfraRun reset on verify_weak, got n=%d alerted=%v", n, alerted)
	}
	if unverifiableEscalated([]journalRecord{{Kind: journalVerifyUnverifiable, Task: "t1", VerifierContext: "ctx"}, {Kind: journalVerifyWeak, Task: "t1"}}, "t1", "ctx", time.Now()) {
		t.Fatal("expected unverifiableEscalated to reset on verify_weak")
	}
}

func TestVerifierDryRunWeak(t *testing.T) {
	weakOut := `VERDICT {"verdict":"pass","criteria":[{"criterion":"worker confirmed","kind":"file","source":"observed","pass":true,"weak":"self-attesting","evidence":"ok"}],"criteria_weak":{"why":"self-attesting","suggest":["go test passes"]}}`
	f := &fakeClose{
		task: Task{ID: "backend-ab12", Title: "t", Status: StatusInProgress, Description: "## Acceptance\n- worker confirmed\n"},
		outs: []string{weakOut},
	}
	var out strings.Builder
	err := verifierDryRun(defaultConfig(), f.env(), f.task, &out)
	if !errors.Is(err, errVerifierDryRunNotPassed) || !strings.Contains(err.Error(), "(weak)") {
		t.Fatalf("expected errVerifierDryRunNotPassed (weak), got %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "outcome weak") || !strings.Contains(got, "Suggested criteria:") || !strings.Contains(got, "- go test passes") {
		t.Fatalf("unexpected dry-run output:\n%s", got)
	}
}

func TestAcceptanceEditAllowedAndTaskUpdate(t *testing.T) {
	before := "Goal\n\n## Acceptance\n- first criterion\n- second criterion\n"

	// Adding a criterion is allowed, and reordering is allowed.
	if err := acceptanceEditAllowed(before, "Goal\n\n## Acceptance\n- second criterion\n- first criterion\n- third criterion\n"); err != nil {
		t.Fatalf("expected add+reorder to be allowed, got %v", err)
	}
	// Removing a criterion is refused.
	if err := acceptanceEditAllowed(before, "Goal\n\n## Acceptance\n- first criterion\n"); !errors.Is(err, errAcceptanceEdit) {
		t.Fatalf("expected errAcceptanceEdit on removal, got %v", err)
	}
	// Rewording a criterion is refused.
	if err := acceptanceEditAllowed(before, "Goal\n\n## Acceptance\n- first criterion reworded\n- second criterion\n"); !errors.Is(err, errAcceptanceEdit) {
		t.Fatalf("expected errAcceptanceEdit on reword, got %v", err)
	}

	// Integration with taskRun.update via taskHarness.
	h := newTaskHarness(storeBackendPG)
	h.fs.tasks["t-weak"] = &store.Task{
		ID:          "t-weak",
		Title:       "Test task",
		Description: before,
		Status:      store.StatusInProgress,
		Priority:    2,
	}

	// Worker on its own task cannot remove/reword a criterion.
	if _, err := h.run(t, defaultConfig(), map[string]string{"QUARTERMASTER_TASK": "t-weak", "QUARTERMASTER_ACTOR": "pi"}, "update", "t-weak", "-d", "Goal\n\n## Acceptance\n- first criterion\n"); !errors.Is(err, errAcceptanceEdit) {
		t.Fatalf("expected worker removal to be refused with errAcceptanceEdit, got %v", err)
	}
	// Worker on its own task CAN add a criterion.
	if _, err := h.run(t, defaultConfig(), map[string]string{"QUARTERMASTER_TASK": "t-weak", "QUARTERMASTER_ACTOR": "pi"}, "update", "t-weak", "-d", before+"- third criterion\n"); err != nil {
		t.Fatalf("expected worker add to succeed, got %v", err)
	}
	// Worker on its own task cannot bypass via --actor <operator>.
	if _, err := h.run(t, defaultConfig(), map[string]string{"QUARTERMASTER_TASK": "t-weak", "QUARTERMASTER_ACTOR": defaultOperatorName}, "update", "t-weak", "-d", "Goal\n\n## Acceptance\n- first criterion\n"); !errors.Is(err, errAcceptanceEdit) {
		t.Fatalf("expected worker removal with --actor operator to be refused with errAcceptanceEdit, got %v", err)
	}
	// Operator outside the worker's task env CAN remove/reword a criterion.
	if _, err := h.run(t, defaultConfig(), map[string]string{"QUARTERMASTER_ACTOR": defaultOperatorName}, "update", "t-weak", "-d", "Goal\n\n## Acceptance\n- replaced criterion\n"); err != nil {
		t.Fatalf("expected operator edit outside worker env to succeed, got %v", err)
	}
}

func TestReviewTaskDescriptionUsesObservableVerdictCriteria(t *testing.T) {
	impl := Task{ID: "backend-ab12", Title: "Fix thing", Description: "Fix it"}
	info := reviewHeadInfo{HeadSHA: "0123456789abcdef"}
	desc := buildReviewerTaskDescription(impl, info, 1, 3, roleReviewer, nil)
	if strings.Contains(desc, "Exact commit") {
		t.Fatalf("reviewer criteria should not be self-attesting 'Exact commit':\n%s", desc)
	}
	if !strings.Contains(desc, "REVIEW VERDICT:") || !strings.Contains(desc, "01234567") || !strings.Contains(desc, "can merge") || !strings.Contains(desc, "Later:") {
		t.Fatalf("expected observable REVIEW VERDICT check for short SHA with can merge and Later:, got:\n%s", desc)
	}
}
