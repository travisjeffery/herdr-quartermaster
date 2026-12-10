package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func TestReviewVerifyDistillAndFrictionStores(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 16, 0, 0, 0, time.UTC)
	e := opxSetup(t, OperationalOptions{Now: func() time.Time { return now }})
	e.tasks(t, "task-20", "task-21", "task-old")

	// ReviewStore: save/get/list/delete with rounds and non-blocking WithLock.
	sha := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	loop := store.ReviewLoopState{
		Bead:            "task-20",
		ReviewerBead:    "task-21",
		State:           store.ReviewStatePending,
		CurrentRound:    2,
		LastHeadSHA:     sha2,
		UpdatedAt:       now,
		ReviewerRole:    "reviewer",
		ReviewerSpawned: true,
		MaxRounds:       -3,
		Rounds: []store.ReviewRound{
			{Round: 1, HeadSHA: sha, RequestedAt: now, Verdict: store.ReviewVerdictCannotMerge, VerdictAt: now,
				Findings: []store.ReviewFinding{{File: "a.go", Line: 3, Summary: "bug"}}, Later: []string{"docs"}},
			{Round: 2, HeadSHA: sha2, RequestedAt: now.Add(time.Minute), MatchedSecurityPaths: []string{"auth/"}},
		},
	}
	if err := e.reviews.Save(ctx, loop); err != nil {
		t.Fatalf("Reviews.Save: %v", err)
	}
	got, ok, err := e.reviews.Get(ctx, "task-20")
	if err != nil || !ok || got.LastHeadSHA != sha2 || got.Version != 1 || got.MaxRounds != 0 || got.ReviewerBead != "task-21" ||
		len(got.Rounds) != 2 || got.Rounds[0].Findings[0].Line != 3 || got.Rounds[0].Later[0] != "docs" ||
		!got.Rounds[0].VerdictAt.Equal(now) || !got.Rounds[1].VerdictAt.IsZero() || got.Rounds[1].Findings != nil ||
		got.Rounds[1].MatchedSecurityPaths[0] != "auth/" || got.SpawnedReviewers != nil || !got.EscalatedAt.IsZero() {
		t.Fatalf("Reviews.Get: %+v ok=%v err=%v", got, ok, err)
	}
	got.Rounds = got.Rounds[:1]
	got.State = store.ReviewStateEscalated
	got.EscalatedAt = now
	if err := e.reviews.Save(ctx, got); err != nil {
		t.Fatalf("Reviews.Save update: %v", err)
	}
	if again, _, err := e.reviews.Get(ctx, "task-20"); err != nil || len(again.Rounds) != 1 || again.State != store.ReviewStateEscalated || !again.EscalatedAt.Equal(now) {
		t.Fatalf("Reviews.Get after update: %+v err=%v", again, err)
	}
	dup := got
	dup.Rounds = []store.ReviewRound{{Round: 1, HeadSHA: sha, RequestedAt: now}, {Round: 2, HeadSHA: sha, RequestedAt: now}}
	if err := e.reviews.Save(ctx, dup); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate head round = %v, want ErrConflict", err)
	}
	badSHA := got
	badSHA.Rounds = []store.ReviewRound{{Round: 1, HeadSHA: "short", RequestedAt: now}}
	if err := e.reviews.Save(ctx, badSHA); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("bad head sha = %v, want ErrInvalidInput", err)
	}
	if after, _, err := e.reviews.Get(ctx, "task-20"); err != nil || len(after.Rounds) != 1 {
		t.Fatalf("failed save must roll back: %+v err=%v", after, err)
	}
	if err := e.reviews.Save(ctx, store.ReviewLoopState{Bead: "task-21", State: "bogus"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("bogus state = %v, want ErrInvalidInput", err)
	}
	if err := e.reviews.Save(ctx, store.ReviewLoopState{Bead: "no-such-task", State: store.ReviewStatePending}); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("unknown task = %v, want ErrTaskNotFound", err)
	}
	if _, _, err := e.reviews.Get(ctx, "../escape"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("Reviews.Get traversal = %v, want ErrInvalidInput", err)
	}
	if err := e.reviews.Save(ctx, store.ReviewLoopState{Bead: "task-21", State: store.ReviewStateCanMerge}); err != nil {
		t.Fatalf("Reviews.Save task-21: %v", err)
	}
	if list, err := e.reviews.List(ctx); err != nil || len(list) != 2 || list[0].Bead != "task-20" || len(list[0].Rounds) != 1 {
		t.Fatalf("Reviews.List: %+v err=%v", list, err)
	}
	// Cross-pool contention on ReviewStore.WithLock fails with ErrBusy.
	otherApp := e.pg.openRole(t, RoleApp)
	otherReviews := NewReviewStore(otherApp, OperationalOptions{Now: func() time.Time { return now }})
	if err := e.reviews.WithLock(ctx, "task-20", func() error {
		if err := e.reviews.WithLock(ctx, "task-20", func() error { return nil }); !errors.Is(err, store.ErrBusy) {
			t.Fatalf("nested ReviewStore.WithLock = %v, want ErrBusy", err)
		}
		if err := otherReviews.WithLock(ctx, "task-20", func() error { return nil }); !errors.Is(err, store.ErrBusy) {
			t.Fatalf("cross-pool ReviewStore.WithLock = %v, want ErrBusy", err)
		}
		// A different task's lock is independent.
		return otherReviews.WithLock(ctx, "task-21", func() error { return nil })
	}); err != nil {
		t.Fatalf("Reviews.WithLock: %v", err)
	}
	if err := e.reviews.Delete(ctx, "task-21"); err != nil {
		t.Fatalf("Reviews.Delete: %v", err)
	}
	if _, ok, err := e.reviews.Get(ctx, "task-21"); err != nil || ok {
		t.Fatalf("Reviews.Get after delete: ok=%v err=%v", ok, err)
	}
	roReviews := NewReviewStore(e.app, OperationalOptions{ReadOnly: true})
	if err := roReviews.Save(ctx, store.ReviewLoopState{Bead: "task-1"}); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly Reviews.Save = %v", err)
	}
	if err := roReviews.WithLock(ctx, "task-1", func() error { return nil }); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly Reviews.WithLock = %v", err)
	}

	// VerifyStore.
	if vst, err := e.verify.Load(ctx); err != nil || vst.Verified == nil || vst.VerifyRepos == nil || len(vst.Verified) != 0 {
		t.Fatalf("Verify.Load empty: %+v err=%v", vst, err)
	}
	mark := store.VerifyMark{Updated: now, FullAt: now, At: now, Line: "fresh", Refs: []string{"pr:1"}, Gone: []string{"pr:2"},
		FailedRun: &store.ActionRun{ID: 9, Status: "completed", CreatedAt: now},
		Evidence:  map[string]store.VerifyEvidence{"pr": {Class: "merged", Strong: true, Detail: "x"}},
		Rejected:  []string{"likely_stale"}, RejectedN: 1}
	if err := e.verify.PutMark(ctx, "task-20", mark); err != nil {
		t.Fatalf("Verify.PutMark: %v", err)
	}
	if m, ok, err := e.verify.GetMark(ctx, "task-20"); err != nil || !ok || m.Line != "fresh" || m.FailedRun == nil || m.FailedRun.ID != 9 ||
		!m.Evidence["pr"].Strong || m.Present != nil || m.Refs[0] != "pr:1" || m.RejectedN != 1 || !m.At.Equal(now) {
		t.Fatalf("Verify.GetMark: %+v ok=%v err=%v", m, ok, err)
	}
	if err := e.verify.PutMark(ctx, "no-such-task", mark); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("PutMark unknown task = %v, want ErrTaskNotFound", err)
	}
	if err := e.verify.PutMark(ctx, " ", mark); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("PutMark empty task = %v, want ErrInvalidInput", err)
	}
	if err := e.verify.PutRepo(ctx, "owner/repo", store.VerifyRepo{Head: sha, Searched: now}); err != nil {
		t.Fatalf("Verify.PutRepo: %v", err)
	}
	if repo, ok, err := e.verify.GetRepo(ctx, "owner/repo"); err != nil || !ok || repo.Head != sha || !repo.Searched.Equal(now) {
		t.Fatalf("Verify.GetRepo: %+v ok=%v err=%v", repo, ok, err)
	}
	if err := e.verify.Save(ctx, store.VerifyState{
		Verified:    map[string]store.VerifyMark{"task-old": {Line: "stale", Updated: now}},
		VerifyRepos: map[string]store.VerifyRepo{"other/repo": {Head: sha2, Searched: now}},
	}); err != nil {
		t.Fatalf("Verify.Save: %v", err)
	}
	if vst, err := e.verify.Load(ctx); err != nil || len(vst.Verified) != 1 || vst.Verified["task-old"].Line != "stale" || len(vst.VerifyRepos) != 1 {
		t.Fatalf("Verify.Load after Save: %+v err=%v", vst, err)
	}
	if err := e.verify.DeleteMark(ctx, "task-old"); err != nil {
		t.Fatalf("Verify.DeleteMark: %v", err)
	}
	if _, ok, err := e.verify.GetMark(ctx, "task-old"); err != nil || ok {
		t.Fatalf("Verify.GetMark after delete: ok=%v err=%v", ok, err)
	}
	// Saving an empty VerifyState clears every existing mark and repo.
	if err := e.verify.Save(ctx, store.VerifyState{}); err != nil {
		t.Fatalf("Verify.Save empty: %v", err)
	}
	if vst, err := e.verify.Load(ctx); err != nil || len(vst.Verified) != 0 || len(vst.VerifyRepos) != 0 {
		t.Fatalf("Verify.Load after empty Save: %+v err=%v", vst, err)
	}

	// DistillStore: upsert, sort order, scan watermark, replace by (kind, key).
	if st, ok, err := e.distill.Load(ctx); err != nil || ok || st.Proposals == nil || st.Version != 1 {
		t.Fatalf("Distill.Load empty: %+v ok=%v err=%v", st, ok, err)
	}
	mk := func(key, summary string, occ int) store.DistillProposal {
		return store.DistillProposal{Kind: store.DistillKindMemory, Status: store.DistillStatusPending, Class: 3, Signal: "lesson",
			NormalizedKey: key, Summary: summary, Occurrences: occ, FirstSeen: now, LastSeen: now,
			Action: store.DistillAction{MemoryKey: key, MemoryValue: summary}}
	}
	if err := e.distill.UpsertProposal(ctx, mk("key-low", "low count", 1)); err != nil {
		t.Fatalf("Distill.UpsertProposal 1: %v", err)
	}
	if err := e.distill.UpsertProposal(ctx, mk("key-high", "high count", 5)); err != nil {
		t.Fatalf("Distill.UpsertProposal 2: %v", err)
	}
	if err := e.distill.SetLastScanAt(ctx, now); err != nil {
		t.Fatalf("Distill.SetLastScanAt: %v", err)
	}
	pending, err := e.distill.ListProposals(ctx, store.DistillStatusPending)
	if err != nil || len(pending) != 2 || pending[0].NormalizedKey != "key-high" || pending[0].ID != store.DistillProposalID(store.DistillKindMemory, "key-high") {
		t.Fatalf("Distill.ListProposals order: %+v err=%v", pending, err)
	}
	updated := mk("key-low", "now approved", 2)
	updated.ID = "dp-custom"
	updated.Status = store.DistillStatusApproved
	updated.ApprovedAt, updated.ApprovedBy = now, "tj"
	if err := e.distill.UpsertProposal(ctx, updated); err != nil {
		t.Fatalf("Distill.UpsertProposal replace: %v", err)
	}
	st, ok, err := e.distill.Load(ctx)
	if err != nil || !ok || len(st.Proposals) != 2 || st.Proposals[0].Status != store.DistillStatusPending ||
		st.Proposals[1].ID != "dp-custom" || !st.LastScanAt.Equal(now) || st.Proposals[1].Action.MemoryValue != "now approved" {
		t.Fatalf("Distill.Load: %+v ok=%v err=%v", st, ok, err)
	}
	if p, ok, err := e.distill.GetProposal(ctx, "dp-custom"); err != nil || !ok || !p.ApprovedAt.Equal(now) || !p.AppliedAt.IsZero() {
		t.Fatalf("Distill.GetProposal: %+v ok=%v err=%v", p, ok, err)
	}
	if err := e.distill.WithLock(ctx, func() error {
		cur, _, err := e.distill.Load(ctx)
		if err != nil {
			return err
		}
		cur.Proposals = cur.Proposals[:1]
		return e.distill.Save(ctx, cur)
	}); err != nil {
		t.Fatalf("Distill.WithLock Save: %v", err)
	}
	if all, err := e.distill.ListProposals(ctx, ""); err != nil || len(all) != 1 {
		t.Fatalf("Distill.ListProposals after save: %+v err=%v", all, err)
	}
	badP := mk("key-bad", "bad", 1)
	badP.Kind = "nope"
	if err := e.distill.UpsertProposal(ctx, badP); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("UpsertProposal bad kind = %v, want ErrInvalidInput", err)
	}
	if err := e.distill.UpsertProposal(ctx, store.DistillProposal{}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("UpsertProposal empty = %v, want ErrInvalidInput", err)
	}

	// Concurrent Save vs Save and Save vs UpsertProposal/SetLastScanAt must be
	// serialized by the transaction advisory lock so full-replace Save never
	// resurrects pruned rows or fails with spurious ErrConflict.
	if err := e.distill.Save(ctx, store.DistillState{
		Proposals: []store.DistillProposal{mk("seed-a", "a", 1), mk("seed-b", "b", 1)},
	}); err != nil {
		t.Fatalf("Distill.Save seed: %v", err)
	}
	const saveRacers = 8
	var saveWG sync.WaitGroup
	saveStart := make(chan struct{})
	for i := range saveRacers {
		saveWG.Add(1)
		go func(idx int) {
			defer saveWG.Done()
			<-saveStart
			for round := range 4 {
				key := fmt.Sprintf("only-writer-%d-%d", idx, round)
				if err := e.distill.Save(ctx, store.DistillState{
					LastScanAt: now.Add(time.Duration(idx) * time.Second),
					Proposals:  []store.DistillProposal{mk(key, key, 1)},
				}); err != nil {
					t.Errorf("concurrent Distill.Save(%d,%d): %v", idx, round, err)
					return
				}
			}
		}(i)
	}
	close(saveStart)
	saveWG.Wait()
	afterSaves, err := e.distill.ListProposals(ctx, "")
	if err != nil || len(afterSaves) != 1 {
		t.Fatalf("concurrent Distill.Save resurrected rows: got %d (%+v), err=%v, want exactly 1", len(afterSaves), afterSaves, err)
	}
	var mixWG sync.WaitGroup
	mixStart := make(chan struct{})
	for i := range 6 {
		mixWG.Add(1)
		go func(idx int) {
			defer mixWG.Done()
			<-mixStart
			for round := range 4 {
				switch idx % 3 {
				case 0:
					if err := e.distill.Save(ctx, store.DistillState{
						LastScanAt: now.Add(time.Duration(round) * time.Second),
						Proposals:  []store.DistillProposal{mk("shared-key", fmt.Sprintf("save-%d-%d", idx, round), round+1)},
					}); err != nil {
						t.Errorf("mixed Distill.Save: %v", err)
						return
					}
				case 1:
					if err := e.distill.UpsertProposal(ctx, mk("shared-key", fmt.Sprintf("upsert-%d-%d", idx, round), round+1)); err != nil {
						t.Errorf("mixed Distill.UpsertProposal: %v", err)
						return
					}
				case 2:
					if err := e.distill.SetLastScanAt(ctx, now.Add(time.Duration(round)*time.Minute)); err != nil {
						t.Errorf("mixed Distill.SetLastScanAt: %v", err)
						return
					}
				}
			}
		}(i)
	}
	close(mixStart)
	mixWG.Wait()
	if afterMix, err := e.distill.ListProposals(ctx, ""); err != nil || len(afterMix) != 1 || afterMix[0].NormalizedKey != "shared-key" {
		t.Fatalf("mixed concurrent distill state: %+v err=%v", afterMix, err)
	}

	// FrictionStore: record with redaction, list filtering and limit.
	rec, redacted, err := e.friction.Record(ctx, store.FrictionInput{Category: store.FrictionCategoryCI,
		Summary: "CI failed with Bearer tok-secret-999999999", Bead: "task-20", Source: "cli", At: now})
	if err != nil || !redacted || strings.Contains(rec.Summary, "tok-secret") || rec.Version != 1 {
		t.Fatalf("Friction.Record: %+v redacted=%v err=%v", rec, redacted, err)
	}
	var stored string
	if err := e.admin.Pool().QueryRow(ctx, `SELECT summary FROM qm_core.friction_reports`).Scan(&stored); err != nil || strings.Contains(stored, "tok-secret") {
		t.Fatalf("stored friction summary %q err=%v", stored, err)
	}
	if _, _, err := e.friction.Record(ctx, store.FrictionInput{Category: store.FrictionCategoryEnv, Summary: "flaky dns", Source: "cli"}); err != nil {
		t.Fatalf("Friction.Record 2: %v", err)
	}
	if err := e.friction.AppendRaw(ctx, store.FrictionRecord{Category: store.FrictionCategoryCI, Summary: "raw", Bead: "task-20", At: now.Add(time.Minute), Fingerprint: "fr-x"}); err != nil {
		t.Fatalf("Friction.AppendRaw: %v", err)
	}
	if _, _, err := e.friction.Record(ctx, store.FrictionInput{Category: "bogus", Summary: "x"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("Friction.Record bad category = %v, want ErrInvalidInput", err)
	}
	if _, _, err := e.friction.Record(ctx, store.FrictionInput{Category: store.FrictionCategoryCI, Summary: "x", Bead: "no-such-task"}); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("Friction.Record unknown task = %v, want ErrTaskNotFound", err)
	}
	list, err := e.friction.List(ctx, store.FrictionFilter{Category: " CI ", Bead: "task-20"})
	if err != nil || len(list) != 2 || list[0].Fingerprint != rec.Fingerprint || list[1].Summary != "raw" {
		t.Fatalf("Friction.List: %+v err=%v", list, err)
	}
	if last, err := e.friction.List(ctx, store.FrictionFilter{Limit: 1}); err != nil || len(last) != 1 || last[0].Summary != "raw" {
		t.Fatalf("Friction.List limit: %+v err=%v", last, err)
	}
	if since, err := e.friction.List(ctx, store.FrictionFilter{Since: now.Add(30 * time.Second)}); err != nil || len(since) != 1 {
		t.Fatalf("Friction.List since: %+v err=%v", since, err)
	}
	// Sub-microsecond Since rounds up so records strictly before Since are excluded.
	if sinceSub, err := e.friction.List(ctx, store.FrictionFilter{Since: now.Add(500 * time.Nanosecond)}); err != nil || len(sinceSub) != 1 || sinceSub[0].Summary != "raw" {
		t.Fatalf("Friction.List sub-microsecond since: %+v err=%v", sinceSub, err)
	}
	roFriction := NewFrictionStore(e.app, OperationalOptions{ReadOnly: true})
	if _, _, err := roFriction.Record(ctx, store.FrictionInput{Category: store.FrictionCategoryCI, Summary: "x"}); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly Friction.Record = %v", err)
	}
}
