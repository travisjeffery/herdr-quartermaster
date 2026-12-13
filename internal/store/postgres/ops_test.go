package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/legacy"
)

// opxEnv is an ephemeral, migrated cluster with the operational stores opened
// as the least-privilege qm_app role.
type opxEnv struct {
	pg       *ephemeralPG
	admin    *DB
	app      *DB
	runs     *RunStore
	reviews  *ReviewStore
	verify   *VerifyStore
	distill  *DistillStore
	friction *FrictionStore
	ops      *OpsStore
}

func opxSetup(t *testing.T, opts OperationalOptions) *opxEnv {
	t.Helper()
	pg := startEphemeralPG(t, pgClusterOpts{})
	admin := pg.migrateAndSeedIdentity(t)
	app := pg.openRole(t, RoleApp)
	return &opxEnv{
		pg:       pg,
		admin:    admin,
		app:      app,
		runs:     NewRunStore(app, opts),
		reviews:  NewReviewStore(app, opts),
		verify:   NewVerifyStore(app, opts),
		distill:  NewDistillStore(app, opts),
		friction: NewFrictionStore(app, opts),
		ops:      NewOpsStore(app, opts),
	}
}

// tasks creates open tasks through qm_app, exactly as the operational roles may.
func (e *opxEnv) tasks(t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := e.app.Pool().Exec(context.Background(),
			`INSERT INTO qm_core.tasks (id, title) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, id, "task "+id); err != nil {
			t.Fatalf("create task %s: %v", id, err)
		}
	}
}

// exec runs raw SQL as the cluster admin (used to simulate tampering).
func (e *opxEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.admin.Pool().Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("admin exec %q: %v", sql, err)
	}
}

// reset empties every operational table (preserving store_identity and
// schema_migrations) so subtests share one migrated cluster with isolated state.
func (e *opxEnv) reset(t *testing.T) {
	t.Helper()
	e.exec(t, `TRUNCATE
		qm_core.tasks, qm_core.events, qm_core.event_log_meta,
		qm_core.delegations, qm_core.jobs, qm_core.idempotency_keys,
		qm_core.outbox_messages, qm_core.outbox_channel_cursors, qm_core.outbox_ledger_entries,
		qm_core.verify_repos, qm_core.distill_proposals, qm_core.distill_scan_state,
		qm_core.friction_reports, qm_core.inbox_items, qm_core.desk_events,
		qm_core.desk_escalations, qm_core.desk_cursors, qm_core.ticker_meta,
		qm_core.autonomy_config, qm_core.autonomy_leases, qm_core.autonomy_breakers,
		qm_core.journal_entries, qm_core.worker_messages, qm_core.resource_leases,
		qm_core.watches, qm_core.timers, qm_core.schedule_runs, qm_core.source_health,
		qm_core.execution_plans, qm_core.workflows, qm_core.councils,
		qm_core.tap_used_nonces, qm_core.notify_deliveries, qm_core.desktop_notifications,
		qm_core.inbox_runner_state, qm_core.digest_state, qm_core.layer2_decisions
		RESTART IDENTITY CASCADE`)
}

func TestOpsStore(t *testing.T) {
	e := opxSetup(t, OperationalOptions{})
	t.Run("AllOperationalDomains", func(t *testing.T) {
		e.reset(t)
		opxTestOpsStoreAllOperationalDomains(t, e)
	})
	t.Run("TaskReferencesAndValidation", func(t *testing.T) {
		e.reset(t)
		opxTestOpsStoreTaskReferencesAndValidation(t, e)
	})
	t.Run("ReadOnlyAndLocks", func(t *testing.T) {
		e.reset(t)
		opxTestOpsStoreReadOnlyAndLocks(t, e)
	})
	t.Run("ConcurrencyInvariants", func(t *testing.T) {
		e.reset(t)
		opxTestOpsStoreConcurrencyInvariants(t, e)
	})
	t.Run("RoleBoundaries", func(t *testing.T) {
		e.reset(t)
		opxTestOperationalStoresRoleBoundaries(t, e)
	})
	t.Run("LegacyParity", func(t *testing.T) {
		e.reset(t)
		opxTestOperationalStoresLegacyParity(t, e)
	})
	t.Run("DelegationWaitTTLSweep", func(t *testing.T) {
		e.reset(t)
		opxTestOpsStoreSweepStaleDelegationWaits(t, e)
	})
}

func opxTestOpsStoreAllOperationalDomains(t *testing.T, e *opxEnv) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 18, 0, 0, 0, time.UTC)
	e.tasks(t, "task-1", "task-2")
	o := NewOpsStore(e.app, OperationalOptions{Now: func() time.Time { return now }})

	// Ticker state + heartbeat merge; threads for unknown tasks survive in the
	// state document, threads for known tasks land in ticker_snapshots.
	if err := o.SaveTickerState(ctx, store.TickerState{
		LastTick: now,
		Login:    "operator",
		Threads: map[string]store.TickerSnapshot{
			"task-1":       {PRNumber: 7},
			"ghost-thread": {PRNumber: 9},
		},
		PRs:      map[string]store.PRSnapshot{"task-1": {Number: 7, State: "OPEN"}},
		Verified: map[string]store.VerifyMark{"task-1": {Line: "dropped"}},
	}); err != nil {
		t.Fatalf("SaveTickerState: %v", err)
	}
	if err := o.SaveTickerHeartbeat(ctx, store.TickerHeartbeat{
		LastTick:  now.Add(15 * time.Second),
		Intervals: &store.TickerIntervals{Tick: 15 * time.Second},
	}); err != nil {
		t.Fatalf("SaveTickerHeartbeat: %v", err)
	}
	ts, err := o.LoadTickerState(ctx)
	if err != nil || !ts.LastTick.Equal(now.Add(15*time.Second)) || ts.Threads["task-1"].PRNumber != 7 ||
		ts.Threads["ghost-thread"].PRNumber != 9 || ts.Login != "operator" || ts.PRs["task-1"].Number != 7 ||
		ts.Verified != nil || ts.Intervals == nil || ts.Intervals.Tick != 15*time.Second {
		t.Fatalf("LoadTickerState heartbeat merge: %+v err=%v", ts, err)
	}
	var snapshots int
	if err := e.admin.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.ticker_snapshots`).Scan(&snapshots); err != nil || snapshots != 1 {
		t.Fatalf("ticker_snapshots rows = %d err=%v, want 1", snapshots, err)
	}
	// Saving the state clears the heartbeat (legacy removes ticker-heartbeat.json).
	if err := o.SaveTickerState(ctx, ts); err != nil {
		t.Fatalf("SaveTickerState again: %v", err)
	}
	if _, ok, err := o.LoadTickerHeartbeat(ctx); err != nil || ok {
		t.Fatalf("heartbeat after SaveTickerState: ok=%v err=%v", ok, err)
	}

	// Inbox write, list, archive; ids keep the legacy shape and nanoseconds.
	at := now.Add(123 * time.Nanosecond)
	inboxID, err := o.WriteInboxEvent(ctx, store.InboxEvent{Bead: "task-1", Kind: "needs_you", Summary: "check", At: at,
		Clears: &store.InboxCondition{Kind: "needs_you", Bead: "task-1"}})
	if err != nil || inboxID == "" || !strings.HasSuffix(inboxID, "-task-1-needs_you.json") {
		t.Fatalf("WriteInboxEvent: %q err=%v", inboxID, err)
	}
	if items, err := o.ListInbox(ctx); err != nil || len(items) != 1 || items[0].ID != inboxID ||
		!items[0].At.Equal(at) || items[0].Clears == nil || items[0].Clears.Kind != "needs_you" {
		t.Fatalf("ListInbox: %+v err=%v", items, err)
	}
	if n, err := o.ArchiveInbox(ctx, []string{inboxID, "missing.json"}); err != nil || n != 1 {
		t.Fatalf("ArchiveInbox: n=%d err=%v", n, err)
	}
	if items, err := o.ListInbox(ctx); err != nil || len(items) != 0 {
		t.Fatalf("ListInbox after archive: %+v err=%v", items, err)
	}
	if archived, err := o.ListArchivedInbox(ctx, now.Add(-time.Minute)); err != nil || len(archived) != 1 {
		t.Fatalf("ListArchivedInbox: %+v err=%v", archived, err)
	}
	if archived, err := o.ListArchivedInbox(ctx, now.Add(time.Minute)); err != nil || len(archived) != 0 {
		t.Fatalf("ListArchivedInbox since filter: %+v err=%v", archived, err)
	}

	// Desk monotonic cursor, events, archive, escalations.
	de1, id1, err := o.WriteDeskEvent(ctx, store.DeskEvent{Kind: store.DeskKindDecisionNeeded, Bead: "task-1", At: now})
	if err != nil || id1 == "" {
		t.Fatalf("WriteDeskEvent 1: %v", err)
	}
	de2, id2, err := o.WriteDeskEvent(ctx, store.DeskEvent{Kind: store.DeskKindDecisionNeeded, Bead: "task-1", At: now.Add(-time.Hour)})
	if err != nil || !de2.At.After(de1.At) || id2 == id1 {
		t.Fatalf("WriteDeskEvent monotonic cursor failed: de1=%v de2=%v err=%v", de1.At, de2.At, err)
	}
	// Lowering the stored cursor still cannot rewind ids past existing events.
	if err := o.SaveDeskCursor(ctx, store.DeskCursor{Last: 1}); err != nil {
		t.Fatalf("SaveDeskCursor: %v", err)
	}
	de3, id3, err := o.WriteDeskEvent(ctx, store.DeskEvent{Kind: store.DeskKindDelegationDone, DelegationID: "dlg-0123456789ab", At: now})
	if err != nil || !de3.At.After(de2.At) || !strings.Contains(id3, "-dlg-0123456789ab-") {
		t.Fatalf("WriteDeskEvent after cursor rewind: %v %q err=%v", de3.At, id3, err)
	}
	if cur, err := o.LoadDeskCursor(ctx); err != nil || cur.Last != de3.At.UnixNano() || cur.Version != 1 {
		t.Fatalf("LoadDeskCursor: %+v err=%v", cur, err)
	}
	// Non-numeric and out-of-range numeric prefix rows in desk_events must
	// neither error nor defeat the monotonic cursor for valid int64 timestamps.
	e.exec(t, `INSERT INTO qm_core.desk_events (id, kind, payload_json)
		VALUES ('not-a-timestamp-decision_needed.json', 'decision_needed', '{}'::jsonb),
		       ('9999999999999999999-bad-decision_needed.json', 'decision_needed', '{}'::jsonb)`)
	if err := o.SaveDeskCursor(ctx, store.DeskCursor{Last: 1}); err != nil {
		t.Fatalf("SaveDeskCursor rewind 2: %v", err)
	}
	de4, id4, err := o.WriteDeskEvent(ctx, store.DeskEvent{Kind: store.DeskKindDecisionNeeded, Bead: "task-1", At: now})
	if err != nil || !de4.At.After(de3.At) || id4 == id3 {
		t.Fatalf("WriteDeskEvent with non-numeric/out-of-range prefix rows: %v %q err=%v", de4.At, id4, err)
	}
	e.exec(t, `DELETE FROM qm_core.desk_events WHERE id IN ($1, 'not-a-timestamp-decision_needed.json', '9999999999999999999-bad-decision_needed.json')`, id4)
	if err := o.SaveDeskCursor(ctx, store.DeskCursor{Last: de3.At.UnixNano()}); err != nil {
		t.Fatalf("SaveDeskCursor restore: %v", err)
	}

	if n, err := o.ArchiveDeskEvents(ctx, []string{id1}); err != nil || n != 1 {
		t.Fatalf("ArchiveDeskEvents: n=%d err=%v", n, err)
	}
	if evs, err := o.ListDeskEvents(ctx); err != nil || len(evs) != 2 || evs[0].ID != id2 || !evs[0].At.Equal(de2.At) {
		t.Fatalf("ListDeskEvents: %+v err=%v", evs, err)
	}
	if esc, err := o.LoadDeskEscalations(ctx); err != nil || esc.Version != 1 || esc.Seen == nil || esc.Routed == nil {
		t.Fatalf("LoadDeskEscalations empty: %+v err=%v", esc, err)
	}
	if err := o.SaveDeskEscalations(ctx, store.DeskEscalations{Seen: map[string]time.Time{"k": now}, Routed: map[string]string{"k": id2}}); err != nil {
		t.Fatalf("SaveDeskEscalations: %v", err)
	}
	if esc, err := o.LoadDeskEscalations(ctx); err != nil || esc.Routed["k"] != id2 || !esc.Seen["k"].Equal(now) {
		t.Fatalf("LoadDeskEscalations: %+v err=%v", esc, err)
	}

	// Outbox messages: overwrite-in-place queueing, move, consume, clear.
	for _, body := range []string{"stale", "hello"} {
		if err := o.QueueOutbox(ctx, store.OutboxMessage{Host: store.OutboxHostLocal, Agent: "task-1", Kind: store.OutboxKindBrief, Body: body}); err != nil {
			t.Fatalf("QueueOutbox: %v", err)
		}
	}
	if err := o.QueueOutbox(ctx, store.OutboxMessage{Agent: "task-1", Kind: store.OutboxKindAutonomy, Body: "lvl"}); err != nil {
		t.Fatalf("QueueOutbox autonomy: %v", err)
	}
	if err := o.QueueOutbox(ctx, store.OutboxMessage{Host: "box-a", Agent: "task-9", Body: "remote"}); err != nil {
		t.Fatalf("QueueOutbox remote: %v", err)
	}
	if msgs, err := o.ListOutbox(ctx, ""); err != nil || len(msgs) != 2 || msgs[0].Kind != store.OutboxKindAutonomy || msgs[1].Body != "hello" {
		t.Fatalf("ListOutbox local: %+v err=%v", msgs, err)
	}
	if msgs, err := o.ListOutbox(ctx, "box-a"); err != nil || len(msgs) != 1 || msgs[0].Host != "box-a" || msgs[0].Kind != store.OutboxKindBrief {
		t.Fatalf("ListOutbox remote: %+v err=%v", msgs, err)
	}
	// task-2 already has a pending autonomy notice: Move skips that kind.
	if err := o.QueueOutbox(ctx, store.OutboxMessage{Agent: "task-2", Kind: store.OutboxKindAutonomy, Body: "keep"}); err != nil {
		t.Fatalf("QueueOutbox task-2: %v", err)
	}
	if err := o.MoveOutbox(ctx, "task-1", "task-2"); err != nil {
		t.Fatalf("MoveOutbox: %v", err)
	}
	if msg, ok, err := o.ConsumeOutbox(ctx, store.OutboxHostLocal, "task-2", store.OutboxKindBrief); err != nil || !ok || msg.Body != "hello" {
		t.Fatalf("ConsumeOutbox: %+v ok=%v err=%v", msg, ok, err)
	}
	if _, ok, err := o.ConsumeOutbox(ctx, store.OutboxHostLocal, "task-2", store.OutboxKindBrief); err != nil || ok {
		t.Fatalf("ConsumeOutbox twice: ok=%v err=%v", ok, err)
	}
	if msg, ok, err := o.ConsumeOutbox(ctx, "", "task-2", store.OutboxKindAutonomy); err != nil || !ok || msg.Body != "keep" {
		t.Fatalf("ConsumeOutbox kept autonomy: %+v ok=%v err=%v", msg, ok, err)
	}
	if err := o.ClearOutbox(ctx, "task-1"); err != nil {
		t.Fatalf("ClearOutbox: %v", err)
	}
	if err := o.ClearOutbox(ctx, "task-9"); err != nil {
		t.Fatalf("ClearOutbox remote: %v", err)
	}
	for _, host := range []string{"", "box-a"} {
		if msgs, err := o.ListOutbox(ctx, host); err != nil || len(msgs) != 0 {
			t.Fatalf("ListOutbox(%q) after clear: %+v err=%v", host, msgs, err)
		}
	}

	// Outbox ledger: locked read-modify-write and replace semantics.
	if err := o.WithOutboxLedgerLock(ctx, func(l *store.OutboxLedger) (bool, error) {
		l.Channels["desk"] = store.OutboxSurfaceState{
			Cursor:    "c1",
			UpdatedAt: now,
			Entries: map[string]store.OutboxEntry{
				"task-1": {ItemID: "task-1", LastReportedStatus: "waiting", FirstReportedAt: now, LastReportedAt: now, DayCount: 1, ContentHash: "h1"},
				"task-2": {ItemID: "task-2", LastReportedStatus: "waiting", FirstReportedAt: now, LastReportedAt: now, DayCount: 2, ContentHash: "h2"},
			},
		}
		l.Channels["empty"] = store.OutboxSurfaceState{}
		return true, nil
	}); err != nil {
		t.Fatalf("WithOutboxLedgerLock: %v", err)
	}
	ledger, err := o.LoadOutboxLedger(ctx)
	if err != nil || ledger.Version != 1 || ledger.Channels["desk"].Entries["task-2"].DayCount != 2 ||
		ledger.Channels["desk"].Cursor != "c1" || !ledger.Channels["desk"].UpdatedAt.Equal(now) ||
		ledger.Channels["empty"].Entries == nil || !ledger.Channels["empty"].UpdatedAt.IsZero() {
		t.Fatalf("LoadOutboxLedger: %+v err=%v", ledger, err)
	}
	delete(ledger.Channels["desk"].Entries, "task-2")
	delete(ledger.Channels, "empty")
	if err := o.SaveOutboxLedger(ctx, ledger); err != nil {
		t.Fatalf("SaveOutboxLedger: %v", err)
	}
	if l2, err := o.LoadOutboxLedger(ctx); err != nil || len(l2.Channels) != 1 || len(l2.Channels["desk"].Entries) != 1 {
		t.Fatalf("LoadOutboxLedger after replace: %+v err=%v", l2, err)
	}
	// Replacing with an empty ledger removes every channel and entry.
	if err := o.SaveOutboxLedger(ctx, store.OutboxLedger{}); err != nil {
		t.Fatalf("SaveOutboxLedger empty: %v", err)
	}
	if l3, err := o.LoadOutboxLedger(ctx); err != nil || len(l3.Channels) != 0 {
		t.Fatalf("LoadOutboxLedger after empty replace: %+v err=%v", l3, err)
	}
	if err := o.WithOutboxLedgerLock(ctx, func(l *store.OutboxLedger) (bool, error) {
		l.Channels = nil
		return false, errors.New("abort")
	}); err == nil || err.Error() != "abort" {
		t.Fatalf("WithOutboxLedgerLock fn error = %v", err)
	}

	// Autonomy: stop flag is independent of the saved dial state.
	if _, ok, err := o.LoadAutonomy(ctx); err != nil || ok {
		t.Fatalf("LoadAutonomy before save: ok=%v err=%v", ok, err)
	}
	if err := o.SetAutonomyStopped(ctx, true, now); err != nil {
		t.Fatalf("SetAutonomyStopped(true): %v", err)
	}
	if _, ok, err := o.LoadAutonomy(ctx); err != nil || ok {
		t.Fatalf("LoadAutonomy after stop only: ok=%v err=%v", ok, err)
	}
	lvl, prev := 5, 3
	if err := o.SaveAutonomy(ctx, store.AutonomyState{
		Level: &lvl,
		Leases: map[string]store.AutonomyLease{
			"":       {Level: 8, Until: now.Add(2 * time.Hour), Prev: &lvl},
			"task-1": {Level: 7, Until: now.Add(time.Hour), Prev: &prev},
		},
		Breakers: map[string]store.AutonomyBreaker{"task-2": {At: now, Reason: "tripped"}},
	}); err != nil {
		t.Fatalf("SaveAutonomy: %v", err)
	}
	ast, ok, err := o.LoadAutonomy(ctx)
	if err != nil || !ok || ast.Level == nil || *ast.Level != 5 ||
		ast.Leases[""].Level != 8 || ast.Leases[""].Prev == nil || *ast.Leases[""].Prev != 5 ||
		ast.Leases["task-1"].Prev == nil || *ast.Leases["task-1"].Prev != 3 ||
		ast.Breakers["task-2"].Reason != "tripped" {
		t.Fatalf("LoadAutonomy: %+v ok=%v err=%v", ast, ok, err)
	}
	var globalScopeCount int
	if err := e.admin.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.autonomy_leases WHERE scope = '*'`).Scan(&globalScopeCount); err != nil || globalScopeCount != 1 {
		t.Fatalf("global autonomy lease stored scope count = %d err=%v, want 1", globalScopeCount, err)
	}
	if err := o.SaveAutonomy(ctx, store.AutonomyState{
		Leases: map[string]store.AutonomyLease{"*": {Level: 8, Until: now.Add(time.Hour)}},
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("SaveAutonomy reserved scope = %v, want ErrInvalidInput", err)
	}
	if stopped, err := o.IsAutonomyStopped(ctx); err != nil || !stopped {
		t.Fatalf("IsAutonomyStopped after SaveAutonomy = %v, %v", stopped, err)
	}
	if err := o.SetAutonomyStopped(ctx, false, now); err != nil {
		t.Fatalf("SetAutonomyStopped(false): %v", err)
	}
	if stopped, err := o.IsAutonomyStopped(ctx); err != nil || stopped {
		t.Fatalf("IsAutonomyStopped = %v, %v", stopped, err)
	}
	if ast, ok, err := o.LoadAutonomy(ctx); err != nil || !ok || *ast.Level != 5 {
		t.Fatalf("LoadAutonomy after unstop: %+v ok=%v err=%v", ast, ok, err)
	}
	if err := o.SaveAutonomy(ctx, store.AutonomyState{}); err != nil {
		t.Fatalf("SaveAutonomy empty: %v", err)
	}
	if ast, ok, err := o.LoadAutonomy(ctx); err != nil || !ok || ast.Level != nil || ast.Leases != nil || ast.Breakers != nil {
		t.Fatalf("LoadAutonomy empty: %+v ok=%v err=%v", ast, ok, err)
	}
	bad := 12
	if err := o.SaveAutonomy(ctx, store.AutonomyState{Level: &bad}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("SaveAutonomy level 12 = %v, want ErrInvalidInput", err)
	}

	// Journal: real task IDs, non-task subjects (Layer 2 and refused tap targets),
	// and empty subjects all persist and round-trip verbatim.
	if err := o.AppendJournal(ctx, store.JournalRecord{At: now.Add(-time.Hour), Kind: "check", Bead: "task-1", Class: 2, Text: "old"}); err != nil {
		t.Fatalf("AppendJournal old: %v", err)
	}
	if err := o.AppendJournal(ctx, store.JournalRecord{At: now, Kind: "check", Bead: "task-1", Class: 2, Pass: true, Text: "ok", Action: "merge", Amount: "10"}); err != nil {
		t.Fatalf("AppendJournal: %v", err)
	}
	if err := o.AppendJournal(ctx, store.JournalRecord{At: now, Kind: "prompt", Bead: "quartermaster-exec", Class: -1, Text: "layer2 answered"}); err != nil {
		t.Fatalf("AppendJournal non-task subject: %v", err)
	}
	if err := o.AppendJournal(ctx, store.JournalRecord{At: now, Kind: "tap", Bead: "unknown-refused-target", Class: -1, Text: "TAP REFUSED: expired"}); err != nil {
		t.Fatalf("AppendJournal refused tap target: %v", err)
	}
	if err := o.AppendJournal(ctx, store.JournalRecord{Kind: "fleet"}); err != nil {
		t.Fatalf("AppendJournal no task: %v", err)
	}
	if jrecs, err := o.ReadJournal(ctx, now.Add(-time.Second)); err != nil || len(jrecs) != 4 ||
		!jrecs[0].Pass || jrecs[0].Amount != "10" ||
		jrecs[1].Bead != "quartermaster-exec" || jrecs[2].Bead != "unknown-refused-target" || jrecs[3].Bead != "" {
		t.Fatalf("ReadJournal: %+v err=%v", jrecs, err)
	}
	if jrecs, err := o.ReadJournal(ctx, time.Time{}); err != nil || len(jrecs) != 5 || jrecs[0].Text != "old" {
		t.Fatalf("ReadJournal all: %+v err=%v", jrecs, err)
	}
	if jrecs, err := o.ReadJournal(ctx, now.Add(500*time.Nanosecond)); err != nil || len(jrecs) != 0 {
		t.Fatalf("ReadJournal sub-microsecond since: %+v err=%v", jrecs, err)
	}

	// Cards and milestones.
	cls := 4
	card := store.QuestionCard{Bead: "task-1", Hash: "h1", Question: "Proceed?", Class: 3, CreatedAt: now,
		Options: []store.CardOption{{Number: 1, Label: "yes", Class: &cls}}, Recommendation: &store.CardRecommendation{Option: 1}}
	if err := o.SaveQuestionCard(ctx, card); err != nil {
		t.Fatalf("SaveQuestionCard: %v", err)
	}
	if got, ok, err := o.GetQuestionCard(ctx, "task-1"); err != nil || !ok || got.Hash != "h1" || got.Version != 1 ||
		got.Options[0].Class == nil || *got.Options[0].Class != 4 || got.Recommendation.Option != 1 {
		t.Fatalf("GetQuestionCard: %+v ok=%v err=%v", got, ok, err)
	}
	if cards, err := o.ListQuestionCards(ctx); err != nil || len(cards) != 1 {
		t.Fatalf("ListQuestionCards: %+v err=%v", cards, err)
	}
	if err := o.ClearQuestionCard(ctx, "task-1"); err != nil {
		t.Fatalf("ClearQuestionCard: %v", err)
	}
	if _, ok, err := o.GetQuestionCard(ctx, "task-1"); err != nil || ok {
		t.Fatalf("GetQuestionCard after clear: ok=%v err=%v", ok, err)
	}
	if err := o.AppendMilestone(ctx, store.MilestoneRecord{Bead: "task-1", Phase: "pr_opened", Status: "done", Summary: "opened", At: now,
		Evidence: &store.MilestoneEvidence{PRURL: "https://example.com/pr/1"}}); err != nil {
		t.Fatalf("AppendMilestone: %v", err)
	}
	if err := o.AppendMilestone(ctx, store.MilestoneRecord{Bead: "task-1", Summary: "no phase"}); err != nil {
		t.Fatalf("AppendMilestone no phase: %v", err)
	}
	if ms, err := o.ListMilestones(ctx, "task-1"); err != nil || len(ms) != 1 || ms[0].Evidence == nil || ms[0].Version != 1 || !ms[0].At.Equal(now) {
		t.Fatalf("ListMilestones: %+v err=%v", ms, err)
	}

	// Messages.
	if err := o.SaveMessage(ctx, store.WorkerMessage{ID: "msg-1", To: store.WorkerMessageTo{Bead: "task-1"}, Urgency: "next_turn", Text: "hi", State: "queued", CreatedAt: now}); err != nil {
		t.Fatalf("SaveMessage: %v", err)
	}
	if err := o.SaveMessage(ctx, store.WorkerMessage{ID: "msg-2", To: store.WorkerMessageTo{Bead: "unknown-task"}, Text: "later", State: "queued", CreatedAt: now.Add(time.Second)}); err != nil {
		t.Fatalf("SaveMessage unknown task: %v", err)
	}
	if m, ok, err := o.GetMessage(ctx, "msg-2"); err != nil || !ok || m.To.Bead != "unknown-task" || m.V != store.ProtocolVersion {
		t.Fatalf("GetMessage: %+v ok=%v err=%v", m, ok, err)
	}
	if ms, err := o.ListMessages(ctx); err != nil || len(ms) != 2 || ms[0].ID != "msg-2" {
		t.Fatalf("ListMessages: %+v err=%v", ms, err)
	}
	if err := o.AppendMessageEvent(ctx, "msg-1", store.WorkerMessageEvent{At: now, State: "delivered", Transport: "rpc"}); err != nil {
		t.Fatalf("AppendMessageEvent: %v", err)
	}
	if mevs, err := o.ListMessageEvents(ctx, "msg-1"); err != nil || len(mevs) != 1 || mevs[0].Transport != "rpc" {
		t.Fatalf("ListMessageEvents: %+v err=%v", mevs, err)
	}
	if err := o.AppendMessageEvent(ctx, "msg-missing", store.WorkerMessageEvent{State: "delivered"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("AppendMessageEvent missing message = %v, want ErrNotFound", err)
	}

	// Signals.
	sig1, err := o.AppendSignal(ctx, store.SignalRecord{ID: "sg-1", Bead: "task-1", Name: "deploy", Value: "ready", Source: "observed", At: now,
		Evidence: []store.SignalEvidence{{Kind: "run", URL: "https://example.com/run/1"}}})
	if err != nil || sig1.Seq != 1 || sig1.V != store.ProtocolVersion {
		t.Fatalf("AppendSignal 1: %+v err=%v", sig1, err)
	}
	sig2, err := o.AppendSignal(ctx, store.SignalRecord{ID: "sg-2", Bead: "task-1", Name: "deploy", Value: "done", Source: "observed",
		By: &store.Actor{Kind: "worker", Name: "w1"}})
	if err != nil || sig2.Seq != 2 || !sig2.At.Equal(now) {
		t.Fatalf("AppendSignal 2: %+v err=%v", sig2, err)
	}
	if list, err := o.ListSignals(ctx, "task-1", "deploy"); err != nil || len(list) != 2 || list[0].Evidence[0].Kind != "run" || list[1].Evidence != nil {
		t.Fatalf("ListSignals: %+v err=%v", list, err)
	}
	if latest, ok, err := o.LatestSignal(ctx, "task-1", "deploy"); err != nil || !ok || latest.Seq != 2 || latest.By == nil || latest.By.Name != "w1" {
		t.Fatalf("LatestSignal: %+v ok=%v err=%v", latest, ok, err)
	}
	if _, ok, err := o.LatestSignal(ctx, "task-1", "none"); err != nil || ok {
		t.Fatalf("LatestSignal empty: ok=%v err=%v", ok, err)
	}

	// Leases: fence counter is independent of the stored lease record.
	if f, err := o.ReadLeaseFence(ctx, "deploy:svc-a"); err != nil || f != 0 {
		t.Fatalf("ReadLeaseFence empty: %d err=%v", f, err)
	}
	f1, err := o.NextLeaseFence(ctx, "deploy:svc-a")
	if err != nil || f1 != 1 {
		t.Fatalf("NextLeaseFence 1: %d err=%v", f1, err)
	}
	f2, err := o.NextLeaseFence(ctx, "deploy:svc-a")
	if err != nil || f2 != 2 {
		t.Fatalf("NextLeaseFence 2: %d err=%v", f2, err)
	}
	if l, err := o.GetLease(ctx, "deploy:svc-a"); err != nil || l != nil {
		t.Fatalf("GetLease before save: %+v err=%v", l, err)
	}
	if err := o.SaveLease(ctx, store.ResourceLease{ID: "ls-1", Resource: "deploy:svc-a", Holder: store.LeaseHolder{Bead: "task-1"}, Fencing: f2, State: "held", AcquiredAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatalf("SaveLease: %v", err)
	}
	if l, err := o.GetLease(ctx, "deploy:svc-a"); err != nil || l == nil || l.Fencing != 2 || l.V != store.ProtocolVersion {
		t.Fatalf("GetLease: %+v err=%v", l, err)
	}
	if f, err := o.ReadLeaseFence(ctx, "deploy:svc-a"); err != nil || f != 2 {
		t.Fatalf("ReadLeaseFence after SaveLease: %d err=%v", f, err)
	}
	if err := o.AppendLeaseEvent(ctx, "deploy:svc-b", store.ResourceLeaseEvent{Event: "acquired", Lease: "ls-2", Holder: "task-2", Fencing: 1}); err != nil {
		t.Fatalf("AppendLeaseEvent new resource: %v", err)
	}
	if evs, err := o.ListLeaseEvents(ctx, "deploy:svc-b"); err != nil || len(evs) != 1 || evs[0].V != store.ProtocolVersion || !evs[0].At.Equal(now) {
		t.Fatalf("ListLeaseEvents: %+v err=%v", evs, err)
	}
	if ls, err := o.ListLeases(ctx); err != nil || len(ls) != 1 || ls[0].Resource != "deploy:svc-a" {
		t.Fatalf("ListLeases: %+v err=%v", ls, err)
	}

	// Watches (order preserved by creation time), timers.
	ws := []store.Watch{
		{ID: "w-2", Bead: "task-1", Kind: "signal", Status: "active", CreatedAt: now.Add(time.Second), NextCheck: now,
			Params: store.WatchParams{Signal: &store.SignalWatchParams{Bead: "task-1", Name: "deploy"}}},
		{ID: "w-1", Bead: "ghost", Kind: "http", Status: "active", CreatedAt: now, NextCheck: now},
	}
	if err := o.WithWatchesLock(ctx, func() error { return o.SaveWatches(ctx, ws) }); err != nil {
		t.Fatalf("SaveWatches: %v", err)
	}
	if got, err := o.LoadWatches(ctx); err != nil || len(got) != 2 || got[0].ID != "w-1" || got[1].Params.Signal == nil {
		t.Fatalf("LoadWatches: %+v err=%v", got, err)
	}
	if err := o.SaveWatches(ctx, ws[:1]); err != nil {
		t.Fatalf("SaveWatches shrink: %v", err)
	}
	if got, err := o.LoadWatches(ctx); err != nil || len(got) != 1 || got[0].ID != "w-2" {
		t.Fatalf("LoadWatches after shrink: %+v err=%v", got, err)
	}
	if err := o.SaveWatches(ctx, nil); err != nil {
		t.Fatalf("SaveWatches empty: %v", err)
	}
	if got, err := o.LoadWatches(ctx); err != nil || len(got) != 0 {
		t.Fatalf("LoadWatches after empty save: %+v err=%v", got, err)
	}
	fired := now.Add(2 * time.Minute)
	if err := o.WithTimersLock(ctx, func() error {
		if err := o.SaveTimer(ctx, store.Timer{ID: "tm-2", Bead: "task-1", DueAt: now.Add(2 * time.Minute), CreatedAt: now, Status: "fired", FiredAt: &fired}); err != nil {
			return err
		}
		return o.SaveTimer(ctx, store.Timer{ID: "tm-1", Bead: "task-1", DueAt: now.Add(time.Minute), CreatedAt: now, Status: "pending", CreatedBy: "coord"})
	}); err != nil {
		t.Fatalf("SaveTimer: %v", err)
	}
	if tms, err := o.ListTimers(ctx); err != nil || len(tms) != 2 || tms[0].ID != "tm-1" || tms[1].FiredAt == nil || tms[0].V != 1 {
		t.Fatalf("ListTimers: %+v err=%v", tms, err)
	}
	if err := o.DeleteTimer(ctx, "tm-2"); err != nil {
		t.Fatalf("DeleteTimer: %v", err)
	}
	if _, ok, err := o.GetTimer(ctx, "tm-2"); err != nil || ok {
		t.Fatalf("GetTimer after delete: ok=%v err=%v", ok, err)
	}

	// Schedules, snoozes, source health.
	if err := o.WithScheduleLock(ctx, func(st *store.ScheduleState) (bool, error) {
		st.Schedules["nightly"] = store.ScheduleStateEntry{LastOutcome: "created", LastBeadID: "task-1", LastFiredAt: now}
		st.Schedules["weekly"] = store.ScheduleStateEntry{LastOutcome: "created", LastBeadID: "not-a-task"}
		return true, nil
	}); err != nil {
		t.Fatalf("WithScheduleLock: %v", err)
	}
	failErr := errors.New("schedule failed")
	if err := o.WithScheduleLock(ctx, func(st *store.ScheduleState) (bool, error) {
		delete(st.Schedules, "weekly")
		return true, failErr
	}); !errors.Is(err, failErr) {
		t.Fatalf("WithScheduleLock dirty failure = %v", err)
	}
	if sst, err := o.LoadScheduleState(ctx); err != nil || len(sst.Schedules) != 1 || sst.Schedules["nightly"].LastBeadID != "task-1" {
		t.Fatalf("LoadScheduleState: %+v err=%v", sst, err)
	}
	if err := o.MutateSnoozeState(ctx, now, func(st *store.SnoozeState) error {
		st.Beads["task-1"] = store.SnoozeEntry{Until: now.Add(time.Hour), CreatedAt: now, Asked: "a1"}
		st.Beads["task-2"] = store.SnoozeEntry{Until: now.Add(time.Minute), CreatedAt: now, BeadUpdated: now}
		return nil
	}); err != nil {
		t.Fatalf("MutateSnoozeState: %v", err)
	}
	if err := o.MutateSnoozeState(ctx, now.Add(2*time.Minute), func(st *store.SnoozeState) error {
		if _, ok := st.Beads["task-2"]; ok {
			return errors.New("expired snooze not pruned")
		}
		return nil
	}); err != nil {
		t.Fatalf("MutateSnoozeState prune: %v", err)
	}
	if sn, err := o.LoadSnoozeState(ctx); err != nil || len(sn.Beads) != 1 || sn.Beads["task-1"].Asked != "a1" || !sn.Beads["task-1"].BeadUpdated.IsZero() {
		t.Fatalf("LoadSnoozeState: %+v err=%v", sn, err)
	}
	if err := o.MutateSnoozeState(ctx, now, func(st *store.SnoozeState) error {
		st.Beads["no-such-task"] = store.SnoozeEntry{Until: now.Add(time.Hour)}
		return nil
	}); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("MutateSnoozeState unknown task = %v, want ErrTaskNotFound", err)
	}
	if err := o.UpdateSourceHealth(ctx, func(st *store.SourceHealthState) (bool, error) {
		st.Sources["github"] = store.SourceHealth{Source: "github", State: store.SourceStateHealthy, LastOKAt: &now}
		return true, nil
	}); err != nil {
		t.Fatalf("UpdateSourceHealth: %v", err)
	}
	if sh, err := o.LoadSourceHealth(ctx); err != nil || sh.Sources["github"].LastOKAt == nil || !sh.Sources["github"].LastOKAt.Equal(now) {
		t.Fatalf("LoadSourceHealth: %+v err=%v", sh, err)
	}
	// Empty replacement clears schedules, snoozes, and source health cleanly.
	if err := o.SaveScheduleState(ctx, store.ScheduleState{}); err != nil {
		t.Fatalf("SaveScheduleState empty: %v", err)
	}
	if sst, err := o.LoadScheduleState(ctx); err != nil || len(sst.Schedules) != 0 {
		t.Fatalf("LoadScheduleState empty: %+v err=%v", sst, err)
	}
	if err := o.SaveSnoozeState(ctx, store.SnoozeState{}); err != nil {
		t.Fatalf("SaveSnoozeState empty: %v", err)
	}
	if sn, err := o.LoadSnoozeState(ctx); err != nil || len(sn.Beads) != 0 {
		t.Fatalf("LoadSnoozeState empty: %+v err=%v", sn, err)
	}
	if err := o.SaveSourceHealth(ctx, store.SourceHealthState{}); err != nil {
		t.Fatalf("SaveSourceHealth empty: %v", err)
	}
	if sh, err := o.LoadSourceHealth(ctx); err != nil || len(sh.Sources) != 0 {
		t.Fatalf("LoadSourceHealth empty: %+v err=%v", sh, err)
	}

	// Plans, workflows, councils.
	plan := store.ExecutionPlan{Bead: "task-1", Steps: []store.PlanStep{{Op: "github.pr.merge", Args: map[string]string{"pr": "1"}}}}
	planDigest, err := plan.Digest()
	if err != nil {
		t.Fatalf("plan.Digest: %v", err)
	}
	for range 2 {
		if err := o.SavePlan(ctx, planDigest, plan); err != nil {
			t.Fatalf("SavePlan: %v", err)
		}
	}
	if err := o.AppendPlanEvent(ctx, planDigest, store.PlanEvent{At: now, Kind: "checked", Class: 4, Level: 5, Pass: true}); err != nil {
		t.Fatalf("AppendPlanEvent: %v", err)
	}
	if evs, err := o.ListPlanEvents(ctx, planDigest); err != nil || len(evs) != 1 || !evs[0].Pass {
		t.Fatalf("ListPlanEvents: %+v err=%v", evs, err)
	}
	if ds, err := o.ListPlanDigests(ctx); err != nil || len(ds) != 1 || ds[0] != planDigest {
		t.Fatalf("ListPlanDigests: %v err=%v", ds, err)
	}
	wfCreated := now.Add(-time.Hour)
	if err := o.SaveWorkflow(ctx, store.WorkflowSpec{ID: "wf-1", Bead: "task-1", Created: wfCreated, Steps: []store.WorkflowStep{{Name: "s1", Kind: "milestone"}}}); err != nil {
		t.Fatalf("SaveWorkflow: %v", err)
	}
	var wfRowCreated time.Time
	if err := e.admin.Pool().QueryRow(ctx, `SELECT created_at FROM qm_core.workflows WHERE id = 'wf-1'`).Scan(&wfRowCreated); err != nil || !wfRowCreated.UTC().Equal(wfCreated) {
		t.Fatalf("workflows.created_at = %v (err=%v), want %v", wfRowCreated, err, wfCreated)
	}
	if err := o.AppendWorkflowEvent(ctx, "wf-1", store.WorkflowEvent{At: now, Kind: "started"}); err != nil {
		t.Fatalf("AppendWorkflowEvent: %v", err)
	}
	if wfs, err := o.ListWorkflows(ctx); err != nil || len(wfs) != 1 || wfs[0].Version != 1 {
		t.Fatalf("ListWorkflows: %+v err=%v", wfs, err)
	}
	if evs, err := o.ListWorkflowEvents(ctx, "wf-1"); err != nil || len(evs) != 1 {
		t.Fatalf("ListWorkflowEvents: %+v err=%v", evs, err)
	}
	if err := o.AppendWorkflowEvent(ctx, "wf-missing", store.WorkflowEvent{Kind: "started"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("AppendWorkflowEvent missing workflow = %v, want ErrNotFound", err)
	}
	council := store.CouncilState{Bead: "task-1", Phase: "deliberating", StartedAt: now, Deadline: now.Add(time.Hour), UpdatedAt: now,
		Members: []store.CouncilMemberRun{{Role: "skeptic", Label: "A", HelperBead: "task-2", Status: "running"}}}
	if err := o.SaveCouncil(ctx, council); err != nil {
		t.Fatalf("SaveCouncil: %v", err)
	}
	council.Phase = "chairing"
	if err := o.SaveCouncil(ctx, council); err != nil {
		t.Fatalf("SaveCouncil update: %v", err)
	}
	if c, ok, err := o.GetCouncil(ctx, "task-1"); err != nil || !ok || c.Phase != "chairing" || c.Version != 1 || len(c.Members) != 1 {
		t.Fatalf("GetCouncil: %+v ok=%v err=%v", c, ok, err)
	}
	if cs, err := o.ListCouncils(ctx); err != nil || len(cs) != 1 {
		t.Fatalf("ListCouncils: %+v err=%v", cs, err)
	}

	// Tap nonce replay protection & expiry pruning.
	spent, err := o.ConsumeTapNonce(ctx, "nonce-1", now.Add(time.Minute), now)
	if err != nil || spent {
		t.Fatalf("ConsumeTapNonce first: spent=%v err=%v", spent, err)
	}
	spent, err = o.ConsumeTapNonce(ctx, "nonce-1", now.Add(time.Minute), now.Add(30*time.Second))
	if err != nil || !spent {
		t.Fatalf("ConsumeTapNonce replay: spent=%v err=%v", spent, err)
	}
	spent, err = o.ConsumeTapNonce(ctx, "nonce-1", now.Add(time.Minute), now.Add(time.Minute+999*time.Millisecond))
	if err != nil || !spent {
		t.Fatalf("ConsumeTapNonce same second as expiry: spent=%v err=%v", spent, err)
	}
	spent, err = o.ConsumeTapNonce(ctx, "nonce-1", now.Add(5*time.Minute), now.Add(2*time.Minute))
	if err != nil || spent {
		t.Fatalf("ConsumeTapNonce after expiry prune: spent=%v err=%v", spent, err)
	}

	// Notify, desktop, inbox runner, digest, layer2 decisions.
	if st, err := o.LoadNotifyStatus(ctx); err != nil || st.Version != 1 || st.Sinks == nil || st.Episodes == nil {
		t.Fatalf("LoadNotifyStatus empty: %+v err=%v", st, err)
	}
	if err := o.WithNotifyLock(ctx, func() error {
		return o.SaveNotifyStatus(ctx, store.NotifyStatusFile{Sinks: map[string]store.NotifySinkState{"hook": {TotalSent: 1}}})
	}); err != nil {
		t.Fatalf("SaveNotifyStatus: %v", err)
	}
	if st, err := o.LoadNotifyStatus(ctx); err != nil || st.Sinks["hook"].TotalSent != 1 || st.Episodes == nil {
		t.Fatalf("LoadNotifyStatus: %+v err=%v", st, err)
	}
	if err := o.SaveDesktopJournal(ctx, store.DesktopJournal{Items: map[string]store.DesktopReceipt{"k": {Reason: "needs_you", State: "submitted", Detected: now}}}); err != nil {
		t.Fatalf("SaveDesktopJournal: %v", err)
	}
	if j, err := o.LoadDesktopJournal(ctx); err != nil || j.Items["k"].State != "submitted" {
		t.Fatalf("LoadDesktopJournal: %+v err=%v", j, err)
	}
	if st, err := o.LoadInboxRunnerState(ctx); err != nil || st.Version != 1 || st.Attempts == nil {
		t.Fatalf("LoadInboxRunnerState empty: %+v err=%v", st, err)
	}
	if err := o.SaveInboxRunnerState(ctx, store.InboxRunnerState{LastAcked: 2}); err != nil {
		t.Fatalf("SaveInboxRunnerState: %v", err)
	}
	if st, err := o.LoadInboxRunnerState(ctx); err != nil || st.LastAcked != 2 || st.Attempts == nil {
		t.Fatalf("LoadInboxRunnerState: %+v err=%v", st, err)
	}
	if _, ok, err := o.LoadDigestState(ctx); err != nil || ok {
		t.Fatalf("LoadDigestState empty: ok=%v err=%v", ok, err)
	}
	if err := o.SaveDigestState(ctx, store.DigestState{At: now, Beads: map[string]int{"task-1": 1}, PRs: map[string]store.DigestPR{}}); err != nil {
		t.Fatalf("SaveDigestState: %v", err)
	}
	if d, ok, err := o.LoadDigestState(ctx); err != nil || !ok || d.Beads["task-1"] != 1 || !d.At.Equal(now) {
		t.Fatalf("LoadDigestState: %+v ok=%v err=%v", d, ok, err)
	}
	if err := o.SaveLayer2Decision(ctx, store.Layer2Decision{Hash: "0123abcd", Dialog: store.Layer2Dialog{Method: "confirm", Title: "Run?"}, RaisedAt: now, LastRaisedAt: now, Raised: 1}); err != nil {
		t.Fatalf("SaveLayer2Decision: %v", err)
	}
	if err := o.SaveLayer2Decision(ctx, store.Layer2Decision{Hash: "00000000", Dialog: store.Layer2Dialog{Method: "select", Title: "Pick", Options: []string{"a"}},
		RaisedAt: now.Add(-time.Minute), LastRaisedAt: now, Raised: 2, Answer: &store.Layer2Answer{Choice: 1, By: "tj", At: now, Expires: now.Add(time.Hour)}}); err != nil {
		t.Fatalf("SaveLayer2Decision 2: %v", err)
	}
	if d, ok, err := o.GetLayer2Decision(ctx, "0123abcd"); err != nil || !ok || d.Raised != 1 || d.Answer != nil {
		t.Fatalf("GetLayer2Decision: %+v ok=%v err=%v", d, ok, err)
	}
	if ds, err := o.ListLayer2Decisions(ctx); err != nil || len(ds) != 2 || ds[0].Hash != "00000000" || ds[0].Answer == nil || ds[0].Answer.Choice != 1 {
		t.Fatalf("ListLayer2Decisions: %+v err=%v", ds, err)
	}
	if err := o.DeleteLayer2Decision(ctx, "0123abcd"); err != nil {
		t.Fatalf("DeleteLayer2Decision: %v", err)
	}
	if _, ok, err := o.GetLayer2Decision(ctx, "0123abcd"); err != nil || ok {
		t.Fatalf("GetLayer2Decision after delete: ok=%v err=%v", ok, err)
	}
}

func opxTestOpsStoreTaskReferencesAndValidation(t *testing.T, e *opxEnv) {
	ctx := context.Background()
	now := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	e.tasks(t, "task-1")
	o := e.ops

	// Columns that are the only copy of a task reference require the task.
	if _, err := o.WriteInboxEvent(ctx, store.InboxEvent{Bead: "no-such-task", Kind: "needs_you", At: now}); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("WriteInboxEvent unknown task = %v, want ErrTaskNotFound", err)
	}
	if err := o.SaveTimer(ctx, store.Timer{ID: "tm-x", Bead: "no-such-task", DueAt: now}); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("SaveTimer unknown task = %v, want ErrTaskNotFound", err)
	}
	if _, err := o.AppendSignal(ctx, store.SignalRecord{Bead: "no-such-task", Name: "x", Value: "v"}); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("AppendSignal unknown task = %v, want ErrTaskNotFound", err)
	}
	if err := o.SaveQuestionCard(ctx, store.QuestionCard{Bead: "no-such-task", Hash: "h", Question: "q"}); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("SaveQuestionCard unknown task = %v, want ErrTaskNotFound", err)
	}
	// The append-only audit journal accepts and preserves non-task subjects
	// (such as "quartermaster-exec" and refused tap targets) verbatim.
	if err := o.AppendJournal(ctx, store.JournalRecord{At: now, Kind: "prompt", Bead: "quartermaster-exec", Class: -1, Text: "answered"}); err != nil {
		t.Fatalf("AppendJournal quartermaster-exec: %v", err)
	}
	if err := o.AppendJournal(ctx, store.JournalRecord{At: now, Kind: "tap", Bead: "no-such-task", Class: -1, Text: "refused"}); err != nil {
		t.Fatalf("AppendJournal unknown task refusal: %v", err)
	}
	if jrecs, err := o.ReadJournal(ctx, now); err != nil || len(jrecs) != 2 || jrecs[0].Bead != "quartermaster-exec" || jrecs[1].Bead != "no-such-task" {
		t.Fatalf("ReadJournal non-task subjects: %+v err=%v", jrecs, err)
	}
	// Columns that only index a lossless JSON copy accept unknown tasks.
	if _, _, err := o.WriteDeskEvent(ctx, store.DeskEvent{Kind: store.DeskKindDecisionNeeded, Bead: "no-such-task", At: now}); err != nil {
		t.Fatalf("WriteDeskEvent unknown task: %v", err)
	}
	if err := o.SaveLease(ctx, store.ResourceLease{ID: "ls-x", Resource: "r", Holder: store.LeaseHolder{Bead: "no-such-task"}}); err != nil {
		t.Fatalf("SaveLease unknown holder: %v", err)
	}

	// Identifier and path guards.
	if _, err := o.WriteInboxEvent(ctx, store.InboxEvent{Bead: "task-1", Kind: "../escape"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("WriteInboxEvent kind traversal = %v, want ErrInvalidInput", err)
	}
	if _, err := o.WriteInboxEvent(ctx, store.InboxEvent{Bead: "../escape", Kind: "needs_you"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("WriteInboxEvent bead traversal = %v, want ErrInvalidInput", err)
	}
	if err := o.QueueOutbox(ctx, store.OutboxMessage{Host: "../escape", Agent: "a"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("QueueOutbox host traversal = %v, want ErrInvalidInput", err)
	}
	if err := o.QueueOutbox(ctx, store.OutboxMessage{Agent: "a", Kind: "other"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("QueueOutbox unknown kind = %v, want ErrInvalidInput", err)
	}
	if _, _, err := o.GetLayer2Decision(ctx, "../evil"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("GetLayer2Decision invalid hash = %v, want ErrInvalidInput", err)
	}
	if _, _, err := o.WriteDeskEvent(ctx, store.DeskEvent{Kind: "bogus"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("WriteDeskEvent bogus kind = %v, want ErrInvalidInput", err)
	}
	if _, err := o.ListMilestones(ctx, "../evil"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("ListMilestones invalid task = %v, want ErrInvalidInput", err)
	}
	if err := o.SaveQuestionCard(ctx, store.QuestionCard{Version: 2, Bead: "task-1"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("SaveQuestionCard version 2 = %v, want ErrInvalidInput", err)
	}
	if err := o.SaveQuestionCard(ctx, store.QuestionCard{Bead: "task-1", Class: 11}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("SaveQuestionCard class 11 = %v, want ErrInvalidInput", err)
	}
	if err := o.UpdateSourceHealth(ctx, func(st *store.SourceHealthState) (bool, error) {
		st.Sources["github"] = store.SourceHealth{Source: "github", State: "bogus"}
		return true, nil
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("UpdateSourceHealth bogus state = %v, want ErrInvalidInput", err)
	}

	// Strict version & receipt validation on load fails closed with ErrCorrupt.
	e.exec(t, `INSERT INTO qm_core.question_cards (task_id, hash, question, class, card_json)
		VALUES ('task-1', 'h', 'q', 1, '{"version":2,"bead":"task-1"}')`)
	if _, _, err := o.GetQuestionCard(ctx, "task-1"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("GetQuestionCard bad version = %v, want ErrCorrupt", err)
	}
	e.exec(t, `INSERT INTO qm_core.notify_deliveries (id, state_json) VALUES (1, '{"version":2,"sinks":{}}')`)
	if _, err := o.LoadNotifyStatus(ctx); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("LoadNotifyStatus bad version = %v, want ErrCorrupt", err)
	}
	for _, bad := range []string{
		`{"version":2,"items":{}}`,
		`{"version":1}`,
		`{"version":1,"items":{"k":{"reason":"needs_me","state":"bogus","detected":"2026-06-03T12:00:00Z"}}}`,
		`{"version":1,"items":{"k":{"reason":"needs_me","state":"failed","attempts":4,"detected":"2026-06-03T12:00:00Z"}}}`,
		`{"version":1,"items":{"k":{"reason":"needs_me","state":"detected","attempts":0}}}`,
	} {
		e.exec(t, `INSERT INTO qm_core.desktop_notifications (id, journal_json) VALUES (1, $1)
			ON CONFLICT (id) DO UPDATE SET journal_json = EXCLUDED.journal_json`, bad)
		if _, err := o.LoadDesktopJournal(ctx); !errors.Is(err, store.ErrCorrupt) {
			t.Fatalf("LoadDesktopJournal(%s) = %v, want ErrCorrupt", bad, err)
		}
	}

	// Plan & workflow immutability and digest verification.
	plan := store.ExecutionPlan{Bead: "task-1", Steps: []store.PlanStep{{Op: "github.pr.merge"}}}
	digest, err := plan.Digest()
	if err != nil {
		t.Fatalf("plan.Digest: %v", err)
	}
	if err := o.SavePlan(ctx, "wrongdigest", plan); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("SavePlan digest mismatch = %v, want ErrInvalidInput", err)
	}
	if err := o.SavePlan(ctx, digest, plan); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}
	if err := o.AppendPlanEvent(ctx, "deadbeef", store.PlanEvent{Kind: "checked"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("AppendPlanEvent unknown plan = %v, want ErrNotFound", err)
	}
	e.exec(t, `UPDATE qm_core.execution_plans SET plan_json = '{"bead":"tampered","steps":[]}' WHERE digest = $1`, digest)
	if _, _, err := o.GetPlan(ctx, digest); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("GetPlan tampered = %v, want ErrCorrupt", err)
	}
	wf := store.WorkflowSpec{ID: "wf-immut", Bead: "task-1", Steps: []store.WorkflowStep{{Name: "s1", Kind: "milestone"}}}
	if err := o.SaveWorkflow(ctx, wf); err != nil {
		t.Fatalf("SaveWorkflow: %v", err)
	}
	if err := o.SaveWorkflow(ctx, wf); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("SaveWorkflow duplicate = %v, want ErrAlreadyExists", err)
	}
	wfBad := wf
	wfBad.ID, wfBad.Digest = "wf-bad", "nope"
	if err := o.SaveWorkflow(ctx, wfBad); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("SaveWorkflow digest mismatch = %v, want ErrInvalidInput", err)
	}
	e.exec(t, `UPDATE qm_core.workflows SET spec_json = '{"version":1,"id":"wf-immut","bead":"tampered","digest":"bad","steps":[]}' WHERE id = 'wf-immut'`)
	if _, _, err := o.GetWorkflow(ctx, "wf-immut"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("GetWorkflow tampered = %v, want ErrCorrupt", err)
	}
	if wfs, err := o.ListWorkflows(ctx); err != nil || len(wfs) != 0 {
		t.Fatalf("ListWorkflows skips tampered: %+v err=%v", wfs, err)
	}
	e.exec(t, `UPDATE qm_core.resource_leases SET lease_json = '{"resource":"r"}' WHERE resource = 'r'`)
	if _, err := o.GetLease(ctx, "r"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("GetLease corrupt = %v, want ErrCorrupt", err)
	}
}

func opxTestOpsStoreReadOnlyAndLocks(t *testing.T, e *opxEnv) {
	ctx := context.Background()
	now := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	e.tasks(t, "task-1")
	ro := NewOpsStore(e.app, OperationalOptions{ReadOnly: true})

	checks := []struct {
		name string
		err  error
	}{
		{"ConsumeTapNonce", func() error { _, err := ro.ConsumeTapNonce(ctx, "n1", now.Add(time.Minute), now); return err }()},
		{"SaveTickerState", ro.SaveTickerState(ctx, store.TickerState{})},
		{"QueueOutbox", ro.QueueOutbox(ctx, store.OutboxMessage{Agent: "a"})},
		{"SetAutonomyStopped", ro.SetAutonomyStopped(ctx, true, now)},
		{"WithOutboxLedgerLock", ro.WithOutboxLedgerLock(ctx, func(*store.OutboxLedger) (bool, error) { return false, nil })},
		{"WithLeaseLock", ro.WithLeaseLock(ctx, "deploy:a", func() error { return nil })},
		{"WithWatchesLock", ro.WithWatchesLock(ctx, func() error { return nil })},
		{"WithTimersLock", ro.WithTimersLock(ctx, func() error { return nil })},
		{"WithScheduleLock", ro.WithScheduleLock(ctx, func(*store.ScheduleState) (bool, error) { return false, nil })},
		{"WithNotifyLock", ro.WithNotifyLock(ctx, func() error { return nil })},
		{"WithDesktopLock", ro.WithDesktopLock(ctx, func() error { return nil })},
		{"MutateSnoozeState", ro.MutateSnoozeState(ctx, now, func(*store.SnoozeState) error { return nil })},
	}
	for _, tc := range checks {
		if !errors.Is(tc.err, store.ErrReadOnly) {
			t.Errorf("%s on ReadOnly store = %v, want ErrReadOnly", tc.name, tc.err)
		}
	}
	// Reads still work on a read-only store.
	if _, err := ro.LoadTickerState(ctx); err != nil {
		t.Fatalf("ReadOnly LoadTickerState: %v", err)
	}

	// WithDesktopLock is non-blocking and returns ErrBusy on contention.
	o := e.ops
	// Cross-pool WithDesktopLock fails with ErrBusy via PostgreSQL advisory lock.
	otherApp := e.pg.openRole(t, RoleApp)
	otherOps := NewOpsStore(otherApp, OperationalOptions{})
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- o.WithDesktopLock(ctx, func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	if err := o.WithDesktopLock(ctx, func() error { return nil }); !errors.Is(err, store.ErrBusy) {
		close(release)
		t.Fatalf("same-pool concurrent WithDesktopLock = %v, want ErrBusy", err)
	}
	if err := otherOps.WithDesktopLock(ctx, func() error { return nil }); !errors.Is(err, store.ErrBusy) {
		close(release)
		t.Fatalf("cross-pool concurrent WithDesktopLock = %v, want ErrBusy", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("holder WithDesktopLock: %v", err)
	}
	// The lock is released afterwards and fn errors propagate.
	sentinel := errors.New("fn failed")
	if err := o.WithDesktopLock(ctx, func() error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("WithDesktopLock after release = %v, want fn error", err)
	}

	// Blocking locks serialize holders.
	var (
		mu      sync.Mutex
		inside  int
		maxSeen int
		wg      sync.WaitGroup
	)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := o.WithTimersLock(ctx, func() error {
				mu.Lock()
				inside++
				maxSeen = max(maxSeen, inside)
				mu.Unlock()
				time.Sleep(5 * time.Millisecond)
				mu.Lock()
				inside--
				mu.Unlock()
				return nil
			}); err != nil {
				t.Errorf("WithTimersLock: %v", err)
			}
		}()
	}
	wg.Wait()
	if maxSeen != 1 {
		t.Fatalf("WithTimersLock allowed %d concurrent holders", maxSeen)
	}

	// A canceled wait on a blocking lock (both same-pool and cross-pool) returns
	// the context error without leaking connections or locks.
	hold := make(chan struct{})
	held := make(chan struct{})
	doneHold := make(chan error, 1)
	go func() {
		doneHold <- o.WithNotifyLock(ctx, func() error { close(held); <-hold; return nil })
	}()
	<-held
	cctx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	err := o.WithNotifyLock(cctx, func() error { return nil })
	cancel()
	if err == nil {
		close(hold)
		t.Fatalf("same-pool WithNotifyLock with expired context succeeded")
	}
	cctx2, cancel2 := context.WithTimeout(ctx, 80*time.Millisecond)
	err2 := otherOps.WithNotifyLock(cctx2, func() error { return nil })
	cancel2()
	close(hold)
	if err2 == nil {
		t.Fatalf("cross-pool WithNotifyLock with expired context succeeded")
	}
	if err := <-doneHold; err != nil {
		t.Fatalf("holder WithNotifyLock: %v", err)
	}

	// Pool starvation guard: with MaxConns=2 and 8 concurrent goroutines calling
	// WithLeaseLock + NextLeaseFence inside the callback, waiters must not starve
	// the lock holder's DB work.
	smallApp := e.pg.openRole(t, RoleApp, func(c *Config) { c.MaxConns = 2 })
	smallOps := NewOpsStore(smallApp, OperationalOptions{})
	var pwg sync.WaitGroup
	fenceCh := make(chan int64, 8)
	for range 8 {
		pwg.Add(1)
		go func() {
			defer pwg.Done()
			lctx, lcancel := context.WithTimeout(ctx, 10*time.Second)
			defer lcancel()
			if err := smallOps.WithLeaseLock(lctx, "pool:starve", func() error {
				f, err := smallOps.NextLeaseFence(lctx, "pool:starve")
				if err != nil {
					return err
				}
				fenceCh <- f
				return nil
			}); err != nil {
				t.Errorf("small pool WithLeaseLock: %v", err)
			}
		}()
	}
	pwg.Wait()
	close(fenceCh)
	var smallFences []int64
	for f := range fenceCh {
		smallFences = append(smallFences, f)
	}
	slices.Sort(smallFences)
	if len(smallFences) != 8 || smallFences[0] != 1 || smallFences[7] != 8 {
		t.Fatalf("small pool fences = %v, want 1..8", smallFences)
	}

	// Callback-locking helpers (WithScheduleLock, WithOutboxLedgerLock,
	// MutateSnoozeState, UpdateSourceHealth) run caller callbacks under a
	// session advisory lock outside any DB transaction: under MaxConns=2 with
	// 8 concurrent waiters, nested DB queries on the same pool must not starve,
	// zero connections may be idle in transaction during the callback, and
	// every read-modify-write mutation must persist.
	e.tasks(t, "sn-0", "sn-1", "sn-2", "sn-3", "sn-4", "sn-5", "sn-6", "sn-7")
	assertNoIdleInTx := func(label string) error {
		var idle int
		if err := e.admin.Pool().QueryRow(ctx,
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND state = 'idle in transaction'`).Scan(&idle); err != nil {
			return fmt.Errorf("%s pg_stat_activity: %w", label, err)
		}
		if idle != 0 {
			return fmt.Errorf("%s held %d idle-in-transaction session(s) across callback", label, idle)
		}
		return nil
	}
	const cbWorkers = 8
	var cbWG sync.WaitGroup
	for i := range cbWorkers {
		cbWG.Add(1)
		go func(idx int) {
			defer cbWG.Done()
			lctx, lcancel := context.WithTimeout(ctx, 10*time.Second)
			defer lcancel()
			if err := smallOps.WithScheduleLock(lctx, func(st *store.ScheduleState) (bool, error) {
				if _, err := smallOps.LoadTickerState(lctx); err != nil {
					return false, err
				}
				if err := assertNoIdleInTx("WithScheduleLock"); err != nil {
					return false, err
				}
				st.Schedules[fmt.Sprintf("sched-%d", idx)] = store.ScheduleStateEntry{LastOutcome: "ok", LastFiredAt: now}
				return true, nil
			}); err != nil {
				t.Errorf("small pool WithScheduleLock %d: %v", idx, err)
			}
		}(i)
	}
	cbWG.Wait()
	if sst, err := smallOps.LoadScheduleState(ctx); err != nil || len(sst.Schedules) != cbWorkers {
		t.Fatalf("small pool WithScheduleLock persisted %d schedules (err=%v), want %d", len(sst.Schedules), err, cbWorkers)
	}
	for i := range cbWorkers {
		cbWG.Add(1)
		go func(idx int) {
			defer cbWG.Done()
			lctx, lcancel := context.WithTimeout(ctx, 10*time.Second)
			defer lcancel()
			if err := smallOps.WithOutboxLedgerLock(lctx, func(l *store.OutboxLedger) (bool, error) {
				if _, err := smallOps.LoadTickerState(lctx); err != nil {
					return false, err
				}
				if err := assertNoIdleInTx("WithOutboxLedgerLock"); err != nil {
					return false, err
				}
				l.Channels[fmt.Sprintf("ch-%d", idx)] = store.OutboxSurfaceState{Cursor: "c", UpdatedAt: now}
				return true, nil
			}); err != nil {
				t.Errorf("small pool WithOutboxLedgerLock %d: %v", idx, err)
			}
		}(i)
	}
	cbWG.Wait()
	if led, err := smallOps.LoadOutboxLedger(ctx); err != nil || len(led.Channels) != cbWorkers {
		t.Fatalf("small pool WithOutboxLedgerLock persisted %d channels (err=%v), want %d", len(led.Channels), err, cbWorkers)
	}
	for i := range cbWorkers {
		cbWG.Add(1)
		go func(idx int) {
			defer cbWG.Done()
			lctx, lcancel := context.WithTimeout(ctx, 10*time.Second)
			defer lcancel()
			if err := smallOps.MutateSnoozeState(lctx, now, func(st *store.SnoozeState) error {
				if _, err := smallOps.LoadTickerState(lctx); err != nil {
					return err
				}
				if err := assertNoIdleInTx("MutateSnoozeState"); err != nil {
					return err
				}
				st.Beads[fmt.Sprintf("sn-%d", idx)] = store.SnoozeEntry{Until: now.Add(time.Hour), CreatedAt: now}
				return nil
			}); err != nil {
				t.Errorf("small pool MutateSnoozeState %d: %v", idx, err)
			}
		}(i)
	}
	cbWG.Wait()
	if sn, err := smallOps.LoadSnoozeState(ctx); err != nil || len(sn.Beads) != cbWorkers {
		t.Fatalf("small pool MutateSnoozeState persisted %d snoozes (err=%v), want %d", len(sn.Beads), err, cbWorkers)
	}
	for i := range cbWorkers {
		cbWG.Add(1)
		go func(idx int) {
			defer cbWG.Done()
			lctx, lcancel := context.WithTimeout(ctx, 10*time.Second)
			defer lcancel()
			if err := smallOps.UpdateSourceHealth(lctx, func(st *store.SourceHealthState) (bool, error) {
				if _, err := smallOps.LoadTickerState(lctx); err != nil {
					return false, err
				}
				if err := assertNoIdleInTx("UpdateSourceHealth"); err != nil {
					return false, err
				}
				src := fmt.Sprintf("src-%d", idx)
				st.Sources[src] = store.SourceHealth{Source: src, State: store.SourceStateHealthy, LastOKAt: &now}
				return true, nil
			}); err != nil {
				t.Errorf("small pool UpdateSourceHealth %d: %v", idx, err)
			}
		}(i)
	}
	cbWG.Wait()
	if sh, err := smallOps.LoadSourceHealth(ctx); err != nil || len(sh.Sources) != cbWorkers {
		t.Fatalf("small pool UpdateSourceHealth persisted %d sources (err=%v), want %d", len(sh.Sources), err, cbWorkers)
	}
}

func opxTestOpsStoreConcurrencyInvariants(t *testing.T, e *opxEnv) {
	ctx := context.Background()
	now := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)
	e.tasks(t, "task-race")
	o := e.ops
	const workers = 12

	// Exactly one concurrent ConsumeTapNonce wins.
	nonceCh := make(chan bool, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			spent, err := o.ConsumeTapNonce(ctx, "race-nonce", now.Add(time.Hour), now)
			if err != nil {
				t.Errorf("ConsumeTapNonce: %v", err)
				return
			}
			nonceCh <- spent
		}()
	}
	wg.Wait()
	close(nonceCh)
	winners := 0
	for spent := range nonceCh {
		if !spent {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("expected exactly 1 unspent winner for nonce, got %d", winners)
	}

	// Concurrent NextLeaseFence under WithLeaseLock yields 1..workers.
	fenceCh := make(chan int64, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := o.WithLeaseLock(ctx, "iac:stack-a", func() error {
				f, err := o.NextLeaseFence(ctx, "iac:stack-a")
				if err != nil {
					return err
				}
				fenceCh <- f
				return nil
			}); err != nil {
				t.Errorf("WithLeaseLock: %v", err)
			}
		}()
	}
	wg.Wait()
	close(fenceCh)
	var fences []int64
	for f := range fenceCh {
		fences = append(fences, f)
	}
	slices.Sort(fences)
	for i, f := range fences {
		if f != int64(i+1) || len(fences) != workers {
			t.Fatalf("concurrent lease fences = %v, want 1..%d", fences, workers)
		}
	}

	// Concurrent AppendSignal assigns contiguous unique sequence numbers.
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := o.AppendSignal(ctx, store.SignalRecord{Bead: "task-race", Name: "tick", Value: "v"}); err != nil {
				t.Errorf("AppendSignal: %v", err)
			}
		}()
	}
	wg.Wait()
	sigs, err := o.ListSignals(ctx, "task-race", "tick")
	if err != nil || len(sigs) != workers {
		t.Fatalf("ListSignals: %d err=%v", len(sigs), err)
	}
	for i, s := range sigs {
		if s.Seq != int64(i+1) {
			t.Fatalf("signal seqs not contiguous at %d: %+v", i, s)
		}
	}

	// Concurrent desk events get unique, strictly increasing ids.
	idCh := make(chan string, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, id, err := o.WriteDeskEvent(ctx, store.DeskEvent{Kind: store.DeskKindDecisionNeeded, Bead: "task-race", At: now})
			if err != nil {
				t.Errorf("WriteDeskEvent: %v", err)
				return
			}
			idCh <- id
		}()
	}
	wg.Wait()
	close(idCh)
	seen := map[string]bool{}
	for id := range idCh {
		seen[id] = true
	}
	if len(seen) != workers {
		t.Fatalf("concurrent desk events ids = %d unique, want %d", len(seen), workers)
	}

	// ConsumeOutbox delivers a queued message to at most one racer.
	if err := o.QueueOutbox(ctx, store.OutboxMessage{Agent: "worker-race", Body: "deliver once"}); err != nil {
		t.Fatalf("QueueOutbox: %v", err)
	}
	start := make(chan struct{})
	wonCh := make(chan int, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			msg, ok, err := o.ConsumeOutbox(ctx, store.OutboxHostLocal, "worker-race", store.OutboxKindBrief)
			if err != nil {
				t.Errorf("ConsumeOutbox: %v", err)
				return
			}
			if ok && msg.Body == "deliver once" {
				wonCh <- 1
			}
		}()
	}
	close(start)
	wg.Wait()
	close(wonCh)
	wins := 0
	for w := range wonCh {
		wins += w
	}
	if wins != 1 {
		t.Fatalf("ConsumeOutbox concurrent winners = %d, want exactly 1", wins)
	}

	// QueueOutbox acquires the same per-host xact advisory lock as MoveOutbox:
	// holding outbox:local blocks local QueueOutbox without blocking remote hosts.
	lockTx, err := e.app.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin outbox lock tx: %v", err)
	}
	defer func() { _ = lockTx.Rollback(context.Background()) }()
	if err := opxXactLock(ctx, lockTx, "outbox:"+store.OutboxHostLocal); err != nil {
		t.Fatalf("opxXactLock outbox:local: %v", err)
	}
	queuedCh := make(chan error, 1)
	go func() {
		queuedCh <- o.QueueOutbox(ctx, store.OutboxMessage{
			Host:  store.OutboxHostLocal,
			Agent: "lock-target",
			Kind:  store.OutboxKindBrief,
			Body:  "after-lock",
		})
	}()
	// Remote hosts lock under their own namespace and do not wait on outbox:local.
	if err := o.QueueOutbox(ctx, store.OutboxMessage{
		Host:  "box-other",
		Agent: "lock-target",
		Kind:  store.OutboxKindBrief,
		Body:  "remote-body",
	}); err != nil {
		t.Fatalf("QueueOutbox remote while local locked: %v", err)
	}
	lockID := uint64(opxLockID("xact:outbox:" + store.OutboxHostLocal))
	lockHi, lockLo := uint32(lockID>>32), uint32(lockID)
	waitDeadline := time.Now().Add(3 * time.Second)
	lockWaiting := false
	for time.Now().Before(waitDeadline) {
		var waiters int
		if err := e.admin.Pool().QueryRow(ctx, `
			SELECT count(*) FROM pg_locks
			WHERE locktype = 'advisory' AND objsubid = 1 AND NOT granted
			  AND classid = $1::oid AND objid = $2::oid`,
			lockHi, lockLo).Scan(&waiters); err != nil {
			t.Fatalf("query pg_locks advisory waiter: %v", err)
		}
		if waiters > 0 {
			lockWaiting = true
			break
		}
		select {
		case err := <-queuedCh:
			t.Fatalf("local QueueOutbox returned while outbox:local lock was held: err=%v", err)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !lockWaiting {
		t.Fatalf("local QueueOutbox did not wait on outbox:local advisory lock")
	}
	if err := lockTx.Commit(ctx); err != nil {
		t.Fatalf("commit outbox lock tx: %v", err)
	}
	select {
	case err := <-queuedCh:
		if err != nil {
			t.Fatalf("local QueueOutbox after lock release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("local QueueOutbox timed out after lock release")
	}
	if msg, ok, err := o.ConsumeOutbox(ctx, store.OutboxHostLocal, "lock-target", store.OutboxKindBrief); err != nil || !ok || msg.Body != "after-lock" {
		t.Fatalf("ConsumeOutbox after lock release: %+v ok=%v err=%v", msg, ok, err)
	}
	if err := o.ClearOutbox(ctx, "lock-target"); err != nil {
		t.Fatalf("ClearOutbox lock-target: %v", err)
	}

	// Concurrent MoveOutbox(from, to) + QueueOutbox(local, to, brief) never
	// returns ErrConflict and leaves consistent pending messages under either
	// serialization order.
	for i := range 40 {
		from := fmt.Sprintf("move-from-%d", i)
		to := fmt.Sprintf("move-to-%d", i)
		if err := o.QueueOutbox(ctx, store.OutboxMessage{
			Host: store.OutboxHostLocal, Agent: from, Kind: store.OutboxKindBrief, Body: "from-brief",
		}); err != nil {
			t.Fatalf("iter %d seed from brief: %v", i, err)
		}
		if err := o.QueueOutbox(ctx, store.OutboxMessage{
			Host: store.OutboxHostLocal, Agent: from, Kind: store.OutboxKindAutonomy, Body: "from-auto",
		}); err != nil {
			t.Fatalf("iter %d seed from autonomy: %v", i, err)
		}
		raceStart := make(chan struct{})
		var moveErr, queueErr error
		var rwg sync.WaitGroup
		rwg.Add(2)
		go func() {
			defer rwg.Done()
			<-raceStart
			moveErr = o.MoveOutbox(ctx, from, to)
		}()
		go func() {
			defer rwg.Done()
			<-raceStart
			queueErr = o.QueueOutbox(ctx, store.OutboxMessage{
				Host: store.OutboxHostLocal, Agent: to, Kind: store.OutboxKindBrief, Body: "to-brief",
			})
		}()
		close(raceStart)
		rwg.Wait()
		if moveErr != nil {
			t.Fatalf("iter %d concurrent MoveOutbox failed: %v", i, moveErr)
		}
		if queueErr != nil {
			t.Fatalf("iter %d concurrent QueueOutbox failed: %v", i, queueErr)
		}
		toBrief, ok, err := o.ConsumeOutbox(ctx, store.OutboxHostLocal, to, store.OutboxKindBrief)
		if err != nil || !ok || toBrief.Body != "to-brief" {
			t.Fatalf("iter %d to brief = (%+v, ok=%v, err=%v), want body %q", i, toBrief, ok, err, "to-brief")
		}
		toAuto, ok, err := o.ConsumeOutbox(ctx, store.OutboxHostLocal, to, store.OutboxKindAutonomy)
		if err != nil || !ok || toAuto.Body != "from-auto" {
			t.Fatalf("iter %d to autonomy = (%+v, ok=%v, err=%v), want body %q", i, toAuto, ok, err, "from-auto")
		}
		if fromAuto, ok, err := o.ConsumeOutbox(ctx, store.OutboxHostLocal, from, store.OutboxKindAutonomy); err != nil || ok {
			t.Fatalf("iter %d from autonomy should have moved: (%+v, ok=%v, err=%v)", i, fromAuto, ok, err)
		}
		fromBrief, ok, err := o.ConsumeOutbox(ctx, store.OutboxHostLocal, from, store.OutboxKindBrief)
		if err != nil {
			t.Fatalf("iter %d consume from brief: %v", i, err)
		}
		if ok && fromBrief.Body != "from-brief" {
			t.Fatalf("iter %d skipped from brief body = %q, want %q", i, fromBrief.Body, "from-brief")
		}
	}
}

func opxTestOperationalStoresRoleBoundaries(t *testing.T, e *opxEnv) {
	ctx := context.Background()
	now := time.Date(2026, 6, 3, 9, 0, 0, 0, time.UTC)
	e.tasks(t, "task-w1")

	workerDB := e.pg.openRole(t, RoleWorker)
	opts := OperationalOptions{Now: func() time.Time { return now }}
	wFriction := NewFrictionStore(workerDB, opts)
	wOps := NewOpsStore(workerDB, opts)
	wRuns := NewRunStore(workerDB, opts)
	wReviews := NewReviewStore(workerDB, opts)
	wVerify := NewVerifyStore(workerDB, opts)
	wDistill := NewDistillStore(workerDB, opts)

	// Worker-permitted surfaces succeed end-to-end under qm_worker.
	if rec, _, err := wFriction.Record(ctx, store.FrictionInput{
		Category: store.FrictionCategoryTooling, Summary: "worker friction", Bead: "task-w1", Source: "worker", At: now,
	}); err != nil || rec.Bead != "task-w1" {
		t.Fatalf("worker Friction.Record: %+v err=%v", rec, err)
	}
	if list, err := wFriction.List(ctx, store.FrictionFilter{Bead: "task-w1"}); err != nil || len(list) != 1 {
		t.Fatalf("worker Friction.List: %+v err=%v", list, err)
	}
	if sig, err := wOps.AppendSignal(ctx, store.SignalRecord{Bead: "task-w1", Name: "ready", Value: "yes", At: now}); err != nil || sig.Seq != 1 {
		t.Fatalf("worker AppendSignal: %+v err=%v", sig, err)
	}
	if _, ok, err := wOps.LatestSignal(ctx, "task-w1", "ready"); err != nil || !ok {
		t.Fatalf("worker LatestSignal: ok=%v err=%v", ok, err)
	}
	if err := wOps.WithLeaseLock(ctx, "deploy:worker", func() error {
		f, err := wOps.NextLeaseFence(ctx, "deploy:worker")
		if err != nil {
			return err
		}
		if err := wOps.SaveLease(ctx, store.ResourceLease{
			ID: "ls-w1", Resource: "deploy:worker", Holder: store.LeaseHolder{Bead: "task-w1"},
			Fencing: f, State: "held", AcquiredAt: now, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			return err
		}
		return wOps.AppendLeaseEvent(ctx, "deploy:worker", store.ResourceLeaseEvent{
			Event: "acquired", Lease: "ls-w1", Resource: "deploy:worker", Holder: "task-w1", Fencing: f,
		})
	}); err != nil {
		t.Fatalf("worker LeaseOps: %v", err)
	}
	if l, err := wOps.GetLease(ctx, "deploy:worker"); err != nil || l == nil || l.Fencing != 1 {
		t.Fatalf("worker GetLease: %+v err=%v", l, err)
	}
	if err := wOps.SaveQuestionCard(ctx, store.QuestionCard{
		Bead: "task-w1", Hash: "hw1", Question: "Proceed?", Class: 3, CreatedAt: now,
		Options: []store.CardOption{{Number: 1, Label: "Yes"}},
	}); err != nil {
		t.Fatalf("worker SaveQuestionCard: %v", err)
	}
	if _, ok, err := wOps.GetQuestionCard(ctx, "task-w1"); err != nil || !ok {
		t.Fatalf("worker GetQuestionCard: ok=%v err=%v", ok, err)
	}
	if err := wOps.ClearQuestionCard(ctx, "task-w1"); err != nil {
		t.Fatalf("worker ClearQuestionCard: %v", err)
	}
	if err := wOps.AppendMilestone(ctx, store.MilestoneRecord{
		Bead: "task-w1", Phase: "verified", Status: "ok", Summary: "tests green", At: now,
	}); err != nil {
		t.Fatalf("worker AppendMilestone: %v", err)
	}
	if ms, err := wOps.ListMilestones(ctx, "task-w1"); err != nil || len(ms) != 1 {
		t.Fatalf("worker ListMilestones: %+v err=%v", ms, err)
	}

	// Coordinator/app-only surfaces fail closed with ErrUnauthorized under qm_worker.
	denied := []struct {
		name string
		err  error
	}{
		{"CreateDelegation", func() error {
			_, err := wRuns.CreateDelegation(ctx, store.DelegationRequest{Goal: "x"}, now)
			return err
		}()},
		{"ListJobs", func() error { _, err := wRuns.ListJobs(ctx); return err }()},
		{"ReviewStore.List", func() error { _, err := wReviews.List(ctx); return err }()},
		{"VerifyStore.Load", func() error { _, err := wVerify.Load(ctx); return err }()},
		{"DistillStore.Load", func() error { _, _, err := wDistill.Load(ctx); return err }()},
		{"LoadAutonomy", func() error { _, _, err := wOps.LoadAutonomy(ctx); return err }()},
		{"SetAutonomyStopped", wOps.SetAutonomyStopped(ctx, true, now)},
		{"QueueOutbox", wOps.QueueOutbox(ctx, store.OutboxMessage{Agent: "a", Body: "x"})},
		{"ConsumeTapNonce", func() error { _, err := wOps.ConsumeTapNonce(ctx, "n1", now.Add(time.Minute), now); return err }()},
		{"AppendJournal", wOps.AppendJournal(ctx, store.JournalRecord{Kind: "check", At: now})},
	}
	for _, tc := range denied {
		if !errors.Is(tc.err, store.ErrUnauthorized) {
			t.Errorf("qm_worker %s = %v, want ErrUnauthorized", tc.name, tc.err)
		}
	}
}

func opxTestOperationalStoresLegacyParity(t *testing.T, e *opxEnv) {
	ctx := context.Background()
	now := time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	leg, err := legacy.Open(legacy.Config{
		StateDir: t.TempDir(),
		Now:      clock,
	})
	if err != nil {
		t.Fatalf("legacy.Open: %v", err)
	}
	e.tasks(t, "task-p1", "task-p2")
	pgOpts := OperationalOptions{Now: clock}

	type backend struct {
		runs     store.RunStore
		reviews  store.ReviewStore
		verify   store.VerifyStore
		distill  store.DistillStore
		friction store.FrictionStore
		ops      store.OpsStore
	}
	type snapshot struct {
		delegation store.Delegation
		jobSpec    store.JobSpec
		jobEvents  []store.JobEvent
		jobView    store.JobView
		holds      []store.TaskHold
		idem       *store.IdempotencyKeyRecord
		review     store.ReviewLoopState
		verify     store.VerifyState
		distill    store.DistillState
		friction   []store.FrictionRecord
		ticker     store.TickerState
		inbox      []store.InboxItem
		archived   []store.InboxItem
		desk       []store.DeskEventItem
		cursor     store.DeskCursor
		escal      store.DeskEscalations
		outbox     []store.OutboxMessage
		ledger     store.OutboxLedger
		autonomy   store.AutonomyState
		stopped    bool
		journal    []store.JournalRecord
		cards      []store.QuestionCard
		milestones []store.MilestoneRecord
		msgs       []store.WorkerMessage
		msgEvents  []store.WorkerMessageEvent
		signals    []store.SignalRecord
		lease      *store.ResourceLease
		fence      int64
		leaseEvs   []store.ResourceLeaseEvent
		watches    []store.Watch
		timers     []store.Timer
		schedules  store.ScheduleState
		snoozes    store.SnoozeState
		health     store.SourceHealthState
		plan       store.ExecutionPlan
		planEvs    []store.PlanEvent
		workflow   store.WorkflowSpec
		wfEvs      []store.WorkflowEvent
		council    store.CouncilState
		notify     store.NotifyStatusFile
		desktop    store.DesktopJournal
		runner     store.InboxRunnerState
		digest     store.DigestState
		layer2     []store.Layer2Decision
	}

	exercise := func(name string, b backend) snapshot {
		t.Helper()
		var s snapshot
		var err error

		// RunStore: delegation lifecycle (normalizing random ID for comparison).
		d, err := b.runs.CreateDelegation(ctx, store.DelegationRequest{
			Key: "par-dlg", Goal: "parity check", Bead: "task-p1", CreatedBy: "desk",
		}, now)
		if err != nil {
			t.Fatalf("%s CreateDelegation: %v", name, err)
		}
		if _, _, err := b.runs.TransitionDelegation(ctx, d.ID, store.RunStateQueued, store.RunStateRunning, "working", "coord", now.Add(time.Second)); err != nil {
			t.Fatalf("%s TransitionDelegation: %v", name, err)
		}
		if _, err := b.runs.ReplyDelegation(ctx, d.ID, store.DelegationReply{
			By: "coord", Result: &store.RunResult{Outcome: store.RunStateDone, Summary: "done", Beads: []string{"task-p1"}},
		}, now.Add(2*time.Second)); err != nil {
			t.Fatalf("%s ReplyDelegation: %v", name, err)
		}
		if _, _, err := b.runs.AmendDelegation(ctx, d.ID, store.DelegationAmend{
			By: "coord", Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"done v2"`)},
		}, now.Add(3*time.Second)); err != nil {
			t.Fatalf("%s AmendDelegation: %v", name, err)
		}
		if _, err := b.runs.MarkDelegationNotified(ctx, d.ID, now.Add(4*time.Second)); err != nil {
			t.Fatalf("%s MarkDelegationNotified: %v", name, err)
		}
		if s.delegation, err = b.runs.GetDelegation(ctx, d.ID); err != nil {
			t.Fatalf("%s GetDelegation: %v", name, err)
		}
		s.delegation.ID = "dlg-normalized"

		// RunStore: jobs, claims, holds, idempotency keys.
		js := store.JobSpec{Key: "par-job", Request: store.JobRequest{Verb: store.JobVerbMerge, Target: "task-p1", Class: 4, By: "coord"}, CreatedAt: now}
		jv, _, err := b.runs.CreateJob(ctx, js)
		if err != nil {
			t.Fatalf("%s CreateJob: %v", name, err)
		}
		js.ID = jv.Job
		if err := b.runs.AppendJobEvent(ctx, js, store.JobEvent{At: now.Add(time.Second), Kind: store.JobEventDone, Bead: "task-p1", Class: 4, Level: 5, Summary: "ok"}); err != nil {
			t.Fatalf("%s AppendJobEvent: %v", name, err)
		}
		if s.jobSpec, s.jobEvents, s.jobView, err = b.runs.GetJob(ctx, jv.Job[:8]); err != nil {
			t.Fatalf("%s GetJob: %v", name, err)
		}
		if owner, ok, err := b.runs.ClaimJobAnswer(ctx, "question", "task-p1", "h1", jv.Job, now); err != nil || !ok || owner != jv.Job {
			t.Fatalf("%s ClaimJobAnswer: %q %v %v", name, owner, ok, err)
		}
		if err := b.runs.SetTaskHold(ctx, store.TaskHold{Bead: "task-p1", JobID: jv.Job, By: "operator", Why: "pause", At: now}); err != nil {
			t.Fatalf("%s SetTaskHold: %v", name, err)
		}
		if s.holds, err = b.runs.ListTaskHolds(ctx); err != nil {
			t.Fatalf("%s ListTaskHolds: %v", name, err)
		}
		if err := b.runs.PutIdempotencyKey(ctx, store.IdempotencyKeyRecord{
			Family: "lease", Key: "k1", RequestDigest: "d1", ID: "obj1", State: store.IdempotencyKeyDone,
			Result: json.RawMessage(`{"ok":true}`), CreatedAt: now, DoneAt: &now,
		}); err != nil {
			t.Fatalf("%s PutIdempotencyKey: %v", name, err)
		}
		if s.idem, err = b.runs.GetIdempotencyKey(ctx, "lease", "k1"); err != nil {
			t.Fatalf("%s GetIdempotencyKey: %v", name, err)
		}
		// Normalize JSON whitespace differences between raw file JSON and JSONB.
		var rmap any
		_ = json.Unmarshal(s.idem.Result, &rmap)
		s.idem.Result, _ = json.Marshal(rmap)

		// ReviewStore, VerifyStore, DistillStore, FrictionStore.
		sha := strings.Repeat("a", 40)
		if err := b.reviews.Save(ctx, store.ReviewLoopState{
			Bead: "task-p1", ReviewerBead: "task-p2", State: store.ReviewStateCanMerge, CurrentRound: 1,
			LastHeadSHA: sha, PassedHeadSHA: sha, UpdatedAt: now,
			Rounds: []store.ReviewRound{{Round: 1, HeadSHA: sha, RequestedAt: now, Verdict: store.ReviewVerdictCanMerge, VerdictAt: now, Summary: "lgtm"}},
		}); err != nil {
			t.Fatalf("%s Review.Save: %v", name, err)
		}
		if s.review, _, err = b.reviews.Get(ctx, "task-p1"); err != nil {
			t.Fatalf("%s Review.Get: %v", name, err)
		}
		if err := b.verify.PutMark(ctx, "task-p1", store.VerifyMark{Updated: now, FullAt: now, At: now, Line: "fresh", Refs: []string{"pr:1"}}); err != nil {
			t.Fatalf("%s Verify.PutMark: %v", name, err)
		}
		if err := b.verify.PutRepo(ctx, "owner/repo", store.VerifyRepo{Head: sha, Searched: now}); err != nil {
			t.Fatalf("%s Verify.PutRepo: %v", name, err)
		}
		if s.verify, err = b.verify.Load(ctx); err != nil {
			t.Fatalf("%s Verify.Load: %v", name, err)
		}
		if err := b.distill.UpsertProposal(ctx, store.DistillProposal{
			Kind: store.DistillKindMemory, Status: store.DistillStatusPending, Class: 3, Signal: "sig",
			NormalizedKey: "k-par", Summary: "remember", Occurrences: 2, FirstSeen: now, LastSeen: now,
			Action: store.DistillAction{MemoryKey: "k-par", MemoryValue: "remember"},
		}); err != nil {
			t.Fatalf("%s Distill.UpsertProposal: %v", name, err)
		}
		if err := b.distill.SetLastScanAt(ctx, now); err != nil {
			t.Fatalf("%s Distill.SetLastScanAt: %v", name, err)
		}
		if s.distill, _, err = b.distill.Load(ctx); err != nil {
			t.Fatalf("%s Distill.Load: %v", name, err)
		}
		if _, _, err := b.friction.Record(ctx, store.FrictionInput{
			Category: store.FrictionCategoryCI, Summary: "flaky step Bearer secret-token-9999999", Bead: "task-p1", Source: "cli", At: now,
		}); err != nil {
			t.Fatalf("%s Friction.Record: %v", name, err)
		}
		if s.friction, err = b.friction.List(ctx, store.FrictionFilter{Category: "ci", Bead: "task-p1", Limit: 5}); err != nil {
			t.Fatalf("%s Friction.List: %v", name, err)
		}

		// OpsStore domains.
		if err := b.ops.SaveTickerState(ctx, store.TickerState{
			LastTick: now, Login: "operator",
			Threads: map[string]store.TickerSnapshot{"task-p1": {PRNumber: 3}},
			PRs:     map[string]store.PRSnapshot{"task-p1": {Number: 3, State: "OPEN"}},
		}); err != nil {
			t.Fatalf("%s SaveTickerState: %v", name, err)
		}
		if err := b.ops.SaveTickerHeartbeat(ctx, store.TickerHeartbeat{LastTick: now.Add(10 * time.Second)}); err != nil {
			t.Fatalf("%s SaveTickerHeartbeat: %v", name, err)
		}
		if s.ticker, err = b.ops.LoadTickerState(ctx); err != nil {
			t.Fatalf("%s LoadTickerState: %v", name, err)
		}
		in1, err := b.ops.WriteInboxEvent(ctx, store.InboxEvent{Bead: "task-p1", Kind: "needs_you", Summary: "q1", At: now})
		if err != nil {
			t.Fatalf("%s WriteInboxEvent 1: %v", name, err)
		}
		if _, err := b.ops.WriteInboxEvent(ctx, store.InboxEvent{Bead: "task-p2", Kind: "needs_you", Summary: "q2", At: now.Add(time.Second)}); err != nil {
			t.Fatalf("%s WriteInboxEvent 2: %v", name, err)
		}
		if _, err := b.ops.ArchiveInbox(ctx, []string{in1}); err != nil {
			t.Fatalf("%s ArchiveInbox: %v", name, err)
		}
		if s.inbox, err = b.ops.ListInbox(ctx); err != nil {
			t.Fatalf("%s ListInbox: %v", name, err)
		}
		if s.archived, err = b.ops.ListArchivedInbox(ctx, now.Add(-time.Minute)); err != nil {
			t.Fatalf("%s ListArchivedInbox: %v", name, err)
		}
		if _, _, err := b.ops.WriteDeskEvent(ctx, store.DeskEvent{Kind: store.DeskKindDecisionNeeded, Bead: "task-p1", At: now}); err != nil {
			t.Fatalf("%s WriteDeskEvent 1: %v", name, err)
		}
		if _, _, err := b.ops.WriteDeskEvent(ctx, store.DeskEvent{Kind: store.DeskKindDecisionNeeded, Bead: "task-p1", At: now}); err != nil {
			t.Fatalf("%s WriteDeskEvent 2: %v", name, err)
		}
		if s.desk, err = b.ops.ListDeskEvents(ctx); err != nil {
			t.Fatalf("%s ListDeskEvents: %v", name, err)
		}
		if s.cursor, err = b.ops.LoadDeskCursor(ctx); err != nil {
			t.Fatalf("%s LoadDeskCursor: %v", name, err)
		}
		if err := b.ops.SaveDeskEscalations(ctx, store.DeskEscalations{Seen: map[string]time.Time{"k": now}, Routed: map[string]string{"k": "e1"}}); err != nil {
			t.Fatalf("%s SaveDeskEscalations: %v", name, err)
		}
		if s.escal, err = b.ops.LoadDeskEscalations(ctx); err != nil {
			t.Fatalf("%s LoadDeskEscalations: %v", name, err)
		}
		if err := b.ops.QueueOutbox(ctx, store.OutboxMessage{Agent: "task-p1", Kind: store.OutboxKindBrief, Body: "go"}); err != nil {
			t.Fatalf("%s QueueOutbox: %v", name, err)
		}
		if s.outbox, err = b.ops.ListOutbox(ctx, store.OutboxHostLocal); err != nil {
			t.Fatalf("%s ListOutbox: %v", name, err)
		}
		if err := b.ops.WithOutboxLedgerLock(ctx, func(l *store.OutboxLedger) (bool, error) {
			l.Channels["desk"] = store.OutboxSurfaceState{
				Cursor: "c1", UpdatedAt: now,
				Entries: map[string]store.OutboxEntry{"task-p1": {ItemID: "task-p1", LastReportedStatus: "waiting", FirstReportedAt: now, LastReportedAt: now, DayCount: 1, ContentHash: "h1"}},
			}
			return true, nil
		}); err != nil {
			t.Fatalf("%s WithOutboxLedgerLock: %v", name, err)
		}
		if s.ledger, err = b.ops.LoadOutboxLedger(ctx); err != nil {
			t.Fatalf("%s LoadOutboxLedger: %v", name, err)
		}
		lvl := 5
		if err := b.ops.SaveAutonomy(ctx, store.AutonomyState{
			Level:    &lvl,
			Leases:   map[string]store.AutonomyLease{"": {Level: 8, Until: now.Add(time.Hour), Prev: &lvl}},
			Breakers: map[string]store.AutonomyBreaker{"task-p1": {At: now, Reason: "cap"}},
		}); err != nil {
			t.Fatalf("%s SaveAutonomy: %v", name, err)
		}
		if err := b.ops.SetAutonomyStopped(ctx, true, now); err != nil {
			t.Fatalf("%s SetAutonomyStopped: %v", name, err)
		}
		if s.autonomy, _, err = b.ops.LoadAutonomy(ctx); err != nil {
			t.Fatalf("%s LoadAutonomy: %v", name, err)
		}
		if s.stopped, err = b.ops.IsAutonomyStopped(ctx); err != nil {
			t.Fatalf("%s IsAutonomyStopped: %v", name, err)
		}
		if err := b.ops.AppendJournal(ctx, store.JournalRecord{At: now, Kind: "check", Bead: "task-p1", Class: 2, Pass: true, Text: "ok"}); err != nil {
			t.Fatalf("%s AppendJournal: %v", name, err)
		}
		if err := b.ops.AppendJournal(ctx, store.JournalRecord{At: now, Kind: "prompt", Bead: "quartermaster-exec", Class: -1, Text: "layer2 answered"}); err != nil {
			t.Fatalf("%s AppendJournal non-task: %v", name, err)
		}
		if s.journal, err = b.ops.ReadJournal(ctx, now); err != nil {
			t.Fatalf("%s ReadJournal: %v", name, err)
		}
		if err := b.ops.SaveQuestionCard(ctx, store.QuestionCard{Bead: "task-p1", Hash: "h1", Question: "Q?", Class: 2, CreatedAt: now, Options: []store.CardOption{{Number: 1, Label: "A"}}}); err != nil {
			t.Fatalf("%s SaveQuestionCard: %v", name, err)
		}
		if s.cards, err = b.ops.ListQuestionCards(ctx); err != nil {
			t.Fatalf("%s ListQuestionCards: %v", name, err)
		}
		if err := b.ops.AppendMilestone(ctx, store.MilestoneRecord{Bead: "task-p1", Phase: "opened", Status: "ok", Summary: "done", At: now}); err != nil {
			t.Fatalf("%s AppendMilestone: %v", name, err)
		}
		if s.milestones, err = b.ops.ListMilestones(ctx, "task-p1"); err != nil {
			t.Fatalf("%s ListMilestones: %v", name, err)
		}
		if err := b.ops.SaveMessage(ctx, store.WorkerMessage{ID: "m1", To: store.WorkerMessageTo{Bead: "task-p1"}, Text: "hi", State: "queued", CreatedAt: now}); err != nil {
			t.Fatalf("%s SaveMessage: %v", name, err)
		}
		if err := b.ops.AppendMessageEvent(ctx, "m1", store.WorkerMessageEvent{At: now, State: "delivered", Transport: "rpc"}); err != nil {
			t.Fatalf("%s AppendMessageEvent: %v", name, err)
		}
		if s.msgs, err = b.ops.ListMessages(ctx); err != nil {
			t.Fatalf("%s ListMessages: %v", name, err)
		}
		if s.msgEvents, err = b.ops.ListMessageEvents(ctx, "m1"); err != nil {
			t.Fatalf("%s ListMessageEvents: %v", name, err)
		}
		if _, err := b.ops.AppendSignal(ctx, store.SignalRecord{ID: "s1", Bead: "task-p1", Name: "go", Value: "1", At: now}); err != nil {
			t.Fatalf("%s AppendSignal: %v", name, err)
		}
		if s.signals, err = b.ops.ListSignals(ctx, "task-p1", "go"); err != nil {
			t.Fatalf("%s ListSignals: %v", name, err)
		}
		if err := b.ops.WithLeaseLock(ctx, "res:p1", func() error {
			f, err := b.ops.NextLeaseFence(ctx, "res:p1")
			if err != nil {
				return err
			}
			if err := b.ops.SaveLease(ctx, store.ResourceLease{ID: "l1", Resource: "res:p1", Holder: store.LeaseHolder{Bead: "task-p1"}, Fencing: f, State: "held", AcquiredAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
				return err
			}
			return b.ops.AppendLeaseEvent(ctx, "res:p1", store.ResourceLeaseEvent{At: now, Event: "acquired", Lease: "l1", Resource: "res:p1", Holder: "task-p1", Fencing: f})
		}); err != nil {
			t.Fatalf("%s LeaseOps: %v", name, err)
		}
		if s.lease, err = b.ops.GetLease(ctx, "res:p1"); err != nil {
			t.Fatalf("%s GetLease: %v", name, err)
		}
		if s.fence, err = b.ops.ReadLeaseFence(ctx, "res:p1"); err != nil {
			t.Fatalf("%s ReadLeaseFence: %v", name, err)
		}
		if s.leaseEvs, err = b.ops.ListLeaseEvents(ctx, "res:p1"); err != nil {
			t.Fatalf("%s ListLeaseEvents: %v", name, err)
		}
		if err := b.ops.SaveWatches(ctx, []store.Watch{{ID: "w1", Bead: "task-p1", Kind: "http", Status: "active", CreatedAt: now, NextCheck: now}}); err != nil {
			t.Fatalf("%s SaveWatches: %v", name, err)
		}
		if s.watches, err = b.ops.LoadWatches(ctx); err != nil {
			t.Fatalf("%s LoadWatches: %v", name, err)
		}
		if err := b.ops.SaveTimer(ctx, store.Timer{ID: "t1", Bead: "task-p1", DueAt: now.Add(time.Minute), CreatedAt: now, Status: "pending"}); err != nil {
			t.Fatalf("%s SaveTimer: %v", name, err)
		}
		if s.timers, err = b.ops.ListTimers(ctx); err != nil {
			t.Fatalf("%s ListTimers: %v", name, err)
		}
		if err := b.ops.SaveScheduleState(ctx, store.ScheduleState{Schedules: map[string]store.ScheduleStateEntry{"s": {LastOutcome: "ok", LastBeadID: "task-p1", LastFiredAt: now}}}); err != nil {
			t.Fatalf("%s SaveScheduleState: %v", name, err)
		}
		if s.schedules, err = b.ops.LoadScheduleState(ctx); err != nil {
			t.Fatalf("%s LoadScheduleState: %v", name, err)
		}
		if err := b.ops.SaveSnoozeState(ctx, store.SnoozeState{Beads: map[string]store.SnoozeEntry{"task-p1": {Until: now.Add(time.Hour), CreatedAt: now, Asked: "a1"}}}); err != nil {
			t.Fatalf("%s SaveSnoozeState: %v", name, err)
		}
		if s.snoozes, err = b.ops.LoadSnoozeState(ctx); err != nil {
			t.Fatalf("%s LoadSnoozeState: %v", name, err)
		}
		if err := b.ops.SaveSourceHealth(ctx, store.SourceHealthState{Sources: map[string]store.SourceHealth{"gh": {Source: "gh", State: store.SourceStateHealthy, LastOKAt: &now}}}); err != nil {
			t.Fatalf("%s SaveSourceHealth: %v", name, err)
		}
		if s.health, err = b.ops.LoadSourceHealth(ctx); err != nil {
			t.Fatalf("%s LoadSourceHealth: %v", name, err)
		}
		plan := store.ExecutionPlan{Bead: "task-p1", Steps: []store.PlanStep{{Op: "merge"}}}
		pd, _ := plan.Digest()
		if err := b.ops.SavePlan(ctx, pd, plan); err != nil {
			t.Fatalf("%s SavePlan: %v", name, err)
		}
		if err := b.ops.AppendPlanEvent(ctx, pd, store.PlanEvent{At: now, Kind: "checked", Pass: true}); err != nil {
			t.Fatalf("%s AppendPlanEvent: %v", name, err)
		}
		if s.plan, _, err = b.ops.GetPlan(ctx, pd); err != nil {
			t.Fatalf("%s GetPlan: %v", name, err)
		}
		if s.planEvs, err = b.ops.ListPlanEvents(ctx, pd); err != nil {
			t.Fatalf("%s ListPlanEvents: %v", name, err)
		}
		if err := b.ops.SaveWorkflow(ctx, store.WorkflowSpec{ID: "wf-p1", Bead: "task-p1", Steps: []store.WorkflowStep{{Name: "s1", Kind: "milestone"}}}); err != nil {
			t.Fatalf("%s SaveWorkflow: %v", name, err)
		}
		if err := b.ops.AppendWorkflowEvent(ctx, "wf-p1", store.WorkflowEvent{At: now, Kind: "started"}); err != nil {
			t.Fatalf("%s AppendWorkflowEvent: %v", name, err)
		}
		if s.workflow, _, err = b.ops.GetWorkflow(ctx, "wf-p1"); err != nil {
			t.Fatalf("%s GetWorkflow: %v", name, err)
		}
		if s.wfEvs, err = b.ops.ListWorkflowEvents(ctx, "wf-p1"); err != nil {
			t.Fatalf("%s ListWorkflowEvents: %v", name, err)
		}
		if err := b.ops.SaveCouncil(ctx, store.CouncilState{Bead: "task-p1", Phase: "chairing", StartedAt: now, Deadline: now.Add(time.Hour), UpdatedAt: now,
			Members: []store.CouncilMemberRun{{Role: "skeptic", Label: "A", HelperBead: "task-p2", Status: "done"}}}); err != nil {
			t.Fatalf("%s SaveCouncil: %v", name, err)
		}
		if s.council, _, err = b.ops.GetCouncil(ctx, "task-p1"); err != nil {
			t.Fatalf("%s GetCouncil: %v", name, err)
		}
		if err := b.ops.SaveNotifyStatus(ctx, store.NotifyStatusFile{Sinks: map[string]store.NotifySinkState{"hook": {TotalSent: 2}}}); err != nil {
			t.Fatalf("%s SaveNotifyStatus: %v", name, err)
		}
		if s.notify, err = b.ops.LoadNotifyStatus(ctx); err != nil {
			t.Fatalf("%s LoadNotifyStatus: %v", name, err)
		}
		if err := b.ops.SaveDesktopJournal(ctx, store.DesktopJournal{Items: map[string]store.DesktopReceipt{"k": {Reason: "needs_you", State: "submitted", Detected: now}}}); err != nil {
			t.Fatalf("%s SaveDesktopJournal: %v", name, err)
		}
		if s.desktop, err = b.ops.LoadDesktopJournal(ctx); err != nil {
			t.Fatalf("%s LoadDesktopJournal: %v", name, err)
		}
		if err := b.ops.SaveInboxRunnerState(ctx, store.InboxRunnerState{LastAcked: 3}); err != nil {
			t.Fatalf("%s SaveInboxRunnerState: %v", name, err)
		}
		if s.runner, err = b.ops.LoadInboxRunnerState(ctx); err != nil {
			t.Fatalf("%s LoadInboxRunnerState: %v", name, err)
		}
		if err := b.ops.SaveDigestState(ctx, store.DigestState{At: now, Beads: map[string]int{"task-p1": 1}, PRs: map[string]store.DigestPR{}}); err != nil {
			t.Fatalf("%s SaveDigestState: %v", name, err)
		}
		if s.digest, _, err = b.ops.LoadDigestState(ctx); err != nil {
			t.Fatalf("%s LoadDigestState: %v", name, err)
		}
		if err := b.ops.SaveLayer2Decision(ctx, store.Layer2Decision{Hash: "deadbeef", Dialog: store.Layer2Dialog{Method: "confirm", Title: "Ok?"}, RaisedAt: now, LastRaisedAt: now, Raised: 1}); err != nil {
			t.Fatalf("%s SaveLayer2Decision: %v", name, err)
		}
		if s.layer2, err = b.ops.ListLayer2Decisions(ctx); err != nil {
			t.Fatalf("%s ListLayer2Decisions: %v", name, err)
		}
		return s
	}

	gotLegacy := exercise("legacy", backend{
		runs: leg.Runs(), reviews: leg.Reviews(), verify: leg.Verify(),
		distill: leg.Distill(), friction: leg.Friction(), ops: leg.Ops(),
	})
	gotPG := exercise("postgres", backend{
		runs: NewRunStore(e.app, pgOpts), reviews: NewReviewStore(e.app, pgOpts), verify: NewVerifyStore(e.app, pgOpts),
		distill: NewDistillStore(e.app, pgOpts), friction: NewFrictionStore(e.app, pgOpts), ops: NewOpsStore(e.app, pgOpts),
	})
	if !reflect.DeepEqual(gotLegacy, gotPG) {
		lb, _ := json.MarshalIndent(gotLegacy, "", "  ")
		pb, _ := json.MarshalIndent(gotPG, "", "  ")
		t.Fatalf("legacy vs postgres parity mismatch:\nlegacy:\n%s\npostgres:\n%s", lb, pb)
	}
}

func opxTestOpsStoreSweepStaleDelegationWaits(t *testing.T, e *opxEnv) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	ttl := 15 * time.Minute
	cutoff := now.Add(-ttl)
	o := NewOpsStore(e.app, OperationalOptions{Now: func() time.Time { return now }})

	// Input validation, read-only refusal, and role boundary enforcement.
	if _, err := o.SweepStaleDelegationWaits(ctx, now, -time.Second, 10); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("negative ttl err = %v, want ErrInvalidInput", err)
	}
	if _, err := o.SweepStaleDelegationWaits(ctx, now, ttl, -1); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("negative limit err = %v, want ErrInvalidInput", err)
	}
	if _, err := o.SweepStaleDelegationWaits(ctx, now, ttl, MaxDelegationWaitSweepLimit+1); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("oversized limit err = %v, want ErrInvalidInput", err)
	}
	ro := NewOpsStore(e.app, OperationalOptions{ReadOnly: true})
	if _, err := ro.SweepStaleDelegationWaits(ctx, now, ttl, 10); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("ReadOnly SweepStaleDelegationWaits = %v, want ErrReadOnly", err)
	}
	workerOps := NewOpsStore(e.pg.openRole(t, RoleWorker), OperationalOptions{})
	if _, err := workerOps.SweepStaleDelegationWaits(ctx, now, ttl, 10); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("qm_worker SweepStaleDelegationWaits = %v, want ErrUnauthorized", err)
	}

	// Empty sweep is idempotent and returns 0.
	if n, err := o.SweepStaleDelegationWaits(ctx, now, 0, 0); err != nil || n != 0 {
		t.Fatalf("empty sweep = (%d, %v), want (0, nil)", n, err)
	}

	// Seed an open delegation, an old terminal delegation, and a recently-terminal delegation.
	openDlg, err := e.runs.CreateDelegation(ctx, store.DelegationRequest{Goal: "open wait target"}, now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("CreateDelegation(open): %v", err)
	}
	oldTermDlg, err := e.runs.CreateDelegation(ctx, store.DelegationRequest{Goal: "finished long ago"}, now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("CreateDelegation(oldTerm): %v", err)
	}
	if _, err := e.runs.ReplyDelegation(ctx, oldTermDlg.ID, store.DelegationReply{State: store.RunStateDone, Summary: "finished"}, cutoff.Add(-time.Minute)); err != nil {
		t.Fatalf("ReplyDelegation(oldTerm): %v", err)
	}
	newTermDlg, err := e.runs.CreateDelegation(ctx, store.DelegationRequest{Goal: "finished just now"}, now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("CreateDelegation(newTerm): %v", err)
	}
	if _, err := e.runs.ReplyDelegation(ctx, newTermDlg.ID, store.DelegationReply{State: store.RunStateDone, Summary: "just finished"}, now.Add(-time.Minute)); err != nil {
		t.Fatalf("ReplyDelegation(newTerm): %v", err)
	}

	insertKey := func(family, key, objID, state string, result []byte, createdAt time.Time) {
		t.Helper()
		var doneAt *time.Time
		if state == store.IdempotencyKeyDone {
			tDone := createdAt.Add(time.Second)
			doneAt = &tDone
		}
		if err := e.runs.PutIdempotencyKey(ctx, store.IdempotencyKeyRecord{
			Family:        family,
			Key:           key,
			RequestDigest: strings.Repeat("d", 64),
			ID:            objID,
			State:         state,
			Result:        result,
			CreatedAt:     createdAt,
			DoneAt:        doneAt,
		}); err != nil {
			t.Fatalf("PutIdempotencyKey(%s/%s): %v", family, key, err)
		}
	}
	waitPayload := func(dl time.Time, nonce string) []byte {
		return []byte(fmt.Sprintf(`{"deadline":%q,"nonce":%q}`, dl.Format(time.RFC3339Nano), nonce))
	}

	// Stale rows expected to be swept (10 rows total).
	staleKeys := []string{
		openDlg.ID + ":stale-past",
		openDlg.ID + ":stale-exact",
		openDlg.ID + ":stale-tzoffset",
		openDlg.ID + ":malformed-null",
		openDlg.ID + ":malformed-empty",
		openDlg.ID + ":malformed-array",
		openDlg.ID + ":malformed-badstr",
		openDlg.ID + ":malformed-feb31",
		openDlg.ID + ":malformed-infinity",
		openDlg.ID + ":malformed-zero",
		oldTermDlg.ID + ":terminal-old-long-dl",
	}
	insertKey(DelegationWaitIdempotencyFamily, staleKeys[0], openDlg.ID, store.IdempotencyKeyPending, waitPayload(cutoff.Add(-time.Minute), "s0"), now.Add(-2*time.Hour))
	insertKey(DelegationWaitIdempotencyFamily, staleKeys[1], openDlg.ID, store.IdempotencyKeyPending, waitPayload(cutoff, "s1"), now.Add(-90*time.Minute))
	est := time.FixedZone("EST", -5*3600)
	insertKey(DelegationWaitIdempotencyFamily, staleKeys[2], openDlg.ID, store.IdempotencyKeyPending, waitPayload(cutoff.Add(-2*time.Minute).In(est), "s2"), now.Add(-80*time.Minute))
	insertKey(DelegationWaitIdempotencyFamily, staleKeys[3], openDlg.ID, store.IdempotencyKeyPending, nil, cutoff.Add(-time.Minute))
	insertKey(DelegationWaitIdempotencyFamily, staleKeys[4], openDlg.ID, store.IdempotencyKeyPending, []byte(`{}`), cutoff.Add(-time.Minute))
	insertKey(DelegationWaitIdempotencyFamily, staleKeys[5], openDlg.ID, store.IdempotencyKeyPending, []byte(`[]`), cutoff.Add(-time.Minute))
	insertKey(DelegationWaitIdempotencyFamily, staleKeys[6], openDlg.ID, store.IdempotencyKeyPending, []byte(`{"deadline":"not-a-timestamp"}`), cutoff.Add(-time.Minute))
	insertKey(DelegationWaitIdempotencyFamily, staleKeys[7], openDlg.ID, store.IdempotencyKeyPending, []byte(`{"deadline":"2026-02-31T00:00:00Z"}`), cutoff.Add(-time.Minute))
	insertKey(DelegationWaitIdempotencyFamily, staleKeys[8], openDlg.ID, store.IdempotencyKeyPending, []byte(`{"deadline":"infinity"}`), cutoff.Add(-time.Minute))
	insertKey(DelegationWaitIdempotencyFamily, staleKeys[9], openDlg.ID, store.IdempotencyKeyPending, []byte(`{"deadline":"0001-01-01T00:00:00Z"}`), cutoff.Add(-time.Minute))
	insertKey(DelegationWaitIdempotencyFamily, staleKeys[10], oldTermDlg.ID, store.IdempotencyKeyPending, waitPayload(now.Add(24*time.Hour), "s10"), now.Add(-2*time.Hour))

	// Rows expected to be preserved.
	keep := []struct {
		family string
		key    string
	}{
		{DelegationWaitIdempotencyFamily, openDlg.ID + ":live-short"},
		{DelegationWaitIdempotencyFamily, openDlg.ID + ":live-long-old-created"},
		{DelegationWaitIdempotencyFamily, openDlg.ID + ":expired-in-grace"},
		{DelegationWaitIdempotencyFamily, openDlg.ID + ":malformed-fresh"},
		{DelegationWaitIdempotencyFamily, newTermDlg.ID + ":terminal-in-grace"},
		{DelegationWaitIdempotencyFamily, openDlg.ID + ":done-old"},
		{"lease", "lease-pending-old"},
		{"work", "work-pending-old"},
		{"tap-t3", "t3-done-old"},
	}
	insertKey(keep[0].family, keep[0].key, openDlg.ID, store.IdempotencyKeyPending, waitPayload(now.Add(5*time.Minute), "k0"), now.Add(-2*time.Minute))
	// Long-lived waiter whose created_at is older than cutoff must stay preserved while deadline > cutoff.
	insertKey(keep[1].family, keep[1].key, openDlg.ID, store.IdempotencyKeyPending, waitPayload(now.Add(4*time.Hour), "k1"), now.Add(-3*time.Hour))
	insertKey(keep[2].family, keep[2].key, openDlg.ID, store.IdempotencyKeyPending, waitPayload(cutoff.Add(time.Second), "k2"), now.Add(-time.Hour))
	insertKey(keep[3].family, keep[3].key, openDlg.ID, store.IdempotencyKeyPending, []byte(`{"deadline":"bad"}`), now.Add(-time.Minute))
	insertKey(keep[4].family, keep[4].key, newTermDlg.ID, store.IdempotencyKeyPending, waitPayload(now.Add(24*time.Hour), "k4"), now.Add(-time.Hour))
	insertKey(keep[5].family, keep[5].key, openDlg.ID, store.IdempotencyKeyDone, waitPayload(cutoff.Add(-time.Hour), "k5"), now.Add(-2*time.Hour))
	insertKey(keep[6].family, keep[6].key, "ls-1", store.IdempotencyKeyPending, []byte(`{"deadline":"2020-01-01T00:00:00Z"}`), now.Add(-48*time.Hour))
	insertKey(keep[7].family, keep[7].key, "wk-1", store.IdempotencyKeyPending, []byte(`{}`), now.Add(-48*time.Hour))
	insertKey(keep[8].family, keep[8].key, "t3-1", store.IdempotencyKeyDone, []byte(`{"ok":true}`), now.Add(-48*time.Hour))

	// Hold a FOR UPDATE lock on the oldest stale row from a separate transaction
	// to prove SKIP LOCKED skips it without blocking while still sweeping up to limit.
	lockTx, err := e.app.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	defer func() { _ = lockTx.Rollback(context.Background()) }()
	var lockedKey string
	if err := lockTx.QueryRow(ctx, `
		SELECT client_key FROM qm_core.idempotency_keys
		WHERE family = $1 AND client_key = $2
		FOR UPDATE
	`, DelegationWaitIdempotencyFamily, staleKeys[0]).Scan(&lockedKey); err != nil {
		t.Fatalf("lock oldest stale row: %v", err)
	}

	// Bounded passes: limit=4 drains unlocked stale rows in batches without blocking.
	n1, err := o.SweepStaleDelegationWaits(ctx, now, ttl, 4)
	if err != nil || n1 != 4 {
		t.Fatalf("sweep pass 1 = (%d, %v), want (4, nil)", n1, err)
	}
	n2, err := o.SweepStaleDelegationWaits(ctx, now, ttl, 4)
	if err != nil || n2 != 4 {
		t.Fatalf("sweep pass 2 = (%d, %v), want (4, nil)", n2, err)
	}
	n3, err := o.SweepStaleDelegationWaits(ctx, now, ttl, 4)
	if err != nil || n3 != 2 {
		t.Fatalf("sweep pass 3 (1 row still locked) = (%d, %v), want (2, nil)", n3, err)
	}
	// Locked row is still present while lockTx holds it.
	if rec, err := e.runs.GetIdempotencyKey(ctx, DelegationWaitIdempotencyFamily, staleKeys[0]); err != nil || rec == nil {
		t.Fatalf("locked stale row unexpectedly deleted: rec=%+v err=%v", rec, err)
	}
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatalf("rollback lock tx: %v", err)
	}

	// Now the unlocked row sweeps cleanly, and an immediate rerun is idempotent (0).
	n4, err := o.SweepStaleDelegationWaits(ctx, now, ttl, 4)
	if err != nil || n4 != 1 {
		t.Fatalf("sweep pass 4 after unlock = (%d, %v), want (1, nil)", n4, err)
	}
	n5, err := o.SweepStaleDelegationWaits(ctx, now, ttl, 4)
	if err != nil || n5 != 0 {
		t.Fatalf("idempotent rerun = (%d, %v), want (0, nil)", n5, err)
	}

	// Every stale key is gone; every kept key remains intact.
	for _, k := range staleKeys {
		if rec, err := e.runs.GetIdempotencyKey(ctx, DelegationWaitIdempotencyFamily, k); err != nil || rec != nil {
			t.Fatalf("stale key %q survived sweep: rec=%+v err=%v", k, rec, err)
		}
	}
	for _, k := range keep {
		if rec, err := e.runs.GetIdempotencyKey(ctx, k.family, k.key); err != nil || rec == nil {
			t.Fatalf("kept key %s/%s was wrongly swept: rec=%+v err=%v", k.family, k.key, rec, err)
		}
	}

	// Concurrent multi-goroutine sweep over 20 stale rows under -race totals exactly 20.
	const burst = 20
	for i := range burst {
		insertKey(DelegationWaitIdempotencyFamily, fmt.Sprintf("%s:burst-%02d", openDlg.ID, i),
			openDlg.ID, store.IdempotencyKeyPending, waitPayload(cutoff.Add(-time.Duration(i+1)*time.Minute), fmt.Sprintf("b%02d", i)),
			now.Add(-time.Hour-time.Duration(i)*time.Minute))
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		total    int
		sweepErr error
	)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				n, serr := o.SweepStaleDelegationWaits(ctx, now, ttl, 3)
				if serr != nil {
					mu.Lock()
					if sweepErr == nil {
						sweepErr = serr
					}
					mu.Unlock()
					return
				}
				if n == 0 {
					return
				}
				mu.Lock()
				total += n
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if sweepErr != nil {
		t.Fatalf("concurrent sweep error: %v", sweepErr)
	}
	if total != burst {
		t.Fatalf("concurrent sweep deleted %d rows, want %d", total, burst)
	}
	if n, err := o.SweepStaleDelegationWaits(ctx, now, ttl, 10); err != nil || n != 0 {
		t.Fatalf("post-concurrent idempotent sweep = (%d, %v), want (0, nil)", n, err)
	}
	for _, k := range keep {
		if rec, err := e.runs.GetIdempotencyKey(ctx, k.family, k.key); err != nil || rec == nil {
			t.Fatalf("kept key %s/%s missing after concurrent sweep: rec=%+v err=%v", k.family, k.key, rec, err)
		}
	}
}
