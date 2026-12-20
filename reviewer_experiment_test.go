package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// runRounds drives a loop through two cannot_merge rounds and a third
// request, returning the reviewer each round used and the prompts they got.
func runRounds(t *testing.T, cfg Config, f *fakeReviewEnv, id string) ([]string, []string) {
	t.Helper()
	heads := []string{testHeadSHA1, testHeadSHA2, testHeadSHA3}
	var reviewers, prompts []string
	for i, head := range heads {
		res, err := requestReview(cfg, f.env(), id, ReviewRequestOpts{HeadSHA: head, SpawnReviewer: true, By: "coordinator"})
		if err != nil {
			t.Fatalf("request round %d: %v", i+1, err)
		}
		reviewers = append(reviewers, res.State.ReviewerTask)
		prompts = append(prompts, res.Prompt)
		if i == len(heads)-1 {
			break
		}
		f.now = f.now.Add(30 * time.Minute)
		if _, err := recordReviewVerdict(f.env(), id, ReviewVerdictInput{
			Verdict: reviewVerdictCannotMerge, HeadSHA: head, Summary: "not yet",
			Findings: []ReviewFinding{{File: "a.go", Line: 3, Summary: "the widget leaks", Consequence: "it drips"}},
			By:       "reviewer",
		}); err != nil {
			t.Fatalf("verdict round %d: %v", i+1, err)
		}
		f.now = f.now.Add(30 * time.Minute)
	}
	return reviewers, prompts
}

func experimentTask(id string) Task {
	return Task{ID: id, Title: "Fix the widget", Status: StatusInProgress, Priority: 2, Labels: []string{"review:required"}}
}

// The default is today's behaviour exactly: one reviewer, handed the prior
// findings to re-verify.
func TestReviewerPersistentIsTheDefault(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	f := newFakeReviewEnv(experimentTask("t-persist"))
	reviewers, prompts := runRounds(t, defaultConfig(), f, "t-persist")
	if reviewers[0] == "" || reviewers[0] != reviewers[1] || reviewers[1] != reviewers[2] {
		t.Fatalf("reviewers = %v, want one throughout", reviewers)
	}
	if !strings.Contains(prompts[1], "the widget leaks") {
		t.Fatalf("a persistent reviewer should get the findings to re-verify:\n%s", prompts[1])
	}
	if len(f.created) != 1 {
		t.Fatalf("created %d reviewers, want 1", len(f.created))
	}
}

// Fresh spawns a reviewer a round and hands it no earlier findings, while the
// verdicts stay pinned to exact heads.
func TestReviewerFreshPerRound(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Review.ReviewerMode = reviewerModeFresh
	f := newFakeReviewEnv(experimentTask("t-fresh"))
	reviewers, prompts := runRounds(t, cfg, f, "t-fresh")
	seen := map[string]bool{}
	for _, r := range reviewers {
		if r == "" || seen[r] {
			t.Fatalf("reviewers = %v, want a new one a round", reviewers)
		}
		seen[r] = true
	}
	for i, prompt := range prompts[1:] {
		if strings.Contains(prompt, "the widget leaks") {
			t.Fatalf("fresh round %d was handed the prior findings:\n%s", i+2, prompt)
		}
		if !strings.Contains(prompt, "your own reading") {
			t.Fatalf("fresh round %d should say why it has no earlier findings:\n%s", i+2, prompt)
		}
	}
	// A stale head is still refused, and a reviewed head still isn't reviewed
	// twice. A new reviewer is not a way around either.
	if _, err := recordReviewVerdict(f.env(), "t-fresh", ReviewVerdictInput{
		Verdict: reviewVerdictCanMerge, HeadSHA: testHeadSHA2, Summary: "fine", By: "reviewer",
	}); err == nil {
		t.Fatal("a verdict for a superseded head was accepted")
	}
	res, err := requestReview(cfg, f.env(), "t-fresh", ReviewRequestOpts{HeadSHA: testHeadSHA3, SpawnReviewer: true, By: "coordinator"})
	if err != nil || !res.Deduplicated {
		t.Fatalf("the pending head should deduplicate, got %+v, %v", res, err)
	}
	if len(f.created) != 3 {
		t.Fatalf("created %d reviewers, want one a round and none for the duplicate", len(f.created))
	}
}

// The cap and the end date both stop the spending, and both say so in the
// journal so the report can leave those rounds out.
func TestReviewerFreshCostBounds(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Review.ReviewerMode = reviewerModeFresh
	cfg.Review.FreshReviewerMaxPerLoop = 2
	f := newFakeReviewEnv(experimentTask("t-capped"))
	reviewers, _ := runRounds(t, cfg, f, "t-capped")
	if reviewers[0] == reviewers[1] || reviewers[1] != reviewers[2] {
		t.Fatalf("reviewers = %v, want two fresh and then reuse", reviewers)
	}
	var last reviewRoundRecord
	for _, r := range f.journal {
		if r.Action == "round_request" {
			_ = json.Unmarshal([]byte(r.Text), &last)
		}
	}
	if last.Assigned != reviewerModeFresh || last.Mode != reviewerModePersistent || last.Reason == "" {
		t.Fatalf("capped round record = %+v", last)
	}

	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	cfg.Review.FreshReviewerMaxPerLoop = 0
	cfg.Review.FreshReviewerUntil = "2026-12-19"
	if a := assignReviewer(cfg, "t-x", now, 0, true, false); !a.fresh() {
		t.Fatalf("a date means the end of that day, got %+v", a)
	}
	if a := assignReviewer(cfg, "t-x", now.Add(24*time.Hour), 0, true, false); a.fresh() || a.Reason == "" {
		t.Fatalf("an ended window should fall back and say why, got %+v", a)
	}
	if a := assignReviewer(cfg, "t-x", now, 0, true, true); a.fresh() {
		t.Fatalf("a caller who named the reviewer gets that reviewer, got %+v", a)
	}
	if a := assignReviewer(cfg, "t-x", now, 0, false, false); a.fresh() {
		t.Fatalf("a round that doesn't spawn can't be fresh, got %+v", a)
	}
}

// Assignment is stable for a task and splits a plausible week's work roughly
// in half, which is the only reason experiment beats comparing this week
// with last week.
func TestReviewerExperimentAssignment(t *testing.T) {
	cfg := defaultConfig()
	cfg.Review.ReviewerMode = reviewerModeExperiment
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	fresh := 0
	for i := range 400 {
		id := fmt.Sprintf("t-%d", i)
		a := assignReviewer(cfg, id, now, 0, true, false)
		if a.Assigned != assignReviewer(cfg, id, now.Add(72*time.Hour), 1, true, false).Assigned {
			t.Fatalf("%s changed arms between rounds", id)
		}
		if a.fresh() {
			fresh++
		}
	}
	if fresh < 160 || fresh > 240 {
		t.Fatalf("fresh arm got %d/400 tasks, want roughly half", fresh)
	}
}

func TestReviewConfigValidation(t *testing.T) {
	for _, c := range []ReviewConfig{
		{ReviewerMode: "sometimes"},
		{FreshReviewerUntil: "next tuesday"},
		{FreshReviewerMaxPerLoop: -1},
	} {
		cfg := defaultConfig()
		cfg.Review = c
		if err := cfg.validateReview(); err == nil {
			t.Fatalf("%+v was accepted", c)
		}
	}
	cfg := defaultConfig()
	cfg.Review = ReviewConfig{ReviewerMode: "experiment", FreshReviewerUntil: "2026-12-26", FreshReviewerMaxPerLoop: 4}
	if err := cfg.validateReview(); err != nil {
		t.Fatalf("a sensible experiment was refused: %v", err)
	}
}

// Outcomes are validated against the loop, and the report joins requests,
// verdicts and outcomes by round and head.
func TestReviewExperimentReport(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Review.ReviewerMode = reviewerModeFresh
	f := newFakeReviewEnv(experimentTask("t-report"))
	reviewers, _ := runRounds(t, cfg, f, "t-report")
	if _, err := recordFindingOutcomes(f.env(), "t-report", 1, map[string]string{findingReal: "1"}, "implementer", "fixed it"); err != nil {
		t.Fatalf("outcome: %v", err)
	}
	for name, graded := range map[string]map[string]string{
		"no such finding": {findingReal: "7"},
		"graded twice":    {findingReal: "1", findingNotReal: "1"},
		"nothing graded":  {},
	} {
		if _, err := recordFindingOutcomes(f.env(), "t-report", 1, graded, "implementer", ""); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	if _, err := recordFindingOutcomes(f.env(), "t-report", 9, map[string]string{findingReal: "1"}, "implementer", ""); err == nil {
		t.Fatal("a round that never ran was graded")
	}
	// A coordinator correcting the implementer's grading wins.
	if _, err := recordFindingOutcomes(f.env(), "t-report", 2, map[string]string{findingNotReal: "1"}, "implementer", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := recordFindingOutcomes(f.env(), "t-report", 2, map[string]string{findingPartial: "1"}, "coordinator", "right place, wrong reason"); err != nil {
		t.Fatal(err)
	}
	if _, err := recordReviewVerdict(f.env(), "t-report", ReviewVerdictInput{
		Verdict: reviewVerdictCanMerge, HeadSHA: testHeadSHA3, Summary: "good", By: "reviewer",
	}); err != nil {
		t.Fatal(err)
	}

	since := f.now.Add(-24 * time.Hour)
	sessions := tokenSessionRecords{Sessions: []tokenSession{{
		Role: tokenRoleWorker, Label: reviewers[1],
		Calls: []tokenCall{
			{At: since.Add(time.Hour), Usage: tokenUsage{Input: 10, Output: 5}},    // before the round
			{At: f.now.Add(-time.Hour), Usage: tokenUsage{Input: 100, Output: 20}}, // round 2 itself
		},
	}}}
	rep := summarizeReviewExperiment(f.journal, since, sessions)
	var fresh reviewArm
	for _, a := range rep.Arms {
		if a.Mode == reviewerModeFresh {
			fresh = a
		}
	}
	if fresh.Loops != 1 || len(fresh.RoundsToApproval) != 1 || fresh.RoundsToApproval[0] != 3 || fresh.Censored != 0 {
		t.Fatalf("loop outcome = %+v", fresh)
	}
	if fresh.First.Rounds != 1 || fresh.First.Real != 1 || fresh.Later.Rounds != 2 || fresh.Later.Partial != 1 || fresh.Later.NotReal != 0 {
		t.Fatalf("sides = %+v / %+v", fresh.First, fresh.Later)
	}
	if fresh.Later.Spawned != 2 || fresh.Later.Verdicts != 2 || fresh.Later.CannotMerge != 1 {
		t.Fatalf("later rounds = %+v", fresh.Later)
	}
	// Only the calls between that round's request and verdict count, and the
	// coverage travels with the total.
	if fresh.Later.TokenRounds != 1 || fresh.Later.Tokens.all() != 120 {
		t.Fatalf("tokens = %+v over %d rounds", fresh.Later.Tokens, fresh.Later.TokenRounds)
	}
	var b strings.Builder
	renderReviewExperiment(&b, rep)
	for _, want := range []string{"Round 2 and later", "Round 1", "rounds to can_merge", "decision rule"} {
		if !strings.Contains(b.String(), want) {
			t.Fatalf("report is missing %q:\n%s", want, b.String())
		}
	}
	// The journal carries counts and files, not the findings themselves.
	for _, r := range f.journal {
		if strings.HasPrefix(r.Action, "round_") && strings.Contains(r.Text, "the widget leaks") {
			t.Fatalf("structured record quoted a finding: %s", r.Text)
		}
	}
}

// A round that wanted to be fresh and wasn't belongs to neither arm, and a
// loop spanning both doesn't lend its outcome to either.
func TestReviewExperimentExcludesCappedAndMixed(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	rec := func(task string, round int, head, mode, reason string) journalRecord {
		return reviewJournal(task, "round_request", reviewRoundRecord{
			Round: round, HeadSHA: head, Configured: reviewerModeExperiment,
			Assigned: reviewerModeFresh, Mode: mode, Reason: reason,
		}, now, true)
	}
	rep := summarizeReviewExperiment([]journalRecord{
		rec("t-mixed", 1, testHeadSHA1, reviewerModeFresh, ""),
		rec("t-mixed", 2, testHeadSHA2, reviewerModePersistent, ""),
		rec("t-capped", 1, testHeadSHA1, reviewerModeFresh, ""),
		rec("t-capped", 2, testHeadSHA2, reviewerModePersistent, "fresh reviewer cap for this loop is spent"),
	}, now.Add(-time.Hour), tokenSessionRecords{})
	if rep.Mixed != 2 || rep.Excluded["fresh reviewer cap for this loop is spent"] != 1 {
		t.Fatalf("report = %+v", rep)
	}
	for _, a := range rep.Arms {
		if a.Mode == reviewerModeFresh && (a.Loops != 0 || a.Censored != 0) {
			t.Fatalf("fresh arm = %+v, want no loop it doesn't wholly own", a)
		}
		if a.Mode == reviewerModeFresh && a.First.Rounds != 2 {
			t.Fatalf("kept rounds should still count: %+v", a)
		}
		if a.Mode == reviewerModePersistent && a.Loops != 0 {
			t.Fatalf("persistent arm claimed a mixed loop: %+v", a)
		}
	}
}
