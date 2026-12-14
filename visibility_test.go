package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestVisibilityFormatAgeAndBeadAges(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		ts   time.Time
		want string
	}{
		{"zero", time.Time{}, ""},
		{"future", now.Add(5 * time.Minute), "0s"},
		{"exact now", now, "0s"},
		{"seconds", now.Add(-45 * time.Second), "45s"},
		{"minutes", now.Add(-15 * time.Minute), "15m"},
		{"hours", now.Add(-2 * time.Hour), "2h"},
		{"23 hours", now.Add(-23 * time.Hour), "23h"},
		{"one day", now.Add(-24 * time.Hour), "1d"},
		{"eight days", now.Add(-8 * 24 * time.Hour), "8d"},
		{"thirty days", now.Add(-30 * 24 * time.Hour), "30d"},
	}
	for _, tc := range cases {
		if got := formatVisibilityAge(tc.ts, now); got != tc.want {
			t.Errorf("%s: formatVisibilityAge = %q, want %q", tc.name, got, tc.want)
		}
	}

	// UpdatedAt present + older CreatedAt.
	ages := computeBeadAges(Bead{
		CreatedAt: now.Add(-9 * 24 * time.Hour),
		UpdatedAt: now.Add(-2 * time.Hour),
	}, now)
	if ages.Waiting != "2h" || ages.Open != "9d" || ages.WaitingDays != 0 || ages.OpenDays != 9 || ages.WaitingHours != 2 {
		t.Fatalf("computeBeadAges(both) = %+v", ages)
	}

	// Zero UpdatedAt falls back to CreatedAt for waiting age.
	agesFallback := computeBeadAges(Bead{
		CreatedAt: now.Add(-8 * 24 * time.Hour),
	}, now)
	if agesFallback.Waiting != "8d" || agesFallback.Open != "8d" || agesFallback.WaitingDays != 8 {
		t.Fatalf("computeBeadAges(fallback) = %+v", agesFallback)
	}

	// Future timestamps clamp cleanly without negative days/hours.
	agesFuture := computeBeadAges(Bead{
		CreatedAt: now.Add(3 * 24 * time.Hour),
		UpdatedAt: now.Add(2 * time.Hour),
	}, now)
	if agesFuture.Waiting != "0s" || agesFuture.Open != "0s" || agesFuture.WaitingDays != 0 || agesFuture.OpenDays != 0 {
		t.Fatalf("computeBeadAges(future) = %+v", agesFuture)
	}
}

func TestVisibilityChildProgressAndBars(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	nonClosed := []Bead{
		{ID: "parent-1", Status: StatusInProgress},
		{ID: "parent-empty", Status: StatusInProgress},
		{ID: "child-open", Status: StatusOpen, Parent: "parent-1", UpdatedAt: now},
		{ID: "child-ip", Status: StatusInProgress, Dependencies: []Dependency{{DependsOn: "parent-1", Type: "parent-child"}}, UpdatedAt: now},
		// Self-parent edge must be ignored.
		{ID: "self-loop", Status: StatusInProgress, Parent: "self-loop"},
		// Stale open copy of child-done that also appears closed in the closed slice.
		{ID: "child-done-1", Status: StatusOpen, Parent: "parent-1", UpdatedAt: now.Add(-time.Hour)},
	}
	closed := []Bead{
		{ID: "child-done-1", Status: StatusClosed, Parent: "parent-1", UpdatedAt: now, ClosedAt: now},
		{ID: "child-done-2", Status: StatusClosed, Dependencies: []Dependency{{DependsOn: "parent-1", Type: "parent-child"}}, ClosedAt: now},
	}

	progMap := computeChildProgress(nonClosed, closed)
	if _, exists := progMap["parent-empty"]; exists {
		t.Fatalf("expected parent with 0 children omitted, got %+v", progMap["parent-empty"])
	}
	if _, exists := progMap["self-loop"]; exists {
		t.Fatalf("expected self-parent cycle ignored, got %+v", progMap["self-loop"])
	}

	p, ok := progMap["parent-1"]
	if !ok {
		t.Fatal("missing progress for parent-1")
	}
	if p.Done != 2 || p.Total != 4 || p.Open != 2 || p.Percent != 50 || p.WidthBucket != 50 || p.Label != "2/4" || p.Bar != "██░░░" {
		t.Fatalf("parent-1 progress = %+v, want 2/4 50%% w-50 ██░░░", p)
	}

	// Check boundary formatting for progress bar & CSS width buckets.
	barCases := []struct {
		done, total int
		wantBar     string
		wantBucket  int
	}{
		{0, 0, "", 0},
		{0, 4, "░░░░░", 0},
		{1, 50, "█░░░░", 10},
		{49, 50, "████░", 90},
		{4, 4, "█████", 100},
	}
	for _, tc := range barCases {
		if got := formatProgressBar(tc.done, tc.total, defaultProgressBarWidth); got != tc.wantBar {
			t.Errorf("formatProgressBar(%d,%d) = %q, want %q", tc.done, tc.total, got, tc.wantBar)
		}
		if got := progressWidthBucket(tc.done, tc.total); got != tc.wantBucket {
			t.Errorf("progressWidthBucket(%d,%d) = %d, want %d", tc.done, tc.total, got, tc.wantBucket)
		}
	}
}

func TestVisibilityLifecycleStages(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	readySHA := "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		name string
		th   Thread
		want string
	}{
		{
			name: "open bead has no in-progress stage",
			th:   Thread{Bead: Bead{ID: "t-open", Status: StatusOpen}},
			want: "",
		},
		{
			name: "working agent with no PR is coding",
			th: Thread{
				Bead:  Bead{ID: "t-code", Status: StatusInProgress},
				Agent: &Agent{Name: "t-code", Status: "working"},
			},
			want: StageCoding,
		},
		{
			name: "draft PR while agent working is coding",
			th: Thread{
				Bead:  Bead{ID: "t-draft", Status: StatusInProgress},
				Agent: &Agent{Name: "t-draft", Status: "working"},
				PR:    &PR{Number: 10, State: "OPEN", IsDraft: true},
			},
			want: StageCoding,
		},
		{
			name: "open PR with pending checks is CI",
			th: Thread{
				Bead:   Bead{ID: "t-ci", Status: StatusInProgress},
				Agent:  &Agent{Name: "t-ci", Status: "idle"},
				PR:     &PR{Number: 11, State: "OPEN"},
				Checks: Checks{Pending: 2, Passing: 3},
			},
			want: StageCI,
		},
		{
			name: "open PR with failing checks is failing",
			th: Thread{
				Bead:   Bead{ID: "t-fail", Status: StatusInProgress},
				Agent:  &Agent{Name: "t-fail", Status: "idle"},
				PR:     &PR{Number: 12, State: "OPEN"},
				Checks: Checks{Failing: []string{"unit"}},
			},
			want: StageFailing,
		},
		{
			name: "open non-draft PR waiting for review is review",
			th: Thread{
				Bead:   Bead{ID: "t-rev", Status: StatusInProgress},
				Agent:  &Agent{Name: "t-rev", Status: "idle"},
				PR:     &PR{Number: 13, State: "OPEN", ReviewDecision: "REVIEW_REQUIRED"},
				Checks: Checks{Passing: 4},
			},
			want: StageReview,
		},
		{
			name: "approved green PR ready to merge is ready",
			th: Thread{
				Bead:  Bead{ID: "t-ready", Status: StatusInProgress},
				Agent: &Agent{Name: "t-ready", Status: "idle"},
				PR: &PR{
					Number:         14,
					State:          "OPEN",
					ReviewDecision: "APPROVED",
					MergeState:     "CLEAN",
					HeadSHA:        readySHA,
					DetailsFresh:   true,
					Policy:         &MergePolicy{Allowed: true},
					Gate: &MergeGate{
						Head:   readySHA,
						Viewer: "author",
						Author: "author",
						At:     now,
						Reviews: []Review{{
							State:       "APPROVED",
							SubmittedAt: now.Add(-5 * time.Minute),
							CanPush:     true,
							Author: struct {
								Login string `json:"login"`
							}{Login: "reviewer"},
							Commit: struct {
								OID string `json:"oid"`
							}{OID: readySHA},
						}},
					},
				},
				Checks: Checks{Passing: 2},
			},
			want: StageReady,
		},
		{
			name: "merged PR with rolling-out label is rollout",
			th: Thread{
				Bead: Bead{ID: "t-roll", Status: StatusInProgress, Labels: []string{LabelRollingOut}},
				PR:   &PR{Number: 15, State: "MERGED"},
			},
			want: StageRollout,
		},
		{
			name: "active workflow run without label is rollout",
			th: Thread{
				Bead: Bead{ID: "t-run", Status: StatusInProgress},
				Runs: []Run{{Workflow: "deploy", Status: "in_progress"}},
			},
			want: StageRollout,
		},
		{
			name: "merged PR without rolling-out label is merged",
			th: Thread{
				Bead: Bead{ID: "t-merged", Status: StatusInProgress},
				PR:   &PR{Number: 16, State: "MERGED"},
			},
			want: StageMerged,
		},
	}

	for _, tc := range cases {
		if got := lifecycleStage(tc.th.derive()); got != tc.want {
			t.Errorf("%s: lifecycleStage = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestVisibilityNeedsYouSorting(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	rows := []boardRow{
		{bead: Bead{ID: "n-p2-new", Status: StatusNeedsMe, Priority: 2, UpdatedAt: now.Add(-5 * time.Minute)}},
		{bead: Bead{ID: "n-p1-old", Status: StatusNeedsMe, Priority: 1, UpdatedAt: now.Add(-3 * time.Hour)}},
		{bead: Bead{ID: "n-p1-new", Status: StatusNeedsMe, Priority: 1, UpdatedAt: now.Add(-15 * time.Minute)}},
		{bead: Bead{ID: "n-p1-zero", Status: StatusNeedsMe, Priority: 1}},
		{bead: Bead{ID: "n-crit-p3", Status: StatusNeedsMe, Priority: 3, UpdatedAt: now.Add(-2 * time.Hour), Notes: "CRITICAL: confirm action"}},
		{bead: Bead{ID: "n-p0-mid", Status: StatusNeedsMe, Priority: 0, UpdatedAt: now.Add(-1 * time.Hour)}},
		{bead: Bead{ID: "n-p1-tie-b", Status: StatusNeedsMe, Priority: 1, UpdatedAt: now.Add(-15 * time.Minute)}},
		{bead: Bead{ID: "n-p1-tie-a", Status: StatusNeedsMe, Priority: 1, UpdatedAt: now.Add(-15 * time.Minute)}},
	}

	sortNeedsYouBoardRows(rows)
	got := make([]string, len(rows))
	for i, r := range rows {
		got[i] = r.bead.ID
	}
	want := []string{
		"n-crit-p3",
		"n-p0-mid",
		"n-p1-new",
		"n-p1-tie-a",
		"n-p1-tie-b",
		"n-p1-old",
		"n-p1-zero",
		"n-p2-new",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("sortNeedsYouBoardRows =\n  %v\nwant\n  %v", got, want)
	}
}

func TestVisibilityStaleTriageClassification(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	d8 := now.Add(-8 * 24 * time.Hour)
	d10 := now.Add(-10 * 24 * time.Hour)
	d12 := now.Add(-12 * 24 * time.Hour)
	exact7 := now.Add(-7 * 24 * time.Hour)

	beads := []Bead{
		// Exactly 7d is NOT stale (>7d required).
		{ID: "t-exact7", Status: StatusOpen, Priority: 2, UpdatedAt: exact7, CreatedAt: exact7},
		// Fresh item is NOT stale.
		{ID: "t-fresh", Status: StatusInProgress, Priority: 1, UpdatedAt: now.Add(-2 * time.Hour)},
		// Closed item is NEVER in stale/triage.
		{ID: "t-closed", Status: StatusClosed, Priority: 2, UpdatedAt: d12},
		// Merged PR >7d -> close?.
		{ID: "t-merged", Status: StatusInProgress, Priority: 2, UpdatedAt: d10},
		// Flagged likely_stale via inbox -> close?.
		{ID: "t-likely", Status: StatusOpen, Priority: 3, UpdatedAt: d12},
		// Verified likely_stale via VerifyMark -> close?.
		{ID: "t-verify", Status: StatusOpen, Priority: 2, UpdatedAt: d8},
		// No agent + finished note signal -> close?.
		{ID: "t-done-note", Status: StatusInProgress, Priority: 2, UpdatedAt: d10, Notes: "Superseded by newer PR"},
		// All children closed -> close?.
		{ID: "t-all-done", Status: StatusInProgress, Priority: 2, UpdatedAt: d9(now)},
		{ID: "t-all-done.1", Status: StatusClosed, Parent: "t-all-done", ClosedAt: d8},
		// stale-rejected label forces prioritize even with VerifyMark.
		{ID: "t-rejected", Status: StatusOpen, Priority: 2, Labels: []string{LabelStaleRejected}, UpdatedAt: d12},
		// needs_me waiting >7d without merge -> prioritize.
		{ID: "t-needs", Status: StatusNeedsMe, Priority: 1, UpdatedAt: d10, Notes: "QUESTION: Proceed?\nOPTIONS:\n1. Yes\n2. No"},
		// Open PR waiting on review >7d -> prioritize.
		{ID: "t-review", Status: StatusInProgress, Priority: 2, UpdatedAt: d8},
		// Blocked >7d -> prioritize.
		{ID: "t-blocked", Status: StatusBlocked, Priority: 1, UpdatedAt: d12},
		// Open created >7d ago even if UpdatedAt was recent -> prioritize.
		{ID: "t-old-open", Status: StatusOpen, Priority: 1, CreatedAt: d10, UpdatedAt: now.Add(-time.Hour)},
		// Keep-open guard note blocks close? signal.
		{ID: "t-keep-note", Status: StatusInProgress, Priority: 2, UpdatedAt: d10, Notes: "Already merged part 1; remaining work keep open"},
	}

	st := TickerState{
		PRs: map[string]PR{
			"t-merged": {Number: 42, State: "MERGED"},
			"t-review": {Number: 43, State: "OPEN", ReviewDecision: "REVIEW_REQUIRED"},
		},
		Verified: map[string]VerifyMark{
			"t-verify":   {Line: "flag: duplicate"},
			"t-rejected": {Line: "close: merged"},
		},
	}
	inbox := []InboxItem{
		{Event: Event{Bead: "t-likely", Kind: EventLikelyStale, Summary: "likely stale"}},
	}
	agents := map[string]Agent{
		"t-review": {Name: "t-review", Status: "idle"},
	}
	progress := computeChildProgress(beads)

	items := collectStaleTriage(defaultConfig(), beads, agents, st, inbox, progress, now)
	byID := make(map[string]StaleTriageItem, len(items))
	for _, it := range items {
		byID[it.Bead.ID] = it
	}

	for _, excluded := range []string{"t-exact7", "t-fresh", "t-closed", "t-all-done.1"} {
		if _, ok := byID[excluded]; ok {
			t.Errorf("unexpected stale item %s: %+v", excluded, byID[excluded])
		}
	}

	wantSignals := map[string]struct {
		signal string
		reason string
		age    string
	}{
		"t-merged":    {TriageSignalClose, "PR #42 merged", "10d"},
		"t-likely":    {TriageSignalClose, "flagged likely stale", "12d"},
		"t-verify":    {TriageSignalClose, "flagged likely stale", "8d"},
		"t-done-note": {TriageSignalClose, "superseded, no agent", "10d"},
		"t-all-done":  {TriageSignalClose, "all 1/1 children done", "9d"},
		"t-rejected":  {TriageSignalPrioritize, "kept open (stale-rejected)", "12d"},
		"t-needs":     {TriageSignalPrioritize, "waiting on decision", "10d"},
		"t-review":    {TriageSignalPrioritize, "PR awaiting review", "8d"},
		"t-blocked":   {TriageSignalPrioritize, "blocked", "12d"},
		"t-old-open":  {TriageSignalPrioritize, "high priority open", "10d"},
		"t-keep-note": {TriageSignalPrioritize, "no agent", "10d"},
	}
	for id, want := range wantSignals {
		got, ok := byID[id]
		if !ok {
			t.Errorf("missing expected stale item %s", id)
			continue
		}
		if got.Signal != want.signal {
			t.Errorf("%s: signal = %q, want %q (reason=%q)", id, got.Signal, want.signal, got.Reason)
		}
		if !strings.Contains(got.Reason, want.reason) {
			t.Errorf("%s: reason = %q, want substring %q", id, got.Reason, want.reason)
		}
		if got.Age != want.age {
			t.Errorf("%s: age = %q, want %q", id, got.Age, want.age)
		}
	}

	// Verify deterministic ordering: all close? items precede prioritize items.
	seenPrioritize := false
	for _, it := range items {
		if it.Signal == TriageSignalPrioritize {
			seenPrioritize = true
		} else if seenPrioritize {
			t.Fatalf("close? item %s appeared after prioritize item in %+v", it.Bead.ID, items)
		}
	}

	// Custom >N days threshold (e.g. 3 days) includes the 7-day bead while still excluding fresh beads.
	custom := collectStaleTriageWithThreshold(defaultConfig(), beads, agents, st, inbox, progress, now, 3*24*time.Hour)
	foundExact7 := false
	for _, it := range custom {
		if it.Bead.ID == "t-exact7" {
			foundExact7 = true
		}
		if it.Bead.ID == "t-fresh" {
			t.Fatalf("custom 3d threshold unexpectedly included fresh bead: %+v", it)
		}
	}
	if !foundExact7 {
		t.Fatal("custom 3d threshold should include 7d-old bead t-exact7")
	}
}

func d9(now time.Time) time.Time { return now.Add(-9 * 24 * time.Hour) }
