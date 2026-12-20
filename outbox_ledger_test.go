package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type errWriter struct {
	err error
}

func (e errWriter) Write([]byte) (int, error) { return 0, e.err }

func TestOutboxLedgerReadOnlyMissingCreatesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)

	ledger, err := loadOutboxLedger()
	if err != nil {
		t.Fatalf("loadOutboxLedger: %v", err)
	}
	if len(ledger.Channels) != 0 {
		t.Fatalf("expected empty channels, got %+v", ledger.Channels)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("read-only load created state dir: err=%v", err)
	}
}

func TestOutboxLedgerNewRepeatDayCountAndHashChange(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	day1 := t0
	cand := OutboxCandidate{
		ItemID:      "task-1",
		Status:      "needs_you:user",
		ContentHash: outboxContentHash("QUESTION: ship stage A?"),
	}

	// Day 1: new item reported in full.
	ledger, err := loadOutboxLedger()
	if err != nil {
		t.Fatal(err)
	}
	eval := evaluateOutboxCandidate(ledger, OutboxSurfaceDigest, cand, day1)
	if eval.Delta != OutboxDeltaNew || eval.DayCount != 1 || eval.StillWaiting != "" {
		t.Fatalf("day 1 eval = %+v, want new/day1/empty", eval)
	}
	if _, err := commitOutboxSurface(OutboxSurfaceDigest, []OutboxCandidate{cand}, day1.UTC().Format(time.RFC3339Nano), true, day1); err != nil {
		t.Fatal(err)
	}

	// Verify file permissions and persisted fields.
	fi, err := os.Stat(outboxLedgerPath())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("ledger mode = %o, want 0600", fi.Mode().Perm())
	}
	ledger, err = loadOutboxLedger()
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := ledger.Channels[OutboxSurfaceDigest].Entries["task-1"]
	if !ok {
		t.Fatalf("missing digest entry after commit: %+v", ledger)
	}
	if entry.ItemID != "task-1" || entry.LastReportedStatus != cand.Status || entry.ContentHash != cand.ContentHash ||
		!entry.FirstReportedAt.Equal(day1.UTC()) || !entry.LastReportedAt.Equal(day1.UTC()) || entry.DayCount != 1 {
		t.Fatalf("persisted entry = %+v", entry)
	}
	// Desk channel stays independent.
	deskEval := evaluateOutboxCandidate(ledger, OutboxSurfaceDesk, cand, day1)
	if deskEval.Delta != OutboxDeltaNew {
		t.Fatalf("desk channel polluted by digest: %+v", deskEval)
	}

	// Day 2 (25h later): unchanged item collapses to "still waiting, day 2".
	day2 := day1.Add(25 * time.Hour)
	eval2 := evaluateOutboxCandidate(ledger, OutboxSurfaceDigest, cand, day2)
	if eval2.Delta != OutboxDeltaRepeat || eval2.DayCount != 2 || eval2.StillWaiting != "still waiting, day 2" {
		t.Fatalf("day 2 eval = %+v, want repeat/day2/'still waiting, day 2'", eval2)
	}
	if _, err := commitOutboxSurface(OutboxSurfaceDigest, []OutboxCandidate{cand}, day2.UTC().Format(time.RFC3339Nano), true, day2); err != nil {
		t.Fatal(err)
	}
	ledger, err = loadOutboxLedger()
	if err != nil {
		t.Fatal(err)
	}
	entry2 := ledger.Channels[OutboxSurfaceDigest].Entries["task-1"]
	if !entry2.FirstReportedAt.Equal(day1.UTC()) || !entry2.LastReportedAt.Equal(day2.UTC()) || entry2.DayCount != 2 {
		t.Fatalf("day 2 persisted entry = %+v", entry2)
	}

	// Day 3 (50h later): unchanged item advances to "still waiting, day 3".
	day3 := day1.Add(50 * time.Hour)
	eval3 := evaluateOutboxCandidate(ledger, OutboxSurfaceDigest, cand, day3)
	if eval3.Delta != OutboxDeltaRepeat || eval3.DayCount != 3 || eval3.StillWaiting != "still waiting, day 3" {
		t.Fatalf("day 3 eval = %+v, want repeat/day3/'still waiting, day 3'", eval3)
	}

	// Hash change re-surfaces full delta and resets day count to 1.
	changedHash := cand
	changedHash.ContentHash = outboxContentHash("QUESTION: ship stage B instead?")
	evalChanged := evaluateOutboxCandidate(ledger, OutboxSurfaceDigest, changedHash, day3)
	if evalChanged.Delta != OutboxDeltaChanged || evalChanged.DayCount != 1 || evalChanged.StillWaiting != "" {
		t.Fatalf("hash change eval = %+v, want changed/day1/empty", evalChanged)
	}
	if _, err := commitOutboxSurface(OutboxSurfaceDigest, []OutboxCandidate{changedHash}, day3.UTC().Format(time.RFC3339Nano), true, day3); err != nil {
		t.Fatal(err)
	}
	ledger, err = loadOutboxLedger()
	if err != nil {
		t.Fatal(err)
	}
	entryChanged := ledger.Channels[OutboxSurfaceDigest].Entries["task-1"]
	if !entryChanged.FirstReportedAt.Equal(day3.UTC()) || entryChanged.DayCount != 1 || entryChanged.ContentHash != changedHash.ContentHash {
		t.Fatalf("changed persisted entry = %+v", entryChanged)
	}

	// Status change also re-surfaces full delta.
	day4 := day3.Add(26 * time.Hour)
	changedStatus := changedHash
	changedStatus.Status = "needs_you:command"
	evalStatus := evaluateOutboxCandidate(ledger, OutboxSurfaceDigest, changedStatus, day4)
	if evalStatus.Delta != OutboxDeltaChanged || evalStatus.DayCount != 1 || evalStatus.StillWaiting != "" {
		t.Fatalf("status change eval = %+v, want changed/day1/empty", evalStatus)
	}
}

func TestOutboxLedgerCommitAfterDeliveryFailureLeavesPriorStateIntact(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	day1 := t0
	cand := OutboxCandidate{
		ItemID:      "task-1",
		Status:      "needs_me",
		ContentHash: outboxContentHash("initial"),
	}
	cursor1 := "0000000000000000100"

	// Failed first delivery must not create ledger file or cursor.
	err := deliverAndCommitOutbox(OutboxSurfaceDesk, []OutboxCandidate{cand}, cursor1, true, day1, func() error {
		return errors.New("network unreachable")
	})
	if err == nil {
		t.Fatal("expected delivery error")
	}
	if _, statErr := os.Stat(outboxLedgerPath()); !os.IsNotExist(statErr) {
		t.Fatalf("failed first delivery wrote ledger file: %v", statErr)
	}

	// Retry succeeds: now ledger and cursor commit.
	if err := deliverAndCommitOutbox(OutboxSurfaceDesk, []OutboxCandidate{cand}, cursor1, true, day1, func() error {
		return nil
	}); err != nil {
		t.Fatalf("retry delivery failed: %v", err)
	}
	before, err := os.ReadFile(outboxLedgerPath())
	if err != nil {
		t.Fatal(err)
	}

	// Day 2 failed delivery leaves prior ledger and cursor byte-identical.
	day2 := day1.Add(25 * time.Hour)
	cursor2 := "0000000000000000200"
	err = deliverAndCommitOutbox(OutboxSurfaceDesk, []OutboxCandidate{cand}, cursor2, true, day2, func() error {
		return errors.New("slack 503")
	})
	if err == nil {
		t.Fatal("expected day 2 delivery error")
	}
	afterFail, err := os.ReadFile(outboxLedgerPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, afterFail) {
		t.Fatalf("failed delivery mutated ledger:\nbefore:\n%s\nafter:\n%s", before, afterFail)
	}
	ledger, err := loadOutboxLedger()
	if err != nil {
		t.Fatal(err)
	}
	if got := ledger.Channels[OutboxSurfaceDesk].Cursor; got != cursor1 {
		t.Fatalf("cursor advanced on failed delivery: got %q, want %q", got, cursor1)
	}
	if got := ledger.Channels[OutboxSurfaceDesk].Entries["task-1"].DayCount; got != 1 {
		t.Fatalf("day_count advanced on failed delivery: got %d, want 1", got)
	}
}

func TestOutboxLedgerConcurrentCommitsAtomic(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 8 {
		wg.Go(func() {
			cand := OutboxCandidate{
				ItemID:      fmt.Sprintf("desk-%d", i),
				Status:      "needs_me",
				ContentHash: outboxContentHash(fmt.Sprintf("desk-%d", i)),
			}
			_, err := commitOutboxSurface(OutboxSurfaceDesk, []OutboxCandidate{cand}, fmt.Sprintf("%019d", i+1), false, t0.Add(time.Duration(i)*time.Minute))
			if err != nil {
				errs <- err
			}
		})
		wg.Go(func() {
			cand := OutboxCandidate{
				ItemID:      fmt.Sprintf("digest-%d", i),
				Status:      "needs_you:user",
				ContentHash: outboxContentHash(fmt.Sprintf("digest-%d", i)),
			}
			_, err := commitOutboxSurface(OutboxSurfaceDigest, []OutboxCandidate{cand}, t0.Add(time.Duration(i)*time.Minute).UTC().Format(time.RFC3339Nano), false, t0.Add(time.Duration(i)*time.Minute))
			if err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent commit error: %v", err)
	}

	ledger, err := loadOutboxLedger()
	if err != nil {
		t.Fatalf("loadOutboxLedger after concurrent commits: %v", err)
	}
	if len(ledger.Channels[OutboxSurfaceDesk].Entries) != 8 {
		t.Errorf("desk entries = %d, want 8", len(ledger.Channels[OutboxSurfaceDesk].Entries))
	}
	if len(ledger.Channels[OutboxSurfaceDigest].Entries) != 8 {
		t.Errorf("digest entries = %d, want 8", len(ledger.Channels[OutboxSurfaceDigest].Entries))
	}
}

func TestPreSurfaceRecheckDemonstrablyResolvedNonGuarded(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	pr42 := "https://github.com/acme/app/pull/42"
	pr43 := "https://github.com/acme/app/pull/43"
	run99 := "https://github.com/acme/app/actions/runs/99"

	t.Run("closed task clears stale non-RUN non-CRITICAL item", func(t *testing.T) {
		checker := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusClosed, CloseReason: "merged PR #42"}, nil
			},
		}
		res := evaluatePreSurface(PreSurfaceTarget{
			ItemID:   "task-closed",
			TaskID:   "task-closed",
			Kind:     "needs_me",
			Reason:   deskReasonDeadline,
			Question: "Waiting on PR #42 merge",
		}, checker)
		if !res.Resolved || res.Guarded {
			t.Fatalf("want resolved, got %+v", res)
		}
		if !strings.Contains(res.Evidence, "already closed") {
			t.Errorf("evidence = %q, want mention of closed task", res.Evidence)
		}
	})

	t.Run("merged PR clears non-RUN non-CRITICAL waiting item", func(t *testing.T) {
		checker := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42 + "\nWaiting on PR #42 merge"}, nil
			},
			LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
				return map[string]DigestPR{
					pr42: {Number: 42, URL: pr42, State: "MERGED"},
				}, 1, nil
			},
		}
		res := evaluatePreSurface(PreSurfaceTarget{
			ItemID:   "task-merged",
			TaskID:   "task-merged",
			Kind:     "needs_me",
			Question: "Waiting on PR #42 merge",
			PRURLs:   []string{pr42},
		}, checker)
		if !res.Resolved || res.Guarded {
			t.Fatalf("want resolved, got %+v", res)
		}
		if !strings.Contains(res.Evidence, "acme/app#42") || !strings.Contains(res.Evidence, "merged") {
			t.Errorf("evidence = %q, want PR merged", res.Evidence)
		}
	})

	t.Run("closed PR clears non-RUN non-CRITICAL waiting item", func(t *testing.T) {
		checker := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42 + "\nWaiting on PR #42"}, nil
			},
			LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
				return map[string]DigestPR{
					pr42: {Number: 42, URL: pr42, State: "CLOSED"},
				}, 1, nil
			},
		}
		res := evaluatePreSurface(PreSurfaceTarget{
			ItemID:   "task-pr-closed",
			TaskID:   "task-pr-closed",
			Kind:     "needs_me",
			Question: "Waiting on PR #42",
			PRURLs:   []string{pr42},
		}, checker)
		if !res.Resolved || !strings.Contains(res.Evidence, "closed") {
			t.Fatalf("want resolved closed PR, got %+v", res)
		}
	})

	t.Run("blocking check passed with no remaining wait clears item", func(t *testing.T) {
		for _, mergeState := range []string{"CLEAN", "HAS_HOOKS"} {
			checker := &PreSurfaceChecker{
				ShowTask: func(id string) (Task, error) {
					return Task{ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42 + "\nChecks failing on PR #42"}, nil
				},
				LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
					return map[string]DigestPR{
						pr42: {Number: 42, URL: pr42, State: "OPEN", Checks: "SUCCESS", ReviewDecision: "APPROVED", Mergeable: "MERGEABLE", MergeState: mergeState},
					}, 1, nil
				},
			}
			res := evaluatePreSurface(PreSurfaceTarget{
				ItemID:   "task-ci",
				TaskID:   "task-ci",
				Kind:     "needs_me",
				Question: "Checks failing on PR #42",
				PRURLs:   []string{pr42},
			}, checker)
			if !res.Resolved || !strings.Contains(res.Evidence, "checks passed") {
				t.Fatalf("mergeState=%s: want resolved passing checks, got %+v", mergeState, res)
			}
		}
	})

	t.Run("actions run passed with no remaining wait clears item", func(t *testing.T) {
		checker := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusNeedsMe, Notes: "Waiting on deploy " + run99}, nil
			},
			LookupRun: func(repo, id string) (Run, error) {
				return Run{ID: 99, Repo: repo, Status: "completed", Conclusion: "success"}, nil
			},
		}
		res := evaluatePreSurface(PreSurfaceTarget{
			ItemID:   "task-run-ok",
			TaskID:   "task-run-ok",
			Kind:     "needs_me",
			Question: "Waiting on deploy " + run99,
		}, checker)
		if !res.Resolved || !strings.Contains(res.Evidence, "#99") {
			t.Fatalf("want resolved actions run, got %+v", res)
		}
	})

	t.Run("partial resolution still has remaining wait so never clears", func(t *testing.T) {
		// 1. One PR merged, second PR still open.
		checkerTwoPRs := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42 + "\nPR: " + pr43}, nil
			},
			LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
				return map[string]DigestPR{
					pr42: {Number: 42, URL: pr42, State: "MERGED"},
					pr43: {Number: 43, URL: pr43, State: "OPEN", Checks: "PENDING"},
				}, 1, nil
			},
		}
		if res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-2pr", TaskID: "task-2pr", Kind: "needs_me"}, checkerTwoPRs); res.Resolved {
			t.Fatalf("cleared despite second open PR: %+v", res)
		}

		// 2. Checks green, but review still required.
		checkerReviewWait := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42}, nil
			},
			LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
				return map[string]DigestPR{
					pr42: {Number: 42, URL: pr42, State: "OPEN", Checks: "SUCCESS", ReviewDecision: "REVIEW_REQUIRED"},
				}, 1, nil
			},
		}
		if res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-rev", TaskID: "task-rev", Kind: "needs_me"}, checkerReviewWait); res.Resolved {
			t.Fatalf("cleared despite REVIEW_REQUIRED: %+v", res)
		}

		// 3. Merged PR, but task still has rolling-out label.
		checkerRolling := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusNeedsMe, Labels: []string{LabelRollingOut}, Notes: "PR: " + pr42}, nil
			},
			LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
				return map[string]DigestPR{
					pr42: {Number: 42, URL: pr42, State: "MERGED"},
				}, 1, nil
			},
		}
		if res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-roll", TaskID: "task-roll", Kind: "needs_me"}, checkerRolling); res.Resolved {
			t.Fatalf("cleared despite rolling-out label: %+v", res)
		}

		// 4. Merged PR, but noted Actions run failed.
		checkerFailedRun := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42 + "\nRun: " + run99}, nil
			},
			LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
				return map[string]DigestPR{
					pr42: {Number: 42, URL: pr42, State: "MERGED"},
				}, 1, nil
			},
			LookupRun: func(repo, id string) (Run, error) {
				return Run{ID: 99, Repo: repo, Status: "completed", Conclusion: "failure"}, nil
			},
		}
		if res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-failrun", TaskID: "task-failrun", Kind: "needs_me"}, checkerFailedRun); res.Resolved {
			t.Fatalf("cleared despite failed Actions run: %+v", res)
		}

		// 5. Open PR with green checks, but unsettled or empty MergeState / Mergeable fails closed.
		for _, badPR := range []struct {
			name string
			pr   DigestPR
		}{
			{"MergeState BLOCKED", DigestPR{Number: 42, URL: pr42, State: "OPEN", Checks: "SUCCESS", ReviewDecision: "APPROVED", Mergeable: "MERGEABLE", MergeState: "BLOCKED"}},
			{"MergeState UNKNOWN", DigestPR{Number: 42, URL: pr42, State: "OPEN", Checks: "SUCCESS", ReviewDecision: "APPROVED", Mergeable: "MERGEABLE", MergeState: "UNKNOWN"}},
			{"MergeState DRAFT", DigestPR{Number: 42, URL: pr42, State: "OPEN", Checks: "SUCCESS", ReviewDecision: "APPROVED", Mergeable: "MERGEABLE", MergeState: "DRAFT"}},
			{"MergeState empty", DigestPR{Number: 42, URL: pr42, State: "OPEN", Checks: "SUCCESS", ReviewDecision: "APPROVED", Mergeable: "MERGEABLE", MergeState: ""}},
			{"both Mergeable and MergeState empty", DigestPR{Number: 42, URL: pr42, State: "OPEN", Checks: "SUCCESS", ReviewDecision: "APPROVED"}},
			{"Mergeable UNKNOWN", DigestPR{Number: 42, URL: pr42, State: "OPEN", Checks: "SUCCESS", ReviewDecision: "APPROVED", Mergeable: "UNKNOWN", MergeState: "CLEAN"}},
		} {
			checkerBad := &PreSurfaceChecker{
				ShowTask: func(id string) (Task, error) {
					return Task{ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42}, nil
				},
				LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
					return map[string]DigestPR{pr42: badPR.pr}, 1, nil
				},
			}
			if res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-bad-pr", TaskID: "task-bad-pr", Kind: "needs_me"}, checkerBad); res.Resolved {
				t.Fatalf("%s: cleared despite unsettled merge state: %+v", badPR.name, res)
			}
		}

		// 6. Foreign task's branch PR referenced in notes never clears this task.
		checkerForeign := &PreSurfaceChecker{
			BranchPR: map[string]string{"task-other": pr42},
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusNeedsMe, Notes: "Related PR: " + pr42 + "\nWaiting on my own follow-up"}, nil
			},
			LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
				return map[string]DigestPR{pr42: {Number: 42, URL: pr42, State: "MERGED"}}, 1, nil
			},
		}
		if res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-me", TaskID: "task-me", Kind: "needs_me", PRURLs: []string{pr42}}, checkerForeign); res.Resolved {
			t.Fatalf("foreign task's branch PR cleared unrelated task: %+v", res)
		}
		digestTarget := preSurfaceTargetFromDigestItem(DigestItem{
			Task: Task{ID: "task-me", Status: StatusNeedsMe, Notes: "Related PR: " + pr42},
		}, map[string]string{"task-other": pr42})
		if len(digestTarget.PRURLs) != 0 {
			t.Fatalf("preSurfaceTargetFromDigestItem kept foreign branch PR: %v", digestTarget.PRURLs)
		}

		// 7. Unrecognized Actions run URL fails closed instead of skipping.
		checkerBadRun := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusNeedsMe, Notes: "Waiting on run"}, nil
			},
			LookupRun: func(repo, id string) (Run, error) {
				return Run{ID: 99, Status: "completed", Conclusion: "success"}, nil
			},
		}
		if res := evaluatePreSurface(PreSurfaceTarget{
			ItemID: "task-bad-run", TaskID: "task-bad-run", Kind: "needs_me",
			RunURLs: []string{"https://github.com/acme/app/actions/not-a-run"},
		}, checkerBadRun); res.Resolved || res.LookupErr == "" {
			t.Fatalf("unrecognized run URL must fail closed: %+v", res)
		}

		// 8. Open blocking task dependency or blocker lookup failure fails closed.
		checkerOpenDep := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				if id == "task-dep-open" {
					return Task{
						ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42,
						Dependencies: []Dependency{{DependsOn: "task-blk-1", Type: "blocks"}},
					}, nil
				}
				return Task{ID: id, Status: StatusInProgress}, nil
			},
			LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
				return map[string]DigestPR{pr42: {Number: 42, URL: pr42, State: "MERGED"}}, 1, nil
			},
		}
		if res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-dep-open", TaskID: "task-dep-open", Kind: "needs_me"}, checkerOpenDep); res.Resolved {
			t.Fatalf("cleared despite open blocking dependency: %+v", res)
		}
		checkerDepErr := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				if id == "task-dep-err" {
					return Task{
						ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42,
						Dependencies: []Dependency{{DependsOn: "task-blk-err", Type: "blocks"}},
					}, nil
				}
				return Task{}, errors.New("bd lookup error")
			},
			LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
				return map[string]DigestPR{pr42: {Number: 42, URL: pr42, State: "MERGED"}}, 1, nil
			},
		}
		if res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-dep-err", TaskID: "task-dep-err", Kind: "needs_me"}, checkerDepErr); res.Resolved || res.LookupErr == "" {
			t.Fatalf("blocker lookup error must fail closed: %+v", res)
		}
	})
}

func TestPreSurfaceRecheckHardGuardsFailClosed(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	pr42 := "https://github.com/acme/app/pull/42"
	run99 := "https://github.com/acme/app/actions/runs/99"

	// Checker that reports EVERYTHING closed/merged/green so any bypass of a hard guard fails immediately.
	allResolvedChecker := &PreSurfaceChecker{
		ShowTask: func(id string) (Task, error) {
			return Task{ID: id, Status: StatusClosed, CloseReason: "done", Notes: "PR: " + pr42}, nil
		},
		LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
			return map[string]DigestPR{pr42: {Number: 42, URL: pr42, State: "MERGED", Checks: "SUCCESS"}}, 1, nil
		},
		LookupRun: func(repo, id string) (Run, error) {
			return Run{ID: 99, Repo: repo, Status: "completed", Conclusion: "success"}, nil
		},
	}

	guardedCases := []struct {
		name      string
		target    PreSurfaceTarget
		wantGuard string
	}{
		{
			name: "RUN command reason",
			target: PreSurfaceTarget{
				ItemID: "task-run", TaskID: "task-run", Kind: "needs_me",
				Reason: needsMeGateRunCommand, Question: "RUN: aws sso login --profile admin",
			},
			wantGuard: "run_obligation",
		},
		{
			name: "RUN command wait state",
			target: PreSurfaceTarget{
				ItemID: "task-run2", TaskID: "task-run2", Kind: "needs_me",
				Waiting: WaitCommand, Command: "make deploy",
			},
			wantGuard: "run_obligation",
		},
		{
			name: "CRITICAL reason",
			target: PreSurfaceTarget{
				ItemID: "task-crit", TaskID: "task-crit", Kind: "needs_me",
				Reason: needsMeGateCritical, Question: "CRITICAL: drop production table?",
			},
			wantGuard: "critical",
		},
		{
			name: "declared stop line",
			target: PreSurfaceTarget{
				ItemID: "task-c8", TaskID: "task-c8", Kind: "needs_me",
				Stop: "production delete or stateful replace", Question: "Replace stateful cluster?",
			},
			wantGuard: "critical",
		},
		{
			name: "stop line in words",
			target: PreSurfaceTarget{
				ItemID: "task-c9", TaskID: "task-c9", Kind: "needs_me",
				Stop: "loosening agent settings", Question: "Loosen hook policy?",
			},
			wantGuard: "critical",
		},
		{
			name: "live approval prompt kind",
			target: PreSurfaceTarget{
				ItemID: "task-prompt", TaskID: "task-prompt", Kind: "prompt",
				Reason: deskReasonPrompt, Question: "Allow bash command?", ExpectHash: "h1",
			},
			wantGuard: "approval_prompt",
		},
		{
			name: "classifier denial prompt",
			target: PreSurfaceTarget{
				ItemID: "task-deny", TaskID: "task-deny", Kind: "prompt",
				Reason: deskReasonClassifierDenial, Stop: "classifier denial", Question: "Allow rm?",
			},
			wantGuard: "critical",
		},
		{
			name: "agent blocked waiting on prompt",
			target: PreSurfaceTarget{
				ItemID: "task-blk", TaskID: "task-blk", Kind: "agent_blocked",
				Reason: deskReasonAgentBlocked, Waiting: WaitPrompt, Agent: "blocked",
			},
			wantGuard: "approval_prompt",
		},
		{
			name: "layer 2 guard ask human gate",
			target: PreSurfaceTarget{
				ItemID: "l2-ask", Target: layer2Target, Kind: layer2DecisionKind,
				Reason: deskReasonLayer2GuardAsk, Question: "Approve Bash command?",
			},
			wantGuard: "human_gate",
		},
		{
			name: "safety alert human gate",
			target: PreSurfaceTarget{
				ItemID: "alert-1", TaskID: "task-alert", Kind: "alert",
				Reason: string(EventBreaker), Question: "Breaker tripped",
				Source: &DeskEventSource{File: "1-task-alert-breaker.json", Kind: EventBreaker, At: t0},
			},
			wantGuard: "human_gate",
		},
		{
			name: "stop-line reason",
			target: PreSurfaceTarget{
				ItemID: "task-lvl", TaskID: "task-lvl", Kind: "needs_me",
				Reason: needsMeGateStopLine, Question: "Apply production plan?",
				ExpectHash: "abcd1234",
			},
			wantGuard: "critical",
		},
		{
			name: "breaker reason",
			target: PreSurfaceTarget{
				ItemID: "task-max", TaskID: "task-max", Kind: "needs_me",
				Reason: needsMeGateBreaker, Question: "Apply shared infra plan?",
			},
			wantGuard: "human_gate",
		},
		{
			name: "unstructured free-text human gate reason",
			target: PreSurfaceTarget{
				ItemID: "task-free", TaskID: "task-free", Kind: "needs_me",
				Reason: needsMeGateNotStructured, Question: "Should we proceed?",
			},
			wantGuard: "human_gate",
		},
		{
			name: "unstructured CLASS 8 note without OPTIONS",
			target: PreSurfaceTarget{
				ItemID: "task-u8", TaskID: "task-u8", Kind: "needs_me",
				Question: "Delete production bucket?\nCLASS: 8 — prod delete",
			},
			wantGuard: "critical",
		},
		{
			name: "lowercase unstructured class 9 note without OPTIONS",
			target: PreSurfaceTarget{
				ItemID: "task-u9", TaskID: "task-u9", Kind: "needs_me",
				Question: "Loosen hook policy\nclass: 9 — settings change",
			},
			wantGuard: "critical",
		},
	}

	for _, tc := range guardedCases {
		t.Run(tc.name, func(t *testing.T) {
			res := evaluatePreSurface(tc.target, allResolvedChecker)
			if res.Resolved {
				t.Fatalf("HARD GUARD VIOLATION: cleared %s: %+v", tc.name, res)
			}
			if !res.Guarded || res.GuardKind != tc.wantGuard {
				t.Errorf("got guarded=%v kind=%q, want guarded=true kind=%q", res.Guarded, res.GuardKind, tc.wantGuard)
			}
		})
	}

	t.Run("live task with newly added RUN note is never cleared", func(t *testing.T) {
		checker := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusClosed, Notes: "RUN: aws sso login"}, nil
			},
		}
		res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-late-run", TaskID: "task-late-run", Kind: "needs_me"}, checker)
		if res.Resolved || !res.Guarded || res.GuardKind != "run_obligation" {
			t.Fatalf("expected run_obligation guard from live task, got %+v", res)
		}
	})

	t.Run("live task with newly added CRITICAL note is never cleared", func(t *testing.T) {
		checker := &PreSurfaceChecker{
			ShowTask: func(id string) (Task, error) {
				return Task{ID: id, Status: StatusClosed, Notes: "CRITICAL: confirm delete"}, nil
			},
		}
		res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-late-crit", TaskID: "task-late-crit", Kind: "needs_me"}, checker)
		if res.Resolved || !res.Guarded || res.GuardKind != "critical" {
			t.Fatalf("expected critical guard from live task, got %+v", res)
		}
	})

	t.Run("CLASS 8 structured note without CRITICAL prefix is hard-guarded", func(t *testing.T) {
		b := Task{
			ID:     "task-c8-note",
			Status: StatusNeedsMe,
			Notes:  "QUESTION: Delete cluster?\nOPTIONS:\n1. Delete\n2. Keep\nCLASS: 8 — prod delete",
		}
		res := evaluatePreSurface(preSurfaceTargetFromDigestItem(DigestItem{Task: b}, nil), allResolvedChecker)
		if res.Resolved || !res.Guarded || res.GuardKind != "critical" {
			t.Fatalf("expected critical guard for CLASS 8 digest note, got %+v", res)
		}
	})

	t.Run("unanswered critical question card is hard-guarded even if task closed", func(t *testing.T) {
		cardDir := tapTaskCardDir("task-card-crit")
		if err := os.MkdirAll(cardDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cardJSON := `{"version":1,"bead":"task-card-crit","question":"Delete volume?","critical":true,"hash":"abcd1234"}`
		if err := os.WriteFile(filepath.Join(cardDir, "question.json"), []byte(cardJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-card-crit", TaskID: "task-card-crit", Kind: "needs_me"}, allResolvedChecker)
		if res.Resolved || !res.Guarded || res.GuardKind != "critical" {
			t.Fatalf("expected critical guard from question card, got %+v", res)
		}
	})

	t.Run("open task with unstructured human questions is never cleared by merged PR", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			notes string
		}{
			{"uppercase QUESTION", "PR: " + pr42 + "\nQUESTION: one region first, or all at once?"},
			{"lowercase Question without ?", "PR: " + pr42 + "\nQuestion: hold deploy until tomorrow"},
			{"free-text question with ?", "PR: " + pr42 + "\nShould we wait for the schema migration?"},
			{"bare OPTIONS block without QUESTION", "PR: " + pr42 + "\nOPTIONS:\n1. Roll back\n2. Keep"},
			{"bare numbered choices", "PR: " + pr42 + "\n1. Roll back\n2. Keep"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				checker := &PreSurfaceChecker{
					ShowTask: func(id string) (Task, error) {
						return Task{ID: id, Status: StatusNeedsMe, Notes: tc.notes}, nil
					},
					LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
						return map[string]DigestPR{pr42: {Number: 42, URL: pr42, State: "MERGED"}}, 1, nil
					},
				}
				res := evaluatePreSurface(PreSurfaceTarget{
					ItemID: "app-ask", TaskID: "app-ask", Kind: "needs_me",
					Question: tc.notes, PRURLs: []string{pr42},
				}, checker)
				if res.Resolved || !res.Guarded || res.GuardKind != "human_gate" {
					t.Fatalf("%s: merged PR bypassed human question: %+v", tc.name, res)
				}
			})
		}
	})

	t.Run("livePreSurfaceChecker seeds blocked prompt guard from TickerState snapshots", func(t *testing.T) {
		st := TickerState{
			Threads: map[string]Snapshot{
				"task-snap-blk": {AgentStatus: "blocked", Pending: []string{"deadbeef"}},
			},
		}
		checker := livePreSurfaceChecker(Config{Repo: "/r"}, st, nil)
		checker.ShowTask = allResolvedChecker.ShowTask
		res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-snap-blk", TaskID: "task-snap-blk", Kind: "needs_me"}, checker)
		if res.Resolved || !res.Guarded || res.GuardKind != "approval_prompt" {
			t.Fatalf("ticker snapshot blocked worker was cleared: %+v", res)
		}
	})

	t.Run("live thread with active prompt is never cleared", func(t *testing.T) {
		checker := &PreSurfaceChecker{
			Threads: map[string]Thread{
				"task-live-prompt": {
					Task:   Task{ID: "task-live-prompt", Status: StatusNeedsMe},
					Agent:  &Agent{Name: "task-live-prompt", Status: "blocked"},
					Prompt: &ApprovalPrompt{Hash: "deadbeef", Lines: []string{"Approve write?"}},
				},
			},
			ShowTask: allResolvedChecker.ShowTask,
		}
		res := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-live-prompt", TaskID: "task-live-prompt", Kind: "needs_me"}, checker)
		if res.Resolved || !res.Guarded || res.GuardKind != "approval_prompt" {
			t.Fatalf("live approval prompt was cleared: %+v", res)
		}
	})

	t.Run("live lookup errors fail closed and keep item intact", func(t *testing.T) {
		// 1. ShowTask error.
		res1 := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-e1", TaskID: "task-e1", Kind: "needs_me"}, &PreSurfaceChecker{
			ShowTask: func(string) (Task, error) { return Task{}, errors.New("bd timeout") },
		})
		if res1.Resolved || res1.LookupErr == "" {
			t.Fatalf("ShowTask error must fail closed: %+v", res1)
		}

		// 2. LookupPRs error.
		res2 := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-e2", TaskID: "task-e2", Kind: "needs_me", PRURLs: []string{pr42}}, &PreSurfaceChecker{
			ShowTask:  func(id string) (Task, error) { return Task{ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42}, nil },
			LookupPRs: func([]string) (map[string]DigestPR, int, error) { return nil, 1, errors.New("gh rate limit") },
		})
		if res2.Resolved || res2.LookupErr == "" {
			t.Fatalf("LookupPRs error must fail closed: %+v", res2)
		}

		// 3. LookupPRs omits requested PR.
		res3 := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-e3", TaskID: "task-e3", Kind: "needs_me", PRURLs: []string{pr42}}, &PreSurfaceChecker{
			ShowTask:  func(id string) (Task, error) { return Task{ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42}, nil },
			LookupPRs: func([]string) (map[string]DigestPR, int, error) { return map[string]DigestPR{}, 1, nil },
		})
		if res3.Resolved || res3.LookupErr == "" {
			t.Fatalf("missing PR in response must fail closed: %+v", res3)
		}

		// 4. LookupRun error.
		res4 := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-e4", TaskID: "task-e4", Kind: "needs_me"}, &PreSurfaceChecker{
			ShowTask:  func(id string) (Task, error) { return Task{ID: id, Status: StatusNeedsMe, Notes: "Run: " + run99}, nil },
			LookupRun: func(string, string) (Run, error) { return Run{}, errors.New("gh 500") },
		})
		if res4.Resolved || res4.LookupErr == "" {
			t.Fatalf("LookupRun error must fail closed: %+v", res4)
		}

		// 5. Nil checker fails closed.
		res5 := evaluatePreSurface(PreSurfaceTarget{ItemID: "task-e5", TaskID: "task-e5", Kind: "needs_me"}, nil)
		if res5.Resolved {
			t.Fatalf("nil checker must fail closed: %+v", res5)
		}
	})
}

func TestDigestOutboxLedgerAndPreSurfaceEndToEnd(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	pr42 := "https://github.com/acme/app/pull/42"
	askNote := "QUESTION: ship region A first?"
	staleResolved := false
	livePRState := "OPEN"

	makeEnv := func() digestEnv {
		tasks := []Task{
			{ID: "task-ask", Title: "Pick rollout order", Status: StatusNeedsMe, Priority: 1, Notes: askNote, UpdatedAt: t0.Add(-2 * time.Hour)},
			{ID: "task-run", Title: "Refresh credentials", Status: StatusNeedsMe, Priority: 1, Notes: "RUN: aws sso login", UpdatedAt: t0.Add(-time.Hour)},
			{ID: "task-stale", Title: "Wait on PR 42", Status: StatusNeedsMe, Priority: 2, Notes: "PR: " + pr42 + "\nWaiting on PR #42 merge", UpdatedAt: t0.Add(-time.Hour)},
		}
		return digestEnv{
			open:    func() ([]Task, error) { return tasks, nil },
			closed:  func(time.Time) ([]Task, error) { return nil, nil },
			agents:  func() ([]Agent, error) { return nil, nil },
			ticker:  func() TickerState { return TickerState{} },
			snoozes: func() SnoozeState { return SnoozeState{} },
			lookup: func(urls []string) (map[string]DigestPR, int, error) {
				out := map[string]DigestPR{}
				for _, u := range urls {
					if u == pr42 {
						out[u] = DigestPR{Number: 42, URL: pr42, State: livePRState, Checks: "PENDING"}
					}
				}
				return out, 1, nil
			},
			show: func(id string) (Task, error) {
				if id == "task-stale" && staleResolved {
					return Task{ID: id, Title: "Wait on PR 42", Status: StatusClosed, CloseReason: "PR #42 merged"}, nil
				}
				for _, b := range tasks {
					if b.ID == id {
						return b, nil
					}
				}
				return Task{}, errors.New("not found")
			},
		}
	}

	var slackMsgs []string
	var failSlack bool
	deliv := digestDelivery{
		slack: func(msg string) error {
			if failSlack {
				return errors.New("slack timeout")
			}
			slackMsgs = append(slackMsgs, msg)
			return nil
		},
	}

	// Day 1: new items reported in full.
	var buf bytes.Buffer
	if err := runDigestWith(Config{Repo: "/r"}, makeEnv(), deliv, "slack", false, false, t0, &buf); err != nil {
		t.Fatalf("day 1 digest: %v", err)
	}
	md1, err := os.ReadFile(digestPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(md1), "QUESTION: ship region A first?") || !strings.Contains(string(md1), "RUN: aws sso login") {
		t.Fatalf("day 1 digest missing full prompts:\n%s", md1)
	}
	if strings.Contains(string(md1), "still waiting, day") {
		t.Fatalf("day 1 digest should not collapse new items:\n%s", md1)
	}
	ledger1, err := loadOutboxLedger()
	if err != nil {
		t.Fatal(err)
	}
	cursor1 := ledger1.Channels[OutboxSurfaceDigest].Cursor
	state1 := loadDigestState()

	// Day 2: delivery fails -> ledger and digest-state cursor MUST NOT advance.
	day2 := t0.Add(25 * time.Hour)
	failSlack = true
	if err := runDigestWith(Config{Repo: "/r"}, makeEnv(), deliv, "slack", false, false, day2, &buf); err == nil {
		t.Fatal("expected failed slack delivery error")
	}
	ledgerAfterFail, err := loadOutboxLedger()
	if err != nil {
		t.Fatal(err)
	}
	if ledgerAfterFail.Channels[OutboxSurfaceDigest].Cursor != cursor1 {
		t.Fatalf("digest cursor advanced on failed delivery: %q != %q", ledgerAfterFail.Channels[OutboxSurfaceDigest].Cursor, cursor1)
	}
	if ledgerAfterFail.Channels[OutboxSurfaceDigest].Entries["task-ask"].DayCount != 1 {
		t.Fatalf("day_count advanced on failed delivery: %+v", ledgerAfterFail.Channels[OutboxSurfaceDigest].Entries["task-ask"])
	}
	if !loadDigestState().At.Equal(state1.At) {
		t.Fatalf("digest-state.json advanced on failed delivery: %v != %v", loadDigestState().At, state1.At)
	}

	// Day 2 retry succeeds, and task-stale's PR #42 is now merged (live re-check clears it!).
	failSlack = false
	livePRState = "MERGED"
	slackMsgs = nil
	buf.Reset()
	if err := runDigestWith(Config{Repo: "/r"}, makeEnv(), deliv, "slack", false, true, day2, &buf); err != nil {
		t.Fatalf("day 2 retry digest: %v", err)
	}
	md2Bytes, err := os.ReadFile(digestPath())
	if err != nil {
		t.Fatal(err)
	}
	md2 := string(md2Bytes)
	if !strings.Contains(md2, "still waiting, day 2") {
		t.Fatalf("day 2 digest did not collapse unchanged repeat:\n%s", md2)
	}
	if strings.Contains(md2, "QUESTION: ship region A first?") {
		t.Fatalf("day 2 digest re-shouted unchanged QUESTION prompt:\n%s", md2)
	}
	if !strings.Contains(md2, "## Cleared on live re-check (1)") || !strings.Contains(md2, "task-stale") || !strings.Contains(md2, "merged") {
		t.Fatalf("day 2 digest missing pre-surface cleared note:\n%s", md2)
	}
	if len(slackMsgs) != 1 ||
		!strings.Contains(slackMsgs[0], "Still waiting:") ||
		!strings.Contains(slackMsgs[0], "still waiting, day 2") ||
		strings.Contains(slackMsgs[0], "\nNeeds you:\n") {
		t.Fatalf("day 2 slack summary unexpected:\n%v", slackMsgs)
	}
	// task-stale does belong in the message, under Changed, as the merge
	// that cleared it. It just must not be waiting on anyone.
	if _, rest, ok := strings.Cut(slackMsgs[0], "Still waiting:"); !ok {
		t.Fatalf("no Still waiting section:\n%s", slackMsgs[0])
	} else if stillPart, _, _ := strings.Cut(rest, "\n\n"); strings.Contains(stillPart, "task-stale") {
		t.Fatalf("cleared task-stale should not be under Still waiting:\n%s", slackMsgs[0])
	}
	var parsed digestJSON
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("day 2 digest JSON invalid: %v\n%s", err, buf.String())
	}
	if len(parsed.PreSurfaceResolved) != 1 || parsed.PreSurfaceResolved[0].Task != "task-stale" {
		t.Fatalf("JSON presurface_resolved = %+v", parsed.PreSurfaceResolved)
	}
	for _, it := range parsed.NeedsYou {
		if it.Task == "task-stale" {
			t.Fatalf("resolved task-stale still in JSON needs_you: %+v", parsed.NeedsYou)
		}
		if it.Task == "task-ask" && (it.OutboxDelta != OutboxDeltaRepeat || it.DayCount != 2 || it.StillWaiting != "still waiting, day 2") {
			t.Fatalf("task-ask JSON outbox metadata = %+v", it)
		}
	}

	// Day 3: question changes -> task-ask re-surfaces in FULL while task-run stays collapsed on day 3.
	day3 := t0.Add(50 * time.Hour)
	askNote = "QUESTION: ship region A and B together?"
	staleResolved = true
	slackMsgs = nil
	if err := runDigestWith(Config{Repo: "/r"}, makeEnv(), deliv, "slack", false, false, day3, &buf); err != nil {
		t.Fatalf("day 3 digest: %v", err)
	}
	md3Bytes, err := os.ReadFile(digestPath())
	if err != nil {
		t.Fatal(err)
	}
	md3 := string(md3Bytes)
	if !strings.Contains(md3, "QUESTION: ship region A and B together?") {
		t.Fatalf("day 3 digest did not re-surface changed question:\n%s", md3)
	}
	if !strings.Contains(md3, "**task-run**") || !strings.Contains(md3, "still waiting, day 3") {
		t.Fatalf("day 3 digest did not keep unchanged task-run collapsed on day 3:\n%s", md3)
	}
}

func TestDigestPreSurfaceClearedOnlyDoesNotPageOperator(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	pr42 := "https://github.com/acme/app/pull/42"
	// Seed an existing digest-state.json (!prev.At.IsZero()) so buildDigestFor
	// actively emits "needs you: ..." change lines on first appearance and
	// subsequent hourly cycles.
	if err := saveDigestState(digestState{
		At:    t0.Add(-time.Hour),
		Tasks: map[string]Section{"task-wip": SecInProgress},
		PRs:   map[string]DigestPR{pr42: {Number: 42, URL: pr42, State: "MERGED"}},
	}); err != nil {
		t.Fatal(err)
	}

	staleNotes := "PR: " + pr42 + "\nWaiting on PR #42 merge"
	makeEnv := func() digestEnv {
		return digestEnv{
			open: func() ([]Task, error) {
				return []Task{
					{ID: "task-wip", Title: "Background work", Status: StatusInProgress, Priority: 2, UpdatedAt: t0.Add(-time.Hour)},
					{ID: "task-stale", Title: "Wait on PR 42", Status: StatusNeedsMe, Priority: 2, Notes: staleNotes, UpdatedAt: t0.Add(-time.Hour)},
				}, nil
			},
			closed:  func(time.Time) ([]Task, error) { return nil, nil },
			agents:  func() ([]Agent, error) { return nil, nil },
			ticker:  func() TickerState { return TickerState{} },
			snoozes: func() SnoozeState { return SnoozeState{} },
			lookup: func(urls []string) (map[string]DigestPR, int, error) {
				return map[string]DigestPR{pr42: {Number: 42, URL: pr42, State: "MERGED"}}, 1, nil
			},
			show: func(id string) (Task, error) {
				if id == "task-stale" {
					return Task{ID: id, Title: "Wait on PR 42", Status: StatusNeedsMe, Notes: staleNotes}, nil
				}
				return Task{ID: id, Status: StatusInProgress}, nil
			},
		}
	}
	pages := 0
	deliv := digestDelivery{
		desktop: func(string, string) error { pages++; return nil },
	}
	var buf bytes.Buffer

	// Cycle 1: stale resolved item first appears with existing digest-state.json ->
	// cleared from Needs you AND pruned from the changes -> zero desktop page.
	if err := runDigestWith(Config{Repo: "/r"}, makeEnv(), deliv, "desktop", false, false, t0, &buf); err != nil {
		t.Fatalf("cycle 1 runDigestWith: %v", err)
	}
	if pages != 0 {
		t.Fatalf("cycle 1 paged desktop (%d times) despite pre-surface clearing", pages)
	}
	md1, err := os.ReadFile(digestPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(md1), "## Cleared on live re-check (1)") ||
		strings.Contains(string(md1), "## Needs you") ||
		strings.Contains(string(md1), "needs you: task-stale") {
		t.Fatalf("cycle 1 digest did not clear stale item cleanly:\n%s", md1)
	}

	// Cycle 2 (1h later): still-open cleared task must NOT re-emit "needs you:"
	// or re-page hourly.
	if err := runDigestWith(Config{Repo: "/r"}, makeEnv(), deliv, "desktop", false, false, t0.Add(time.Hour), &buf); err != nil {
		t.Fatalf("cycle 2 runDigestWith: %v", err)
	}
	if pages != 0 {
		t.Fatalf("cycle 2 re-paged desktop (%d times) for still-open cleared task", pages)
	}

	// Cycle 3 (2h later): a real human QUESTION arrives on task-stale ->
	// must NOT clear, must surface in full, and must page desktop.
	staleNotes = "PR: " + pr42 + "\nQUESTION: Should we roll back the deploy?"
	if err := runDigestWith(Config{Repo: "/r"}, makeEnv(), deliv, "desktop", false, false, t0.Add(2*time.Hour), &buf); err != nil {
		t.Fatalf("cycle 3 runDigestWith: %v", err)
	}
	if pages != 1 {
		t.Fatalf("cycle 3 pages = %d, want 1 when genuine question arrives", pages)
	}
	md3, err := os.ReadFile(digestPath())
	if err != nil {
		t.Fatal(err)
	}
	// The question appears in full under Needs you. The digest doesn't also
	// list a "needs you:" change line for it; --json still carries that event.
	if !strings.Contains(string(md3), "## Needs you (1)") || !strings.Contains(string(md3), "**task-stale**") ||
		!strings.Contains(string(md3), "QUESTION: Should we roll back the deploy?") {
		t.Fatalf("cycle 3 did not re-surface genuine question:\n%s", md3)
	}
}

func TestDeskOutboxLayer2StableItemIDAcrossSiblingDialogs(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	d1 := deskDecisionView{
		ID: "100-quartermaster-exec-decision_needed", Target: layer2Target,
		Kind: layer2DecisionKind, Reason: deskReasonLayer2GuardAsk,
		Question: "Allow git push?", ExpectHash: "aaaa1111", At: t0,
	}
	d2 := deskDecisionView{
		ID: "200-quartermaster-exec-decision_needed", Target: layer2Target,
		Kind: layer2DecisionKind, Reason: deskReasonLayer2Dialog,
		Question: "Confirm staging target?", ExpectHash: "bbbb2222", At: t0.Add(time.Hour),
	}

	// Day 1: d1 reported alone.
	cands1 := deskDecisionOutboxCandidates([]deskDecisionView{d1})
	if cands1[0].ItemID != "layer2:quartermaster-exec:aaaa1111" {
		t.Fatalf("d1 item_id = %q, want stable hash-qualified id", cands1[0].ItemID)
	}
	if _, err := commitOutboxSurface(OutboxSurfaceDesk, cands1, "0000000000000000100", true, t0); err != nil {
		t.Fatal(err)
	}

	// Day 2: sibling d2 opens alongside d1 -> d1 keeps its item_id and advances to day 2.
	ledger, err := loadOutboxLedger()
	if err != nil {
		t.Fatal(err)
	}
	annotated, _ := applyDeskOutboxLedger([]deskDecisionView{d1, d2}, ledger, t0.Add(25*time.Hour))
	if annotated[0].OutboxDelta != OutboxDeltaRepeat || annotated[0].DayCount != 2 || annotated[0].StillWaiting != "still waiting, day 2" {
		t.Fatalf("d1 day 2 eval with sibling = %+v, want repeat day 2", annotated[0])
	}
	if annotated[1].OutboxDelta != OutboxDeltaNew || annotated[1].DayCount != 1 {
		t.Fatalf("d2 eval = %+v, want new day 1", annotated[1])
	}
}

func TestDeskContextOutboxLedgerPreSurfaceAndCommitAfterDelivery(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorMode: coordinatorModeDelegated, Operator: "tj"}
	rec := 1
	pr42 := "https://github.com/acme/app/pull/42"

	gateEvent := DeskEventItem{
		DeskEvent: DeskEvent{
			Kind: DeskDecisionNeeded, Task: "task-gate", Key: "needs_me|task-gate|h1",
			Reason: needsMeGateStopLine, Stop: "production delete",
			Question:       "QUESTION: Apply plan v1?\nOPTIONS:\n1. Apply\n2. Hold",
			Options:        []InboxQuestionOption{{N: 1, Label: "Apply"}, {N: 2, Label: "Hold"}},
			Recommendation: &rec, ExpectHash: "h1", At: t0,
		},
		File: "100-task-gate-decision_needed.json",
	}
	runEvent := DeskEventItem{
		DeskEvent: DeskEvent{
			Kind: DeskDecisionNeeded, Task: "task-run", Key: "needs_me|task-run|r1",
			Reason: needsMeGateRunCommand, Question: "RUN: make migrate", At: t0.Add(time.Second),
		},
		File: "200-task-run-decision_needed.json",
	}
	staleEvent := DeskEventItem{
		DeskEvent: DeskEvent{
			Kind: DeskDecisionNeeded, Task: "task-stale", Key: "needs_me|task-stale|s1",
			Reason: deskReasonDeadline, Question: "Waiting on PR #42 merge", At: t0.Add(2 * time.Second),
		},
		File: "300-task-stale-decision_needed.json",
	}

	checker := &PreSurfaceChecker{
		ShowTask: func(id string) (Task, error) {
			if id == "task-stale" {
				return Task{ID: id, Status: StatusNeedsMe, Notes: "PR: " + pr42 + "\nWaiting on PR #42 merge"}, nil
			}
			return Task{ID: id, Status: StatusClosed}, nil // tries to clear gate/run — hard guard MUST block!
		},
		LookupPRs: func(urls []string) (map[string]DigestPR, int, error) {
			return map[string]DigestPR{pr42: {Number: 42, URL: pr42, State: "MERGED"}}, 1, nil
		},
	}

	// Day 1: full render, staleEvent cleared with factual note, gate+run preserved intact.
	var out1 bytes.Buffer
	in1 := deskContextInput{
		events:     []DeskEventItem{gateEvent, runEvent, staleEvent},
		preSurface: checker,
		now:        t0.Add(time.Minute),
	}
	if err := deskContextCmdWith(cfg, in1, false, &out1); err != nil {
		t.Fatalf("day 1 desk context: %v", err)
	}
	text1 := out1.String()
	// Exact three-section heading invariant preserved.
	var headings []string
	for _, l := range strings.Split(text1, "\n") {
		if strings.HasPrefix(l, "#") {
			headings = append(headings, l)
		}
	}
	if want := []string{"## Needs Your Decision", "## Delegations", "## Fleet Snapshot"}; !slices.Equal(headings, want) {
		t.Fatalf("headings = %q, want %q\n%s", headings, want, text1)
	}
	if !strings.Contains(text1, "QUESTION: Apply plan v1?") || !strings.Contains(text1, "options: 1. Apply") {
		t.Fatalf("day 1 desk missing full gate question:\n%s", text1)
	}
	if !strings.Contains(text1, "RUN: make migrate") {
		t.Fatalf("day 1 desk cleared RUN obligation:\n%s", text1)
	}
	if strings.Contains(text1, "Waiting on PR #42 merge") || !strings.Contains(text1, "cleared before surfacing") || !strings.Contains(text1, "acme/app#42") {
		t.Fatalf("day 1 desk did not clear stale PR wait with factual note:\n%s", text1)
	}

	// Day 2: failed delivery to stdout must NOT advance desk ledger or cursor.
	day2 := t0.Add(26 * time.Hour)
	ledgerBeforeFail, _ := loadOutboxLedger()
	in2 := in1
	in2.now = day2
	if err := deskContextCmdWith(cfg, in2, false, errWriter{err: errors.New("broken pipe")}); err == nil {
		t.Fatal("expected writer failure")
	}
	ledgerAfterFail, _ := loadOutboxLedger()
	if ledgerAfterFail.Channels[OutboxSurfaceDesk].Entries["needs_me:task-gate"].DayCount != 1 ||
		ledgerAfterFail.Channels[OutboxSurfaceDesk].Cursor != ledgerBeforeFail.Channels[OutboxSurfaceDesk].Cursor {
		t.Fatalf("failed desk render advanced ledger: before=%+v after=%+v", ledgerBeforeFail, ledgerAfterFail)
	}

	// Day 2 retry succeeds -> unchanged gate+run collapse to quiet "still waiting, day 2".
	var out2 bytes.Buffer
	if err := deskContextCmdWith(cfg, in2, false, &out2); err != nil {
		t.Fatalf("day 2 desk context: %v", err)
	}
	text2 := out2.String()
	if !strings.Contains(text2, "task-gate") || !strings.Contains(text2, "still waiting, day 2") {
		t.Fatalf("day 2 desk did not collapse unchanged item:\n%s", text2)
	}
	if strings.Contains(text2, "options: 1. Apply") {
		t.Fatalf("day 2 desk re-shouted full options for unchanged item:\n%s", text2)
	}

	// Day 3: gate question hash changes -> re-surfaces full options.
	day3 := t0.Add(50 * time.Hour)
	gateEventV2 := gateEvent
	gateEventV2.Question = "QUESTION: Apply plan v2?\nOPTIONS:\n1. Apply v2\n2. Hold"
	gateEventV2.Options = []InboxQuestionOption{{N: 1, Label: "Apply v2"}, {N: 2, Label: "Hold"}}
	gateEventV2.ExpectHash = "h2"
	in3 := deskContextInput{
		events:     []DeskEventItem{gateEventV2, runEvent},
		preSurface: checker,
		now:        day3,
	}
	var out3 bytes.Buffer
	if err := deskContextCmdWith(cfg, in3, false, &out3); err != nil {
		t.Fatalf("day 3 desk context: %v", err)
	}
	text3 := out3.String()
	if !strings.Contains(text3, "QUESTION: Apply plan v2?") || !strings.Contains(text3, "options: 1. Apply v2") {
		t.Fatalf("day 3 desk did not re-surface changed question:\n%s", text3)
	}
	if !strings.Contains(text3, "task-run") || !strings.Contains(text3, "still waiting, day 3") {
		t.Fatalf("day 3 desk did not keep unchanged task-run collapsed on day 3:\n%s", text3)
	}
}

func TestDeskDeltaDeliveryCommitAfterDeliveryAndPreSurface(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorMode: coordinatorModeDelegated, Operator: "tj"}
	rec := 1

	_, gateID := deskReadStore(t, DeskEvent{
		Kind: DeskDecisionNeeded, Task: "task-gate", Key: "needs_me|task-gate|h1",
		Reason: needsMeGateStopLine, Stop: "production delete",
		Question: "Apply staged update?", Options: []InboxQuestionOption{{N: 1, Label: "Yes"}, {N: 2, Label: "No"}},
		Recommendation: &rec, ExpectHash: "h1", At: t0,
	})
	_, staleID := deskReadStore(t, DeskEvent{
		Kind: DeskDecisionNeeded, Task: "task-closed", Key: "needs_me|task-closed|s1",
		Reason: deskReasonDeadline, Question: "Waiting for review", At: t0.Add(time.Second),
	})

	checker := &PreSurfaceChecker{
		ShowTask: func(id string) (Task, error) {
			if id == "task-closed" {
				return Task{ID: id, Status: StatusClosed, CloseReason: "shipped"}, nil
			}
			return Task{ID: id, Status: StatusNeedsMe}, nil
		},
	}

	// Failed delivery does not commit desk ledger or cursor.
	_, err := deliverDeskDelta(cfg, 0, deskReadDefaultLimit, checker, t0, func(doc deskReadDoc) error {
		return errors.New("delivery failed")
	})
	if err == nil {
		t.Fatal("expected delivery error")
	}
	if _, statErr := os.Stat(outboxLedgerPath()); !os.IsNotExist(statErr) {
		t.Fatalf("failed desk delta delivery created outbox ledger: %v", statErr)
	}

	// Successful delivery clears stale closed task and commits gate decision + cursor.
	doc1, err := deliverDeskDelta(cfg, 0, deskReadDefaultLimit, checker, t0, func(doc deskReadDoc) error {
		return nil
	})
	if err != nil {
		t.Fatalf("deliverDeskDelta: %v", err)
	}
	if len(doc1.Events) != 1 || doc1.Events[0].ID != gateID {
		t.Fatalf("want only gate event %s (stale %s cleared), got %+v", gateID, staleID, doc1.Events)
	}
	if len(doc1.PreSurfaceResolved) != 1 || doc1.PreSurfaceResolved[0].Task != "task-closed" {
		t.Fatalf("want presurface note for task-closed, got %+v", doc1.PreSurfaceResolved)
	}
	ledger, err := loadOutboxLedger()
	if err != nil {
		t.Fatal(err)
	}
	if ledger.Channels[OutboxSurfaceDesk].Cursor != doc1.NextSince {
		t.Fatalf("desk cursor = %q, want %q", ledger.Channels[OutboxSurfaceDesk].Cursor, doc1.NextSince)
	}

	// Day 2 read reflects quiet repeat from ledger without mutating state.
	day2 := t0.Add(25 * time.Hour)
	doc2, err := readDeskDeltaWith(cfg, 0, deskReadDefaultLimit, checker, day2)
	if err != nil {
		t.Fatalf("day 2 readDeskDeltaWith: %v", err)
	}
	if len(doc2.Events) != 1 || doc2.Events[0].Decision == nil || doc2.Events[0].Decision.OutboxDelta != OutboxDeltaRepeat || doc2.Events[0].Decision.DayCount != 2 {
		t.Fatalf("day 2 delta decision = %+v", doc2.Events)
	}
	rendered := renderDeskDelta(doc2, day2)
	if !strings.Contains(rendered, "still waiting, day 2") || !strings.Contains(rendered, "cleared before surfacing") {
		t.Fatalf("rendered day 2 desk delta:\n%s", rendered)
	}
}
