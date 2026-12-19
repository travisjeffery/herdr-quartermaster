package main

import (
	"strings"
	"testing"
	"time"
)

func TestSidebarTitleConciseWithPRAndRepo(t *testing.T) {
	b := task(StatusInProgress)
	b.Title = "Fix the login redirect loop on expired sessions"
	pr := openPR()
	pr.URL = "https://github.com/example/web/pull/128"
	pr.Number = 128
	got := sidebarTitle(thread(b, agent("working", 1), pr))
	if !strings.HasPrefix(got, "Fix the login redirect") || !strings.HasSuffix(got, "· web#128") {
		t.Errorf("sidebarTitle = %q, want concise title with web#128", got)
	}
	if len(got) > sidebarTitleMax+24 {
		t.Errorf("sidebarTitle too long: %q (%d bytes)", got, len(got))
	}
	if strings.Contains(got, "\n") {
		t.Errorf("sidebarTitle contains a newline: %q", got)
	}
}

func TestSidebarTitleLongRepoKeepsPRNumber(t *testing.T) {
	b := task(StatusInProgress)
	b.Title = "Fix the login redirect loop on expired sessions everywhere"
	pr := openPR()
	pr.URL = "https://github.com/example/a-very-long-repository-name/pull/128"
	pr.Number = 128
	got := sidebarTitle(thread(b, agent("working", 1), pr))
	if !strings.HasSuffix(got, "· a-very-long-repository-name#128") {
		t.Errorf("sidebarTitle = %q, want the PR suffix to survive truncation", got)
	}
	if len([]rune(got)) > sidebarTitleMax+24+1 { // +1 for the ellipsis rune
		t.Errorf("sidebarTitle too long: %q", got)
	}
}

func TestSidebarTitleRepoLabelAndBarePR(t *testing.T) {
	b := task(StatusInProgress)
	b.Labels = []string{"repo:api"}
	if got := sidebarTitle(thread(b, agent("idle", 1), nil)); got != "Fix the thing · api" {
		t.Errorf("repo-label title = %q, want %q", got, "Fix the thing · api")
	}
	b.Labels = nil
	if got := sidebarTitle(thread(b, agent("idle", 1), openPR())); got != "Fix the thing · PR #7" {
		t.Errorf("bare-PR title = %q, want %q", got, "Fix the thing · PR #7")
	}
	merged := Thread{Task: b, Agent: agent("done", 1), Merged: []PR{{Number: 9, State: "MERGED", URL: "https://github.com/example/api/pull/9", MergedAt: time.Now()}}}
	if got := sidebarTitle(merged); got != "Fix the thing · api#9" {
		t.Errorf("merged title = %q, want %q", got, "Fix the thing · api#9")
	}
}

func TestSidebarStatePlainEnglish(t *testing.T) {
	pr := openPR()
	pr.ReviewDecision = "APPROVED"
	if got := sidebarState(thread(task(StatusInProgress), agent("idle", 1), pr)); got != "in review · approved" {
		t.Errorf("approved state = %q, want %q", got, "in review · approved")
	}
	if got := sidebarState(thread(task(StatusInProgress), agent("working", 1), nil)); got != "working" {
		t.Errorf("working state = %q, want %q", got, "working")
	}
	if got := sidebarState(thread(task(StatusInProgress), agent("working", 1), openPR("build", "lint"))); got != "checks failing" {
		t.Errorf("failing state = %q, want the plain phrase without check names", got)
	}
}

// TestSidebarStateNeverLeaksMachinery feeds the card builder a thread
// carrying every kind of raw machinery text that used to reach the
// sidebar — policy reasons, merge blockers, gate detail, turn errors,
// check names — and requires none of it in either token.
func TestSidebarStateNeverLeaksMachinery(t *testing.T) {
	pr := openPR("Very Long Internal Check Name (report-only)")
	pr.URL = "https://github.com/example/web/pull/7"
	pr.Policy = &MergePolicy{Allowed: false, Reason: "task merge authorization unavailable per policy dump"}
	pr.Gate = &MergeGate{Head: "deadbeef", OpenThreads: 3}
	th := thread(task(StatusInProgress), agent("working", 1), pr)
	th.Profile = "internal-profile-name"
	th.Linear = "ENG-9999"
	th.Checks.IgnoredFailing = []string{"advisory verifier scan output"}
	th.Turn = &PiTurn{StopReason: "error", Error: "verifier said no: raw policy text"}
	title, state := sidebarTitle(th), sidebarState(th)
	for _, leak := range []string{
		"policy", "authorization", "blocked:", "current PR details",
		"verifier", "report-only", "advisory", "open threads",
		"L7", "internal-profile-name", "ENG-9999", "deadbeef", "raw",
	} {
		if strings.Contains(title, leak) || strings.Contains(state, leak) {
			t.Errorf("card leaked %q: title=%q state=%q", leak, title, state)
		}
	}
	if state != "checks failing" {
		t.Errorf("state = %q, want the single plain phrase %q", state, "checks failing")
	}
	if title != "Fix the thing · web#7" {
		t.Errorf("title = %q, want %q", title, "Fix the thing · web#7")
	}
}

func TestSidebarStateNeedsYouRunCommand(t *testing.T) {
	b := task(StatusNeedsMe)
	b.Notes = "QUESTION: pick one\nRUN: secret-internal-command --with-flags"
	got := sidebarState(thread(b, agent("idle", 1), nil))
	if got != "needs you · run command" {
		t.Errorf("state = %q, want %q", got, "needs you · run command")
	}
	if strings.Contains(got, "secret-internal-command") {
		t.Errorf("state leaked the command text: %q", got)
	}
}

func TestSidebarStateChildProgress(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		open   int
		closed int
		total  int
		want   string
	}{
		{"no children omitted", 0, 0, 0, "working"},
		{"closed and open gives done/total", 3, 2, 0, "working · 2/5"},
		{"total and open gives done/total", 3, 0, 5, "working · 2/5"},
		{"total equals open gives 0/N", 3, 0, 3, "working · 0/3"},
		{"all children closed", 0, 5, 5, "working · 5/5"},
		{"total only with zero open", 0, 0, 4, "working · 4/4"},
		{"only open count populated multiple", 3, 0, 0, "working · 3 tasks"},
		{"only open count populated single", 1, 0, 0, "working · 1 task"},
		{"inconsistent total clamped safely", 6, 0, 5, "working · 0/6"},
		{"negative counts ignored", -2, -1, 0, "working"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			th := thread(task(StatusInProgress), agent("working", 1), nil)
			th.OpenChildren = tc.open
			th.ClosedChildren = tc.closed
			th.TotalChildren = tc.total
			if got := sidebarStateAt(th, now); got != tc.want {
				t.Errorf("sidebarStateAt = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSidebarStateAge(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		updatedAt time.Time
		now       time.Time
		want      string
	}{
		{"zero updatedAt omitted", time.Time{}, now, "working"},
		{"zero now omitted", now.Add(-2 * time.Hour), time.Time{}, "working"},
		{"future updatedAt omitted", now.Add(5 * time.Minute), now, "working"},
		{"sub-minute omitted", now.Add(-45 * time.Second), now, "working"},
		{"minutes shown", now.Add(-15 * time.Minute), now, "working · 15m"},
		{"hours shown", now.Add(-2 * time.Hour), now, "working · 2h"},
		{"days shown", now.Add(-8 * 24 * time.Hour), now, "working · 8d"},
		{"weeks shown", now.Add(-21 * 24 * time.Hour), now, "working · 3w"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := task(StatusInProgress)
			b.UpdatedAt = tc.updatedAt
			th := thread(b, agent("working", 1), nil)
			if got := sidebarStateAt(th, tc.now); got != tc.want {
				t.Errorf("sidebarStateAt = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSidebarStateConservativeStale(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	t.Run("active working thread never marked stale", func(t *testing.T) {
		b := task(StatusInProgress)
		b.UpdatedAt = now.Add(-10 * 24 * time.Hour)
		th := thread(b, agent("working", 1), nil)
		th.LikelyStale = true
		if got := sidebarStateAt(th, now); got != "working · 10d" {
			t.Errorf("got %q, want %q", got, "working · 10d")
		}
	})

	t.Run("idle fresh vs past 24h vs likely stale", func(t *testing.T) {
		b := task(StatusInProgress)
		b.UpdatedAt = now.Add(-2 * time.Hour)
		if got := sidebarStateAt(thread(b, agent("idle", 1), nil), now); got != "idle · 2h" {
			t.Errorf("fresh idle = %q, want %q", got, "idle · 2h")
		}
		thLikely := thread(b, agent("idle", 1), nil)
		thLikely.LikelyStale = true
		if got := sidebarStateAt(thLikely, now); got != "idle · 2h · stale?" {
			t.Errorf("likely stale idle = %q, want %q", got, "idle · 2h · stale?")
		}
		b.UpdatedAt = now.Add(-8 * 24 * time.Hour)
		if got := sidebarStateAt(thread(b, agent("idle", 1), nil), now); got != "idle · 8d · stale?" {
			t.Errorf("old idle = %q, want %q", got, "idle · 8d · stale?")
		}
	})

	t.Run("no agent fresh vs past 24h", func(t *testing.T) {
		b := task(StatusInProgress)
		b.UpdatedAt = now.Add(-2 * time.Hour)
		if got := sidebarStateAt(thread(b, nil, nil), now); got != "no agent · 2h" {
			t.Errorf("fresh no agent = %q, want %q", got, "no agent · 2h")
		}
		b.UpdatedAt = now.Add(-3 * 24 * time.Hour)
		if got := sidebarStateAt(thread(b, nil, nil), now); got != "no agent · 3d · stale?" {
			t.Errorf("old no agent = %q, want %q", got, "no agent · 3d · stale?")
		}
	})

	t.Run("blocked threshold is 7d", func(t *testing.T) {
		b := task(StatusBlocked)
		b.UpdatedAt = now.Add(-3 * 24 * time.Hour)
		if got := sidebarStateAt(thread(b, nil, nil), now); got != "blocked · 3d" {
			t.Errorf("fresh blocked = %q, want %q", got, "blocked · 3d")
		}
		b.UpdatedAt = now.Add(-8 * 24 * time.Hour)
		if got := sidebarStateAt(thread(b, nil, nil), now); got != "blocked · 8d · stale?" {
			t.Errorf("old blocked = %q, want %q", got, "blocked · 8d · stale?")
		}
	})

	t.Run("needs you conservative over overnight wait", func(t *testing.T) {
		b := task(StatusNeedsMe)
		b.UpdatedAt = now.Add(-5 * time.Hour)
		if got := sidebarStateAt(thread(b, agent("idle", 1), nil), now); got != "needs you · 5h" {
			t.Errorf("overnight needs you = %q, want %q", got, "needs you · 5h")
		}
		b.UpdatedAt = now.Add(-26 * time.Hour)
		if got := sidebarStateAt(thread(b, agent("idle", 1), nil), now); got != "needs you · 26h · stale?" {
			t.Errorf("old needs you = %q, want %q", got, "needs you · 26h · stale?")
		}
	})
}

func TestSidebarStateConservativeStalePRsAndGuards(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	t.Run("fresh PR and recently reviewed PR not marked stale", func(t *testing.T) {
		b := task(StatusInProgress)
		b.UpdatedAt = now.Add(-3 * 24 * time.Hour)
		if got := sidebarStateAt(thread(b, agent("idle", 1), openPR()), now); got != "in review · 3d" {
			t.Errorf("3d review PR = %q, want %q", got, "in review · 3d")
		}

		b.UpdatedAt = now.Add(-10 * 24 * time.Hour)
		prWithReview := openPR()
		prWithReview.Reviews = []Review{{State: "COMMENTED", SubmittedAt: now.Add(-2 * 24 * time.Hour)}}
		if got := sidebarStateAt(thread(b, agent("idle", 1), prWithReview), now); got != "in review · 10d" {
			t.Errorf("recently reviewed PR = %q, want %q", got, "in review · 10d")
		}

		prWithCheck := openPR()
		prWithCheck.Checks = []Check{{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS", CompletedAt: now.Add(-24 * time.Hour).Format(time.RFC3339)}}
		if got := sidebarStateAt(thread(b, agent("idle", 1), prWithCheck), now); got != "in review · 10d" {
			t.Errorf("recently checked PR = %q, want %q", got, "in review · 10d")
		}

		if got := sidebarStateAt(thread(b, agent("idle", 1), openPR()), now); got != "in review · 10d · stale?" {
			t.Errorf("untouched 10d PR = %q, want %q", got, "in review · 10d · stale?")
		}
	})

	t.Run("pending checks and active runs suppress stale", func(t *testing.T) {
		b := task(StatusInProgress)
		b.UpdatedAt = now.Add(-10 * 24 * time.Hour)
		prPending := openPR()
		prPending.Checks = []Check{{Name: "ci", Status: "IN_PROGRESS"}}
		th := thread(b, agent("idle", 1), prPending)
		th.LikelyStale = true
		if got := sidebarStateAt(th, now); got != "in review · checks running · 10d" {
			t.Errorf("pending checks PR = %q, want %q", got, "in review · checks running · 10d")
		}

		thRun := thread(b, agent("idle", 1), nil)
		thRun.Runs = []Run{{Workflow: "deploy", Status: "in_progress"}}
		thRun.LikelyStale = true
		if got := sidebarStateAt(thRun, now); got != "idle · 10d" {
			t.Errorf("active run thread = %q, want %q", got, "idle · 10d")
		}
	})

	t.Run("merged and rolling out never marked stale", func(t *testing.T) {
		b := task(StatusInProgress)
		b.UpdatedAt = now.Add(-10 * 24 * time.Hour)
		mergedPR := &PR{Number: 7, State: "MERGED"}
		thMerged := thread(b, agent("idle", 1), mergedPR)
		thMerged.LikelyStale = true
		if got := sidebarStateAt(thMerged, now); got != "merged · 10d" {
			t.Errorf("merged = %q, want %q", got, "merged · 10d")
		}
		bRoll := b
		bRoll.Labels = []string{LabelRollingOut}
		thRoll := thread(bRoll, agent("idle", 1), mergedPR)
		thRoll.LikelyStale = true
		if got := sidebarStateAt(thRoll, now); got != "rolling out · 10d" {
			t.Errorf("rolling out = %q, want %q", got, "rolling out · 10d")
		}
	})

	t.Run("stale-rejected label suppresses stale hint", func(t *testing.T) {
		b := task(StatusInProgress)
		b.UpdatedAt = now.Add(-10 * 24 * time.Hour)
		b.Labels = []string{LabelStaleRejected}
		th := thread(b, agent("idle", 1), nil)
		th.LikelyStale = true
		if got := sidebarStateAt(th, now); got != "idle · 10d" {
			t.Errorf("stale-rejected = %q, want %q", got, "idle · 10d")
		}
	})
}

func TestSidebarStateOpeningWordsPreservedForColorRules(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	updated := now.Add(-2 * time.Hour)
	readyPR := openPR()
	readyPR.ReviewDecision = "APPROVED"
	readyPR.MergeState = "CLEAN"
	readyPR.Policy = &MergePolicy{Allowed: true}
	readyPR.Gate = &MergeGate{
		Head:   "abc",
		Viewer: "author",
		Author: "author",
		Reviews: []Review{{
			Author: struct {
				Login string `json:"login"`
			}{Login: "reviewer"},
			State:       "APPROVED",
			SubmittedAt: now.Add(-time.Hour),
			Commit: struct {
				OID string `json:"oid"`
			}{OID: "abc"},
			CanPush: true,
		}},
		At: now,
	}
	readyPR.HeadSHA = "abc"
	readyPR.DetailsFresh = true

	cases := []struct {
		name         string
		prefix       string
		wantProgress string
		closed       int
		open         int
		th           Thread
	}{
		{"needs you", "needs you", "2/5", 2, 3, func() Thread {
			b := task(StatusNeedsMe)
			b.UpdatedAt = updated
			return thread(b, agent("idle", 1), nil)
		}()},
		{"merged", "merged", "5/5", 5, 0, func() Thread {
			b := task(StatusInProgress)
			b.UpdatedAt = updated
			return thread(b, agent("idle", 1), &PR{Number: 7, State: "MERGED"})
		}()},
		{"ready to merge", "ready to merge", "2/5", 2, 3, func() Thread {
			b := task(StatusInProgress)
			b.UpdatedAt = updated
			return thread(b, agent("idle", 1), readyPR)
		}()},
		{"in review", "in review", "2/5", 2, 3, func() Thread {
			b := task(StatusInProgress)
			b.UpdatedAt = updated
			return thread(b, agent("idle", 1), openPR())
		}()},
		{"rolling out", "rolling out", "2/5", 2, 3, func() Thread {
			b := task(StatusInProgress)
			b.UpdatedAt = updated
			b.Labels = []string{LabelRollingOut}
			return thread(b, agent("idle", 1), &PR{Number: 7, State: "MERGED"})
		}()},
		{"checks failing", "checks failing", "2/5", 2, 3, func() Thread {
			b := task(StatusInProgress)
			b.UpdatedAt = updated
			return thread(b, agent("working", 1), openPR("build"))
		}()},
		{"idle", "idle", "2/5", 2, 3, func() Thread {
			b := task(StatusInProgress)
			b.UpdatedAt = updated
			return thread(b, agent("idle", 1), nil)
		}()},
		{"working", "working", "2/5", 2, 3, func() Thread {
			b := task(StatusInProgress)
			b.UpdatedAt = updated
			return thread(b, agent("working", 1), nil)
		}()},
		{"blocked", "blocked", "2/5", 2, 3, func() Thread { b := task(StatusBlocked); b.UpdatedAt = updated; return thread(b, nil, nil) }()},
		{"no agent", "no agent", "2/5", 2, 3, func() Thread { b := task(StatusInProgress); b.UpdatedAt = updated; return thread(b, nil, nil) }()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.th.ClosedChildren = tc.closed
			tc.th.OpenChildren = tc.open
			got := sidebarStateAt(tc.th, now)
			if !strings.HasPrefix(got, tc.prefix) {
				t.Errorf("got %q, want prefix %q", got, tc.prefix)
			}
			if !strings.Contains(got, tc.wantProgress) || !strings.Contains(got, "2h") {
				t.Errorf("got %q, want child progress %s and age 2h", got, tc.wantProgress)
			}
			if len([]rune(got)) > sidebarStateMax {
				t.Errorf("got %q exceeds sidebarStateMax (%d runes)", got, len([]rune(got)))
			}
		})
	}
}

func TestSidebarStateRespectsMaxAndKeepsPriorityTokens(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	b := task(StatusNeedsMe)
	b.UpdatedAt = now.Add(-10 * 24 * time.Hour)
	b.Notes = "RUN: apply-step"
	pr := openPR()
	pr.ReviewDecision = "CHANGES_REQUESTED"
	th := thread(b, agent("idle", 1), pr)
	th.ClosedChildren = 12
	th.OpenChildren = 12
	th.LikelyStale = true

	got := sidebarStateAt(th, now)
	if len([]rune(got)) > sidebarStateMax {
		t.Fatalf("got %q (%d runes), want <= %d", got, len([]rune(got)), sidebarStateMax)
	}
	if strings.Contains(got, "…") {
		t.Errorf("got %q was mid-word truncated instead of dropping lower-priority token cleanly", got)
	}
	want := "needs you · run command · changes requested · 12/24 · stale?"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	// Extreme child count drops both age and progress cleanly while keeping
	// the opening phrase, action, PR qualifier, and stale hint intact.
	thExtreme := thread(b, agent("idle", 1), pr)
	thExtreme.OpenChildren = 100000
	thExtreme.LikelyStale = true
	gotExtreme := sidebarStateAt(thExtreme, now)
	if len([]rune(gotExtreme)) > sidebarStateMax {
		t.Fatalf("extreme got %q (%d runes), want <= %d", gotExtreme, len([]rune(gotExtreme)), sidebarStateMax)
	}
	if gotExtreme != "needs you · run command · changes requested · stale?" {
		t.Errorf("extreme got %q", gotExtreme)
	}
}

func TestSidebarStateEnrichedNeverLeaksMachinery(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	b := task(StatusNeedsMe)
	b.UpdatedAt = now.Add(-8 * 24 * time.Hour)
	b.Notes = "QUESTION: verify https://internal.example/run/123\nRUN: secret-deploy --token=xyz\nlikely_stale: merged PR https://github.com/example/web/pull/99"
	pr := openPR()
	pr.URL = "https://github.com/example/web/pull/7"
	pr.ReviewDecision = "APPROVED"
	pr.Policy = &MergePolicy{Allowed: false, Reason: "task merge authorization unavailable per policy dump"}
	pr.Gate = &MergeGate{Head: "deadbeef", OpenThreads: 3}
	th := thread(b, agent("idle", 1), pr)
	th.ClosedChildren = 2
	th.OpenChildren = 3
	th.LikelyStale = true
	th.Profile = "internal-profile-name"
	th.Linear = "ENG-9999"
	th.Checks.IgnoredFailing = []string{"advisory verifier scan output"}
	th.Turn = &PiTurn{StopReason: "error", Error: "verifier said no: raw policy text"}

	got := sidebarStateAt(th, now)
	for _, leak := range []string{
		"likely_stale", "https://", "secret-deploy", "--token",
		"policy", "authorization", "verifier", "advisory",
		"open threads", "L7", "internal-profile-name", "ENG-9999", "deadbeef", "raw",
	} {
		if strings.Contains(got, leak) {
			t.Errorf("enriched state leaked %q: %q", leak, got)
		}
	}
	want := "needs you · run command · approved · 2/5 · 8d · stale?"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if len([]rune(got)) > sidebarStateMax {
		t.Errorf("got %q (%d runes) exceeds sidebarStateMax", got, len([]rune(got)))
	}
}

func TestChildCounts(t *testing.T) {
	tasks := []Task{
		{ID: "parent-1", Status: StatusInProgress},
		{ID: "parent-1.1", Status: StatusClosed, Parent: "parent-1"},
		{ID: "parent-1.2", Status: StatusClosed, Parent: "parent-1", Dependencies: []Dependency{{DependsOn: "parent-1", Type: "parent-child"}}},
		{ID: "parent-1.3", Status: StatusInProgress, Parent: "parent-1"},
		{ID: "child-via-dep", Status: StatusOpen, Dependencies: []Dependency{{DependsOn: "parent-1", Type: "parent-child"}}},
		{ID: "unrelated-blocked", Status: StatusOpen, Dependencies: []Dependency{{DependsOn: "parent-1", Type: "blocks"}}},
	}
	counts := childCounts(tasks)
	got := counts["parent-1"]
	if got.Closed != 2 || got.Open != 2 || got.Total() != 4 {
		t.Fatalf("childCounts[parent-1] = %+v (total %d), want closed=2 open=2 total=4", got, got.Total())
	}
	if len(counts) != 1 {
		t.Fatalf("unexpected extra parent entries: %+v", counts)
	}
}
