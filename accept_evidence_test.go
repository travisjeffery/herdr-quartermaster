package main

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

// A pass needs observed evidence (docs/design/verification.md, slice 1).

const (
	// observedLiveOut passes a live criterion the verifier observed itself.
	observedLiveOut = `VERDICT {"verdict":"pass","criteria":[{"criterion":"run green","kind":"live","source":"observed","pass":true,"evidence":"gh run view 123: conclusion success"}]}`
	// reportedLiveOut passes a live criterion on the worker's transcript.
	reportedLiveOut = `VERDICT {"verdict":"pass","criteria":[{"criterion":"run green","kind":"live","source":"reported","pass":true,"evidence":"rpc/backend-ab12/events.jsonl:40 shows gh run view 123 succeeded"}]}`
)

func piWithClaudeFallback() Config {
	cfg := defaultConfig()
	cfg.Verifier = VerifierConfig{Backend: "pi", Minutes: 7, Fallback: []string{"claude"}}
	return cfg
}

func TestRequireObserved(t *testing.T) {
	in := verifierResult{Verdict: "pass", Criteria: []criterionResult{
		{Criterion: "a", Pass: true, Kind: "live", Source: "observed", Evidence: "saw it"},
		{Criterion: "b", Pass: true, Kind: "LIVE", Source: " Reported ", Evidence: "transcript says so"},
		{Criterion: "c", Pass: true, Kind: "live", Source: "inferred", Evidence: "code at HEAD does it"},
		{Criterion: "d", Pass: true, Evidence: "unclassified, judged as before"},
		{Criterion: "e", Pass: true, Kind: "file", Source: "hearsay", Evidence: "an unknown source is not observed"},
		{Criterion: "f", Pass: false, Status: criterionStatusFail, Source: "reported", Evidence: "a fail stays a fail"},
	}}
	out, n := requireObserved(in)
	if n != 3 || out.Verdict != "fail" {
		t.Fatalf("n=%d verdict=%q", n, out.Verdict)
	}
	want := map[string]string{
		"b": "not observed (reported evidence)",
		"c": "not observed (inferred evidence)",
		"e": `not observed (source "hearsay")`,
	}
	for _, c := range out.Criteria {
		by, downgraded := want[c.Criterion]
		switch {
		case downgraded:
			if c.Pass || c.Status != criterionStatusPolicyBlocked || c.BlockedBy != by || c.Evidence == "" {
				t.Fatalf("%s not counted as policy-blocked: %+v", c.Criterion, c)
			}
		case c.Criterion == "f":
			if c.Pass || c.Status != criterionStatusFail || c.BlockedBy != "" {
				t.Fatalf("a fail changed: %+v", c)
			}
		default:
			if !c.Pass {
				t.Fatalf("%s should still pass: %+v", c.Criterion, c)
			}
		}
	}
	if out.Criteria[1].Kind != "live" || out.Criteria[1].Source != "reported" {
		t.Fatalf("kind and source not normalized: %+v", out.Criteria[1])
	}
	if in.Criteria[1].Pass != true {
		t.Fatal("requireObserved changed its input")
	}
	// The run reads as unverifiable when nothing else failed.
	only, _ := requireObserved(verifierResult{Verdict: "pass", Criteria: []criterionResult{in.Criteria[0], in.Criteria[1]}})
	if only.passed() || only.failureKind() != "policy" {
		t.Fatalf("a reported pass beside an observed one: passed=%v kind=%s", only.passed(), only.failureKind())
	}
	if same, n := requireObserved(verifierResult{Verdict: "pass", Criteria: []criterionResult{in.Criteria[0], in.Criteria[3]}}); n != 0 || !same.passed() {
		t.Fatalf("observed and unclassified passes changed: n=%d %+v", n, same)
	}
}

func TestVerifierPromptStatesTheEvidenceRule(t *testing.T) {
	for _, backend := range []string{"claude", "pi", "agy"} {
		cfg := defaultConfig()
		cfg.Verifier.Backend = backend
		p := verifierPrompt(cfg, noPRTask())
		for _, want := range []string{
			`"kind": "live" when the criterion is about the current state of something running`,
			`"reported" when what you saw is someone's account of it`,
			"A criterion passes only on observed evidence.",
			`"kind":"live"|"file","source":"observed"|"reported"|"inferred"`,
		} {
			if !strings.Contains(p, want) {
				t.Fatalf("%s prompt lacks %q:\n%s", backend, want, p)
			}
		}
		// The rule comes before the VERDICT instructions, which stay last.
		if strings.Index(p, "A criterion passes only on observed evidence.") > strings.Index(p, "End your reply with exactly one plain line") {
			t.Fatalf("%s: evidence rule after the VERDICT format", backend)
		}
		if strings.Contains(p, "SECRET-CONCLUSION") {
			t.Fatalf("%s prompt carries the worker's notes", backend)
		}
	}
}

func TestCloseReportedPassFallsBackToALiveBackend(t *testing.T) {
	f := &fakeClose{task: noPRTask(), outs: []string{reportedLiveOut}, fallback: map[string]fakeVerifierRun{"claude": {out: observedLiveOut}}}
	var out strings.Builder
	if err := closeTask(piWithClaudeFallback(), f.env(), f.task.ID, "audited", "worker", &out); err != nil || f.closed != "audited" {
		t.Fatalf("err=%v closed=%q\n%s", err, f.closed, out.String())
	}
	if len(f.fallbackRuns) != 1 {
		t.Fatalf("a reported pass did not fall back: %d fallback runs", len(f.fallbackRuns))
	}
	if len(f.journal) != 1 || f.journal[0].Kind != journalVerify || !f.journal[0].Pass ||
		!strings.Contains(f.journal[0].Text, "✓ [live] run green — gh run view 123: conclusion success") ||
		!strings.Contains(f.journal[0].Text, "pi could not check the evidence (not observed (reported evidence))") {
		t.Fatalf("journal: %+v", f.journal)
	}
	got := out.String()
	for _, want := range []string{
		"pi could not check the evidence (not observed (reported evidence)); running fallback verifier claude",
		"backend-ab12: verifier passed (claude):\n  ✓ [live] run green — gh run view 123: conclusion success\n",
		"[verifier backend claude after fallback: pi could not check the evidence (not observed (reported evidence))]",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output lacks %q:\n%s", want, got)
		}
	}
	// The worker's notes still stay out of every prompt.
	for _, p := range append(f.prompts, f.fallbackPrompts...) {
		if strings.Contains(p, "SECRET-CONCLUSION") {
			t.Fatalf("prompt carries the worker's notes: %s", p)
		}
	}
}

func TestCloseReportedPassGoesToTheCoordinatorWithoutAFallback(t *testing.T) {
	f := &fakeClose{task: noPRTask(), outs: []string{reportedLiveOut}}
	err := closeTask(coordinatorModeConfig(), f.env(), f.task.ID, "audited", "worker", io.Discard)
	if !errors.Is(err, errVerifyUnverifiable) || f.closed != "" || f.status != "" {
		t.Fatalf("err=%v closed=%q status=%q", err, f.closed, f.status)
	}
	if len(f.journal) != 1 || f.journal[0].Kind != journalVerifyUnverifiable || f.journal[0].Action != unverifiableHandoffAction {
		t.Fatalf("journal: %+v", f.journal)
	}
	blocked, ok := recordedBlockedCriteria(f.journal[0].Text)
	if !ok || len(blocked) != 1 || blocked[0].Criterion != "run green" || blocked[0].BlockedBy != "not observed (reported evidence)" {
		t.Fatalf("blocked criteria: %+v %v", blocked, ok)
	}
	if fails, _ := verifyRounds(f.journal, f.task.ID, f.journal[0].At); fails != 0 {
		t.Fatalf("a reported pass spent %d rounds", fails)
	}
}

func TestCloseReportedPassBesideAnEvidenceFailIsAFailedRound(t *testing.T) {
	f := &fakeClose{task: Task{ID: "backend-ab12", Title: "t", Status: StatusInProgress, Description: "## Acceptance\n- run green\n- endpoint up\n"},
		outs: []string{`VERDICT {"verdict":"fail","criteria":[` +
			`{"criterion":"run green","kind":"live","source":"inferred","pass":true,"evidence":"the workflow file looks right"},` +
			`{"criterion":"endpoint up","kind":"live","source":"observed","pass":false,"status":"fail","evidence":"curl: HTTP 503"}]}`}}
	var out strings.Builder
	err := closeTask(defaultConfig(), f.env(), f.task.ID, "audited", "worker", &out)
	if !errors.Is(err, errVerifyFailed) || len(f.journal) != 1 || f.journal[0].Pass {
		t.Fatalf("err=%v journal=%+v", err, f.journal)
	}
	if !hasNote(f.notes, "VERIFY: fail [verifier] round 1/2 (evidence+policy-blocked)") {
		t.Fatalf("notes: %q", f.notes)
	}
	if !strings.Contains(out.String(), "✗ [policy-blocked: not observed (inferred evidence)] [live] run green — the workflow file looks right") ||
		!strings.Contains(out.String(), "✗ [live] endpoint up — curl: HTTP 503") {
		t.Fatalf("output:\n%s", out.String())
	}
}

func TestCloseCoverageBoundaryStillJudgesTheVerdictAsGiven(t *testing.T) {
	// A pass covering the wrong criterion is rejected at the boundary, as
	// before, even when its evidence was a report: no round, no record.
	f := &fakeClose{task: noPRTask(), outs: []string{`VERDICT {"verdict":"pass","criteria":[{"criterion":"something easier","kind":"live","source":"reported","pass":true,"evidence":"x"}]}`}}
	err := closeTask(defaultConfig(), f.env(), f.task.ID, "audited", "worker", io.Discard)
	if !errors.Is(err, errVerifyCoverageRejected) || len(f.journal) != 0 || f.closed != "" {
		t.Fatalf("err=%v journal=%+v closed=%q", err, f.journal, f.closed)
	}
}

func TestClosePassOutputIsOneLinePerCriterion(t *testing.T) {
	long := strings.Repeat("evidence ", 60)
	f := &fakeClose{task: Task{ID: "backend-ab12", Title: "t", Status: StatusInProgress, Description: "## Acceptance\n- run green\n- docs updated\n"},
		outs: []string{`VERDICT {"verdict":"pass","criteria":[` +
			`{"criterion":"run green","kind":"live","source":"observed","pass":true,"evidence":"` + long + `"},` +
			`{"criterion":"docs updated","kind":"file","source":"observed","pass":true,"evidence":"docs/x.md:3 says so"}]}`}}
	var out strings.Builder
	if err := closeTask(defaultConfig(), f.env(), f.task.ID, "audited", "worker", &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var crit []string
	for _, l := range lines {
		if strings.HasPrefix(l, "  ✓ ") {
			crit = append(crit, l)
		}
	}
	if len(crit) != 2 || !strings.HasPrefix(crit[0], "  ✓ [live] run green — evidence") || crit[1] != "  ✓ [file] docs updated — docs/x.md:3 says so" {
		t.Fatalf("criterion lines: %q\n%s", crit, out.String())
	}
	if len([]rune(crit[0])) > passEvidenceLimit+40 || !strings.HasSuffix(crit[0], "...") {
		t.Fatalf("long passing evidence not shortened for a person: %d runes", len([]rune(crit[0])))
	}
	// The journal and the note keep every word.
	if !strings.Contains(f.journal[0].Text, strings.TrimSpace(long)) || !strings.Contains(f.notes[0], strings.TrimSpace(long)) {
		t.Fatal("full evidence missing from the journal or the VERIFY note")
	}
}

func TestCloseCommandJSON(t *testing.T) {
	decode := func(t *testing.T, s string) closeResult {
		t.Helper()
		var r closeResult
		if err := json.Unmarshal([]byte(s), &r); err != nil {
			t.Fatalf("stdout is not one JSON document: %v\n%s", err, s)
		}
		return r
	}

	t.Run("pass after a fallback", func(t *testing.T) {
		f := &fakeClose{task: noPRTask(), outs: []string{reportedLiveOut}, fallback: map[string]fakeVerifierRun{"claude": {out: observedLiveOut}}}
		var stdout, stderr strings.Builder
		if err := closeCommand(piWithClaudeFallback(), f.env(), f.task.ID, "audited", "worker", true, &stdout, &stderr); err != nil {
			t.Fatal(err)
		}
		r := decode(t, stdout.String())
		v := r.Verifier
		if !r.Closed || r.Task != "backend-ab12" || r.By != "worker" || v == nil || v.Outcome != "pass" || v.Backend != "claude" {
			t.Fatalf("result: %+v", r)
		}
		if len(v.Criteria) != 1 || v.Criteria[0].Kind != "live" || v.Criteria[0].Source != "observed" || v.Criteria[0].Evidence != "gh run view 123: conclusion success" {
			t.Fatalf("criteria: %+v", v.Criteria)
		}
		if len(v.Attempts) != 2 || v.Attempts[0].Backend != "pi" || v.Attempts[0].Outcome != verifierUnverifiable ||
			v.Attempts[0].Reason != "pi could not check the evidence (not observed (reported evidence))" || v.Attempts[1].Reason != "" {
			t.Fatalf("attempts: %+v", v.Attempts)
		}
		if !strings.Contains(stderr.String(), "verifier passed (claude)") || strings.Contains(stdout.String(), "verifier passed") {
			t.Fatalf("human output belongs on stderr with --json:\nstdout=%s\nstderr=%s", stdout.String(), stderr.String())
		}
	})

	t.Run("a failed round", func(t *testing.T) {
		f := &fakeClose{task: noPRTask(), outs: []string{failOut}}
		var stdout strings.Builder
		err := closeCommand(defaultConfig(), f.env(), f.task.ID, "audited", "worker", true, &stdout, io.Discard)
		if !errors.Is(err, errVerifyFailed) {
			t.Fatalf("err=%v", err)
		}
		r := decode(t, stdout.String())
		if r.Closed || r.Error == "" || r.Verifier == nil || r.Verifier.Outcome != verifierFail || r.Verifier.Round != 1 || r.Verifier.MaxRounds != 2 || r.Verifier.EscalatedTo != "" {
			t.Fatalf("result: %+v %+v", r, r.Verifier)
		}
		if len(r.Verifier.Criteria) != 1 || r.Verifier.Criteria[0].Evidence != "run 123 failed" {
			t.Fatalf("criteria: %+v", r.Verifier.Criteria)
		}
	})

	t.Run("the last round escalates", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Verifier.MaxRounds = 1
		f := &fakeClose{task: noPRTask(), outs: []string{failOut}}
		var stdout strings.Builder
		_ = closeCommand(cfg, f.env(), f.task.ID, "audited", "worker", true, &stdout, io.Discard)
		if r := decode(t, stdout.String()); r.Verifier == nil || r.Verifier.EscalatedTo != cfg.operatorName() {
			t.Fatalf("result: %+v", r.Verifier)
		}
	})

	t.Run("a reused pass and the operator's close", func(t *testing.T) {
		f := &fakeClose{task: noPRTask(), outs: []string{passOut}}
		cfg := defaultConfig()
		if err := closeTask(cfg, f.env(), f.task.ID, "audited", "worker", io.Discard); err != nil {
			t.Fatal(err)
		}
		f.task.Status = StatusInProgress
		var stdout strings.Builder
		if err := closeCommand(cfg, f.env(), f.task.ID, "audited", "worker", true, &stdout, io.Discard); err != nil {
			t.Fatal(err)
		}
		if r := decode(t, stdout.String()); !r.Closed || r.Verifier == nil || r.Verifier.Outcome != "reused" {
			t.Fatalf("reused: %+v", r)
		}
		stdout.Reset()
		if err := closeCommand(cfg, f.env(), f.task.ID, "done", cfg.operatorName(), true, &stdout, io.Discard); err != nil {
			t.Fatal(err)
		}
		if r := decode(t, stdout.String()); !r.Closed || r.Verifier == nil || r.Verifier.Outcome != "skipped" {
			t.Fatalf("operator: %+v", r)
		}
	})

	t.Run("a pass rejected at the coverage boundary", func(t *testing.T) {
		f := &fakeClose{task: noPRTask(), outs: []string{`VERDICT {"verdict":"pass","criteria":[{"criterion":"something easier","pass":true,"evidence":"x"}]}`}}
		var stdout strings.Builder
		err := closeCommand(defaultConfig(), f.env(), f.task.ID, "audited", "worker", true, &stdout, io.Discard)
		r := decode(t, stdout.String())
		if !errors.Is(err, errVerifyCoverageRejected) || r.Closed || r.Verifier == nil || r.Verifier.Outcome != "rejected" ||
			r.Verifier.Backend != "" || len(r.Verifier.Criteria) != 0 || r.Verifier.Detail == "" {
			t.Fatalf("err=%v result=%+v %+v", err, r, r.Verifier)
		}
	})

	t.Run("without --json nothing changes", func(t *testing.T) {
		f := &fakeClose{task: noPRTask(), outs: []string{passOut}}
		var stdout, stderr strings.Builder
		if err := closeCommand(defaultConfig(), f.env(), f.task.ID, "audited", "worker", false, &stdout, &stderr); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout.String(), "closed backend-ab12") || stderr.Len() != 0 || strings.HasPrefix(stdout.String(), "{") {
			t.Fatalf("stdout=%s stderr=%s", stdout.String(), stderr.String())
		}
	})
}

func TestVerifierDryRunShowsKindAndNotObserved(t *testing.T) {
	f := &fakeClose{task: noPRTask(), outs: []string{reportedLiveOut}}
	var out strings.Builder
	err := verifierDryRun(defaultConfig(), f.env(), f.task, &out)
	if !errors.Is(err, errVerifierDryRunNotPassed) {
		t.Fatalf("err=%v", err)
	}
	if !strings.Contains(out.String(), "✗ [policy-blocked: not observed (reported evidence)] [live] run green") ||
		!strings.Contains(out.String(), "outcome unverifiable") {
		t.Fatalf("dry run output:\n%s", out.String())
	}
	if len(f.journal) != 0 || len(f.notes) != 0 {
		t.Fatalf("dry run recorded something: journal=%+v notes=%q", f.journal, f.notes)
	}
}

func TestCloseSaysWhyAReportedPassDidNotCount(t *testing.T) {
	f := &fakeClose{task: noPRTask(), outs: []string{reportedLiveOut}}
	var out strings.Builder
	_ = closeTask(defaultConfig(), f.env(), f.task.ID, "audited", "worker", &out)
	if !strings.Contains(out.String(), "backend-ab12: 1 passing criterion rested on evidence the verifier did not observe itself (a report, capture or inference), so it counts as policy-blocked.") {
		t.Fatalf("output:\n%s", out.String())
	}
	if f.status != StatusNeedsMe || !hasNote(f.notes, "VERIFY: unverifiable [verifier], escalated to") {
		t.Fatalf("status=%q notes=%q", f.status, f.notes)
	}
}
