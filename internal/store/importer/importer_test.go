package importer_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/importer"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/legacy"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// sharedCluster runs ONE ephemeral fsync=on, data-checksums=on PostgreSQL
// cluster for the entire package test binary so every test runs fast against
// real PostgreSQL roles, triggers, RLS, views, and transactions.
type sharedCluster struct {
	root           string
	pgData         string
	socketDir      string
	database       string
	port           int
	installationID string
	pgCtl          string
	psql           string
	adminDB        *postgres.DB
}

var testCluster *sharedCluster

func TestMain(m *testing.M) {
	pgCtl, err1 := exec.LookPath("pg_ctl")
	initdb, err2 := exec.LookPath("initdb")
	psql, err3 := exec.LookPath("psql")
	if err1 != nil || err2 != nil || err3 != nil {
		fmt.Fprintln(os.Stderr, "skipping importer integration tests: local postgres binaries not installed")
		os.Exit(0)
	}

	c, err := startSharedCluster(initdb, pgCtl, psql)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start shared test postgres cluster: %v\n", err)
		os.Exit(1)
	}
	testCluster = c
	code := m.Run()
	c.stop()
	os.Exit(code)
}

func startSharedCluster(initdb, pgCtl, psql string) (*sharedCluster, error) {
	root, err := os.MkdirTemp("/tmp", "qmimp")
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(root, 0o700)
	pgData := filepath.Join(root, "pg")
	sockDir := filepath.Join(root, "s")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		_ = os.RemoveAll(root)
		return nil, err
	}
	u, err := user.Current()
	if err != nil {
		_ = os.RemoveAll(root)
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// initdb with data checksums enabled.
	cmd := exec.CommandContext(ctx, initdb, "-D", pgData, "-U", u.Username, "--auth=peer", "--encoding=UTF8", "--data-checksums", "--no-instructions")
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(root)
		return nil, fmt.Errorf("initdb: %v: %s", err, strings.TrimSpace(string(out)))
	}
	identConf := filepath.Join(pgData, "pg_ident.conf")
	var ident strings.Builder
	for _, r := range append([]string{u.Username}, postgres.ManagedRoles...) {
		fmt.Fprintf(&ident, "qm_local %s %s\n", u.Username, r)
	}
	if err := os.WriteFile(identConf, []byte(ident.String()), 0o600); err != nil {
		_ = os.RemoveAll(root)
		return nil, err
	}
	hbaConf := filepath.Join(pgData, "pg_hba.conf")
	hba := fmt.Sprintf("local all all peer map=qm_local\nhost all all 0.0.0.0/0 reject\nhost all all ::/0 reject\n")
	if err := os.WriteFile(hbaConf, []byte(hba), 0o600); err != nil {
		_ = os.RemoveAll(root)
		return nil, err
	}

	const (
		dbName    = "quartermaster"
		port      = 5432
		installID = "qm-test-importer"
	)
	logFile := filepath.Join(root, "pg.log")
	opts := fmt.Sprintf("-c listen_addresses='' -c unix_socket_directories='%s' -c unix_socket_permissions=0700 -c port=%d -c fsync=on -c synchronous_commit=on -c full_page_writes=on -c shared_buffers=32MB", sockDir, port)
	startCmd := exec.CommandContext(ctx, pgCtl, "-D", pgData, "-l", logFile, "-w", "-t", "30", "-o", opts, "start")
	if out, err := startCmd.CombinedOutput(); err != nil {
		logTail, _ := os.ReadFile(logFile)
		_ = os.RemoveAll(root)
		return nil, fmt.Errorf("pg_ctl start: %v: %s\n%s", err, strings.TrimSpace(string(out)), strings.TrimSpace(string(logTail)))
	}

	psqlCmd := exec.CommandContext(ctx, psql, "-h", sockDir, "-p", strconv.Itoa(port), "-d", "postgres", "-X", "-v", "ON_ERROR_STOP=1",
		"-c", fmt.Sprintf("CREATE DATABASE %s", dbName),
		"-c", fmt.Sprintf("COMMENT ON DATABASE %s IS '%s%s'", dbName, postgres.IdentityCommentPrefix, installID))
	if out, err := psqlCmd.CombinedOutput(); err != nil {
		_ = exec.Command(pgCtl, "-D", pgData, "-m", "fast", "-w", "stop").Run()
		_ = os.RemoveAll(root)
		return nil, fmt.Errorf("create test db: %v: %s", err, strings.TrimSpace(string(out)))
	}

	adminDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              sockDir,
		Port:                   port,
		Database:               dbName,
		ExpectedInstallationID: installID,
		ExpectedPGData:         pgData,
		AllowEmptyIdentity:     false,
	})
	if err != nil {
		_ = exec.Command(pgCtl, "-D", pgData, "-m", "fast", "-w", "stop").Run()
		_ = os.RemoveAll(root)
		return nil, fmt.Errorf("open admin db: %w", err)
	}
	if _, err := adminDB.Migrate(ctx); err != nil {
		adminDB.Close()
		_ = exec.Command(pgCtl, "-D", pgData, "-m", "fast", "-w", "stop").Run()
		_ = os.RemoveAll(root)
		return nil, fmt.Errorf("migrate test db: %w", err)
	}
	return &sharedCluster{
		root:           root,
		pgData:         pgData,
		socketDir:      sockDir,
		database:       dbName,
		port:           port,
		installationID: installID,
		pgCtl:          pgCtl,
		psql:           psql,
		adminDB:        adminDB,
	}, nil
}

func (c *sharedCluster) stop() {
	if c == nil {
		return
	}
	if c.adminDB != nil {
		c.adminDB.Close()
	}
	_ = exec.Command(c.pgCtl, "-D", c.pgData, "-m", "fast", "-w", "-t", "30", "stop").Run()
	_ = os.RemoveAll(c.root)
}

func (c *sharedCluster) openRole(t *testing.T, role string) *postgres.DB {
	t.Helper()
	db, err := postgres.Open(context.Background(), postgres.Config{
		SocketDir:              c.socketDir,
		Port:                   c.port,
		Database:               c.database,
		Role:                   role,
		ExpectedInstallationID: c.installationID,
		ExpectedPGData:         c.pgData,
		AllowEmptyIdentity:     false,
	})
	if err != nil {
		t.Fatalf("open role %q: %v", role, err)
	}
	t.Cleanup(db.Close)
	return db
}

func (c *sharedCluster) reset(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	_, err := c.adminDB.Pool().Exec(ctx, `TRUNCATE
		qm_core.store_identity, qm_core.store_import_runs,
		qm_core.tasks, qm_core.memories,
		qm_core.events, qm_core.event_log_meta,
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
		qm_core.inbox_runner_state, qm_core.digest_state, qm_core.layer2_decisions,
		qm_auth.installations, qm_auth.commits, qm_auth.task_authority,
		qm_auth.decisions, qm_auth.receipts, qm_auth.targets, qm_auth.effect_slots,
		qm_auth.used_child_instances, qm_auth.obligations, qm_auth.challenges,
		qm_auth.submissions, qm_auth.deliveries, qm_auth.cancellations,
		qm_auth.idempotency_keys, qm_auth.close_proofs, qm_auth.verifier_verdicts,
		qm_auth.audit_log, qm_auth.outbox
		RESTART IDENTITY CASCADE`)
	if err != nil {
		t.Fatalf("reset cluster: %v", err)
	}
}

// fixtureBeadsReader supplies deterministic BeadsData + real beadsDir fingerprinting.
type fixtureBeadsReader struct {
	beadsDir    string
	doltHead    string
	doltWorking string
	data        importer.BeadsData
}

func (f *fixtureBeadsReader) Fingerprint(_ context.Context) (importer.BeadsFingerprint, error) {
	return importer.CaptureBeadsDirFingerprint(f.beadsDir, f.doltHead, f.doltWorking)
}

func (f *fixtureBeadsReader) Read(_ context.Context) (importer.BeadsData, error) {
	return f.data, nil
}

// ---------------------------------------------------------------------------
// Comprehensive fixture covering all 30 state-dir stores + Dolt + WaitAuthority
// ---------------------------------------------------------------------------

type fullFixture struct {
	beadsDir          string
	stateDir          string
	reader            *fixtureBeadsReader
	now               time.Time
	preCutoverCur     string
	legacyEventEp     string
	maxEventSeq       int64
	tapSecretBytes    []byte
	cursorKeyBytes    []byte
	installationID    string
	historyLineage    string
	t3SubmitKeyHash   string
	t3CancelKeyHash   string
	t3TargetRunID     string
	t3SubmitDigest    string
	t3CancelDigest    string
	t3TargetCheckPlan string
}

func buildFullLegacyFixture(t *testing.T) fullFixture {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	beadsDir := filepath.Join(tmp, "beads")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "last-touched"), []byte("1730000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"server","dolt_database":"demo"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-2 * time.Hour)
	t1 := now.Add(-1 * time.Hour)
	pastDefer := now.Add(-10 * time.Minute)
	futureDefer := now.Add(24 * time.Hour)

	const (
		installID = "qm-test-importer"
		lineage   = "lin-test-fixture"
	)

	// Build WaitAuthority snapshot with active + closed beads, decision, receipt,
	// target, effect slots (claimed + unclaimed), obligation, challenge, submission,
	// delivery, cancellation, idempotency, outbox, audit, and a hash-chained commit log.
	meta := waitauthority.InstallationMeta{
		InstallationID:            installID,
		HistoryLineage:            lineage,
		Epoch:                     1,
		Mode:                      waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:                1,
		FenceTerm:                 3,
		CommitPos:                 2,
		Barrier:                   waitauthority.BarrierActive,
		ContinuityProved:          true,
		WitnessFenceTermFloor:     2,
		WitnessTimeHighWaterFloor: t0,
		LastTimeHighWater:         t1,
	}
	snap := waitauthority.NewStateSnapshot(meta)
	closedAtAuth := t1.Add(-5 * time.Minute)
	snap.Beads["task-auth-open"] = &waitauthority.BeadRecord{
		BeadID:            "task-auth-open",
		Kind:              waitauthority.BeadKindTask,
		Incarnation:       1,
		Status:            waitauthority.BeadStatusInProgress,
		WaitGen:           2,
		Assignee:          "worker-1",
		CriteriaRev:       1,
		CriteriaDigest:    "sha256:crit-open",
		WriteStamp:        "ws-1",
		NotedPRs:          []string{"https://github.com/example/repo/pull/10"},
		ActiveDecisionID:  "dec-1",
		MaxVerifierRounds: 2,
	}
	snap.Beads["task-auth-closed"] = &waitauthority.BeadRecord{
		BeadID:             "task-auth-closed",
		Kind:               waitauthority.BeadKindTask,
		Incarnation:        1,
		Status:             waitauthority.BeadStatusClosed,
		Assignee:           "worker-2",
		CriteriaRev:        1,
		CriteriaDigest:     "sha256:crit-closed",
		CloseAdmissions:    1,
		LastCloseEvalState: waitauthority.EvalHumanEvaluated,
		CloseReason:        "merged and verified",
		ClosedAt:           &closedAtAuth,
		WriteStamp:         "ws-2",
	}
	// Legacy closed bead in WaitAuthority lacking close_admissions & closed_at
	// to verify NormalizeLegacyClosedForImport + StateRoot parity.
	snap.Beads["task-auth-legacy-closed"] = &waitauthority.BeadRecord{
		BeadID:      "task-auth-legacy-closed",
		Kind:        waitauthority.BeadKindTask,
		Incarnation: 1,
		Status:      waitauthority.BeadStatusClosed,
		CloseReason: "pre-v2 close",
	}

	optID := "1"
	optDigest := "sha256:opt1"
	ttl := int64(600)
	useUntil := now.Add(time.Hour)
	snap.Targets["tgt-1"] = &waitauthority.TargetRecord{
		TargetID:        "tgt-1",
		RunID:           "run-1",
		RunKind:         "job",
		Verb:            "MERGE",
		BeadID:          "task-auth-open",
		BeadIncarnation: 1,
		Attempt:         1,
		CancelGen:       0,
		State:           waitauthority.RunStateRunning,
		CreatedAt:       t0,
		UpdatedAt:       t1,
	}
	snap.Decisions[waitauthority.DecisionKey("dec-1", 1)] = &waitauthority.DecisionRecord{
		DecisionID:      "dec-1",
		Rev:             1,
		BeadID:          "task-auth-open",
		BeadIncarnation: 1,
		TargetRef:       "tgt-1",
		TargetAttempt:   1,
		AuthDigest:      "sha256:auth-1",
		State:           waitauthority.DecisionOpen,
		UseTTLSeconds:   &ttl,
		OwnerActor:      "worker-1",
		RecipientID:     "operator",
		AllowedTextMode: "none",
		Class:           4,
		CreatedAt:       t0,
	}
	snap.Receipts["rcpt-1"] = &waitauthority.ReceiptRecord{
		ReceiptID:          "rcpt-1",
		InstallationID:     installID,
		HistoryLineage:     lineage,
		Epoch:              1,
		DecisionID:         "dec-1",
		Rev:                1,
		BeadID:             "task-auth-open",
		BeadIncarnation:    1,
		TargetRef:          "tgt-1",
		AuthDigest:         "sha256:auth-1",
		Disposition:        "answer",
		ChoiceTag:          "option",
		OptionID:           &optID,
		OptionOrTextDigest: &optDigest,
		AuthMode:           waitauthority.AuthModeOperatorAttested,
		AcceptedAt:         t1,
		UseUntil:           &useUntil,
		CommitPos:          2,
	}
	snap.EffectSlots[waitauthority.EffectSlotKey("tgt-1", "slot-claimed")] = &waitauthority.EffectSlotRecord{
		TargetID:        "tgt-1",
		SlotID:          "slot-claimed",
		ChildInstanceID: "child-1",
		BeadID:          "task-auth-open",
		BeadIncarnation: 1,
		Attempt:         1,
		DecisionID:      "dec-1",
		DecisionRev:     1,
		ReceiptID:       "rcpt-1",
		Kind:            "merge",
		Target:          "example/repo#10",
		UseUntil:        useUntil,
		UseGen:          1,
		State:           waitauthority.EffectPlanned,
		Provenance:      waitauthority.EffectProvAuthoritativeV2,
		IntentKey:       "ik-1",
		FenceTerm:       3,
	}
	snap.EffectSlots[waitauthority.EffectSlotKey("tgt-1", "slot-unclaimed")] = &waitauthority.EffectSlotRecord{
		TargetID:        "tgt-1",
		SlotID:          "slot-unclaimed",
		ChildInstanceID: "", // tests ~unclaimed: round-trip encoding
		BeadID:          "task-auth-open",
		BeadIncarnation: 1,
		Attempt:         1,
		DecisionID:      "dec-1",
		DecisionRev:     1,
		ReceiptID:       "rcpt-1",
		Kind:            "merge",
		Target:          "example/repo#11",
		UseUntil:        useUntil,
		UseGen:          1,
		State:           waitauthority.EffectPlanned,
		Provenance:      waitauthority.EffectProvAuthoritativeV2,
		IntentKey:       "ik-2",
		FenceTerm:       3,
	}
	snap.UsedChildInstances["child-1"] = waitauthority.EffectSlotKey("tgt-1", "slot-claimed")
	snap.Obligations["ob-1"] = &waitauthority.ObligationRecord{
		ObligationID:     "ob-1",
		Version:          1,
		BeadID:           "task-auth-open",
		BeadIncarnation:  1,
		Kind:             "manual_check",
		State:            waitauthority.ObligationPending,
		Issuer:           "worker-1",
		TargetRef:        "tgt-1",
		CreatedAt:        t0,
		CreatedCommitPos: 1,
	}
	snap.Challenges["ch-1"] = &waitauthority.ChallengeRecord{
		ChallengeID:       "ch-1",
		Scope:             waitauthority.ScopeHumanChoice,
		Nonce:             "nonce-1",
		ChannelMechanism:  waitauthority.MechOperatorSigner,
		OperatorChannelID: "cli-1",
		IssuedAt:          t0,
		ExpiresAt:         useUntil,
		InstallationID:    installID,
		HistoryLineage:    lineage,
		BeadID:            "task-auth-open",
		BeadIncarnation:   1,
		DecisionID:        "dec-1",
		Rev:               1,
		AuthDigest:        "sha256:auth-1",
	}
	snap.Submissions["sub-1"] = &waitauthority.SubmissionRecord{
		SubmissionID:    "sub-1",
		BeadID:          "task-auth-open",
		DecisionID:      "dec-1",
		DecisionRev:     1,
		TargetID:        "tgt-1",
		PrincipalID:     "operator",
		IdempotencyHash: "hash-sub-1",
		State:           waitauthority.SubmissionAccepted,
		ReceiptID:       "rcpt-1",
		CreatedAt:       t1,
		UpdatedAt:       t1,
	}
	snap.Deliveries["deliv-1"] = &waitauthority.DeliveryRecord{
		DeliveryID:  "deliv-1",
		BeadID:      "task-auth-open",
		DecisionID:  "dec-1",
		ReceiptID:   "rcpt-1",
		TargetID:    "tgt-1",
		RecipientID: "worker-1",
		State:       waitauthority.DeliveryPending,
		NotAfter:    &useUntil,
	}
	snap.Cancellations["can-1"] = &waitauthority.CancellationRecord{
		CancelID:        "can-1",
		TargetKind:      waitauthority.ObjectRun,
		TargetID:        "tgt-1",
		BeadID:          "task-auth-open",
		Incarnation:     1,
		PrincipalID:     "operator",
		Reason:          "superseded",
		IdempotencyHash: "hash-can-1",
		Disposition:     "noop",
		CreatedAt:       t1,
	}
	snap.Idempotency["ikey-1"] = &waitauthority.IdempotencyRecord{
		KeyHash:       "ikey-1",
		Lineage:       lineage,
		PrincipalID:   "operator",
		Operation:     "answer",
		ClientKey:     "ck-auth-1",
		RequestDigest: "sha256:req-1",
		Status:        "ok",
		ResponseJSON:  []byte(`{"ok":true,"receipt":"rcpt-1"}`),
		AcceptedAt:    t1,
	}
	snap.Outbox["obx-1"] = &waitauthority.OutboxRecord{
		OutboxID:  "obx-1",
		Sink:      "local",
		ObjectID:  "dec-1",
		Payload:   `{"event":"opened"}`,
		CreatedAt: t1,
	}
	snap.Audit = []waitauthority.AuditEntry{
		{CommitPos: 1, Operation: "decision.open", Actor: "worker-1", ObjectID: "dec-1", Outcome: "ok", RecordedAt: t0},
		{CommitPos: 2, Operation: "decision.answer", Actor: "operator", ObjectID: "rcpt-1", Outcome: "ok", RecordedAt: t1},
	}

	preRoot := waitauthority.ComputeStateRoot(snap)
	commits := []importer.LegacyAuthorityCommit{
		{InstallationID: installID, CommitPos: 0, FenceTerm: 1, StateRoot: "sha256:genesis", CommittedAt: t0.Add(-time.Hour)},
		{InstallationID: installID, CommitPos: 1, FenceTerm: 2, StateRoot: "sha256:mid", CommittedAt: t0},
		{InstallationID: installID, CommitPos: 2, FenceTerm: 3, StateRoot: preRoot, CommittedAt: t1},
	}

	// Tasks covering every lifecycle status, ready vs blocked vs deferred vs pinned,
	// parent-child hierarchy (including child listed before parent!), notes, labels,
	// local + external + dangling deps, and non-authority legacy closed tasks.
	tasks := []store.Task{
		{
			ID:        "proj-parent.1",
			Title:     "Child ready task",
			Notes:     "line one\nline two\nAUTO: [worker L4 C2] checked",
			Status:    store.StatusOpen,
			Priority:  1,
			Type:      "task",
			Parent:    "proj-parent",
			Labels:    []string{"repo:alpha", "next"},
			CreatedAt: t0.Add(time.Minute),
			UpdatedAt: t1,
			Dependencies: []store.Dependency{
				{DependsOn: "proj-parent", Type: store.DepParentChild},
				{DependsOn: "external:upstream/repo#42", Type: store.DepRelated, IsExternal: true},
				{DependsOn: "purged-missing-task", Type: store.DepRelated}, // dangling dep -> reported explicitly
			},
		},
		{
			ID:                 "proj-parent",
			Title:              "Parent open task",
			Description:        "Root task description",
			Design:             "Design doc",
			AcceptanceCriteria: "- criterion A\n- criterion B",
			Status:             store.StatusOpen,
			Priority:           0,
			Type:               "epic",
			Labels:             []string{"repo:alpha"},
			CreatedAt:          t0,
			UpdatedAt:          t1,
			DeferUntil:         &pastDefer,
		},
		{
			ID:        "task-blocked",
			Title:     "Blocked by open task",
			Status:    store.StatusOpen,
			Priority:  1,
			Type:      "task",
			CreatedAt: t0.Add(2 * time.Minute),
			UpdatedAt: t1,
			Dependencies: []store.Dependency{
				{DependsOn: "proj-parent", Type: store.DepBlocks},
			},
		},
		{
			ID:         "task-deferred",
			Title:      "Deferred until tomorrow",
			Status:     store.StatusOpen,
			Priority:   1,
			Type:       "task",
			DeferUntil: &futureDefer,
			CreatedAt:  t0.Add(3 * time.Minute),
			UpdatedAt:  t1,
		},
		{
			ID:        "task-pinned",
			Title:     "Pinned task excluded from ready",
			Status:    store.StatusOpen,
			Priority:  1,
			Type:      "task",
			Pinned:    true,
			CreatedAt: t0.Add(4 * time.Minute),
			UpdatedAt: t1,
		},
		{
			ID:        "task-needs-me",
			Title:     "Waiting on operator",
			Status:    store.StatusNeedsMe,
			Priority:  2,
			Type:      "task",
			Assignee:  "worker-3",
			CreatedAt: t0.Add(5 * time.Minute),
			UpdatedAt: t1,
		},
		{
			ID:          "task-legacy-closed",
			Title:       "Closed before v2 authority",
			Notes:       "verified manually",
			Status:      store.StatusClosed,
			Priority:    2,
			Type:        "bug",
			CloseReason: "fixed in legacy dolt",
			CreatedAt:   t0,
			UpdatedAt:   t1,
			// ClosedAt intentionally zero & CloseAdmissions=0 to test import_legacy_closed normalization!
		},
		{
			ID:        "task-auth-open",
			Title:     "Authority-managed active task",
			Status:    store.StatusInProgress,
			Priority:  1,
			Type:      "task",
			Assignee:  "worker-1",
			CreatedAt: t0,
			UpdatedAt: t1,
		},
		{
			ID:          "task-auth-closed",
			Title:       "Authority-managed closed task",
			Status:      store.StatusClosed,
			Priority:    2,
			Type:        "task",
			CloseReason: "merged and verified",
			ClosedAt:    closedAtAuth,
			CreatedAt:   t0,
			UpdatedAt:   t1,
		},
		{
			ID:          "task-auth-legacy-closed",
			Title:       "Authority-managed legacy closed task",
			Status:      store.StatusClosed,
			Priority:    3,
			Type:        "task",
			CloseReason: "pre-v2 close",
			CreatedAt:   t0,
			UpdatedAt:   t1,
		},
		{
			ID:        "task-unblocked-by-closed",
			Title:     "Unblocked because blocker is closed",
			Status:    store.StatusOpen,
			Priority:  2,
			Type:      "task",
			CreatedAt: t0.Add(6 * time.Minute),
			UpdatedAt: t1,
			Dependencies: []store.Dependency{
				{DependsOn: "task-legacy-closed", Type: store.DepBlocks},
			},
		},
	}

	memories := []store.Memory{
		{Key: "build.go", Value: "always run go test -race"},
		{Key: "pg.durability", Value: "never disable fsync"},
	}

	// Populate stateDir using internal/store/legacy so file layouts are 100% authentic!
	leg, err := legacy.Open(legacy.Config{StateDir: stateDir, Now: func() time.Time { return t1 }})
	if err != nil {
		t.Fatalf("open legacy store: %v", err)
	}
	defer func() { _ = leg.Close() }()

	// Events (rotated segment + active log + pre-cutover cur1.* cursor + D9 events/cursor.key)
	ev1, err := leg.Events().Append(ctx, store.ProtocolEvent{
		Kind:     store.EventKindRunCreated,
		Audience: []string{"desk", "device"},
		Subject:  store.EventSubject{Bead: "proj-parent", Run: "dlg-000000000001"},
		Text:     "first event",
	})
	if err != nil {
		t.Fatalf("legacy event 1: %v", err)
	}
	ev2, err := leg.Events().Append(ctx, store.ProtocolEvent{
		Kind:     store.EventKindDecisionOpened,
		Audience: []string{"desk"},
		Subject:  store.EventSubject{Bead: "purged-old-task", Decision: "dec-old"}, // dangling task FK -> nulled_fk
		Text:     "historical event",
	})
	if err != nil {
		t.Fatalf("legacy event 2: %v", err)
	}
	// Mint a real pre-cutover cur1.* cursor before rotating segment 1.
	cursorScope := store.CursorScope{
		PrincipalID: "operator",
		Audience:    "desk",
		StreamKind:  store.CursorStreamEvents,
	}
	page, _, err := leg.Events().PollScoped(ctx, store.ScopedEventPollRequest{
		Scope:  cursorScope,
		Filter: store.EventFilter{Audiences: []string{"desk"}},
		Limit:  10,
		Now:    t1,
	})
	if err != nil {
		t.Fatalf("mint pre-cutover cursor: %v", err)
	}
	preCutoverCur := page.NextCursor
	bounds, err := leg.Events().Bounds(ctx)
	if err != nil {
		t.Fatalf("legacy event bounds: %v", err)
	}
	// Simulate a rotated segment by moving ev1 into seg-00000000000000000001-00000000000000000001.jsonl
	// and keeping ev2 + ev3 in log.jsonl.
	ev3, err := leg.Events().Append(ctx, store.ProtocolEvent{
		Kind:     store.EventKindRunUpdated,
		Audience: []string{"desk"},
		Subject:  store.EventSubject{Bead: "proj-parent.1", Run: "dlg-000000000001"},
		Text:     "third event",
	})
	if err != nil {
		t.Fatalf("legacy event 3: %v", err)
	}
	segLine, _ := store.MarshalNoEscape(ev1)
	logLine2, _ := store.MarshalNoEscape(ev2)
	logLine3, _ := store.MarshalNoEscape(ev3)
	if err := os.WriteFile(filepath.Join(stateDir, "events", "seg-00000000000000000001-00000000000000000001.jsonl"), append(segLine, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "events", "log.jsonl"), append(append(logLine2, '\n'), append(logLine3, '\n')...), 0o600); err != nil {
		t.Fatal(err)
	}
	cursorKeyBytes, err := os.ReadFile(filepath.Join(stateDir, "events", "cursor.key"))
	if err != nil {
		t.Fatalf("read cursor.key: %v", err)
	}

	// D9: create tap/secret alongside tap/used.json (secret must NEVER enter Postgres!)
	tapSecretBytes := []byte("SUPER-SECRET-TAP-HMAC-SIGNING-KEY-DO-NOT-IMPORT-0123456789")
	if err := os.MkdirAll(filepath.Join(stateDir, "tap"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "tap", "secret"), tapSecretBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := leg.Ops().ConsumeTapNonce(ctx, "nonce-used-1", now.Add(time.Hour), t1); err != nil {
		t.Fatalf("consume tap nonce: %v", err)
	}

	// Delegations
	dlg, err := leg.Runs().CreateDelegation(ctx, store.DelegationRequest{
		Key: "dlg-key-1", Goal: "ship feature", Bead: "proj-parent", CreatedBy: "operator",
	}, t0)
	if err != nil {
		t.Fatalf("create delegation: %v", err)
	}
	if _, err := leg.Runs().ReplyDelegation(ctx, dlg.ID, store.DelegationReply{
		State: store.RunStateDone, Summary: "done", Beads: []string{"proj-parent"}, By: "worker-1",
	}, t1); err != nil {
		t.Fatalf("reply delegation: %v", err)
	}

	// Jobs, claims, holds, operational idempotency keys, and T3 keys/target manifests
	jobSpec := store.JobSpec{
		Version:   store.JobSchemaVersion,
		Key:       "job-key-1",
		CreatedAt: t0,
		Request:   store.JobRequest{Verb: store.JobVerbHold, Target: "proj-parent", By: "operator"},
	}
	jobView, _, err := leg.Runs().CreateJob(ctx, jobSpec)
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	if _, _, err := leg.Runs().ClaimJobAnswer(ctx, "question", "task-needs-me", "hash-q1", jobView.Job, t1); err != nil {
		t.Fatalf("claim answer: %v", err)
	}
	if err := leg.Runs().SetTaskHold(ctx, store.TaskHold{Bead: "proj-parent", JobID: jobView.Job, By: "operator", Why: "testing", At: t1}); err != nil {
		t.Fatalf("set hold: %v", err)
	}
	if err := leg.Runs().PutIdempotencyKey(ctx, store.IdempotencyKeyRecord{
		V: 1, Family: "messages", Key: "msg-idem-1", RequestDigest: "sha256:m1", ID: "msg-1",
		State: store.IdempotencyKeyDone, Result: json.RawMessage(`{"ok":true}`), CreatedAt: t0, DoneAt: &t1,
	}); err != nil {
		t.Fatalf("put idem key: %v", err)
	}
	// Seed legacy T3 idempotency keys (run.submit + run.cancel) and a frozen target
	// manifest under keys/t3/ plus transient lock files that must be ignored.
	t3Dir := filepath.Join(stateDir, "keys", "t3")
	t3TargetsDir := filepath.Join(t3Dir, "targets")
	if err := os.MkdirAll(t3TargetsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t3TargetRunID := "run-a-00112233445566778899aabbccddeeff"
	t3SubmitDigest := "sha256:" + strings.Repeat("1", 64)
	t3CancelDigest := "sha256:" + strings.Repeat("2", 64)
	t3TargetCheckPlan := "sha256:" + strings.Repeat("3", 64)
	t3SubmitHash := waitauthority.HashIdempotencyKey(lineage, "t3:phone-1", "run.submit", "t3-sub-key-1")
	t3CancelHash := waitauthority.HashIdempotencyKey(lineage, "t3:phone-1", "run.cancel", "t3-can-key-1")
	t3SubmitJSON, err := json.MarshalIndent(map[string]any{
		"v":              1,
		"lineage":        lineage,
		"principal_id":   "t3:phone-1",
		"family":         "run.submit",
		"key":            "t3-sub-key-1",
		"request_digest": t3SubmitDigest,
		"envelope": waitauthority.AdmissionEnvelope{
			V:              1,
			Kind:           "admission",
			Op:             "run.submit",
			AuthorityGrade: waitauthority.AuthorityGradeAuthoritativeV2,
			Admission: waitauthority.AdmissionBody{
				Status:         "accepted",
				RunID:          t3TargetRunID,
				RunKind:        "verb",
				IdempotencyKey: "t3-sub-key-1",
				AcceptedAt:     t1.Format(time.RFC3339),
			},
		},
		"accepted_at": t1,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(t3Dir, t3SubmitHash+".json"), append(t3SubmitJSON, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(t3Dir, t3SubmitHash+".lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t3CancelJSON, err := json.MarshalIndent(map[string]any{
		"v":              1,
		"lineage":        lineage,
		"principal_id":   "t3:phone-1",
		"family":         "run.cancel",
		"key":            "t3-can-key-1",
		"request_digest": t3CancelDigest,
		"run_id":         t3TargetRunID,
		"target_kind":    "run",
		"target_id":      t3TargetRunID,
		"cancel_id":      "can-1",
		"disposition":    "canceled",
		"accepted_at":    t1,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(t3Dir, t3CancelHash+".json"), append(t3CancelJSON, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	t3TargetJSON, err := json.MarshalIndent(map[string]any{
		"v":                   1,
		"lineage":             lineage,
		"run_id":              t3TargetRunID,
		"verb":                "MERGE",
		"effect_kind":         "github.pr.merge",
		"bead":                "task-auth-open",
		"bead_incarnation":    1,
		"slot_id":             "slot-m",
		"target":              "example/repo#42",
		"repo":                "example/repo",
		"pr":                  42,
		"head_sha":            strings.Repeat("a", 40),
		"method":              "squash",
		"base_ref":            "main",
		"checked_plan_digest": t3TargetCheckPlan,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(t3TargetsDir, t3TargetRunID+".json"), append(t3TargetJSON, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(t3TargetsDir, t3TargetRunID+".lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// Review loop WITH pre-reset duplicate round & duplicate head_sha + dangling review loop for purged task!
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	shaC := strings.Repeat("c", 40)
	reviewLoop := store.ReviewLoopState{
		Version:         store.ReviewLoopSchemaVersion,
		Bead:            "proj-parent",
		ReviewerBead:    "proj-parent.1",
		ReviewerRole:    "reviewer",
		ReviewerSpawned: true,
		MaxRounds:       3,
		State:           store.ReviewStateCanMerge,
		CurrentRound:    2,
		LastHeadSHA:     shaC,
		PassedHeadSHA:   shaC,
		UpdatedAt:       t1,
		Rounds: []store.ReviewRound{
			// Pre-reset cycle (round 1 = shaA, round 2 = shaB)
			{Round: 1, HeadSHA: shaA, RequestedAt: t0, Verdict: store.ReviewVerdictCannotMerge, Summary: "old cycle r1"},
			{Round: 2, HeadSHA: shaB, RequestedAt: t0.Add(time.Minute), Verdict: store.ReviewVerdictCannotMerge, Summary: "old cycle r2"},
			// Active post-reset cycle (round 1 reuses shaB uppercase! round 2 = shaC)
			{Round: 1, HeadSHA: strings.ToUpper(shaB), RequestedAt: t1.Add(-2 * time.Minute), Verdict: store.ReviewVerdictCannotMerge, Summary: "new cycle r1"},
			{Round: 2, HeadSHA: shaC, RequestedAt: t1, Verdict: store.ReviewVerdictCanMerge, Summary: "lgtm", VerdictAt: t1},
		},
	}
	if err := leg.Reviews().Save(ctx, reviewLoop); err != nil {
		t.Fatalf("save review loop: %v", err)
	}
	// Historical review loop referencing a purged task (reported in DanglingReferences, not silently dropped).
	if err := leg.Reviews().Save(ctx, store.ReviewLoopState{
		Version: store.ReviewLoopSchemaVersion, Bead: "purged-review-task", State: store.ReviewStatePending, UpdatedAt: t0,
	}); err != nil {
		t.Fatalf("save dangling review loop: %v", err)
	}

	// Verify marks & repos (including one dangling mark for a purged task)
	if err := leg.Verify().Save(ctx, store.VerifyState{
		Verified: map[string]store.VerifyMark{
			"proj-parent":       {Updated: t1, Main: shaC, Line: "clean", FullAt: t1, At: t1},
			"purged-verify-bid": {Updated: t0, Main: shaA, Line: "old", FullAt: t0, At: t0},
		},
		VerifyRepos: map[string]store.VerifyRepo{
			"example/repo": {Head: shaC, Searched: t1},
		},
	}); err != nil {
		t.Fatalf("save verify state: %v", err)
	}

	// Distill proposals
	if err := leg.Distill().Save(ctx, store.DistillState{
		Version:    store.DistillSchemaVersion,
		LastScanAt: t1,
		Proposals: []store.DistillProposal{
			{
				ID: "prop-1", Kind: store.DistillKindMemory, Status: store.DistillStatusPending,
				Class: 2, Signal: "friction", NormalizedKey: "pg-fsync", Summary: "keep fsync on",
				Occurrences: 2, FirstSeen: t0, LastSeen: t1, SourceBeads: []string{"proj-parent"},
				Action: store.DistillAction{MemoryKey: "pg.fsync", MemoryValue: "on"},
			},
		},
	}); err != nil {
		t.Fatalf("save distill: %v", err)
	}

	// Friction reports (one valid task, one purged task)
	if _, _, err := leg.Friction().Record(ctx, store.FrictionInput{
		At: t0, Category: "tooling", Summary: "slow lint", Bead: "proj-parent", Tool: "go",
	}); err != nil {
		t.Fatalf("record friction 1: %v", err)
	}
	if _, _, err := leg.Friction().Record(ctx, store.FrictionInput{
		At: t1, Category: "env", Summary: "old host issue", Bead: "purged-friction-task",
	}); err != nil {
		t.Fatalf("record friction 2: %v", err)
	}

	// Ticker state (with known + unknown task threads) & heartbeat
	if err := leg.Ops().SaveTickerState(ctx, store.TickerState{
		LastTick: t0,
		Threads: map[string]store.TickerSnapshot{
			"proj-parent":       {Group: 1, AgentStatus: "working"},
			"purged-thread-bid": {Group: 2, AgentStatus: "idle"},
		},
		PRs: map[string]store.PRSnapshot{
			"https://github.com/example/repo/pull/10": {URL: "https://github.com/example/repo/pull/10", State: "OPEN"},
		},
	}); err != nil {
		t.Fatalf("save ticker state: %v", err)
	}
	if err := leg.Ops().SaveTickerHeartbeat(ctx, store.TickerHeartbeat{
		LastTick:  t1,
		Intervals: &store.TickerIntervals{Tick: 15 * time.Second, GH: 60 * time.Second, Verify: 5 * time.Minute},
	}); err != nil {
		t.Fatalf("save ticker heartbeat: %v", err)
	}

	// Inbox (1 active + 1 archived)
	inbID1, err := leg.Ops().WriteInboxEvent(ctx, store.InboxEvent{At: t0, Bead: "proj-parent", Kind: "ci_fail", Summary: "test failed"})
	if err != nil {
		t.Fatalf("write inbox 1: %v", err)
	}
	if _, err := leg.Ops().ArchiveInbox(ctx, []string{inbID1}); err != nil {
		t.Fatalf("archive inbox 1: %v", err)
	}
	if _, err := leg.Ops().WriteInboxEvent(ctx, store.InboxEvent{At: t1, Bead: "task-needs-me", Kind: "needs_me", Summary: "decision needed"}); err != nil {
		t.Fatalf("write inbox 2: %v", err)
	}

	// Desk events (1 active + 1 archived), escalations, cursor
	_, deID1, err := leg.Ops().WriteDeskEvent(ctx, store.DeskEvent{At: t0, Kind: store.DeskKindDelegationDone, DelegationID: dlg.ID, Bead: "proj-parent", Summary: "done"})
	if err != nil {
		t.Fatalf("write desk 1: %v", err)
	}
	if _, err := leg.Ops().ArchiveDeskEvents(ctx, []string{deID1}); err != nil {
		t.Fatalf("archive desk 1: %v", err)
	}
	if _, _, err := leg.Ops().WriteDeskEvent(ctx, store.DeskEvent{At: t1, Kind: store.DeskKindDecisionNeeded, Bead: "task-needs-me", Summary: "active alert"}); err != nil {
		t.Fatalf("write desk 2: %v", err)
	}
	if err := leg.Ops().SaveDeskEscalations(ctx, store.DeskEscalations{
		Version: 1,
		Seen:    map[string]time.Time{"task-needs-me": t1},
		Routed:  map[string]string{"task-needs-me": "desk"},
	}); err != nil {
		t.Fatalf("save desk escalations: %v", err)
	}
	if err := leg.Ops().SaveDeskCursor(ctx, store.DeskCursor{Version: 1, Last: t1.UnixNano()}); err != nil {
		t.Fatalf("save desk cursor: %v", err)
	}

	// Outbox messages (local + remote host) + ledger
	if err := leg.Ops().QueueOutbox(ctx, store.OutboxMessage{Host: "local", Agent: "worker-1", Kind: "brief", Body: "start work"}); err != nil {
		t.Fatalf("write outbox local: %v", err)
	}
	if err := leg.Ops().QueueOutbox(ctx, store.OutboxMessage{Host: "remote-a", Agent: "worker-2", Kind: "autonomy", Body: "level=5"}); err != nil {
		t.Fatalf("write outbox remote: %v", err)
	}
	if err := leg.Ops().SaveOutboxLedger(ctx, store.OutboxLedger{
		Version: 1,
		Channels: map[string]store.OutboxSurfaceState{
			"desk": {
				Cursor: "c-1", UpdatedAt: t1,
				Entries: map[string]store.OutboxEntry{
					"proj-parent": {ItemID: "proj-parent", LastReportedStatus: "open", FirstReportedAt: t0, LastReportedAt: t1, DayCount: 1, ContentHash: "h1"},
				},
			},
		},
	}); err != nil {
		t.Fatalf("save outbox ledger: %v", err)
	}

	// Autonomy state WITH global "" scope lease & breaker (tests "" <-> "*" encoding!) + autonomy-off
	lv := 5
	prevLv := 3
	if err := leg.Ops().SaveAutonomy(ctx, store.AutonomyState{
		Level: &lv,
		Leases: map[string]store.AutonomyLease{
			"":            {Level: 6, Until: now.Add(time.Hour), Prev: &prevLv},
			"proj-parent": {Level: 7, Until: now.Add(2 * time.Hour)},
		},
		Breakers: map[string]store.AutonomyBreaker{
			"":            {At: t0, Reason: "global test trip"},
			"proj-parent": {At: t1, Reason: "task test trip"},
		},
	}); err != nil {
		t.Fatalf("save autonomy: %v", err)
	}
	if err := leg.Ops().SetAutonomyStopped(ctx, true, t1); err != nil {
		t.Fatalf("set autonomy stopped: %v", err)
	}

	// Journal
	if err := leg.Ops().AppendJournal(ctx, store.JournalRecord{
		At: t1, Kind: "check", Bead: "proj-parent", Class: 2, Action: "push", Pass: true, Text: "ok",
	}); err != nil {
		t.Fatalf("append journal: %v", err)
	}

	// Question cards & milestones
	if err := leg.Ops().SaveQuestionCard(ctx, store.QuestionCard{
		Version: 1, Bead: "task-needs-me", CreatedAt: t1, Hash: "qhash-1",
		Question: "Proceed with cutover?", Class: 4,
		Options: []store.CardOption{{Number: 1, Label: "Yes"}, {Number: 2, Label: "No"}},
	}); err != nil {
		t.Fatalf("save question card: %v", err)
	}
	if err := leg.Ops().AppendMilestone(ctx, store.MilestoneRecord{
		Version: 1, At: t1, Bead: "proj-parent", Phase: "pr_opened", Status: "ok", Summary: "PR opened",
	}); err != nil {
		t.Fatalf("append milestone: %v", err)
	}

	// Worker messages & events
	if err := leg.Ops().SaveMessage(ctx, store.WorkerMessage{
		V: 1, ID: "msg-000000000001", Key: "mk-1", To: store.WorkerMessageTo{Bead: "proj-parent"},
		Urgency: "normal", Text: "check CI", State: "held", CreatedAt: t0, UpdatedAt: t1,
	}); err != nil {
		t.Fatalf("save worker message: %v", err)
	}
	if err := leg.Ops().AppendMessageEvent(ctx, "msg-000000000001", store.WorkerMessageEvent{
		At: t1, State: "held", Transport: "outbox", By: "operator",
	}); err != nil {
		t.Fatalf("append message event: %v", err)
	}

	// Signals
	if _, err := leg.Ops().AppendSignal(ctx, store.SignalRecord{
		V: 1, ID: "sig-1", Bead: "proj-parent", Name: "ci", Value: "green", Source: "github", At: t1,
	}); err != nil {
		t.Fatalf("append signal: %v", err)
	}

	// Resource leases + fence + events
	fence, err := leg.Ops().NextLeaseFence(ctx, "deploy:staging")
	if err != nil {
		t.Fatalf("next lease fence: %v", err)
	}
	if err := leg.Ops().SaveLease(ctx, store.ResourceLease{
		V: 1, ID: "lease-1", Resource: "deploy:staging", Holder: store.LeaseHolder{Bead: "proj-parent"},
		Fencing: fence, State: "held", AcquiredAt: t0, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("save lease: %v", err)
	}
	if err := leg.Ops().AppendLeaseEvent(ctx, "deploy:staging", store.ResourceLeaseEvent{
		V: 1, At: t0, Event: "acquired", Lease: "lease-1", Resource: "deploy:staging", Holder: "proj-parent", Fencing: fence,
	}); err != nil {
		t.Fatalf("append lease event: %v", err)
	}

	// Watches & Timers
	if err := leg.Ops().SaveWatches(ctx, []store.Watch{
		{ID: "w-1", Bead: "proj-parent", Kind: "gh_pr", Label: "pr10", Every: "1m", CreatedAt: t0, OnTrigger: "notify", Status: "active", NextCheck: t1},
	}); err != nil {
		t.Fatalf("save watches: %v", err)
	}
	if err := leg.Ops().SaveTimer(ctx, store.Timer{
		V: 1, ID: "tm-1", Bead: "proj-parent", DueAt: now.Add(time.Hour), CreatedAt: t0, CreatedBy: "operator", Reason: "followup", Status: "pending",
	}); err != nil {
		t.Fatalf("save timer: %v", err)
	}

	// Schedules, Snoozes, SourceHealth
	if err := leg.Ops().SaveScheduleState(ctx, store.ScheduleState{
		Version: 1,
		Schedules: map[string]store.ScheduleStateEntry{
			"nightly": {Spec: "0 2 * * *", LastFiredAt: t0, LastBeadID: "proj-parent", LastOutcome: "ok"},
		},
	}); err != nil {
		t.Fatalf("save schedules: %v", err)
	}
	if err := leg.Ops().SaveSnoozeState(ctx, store.SnoozeState{
		Version: 1,
		Beads: map[string]store.SnoozeEntry{
			"task-needs-me": {Until: now.Add(time.Hour), CreatedAt: t1, Reason: "waiting on review"},
		},
	}); err != nil {
		t.Fatalf("save snoozes: %v", err)
	}
	if err := leg.Ops().SaveSourceHealth(ctx, store.SourceHealthState{
		Version: 1,
		Sources: map[string]store.SourceHealth{
			"github": {Source: "github", State: store.SourceStateHealthy, LastOKAt: &t1},
		},
	}); err != nil {
		t.Fatalf("save source health: %v", err)
	}

	// Execution plans, Workflows, Councils
	planObj := store.ExecutionPlan{
		Bead: "proj-parent", Actor: "worker-1", Source: "local",
		Steps: []store.PlanStep{{Op: "apply", Target: "dev"}},
	}
	planDigest, err := planObj.Digest()
	if err != nil {
		t.Fatalf("plan digest: %v", err)
	}
	if err := leg.Ops().SavePlan(ctx, planDigest, planObj); err != nil {
		t.Fatalf("save plan: %v", err)
	}
	if err := leg.Ops().AppendPlanEvent(ctx, planDigest, store.PlanEvent{At: t1, Kind: "checked", Class: 5, Level: 6, Pass: true}); err != nil {
		t.Fatalf("append plan event: %v", err)
	}

	wfSpec := store.WorkflowSpec{
		Version: 1, ID: "wf-1", Bead: "proj-parent", Created: t0,
		Steps: []store.WorkflowStep{{Name: "build", Kind: "cmd"}},
	}
	wfDigest, err := wfSpec.ComputeDigest()
	if err != nil {
		t.Fatalf("workflow digest: %v", err)
	}
	wfSpec.Digest = wfDigest
	if err := leg.Ops().SaveWorkflow(ctx, wfSpec); err != nil {
		t.Fatalf("save workflow: %v", err)
	}
	if err := leg.Ops().AppendWorkflowEvent(ctx, "wf-1", store.WorkflowEvent{At: t1, Kind: "started"}); err != nil {
		t.Fatalf("append workflow event: %v", err)
	}

	if err := leg.Ops().SaveCouncil(ctx, store.CouncilState{
		Version: 1, Bead: "proj-parent", Panel: "security", Phase: "done", StartedAt: t0, UpdatedAt: t1,
		Members: []store.CouncilMemberRun{{Role: "sec", Label: "Security", HelperBead: "proj-parent.1", Status: "done"}},
	}); err != nil {
		t.Fatalf("save council: %v", err)
	}

	// Singletons: notify, desktop, inbox-runner, digest + Layer2 decisions
	if err := leg.Ops().SaveNotifyStatus(ctx, store.NotifyStatusFile{
		Version:  1,
		Sinks:    map[string]store.NotifySinkState{"slack": {LastSuccessAt: t1, TotalSent: 1}},
		Episodes: map[string]store.NotifyEpisode{},
	}); err != nil {
		t.Fatalf("save notify status: %v", err)
	}
	if err := leg.Ops().SaveDesktopJournal(ctx, store.DesktopJournal{
		Version: 1,
		Items:   map[string]store.DesktopReceipt{"d1": {Bead: "proj-parent", Reason: "needs_me", State: "submitted", Attempts: 1, Detected: t1}},
	}); err != nil {
		t.Fatalf("save desktop journal: %v", err)
	}
	if err := leg.Ops().SaveInboxRunnerState(ctx, store.InboxRunnerState{
		Version:  1,
		Attempts: map[string]store.InboxRunnerAttempt{"inb-1": {Count: 1, LastAt: t1}},
	}); err != nil {
		t.Fatalf("save inbox runner: %v", err)
	}
	if err := leg.Ops().SaveDigestState(ctx, store.DigestState{
		At:    t1,
		Beads: map[string]int{"proj-parent": 1},
		PRs:   map[string]store.DigestPR{},
	}); err != nil {
		t.Fatalf("save digest state: %v", err)
	}
	if err := leg.Ops().SaveLayer2Decision(ctx, store.Layer2Decision{
		Hash: "deadbeef", Dialog: store.Layer2Dialog{Method: "confirm", Title: "Confirm", Message: "confirm?"},
		Raised: 1, RaisedAt: t0, LastRaisedAt: t1,
	}); err != nil {
		t.Fatalf("save layer2 decision: %v", err)
	}

	// Expected ready set: proj-parent (p0), proj-parent.1 (p1), task-unblocked-by-closed (p2).
	// Excluded: task-blocked (blocked by open proj-parent), task-deferred (future defer_until),
	// task-pinned (pinned=true), task-needs-me, task-auth-open, closed tasks.
	reader := &fixtureBeadsReader{
		beadsDir: beadsDir,
		doltHead: "dolthead0123456789abcdef",
		data: importer.BeadsData{
			BackendMode: "dolt-server",
			Tasks:       tasks,
			ReadyIDs:    []string{"proj-parent", "proj-parent.1", "task-unblocked-by-closed"},
			Memories:    memories,
			Authority: &importer.AuthorityData{
				Snapshot: snap,
				Commits:  commits,
			},
		},
	}
	return fullFixture{
		beadsDir:          beadsDir,
		stateDir:          stateDir,
		reader:            reader,
		now:               now,
		preCutoverCur:     preCutoverCur,
		legacyEventEp:     bounds.Epoch,
		maxEventSeq:       ev3.Seq,
		tapSecretBytes:    tapSecretBytes,
		cursorKeyBytes:    cursorKeyBytes,
		installationID:    installID,
		historyLineage:    lineage,
		t3SubmitKeyHash:   t3SubmitHash,
		t3CancelKeyHash:   t3CancelHash,
		t3TargetRunID:     t3TargetRunID,
		t3SubmitDigest:    t3SubmitDigest,
		t3CancelDigest:    t3CancelDigest,
		t3TargetCheckPlan: t3TargetCheckPlan,
	}
}

func TestImportFullFixtureDryRunCommitAndVerifyOnly(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	fx := buildFullLegacyFixture(t)

	baseOpts := importer.Options{
		FromBeads:      fx.beadsDir,
		FromState:      fx.stateDir,
		InstallationID: fx.installationID,
		HistoryLineage: fx.historyLineage,
		ExpectedPGData: testCluster.pgData,
		BeadsReader:    fx.reader,
		Now:            func() time.Time { return fx.now },
	}

	// Step A: --dry-run runs full 3-tier parity certification inside tx and rolls back.
	dryOpts := baseOpts
	dryOpts.DryRun = true
	dryRep, err := importer.Import(ctx, testCluster.adminDB, dryOpts)
	if err != nil {
		t.Fatalf("dry-run import failed: %v (failures=%v)", err, dryRep.ParityFailures)
	}
	if !dryRep.OK || !dryRep.Verified || dryRep.Committed || dryRep.Mode != "dry-run" {
		t.Fatalf("unexpected dry-run report flags: %+v", dryRep)
	}
	if !dryRep.ReadyTasksParity || !dryRep.StateRootParity || !dryRep.CommitChainValid {
		t.Fatalf("dry-run parity flags false: ready=%v root=%v chain=%v", dryRep.ReadyTasksParity, dryRep.StateRootParity, dryRep.CommitChainValid)
	}
	if !dryRep.KeyHygiene.OK || !slices.Equal(dryRep.KeyHygiene.ExcludedKeyFiles, []string{"events/cursor.key", "tap/secret"}) {
		t.Fatalf("unexpected D9 key hygiene report: %+v", dryRep.KeyHygiene)
	}
	if !slices.Contains(dryRep.NormalizedLegacyClosed, "task-legacy-closed") || !slices.Contains(dryRep.NormalizedLegacyClosed, "task-auth-legacy-closed") {
		t.Fatalf("expected legacy closed tasks in NormalizedLegacyClosed, got %v", dryRep.NormalizedLegacyClosed)
	}
	if len(dryRep.DedupedReviewRounds) != 2 {
		t.Fatalf("expected 2 pre-reset duplicate review rounds reported, got %+v", dryRep.DedupedReviewRounds)
	}
	if len(dryRep.DanglingReferences) == 0 {
		t.Fatalf("expected historical dangling references to be reported explicitly")
	}
	// Verify ZERO rows persisted to PostgreSQL after --dry-run!
	for _, tbl := range []string{"qm_core.tasks", "qm_core.events", "qm_core.store_import_runs", "qm_auth.installations"} {
		var n int
		if err := testCluster.adminDB.Pool().QueryRow(ctx, "SELECT count(*) FROM "+tbl).Scan(&n); err != nil {
			t.Fatalf("count %s after dry-run: %v", tbl, err)
		}
		if n != 0 {
			t.Fatalf("dry-run leaked %d rows into %s", n, tbl)
		}
	}

	// Step B: Real atomic import commits and records qm_core.store_import_runs.
	rep, err := importer.Import(ctx, testCluster.adminDB, baseOpts)
	if err != nil {
		t.Fatalf("real import failed: %v (failures=%v)", err, rep.ParityFailures)
	}
	if !rep.OK || !rep.Verified || !rep.Committed || rep.Mode != "import" {
		t.Fatalf("unexpected import report: %+v", rep)
	}
	if rep.SchemaEpoch < 2 {
		t.Fatalf("schema_epoch = %d, want >= 2", rep.SchemaEpoch)
	}
	if rep.EventLogEpoch == "" || rep.EventLogEpoch == fx.legacyEventEp {
		t.Fatalf("event_log_meta.epoch = %q was not rotated past legacy %q", rep.EventLogEpoch, fx.legacyEventEp)
	}

	// Verify qm_core.store_import_runs row recorded cleanly.
	var runVerified bool
	var runEpoch int64
	if err := testCluster.adminDB.Pool().QueryRow(ctx, `
		SELECT verified, schema_epoch FROM qm_core.store_import_runs ORDER BY id DESC LIMIT 1`).
		Scan(&runVerified, &runEpoch); err != nil {
		t.Fatalf("read store_import_runs: %v", err)
	}
	if !runVerified || runEpoch != rep.SchemaEpoch {
		t.Fatalf("store_import_runs verified=%v epoch=%d, want true / %d", runVerified, runEpoch, rep.SchemaEpoch)
	}

	// Step C: Verify interoperability with real least-privilege PostgreSQL store implementations!
	appDB := testCluster.openRole(t, postgres.RoleApp)
	authDB := testCluster.openRole(t, postgres.RoleAuthority)

	ts, err := postgres.NewTaskStore(appDB, postgres.TaskStoreOptions{})
	if err != nil {
		t.Fatalf("NewTaskStore: %v", err)
	}
	readyTasks, err := ts.Ready(ctx, 0)
	if err != nil {
		t.Fatalf("TaskStore.Ready: %v", err)
	}
	gotReady := make([]string, len(readyTasks))
	for i, rt := range readyTasks {
		gotReady[i] = rt.ID
	}
	if !slices.Equal(gotReady, fx.reader.data.ReadyIDs) {
		t.Fatalf("TaskStore.Ready = %v, want %v", gotReady, fx.reader.data.ReadyIDs)
	}
	childTask, err := ts.Get(ctx, "proj-parent.1")
	if err != nil {
		t.Fatalf("TaskStore.Get(proj-parent.1): %v", err)
	}
	if childTask.Notes != "line one\nline two\nAUTO: [worker L4 C2] checked" {
		t.Fatalf("TaskStore.Get notes round-trip mismatch: %q", childTask.Notes)
	}

	// Global autonomy "" scope round-trips cleanly via OpsStore.LoadAutonomy!
	opsStore := postgres.NewOpsStore(appDB, postgres.OperationalOptions{})
	autoState, ok, err := opsStore.LoadAutonomy(ctx)
	if err != nil || !ok {
		t.Fatalf("OpsStore.LoadAutonomy: ok=%v err=%v", ok, err)
	}
	if _, hasGlobalLease := autoState.Leases[""]; !hasGlobalLease {
		t.Fatalf("OpsStore.LoadAutonomy missing decoded global '' lease: %+v", autoState.Leases)
	}
	if _, hasGlobalBreaker := autoState.Breakers[""]; !hasGlobalBreaker {
		t.Fatalf("OpsStore.LoadAutonomy missing decoded global '' breaker: %+v", autoState.Breakers)
	}
	if stopped, err := opsStore.IsAutonomyStopped(ctx); err != nil || !stopped {
		t.Fatalf("OpsStore.IsAutonomyStopped = %v, %v; want true", stopped, err)
	}

	// Pre-cutover cur1.* cursor MUST fail with ErrCursorExpired, and next Append gets maxSeq+1!
	evStore, err := postgres.NewEventStore(appDB, postgres.EventStoreConfig{
		CursorKeyPath: filepath.Join(fx.stateDir, "events", "cursor.key"),
	})
	if err != nil {
		t.Fatalf("NewEventStore: %v", err)
	}
	defer evStore.Close()
	if _, _, err := evStore.PollScoped(ctx, store.ScopedEventPollRequest{
		Scope: store.CursorScope{
			PrincipalID: "operator",
			Audience:    "desk",
			StreamKind:  store.CursorStreamEvents,
		},
		Filter: store.EventFilter{Audiences: []string{"desk"}},
		Cursor: fx.preCutoverCur,
		Now:    fx.now,
	}); !errors.Is(err, store.ErrCursorExpired) {
		t.Fatalf("pre-cutover cursor error = %v, want ErrCursorExpired", err)
	}

	// WaitAuthority AuthorityStore.LoadSnapshot matches ComputeStateRoot!
	authStore, err := postgres.NewAuthorityStore(ctx, authDB, fx.installationID)
	if err != nil {
		t.Fatalf("NewAuthorityStore: %v", err)
	}
	loadedAuth, err := authStore.LoadSnapshot(ctx)
	if err != nil {
		t.Fatalf("AuthorityStore.LoadSnapshot: %v", err)
	}
	if gotRoot := waitauthority.ComputeStateRoot(loadedAuth); gotRoot != rep.StateRootSource {
		t.Fatalf("AuthorityStore ComputeStateRoot = %s, want %s", gotRoot, rep.StateRootSource)
	}

	// Imported keys/t3 and keys/t3/targets round-trip via least-privilege RunStore.
	if rep.TableCounts["idempotency_keys"] != 4 {
		t.Fatalf("idempotency_keys count = %d, want 4 (messages + 2 t3 + 1 t3-target)", rep.TableCounts["idempotency_keys"])
	}
	runStore := postgres.NewRunStore(appDB, postgres.OperationalOptions{})
	gotT3Sub, err := runStore.GetIdempotencyKey(ctx, "t3", fx.t3SubmitKeyHash)
	if err != nil || gotT3Sub == nil || gotT3Sub.State != store.IdempotencyKeyDone || gotT3Sub.RequestDigest != fx.t3SubmitDigest {
		t.Fatalf("GetIdempotencyKey(t3, submit) = (%+v, %v)", gotT3Sub, err)
	}
	gotT3Can, err := runStore.GetIdempotencyKey(ctx, "t3", fx.t3CancelKeyHash)
	if err != nil || gotT3Can == nil || gotT3Can.State != store.IdempotencyKeyDone || gotT3Can.RequestDigest != fx.t3CancelDigest {
		t.Fatalf("GetIdempotencyKey(t3, cancel) = (%+v, %v)", gotT3Can, err)
	}
	gotT3Target, err := runStore.GetIdempotencyKey(ctx, "t3-target", fx.t3TargetRunID)
	if err != nil || gotT3Target == nil || gotT3Target.State != store.IdempotencyKeyDone || gotT3Target.ID != fx.t3TargetRunID {
		t.Fatalf("GetIdempotencyKey(t3-target, %s) = (%+v, %v)", fx.t3TargetRunID, gotT3Target, err)
	}
	var decodedTarget map[string]any
	if err := json.Unmarshal(gotT3Target.Result, &decodedTarget); err != nil {
		t.Fatalf("unmarshal imported t3-target result: %v", err)
	}
	if decodedTarget["target"] != "example/repo#42" || decodedTarget["checked_plan_digest"] != fx.t3TargetCheckPlan {
		t.Fatalf("imported t3-target payload mismatch: %+v", decodedTarget)
	}

	// D9 check: tap/secret bytes must not exist anywhere in qm_core.tap_used_nonces or qm_core.memories or qm_core.events.
	var secretHits int
	if err := testCluster.adminDB.Pool().QueryRow(ctx, `
		SELECT (SELECT count(*) FROM qm_core.tap_used_nonces WHERE nonce LIKE '%SUPER-SECRET%')
		     + (SELECT count(*) FROM qm_core.memories WHERE value LIKE '%SUPER-SECRET%')
		     + (SELECT count(*) FROM qm_core.events WHERE payload::text LIKE '%SUPER-SECRET%')`).Scan(&secretHits); err != nil {
		t.Fatalf("D9 secret scan: %v", err)
	}
	if secretHits != 0 {
		t.Fatalf("D9 violation: found %d occurrences of tap/secret in PostgreSQL", secretHits)
	}

	// Step D: --verify-only passes even hours later (with default clock, aligning to store_import_runs.started_at!).
	verOpts := baseOpts
	verOpts.VerifyOnly = true
	verOpts.Now = nil
	verRep, err := importer.Import(ctx, testCluster.adminDB, verOpts)
	if err != nil {
		t.Fatalf("--verify-only failed: %v (failures=%v)", err, verRep.ParityFailures)
	}
	if !verRep.OK || !verRep.Verified || verRep.Committed || verRep.Mode != "verify-only" {
		t.Fatalf("unexpected --verify-only report: %+v", verRep)
	}

	// Step E: Next EventStore.Append gets seq = maxEventSeq + 1!
	appended, err := evStore.Append(ctx, store.ProtocolEvent{
		Kind:     store.EventKindRunFinished,
		Audience: []string{"desk"},
		Subject:  store.EventSubject{Bead: "proj-parent"},
		Text:     "post-cutover event",
	})
	if err != nil {
		t.Fatalf("post-cutover EventStore.Append: %v", err)
	}
	if appended.Seq != fx.maxEventSeq+1 {
		t.Fatalf("post-cutover event seq = %d, want %d", appended.Seq, fx.maxEventSeq+1)
	}

	// Step F: Re-running one-shot import against non-empty DB fails closed with ErrTargetNotEmpty.
	if _, err := importer.Import(ctx, testCluster.adminDB, baseOpts); !errors.Is(err, importer.ErrTargetNotEmpty) {
		t.Fatalf("re-import on non-empty DB = %v, want ErrTargetNotEmpty", err)
	}
}

func TestImportAutonomyStopOnlyPreservesNeverSavedMarker(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	stateDir := t.TempDir()
	// Write autonomy-off WITHOUT autonomy.json.
	if err := os.WriteFile(filepath.Join(stateDir, "autonomy-off"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromState:      stateDir,
		InstallationID: testCluster.installationID,
		ExpectedPGData: testCluster.pgData,
	})
	if err != nil || !rep.OK || !rep.Verified {
		t.Fatalf("stop-only import failed: err=%v rep=%+v", err, rep)
	}
	appDB := testCluster.openRole(t, postgres.RoleApp)
	ops := postgres.NewOpsStore(appDB, postgres.OperationalOptions{})
	if _, ok, err := ops.LoadAutonomy(ctx); err != nil || ok {
		t.Fatalf("LoadAutonomy on stop-only import: ok=%v err=%v; want ok=false", ok, err)
	}
	if stopped, err := ops.IsAutonomyStopped(ctx); err != nil || !stopped {
		t.Fatalf("IsAutonomyStopped = %v, %v; want true", stopped, err)
	}
}

func TestImportQuiescenceChecksAndFromSnapshotBypass(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()

	t.Run("live ticker pid", func(t *testing.T) {
		stateDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stateDir, "ticker.pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromState: stateDir, DryRun: true, InstallationID: testCluster.installationID, ExpectedPGData: testCluster.pgData,
		}); !errors.Is(err, importer.ErrActiveWriter) {
			t.Fatalf("live ticker.pid err = %v, want ErrActiveWriter", err)
		}
		// --from-snapshot bypasses live-writer checks.
		rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromState: stateDir, FromSnapshot: true, DryRun: true, InstallationID: testCluster.installationID, ExpectedPGData: testCluster.pgData,
		})
		if err != nil || !rep.OK {
			t.Fatalf("--from-snapshot failed: err=%v rep=%+v", err, rep)
		}
	})

	t.Run("live executor socket", func(t *testing.T) {
		stateDir, err := os.MkdirTemp("/tmp", "qmex")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
		runDir := filepath.Join(stateDir, "run")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", filepath.Join(runDir, "executor.sock"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()

		if _, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromState: stateDir, DryRun: true, InstallationID: testCluster.installationID, ExpectedPGData: testCluster.pgData,
		}); !errors.Is(err, importer.ErrActiveWriter) {
			t.Fatalf("live executor.sock err = %v, want ErrActiveWriter", err)
		}
	})

	t.Run("live headless flock lease", func(t *testing.T) {
		stateDir := t.TempDir()
		hDir := filepath.Join(stateDir, "headless")
		if err := os.MkdirAll(hDir, 0o700); err != nil {
			t.Fatal(err)
		}
		lf, err := os.OpenFile(filepath.Join(hDir, "consumer.lease"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lf.Close() }()
		if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()

		if _, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromState: stateDir, DryRun: true, InstallationID: testCluster.installationID, ExpectedPGData: testCluster.pgData,
		}); !errors.Is(err, importer.ErrActiveWriter) {
			t.Fatalf("live headless lease err = %v, want ErrActiveWriter", err)
		}
	})
}

func TestImportMidImportMutationAbortsWithZeroPartialWrites(t *testing.T) {
	ctx := context.Background()

	t.Run("state-dir mutated mid-import", func(t *testing.T) {
		testCluster.reset(t)
		fx := buildFullLegacyFixture(t)
		_, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromBeads:      fx.beadsDir,
			FromState:      fx.stateDir,
			InstallationID: fx.installationID,
			ExpectedPGData: testCluster.pgData,
			BeadsReader:    fx.reader,
			Now:            func() time.Time { return fx.now },
			BeforeCommitHook: func(context.Context) error {
				return os.WriteFile(filepath.Join(fx.stateDir, "friction.jsonl"), []byte(`{"version":1,"at":"2026-01-01T00:00:00Z","category":"env","summary":"mutated"}`+"\n"), 0o600)
			},
		})
		if !errors.Is(err, importer.ErrSourceMutated) {
			t.Fatalf("mid-import state mutation err = %v, want ErrSourceMutated", err)
		}
		var n int
		if err := testCluster.adminDB.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.tasks`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("mid-import abort left %d partial task rows", n)
		}
	})

	t.Run("beads last-touched mutated mid-import", func(t *testing.T) {
		testCluster.reset(t)
		fx := buildFullLegacyFixture(t)
		_, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromBeads:      fx.beadsDir,
			FromState:      fx.stateDir,
			InstallationID: fx.installationID,
			ExpectedPGData: testCluster.pgData,
			BeadsReader:    fx.reader,
			Now:            func() time.Time { return fx.now },
			BeforeCommitHook: func(context.Context) error {
				return os.WriteFile(filepath.Join(fx.beadsDir, "last-touched"), []byte("9999999999\n"), 0o600)
			},
		})
		if !errors.Is(err, importer.ErrSourceMutated) {
			t.Fatalf("mid-import beads mutation err = %v, want ErrSourceMutated", err)
		}
		var n int
		if err := testCluster.adminDB.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.store_import_runs`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("mid-import abort left %d store_import_runs rows", n)
		}
	})

	t.Run("dolt working-set hash mutated mid-import with unchanged HEAD", func(t *testing.T) {
		testCluster.reset(t)
		fx := buildFullLegacyFixture(t)
		fx.reader.doltWorking = "work-initial-111"
		_, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromBeads:      fx.beadsDir,
			FromState:      fx.stateDir,
			InstallationID: fx.installationID,
			ExpectedPGData: testCluster.pgData,
			BeadsReader:    fx.reader,
			Now:            func() time.Time { return fx.now },
			BeforeCommitHook: func(context.Context) error {
				fx.reader.doltWorking = "work-mutated-222"
				return nil
			},
		})
		if !errors.Is(err, importer.ErrSourceMutated) {
			t.Fatalf("mid-import working-set mutation err = %v, want ErrSourceMutated", err)
		}
		var n int
		if err := testCluster.adminDB.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.tasks`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("mid-import working-set abort left %d partial task rows", n)
		}
	})
}

func TestImportKeyHygieneRefusesSecretsInsidePGDATA(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	stateDir := t.TempDir()

	if _, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromState:      stateDir,
		DryRun:         true,
		ExpectedPGData: testCluster.pgData,
		TapSecretPath:  filepath.Join(testCluster.pgData, "tap-secret"),
	}); !errors.Is(err, importer.ErrKeyHygiene) {
		t.Fatalf("tap secret inside PGDATA err = %v, want ErrKeyHygiene", err)
	}

	if _, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromState:      stateDir,
		DryRun:         true,
		ExpectedPGData: testCluster.pgData,
		CursorKeyPath:  filepath.Join(testCluster.pgData, "cursor.key"),
	}); !errors.Is(err, importer.ErrKeyHygiene) {
		t.Fatalf("cursor key inside PGDATA err = %v, want ErrKeyHygiene", err)
	}
}

func TestImportParityMismatchRollsBackCleanly(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	fx := buildFullLegacyFixture(t)
	// Corrupt source ReadyIDs to force a Tier 3 ready_tasks parity mismatch.
	fx.reader.data.ReadyIDs = []string{"proj-parent"}

	rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromBeads:      fx.beadsDir,
		FromState:      fx.stateDir,
		InstallationID: fx.installationID,
		ExpectedPGData: testCluster.pgData,
		BeadsReader:    fx.reader,
		Now:            func() time.Time { return fx.now },
	})
	if !errors.Is(err, importer.ErrParityMismatch) {
		t.Fatalf("parity mismatch err = %v, want ErrParityMismatch", err)
	}
	if rep.Verified || rep.Committed || rep.ReadyTasksParity {
		t.Fatalf("unexpected report on mismatch: %+v", rep)
	}
	var n int
	if err := testCluster.adminDB.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.tasks`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("parity mismatch left %d rows in qm_core.tasks", n)
	}
}

func TestImportDryRunOnUnmigratedDatabaseZeroWrites(t *testing.T) {
	ctx := context.Background()
	unmigratedDBName := "qm_unmigrated_dryrun"
	cmd := exec.CommandContext(ctx, testCluster.psql, "-h", testCluster.socketDir, "-p", strconv.Itoa(testCluster.port),
		"-d", "postgres", "-X", "-v", "ON_ERROR_STOP=1",
		"-c", fmt.Sprintf("CREATE DATABASE %s", unmigratedDBName),
		"-c", fmt.Sprintf("COMMENT ON DATABASE %s IS '%s%s'", unmigratedDBName, postgres.IdentityCommentPrefix, testCluster.installationID))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create unmigrated db: %v: %s", err, strings.TrimSpace(string(out)))
	}
	t.Cleanup(func() {
		_ = exec.Command(testCluster.psql, "-h", testCluster.socketDir, "-p", strconv.Itoa(testCluster.port),
			"-d", "postgres", "-X", "-c", "DROP DATABASE IF EXISTS "+unmigratedDBName).Run()
	})

	db, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              testCluster.socketDir,
		Port:                   testCluster.port,
		Database:               unmigratedDBName,
		ExpectedInstallationID: testCluster.installationID,
		ExpectedPGData:         testCluster.pgData,
		AllowEmptyIdentity:     false,
	})
	if err != nil {
		t.Fatalf("open unmigrated db: %v", err)
	}
	defer db.Close()

	fx := buildFullLegacyFixture(t)
	rep, err := importer.Import(ctx, db, importer.Options{
		FromBeads:      fx.beadsDir,
		FromState:      fx.stateDir,
		DryRun:         true,
		InstallationID: fx.installationID,
		ExpectedPGData: testCluster.pgData,
		BeadsReader:    fx.reader,
		Now:            func() time.Time { return fx.now },
	})
	if err != nil || !rep.OK || !rep.Verified || rep.Committed {
		t.Fatalf("dry-run on unmigrated db failed: err=%v rep=%+v", err, rep)
	}

	// Confirm zero schema objects were persisted to the unmigrated DB!
	var hasCore bool
	if err := db.Pool().QueryRow(ctx, `SELECT to_regclass('qm_core.tasks') IS NOT NULL`).Scan(&hasCore); err != nil {
		t.Fatal(err)
	}
	if hasCore {
		t.Fatalf("dry-run persisted qm_core.tasks into unmigrated DB")
	}
}

func TestExportLegacyRollbackDeltaAndReplayScript(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	fx := buildFullLegacyFixture(t)

	// 1. Import baseline at T0 (10 minutes ago).
	t0 := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromBeads:      fx.beadsDir,
		FromState:      fx.stateDir,
		InstallationID: fx.installationID,
		ExpectedPGData: testCluster.pgData,
		BeadsReader:    fx.reader,
		Now:            func() time.Time { return t0 },
	})
	if err != nil || !rep.Committed {
		t.Fatalf("baseline import: err=%v rep=%+v", err, rep)
	}

	// 2. Write post-cutover mutations via real PostgreSQL stores (at current now() > t0).
	appDB := testCluster.openRole(t, postgres.RoleApp)
	ts, err := postgres.NewTaskStore(appDB, postgres.TaskStoreOptions{Actor: "worker-post"})
	if err != nil {
		t.Fatalf("NewTaskStore: %v", err)
	}
	newTask, err := ts.Create(ctx, store.TaskCreateInput{
		Title:       "Post-cutover task with 'quotes'",
		Description: "Created after Postgres cutover",
		Priority:    1,
		Labels:      []string{"repo:alpha", "post-cutover"},
		BlockedBy:   []string{"proj-parent"},
	})
	if err != nil {
		t.Fatalf("create post-cutover task: %v", err)
	}
	if _, err := ts.AddNote(ctx, newTask.ID, "worker-post", "post-cutover note body"); err != nil {
		t.Fatalf("add post-cutover note: %v", err)
	}
	if err := ts.RememberMemory(ctx, "post.lesson", "rollback export verified", "worker-post"); err != nil {
		t.Fatalf("remember post-cutover memory: %v", err)
	}
	// Also close an open task post-cutover under qm_authority so we verify replay.sh
	// comments out closed tasks instead of emitting an unguarded raw `bd close`.
	if _, err := testCluster.adminDB.Pool().Exec(ctx, `
		DO $$
		BEGIN
			SET LOCAL ROLE qm_authority;
			INSERT INTO qm_auth.close_proofs
				(task_id, task_incarnation, close_mode, eval_state, commit_pos, fence_term, verifier_status, proof_json)
			VALUES ('task-unblocked-by-closed', 1, 'direct_local_operator', 'human_evaluated', 0, 0, 'not_run', '{"ok":true}');
			UPDATE qm_core.tasks
			SET status = 'closed', close_admissions = 1, closed_at = now(), updated_at = now(), close_reason = 'closed post-cutover'
			WHERE id = 'task-unblocked-by-closed';
		END
		$$;`); err != nil {
		t.Fatalf("close post-cutover task: %v", err)
	}

	// 3. Export default delta (cutoff = latest verified store_import_runs.completed_at).
	outDir := filepath.Join(t.TempDir(), "rollback-export")
	expRep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{OutDir: outDir})
	if err != nil {
		t.Fatalf("ExportLegacy: %v", err)
	}
	if !expRep.OK || expRep.SinceSource != "latest_import_run" {
		t.Fatalf("unexpected ExportReport: %+v", expRep)
	}
	if expRep.TaskCount != 2 {
		t.Fatalf("delta TaskCount = %d, want 2 (newTask + closed post-cutover task)", expRep.TaskCount)
	}
	if expRep.NoteCount != 1 {
		t.Fatalf("delta NoteCount = %d, want 1", expRep.NoteCount)
	}
	if expRep.MemoryCount != 1 {
		t.Fatalf("delta MemoryCount = %d, want 1", expRep.MemoryCount)
	}
	if !slices.Equal(expRep.ClosedTasks, []string{"task-unblocked-by-closed"}) {
		t.Fatalf("ClosedTasks = %v, want [task-unblocked-by-closed]", expRep.ClosedTasks)
	}

	// Verify directory permissions (0700), file permissions (0600), and SHA-256 manifest parity.
	if fi, err := os.Stat(outDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("export dir perm = %v (err=%v), want 0700", fi.Mode().Perm(), err)
	}
	manifestBytes, err := os.ReadFile(filepath.Join(outDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var manifest importer.ExportReport
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}
	if len(manifest.Files) != 4 {
		t.Fatalf("manifest files = %+v, want 4", manifest.Files)
	}
	for _, fd := range manifest.Files {
		p := filepath.Join(outDir, fd.Name)
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s perm = %v (err=%v), want 0600", fd.Name, fi.Mode().Perm(), err)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := store.SHA256Hex(raw); got != fd.SHA256 {
			t.Fatalf("%s sha256 = %s, manifest says %s", fd.Name, got, fd.SHA256)
		}
	}

	// Verify tasks.jsonl parses cleanly as ExportedTask JSONL.
	tasksRaw, _ := os.ReadFile(filepath.Join(outDir, "tasks.jsonl"))
	var exportedIDs []string
	for _, line := range strings.Split(strings.TrimSpace(string(tasksRaw)), "\n") {
		var et importer.ExportedTask
		if err := json.Unmarshal([]byte(line), &et); err != nil {
			t.Fatalf("unmarshal tasks.jsonl line %q: %v", line, err)
		}
		exportedIDs = append(exportedIDs, et.ID)
	}
	if !slices.Contains(exportedIDs, newTask.ID) || !slices.Contains(exportedIDs, "task-unblocked-by-closed") {
		t.Fatalf("tasks.jsonl IDs = %v, missing expected post-cutover tasks", exportedIDs)
	}

	// Verify replay.sh has safe shell-quoted commands and NEVER emits raw `bd close`.
	replayRaw, _ := os.ReadFile(filepath.Join(outDir, "replay.sh"))
	replayStr := string(replayRaw)
	if strings.Contains(replayStr, "\nbd close ") || strings.Contains(replayStr, "  bd close ") {
		t.Fatalf("replay.sh must never emit unguarded raw bd close:\n%s", replayStr)
	}
	if !strings.Contains(replayStr, "bd create --id "+newTask.ID) {
		t.Fatalf("replay.sh missing idempotent bd create --id for newly created task:\n%s", replayStr)
	}
	if !strings.Contains(replayStr, "# REVIEW BEFORE REPLAY: task task-unblocked-by-closed") {
		t.Fatalf("replay.sh missing review comment for closed task:\n%s", replayStr)
	}
	if !strings.Contains(replayStr, "bd remember --key post.lesson -- 'rollback export verified'") {
		t.Fatalf("replay.sh missing memory replay command:\n%s", replayStr)
	}

	// 4. Verify --all exports every task and memory.
	allDir := filepath.Join(t.TempDir(), "rollback-all")
	allRep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{OutDir: allDir, All: true})
	if err != nil {
		t.Fatalf("ExportLegacy --all: %v", err)
	}
	if allRep.SinceSource != "all" || allRep.TaskCount != len(fx.reader.data.Tasks)+1 || allRep.MemoryCount != len(fx.reader.data.Memories)+1 {
		t.Fatalf("unexpected --all export counts: %+v", allRep)
	}
}

func TestImportParentCycleTopologicalBreaking(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	reader := &fixtureBeadsReader{
		beadsDir: t.TempDir(),
		doltHead: "head-cycles",
		data: importer.BeadsData{
			BackendMode: "fixture",
			Tasks: []store.Task{
				// 2-node parent cycle: cycle-a <-> cycle-b
				{ID: "cycle-a", Title: "Cycle A", Status: store.StatusOpen, Priority: 1, Type: "task", Parent: "cycle-b", CreatedAt: now, UpdatedAt: now},
				{ID: "cycle-b", Title: "Cycle B", Status: store.StatusOpen, Priority: 1, Type: "task", Parent: "cycle-a", CreatedAt: now, UpdatedAt: now},
				// 3-node parent cycle: tri-a -> tri-b -> tri-c -> tri-a
				{ID: "tri-a", Title: "Tri A", Status: store.StatusOpen, Priority: 2, Type: "task", Parent: "tri-b", CreatedAt: now, UpdatedAt: now},
				{ID: "tri-b", Title: "Tri B", Status: store.StatusOpen, Priority: 2, Type: "task", Parent: "tri-c", CreatedAt: now, UpdatedAt: now},
				{ID: "tri-c", Title: "Tri C", Status: store.StatusOpen, Priority: 2, Type: "task", Parent: "tri-a", CreatedAt: now, UpdatedAt: now},
			},
			ReadyIDs: []string{"cycle-a", "cycle-b", "tri-a", "tri-b", "tri-c"},
		},
	}

	rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromBeads:      reader.beadsDir,
		FromState:      t.TempDir(),
		FromSnapshot:   true,
		InstallationID: testCluster.installationID,
		ExpectedPGData: testCluster.pgData,
		BeadsReader:    reader,
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Import with parent cycles failed: %v", err)
	}
	if !rep.OK || !rep.Verified || !rep.Committed || rep.TableCounts["tasks"] != 5 {
		t.Fatalf("unexpected report: %+v", rep)
	}

	// Verify both cycles were broken on the back-edge and reported in DanglingReferences.
	var cycleRefs []string
	for _, d := range rep.DanglingReferences {
		if d.Disposition == "nulled_parent_cycle" {
			cycleRefs = append(cycleRefs, d.RecordID+"->"+d.MissingID)
		}
	}
	if !slices.Equal(cycleRefs, []string{"cycle-b->cycle-a", "tri-c->tri-a"}) {
		t.Fatalf("nulled_parent_cycle refs = %v, want [cycle-b->cycle-a tri-c->tri-a]", cycleRefs)
	}

	// Confirm non-cyclic links persisted cleanly in qm_core.tasks.
	gotParent := map[string]string{}
	rows, err := testCluster.adminDB.Pool().Query(ctx, `SELECT id, COALESCE(parent_id, '') FROM qm_core.tasks`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, par string
		if err := rows.Scan(&id, &par); err != nil {
			t.Fatal(err)
		}
		gotParent[id] = par
	}
	wantParent := map[string]string{
		"cycle-a": "cycle-b",
		"cycle-b": "",
		"tri-a":   "tri-b",
		"tri-b":   "tri-c",
		"tri-c":   "",
	}
	for id, want := range wantParent {
		if gotParent[id] != want {
			t.Errorf("task %s parent_id = %q, want %q", id, gotParent[id], want)
		}
	}
}

func TestImportStoreIdentityConflictFailsClosed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	seedIdentity := func(t *testing.T, id, lineage string, epoch int64) {
		t.Helper()
		testCluster.reset(t)
		if _, err := testCluster.adminDB.Pool().Exec(ctx, `
			INSERT INTO qm_core.store_identity (id, installation_id, history_lineage, schema_epoch)
			VALUES (1, $1, $2, $3)`, id, lineage, epoch); err != nil {
			t.Fatalf("seed store_identity: %v", err)
		}
	}

	makeAuthReader := func(instID, lineage string) *fixtureBeadsReader {
		snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
			InstallationID:    instID,
			HistoryLineage:    lineage,
			Epoch:             1,
			Mode:              waitauthority.AuthorityGradeAuthoritativeV2,
			MinVersion:        1,
			FenceTerm:         1,
			CommitPos:         0,
			Barrier:           waitauthority.BarrierActive,
			ContinuityProved:  true,
			LastTimeHighWater: now,
		})
		return &fixtureBeadsReader{
			beadsDir: t.TempDir(),
			data: importer.BeadsData{
				BackendMode: "fixture",
				Authority:   &importer.AuthorityData{Snapshot: snap},
			},
		}
	}

	t.Run("explicit installation_id disagrees with existing store_identity", func(t *testing.T) {
		seedIdentity(t, "qm-existing", "lin-existing", 1)
		_, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromState:      t.TempDir(),
			FromSnapshot:   true,
			InstallationID: "qm-different",
			ExpectedPGData: testCluster.pgData,
			Now:            func() time.Time { return now },
		})
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("err = %v, want store.ErrConflict", err)
		}
		var epoch int64
		if err := testCluster.adminDB.Pool().QueryRow(ctx, `SELECT schema_epoch FROM qm_core.store_identity WHERE id = 1`).Scan(&epoch); err != nil || epoch != 1 {
			t.Fatalf("store_identity mutated on conflict: epoch=%d err=%v", epoch, err)
		}
	})

	t.Run("explicit history_lineage disagrees with existing store_identity", func(t *testing.T) {
		seedIdentity(t, "qm-existing", "lin-existing", 1)
		_, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromState:      t.TempDir(),
			FromSnapshot:   true,
			InstallationID: "qm-existing",
			HistoryLineage: "lin-different",
			ExpectedPGData: testCluster.pgData,
			Now:            func() time.Time { return now },
		})
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("err = %v, want store.ErrConflict", err)
		}
	})

	t.Run("distinct wait_authority installation_id preserved independently from cluster store_identity", func(t *testing.T) {
		seedIdentity(t, "qm-cluster-init", "lin-cluster-init", 1)
		r := makeAuthReader("qm-legacy-witness", "lin-legacy-witness")
		rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromBeads:      r.beadsDir,
			FromState:      t.TempDir(),
			FromSnapshot:   true,
			InstallationID: "qm-cluster-init",
			HistoryLineage: "lin-cluster-init",
			ExpectedPGData: testCluster.pgData,
			BeadsReader:    r,
			Now:            func() time.Time { return now },
		})
		if err != nil || !rep.Committed || !rep.Verified || !rep.StateRootParity {
			t.Fatalf("distinct cluster vs authority identity import failed: err=%v rep=%+v", err, rep)
		}
		if rep.InstallationID != "qm-cluster-init" || rep.HistoryLineage != "lin-cluster-init" || rep.SchemaEpoch != 2 {
			t.Fatalf("unexpected store_identity in report: %+v", rep)
		}
		var authInstID, authLineage string
		if err := testCluster.adminDB.Pool().QueryRow(ctx, `SELECT installation_id, history_lineage FROM qm_auth.installations`).Scan(&authInstID, &authLineage); err != nil {
			t.Fatalf("read qm_auth.installations: %v", err)
		}
		if authInstID != "qm-legacy-witness" || authLineage != "lin-legacy-witness" {
			t.Fatalf("qm_auth.installations = (%q, %q), want (qm-legacy-witness, lin-legacy-witness)", authInstID, authLineage)
		}
	})

	t.Run("fresh empty store_identity with explicit cluster ID preserves distinct wait_authority installation_id", func(t *testing.T) {
		testCluster.reset(t)
		r := makeAuthReader("qm-legacy-witness", "lin-legacy-witness")
		rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromBeads:      r.beadsDir,
			FromState:      t.TempDir(),
			FromSnapshot:   true,
			InstallationID: "qm-cluster-random",
			ExpectedPGData: testCluster.pgData,
			BeadsReader:    r,
			Now:            func() time.Time { return now },
		})
		if err != nil || !rep.Committed || !rep.Verified || !rep.StateRootParity {
			t.Fatalf("import with store-init cluster ID + distinct authority ID failed: err=%v rep=%+v", err, rep)
		}
		if rep.InstallationID != "qm-cluster-random" {
			t.Fatalf("rep.InstallationID = %q, want qm-cluster-random", rep.InstallationID)
		}
		var authInstID string
		if err := testCluster.adminDB.Pool().QueryRow(ctx, `SELECT installation_id FROM qm_auth.installations`).Scan(&authInstID); err != nil {
			t.Fatal(err)
		}
		if authInstID != "qm-legacy-witness" {
			t.Fatalf("qm_auth.installations.installation_id = %q, want qm-legacy-witness", authInstID)
		}
	})

	t.Run("matching identity bumps schema_epoch cleanly", func(t *testing.T) {
		seedIdentity(t, "qm-existing", "lin-existing", 3)
		r := makeAuthReader("qm-existing", "lin-existing")
		rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromBeads:      r.beadsDir,
			FromState:      t.TempDir(),
			FromSnapshot:   true,
			InstallationID: "qm-existing",
			HistoryLineage: "lin-existing",
			ExpectedPGData: testCluster.pgData,
			BeadsReader:    r,
			Now:            func() time.Time { return now },
		})
		if err != nil || !rep.Committed || rep.SchemaEpoch != 4 {
			t.Fatalf("matching identity import failed: err=%v rep=%+v", err, rep)
		}
	})
}

func TestImportPrunedEventLogAdvancesSequenceToFloor(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		floorSeq  int64
		latestSeq int64
		wantNext  int64
	}{
		{name: "floor_50_empty_log", floorSeq: 50, latestSeq: 49, wantNext: 50},
		{name: "floor_50_latest_65_empty_log", floorSeq: 50, latestSeq: 65, wantNext: 66},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testCluster.reset(t)
			stateDir := t.TempDir()
			evDir := filepath.Join(stateDir, "events")
			if err := os.MkdirAll(evDir, 0o700); err != nil {
				t.Fatal(err)
			}
			metaBytes, err := json.Marshal(store.EventLogMeta{
				V:         store.ProtocolVersion,
				Lineage:   "lin-pruned",
				Epoch:     "ep-pruned-old",
				FloorSeq:  tc.floorSeq,
				LatestSeq: tc.latestSeq,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(evDir, "meta.json"), metaBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			// Empty log.jsonl (0 retained rows after pruning).
			if err := os.WriteFile(filepath.Join(evDir, "log.jsonl"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			cursorKey := filepath.Join(evDir, "cursor.key")
			if err := os.WriteFile(cursorKey, make([]byte, 32), 0o600); err != nil {
				t.Fatal(err)
			}

			rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
				FromState:      stateDir,
				FromSnapshot:   true,
				InstallationID: testCluster.installationID,
				ExpectedPGData: testCluster.pgData,
				CursorKeyPath:  cursorKey,
				Now:            func() time.Time { return now },
			})
			if err != nil || !rep.OK || !rep.Verified || !rep.Committed {
				t.Fatalf("pruned event log import failed: err=%v rep=%+v", err, rep)
			}
			if rep.EventLogEpoch == "" || rep.EventLogEpoch == "ep-pruned-old" {
				t.Fatalf("event epoch not rotated: %q", rep.EventLogEpoch)
			}

			// Verify --verify-only passes on the pruned event log too.
			vrep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
				FromState:      stateDir,
				VerifyOnly:     true,
				InstallationID: testCluster.installationID,
				ExpectedPGData: testCluster.pgData,
				CursorKeyPath:  cursorKey,
				Now:            func() time.Time { return now },
			})
			if err != nil || !vrep.OK || !vrep.Verified {
				t.Fatalf("verify-only on pruned event log failed: err=%v rep=%+v", err, vrep)
			}

			// Appending the very next event via real Postgres EventStore must receive
			// seq == wantNext (>= floor_seq) and be visible via Poll / Bounds!
			appDB := testCluster.openRole(t, postgres.RoleApp)
			es, err := postgres.NewEventStore(appDB, postgres.EventStoreConfig{CursorKeyPath: cursorKey})
			if err != nil {
				t.Fatalf("NewEventStore: %v", err)
			}
			defer es.Close()

			appended, err := es.Append(ctx, store.ProtocolEvent{
				Kind:     store.EventKindRunCreated,
				Audience: []string{"desk"},
				Text:     "first post-prune event",
			})
			if err != nil {
				t.Fatalf("EventStore.Append after pruned import: %v", err)
			}
			if appended.Seq != tc.wantNext {
				t.Fatalf("post-prune appended seq = %d, want %d (must stay >= floor_seq %d)", appended.Seq, tc.wantNext, tc.floorSeq)
			}
			page, err := es.Poll(ctx, store.EventPollRequest{Since: tc.wantNext - 1, Limit: 10})
			if err != nil {
				t.Fatalf("EventStore.Poll: %v", err)
			}
			if len(page.Events) != 1 || page.Events[0].Seq != tc.wantNext {
				t.Fatalf("Poll after pruned import returned %+v, want single event seq=%d", page.Events, tc.wantNext)
			}
		})
	}
}

func TestExportLegacyReplayOrderingAndFlagEscaping(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Insert tasks where child ("a-child") sorts BEFORE parent ("z-parent") and
	// dependent ("a-dependent") sorts BEFORE blocker ("z-blocker"), plus a note
	// beginning with '-' that would be parsed as a CLI flag without `--`.
	if _, err := testCluster.adminDB.Pool().Exec(ctx, `
		DO $$
		BEGIN
			SET LOCAL ROLE qm_authority;
			INSERT INTO qm_core.tasks (id, title, status, priority, issue_type, parent_id, created_at, updated_at)
			VALUES
				('z-parent', 'Parent task', 'open', 1, 'epic', NULL, now(), now()),
				('a-child', 'Child task', 'open', 1, 'task', 'z-parent', now(), now()),
				('z-blocker', 'Blocker task', 'open', 1, 'task', NULL, now(), now()),
				('a-dependent', 'Dependent task', 'open', 2, 'task', NULL, now(), now());
			INSERT INTO qm_core.task_dependencies (task_id, depends_on_task_id, dep_type, created_at)
			VALUES
				('a-dependent', 'z-blocker', 'blocks', now()),
				('a-child', 'z-parent', 'parent-child', now());
			INSERT INTO qm_core.task_notes (task_id, seq, actor, body, created_at)
			VALUES ('a-child', 1, 'worker', '- leading dash note --help', now());
		END
		$$;`); err != nil {
		t.Fatalf("seed export ordering fixture: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "ordered-export")
	expRep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{
		OutDir: outDir,
		All:    true,
		Now:    func() time.Time { return now },
	})
	if err != nil || !expRep.OK || expRep.TaskCount != 4 || expRep.DepCount != 2 || expRep.NoteCount != 1 {
		t.Fatalf("ExportLegacy failed: err=%v rep=%+v", err, expRep)
	}

	replayRaw, err := os.ReadFile(filepath.Join(outDir, "replay.sh"))
	if err != nil {
		t.Fatal(err)
	}
	replayStr := string(replayRaw)

	idxParent := strings.Index(replayStr, "bd create --id z-parent")
	idxChild := strings.Index(replayStr, "bd create --id a-child")
	idxDepTask := strings.Index(replayStr, "bd create --id a-dependent")
	idxBlocker := strings.Index(replayStr, "bd create --id z-blocker")
	idxDepAdd := strings.Index(replayStr, "bd dep add a-dependent z-blocker")
	if idxParent < 0 || idxChild < 0 || idxParent >= idxChild {
		t.Fatalf("replay.sh must emit parent z-parent before child a-child:\n%s", replayStr)
	}
	if idxDepTask < 0 || idxBlocker < 0 || idxDepAdd < 0 || idxDepAdd <= idxDepTask || idxDepAdd <= idxBlocker {
		t.Fatalf("replay.sh must emit bd dep add in second pass after all tasks exist:\n%s", replayStr)
	}
	if strings.Contains(replayStr, "bd dep add a-child z-parent") {
		t.Fatalf("replay.sh should deduplicate parent-child dep already passed via --parent:\n%s", replayStr)
	}
	if !strings.Contains(replayStr, "bd note a-child -- '- leading dash note --help'") {
		t.Fatalf("replay.sh must emit '--' before note body:\n%s", replayStr)
	}

	// Execute replay.sh under bash with a strict stub `bd` that enforces:
	//  - --parent target must already exist
	//  - `bd dep add` source and target must both already exist
	//  - `bd note` must pass `--` before any note starting with '-'
	stubDir := t.TempDir()
	stateFile := filepath.Join(stubDir, "created.txt")
	notesFile := filepath.Join(stubDir, "notes.txt")
	depsFile := filepath.Join(stubDir, "deps.txt")
	bdStub := "#!/usr/bin/env bash\n" +
		"set -euo pipefail\n" +
		"STATE=" + strconv.Quote(stateFile) + "\n" +
		"NOTES=" + strconv.Quote(notesFile) + "\n" +
		"DEPS=" + strconv.Quote(depsFile) + "\n" +
		"touch \"$STATE\" \"$NOTES\" \"$DEPS\"\n" +
		"cmd=\"$1\"; shift\n" +
		"case \"$cmd\" in\n" +
		"  show) grep -Fxq \"$1\" \"$STATE\" ;;\n" +
		"  create)\n" +
		"    id=\"\"; parent=\"\"\n" +
		"    while [[ $# -gt 0 ]]; do\n" +
		"      case \"$1\" in\n" +
		"        --id) id=\"$2\"; shift 2 ;;\n" +
		"        --parent) parent=\"$2\"; shift 2 ;;\n" +
		"        *) shift ;;\n" +
		"      esac\n" +
		"    done\n" +
		"    if [[ -n \"$parent\" ]] && ! grep -Fxq \"$parent\" \"$STATE\"; then\n" +
		"      echo \"missing parent $parent before creating $id\" >&2; exit 10\n" +
		"    fi\n" +
		"    echo \"$id\" >> \"$STATE\"\n" +
		"    ;;\n" +
		"  dep)\n" +
		"    shift # add\n" +
		"    src=\"$1\"; dst=\"$2\"\n" +
		"    grep -Fxq \"$src\" \"$STATE\" || { echo \"missing dep src $src\" >&2; exit 11; }\n" +
		"    grep -Fxq \"$dst\" \"$STATE\" || { echo \"missing dep dst $dst\" >&2; exit 12; }\n" +
		"    echo \"$src->$dst\" >> \"$DEPS\"\n" +
		"    ;;\n" +
		"  note)\n" +
		"    id=\"$1\"; shift\n" +
		"    grep -Fxq \"$id\" \"$STATE\" || { echo \"missing note task $id\" >&2; exit 13; }\n" +
		"    if [[ \"$1\" == \"--\" ]]; then shift; elif [[ \"$1\" == -* ]]; then echo \"unescaped flag in bd note: $1\" >&2; exit 14; fi\n" +
		"    echo \"$id:$1\" >> \"$NOTES\"\n" +
		"    ;;\n" +
		"  *)\n" +
		"    echo \"unexpected bd cmd: $cmd $*\" >&2; exit 15 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(stubDir, "bd"), []byte(bdStub), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "bash", filepath.Join(outDir, "replay.sh"))
	cmd.Env = append(os.Environ(), "PATH="+stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("executing replay.sh failed: %v\noutput: %s\nscript:\n%s", err, string(out), replayStr)
	}
	gotNotes, _ := os.ReadFile(notesFile)
	if !strings.Contains(string(gotNotes), "a-child:- leading dash note --help") {
		t.Fatalf("replayed notes = %q, missing leading-dash note", string(gotNotes))
	}
	gotDeps, _ := os.ReadFile(depsFile)
	if !strings.Contains(string(gotDeps), "a-dependent->z-blocker") {
		t.Fatalf("replayed deps = %q, missing a-dependent->z-blocker", string(gotDeps))
	}
}

func TestImportReviewLoopResetDropsPreResetRoundTwo(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	stateDir := t.TempDir()

	leg, err := legacy.Open(legacy.Config{StateDir: stateDir, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	shaA := strings.Repeat("1", 40)
	shaB := strings.Repeat("2", 40)
	shaC := strings.Repeat("3", 40)
	// Loop ran round 1 (shaA), round 2 (shaB), then reset back to round 1 (shaC, CurrentRound=1).
	if err := leg.Reviews().Save(ctx, store.ReviewLoopState{
		Version:      store.ReviewLoopSchemaVersion,
		Bead:         "rev-task",
		State:        store.ReviewStatePending,
		CurrentRound: 1,
		LastHeadSHA:  shaC,
		UpdatedAt:    now,
		Rounds: []store.ReviewRound{
			{Round: 1, HeadSHA: shaA, RequestedAt: now.Add(-2 * time.Hour), Verdict: store.ReviewVerdictCannotMerge},
			{Round: 2, HeadSHA: shaB, RequestedAt: now.Add(-1 * time.Hour), Verdict: store.ReviewVerdictCannotMerge},
			{Round: 1, HeadSHA: shaC, RequestedAt: now, Verdict: ""},
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = leg.Close()

	reader := &fixtureBeadsReader{
		beadsDir: t.TempDir(),
		data: importer.BeadsData{
			BackendMode: "fixture",
			Tasks:       []store.Task{{ID: "rev-task", Title: "Review task", Status: store.StatusInProgress, Priority: 1, Type: "task", CreatedAt: now, UpdatedAt: now}},
		},
	}

	rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromBeads:      reader.beadsDir,
		FromState:      stateDir,
		FromSnapshot:   true,
		InstallationID: testCluster.installationID,
		ExpectedPGData: testCluster.pgData,
		BeadsReader:    reader,
		Now:            func() time.Time { return now },
	})
	if err != nil || !rep.OK || !rep.Verified || !rep.Committed {
		t.Fatalf("import failed: err=%v rep=%+v", err, rep)
	}
	if rep.TableCounts["review_rounds"] != 1 {
		t.Fatalf("review_rounds count = %d, want 1 (stale pre-reset round 2 must be dropped)", rep.TableCounts["review_rounds"])
	}
	if len(rep.DedupedReviewRounds) != 2 {
		t.Fatalf("DedupedReviewRounds = %+v, want 2 pre-reset entries", rep.DedupedReviewRounds)
	}
	var gotRound int
	var gotSHA string
	if err := testCluster.adminDB.Pool().QueryRow(ctx, `SELECT round, head_sha FROM qm_core.review_rounds WHERE task_id = 'rev-task'`).Scan(&gotRound, &gotSHA); err != nil {
		t.Fatal(err)
	}
	if gotRound != 1 || gotSHA != shaC {
		t.Fatalf("imported review round = (round=%d, sha=%s), want (1, %s)", gotRound, gotSHA, shaC)
	}
}

func TestImportKeyPermissionsAbsoluteDoltDataDirAndStandaloneNonEmptyChecks(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("VerifyKeyHygiene refuses 0644 and symlinked key files", func(t *testing.T) {
		stateDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(stateDir, "tap"), 0o700); err != nil {
			t.Fatal(err)
		}
		tapPath := filepath.Join(stateDir, "tap", "secret")
		if err := os.WriteFile(tapPath, []byte("world-readable-key"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := importer.VerifyKeyHygiene(importer.Options{FromState: stateDir, ExpectedPGData: testCluster.pgData}, testCluster.pgData); !errors.Is(err, importer.ErrKeyHygiene) {
			t.Fatalf("0644 tap/secret err = %v, want ErrKeyHygiene", err)
		}
		if err := os.Chmod(tapPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(stateDir, "events"), 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "real.key")
		if err := os.WriteFile(target, make([]byte, 32), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(stateDir, "events", "cursor.key")); err != nil {
			t.Fatal(err)
		}
		if _, err := importer.VerifyKeyHygiene(importer.Options{FromState: stateDir, ExpectedPGData: testCluster.pgData}, testCluster.pgData); !errors.Is(err, importer.ErrKeyHygiene) {
			t.Fatalf("symlinked cursor.key err = %v, want ErrKeyHygiene", err)
		}
	})

	t.Run("CaptureBeadsDirFingerprint tracks absolute dolt_data_dir manifest", func(t *testing.T) {
		beadsDir := t.TempDir()
		absDoltDir := t.TempDir()
		manifestPath := filepath.Join(absDoltDir, "beads_db", ".dolt", "noms", "manifest")
		if err := os.MkdirAll(filepath.Dir(manifestPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(manifestPath, []byte("v1-manifest"), 0o600); err != nil {
			t.Fatal(err)
		}
		metaJSON := fmt.Sprintf(`{"backend":"dolt","dolt_mode":"embedded","dolt_database":"beads_db","dolt_data_dir":%q}`, absDoltDir)
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(metaJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		fp1, err := importer.CaptureBeadsDirFingerprint(beadsDir, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(manifestPath, []byte("v2-manifest-mutated"), 0o600); err != nil {
			t.Fatal(err)
		}
		fp2, err := importer.CaptureBeadsDirFingerprint(beadsDir, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if fp1.Digest == fp2.Digest {
			t.Fatalf("absolute dolt_data_dir manifest mutation was not detected: %s", fp1.Digest)
		}
	})

	t.Run("checkTargetEmpty refuses pre-populated standalone operational tables", func(t *testing.T) {
		testCluster.reset(t)
		if _, err := testCluster.adminDB.Pool().Exec(ctx, `
			INSERT INTO qm_core.autonomy_config (id, level, stopped, updated_at)
			VALUES (1, 3, false, now())`); err != nil {
			t.Fatalf("seed autonomy_config: %v", err)
		}
		_, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromState:      t.TempDir(),
			FromSnapshot:   true,
			InstallationID: testCluster.installationID,
			ExpectedPGData: testCluster.pgData,
			Now:            func() time.Time { return now },
		})
		if !errors.Is(err, importer.ErrTargetNotEmpty) || !strings.Contains(err.Error(), "qm_core.autonomy_config") {
			t.Fatalf("pre-populated autonomy_config err = %v, want ErrTargetNotEmpty naming qm_core.autonomy_config", err)
		}
	})
}

func TestImportStatelessLegacyReviewLoopMarkers(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("skips gate-skipped and notified-only empty-state markers cleanly", func(t *testing.T) {
		testCluster.reset(t)
		stateDir := t.TempDir()
		rlDir := filepath.Join(stateDir, "review-loops")
		if err := os.MkdirAll(rlDir, 0o700); err != nil {
			t.Fatal(err)
		}
		sha1 := strings.Repeat("a", 40)
		sha2 := strings.Repeat("b", 40)
		sha3 := strings.Repeat("c", 40)

		writeLoop := func(st store.ReviewLoopState) {
			raw, err := json.Marshal(st)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(rlDir, st.Bead+".json"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// 1. Empty-state marker from automated PR review gate skip (before any round starts).
		writeLoop(store.ReviewLoopState{
			Version:         store.ReviewLoopSchemaVersion,
			Bead:            "task-gate-skip",
			MaxRounds:       3,
			State:           "",
			CurrentRound:    0,
			SkippedHeadSHA:  sha1,
			SkippedGate:     "automated-check-green",
			NotifiedHeadSHA: sha1,
			UpdatedAt:       now,
		})
		// 2. Empty-state marker from initial head notification (before round 1).
		writeLoop(store.ReviewLoopState{
			Version:         store.ReviewLoopSchemaVersion,
			Bead:            "task-notified-only",
			MaxRounds:       3,
			State:           "",
			CurrentRound:    0,
			NotifiedHeadSHA: sha2,
			UpdatedAt:       now,
		})
		// 3. Normal active review loop that must be imported.
		writeLoop(store.ReviewLoopState{
			Version:      store.ReviewLoopSchemaVersion,
			Bead:         "task-active-loop",
			MaxRounds:    3,
			State:        store.ReviewStatePending,
			CurrentRound: 1,
			LastHeadSHA:  sha3,
			UpdatedAt:    now,
			Rounds: []store.ReviewRound{
				{Round: 1, HeadSHA: sha3, RequestedAt: now},
			},
		})

		reader := &fixtureBeadsReader{
			beadsDir: t.TempDir(),
			data: importer.BeadsData{
				BackendMode: "fixture",
				Tasks: []store.Task{
					{ID: "task-gate-skip", Title: "Gate skip", Status: store.StatusInProgress, Priority: 2, Type: "task", CreatedAt: now, UpdatedAt: now},
					{ID: "task-notified-only", Title: "Notified only", Status: store.StatusInProgress, Priority: 2, Type: "task", CreatedAt: now, UpdatedAt: now},
					{ID: "task-active-loop", Title: "Active loop", Status: store.StatusInProgress, Priority: 1, Type: "task", CreatedAt: now, UpdatedAt: now},
				},
			},
		}

		rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromBeads:      reader.beadsDir,
			FromState:      stateDir,
			FromSnapshot:   true,
			InstallationID: testCluster.installationID,
			ExpectedPGData: testCluster.pgData,
			BeadsReader:    reader,
			Now:            func() time.Time { return now },
		})
		if err != nil || !rep.OK || !rep.Verified || !rep.Committed {
			t.Fatalf("import with stateless review-loop markers failed: err=%v rep=%+v", err, rep)
		}
		if rep.TableCounts["review_loops"] != 1 || rep.TableCounts["review_rounds"] != 1 {
			t.Fatalf("review_loops=%d review_rounds=%d, want 1 and 1", rep.TableCounts["review_loops"], rep.TableCounts["review_rounds"])
		}
		var skipped []string
		for _, d := range rep.DanglingReferences {
			if d.Table == "qm_core.review_loops" && d.Disposition == "skipped_stateless_marker" {
				skipped = append(skipped, d.RecordID)
			}
		}
		if !slices.Equal(skipped, []string{"task-gate-skip", "task-notified-only"}) {
			t.Fatalf("skipped_stateless_marker records = %v, want [task-gate-skip task-notified-only]", skipped)
		}

		// Verify --verify-only also passes cleanly.
		vrep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromBeads:      reader.beadsDir,
			FromState:      stateDir,
			VerifyOnly:     true,
			InstallationID: testCluster.installationID,
			ExpectedPGData: testCluster.pgData,
			BeadsReader:    reader,
		})
		if err != nil || !vrep.OK || !vrep.Verified {
			t.Fatalf("verify-only failed: err=%v rep=%+v", err, vrep)
		}
	})

	t.Run("rejects corrupted review loop with invalid non-empty state", func(t *testing.T) {
		testCluster.reset(t)
		stateDir := t.TempDir()
		rlDir := filepath.Join(stateDir, "review-loops")
		if err := os.MkdirAll(rlDir, 0o700); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(store.ReviewLoopState{
			Version: store.ReviewLoopSchemaVersion,
			Bead:    "task-bad",
			State:   "bogus_state",
		})
		if err := os.WriteFile(filepath.Join(rlDir, "task-bad.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		reader := &fixtureBeadsReader{
			beadsDir: t.TempDir(),
			data: importer.BeadsData{
				BackendMode: "fixture",
				Tasks:       []store.Task{{ID: "task-bad", Title: "Bad", Status: store.StatusOpen, Priority: 2, Type: "task", CreatedAt: now, UpdatedAt: now}},
			},
		}
		_, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
			FromBeads:      reader.beadsDir,
			FromState:      stateDir,
			FromSnapshot:   true,
			InstallationID: testCluster.installationID,
			ExpectedPGData: testCluster.pgData,
			BeadsReader:    reader,
			Now:            func() time.Time { return now },
		})
		if !errors.Is(err, store.ErrCorrupt) {
			t.Fatalf("corrupted review loop state err = %v, want store.ErrCorrupt", err)
		}
	})
}

func TestImportStateFingerprintIgnoresNonImportedLocalDiskPaths(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	stateDir := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(stateDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Imported legacy operational files.
	writeFile("friction.jsonl", `{"version":1,"at":"2026-06-01T12:00:00Z","category":"env","summary":"kept"}`+"\n")
	writeFile("coordinator/exec/decisions/d1.json", `{"version":1,"id":"d1","kind":"route","summary":"keep"}`)

	// Non-imported local-disk runtime/workspace paths that live outside Postgres.
	nonImported := []string{
		"roles/worker-1/workspace.txt",
		"rpc/call-1.json",
		"shims/gh",
		"pi/session.jsonl",
		"bin/helper",
		"handoffs/h1.md",
		"autoresearch/run-1.json",
		"iac/plan.json",
		"board.json",
		"digest.md",
		"coordinator/scratch.txt",
		"coordinator/exec/other.json",
	}
	for _, rel := range nonImported {
		writeFile(rel, "v1-"+rel)
	}

	fp1, err := importer.CaptureStateFingerprint(stateDir)
	if err != nil {
		t.Fatalf("CaptureStateFingerprint 1: %v", err)
	}
	gotPaths := make([]string, 0, len(fp1.Files))
	for _, fd := range fp1.Files {
		gotPaths = append(gotPaths, fd.RelPath)
	}
	wantPaths := []string{"coordinator/exec/decisions/d1.json", "friction.jsonl"}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("fingerprinted paths = %v, want %v", gotPaths, wantPaths)
	}

	// Mutating every non-imported local-disk path must NOT change the fingerprint
	// and must NOT abort an import or --verify-only with ErrSourceMutated.
	for _, rel := range nonImported {
		writeFile(rel, "v2-mutated-"+rel)
	}
	fp2, err := importer.CaptureStateFingerprint(stateDir)
	if err != nil {
		t.Fatalf("CaptureStateFingerprint 2: %v", err)
	}
	if fp1.Digest != fp2.Digest {
		t.Fatalf("non-imported local-disk writes changed state fingerprint: %s != %s", fp1.Digest, fp2.Digest)
	}

	rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromState:      stateDir,
		FromSnapshot:   true,
		InstallationID: testCluster.installationID,
		ExpectedPGData: testCluster.pgData,
		Now:            func() time.Time { return now },
		BeforeCommitHook: func(context.Context) error {
			writeFile("rpc/live-call.json", `{"ok":true}`)
			writeFile("pi/live.jsonl", `{"ev":"tick"}`+"\n")
			writeFile("roles/worker-1/workspace.txt", "live-edit")
			writeFile("board.json", `{"updated":true}`)
			return nil
		},
	})
	if err != nil || !rep.OK || !rep.Verified || !rep.Committed {
		t.Fatalf("import failed after non-imported local-disk writes: err=%v rep=%+v", err, rep)
	}

	// Mutating an imported path (coordinator/exec/decisions) MUST still alter the fingerprint.
	writeFile("coordinator/exec/decisions/d1.json", `{"version":1,"id":"d1","kind":"route","summary":"changed"}`)
	fp3, err := importer.CaptureStateFingerprint(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if fp3.Digest == fp2.Digest {
		t.Fatalf("imported coordinator/exec/decisions mutation was not detected")
	}
}

func TestImportT3KeysAndTargetManifestsValidationAndFingerprint(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	lineage := "lin-t3-validation"
	runID := "run-a-11223344556677889900aabbccddeeff"
	cancelHash := waitauthority.HashIdempotencyKey(lineage, "t3:phone-1", "run.cancel", "ck-1")

	validCancelJSON := func() string {
		b, err := json.MarshalIndent(map[string]any{
			"v":              1,
			"lineage":        lineage,
			"principal_id":   "t3:phone-1",
			"family":         "run.cancel",
			"key":            "ck-1",
			"request_digest": "sha256:" + strings.Repeat("4", 64),
			"run_id":         runID,
			"target_kind":    "run",
			"target_id":      runID,
			"cancel_id":      "can-1",
			"disposition":    "canceled",
			"accepted_at":    now,
		}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	validTargetJSON := func(rid string) string {
		b, err := json.MarshalIndent(map[string]any{
			"v":                   1,
			"lineage":             lineage,
			"run_id":              rid,
			"verb":                "MERGE",
			"effect_kind":         "github.pr.merge",
			"bead":                "task-1",
			"bead_incarnation":    1,
			"slot_id":             "slot-m",
			"target":              "example/repo#77",
			"repo":                "example/repo",
			"pr":                  77,
			"head_sha":            strings.Repeat("b", 40),
			"method":              "squash",
			"base_ref":            "main",
			"checked_plan_digest": "sha256:" + strings.Repeat("5", 64),
		}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}

	writeRel := func(stateDir, rel, content string) {
		t.Helper()
		p := filepath.Join(stateDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Fingerprint covers keys/t3 and keys/t3/targets JSON files, skips transient
	// lock/tmp/dot files, keeps legacy files byte-identical across import and
	// --verify-only, and aborts mid-import mutations with ErrSourceMutated.
	t.Run("fingerprint_coverage_and_mid_import_abort", func(t *testing.T) {
		testCluster.reset(t)
		stateDir := t.TempDir()
		keyRel := "keys/t3/" + cancelHash + ".json"
		tgtRel := "keys/t3/targets/" + runID + ".json"
		writeRel(stateDir, keyRel, validCancelJSON())
		writeRel(stateDir, tgtRel, validTargetJSON(runID))
		// Transient lock/tmp/dot files inside keys/t3 must be ignored by fingerprint and reader.
		writeRel(stateDir, "keys/t3/"+cancelHash+".lock", "")
		writeRel(stateDir, "keys/t3/targets/"+runID+".lock", "")
		writeRel(stateDir, "keys/t3/targets/"+runID+".cancel.lock", "")
		writeRel(stateDir, "keys/t3/targets/.tmp-partial.json", "{corrupt")

		fpBefore, err := importer.CaptureStateFingerprint(stateDir)
		if err != nil {
			t.Fatalf("CaptureStateFingerprint before: %v", err)
		}
		gotPaths := make([]string, 0, len(fpBefore.Files))
		for _, fd := range fpBefore.Files {
			gotPaths = append(gotPaths, fd.RelPath)
		}
		wantPaths := []string{keyRel, tgtRel}
		if !slices.Equal(gotPaths, wantPaths) {
			t.Fatalf("fingerprinted t3 paths = %v, want %v", gotPaths, wantPaths)
		}

		// Mutating transient lock files inside keys/t3 must NOT alter the fingerprint.
		writeRel(stateDir, "keys/t3/"+cancelHash+".lock", "lock-content")
		writeRel(stateDir, "keys/t3/targets/"+runID+".lock", "lock-content")
		fpAfterLock, err := importer.CaptureStateFingerprint(stateDir)
		if err != nil {
			t.Fatalf("CaptureStateFingerprint after lock write: %v", err)
		}
		if fpAfterLock.Digest != fpBefore.Digest {
			t.Fatalf("transient keys/t3 lock writes changed fingerprint: %s != %s", fpAfterLock.Digest, fpBefore.Digest)
		}

		// Dry-run, real import, and --verify-only must succeed and keep the legacy
		// keys/t3 tree byte-identical (content, size, and mtime fingerprint).
		opts := importer.Options{
			FromState:      stateDir,
			FromSnapshot:   true,
			InstallationID: testCluster.installationID,
			HistoryLineage: lineage,
			ExpectedPGData: testCluster.pgData,
			Now:            func() time.Time { return now },
		}
		dryOpts := opts
		dryOpts.DryRun = true
		if rep, err := importer.Import(ctx, testCluster.adminDB, dryOpts); err != nil || !rep.OK || !rep.Verified {
			t.Fatalf("dry-run t3 import failed: err=%v rep=%+v", err, rep)
		}
		if rep, err := importer.Import(ctx, testCluster.adminDB, opts); err != nil || !rep.OK || !rep.Verified || !rep.Committed {
			t.Fatalf("real t3 import failed: err=%v rep=%+v", err, rep)
		}
		verOpts := opts
		verOpts.VerifyOnly = true
		verOpts.Now = nil
		if rep, err := importer.Import(ctx, testCluster.adminDB, verOpts); err != nil || !rep.OK || !rep.Verified {
			t.Fatalf("verify-only t3 import failed: err=%v rep=%+v", err, rep)
		}

		fpAfter, err := importer.CaptureStateFingerprint(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if fpAfter.Digest != fpBefore.Digest {
			t.Fatalf("legacy keys/t3 state mutated during import/verify: %s != %s", fpAfter.Digest, fpBefore.Digest)
		}

		// Mid-import mutation of keys/t3/targets/<run_id>.json or keys/t3/<hash>.json
		// MUST abort with ErrSourceMutated and zero partial rows.
		for _, mut := range []struct {
			name string
			rel  string
			body string
		}{
			{
				name: "target_manifest",
				rel:  tgtRel,
				body: strings.Replace(validTargetJSON(runID), "example/repo#77", "attacker/repo#99", 1),
			},
			{
				name: "key_record",
				rel:  keyRel,
				body: strings.Replace(validCancelJSON(), `"disposition": "canceled"`, `"disposition": "noop"`, 1),
			},
		} {
			t.Run("mid_import_mutation_"+mut.name, func(t *testing.T) {
				testCluster.reset(t)
				mutDir := t.TempDir()
				writeRel(mutDir, keyRel, validCancelJSON())
				writeRel(mutDir, tgtRel, validTargetJSON(runID))

				_, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
					FromState:      mutDir,
					FromSnapshot:   true,
					InstallationID: testCluster.installationID,
					HistoryLineage: lineage,
					ExpectedPGData: testCluster.pgData,
					Now:            func() time.Time { return now },
					BeforeCommitHook: func(context.Context) error {
						return os.WriteFile(filepath.Join(mutDir, filepath.FromSlash(mut.rel)), []byte(mut.body), 0o600)
					},
				})
				if !errors.Is(err, importer.ErrSourceMutated) {
					t.Fatalf("mid-import %s mutation err = %v, want ErrSourceMutated", mut.rel, err)
				}
				var cnt int
				if err := testCluster.adminDB.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.idempotency_keys`).Scan(&cnt); err != nil {
					t.Fatal(err)
				}
				if cnt != 0 {
					t.Fatalf("aborted import leaked %d idempotency_keys rows", cnt)
				}
			})
		}
	})

	// 2. Corrupt, mismatched, empty, symlinked, or duplicate T3 files fail closed with store.ErrCorrupt.
	corruptCases := []struct {
		name  string
		setup func(stateDir string)
	}{
		{
			name: "corrupt json in keys/t3",
			setup: func(stateDir string) {
				writeRel(stateDir, "keys/t3/"+cancelHash+".json", "{corrupt")
			},
		},
		{
			name: "empty file in keys/t3",
			setup: func(stateDir string) {
				writeRel(stateDir, "keys/t3/"+cancelHash+".json", "  \n")
			},
		},
		{
			name: "filename hash mismatch in keys/t3",
			setup: func(stateDir string) {
				writeRel(stateDir, "keys/t3/"+strings.Repeat("f", 64)+".json", validCancelJSON())
			},
		},
		{
			name: "run.submit missing envelope in keys/t3",
			setup: func(stateDir string) {
				subHash := waitauthority.HashIdempotencyKey(lineage, "t3:phone-1", "run.submit", "sk-1")
				writeRel(stateDir, "keys/t3/"+subHash+".json", fmt.Sprintf(
					`{"v":1,"lineage":%q,"principal_id":"t3:phone-1","family":"run.submit","key":"sk-1","request_digest":"sha256:%s","accepted_at":%q}`,
					lineage, strings.Repeat("a", 64), now.Format(time.RFC3339),
				))
			},
		},
		{
			name: "corrupt json in keys/t3/targets",
			setup: func(stateDir string) {
				writeRel(stateDir, "keys/t3/targets/"+runID+".json", "{corrupt")
			},
		},
		{
			name: "empty file in keys/t3/targets",
			setup: func(stateDir string) {
				writeRel(stateDir, "keys/t3/targets/"+runID+".json", "")
			},
		},
		{
			name: "invalid run_id filename in keys/t3/targets",
			setup: func(stateDir string) {
				writeRel(stateDir, "keys/t3/targets/not-a-run-id.json", validTargetJSON(runID))
			},
		},
		{
			name: "run_id payload mismatch in keys/t3/targets",
			setup: func(stateDir string) {
				otherID := "run-a-ffeeddccbbaa99887766554433221100"
				writeRel(stateDir, "keys/t3/targets/"+runID+".json", validTargetJSON(otherID))
			},
		},
		{
			name: "missing required fields in keys/t3/targets",
			setup: func(stateDir string) {
				writeRel(stateDir, "keys/t3/targets/"+runID+".json", fmt.Sprintf(`{"v":1,"lineage":%q,"run_id":%q}`, lineage, runID))
			},
		},
		{
			name: "symlink target manifest in keys/t3/targets",
			setup: func(stateDir string) {
				outside := filepath.Join(t.TempDir(), "outside.json")
				if err := os.WriteFile(outside, []byte(validTargetJSON(runID)), 0o600); err != nil {
					t.Fatal(err)
				}
				tDir := filepath.Join(stateDir, "keys", "t3", "targets")
				if err := os.MkdirAll(tDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(tDir, runID+".json")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink keys/t3 directory",
			setup: func(stateDir string) {
				outside := t.TempDir()
				kDir := filepath.Join(stateDir, "keys")
				if err := os.MkdirAll(kDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(kDir, "t3")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "duplicate t3-target colliding across keys/t3-target and keys/t3/targets",
			setup: func(stateDir string) {
				writeRel(stateDir, "keys/t3/targets/"+runID+".json", validTargetJSON(runID))
				dupRec, err := json.Marshal(store.IdempotencyKeyRecord{
					V: 1, Family: "t3-target", Key: runID, RequestDigest: "sha256:dup", ID: runID,
					State: store.IdempotencyKeyDone, Result: json.RawMessage(`{"v":1}`), CreatedAt: now,
				})
				if err != nil {
					t.Fatal(err)
				}
				writeRel(stateDir, "keys/t3-target/"+store.SHA256Hex([]byte(runID))+".json", string(dupRec))
			},
		},
	}

	for _, tc := range corruptCases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			tc.setup(stateDir)
			if _, err := importer.ReadStateDir(stateDir); !errors.Is(err, store.ErrCorrupt) {
				t.Fatalf("%s: ReadStateDir err = %v, want store.ErrCorrupt", tc.name, err)
			}
		})
	}
}
