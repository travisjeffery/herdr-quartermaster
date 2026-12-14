package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

type divergenceDomainSpec struct {
	Name         string
	Table        string
	NoiseDefault bool
	Ordered      bool
}

var divergenceInfraMetadataTables = []string{
	"qm_core.schema_migrations",
	"qm_core.store_identity",
	"qm_core.store_import_runs",
	"qm_core.store_incarnation",
}

// divergenceDomainSpecs enumerates every PostgreSQL data domain covered by
// post-cutover divergence detection in deterministic canonical order.
// qm_core.ticker_meta is split into ticker_heartbeat (allowlisted noise) and
// ticker_state (substantive non-heartbeat ticker state).
var divergenceDomainSpecs = []divergenceDomainSpec{
	// Core task graph & memories (qm_core)
	{Name: "tasks", Table: "qm_core.tasks"},
	{Name: "task_notes", Table: "qm_core.task_notes"},
	{Name: "task_labels", Table: "qm_core.task_labels"},
	{Name: "task_dependencies", Table: "qm_core.task_dependencies"},
	{Name: "memories", Table: "qm_core.memories"},

	// Events & operational tables (qm_core)
	{Name: "events", Table: "qm_core.events"},
	{Name: "event_log_meta", Table: "qm_core.event_log_meta"},
	{Name: "delegations", Table: "qm_core.delegations"},
	{Name: "delegation_events", Table: "qm_core.delegation_events", Ordered: true},
	{Name: "jobs", Table: "qm_core.jobs"},
	{Name: "job_events", Table: "qm_core.job_events", Ordered: true},
	{Name: "job_answer_claims", Table: "qm_core.job_answer_claims"},
	{Name: "task_holds", Table: "qm_core.task_holds"},
	{Name: "idempotency_keys", Table: "qm_core.idempotency_keys"},
	{Name: "outbox_messages", Table: "qm_core.outbox_messages", Ordered: true},
	{Name: "outbox_channel_cursors", Table: "qm_core.outbox_channel_cursors"},
	{Name: "outbox_ledger_entries", Table: "qm_core.outbox_ledger_entries"},
	{Name: "review_loops", Table: "qm_core.review_loops"},
	{Name: "review_rounds", Table: "qm_core.review_rounds"},
	{Name: "verify_marks", Table: "qm_core.verify_marks"},
	{Name: "verify_repos", Table: "qm_core.verify_repos"},
	{Name: "distill_proposals", Table: "qm_core.distill_proposals"},
	{Name: "distill_scan_state", Table: "qm_core.distill_scan_state"},
	{Name: "friction_reports", Table: "qm_core.friction_reports", Ordered: true},
	{Name: "inbox_items", Table: "qm_core.inbox_items"},
	{Name: "desk_events", Table: "qm_core.desk_events"},
	{Name: "desk_escalations", Table: "qm_core.desk_escalations"},
	{Name: "desk_cursors", Table: "qm_core.desk_cursors"},
	{Name: "ticker_heartbeat", Table: "qm_core.ticker_meta", NoiseDefault: true},
	{Name: "ticker_state", Table: "qm_core.ticker_meta"},
	{Name: "ticker_snapshots", Table: "qm_core.ticker_snapshots"},
	{Name: "autonomy_config", Table: "qm_core.autonomy_config"},
	{Name: "autonomy_leases", Table: "qm_core.autonomy_leases"},
	{Name: "autonomy_breakers", Table: "qm_core.autonomy_breakers"},
	{Name: "journal_entries", Table: "qm_core.journal_entries", Ordered: true},
	{Name: "question_cards", Table: "qm_core.question_cards"},
	{Name: "task_milestones", Table: "qm_core.task_milestones", Ordered: true},
	{Name: "worker_messages", Table: "qm_core.worker_messages"},
	{Name: "worker_message_events", Table: "qm_core.worker_message_events", Ordered: true},
	{Name: "signals", Table: "qm_core.signals"},
	{Name: "resource_leases", Table: "qm_core.resource_leases"},
	{Name: "resource_lease_events", Table: "qm_core.resource_lease_events", Ordered: true},
	{Name: "watches", Table: "qm_core.watches"},
	{Name: "timers", Table: "qm_core.timers"},
	{Name: "schedule_runs", Table: "qm_core.schedule_runs"},
	{Name: "task_snoozes", Table: "qm_core.task_snoozes"},
	{Name: "source_health", Table: "qm_core.source_health", NoiseDefault: true},
	{Name: "execution_plans", Table: "qm_core.execution_plans"},
	{Name: "execution_plan_events", Table: "qm_core.execution_plan_events", Ordered: true},
	{Name: "workflows", Table: "qm_core.workflows"},
	{Name: "workflow_events", Table: "qm_core.workflow_events", Ordered: true},
	{Name: "councils", Table: "qm_core.councils"},
	{Name: "council_members", Table: "qm_core.council_members"},
	{Name: "tap_used_nonces", Table: "qm_core.tap_used_nonces"},
	{Name: "notify_deliveries", Table: "qm_core.notify_deliveries"},
	{Name: "desktop_notifications", Table: "qm_core.desktop_notifications"},
	{Name: "inbox_runner_state", Table: "qm_core.inbox_runner_state"},
	{Name: "digest_state", Table: "qm_core.digest_state"},
	{Name: "layer2_decisions", Table: "qm_core.layer2_decisions"},
	{Name: "restore_barriers", Table: "qm_core.restore_barriers"},
	{Name: "tap_nonce_windows", Table: "qm_core.tap_nonce_windows"},

	// WaitAuthority tables (qm_auth)
	{Name: "auth_installations", Table: "qm_auth.installations"},
	{Name: "auth_commits", Table: "qm_auth.commits"},
	{Name: "auth_task_authority", Table: "qm_auth.task_authority"},
	{Name: "auth_decisions", Table: "qm_auth.decisions"},
	{Name: "auth_receipts", Table: "qm_auth.receipts"},
	{Name: "auth_targets", Table: "qm_auth.targets"},
	{Name: "auth_effect_slots", Table: "qm_auth.effect_slots"},
	{Name: "auth_used_child_instances", Table: "qm_auth.used_child_instances"},
	{Name: "auth_obligations", Table: "qm_auth.obligations"},
	{Name: "auth_challenges", Table: "qm_auth.challenges"},
	{Name: "auth_submissions", Table: "qm_auth.submissions"},
	{Name: "auth_deliveries", Table: "qm_auth.deliveries"},
	{Name: "auth_cancellations", Table: "qm_auth.cancellations"},
	{Name: "auth_idempotency_keys", Table: "qm_auth.idempotency_keys"},
	{Name: "auth_close_proofs", Table: "qm_auth.close_proofs", Ordered: true},
	{Name: "auth_verifier_verdicts", Table: "qm_auth.verifier_verdicts"},
	{Name: "auth_audit_log", Table: "qm_auth.audit_log", Ordered: true},
	{Name: "auth_outbox", Table: "qm_auth.outbox"},
}

// DefaultNoiseAllowlistDomains returns the sorted list of built-in
// health/heartbeat noise domains allowed by default and reported separately.
func DefaultNoiseAllowlistDomains() []string {
	var out []string
	for _, spec := range divergenceDomainSpecs {
		if spec.NoiseDefault {
			out = append(out, spec.Name)
		}
	}
	sort.Strings(out)
	return out
}

// AllDivergenceDomains returns every known divergence domain name in canonical order.
func AllDivergenceDomains() []string {
	out := make([]string, len(divergenceDomainSpecs))
	for i, spec := range divergenceDomainSpecs {
		out[i] = spec.Name
	}
	return out
}

// DivergenceCoveredTables maps every schema-qualified PostgreSQL data table to
// the divergence domain name(s) that inspect it.
func DivergenceCoveredTables() map[string][]string {
	out := make(map[string][]string, len(divergenceDomainSpecs))
	for _, spec := range divergenceDomainSpecs {
		out[spec.Table] = append(out[spec.Table], spec.Name)
	}
	return out
}

// DivergenceInfraTables returns the schema-qualified store metadata tables that
// are checked as part of store identity / import baseline verification rather
// than row-diffed as business domains.
func DivergenceInfraTables() []string {
	return slices.Clone(divergenceInfraMetadataTables)
}

func resolveDivergenceAllowlist(extra []string, noDefault bool) (map[string]bool, []string, error) {
	known := make(map[string]bool, len(divergenceDomainSpecs))
	for _, spec := range divergenceDomainSpecs {
		known[spec.Name] = true
	}
	allowed := map[string]bool{}
	if !noDefault {
		for _, spec := range divergenceDomainSpecs {
			if spec.NoiseDefault {
				allowed[spec.Name] = true
			}
		}
	}
	for _, raw := range extra {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if !known[name] {
			return nil, nil, fmt.Errorf("%w: unknown divergence allowlist domain %q", store.ErrInvalidInput, name)
		}
		allowed[name] = true
	}
	sorted := slices.Sorted(maps.Keys(allowed))
	if sorted == nil {
		sorted = []string{}
	}
	return allowed, sorted, nil
}

// LegacyBDBeadsReader reads tasks, ready IDs, and memories from a legacy .beads
// directory using strictly read-only `bd --readonly` invocations while skipping
// any Quartermaster compatibility shim on PATH and optionally scrubbing ambient
// BEADS_* / BD_* environment variables.
type LegacyBDBeadsReader struct {
	BeadsDir        string
	BDBin           string
	ScrubAmbientEnv bool
}

// NewLegacyBDBeadsReader constructs a safe read-only legacy bd BeadsReader.
func NewLegacyBDBeadsReader(beadsDir, bdBin string, scrubAmbientEnv bool) *LegacyBDBeadsReader {
	return &LegacyBDBeadsReader{
		BeadsDir:        strings.TrimSpace(beadsDir),
		BDBin:           strings.TrimSpace(bdBin),
		ScrubAmbientEnv: scrubAmbientEnv,
	}
}

func readFileHeader(path string, maxBytes int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, maxBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return buf[:n], nil
}

func resolveLegacyBDBin(explicit string) (string, error) {
	if explicit = strings.TrimSpace(explicit); explicit != "" {
		return explicit, nil
	}
	sawShim := false
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, "bd")
		fi, err := os.Stat(cand)
		if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
			continue
		}
		if sample, err := readFileHeader(cand, 4096); err == nil {
			if bytes.Contains(sample, []byte("quartermaster shim")) {
				sawShim = true
				continue
			}
		}
		return cand, nil
	}
	if sawShim {
		return "", fmt.Errorf("legacy bd binary not found on PATH (only quartermaster bd shim present)")
	}
	return "", fmt.Errorf("legacy bd binary not found on PATH: %w", exec.ErrNotFound)
}

func (r *LegacyBDBeadsReader) runBD(ctx context.Context, args ...string) ([]byte, error) {
	bin, err := resolveLegacyBDBin(r.BDBin)
	if err != nil {
		return nil, err
	}
	full := append([]string{"--readonly"}, args...)
	cmd := exec.CommandContext(ctx, bin, full...)
	env := os.Environ()
	filtered := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "QUARTERMASTER_STORE=") || strings.HasPrefix(kv, "BEADS_DIR=") {
			continue
		}
		if r.ScrubAmbientEnv && (strings.HasPrefix(kv, "BEADS_") || strings.HasPrefix(kv, "BD_")) {
			continue
		}
		filtered = append(filtered, kv)
	}
	if r.BeadsDir != "" {
		filtered = append(filtered, "BEADS_DIR="+r.BeadsDir)
	}
	filtered = append(filtered, "QUARTERMASTER_STORE=legacy")
	cmd.Env = filtered
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("bd %s: %w: %s", strings.Join(full, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// Fingerprint captures the integrity fingerprint of BeadsDir.
func (r *LegacyBDBeadsReader) Fingerprint(_ context.Context) (BeadsFingerprint, error) {
	return CaptureBeadsDirFingerprint(r.BeadsDir, "", "")
}

// Read loads all tasks, ready task IDs, and memories strictly read-only.
func (r *LegacyBDBeadsReader) Read(ctx context.Context) (BeadsData, error) {
	listOut, err := r.runBD(ctx, "list", "--all", "--limit", "0", "--json")
	if err != nil {
		return BeadsData{}, err
	}
	tasks, err := decodeBDTaskList(listOut)
	if err != nil {
		return BeadsData{}, fmt.Errorf("decode bd list: %w", err)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })

	readyOut, err := r.runBD(ctx, "ready", "--limit", "0", "--json")
	if err != nil {
		return BeadsData{}, err
	}
	readyTasks, err := decodeBDTaskList(readyOut)
	if err != nil {
		return BeadsData{}, fmt.Errorf("decode bd ready: %w", err)
	}
	sortReadyTasks(readyTasks)
	readyIDs := make([]string, 0, len(readyTasks))
	for _, rt := range readyTasks {
		if rt.ID != "" {
			readyIDs = append(readyIDs, rt.ID)
		}
	}

	memOut, err := r.runBD(ctx, "memories", "--json")
	if err != nil {
		return BeadsData{}, err
	}
	memories, err := decodeBDMemories(memOut)
	if err != nil {
		return BeadsData{}, fmt.Errorf("decode bd memories: %w", err)
	}

	return BeadsData{
		BackendMode: "bd-cli",
		Tasks:       tasks,
		ReadyIDs:    readyIDs,
		Memories:    memories,
	}, nil
}

type verifiedImportRun struct {
	ID                     int64
	SourceBeadsFingerprint string
	SourceStateFingerprint string
	TableCounts            map[string]int
	ParityHashes           map[string]string
	SchemaEpoch            int64
	StartedAt              time.Time
	CompletedAt            time.Time
}

type orderedRow struct {
	Label string
	Hash  string
}

type domainSnapshot struct {
	Keyed   map[string]string
	Ordered map[string][]orderedRow
}

// DetectDivergence executes a strictly read-only post-cutover divergence check
// comparing every PostgreSQL data domain against the verified import baseline
// recorded in qm_core.store_import_runs and reconstructed from the frozen legacy
// source.
func DetectDivergence(ctx context.Context, db *postgres.DB, opts DivergenceOptions) (DivergenceReport, error) {
	if db == nil || db.Pool() == nil {
		return DivergenceReport{}, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	checkedAt := normTime(nowFn())

	allowedSet, allowlist, err := resolveDivergenceAllowlist(opts.AllowDomains, opts.NoDefaultAllowlist)
	if err != nil {
		return DivergenceReport{}, err
	}

	rep := DivergenceReport{
		CheckedAt: checkedAt,
		Allowlist: allowlist,
	}

	tx, err := db.Pool().BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return rep, fmt.Errorf("%w: begin read-only divergence tx: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	// 1. Verify schemas exist and connected role has full read access across
	// both qm_core and qm_auth.
	var role string
	var hasCore, hasAuth, canCore, canAuth bool
	if err := tx.QueryRow(ctx, `
		SELECT current_user,
		       EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_core'),
		       EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_auth'),
		       CASE WHEN EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_core')
		            THEN has_schema_privilege(current_user, 'qm_core', 'USAGE') ELSE FALSE END,
		       CASE WHEN EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_auth')
		            THEN has_schema_privilege(current_user, 'qm_auth', 'USAGE') ELSE FALSE END`).
		Scan(&role, &hasCore, &hasAuth, &canCore, &canAuth); err != nil {
		return rep, fmt.Errorf("check PostgreSQL role privileges: %w", err)
	}
	rep.Role = role
	if !hasCore || !hasAuth {
		return rep, fmt.Errorf("%w: PostgreSQL store schemas are not initialized", ErrNoVerifiedImportBaseline)
	}
	if !canCore || !canAuth {
		return rep, fmt.Errorf("%w: PostgreSQL role %q lacks read access to qm_core and qm_auth (use the default cluster admin role or --user qm_backup)", store.ErrUnauthorized, role)
	}

	// 2. Load store_identity and the latest verified store_import_runs baseline.
	hasIdentity, err := tableExistsTx(ctx, tx, "qm_core.store_identity")
	if err != nil {
		return rep, fmt.Errorf("check qm_core.store_identity presence: %w", err)
	}
	if !hasIdentity {
		return rep, fmt.Errorf("%w: qm_core.store_identity table is absent", ErrNoVerifiedImportBaseline)
	}
	var instID, lineage string
	var curEpoch int64
	if err := tx.QueryRow(ctx, `SELECT installation_id, history_lineage, schema_epoch FROM qm_core.store_identity WHERE id = 1`).
		Scan(&instID, &lineage, &curEpoch); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return rep, fmt.Errorf("%w: qm_core.store_identity row is absent", ErrNoVerifiedImportBaseline)
		}
		return rep, fmt.Errorf("query qm_core.store_identity: %w", err)
	}

	hasImportRuns, err := tableExistsTx(ctx, tx, "qm_core.store_import_runs")
	if err != nil {
		return rep, fmt.Errorf("check qm_core.store_import_runs presence: %w", err)
	}
	if !hasImportRuns {
		return rep, ErrNoVerifiedImportBaseline
	}
	run, err := loadLatestVerifiedImportRunTx(ctx, tx)
	if err != nil {
		return rep, err
	}
	rep.Baseline = ImportBaselineInfo{
		ImportRunID:         run.ID,
		InstallationID:      instID,
		HistoryLineage:      lineage,
		ImportSchemaEpoch:   run.SchemaEpoch,
		CurrentSchemaEpoch:  curEpoch,
		StartedAt:           run.StartedAt,
		CompletedAt:         run.CompletedAt,
		ExpectedBeadsDigest: run.SourceBeadsFingerprint,
		ExpectedStateDigest: run.SourceStateFingerprint,
	}
	if curEpoch != run.SchemaEpoch {
		return rep, fmt.Errorf("%w: qm_core.store_identity.schema_epoch=%d differs from verified import run %d schema_epoch=%d",
			ErrBaselineMismatch, curEpoch, run.ID, run.SchemaEpoch)
	}

	// 3. Resolve legacy BeadsReader and capture pre-read fingerprints.
	beadsReader := opts.BeadsReader
	if beadsReader == nil && strings.TrimSpace(opts.FromBeads) != "" {
		beadsReader = NewLegacyBDBeadsReader(opts.FromBeads, opts.BDBin, opts.ScrubBeadsEnv)
	}
	var preBeadsFP BeadsFingerprint
	if beadsReader != nil {
		preBeadsFP, err = beadsReader.Fingerprint(ctx)
		if err != nil {
			return rep, fmt.Errorf("pre-read legacy beads fingerprint: %w", err)
		}
	} else {
		preBeadsFP, err = CaptureBeadsDirFingerprint(opts.FromBeads, "", "")
		if err != nil {
			return rep, fmt.Errorf("pre-read legacy beads fingerprint: %w", err)
		}
	}
	preStateFP, err := CaptureStateFingerprint(opts.FromState)
	if err != nil {
		return rep, fmt.Errorf("pre-read legacy state fingerprint: %w", err)
	}
	rep.Baseline.ObservedBeadsDigest = preBeadsFP.Digest
	rep.Baseline.ObservedStateDigest = preStateFP.Digest
	rep.Baseline.BeadsFingerprintMatch = (preBeadsFP.Digest == run.SourceBeadsFingerprint)
	rep.Baseline.StateFingerprintMatch = (preStateFP.Digest == run.SourceStateFingerprint)

	// 4. Read legacy source strictly read-only and verify no mid-read mutation.
	var beadsData BeadsData
	if beadsReader != nil {
		beadsData, err = beadsReader.Read(ctx)
		if err != nil {
			return rep, fmt.Errorf("read legacy beads baseline: %w", err)
		}
	}
	stateData, err := ReadStateDir(opts.FromState)
	if err != nil {
		return rep, fmt.Errorf("read legacy state baseline: %w", err)
	}
	checkOpts := Options{FromBeads: opts.FromBeads, FromState: opts.FromState}
	if err := checkSourceUnchanged(ctx, beadsReader, checkOpts, preBeadsFP, preStateFP); err != nil {
		return rep, err
	}

	// 5. Reconstruct deterministic import plan anchored at run.StartedAt and
	// prove that it matches store_import_runs counts, parity hashes, and
	// (unless --from-snapshot) source fingerprints.
	plan, err := buildImportPlan(beadsData, stateData, Options{
		FromBeads:      opts.FromBeads,
		FromState:      opts.FromState,
		InstallationID: instID,
		HistoryLineage: lineage,
	}, run.StartedAt)
	if err != nil {
		return rep, fmt.Errorf("build baseline plan: %w", err)
	}
	if err := verifyPlanMatchesImportRun(plan, run); err != nil {
		return rep, err
	}
	rep.Baseline.BaselineParityVerified = true

	if !opts.FromSnapshot && (!rep.Baseline.BeadsFingerprintMatch || !rep.Baseline.StateFingerprintMatch) {
		var parts []string
		if !rep.Baseline.BeadsFingerprintMatch {
			parts = append(parts, fmt.Sprintf("beads fingerprint %s != expected %s", preBeadsFP.Digest, run.SourceBeadsFingerprint))
		}
		if !rep.Baseline.StateFingerprintMatch {
			parts = append(parts, fmt.Sprintf("state fingerprint %s != expected %s", preStateFP.Digest, run.SourceStateFingerprint))
		}
		return rep, fmt.Errorf("%w: %s (pass --from-snapshot only if comparing against a copied offline snapshot whose file mtimes changed)",
			ErrBaselineMismatch, strings.Join(parts, "; "))
	}

	// 6. Build per-domain baseline snapshots and load current PostgreSQL state
	// inside the single REPEATABLE READ READ ONLY transaction.
	baseSnaps, err := buildBaselineDomainSnapshots(plan, lineage)
	if err != nil {
		return rep, fmt.Errorf("build baseline domain snapshots: %w", err)
	}
	pgSnaps, err := loadPGDomainSnapshotsTx(ctx, tx, plan, run.SchemaEpoch)
	if err != nil {
		return rep, fmt.Errorf("load PostgreSQL domain snapshots: %w", err)
	}

	// 7. Compute exact per-domain creates/updates/deletes and separate
	// substantive operational divergence from allowlisted noise.
	rep.Domains = make([]DomainDivergence, 0, len(divergenceDomainSpecs))
	summary := DivergenceSummary{TotalDomains: len(divergenceDomainSpecs)}

	for _, spec := range divergenceDomainSpecs {
		baseSnap := baseSnaps[spec.Name]
		currSnap := pgSnaps[spec.Name]

		var (
			baseCount, currCount      int
			created, updated, deleted []string
		)
		if spec.Ordered {
			baseCount, currCount, created, updated, deleted = diffOrderedDomain(baseSnap.Ordered, currSnap.Ordered)
		} else {
			baseCount, currCount, created, updated, deleted = diffKeyedDomain(baseSnap.Keyed, currSnap.Keyed)
		}

		diverged := len(created) > 0 || len(updated) > 0 || len(deleted) > 0
		isAllowlisted := allowedSet[spec.Name]
		dd := DomainDivergence{
			Domain:       spec.Name,
			Table:        spec.Table,
			Allowlisted:  isAllowlisted,
			NoiseDefault: spec.NoiseDefault,
			Diverged:     diverged,
			BaselineRows: baseCount,
			CurrentRows:  currCount,
			CreatedCount: len(created),
			UpdatedCount: len(updated),
			DeletedCount: len(deleted),
			Created:      created,
			Updated:      updated,
			Deleted:      deleted,
		}
		rep.Domains = append(rep.Domains, dd)

		if !diverged {
			summary.UnchangedDomains++
			continue
		}
		if isAllowlisted {
			rep.AllowlistedDomains = append(rep.AllowlistedDomains, dd)
			summary.AllowlistedDivergedCount++
			summary.AllowlistedDivergedNames = append(summary.AllowlistedDivergedNames, spec.Name)
			summary.AllowlistedRowsCreated += dd.CreatedCount
			summary.AllowlistedRowsUpdated += dd.UpdatedCount
			summary.AllowlistedRowsDeleted += dd.DeletedCount
		} else {
			rep.SubstantiveDomains = append(rep.SubstantiveDomains, dd)
			summary.SubstantiveDivergedCount++
			summary.SubstantiveDivergedNames = append(summary.SubstantiveDivergedNames, spec.Name)
			summary.SubstantiveRowsCreated += dd.CreatedCount
			summary.SubstantiveRowsUpdated += dd.UpdatedCount
			summary.SubstantiveRowsDeleted += dd.DeletedCount
		}
	}

	rep.Summary = summary
	rep.HasSubstantiveDrift = summary.SubstantiveDivergedCount > 0
	rep.HasAllowlistedNoise = summary.AllowlistedDivergedCount > 0
	rep.OK = !rep.HasSubstantiveDrift
	return rep, nil
}

func loadLatestVerifiedImportRunTx(ctx context.Context, tx pgx.Tx) (verifiedImportRun, error) {
	var (
		run        verifiedImportRun
		countsRaw  []byte
		hashesRaw  []byte
		completed  *time.Time
		startedRaw time.Time
	)
	err := tx.QueryRow(ctx, `
		SELECT id, source_beads_fingerprint, source_state_fingerprint,
		       table_counts_json, parity_hashes_json, schema_epoch, started_at, completed_at
		FROM qm_core.store_import_runs
		WHERE verified
		ORDER BY id DESC
		LIMIT 1`).Scan(
		&run.ID, &run.SourceBeadsFingerprint, &run.SourceStateFingerprint,
		&countsRaw, &hashesRaw, &run.SchemaEpoch, &startedRaw, &completed,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return verifiedImportRun{}, ErrNoVerifiedImportBaseline
		}
		return verifiedImportRun{}, fmt.Errorf("query qm_core.store_import_runs: %w", err)
	}
	if completed == nil || completed.IsZero() {
		return verifiedImportRun{}, fmt.Errorf("%w: import run %d has no completed_at timestamp", ErrNoVerifiedImportBaseline, run.ID)
	}
	run.StartedAt = normTime(startedRaw)
	run.CompletedAt = normTime(*completed)
	if err := json.Unmarshal(countsRaw, &run.TableCounts); err != nil {
		return verifiedImportRun{}, fmt.Errorf("%w: decode store_import_runs.table_counts_json: %v", store.ErrCorrupt, err)
	}
	if err := json.Unmarshal(hashesRaw, &run.ParityHashes); err != nil {
		return verifiedImportRun{}, fmt.Errorf("%w: decode store_import_runs.parity_hashes_json: %v", store.ErrCorrupt, err)
	}
	return run, nil
}

func verifyPlanMatchesImportRun(plan *importPlan, run verifiedImportRun) error {
	if len(run.TableCounts) == 0 || len(run.ParityHashes) == 0 {
		return fmt.Errorf("%w: verified import run %d lacks recorded table_counts_json or parity_hashes_json", ErrBaselineMismatch, run.ID)
	}
	var mismatches []string
	allCountKeys := map[string]bool{}
	for k := range plan.TableCounts {
		allCountKeys[k] = true
	}
	for k := range run.TableCounts {
		allCountKeys[k] = true
	}
	for _, k := range slices.Sorted(maps.Keys(allCountKeys)) {
		got, hasGot := plan.TableCounts[k]
		want, hasWant := run.TableCounts[k]
		if hasGot != hasWant || got != want {
			mismatches = append(mismatches, fmt.Sprintf("count %s: source=%d baseline=%d", k, got, want))
		}
	}

	allHashKeys := map[string]bool{}
	for k := range plan.ParityHashes {
		allHashKeys[k] = true
	}
	for k := range run.ParityHashes {
		allHashKeys[k] = true
	}
	for _, k := range slices.Sorted(maps.Keys(allHashKeys)) {
		got, hasGot := plan.ParityHashes[k]
		want, hasWant := run.ParityHashes[k]
		if hasGot != hasWant || got != want {
			mismatches = append(mismatches, fmt.Sprintf("hash %s mismatch", k))
		}
	}

	if len(mismatches) > 0 {
		return fmt.Errorf("%w: %s", ErrBaselineMismatch, strings.Join(mismatches, "; "))
	}
	return nil
}

func isValidImportEventEpoch(epoch string, schemaEpoch int64, legacyEpoch string) bool {
	if epoch == "" {
		return false
	}
	prefix := fmt.Sprintf("ep-imp%d-", schemaEpoch)
	if !strings.HasPrefix(epoch, prefix) {
		return false
	}
	if legacyEpoch != "" && epoch == legacyEpoch {
		return false
	}
	return true
}

func diffKeyedDomain(base, curr map[string]string) (baseCount, currCount int, created, updated, deleted []string) {
	baseCount = len(base)
	currCount = len(curr)
	for k, ch := range curr {
		bh, ok := base[k]
		if !ok {
			created = append(created, k)
		} else if bh != ch {
			updated = append(updated, k)
		}
	}
	for k := range base {
		if _, ok := curr[k]; !ok {
			deleted = append(deleted, k)
		}
	}
	sort.Strings(created)
	sort.Strings(updated)
	sort.Strings(deleted)
	return baseCount, currCount, created, updated, deleted
}

func diffOrderedDomain(base, curr map[string][]orderedRow) (baseCount, currCount int, created, updated, deleted []string) {
	groups := map[string]bool{}
	for g, rows := range base {
		groups[g] = true
		baseCount += len(rows)
	}
	for g, rows := range curr {
		groups[g] = true
		currCount += len(rows)
	}
	for _, g := range slices.Sorted(maps.Keys(groups)) {
		c, u, d := diffOrderedSequence(g, base[g], curr[g])
		created = append(created, c...)
		updated = append(updated, u...)
		deleted = append(deleted, d...)
	}
	return baseCount, currCount, created, updated, deleted
}

func formatOrderedKey(group string, idx int, singleRow bool, row orderedRow) string {
	if row.Label != "" {
		return row.Label
	}
	if group == "" {
		return fmt.Sprintf("#%d", idx+1)
	}
	if singleRow {
		return group
	}
	return fmt.Sprintf("%s#%d", group, idx+1)
}

func diffOrderedSequence(group string, base, curr []orderedRow) (created, updated, deleted []string) {
	singleRow := len(base) <= 1 && len(curr) <= 1

	// Strip identical prefix and suffix in O(N).
	prefix := 0
	for prefix < len(base) && prefix < len(curr) && base[prefix].Hash == curr[prefix].Hash {
		prefix++
	}
	baseEnd := len(base)
	currEnd := len(curr)
	for baseEnd > prefix && currEnd > prefix && base[baseEnd-1].Hash == curr[currEnd-1].Hash {
		baseEnd--
		currEnd--
	}

	bMid := base[prefix:baseEnd]
	cMid := curr[prefix:currEnd]
	if len(bMid) == 0 && len(cMid) == 0 {
		return nil, nil, nil
	}

	const maxLCSWindow = 1000
	if len(bMid) <= maxLCSWindow && len(cMid) <= maxLCSWindow {
		return diffOrderedMiddleLCS(group, prefix, singleRow, bMid, cMid)
	}
	return diffOrderedMiddleBag(group, prefix, singleRow, bMid, cMid)
}

func diffOrderedMiddleLCS(group string, offset int, singleRow bool, bMid, cMid []orderedRow) (created, updated, deleted []string) {
	m, n := len(bMid), len(cMid)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if bMid[i].Hash == cMid[j].Hash {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	// Walk anchors and emit per-gap updated/created/deleted rows.
	type anchor struct{ bi, ci int }
	var anchors []anchor
	i, j := 0, 0
	for i < m && j < n {
		if bMid[i].Hash == cMid[j].Hash {
			anchors = append(anchors, anchor{bi: i, ci: j})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			i++
		} else {
			j++
		}
	}
	anchors = append(anchors, anchor{bi: m, ci: n})

	prevB, prevC := 0, 0
	for _, a := range anchors {
		bGap := a.bi - prevB
		cGap := a.ci - prevC
		paired := min(bGap, cGap)
		for k := 0; k < paired; k++ {
			updated = append(updated, formatOrderedKey(group, offset+prevC+k, singleRow, cMid[prevC+k]))
		}
		for k := paired; k < cGap; k++ {
			created = append(created, formatOrderedKey(group, offset+prevC+k, singleRow, cMid[prevC+k]))
		}
		for k := paired; k < bGap; k++ {
			deleted = append(deleted, formatOrderedKey(group, offset+prevB+k, singleRow, bMid[prevB+k]))
		}
		prevB = a.bi + 1
		prevC = a.ci + 1
	}
	return created, updated, deleted
}

func diffOrderedMiddleBag(group string, offset int, singleRow bool, bMid, cMid []orderedRow) (created, updated, deleted []string) {
	bCounts := make(map[string]int, len(bMid))
	for _, r := range bMid {
		bCounts[r.Hash]++
	}
	var unmCurr []int
	for i, r := range cMid {
		if bCounts[r.Hash] > 0 {
			bCounts[r.Hash]--
		} else {
			unmCurr = append(unmCurr, i)
		}
	}
	cCounts := make(map[string]int, len(cMid))
	for _, r := range cMid {
		cCounts[r.Hash]++
	}
	var unmBase []int
	for i, r := range bMid {
		if cCounts[r.Hash] > 0 {
			cCounts[r.Hash]--
		} else {
			unmBase = append(unmBase, i)
		}
	}
	paired := min(len(unmBase), len(unmCurr))
	for k := 0; k < paired; k++ {
		idx := unmCurr[k]
		updated = append(updated, formatOrderedKey(group, offset+idx, singleRow, cMid[idx]))
	}
	for k := paired; k < len(unmCurr); k++ {
		idx := unmCurr[k]
		created = append(created, formatOrderedKey(group, offset+idx, singleRow, cMid[idx]))
	}
	for k := paired; k < len(unmBase); k++ {
		idx := unmBase[k]
		deleted = append(deleted, formatOrderedKey(group, offset+idx, singleRow, bMid[idx]))
	}
	return created, updated, deleted
}

func hashRow(v any) (string, error) {
	return store.CanonicalSHA256(v)
}

func canonJSONRaw(raw []byte) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func canonJSONStruct(v any) (any, error) {
	raw, err := mustJSON(v)
	if err != nil {
		return nil, err
	}
	return canonJSONRaw(raw)
}

func canonJSONStructOrNull(v any) (any, error) {
	raw, err := mustJSON(v)
	if err != nil {
		return nil, err
	}
	if string(raw) == "null" {
		return nil, nil
	}
	return canonJSONRaw(raw)
}
