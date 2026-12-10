package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func opxDelegationEventCount(t *testing.T, e *opxEnv, id string) int {
	t.Helper()
	var n int
	if err := e.admin.Pool().QueryRow(context.Background(),
		`SELECT count(*) FROM qm_core.delegation_events WHERE delegation_id = $1`, id).Scan(&n); err != nil {
		t.Fatalf("count delegation events: %v", err)
	}
	return n
}

func TestRunStore(t *testing.T) {
	e := opxSetup(t, OperationalOptions{})
	t.Run("DelegationsJobsClaimsHoldsAndKeys", func(t *testing.T) {
		e.reset(t)
		opxTestRunStoreDelegationsJobsClaimsHoldsAndKeys(t, e)
	})
	t.Run("ReplyAndAmendParity", func(t *testing.T) {
		e.reset(t)
		opxTestRunStoreReplyAndAmendParity(t, e)
	})
	t.Run("ConcurrentKeyedCreates", func(t *testing.T) {
		e.reset(t)
		opxTestRunStoreConcurrentKeyedCreates(t, e)
	})
}

func opxTestRunStoreDelegationsJobsClaimsHoldsAndKeys(t *testing.T, e *opxEnv) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
	e.tasks(t, "task-10")
	r := e.runs

	// Delegations: create, dedupe, conflict, transition-if, reply, amend, notified.
	d1, err := r.CreateDelegation(ctx, store.DelegationRequest{Key: "dlg-key-1", Goal: "Implement store interfaces", Bead: "task-10", CreatedBy: "desk"}, now)
	if err != nil || d1.Deduped || d1.State != store.RunStateQueued || !store.DelegationIDRE.MatchString(d1.ID) ||
		len(d1.Events) != 1 || d1.Key != "dlg-key-1" {
		t.Fatalf("CreateDelegation 1: %+v, err=%v", d1, err)
	}
	d1Dup, err := r.CreateDelegation(ctx, store.DelegationRequest{Key: "dlg-key-1", Goal: "Implement store interfaces", Bead: "task-10", CreatedBy: "desk"}, now.Add(time.Second))
	if err != nil || !d1Dup.Deduped || d1Dup.ID != d1.ID || !d1Dup.CreatedAt.Equal(now) {
		t.Fatalf("CreateDelegation dedupe: %+v, err=%v", d1Dup, err)
	}
	if _, err := r.CreateDelegation(ctx, store.DelegationRequest{Key: "dlg-key-1", Goal: "Different goal", Bead: "task-10"}, now); !errors.Is(err, store.ErrKeyConflict) {
		t.Fatalf("expected ErrKeyConflict on mismatched key reuse, got %v", err)
	}
	if _, err := r.CreateDelegation(ctx, store.DelegationRequest{Key: "../bad", Goal: "x"}, now); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("invalid key = %v, want ErrInvalidInput", err)
	}
	if _, err := r.CreateDelegation(ctx, store.DelegationRequest{Goal: "x", Bead: "no-such-task"}, now); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("unknown bead = %v, want ErrTaskNotFound", err)
	}
	if got, err := r.GetDelegation(ctx, " "+d1.ID+" "); err != nil || got.ID != d1.ID || got.CreatedBy != "desk" {
		t.Fatalf("GetDelegation: %+v err=%v", got, err)
	}
	if _, err := r.GetDelegation(ctx, "dlg-000000000000"); !errors.Is(err, store.ErrDelegationNotFound) {
		t.Fatalf("GetDelegation missing = %v, want ErrDelegationNotFound", err)
	}
	if _, err := r.GetDelegation(ctx, "../evil"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("GetDelegation invalid id = %v, want ErrInvalidInput", err)
	}

	dRun, changed, err := r.TransitionDelegation(ctx, d1.ID, store.RunStateQueued, store.RunStateRunning, "started", "coord", now.Add(time.Minute))
	if err != nil || !changed || dRun.State != store.RunStateRunning || dRun.Summary != "started" {
		t.Fatalf("TransitionDelegation: %+v changed=%v err=%v", dRun, changed, err)
	}
	if _, changed, err = r.TransitionDelegation(ctx, d1.ID, store.RunStateQueued, store.RunStateRunning, "duplicate claim", "coord", now.Add(2*time.Minute)); err != nil || changed {
		t.Fatalf("expected conditional transition from wrong state to be no-op, changed=%v err=%v", changed, err)
	}
	if _, _, err = r.TransitionDelegation(ctx, d1.ID, "", store.RunStateDone, "", "coord", now); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("transition to done = %v, want ErrInvalidTransition", err)
	}
	active, err := r.ListDelegations(ctx, true)
	if err != nil || len(active) != 1 || active[0].ID != d1.ID {
		t.Fatalf("ListDelegations active: %+v err=%v", active, err)
	}
	dDone, err := r.ReplyDelegation(ctx, d1.ID, store.DelegationReply{By: "coord", Result: &store.RunResult{
		Outcome: store.RunStateDone, Summary: "shipped", Beads: []string{"task-10"},
	}}, now.Add(3*time.Minute))
	if err != nil || !dDone.Terminal || dDone.State != store.RunStateDone || dDone.FinishedAt == nil || !dDone.FinishedAt.Equal(now.Add(3*time.Minute)) {
		t.Fatalf("ReplyDelegation: %+v err=%v", dDone, err)
	}
	if _, _, err = r.TransitionDelegation(ctx, d1.ID, "", store.RunStateRunning, "again", "coord", now); !errors.Is(err, store.ErrTerminal) {
		t.Fatalf("transition terminal = %v, want ErrTerminal", err)
	}
	dAmend, changedFields, err := r.AmendDelegation(ctx, d1.ID, store.DelegationAmend{By: "coord",
		Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"shipped v2"`)}}, now.Add(4*time.Minute))
	if err != nil || dAmend.Summary != "shipped v2" || len(changedFields) != 1 || changedFields[0] != "summary" {
		t.Fatalf("AmendDelegation: %+v changed=%v err=%v", dAmend, changedFields, err)
	}
	dNotif, err := r.MarkDelegationNotified(ctx, d1.ID, now.Add(5*time.Minute))
	if err != nil || !dNotif.Notified {
		t.Fatalf("MarkDelegationNotified: %+v err=%v", dNotif, err)
	}
	if again, err := r.MarkDelegationNotified(ctx, d1.ID, now.Add(6*time.Minute)); err != nil || len(again.Events) != len(dNotif.Events) {
		t.Fatalf("MarkDelegationNotified idempotent: %+v err=%v", again, err)
	}
	if active, err := r.ListDelegations(ctx, true); err != nil || len(active) != 0 {
		t.Fatalf("ListDelegations active after done: %+v err=%v", active, err)
	}
	// The materialized row mirrors the fold.
	var (
		state              string
		terminal, notified bool
		summary            string
		result             []byte
	)
	if err := e.admin.Pool().QueryRow(ctx, `SELECT state, terminal, notified, summary, result_json FROM qm_core.delegations WHERE id = $1`, d1.ID).
		Scan(&state, &terminal, &notified, &summary, &result); err != nil || state != "done" || !terminal || !notified || summary != "shipped v2" || len(result) == 0 {
		t.Fatalf("materialized delegation row: %s %v %v %q %s err=%v", state, terminal, notified, summary, result, err)
	}
	// Invalid raw events are stored but ignored by the fold, like the legacy reader.
	if got, err := r.AppendDelegationEvent(ctx, d1.ID, store.DelegationEvent{State: "bogus"}); err != nil || got.State != store.RunStateDone {
		t.Fatalf("AppendDelegationEvent bogus: %+v err=%v", got, err)
	}
	d2, err := r.CreateDelegation(ctx, store.DelegationRequest{Goal: "Second", CreatedBy: "  coord  bot "}, now.Add(time.Hour))
	if err != nil || d2.CreatedBy != "coord bot" || d2.Bead != "" {
		t.Fatalf("CreateDelegation 2: %+v err=%v", d2, err)
	}
	if all, err := r.ListDelegations(ctx, false); err != nil || len(all) != 2 || all[0].ID != d2.ID {
		t.Fatalf("ListDelegations order: %+v err=%v", all, err)
	}

	// Jobs: create, dedupe, key conflict, prefix lookup, append event.
	js := store.JobSpec{Key: "job-merge-10", Request: store.JobRequest{Verb: store.JobVerbMerge, Target: "task-10", Class: 4, By: "coord"}, CreatedAt: now}
	jv, existed, err := r.CreateJob(ctx, js)
	if err != nil || existed || jv.State != store.RunStateQueued || jv.Bead != "task-10" || jv.Class != -1 {
		t.Fatalf("CreateJob: %+v existed=%v err=%v", jv, existed, err)
	}
	jv2, existed, err := r.CreateJob(ctx, js)
	if err != nil || !existed || !jv2.Deduped || jv2.Job != jv.Job {
		t.Fatalf("CreateJob dedupe: %+v existed=%v err=%v", jv2, existed, err)
	}
	conflictSpec := js
	conflictSpec.Request.Target = "task-99"
	if _, _, err := r.CreateJob(ctx, conflictSpec); !errors.Is(err, store.ErrKeyConflict) {
		t.Fatalf("expected ErrKeyConflict on job key reuse with different request, got %v", err)
	}
	other, _, err := r.CreateJob(ctx, store.JobSpec{Key: "job-status", Request: store.JobRequest{Verb: store.JobVerbStatus, Target: "not a task", By: "coord"}, CreatedAt: now.Add(time.Second)})
	if err != nil || other.Bead != "" {
		t.Fatalf("CreateJob non-task target: %+v err=%v", other, err)
	}
	// Backfill jobs.task_id when a non-task-targeted job later resolves a known task.
	if err := r.AppendJobEvent(ctx, store.JobSpec{ID: other.Job}, store.JobEvent{At: now.Add(2 * time.Second), Kind: store.JobEventClaimed, Bead: "task-10"}); err != nil {
		t.Fatalf("AppendJobEvent backfill task_id: %v", err)
	}
	var backfilledTask string
	if err := e.admin.Pool().QueryRow(ctx, `SELECT COALESCE(task_id, '') FROM qm_core.jobs WHERE id = $1`, other.Job).Scan(&backfilledTask); err != nil || backfilledTask != "task-10" {
		t.Fatalf("backfilled jobs.task_id = %q (err=%v), want task-10", backfilledTask, err)
	}
	if _, _, err := r.CreateJob(ctx, store.JobSpec{Key: "k", Request: store.JobRequest{Verb: "NOPE"}}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("CreateJob bad verb = %v, want ErrInvalidInput", err)
	}
	gotSpec, _, gotView, err := r.GetJob(ctx, strings.ToUpper(jv.Job[:8]))
	if err != nil || gotSpec.ID != jv.Job || gotView.Job != jv.Job || gotSpec.Request.Class != 4 {
		t.Fatalf("GetJob by prefix: spec=%+v view=%+v err=%v", gotSpec, gotView, err)
	}
	if _, _, _, err := r.GetJob(ctx, "abc"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("GetJob short prefix = %v, want ErrInvalidInput", err)
	}
	if _, _, _, err := r.GetJob(ctx, strings.Repeat("f", 64)); !errors.Is(err, store.ErrJobNotFound) && !strings.HasPrefix(jv.Job, "ffffff") {
		t.Fatalf("GetJob missing = %v, want ErrJobNotFound", err)
	}
	if err := r.AppendJobEvent(ctx, gotSpec, store.JobEvent{At: now.Add(time.Second), Kind: store.JobEventIntent, Attempt: 2, Class: 4, Level: 5}); err != nil {
		t.Fatalf("AppendJobEvent intent: %v", err)
	}
	if err := r.AppendJobEvent(ctx, gotSpec, store.JobEvent{At: now.Add(2 * time.Second), Kind: store.JobEventDone, Bead: "task-10", Class: 4, Level: 5, Summary: "merged"}); err != nil {
		t.Fatalf("AppendJobEvent: %v", err)
	}
	_, evs, doneView, err := r.GetJob(ctx, jv.Job)
	if err != nil || len(evs) != 3 || !doneView.Terminal || doneView.State != store.RunStateDone || doneView.QMStatus == nil || doneView.Attempts != 2 {
		t.Fatalf("GetJob after done: evs=%d view=%+v err=%v", len(evs), doneView, err)
	}
	var (
		jobState string
		attempts int
		finished *time.Time
	)
	if err := e.admin.Pool().QueryRow(ctx, `SELECT state, attempts, finished_at FROM qm_core.jobs WHERE id = $1`, jv.Job).Scan(&jobState, &attempts, &finished); err != nil ||
		jobState != "done" || attempts != 2 || finished == nil {
		t.Fatalf("materialized job row: %s %d %v err=%v", jobState, attempts, finished, err)
	}
	if jobs, err := r.ListJobs(ctx); err != nil || len(jobs) != 2 || jobs[0].Job != other.Job || !jobs[1].Terminal {
		t.Fatalf("ListJobs: %+v err=%v", jobs, err)
	}
	missingJobID := strings.Repeat("c", 64)
	if err := r.AppendJobEvent(ctx, store.JobSpec{ID: missingJobID}, store.JobEvent{Kind: store.JobEventClaimed}); !errors.Is(err, store.ErrJobNotFound) {
		t.Fatalf("AppendJobEvent missing job = %v, want ErrJobNotFound", err)
	}
	// Tampered request fails the content-address check.
	e.exec(t, `UPDATE qm_core.jobs SET request_json = '{"verb":"MERGE","target":"x","class":1,"by":"evil"}' WHERE id = $1`, other.Job)
	if _, _, _, err := r.GetJob(ctx, other.Job); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("GetJob tampered = %v, want ErrCorrupt", err)
	}
	if jobs, err := r.ListJobs(ctx); err != nil || len(jobs) != 1 {
		t.Fatalf("ListJobs skips tampered: %+v err=%v", jobs, err)
	}

	// Answer claims.
	owner, claimed, err := r.ClaimJobAnswer(ctx, "question", "task-10", "abcd1234", jv.Job, now)
	if err != nil || !claimed || owner != jv.Job {
		t.Fatalf("ClaimJobAnswer 1: owner=%q claimed=%v err=%v", owner, claimed, err)
	}
	owner, claimed, err = r.ClaimJobAnswer(ctx, "question", "task-10", "abcd1234", jv.Job, now)
	if err != nil || !claimed || owner != jv.Job {
		t.Fatalf("ClaimJobAnswer repeat: owner=%q claimed=%v err=%v", owner, claimed, err)
	}
	owner, claimed, err = r.ClaimJobAnswer(ctx, "question", "task-10", "abcd1234", "other-job", now)
	if err != nil || claimed || owner != jv.Job {
		t.Fatalf("ClaimJobAnswer contention: owner=%q claimed=%v err=%v", owner, claimed, err)
	}
	if _, _, err := r.ClaimJobAnswer(ctx, "question", "task-10", "ffff", "no-such-job", now); !errors.Is(err, store.ErrJobNotFound) {
		t.Fatalf("ClaimJobAnswer unknown job = %v, want ErrJobNotFound", err)
	}
	if _, _, err := r.ClaimJobAnswer(ctx, "", "task-10", "h", jv.Job, now); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("ClaimJobAnswer incomplete = %v, want ErrInvalidInput", err)
	}

	// Holds.
	if err := r.SetTaskHold(ctx, store.TaskHold{Bead: "task-10", JobID: jv.Job, By: "operator", Why: "wait", At: now}); err != nil {
		t.Fatalf("SetTaskHold: %v", err)
	}
	if hold, ok, err := r.GetTaskHold(ctx, "task-10"); err != nil || !ok || hold.Why != "wait" || hold.JobID != jv.Job || !hold.At.Equal(now) {
		t.Fatalf("GetTaskHold: %+v ok=%v err=%v", hold, ok, err)
	}
	if holds, err := r.ListTaskHolds(ctx); err != nil || len(holds) != 1 {
		t.Fatalf("ListTaskHolds: %+v err=%v", holds, err)
	}
	if had, err := r.ClearTaskHold(ctx, "task-10"); err != nil || !had {
		t.Fatalf("ClearTaskHold: had=%v err=%v", had, err)
	}
	if had, err := r.ClearTaskHold(ctx, "task-10"); err != nil || had {
		t.Fatalf("ClearTaskHold again: had=%v err=%v", had, err)
	}
	if err := r.SetTaskHold(ctx, store.TaskHold{Bead: "no-such-task"}); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("SetTaskHold unknown task = %v, want ErrTaskNotFound", err)
	}
	if _, _, err := r.GetTaskHold(ctx, "../evil"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("GetTaskHold invalid = %v, want ErrInvalidInput", err)
	}

	// Idempotency keys.
	if got, err := r.GetIdempotencyKey(ctx, "lease", "idem-k1"); err != nil || got != nil {
		t.Fatalf("GetIdempotencyKey missing: %+v err=%v", got, err)
	}
	rec := store.IdempotencyKeyRecord{Family: "lease", Key: "idem-k1", RequestDigest: "sha-1", ID: "ls-1",
		State: store.IdempotencyKeyDone, Result: json.RawMessage(`{"ok":true,"n":[1,2]}`), CreatedAt: now, DoneAt: &now}
	if err := r.PutIdempotencyKey(ctx, rec); err != nil {
		t.Fatalf("PutIdempotencyKey: %v", err)
	}
	gotKey, err := r.GetIdempotencyKey(ctx, "lease", "idem-k1")
	if err != nil || gotKey == nil || gotKey.ID != "ls-1" || gotKey.V != store.ProtocolVersion || gotKey.DoneAt == nil {
		t.Fatalf("GetIdempotencyKey: %+v err=%v", gotKey, err)
	}
	var a, b any
	_ = json.Unmarshal(rec.Result, &a)
	_ = json.Unmarshal(gotKey.Result, &b)
	if ja, _ := json.Marshal(a); string(ja) != func() string { jb, _ := json.Marshal(b); return string(jb) }() {
		t.Fatalf("idempotency result round trip: %s vs %s", rec.Result, gotKey.Result)
	}
	if err := r.PutIdempotencyKey(ctx, store.IdempotencyKeyRecord{Family: "lease", Key: "k2", State: "bogus"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("PutIdempotencyKey bad state = %v, want ErrInvalidInput", err)
	}
	if err := r.PutIdempotencyKey(ctx, store.IdempotencyKeyRecord{Family: "../x", Key: "k2", State: store.IdempotencyKeyPending}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("PutIdempotencyKey bad family = %v, want ErrInvalidInput", err)
	}
	if err := r.DeleteIdempotencyKey(ctx, "lease", "idem-k1"); err != nil {
		t.Fatalf("DeleteIdempotencyKey: %v", err)
	}
	if got, err := r.GetIdempotencyKey(ctx, "lease", "idem-k1"); err != nil || got != nil {
		t.Fatalf("GetIdempotencyKey after delete: %+v err=%v", got, err)
	}

	// Read-only store refuses every write.
	ro := NewRunStore(e.app, OperationalOptions{ReadOnly: true})
	if _, err := ro.CreateDelegation(ctx, store.DelegationRequest{Goal: "x"}, now); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly CreateDelegation = %v", err)
	}
	if _, _, err := ro.CreateJob(ctx, js); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly CreateJob = %v", err)
	}
	if err := ro.PutIdempotencyKey(ctx, rec); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly PutIdempotencyKey = %v", err)
	}
	if _, err := ro.GetDelegation(ctx, d1.ID); err != nil {
		t.Fatalf("ReadOnly GetDelegation: %v", err)
	}
}

func opxTestRunStoreReplyAndAmendParity(t *testing.T, e *opxEnv) {
	ctx := context.Background()
	now := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)
	e.tasks(t, "task-1", "task-2", "task-3")
	r := e.runs

	newDlg := func(goal, bead string) store.Delegation {
		d, err := r.CreateDelegation(ctx, store.DelegationRequest{Goal: goal, Bead: bead}, now)
		if err != nil {
			t.Fatalf("CreateDelegation: %v", err)
		}
		return d
	}

	d := newDlg("Reply validation", "task-1")
	base := opxDelegationEventCount(t, e, d.ID)
	bad := []struct {
		name  string
		reply store.DelegationReply
	}{
		{"empty summary", store.DelegationReply{State: store.RunStateDone, Summary: "   "}},
		{"invalid bead", store.DelegationReply{State: store.RunStateDone, Summary: "done work here", Beads: []string{"../evil"}}},
		{"forged change source", store.DelegationReply{Result: &store.RunResult{Outcome: store.RunStateDone, Summary: "shipped the change",
			Changes: []store.RunChange{{Kind: "pr", Source: "verified"}}}}},
		{"malformed sha256", store.DelegationReply{Result: &store.RunResult{Outcome: store.RunStateDone, Summary: "shipped the change",
			Artifacts: []store.RunArtifact{{Path: "a.txt", SHA256: "nothex"}}}}},
		{"empty typed summary", store.DelegationReply{Result: &store.RunResult{Outcome: store.RunStateDone, Summary: ""}}},
		{"state/outcome mismatch", store.DelegationReply{State: store.RunStateBlocked, Result: &store.RunResult{Outcome: store.RunStateDone, Summary: "shipped the change"}}},
		{"non-terminal state", store.DelegationReply{State: store.RunStateRunning, Summary: "still going"}},
	}
	for _, tc := range bad {
		if _, err := r.ReplyDelegation(ctx, d.ID, tc.reply, now.Add(time.Minute)); !errors.Is(err, store.ErrInvalidInput) {
			t.Errorf("%s: err = %v, want ErrInvalidInput", tc.name, err)
		}
	}
	if got := opxDelegationEventCount(t, e, d.ID); got != base {
		t.Fatalf("rejected replies appended %d events", got-base)
	}
	done, err := r.ReplyDelegation(ctx, d.ID, store.DelegationReply{By: "coord", Result: &store.RunResult{
		Outcome: " DONE ", Summary: "  shipped the change  ",
		Beads:   []string{" task-1 ", "task-1", "task-2"},
		Changes: []store.RunChange{{Kind: "pr", URL: "https://example.com/pr/1"}},
	}}, now.Add(2*time.Minute))
	if err != nil || !done.Terminal || done.State != store.RunStateDone || done.Deduped {
		t.Fatalf("ReplyDelegation typed: %+v err=%v", done, err)
	}
	if done.Summary != "shipped the change" || len(done.Beads) != 2 || done.Result == nil || done.Result.Changes[0].Source != "asserted" {
		t.Fatalf("typed reply not normalized: summary=%q beads=%v result=%+v", done.Summary, done.Beads, done.Result)
	}
	afterDone := opxDelegationEventCount(t, e, d.ID)
	retry, err := r.ReplyDelegation(ctx, d.ID, store.DelegationReply{State: store.RunStateDone, Summary: "retry after crash"}, now.Add(3*time.Minute))
	if err != nil || !retry.Deduped || retry.State != store.RunStateDone || retry.Summary != "shipped the change" {
		t.Fatalf("same-state retry = %+v err=%v, want Deduped with original summary", retry, err)
	}
	if got := opxDelegationEventCount(t, e, d.ID); got != afterDone {
		t.Fatalf("deduped retry appended %d events", got-afterDone)
	}
	if _, err := r.ReplyDelegation(ctx, d.ID, store.DelegationReply{State: store.RunStateBlocked, Summary: "actually blocked", Error: "x"}, now.Add(4*time.Minute)); !errors.Is(err, store.ErrTerminal) {
		t.Fatalf("different-outcome reply = %v, want ErrTerminal", err)
	}
	c := newDlg("Canceled one", "task-1")
	canceled, err := r.CancelDelegation(ctx, c.ID, "", "operator", now.Add(time.Minute))
	if err != nil || !canceled.Canceled || canceled.Error != "canceled" || canceled.State != store.RunStateBlocked {
		t.Fatalf("CancelDelegation: %+v err=%v", canceled, err)
	}
	if _, err := r.CancelDelegation(ctx, c.ID, "again", "operator", now.Add(time.Minute)); !errors.Is(err, store.ErrTerminal) {
		t.Fatalf("CancelDelegation twice = %v, want ErrTerminal", err)
	}
	if _, err := r.ReplyDelegation(ctx, c.ID, store.DelegationReply{State: store.RunStateBlocked, Summary: "blocked reply", Error: "x"}, now.Add(2*time.Minute)); !errors.Is(err, store.ErrTerminal) {
		t.Fatalf("reply to canceled delegation = %v, want ErrTerminal", err)
	}
	if _, _, err := r.AmendDelegation(ctx, c.ID, store.DelegationAmend{Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"x"`)}}, now); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("amend canceled = %v, want ErrInvalidTransition", err)
	}
	q := newDlg("Queued", "")
	if _, _, err := r.AmendDelegation(ctx, q.ID, store.DelegationAmend{Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"x"`)}}, now); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("amend queued = %v, want ErrInvalidTransition", err)
	}
	if _, err := r.MarkDelegationNotified(ctx, q.ID, now); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("notify queued = %v, want ErrInvalidTransition", err)
	}

	// Legacy prose-only delegation can be amended; the event carries summary/beads.
	dLegacy := newDlg("Legacy prose reply", "task-1")
	if _, err := r.ReplyDelegation(ctx, dLegacy.ID, store.DelegationReply{State: store.RunStateDone, Summary: "Initial prose finish", Beads: []string{"task-1"}, By: "coord"}, now.Add(time.Minute)); err != nil {
		t.Fatalf("ReplyDelegation legacy: %v", err)
	}
	amended, _, err := r.AmendDelegation(ctx, dLegacy.ID, store.DelegationAmend{By: "coord",
		Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"Amended prose finish"`), "beads": json.RawMessage(`["task-1","task-2"]`)}}, now.Add(2*time.Minute))
	if err != nil || amended.Summary != "Amended prose finish" || len(amended.Beads) != 2 {
		t.Fatalf("AmendDelegation legacy prose: %+v err=%v", amended, err)
	}
	if last := amended.Events[len(amended.Events)-1]; !last.Amended || last.Summary != "Amended prose finish" || len(last.Beads) != 2 {
		t.Fatalf("amended DelegationEvent = %+v", last)
	}

	// Typed delegation with Verified entries.
	verifiedAt := now.Add(123456789 * time.Nanosecond)
	dTyped := newDlg("Typed verified", "task-3")
	if _, err := r.ReplyDelegation(ctx, dTyped.ID, store.DelegationReply{By: "coord", Result: &store.RunResult{
		Outcome: store.RunStateDone, Summary: "Shipped PR", Beads: []string{"task-3"},
		Changes:   []store.RunChange{{Kind: "pr", State: "open", Source: "asserted"}},
		Artifacts: []store.RunArtifact{{Path: "report.txt", SHA256: strings.Repeat("b", 64)}},
		Verified: []store.RunVerification{
			{Field: "changes[0].state", By: "ticker", At: verifiedAt},
			{Field: "artifacts[0].sha256", By: "verifier", At: verifiedAt},
		},
	}}, now.Add(time.Minute)); err != nil {
		t.Fatalf("ReplyDelegation typed: %v", err)
	}
	for name, patch := range map[string]map[string]json.RawMessage{
		"verified forgery": {"verified": json.RawMessage(`[{"field":"summary","by":"attacker","at":"2026-06-03T10:00:00Z"}]`)},
		"outcome change":   {"outcome": json.RawMessage(`"blocked"`)},
		"empty summary":    {"summary": json.RawMessage(`""`)},
	} {
		if _, _, err := r.AmendDelegation(ctx, dTyped.ID, store.DelegationAmend{By: "coord", Patch: patch}, now.Add(2*time.Minute)); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("%s must fail with ErrInvalidInput, got %v", name, err)
		}
	}
	validateErr := errors.New("validator refused")
	if _, _, err := r.AmendDelegation(ctx, dTyped.ID, store.DelegationAmend{Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"other"`)},
		Validate: func(store.RunResult) error { return validateErr }}, now); !errors.Is(err, validateErr) {
		t.Fatalf("Validate error = %v", err)
	}
	stripped, changed, err := r.AmendDelegation(ctx, dTyped.ID, store.DelegationAmend{By: "coord",
		Patch: map[string]json.RawMessage{"changes": json.RawMessage(`[{"kind":"pr","state":"merged","source":"asserted"}]`)}}, now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("AmendDelegation changes: %v", err)
	}
	if stripped.Result == nil || len(stripped.Result.Verified) != 1 || stripped.Result.Verified[0].Field != "artifacts[0].sha256" ||
		!stripped.Result.Verified[0].At.Equal(verifiedAt) {
		t.Fatalf("expected invalidated changes verification stripped, got %+v", stripped.Result)
	}
	if !slices.Contains(changed, "changes") || !slices.Contains(changed, "verified") {
		t.Fatalf("changed = %v, want changes and verified", changed)
	}
	before := len(stripped.Events)
	noop, noopChanged, err := r.AmendDelegation(ctx, dTyped.ID, store.DelegationAmend{By: "coord",
		Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"Shipped PR"`)}}, now.Add(4*time.Minute))
	if err != nil || !noop.Deduped || len(noopChanged) != 0 || len(noop.Events) != before {
		t.Fatalf("no-op amend = %+v changed=%v err=%v", noop, noopChanged, err)
	}
	// A fresh read folds exactly what the write returned.
	reread, err := r.GetDelegation(ctx, dTyped.ID)
	if err != nil || reread.Result == nil || !store.RunResultEqual(*reread.Result, *stripped.Result) || !reread.UpdatedAt.Equal(stripped.UpdatedAt) {
		t.Fatalf("reread delegation: %+v err=%v", reread, err)
	}
}

func opxTestRunStoreConcurrentKeyedCreates(t *testing.T, e *opxEnv) {
	ctx := context.Background()
	now := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)
	e.tasks(t, "task-race")
	r := e.runs
	const workers = 12

	type res struct {
		id      string
		deduped bool
	}
	ch := make(chan res, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := r.CreateDelegation(ctx, store.DelegationRequest{Key: "shared-key", Goal: "concurrent create", Bead: "task-race"}, now)
			if err != nil {
				t.Errorf("CreateDelegation: %v", err)
				return
			}
			ch <- res{d.ID, d.Deduped}
		}()
	}
	wg.Wait()
	close(ch)
	ids := map[string]bool{}
	deduped := 0
	for x := range ch {
		ids[x.id] = true
		if x.deduped {
			deduped++
		}
	}
	if len(ids) != 1 || deduped != workers-1 {
		t.Fatalf("concurrent keyed delegations: ids=%v deduped=%d", ids, deduped)
	}

	jobCh := make(chan bool, workers)
	spec := store.JobSpec{Key: "job-race", Request: store.JobRequest{Verb: store.JobVerbDispatch, Target: "task-race", By: "coord"}, CreatedAt: now}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, existed, err := r.CreateJob(ctx, spec)
			if err != nil {
				t.Errorf("CreateJob: %v", err)
				return
			}
			jobCh <- existed
		}()
	}
	wg.Wait()
	close(jobCh)
	fresh := 0
	for existed := range jobCh {
		if !existed {
			fresh++
		}
	}
	if fresh != 1 {
		t.Fatalf("concurrent CreateJob fresh creators = %d, want 1", fresh)
	}

	// Concurrent transitions from queued: exactly one wins.
	d, err := r.CreateDelegation(ctx, store.DelegationRequest{Goal: "claim race"}, now)
	if err != nil {
		t.Fatalf("CreateDelegation: %v", err)
	}
	wonCh := make(chan bool, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, changed, err := r.TransitionDelegation(ctx, d.ID, store.RunStateQueued, store.RunStateRunning, "claimed", "w", now)
			if err != nil {
				t.Errorf("TransitionDelegation: %v", err)
				return
			}
			wonCh <- changed
		}()
	}
	wg.Wait()
	close(wonCh)
	wins := 0
	for w := range wonCh {
		if w {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent claims won = %d, want 1", wins)
	}
}
