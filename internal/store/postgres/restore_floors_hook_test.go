package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func seedAcquireLease(t *testing.T, ops *OpsStore, resource, id, bead string, at time.Time) int64 {
	t.Helper()
	ctx := context.Background()
	n, err := ops.NextLeaseFence(ctx, resource)
	if err != nil {
		t.Fatal(err)
	}
	l := store.ResourceLease{
		V: 1, ID: id, Resource: resource, Holder: store.LeaseHolder{Bead: bead},
		Fencing: n, State: "held", TTLSeconds: 3600, AcquiredAt: at, ExpiresAt: at.Add(time.Hour),
	}
	if err := ops.SaveLease(ctx, l); err != nil {
		t.Fatal(err)
	}
	ev := store.ResourceLeaseEvent{
		V: 1, At: at, Event: "acquired", Lease: id, Resource: resource, Holder: bead, Fencing: n,
	}
	if err := ops.AppendLeaseEvent(ctx, resource, ev); err != nil {
		t.Fatal(err)
	}
	return n
}

func seedReleaseLease(t *testing.T, ops *OpsStore, resource, id, bead string, fencing int64, at time.Time) {
	t.Helper()
	ctx := context.Background()
	ended := at
	l := store.ResourceLease{
		V: 1, ID: id, Resource: resource, Holder: store.LeaseHolder{Bead: bead},
		Fencing: fencing, State: "released", TTLSeconds: 3600, AcquiredAt: at, ExpiresAt: at.Add(time.Hour),
		EndedAt: &ended, EndReason: "released",
	}
	if err := ops.SaveLease(ctx, l); err != nil {
		t.Fatal(err)
	}
	ev := store.ResourceLeaseEvent{
		V: 1, At: at, Event: "released", Lease: id, Resource: resource, Holder: bead, Fencing: fencing, Reason: "released",
	}
	if err := ops.AppendLeaseEvent(ctx, resource, ev); err != nil {
		t.Fatal(err)
	}
}

func fenceAndRecordFrontier(t *testing.T, ctx context.Context, admin *DB, journal *ReopenJournal) Barrier {
	t.Helper()
	r := newTestReopener(t, admin, journal)
	b, err := r.Fence(ctx, "before failure")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.RecordFrontier(ctx); err != nil {
		t.Fatal(err)
	}
	return b
}

// Acceptance 1 end to end: dump at fencing 1, release and re-acquire at
// fencing 2, restore. A behind-frontier restore (fencing 1) is refused; an
// exact-frontier restore verifies and releases through the default
// RestoreFloorsHook, retiring lease-b and raising the counter so the next
// post-restore acquire issues a token >= 3 (strictly above 1 and 2).
func TestRestoreFloorsEndToEndLeaseFencing(t *testing.T) {
	ctx := reopenCtx(t)
	src := startEphemeralPG(t, pgClusterOpts{})
	srcAdmin := src.migrateAndSeedIdentity(t)
	seed := newReopenSeed(t, src)
	seed.task(t, "task-a")
	seed.task(t, "task-b")
	now := time.Now().UTC().Truncate(time.Second)

	first := seedAcquireLease(t, seed.ops, "deploy:svc", "lease-a", "task-a", now)
	if first != 1 {
		t.Fatalf("first fencing token = %d, want 1", first)
	}
	backupAt1 := pgDumpArchive(t, src)

	seedReleaseLease(t, seed.ops, "deploy:svc", "lease-a", "task-a", first, now.Add(time.Second))
	second := seedAcquireLease(t, seed.ops, "deploy:svc", "lease-b", "task-b", now.Add(2*time.Second))
	if second != 2 {
		t.Fatalf("second fencing token = %d, want 2", second)
	}

	journal := newReopenJournal(t, src)
	b := fenceAndRecordFrontier(t, ctx, srcAdmin, journal)
	backupAt2 := pgDumpArchive(t, src)

	t.Run("behind-frontier dump at fencing 1 stays fenced", func(t *testing.T) {
		_, dstAdmin := restoreInPlace(t, src, backupAt1)
		tr := newTestReopener(t, dstAdmin, journal, RestoreFloorsHook{})
		tb, err := tr.Fence(ctx, "private restore target")
		if err != nil {
			t.Fatal(err)
		}
		rep, err := tr.Verify(ctx)
		if !errors.Is(err, ErrReopenRefused) || rep.OK || len(rep.Hooks) != 1 || rep.Hooks[0].OK {
			t.Fatalf("behind-frontier restore must refuse: report=%+v err=%v", rep, err)
		}
		if !strings.Contains(rep.Hooks[0].Error, "qm_core.resource_leases") {
			t.Fatalf("expected resource_leases mismatch in hook error: %s", rep.Hooks[0].Error)
		}
		if _, err := tr.Release(ctx, tb.ID); !errors.Is(err, ErrReopenRefused) {
			t.Fatalf("behind-frontier release must refuse: %v", err)
		}
	})

	t.Run("frontier restore releases and raises fencing above 2", func(t *testing.T) {
		dst, dstAdmin := restoreInPlace(t, src, backupAt2)
		tr := newTestReopener(t, dstAdmin, journal, RestoreFloorsHook{})
		if _, err := tr.Fence(ctx, "private restore target"); err != nil {
			t.Fatal(err)
		}
		if rep, err := tr.Verify(ctx); err != nil || !rep.OK {
			t.Fatalf("Verify at frontier: report=%+v err=%v", rep, err)
		}
		rel, err := tr.Release(ctx, b.ID)
		if err != nil {
			t.Fatalf("Release at frontier: %v", err)
		}
		if len(rel.Hooks) != 1 || rel.Hooks[0] != "restore_floors" {
			t.Fatalf("restore_floors hook did not run on release: %v", rel.Hooks)
		}
		app := dst.openRole(t, RoleApp)
		ops := NewOpsStore(app, OperationalOptions{})
		l, err := ops.GetLease(ctx, "deploy:svc")
		if err != nil || l == nil || l.ID != "lease-b" || l.State != "expired" || l.EndReason != "restore" || l.Fencing != 2 {
			t.Fatalf("recovered held lease not retired: %+v (%v)", l, err)
		}
		floor, err := ops.ReadLeaseFence(ctx, "deploy:svc")
		if err != nil || floor < 3 {
			t.Fatalf("stored lease floor = %d (%v), want >= 3", floor, err)
		}
		evs, err := ops.ListLeaseEvents(ctx, "deploy:svc")
		if err != nil || len(evs) != 4 || evs[3].Event != "expired" || evs[3].Lease != "lease-b" || evs[3].Fencing != 2 {
			t.Fatalf("terminal restore event missing: %+v (%v)", evs, err)
		}
		third := seedAcquireLease(t, ops, "deploy:svc", "lease-c", "task-a", now.Add(time.Minute))
		if third < 3 || third <= second {
			t.Fatalf("post-restore acquire token = %d, want >= 3 and > %d", third, second)
		}
	})
}

// Acceptance 2 end to end: keys acknowledged after a backup refuse a
// behind-frontier restore without fabricating rows; at the exact frontier they
// deduplicate on post-restore retry; pending keys always refuse.
func TestRestoreFloorsEndToEndIdempotencyKeys(t *testing.T) {
	ctx := reopenCtx(t)
	e := opxSetup(t, OperationalOptions{})
	now := time.Now().UTC().Truncate(time.Second)
	backupBeforeKeys := pgDumpArchive(t, e.pg)

	jobReq := store.JobSpec{Key: "job-post", Request: store.JobRequest{Verb: store.JobVerbStatus, By: "test"}, CreatedAt: now}
	job, existed, err := e.runs.CreateJob(ctx, jobReq)
	if err != nil || existed {
		t.Fatalf("seed keyed job: existed=%v err=%v", existed, err)
	}
	dlgReq := store.DelegationRequest{Key: "dlg-post", Goal: "synthetic check", CreatedBy: "test"}
	dlg, err := e.runs.CreateDelegation(ctx, dlgReq, now)
	if err != nil {
		t.Fatalf("seed keyed delegation: %v", err)
	}

	journal := newReopenJournal(t, e.pg)
	b := fenceAndRecordFrontier(t, ctx, e.admin, journal)
	backupAtFrontier := pgDumpArchive(t, e.pg)

	t.Run("missing post-backup keys refuse and fabricate nothing", func(t *testing.T) {
		_, target := restoreInPlace(t, e.pg, backupBeforeKeys)
		tr := newTestReopener(t, target, journal, RestoreFloorsHook{})
		tb, err := tr.Fence(ctx, "private target")
		if err != nil {
			t.Fatal(err)
		}
		epoch := schemaEpoch(t, target)
		rep, err := tr.Verify(ctx)
		if !errors.Is(err, ErrReopenRefused) || rep.OK || len(rep.Hooks) != 1 || rep.Hooks[0].OK {
			t.Fatalf("missing keys must refuse: report=%+v err=%v", rep, err)
		}
		reason := rep.Hooks[0].Error
		if !strings.Contains(reason, "qm_core.jobs") || !strings.Contains(reason, "qm_core.delegations") {
			t.Fatalf("expected jobs and delegations mismatches: %s", reason)
		}
		if _, err := tr.Release(ctx, tb.ID); !errors.Is(err, ErrReopenRefused) {
			t.Fatalf("release with missing keys must refuse: %v", err)
		}
		if schemaEpoch(t, target) != epoch {
			t.Fatal("refused release mutated schema_epoch")
		}
		if n := countRows(t, target, `SELECT count(*) FROM qm_core.jobs WHERE client_key='job-post'`); n != 0 {
			t.Fatalf("refused restore fabricated job row: %d", n)
		}
	})

	t.Run("exact frontier preserves key identity on retry", func(t *testing.T) {
		dst, target := restoreInPlace(t, e.pg, backupAtFrontier)
		tr := newTestReopener(t, target, journal, RestoreFloorsHook{})
		if _, err := tr.Fence(ctx, "private target"); err != nil {
			t.Fatal(err)
		}
		if rep, err := tr.Verify(ctx); err != nil || !rep.OK {
			t.Fatalf("Verify: report=%+v err=%v", rep, err)
		}
		if _, err := tr.Release(ctx, b.ID); err != nil {
			t.Fatalf("Release: %v", err)
		}
		runs := NewRunStore(dst.openRole(t, RoleApp), OperationalOptions{})
		gotJob, existed, err := runs.CreateJob(ctx, store.JobSpec{Key: "job-post", Request: store.JobRequest{Verb: store.JobVerbStatus, By: "test"}, CreatedAt: now.Add(time.Hour)})
		if err != nil || !existed || gotJob.Job != job.Job {
			t.Fatalf("keyed job retry: got=%s want=%s existed=%v err=%v", gotJob.Job, job.Job, existed, err)
		}
		gotDlg, err := runs.CreateDelegation(ctx, dlgReq, now.Add(time.Hour))
		if err != nil || !gotDlg.Deduped || gotDlg.ID != dlg.ID {
			t.Fatalf("keyed delegation retry: got=%s want=%s deduped=%v err=%v", gotDlg.ID, dlg.ID, gotDlg.Deduped, err)
		}
	})
}

func TestRestoreFloorsRefusesPendingKeyAtExactFrontier(t *testing.T) {
	ctx := reopenCtx(t)
	e := opxSetup(t, OperationalOptions{})
	e.exec(t, `INSERT INTO qm_core.idempotency_keys (family, client_key, request_digest, state)
		VALUES ('run', 'in-flight', 'synthetic-digest', 'pending')`)
	journal := newReopenJournal(t, e.pg)
	b := fenceAndRecordFrontier(t, ctx, e.admin, journal)
	_, target := restoreInPlace(t, e.pg, pgDumpArchive(t, e.pg))

	tr := newTestReopener(t, target, journal, RestoreFloorsHook{})
	if _, err := tr.Fence(ctx, "private target"); err != nil {
		t.Fatal(err)
	}
	rep, err := tr.Verify(ctx)
	if !errors.Is(err, ErrReopenRefused) || rep.OK || len(rep.Hooks) != 1 || !strings.Contains(rep.Hooks[0].Error, "pending operational idempotency key") {
		t.Fatalf("pending key must refuse even at exact parity: report=%+v err=%v", rep, err)
	}
	if _, err := tr.Release(ctx, b.ID); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("release with pending key must refuse: %v", err)
	}
}
