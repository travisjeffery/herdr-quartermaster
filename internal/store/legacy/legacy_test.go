package legacy_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/legacy"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func openTestStore(t *testing.T, mut ...func(*legacy.Config)) (*legacy.Store, string) {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "state")
	cfg := legacy.Config{
		StateDir: stateDir,
	}
	for _, fn := range mut {
		fn(&cfg)
	}
	s, err := legacy.Open(cfg)
	if err != nil {
		t.Fatalf("legacy.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, stateDir
}

func TestLegacyReadsAreInertOnEmptyDir(t *testing.T) {
	ctx := context.Background()
	s, stateDir := openTestStore(t, func(cfg *legacy.Config) {
		cfg.ReadOnly = true
	})

	if err := s.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck on absent state dir: %v", err)
	}
	if _, err := s.Events().Bounds(ctx); err != nil {
		t.Fatalf("Events.Bounds: %v", err)
	}
	if _, err := s.Events().Poll(ctx, store.EventPollRequest{}); err != nil {
		t.Fatalf("Events.Poll: %v", err)
	}
	if _, _, err := s.Events().PollScoped(ctx, store.ScopedEventPollRequest{
		Scope:    store.CursorScope{PrincipalID: "local:operator"},
		ReadOnly: true,
	}); err != nil {
		t.Fatalf("Events.PollScoped: %v", err)
	}
	if _, err := s.Runs().ListDelegations(ctx, false); err != nil {
		t.Fatalf("Runs.ListDelegations: %v", err)
	}
	if _, err := s.Runs().ListJobs(ctx); err != nil {
		t.Fatalf("Runs.ListJobs: %v", err)
	}
	if _, err := s.Runs().ListTaskHolds(ctx); err != nil {
		t.Fatalf("Runs.ListTaskHolds: %v", err)
	}
	if _, err := s.Reviews().List(ctx); err != nil {
		t.Fatalf("Reviews.List: %v", err)
	}
	if _, err := s.Verify().Load(ctx); err != nil {
		t.Fatalf("Verify.Load: %v", err)
	}
	if _, _, err := s.Distill().Load(ctx); err != nil {
		t.Fatalf("Distill.Load: %v", err)
	}
	if _, err := s.Friction().List(ctx, store.FrictionFilter{}); err != nil {
		t.Fatalf("Friction.List: %v", err)
	}
	if _, err := s.Ops().LoadTickerState(ctx); err != nil {
		t.Fatalf("Ops.LoadTickerState: %v", err)
	}
	if _, err := s.Ops().ListInbox(ctx); err != nil {
		t.Fatalf("Ops.ListInbox: %v", err)
	}
	if _, err := s.Ops().ListDeskEvents(ctx); err != nil {
		t.Fatalf("Ops.ListDeskEvents: %v", err)
	}
	if _, err := s.Ops().ListOutbox(ctx, store.OutboxHostLocal); err != nil {
		t.Fatalf("Ops.ListOutbox: %v", err)
	}
	if _, err := s.Ops().LoadOutboxLedger(ctx); err != nil {
		t.Fatalf("Ops.LoadOutboxLedger: %v", err)
	}
	if _, _, err := s.Ops().LoadAutonomy(ctx); err != nil {
		t.Fatalf("Ops.LoadAutonomy: %v", err)
	}
	if _, err := s.Ops().IsAutonomyStopped(ctx); err != nil {
		t.Fatalf("Ops.IsAutonomyStopped: %v", err)
	}
	if _, err := s.Ops().ReadJournal(ctx, time.Time{}); err != nil {
		t.Fatalf("Ops.ReadJournal: %v", err)
	}
	if _, err := s.Ops().ListQuestionCards(ctx); err != nil {
		t.Fatalf("Ops.ListQuestionCards: %v", err)
	}
	if _, err := s.Ops().ListMessages(ctx); err != nil {
		t.Fatalf("Ops.ListMessages: %v", err)
	}
	if _, err := s.Ops().ListSignals(ctx, "task-1", "deploy"); err != nil {
		t.Fatalf("Ops.ListSignals: %v", err)
	}
	if _, err := s.Ops().ListLeases(ctx); err != nil {
		t.Fatalf("Ops.ListLeases: %v", err)
	}
	if _, err := s.Ops().LoadWatches(ctx); err != nil {
		t.Fatalf("Ops.LoadWatches: %v", err)
	}
	if _, err := s.Ops().ListTimers(ctx); err != nil {
		t.Fatalf("Ops.ListTimers: %v", err)
	}
	if _, err := s.Ops().LoadScheduleState(ctx); err != nil {
		t.Fatalf("Ops.LoadScheduleState: %v", err)
	}
	if _, err := s.Ops().LoadSnoozeState(ctx); err != nil {
		t.Fatalf("Ops.LoadSnoozeState: %v", err)
	}
	if _, err := s.Ops().LoadSourceHealth(ctx); err != nil {
		t.Fatalf("Ops.LoadSourceHealth: %v", err)
	}
	if _, err := s.Ops().ListPlanDigests(ctx); err != nil {
		t.Fatalf("Ops.ListPlanDigests: %v", err)
	}
	if _, err := s.Ops().ListWorkflows(ctx); err != nil {
		t.Fatalf("Ops.ListWorkflows: %v", err)
	}
	if _, err := s.Ops().ListCouncils(ctx); err != nil {
		t.Fatalf("Ops.ListCouncils: %v", err)
	}
	if _, err := s.Ops().LoadNotifyStatus(ctx); err != nil {
		t.Fatalf("Ops.LoadNotifyStatus: %v", err)
	}
	if _, err := s.Ops().LoadDesktopJournal(ctx); err != nil {
		t.Fatalf("Ops.LoadDesktopJournal: %v", err)
	}
	if _, err := s.Ops().LoadInboxRunnerState(ctx); err != nil {
		t.Fatalf("Ops.LoadInboxRunnerState: %v", err)
	}
	if _, _, err := s.Ops().LoadDigestState(ctx); err != nil {
		t.Fatalf("Ops.LoadDigestState: %v", err)
	}
	if _, err := s.Ops().ListLayer2Decisions(ctx); err != nil {
		t.Fatalf("Ops.ListLayer2Decisions: %v", err)
	}

	if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected read-only calls to leave %s uncreated, stat err = %v", stateDir, err)
	}
}

func TestLegacyTaskStoreAndCloseGate(t *testing.T) {
	ctx := context.Background()
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatalf("mkdir beadsDir: %v", err)
	}

	type call struct {
		env  []string
		args []string
	}
	var calls []call
	runner := func(_ context.Context, env []string, args ...string) ([]byte, []byte, error) {
		calls = append(calls, call{env: slices.Clone(env), args: slices.Clone(args)})
		if len(args) == 0 {
			return nil, nil, errors.New("empty args")
		}
		switch args[0] {
		case "show":
			id := args[len(args)-1]
			if id == "show" || id == "--json" {
				id = args[1]
			}
			if id == "task-missing" {
				return []byte(`{"error":"issue not found"}`), nil, errors.New("exit 1")
			}
			return []byte(`[{"id":"task-1","title":"Demo","notes":"first\nsecond","status":"open","priority":2,"issue_type":"task","labels":["next"]}]`), nil, nil
		case "list", "ready", "search":
			return []byte(`[{"id":"task-1","title":"Demo","status":"open","priority":2,"issue_type":"task","labels":["next"]}]`), nil, nil
		case "create":
			return []byte(`{"id":"task-2","title":"Created","status":"open","priority":2,"issue_type":"task"}`), nil, nil
		case "recall":
			key := args[len(args)-1]
			if key == "absent" {
				return []byte(`{"found":false,"key":"absent"}`), nil, errors.New("exit 1")
			}
			return []byte(`{"found":true,"key":"k1","value":"v1"}`), nil, nil
		case "memories":
			return []byte(`{"k2":"v2","k1":"v1"}`), nil, nil
		default:
			return []byte(`{}`), nil, nil
		}
	}

	s, stateDir := openTestStore(t, func(cfg *legacy.Config) {
		cfg.BeadsDir = beadsDir
		cfg.Actor = "worker-test"
		cfg.BDRunner = runner
	})

	// Seed a legacy beads-cache file matching beadsDir hash prefix to verify invalidation on write.
	cacheDir := filepath.Join(stateDir, "beads-cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatalf("mkdir cacheDir: %v", err)
	}
	cachePrefix := store.SHA256Hex([]byte(filepath.Clean(beadsDir)))[:16]
	cacheFile := filepath.Join(cacheDir, cachePrefix+"-deadbeef.json")
	if err := os.WriteFile(cacheFile, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write cache file: %v", err)
	}

	// Verify close guard rejects direct transitions to closed BEFORE invoking bd.
	if err := s.Tasks().SetStatus(ctx, "task-1", store.StatusClosed); !errors.Is(err, store.ErrCloseRequiresAuthority) {
		t.Fatalf("SetStatus(closed) = %v, want ErrCloseRequiresAuthority", err)
	}
	closed := store.StatusClosed
	if _, err := s.Tasks().Update(ctx, "task-1", store.TaskUpdateInput{Status: &closed}); !errors.Is(err, store.ErrCloseRequiresAuthority) {
		t.Fatalf("Update(closed) = %v, want ErrCloseRequiresAuthority", err)
	}
	if len(calls) != 0 {
		t.Fatalf("close guard must fail before calling bd, saw %d calls", len(calls))
	}

	// Verify Get, ListNotes, and not-found classification.
	task, err := s.Tasks().Get(ctx, "task-1")
	if err != nil || task.ID != "task-1" || !task.HasLabel(store.LabelNext) {
		t.Fatalf("Get(task-1): %+v, err=%v", task, err)
	}
	notes, err := s.Tasks().ListNotes(ctx, "task-1")
	if err != nil || len(notes) != 2 || notes[0].Body != "first" || notes[1].Body != "second" {
		t.Fatalf("ListNotes: %+v, err=%v", notes, err)
	}
	if _, err := s.Tasks().Get(ctx, "task-missing"); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("Get(task-missing) = %v, want ErrTaskNotFound", err)
	}

	// Verify env scrubbing pins BEADS_DIR and BEADS_ACTOR without leaking competing BEADS_* vars.
	gotEnv := legacy.BeadsEnv([]string{"PATH=/usr/bin", "BEADS_DIR=/other", "BEADS_DB=/other", "BD_JSON_ENVELOPE=1"}, beadsDir, "actor-1")
	if !slices.Contains(gotEnv, "BEADS_DIR="+beadsDir) || !slices.Contains(gotEnv, "BEADS_ACTOR=actor-1") {
		t.Fatalf("BeadsEnv missing pinned vars: %v", gotEnv)
	}
	for _, kv := range gotEnv {
		if strings.HasPrefix(kv, "BEADS_DB=") || strings.HasPrefix(kv, "BD_JSON_ENVELOPE=") {
			t.Fatalf("BeadsEnv failed to scrub %q", kv)
		}
	}

	// Verify Create + cache invalidation + memories.
	created, err := s.Tasks().Create(ctx, store.TaskCreateInput{
		Title:     "Created",
		Priority:  2,
		Labels:    []string{"next"},
		BlockedBy: []string{"task-1"},
	})
	if err != nil || created.ID != "task-2" {
		t.Fatalf("Create: %+v, err=%v", created, err)
	}
	if _, err := os.Stat(cacheFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected beads-cache file to be invalidated on write, stat err = %v", err)
	}
	if err := s.Tasks().Claim(ctx, "task-2", "claimer"); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if err := s.Tasks().SetStatus(ctx, "task-2", store.StatusInProgress); err != nil {
		t.Fatalf("SetStatus: %v", err)
	}
	if err := s.Tasks().AddDep(ctx, "task-2", "task-1", store.DepBlocks); err != nil {
		t.Fatalf("AddDep: %v", err)
	}
	val, err := s.Tasks().RecallMemory(ctx, "k1")
	if err != nil || val != "v1" {
		t.Fatalf("RecallMemory(k1) = %q, %v", val, err)
	}
	if _, err := s.Tasks().RecallMemory(ctx, "absent"); !errors.Is(err, store.ErrMemoryNotFound) {
		t.Fatalf("RecallMemory(absent) = %v, want ErrMemoryNotFound", err)
	}
	mems, err := s.Tasks().ListMemories(ctx)
	if err != nil || len(mems) != 2 || mems[0].Key != "k1" || mems[1].Key != "k2" {
		t.Fatalf("ListMemories = %+v, %v", mems, err)
	}
	if err := s.Tasks().RememberMemory(ctx, "k3", "v3", "worker-test"); err != nil {
		t.Fatalf("RememberMemory: %v", err)
	}
	if err := s.Tasks().DeleteMemory(ctx, "k3"); err != nil {
		t.Fatalf("DeleteMemory: %v", err)
	}
}

func TestLegacyEventStoreRotationWaitAndScopedCursors(t *testing.T) {
	ctx := context.Background()
	s, stateDir := openTestStore(t, func(cfg *legacy.Config) {
		// Small rotation threshold to exercise segment rotation and eviction.
		cfg.EventMaxFileBytes = 250
		cfg.EventMaxArchives = 2
		cfg.EventWaitPollInterval = 5 * time.Millisecond
	})

	for i := 0; i < 8; i++ {
		bead := "task-a"
		if i%2 == 1 {
			bead = "task-b"
		}
		ev, err := s.Events().Append(ctx, store.ProtocolEvent{
			Kind:     store.EventKindRunUpdated,
			Audience: []string{"device"},
			Subject:  store.EventSubject{Bead: bead},
			Text:     strings.Repeat("x", 80),
		})
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		if ev.Seq != int64(i+1) {
			t.Fatalf("Append %d seq = %d, want %d", i, ev.Seq, i+1)
		}
	}

	// Verify cursor.key was created with 0600 permissions inside events/.
	fi, err := os.Stat(filepath.Join(stateDir, "events", "cursor.key"))
	if err != nil {
		t.Fatalf("stat cursor.key: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("cursor.key perm = %o, want 0600", fi.Mode().Perm())
	}

	bounds, err := s.Events().Bounds(ctx)
	if err != nil {
		t.Fatalf("Bounds: %v", err)
	}
	if bounds.HighWater != 8 || bounds.FloorSeq <= 1 {
		t.Fatalf("expected rotation/eviction bounds with HighWater=8 FloorSeq>1, got %+v", bounds)
	}

	// Polling from before FloorSeq-1 reports Truncated=true.
	poll, err := s.Events().Poll(ctx, store.EventPollRequest{Since: 1, Limit: 10})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !poll.Truncated {
		t.Fatalf("expected Truncated=true when since=1 < floor=%d", bounds.FloorSeq)
	}

	// Scoped poll only sees task-a events and issues a reusable cur1.* cursor.
	scopeA := store.CursorScope{
		PrincipalID:   "worker:task-a",
		RevocationGen: "r1",
		Bead:          "task-a",
	}
	page1, _, err := s.Events().PollScoped(ctx, store.ScopedEventPollRequest{
		Scope: scopeA,
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("PollScoped: %v", err)
	}
	if !strings.HasPrefix(page1.NextCursor, store.CursorPrefix) {
		t.Fatalf("expected cur1.* cursor, got %q", page1.NextCursor)
	}
	for _, ev := range page1.Events {
		if ev.Subject.Bead != "task-a" {
			t.Fatalf("scoped poll leaked foreign event: %+v", ev)
		}
	}

	// WaitScoped wakes promptly when a matching event is appended concurrently.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(15 * time.Millisecond)
		_, _ = s.Events().Append(ctx, store.ProtocolEvent{
			Kind:     store.EventKindRunFinished,
			Audience: []string{"device"},
			Subject:  store.EventSubject{Bead: "task-a"},
			Text:     "done",
		})
	}()
	page2, timedOut, err := s.Events().WaitScoped(ctx, store.ScopedEventPollRequest{
		Scope:  scopeA,
		Cursor: page1.NextCursor,
	}, 2*time.Second, nil)
	wg.Wait()
	if err != nil || timedOut || len(page2.Events) != 1 || page2.Events[0].Kind != store.EventKindRunFinished {
		t.Fatalf("WaitScoped got page=%+v timedOut=%v err=%v", page2, timedOut, err)
	}
}

func TestLegacyRunStoreDelegationsJobsClaimsHoldsAndKeys(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
	s, stateDir := openTestStore(t)

	// Delegations: create, dedupe, conflict, transition-if, reply, amend, notified.
	d1, err := s.Runs().CreateDelegation(ctx, store.DelegationRequest{
		Key:       "dlg-key-1",
		Goal:      "Implement store interfaces",
		Bead:      "task-10",
		CreatedBy: "desk",
	}, now)
	if err != nil || d1.Deduped || d1.State != store.RunStateQueued {
		t.Fatalf("CreateDelegation 1: %+v, err=%v", d1, err)
	}
	d1Dup, err := s.Runs().CreateDelegation(ctx, store.DelegationRequest{
		Key:       "dlg-key-1",
		Goal:      "Implement store interfaces",
		Bead:      "task-10",
		CreatedBy: "desk",
	}, now.Add(time.Second))
	if err != nil || !d1Dup.Deduped || d1Dup.ID != d1.ID {
		t.Fatalf("CreateDelegation dedupe: %+v, err=%v", d1Dup, err)
	}
	_, err = s.Runs().CreateDelegation(ctx, store.DelegationRequest{
		Key:       "dlg-key-1",
		Goal:      "Different goal",
		Bead:      "task-10",
		CreatedBy: "desk",
	}, now)
	if !errors.Is(err, store.ErrKeyConflict) {
		t.Fatalf("expected ErrKeyConflict on mismatched key reuse, got %v", err)
	}

	// Ensure zero leftover .tmp-* staging dirs in delegations/.
	entries, err := os.ReadDir(filepath.Join(stateDir, "delegations"))
	if err != nil {
		t.Fatalf("readdir delegations: %v", err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".tmp-") {
			t.Fatalf("unexpected leftover staging dir %s", ent.Name())
		}
	}

	dRun, changed, err := s.Runs().TransitionDelegation(ctx, d1.ID, store.RunStateQueued, store.RunStateRunning, "started", "coord", now.Add(time.Minute))
	if err != nil || !changed || dRun.State != store.RunStateRunning {
		t.Fatalf("TransitionDelegation: %+v changed=%v err=%v", dRun, changed, err)
	}
	_, changed, err = s.Runs().TransitionDelegation(ctx, d1.ID, store.RunStateQueued, store.RunStateRunning, "duplicate claim", "coord", now.Add(2*time.Minute))
	if err != nil || changed {
		t.Fatalf("expected conditional transition from wrong state to be no-op, changed=%v err=%v", changed, err)
	}
	dDone, err := s.Runs().ReplyDelegation(ctx, d1.ID, store.DelegationReply{
		By: "coord",
		Result: &store.RunResult{
			Outcome: store.RunStateDone,
			Summary: "shipped",
			Beads:   []string{"task-10"},
		},
	}, now.Add(3*time.Minute))
	if err != nil || !dDone.Terminal || dDone.State != store.RunStateDone {
		t.Fatalf("ReplyDelegation: %+v err=%v", dDone, err)
	}
	dAmend, changedFields, err := s.Runs().AmendDelegation(ctx, d1.ID, store.DelegationAmend{
		By:    "coord",
		Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"shipped v2"`)},
	}, now.Add(4*time.Minute))
	if err != nil || dAmend.Summary != "shipped v2" || len(changedFields) != 1 || changedFields[0] != "summary" {
		t.Fatalf("AmendDelegation: %+v changed=%v err=%v", dAmend, changedFields, err)
	}
	dNotif, err := s.Runs().MarkDelegationNotified(ctx, d1.ID, now.Add(5*time.Minute))
	if err != nil || !dNotif.Notified {
		t.Fatalf("MarkDelegationNotified: %+v err=%v", dNotif, err)
	}

	// Jobs: create, dedupe, key conflict, prefix lookup, append event.
	js := store.JobSpec{
		Key: "job-merge-10",
		Request: store.JobRequest{
			Verb:   store.JobVerbMerge,
			Target: "task-10",
			Class:  4,
			By:     "coord",
		},
		CreatedAt: now,
	}
	jv, existed, err := s.Runs().CreateJob(ctx, js)
	if err != nil || existed || jv.State != store.RunStateQueued {
		t.Fatalf("CreateJob: %+v existed=%v err=%v", jv, existed, err)
	}
	jv2, existed, err := s.Runs().CreateJob(ctx, js)
	if err != nil || !existed || !jv2.Deduped || jv2.Job != jv.Job {
		t.Fatalf("CreateJob dedupe: %+v existed=%v err=%v", jv2, existed, err)
	}
	conflictSpec := js
	conflictSpec.Request.Target = "task-99"
	if _, _, err := s.Runs().CreateJob(ctx, conflictSpec); !errors.Is(err, store.ErrKeyConflict) {
		t.Fatalf("expected ErrKeyConflict on job key reuse with different request, got %v", err)
	}
	gotSpec, _, gotView, err := s.Runs().GetJob(ctx, jv.Job[:8])
	if err != nil || gotSpec.ID != jv.Job || gotView.Job != jv.Job {
		t.Fatalf("GetJob by prefix: spec=%+v view=%+v err=%v", gotSpec, gotView, err)
	}
	if err := s.Runs().AppendJobEvent(ctx, gotSpec, store.JobEvent{
		At:      now.Add(time.Second),
		Kind:    store.JobEventDone,
		Bead:    "task-10",
		Class:   4,
		Level:   5,
		Summary: "merged",
	}); err != nil {
		t.Fatalf("AppendJobEvent: %v", err)
	}
	_, evs, doneView, err := s.Runs().GetJob(ctx, jv.Job)
	if err != nil || len(evs) != 2 || !doneView.Terminal || doneView.State != store.RunStateDone {
		t.Fatalf("GetJob after done: evs=%d view=%+v err=%v", len(evs), doneView, err)
	}

	// Answer claims & holds & QMP idempotency keys.
	owner, claimed, err := s.Runs().ClaimJobAnswer(ctx, "question", "task-10", "abcd1234", jv.Job, now)
	if err != nil || !claimed || owner != jv.Job {
		t.Fatalf("ClaimJobAnswer 1: owner=%q claimed=%v err=%v", owner, claimed, err)
	}
	owner2, claimed2, err := s.Runs().ClaimJobAnswer(ctx, "question", "task-10", "abcd1234", "other-job", now)
	if err != nil || claimed2 || owner2 != jv.Job {
		t.Fatalf("ClaimJobAnswer contention: owner=%q claimed=%v err=%v", owner2, claimed2, err)
	}
	if err := s.Runs().SetTaskHold(ctx, store.TaskHold{Bead: "task-10", JobID: jv.Job, By: "operator", Why: "wait", At: now}); err != nil {
		t.Fatalf("SetTaskHold: %v", err)
	}
	if hold, ok, err := s.Runs().GetTaskHold(ctx, "task-10"); err != nil || !ok || hold.Why != "wait" {
		t.Fatalf("GetTaskHold: %+v ok=%v err=%v", hold, ok, err)
	}
	if had, err := s.Runs().ClearTaskHold(ctx, "task-10"); err != nil || !had {
		t.Fatalf("ClearTaskHold: had=%v err=%v", had, err)
	}

	rec := store.IdempotencyKeyRecord{
		Family:        "lease",
		Key:           "idem-k1",
		RequestDigest: "sha-1",
		ID:            "ls-1",
		State:         store.IdempotencyKeyDone,
		Result:        json.RawMessage(`{"ok":true}`),
		CreatedAt:     now,
	}
	if err := s.Runs().PutIdempotencyKey(ctx, rec); err != nil {
		t.Fatalf("PutIdempotencyKey: %v", err)
	}
	gotKey, err := s.Runs().GetIdempotencyKey(ctx, "lease", "idem-k1")
	if err != nil || gotKey == nil || gotKey.ID != "ls-1" {
		t.Fatalf("GetIdempotencyKey: %+v err=%v", gotKey, err)
	}
	if err := s.Runs().DeleteIdempotencyKey(ctx, "lease", "idem-k1"); err != nil {
		t.Fatalf("DeleteIdempotencyKey: %v", err)
	}
}

func TestLegacyReviewVerifyDistillAndFrictionStores(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 16, 0, 0, 0, time.UTC)
	s, stateDir := openTestStore(t)

	// ReviewStore: save/get/list/delete and non-blocking WithLock returning ErrBusy.
	sha := strings.Repeat("a", 40)
	loop := store.ReviewLoopState{
		Bead:            "task-20",
		State:           store.ReviewStatePending,
		CurrentRound:    1,
		LastHeadSHA:     sha,
		UpdatedAt:       now,
		Rounds:          []store.ReviewRound{{Round: 1, HeadSHA: sha, RequestedAt: now}},
		ReviewerRole:    "reviewer",
		ReviewerSpawned: true,
	}
	if err := s.Reviews().Save(ctx, loop); err != nil {
		t.Fatalf("Reviews.Save: %v", err)
	}
	gotLoop, ok, err := s.Reviews().Get(ctx, "task-20")
	if err != nil || !ok || gotLoop.LastHeadSHA != sha {
		t.Fatalf("Reviews.Get: %+v ok=%v err=%v", gotLoop, ok, err)
	}
	if err := s.Reviews().WithLock(ctx, "task-20", func() error {
		// Re-acquiring non-blocking lock on the same task must fail with ErrBusy.
		if err := s.Reviews().WithLock(ctx, "task-20", func() error { return nil }); !errors.Is(err, store.ErrBusy) {
			t.Fatalf("nested ReviewStore.WithLock = %v, want ErrBusy", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("Reviews.WithLock: %v", err)
	}

	// VerifyStore: legacy state.json fallback before verify-state.json exists, then dedicated file.
	legacyStateJSON := `{"verified":{"task-old":{"updated":"2026-06-01T16:00:00Z","line":"stale"}},"verify_repos":{"owner/repo":{"head":"abc","searched":"2026-06-01T16:00:00Z"}}}`
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir stateDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), []byte(legacyStateJSON), 0o644); err != nil {
		t.Fatalf("write legacy state.json: %v", err)
	}
	if mark, ok, err := s.Verify().GetMark(ctx, "task-old"); err != nil || !ok || mark.Line != "stale" {
		t.Fatalf("Verify.GetMark legacy fallback: %+v ok=%v err=%v", mark, ok, err)
	}
	if err := s.Verify().PutMark(ctx, "task-20", store.VerifyMark{Updated: now, FullAt: now, At: now, Line: "fresh"}); err != nil {
		t.Fatalf("Verify.PutMark: %v", err)
	}
	if err := s.Verify().PutRepo(ctx, "owner/repo", store.VerifyRepo{Head: sha, Searched: now}); err != nil {
		t.Fatalf("Verify.PutRepo: %v", err)
	}
	if repo, ok, err := s.Verify().GetRepo(ctx, "owner/repo"); err != nil || !ok || repo.Head != sha {
		t.Fatalf("Verify.GetRepo: %+v ok=%v err=%v", repo, ok, err)
	}

	// DistillStore: upsert, sort order, scan watermark.
	p1 := store.DistillProposal{
		Kind:          store.DistillKindMemory,
		Status:        store.DistillStatusPending,
		Class:         3,
		Signal:        "lesson",
		NormalizedKey: "key-low",
		Summary:       "low count",
		Occurrences:   1,
		FirstSeen:     now,
		LastSeen:      now,
	}
	p2 := store.DistillProposal{
		Kind:          store.DistillKindMemory,
		Status:        store.DistillStatusPending,
		Class:         3,
		Signal:        "lesson",
		NormalizedKey: "key-high",
		Summary:       "high count",
		Occurrences:   5,
		FirstSeen:     now,
		LastSeen:      now,
	}
	if err := s.Distill().UpsertProposal(ctx, p1); err != nil {
		t.Fatalf("Distill.UpsertProposal 1: %v", err)
	}
	if err := s.Distill().UpsertProposal(ctx, p2); err != nil {
		t.Fatalf("Distill.UpsertProposal 2: %v", err)
	}
	if err := s.Distill().SetLastScanAt(ctx, now); err != nil {
		t.Fatalf("Distill.SetLastScanAt: %v", err)
	}
	pending, err := s.Distill().ListProposals(ctx, store.DistillStatusPending)
	if err != nil || len(pending) != 2 || pending[0].NormalizedKey != "key-high" {
		t.Fatalf("Distill.ListProposals order: %+v err=%v", pending, err)
	}

	// FrictionStore: record with redaction, verify 0600 permissions, list filtering.
	rec, redacted, err := s.Friction().Record(ctx, store.FrictionInput{
		Category: store.FrictionCategoryCI,
		Summary:  "CI failed with Bearer tok-secret-999999999",
		Bead:     "task-20",
		Source:   "cli",
		At:       now,
	})
	if err != nil || !redacted || strings.Contains(rec.Summary, "tok-secret") {
		t.Fatalf("Friction.Record: %+v redacted=%v err=%v", rec, redacted, err)
	}
	fi, err := os.Stat(filepath.Join(stateDir, "friction.jsonl"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("friction.jsonl perm = %v, err=%v", fi, err)
	}
	list, err := s.Friction().List(ctx, store.FrictionFilter{Category: store.FrictionCategoryCI, Bead: "task-20"})
	if err != nil || len(list) != 1 || list[0].Fingerprint != rec.Fingerprint {
		t.Fatalf("Friction.List: %+v err=%v", list, err)
	}
}

func TestLegacyOpsStoreAllOperationalDomains(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 18, 0, 0, 0, time.UTC)
	memAuth := waitauthority.NewMemoryStore(nil)
	s, stateDir := openTestStore(t, func(cfg *legacy.Config) {
		cfg.Authority = memAuth
	})

	if s.Authority() != memAuth {
		t.Fatalf("Authority() did not return injected StorageBackend")
	}

	// Ticker state + heartbeat merge.
	if err := s.Ops().SaveTickerState(ctx, store.TickerState{
		LastTick: now,
		Login:    "operator",
		Threads:  map[string]store.TickerSnapshot{"task-1": {PRNumber: 7}},
		PRs:      map[string]store.PRSnapshot{"task-1": {Number: 7, State: "OPEN"}},
	}); err != nil {
		t.Fatalf("SaveTickerState: %v", err)
	}
	if err := s.Ops().SaveTickerHeartbeat(ctx, store.TickerHeartbeat{
		LastTick:  now.Add(15 * time.Second),
		Intervals: &store.TickerIntervals{Tick: 15 * time.Second},
	}); err != nil {
		t.Fatalf("SaveTickerHeartbeat: %v", err)
	}
	ts, err := s.Ops().LoadTickerState(ctx)
	if err != nil || !ts.LastTick.Equal(now.Add(15*time.Second)) || ts.Threads["task-1"].PRNumber != 7 {
		t.Fatalf("LoadTickerState heartbeat merge: %+v err=%v", ts, err)
	}

	// Inbox write, list, archive.
	inboxID, err := s.Ops().WriteInboxEvent(ctx, store.InboxEvent{Bead: "task-1", Kind: "needs_you", Summary: "check", At: now})
	if err != nil || inboxID == "" {
		t.Fatalf("WriteInboxEvent: %q err=%v", inboxID, err)
	}
	if items, err := s.Ops().ListInbox(ctx); err != nil || len(items) != 1 || items[0].ID != inboxID {
		t.Fatalf("ListInbox: %+v err=%v", items, err)
	}
	if n, err := s.Ops().ArchiveInbox(ctx, []string{inboxID}); err != nil || n != 1 {
		t.Fatalf("ArchiveInbox: n=%d err=%v", n, err)
	}
	if archived, err := s.Ops().ListArchivedInbox(ctx, now.Add(-time.Minute)); err != nil || len(archived) != 1 {
		t.Fatalf("ListArchivedInbox: %+v err=%v", archived, err)
	}

	// Desk monotonic cursor, events, archive, escalations.
	de1, id1, err := s.Ops().WriteDeskEvent(ctx, store.DeskEvent{Kind: store.DeskKindDecisionNeeded, Bead: "task-1", At: now})
	if err != nil || id1 == "" {
		t.Fatalf("WriteDeskEvent 1: %v", err)
	}
	// Passing an earlier timestamp must still strictly advance the desk watermark.
	de2, id2, err := s.Ops().WriteDeskEvent(ctx, store.DeskEvent{Kind: store.DeskKindDecisionNeeded, Bead: "task-1", At: now.Add(-time.Hour)})
	if err != nil || !de2.At.After(de1.At) || id2 == id1 {
		t.Fatalf("WriteDeskEvent monotonic cursor failed: de1=%v de2=%v", de1.At, de2.At)
	}
	if _, err := s.Ops().ArchiveDeskEvents(ctx, []string{id1}); err != nil {
		t.Fatalf("ArchiveDeskEvents: %v", err)
	}
	if err := s.Ops().SaveDeskEscalations(ctx, store.DeskEscalations{Seen: map[string]time.Time{"k": now}, Routed: map[string]string{"k": id2}}); err != nil {
		t.Fatalf("SaveDeskEscalations: %v", err)
	}
	if esc, err := s.Ops().LoadDeskEscalations(ctx); err != nil || esc.Routed["k"] != id2 {
		t.Fatalf("LoadDeskEscalations: %+v err=%v", esc, err)
	}

	// Outbox messages & ledger.
	if err := s.Ops().QueueOutbox(ctx, store.OutboxMessage{Host: store.OutboxHostLocal, Agent: "task-1", Kind: store.OutboxKindBrief, Body: "hello"}); err != nil {
		t.Fatalf("QueueOutbox: %v", err)
	}
	if err := s.Ops().MoveOutbox(ctx, "task-1", "task-2"); err != nil {
		t.Fatalf("MoveOutbox: %v", err)
	}
	if msg, ok, err := s.Ops().ConsumeOutbox(ctx, store.OutboxHostLocal, "task-2", store.OutboxKindBrief); err != nil || !ok || msg.Body != "hello" {
		t.Fatalf("ConsumeOutbox: %+v ok=%v err=%v", msg, ok, err)
	}
	if err := s.Ops().WithOutboxLedgerLock(ctx, func(l *store.OutboxLedger) (bool, error) {
		l.Channels["desk"] = store.OutboxSurfaceState{
			Cursor: "c1",
			Entries: map[string]store.OutboxEntry{
				"task-1": {ItemID: "task-1", LastReportedStatus: "waiting", FirstReportedAt: now, LastReportedAt: now, DayCount: 1, ContentHash: "h1"},
			},
		}
		return true, nil
	}); err != nil {
		t.Fatalf("WithOutboxLedgerLock: %v", err)
	}
	if ledger, err := s.Ops().LoadOutboxLedger(ctx); err != nil || ledger.Channels["desk"].Entries["task-1"].DayCount != 1 {
		t.Fatalf("LoadOutboxLedger: %+v err=%v", ledger, err)
	}

	// Autonomy + stop file + journal.
	lvl := 5
	if err := s.Ops().SaveAutonomy(ctx, store.AutonomyState{Level: &lvl}); err != nil {
		t.Fatalf("SaveAutonomy: %v", err)
	}
	if ast, ok, err := s.Ops().LoadAutonomy(ctx); err != nil || !ok || ast.Level == nil || *ast.Level != 5 {
		t.Fatalf("LoadAutonomy: %+v ok=%v err=%v", ast, ok, err)
	}
	if err := s.Ops().SetAutonomyStopped(ctx, true, now); err != nil {
		t.Fatalf("SetAutonomyStopped(true): %v", err)
	}
	if stopped, err := s.Ops().IsAutonomyStopped(ctx); err != nil || !stopped {
		t.Fatalf("IsAutonomyStopped = %v, %v", stopped, err)
	}
	if err := s.Ops().SetAutonomyStopped(ctx, false, now); err != nil {
		t.Fatalf("SetAutonomyStopped(false): %v", err)
	}
	if err := s.Ops().AppendJournal(ctx, store.JournalRecord{At: now, Kind: "check", Bead: "task-1", Class: 2, Pass: true, Text: "ok"}); err != nil {
		t.Fatalf("AppendJournal: %v", err)
	}
	if jrecs, err := s.Ops().ReadJournal(ctx, now.Add(-time.Second)); err != nil || len(jrecs) != 1 {
		t.Fatalf("ReadJournal: %+v err=%v", jrecs, err)
	}

	// Cards, milestones, messages, signals, leases.
	if err := s.Ops().SaveQuestionCard(ctx, store.QuestionCard{Bead: "task-1", Hash: "h1", Question: "Proceed?", Class: 3, CreatedAt: now}); err != nil {
		t.Fatalf("SaveQuestionCard: %v", err)
	}
	if card, ok, err := s.Ops().GetQuestionCard(ctx, "task-1"); err != nil || !ok || card.Hash != "h1" {
		t.Fatalf("GetQuestionCard: %+v ok=%v err=%v", card, ok, err)
	}
	if err := s.Ops().AppendMilestone(ctx, store.MilestoneRecord{Bead: "task-1", Phase: "pr_opened", Status: "done", Summary: "opened", At: now}); err != nil {
		t.Fatalf("AppendMilestone: %v", err)
	}
	if ms, err := s.Ops().ListMilestones(ctx, "task-1"); err != nil || len(ms) != 1 {
		t.Fatalf("ListMilestones: %+v err=%v", ms, err)
	}
	if err := s.Ops().SaveMessage(ctx, store.WorkerMessage{ID: "msg-1", To: store.WorkerMessageTo{Bead: "task-1"}, Urgency: "next_turn", Text: "hi", State: "queued", CreatedAt: now}); err != nil {
		t.Fatalf("SaveMessage: %v", err)
	}
	if err := s.Ops().AppendMessageEvent(ctx, "msg-1", store.WorkerMessageEvent{At: now, State: "delivered"}); err != nil {
		t.Fatalf("AppendMessageEvent: %v", err)
	}
	if mevs, err := s.Ops().ListMessageEvents(ctx, "msg-1"); err != nil || len(mevs) != 1 {
		t.Fatalf("ListMessageEvents: %+v err=%v", mevs, err)
	}
	sig1, err := s.Ops().AppendSignal(ctx, store.SignalRecord{ID: "sg-1", Bead: "task-1", Name: "deploy", Value: "ready", Source: "observed", At: now})
	if err != nil || sig1.Seq != 1 {
		t.Fatalf("AppendSignal 1: %+v err=%v", sig1, err)
	}
	sig2, err := s.Ops().AppendSignal(ctx, store.SignalRecord{ID: "sg-2", Bead: "task-1", Name: "deploy", Value: "done", Source: "observed", At: now})
	if err != nil || sig2.Seq != 2 {
		t.Fatalf("AppendSignal 2: %+v err=%v", sig2, err)
	}
	if latest, ok, err := s.Ops().LatestSignal(ctx, "task-1", "deploy"); err != nil || !ok || latest.Seq != 2 {
		t.Fatalf("LatestSignal: %+v ok=%v err=%v", latest, ok, err)
	}
	f1, err := s.Ops().NextLeaseFence(ctx, "deploy:svc-a")
	if err != nil || f1 != 1 {
		t.Fatalf("NextLeaseFence 1: %d err=%v", f1, err)
	}
	f2, err := s.Ops().NextLeaseFence(ctx, "deploy:svc-a")
	if err != nil || f2 != 2 {
		t.Fatalf("NextLeaseFence 2: %d err=%v", f2, err)
	}
	if err := s.Ops().SaveLease(ctx, store.ResourceLease{ID: "ls-1", Resource: "deploy:svc-a", Holder: store.LeaseHolder{Bead: "task-1"}, Fencing: f2, State: "held", AcquiredAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatalf("SaveLease: %v", err)
	}
	if l, err := s.Ops().GetLease(ctx, "deploy:svc-a"); err != nil || l == nil || l.Fencing != 2 {
		t.Fatalf("GetLease: %+v err=%v", l, err)
	}

	// Watches, timers, schedules, snoozes, source health, plans, workflows, councils.
	if err := s.Ops().SaveWatches(ctx, []store.Watch{{ID: "w-1", Bead: "task-1", Kind: "signal", Status: "active", CreatedAt: now, NextCheck: now}}); err != nil {
		t.Fatalf("SaveWatches: %v", err)
	}
	if ws, err := s.Ops().LoadWatches(ctx); err != nil || len(ws) != 1 {
		t.Fatalf("LoadWatches: %+v err=%v", ws, err)
	}
	if err := s.Ops().SaveTimer(ctx, store.Timer{ID: "tm-1", Bead: "task-1", DueAt: now.Add(time.Minute), CreatedAt: now, Status: "pending"}); err != nil {
		t.Fatalf("SaveTimer: %v", err)
	}
	if tms, err := s.Ops().ListTimers(ctx); err != nil || len(tms) != 1 {
		t.Fatalf("ListTimers: %+v err=%v", tms, err)
	}
	if err := s.Ops().WithScheduleLock(ctx, func(st *store.ScheduleState) (bool, error) {
		st.Schedules["nightly"] = store.ScheduleStateEntry{LastOutcome: "created", LastBeadID: "task-1"}
		return true, nil
	}); err != nil {
		t.Fatalf("WithScheduleLock: %v", err)
	}
	if err := s.Ops().MutateSnoozeState(ctx, now, func(st *store.SnoozeState) error {
		st.Beads["task-1"] = store.SnoozeEntry{Until: now.Add(time.Hour), CreatedAt: now}
		return nil
	}); err != nil {
		t.Fatalf("MutateSnoozeState: %v", err)
	}
	if err := s.Ops().UpdateSourceHealth(ctx, func(st *store.SourceHealthState) (bool, error) {
		st.Sources["github"] = store.SourceHealth{Source: "github", State: store.SourceStateHealthy}
		return true, nil
	}); err != nil {
		t.Fatalf("UpdateSourceHealth: %v", err)
	}
	plan := store.ExecutionPlan{Bead: "task-1", Steps: []store.PlanStep{{Op: "github.pr.merge"}}}
	planDigest, err := plan.Digest()
	if err != nil {
		t.Fatalf("plan.Digest: %v", err)
	}
	if err := s.Ops().SavePlan(ctx, planDigest, plan); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}
	if err := s.Ops().AppendPlanEvent(ctx, planDigest, store.PlanEvent{At: now, Kind: "checked", Class: 4, Level: 5, Pass: true}); err != nil {
		t.Fatalf("AppendPlanEvent: %v", err)
	}
	if err := s.Ops().SaveWorkflow(ctx, store.WorkflowSpec{ID: "wf-1", Bead: "task-1", Steps: []store.WorkflowStep{{Name: "s1", Kind: "milestone"}}}); err != nil {
		t.Fatalf("SaveWorkflow: %v", err)
	}
	if err := s.Ops().AppendWorkflowEvent(ctx, "wf-1", store.WorkflowEvent{At: now, Kind: "started"}); err != nil {
		t.Fatalf("AppendWorkflowEvent: %v", err)
	}
	if err := s.Ops().SaveCouncil(ctx, store.CouncilState{Bead: "task-1", Phase: "deliberating", StartedAt: now, Deadline: now.Add(time.Hour), UpdatedAt: now}); err != nil {
		t.Fatalf("SaveCouncil: %v", err)
	}

	// Tap nonce replay protection & expiry pruning (strictly never touches tap/secret).
	spent, err := s.Ops().ConsumeTapNonce(ctx, "nonce-1", now.Add(time.Minute), now)
	if err != nil || spent {
		t.Fatalf("ConsumeTapNonce first: spent=%v err=%v", spent, err)
	}
	spent, err = s.Ops().ConsumeTapNonce(ctx, "nonce-1", now.Add(time.Minute), now.Add(30*time.Second))
	if err != nil || !spent {
		t.Fatalf("ConsumeTapNonce replay: spent=%v err=%v", spent, err)
	}
	spent, err = s.Ops().ConsumeTapNonce(ctx, "nonce-1", now.Add(5*time.Minute), now.Add(2*time.Minute))
	if err != nil || spent {
		t.Fatalf("ConsumeTapNonce after expiry prune: spent=%v err=%v", spent, err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "tap", "secret")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("TapNonceOps must never create or touch tap/secret, stat err = %v", err)
	}

	// Notify, desktop, inbox runner, digest, layer2 decisions.
	if err := s.Ops().SaveNotifyStatus(ctx, store.NotifyStatusFile{Sinks: map[string]store.NotifySinkState{"hook": {TotalSent: 1}}}); err != nil {
		t.Fatalf("SaveNotifyStatus: %v", err)
	}
	if err := s.Ops().SaveDesktopJournal(ctx, store.DesktopJournal{Items: map[string]store.DesktopReceipt{"k": {Reason: "needs_you", State: "submitted", Detected: now}}}); err != nil {
		t.Fatalf("SaveDesktopJournal: %v", err)
	}
	if err := s.Ops().SaveInboxRunnerState(ctx, store.InboxRunnerState{LastAcked: 2, Attempts: map[string]store.InboxRunnerAttempt{}}); err != nil {
		t.Fatalf("SaveInboxRunnerState: %v", err)
	}
	if err := s.Ops().SaveDigestState(ctx, store.DigestState{At: now, Beads: map[string]int{"task-1": 1}, PRs: map[string]store.DigestPR{}}); err != nil {
		t.Fatalf("SaveDigestState: %v", err)
	}
	if err := s.Ops().SaveLayer2Decision(ctx, store.Layer2Decision{Hash: "0123abcd", Dialog: store.Layer2Dialog{Method: "confirm", Title: "Run?"}, RaisedAt: now, LastRaisedAt: now, Raised: 1}); err != nil {
		t.Fatalf("SaveLayer2Decision: %v", err)
	}
	if d, ok, err := s.Ops().GetLayer2Decision(ctx, "0123abcd"); err != nil || !ok || d.Raised != 1 {
		t.Fatalf("GetLayer2Decision: %+v ok=%v err=%v", d, ok, err)
	}

	// Verify exact on-disk path layout parity with legacy root persistence.
	expectedFiles := []string{
		"state.json",
		"outbox-ledger.json",
		"autonomy.json",
		"journal.jsonl",
		"schedules.json",
		"snooze.json",
		"source-health.json",
		"inbox-runner.json",
		"digest-state.json",
		filepath.Join("desk", "cursor.json"),
		filepath.Join("desk", "escalations.json"),
		filepath.Join("cards", "task-1", "question.json"),
		filepath.Join("cards", "task-1", "milestones.jsonl"),
		filepath.Join("messages", "msg-1", "message.json"),
		filepath.Join("messages", "msg-1", "events.jsonl"),
		filepath.Join("signals", "task-1", "deploy.jsonl"),
		filepath.Join("leases", store.SHA256Hex([]byte("deploy:svc-a")), "lease.json"),
		filepath.Join("leases", store.SHA256Hex([]byte("deploy:svc-a")), "fence"),
		filepath.Join("watches", "watches.json"),
		filepath.Join("timers", "tm-1.json"),
		filepath.Join("plans", planDigest, "plan.json"),
		filepath.Join("plans", planDigest, "events.jsonl"),
		filepath.Join("workflows", "wf-1", "spec.json"),
		filepath.Join("workflows", "wf-1", "events.jsonl"),
		filepath.Join("councils", "task-1", "state.json"),
		filepath.Join("tap", "used.json"),
		filepath.Join("notify", "status.json"),
		filepath.Join("desktop", "notifications.json"),
		filepath.Join("coordinator", "exec", "decisions", "0123abcd.json"),
	}
	for _, rel := range expectedFiles {
		if _, err := os.Stat(filepath.Join(stateDir, rel)); err != nil {
			t.Errorf("expected legacy artifact %s on disk: %v", rel, err)
		}
	}
}

func TestLegacyConcurrencyInvariants(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)
	s, _ := openTestStore(t)

	const workers = 12

	// 1. Concurrent EventStore.Append yields strictly contiguous unique sequences 1..workers.
	seqCh := make(chan int64, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ev, err := s.Events().Append(ctx, store.ProtocolEvent{
				Kind:    store.EventKindRunUpdated,
				Subject: store.EventSubject{Bead: "task-race"},
				Text:    "concurrent",
			})
			if err != nil {
				t.Errorf("Append %d: %v", idx, err)
				return
			}
			seqCh <- ev.Seq
		}(i)
	}
	wg.Wait()
	close(seqCh)
	seqs := make([]int64, 0, workers)
	for seq := range seqCh {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	if len(seqs) != workers {
		t.Fatalf("got %d event seqs, want %d", len(seqs), workers)
	}
	for i, got := range seqs {
		if got != int64(i+1) {
			t.Fatalf("concurrent event seqs = %v, want 1..%d", seqs, workers)
		}
	}

	// 2. Concurrent keyed CreateDelegation deduplicates to one ID with exactly one fresh creator.
	type dlgRes struct {
		id      string
		deduped bool
	}
	dlgCh := make(chan dlgRes, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			d, err := s.Runs().CreateDelegation(ctx, store.DelegationRequest{
				Key:       "shared-key",
				Goal:      "concurrent create",
				Bead:      "task-race",
				CreatedBy: "desk",
			}, now)
			if err != nil {
				t.Errorf("CreateDelegation %d: %v", idx, err)
				return
			}
			dlgCh <- dlgRes{id: d.ID, deduped: d.Deduped}
		}(i)
	}
	wg.Wait()
	close(dlgCh)
	ids := make([]string, 0, workers)
	dedupedCount := 0
	for res := range dlgCh {
		ids = append(ids, res.id)
		if res.deduped {
			dedupedCount++
		}
	}
	if len(ids) != workers || ids[0] == "" {
		t.Fatalf("expected %d delegation results, got %v", workers, ids)
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] != ids[0] {
			t.Fatalf("concurrent keyed delegations diverged: %v", ids)
		}
	}
	if dedupedCount != workers-1 {
		t.Fatalf("expected %d deduped callers, got %d", workers-1, dedupedCount)
	}

	// 3. Concurrent ConsumeTapNonce allows exactly one spend and rejects all replays.
	nonceCh := make(chan bool, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			spent, err := s.Ops().ConsumeTapNonce(ctx, "race-nonce", now.Add(time.Hour), now)
			if err != nil {
				t.Errorf("ConsumeTapNonce: %v", err)
				return
			}
			nonceCh <- spent
		}()
	}
	wg.Wait()
	close(nonceCh)
	firstWins := 0
	for spent := range nonceCh {
		if !spent {
			firstWins++
		}
	}
	if firstWins != 1 {
		t.Fatalf("expected exactly 1 unspent winner for nonce, got %d", firstWins)
	}

	// 4. Concurrent NextLeaseFence under WithLeaseLock produces unique monotonic fences 1..workers.
	fenceCh := make(chan int64, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if err := s.Ops().WithLeaseLock(ctx, "iac:stack-a", func() error {
				f, err := s.Ops().NextLeaseFence(ctx, "iac:stack-a")
				if err != nil {
					return err
				}
				fenceCh <- f
				return nil
			}); err != nil {
				t.Errorf("WithLeaseLock %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()
	close(fenceCh)
	fences := make([]int64, 0, workers)
	for f := range fenceCh {
		fences = append(fences, f)
	}
	slices.Sort(fences)
	if len(fences) != workers {
		t.Fatalf("got %d fences, want %d", len(fences), workers)
	}
	for i, f := range fences {
		if f != int64(i+1) {
			t.Fatalf("concurrent lease fences = %v, want 1..%d", fences, workers)
		}
	}
}

func TestLegacyReadOnlyCorruptAndPathTraversalGuards(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)

	// Read-only store must refuse writes with ErrReadOnly.
	ro, _ := openTestStore(t, func(cfg *legacy.Config) {
		cfg.ReadOnly = true
	})
	if _, err := ro.Tasks().Create(ctx, store.TaskCreateInput{Title: "blocked"}); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly Tasks.Create = %v, want ErrReadOnly", err)
	}
	if _, err := ro.Events().Append(ctx, store.ProtocolEvent{Kind: store.EventKindRunCreated}); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly Events.Append = %v, want ErrReadOnly", err)
	}
	if _, err := ro.Runs().CreateDelegation(ctx, store.DelegationRequest{Goal: "x"}, now); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly CreateDelegation = %v, want ErrReadOnly", err)
	}
	if err := ro.Reviews().Save(ctx, store.ReviewLoopState{Bead: "task-1"}); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly Reviews.Save = %v, want ErrReadOnly", err)
	}
	if _, err := ro.Ops().ConsumeTapNonce(ctx, "n1", now.Add(time.Minute), now); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly ConsumeTapNonce = %v, want ErrReadOnly", err)
	}

	// Path traversal and invalid identifier guards.
	rw, stateDir := openTestStore(t)
	if _, _, err := rw.Reviews().Get(ctx, "../escape"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("Reviews.Get traversal = %v, want ErrInvalidInput", err)
	}
	if err := rw.Ops().QueueOutbox(ctx, store.OutboxMessage{Host: "../escape", Agent: "a", Kind: store.OutboxKindBrief}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("QueueOutbox host traversal = %v, want ErrInvalidInput", err)
	}
	if _, _, err := rw.Ops().GetLayer2Decision(ctx, "../evil"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("GetLayer2Decision invalid hash = %v, want ErrInvalidInput", err)
	}
	if _, err := rw.Runs().GetDelegation(ctx, "../evil"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("GetDelegation invalid id = %v, want ErrInvalidInput", err)
	}
	if _, err := rw.Ops().WriteInboxEvent(ctx, store.InboxEvent{Bead: "task-1", Kind: "../escape"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("WriteInboxEvent kind traversal = %v, want ErrInvalidInput", err)
	}
	if _, err := rw.Ops().WriteInboxEvent(ctx, store.InboxEvent{Bead: "../escape", Kind: "needs_you"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("WriteInboxEvent bead traversal = %v, want ErrInvalidInput", err)
	}

	// Corrupt JSON / fence files fail closed with ErrCorrupt.
	if err := os.MkdirAll(filepath.Join(stateDir, "review-loops"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "review-loops", "task-bad.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt review loop: %v", err)
	}
	if _, _, err := rw.Reviews().Get(ctx, "task-bad"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("corrupt review loop err = %v, want ErrCorrupt", err)
	}

	leaseDir := filepath.Join(stateDir, "leases", store.SHA256Hex([]byte("deploy:bad")))
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		t.Fatalf("mkdir leaseDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "fence"), []byte("not-a-number\n"), 0o600); err != nil {
		t.Fatalf("write corrupt fence: %v", err)
	}
	if _, err := rw.Ops().ReadLeaseFence(ctx, "deploy:bad"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("corrupt lease fence err = %v, want ErrCorrupt", err)
	}

	// Torn trailing line in events/log.jsonl is cleanly recovered on next Append.
	ev1, err := rw.Events().Append(ctx, store.ProtocolEvent{Kind: store.EventKindRunCreated, Subject: store.EventSubject{Bead: "task-torn"}})
	if err != nil || ev1.Seq != 1 {
		t.Fatalf("Append 1: %+v err=%v", ev1, err)
	}
	logPath := filepath.Join(stateDir, "events", "log.jsonl")
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open log.jsonl: %v", err)
	}
	if _, err := f.WriteString(`{"v":1,"seq":2,"kind":"truncated-no-newline"`); err != nil {
		t.Fatalf("write torn tail: %v", err)
	}
	_ = f.Close()

	ev2, err := rw.Events().Append(ctx, store.ProtocolEvent{Kind: store.EventKindRunFinished, Subject: store.EventSubject{Bead: "task-torn"}})
	if err != nil || ev2.Seq != 2 {
		t.Fatalf("Append after torn tail: %+v err=%v", ev2, err)
	}
	poll, err := rw.Events().Poll(ctx, store.EventPollRequest{Since: 0, Limit: 10})
	if err != nil || len(poll.Events) != 2 || poll.Events[1].Kind != store.EventKindRunFinished {
		t.Fatalf("Poll after torn tail recovery: %+v err=%v", poll, err)
	}

	// Database stderr error must not be misclassified as ErrTaskNotFound.
	dbErrStore, _ := openTestStore(t, func(cfg *legacy.Config) {
		cfg.BDRunner = func(_ context.Context, _ []string, _ ...string) ([]byte, []byte, error) {
			return nil, []byte("database error: issue not found in connection pool"), errors.New("exit 1")
		}
	})
	_, err = dbErrStore.Tasks().Get(ctx, "task-1")
	if err == nil || errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("database stderr must not be misclassified as ErrTaskNotFound: %v", err)
	}
}

func TestLegacyTaskStoreLiveBDCLICompatibility(t *testing.T) {
	ctx := context.Background()
	var calls [][]string
	s, _ := openTestStore(t, func(cfg *legacy.Config) {
		cfg.BDRunner = func(_ context.Context, _ []string, args ...string) ([]byte, []byte, error) {
			calls = append(calls, slices.Clone(args))
			switch args[0] {
			case "search":
				// Live `bd search --json` rows omit parent and dependencies.
				return []byte(`[
					{"id":"task-1","title":"auth fix 1","status":"open"},
					{"id":"task-2","title":"auth fix 2","status":"open"},
					{"id":"task-3","title":"auth fix 3","status":"open"}
				]`), nil, nil
			case "list":
				if slices.Contains(args, "--parent") && slices.Contains(args, "epic-1") {
					return []byte(`[
						{"id":"task-1","title":"auth fix 1","status":"open"},
						{"id":"task-3","title":"auth fix 3","status":"closed"},
						{"id":"task-9","title":"unrelated child","status":"open"}
					]`), nil, nil
				}
				if slices.Contains(args, "--limit") && !slices.Contains(args, "0") {
					return nil, nil, errors.New("List with Query must not pass a nonzero --limit to bd")
				}
				return []byte(`[
					{"id":"task-a","title":"other","status":"open"},
					{"id":"task-b","title":"needle one","status":"open"},
					{"id":"task-c","title":"needle two","status":"open"}
				]`), nil, nil
			default:
				return []byte(`{}`), nil, nil
			}
		}
	})

	// 1. NonClosed must never pass "paused" to live bd list --status.
	if _, err := s.Tasks().NonClosed(ctx); err != nil {
		t.Fatalf("NonClosed: %v", err)
	}
	last := calls[len(calls)-1]
	if !slices.Contains(last, "open,in_progress,needs_me,blocked") || strings.Contains(strings.Join(last, " "), "paused") {
		t.Fatalf("NonClosed args = %v, want open,in_progress,needs_me,blocked without paused", last)
	}

	// Filtering exclusively for paused returns empty without invoking bd.
	beforeCalls := len(calls)
	pausedOnly, err := s.Tasks().List(ctx, store.TaskFilter{Statuses: []string{store.StatusPaused}})
	if err != nil || len(pausedOnly) != 0 || len(calls) != beforeCalls {
		t.Fatalf("List(paused only) = %v err=%v calls delta=%d", pausedOnly, err, len(calls)-beforeCalls)
	}

	// 2. Unclaim uses top-level `bd unclaim <id>`, not `bd update --unclaim`.
	if err := s.Tasks().Unclaim(ctx, "task-1"); err != nil {
		t.Fatalf("Unclaim: %v", err)
	}
	last = calls[len(calls)-1]
	if len(last) != 2 || last[0] != "unclaim" || last[1] != "task-1" {
		t.Fatalf("Unclaim args = %v, want [unclaim task-1]", last)
	}

	// 3. Update(Pinned) fails closed without invoking bd with nonexistent --pin/--unpin.
	beforeCalls = len(calls)
	pinned := true
	if _, err := s.Tasks().Update(ctx, "task-1", store.TaskUpdateInput{Pinned: &pinned}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("Update(Pinned) err = %v, want ErrInvalidInput", err)
	}
	if len(calls) != beforeCalls {
		t.Fatalf("Update(Pinned) must not invoke bd, got %d extra calls", len(calls)-beforeCalls)
	}

	// 4. RemoveDep omits --type (live `bd dep remove` takes no --type flag).
	if err := s.Tasks().RemoveDep(ctx, "task-1", "task-2", store.DepRelated); err != nil {
		t.Fatalf("RemoveDep: %v", err)
	}
	last = calls[len(calls)-1]
	if len(last) != 4 || last[0] != "dep" || last[1] != "remove" || last[2] != "task-1" || last[3] != "task-2" {
		t.Fatalf("RemoveDep args = %v, want [dep remove task-1 task-2]", last)
	}

	// 5. Search narrows status when IncludeClosed is false and honors Assignee, ClosedAfter, ParentID, and Limit.
	closedAfter := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	found, err := s.Tasks().Search(ctx, "auth", store.TaskFilter{
		Assignee:    "alice",
		ParentID:    "epic-1",
		ClosedAfter: closedAfter,
		Limit:       1,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	var searchCall, childrenCall []string
	for _, c := range calls {
		switch {
		case c[0] == "search":
			searchCall = c
		case c[0] == "list" && slices.Contains(c, "--parent"):
			childrenCall = c
		}
	}
	joined := strings.Join(searchCall, " ")
	for _, want := range []string{"--status open,in_progress,needs_me,blocked", "--assignee alice", "--closed-after 2026-06-01T00:00:00Z", "--limit 0"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("Search args %q missing %q", joined, want)
		}
	}
	if cj := strings.Join(childrenCall, " "); !strings.Contains(cj, "--parent epic-1") || !strings.Contains(cj, "--all") {
		t.Fatalf("Search(ParentID) must intersect with `bd list --parent epic-1 --all`, got %q", cj)
	}
	if len(found) != 1 || found[0].ID != "task-1" {
		t.Fatalf("Search filtered by ParentID+Limit = %+v, want [task-1]", found)
	}
	all, err := s.Tasks().Search(ctx, "auth", store.TaskFilter{ParentID: "epic-1"})
	if err != nil || len(all) != 2 || all[0].ID != "task-1" || all[1].ID != "task-3" {
		t.Fatalf("Search(ParentID) without Limit = %+v err=%v, want [task-1 task-3]", all, err)
	}

	// 6. List with Query fetches unlimited rows from bd and applies Limit after local filtering.
	listed, err := s.Tasks().List(ctx, store.TaskFilter{Query: "needle", Limit: 1})
	if err != nil || len(listed) != 1 || listed[0].ID != "task-b" {
		t.Fatalf("List(Query, Limit) = %+v err=%v, want [task-b]", listed, err)
	}
}

func TestLegacyReplyDelegationParity(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)
	s, stateDir := openTestStore(t)

	newDlg := func(goal string) store.Delegation {
		d, err := s.Runs().CreateDelegation(ctx, store.DelegationRequest{Goal: goal, Bead: "task-1"}, now)
		if err != nil {
			t.Fatalf("CreateDelegation: %v", err)
		}
		return d
	}
	evCount := func(id string) int {
		b, err := os.ReadFile(filepath.Join(stateDir, "delegations", id, "events.jsonl"))
		if err != nil {
			t.Fatalf("read events.jsonl: %v", err)
		}
		return strings.Count(string(b), "\n")
	}

	d := newDlg("Reply validation")
	base := evCount(d.ID)
	bad := []struct {
		name  string
		reply store.DelegationReply
	}{
		{"empty summary", store.DelegationReply{State: store.RunStateDone, Summary: "   "}},
		{"invalid bead", store.DelegationReply{State: store.RunStateDone, Summary: "done work here", Beads: []string{"../evil"}}},
		{"forged change source", store.DelegationReply{Result: &store.RunResult{
			Outcome: store.RunStateDone, Summary: "shipped the change",
			Changes: []store.RunChange{{Kind: "pr", Source: "verified"}},
		}}},
		{"malformed sha256", store.DelegationReply{Result: &store.RunResult{
			Outcome: store.RunStateDone, Summary: "shipped the change",
			Artifacts: []store.RunArtifact{{Path: "a.txt", SHA256: "nothex"}},
		}}},
		{"empty typed summary", store.DelegationReply{Result: &store.RunResult{Outcome: store.RunStateDone, Summary: ""}}},
		{"state/outcome mismatch", store.DelegationReply{State: store.RunStateBlocked, Result: &store.RunResult{
			Outcome: store.RunStateDone, Summary: "shipped the change",
		}}},
		{"non-terminal state", store.DelegationReply{State: store.RunStateRunning, Summary: "still going"}},
	}
	for _, tc := range bad {
		if _, err := s.Runs().ReplyDelegation(ctx, d.ID, tc.reply, now.Add(time.Minute)); !errors.Is(err, store.ErrInvalidInput) {
			t.Errorf("%s: err = %v, want ErrInvalidInput", tc.name, err)
		}
	}
	if got := evCount(d.ID); got != base {
		t.Fatalf("rejected replies appended %d events to events.jsonl", got-base)
	}

	// Typed reply is normalized (beads deduped/trimmed, change source defaulted) and drives summary/beads/error.
	done, err := s.Runs().ReplyDelegation(ctx, d.ID, store.DelegationReply{By: "coord", Result: &store.RunResult{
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
	afterDone := evCount(d.ID)

	// At-least-once retry with the recorded outcome is Deduped and appends nothing.
	retry, err := s.Runs().ReplyDelegation(ctx, d.ID, store.DelegationReply{State: store.RunStateDone, Summary: "retry after crash"}, now.Add(3*time.Minute))
	if err != nil || !retry.Deduped || retry.State != store.RunStateDone || retry.Summary != "shipped the change" {
		t.Fatalf("same-state retry = %+v err=%v, want Deduped with original summary", retry, err)
	}
	if got := evCount(d.ID); got != afterDone {
		t.Fatalf("deduped retry appended %d events", got-afterDone)
	}

	// A different outcome on a finished delegation fails with ErrTerminal.
	if _, err := s.Runs().ReplyDelegation(ctx, d.ID, store.DelegationReply{State: store.RunStateBlocked, Summary: "actually blocked", Error: "x"}, now.Add(4*time.Minute)); !errors.Is(err, store.ErrTerminal) {
		t.Fatalf("different-outcome reply = %v, want ErrTerminal", err)
	}

	// A canceled delegation never accepts a reply, even blocked (its stored state).
	c := newDlg("Canceled one")
	if _, err := s.Runs().CancelDelegation(ctx, c.ID, "stop", "operator", now.Add(time.Minute)); err != nil {
		t.Fatalf("CancelDelegation: %v", err)
	}
	if _, err := s.Runs().ReplyDelegation(ctx, c.ID, store.DelegationReply{State: store.RunStateBlocked, Summary: "blocked reply", Error: "x"}, now.Add(2*time.Minute)); !errors.Is(err, store.ErrTerminal) {
		t.Fatalf("reply to canceled delegation = %v, want ErrTerminal", err)
	}
}

func TestLegacyEventStoreIDSanitizationAndNotifyCountRecovery(t *testing.T) {
	ctx := context.Background()
	s, stateDir := openTestStore(t)

	ev1, err := s.Events().Append(ctx, store.ProtocolEvent{
		Kind:     "notify.needs_me",
		Audience: []string{"device"},
		Subject:  store.EventSubject{Bead: "\x1b[31mtask-1\x1b[0m"},
		Text:     "Secret Bearer tok_supersecret_999999999999 https://box.ts.net/tap/signed-abc",
		Data:     json.RawMessage(`{"version":1,"event":"needs_me","title":"Alert","body":"token=ghp_1234567890abcdef123456","inbox_url":"https://box.example.com/inbox"}`),
	})
	if err != nil {
		t.Fatalf("Append notify.needs_me: %v", err)
	}
	if !store.EventIDRE.MatchString(ev1.ID) {
		t.Fatalf("minted event ID %q does not match evt-<12 hex>", ev1.ID)
	}
	rawLog, err := os.ReadFile(filepath.Join(stateDir, "events", "log.jsonl"))
	if err != nil {
		t.Fatalf("read log.jsonl: %v", err)
	}
	for _, leak := range []string{"tok_supersecret", "ghp_1234567890", "/tap/", "\x1b["} {
		if strings.Contains(string(rawLog), leak) {
			t.Fatalf("log.jsonl leaked unsanitized %q: %s", leak, rawLog)
		}
	}
	// Non-device notify event must not increment NotifyCount.
	if _, err := s.Events().Append(ctx, store.ProtocolEvent{
		Kind:     "notify.needs_me",
		Audience: []string{"desk"},
		Text:     "desk only",
	}); err != nil {
		t.Fatalf("Append non-device: %v", err)
	}
	bounds, err := s.Events().Bounds(ctx)
	if err != nil || bounds.NotifyCount != 1 {
		t.Fatalf("Bounds after 1 device notify + 1 desk notify = %+v err=%v, want NotifyCount=1", bounds, err)
	}

	// Simulate an interrupted write where meta.json lags behind log.jsonl by 1 device notify event.
	metaPath := filepath.Join(stateDir, "events", "meta.json")
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read meta.json: %v", err)
	}
	var staleMeta store.EventLogMeta
	if err := json.Unmarshal(metaBytes, &staleMeta); err != nil {
		t.Fatalf("unmarshal meta.json: %v", err)
	}
	staleMeta.LatestSeq = 0
	staleMeta.ActiveSize = 0
	staleMeta.ActiveFirstSeq = 0
	staleMeta.NotifyCount = 0
	staleBytes, _ := json.MarshalIndent(staleMeta, "", "  ")
	if err := os.WriteFile(metaPath, staleBytes, 0o600); err != nil {
		t.Fatalf("write stale meta.json: %v", err)
	}

	// Bounds() must recover NotifyCount=1 from log.jsonl without mutating disk.
	recoveredBounds, err := s.Events().Bounds(ctx)
	if err != nil || recoveredBounds.NotifyCount != 1 || recoveredBounds.HighWater != 2 {
		t.Fatalf("Bounds recovery = %+v err=%v, want NotifyCount=1 HighWater=2", recoveredBounds, err)
	}
	// Next Append() must also recover NotifyCount=1 and increment to 2 on a second device notify event.
	if _, err := s.Events().Append(ctx, store.ProtocolEvent{
		Kind:     "notify.pr_ready",
		Audience: []string{"device"},
		Text:     "PR ready",
	}); err != nil {
		t.Fatalf("Append second device notify: %v", err)
	}
	finalBounds, err := s.Events().Bounds(ctx)
	if err != nil || finalBounds.NotifyCount != 2 {
		t.Fatalf("Bounds after crash-recovered Append = %+v err=%v, want NotifyCount=2", finalBounds, err)
	}
}

func TestLegacyAmendDelegationInvariantsAndAppendJobEvent(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 3, 10, 0, 0, 0, time.UTC)
	s, stateDir := openTestStore(t)

	// 1. Legacy prose-only delegation (Result == nil) can be amended, and event carries Summary/Beads/Error.
	dLegacy, err := s.Runs().CreateDelegation(ctx, store.DelegationRequest{Goal: "Legacy prose reply", Bead: "task-1"}, now)
	if err != nil {
		t.Fatalf("CreateDelegation legacy: %v", err)
	}
	if _, err := s.Runs().ReplyDelegation(ctx, dLegacy.ID, store.DelegationReply{
		State:   store.RunStateDone,
		Summary: "Initial prose finish",
		Beads:   []string{"task-1"},
		By:      "coord",
	}, now.Add(time.Minute)); err != nil {
		t.Fatalf("ReplyDelegation legacy: %v", err)
	}
	dLegacyAmended, changed, err := s.Runs().AmendDelegation(ctx, dLegacy.ID, store.DelegationAmend{
		By:    "coord",
		Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"Amended prose finish"`), "beads": json.RawMessage(`["task-1","task-2"]`)},
	}, now.Add(2*time.Minute))
	if err != nil || dLegacyAmended.Summary != "Amended prose finish" || len(dLegacyAmended.Beads) != 2 {
		t.Fatalf("AmendDelegation legacy prose: %+v changed=%v err=%v", dLegacyAmended, changed, err)
	}
	lastEv := dLegacyAmended.Events[len(dLegacyAmended.Events)-1]
	if !lastEv.Amended || lastEv.Summary != "Amended prose finish" || len(lastEv.Beads) != 2 {
		t.Fatalf("expected amended DelegationEvent to carry Summary/Beads, got %+v", lastEv)
	}

	// 2. Typed delegation with Verified entries: forgery refused, outcome change refused, empty summary refused,
	//    mutating changes strips invalidated Verified entry while keeping untouched entries, no-op is Deduped.
	dTyped, err := s.Runs().CreateDelegation(ctx, store.DelegationRequest{Goal: "Typed verified", Bead: "task-3"}, now)
	if err != nil {
		t.Fatalf("CreateDelegation typed: %v", err)
	}
	if _, err := s.Runs().ReplyDelegation(ctx, dTyped.ID, store.DelegationReply{
		State:   store.RunStateDone,
		Summary: "Shipped PR",
		Beads:   []string{"task-3"},
		By:      "coord",
		Result: &store.RunResult{
			Outcome: store.RunStateDone,
			Summary: "Shipped PR",
			Beads:   []string{"task-3"},
			Changes: []store.RunChange{{Kind: "pr", State: "open", Source: "asserted"}},
			Artifacts: []store.RunArtifact{
				{Path: "report.txt", SHA256: strings.Repeat("b", 64)},
			},
			Verified: []store.RunVerification{
				{Field: "changes[0].state", By: "ticker", At: now},
				{Field: "artifacts[0].sha256", By: "verifier", At: now},
			},
		},
	}, now.Add(time.Minute)); err != nil {
		t.Fatalf("ReplyDelegation typed: %v", err)
	}

	if _, _, err := s.Runs().AmendDelegation(ctx, dTyped.ID, store.DelegationAmend{
		By:    "coord",
		Patch: map[string]json.RawMessage{"verified": json.RawMessage(`[{"field":"summary","by":"attacker","at":"2026-06-03T10:00:00Z"}]`)},
	}, now.Add(2*time.Minute)); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("verified forgery must fail with ErrInvalidInput, got %v", err)
	}
	if _, _, err := s.Runs().AmendDelegation(ctx, dTyped.ID, store.DelegationAmend{
		By:    "coord",
		Patch: map[string]json.RawMessage{"outcome": json.RawMessage(`"blocked"`)},
	}, now.Add(2*time.Minute)); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("outcome change must fail with ErrInvalidInput, got %v", err)
	}
	if _, _, err := s.Runs().AmendDelegation(ctx, dTyped.ID, store.DelegationAmend{
		By:    "coord",
		Patch: map[string]json.RawMessage{"summary": json.RawMessage(`""`)},
	}, now.Add(2*time.Minute)); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("empty summary must fail with ErrInvalidInput, got %v", err)
	}

	dStripped, changed, err := s.Runs().AmendDelegation(ctx, dTyped.ID, store.DelegationAmend{
		By:    "coord",
		Patch: map[string]json.RawMessage{"changes": json.RawMessage(`[{"kind":"pr","state":"merged","source":"asserted"}]`)},
	}, now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("AmendDelegation changes: %v", err)
	}
	if dStripped.Result == nil || len(dStripped.Result.Verified) != 1 || dStripped.Result.Verified[0].Field != "artifacts[0].sha256" {
		t.Fatalf("expected invalidated changes verification stripped, got %+v", dStripped.Result)
	}
	if !slices.Contains(changed, "changes") || !slices.Contains(changed, "verified") {
		t.Fatalf("changed = %v, want changes and verified", changed)
	}

	// No-op amend returns Deduped without appending a new event.
	evCountBefore := len(dStripped.Events)
	dNoop, noopChanged, err := s.Runs().AmendDelegation(ctx, dTyped.ID, store.DelegationAmend{
		By:    "coord",
		Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"Shipped PR"`)},
	}, now.Add(4*time.Minute))
	if err != nil || !dNoop.Deduped || len(noopChanged) != 0 || len(dNoop.Events) != evCountBefore {
		t.Fatalf("no-op amend = %+v changed=%v err=%v", dNoop, noopChanged, err)
	}

	// 3. AppendJobEvent refuses nonexistent job with ErrJobNotFound and leaves no orphan events.jsonl.
	missingJobID := strings.Repeat("c", 64)
	if err := s.Runs().AppendJobEvent(ctx, store.JobSpec{ID: missingJobID}, store.JobEvent{Kind: store.JobEventClaimed}); !errors.Is(err, store.ErrJobNotFound) {
		t.Fatalf("AppendJobEvent missing job = %v, want ErrJobNotFound", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "jobs", missingJobID, "events.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("AppendJobEvent must not create orphan events.jsonl, stat err=%v", err)
	}
}

func TestLegacyReadOnlyLocksDesktopBusyAndConsumeOutboxRace(t *testing.T) {
	ctx := context.Background()

	// 1. All With*Lock helpers refuse writes on ReadOnly store and never create stateDir.
	ro, roStateDir := openTestStore(t, func(cfg *legacy.Config) {
		cfg.ReadOnly = true
	})
	lockChecks := []struct {
		name string
		err  error
	}{
		{"Reviews.WithLock", ro.Reviews().WithLock(ctx, "task-1", func() error { return nil })},
		{"Distill.WithLock", ro.Distill().WithLock(ctx, func() error { return nil })},
		{"Ops.WithOutboxLedgerLock", ro.Ops().WithOutboxLedgerLock(ctx, func(*store.OutboxLedger) (bool, error) { return false, nil })},
		{"Ops.WithLeaseLock", ro.Ops().WithLeaseLock(ctx, "deploy:a", func() error { return nil })},
		{"Ops.WithWatchesLock", ro.Ops().WithWatchesLock(ctx, func() error { return nil })},
		{"Ops.WithTimersLock", ro.Ops().WithTimersLock(ctx, func() error { return nil })},
		{"Ops.WithScheduleLock", ro.Ops().WithScheduleLock(ctx, func(*store.ScheduleState) (bool, error) { return false, nil })},
		{"Ops.WithNotifyLock", ro.Ops().WithNotifyLock(ctx, func() error { return nil })},
		{"Ops.WithDesktopLock", ro.Ops().WithDesktopLock(ctx, func() error { return nil })},
	}
	for _, tc := range lockChecks {
		if !errors.Is(tc.err, store.ErrReadOnly) {
			t.Errorf("%s on ReadOnly store = %v, want ErrReadOnly", tc.name, tc.err)
		}
	}
	if _, err := os.Stat(roStateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadOnly With*Lock calls mutated empty stateDir %s (stat err=%v)", roStateDir, err)
	}

	// 2. WithDesktopLock is non-blocking and returns ErrBusy on concurrent contention.
	rw, _ := openTestStore(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- rw.Ops().WithDesktopLock(ctx, func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	if err := rw.Ops().WithDesktopLock(ctx, func() error { return nil }); !errors.Is(err, store.ErrBusy) {
		close(release)
		t.Fatalf("concurrent WithDesktopLock = %v, want ErrBusy", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("holder WithDesktopLock: %v", err)
	}

	// 3. ConsumeOutbox atomically delivers a queued message to at most one concurrent consumer.
	if err := rw.Ops().QueueOutbox(ctx, store.OutboxMessage{
		Host:  store.OutboxHostLocal,
		Agent: "worker-race",
		Kind:  store.OutboxKindBrief,
		Body:  "deliver once",
	}); err != nil {
		t.Fatalf("QueueOutbox: %v", err)
	}
	const racers = 16
	start := make(chan struct{})
	wonCh := make(chan int, racers)
	errCh := make(chan error, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			msg, ok, err := rw.Ops().ConsumeOutbox(ctx, store.OutboxHostLocal, "worker-race", store.OutboxKindBrief)
			if err != nil {
				errCh <- err
				return
			}
			if ok {
				if msg.Body != "deliver once" {
					errCh <- errors.New("unexpected body: " + msg.Body)
					return
				}
				wonCh <- 1
			}
		}()
	}
	close(start)
	wg.Wait()
	close(wonCh)
	close(errCh)
	for err := range errCh {
		t.Fatalf("ConsumeOutbox race error: %v", err)
	}
	wins := 0
	for w := range wonCh {
		wins += w
	}
	if wins != 1 {
		t.Fatalf("ConsumeOutbox concurrent winners = %d, want exactly 1", wins)
	}
}

func TestLegacyStrictValidationImmutabilityAndVerifyLock(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	s, stateDir := openTestStore(t)

	// 1. Strict version & DesktopReceipt validation on load.
	if err := os.MkdirAll(filepath.Join(stateDir, "cards", "task-badver"), 0o700); err != nil {
		t.Fatalf("mkdir card: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "cards", "task-badver", "question.json"), []byte(`{"version":2,"bead":"task-badver"}`), 0o600); err != nil {
		t.Fatalf("write bad card: %v", err)
	}
	if _, _, err := s.Ops().GetQuestionCard(ctx, "task-badver"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("GetQuestionCard bad version = %v, want ErrCorrupt", err)
	}

	if err := os.MkdirAll(filepath.Join(stateDir, "notify"), 0o700); err != nil {
		t.Fatalf("mkdir notify: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "notify", "status.json"), []byte(`{"version":2,"sinks":{}}`), 0o600); err != nil {
		t.Fatalf("write bad notify status: %v", err)
	}
	if _, err := s.Ops().LoadNotifyStatus(ctx); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("LoadNotifyStatus bad version = %v, want ErrCorrupt", err)
	}

	if err := os.MkdirAll(filepath.Join(stateDir, "desktop"), 0o700); err != nil {
		t.Fatalf("mkdir desktop: %v", err)
	}
	for _, bad := range []string{
		`{"version":2,"items":{}}`,
		`{"version":1}`,
		`{"version":1,"items":{"k":{"reason":"needs_me","state":"bogus","detected":"2026-06-03T12:00:00Z"}}}`,
		`{"version":1,"items":{"k":{"reason":"needs_me","state":"failed","attempts":4,"detected":"2026-06-03T12:00:00Z"}}}`,
		`{"version":1,"items":{"k":{"reason":"needs_me","state":"detected","attempts":0}}}`,
	} {
		if err := os.WriteFile(filepath.Join(stateDir, "desktop", "notifications.json"), []byte(bad), 0o600); err != nil {
			t.Fatalf("write bad desktop journal: %v", err)
		}
		if _, err := s.Ops().LoadDesktopJournal(ctx); !errors.Is(err, store.ErrCorrupt) {
			t.Fatalf("LoadDesktopJournal(%s) = %v, want ErrCorrupt", bad, err)
		}
	}

	// 2. Plan & workflow immutability and digest verification.
	plan := store.ExecutionPlan{Bead: "task-1", Steps: []store.PlanStep{{Op: "github.pr.merge"}}}
	digest, err := plan.Digest()
	if err != nil {
		t.Fatalf("plan.Digest: %v", err)
	}
	if err := s.Ops().SavePlan(ctx, "wrongdigest", plan); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("SavePlan digest mismatch = %v, want ErrInvalidInput", err)
	}
	if err := s.Ops().SavePlan(ctx, digest, plan); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}
	if _, ok, err := s.Ops().GetPlan(ctx, digest); err != nil || !ok {
		t.Fatalf("GetPlan: ok=%v err=%v", ok, err)
	}
	// Tampering plan.json on disk fails closed with ErrCorrupt.
	if err := os.WriteFile(filepath.Join(stateDir, "plans", digest, "plan.json"), []byte(`{"bead":"tampered","steps":[]}`), 0o600); err != nil {
		t.Fatalf("tamper plan.json: %v", err)
	}
	if _, _, err := s.Ops().GetPlan(ctx, digest); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("GetPlan tampered = %v, want ErrCorrupt", err)
	}

	wf := store.WorkflowSpec{ID: "wf-immut", Bead: "task-1", Steps: []store.WorkflowStep{{Name: "s1", Kind: "milestone"}}}
	if err := s.Ops().SaveWorkflow(ctx, wf); err != nil {
		t.Fatalf("SaveWorkflow: %v", err)
	}
	if err := s.Ops().SaveWorkflow(ctx, wf); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("SaveWorkflow duplicate = %v, want ErrAlreadyExists", err)
	}
	if loaded, ok, err := s.Ops().GetWorkflow(ctx, "wf-immut"); err != nil || !ok || loaded.Digest == "" {
		t.Fatalf("GetWorkflow: %+v ok=%v err=%v", loaded, ok, err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "workflows", "wf-immut", "spec.json"), []byte(`{"version":1,"id":"wf-immut","bead":"tampered","digest":"bad","steps":[]}`), 0o600); err != nil {
		t.Fatalf("tamper spec.json: %v", err)
	}
	if _, _, err := s.Ops().GetWorkflow(ctx, "wf-immut"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("GetWorkflow tampered = %v, want ErrCorrupt", err)
	}

	// 3. Concurrent VerifyStore.PutMark writes are serialized without lost updates.
	const nMarks = 10
	var wg sync.WaitGroup
	for i := 0; i < nMarks; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "task-v-" + string(rune('a'+idx))
			if err := s.Verify().PutMark(ctx, id, store.VerifyMark{At: now}); err != nil {
				t.Errorf("PutMark %s: %v", id, err)
			}
		}(i)
	}
	wg.Wait()
	vst, err := s.Verify().Load(ctx)
	if err != nil || len(vst.Verified) != nMarks {
		t.Fatalf("Verify().Load after concurrent PutMark = %d marks (err=%v), want %d", len(vst.Verified), err, nMarks)
	}
}
