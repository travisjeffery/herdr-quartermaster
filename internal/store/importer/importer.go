package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

const authUnclaimedChildPrefix = "~unclaimed:"

// Import executes the verified one-shot legacy Dolt/Beads + state-dir import
// into PostgreSQL (or --dry-run rollback staging, or --verify-only read-only
// 3-tier parity certification).
func Import(ctx context.Context, db *postgres.DB, opts Options) (ImportReport, error) {
	if db == nil || db.Pool() == nil {
		return ImportReport{}, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	if opts.DryRun && opts.VerifyOnly {
		return ImportReport{}, fmt.Errorf("%w: --dry-run and --verify-only are mutually exclusive", store.ErrInvalidInput)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	startedAt := normTime(nowFn())

	mode := "import"
	if opts.DryRun {
		mode = "dry-run"
	} else if opts.VerifyOnly {
		mode = "verify-only"
	}

	rep := ImportReport{
		Mode:         mode,
		TableCounts:  map[string]int{},
		ParityHashes: map[string]string{},
		StartedAt:    startedAt,
	}

	// 1. D9 key hygiene preflight (must hold in every mode).
	hygiene, err := VerifyKeyHygiene(opts, db.Durability().DataDirectory)
	rep.KeyHygiene = hygiene
	if err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}

	// 2. Quiescence check (live writers must be stopped unless --from-snapshot or --verify-only).
	if !opts.FromSnapshot && !opts.VerifyOnly {
		if err := CheckQuiescence(opts.FromState); err != nil {
			rep.CompletedAt = normTime(nowFn())
			return rep, err
		}
	}

	// Resolve BeadsReader.
	beadsReader := opts.BeadsReader
	if beadsReader == nil && strings.TrimSpace(opts.FromBeads) != "" {
		beadsReader = NewBDBeadsReader(opts.FromBeads)
	}

	// 3. Pre-read fingerprints.
	var preBeadsFP BeadsFingerprint
	if beadsReader != nil {
		preBeadsFP, err = beadsReader.Fingerprint(ctx)
		if err != nil {
			rep.CompletedAt = normTime(nowFn())
			return rep, fmt.Errorf("pre-read beads fingerprint: %w", err)
		}
	} else {
		preBeadsFP, err = CaptureBeadsDirFingerprint(opts.FromBeads, "", "")
		if err != nil {
			rep.CompletedAt = normTime(nowFn())
			return rep, fmt.Errorf("pre-read beads fingerprint: %w", err)
		}
	}
	preStateFP, err := CaptureStateFingerprint(opts.FromState)
	if err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, fmt.Errorf("pre-read state fingerprint: %w", err)
	}
	rep.BeadsFingerprint = preBeadsFP
	rep.StateFingerprint = preStateFP

	// 4. Read legacy Dolt/Beads and state-dir data (strictly read-only).
	var beadsData BeadsData
	if beadsReader != nil {
		beadsData, err = beadsReader.Read(ctx)
		if err != nil {
			rep.CompletedAt = normTime(nowFn())
			return rep, fmt.Errorf("read legacy beads: %w", err)
		}
	}
	stateData, err := ReadStateDir(opts.FromState)
	if err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, fmt.Errorf("read legacy state dir: %w", err)
	}

	// 5. Post-read fingerprint check (abort immediately if mutated during read).
	if err := checkSourceUnchanged(ctx, beadsReader, opts, preBeadsFP, preStateFP); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}

	// 6. Build deterministic normalized import plan.
	// In --verify-only mode without an explicit clock override, align the plan
	// normalization timestamp with the latest verified import run's started_at so
	// legacy closed beads normalized during import produce identical state roots.
	planNow := startedAt
	if opts.VerifyOnly && opts.Now == nil {
		var prevStarted time.Time
		if qerr := db.Pool().QueryRow(ctx, `
			SELECT started_at FROM qm_core.store_import_runs
			WHERE verified ORDER BY id DESC LIMIT 1`).Scan(&prevStarted); qerr == nil && !prevStarted.IsZero() {
			planNow = normTime(prevStarted)
		}
	}
	plan, err := buildImportPlan(beadsData, stateData, opts, planNow)
	if err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}
	rep.SourceBackend = plan.SourceBackend
	rep.InstallationID = plan.InstallationID
	rep.HistoryLineage = plan.HistoryLineage
	rep.TableCounts = maps.Clone(plan.TableCounts)
	rep.ParityHashes = maps.Clone(plan.ParityHashes)
	rep.ReadyTaskCount = len(plan.ReadyIDs)
	rep.StateRootSource = plan.StateRoot
	rep.CommitChainCount = len(plan.AuthCommits)
	rep.NormalizedLegacyClosed = slices.Clone(plan.NormalizedLegacyClosed)
	rep.SynthesizedAuthTasks = slices.Clone(plan.SynthesizedAuthTasks)
	rep.DedupedReviewRounds = slices.Clone(plan.DedupedRounds)
	rep.DanglingReferences = slices.Clone(plan.Dangling)

	// 7. --verify-only mode: read-only 3-tier certification against committed DB.
	if opts.VerifyOnly {
		tx, err := db.Pool().BeginTx(ctx, pgx.TxOptions{
			IsoLevel:   pgx.RepeatableRead,
			AccessMode: pgx.ReadOnly,
		})
		if err != nil {
			rep.CompletedAt = normTime(nowFn())
			return rep, fmt.Errorf("%w: begin verify tx: %v", store.ErrUnavailable, err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()

		verr := verifyPlanInTx(ctx, tx, plan, &rep)
		rep.CompletedAt = normTime(nowFn())
		if verr != nil {
			return rep, verr
		}
		rep.OK = true
		return rep, nil
	}

	// 8. Atomic single-transaction import (or rollback staging for --dry-run).
	tx, err := db.Pool().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, fmt.Errorf("%w: begin import tx: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	// Ensure schema exists (in --dry-run on a freshly initialized cluster, stage
	// roles and embedded migrations inside the rolled-back transaction so dry-run
	// leaves zero writes on disk).
	if err := ensureSchemaInTx(ctx, tx, opts.DryRun); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}

	// Fail closed if target store already contains data.
	if err := checkTargetEmptyTx(ctx, tx); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}

	// Defer DEFERRABLE INITIALLY IMMEDIATE FKs (qm_auth.close_proofs -> qm_core.tasks)
	// so closed tasks pass guard_task_lifecycle() with their proof already staged.
	if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, fmt.Errorf("defer constraints: %w", err)
	}

	// 8a. Write tasks, close proofs, notes, labels, dependencies, and WaitAuthority
	// tables under SET LOCAL ROLE qm_authority so guard_task_lifecycle() and FORCE RLS
	// are enforced natively (never bypassed).
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE qm_authority`); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, fmt.Errorf("set local role qm_authority: %w", err)
	}
	if err := writeTasksAndAuthorityTx(ctx, tx, plan); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}

	// 8b. Write store_identity (bumping schema_epoch), memories, events (+ setval
	// and rotated event_log_meta.epoch), and all operational tables under qm_owner.
	if _, err := tx.Exec(ctx, `RESET ROLE`); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, fmt.Errorf("reset role before qm_owner: %w", err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE qm_owner`); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, fmt.Errorf("set local role qm_owner: %w", err)
	}
	schemaEpoch, instID, lineage, err := bumpStoreIdentityTx(ctx, tx, plan)
	if err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}
	rep.SchemaEpoch = schemaEpoch
	rep.InstallationID = instID
	rep.HistoryLineage = lineage

	if err := writeMemoriesTx(ctx, tx, plan); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}
	eventEpoch, err := writeEventsTx(ctx, tx, plan, schemaEpoch, lineage)
	if err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}
	rep.EventLogEpoch = eventEpoch

	if err := writeOperationalTx(ctx, tx, plan); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}

	// 8c. Validate every deferred FK constraint before verification and commit.
	if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, fmt.Errorf("validate deferred constraints: %w", err)
	}

	// 8d. Run mandatory 3-tier parity certification inside the transaction so any
	// mismatch rolls back cleanly with zero partial writes.
	if _, err := tx.Exec(ctx, `RESET ROLE`); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, fmt.Errorf("reset role for verification: %w", err)
	}
	if err := verifyPlanInTx(ctx, tx, plan, &rep); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}

	// 8e. Optional test hook + final source fingerprint check right before commit.
	if opts.BeforeCommitHook != nil {
		if err := opts.BeforeCommitHook(ctx); err != nil {
			rep.CompletedAt = normTime(nowFn())
			return rep, fmt.Errorf("before-commit hook: %w", err)
		}
	}
	if err := checkSourceUnchanged(ctx, beadsReader, opts, preBeadsFP, preStateFP); err != nil {
		rep.CompletedAt = normTime(nowFn())
		return rep, err
	}

	// 8f. Record verified import run metadata in qm_core.store_import_runs.
	completedAt := normTime(nowFn())
	rep.CompletedAt = completedAt
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE qm_owner`); err != nil {
		return rep, fmt.Errorf("set local role qm_owner for import ledger: %w", err)
	}
	if err := recordImportRunTx(ctx, tx, rep); err != nil {
		return rep, err
	}

	// 9. Roll back on --dry-run, or commit on real import.
	if opts.DryRun {
		if err := tx.Rollback(ctx); err != nil {
			return rep, fmt.Errorf("rollback dry-run tx: %w", err)
		}
		rep.Committed = false
		rep.OK = true
		return rep, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return rep, fmt.Errorf("%w: commit import tx: %v", store.ErrUnavailable, err)
	}
	rep.Committed = true
	rep.OK = true
	return rep, nil
}

func checkSourceUnchanged(ctx context.Context, beadsReader BeadsReader, opts Options, preBeads BeadsFingerprint, preState StateFingerprint) error {
	var curBeads BeadsFingerprint
	var err error
	if beadsReader != nil {
		curBeads, err = beadsReader.Fingerprint(ctx)
	} else {
		curBeads, err = CaptureBeadsDirFingerprint(opts.FromBeads, "", "")
	}
	if err != nil {
		return fmt.Errorf("re-check beads fingerprint: %w", err)
	}
	if curBeads.Digest != preBeads.Digest {
		return fmt.Errorf("%w: beads source changed (%s -> %s)", ErrSourceMutated, preBeads.Digest[:12], curBeads.Digest[:12])
	}
	curState, err := CaptureStateFingerprint(opts.FromState)
	if err != nil {
		return fmt.Errorf("re-check state fingerprint: %w", err)
	}
	if curState.Digest != preState.Digest {
		return fmt.Errorf("%w: state dir changed (%s -> %s)", ErrSourceMutated, preState.Digest[:12], curState.Digest[:12])
	}
	return nil
}

func ensureSchemaInTx(ctx context.Context, tx pgx.Tx, dryRun bool) error {
	var hasTasks bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('qm_core.tasks') IS NOT NULL`).Scan(&hasTasks); err != nil {
		return fmt.Errorf("check schema presence: %w", err)
	}
	if hasTasks {
		return nil
	}
	if !dryRun {
		return fmt.Errorf("%w: qm_core.tasks does not exist; run migrations before importing", store.ErrUnavailable)
	}
	// Stage roles, schemas, and embedded migrations inside the rolled-back dry-run tx.
	const dryRunBootstrapSQL = `
DO $$
BEGIN
	IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_owner') THEN
		CREATE ROLE qm_owner NOLOGIN;
	END IF;
	IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_authority') THEN
		CREATE ROLE qm_authority LOGIN;
	END IF;
	IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_app') THEN
		CREATE ROLE qm_app LOGIN;
	END IF;
	IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_worker') THEN
		CREATE ROLE qm_worker LOGIN;
	END IF;
	IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_backup') THEN
		CREATE ROLE qm_backup LOGIN BYPASSRLS;
	END IF;
	IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_readonly') THEN
		CREATE ROLE qm_readonly LOGIN;
	END IF;
END
$$;
CREATE SCHEMA IF NOT EXISTS qm_core AUTHORIZATION qm_owner;
CREATE SCHEMA IF NOT EXISTS qm_auth AUTHORIZATION qm_owner;
CREATE SCHEMA IF NOT EXISTS qm_views AUTHORIZATION qm_owner;
`
	if _, err := tx.Exec(ctx, dryRunBootstrapSQL); err != nil {
		return fmt.Errorf("dry-run stage roles/schemas: %w", err)
	}
	migrations, err := postgres.LoadMigrations()
	if err != nil {
		return fmt.Errorf("dry-run load migrations: %w", err)
	}
	for _, m := range migrations {
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE qm_owner`); err != nil {
			return fmt.Errorf("dry-run set role qm_owner for %s: %w", m.Name, err)
		}
		if _, err := tx.Exec(ctx, m.SQL); err != nil {
			return fmt.Errorf("dry-run apply migration %s: %w", m.Name, err)
		}
		if _, err := tx.Exec(ctx, `RESET ROLE`); err != nil {
			return fmt.Errorf("dry-run reset role after %s: %w", m.Name, err)
		}
	}
	return nil
}

func checkTargetEmptyTx(ctx context.Context, tx pgx.Tx) error {
	checks := []struct {
		label string
		sql   string
	}{
		{"qm_core.tasks", `SELECT EXISTS (SELECT 1 FROM qm_core.tasks)`},
		{"qm_core.events", `SELECT EXISTS (SELECT 1 FROM qm_core.events)`},
		{"qm_core.event_log_meta", `SELECT EXISTS (SELECT 1 FROM qm_core.event_log_meta)`},
		{"qm_core.memories", `SELECT EXISTS (SELECT 1 FROM qm_core.memories)`},
		{"qm_core.delegations", `SELECT EXISTS (SELECT 1 FROM qm_core.delegations)`},
		{"qm_core.jobs", `SELECT EXISTS (SELECT 1 FROM qm_core.jobs)`},
		{"qm_core.idempotency_keys", `SELECT EXISTS (SELECT 1 FROM qm_core.idempotency_keys)`},
		{"qm_core.outbox_messages", `SELECT EXISTS (SELECT 1 FROM qm_core.outbox_messages)`},
		{"qm_core.outbox_channel_cursors", `SELECT EXISTS (SELECT 1 FROM qm_core.outbox_channel_cursors)`},
		{"qm_core.outbox_ledger_entries", `SELECT EXISTS (SELECT 1 FROM qm_core.outbox_ledger_entries)`},
		{"qm_core.verify_repos", `SELECT EXISTS (SELECT 1 FROM qm_core.verify_repos)`},
		{"qm_core.distill_proposals", `SELECT EXISTS (SELECT 1 FROM qm_core.distill_proposals)`},
		{"qm_core.distill_scan_state", `SELECT EXISTS (SELECT 1 FROM qm_core.distill_scan_state)`},
		{"qm_core.friction_reports", `SELECT EXISTS (SELECT 1 FROM qm_core.friction_reports)`},
		{"qm_core.inbox_items", `SELECT EXISTS (SELECT 1 FROM qm_core.inbox_items)`},
		{"qm_core.desk_events", `SELECT EXISTS (SELECT 1 FROM qm_core.desk_events)`},
		{"qm_core.desk_escalations", `SELECT EXISTS (SELECT 1 FROM qm_core.desk_escalations)`},
		{"qm_core.desk_cursors", `SELECT EXISTS (SELECT 1 FROM qm_core.desk_cursors)`},
		{"qm_core.ticker_meta", `SELECT EXISTS (SELECT 1 FROM qm_core.ticker_meta)`},
		{"qm_core.ticker_snapshots", `SELECT EXISTS (SELECT 1 FROM qm_core.ticker_snapshots)`},
		{"qm_core.autonomy_config", `SELECT EXISTS (SELECT 1 FROM qm_core.autonomy_config)`},
		{"qm_core.autonomy_leases", `SELECT EXISTS (SELECT 1 FROM qm_core.autonomy_leases)`},
		{"qm_core.autonomy_breakers", `SELECT EXISTS (SELECT 1 FROM qm_core.autonomy_breakers)`},
		{"qm_core.journal_entries", `SELECT EXISTS (SELECT 1 FROM qm_core.journal_entries)`},
		{"qm_core.worker_messages", `SELECT EXISTS (SELECT 1 FROM qm_core.worker_messages)`},
		{"qm_core.resource_leases", `SELECT EXISTS (SELECT 1 FROM qm_core.resource_leases)`},
		{"qm_core.watches", `SELECT EXISTS (SELECT 1 FROM qm_core.watches)`},
		{"qm_core.timers", `SELECT EXISTS (SELECT 1 FROM qm_core.timers)`},
		{"qm_core.schedule_runs", `SELECT EXISTS (SELECT 1 FROM qm_core.schedule_runs)`},
		{"qm_core.source_health", `SELECT EXISTS (SELECT 1 FROM qm_core.source_health)`},
		{"qm_core.execution_plans", `SELECT EXISTS (SELECT 1 FROM qm_core.execution_plans)`},
		{"qm_core.workflows", `SELECT EXISTS (SELECT 1 FROM qm_core.workflows)`},
		{"qm_core.councils", `SELECT EXISTS (SELECT 1 FROM qm_core.councils)`},
		{"qm_core.tap_used_nonces", `SELECT EXISTS (SELECT 1 FROM qm_core.tap_used_nonces)`},
		{"qm_core.notify_deliveries", `SELECT EXISTS (SELECT 1 FROM qm_core.notify_deliveries)`},
		{"qm_core.desktop_notifications", `SELECT EXISTS (SELECT 1 FROM qm_core.desktop_notifications)`},
		{"qm_core.inbox_runner_state", `SELECT EXISTS (SELECT 1 FROM qm_core.inbox_runner_state)`},
		{"qm_core.digest_state", `SELECT EXISTS (SELECT 1 FROM qm_core.digest_state)`},
		{"qm_core.layer2_decisions", `SELECT EXISTS (SELECT 1 FROM qm_core.layer2_decisions)`},
		{"qm_auth.installations", `SELECT EXISTS (SELECT 1 FROM qm_auth.installations)`},
		{"qm_auth.commits", `SELECT EXISTS (SELECT 1 FROM qm_auth.commits)`},
		{"qm_auth.close_proofs", `SELECT EXISTS (SELECT 1 FROM qm_auth.close_proofs)`},
		{"qm_core.store_import_runs", `SELECT EXISTS (SELECT 1 FROM qm_core.store_import_runs WHERE verified)`},
	}
	var nonEmpty []string
	for _, c := range checks {
		var hasRows bool
		if err := tx.QueryRow(ctx, c.sql).Scan(&hasRows); err != nil {
			return fmt.Errorf("check empty %s: %w", c.label, err)
		}
		if hasRows {
			nonEmpty = append(nonEmpty, c.label)
		}
	}
	if len(nonEmpty) > 0 {
		return fmt.Errorf("%w (%s); use --verify-only to verify an already-imported store", ErrTargetNotEmpty, strings.Join(nonEmpty, ", "))
	}
	return nil
}

// ---------------------------------------------------------------------------
// Phase 8a: qm_authority writes (tasks, notes, labels, deps, qm_auth.*)
// ---------------------------------------------------------------------------

func writeTasksAndAuthorityTx(ctx context.Context, tx pgx.Tx, p *importPlan) error {
	// Insert all close_proofs first (FK to qm_core.tasks is DEFERRABLE).
	for _, cp := range p.AuthProofs {
		pos, err := checkedU64(cp.CommitPos, "commit_pos")
		if err != nil {
			return err
		}
		term, err := checkedU64(cp.FenceTerm, "fence_term")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.close_proofs
				(task_id, task_incarnation, close_mode, eval_state, commit_pos, fence_term,
				 criteria_rev, criteria_digest, verifier_status, proof_json)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			cp.TaskID, cp.Incarnation, cp.CloseMode, cp.EvalState, pos, term,
			cp.CriteriaRev, cp.CriteriaDigest, cp.VerifierStatus, cp.ProofJSON); err != nil {
			return fmt.Errorf("insert close_proof for %s: %w", cp.TaskID, err)
		}
	}

	// Insert tasks verbatim in parent-before-child order (passes guard_task_lifecycle).
	for _, pt := range p.Tasks {
		t := pt.Task
		var closedAt any
		if t.Status == store.StatusClosed && !t.ClosedAt.IsZero() {
			closedAt = t.ClosedAt
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.tasks (
				id, title, description, design, acceptance_criteria, status, priority,
				issue_type, bead_kind, assignee, parent_id, incarnation, wait_gen,
				criteria_rev, criteria_digest, deliverable_digest, evidence_bundle_digest,
				verifier_context_digest, defer_until, pinned, ephemeral, is_template,
				close_admissions, exempt_admissions, last_close_eval_state, close_reason,
				closed_at, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7,
				$8, $9, $10, $11, $12, $13,
				$14, $15, $16, $17,
				$18, $19, $20, $21, $22,
				$23, $24, $25, $26,
				$27, $28, $29
			)`,
			t.ID, t.Title, t.Description, t.Design, t.AcceptanceCriteria, t.Status, t.Priority,
			t.Type, t.TaskKind, t.Assignee, nullText(pt.ParentID), t.Incarnation, t.WaitGen,
			t.CriteriaRev, t.CriteriaDigest, t.DeliverableDigest, t.EvidenceBundleDigest,
			t.VerifierContextDigest, t.DeferUntil, t.Pinned, t.Ephemeral, t.IsTemplate,
			t.CloseAdmissions, t.ExemptAdmissions, t.LastCloseEvalState, t.CloseReason,
			closedAt, t.CreatedAt, t.UpdatedAt); err != nil {
			return fmt.Errorf("insert task %s: %w", t.ID, err)
		}
	}

	// Insert notes, labels, and dependencies.
	for _, pt := range p.Tasks {
		for _, n := range pt.Notes {
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.task_notes (task_id, seq, actor, body, created_at)
				VALUES ($1, $2, $3, $4, $5)`,
				pt.Task.ID, n.Seq, n.Actor, n.Body, ledgerTime(n.CreatedAt)); err != nil {
				return fmt.Errorf("insert note %s#%d: %w", pt.Task.ID, n.Seq, err)
			}
		}
		for _, lbl := range pt.Labels {
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.task_labels (task_id, label, created_at)
				VALUES ($1, $2, $3)`,
				pt.Task.ID, lbl, pt.Task.CreatedAt); err != nil {
				return fmt.Errorf("insert label %s/%s: %w", pt.Task.ID, lbl, err)
			}
		}
		for _, d := range pt.LocalDeps {
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.task_dependencies (task_id, depends_on_task_id, dep_type, created_at)
				VALUES ($1, $2, $3, $4)`,
				pt.Task.ID, d.DependsOn, d.Type, pt.Task.CreatedAt); err != nil {
				return fmt.Errorf("insert local dep %s->%s: %w", pt.Task.ID, d.DependsOn, err)
			}
		}
		for _, d := range pt.ExternalDeps {
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.task_dependencies (task_id, depends_on_external, dep_type, created_at)
				VALUES ($1, $2, $3, $4)`,
				pt.Task.ID, d.DependsOn, d.Type, pt.Task.CreatedAt); err != nil {
				return fmt.Errorf("insert external dep %s->%s: %w", pt.Task.ID, d.DependsOn, err)
			}
		}
	}

	if p.AuthSnapshot != nil {
		if err := writeAuthSnapshotTx(ctx, tx, p); err != nil {
			return err
		}
	}
	return nil
}

// Mirror of postgres/authority.go JSON envelopes for exact StateSnapshot round-trip.
type authChallengeBindings struct {
	DecisionID                      string     `json:"decision_id,omitempty"`
	Rev                             int        `json:"rev,omitempty"`
	AuthDigest                      string     `json:"auth_digest,omitempty"`
	TargetRef                       string     `json:"target_ref,omitempty"`
	Disposition                     string     `json:"disposition,omitempty"`
	ChoiceTag                       string     `json:"choice_tag,omitempty"`
	OptionOrTextDigest              *string    `json:"option_id_or_text_digest,omitempty"`
	CommentPresent                  bool       `json:"comment_present,omitempty"`
	CommentDigest                   *string    `json:"comment_digest,omitempty"`
	ExpectedSuccessorTermsDigest    string     `json:"expected_successor_terms_digest,omitempty"`
	ExpectedReasonDigest            string     `json:"expected_reason_digest,omitempty"`
	ObligationID                    string     `json:"obligation_id,omitempty"`
	ObligationVersion               int        `json:"obligation_version,omitempty"`
	CommandDigest                   string     `json:"command_digest,omitempty"`
	ReportedOutcomeDigest           string     `json:"reported_outcome_digest,omitempty"`
	HumanReportedAt                 *time.Time `json:"human_reported_at,omitempty"`
	CriteriaRev                     int        `json:"criteria_rev,omitempty"`
	CriteriaDigest                  string     `json:"criteria_digest,omitempty"`
	EvaluatedDeliverableDigest      string     `json:"evaluated_deliverable_digest,omitempty"`
	EvaluatedEvidenceBundleDigest   string     `json:"evaluated_evidence_bundle_digest,omitempty"`
	PriorFailuresAcknowledged       []string   `json:"prior_failures_acknowledged,omitempty"`
	PriorFailuresAcknowledgedDigest string     `json:"prior_failures_acknowledged_digest,omitempty"`
	DeviceID                        string     `json:"device_id,omitempty"`
	PresentationNonce               string     `json:"presentation_nonce,omitempty"`
	PresentationExpiresAt           *time.Time `json:"presentation_expires_at,omitempty"`
}

type authIdempotencyEnvelope struct {
	V            int     `json:"v"`
	Status       string  `json:"status"`
	ResponseText *string `json:"response_text"`
}

func writeAuthSnapshotTx(ctx context.Context, tx pgx.Tx, p *importPlan) error {
	snap := p.AuthSnapshot
	m := snap.Meta
	epoch, err := checkedU64(m.Epoch, "epoch")
	if err != nil {
		return err
	}
	term, err := checkedU64(m.FenceTerm, "fence_term")
	if err != nil {
		return err
	}
	pos, err := checkedU64(m.CommitPos, "commit_pos")
	if err != nil {
		return err
	}
	floor, err := checkedU64(m.WitnessFenceTermFloor, "witness_fence_term_floor")
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_auth.installations (
			installation_id, history_lineage, epoch, mode, min_version, fence_term, commit_pos,
			barrier_state, uncertainty_code, uncertainty_reason, continuity_proved,
			witness_fence_term_floor, witness_time_high_water_floor, last_time_high_water, state_root, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, now())`,
		m.InstallationID, m.HistoryLineage, epoch, string(m.Mode), m.MinVersion, term, pos,
		string(m.Barrier), string(m.UncertaintyCode), m.UncertaintyReason, m.ContinuityProved,
		floor, nullTime(m.WitnessTimeHighWaterFloor), normTime(m.LastTimeHighWater), p.StateRoot); err != nil {
		return fmt.Errorf("insert qm_auth.installations: %w", err)
	}

	for _, c := range p.AuthCommits {
		cPos, err := checkedU64(c.CommitPos, "commit_pos")
		if err != nil {
			return err
		}
		cTerm, err := checkedU64(c.FenceTerm, "fence_term")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.commits
				(installation_id, commit_pos, fence_term, prev_state_root, new_state_root, operation, committed_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			c.InstallationID, cPos, cTerm, c.PrevStateRoot, c.NewStateRoot, c.Operation, c.CommittedAt); err != nil {
			return fmt.Errorf("insert qm_auth.commits pos %d: %w", c.CommitPos, err)
		}
	}

	for _, id := range slices.Sorted(maps.Keys(snap.Beads)) {
		b := snap.Beads[id]
		if b == nil {
			continue
		}
		reqCriteria, err := mustJSON(b.RequestedCriteria)
		if err != nil {
			return err
		}
		holds, err := mustJSON(b.Holds)
		if err != nil {
			return err
		}
		failures, err := mustJSON(b.VerifierFailures)
		if err != nil {
			return err
		}
		latestPass, err := mustJSONOrNull(b.LatestVerifierPass)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.task_authority (
				task_id, write_stamp, recipient_incarnation, requested_criteria_json, noted_prs,
				holds_json, active_decision_id, consecutive_fails, max_verifier_rounds,
				verifier_failures_json, latest_verifier_pass_json
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			b.BeadID, b.WriteStamp, b.RecipientIncarnation, reqCriteria, nonNilStrs(b.NotedPRs),
			holds, b.ActiveDecisionID, b.ConsecutiveFails, b.MaxVerifierRounds,
			failures, latestPass); err != nil {
			return fmt.Errorf("insert qm_auth.task_authority %s: %w", id, err)
		}

		// Verifier verdicts (pass + failures).
		const verdictSQL = `INSERT INTO qm_auth.verifier_verdicts
			(verdict_id, task_id, task_incarnation, round, outcome, backend,
			 evidence_bundle_digest, verifier_context_digest, verdict_json, evaluated_at, freshness_until)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (verdict_id) DO NOTHING`
		if v := b.LatestVerifierPass; v != nil && v.VerdictID != "" {
			raw, err := mustJSON(v)
			if err != nil {
				return err
			}
			inc := v.BeadIncarnation
			if inc < 1 {
				inc = max(1, b.Incarnation)
			}
			outcome := string(waitauthority.VerifierNotRun)
			if v.Outcome == waitauthority.VerifierPass || v.Outcome == waitauthority.VerifierFail {
				outcome = string(v.Outcome)
			}
			if _, err := tx.Exec(ctx, verdictSQL, v.VerdictID, b.BeadID, inc, v.Round, outcome, v.Backend,
				v.EvaluatedEvidenceBundleDigest, v.VerifierContextDigest, raw, v.EvaluatedAt, v.FreshnessUntil); err != nil {
				return fmt.Errorf("insert qm_auth.verifier_verdicts %s: %w", v.VerdictID, err)
			}
		}
		for _, f := range b.VerifierFailures {
			if f.VerdictID == "" {
				continue
			}
			raw, err := mustJSON(f)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, verdictSQL, f.VerdictID, b.BeadID, max(1, b.Incarnation), f.Round,
				string(waitauthority.VerifierFail), f.Backend, f.EvaluatedEvidenceBundleDigest,
				f.VerifierContextDigest, raw, f.EvaluatedAt, f.EvaluatedAt); err != nil {
				return fmt.Errorf("insert qm_auth.verifier_verdicts %s: %w", f.VerdictID, err)
			}
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Targets)) {
		t := snap.Targets[k]
		gen, err := checkedU64(t.CancelGen, "cancel_gen")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.targets (
				target_id, run_id, run_kind, verb, task_id, task_incarnation, attempt, cancel_gen,
				state, terminal, canceled, parent_run_id, root_run_id, depth, slot,
				trigger_decision_id, trigger_receipt_id, trigger_slot_id, head_sha, head_drifted,
				effect_manifest_digest, checked_preview_digest, created_at, updated_at, finished_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25)`,
			t.TargetID, t.RunID, t.RunKind, t.Verb, t.BeadID, t.BeadIncarnation, t.Attempt, gen,
			string(t.State), t.Terminal, t.Canceled, t.ParentRunID, t.RootRunID, t.Depth, t.Slot,
			t.TriggerDecisionID, t.TriggerReceiptID, t.TriggerSlotID, t.HeadSHA, t.HeadDrifted,
			t.EffectManifestDigest, t.CheckedPreviewDigest, t.CreatedAt, t.UpdatedAt, t.FinishedAt); err != nil {
			return fmt.Errorf("insert qm_auth.targets %s: %w", k, err)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Decisions)) {
		d := snap.Decisions[k]
		gen, err := checkedU64(d.TargetCancelGen, "target_cancel_gen")
		if err != nil {
			return err
		}
		terms, err := mustJSONOrNull(d.Terms)
		if err != nil {
			return err
		}
		var canon any
		if len(d.CanonicalTermsBytes) > 0 {
			canon = d.CanonicalTermsBytes
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.decisions (
				decision_id, rev, task_id, task_incarnation, target_ref, target_attempt, target_cancel_gen,
				auth_digest, canonical_terms_bytes, terms_json, state, expires_at, use_ttl_seconds,
				absolute_use_until_cap, owner_actor, recipient_id, allowed_text_mode, human_only, critical,
				class, receipt_id, superseded_by_decision, superseded_by_rev, disposition_hold_reason,
				owned_by_target_id, created_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26)`,
			d.DecisionID, d.Rev, d.BeadID, d.BeadIncarnation, d.TargetRef, d.TargetAttempt, gen,
			d.AuthDigest, canon, terms, string(d.State), d.ExpiresAt, d.UseTTLSeconds,
			d.AbsoluteUseUntilCap, d.OwnerActor, d.RecipientID, d.AllowedTextMode, d.HumanOnly, d.Critical,
			d.Class, d.ReceiptID, d.SupersededByDecision, d.SupersededByRev, d.DispositionHoldReason,
			d.OwnedByTargetID, d.CreatedAt); err != nil {
			return fmt.Errorf("insert qm_auth.decisions %s: %w", k, err)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Receipts)) {
		r := snap.Receipts[k]
		ep, err := checkedU64(r.Epoch, "epoch")
		if err != nil {
			return err
		}
		cpos, err := checkedU64(r.CommitPos, "commit_pos")
		if err != nil {
			return err
		}
		chooser, err := mustJSON(r.Chooser)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.receipts (
				receipt_id, installation_id, history_lineage, epoch, decision_id, rev, task_id,
				task_incarnation, target_ref, auth_digest, disposition, choice_tag, option_id,
				option_or_text_digest, comment_present, comment_text, comment_digest, successor_terms_digest,
				reason_text, reason_digest, chooser_json, auth_mode, accepted_at, use_until, commit_pos
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25)`,
			r.ReceiptID, r.InstallationID, r.HistoryLineage, ep, r.DecisionID, r.Rev, r.BeadID,
			r.BeadIncarnation, r.TargetRef, r.AuthDigest, r.Disposition, r.ChoiceTag, r.OptionID,
			r.OptionOrTextDigest, r.CommentPresent, r.CommentText, r.CommentDigest,
			r.SuccessorTermsDigest, r.ReasonText, r.ReasonDigest, chooser,
			string(r.AuthMode), r.AcceptedAt, r.UseUntil, cpos); err != nil {
			return fmt.Errorf("insert qm_auth.receipts %s: %w", k, err)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.EffectSlots)) {
		x := snap.EffectSlots[k]
		child := x.ChildInstanceID
		if child == "" {
			child = authUnclaimedChildPrefix + k
		}
		useGen, err := checkedU64(x.UseGen, "use_gen")
		if err != nil {
			return err
		}
		ft, err := checkedU64(x.FenceTerm, "fence_term")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.effect_slots (
				target_id, slot_id, child_instance_id, task_id, task_incarnation, attempt, decision_id,
				decision_rev, receipt_id, kind, target, head_sha, use_until, use_gen, state,
				provenance, intent_key, evidence, fence_term, sink_fenceable, invalidated, invalid_reason
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)`,
			x.TargetID, x.SlotID, child, x.BeadID, x.BeadIncarnation, x.Attempt, x.DecisionID,
			x.DecisionRev, x.ReceiptID, x.Kind, x.Target, x.HeadSHA, x.UseUntil, useGen, string(x.State),
			string(x.Provenance), x.IntentKey, x.Evidence, ft, x.SinkFenceable, x.Invalidated,
			x.InvalidReason); err != nil {
			return fmt.Errorf("insert qm_auth.effect_slots %s: %w", k, err)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.UsedChildInstances)) {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.used_child_instances (child_instance_id, slot_key) VALUES ($1, $2)`,
			k, snap.UsedChildInstances[k]); err != nil {
			return fmt.Errorf("insert qm_auth.used_child_instances %s: %w", k, err)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Obligations)) {
		o := snap.Obligations[k]
		cpos, err := checkedU64(o.CreatedCommitPos, "created_commit_pos")
		if err != nil {
			return err
		}
		reporter, err := mustJSONOrNull(o.Reporter)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.obligations (
				obligation_id, version, task_id, task_incarnation, kind, state, issuer, target_ref,
				command_digest, evidence_requirement, created_at, created_commit_pos, resolved_at,
				human_reported_at, reported_outcome_digest, reporter_json
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
			o.ObligationID, o.Version, o.BeadID, o.BeadIncarnation, o.Kind, string(o.State), o.Issuer,
			o.TargetRef, o.CommandDigest, o.EvidenceRequirement, o.CreatedAt, cpos, o.ResolvedAt,
			o.HumanReportedAt, o.ReportedOutcomeDigest, reporter); err != nil {
			return fmt.Errorf("insert qm_auth.obligations %s: %w", k, err)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Challenges)) {
		c := snap.Challenges[k]
		bindings, err := mustJSON(authChallengeBindings{
			DecisionID: c.DecisionID, Rev: c.Rev, AuthDigest: c.AuthDigest, TargetRef: c.TargetRef,
			Disposition: c.Disposition, ChoiceTag: c.ChoiceTag, OptionOrTextDigest: c.OptionOrTextDigest,
			CommentPresent: c.CommentPresent, CommentDigest: c.CommentDigest,
			ExpectedSuccessorTermsDigest: c.ExpectedSuccessorTermsDigest, ExpectedReasonDigest: c.ExpectedReasonDigest,
			ObligationID: c.ObligationID, ObligationVersion: c.ObligationVersion, CommandDigest: c.CommandDigest,
			ReportedOutcomeDigest: c.ReportedOutcomeDigest, HumanReportedAt: c.HumanReportedAt,
			CriteriaRev: c.CriteriaRev, CriteriaDigest: c.CriteriaDigest,
			EvaluatedDeliverableDigest: c.EvaluatedDeliverableDigest, EvaluatedEvidenceBundleDigest: c.EvaluatedEvidenceBundleDigest,
			PriorFailuresAcknowledged: c.PriorFailuresAcknowledged, PriorFailuresAcknowledgedDigest: c.PriorFailuresAcknowledgedDigest,
			DeviceID: c.DeviceID, PresentationNonce: c.PresentationNonce, PresentationExpiresAt: c.PresentationExpiresAt,
		})
		if err != nil {
			return err
		}
		var successor any
		if len(c.ExpectedSuccessorTermsBytes) > 0 {
			successor = c.ExpectedSuccessorTermsBytes
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.challenges (
				challenge_id, scope, nonce, channel_mechanism, operator_channel_id, issued_at, expires_at,
				installation_id, history_lineage, task_id, task_incarnation, bindings_json,
				expected_successor_terms_bytes, spent, spent_at, spent_by_receipt_id, spent_by_attestation_id
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
			c.ChallengeID, string(c.Scope), c.Nonce, string(c.ChannelMechanism), c.OperatorChannelID,
			c.IssuedAt, c.ExpiresAt, c.InstallationID, c.HistoryLineage, c.BeadID, c.BeadIncarnation,
			bindings, successor, c.Spent, c.SpentAt, c.SpentByReceiptID, c.SpentByAttestationID); err != nil {
			return fmt.Errorf("insert qm_auth.challenges %s: %w", k, err)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Submissions)) {
		x := snap.Submissions[k]
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.submissions (
				submission_id, task_id, decision_id, decision_rev, target_id, principal_id,
				idempotency_hash, state, receipt_id, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
			x.SubmissionID, x.BeadID, x.DecisionID, x.DecisionRev, x.TargetID, x.PrincipalID,
			x.IdempotencyHash, string(x.State), x.ReceiptID, x.CreatedAt, x.UpdatedAt); err != nil {
			return fmt.Errorf("insert qm_auth.submissions %s: %w", k, err)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Deliveries)) {
		x := snap.Deliveries[k]
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.deliveries (
				delivery_id, task_id, decision_id, receipt_id, target_id, recipient_id, state,
				not_after, acked_at, reconciliation_marker
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
			x.DeliveryID, x.BeadID, x.DecisionID, x.ReceiptID, x.TargetID, x.RecipientID,
			string(x.State), x.NotAfter, x.AckedAt, x.ReconciliationMarker); err != nil {
			return fmt.Errorf("insert qm_auth.deliveries %s: %w", k, err)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Cancellations)) {
		x := snap.Cancellations[k]
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.cancellations (
				cancel_id, target_kind, target_id, task_id, incarnation, expected_stamp, principal_id,
				reason, idempotency_hash, disposition, created_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
			x.CancelID, string(x.TargetKind), x.TargetID, x.BeadID, x.Incarnation, x.ExpectedStamp,
			x.PrincipalID, x.Reason, x.IdempotencyHash, x.Disposition, x.CreatedAt); err != nil {
			return fmt.Errorf("insert qm_auth.cancellations %s: %w", k, err)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Idempotency)) {
		r := snap.Idempotency[k]
		env := authIdempotencyEnvelope{V: 1, Status: r.Status}
		if len(r.ResponseJSON) > 0 {
			s := string(r.ResponseJSON)
			env.ResponseText = &s
		}
		envJSON, err := mustJSON(env)
		if err != nil {
			return err
		}
		state := "done"
		switch {
		case r.Tombstone:
			state = "tombstone"
		case r.Status == "pending":
			state = "pending"
		}
		var doneAt any
		if state == "done" {
			doneAt = r.AcceptedAt
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.idempotency_keys (
				key_hash, lineage, principal_id, family, client_key, request_digest, state,
				run_id, run_kind, response_json, tombstone_state, created_at, done_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
			r.KeyHash, r.Lineage, r.PrincipalID, r.Operation, r.ClientKey, r.RequestDigest, state,
			r.RunID, r.RunKind, envJSON, r.TombstoneState, r.AcceptedAt, doneAt); err != nil {
			return fmt.Errorf("insert qm_auth.idempotency_keys %s: %w", k, err)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Outbox)) {
		x := snap.Outbox[k]
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.outbox (outbox_id, sink, object_id, payload, acked, acked_at, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			x.OutboxID, x.Sink, x.ObjectID, x.Payload, x.Acked, x.AckedAt, x.CreatedAt); err != nil {
			return fmt.Errorf("insert qm_auth.outbox %s: %w", k, err)
		}
	}

	for _, e := range snap.Audit {
		cpos, err := checkedU64(e.CommitPos, "commit_pos")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_auth.audit_log (commit_pos, operation, actor, object_id, outcome, reason, recorded_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			cpos, e.Operation, e.Actor, e.ObjectID, e.Outcome, e.Reason, e.RecordedAt); err != nil {
			return fmt.Errorf("insert qm_auth.audit_log: %w", err)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Phase 8b: qm_owner writes (store_identity, memories, events, operational)
// ---------------------------------------------------------------------------

func bumpStoreIdentityTx(ctx context.Context, tx pgx.Tx, p *importPlan) (int64, string, string, error) {
	var existingID, existingLineage string
	var existingEpoch int64
	err := tx.QueryRow(ctx, `SELECT installation_id, history_lineage, schema_epoch FROM qm_core.store_identity WHERE id = 1`).
		Scan(&existingID, &existingLineage, &existingEpoch)
	if errors.Is(err, pgx.ErrNoRows) {
		// Initialize with schema_epoch = 2 (bumped past default 1) so cutover epoch advances cleanly.
		const initialImportEpoch int64 = 2
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.store_identity (id, installation_id, history_lineage, schema_epoch)
			VALUES (1, $1, $2, $3)`,
			p.InstallationID, p.HistoryLineage, initialImportEpoch); err != nil {
			return 0, "", "", fmt.Errorf("insert qm_core.store_identity: %w", err)
		}
		return initialImportEpoch, p.InstallationID, p.HistoryLineage, nil
	}
	if err != nil {
		return 0, "", "", fmt.Errorf("query qm_core.store_identity: %w", err)
	}
	if p.ExplicitInstallationID != "" && existingID != p.ExplicitInstallationID {
		return 0, "", "", fmt.Errorf("%w: existing qm_core.store_identity installation_id=%q conflicts with requested %q",
			store.ErrConflict, existingID, p.ExplicitInstallationID)
	}
	if p.ExplicitHistoryLineage != "" && existingLineage != p.ExplicitHistoryLineage {
		return 0, "", "", fmt.Errorf("%w: existing qm_core.store_identity history_lineage=%q conflicts with requested %q",
			store.ErrConflict, existingLineage, p.ExplicitHistoryLineage)
	}
	if p.AuthSnapshot != nil {
		authID := strings.TrimSpace(p.AuthSnapshot.Meta.InstallationID)
		authLin := strings.TrimSpace(p.AuthSnapshot.Meta.HistoryLineage)
		if authID != "" && existingID != authID {
			return 0, "", "", fmt.Errorf("%w: existing qm_core.store_identity installation_id=%q conflicts with wait_authority snapshot %q",
				store.ErrConflict, existingID, authID)
		}
		if authLin != "" && existingLineage != authLin {
			return 0, "", "", fmt.Errorf("%w: existing qm_core.store_identity history_lineage=%q conflicts with wait_authority snapshot %q",
				store.ErrConflict, existingLineage, authLin)
		}
	}
	nextEpoch := existingEpoch + 1
	if _, err := tx.Exec(ctx, `UPDATE qm_core.store_identity SET schema_epoch = $1 WHERE id = 1`, nextEpoch); err != nil {
		return 0, "", "", fmt.Errorf("bump qm_core.store_identity.schema_epoch: %w", err)
	}
	return nextEpoch, existingID, existingLineage, nil
}

func writeMemoriesTx(ctx context.Context, tx pgx.Tx, p *importPlan) error {
	for _, m := range p.Memories {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.memories (key, value, updated_by, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5)`,
			m.Key, m.Value, m.UpdatedBy, m.CreatedAt, m.UpdatedAt); err != nil {
			return fmt.Errorf("insert memory %s: %w", m.Key, err)
		}
	}
	return nil
}

func writeEventsTx(ctx context.Context, tx pgx.Tx, p *importPlan, schemaEpoch int64, storeLineage string) (string, error) {
	if len(p.Events) == 0 && p.SourceEventMeta == nil {
		return "", nil
	}
	eventLineage := p.EventLineage
	if (p.SourceEventMeta == nil || strings.TrimSpace(p.SourceEventMeta.Lineage) == "") && strings.TrimSpace(storeLineage) != "" {
		eventLineage = strings.TrimSpace(storeLineage)
	}
	// Mint a rotated post-cutover event epoch guaranteed != legacy meta.Epoch
	// so any pre-cutover cur1.* cursor returns cursor_expired cleanly.
	var newEpoch string
	for range 8 {
		tag, err := mintTag(fmt.Sprintf("ep-imp%d", schemaEpoch), 6)
		if err != nil {
			return "", fmt.Errorf("mint rotated event epoch: %w", err)
		}
		if p.SourceEventMeta == nil || tag != p.SourceEventMeta.Epoch {
			newEpoch = tag
			break
		}
	}
	if newEpoch == "" {
		newEpoch = fmt.Sprintf("ep-imp%d-rotated", schemaEpoch)
	}

	var notifyCount int64
	if p.SourceEventMeta != nil && p.SourceEventMeta.NotifyCount > 0 {
		nc, err := checkedU64(p.SourceEventMeta.NotifyCount, "notify_count")
		if err != nil {
			return "", err
		}
		notifyCount = nc
	}
	countedNotify := int64(0)

	for _, ev := range p.Events {
		payload, err := store.MarshalNoEscape(ev)
		if err != nil {
			return "", fmt.Errorf("marshal event seq %d: %w", ev.Seq, err)
		}
		audiences := nonNilStrs(ev.Audience)
		var taskID any
		if ev.Subject.Bead != "" && p.TaskSet[ev.Subject.Bead] {
			taskID = ev.Subject.Bead
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.events (
				seq, event_id, lineage, epoch, kind, audience, audiences, task_id, run_id, actor, payload, created_at
			) OVERRIDING SYSTEM VALUE
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, '', $10, $11)`,
			ev.Seq, ev.ID, eventLineage, newEpoch, ev.Kind, strings.Join(audiences, ","), audiences,
			taskID, ev.Subject.Run, payload, ev.At); err != nil {
			return "", fmt.Errorf("insert event seq %d: %w", ev.Seq, err)
		}
		if store.IsDeviceNotifyEvent(ev) {
			countedNotify++
		}
	}

	if targetSeq := p.targetEventSeq(); targetSeq > 0 {
		if _, err := tx.Exec(ctx, `SELECT setval(pg_get_serial_sequence('qm_core.events', 'seq'), $1, true)`, targetSeq); err != nil {
			return "", fmt.Errorf("advance qm_core.events seq: %w", err)
		}
	}
	if notifyCount < countedNotify {
		notifyCount = countedNotify
	}
	notifySyncedSeq := int64(0)
	if p.SourceEventMeta != nil && p.SourceEventMeta.NotifySyncedSeq > 0 {
		notifySyncedSeq = p.SourceEventMeta.NotifySyncedSeq
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.event_log_meta (id, lineage, epoch, floor_seq, notify_count, notify_synced_seq, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, now())
		ON CONFLICT (id) DO UPDATE SET lineage = EXCLUDED.lineage, epoch = EXCLUDED.epoch,
			floor_seq = EXCLUDED.floor_seq, notify_count = EXCLUDED.notify_count,
			notify_synced_seq = EXCLUDED.notify_synced_seq, updated_at = now()`,
		eventLineage, newEpoch, p.EventFloorSeq, notifyCount, notifySyncedSeq); err != nil {
		return "", fmt.Errorf("insert qm_core.event_log_meta: %w", err)
	}
	return newEpoch, nil
}

func writeOperationalTx(ctx context.Context, tx pgx.Tx, p *importPlan) error {
	// 1. Delegations & delegation_events
	for _, d := range p.Delegations {
		folded := store.FoldDelegation(d.Spec, d.Events)
		var resJSON []byte
		if folded.Result != nil {
			var err error
			if resJSON, err = mustJSON(folded.Result); err != nil {
				return err
			}
		}
		var taskID any
		if d.Spec.Bead != "" && p.TaskSet[d.Spec.Bead] {
			taskID = d.Spec.Bead
		}
		state := folded.State
		if !store.IsValidRunState(state) {
			state = store.RunStateQueued
		}
		updatedAt := ledgerTime(folded.UpdatedAt)
		if folded.UpdatedAt.IsZero() {
			updatedAt = d.Spec.CreatedAt
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.delegations (
				id, client_key, goal, task_id, created_by, state, terminal, canceled, notified,
				summary, beads, error_text, result_json, deadline, created_at, updated_at, finished_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
			d.Spec.ID, nullText(d.Spec.Key), d.Spec.Goal, taskID, d.Spec.CreatedBy,
			state, folded.Terminal, folded.Canceled, folded.Notified,
			folded.Summary, nonNilStrs(folded.Beads), folded.Error, resJSON,
			d.Spec.Deadline, d.Spec.CreatedAt, updatedAt, normTimePtr(folded.FinishedAt)); err != nil {
			return fmt.Errorf("insert delegation %s: %w", d.Spec.ID, err)
		}
		for _, ev := range d.Events {
			var evRes []byte
			if ev.Result != nil {
				var err error
				if evRes, err = mustJSON(ev.Result); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.delegation_events (
					delegation_id, at, state, canceled, notified, amended, summary, beads, error_text, by_actor, result_json
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
				d.Spec.ID, ledgerTime(ev.At), ev.State, ev.Canceled, ev.Notified, ev.Amended,
				ev.Summary, nonNilStrs(ev.Beads), ev.Error, ev.By, evRes); err != nil {
				return fmt.Errorf("insert delegation event %s: %w", d.Spec.ID, err)
			}
		}
	}

	// 2. Jobs, job_events, job_answer_claims, task_holds
	for _, j := range p.Jobs {
		view := store.ReconstructJob(j.Spec, j.Events)
		reqRaw, err := mustJSON(j.Spec.Request)
		if err != nil {
			return err
		}
		var resRaw []byte
		if view.QMStatus != nil {
			if resRaw, err = mustJSON(view.QMStatus); err != nil {
				return err
			}
		}
		var taskID any
		if view.Bead != "" && p.TaskSet[view.Bead] {
			taskID = view.Bead
		} else if j.Spec.Request.Target != "" && p.TaskSet[j.Spec.Request.Target] {
			taskID = j.Spec.Request.Target
		}
		state := view.State
		if !store.IsValidRunState(state) {
			state = store.RunStateQueued
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.jobs (
				id, client_key, verb, target, task_id, request_json, state, terminal, canceled,
				attempts, result_json, created_at, updated_at, finished_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
			j.Spec.ID, j.Spec.Key, j.Spec.Request.Verb, j.Spec.Request.Target, taskID, reqRaw,
			state, view.Terminal, view.Canceled, max(view.Attempts, 0), resRaw,
			j.Spec.CreatedAt, ledgerTime(view.UpdatedAt), normTimePtr(view.FinishedAt)); err != nil {
			return fmt.Errorf("insert job %s: %w", j.Spec.ID, err)
		}
		for _, ev := range j.Events {
			evRaw, err := mustJSON(ev)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.job_events (job_id, kind, payload, created_at)
				VALUES ($1, $2, $3, $4)`,
				j.Spec.ID, ev.Kind, evRaw, ledgerTime(ev.At)); err != nil {
				return fmt.Errorf("insert job event %s: %w", j.Spec.ID, err)
			}
		}
	}
	for _, c := range p.JobClaims {
		digest := store.SHA256Hex([]byte(c.Kind + "|" + c.Bead + "|" + c.Hash))
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.job_answer_claims (claim_digest, kind, hash, job_id, task_id, claimed_at)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			digest, c.Kind, c.Hash, c.JobID, c.Bead, c.At); err != nil {
			return fmt.Errorf("insert job_answer_claim %s: %w", digest, err)
		}
	}
	for _, h := range p.TaskHolds {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.task_holds (task_id, job_id, reason, by_actor, created_at)
			VALUES ($1, $2, $3, $4, $5)`,
			h.Bead, nullText(h.JobID), h.Why, h.By, h.At); err != nil {
			return fmt.Errorf("insert task_hold %s: %w", h.Bead, err)
		}
	}

	// 3. Operational idempotency keys
	for _, rec := range p.IdempotencyKeys {
		var resJSON []byte
		if len(rec.Result) > 0 {
			resJSON = rec.Result
		}
		v := rec.V
		if v == 0 {
			v = store.ProtocolVersion
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.idempotency_keys (
				family, client_key, version, request_digest, object_id, state, result_json, created_at, done_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			rec.Family, rec.Key, v, rec.RequestDigest, rec.ID, rec.State, resJSON,
			rec.CreatedAt, rec.DoneAt); err != nil {
			return fmt.Errorf("insert idempotency key %s/%s: %w", rec.Family, rec.Key, err)
		}
	}

	// 4. Review loops & rounds
	for _, rl := range p.ReviewLoops {
		st := rl.State
		maxRounds := st.MaxRounds
		if maxRounds < 0 {
			maxRounds = store.DefaultReviewMaxRounds
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.review_loops (
				task_id, reviewer_task_id, reviewer_role, reviewer_spawned,
				spawned_reviewers, pending_resolve_tasks, max_rounds, state, current_round,
				last_head_sha, passed_head_sha, notified_head_sha, skipped_head_sha,
				skipped_gate, escalated_at, escalated_why, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
			st.Bead, nullText(st.ReviewerBead), st.ReviewerRole, st.ReviewerSpawned,
			nonNilStrs(st.SpawnedReviewers), nonNilStrs(st.PendingResolveBeads), maxRounds,
			st.State, st.CurrentRound, st.LastHeadSHA, st.PassedHeadSHA, st.NotifiedHeadSHA,
			st.SkippedHeadSHA, st.SkippedGate, nullTime(st.EscalatedAt), st.EscalatedWhy,
			ledgerTime(st.UpdatedAt)); err != nil {
			return fmt.Errorf("insert review_loop %s: %w", st.Bead, err)
		}
		for _, rd := range st.Rounds {
			findings := rd.Findings
			if findings == nil {
				findings = []store.ReviewFinding{}
			}
			fRaw, err := mustJSON(findings)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.review_rounds (
					task_id, round, head_sha, pr_url, reviewer_task_id, reviewer_role,
					matched_security_paths, requested_at, requested_by, verdict, summary,
					findings_json, later_items, verdict_at, verdict_by, routed_at, route_result
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
				st.Bead, rd.Round, rd.HeadSHA, rd.PRURL, rd.Reviewer, rd.ReviewerRole,
				nonNilStrs(rd.MatchedSecurityPaths), ledgerTime(rd.RequestedAt), rd.RequestedBy,
				rd.Verdict, rd.Summary, fRaw, nonNilStrs(rd.Later), nullTime(rd.VerdictAt),
				rd.VerdictBy, nullTime(rd.RoutedAt), rd.RouteResult); err != nil {
				return fmt.Errorf("insert review_round %s#%d: %w", st.Bead, rd.Round, err)
			}
		}
	}

	// 5. Verify marks & repos
	type verifyInputs struct {
		Refs      []string         `json:"refs,omitempty"`
		Present   []string         `json:"present,omitempty"`
		Gone      []string         `json:"gone,omitempty"`
		FailedRun *store.ActionRun `json:"failed_run,omitempty"`
	}
	for _, id := range slices.Sorted(maps.Keys(p.VerifyMarks)) {
		m := p.VerifyMarks[id]
		inRaw, err := mustJSON(verifyInputs{Refs: m.Refs, Present: m.Present, Gone: m.Gone, FailedRun: m.FailedRun})
		if err != nil {
			return err
		}
		evMap := m.Evidence
		if evMap == nil {
			evMap = map[string]store.VerifyEvidence{}
		}
		evRaw, err := mustJSON(evMap)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.verify_marks (
				task_id, task_updated_at, linear_updated, prs_fingerprint, main_head_sha,
				description_snap, inputs_json, evidence_json, line, acted, rejected,
				rejected_count, full_at, checked_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
			id, ledgerTime(m.Updated), m.Linear, m.PRs, m.Main, m.Desc, inRaw, evRaw,
			m.Line, m.Acted, nonNilStrs(m.Rejected), m.RejectedN, ledgerTime(m.FullAt),
			ledgerTime(m.At)); err != nil {
			return fmt.Errorf("insert verify_mark %s: %w", id, err)
		}
	}
	for _, slug := range slices.Sorted(maps.Keys(p.VerifyRepos)) {
		r := p.VerifyRepos[slug]
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.verify_repos (repo_slug, head_sha, searched_at)
			VALUES ($1, $2, $3)`, slug, r.Head, ledgerTime(r.Searched)); err != nil {
			return fmt.Errorf("insert verify_repo %s: %w", slug, err)
		}
	}

	// 6. Distill proposals & scan state
	if p.HasDistill {
		for _, prop := range p.Distill.Proposals {
			actRaw, err := mustJSON(prop.Action)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.distill_proposals (
					id, kind, status, class, signal, normalized_key, summary, occurrences,
					first_seen, last_seen, source_tasks, evidence, seen_fingerprints, action_json,
					approved_at, approved_by, approved_via, applied_at, applied_result,
					dismissed_at, dismissed_by, dismissed_via, dismiss_reason
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)`,
				prop.ID, prop.Kind, prop.Status, prop.Class, prop.Signal, prop.NormalizedKey,
				prop.Summary, prop.Occurrences, ledgerTime(prop.FirstSeen), ledgerTime(prop.LastSeen),
				nonNilStrs(prop.SourceBeads), nonNilStrs(prop.Evidence), nonNilStrs(prop.SeenFingerprints),
				actRaw, nullTime(prop.ApprovedAt), prop.ApprovedBy, prop.ApprovedVia,
				nullTime(prop.AppliedAt), prop.AppliedResult, nullTime(prop.DismissedAt),
				prop.DismissedBy, prop.DismissedVia, prop.DismissReason); err != nil {
				return fmt.Errorf("insert distill_proposal %s: %w", prop.ID, err)
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.distill_scan_state (id, last_scan_at) VALUES (1, $1)
			ON CONFLICT (id) DO UPDATE SET last_scan_at = EXCLUDED.last_scan_at`,
			nullTime(p.Distill.LastScanAt)); err != nil {
			return fmt.Errorf("insert distill_scan_state: %w", err)
		}
	}

	// 7. Friction reports
	for _, f := range p.Friction {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.friction_reports (at, category, summary, detail, tool, task_id, role, source, fingerprint)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			f.At, f.Category, f.Summary, f.Detail, f.Tool, nullText(f.Bead), f.Role, f.Source, f.Fingerprint); err != nil {
			return fmt.Errorf("insert friction_report: %w", err)
		}
	}

	// 8. Ticker meta & snapshots
	if p.Ticker.HasState || p.Ticker.Heartbeat != nil {
		for _, id := range slices.Sorted(maps.Keys(p.Ticker.Snapshots)) {
			raw, err := mustJSON(p.Ticker.Snapshots[id])
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.ticker_snapshots (task_id, snapshot_json, updated_at)
				VALUES ($1, $2, now())`, id, raw); err != nil {
				return fmt.Errorf("insert ticker_snapshot %s: %w", id, err)
			}
		}
		stateRaw := []byte(`{}`)
		if p.Ticker.HasState {
			var err error
			if stateRaw, err = mustJSON(p.Ticker.Meta); err != nil {
				return err
			}
		}
		var hbTick any
		var hbInt []byte
		if p.Ticker.Heartbeat != nil {
			hbTick = p.Ticker.Heartbeat.LastTick
			if p.Ticker.Heartbeat.Intervals != nil {
				var err error
				if hbInt, err = mustJSON(p.Ticker.Heartbeat.Intervals); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.ticker_meta (id, last_tick, intervals_json, state_json, updated_at)
			VALUES (1, $1, $2, $3, now())`, hbTick, hbInt, stateRaw); err != nil {
			return fmt.Errorf("insert ticker_meta: %w", err)
		}
	}

	// 9. Inbox items
	for _, it := range p.Inbox {
		var clears []byte
		if it.Item.Clears != nil {
			var err error
			if clears, err = mustJSON(it.Item.Clears); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.inbox_items (id, task_id, kind, summary, clears_json, created_at, archived_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			it.Item.ID, nullText(it.Item.Bead), it.Item.Kind, it.Item.Summary, clears,
			it.Item.At, it.ArchivedAt); err != nil {
			return fmt.Errorf("insert inbox_item %s: %w", it.Item.ID, err)
		}
	}

	// 10. Desk events, escalations, cursor
	for _, de := range p.DeskEvents {
		payloadRaw, err := mustJSON(de.Item.DeskEvent)
		if err != nil {
			return err
		}
		var taskID any
		if de.Item.Bead != "" && p.TaskSet[de.Item.Bead] {
			taskID = de.Item.Bead
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.desk_events (id, kind, task_id, delegation_id, payload_json, created_at, archived_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			de.Item.ID, de.Item.Kind, taskID, de.Item.DelegationID, payloadRaw,
			de.Item.At, de.ArchivedAt); err != nil {
			return fmt.Errorf("insert desk_event %s: %w", de.Item.ID, err)
		}
	}
	if p.DeskEscalations != nil {
		seenRaw, err := mustJSON(p.DeskEscalations.Seen)
		if err != nil {
			return err
		}
		routedRaw, err := mustJSON(p.DeskEscalations.Routed)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.desk_escalations (id, version, seen_json, routed_json, updated_at)
			VALUES (1, $1, $2, $3, now())`,
			p.DeskEscalations.Version, seenRaw, routedRaw); err != nil {
			return fmt.Errorf("insert desk_escalations: %w", err)
		}
	}
	if p.DeskCursor != nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.desk_cursors (id, version, last_unix_nano, updated_at)
			VALUES (1, $1, $2, now())`,
			p.DeskCursor.Version, p.DeskCursor.Last); err != nil {
			return fmt.Errorf("insert desk_cursors: %w", err)
		}
	}

	// 11. Outbox messages, channel cursors, ledger entries
	for _, msg := range p.OutboxMessages {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.outbox_messages (host, agent_name, kind, body)
			VALUES ($1, $2, $3, $4)`,
			msg.Host, msg.Agent, msg.Kind, msg.Body); err != nil {
			return fmt.Errorf("insert outbox_message %s/%s/%s: %w", msg.Host, msg.Agent, msg.Kind, err)
		}
	}
	if p.OutboxLedger != nil {
		for _, ch := range slices.Sorted(maps.Keys(p.OutboxLedger.Channels)) {
			st := p.OutboxLedger.Channels[ch]
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.outbox_channel_cursors (channel, cursor, updated_at)
				VALUES ($1, $2, $3)`, ch, st.Cursor, ledgerTime(st.UpdatedAt)); err != nil {
				return fmt.Errorf("insert outbox_channel_cursor %s: %w", ch, err)
			}
			for _, itemID := range slices.Sorted(maps.Keys(st.Entries)) {
				e := st.Entries[itemID]
				if _, err := tx.Exec(ctx, `
					INSERT INTO qm_core.outbox_ledger_entries (
						channel, item_id, last_reported_status, first_reported_at,
						last_reported_at, day_count, content_hash
					) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
					ch, itemID, e.LastReportedStatus, ledgerTime(e.FirstReportedAt),
					ledgerTime(e.LastReportedAt), max(1, e.DayCount), e.ContentHash); err != nil {
					return fmt.Errorf("insert outbox_ledger_entry %s/%s: %w", ch, itemID, err)
				}
			}
		}
	}

	// 12. Autonomy config, leases, breakers (preserving "" <-> "*" encoding & -infinity sentinel)
	if p.Autonomy.HasRow {
		if p.Autonomy.Saved {
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.autonomy_config (id, level, stopped, stopped_at, updated_at)
				VALUES (1, $1, $2, $3, now())`,
				p.Autonomy.Level, p.Autonomy.Stopped, p.Autonomy.StoppedAt); err != nil {
				return fmt.Errorf("insert autonomy_config: %w", err)
			}
		} else {
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.autonomy_config (id, level, stopped, stopped_at, updated_at)
				VALUES (1, NULL, $1, $2, '-infinity'::timestamptz)`,
				p.Autonomy.Stopped, p.Autonomy.StoppedAt); err != nil {
				return fmt.Errorf("insert autonomy_config (stop-only): %w", err)
			}
		}
		for _, scope := range slices.Sorted(maps.Keys(p.Autonomy.Leases)) {
			l := p.Autonomy.Leases[scope]
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.autonomy_leases (scope, level, until_at, prev_level, updated_at)
				VALUES ($1, $2, $3, $4, now())`,
				scope, l.Level, ledgerTime(l.Until), l.Prev); err != nil {
				return fmt.Errorf("insert autonomy_lease %q: %w", scope, err)
			}
		}
		for _, scope := range slices.Sorted(maps.Keys(p.Autonomy.Breakers)) {
			b := p.Autonomy.Breakers[scope]
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.autonomy_breakers (scope, at, reason)
				VALUES ($1, $2, $3)`,
				scope, ledgerTime(b.At), b.Reason); err != nil {
				return fmt.Errorf("insert autonomy_breaker %q: %w", scope, err)
			}
		}
	}

	// 13. Journal entries
	for _, j := range p.Journal {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.journal_entries (at, kind, task_id, class, action, amount, pass, text, verifier_context)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			j.At, j.Kind, nullText(j.Bead), j.Class, j.Action, j.Amount, j.Pass, j.Text, j.VerifierContext); err != nil {
			return fmt.Errorf("insert journal_entry: %w", err)
		}
	}

	// 14. Question cards & milestones
	for _, c := range p.QuestionCards {
		raw, err := mustJSON(c)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.question_cards (
				task_id, version, hash, question, details, critical, class, class_reason,
				card_json, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,now())`,
			c.Bead, c.Version, c.Hash, c.Question, c.Details, c.Critical, c.Class, c.ClassReason,
			raw, ledgerTime(c.CreatedAt)); err != nil {
			return fmt.Errorf("insert question_card %s: %w", c.Bead, err)
		}
	}
	for _, m := range p.Milestones {
		var evRaw []byte
		if m.Evidence != nil {
			var err error
			if evRaw, err = mustJSON(m.Evidence); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.task_milestones (task_id, version, phase, status, summary, evidence_json, at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			m.Bead, m.Version, m.Phase, m.Status, m.Summary, evRaw, m.At); err != nil {
			return fmt.Errorf("insert task_milestone %s: %w", m.Bead, err)
		}
	}

	// 15. Worker messages & events
	for _, wm := range p.Messages {
		m := wm.Message
		raw, err := mustJSON(m)
		if err != nil {
			return err
		}
		var toTaskID any
		if m.To.Bead != "" && p.TaskSet[m.To.Bead] {
			toTaskID = m.To.Bead
		}
		var deliveredAt any
		if m.DeliveredAt != nil && !m.DeliveredAt.IsZero() {
			deliveredAt = normTime(*m.DeliveredAt)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.worker_messages (
				id, client_key, to_task_id, urgency, state, message_json, created_at, updated_at, delivered_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			m.ID, nullText(m.Key), toTaskID, m.Urgency, m.State, raw,
			ledgerTime(m.CreatedAt), ledgerTime(m.UpdatedAt), deliveredAt); err != nil {
			return fmt.Errorf("insert worker_message %s: %w", m.ID, err)
		}
		for _, ev := range wm.Events {
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.worker_message_events (message_id, at, state, transport, reason, by_actor)
				VALUES ($1,$2,$3,$4,$5,$6)`,
				m.ID, ledgerTime(ev.At), ev.State, ev.Transport, ev.Reason, ev.By); err != nil {
				return fmt.Errorf("insert worker_message_event %s: %w", m.ID, err)
			}
		}
	}

	// 16. Signals
	for _, sig := range p.Signals {
		var byRaw []byte
		if sig.By != nil {
			var err error
			if byRaw, err = mustJSON(sig.By); err != nil {
				return err
			}
		}
		evList := sig.Evidence
		if evList == nil {
			evList = []store.SignalEvidence{}
		}
		evRaw, err := mustJSON(evList)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.signals (
				signal_id, task_id, name, seq, value, source, by_json, evidence_json, note, expires_at, created_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
			sig.ID, sig.Bead, sig.Name, sig.Seq, sig.Value, sig.Source, byRaw, evRaw,
			sig.Note, sig.ExpiresAt, sig.At); err != nil {
			return fmt.Errorf("insert signal %s/%s#%d: %w", sig.Bead, sig.Name, sig.Seq, err)
		}
	}

	// 17. Resource leases & events
	for _, l := range p.Leases {
		var (
			leaseID  string
			holderID any
			state    string
			expires  any
			leaseRaw []byte
		)
		if l.Lease != nil {
			leaseID = l.Lease.ID
			if l.Lease.Holder.Bead != "" && p.TaskSet[l.Lease.Holder.Bead] {
				holderID = l.Lease.Holder.Bead
			}
			state = l.Lease.State
			if !l.Lease.ExpiresAt.IsZero() {
				expires = l.Lease.ExpiresAt
			}
			var err error
			if leaseRaw, err = mustJSON(l.Lease); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.resource_leases (
				resource, lease_id, holder_task_id, fencing, state, expires_at, lease_json, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,now())`,
			l.Resource, leaseID, holderID, l.Fencing, state, expires, leaseRaw); err != nil {
			return fmt.Errorf("insert resource_lease %s: %w", l.Resource, err)
		}
		for _, ev := range l.Events {
			evRaw, err := mustJSON(ev)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.resource_lease_events (
					resource, at, event, lease_id, holder_task_id, fencing, payload_json
				) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
				l.Resource, ledgerTime(ev.At), ev.Event, ev.Lease, ev.Holder, ev.Fencing, evRaw); err != nil {
				return fmt.Errorf("insert resource_lease_event %s: %w", l.Resource, err)
			}
		}
	}

	// 18. Watches
	for _, w := range p.Watches {
		cfgRaw, err := mustJSON(w)
		if err != nil {
			return err
		}
		var taskID any
		if w.Bead != "" && p.TaskSet[w.Bead] {
			taskID = w.Bead
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.watches (id, task_id, kind, status, config_json, next_check_at, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,now())`,
			w.ID, taskID, w.Kind, w.Status, cfgRaw, ledgerTime(w.NextCheck), ledgerTime(w.CreatedAt)); err != nil {
			return fmt.Errorf("insert watch %s: %w", w.ID, err)
		}
	}

	// 19. Timers
	for _, tm := range p.Timers {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.timers (id, task_id, due_at, status, reason, created_by, created_at, fired_at, canceled_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			tm.ID, nullText(tm.Bead), ledgerTime(tm.DueAt), tm.Status, tm.Reason, tm.CreatedBy,
			ledgerTime(tm.CreatedAt), tm.FiredAt, tm.CanceledAt); err != nil {
			return fmt.Errorf("insert timer %s: %w", tm.ID, err)
		}
	}

	// 20. Schedules
	if p.Schedules != nil {
		for _, name := range slices.Sorted(maps.Keys(p.Schedules.Schedules)) {
			ent := p.Schedules.Schedules[name]
			raw, err := mustJSON(ent)
			if err != nil {
				return err
			}
			var taskID any
			if ent.LastBeadID != "" && p.TaskSet[ent.LastBeadID] {
				taskID = ent.LastBeadID
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.schedule_runs (name, last_eval_at, last_outcome, last_task_id, state_json, updated_at)
				VALUES ($1,$2,$3,$4,$5,now())`,
				name, nullTime(ent.LastFiredAt), ent.LastOutcome, taskID, raw); err != nil {
				return fmt.Errorf("insert schedule_run %s: %w", name, err)
			}
		}
	}

	// 21. Snoozes
	for _, id := range slices.Sorted(maps.Keys(p.Snoozes)) {
		s := p.Snoozes[id]
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.task_snoozes (task_id, until_at, created_at, task_updated_at, asked_hash, reason)
			VALUES ($1,$2,$3,$4,$5,$6)`,
			id, ledgerTime(s.Until), ledgerTime(s.CreatedAt), nullTime(s.BeadUpdated), s.Asked, s.Reason); err != nil {
			return fmt.Errorf("insert task_snooze %s: %w", id, err)
		}
	}

	// 22. Source health
	for _, src := range slices.Sorted(maps.Keys(p.SourceHealth)) {
		sh := p.SourceHealth[src]
		state := sh.State
		if state == "" {
			state = store.SourceStateHealthy
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.source_health (
				source, state, last_ok_at, last_error_at, last_error, consecutive_failures, bookmark_frozen, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,now())`,
			src, state, sh.LastOKAt, sh.LastErrorAt, sh.LastError,
			max(0, sh.ConsecutiveFailures), sh.BookmarkFrozen); err != nil {
			return fmt.Errorf("insert source_health %s: %w", src, err)
		}
	}

	// 23. Execution plans & events
	for _, pl := range p.Plans {
		raw, err := mustJSON(pl.Plan)
		if err != nil {
			return err
		}
		var taskID any
		if pl.Plan.Bead != "" && p.TaskSet[pl.Plan.Bead] {
			taskID = pl.Plan.Bead
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.execution_plans (digest, task_id, actor, source, plan_json)
			VALUES ($1,$2,$3,$4,$5)`,
			pl.Digest, taskID, pl.Plan.Actor, pl.Plan.Source, raw); err != nil {
			return fmt.Errorf("insert execution_plan %s: %w", pl.Digest, err)
		}
		for _, ev := range pl.Events {
			evRaw, err := mustJSON(ev)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.execution_plan_events (digest, at, kind, payload_json)
				VALUES ($1,$2,$3,$4)`,
				pl.Digest, ledgerTime(ev.At), ev.Kind, evRaw); err != nil {
				return fmt.Errorf("insert execution_plan_event %s: %w", pl.Digest, err)
			}
		}
	}

	// 24. Workflows & events
	for _, wf := range p.Workflows {
		raw, err := mustJSON(wf.Spec)
		if err != nil {
			return err
		}
		var taskID any
		if wf.Spec.Bead != "" && p.TaskSet[wf.Spec.Bead] {
			taskID = wf.Spec.Bead
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.workflows (id, task_id, digest, spec_json, created_at)
			VALUES ($1,$2,$3,$4,$5)`,
			wf.Spec.ID, taskID, wf.Spec.Digest, raw, ledgerTime(wf.Spec.Created)); err != nil {
			return fmt.Errorf("insert workflow %s: %w", wf.Spec.ID, err)
		}
		for _, ev := range wf.Events {
			evRaw, err := mustJSON(ev)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.workflow_events (workflow_id, at, kind, payload_json)
				VALUES ($1,$2,$3,$4)`,
				wf.Spec.ID, ledgerTime(ev.At), ev.Kind, evRaw); err != nil {
				return fmt.Errorf("insert workflow_event %s: %w", wf.Spec.ID, err)
			}
		}
	}

	// 25. Councils & members
	for _, c := range p.Councils {
		raw, err := mustJSON(c)
		if err != nil {
			return err
		}
		var taskID any
		if c.Bead != "" && p.TaskSet[c.Bead] {
			taskID = c.Bead
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.councils (id, task_id, panel, phase, state_json, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			c.Bead, taskID, c.Panel, c.Phase, raw, ledgerTime(c.StartedAt), ledgerTime(c.UpdatedAt)); err != nil {
			return fmt.Errorf("insert council %s: %w", c.Bead, err)
		}
		for _, m := range c.Members {
			mRaw, err := mustJSON(m)
			if err != nil {
				return err
			}
			var helperID any
			if m.HelperBead != "" && p.TaskSet[m.HelperBead] {
				helperID = m.HelperBead
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.council_members (council_id, role, label, helper_task_id, status, member_json)
				VALUES ($1,$2,$3,$4,$5,$6)`,
				c.Bead, m.Role, m.Label, helperID, m.Status, mRaw); err != nil {
				return fmt.Errorf("insert council_member %s/%s: %w", c.Bead, m.Role, err)
			}
		}
	}

	// 26. Tap used nonces (D9: never tap/secret)
	for _, nonce := range slices.Sorted(maps.Keys(p.TapUsedNonces)) {
		exp := time.Unix(p.TapUsedNonces[nonce], 0).UTC()
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.tap_used_nonces (nonce, expires_at, consumed_at)
			VALUES ($1, $2, $3)`, nonce, exp, p.Now); err != nil {
			return fmt.Errorf("insert tap_used_nonce: %w", err)
		}
	}

	// 27-30. Singleton JSON documents
	if p.NotifyStatus != nil {
		raw, err := mustJSON(p.NotifyStatus)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.notify_deliveries (id, version, state_json, updated_at)
			VALUES (1, $1, $2, now())`, p.NotifyStatus.Version, raw); err != nil {
			return fmt.Errorf("insert notify_deliveries: %w", err)
		}
	}
	if p.DesktopJournal != nil {
		raw, err := mustJSON(p.DesktopJournal)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.desktop_notifications (id, version, journal_json, updated_at)
			VALUES (1, $1, $2, now())`, p.DesktopJournal.Version, raw); err != nil {
			return fmt.Errorf("insert desktop_notifications: %w", err)
		}
	}
	if p.InboxRunner != nil {
		raw, err := mustJSON(p.InboxRunner)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.inbox_runner_state (id, version, state_json, updated_at)
			VALUES (1, $1, $2, now())`, p.InboxRunner.Version, raw); err != nil {
			return fmt.Errorf("insert inbox_runner_state: %w", err)
		}
	}
	if p.DigestState != nil {
		raw, err := mustJSON(p.DigestState)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.digest_state (id, at, state_json, updated_at)
			VALUES (1, $1, $2, now())`, nullTime(p.DigestState.At), raw); err != nil {
			return fmt.Errorf("insert digest_state: %w", err)
		}
	}

	// 31. Layer-2 decisions
	for _, d := range p.Layer2Decisions {
		dlgRaw, err := mustJSON(d.Dialog)
		if err != nil {
			return err
		}
		var ansRaw []byte
		if d.Answer != nil {
			if ansRaw, err = mustJSON(d.Answer); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.layer2_decisions (hash, dialog_json, answer_json, raised_count, raised_at, last_raised_at)
			VALUES ($1,$2,$3,$4,$5,$6)`,
			d.Hash, dlgRaw, ansRaw, d.Raised, ledgerTime(d.RaisedAt), ledgerTime(d.LastRaisedAt)); err != nil {
			return fmt.Errorf("insert layer2_decision %s: %w", d.Hash, err)
		}
	}
	return nil
}

func recordImportRunTx(ctx context.Context, tx pgx.Tx, rep ImportReport) error {
	countsRaw, err := mustJSON(rep.TableCounts)
	if err != nil {
		return err
	}
	hashesRaw, err := mustJSON(rep.ParityHashes)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.store_import_runs (
			source_beads_fingerprint, source_state_fingerprint,
			table_counts_json, parity_hashes_json, schema_epoch, verified, started_at, completed_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		rep.BeadsFingerprint.Digest, rep.StateFingerprint.Digest,
		countsRaw, hashesRaw, rep.SchemaEpoch, rep.Verified, rep.StartedAt, rep.CompletedAt); err != nil {
		return fmt.Errorf("insert qm_core.store_import_runs: %w", err)
	}
	return nil
}

func checkedU64(v uint64, field string) (int64, error) {
	if v > math.MaxInt64 {
		return 0, fmt.Errorf("%w: %s %d exceeds BIGINT", store.ErrInvalidInput, field, v)
	}
	return int64(v), nil
}

func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return normTime(t)
}

func nonNilStrs(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func mustJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal json: %v", store.ErrInvalidInput, err)
	}
	return b, nil
}

func mustJSONOrNull(v any) (any, error) {
	b, err := mustJSON(v)
	if err != nil {
		return nil, err
	}
	if string(b) == "null" {
		return nil, nil
	}
	return b, nil
}
