package postgres

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// DefaultTapNonceTTL matches the approval tap replay protection window (15m).
const DefaultTapNonceTTL = 15 * time.Minute

// RollbackInspectOptions configures a read-only PostgreSQL rollback preflight
// inspection.
type RollbackInspectOptions struct {
	// Now provides the evaluation clock (defaults to time.Now().UTC()).
	Now func() time.Time
	// Since optionally overrides the Postgres-era cutoff timestamp (inclusive).
	// When zero, the latest verified qm_core.store_import_runs.completed_at
	// advanced by 1 microsecond is used, or all rows if no verified import run
	// exists.
	Since time.Time
	// LegacyPrefix, when non-empty, checks every Postgres-era task ID against
	// this exact case-sensitive legacy Beads database prefix.
	LegacyPrefix string
	// TapTTL overrides the tap nonce cooldown window when positive (defaults to
	// DefaultTapNonceTTL).
	TapTTL time.Duration
}

// RollbackInFlightRun identifies one non-terminal job or delegation in Postgres.
type RollbackInFlightRun struct {
	RunKind   string    `json:"run_kind"`
	ID        string    `json:"id"`
	State     string    `json:"state"`
	Verb      string    `json:"verb,omitempty"`
	TaskID    string    `json:"task_id,omitempty"`
	Target    string    `json:"target,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RollbackAutonomySnapshot is the read-only view of PostgreSQL autonomy state
// across qm_core.autonomy_config, qm_core.autonomy_leases, and
// qm_core.autonomy_breakers, with the encoded global scope "*" decoded back to
// the legacy empty-string key "".
type RollbackAutonomySnapshot struct {
	HasConfig     bool                             `json:"has_config"`
	HasSavedState bool                             `json:"has_saved_state"`
	Level         *int                             `json:"level,omitempty"`
	Stopped       bool                             `json:"stopped"`
	StoppedAt     *time.Time                       `json:"stopped_at,omitempty"`
	Leases        map[string]store.AutonomyLease   `json:"leases,omitempty"`
	Breakers      map[string]store.AutonomyBreaker `json:"breakers,omitempty"`
}

// RollbackSnapshot holds every PostgreSQL fact collected inside a single
// REPEATABLE READ READ ONLY transaction for fail-closed rollback preflight.
type RollbackSnapshot struct {
	InspectedAt          time.Time                `json:"inspected_at"`
	Role                 string                   `json:"role"`
	CanReadAuth          bool                     `json:"can_read_auth"`
	InstallationID       string                   `json:"installation_id,omitempty"`
	HistoryLineage       string                   `json:"history_lineage,omitempty"`
	SchemaEpoch          int64                    `json:"schema_epoch,omitempty"`
	ImportCompletedAt    *time.Time               `json:"import_completed_at,omitempty"`
	Cutoff               *time.Time               `json:"cutoff,omitempty"`
	CutoffSource         string                   `json:"cutoff_source"`
	InFlightRuns         []RollbackInFlightRun    `json:"inflight_runs,omitempty"`
	LastWriteAt          *time.Time               `json:"last_write_at,omitempty"`
	LastWriteSource      string                   `json:"last_write_source,omitempty"`
	TapTTLSeconds        int64                    `json:"tap_ttl_seconds"`
	ActiveTapNonceCount  int64                    `json:"active_tap_nonce_count"`
	ActiveTapNonceMaxExp *time.Time               `json:"active_tap_nonce_max_expires_at,omitempty"`
	ActiveTapWindowCount int64                    `json:"active_tap_window_count"`
	Autonomy             RollbackAutonomySnapshot `json:"autonomy"`
	EventLineage         string                   `json:"event_lineage,omitempty"`
	EventEpoch           string                   `json:"event_epoch,omitempty"`
	EventMaxSeq          int64                    `json:"event_max_seq"`
	EventFloorSeq        int64                    `json:"event_floor_seq"`
	PGEraTaskCount       int                      `json:"pg_era_task_count"`
	LegacyPrefix         string                   `json:"legacy_prefix,omitempty"`
	MismatchedPrefixIDs  []string                 `json:"mismatched_prefix_tasks,omitempty"`
}

type rollbackTimestampSource struct {
	Schema string
	Table  string
	Cols   []string
}

// rollbackCoreWriteTimestampSources enumerates every qm_core domain table and
// write-occurrence TIMESTAMPTZ column (excluding future deadlines/expirations
// and store metadata/barrier tables).
var rollbackCoreWriteTimestampSources = []rollbackTimestampSource{
	{Schema: "qm_core", Table: "tasks", Cols: []string{"created_at", "updated_at", "closed_at"}},
	{Schema: "qm_core", Table: "task_notes", Cols: []string{"created_at"}},
	{Schema: "qm_core", Table: "task_labels", Cols: []string{"created_at"}},
	{Schema: "qm_core", Table: "task_dependencies", Cols: []string{"created_at"}},
	{Schema: "qm_core", Table: "memories", Cols: []string{"created_at", "updated_at"}},
	{Schema: "qm_core", Table: "events", Cols: []string{"created_at"}},
	{Schema: "qm_core", Table: "event_log_meta", Cols: []string{"updated_at"}},
	{Schema: "qm_core", Table: "delegations", Cols: []string{"created_at", "updated_at", "finished_at"}},
	{Schema: "qm_core", Table: "delegation_events", Cols: []string{"at"}},
	{Schema: "qm_core", Table: "jobs", Cols: []string{"created_at", "updated_at", "finished_at"}},
	{Schema: "qm_core", Table: "job_events", Cols: []string{"created_at"}},
	{Schema: "qm_core", Table: "job_answer_claims", Cols: []string{"claimed_at"}},
	{Schema: "qm_core", Table: "task_holds", Cols: []string{"created_at"}},
	{Schema: "qm_core", Table: "idempotency_keys", Cols: []string{"created_at", "done_at"}},
	{Schema: "qm_core", Table: "outbox_messages", Cols: []string{"created_at", "delivered_at"}},
	{Schema: "qm_core", Table: "outbox_channel_cursors", Cols: []string{"updated_at"}},
	{Schema: "qm_core", Table: "outbox_ledger_entries", Cols: []string{"first_reported_at", "last_reported_at"}},
	{Schema: "qm_core", Table: "review_loops", Cols: []string{"updated_at", "escalated_at"}},
	{Schema: "qm_core", Table: "review_rounds", Cols: []string{"requested_at", "verdict_at", "routed_at"}},
	{Schema: "qm_core", Table: "verify_marks", Cols: []string{"full_at", "checked_at"}},
	{Schema: "qm_core", Table: "verify_repos", Cols: []string{"searched_at"}},
	{Schema: "qm_core", Table: "distill_proposals", Cols: []string{"first_seen", "last_seen", "approved_at", "applied_at", "dismissed_at"}},
	{Schema: "qm_core", Table: "distill_scan_state", Cols: []string{"last_scan_at"}},
	{Schema: "qm_core", Table: "friction_reports", Cols: []string{"at"}},
	{Schema: "qm_core", Table: "inbox_items", Cols: []string{"created_at", "archived_at"}},
	{Schema: "qm_core", Table: "desk_events", Cols: []string{"created_at", "archived_at"}},
	{Schema: "qm_core", Table: "desk_escalations", Cols: []string{"updated_at"}},
	{Schema: "qm_core", Table: "desk_cursors", Cols: []string{"updated_at"}},
	{Schema: "qm_core", Table: "ticker_meta", Cols: []string{"last_tick", "updated_at"}},
	{Schema: "qm_core", Table: "ticker_snapshots", Cols: []string{"updated_at"}},
	{Schema: "qm_core", Table: "autonomy_config", Cols: []string{"stopped_at", "updated_at"}},
	{Schema: "qm_core", Table: "autonomy_leases", Cols: []string{"updated_at"}},
	{Schema: "qm_core", Table: "autonomy_breakers", Cols: []string{"at"}},
	{Schema: "qm_core", Table: "journal_entries", Cols: []string{"at"}},
	{Schema: "qm_core", Table: "question_cards", Cols: []string{"created_at", "updated_at"}},
	{Schema: "qm_core", Table: "task_milestones", Cols: []string{"at"}},
	{Schema: "qm_core", Table: "worker_messages", Cols: []string{"created_at", "updated_at", "delivered_at"}},
	{Schema: "qm_core", Table: "worker_message_events", Cols: []string{"at"}},
	{Schema: "qm_core", Table: "signals", Cols: []string{"created_at"}},
	{Schema: "qm_core", Table: "resource_leases", Cols: []string{"updated_at"}},
	{Schema: "qm_core", Table: "resource_lease_events", Cols: []string{"at"}},
	{Schema: "qm_core", Table: "watches", Cols: []string{"created_at", "updated_at"}},
	{Schema: "qm_core", Table: "timers", Cols: []string{"created_at", "fired_at", "canceled_at"}},
	{Schema: "qm_core", Table: "schedule_runs", Cols: []string{"last_eval_at", "updated_at"}},
	{Schema: "qm_core", Table: "task_snoozes", Cols: []string{"created_at"}},
	{Schema: "qm_core", Table: "source_health", Cols: []string{"last_ok_at", "last_error_at", "updated_at"}},
	{Schema: "qm_core", Table: "execution_plans", Cols: []string{"created_at"}},
	{Schema: "qm_core", Table: "execution_plan_events", Cols: []string{"at"}},
	{Schema: "qm_core", Table: "workflows", Cols: []string{"created_at"}},
	{Schema: "qm_core", Table: "workflow_events", Cols: []string{"at"}},
	{Schema: "qm_core", Table: "councils", Cols: []string{"created_at", "updated_at"}},
	{Schema: "qm_core", Table: "tap_used_nonces", Cols: []string{"consumed_at"}},
	{Schema: "qm_core", Table: "notify_deliveries", Cols: []string{"updated_at"}},
	{Schema: "qm_core", Table: "desktop_notifications", Cols: []string{"updated_at"}},
	{Schema: "qm_core", Table: "inbox_runner_state", Cols: []string{"updated_at"}},
	{Schema: "qm_core", Table: "digest_state", Cols: []string{"at", "updated_at"}},
	{Schema: "qm_core", Table: "layer2_decisions", Cols: []string{"raised_at", "last_raised_at"}},
}

// rollbackAuthWriteTimestampSources enumerates qm_auth write-occurrence
// TIMESTAMPTZ columns, queried whenever the connected role has USAGE on qm_auth.
var rollbackAuthWriteTimestampSources = []rollbackTimestampSource{
	{Schema: "qm_auth", Table: "installations", Cols: []string{"last_time_high_water", "updated_at"}},
	{Schema: "qm_auth", Table: "commits", Cols: []string{"committed_at"}},
	{Schema: "qm_auth", Table: "task_authority", Cols: []string{"updated_at"}},
	{Schema: "qm_auth", Table: "decisions", Cols: []string{"created_at"}},
	{Schema: "qm_auth", Table: "receipts", Cols: []string{"accepted_at"}},
	{Schema: "qm_auth", Table: "targets", Cols: []string{"created_at", "updated_at", "finished_at"}},
	{Schema: "qm_auth", Table: "used_child_instances", Cols: []string{"claimed_at"}},
	{Schema: "qm_auth", Table: "obligations", Cols: []string{"created_at", "resolved_at", "human_reported_at"}},
	{Schema: "qm_auth", Table: "challenges", Cols: []string{"issued_at", "spent_at"}},
	{Schema: "qm_auth", Table: "submissions", Cols: []string{"created_at", "updated_at"}},
	{Schema: "qm_auth", Table: "deliveries", Cols: []string{"acked_at"}},
	{Schema: "qm_auth", Table: "cancellations", Cols: []string{"created_at"}},
	{Schema: "qm_auth", Table: "idempotency_keys", Cols: []string{"created_at", "done_at"}},
	{Schema: "qm_auth", Table: "close_proofs", Cols: []string{"created_at"}},
	{Schema: "qm_auth", Table: "verifier_verdicts", Cols: []string{"evaluated_at"}},
	{Schema: "qm_auth", Table: "audit_log", Cols: []string{"recorded_at"}},
	{Schema: "qm_auth", Table: "outbox", Cols: []string{"created_at", "acked_at"}},
}

var (
	rollbackCoreLastWriteSQL = buildLastWriteQuery(rollbackCoreWriteTimestampSources)
	rollbackAuthLastWriteSQL = buildLastWriteQuery(rollbackAuthWriteTimestampSources)
)

func buildLastWriteQuery(sources []rollbackTimestampSource) string {
	parts := make([]string, 0, len(sources))
	for _, s := range sources {
		fq := s.Schema + "." + s.Table
		if len(s.Cols) == 1 {
			c := s.Cols[0]
			parts = append(parts, fmt.Sprintf(
				"SELECT '%s' AS src, max(%s) AS max_ts FROM %s WHERE %s IS NOT NULL AND isfinite(%s) AND ($1::timestamptz IS NULL OR %s >= $1)",
				fq, c, fq, c, c, c,
			))
			continue
		}
		vals := make([]string, len(s.Cols))
		for i, c := range s.Cols {
			vals[i] = "(t." + c + ")"
		}
		parts = append(parts, fmt.Sprintf(
			"SELECT '%s' AS src, max(v.ts) AS max_ts FROM %s t CROSS JOIN LATERAL (VALUES %s) AS v(ts) WHERE v.ts IS NOT NULL AND isfinite(v.ts) AND ($1::timestamptz IS NULL OR v.ts >= $1)",
			fq, fq, strings.Join(vals, ", "),
		))
	}
	return "SELECT src, max_ts FROM (\n" + strings.Join(parts, "\nUNION ALL\n") + "\n) s WHERE max_ts IS NOT NULL ORDER BY max_ts DESC, src ASC LIMIT 1"
}

// ReadAutonomySnapshot reads PostgreSQL autonomy posture (config level, stop
// latch, leases, and circuit breakers) inside a single REPEATABLE READ READ ONLY
// transaction. It works for qm_app, qm_backup, qm_authority, and cluster admin
// roles, and fails closed for roles without SELECT on qm_core autonomy tables
// (such as qm_readonly or qm_worker).
func ReadAutonomySnapshot(ctx context.Context, db *DB) (RollbackAutonomySnapshot, error) {
	if err := ctx.Err(); err != nil {
		return RollbackAutonomySnapshot{}, err
	}
	if db == nil || db.Pool() == nil {
		return RollbackAutonomySnapshot{}, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	tx, err := db.Pool().BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return RollbackAutonomySnapshot{}, fmt.Errorf("%w: begin autonomy read tx: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	snap, err := readAutonomySnapshotTx(ctx, tx)
	if err != nil {
		return RollbackAutonomySnapshot{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return RollbackAutonomySnapshot{}, fmt.Errorf("close autonomy read tx: %w", err)
	}
	return snap, nil
}

func readAutonomySnapshotTx(ctx context.Context, tx pgx.Tx) (RollbackAutonomySnapshot, error) {
	var snap RollbackAutonomySnapshot

	var (
		level     *int
		stopped   bool
		stoppedAt *time.Time
		saved     bool
	)
	err := tx.QueryRow(ctx, `
		SELECT level, stopped, stopped_at, updated_at > '-infinity'::timestamptz
		FROM qm_core.autonomy_config
		WHERE id = 1`,
	).Scan(&level, &stopped, &stoppedAt, &saved)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return RollbackAutonomySnapshot{}, fmt.Errorf("read qm_core.autonomy_config: %w", err)
	}
	if err == nil {
		snap.HasConfig = true
		snap.HasSavedState = saved
		snap.Level = level
		snap.Stopped = stopped
		if stoppedAt != nil && !stoppedAt.IsZero() {
			t := opxScanTime(*stoppedAt)
			snap.StoppedAt = &t
		}
	}

	// Always read leases and breakers even when autonomy_config has no saved
	// row so active leases or tripped breakers can never hide behind an empty
	// config row.
	leaseRows, err := tx.Query(ctx, `
		SELECT scope, level, until_at, prev_level
		FROM qm_core.autonomy_leases
		ORDER BY scope ASC`)
	if err != nil {
		return RollbackAutonomySnapshot{}, fmt.Errorf("read qm_core.autonomy_leases: %w", err)
	}
	for leaseRows.Next() {
		var (
			scope string
			l     store.AutonomyLease
			until time.Time
		)
		if err := leaseRows.Scan(&scope, &l.Level, &until, &l.Prev); err != nil {
			leaseRows.Close()
			return RollbackAutonomySnapshot{}, fmt.Errorf("scan qm_core.autonomy_leases: %w", err)
		}
		l.Until = opxScanTime(until)
		if snap.Leases == nil {
			snap.Leases = map[string]store.AutonomyLease{}
		}
		snap.Leases[opxDecodeAutonomyScope(scope)] = l
	}
	leaseRows.Close()
	if err := leaseRows.Err(); err != nil {
		return RollbackAutonomySnapshot{}, fmt.Errorf("iterate qm_core.autonomy_leases: %w", err)
	}

	breakerRows, err := tx.Query(ctx, `
		SELECT scope, at, reason
		FROM qm_core.autonomy_breakers
		ORDER BY scope ASC`)
	if err != nil {
		return RollbackAutonomySnapshot{}, fmt.Errorf("read qm_core.autonomy_breakers: %w", err)
	}
	for breakerRows.Next() {
		var (
			scope string
			b     store.AutonomyBreaker
			at    time.Time
		)
		if err := breakerRows.Scan(&scope, &at, &b.Reason); err != nil {
			breakerRows.Close()
			return RollbackAutonomySnapshot{}, fmt.Errorf("scan qm_core.autonomy_breakers: %w", err)
		}
		b.At = opxScanTime(at)
		if snap.Breakers == nil {
			snap.Breakers = map[string]store.AutonomyBreaker{}
		}
		snap.Breakers[opxDecodeAutonomyScope(scope)] = b
	}
	breakerRows.Close()
	if err := breakerRows.Err(); err != nil {
		return RollbackAutonomySnapshot{}, fmt.Errorf("iterate qm_core.autonomy_breakers: %w", err)
	}

	return snap, nil
}

// InspectRollbackState collects every PostgreSQL rollback-preflight fact inside
// a single REPEATABLE READ READ ONLY transaction and never mutates the store.
func InspectRollbackState(ctx context.Context, db *DB, opts RollbackInspectOptions) (RollbackSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return RollbackSnapshot{}, err
	}
	if db == nil || db.Pool() == nil {
		return RollbackSnapshot{}, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC().Truncate(time.Microsecond)
	tapTTL := opts.TapTTL
	if tapTTL <= 0 {
		tapTTL = DefaultTapNonceTTL
	}
	legacyPrefix := strings.TrimRight(strings.TrimSpace(opts.LegacyPrefix), "-")

	tx, err := db.Pool().BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return RollbackSnapshot{}, fmt.Errorf("%w: begin rollback-check tx: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	snap := RollbackSnapshot{
		InspectedAt:   now,
		TapTTLSeconds: int64(tapTTL / time.Second),
		LegacyPrefix:  legacyPrefix,
	}

	if err := tx.QueryRow(ctx, `
		SELECT current_user,
		       EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_auth')
		         AND has_schema_privilege(current_user, 'qm_auth', 'USAGE')
	`).Scan(&snap.Role, &snap.CanReadAuth); err != nil {
		return RollbackSnapshot{}, fmt.Errorf("inspect rollback session role: %w", err)
	}

	// Store identity (optional when inspecting a migrated cluster before import).
	var instID, lineage string
	var epoch int64
	if err := tx.QueryRow(ctx, `
		SELECT installation_id, history_lineage, schema_epoch
		FROM qm_core.store_identity WHERE id = 1`,
	).Scan(&instID, &lineage, &epoch); err == nil {
		snap.InstallationID = instID
		snap.HistoryLineage = lineage
		snap.SchemaEpoch = epoch
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return RollbackSnapshot{}, fmt.Errorf("read qm_core.store_identity: %w", err)
	}

	// Determine Postgres-era cutoff matching export-legacy semantics.
	var cutoff *time.Time
	if !opts.Since.IsZero() {
		t := opts.Since.UTC().Truncate(time.Microsecond)
		cutoff = &t
		snap.Cutoff = &t
		snap.CutoffSource = "flag"
	} else {
		var completedAt *time.Time
		err := tx.QueryRow(ctx, `
			SELECT completed_at FROM qm_core.store_import_runs
			WHERE verified AND completed_at IS NOT NULL
			ORDER BY id DESC LIMIT 1`,
		).Scan(&completedAt)
		if err == nil && completedAt != nil && !completedAt.IsZero() {
			t := opxScanTime(*completedAt)
			after := t.Add(time.Microsecond)
			cutoff = &after
			snap.ImportCompletedAt = &t
			snap.Cutoff = &after
			snap.CutoffSource = "latest_import_run"
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return RollbackSnapshot{}, fmt.Errorf("query latest store_import_runs: %w", err)
		} else {
			snap.CutoffSource = "all"
		}
	}

	// 1. In-flight jobs and delegations (fail closed on any non-terminal row or
	// non-terminal state).
	runRows, err := tx.Query(ctx, `
		SELECT 'delegation'::text AS run_kind, id, state, ''::text AS verb,
		       COALESCE(task_id, ''), ''::text AS target, created_at, updated_at
		FROM qm_core.delegations
		WHERE NOT terminal OR state NOT IN ('done', 'blocked', 'needs_tj')
		UNION ALL
		SELECT 'job'::text AS run_kind, id, state, verb,
		       COALESCE(task_id, ''), target, created_at, updated_at
		FROM qm_core.jobs
		WHERE NOT terminal OR state NOT IN ('done', 'blocked', 'needs_tj')
		ORDER BY 1 ASC, 2 ASC`)
	if err != nil {
		return RollbackSnapshot{}, fmt.Errorf("query in-flight jobs/delegations: %w", err)
	}
	for runRows.Next() {
		var r RollbackInFlightRun
		if err := runRows.Scan(&r.RunKind, &r.ID, &r.State, &r.Verb, &r.TaskID, &r.Target, &r.CreatedAt, &r.UpdatedAt); err != nil {
			runRows.Close()
			return RollbackSnapshot{}, fmt.Errorf("scan in-flight run: %w", err)
		}
		r.CreatedAt = opxScanTime(r.CreatedAt)
		r.UpdatedAt = opxScanTime(r.UpdatedAt)
		snap.InFlightRuns = append(snap.InFlightRuns, r)
	}
	runRows.Close()
	if err := runRows.Err(); err != nil {
		return RollbackSnapshot{}, fmt.Errorf("iterate in-flight runs: %w", err)
	}

	// 2. Last Postgres-era write timestamp across qm_core (and qm_auth when
	// readable), plus unexpired PG-era tap nonces and active restore tap windows.
	if err := queryLastWriteTx(ctx, tx, cutoff, snap.CanReadAuth, &snap); err != nil {
		return RollbackSnapshot{}, err
	}

	var activeNonces int64
	var maxNonceExp *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT count(*), max(expires_at)
		FROM qm_core.tap_used_nonces
		WHERE ($1::timestamptz IS NULL OR consumed_at >= $1)
		  AND expires_at >= $2`,
		cutoff, now,
	).Scan(&activeNonces, &maxNonceExp); err != nil {
		return RollbackSnapshot{}, fmt.Errorf("query qm_core.tap_used_nonces: %w", err)
	}
	snap.ActiveTapNonceCount = activeNonces
	if maxNonceExp != nil && !maxNonceExp.IsZero() {
		t := opxScanTime(*maxNonceExp)
		snap.ActiveTapNonceMaxExp = &t
	}

	var hasTapWindows bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('qm_core.tap_nonce_windows') IS NOT NULL`).Scan(&hasTapWindows); err != nil {
		return RollbackSnapshot{}, fmt.Errorf("check qm_core.tap_nonce_windows presence: %w", err)
	}
	if hasTapWindows {
		if err := tx.QueryRow(ctx, `
			SELECT count(*)
			FROM qm_core.tap_nonce_windows
			WHERE window_end IS NULL OR (window_end + token_ttl) >= $1`,
			now,
		).Scan(&snap.ActiveTapWindowCount); err != nil {
			return RollbackSnapshot{}, fmt.Errorf("query qm_core.tap_nonce_windows: %w", err)
		}
	}

	// 3. Read-only autonomy snapshot (autonomy_config, autonomy_leases,
	// autonomy_breakers).
	autoSnap, err := readAutonomySnapshotTx(ctx, tx)
	if err != nil {
		return RollbackSnapshot{}, err
	}
	snap.Autonomy = autoSnap

	// 4. Sequenced event log bounds.
	evSnap, err := pgevReadBounds(ctx, tx)
	if err != nil {
		return RollbackSnapshot{}, fmt.Errorf("read event log bounds: %w", err)
	}
	snap.EventLineage = evSnap.meta.lineage
	snap.EventEpoch = evSnap.meta.epoch
	snap.EventMaxSeq = evSnap.latestSeq
	snap.EventFloorSeq = evSnap.floorSeq

	// 5. PG-era tasks and anchored legacy prefix check.
	taskRows, err := tx.Query(ctx, `
		SELECT id
		FROM qm_core.tasks
		WHERE ($1::timestamptz IS NULL OR created_at >= $1)
		ORDER BY id ASC`, cutoff)
	if err != nil {
		return RollbackSnapshot{}, fmt.Errorf("query postgres-era task ids: %w", err)
	}
	for taskRows.Next() {
		var id string
		if err := taskRows.Scan(&id); err != nil {
			taskRows.Close()
			return RollbackSnapshot{}, fmt.Errorf("scan task id: %w", err)
		}
		snap.PGEraTaskCount++
		if legacyPrefix != "" && !TaskIDMatchesLegacyPrefix(id, legacyPrefix) {
			snap.MismatchedPrefixIDs = append(snap.MismatchedPrefixIDs, id)
		}
	}
	taskRows.Close()
	if err := taskRows.Err(); err != nil {
		return RollbackSnapshot{}, fmt.Errorf("iterate postgres-era task ids: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return RollbackSnapshot{}, fmt.Errorf("close rollback-check tx: %w", err)
	}
	return snap, nil
}

func queryLastWriteTx(ctx context.Context, tx pgx.Tx, cutoff *time.Time, canReadAuth bool, snap *RollbackSnapshot) error {
	var (
		bestTS  *time.Time
		bestSrc string
	)
	updateBest := func(src string, ts time.Time) {
		u := opxScanTime(ts)
		if bestTS == nil || u.After(*bestTS) || (u.Equal(*bestTS) && src < bestSrc) {
			t := u
			bestTS = &t
			bestSrc = src
		}
	}

	var coreSrc string
	var coreTS time.Time
	err := tx.QueryRow(ctx, rollbackCoreLastWriteSQL, cutoff).Scan(&coreSrc, &coreTS)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("query latest qm_core write timestamp: %w", err)
	}
	if err == nil {
		updateBest(coreSrc, coreTS)
	}

	if canReadAuth {
		var authSrc string
		var authTS time.Time
		err = tx.QueryRow(ctx, rollbackAuthLastWriteSQL, cutoff).Scan(&authSrc, &authTS)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("query latest qm_auth write timestamp: %w", err)
		}
		if err == nil {
			updateBest(authSrc, authTS)
		}
	}

	snap.LastWriteAt = bestTS
	snap.LastWriteSource = bestSrc
	return nil
}

// TaskIDMatchesLegacyPrefix reports whether id's root segment (before any
// dotted child suffix) matches ^<legacyPrefix>-[0-9a-z]+$ with exact
// case-sensitive prefix matching and numeric-only dotted child segments.
//
// Anchoring the entire root rejects hyphenated non-legacy prefixes such as
// <legacy>-sub-abc12 while accepting hyphenated legacy prefixes (e.g.,
// my-proj-abc12 and my-proj-abc12.1 for legacyPrefix "my-proj").
func TaskIDMatchesLegacyPrefix(id, legacyPrefix string) bool {
	legacyPrefix = strings.TrimRight(strings.TrimSpace(legacyPrefix), "-")
	if legacyPrefix == "" || id == "" {
		return false
	}
	root := id
	if dot := strings.IndexByte(id, '.'); dot >= 0 {
		root = id[:dot]
		rest := id[dot+1:]
		if rest == "" {
			return false
		}
		for _, seg := range strings.Split(rest, ".") {
			if seg == "" {
				return false
			}
			for i := 0; i < len(seg); i++ {
				if seg[i] < '0' || seg[i] > '9' {
					return false
				}
			}
		}
	}
	short, ok := strings.CutPrefix(root, legacyPrefix+"-")
	if !ok || short == "" {
		return false
	}
	for i := 0; i < len(short); i++ {
		c := short[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z')) {
			return false
		}
	}
	return true
}

// DiffAutonomySnapshots returns deterministic human-readable differences between
// PostgreSQL and legacy autonomy posture across stop flag, global level,
// leases, and circuit breakers. An empty slice indicates exact parity.
func DiffAutonomySnapshots(pg, legacy RollbackAutonomySnapshot) []string {
	var diffs []string
	if pg.Stopped != legacy.Stopped {
		diffs = append(diffs, fmt.Sprintf("stopped: postgres=%v legacy=%v", pg.Stopped, legacy.Stopped))
	}
	if !rollbackPtrIntEqual(pg.Level, legacy.Level) {
		diffs = append(diffs, fmt.Sprintf("level: postgres=%s legacy=%s",
			rollbackFormatPtrInt(pg.Level), rollbackFormatPtrInt(legacy.Level)))
	}

	leaseScopes := rollbackUnionKeys(pg.Leases, legacy.Leases)
	for _, scope := range leaseScopes {
		pl, inPG := pg.Leases[scope]
		ll, inLeg := legacy.Leases[scope]
		label := rollbackScopeLabel(scope)
		switch {
		case inPG && !inLeg:
			diffs = append(diffs, fmt.Sprintf("lease %s: present in postgres (level=%d until=%s prev=%s) but missing in legacy",
				label, pl.Level, rollbackNormTime(pl.Until).Format(time.RFC3339), rollbackFormatPtrInt(pl.Prev)))
		case !inPG && inLeg:
			diffs = append(diffs, fmt.Sprintf("lease %s: present in legacy (level=%d until=%s prev=%s) but missing in postgres",
				label, ll.Level, rollbackNormTime(ll.Until).Format(time.RFC3339), rollbackFormatPtrInt(ll.Prev)))
		case pl.Level != ll.Level ||
			!rollbackNormTime(pl.Until).Equal(rollbackNormTime(ll.Until)) ||
			!rollbackPtrIntEqual(pl.Prev, ll.Prev):
			diffs = append(diffs, fmt.Sprintf("lease %s: postgres=(level=%d until=%s prev=%s) != legacy=(level=%d until=%s prev=%s)",
				label,
				pl.Level, rollbackNormTime(pl.Until).Format(time.RFC3339), rollbackFormatPtrInt(pl.Prev),
				ll.Level, rollbackNormTime(ll.Until).Format(time.RFC3339), rollbackFormatPtrInt(ll.Prev)))
		}
	}

	breakerScopes := rollbackUnionKeys(pg.Breakers, legacy.Breakers)
	for _, scope := range breakerScopes {
		pb, inPG := pg.Breakers[scope]
		lb, inLeg := legacy.Breakers[scope]
		label := rollbackScopeLabel(scope)
		switch {
		case inPG && !inLeg:
			diffs = append(diffs, fmt.Sprintf("breaker %s: present in postgres (at=%s reason=%q) but missing in legacy",
				label, rollbackNormTime(pb.At).Format(time.RFC3339), pb.Reason))
		case !inPG && inLeg:
			diffs = append(diffs, fmt.Sprintf("breaker %s: present in legacy (at=%s reason=%q) but missing in postgres",
				label, rollbackNormTime(lb.At).Format(time.RFC3339), lb.Reason))
		case !rollbackNormTime(pb.At).Equal(rollbackNormTime(lb.At)) || pb.Reason != lb.Reason:
			diffs = append(diffs, fmt.Sprintf("breaker %s: postgres=(at=%s reason=%q) != legacy=(at=%s reason=%q)",
				label,
				rollbackNormTime(pb.At).Format(time.RFC3339), pb.Reason,
				rollbackNormTime(lb.At).Format(time.RFC3339), lb.Reason))
		}
	}

	return diffs
}

func rollbackPtrIntEqual(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func rollbackFormatPtrInt(v *int) string {
	if v == nil {
		return "unset"
	}
	return fmt.Sprintf("%d", *v)
}

func rollbackScopeLabel(scope string) string {
	if scope == "" {
		return "<global>"
	}
	return scope
}

func rollbackNormTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Truncate(time.Microsecond)
}

func rollbackUnionKeys[V any](a, b map[string]V) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		seen[k] = struct{}{}
	}
	for k := range b {
		seen[k] = struct{}{}
	}
	return slices.Sorted(maps.Keys(seen))
}
