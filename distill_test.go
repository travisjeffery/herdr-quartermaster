package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func setupDistillTestDirs(t *testing.T) (stateDirPath, cfgDirPath string) {
	t.Helper()
	stateDirPath = t.TempDir()
	cfgDirPath = t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDirPath)
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDirPath)
	return stateDirPath, cfgDirPath
}

func TestDistillConfigValidation(t *testing.T) {
	_, cfgDir := setupDistillTestDirs(t)
	repoDir := t.TempDir()

	writeCfg := func(body string) (Config, error) {
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig()
	}

	t.Run("defaults when omitted", func(t *testing.T) {
		cfg, err := writeCfg("repo = " + strconv.Quote(repoDir) + "\n")
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if !cfg.Distill.enabled() || cfg.Distill.effectiveWindowDays() != 7 || cfg.Distill.effectiveMinOccurrences() != 2 {
			t.Fatalf("unexpected defaults: enabled=%v window=%d min=%d", cfg.Distill.enabled(), cfg.Distill.effectiveWindowDays(), cfg.Distill.effectiveMinOccurrences())
		}
		if cfg.Distill.Decisions {
			t.Fatal("proposals are decisions by default")
		}
	})

	t.Run("proposals as decisions is opt-in", func(t *testing.T) {
		cfg, err := writeCfg("repo = " + strconv.Quote(repoDir) + "\n\n[distill]\ndecisions = true\n")
		if err != nil || !cfg.Distill.Decisions || !cfg.Distill.enabled() {
			t.Fatalf("[distill] decisions = true: %+v, %v", cfg.Distill, err)
		}
		if _, err := writeCfg("repo = " + strconv.Quote(repoDir) + "\n\n[distill]\ndecisions = \"yes\"\n"); err == nil {
			t.Fatal("a non-boolean [distill] decisions loaded")
		}
	})

	t.Run("valid explicit table", func(t *testing.T) {
		cfg, err := writeCfg("repo = " + strconv.Quote(repoDir) + "\n\n[distill]\nenabled = false\nwindow_days = 14\nmin_occurrences = 3\n")
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if cfg.Distill.enabled() || cfg.Distill.effectiveWindowDays() != 14 || cfg.Distill.effectiveMinOccurrences() != 3 {
			t.Fatalf("unexpected explicit values: enabled=%v window=%d min=%d", cfg.Distill.enabled(), cfg.Distill.effectiveWindowDays(), cfg.Distill.effectiveMinOccurrences())
		}
	})

	badCases := []struct {
		name string
		toml string
		want string
	}{
		{"window_days zero", "[distill]\nwindow_days = 0\n", "window_days"},
		{"window_days negative", "[distill]\nwindow_days = -3\n", "window_days"},
		{"window_days too large", "[distill]\nwindow_days = 400\n", "window_days"},
		{"min_occurrences zero", "[distill]\nmin_occurrences = 0\n", "min_occurrences"},
		{"min_occurrences negative", "[distill]\nmin_occurrences = -1\n", "min_occurrences"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := writeCfg("repo = " + strconv.Quote(repoDir) + "\n\n" + tc.toml)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestDistillSignalExtraction(t *testing.T) {
	setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	since := now.AddDate(0, 0, -7)

	cfg := defaultConfig()
	cfg.Verifier.AllowCommands = []string{"dig"}

	env := distillEnv{
		cfg: cfg,
		now: func() time.Time { return now },
		listReviewLoops: func() ([]ReviewLoopState, error) {
			return []ReviewLoopState{
				// Resolved cannot_merge loop -> extracted as memory proposal.
				{
					Version:       1,
					Bead:          "task-101",
					State:         reviewStateApproved,
					PassedHeadSHA: strings.Repeat("b", 40),
					UpdatedAt:     now.Add(-24 * time.Hour),
					Rounds: []ReviewRound{
						{
							Round:     1,
							HeadSHA:   strings.Repeat("a", 40),
							Verdict:   reviewVerdictCannotMerge,
							VerdictAt: now.Add(-26 * time.Hour),
							Findings: []ReviewFinding{
								{
									File:        "schedule.go",
									Line:        240,
									Summary:     "Midnight DST spring-forward skips 01:xx slot",
									Consequence: "daily cron jobs miss scheduled run",
								},
							},
						},
						{
							Round:     2,
							HeadSHA:   strings.Repeat("b", 40),
							Verdict:   reviewVerdictCanMerge,
							VerdictAt: now.Add(-24 * time.Hour),
						},
					},
				},
				// Unresolved cannot_merge loop -> MUST NOT be extracted.
				{
					Version:   1,
					Bead:      "task-102",
					State:     reviewStateChanges,
					UpdatedAt: now.Add(-2 * time.Hour),
					Rounds: []ReviewRound{
						{
							Round:     1,
							HeadSHA:   strings.Repeat("c", 40),
							Verdict:   reviewVerdictCannotMerge,
							VerdictAt: now.Add(-2 * time.Hour),
							Findings:  []ReviewFinding{{File: "wip.go", Summary: "Still in progress finding"}},
						},
					},
				},
				// Stale resolved loop outside window -> MUST NOT be extracted.
				{
					Version:       1,
					Bead:          "task-103",
					State:         reviewStateApproved,
					PassedHeadSHA: strings.Repeat("d", 40),
					UpdatedAt:     now.AddDate(0, 0, -20),
					Rounds: []ReviewRound{
						{
							Round:     1,
							HeadSHA:   strings.Repeat("e", 40),
							Verdict:   reviewVerdictCannotMerge,
							VerdictAt: now.AddDate(0, 0, -21),
							Findings:  []ReviewFinding{{File: "old.go", Summary: "Old resolved finding"}},
						},
						{
							Round:     2,
							HeadSHA:   strings.Repeat("d", 40),
							Verdict:   reviewVerdictCanMerge,
							VerdictAt: now.AddDate(0, 0, -20),
						},
					},
				},
			}, nil
		},
		listClosed: func(time.Time) ([]Bead, error) {
			return []Bead{
				{
					ID:       "task-201",
					Status:   StatusClosed,
					ClosedAt: now.Add(-12 * time.Hour),
					Notes: strings.Join([]string{
						"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] live zone active — blocked by verifier policy",
						"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(dig example.com)] dns ok — already allowlisted",
						"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(aws secretsmanager get-secret-value)] secret check — must never propose",
						"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(rm -rf /tmp/x)] mutating — must never propose",
						"Remember: [ci-clean-runner] Always run go test under env -i with clean PATH excluding bd and gh",
						"LESSON: Pin test clocks instead of time.Now() to avoid midnight flakiness",
					}, "\n"),
				},
				{
					ID:       "task-204",
					Status:   StatusClosed,
					ClosedAt: now.Add(-10 * time.Hour),
					Notes: strings.Join([]string{
						"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] live zone active — blocked by verifier policy",
						"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(dig example.com)] dns ok — already allowlisted",
						"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(aws secretsmanager get-secret-value)] secret check — must never propose",
						"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(rm -rf /tmp/x)] mutating — must never propose",
					}, "\n"),
				},
				{
					ID:       "task-202",
					Status:   StatusClosed,
					ClosedAt: now.Add(-6 * time.Hour),
					Notes:    "VERIFY: fail [verifier] round 1/2: ✗ healthz returns 200 — got 503",
				},
				{
					ID:       "task-205",
					Status:   StatusClosed,
					ClosedAt: now.Add(-5 * time.Hour),
					Notes:    "VERIFY: fail [verifier] round 1/2: ✗ healthz returns 200 — got 503",
				},
				// Outside lookback window -> ignored.
				{
					ID:       "task-old",
					Status:   StatusClosed,
					ClosedAt: now.AddDate(0, 0, -15),
					Notes:    "Remember: Ancient lesson outside window",
				},
			}, nil
		},
		listOpen: func() ([]Bead, error) {
			return []Bead{
				{
					ID:        "task-203",
					Status:    StatusNeedsMe,
					UpdatedAt: now.Add(-1 * time.Hour),
					Notes:     "VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(kubectl logs)] pod logs clean — blocked once only",
				},
			}, nil
		},
		readJournal: func(time.Time) ([]journalRecord, error) {
			return []journalRecord{
				// Circuit-breaker trip -> harness_bead (threshold 1).
				{
					At:    now.Add(-5 * time.Hour),
					Kind:  journalBreaker,
					Bead:  "task-301",
					Class: -1,
					Text:  "the same step 3 times running: push branch to remote",
				},
				// Repeated checks_failing / ci_rerun (2 occurrences -> harness_bead).
				// Plus a paired journalAuto ci_rerun that must NOT double-count.
				{
					At:     now.Add(-4 * time.Hour),
					Kind:   journalAuto,
					Bead:   "task-302",
					Class:  3,
					Action: "ci_rerun",
					Pass:   true,
					Text:   "AUTO: [ticker L5 C3] ci rerun PR #10 job unit-tests (spot preempted)",
				},
				{
					At:     now.Add(-4 * time.Hour),
					Kind:   journalCIRerun,
					Bead:   "task-302",
					Class:  3,
					Action: "rerun",
					Pass:   true,
					Text:   "reran PR #10 job unit-tests (spot preempted)",
				},
				{
					At:     now.Add(-3 * time.Hour),
					Kind:   journalCIRerun,
					Bead:   "task-303",
					Class:  3,
					Action: "exhausted",
					Pass:   false,
					Text:   "reran PR #12 job unit-tests (spot preempted)",
				},
				// Same-bead refusal retry loop (3x on task-304 -> harness_bead).
				// Routine one-off refusal on task-305 must NOT be merged into it.
				{
					At:     now.Add(-2 * time.Hour),
					Kind:   journalCheck,
					Bead:   "task-304",
					Class:  6,
					Action: "apply",
					Pass:   false,
					Text:   "not autonomous: apply (class 6) is above task-304's level 5; stop for human as usual",
				},
				{
					At:     now.Add(-110 * time.Minute),
					Kind:   journalCheck,
					Bead:   "task-304",
					Class:  6,
					Action: "apply",
					Pass:   false,
					Text:   "not autonomous: apply (class 6) is above task-304's level 5; stop for human as usual",
				},
				{
					At:     now.Add(-100 * time.Minute),
					Kind:   journalCheck,
					Bead:   "task-304",
					Class:  6,
					Action: "apply",
					Pass:   false,
					Text:   "not autonomous: apply (class 6) is above task-304's level 5; stop for human as usual",
				},
				{
					At:     now.Add(-90 * time.Minute),
					Kind:   journalCheck,
					Bead:   "task-305",
					Class:  6,
					Action: "apply",
					Pass:   false,
					Text:   "not autonomous: apply (class 6) is above task-305's level 5; stop for human as usual",
				},
				// Fallback journalVerify for a bead with no VERIFY notes should not
				// double-count task-201 which already has VERIFY notes.
				{
					At:     now.Add(-12 * time.Hour),
					Kind:   journalVerify,
					Bead:   "task-201",
					Class:  -1,
					Action: "close",
					Pass:   false,
					Text:   "✗ [policy-blocked: command(cf zones get)] live zone active — blocked by verifier policy",
				},
			}, nil
		},
	}

	res, err := distillScan(env, since, 0)
	if err != nil {
		t.Fatalf("distillScan failed: %v", err)
	}
	if !res.Changed || res.New == 0 || res.TotalPending != res.New {
		t.Fatalf("unexpected scan summary: %+v", res)
	}

	bySignal := map[string][]DistillProposal{}
	for _, p := range res.Proposals {
		bySignal[p.Signal] = append(bySignal[p.Signal], p)
	}

	// 1. Review loop finding -> memory proposal (only task-101, not unresolved task-102 or stale task-103).
	if got := bySignal["review_loop"]; len(got) != 1 {
		t.Fatalf("review_loop proposals = %d, want 1 (%+v)", len(got), got)
	} else {
		p := got[0]
		if p.Kind != distillKindMemory || p.Class != 3 || !slices.Equal(p.SourceBeads, []string{"task-101"}) {
			t.Errorf("unexpected review_loop proposal: %+v", p)
		}
		if !strings.HasPrefix(p.Action.MemoryKey, "review-schedule-go-") || strings.HasPrefix(p.Action.MemoryKey, "review-review-") {
			t.Errorf("unexpected review_loop memory key (want single review- prefix): %q", p.Action.MemoryKey)
		}
		if !strings.Contains(p.Action.MemoryValue, "schedule.go") || !strings.Contains(p.Action.MemoryValue, "DST") {
			t.Errorf("unexpected memory value: %q", p.Action.MemoryValue)
		}
	}

	// 2. Verifier policy -> ONLY "cf zones get" (2x across 2 beads, Class 9).
	// Not "dig" (already allowed), not "aws secretsmanager" or "rm" (unsafe), not "kubectl logs" (only 1 bead).
	if got := bySignal["verifier_policy"]; len(got) != 1 {
		t.Fatalf("verifier_policy proposals = %d, want 1 (%+v)", len(got), got)
	} else {
		p := got[0]
		if p.Kind != distillKindVerifierAllow || p.Class != 9 || p.Action.AllowCommand != "cf zones get" || p.Occurrences != 2 || len(p.SourceBeads) != 2 {
			t.Errorf("unexpected verifier_policy proposal: %+v", p)
		}
	}

	// 3. Verifier evidence failure -> harness_bead with ## Acceptance (2 distinct beads).
	if got := bySignal["verifier_fail"]; len(got) != 1 {
		t.Fatalf("verifier_fail proposals = %d, want 1 (%+v)", len(got), got)
	} else {
		p := got[0]
		if p.Kind != distillKindHarnessBead || p.Class != 3 || p.Occurrences != 2 || len(p.SourceBeads) != 2 || !strings.Contains(p.Action.BeadDescription, "## Acceptance") {
			t.Errorf("unexpected verifier_fail proposal: %+v", p)
		}
	}

	// 4. Circuit breaker -> harness_bead.
	if got := bySignal["breaker"]; len(got) != 1 {
		t.Fatalf("breaker proposals = %d, want 1 (%+v)", len(got), got)
	} else if got[0].Kind != distillKindHarnessBead || !strings.Contains(got[0].Action.BeadDescription, "## Acceptance") {
		t.Errorf("unexpected breaker proposal: %+v", got[0])
	}

	// 5. Repeated checks_failing -> harness_bead with Occurrences == 2 (not 3).
	if got := bySignal["checks_failing"]; len(got) != 1 {
		t.Fatalf("checks_failing proposals = %d, want 1 (%+v)", len(got), got)
	} else if got[0].Occurrences != 2 || len(got[0].SourceBeads) != 2 {
		t.Errorf("checks_failing expected 2 occurrences across 2 beads, got %+v", got[0])
	}

	// 6. Same-bead refusal retry loop -> harness_bead with ONLY looping bead task-304 (3x).
	if got := bySignal["refusal"]; len(got) != 1 {
		t.Fatalf("refusal proposals = %d, want 1 (%+v)", len(got), got)
	} else if got[0].Occurrences != 3 || !slices.Equal(got[0].SourceBeads, []string{"task-304"}) {
		t.Errorf("refusal expected 3 occurrences from task-304 only, got %+v", got[0])
	}

	// 7. Explicit lessons -> 2 memory proposals (ignoring task-old).
	if got := bySignal["lesson"]; len(got) != 2 {
		t.Fatalf("lesson proposals = %d, want 2 (%+v)", len(got), got)
	} else {
		foundExplicitKey := false
		for _, p := range got {
			if p.Action.MemoryKey == "ci-clean-runner" {
				foundExplicitKey = true
			}
		}
		if !foundExplicitKey {
			t.Errorf("expected explicit [ci-clean-runner] key among lessons: %+v", got)
		}
	}
}

func TestDistillDeduplicationZeroChurnAndDismissPersistence(t *testing.T) {
	answers := captureDecisionAnswers(t)
	setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)
	since := now.AddDate(0, 0, -7)

	beads := []Bead{
		{
			ID:       "task-1",
			Status:   StatusClosed,
			ClosedAt: now.Add(-3 * time.Hour),
			Notes:    "VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] check — denied",
		},
		{
			ID:       "task-2",
			Status:   StatusClosed,
			ClosedAt: now.Add(-2 * time.Hour),
			Notes:    "VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] check — denied",
		},
	}

	env := distillEnv{
		cfg:        defaultConfig(),
		now:        func() time.Time { return now },
		listClosed: func(time.Time) ([]Bead, error) { return beads, nil },
		journal:    appendJournal,
	}

	// Scan 1: creates 1 proposal with 2 occurrences across 2 distinct beads.
	r1, err := distillScan(env, since, 2)
	if err != nil || r1.New != 1 || !r1.Changed {
		t.Fatalf("scan 1 = %+v, err=%v", r1, err)
	}
	propID := r1.Proposals[0].ID

	// Verify proposals.json has 0600 permissions inside 0700 dir.
	fi1, err := os.Stat(distillProposalsPath())
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi1.Mode().Perm(); perm != 0o600 {
		t.Fatalf("proposals.json mode = %o, want 0600", perm)
	}
	// Set mtime back so any unnecessary rewrite is immediately detectable.
	oldTime := now.Add(-1 * time.Hour)
	if err := os.Chtimes(distillProposalsPath(), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Scan 2 with identical data -> ZERO churn (Changed == false, file untouched).
	r2, err := distillScan(env, since, 2)
	if err != nil {
		t.Fatalf("scan 2 failed: %v", err)
	}
	if r2.Changed || r2.New != 0 || r2.Updated != 0 || r2.TotalPending != 1 {
		t.Fatalf("scan 2 should be zero-churn no-op, got %+v", r2)
	}
	fi2, err := os.Stat(distillProposalsPath())
	if err != nil {
		t.Fatal(err)
	}
	if !fi2.ModTime().Equal(oldTime) {
		t.Fatalf("proposals.json was rewritten on no-op scan (mtime changed %v -> %v)", oldTime, fi2.ModTime())
	}

	// Scan 3 with a new bead seeing the same command -> deduplicates in place,
	// increments occurrences 2 -> 3, updates last_seen, appends source bead.
	later := now.Add(30 * time.Minute)
	env.now = func() time.Time { return later }
	beads = append(beads, Bead{
		ID:       "task-3",
		Status:   StatusClosed,
		ClosedAt: later,
		Notes:    "VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] check — denied",
	})
	r3, err := distillScan(env, since, 2)
	if err != nil || !r3.Changed || r3.New != 0 || r3.Updated != 1 {
		t.Fatalf("scan 3 = %+v, err=%v", r3, err)
	}
	got := r3.Proposals[0]
	if got.ID != propID || got.Occurrences != 3 || !slices.Equal(got.SourceBeads, []string{"task-1", "task-2", "task-3"}) || !got.LastSeen.Equal(later) {
		t.Fatalf("deduplicated proposal = %+v", got)
	}

	// Dismiss permanently. With [distill] decisions the proposal was in the
	// queue, so dismissing it answers that decision.
	env.cfg.Distill.Decisions = true
	dismissed, err := distillDismiss(env, propID, "intentional strict boundary", "human", "cli")
	if err != nil || dismissed.Status != distillStatusDismissed {
		t.Fatalf("dismiss = %+v, err=%v", dismissed, err)
	}
	wantDecisionAnswer(t, *answers, decisionOutcome{Kind: decisionKindProposal, Subject: propID, Answer: "dismissed", By: "human", Via: "cli"})

	// Scan 4 with yet another bead -> dismissed proposal is skipped and NEVER re-surfaced.
	beads = append(beads, Bead{
		ID:       "task-4",
		Status:   StatusClosed,
		ClosedAt: later.Add(10 * time.Minute),
		Notes:    "VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] check — denied",
	})
	r4, err := distillScan(env, since, 2)
	if err != nil {
		t.Fatalf("scan 4 failed: %v", err)
	}
	if r4.Changed || r4.New != 0 || r4.Updated != 0 || r4.Skipped != 1 || r4.TotalPending != 0 {
		t.Fatalf("dismissed proposal should be permanently skipped, got %+v", r4)
	}

	// Corrupt proposals.json fails closed.
	if err := os.WriteFile(distillProposalsPath(), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := distillScan(env, since, 2); err == nil {
		t.Fatal("expected corrupt proposals.json to fail closed")
	}
}

func TestDistillSecretScrubbing(t *testing.T) {
	setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	since := now.AddDate(0, 0, -7)

	straddleSecret := strings.Repeat("a", distillMaxValueRunes-4) + " ghp_straddleSecretToken1234567890"
	secrets := []string{
		"top-secret-bearer-token-99999",
		"ghp_1234567890abcdef123456",
		"github_pat_abcdef1234567890",
		"AKIAIOSFODNN7EXAMPLE",
		"sk_live_1234567890abcdef",
		"lin_api_secretkey1234567890",
		"AIzaSyD-1234567890abcdefghij",
		"superpass",
		"deadbeefsig1234",
		"straddleSecretToken",
		"secret-tap-token-payload.1234567890abcdef1234567890abcdef",
	}

	env := distillEnv{
		cfg: defaultConfig(),
		now: func() time.Time { return now },
		listClosed: func(time.Time) ([]Bead, error) {
			return []Bead{
				{
					ID:       "task-sec",
					Status:   StatusClosed,
					ClosedAt: now.Add(-time.Hour),
					Notes: strings.Join([]string{
						"Remember: Always use read-only creds, never Authorization: Bearer top-secret-bearer-token-99999 or ghp_1234567890abcdef123456",
						"Remember: Avoid leaking github_pat_abcdef1234567890 AKIAIOSFODNN7EXAMPLE sk_live_1234567890abcdef lin_api_secretkey1234567890 AIzaSyD-1234567890abcdefghij",
						"Remember: Scrub postgres://admin:superpass@db.example.com/prod and https://s3.example.com/obj?X-Amz-Signature=deadbeefsig1234 and http://100.64.0.9:8642/tap/secret-tap-token-payload.1234567890abcdef1234567890abcdef",
						"Remember: " + straddleSecret,
						// Pure-secret lesson must be dropped entirely.
						"Remember: ghp_1234567890abcdef123456",
					}, "\n"),
				},
			}, nil
		},
		readJournal: func(time.Time) ([]journalRecord, error) {
			return []journalRecord{
				{
					At:    now.Add(-30 * time.Minute),
					Kind:  journalBreaker,
					Bead:  "task-sec",
					Class: -1,
					Text:  "loop failed with Authorization: Bearer top-secret-bearer-token-99999 on webhook=https://hooks.example.com/a?token=deadbeefsig1234",
				},
			}, nil
		},
	}

	res, err := distillScan(env, since, 2)
	if err != nil {
		t.Fatalf("distillScan failed: %v", err)
	}
	if res.New != 5 { // 4 non-empty lessons + 1 breaker (pure-secret dropped)
		t.Fatalf("expected 5 sanitized proposals (pure-secret dropped), got %d: %+v", res.New, res.Proposals)
	}

	raw, err := os.ReadFile(distillProposalsPath())
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	for _, s := range secrets {
		if strings.Contains(content, s) {
			t.Errorf("proposals.json leaked secret %q:\n%s", s, content)
		}
	}
	if !strings.Contains(content, "[redacted]") {
		t.Errorf("expected [redacted] markers in proposals.json:\n%s", content)
	}
}

func TestDistillCLIAndClass9Enforcement(t *testing.T) {
	_, cfgDir := setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)

	cfgPath := filepath.Join(cfgDir, "config.toml")
	initialCfg := strings.Join([]string{
		"# Top comment preserved",
		`repo = "/tmp/example-repo"`,
		`operator = "alice"`,
		"",
		"[autonomy]",
		"level = 4",
		"max = 7",
		"",
		"[verifier]",
		`backend = "agy"`,
		`mode = "live-readonly"`,
		"# Keep this comment inside verifier",
		`allow_commands = ["dig"]`,
		"",
		"[distill]",
		"window_days = 7",
		"min_occurrences = 2",
		"",
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(initialCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	var remembered [][2]string
	var createdBeads []BeadCreateOpts
	env := distillEnv{
		cfg:        cfg,
		now:        func() time.Time { return now },
		configPath: func() string { return cfgPath },
		listClosed: func(time.Time) ([]Bead, error) {
			return []Bead{
				{
					ID:       "task-a",
					Status:   StatusClosed,
					ClosedAt: now.Add(-2 * time.Hour),
					Notes: strings.Join([]string{
						"Remember: [safe-tests] Prefer structural JSON assertions over regex matching",
						"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] zone active — denied",
					}, "\n"),
				},
				{
					ID:       "task-c",
					Status:   StatusClosed,
					ClosedAt: now.Add(-90 * time.Minute),
					Notes:    "VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] zone active — denied",
				},
			}, nil
		},
		readJournal: func(time.Time) ([]journalRecord, error) {
			return []journalRecord{
				{
					At:    now.Add(-1 * time.Hour),
					Kind:  journalBreaker,
					Bead:  "task-b",
					Class: -1,
					Text:  "the same step 3 times running: retry flaky probe",
				},
			}, nil
		},
		remember: func(key, value string) error {
			remembered = append(remembered, [2]string{key, value})
			return nil
		},
		createBead: func(opts BeadCreateOpts) (Bead, error) {
			createdBeads = append(createdBeads, opts)
			return Bead{ID: "task-created-1", Title: opts.Title}, nil
		},
		enforce: func(action string, class int, by string) (string, error) {
			return enforceDistillAutonomy(cfg, action, class, by)
		},
		journal: appendJournal,
	}

	// 1. CLI scan --json.
	var out bytes.Buffer
	if err := distillCmd(cfg, env, []string{"scan", "--since", "7d", "--json"}, &out); err != nil {
		t.Fatalf("distill scan failed: %v", err)
	}
	var scanRes DistillScanResult
	if err := json.Unmarshal(out.Bytes(), &scanRes); err != nil {
		t.Fatalf("scan JSON invalid: %v\n%s", err, out.String())
	}
	if scanRes.New != 3 || scanRes.TotalPending != 3 {
		t.Fatalf("want 3 new pending proposals, got %+v", scanRes)
	}

	var memID, beadID, allowID string
	for _, p := range scanRes.Proposals {
		switch p.Kind {
		case distillKindMemory:
			memID = p.ID
		case distillKindHarnessBead:
			beadID = p.ID
		case distillKindVerifierAllow:
			allowID = p.ID
		}
	}
	if memID == "" || beadID == "" || allowID == "" {
		t.Fatalf("missing proposal kinds: mem=%q bead=%q allow=%q", memID, beadID, allowID)
	}

	// 2. CLI list and show.
	out.Reset()
	if err := distillCmd(cfg, env, []string{"list", "--status", "pending"}, &out); err != nil {
		t.Fatalf("distill list failed: %v", err)
	}
	if !strings.Contains(out.String(), memID) || !strings.Contains(out.String(), allowID) {
		t.Fatalf("list output missing IDs:\n%s", out.String())
	}

	out.Reset()
	if err := distillCmd(cfg, env, []string{"show", allowID[:8]}, &out); err != nil {
		t.Fatalf("distill show prefix failed: %v", err)
	}
	if !strings.Contains(out.String(), "operator-only") || !strings.Contains(out.String(), "cf zones get") {
		t.Fatalf("show output missing C9 details:\n%s", out.String())
	}

	// 3. Class 3 approval by coordinator passes at L4, but FAILS under autonomy-off.
	if err := writeAtomic(autonomyStopPath(), []byte("off\n")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := distillCmd(cfg, env, []string{"approve", memID}, &out); !errors.Is(err, errNotAutonomous) {
		t.Fatalf("expected errNotAutonomous under autonomy-off, got %v", err)
	}
	_ = os.Remove(autonomyStopPath())

	// Also verify global L8 lease does NOT lift Class 3 when standing level is L2.
	lowCfg := cfg
	lowCfg.Autonomy.Level = 2
	lowEnv := env
	lowEnv.cfg = lowCfg
	lowEnv.enforce = func(action string, class int, by string) (string, error) {
		return enforceDistillAutonomy(lowCfg, action, class, by)
	}
	prevLvl := 2
	lvl8 := 8
	if err := saveAutonomy(autonomyState{
		Level: &lvl8,
		Leases: map[string]autonomyLease{
			"": {Level: 8, Until: now.Add(time.Hour), Prev: &prevLvl},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := distillCmd(lowCfg, lowEnv, []string{"approve", memID}, &out); !errors.Is(err, errNotAutonomous) {
		t.Fatalf("global L8 lease must not bypass standing L2 for Class 3 distill approve, got %v", err)
	}
	_ = os.Remove(autonomyStatePath())

	// Now approve memory and harness_bead at standing L4.
	out.Reset()
	if err := distillCmd(cfg, env, []string{"approve", memID}, &out); err != nil {
		t.Fatalf("approve memory failed: %v", err)
	}
	if len(remembered) != 1 || remembered[0][0] != "safe-tests" {
		t.Fatalf("remembered = %+v", remembered)
	}

	out.Reset()
	if err := distillCmd(cfg, env, []string{"approve", beadID}, &out); err != nil {
		t.Fatalf("approve harness_bead failed: %v", err)
	}
	if len(createdBeads) != 1 || !strings.Contains(createdBeads[0].Description, "## Acceptance") {
		t.Fatalf("createdBeads = %+v", createdBeads)
	}

	// 4. Class 9 / operator-only enforcement on verifier_allow:
	// Worker, coordinator, and inbox-runner MUST ALL be refused even with global L7/L8.
	for _, actor := range []string{"", "coordinator", "worker", "inbox-runner"} {
		args := []string{"approve", allowID, "--apply-config"}
		if actor != "" {
			args = append(args, "--by", actor)
		}
		out.Reset()
		err := distillCmd(cfg, env, args, &out)
		if !errors.Is(err, errNotAutonomous) {
			t.Fatalf("verifier_allow by %q must fail with errNotAutonomous, got %v", actor, err)
		}
	}

	// Operator without --apply-config prints snippet and marks approved without modifying config.toml.
	out.Reset()
	if err := distillCmd(cfg, env, []string{"approve", allowID, "--by", "alice"}, &out); err != nil {
		t.Fatalf("operator snippet approve failed: %v", err)
	}
	if !strings.Contains(out.String(), `allow_commands = ["cf zones get"]`) {
		t.Fatalf("expected TOML snippet in output:\n%s", out.String())
	}
	rawCfg, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(rawCfg), "cf zones get") {
		t.Fatal("config.toml must not be modified without --apply-config")
	}

	// Operator with --apply-config upgrades approved -> applied, updates config.toml safely.
	out.Reset()
	if err := distillCmd(cfg, env, []string{"approve", allowID, "--by", "alice", "--apply-config"}, &out); err != nil {
		t.Fatalf("operator --apply-config failed: %v", err)
	}
	updatedRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	updatedStr := string(updatedRaw)
	if !strings.Contains(updatedStr, "# Top comment preserved") || !strings.Contains(updatedStr, "# Keep this comment inside verifier") {
		t.Fatalf("comments lost when updating config.toml:\n%s", updatedStr)
	}
	reloaded, err := loadConfig()
	if err != nil {
		t.Fatalf("updated config.toml failed reload: %v\n%s", err, updatedStr)
	}
	if !slices.Equal(reloaded.Verifier.AllowCommands, []string{"dig", "cf zones get"}) {
		t.Fatalf("reloaded allow_commands = %v, want [dig, cf zones get]", reloaded.Verifier.AllowCommands)
	}
	fi, _ := os.Stat(cfgPath)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("config.toml perm changed to %o, want 0600", fi.Mode().Perm())
	}

	// Re-approving an already-applied proposal fails cleanly.
	out.Reset()
	if err := distillCmd(cfg, env, []string{"approve", allowID, "--by", "alice", "--apply-config"}, &out); err == nil {
		t.Fatal("expected error re-approving already applied proposal")
	}

	// List --status applied shows all 3 applied proposals.
	out.Reset()
	if err := distillCmd(cfg, env, []string{"list", "--status", "applied", "--json"}, &out); err != nil {
		t.Fatalf("list applied failed: %v", err)
	}
	var appliedList []DistillProposal
	if err := json.Unmarshal(out.Bytes(), &appliedList); err != nil || len(appliedList) != 3 {
		t.Fatalf("applied list = %d (err=%v)", len(appliedList), err)
	}
}

func TestApplyVerifierAllowConfigFailClosed(t *testing.T) {
	_, cfgDir := setupDistillTestDirs(t)

	cases := []struct {
		name string
		toml string
		cmd  string
		want string
	}{
		{
			name: "strict mode refused",
			toml: "repo = \"/tmp/r\"\n\n[verifier]\nbackend = \"agy\"\nmode = \"strict\"\n",
			cmd:  "cf zones get",
			want: `mode = "live-readonly"`,
		},
		{
			name: "pi backend refused",
			toml: "repo = \"/tmp/r\"\n\n[verifier]\nbackend = \"pi\"\n",
			cmd:  "cf zones get",
			want: "filesystem-only",
		},
		{
			name: "unsafe command refused",
			toml: "repo = \"/tmp/r\"\n\n[verifier]\nbackend = \"agy\"\nmode = \"live-readonly\"\n",
			cmd:  "rm -rf /",
			want: "forbidden",
		},
		{
			name: "dotted key conflict refused",
			toml: "repo = \"/tmp/r\"\nverifier.mode = \"live-readonly\"\n",
			cmd:  "cf zones get",
			want: "conflicting top-level verifier key",
		},
		{
			name: "dotted allow_commands conflict refused",
			toml: "repo = \"/tmp/r\"\nverifier.mode = \"live-readonly\"\nverifier.allow_commands = [\"dig\"]\n",
			cmd:  "cf zones get",
			want: "conflicting top-level verifier key",
		},
		{
			name: "inline verifier table refused",
			toml: "repo = \"/tmp/r\"\nverifier = { mode = \"live-readonly\" }\n",
			cmd:  "cf zones get",
			want: "conflicting top-level verifier key",
		},
		{
			name: "invalid existing toml refused",
			toml: "repo = \"/tmp/r\"\n[verifier\nmode = \"live-readonly\"\n",
			cmd:  "cf zones get",
			want: "existing config.toml failed to parse",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(cfgDir, tc.name+".toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := applyVerifierAllowConfig(p, tc.cmd)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want containing %q", err, tc.want)
			}
			after, _ := os.ReadFile(p)
			if string(after) != tc.toml {
				t.Fatalf("config.toml was mutated on failure:\n%s", string(after))
			}
		})
	}
}

func TestDigestSurfacesPendingDistillProposals(t *testing.T) {
	setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC)

	proposals := make([]DistillProposal, 0, 6)
	for i := range 6 {
		proposals = append(proposals, DistillProposal{
			ID:          distillProposalID(distillKindMemory, "k-"+string(rune('a'+i))),
			Kind:        distillKindMemory,
			Status:      distillStatusPending,
			Class:       3,
			Signal:      "lesson",
			Summary:     "Proposal item " + string(rune('A'+i)),
			Occurrences: 6 - i,
			LastSeen:    now.Add(-time.Duration(i) * time.Hour),
			SourceBeads: []string{"task-1"},
		})
	}

	in := digestInputs{
		cfg:            defaultConfig(),
		open:           []Bead{},
		agents:         map[string]Agent{},
		prs:            map[string]DigestPR{},
		branch:         map[string]string{},
		distillPending: proposals,
	}

	d, _ := buildDigestFor(in, digestState{}, defaultConfig(), now)
	if len(d.DistillPending) != 6 {
		t.Fatalf("DistillPending = %d, want 6", len(d.DistillPending))
	}
	if !strings.Contains(d.headline(), "6 proposal(s)") {
		t.Fatalf("headline missing proposal count: %q", d.headline())
	}

	md := renderDigest(d)
	if !strings.Contains(md, "## Pending distill proposals (6)") || !strings.Contains(md, "and 1 more; `quartermaster distill list`") {
		t.Fatalf("rendered digest missing proposals section or overflow line:\n%s", md)
	}

	rawJSON, err := renderDigestJSON(d)
	if err != nil {
		t.Fatal(err)
	}
	var parsed digestJSON
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Summary.DistillPending != 6 || len(parsed.DistillProposals) != 6 {
		t.Fatalf("JSON digest missing proposals: summary=%d len=%d", parsed.Summary.DistillPending, len(parsed.DistillProposals))
	}

	_, body := d.summary(3)
	if !strings.Contains(body, "Distill proposals (6):") || !strings.Contains(body, "…and 3 more") {
		t.Fatalf("digest summary missing proposals:\n%s", body)
	}

	// Disabled [distill] omits proposals from digest.
	off := false
	disabledCfg := defaultConfig()
	disabledCfg.Distill.Enabled = &off
	dOff, _ := buildDigestFor(in, digestState{}, disabledCfg, now)
	if len(dOff.DistillPending) != 0 || strings.Contains(renderDigest(dOff), "Pending distill proposals") {
		t.Fatalf("disabled distill should not surface proposals in digest")
	}
}

func TestTapInboxDistillApproveDismissAndGuards(t *testing.T) {
	_, cfgDir := setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)

	cfgPath := filepath.Join(cfgDir, "config.toml")
	cfgTOML := strings.Join([]string{
		`repo = "/tmp/example"`,
		`operator = "alice"`,
		"",
		"[verifier]",
		`backend = "agy"`,
		`mode = "live-readonly"`,
		`allow_commands = ["dig"]`,
		"",
		"[tap]",
		"enabled = true",
		`devices = ["iphone181", "ipad"]`,
		"",
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	// Seed 3 pending proposals: memory, verifier_allow, harness_bead.
	memProp := DistillProposal{
		ID:            distillProposalID(distillKindMemory, "lesson:run-race"),
		Kind:          distillKindMemory,
		Status:        distillStatusPending,
		Class:         3,
		Signal:        "lesson",
		NormalizedKey: "lesson:run-race",
		Summary:       "Remember lesson: always run -race",
		Occurrences:   1,
		FirstSeen:     now.Add(-time.Hour),
		LastSeen:      now.Add(-time.Hour),
		SourceBeads:   []string{"task-1"},
		Evidence:      []string{"task-1: always run -race"},
		Action:        DistillAction{MemoryKey: "lesson-run-race", MemoryValue: "always run -race"},
	}
	allowProp := DistillProposal{
		ID:            distillProposalID(distillKindVerifierAllow, "verifier-allow:cf zones get"),
		Kind:          distillKindVerifierAllow,
		Status:        distillStatusPending,
		Class:         9,
		Signal:        "verifier_policy",
		NormalizedKey: "verifier-allow:cf zones get",
		Summary:       `Allow read-only verifier command "cf zones get" under [verifier] allow_commands`,
		Occurrences:   2,
		FirstSeen:     now.Add(-2 * time.Hour),
		LastSeen:      now.Add(-30 * time.Minute),
		SourceBeads:   []string{"task-2", "task-3"},
		Evidence:      []string{"task-2: [policy-blocked: command(cf zones get)]"},
		Action:        DistillAction{AllowCommand: "cf zones get"},
	}
	dismissProp := DistillProposal{
		ID:            distillProposalID(distillKindHarnessBead, "breaker:flaky-net"),
		Kind:          distillKindHarnessBead,
		Status:        distillStatusPending,
		Class:         3,
		Signal:        "breaker",
		NormalizedKey: "breaker:flaky-net",
		Summary:       "Prevent circuit-breaker loop: flaky-net",
		Occurrences:   1,
		FirstSeen:     now.Add(-2 * time.Hour),
		LastSeen:      now.Add(-2 * time.Hour),
		SourceBeads:   []string{"task-4"},
		Action:        DistillAction{BeadTitle: "Fix flaky-net", BeadType: "bug", BeadPriority: 2, BeadDescription: "Fix\n\n## Acceptance\n- Stable"},
	}
	if err := saveDistillStore(DistillStore{Version: 1, Proposals: []DistillProposal{memProp, allowProp, dismissProp}}); err != nil {
		t.Fatal(err)
	}

	var remembered []string
	dEnv := distillEnv{
		cfg:        cfg,
		now:        func() time.Time { return now },
		configPath: func() string { return cfgPath },
		remember: func(key, value string) error {
			remembered = append(remembered, key+"="+value)
			return nil
		},
		journal: appendJournal,
	}

	ienv := &tapInboxEnv{
		active:     func() ([]Bead, error) { return nil, nil },
		agents:     func() ([]Agent, error) { return nil, nil },
		loadState:  func() TickerState { return TickerState{} },
		loadSnooze: func() SnoozeState { return SnoozeState{} },
		distill:    &dEnv,
	}
	s := newTestInboxServer(t, cfg, promptEnv{cfg: cfg}, ienv, "iphone181")
	s.now = func() time.Time { return now }

	// 1. Auth guard: non-tailnet IP and disallowed device are refused (403) and journaled.
	nonTailnet := inboxRequest(s, http.MethodGet, "/inbox/distill/"+allowProp.ID+"/approve", "", "192.168.1.50:5555")
	if nonTailnet.Code != http.StatusForbidden {
		t.Fatalf("non-tailnet GET = %d, want 403", nonTailnet.Code)
	}
	s.whois = func(string) (tapIdentity, error) { return tapIdentity{Device: "stranger-phone"}, nil }
	disallowed := inboxRequest(s, http.MethodGet, "/inbox/distill/"+allowProp.ID+"/approve", "", tapPhoneAddr)
	if disallowed.Code != http.StatusForbidden {
		t.Fatalf("disallowed device GET = %d, want 403", disallowed.Code)
	}
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "alice@example.com"}, nil
	}

	// 2. /inbox.json and /inbox HTML render all 3 pending proposals and NEVER leak tap secret.
	jsonRec := inboxRequest(s, http.MethodGet, "/inbox.json", "", tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /inbox.json = %d %q", jsonRec.Code, jsonRec.Body.String())
	}
	rawJSON := jsonRec.Body.String()
	for _, secretEnc := range []string{
		hex.EncodeToString(s.secret),
		base64.StdEncoding.EncodeToString(s.secret),
		base64.RawURLEncoding.EncodeToString(s.secret),
	} {
		if strings.Contains(rawJSON, secretEnc) {
			t.Fatal("/inbox.json leaked tap secret")
		}
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("parse /inbox.json: %v", err)
	}
	if snap.Counts.Proposals != 3 || len(snap.Proposals) != 3 {
		t.Fatalf("inbox proposals = %d (count=%d), want 3", len(snap.Proposals), snap.Counts.Proposals)
	}
	// Listed, with their review links, but not in the decision queue unless
	// [distill] decisions asks for that.
	isProposal := func(a CatchupAction) bool { return a.Kind == "proposal" }
	if snap.Catchup == nil || slices.ContainsFunc(snap.Catchup.Actions, isProposal) {
		t.Fatalf("proposals are in the decision queue by default: %+v", snap.Catchup)
	}
	defaultQueue := len(snap.Catchup.Actions)
	// [distill] decisions puts them back, through the same snapshot build.
	s.fullCfg.Distill.Decisions = true
	s.invalidateInboxCache()
	var queued inboxSnapshot
	if rec := inboxRequest(s, http.MethodGet, "/inbox.json", "", tapPhoneAddr); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &queued) != nil || queued.Catchup == nil {
		t.Fatalf("GET /inbox.json with [distill] decisions = %d %q", rec.Code, rec.Body.String())
	}
	inQueue := 0
	for _, a := range queued.Catchup.Actions {
		if isProposal(a) {
			inQueue++
		}
	}
	if inQueue != 3 || len(queued.Catchup.Actions) != defaultQueue+3 || !strings.Contains(queued.Catchup.Headline, strconv.Itoa(defaultQueue+3)+" need you") {
		t.Fatalf("queue with [distill] decisions: %d proposal(s) of %d action(s), headline %q", inQueue, len(queued.Catchup.Actions), queued.Catchup.Headline)
	}
	s.fullCfg.Distill.Decisions = false
	s.invalidateInboxCache()
	if !strings.Contains(rawJSON, allowProp.ID) {
		t.Fatalf("/inbox.json missing proposal %s", allowProp.ID)
	}

	// 3. GET confirm page for verifier_allow NEVER mutates config.toml or proposal status.
	getAllow := inboxRequest(s, http.MethodGet, "/inbox/distill/"+allowProp.ID+"/approve", "", tapPhoneAddr)
	if getAllow.Code != http.StatusOK || !strings.Contains(getAllow.Body.String(), "Class 9") {
		t.Fatalf("GET confirm verifier_allow = %d\n%s", getAllow.Code, getAllow.Body.String())
	}
	rawAfterGet, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(rawAfterGet), "cf zones get") {
		t.Fatal("GET confirm mutated config.toml!")
	}
	allowTok := extractHiddenToken(t, getAllow.Body.String())

	// 4. Token guards before valid POST:
	// - Tampered signature -> 400
	badSig := inboxRequest(s, http.MethodPost, "/inbox/distill/"+allowProp.ID+"/approve", url.Values{"token": {allowTok + "x"}}.Encode(), tapPhoneAddr)
	if badSig.Code != http.StatusBadRequest {
		t.Fatalf("tampered signature = %d, want 400", badSig.Code)
	}
	// - Wrong action (approve token posted to dismiss) -> 400
	wrongAct := inboxRequest(s, http.MethodPost, "/inbox/distill/"+allowProp.ID+"/dismiss", url.Values{"token": {allowTok}}.Encode(), tapPhoneAddr)
	if wrongAct.Code != http.StatusBadRequest {
		t.Fatalf("wrong action = %d, want 400", wrongAct.Code)
	}
	// - Wrong Tailscale device -> 403 (even though ipad is in [tap] devices!)
	s.whois = func(string) (tapIdentity, error) { return tapIdentity{Device: "ipad"}, nil }
	wrongDev := inboxRequest(s, http.MethodPost, "/inbox/distill/"+allowProp.ID+"/approve", url.Values{"token": {allowTok}}.Encode(), tapPhoneAddr)
	if wrongDev.Code != http.StatusForbidden {
		t.Fatalf("wrong device = %d, want 403", wrongDev.Code)
	}
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "alice@example.com"}, nil
	}
	// - Expired token -> 410 Gone
	s.now = func() time.Time { return now.Add(tapTTL + time.Second) }
	expired := inboxRequest(s, http.MethodPost, "/inbox/distill/"+allowProp.ID+"/approve", url.Values{"token": {allowTok}}.Encode(), tapPhoneAddr)
	if expired.Code != http.StatusGone {
		t.Fatalf("expired token = %d, want 410", expired.Code)
	}
	s.now = func() time.Time { return now }

	// 5. Valid POST approves verifier_allow as operator ("alice"), updates config.toml,
	//    and journals device + exact command added.
	postAllow := inboxRequest(s, http.MethodPost, "/inbox/distill/"+allowProp.ID+"/approve", url.Values{"token": {allowTok}}.Encode(), tapPhoneAddr)
	if postAllow.Code != http.StatusOK {
		t.Fatalf("POST approve verifier_allow = %d\n%s", postAllow.Code, postAllow.Body.String())
	}
	reloaded, err := loadConfig()
	if err != nil {
		t.Fatalf("reload config after tap: %v", err)
	}
	if !slices.Equal(reloaded.Verifier.AllowCommands, []string{"dig", "cf zones get"}) {
		t.Fatalf("allow_commands after tap = %v", reloaded.Verifier.AllowCommands)
	}

	// Verify audit journal contains operator, device, Class 9, and exact command.
	recs, err := readJournal(now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	foundAudit := false
	foundRefusal := false
	for _, r := range recs {
		if r.Kind == journalDistill && r.Class == 9 && r.Pass &&
			strings.Contains(r.Text, "by alice") &&
			strings.Contains(r.Text, "tap (device iphone181)") &&
			strings.Contains(r.Text, "cf zones get") {
			foundAudit = true
		}
		if r.Kind == journalTap && strings.Contains(r.Text, "TAP REFUSED:") {
			foundRefusal = true
		}
	}
	if !foundAudit {
		t.Fatalf("missing Class 9 tap audit journal entry with operator+device+command: %+v", recs)
	}
	if !foundRefusal {
		t.Fatalf("missing TAP REFUSED journal entry: %+v", recs)
	}

	// 6. Replay of spent nonce -> 409 Conflict.
	replay := inboxRequest(s, http.MethodPost, "/inbox/distill/"+allowProp.ID+"/approve", url.Values{"token": {allowTok}}.Encode(), tapPhoneAddr)
	if replay.Code != http.StatusConflict {
		t.Fatalf("replayed nonce = %d, want 409", replay.Code)
	}

	// 7. Approve memory proposal through GET -> POST.
	getMem := inboxRequest(s, http.MethodGet, "/inbox/distill/"+memProp.ID+"/approve", "", tapPhoneAddr)
	if getMem.Code != http.StatusOK {
		t.Fatalf("GET memory confirm = %d", getMem.Code)
	}
	memTok := extractHiddenToken(t, getMem.Body.String())
	postMem := inboxRequest(s, http.MethodPost, "/inbox/distill/"+memProp.ID+"/approve", url.Values{"token": {memTok}}.Encode(), tapPhoneAddr)
	if postMem.Code != http.StatusOK || len(remembered) != 1 || remembered[0] != "lesson-run-race=always run -race" {
		t.Fatalf("POST approve memory = %d remembered=%v", postMem.Code, remembered)
	}

	// 8. Dismiss proposal through GET -> POST (first test overlong reason doesn't spend nonce).
	getDis := inboxRequest(s, http.MethodGet, "/inbox/distill/"+dismissProp.ID+"/dismiss", "", tapPhoneAddr)
	if getDis.Code != http.StatusOK {
		t.Fatalf("GET dismiss confirm = %d", getDis.Code)
	}
	disTok := extractHiddenToken(t, getDis.Body.String())

	tooLong := inboxRequest(s, http.MethodPost, "/inbox/distill/"+dismissProp.ID+"/dismiss", url.Values{
		"token":  {disTok},
		"reason": {strings.Repeat("x", distillMaxReasonRunes+5)},
	}.Encode(), tapPhoneAddr)
	if tooLong.Code != http.StatusBadRequest {
		t.Fatalf("overlong dismiss reason = %d, want 400", tooLong.Code)
	}
	// Same nonce still works because validation ran before consuming nonce!
	postDis := inboxRequest(s, http.MethodPost, "/inbox/distill/"+dismissProp.ID+"/dismiss", url.Values{
		"token":  {disTok},
		"reason": {"not worth tracking"},
	}.Encode(), tapPhoneAddr)
	if postDis.Code != http.StatusOK {
		t.Fatalf("POST dismiss = %d\n%s", postDis.Code, postDis.Body.String())
	}

	// 9. After all 3 handled, /inbox.json has 0 pending proposals.
	afterJSON := inboxRequest(s, http.MethodGet, "/inbox.json", "", tapPhoneAddr)
	var afterSnap inboxSnapshot
	if err := json.Unmarshal(afterJSON.Body.Bytes(), &afterSnap); err != nil {
		t.Fatal(err)
	}
	if afterSnap.Counts.Proposals != 0 || len(afterSnap.Proposals) != 0 {
		t.Fatalf("expected 0 pending proposals after handling all, got %+v", afterSnap.Proposals)
	}
}

func TestTapInboxDistillTOCTOUGuardOnModeChange(t *testing.T) {
	_, cfgDir := setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 19, 0, 0, 0, time.UTC)

	cfgPath := filepath.Join(cfgDir, "config.toml")
	strictTOML := "repo = \"/tmp/r\"\noperator = \"alice\"\n[verifier]\nbackend = \"agy\"\nmode = \"strict\"\n[tap]\nenabled = true\ndevices = [\"iphone181\"]\n"
	liveTOML := "repo = \"/tmp/r\"\noperator = \"alice\"\n[verifier]\nbackend = \"agy\"\nmode = \"live-readonly\"\n[tap]\nenabled = true\ndevices = [\"iphone181\"]\n"
	if err := os.WriteFile(cfgPath, []byte(strictTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}

	allowProp := DistillProposal{
		ID:            distillProposalID(distillKindVerifierAllow, "verifier-allow:cf zones get"),
		Kind:          distillKindVerifierAllow,
		Status:        distillStatusPending,
		Class:         9,
		Signal:        "verifier_policy",
		NormalizedKey: "verifier-allow:cf zones get",
		Summary:       `Allow "cf zones get"`,
		Occurrences:   2,
		FirstSeen:     now,
		LastSeen:      now,
		Action:        DistillAction{AllowCommand: "cf zones get"},
	}
	if err := saveDistillStore(DistillStore{Version: 1, Proposals: []DistillProposal{allowProp}}); err != nil {
		t.Fatal(err)
	}

	dEnv := distillEnv{
		cfg:        cfg,
		now:        func() time.Time { return now },
		configPath: func() string { return cfgPath },
		journal:    appendJournal,
	}
	s := newTestInboxServer(t, cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:     func() ([]Bead, error) { return nil, nil },
		agents:     func() ([]Agent, error) { return nil, nil },
		loadState:  func() TickerState { return TickerState{} },
		loadSnooze: func() SnoozeState { return SnoozeState{} },
		distill:    &dEnv,
	}, "iphone181")
	s.now = func() time.Time { return now }

	// GET rendered under strict mode (snippet-only confirm button).
	getRec := inboxRequest(s, http.MethodGet, "/inbox/distill/"+allowProp.ID+"/approve", "", tapPhoneAddr)
	if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), "Snippet-only approval") {
		t.Fatalf("expected snippet-only notice in strict mode: code=%d\n%s", getRec.Code, getRec.Body.String())
	}
	tok := extractHiddenToken(t, getRec.Body.String())

	// Flip config.toml to live-readonly between GET and POST -> POST MUST refuse 409 Conflict!
	if err := os.WriteFile(cfgPath, []byte(liveTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	postRec := inboxRequest(s, http.MethodPost, "/inbox/distill/"+allowProp.ID+"/approve", url.Values{"token": {tok}}.Encode(), tapPhoneAddr)
	if postRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on mode TOCTOU change, got %d\n%s", postRec.Code, postRec.Body.String())
	}
	afterRaw, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(afterRaw), "cf zones get") {
		t.Fatal("TOCTOU-rejected POST must not modify config.toml")
	}
}

func TestCanonicalVerifierAllowCandidate(t *testing.T) {
	good := []struct {
		raw  string
		want string
	}{
		{"cf zones get", "cf zones get"},
		{"cf zones get zone-abcdef123", "cf zones get"},
		{"kubectl logs", "kubectl logs"},
		{"kubectl logs my-pod-7f9b8c", "kubectl logs"},
		{"kubectl -n app logs my-pod-7f9b8c", "kubectl -n app logs"},
		{"dig example.com", "dig"},
		{"aws --profile viewer ec2 describe-instances", "aws --profile viewer ec2 describe-instances"},
		{"aws --profile viewer ec2 describe-instances --instance-ids i-12345", "aws --profile viewer ec2 describe-instances"},
		{"aws --profile viewer ec2 describe-instances --instance-ids=i-12345", "aws --profile viewer ec2 describe-instances"},
		{"aws --profile=viewer ec2 describe-instances --instance-ids=i-12345", "aws --profile=viewer ec2 describe-instances"},
		{"aws --profile viewer * describe-*", "aws --profile viewer * describe-*"},
		{"helm status my-release", "helm status"},
	}
	for _, tc := range good {
		got, ok := canonicalVerifierAllowCandidate(tc.raw)
		if !ok || got != tc.want {
			t.Errorf("canonicalVerifierAllowCandidate(%q) = (%q, %v), want (%q, true)", tc.raw, got, ok, tc.want)
		}
	}

	bad := []string{
		"",
		"rm -rf /tmp/x",
		"bash -c whoami",
		"curl https://example.com",
		"gh api repos/org/repo",
		"aws secretsmanager get-secret-value --secret-id prod/db",
		"kubectl get secret db-creds -o yaml",
		"pulumi stack ls --show-secrets",
		"cf zones delete --id 123",
		"cf zones get; rm -rf /",
		"cf --token ghp_1234567890abcdef123456 zones get",
		"aws --profile viewer s3 cp s3://a s3://b",
	}
	for _, raw := range bad {
		if got, ok := canonicalVerifierAllowCandidate(raw); ok {
			t.Errorf("unsafe command %q was accepted as %q", raw, got)
		}
	}
}

func TestDistillEscalationsFallbackAndDisabledGuards(t *testing.T) {
	setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)
	since := now.AddDate(0, 0, -7)

	// Verify fallback journalVerify + non-command policy barrier + stall/review/schedule escalations.
	env := distillEnv{
		cfg: defaultConfig(),
		now: func() time.Time { return now },
		readJournal: func(time.Time) ([]journalRecord, error) {
			return []journalRecord{
				{At: now.Add(-4 * time.Hour), Kind: journalVerify, Bead: "task-v1", Class: -1, Pass: false, Text: "✗ [policy-blocked: sandbox network] live endpoint — no network"},
				{At: now.Add(-3 * time.Hour), Kind: journalVerifyUnverifiable, Bead: "task-v2", Class: -1, Pass: false, Text: "✗ [policy-blocked: sandbox network] live endpoint — no network"},
				{At: now.Add(-3 * time.Hour), Kind: journalVerifyInfra, Bead: "task-v3", Class: -1, Pass: false, Text: "claude infra (✗ [policy-blocked: sandbox network] never a signal)"},
				{At: now.Add(-3 * time.Hour), Kind: journalStallRetry, Bead: "task-s1", Class: -1, Action: "exhausted", Pass: false, Text: "stall retries exhausted"},
				{At: now.Add(-2 * time.Hour), Kind: journalStallRetry, Bead: "task-s2", Class: -1, Action: "retry_failed", Pass: false, Text: "nudge failed"},
				{At: now.Add(-2 * time.Hour), Kind: journalReview, Bead: "task-r1", Class: 3, Action: "escalated", Pass: false, Text: "hit max_rounds"},
				{At: now.Add(-1 * time.Hour), Kind: journalReview, Bead: "task-r2", Class: 3, Action: "escalated", Pass: false, Text: "hit max_rounds"},
				{At: now.Add(-1 * time.Hour), Kind: journalSchedule, Bead: "task-sc1", Class: 3, Action: "autonomy_denied", Pass: false, Text: "schedule nightly denied"},
				{At: now.Add(-30 * time.Minute), Kind: journalSchedule, Bead: "task-sc2", Class: 3, Action: "autonomy_denied", Pass: false, Text: "schedule nightly denied"},
			}, nil
		},
	}
	res, err := distillScan(env, since, 2)
	if err != nil {
		t.Fatalf("distillScan failed: %v", err)
	}
	if res.New != 4 {
		t.Fatalf("expected 4 harness_bead proposals (policy barrier + 3 escalation types), got %d: %+v", res.New, res.Proposals)
	}
	for _, p := range res.Proposals {
		if p.Kind != distillKindHarnessBead || p.Occurrences != 2 || !strings.Contains(p.Action.BeadDescription, "## Acceptance") {
			t.Errorf("unexpected proposal: %+v", p)
		}
	}

	// CLI error paths.
	var out bytes.Buffer
	if err := distillCmd(defaultConfig(), env, []string{"scan", "--min-occurrences", "0"}, &out); err == nil {
		t.Error("expected error for --min-occurrences 0")
	}
	if err := distillCmd(defaultConfig(), env, []string{"list", "--status", "bogus"}, &out); err == nil {
		t.Error("expected error for invalid --status")
	}
	if err := distillCmd(defaultConfig(), env, []string{"approve", res.Proposals[0].ID, "--apply-config"}, &out); err == nil {
		t.Error("expected error for --apply-config on harness_bead")
	}

	// Disabled [distill] refuses CLI scan and Tailnet /inbox/distill/ routes.
	off := false
	offCfg := defaultConfig()
	offCfg.Distill.Enabled = &off
	offCfg.Tap.Enabled = true
	offCfg.Tap.Devices = []string{"iphone181"}
	offEnv := env
	offEnv.cfg = offCfg
	if _, err := distillScan(offEnv, since, 2); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected disabled error on scan, got %v", err)
	}
	s := newTestInboxServer(t, offCfg, promptEnv{cfg: offCfg}, &tapInboxEnv{
		active:     func() ([]Bead, error) { return nil, nil },
		agents:     func() ([]Agent, error) { return nil, nil },
		loadState:  func() TickerState { return TickerState{} },
		loadSnooze: func() SnoozeState { return SnoozeState{} },
		distill:    &offEnv,
	}, "iphone181")
	rec := inboxRequest(s, http.MethodGet, "/inbox/distill/"+res.Proposals[0].ID+"/approve", "", tapPhoneAddr)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disabled /inbox/distill GET = %d, want 403", rec.Code)
	}
	jsonRec := inboxRequest(s, http.MethodGet, "/inbox.json", "", tapPhoneAddr)
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Counts.Proposals != 0 || len(snap.Proposals) != 0 {
		t.Fatalf("disabled [distill] should omit proposals from /inbox.json, got %+v", snap.Proposals)
	}

	// Invalid path and HTTP method on enabled server.
	onCfg := defaultConfig()
	onCfg.Tap.Enabled = true
	onCfg.Tap.Devices = []string{"iphone181"}
	sOn := newTestInboxServer(t, onCfg, promptEnv{cfg: onCfg}, &tapInboxEnv{
		active:     func() ([]Bead, error) { return nil, nil },
		agents:     func() ([]Agent, error) { return nil, nil },
		loadState:  func() TickerState { return TickerState{} },
		loadSnooze: func() SnoozeState { return SnoozeState{} },
		distill:    &env,
	}, "iphone181")
	if r := inboxRequest(sOn, http.MethodGet, "/inbox/distill/bad-id/approve", "", tapPhoneAddr); r.Code != http.StatusNotFound {
		t.Fatalf("invalid proposal id = %d, want 404", r.Code)
	}
	if r := inboxRequest(sOn, http.MethodDelete, "/inbox/distill/"+res.Proposals[0].ID+"/approve", "", tapPhoneAddr); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE method = %d, want 405", r.Code)
	}
}

func TestDistillCIRerunRealJournalGrouping(t *testing.T) {
	setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC)
	since := now.AddDate(0, 0, -7)

	env := distillEnv{
		cfg: defaultConfig(),
		now: func() time.Time { return now },
		readJournal: func(time.Time) ([]journalRecord, error) {
			return []journalRecord{
				// Real cirerun.go rerun 1/2 + 2/2 + exhausted for unit-tests across 2 distinct beads -> MUST group into 1 proposal (3x, 2 beads).
				{
					At:     now.Add(-4 * time.Hour),
					Kind:   journalCIRerun,
					Bead:   "task-ci-1",
					Class:  3,
					Action: "rerun",
					Pass:   true,
					Text:   "AUTO: [ticker L5 C3] reran failed CI jobs for PR #42 at abcdef123456 (1/2, run 5001) — matched transient CI flake: unit-tests (spot preempted)",
				},
				{
					At:     now.Add(-3 * time.Hour),
					Kind:   journalCIRerun,
					Bead:   "task-ci-1",
					Class:  3,
					Action: "rerun",
					Pass:   true,
					Text:   "AUTO: [ticker L5 C3] reran failed CI jobs for PR #42 at abcdef123456 (2/2, runs 5001, 5002) — matched transient CI flake: unit-tests (exit code 137)",
				},
				{
					At:     now.Add(-2 * time.Hour),
					Kind:   journalCIRerun,
					Bead:   "task-ci-4",
					Class:  3,
					Action: "exhausted",
					Pass:   false,
					Text:   "PR #48 checks failing: unit-tests (CI auto-rerun 2/2 exhausted)",
				},
				// Unrelated job on attempt 1/2 -> MUST NOT collide with unit-tests and stays below cross-bead threshold.
				{
					At:     now.Add(-90 * time.Minute),
					Kind:   journalCIRerun,
					Bead:   "task-ci-2",
					Class:  3,
					Action: "rerun",
					Pass:   true,
					Text:   "AUTO: [ticker L5 C3] reran failed CI jobs for PR #99 at 112233445566 (1/2, run 6001) — matched transient CI flake: integration-tests (lost communication)",
				},
				// Single-bead 3x rerun on one PR only -> MUST be suppressed by cross-bead recurrence filter.
				{
					At:     now.Add(-80 * time.Minute),
					Kind:   journalCIRerun,
					Bead:   "task-ci-single",
					Class:  3,
					Action: "rerun",
					Pass:   true,
					Text:   "AUTO: [ticker L5 C3] reran failed CI jobs for PR #55 at 223344556677 (1/2, run 6101) — matched transient CI flake: single-bead-flake (spot preempted)",
				},
				{
					At:     now.Add(-75 * time.Minute),
					Kind:   journalCIRerun,
					Bead:   "task-ci-single",
					Class:  3,
					Action: "rerun",
					Pass:   true,
					Text:   "AUTO: [ticker L5 C3] reran failed CI jobs for PR #55 at 223344556677 (2/2, runs 6101, 6102) — matched transient CI flake: single-bead-flake (spot preempted)",
				},
				{
					At:     now.Add(-70 * time.Minute),
					Kind:   journalCIRerun,
					Bead:   "task-ci-single",
					Class:  3,
					Action: "exhausted",
					Pass:   false,
					Text:   "PR #55 checks failing: single-bead-flake (CI auto-rerun 2/2 exhausted)",
				},
				// Matrix job with parenthesized platform name across 2 distinct beads: rerun + exhausted MUST group together (2x).
				{
					At:     now.Add(-60 * time.Minute),
					Kind:   journalCIRerun,
					Bead:   "task-ci-3",
					Class:  3,
					Action: "rerun",
					Pass:   true,
					Text:   "AUTO: [ticker L5 C3] reran failed CI jobs for PR #77 at 998877665544 (1/1, run 7001) — matched transient CI flake: test (ubuntu-latest) (spot preempted)",
				},
				{
					At:     now.Add(-45 * time.Minute),
					Kind:   journalCIRerun,
					Bead:   "task-ci-5",
					Class:  3,
					Action: "exhausted",
					Pass:   false,
					Text:   "PR #79 checks failing: test (ubuntu-latest) (CI auto-rerun 1/1 exhausted)",
				},
			}, nil
		},
	}

	res, err := distillScan(env, since, 2)
	if err != nil {
		t.Fatalf("distillScan failed: %v", err)
	}
	if len(res.Proposals) != 2 {
		t.Fatalf("expected exactly 2 checks_failing proposals (unit-tests 3x, test ubuntu-latest 2x), got %d: %+v", len(res.Proposals), res.Proposals)
	}
	byKey := map[string]DistillProposal{}
	for _, p := range res.Proposals {
		byKey[p.NormalizedKey] = p
		if strings.Contains(strings.ToLower(p.Summary), "auto:") || strings.Contains(strings.ToLower(p.Summary), "ticker") {
			t.Errorf("proposal summary leaked AUTO boilerplate: %q", p.Summary)
		}
		if strings.Contains(strings.ToLower(p.NormalizedKey), "integration-tests") || strings.Contains(strings.ToLower(p.NormalizedKey), "single-bead-flake") {
			t.Errorf("single-bead CI rerun should not have surfaced: %+v", p)
		}
	}
	unitProp, ok := byKey["checks-failing:unit-tests"]
	if !ok || unitProp.Occurrences != 3 || !slices.Equal(unitProp.SourceBeads, []string{"task-ci-1", "task-ci-4"}) || !strings.Contains(unitProp.Summary, "unit-tests") {
		t.Fatalf("unit-tests proposal = %+v (found=%v), want 3x across 2 beads", unitProp, ok)
	}
	matrixProp, ok := byKey["checks-failing:test ubuntu-latest"]
	if !ok || matrixProp.Occurrences != 2 || !slices.Equal(matrixProp.SourceBeads, []string{"task-ci-3", "task-ci-5"}) {
		t.Fatalf("matrix job proposal = %+v (found=%v), want 2x across 2 beads", matrixProp, ok)
	}
}

func TestDistillReviewLoopRetainedPassedHeadSHA(t *testing.T) {
	setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 21, 30, 0, 0, time.UTC)
	since := now.AddDate(0, 0, -7)

	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)

	env := distillEnv{
		cfg: defaultConfig(),
		now: func() time.Time { return now },
		listReviewLoops: func() ([]ReviewLoopState, error) {
			return []ReviewLoopState{
				// Case 1: Round 1 passed (PassedHeadSHA retained), follow-up Round 2 got cannot_merge on open bead -> MUST NOT extract.
				{
					Version:       1,
					Bead:          "task-open-regressed",
					State:         reviewStateChanges,
					PassedHeadSHA: sha1,
					LastHeadSHA:   sha2,
					UpdatedAt:     now.Add(-time.Hour),
					Rounds: []ReviewRound{
						{Round: 1, HeadSHA: sha1, Verdict: reviewVerdictCanMerge, VerdictAt: now.Add(-3 * time.Hour)},
						{
							Round:     2,
							HeadSHA:   sha2,
							Verdict:   reviewVerdictCannotMerge,
							VerdictAt: now.Add(-time.Hour),
							Findings:  []ReviewFinding{{File: "regressed.go", Summary: "Unresolved follow-up defect"}},
						},
					},
				},
				// Case 2: Round 1 cannot_merge -> Round 2 can_merge -> Round 3 cannot_merge on open bead.
				// Round 1 WAS resolved by Round 2 (extract); Round 3 is unresolved (MUST NOT extract).
				{
					Version:       1,
					Bead:          "task-open-mixed",
					State:         reviewStateChanges,
					PassedHeadSHA: sha2,
					LastHeadSHA:   sha3,
					UpdatedAt:     now.Add(-30 * time.Minute),
					Rounds: []ReviewRound{
						{
							Round:     1,
							HeadSHA:   sha1,
							Verdict:   reviewVerdictCannotMerge,
							VerdictAt: now.Add(-4 * time.Hour),
							Findings:  []ReviewFinding{{File: "fixed.go", Summary: "Resolved round 1 defect"}},
						},
						{Round: 2, HeadSHA: sha2, Verdict: reviewVerdictCanMerge, VerdictAt: now.Add(-2 * time.Hour)},
						{
							Round:     3,
							HeadSHA:   sha3,
							Verdict:   reviewVerdictCannotMerge,
							VerdictAt: now.Add(-30 * time.Minute),
							Findings:  []ReviewFinding{{File: "stillopen.go", Summary: "Unresolved round 3 defect"}},
						},
					},
				},
				// Case 3: Closed bead whose final round was cannot_merge (merged/closed) -> extract.
				{
					Version:     1,
					Bead:        "task-closed-override",
					State:       reviewStateChanges,
					LastHeadSHA: sha1,
					UpdatedAt:   now.Add(-2 * time.Hour),
					Rounds: []ReviewRound{
						{
							Round:     1,
							HeadSHA:   sha1,
							Verdict:   reviewVerdictCannotMerge,
							VerdictAt: now.Add(-2 * time.Hour),
							Findings:  []ReviewFinding{{File: "closed.go", Summary: "Closed bead finding"}},
						},
					},
				},
			}, nil
		},
		listClosed: func(time.Time) ([]Bead, error) {
			return []Bead{
				{ID: "task-closed-override", Status: StatusClosed, ClosedAt: now.Add(-1 * time.Hour)},
			}, nil
		},
	}

	res, err := distillScan(env, since, 2)
	if err != nil {
		t.Fatalf("distillScan failed: %v", err)
	}
	if len(res.Proposals) != 2 {
		t.Fatalf("expected 2 resolved review findings (fixed.go + closed.go), got %d: %+v", len(res.Proposals), res.Proposals)
	}
	for _, p := range res.Proposals {
		if strings.Contains(p.Summary, "regressed.go") || strings.Contains(p.Summary, "stillopen.go") {
			t.Errorf("unresolved cannot_merge finding was falsely extracted despite retained PassedHeadSHA: %+v", p)
		}
	}
}

func TestVerifierAllowConfigEligibleDottedKeyAndAtomicBindingCheck(t *testing.T) {
	_, cfgDir := setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)

	// 1. Dotted verifier.mode = "live-readonly" must report CanApplyCfg=false on GET
	//    so GET confirm matches applyVerifierAllowConfig's fail-closed rejection.
	dottedCfgPath := filepath.Join(cfgDir, "config.toml")
	dottedTOML := "repo = \"/tmp/r\"\noperator = \"alice\"\nverifier.mode = \"live-readonly\"\n[tap]\nenabled = true\ndevices = [\"iphone181\"]\n"
	if err := os.WriteFile(dottedCfgPath, []byte(dottedTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, why := verifierAllowConfigEligible(dottedCfgPath); ok || !strings.Contains(why, "[verifier] table") {
		t.Fatalf("verifierAllowConfigEligible(dotted) = (%v, %q), want (false, table hint)", ok, why)
	}

	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	allowProp := DistillProposal{
		ID:            distillProposalID(distillKindVerifierAllow, "verifier-allow:cf zones get"),
		Kind:          distillKindVerifierAllow,
		Status:        distillStatusPending,
		Class:         9,
		Signal:        "verifier_policy",
		NormalizedKey: "verifier-allow:cf zones get",
		Summary:       `Allow "cf zones get"`,
		Occurrences:   2,
		FirstSeen:     now,
		LastSeen:      now,
		Action:        DistillAction{AllowCommand: "cf zones get"},
	}
	if err := saveDistillStore(DistillStore{Version: 1, Proposals: []DistillProposal{allowProp}}); err != nil {
		t.Fatal(err)
	}

	dEnv := distillEnv{
		cfg:        cfg,
		now:        func() time.Time { return now },
		configPath: func() string { return dottedCfgPath },
		journal:    appendJournal,
	}
	s := newTestInboxServer(t, cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:     func() ([]Bead, error) { return nil, nil },
		agents:     func() ([]Agent, error) { return nil, nil },
		loadState:  func() TickerState { return TickerState{} },
		loadSnooze: func() SnoozeState { return SnoozeState{} },
		distill:    &dEnv,
	}, "iphone181")
	s.now = func() time.Time { return now }

	getRec := inboxRequest(s, http.MethodGet, "/inbox/distill/"+allowProp.ID+"/approve", "", tapPhoneAddr)
	if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), "Snippet-only approval") {
		t.Fatalf("GET confirm with dotted verifier.mode should advertise snippet-only approval: code=%d\n%s", getRec.Code, getRec.Body.String())
	}

	// 2. Atomic binding check inside lockDistill rejects mismatched hash without mutating state.
	if _, err := distillApproveChecked(dEnv, allowProp.ID, "alice", "tap (device iphone181)", false, "deadbeefdeadbeef"); !errors.Is(err, errDistillChanged) {
		t.Fatalf("distillApproveChecked mismatch = %v, want errDistillChanged", err)
	}
	if _, err := distillDismissChecked(dEnv, allowProp.ID, "no", "alice", "tap (device iphone181)", "deadbeefdeadbeef"); !errors.Is(err, errDistillChanged) {
		t.Fatalf("distillDismissChecked mismatch = %v, want errDistillChanged", err)
	}
	// Proposal must still be pending and config.toml untouched.
	st, _, err := loadDistillStore()
	if err != nil || len(st.Proposals) != 1 || st.Proposals[0].Status != distillStatusPending {
		t.Fatalf("proposal mutated despite binding mismatch: %+v (err=%v)", st.Proposals, err)
	}
}

func TestDistillRefusalFiltersExpectedDialVsRetryLoop(t *testing.T) {
	now := time.Date(2026, 11, 30, 22, 30, 0, 0, time.UTC)
	since := now.AddDate(0, 0, -7)

	t.Run("expected cross-bead dial refusals suppressed", func(t *testing.T) {
		setupDistillTestDirs(t)
		env := distillEnv{
			cfg: defaultConfig(),
			now: func() time.Time { return now },
			readJournal: func(time.Time) ([]journalRecord, error) {
				return []journalRecord{
					// Cross-bead C5, C6, C7, C8 above-level refusals (1-2x per bead).
					{At: now.Add(-10 * time.Hour), Kind: journalCheck, Bead: "task-c5-a", Class: 5, Action: "", Pass: false, Text: "not autonomous: a class 5 step is above task-c5-a's level 4; stop for human as usual"},
					{At: now.Add(-9 * time.Hour), Kind: journalCheck, Bead: "task-c5-b", Class: 5, Action: "", Pass: false, Text: "not autonomous: a class 5 step is above task-c5-b's level 4; stop for human as usual"},
					{At: now.Add(-8 * time.Hour), Kind: journalCheck, Bead: "task-c6-a", Class: 6, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 6) is above task-c6-a's level 5; stop for human as usual"},
					{At: now.Add(-7 * time.Hour), Kind: journalCheck, Bead: "task-c6-b", Class: 6, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 6) is above task-c6-b's level 5; stop for human as usual"},
					{At: now.Add(-6 * time.Hour), Kind: journalCheck, Bead: "task-c6-b", Class: 6, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 6) is above task-c6-b's level 5; stop for human as usual"},
					{At: now.Add(-5 * time.Hour), Kind: journalCheck, Bead: "task-c7-a", Class: 7, Action: "apply", Pass: false, Text: "not autonomous: apply (class 7) is above task-c7-a's level 5; stop for human as usual"},
					{At: now.Add(-4 * time.Hour), Kind: journalCheck, Bead: "task-c7-b", Class: 7, Action: "apply", Pass: false, Text: "not autonomous: apply (class 7) is above task-c7-b's level 5; stop for human as usual"},
					{At: now.Add(-3 * time.Hour), Kind: journalCheck, Bead: "task-c8-a", Class: 8, Action: "", Pass: false, Text: "not autonomous: a class 8 step is above task-c8-a's level 5; stop for human as usual"},
					{At: now.Add(-2 * time.Hour), Kind: journalCheck, Bead: "task-c8-b", Class: 8, Action: "", Pass: false, Text: "not autonomous: a class 8 step is above task-c8-b's level 5; stop for human as usual"},
					{At: now.Add(-1 * time.Hour), Kind: journalCheck, Bead: "task-c8-b", Class: 8, Action: "", Pass: false, Text: "not autonomous: a class 8 step is above task-c8-b's level 5; stop for human as usual"},
					// Routine cross-bead budget refusals (1-2x per bead).
					{At: now.Add(-50 * time.Minute), Kind: journalCheck, Bead: "task-b1", Class: 3, Action: "dispatch", Pass: false, Text: "not autonomous: budget: 5 dispatches in the last hour"},
					{At: now.Add(-49 * time.Minute), Kind: journalCheck, Bead: "task-b2", Class: 3, Action: "dispatch", Pass: false, Text: "not autonomous: budget: 5 dispatches in the last hour"},
					// Same bead hitting different action+class pairs (2x each -> none reaches 3x loop).
					{At: now.Add(-40 * time.Minute), Kind: journalCheck, Bead: "task-mix", Class: 7, Action: "apply", Pass: false, Text: "not autonomous: apply (class 7) is above task-mix's level 5"},
					{At: now.Add(-39 * time.Minute), Kind: journalCheck, Bead: "task-mix", Class: 7, Action: "apply", Pass: false, Text: "not autonomous: apply (class 7) is above task-mix's level 5"},
					{At: now.Add(-38 * time.Minute), Kind: journalCheck, Bead: "task-mix", Class: 6, Action: "apply", Pass: false, Text: "not autonomous: apply (class 6) is above task-mix's level 5"},
					{At: now.Add(-37 * time.Minute), Kind: journalCheck, Bead: "task-mix", Class: 6, Action: "apply", Pass: false, Text: "not autonomous: apply (class 6) is above task-mix's level 5"},
					{At: now.Add(-36 * time.Minute), Kind: journalCheck, Bead: "task-mix", Class: 7, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 7) is above task-mix's level 5"},
					{At: now.Add(-35 * time.Minute), Kind: journalCheck, Bead: "task-mix", Class: 7, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 7) is above task-mix's level 5"},
					// Unattributed (empty bead) refusals must never trigger a single-bead loop.
					{At: now.Add(-30 * time.Minute), Kind: journalCheck, Bead: "", Class: 7, Action: "apply", Pass: false, Text: "not autonomous: apply (class 7)"},
					{At: now.Add(-29 * time.Minute), Kind: journalCheck, Bead: "", Class: 7, Action: "apply", Pass: false, Text: "not autonomous: apply (class 7)"},
					{At: now.Add(-28 * time.Minute), Kind: journalCheck, Bead: "", Class: 7, Action: "apply", Pass: false, Text: "not autonomous: apply (class 7)"},
					// One stale out-of-window refusal + 2 in-window refusals -> only 2 in window (< 3).
					{At: since.Add(-time.Hour), Kind: journalCheck, Bead: "task-win", Class: 7, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 7)"},
					{At: now.Add(-20 * time.Minute), Kind: journalCheck, Bead: "task-win", Class: 7, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 7)"},
					{At: now.Add(-19 * time.Minute), Kind: journalCheck, Bead: "task-win", Class: 7, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 7)"},
				}, nil
			},
		}
		for _, minOcc := range []int{1, 2} {
			res, err := distillScan(env, since, minOcc)
			if err != nil {
				t.Fatalf("distillScan(minOcc=%d) failed: %v", minOcc, err)
			}
			if len(res.Proposals) != 0 {
				t.Fatalf("expected 0 refusal proposals at minOcc=%d, got %d: %+v", minOcc, len(res.Proposals), res.Proposals)
			}
		}
	})

	t.Run("same-bead 3x refusal retry loop kept without bystander beads", func(t *testing.T) {
		setupDistillTestDirs(t)
		env := distillEnv{
			cfg: defaultConfig(),
			now: func() time.Time { return now },
			readJournal: func(time.Time) ([]journalRecord, error) {
				return []journalRecord{
					// Looping bead: 3x deploy C7 within scan window.
					{At: now.Add(-30 * time.Minute), Kind: journalCheck, Bead: "task-loop", Class: 7, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 7) is above task-loop's level 5; stop for human as usual"},
					{At: now.Add(-20 * time.Minute), Kind: journalCheck, Bead: "task-loop", Class: 7, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 7) is above task-loop's level 5; stop for human as usual"},
					{At: now.Add(-10 * time.Minute), Kind: journalCheck, Bead: "task-loop", Class: 7, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 7) is above task-loop's level 5; stop for human as usual"},
					// Bystander bead: 1x routine deploy C7 check -> excluded from proposal.
					{At: now.Add(-5 * time.Minute), Kind: journalCheck, Bead: "task-bystander", Class: 7, Action: "deploy", Pass: false, Text: "not autonomous: deploy (class 7) is above task-bystander's level 5; stop for human as usual"},
				}, nil
			},
		}

		// With minOcc=4, 3x on task-loop is below threshold -> suppressed.
		res4, err := distillScan(env, since, 4)
		if err != nil {
			t.Fatalf("distillScan(4) failed: %v", err)
		}
		if len(res4.Proposals) != 0 {
			t.Fatalf("expected 0 proposals when minOcc=4 > 3 loop hits, got %+v", res4.Proposals)
		}

		// With default minOcc=2 (or minOcc=1), 3x same-bead loop surfaces with task-loop only.
		res, err := distillScan(env, since, 2)
		if err != nil {
			t.Fatalf("distillScan(2) failed: %v", err)
		}
		if len(res.Proposals) != 1 {
			t.Fatalf("expected 1 refusal loop proposal, got %d: %+v", len(res.Proposals), res.Proposals)
		}
		p := res.Proposals[0]
		if p.Signal != "refusal" || p.NormalizedKey != "refusal:deploy:c7" || p.Occurrences != 3 || !slices.Equal(p.SourceBeads, []string{"task-loop"}) {
			t.Fatalf("unexpected refusal loop proposal: %+v", p)
		}
	})
}

func TestDistillCrossBeadRecurrenceRequirements(t *testing.T) {
	now := time.Date(2026, 11, 30, 22, 45, 0, 0, time.UTC)
	since := now.AddDate(0, 0, -7)

	t.Run("single-bead round 1+2 verifier and checks_failing suppressed while 1-bead concrete events stay eligible", func(t *testing.T) {
		setupDistillTestDirs(t)
		env := distillEnv{
			cfg: defaultConfig(),
			now: func() time.Time { return now },
			listClosed: func(time.Time) ([]Bead, error) {
				return []Bead{
					{
						ID:       "task-single-vf",
						Status:   StatusClosed,
						ClosedAt: now.Add(-3 * time.Hour),
						Notes: strings.Join([]string{
							"VERIFY: fail [verifier] round 1/2: ✗ pilot bundle verified in storage — missing manifest",
							"VERIFY: fail [verifier] round 2/2, escalated to human. Verifier: ✗ pilot bundle verified in storage — missing manifest",
							"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] live check — blocked",
							"VERIFY: fail [verifier] round 2/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] live check — blocked",
							"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: sandbox network] live endpoint — blocked",
							"VERIFY: fail [verifier] round 2/2 (policy-blocked): ✗ [policy-blocked: sandbox network] live endpoint — blocked",
							"Remember: [single-bead-lesson] Concrete closed-bead lessons stay eligible at 1 bead",
						}, "\n"),
					},
				}, nil
			},
			listReviewLoops: func() ([]ReviewLoopState, error) {
				return []ReviewLoopState{
					{
						Version:   1,
						Bead:      "task-single-rev",
						State:     reviewStateApproved,
						UpdatedAt: now.Add(-2 * time.Hour),
						Rounds: []ReviewRound{
							{
								Round:     1,
								HeadSHA:   strings.Repeat("a", 40),
								Verdict:   reviewVerdictCannotMerge,
								VerdictAt: now.Add(-3 * time.Hour),
								Findings:  []ReviewFinding{{File: "worker.go", Summary: "Missing context timeout on RPC probe"}},
							},
							{
								Round:     2,
								HeadSHA:   strings.Repeat("b", 40),
								Verdict:   reviewVerdictCanMerge,
								VerdictAt: now.Add(-2 * time.Hour),
							},
						},
					},
				}, nil
			},
			readJournal: func(time.Time) ([]journalRecord, error) {
				return []journalRecord{
					// Single-bead checks_failing (CI rerun 1/2 + 2/2 + exhausted) -> suppressed.
					{At: now.Add(-3 * time.Hour), Kind: journalCIRerun, Bead: "task-single-ci", Class: 3, Action: "rerun", Pass: true, Text: "AUTO: [ticker L5 C3] reran failed CI jobs for PR #11 at aabbccddeeff (1/2, run 101) — matched transient CI flake: lint-job (spot preempted)"},
					{At: now.Add(-2 * time.Hour), Kind: journalCIRerun, Bead: "task-single-ci", Class: 3, Action: "exhausted", Pass: false, Text: "PR #11 checks failing: lint-job (CI auto-rerun 2/2 exhausted)"},
					// Single-bead journalAuto checks_failing 2x -> suppressed.
					{At: now.Add(-90 * time.Minute), Kind: journalAuto, Bead: "task-single-auto", Class: 3, Text: "AUTO: [coordinator L5 C3] Triaged checks_failing on PR #15 — flaky cache"},
					{At: now.Add(-80 * time.Minute), Kind: journalAuto, Bead: "task-single-auto", Class: 3, Text: "AUTO: [coordinator L5 C3] Triaged checks_failing on PR #15 — flaky cache"},
					// Single-bead circuit breaker -> eligible at 1 bead!
					{At: now.Add(-1 * time.Hour), Kind: journalBreaker, Bead: "task-single-brk", Class: -1, Text: "3 failed checks in a row"},
				}, nil
			},
		}

		// Even with min_occurrences == 1, cross-bead floor defaults to 2 distinct beads.
		for _, minOcc := range []int{1, 2} {
			setupDistillTestDirs(t)
			res, err := distillScan(env, since, minOcc)
			if err != nil {
				t.Fatalf("distillScan(minOcc=%d) failed: %v", minOcc, err)
			}
			signals := map[string]int{}
			for _, p := range res.Proposals {
				signals[p.Signal]++
			}
			for _, suppressed := range []string{"verifier_fail", "verifier_policy", "checks_failing"} {
				if signals[suppressed] != 0 {
					t.Errorf("minOcc=%d: single-bead %s should be suppressed, got %d (%+v)", minOcc, suppressed, signals[suppressed], res.Proposals)
				}
			}
			for _, kept := range []string{"breaker", "review_loop", "lesson"} {
				if signals[kept] != 1 {
					t.Errorf("minOcc=%d: single-bead %s should remain eligible (want 1, got %d)", minOcc, kept, signals[kept])
				}
			}
		}
	})

	t.Run("cross-bead recurrence emits at 2 beads and honors min_occurrences >= 3", func(t *testing.T) {
		beads := []Bead{
			{
				ID:       "task-x1",
				Status:   StatusClosed,
				ClosedAt: now.Add(-4 * time.Hour),
				Notes: strings.Join([]string{
					"VERIFY: fail [verifier] round 1/2: ✗ the verifier returns a verdict — empty output",
					"VERIFY: fail [verifier] round 2/2: ✗ the verifier returns a verdict — empty output",
					"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] zone check — blocked",
					"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: headless permission auto-deny] live check — blocked",
				}, "\n"),
			},
			{
				ID:       "task-x2",
				Status:   StatusClosed,
				ClosedAt: now.Add(-3 * time.Hour),
				Notes: strings.Join([]string{
					"VERIFY: fail [verifier] round 1/2: ✗ the verifier returns a verdict — empty output",
					"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: command(cf zones get)] zone check — blocked",
					"VERIFY: fail [verifier] round 1/2 (policy-blocked): ✗ [policy-blocked: headless permission auto-deny] live check — blocked",
				}, "\n"),
			},
		}
		journalRecs := []journalRecord{
			{At: now.Add(-2 * time.Hour), Kind: journalCIRerun, Bead: "task-x1", Class: 3, Action: "rerun", Pass: true, Text: "AUTO: [ticker L5 C3] reran failed CI jobs for PR #20 at 1234567890ab (1/2, run 201) — matched transient CI flake: unit-tests (spot preempted)"},
			{At: now.Add(-90 * time.Minute), Kind: journalCIRerun, Bead: "task-x1", Class: 3, Action: "rerun", Pass: true, Text: "AUTO: [ticker L5 C3] reran failed CI jobs for PR #20 at 1234567890ab (2/2, runs 201, 202) — matched transient CI flake: unit-tests (spot preempted)"},
			{At: now.Add(-60 * time.Minute), Kind: journalCIRerun, Bead: "task-x2", Class: 3, Action: "exhausted", Pass: false, Text: "PR #21 checks failing: unit-tests (CI auto-rerun 2/2 exhausted)"},
		}
		env := distillEnv{
			cfg:         defaultConfig(),
			now:         func() time.Time { return now },
			listClosed:  func(time.Time) ([]Bead, error) { return beads, nil },
			readJournal: func(time.Time) ([]journalRecord, error) { return journalRecs, nil },
		}

		// With min_occurrences=2: all 4 cross-bead signals (verifier_fail, verifier_allow, verifier_policy barrier, checks_failing) emit.
		setupDistillTestDirs(t)
		res2, err := distillScan(env, since, 2)
		if err != nil {
			t.Fatalf("distillScan(2) failed: %v", err)
		}
		if len(res2.Proposals) != 4 {
			t.Fatalf("expected 4 cross-bead proposals at minOcc=2, got %d: %+v", len(res2.Proposals), res2.Proposals)
		}

		// With min_occurrences=3: 2 distinct beads (even with 3 total observations!) is still < 3 distinct beads -> suppressed.
		setupDistillTestDirs(t)
		res3Before, err := distillScan(env, since, 3)
		if err != nil {
			t.Fatalf("distillScan(3) failed: %v", err)
		}
		if len(res3Before.Proposals) != 0 {
			t.Fatalf("expected 0 proposals when only 2 distinct beads exist at minOcc=3, got %d: %+v", len(res3Before.Proposals), res3Before.Proposals)
		}

		// Adding a 3rd distinct bead satisfies min_occurrences=3.
		beads = append(beads, Bead{
			ID:       "task-x3",
			Status:   StatusClosed,
			ClosedAt: now.Add(-30 * time.Minute),
			Notes:    "VERIFY: fail [verifier] round 1/2: ✗ the verifier returns a verdict — empty output",
		})
		res3After, err := distillScan(env, since, 3)
		if err != nil {
			t.Fatalf("distillScan(3) with 3 beads failed: %v", err)
		}
		if len(res3After.Proposals) != 1 || res3After.Proposals[0].Signal != "verifier_fail" || len(res3After.Proposals[0].SourceBeads) != 3 {
			t.Fatalf("expected 1 verifier_fail proposal across 3 distinct beads, got %+v", res3After.Proposals)
		}
	})
}

func TestDistillChecksFailingHousekeepingFilter(t *testing.T) {
	setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
	since := now.AddDate(0, 0, -7)

	env := distillEnv{
		cfg: defaultConfig(),
		now: func() time.Time { return now },
		readJournal: func(time.Time) ([]journalRecord, error) {
			return []journalRecord{
				// Housekeeping notes across 2 distinct beads each -> MUST ALL be skipped even though distinct beads >= 2.
				{At: now.Add(-120 * time.Minute), Kind: journalAuto, Bead: "task-hk-1", Class: 3, Text: "AUTO: [coordinator L5 C3] Acknowledged checks_failing inbox item (1001-task-hk-1-checks_failing.json) for owner/repo#10 at head abcdef123456 without re-prompting"},
				{At: now.Add(-115 * time.Minute), Kind: journalAuto, Bead: "task-hk-2", Class: 3, Text: "AUTO: [coordinator L5 C3] Acknowledged checks_failing inbox item (1002-task-hk-2-checks_failing.json) for owner/repo#11 at head 112233445566 without re-prompting"},
				{At: now.Add(-110 * time.Minute), Kind: journalAuto, Bead: "task-hk-3", Class: 3, Text: "Acknowledged duplicate checks_failing inbox item (2001-task-hk-3-checks_failing.json) for owner/repo#12"},
				{At: now.Add(-105 * time.Minute), Kind: journalAuto, Bead: "task-hk-4", Class: 3, Text: "Acknowledged duplicate checks_failing inbox item (2002-task-hk-4-checks_failing.json) for owner/repo#13"},
				{At: now.Add(-100 * time.Minute), Kind: journalAuto, Bead: "task-hk-5", Class: 3, Text: "inbox-runner: acknowledged narrowed checks_failing inbox item for owner/repo#14"},
				{At: now.Add(-95 * time.Minute), Kind: journalAuto, Bead: "task-hk-6", Class: 3, Text: "inbox-runner: acknowledged narrowed checks_failing inbox item for owner/repo#15"},
				{At: now.Add(-90 * time.Minute), Kind: journalAuto, Bead: "task-hk-7", Class: 3, Text: "Archived stale checks_failing inbox item for owner/repo#16"},
				{At: now.Add(-85 * time.Minute), Kind: journalAuto, Bead: "task-hk-8", Class: 3, Text: "Archived stale checks_failing inbox item for owner/repo#17"},
				{At: now.Add(-80 * time.Minute), Kind: journalAuto, Bead: "task-hk-9", Class: 3, Text: "Marked checks_failing inbox item done after rerun passed"},
				{At: now.Add(-75 * time.Minute), Kind: journalAuto, Bead: "task-hk-10", Class: 3, Text: "Marked checks_failing inbox item done after rerun passed"},
				{At: now.Add(-70 * time.Minute), Kind: journalAuto, Bead: "task-hk-11", Class: 3, Text: "checks_failing inbox item acknowledged (already triaged)"},
				{At: now.Add(-65 * time.Minute), Kind: journalAuto, Bead: "task-hk-12", Class: 3, Text: "checks_failing inbox item acknowledged (already triaged)"},
				// Genuine repeated failure triage across 2 distinct beads -> MUST be captured.
				{At: now.Add(-40 * time.Minute), Kind: journalAuto, Bead: "task-real-1", Class: 3, Text: "AUTO: [coordinator L5 C3] Retried checks_failing lint job after stale module cache"},
				{At: now.Add(-30 * time.Minute), Kind: journalAuto, Bead: "task-real-2", Class: 3, Text: "AUTO: [coordinator L5 C3] Retried checks_failing lint job after stale module cache"},
			}, nil
		},
	}

	res, err := distillScan(env, since, 2)
	if err != nil {
		t.Fatalf("distillScan failed: %v", err)
	}
	if len(res.Proposals) != 1 {
		t.Fatalf("expected exactly 1 genuine checks_failing proposal (all housekeeping skipped), got %d: %+v", len(res.Proposals), res.Proposals)
	}
	p := res.Proposals[0]
	if p.Signal != "checks_failing" || p.Occurrences != 2 || !slices.Equal(p.SourceBeads, []string{"task-real-1", "task-real-2"}) {
		t.Fatalf("unexpected checks_failing proposal: %+v", p)
	}
	if strings.Contains(strings.ToLower(p.Summary), "acknowledged") {
		t.Fatalf("housekeeping note leaked into proposal summary: %q", p.Summary)
	}
}

func TestDistillMemoryKeyPrefixDeduplication(t *testing.T) {
	cases := []struct {
		prefix string
		raw    string
		want   string
	}{
		{"review", "review:distill.go:extractreviewloopsignals sets resolved", "review-distill-go-extractreviewloopsignals-sets"},
		{"review", "review:schedule.go:midnight dst spring-forward", "review-schedule-go-midnight-dst-spring-forward"},
		{"review", "review:missing timeout check", "review-missing-timeout-check"},
		{"review", "review:review.go:missing timeout check", "review-go-missing-timeout-check"},
		{"review", "review:review loop leaked state", "review-loop-leaked-state"},
		{"review", "review:review", "review-item"},
		{"lesson", "pin test clocks instead of time.now", "lesson-pin-test-clocks-instead-of-time-now"},
		{"lesson", "lesson about pinning test clocks", "lesson-about-pinning-test-clocks"},
	}
	for _, tc := range cases {
		got := distillPrefixedMemoryKey(tc.prefix, tc.raw)
		if got != tc.want {
			t.Errorf("distillPrefixedMemoryKey(%q, %q) = %q, want %q", tc.prefix, tc.raw, got, tc.want)
		}
		dup := tc.prefix + "-" + tc.prefix + "-"
		if strings.HasPrefix(got, dup) {
			t.Errorf("distillPrefixedMemoryKey(%q, %q) produced duplicated prefix %q", tc.prefix, tc.raw, got)
		}
	}

	// End-to-end scan check for resolved review-loop proposals.
	setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 23, 15, 0, 0, time.UTC)
	since := now.AddDate(0, 0, -7)
	env := distillEnv{
		cfg: defaultConfig(),
		now: func() time.Time { return now },
		listReviewLoops: func() ([]ReviewLoopState, error) {
			return []ReviewLoopState{
				{
					Version:   1,
					Bead:      "task-rev-1",
					State:     reviewStateApproved,
					UpdatedAt: now.Add(-time.Hour),
					Rounds: []ReviewRound{
						{
							Round:     1,
							HeadSHA:   strings.Repeat("a", 40),
							Verdict:   reviewVerdictCannotMerge,
							VerdictAt: now.Add(-2 * time.Hour),
							Findings: []ReviewFinding{
								{File: "distill.go", Summary: "Normalize grouping key before truncation"},
								{File: "", Summary: "Check empty error paths before returning"},
								{File: "review.go", Summary: "Avoid stale head reuse on follow-up round"},
							},
						},
						{
							Round:     2,
							HeadSHA:   strings.Repeat("b", 40),
							Verdict:   reviewVerdictCanMerge,
							VerdictAt: now.Add(-time.Hour),
						},
					},
				},
			}, nil
		},
	}

	res, err := distillScan(env, since, 2)
	if err != nil {
		t.Fatalf("distillScan failed: %v", err)
	}
	if len(res.Proposals) != 3 {
		t.Fatalf("expected 3 review_loop proposals, got %d: %+v", len(res.Proposals), res.Proposals)
	}
	foundFileKey := false
	for _, p := range res.Proposals {
		k := p.Action.MemoryKey
		if !strings.HasPrefix(k, "review-") {
			t.Errorf("memory key missing review- prefix: %q", k)
		}
		if strings.HasPrefix(k, "review-review-") {
			t.Errorf("memory key has duplicated review-review- prefix: %q", k)
		}
		if strings.HasPrefix(k, "review-distill-go-") {
			foundFileKey = true
		}
	}
	if !foundFileKey {
		t.Errorf("expected review-distill-go-... key among proposals: %+v", res.Proposals)
	}
}

func TestDistillOperatorPrefProposeApproveAndApply(t *testing.T) {
	answers := captureDecisionAnswers(t)
	_, cfgDir := setupDistillTestDirs(t)
	repoDir := t.TempDir()
	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)

	cfgPath := filepath.Join(cfgDir, "config.toml")
	instrPath := filepath.Join(cfgDir, "instructions.md")
	origCfg := "# Keep this comment\nrepo = " + strconv.Quote(repoDir) + "\noperator = \"alice\"\ncoordinator_rules = [\"Initial rule.\"]\n\n[autonomy]\nlevel = 5\n"
	if err := os.WriteFile(cfgPath, []byte(origCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	var journals []journalRecord
	layer2Active := false
	env := distillEnv{
		cfg:        cfg,
		now:        func() time.Time { return now },
		configPath: func() string { return cfgPath },
		journal: func(r journalRecord) error {
			journals = append(journals, r)
			return nil
		},
		getenv: func(k string) string {
			if layer2Active && k == layerEnv {
				return layerExec
			}
			return ""
		},
	}

	// 1. Agent/coordinator proposes a rule edit via `quartermaster distill propose`:
	//    routed strictly into Class 9 pending queue; config.toml stays untouched.
	var out bytes.Buffer
	if err := distillCmd(cfg, env, []string{
		"propose",
		"--rule", "Ask before touching staging clusters.",
		"--reason", "Prevent unintended staging disruption",
		"--bead", "task-42",
		"--by", "coordinator",
		"--json",
	}, &out); err != nil {
		t.Fatalf("distill propose failed: %v", err)
	}
	var propRes DistillProposeResult
	if err := json.Unmarshal(out.Bytes(), &propRes); err != nil {
		t.Fatalf("unmarshal propose json: %v\n%s", err, out.String())
	}
	p := propRes.Proposal
	if !propRes.Created || p.Kind != distillKindOperatorPref || p.Class != distillClassOperatorPref || p.Status != distillStatusPending {
		t.Fatalf("unexpected propose result: %+v", propRes)
	}
	if p.Action.PrefTarget != operatorPrefTargetRules || p.Action.PrefOp != operatorPrefOpAdd || p.Action.PrefRule != "Ask before touching staging clusters." {
		t.Fatalf("unexpected proposal action: %+v", p.Action)
	}
	if got, _ := os.ReadFile(cfgPath); string(got) != origCfg {
		t.Fatalf("propose must never mutate config.toml:\n%s", got)
	}

	// Duplicate proposal increments occurrences without creating a second entry.
	out.Reset()
	if err := distillCmd(cfg, env, []string{
		"propose",
		"--rule", "Ask before touching staging clusters.",
		"--bead", "task-43",
		"--by", "worker",
		"--json",
	}, &out); err != nil {
		t.Fatalf("duplicate distill propose failed: %v", err)
	}
	var propRes2 DistillProposeResult
	if err := json.Unmarshal(out.Bytes(), &propRes2); err != nil {
		t.Fatalf("unmarshal duplicate propose: %v", err)
	}
	if !propRes2.Updated || propRes2.Proposal.ID != p.ID || propRes2.Proposal.Occurrences != 2 {
		t.Fatalf("unexpected duplicate propose result: %+v", propRes2)
	}

	// Reject secret-bearing, multiline, empty, and disallowed-target proposals.
	badArgs := [][]string{
		{"propose", "--rule", "Use token ghp_SecretToken1234567890abcdef"},
		{"propose", "--rule", "Line one\nLine two"},
		{"propose", "--rule", "   "},
		{"propose", "--target", "autonomy", "--rule", "level = 9"},
		{"propose", "--op", "replace", "--rule", "Some rule"},
	}
	for _, args := range badArgs {
		out.Reset()
		if err := distillCmd(cfg, env, args, &out); err == nil {
			t.Errorf("expected distill %v to fail, got nil", args)
		}
	}

	// 2. Non-operator actors (even at standing L5!) and Layer 2 callers are
	//    strictly refused approve and dismiss on Class 9 operator_pref proposals.
	for _, actor := range []string{"", "coordinator", "worker", "pi"} {
		for _, applyCfg := range []bool{false, true} {
			args := []string{"approve", p.ID}
			if actor != "" {
				args = append(args, "--by", actor)
			}
			if applyCfg {
				args = append(args, "--apply-config")
			}
			out.Reset()
			err := distillCmd(cfg, env, args, &out)
			if !errors.Is(err, errNotAutonomous) {
				t.Fatalf("approve operator_pref by %q (apply=%v) = %v, want errNotAutonomous", actor, applyCfg, err)
			}
		}
		out.Reset()
		dismissArgs := []string{"dismiss", p.ID}
		if actor != "" {
			dismissArgs = append(dismissArgs, "--by", actor)
		}
		if err := distillCmd(cfg, env, dismissArgs, &out); !errors.Is(err, errNotAutonomous) {
			t.Fatalf("dismiss operator_pref by %q = %v, want errNotAutonomous", actor, err)
		}
	}

	// Layer 2 caller is refused even when supplying --by alice.
	layer2Active = true
	out.Reset()
	if err := distillCmd(cfg, env, []string{"approve", p.ID, "--by", "alice", "--apply-config"}, &out); !errors.Is(err, errNotAutonomous) {
		t.Fatalf("Layer 2 approve operator_pref --by alice = %v, want errNotAutonomous", err)
	}
	layer2Active = false

	// config.toml must still be completely untouched.
	if got, _ := os.ReadFile(cfgPath); string(got) != origCfg {
		t.Fatalf("config.toml mutated after refused approvals:\n%s", got)
	}

	// 3. `distill show` advertises Class 9 operator-only guidance and action preview.
	out.Reset()
	if err := distillCmd(cfg, env, []string{"show", p.ID}, &out); err != nil {
		t.Fatalf("distill show: %v", err)
	}
	if !strings.Contains(out.String(), "C9 (operator-only; requires --by alice)") || !strings.Contains(out.String(), "Ask before touching staging clusters.") {
		t.Fatalf("unexpected distill show output:\n%s", out.String())
	}

	// 4. Operator approve WITHOUT --apply-config marks approved and emits snippet only.
	//    First verify binding-hash mismatch (as used by /inbox tap) fails closed without mutating state.
	if _, err := distillApproveChecked(env, p.ID, "alice", "tap (device test)", false, "0000000000000000"); !errors.Is(err, errDistillChanged) {
		t.Fatalf("distillApproveChecked with mismatched binding hash = %v, want errDistillChanged", err)
	}
	out.Reset()
	if err := distillCmd(cfg, env, []string{"approve", p.ID, "--by", "alice", "--json"}, &out); err != nil {
		t.Fatalf("operator snippet approve failed: %v", err)
	}
	var snippetRes DistillApproveResult
	if err := json.Unmarshal(out.Bytes(), &snippetRes); err != nil {
		t.Fatalf("unmarshal snippet approve: %v", err)
	}
	if snippetRes.Proposal.Status != distillStatusApproved || snippetRes.AppliedConfig || !strings.Contains(snippetRes.Snippet, "Ask before touching staging clusters.") {
		t.Fatalf("unexpected snippet approve result: %+v", snippetRes)
	}
	if got, _ := os.ReadFile(cfgPath); string(got) != origCfg {
		t.Fatal("config.toml must not change without --apply-config")
	}

	// 5. Operator approve WITH --apply-config upgrades approved -> applied,
	//    updates config.toml surgically, and fresh reload observes the new rule.
	out.Reset()
	if err := distillCmd(cfg, env, []string{"approve", p.ID, "--by", "alice", "--apply-config", "--json"}, &out); err != nil {
		t.Fatalf("operator --apply-config failed: %v", err)
	}
	var appliedRes DistillApproveResult
	if err := json.Unmarshal(out.Bytes(), &appliedRes); err != nil {
		t.Fatalf("unmarshal apply result: %v", err)
	}
	if appliedRes.Proposal.Status != distillStatusApplied || !appliedRes.AppliedConfig || appliedRes.AlreadyInCfg {
		t.Fatalf("unexpected applied result: %+v", appliedRes)
	}
	reloaded, err := loadOperatorPrefsFromDir(cfgDir, now, operatorPrefsLoadOpts{RequireConfig: true})
	if err != nil {
		t.Fatalf("fresh reload after apply failed: %v", err)
	}
	if !slices.Equal(reloaded.CoordinatorRules, []string{"Initial rule.", "Ask before touching staging clusters."}) {
		t.Fatalf("reloaded rules = %v", reloaded.CoordinatorRules)
	}
	if rawAfter, _ := os.ReadFile(cfgPath); !strings.Contains(string(rawAfter), "# Keep this comment") {
		t.Fatalf("comments were lost during surgical config.toml update:\n%s", rawAfter)
	}

	// 6. `distill scan` extracts PROPOSE_RULE: / PREF_PROPOSAL: bead notes into
	//    pending Class 9 operator_pref proposals (supporting instructions target too).
	scanEnv := env
	scanEnv.listOpen = func() ([]Bead, error) {
		return []Bead{
			{
				ID:        "task-90",
				Status:    StatusInProgress,
				UpdatedAt: now.Add(-time.Hour),
				Notes: strings.Join([]string{
					"PROPOSE_RULE: [instructions] Always include race detector verification.",
					"PREF_PROPOSAL: [remove] Initial rule.",
					"PROPOSE_RULE: Leak ghp_SecretShouldBeIgnored1234567890",
				}, "\n"),
			},
		}, nil
	}
	scanRes, err := distillScan(scanEnv, now.AddDate(0, 0, -7), 2)
	if err != nil {
		t.Fatalf("distillScan failed: %v", err)
	}
	var instrProp, removeProp *DistillProposal
	for i := range scanRes.Proposals {
		pr := &scanRes.Proposals[i]
		if pr.Kind != distillKindOperatorPref {
			continue
		}
		if pr.Class != distillClassOperatorPref || pr.Status != distillStatusPending {
			t.Fatalf("scanned operator_pref proposal must be pending C9: %+v", pr)
		}
		if pr.Action.PrefTarget == operatorPrefTargetInstructions {
			instrProp = pr
		} else if pr.Action.PrefOp == operatorPrefOpRemove {
			removeProp = pr
		}
	}
	if instrProp == nil || removeProp == nil {
		t.Fatalf("expected both instructions add and coordinator_rules remove proposals, got %+v", scanRes.Proposals)
	}
	if len(scanRes.Proposals) != 2 {
		t.Fatalf("secret-bearing PROPOSE_RULE should have been skipped; got %+v", scanRes.Proposals)
	}

	// Operator applies instructions.md proposal and coordinator_rules removal proposal.
	env.cfg.Distill.Decisions = true
	if _, err := distillApprove(env, instrProp.ID, "alice", "cli", true); err != nil {
		t.Fatalf("apply instructions proposal failed: %v", err)
	}
	wantDecisionAnswer(t, *answers, decisionOutcome{Kind: decisionKindProposal, Subject: instrProp.ID, Answer: "approved", By: "alice", Via: "cli"})
	// By default a proposal is not a decision, and approving it answers
	// none.
	env.cfg.Distill.Decisions = false
	*answers = nil
	if b, err := os.ReadFile(instrPath); err != nil || !strings.Contains(string(b), "Always include race detector verification.") {
		t.Fatalf("instructions.md not updated: err=%v body=%q", err, b)
	}
	if _, err := distillApprove(env, removeProp.ID, "alice", "cli", true); err != nil {
		t.Fatalf("apply remove rule proposal failed: %v", err)
	}
	if len(*answers) != 0 {
		t.Fatalf("a proposal outside the queue recorded an answer: %+v", *answers)
	}
	reloaded2, err := loadOperatorPrefsFromDir(cfgDir, now, operatorPrefsLoadOpts{RequireConfig: true})
	if err != nil || !slices.Equal(reloaded2.CoordinatorRules, []string{"Ask before touching staging clusters."}) {
		t.Fatalf("rules after operator removal = %v, err=%v", reloaded2.CoordinatorRules, err)
	}

	// 7. Operator dismissal permanently blocks re-proposing the dismissed rule.
	disRes, err := distillProposeOperatorPref(env, OperatorPrefProposalInput{
		Rule: "Never run tests locally.",
		By:   "coordinator",
	})
	if err != nil {
		t.Fatalf("propose dismissable rule failed: %v", err)
	}
	if _, err := distillDismiss(env, disRes.Proposal.ID, "we always run tests", "alice", "cli"); err != nil {
		t.Fatalf("operator dismiss failed: %v", err)
	}
	if _, err := distillProposeOperatorPref(env, OperatorPrefProposalInput{
		Rule: "Never run tests locally.",
		By:   "coordinator",
	}); !errors.Is(err, errDistill) {
		t.Fatalf("expected re-proposing dismissed rule to be refused, got %v", err)
	}

	// Ensure audit journal recorded refusals, approvals, and Class 9 dismissal.
	if len(journals) == 0 {
		t.Fatal("expected distill journal records to be emitted")
	}
	foundClass9Dismiss := false
	for _, r := range journals {
		if r.Action == "dismiss" && r.Pass && r.Class == distillClassOperatorPref && strings.Contains(r.Text, disRes.Proposal.ID) {
			foundClass9Dismiss = true
		}
	}
	if !foundClass9Dismiss {
		t.Fatalf("expected successful Class 9 dismiss journal record for %s, got %+v", disRes.Proposal.ID, journals)
	}
}

func TestDistillFrictionAggregation(t *testing.T) {
	stateRoot, _ := setupDistillTestDirs(t)
	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	since := now.AddDate(0, 0, -7)

	// 1. Record recurring tooling friction across two beads (with varying bead IDs and PR/SHA refs -> same normalized key).
	if _, _, err := recordFrictionInDir(stateRoot, FrictionInput{
		Category: "tooling",
		Summary:  "go test cache permission error on PR #12 @abcdef1234567 in task-101",
		Detail:   "open /cache/go-build: permission denied",
		Tool:     "go",
		Bead:     "task-101",
		Role:     "implementer",
		Source:   "cli",
		At:       now.Add(-4 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := recordFrictionInDir(stateRoot, FrictionInput{
		Category: "tooling",
		Summary:  "go test cache permission error on PR #45 @1234567abcdef in task-102",
		Detail:   "repeated cache lock error",
		Tool:     "go",
		Bead:     "task-102",
		Role:     "reviewer",
		Source:   "mcp",
		At:       now.Add(-3 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Single occurrence in another category -> stays below default threshold (2).
	if _, _, err := recordFrictionInDir(stateRoot, FrictionInput{
		Category: "ci",
		Summary:  "go test cache permission error",
		Bead:     "task-103",
		Source:   "cli",
		At:       now.Add(-2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Two beadless friction entries from coordinator/desk -> still aggregate cleanly at threshold 2.
	if _, _, err := recordFrictionInDir(stateRoot, FrictionInput{
		Category: "env",
		Summary:  "local nix shell takes over 45s on cold start",
		Role:     "coordinator",
		Source:   "mcp",
		At:       now.Add(-90 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := recordFrictionInDir(stateRoot, FrictionInput{
		Category: "env",
		Summary:  "local nix shell takes over 45s on cold start",
		Role:     "desk",
		Source:   "mcp",
		At:       now.Add(-30 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Inject malformed JSONL lines, oversized line, out-of-window entry, raw secret entry, and pure-secret entry directly on disk.
	rawSecret1, _ := json.Marshal(FrictionRecord{
		Version:  1,
		At:       now.Add(-50 * time.Minute),
		Category: "harness",
		Summary:  "proxy auth failed with " + "ghp" + "_rawdisksecret12345678",
		Detail:   "Authorization: Bearer " + "sk" + "-proj-rawdiskbearer999999",
		Bead:     "task-201",
	})
	rawSecret2, _ := json.Marshal(FrictionRecord{
		Version:  1,
		At:       now.Add(-40 * time.Minute),
		Category: "harness",
		Summary:  "proxy auth failed with " + "ghp" + "_rawdisksecret87654321",
		Detail:   "Cookie: sid=rawcookie999",
		Bead:     "task-202",
	})
	pureSecret, _ := json.Marshal(FrictionRecord{
		Version:  1,
		At:       now.Add(-20 * time.Minute),
		Category: "env",
		Summary:  "ghp" + "_onlysecretneveremit9999",
		Bead:     "task-203",
	})
	tooOld, _ := json.Marshal(FrictionRecord{
		Version:  1,
		At:       now.AddDate(0, 0, -20),
		Category: "docs",
		Summary:  "stale out-of-window friction",
		Bead:     "task-001",
	})
	extraLines := strings.Join([]string{
		"{malformed json",
		"",
		`{"v":1,"category":"env","summary":"no timestamp"}`,
		`{"v":1,"at":"2026-12-09T17:00:00Z","category":"env","summary":"` + strings.Repeat("z", frictionMaxLineBytes+32) + `"}`,
		string(tooOld),
		string(rawSecret1),
		string(rawSecret2),
		string(pureSecret),
	}, "\n") + "\n"
	f, err := os.OpenFile(frictionPathInDir(stateRoot), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(extraLines); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	env := distillEnv{
		cfg:          defaultConfig(),
		readFriction: readFriction,
		now:          func() time.Time { return now },
	}

	// Threshold 3 suppresses all 2-occurrence groups.
	highRes, err := distillScan(env, since, 3)
	if err != nil {
		t.Fatalf("distillScan(min=3) failed: %v", err)
	}
	if highRes.New != 0 || highRes.TotalPending != 0 || highRes.Changed {
		t.Fatalf("min=3 should emit 0 proposals, got %+v", highRes)
	}

	// Default threshold (2) emits exactly 3 deterministic harness_bead proposals: tooling, env (beadless), and harness (secret-redacted).
	res, err := distillScan(env, since, 0)
	if err != nil {
		t.Fatalf("distillScan(default) failed: %v", err)
	}
	if res.New != 3 || res.TotalPending != 3 || !res.Changed {
		t.Fatalf("got new=%d pending=%d changed=%v, want 3/3/true (proposals=%+v)", res.New, res.TotalPending, res.Changed, res.Proposals)
	}

	bySignalKey := map[string]DistillProposal{}
	for _, p := range res.Proposals {
		if p.Kind != distillKindHarnessBead || p.Class != distillClassStandard || p.Signal != "friction" {
			t.Fatalf("unexpected proposal metadata: %+v", p)
		}
		if !strings.Contains(p.Action.BeadDescription, acceptHeading) {
			t.Fatalf("proposal %s missing acceptance heading: %s", p.ID, p.Action.BeadDescription)
		}
		bySignalKey[p.NormalizedKey] = p
	}

	// Verify tooling proposal grouped across beads task-101 and task-102.
	var toolingProp *DistillProposal
	var envProp *DistillProposal
	var harnessProp *DistillProposal
	for i := range res.Proposals {
		p := &res.Proposals[i]
		switch {
		case strings.HasPrefix(p.NormalizedKey, "friction:tooling:"):
			toolingProp = p
		case strings.HasPrefix(p.NormalizedKey, "friction:env:"):
			envProp = p
		case strings.HasPrefix(p.NormalizedKey, "friction:harness:"):
			harnessProp = p
		}
	}
	if toolingProp == nil || toolingProp.Occurrences != 2 || !slices.Equal(toolingProp.SourceBeads, []string{"task-101", "task-102"}) {
		t.Fatalf("unexpected tooling proposal: %+v", toolingProp)
	}
	if envProp == nil || envProp.Occurrences != 2 || len(envProp.SourceBeads) != 0 {
		t.Fatalf("unexpected beadless env proposal: %+v", envProp)
	}
	if harnessProp == nil || harnessProp.Occurrences != 2 {
		t.Fatalf("unexpected secret-scrubbed harness proposal: %+v", harnessProp)
	}

	// Defense-in-depth: zero raw secrets anywhere in persisted proposals.json.
	propBytes, err := os.ReadFile(distillProposalsPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"rawdisksecret", "rawdiskbearer", "rawcookie999", "onlysecretneveremit"} {
		if strings.Contains(string(propBytes), leaked) {
			t.Fatalf("secret %q leaked into distill proposals.json: %s", leaked, string(propBytes))
		}
	}

	// Zero-churn idempotency: second scan over unchanged friction.jsonl writes nothing.
	res2, err := distillScan(env, since, 0)
	if err != nil {
		t.Fatalf("second distillScan failed: %v", err)
	}
	if res2.New != 0 || res2.Updated != 0 || res2.Changed || res2.TotalPending != 3 {
		t.Fatalf("expected zero-churn second scan, got %+v", res2)
	}
	propBytes2, err := os.ReadFile(distillProposalsPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(propBytes, propBytes2) {
		t.Fatal("proposals.json changed on idempotent rescan")
	}

	// Incremental update: adding a 3rd tooling occurrence increments occurrences to 3 and appends task-104.
	if _, _, err := recordFrictionInDir(stateRoot, FrictionInput{
		Category: "tooling",
		Summary:  "go test cache permission error on PR #88 @deadbeef1234 in task-104",
		Tool:     "go",
		Bead:     "task-104",
		Source:   "cli",
		At:       now.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	res3, err := distillScan(env, since, 0)
	if err != nil {
		t.Fatalf("third distillScan failed: %v", err)
	}
	if res3.New != 0 || res3.Updated != 1 || !res3.Changed {
		t.Fatalf("expected 1 updated proposal, got %+v", res3)
	}
	if len(res3.Proposals) != 1 || res3.Proposals[0].ID != toolingProp.ID || res3.Proposals[0].Occurrences != 3 || !slices.Equal(res3.Proposals[0].SourceBeads, []string{"task-101", "task-102", "task-104"}) {
		t.Fatalf("unexpected updated tooling proposal: %+v", res3.Proposals)
	}

	// Dismissing a proposal prevents it from re-surfacing on subsequent scans.
	if _, err := distillDismiss(env, envProp.ID, "known local cache warmup", "human", "cli"); err != nil {
		t.Fatalf("distillDismiss failed: %v", err)
	}
	res4, err := distillScan(env, since, 0)
	if err != nil {
		t.Fatalf("fourth distillScan failed: %v", err)
	}
	if res4.New != 0 || res4.Updated != 0 || res4.Skipped != 1 || res4.TotalPending != 2 {
		t.Fatalf("expected dismissed friction proposal skipped, got %+v", res4)
	}
}
