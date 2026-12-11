package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// This fixture exercises only the maintenance step on synthetic recovered
// rows. It neither certifies a frontier nor releases a barrier.
func TestVerifiedLeaseFloorTransaction(t *testing.T) {
	ctx := context.Background()
	e := opxSetup(t, OperationalOptions{})
	e.tasks(t, "task-a")
	now := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	e.exec(t, `INSERT INTO qm_core.resource_leases (resource, fencing) VALUES ('service',9),('counter-only',17)`)
	if err := e.ops.SaveLease(ctx, store.ResourceLease{ID: "lease-a", Resource: "service", Fencing: 9, Holder: store.LeaseHolder{Bead: "task-a"}, State: "held", AcquiredAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `INSERT INTO qm_core.idempotency_keys (family,client_key,request_digest,object_id,state,result_json)
		VALUES ('lease','same-request','test-digest','lease-a','done','{"id":"lease-a","resource":"service","fencing":9,"state":"held"}')`)
	req := store.JobSpec{Key: "status-request", Request: store.JobRequest{Verb: store.JobVerbStatus, By: "test"}, CreatedAt: now}
	job, exists, err := e.runs.CreateJob(ctx, req)
	if err != nil || exists {
		t.Fatalf("seed keyed job: existed=%v err=%v", exists, err)
	}
	dreq := store.DelegationRequest{Key: "delegate-request", Goal: "synthetic check", CreatedBy: "test"}
	dlg, err := e.runs.CreateDelegation(ctx, dreq, now)
	if err != nil {
		t.Fatal(err)
	}

	for _, commit := range []bool{false, true} {
		tx, err := e.admin.Pool().Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := advanceVerifiedLeaseFloors(ctx, tx, now); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if commit {
			err = tx.Commit(ctx)
		} else {
			err = tx.Rollback(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		l, err := e.ops.GetLease(ctx, "service")
		if err != nil || l == nil {
			t.Fatalf("read lease: %v", err)
		}
		f, err := e.ops.ReadLeaseFence(ctx, "service")
		if err != nil || (!commit && (l.State != "held" || f != 9)) || (commit && (l.State != "expired" || f != 10 || l.EndReason != "restore")) {
			t.Fatalf("commit=%v state=%s fence=%d err=%v", commit, l.State, f, err)
		}
	}
	for res, want := range map[string]int64{"service": 11, "counter-only": 19} {
		n, err := e.ops.NextLeaseFence(ctx, res)
		if err != nil || n != want {
			t.Fatalf("%s: got token %d want %d: %v", res, n, want, err)
		}
	}
	evs, err := e.ops.ListLeaseEvents(ctx, "service")
	if err != nil || len(evs) != 1 || evs[0].Event != "expired" || evs[0].Fencing != 9 || evs[0].Lease != "lease-a" {
		t.Fatalf("terminal event: %+v (%v)", evs, err)
	}
	if got, existed, err := e.runs.CreateJob(ctx, req); err != nil || !existed || got.Job != job.Job {
		t.Fatalf("same job key: got %s want %s existed=%v err=%v", got.Job, job.Job, existed, err)
	}
	if got, err := e.runs.CreateDelegation(ctx, dreq, now); err != nil || !got.Deduped || got.ID != dlg.ID {
		t.Fatalf("same delegation key: got %s want %s deduped=%v err=%v", got.ID, dlg.ID, got.Deduped, err)
	}
	if got, err := e.runs.GetIdempotencyKey(ctx, "lease", "same-request"); err != nil || got == nil || got.ID != "lease-a" || got.State != "done" {
		t.Fatalf("same operational key: %+v err=%v", got, err)
	}
}

func TestOperationalFloorRefusalsDoNotMutate(t *testing.T) {
	ctx := context.Background()
	e := opxSetup(t, OperationalOptions{})
	e.exec(t, `INSERT INTO qm_core.resource_leases(resource, fencing) VALUES ('resource',4)`)
	for name, sql := range map[string]string{
		"pending": `INSERT INTO qm_core.idempotency_keys (family,client_key,request_digest,state) VALUES ('run','k','synthetic','pending')`,
		"orphaned cached lease": `INSERT INTO qm_core.idempotency_keys (family,client_key,request_digest,state,result_json)
			VALUES ('lease','k','synthetic','done','{"id":"missing-lease","resource":"resource","fencing":3,"state":"held"}')`,
		"exhausted counter": `UPDATE qm_core.resource_leases SET fencing = 9223372036854775806`,
		"encoded counter above row": `UPDATE qm_core.resource_leases SET lease_id = 'a', state = 'held',
			lease_json = '{"id":"a","state":"held","resource":"resource","fencing":5}'`,
		"malformed token": `UPDATE qm_core.resource_leases SET lease_id = 'a', state = 'held',
			lease_json = '{"id":"a","state":"held","resource":"resource","fencing":"bad"}'`,
		"terminal row missing terminal event": `UPDATE qm_core.resource_leases SET lease_id = 'a', state = 'expired',
			lease_json = '{"id":"a","state":"expired","resource":"resource","fencing":4}';
			INSERT INTO qm_core.idempotency_keys (family,client_key,request_digest,state,result_json)
			VALUES ('lease','k','synthetic','done','{"id":"a","resource":"resource","fencing":4,"state":"held"}')`,
		"divergent event payload": `INSERT INTO qm_core.resource_lease_events(resource,event,lease_id,fencing,payload_json)
			VALUES ('resource','expired','a',4,'{"resource":"different","event":"expired","lease":"a","fencing":4}')`,
		"history above counter": `INSERT INTO qm_core.resource_lease_events(resource,event,fencing) VALUES ('resource','acquired',5)`,
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := e.admin.Pool().Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
			var before, after int64
			const counter = `SELECT fencing FROM qm_core.resource_leases WHERE resource = 'resource'`
			if err := tx.QueryRow(ctx, counter).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := advanceVerifiedLeaseFloors(ctx, tx, time.Now()); err == nil || errors.Is(err, context.Canceled) {
				t.Fatalf("expected validation refusal, got %v", err)
			}
			if err := tx.QueryRow(ctx, counter).Scan(&after); err != nil || before != after {
				t.Fatalf("refusal mutated or aborted transaction: before=%d after=%d err=%v", before, after, err)
			}
		})
	}
}
