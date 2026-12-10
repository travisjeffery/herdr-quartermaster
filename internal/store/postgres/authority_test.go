package postgres

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

const (
	authTestBundle    = "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e"
	authTestCtxDigest = "sha256:ec43f8c5c199024004fe5bd6c456653d76171b8d13f9a6178b062159c26565c1"
	authTestDeliv     = "sha256:e021f3a85dc4d703a35b2fcbc08ab30023ebe10ca11262bccd663f31d0e3e63d"
	authTestHead      = "4f5e6d7c8b9a0123456789abcdef0123456789ab"
	authTestRunID     = "run-a-bff148359f1d7e06e14a1fbc8b216ac5"
)

type authTestCluster struct {
	pg       *ephemeralPG
	admin    *DB
	authDB   *DB
	appDB    *DB
	workerDB *DB
}

type authTestEnv struct {
	cluster *authTestCluster
	pg      *ephemeralPG
	admin   *DB
	authDB  *DB
	store   *AuthorityStore
	witness *waitauthority.InMemoryWitness
	clock   *waitauthority.FixedClock
	engine  *waitauthority.Engine
	seed    *waitauthority.StateSnapshot
}

func authTestTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return ts.UTC()
}

func authTestIngress() waitauthority.IngressContext {
	return waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "coordinator",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: true,
		HasRichReadGrant:           true,
	}
}

func authTestBead(id string, status waitauthority.BeadStatus) *waitauthority.BeadRecord {
	return &waitauthority.BeadRecord{
		BeadID:               id,
		Kind:                 waitauthority.BeadKindTask,
		Incarnation:          1,
		Status:               status,
		CriteriaRev:          1,
		CriteriaDigest:       "sha256:bca679b4e902049d4d5fdcf6b722e7326a9241cae365dbf7ba2c5be404595b2a",
		DeliverableDigest:    authTestDeliv,
		EvidenceBundleDigest: authTestBundle,
		VerifierContextHash:  authTestCtxDigest,
		MaxVerifierRounds:    2,
		RequestedCriteria: []waitauthority.CriterionSpec{
			{CriterionID: "c1", CriterionText: "unit tests pass cleanly", CriterionDigest: "sha256:2fe686779ef763ec5ec489ddd687eb044404895b69fb87efa0621d4bbcf8a50e"},
			{CriterionID: "c2", CriterionText: "no remaining holds or open obligations", CriterionDigest: "sha256:94e162e5f5a0dc93e401d3b53c4dc43269c0a8b8783b5b52809b3e826056a2c7"},
		},
	}
}

func authTestPassCriteria() []waitauthority.EvaluatedCriterion {
	mk := func(id, digest, evidence string) waitauthority.EvaluatedCriterion {
		return waitauthority.EvaluatedCriterion{
			CriterionID: id, CriterionDigest: digest, Pass: true, Status: "pass",
			EvidenceRef: "evid:" + id, EvidenceDigest: evidence, BoundCriteriaRev: 1,
			BoundEvidenceBundleDigest: authTestBundle, BoundVerifierContextDigest: authTestCtxDigest,
		}
	}
	return []waitauthority.EvaluatedCriterion{
		mk("c1", "sha256:2fe686779ef763ec5ec489ddd687eb044404895b69fb87efa0621d4bbcf8a50e", "sha256:4f83e46b154c44871aed0f2804a0197eab3692367f36b7555c6df0bc8b10b92e"),
		mk("c2", "sha256:94e162e5f5a0dc93e401d3b53c4dc43269c0a8b8783b5b52809b3e826056a2c7", "sha256:6c5e5a374726dc8673acc80e153aa4c4bc04e8435400039cb1a2b73200001111"),
	}
}

func newAuthTestCluster(t *testing.T) *authTestCluster {
	t.Helper()
	pg := startEphemeralPG(t, pgClusterOpts{})
	admin := pg.migrateAndSeedIdentity(t)
	return &authTestCluster{
		pg:       pg,
		admin:    admin,
		authDB:   pg.openRole(t, RoleAuthority),
		appDB:    pg.openRole(t, RoleApp),
		workerDB: pg.openRole(t, RoleWorker),
	}
}

func (c *authTestCluster) reset(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tx, err := c.admin.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin reset tx: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	for _, stmt := range []string{
		`SET LOCAL session_replication_role = replica`,
		`DELETE FROM qm_auth.audit_log`, `DELETE FROM qm_auth.outbox`, `DELETE FROM qm_auth.idempotency_keys`,
		`DELETE FROM qm_auth.cancellations`, `DELETE FROM qm_auth.deliveries`, `DELETE FROM qm_auth.submissions`,
		`DELETE FROM qm_auth.challenges`, `DELETE FROM qm_auth.obligations`, `DELETE FROM qm_auth.used_child_instances`,
		`DELETE FROM qm_auth.effect_slots`, `DELETE FROM qm_auth.receipts`, `DELETE FROM qm_auth.decisions`,
		`DELETE FROM qm_auth.targets`, `DELETE FROM qm_auth.close_proofs`, `DELETE FROM qm_auth.verifier_verdicts`,
		`DELETE FROM qm_auth.task_authority`, `DELETE FROM qm_auth.commits`, `DELETE FROM qm_auth.installations`,
		`DELETE FROM qm_core.task_notes`, `DELETE FROM qm_core.task_labels`, `DELETE FROM qm_core.task_dependencies`,
		`DELETE FROM qm_core.tasks`,
	} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("reset (%s): %v", stmt, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit reset tx: %v", err)
	}
}

// newEnv resets the shared cluster, seeds the given beads through a
// qm_authority AuthorityStore, and wires an Engine whose Witness lives outside
// PGDATA (in process memory).
func (c *authTestCluster) newEnv(t *testing.T, now time.Time, beads ...*waitauthority.BeadRecord) *authTestEnv {
	t.Helper()
	c.reset(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	st, err := NewAuthorityStore(ctx, c.authDB, c.pg.installationID, WithFaultInjectionAdmin(c.admin.Pool()))
	if err != nil {
		t.Fatalf("NewAuthorityStore: %v", err)
	}
	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID: c.pg.installationID,
		HistoryLineage: c.pg.historyLineage,
		Mode:           waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:     waitauthority.ProtocolVersion,
		Epoch:          1,
		FenceTerm:      1,
		Barrier:        waitauthority.BarrierActive,
	})
	for _, b := range beads {
		snap.Beads[b.BeadID] = b
	}
	NormalizeLegacyClosedForImport(snap, now)
	if err := st.SeedSnapshot(ctx, snap); err != nil {
		t.Fatalf("SeedSnapshot: %v", err)
	}
	witness, err := waitauthority.NewInMemoryWitness(snap)
	if err != nil {
		t.Fatalf("NewInMemoryWitness: %v", err)
	}
	clock := waitauthority.NewFixedClock(now)
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, st, witness, clock)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return &authTestEnv{cluster: c, pg: c.pg, admin: c.admin, authDB: c.authDB, store: st, witness: witness, clock: clock, engine: eng, seed: snap}
}

func (e *authTestEnv) taskRow(t *testing.T, id string) (status string, incarnation, closeAdmissions int, closeReason, evalState string) {
	t.Helper()
	if err := e.admin.Pool().QueryRow(context.Background(), `
		SELECT status, incarnation, close_admissions, close_reason, last_close_eval_state
		FROM qm_core.tasks WHERE id = $1`, id).Scan(&status, &incarnation, &closeAdmissions, &closeReason, &evalState); err != nil {
		t.Fatalf("query task %s: %v", id, err)
	}
	return
}

func (e *authTestEnv) closeProofModes(t *testing.T, id string) []string {
	t.Helper()
	rows, err := e.admin.Pool().Query(context.Background(), `SELECT close_mode FROM qm_auth.close_proofs WHERE task_id = $1 ORDER BY id`, id)
	if err != nil {
		t.Fatalf("query close_proofs: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			t.Fatalf("scan close_proofs: %v", err)
		}
		out = append(out, m)
	}
	return out
}

func (e *authTestEnv) rolePools() map[string]*DB {
	return map[string]*DB{
		RoleWorker:    e.cluster.workerDB,
		RoleApp:       e.cluster.appDB,
		RoleAuthority: e.authDB,
		"superuser":   e.admin,
	}
}

// TestAuthorityStore runs the full PostgreSQL waitauthority.StorageBackend
// suite over one shared ephemeral fsync=on cluster (reset between subtests) so
// every invariant runs fast without starving parallel cluster tests.
func TestAuthorityStore(t *testing.T) {
	c := newAuthTestCluster(t)
	t.Run("RequiresAuthorityRole", func(t *testing.T) { authTestRequiresAuthorityRole(t, c) })
	t.Run("SeedRoundTripNormalizedRows", func(t *testing.T) { authTestSeedRoundTripNormalizedRows(t, c) })
	t.Run("EngineLifecycleAndCommitLog", func(t *testing.T) { authTestEngineLifecycleAndCommitLog(t, c) })
	t.Run("CloseGateRejectsRawSQLAllActiveStatuses", func(t *testing.T) { authTestCloseGateRejectsRawSQLAllActiveStatuses(t, c) })
	t.Run("RollbackPaths", func(t *testing.T) { authTestRollbackPaths(t, c) })
	t.Run("ConcurrentChoiceSingleWinner", func(t *testing.T) { authTestConcurrentChoiceSingleWinner(t, c) })
	t.Run("RestoreContinuityUsesExternalWitness", func(t *testing.T) { authTestRestoreContinuityUsesExternalWitness(t, c) })
	t.Run("VerifierVerdictsAndReopenCloseGate", func(t *testing.T) { authTestVerifierVerdictsAndReopenCloseGate(t, c) })
	t.Run("PreservesExistingTaskColumnsAndDirectHumanEval", func(t *testing.T) { authTestPreservesExistingTaskColumnsAndDirectHumanEval(t, c) })
	t.Run("MultiCommitRestoreReplayCloseReopenReclose", func(t *testing.T) { authTestMultiCommitRestoreReplayCloseReopenReclose(t, c) })
	t.Run("RejectsSecondInstallationAndCommitPosRegression", func(t *testing.T) { authTestRejectsSecondInstallationAndCommitPosRegression(t, c) })
}

func authTestRequiresAuthorityRole(t *testing.T, c *authTestCluster) {
	c.reset(t)
	ctx := context.Background()
	for name, db := range map[string]*DB{RoleApp: c.appDB, RoleWorker: c.workerDB} {
		if _, err := NewAuthorityStore(ctx, db, c.pg.installationID); !errors.Is(err, ErrAuthorityRole) {
			t.Fatalf("NewAuthorityStore as %s: want ErrAuthorityRole, got %v", name, err)
		}
	}
	if _, err := NewAuthorityStore(ctx, c.authDB, "bad id with spaces"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("invalid installation id: want ErrInvalidInput, got %v", err)
	}
	st, err := NewAuthorityStore(ctx, c.authDB, c.pg.installationID)
	if err != nil {
		t.Fatalf("NewAuthorityStore as qm_authority: %v", err)
	}
	if st.Snapshot() != nil {
		t.Fatalf("Snapshot before seeding must be nil")
	}
	if _, err := st.LoadSnapshot(ctx); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("LoadSnapshot before seeding: want ErrNotFound, got %v", err)
	}
	empty := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{InstallationID: c.pg.installationID})
	if err := st.ReplaceStateForFaultInjection(ctx, empty); !errors.Is(err, ErrAuthorityUnsupported) {
		t.Fatalf("fault injection without admin pool: want ErrAuthorityUnsupported, got %v", err)
	}
}

func authTestSeedRoundTripNormalizedRows(t *testing.T, c *authTestCluster) {
	now := authTestTime(t, "2026-12-06T10:00:00Z")
	var beads []*waitauthority.BeadRecord
	for _, st := range waitauthority.ActiveBeadStatuses {
		beads = append(beads, authTestBead("qm-"+string(st), st))
	}
	beads = append(beads, authTestBead("qm-legacy-closed", waitauthority.BeadStatusClosed))
	env := c.newEnv(t, now, beads...)
	ctx := context.Background()

	got := env.store.Snapshot()
	if got == nil || !got.Equal(env.seed) {
		t.Fatalf("seeded snapshot does not round-trip")
	}
	root, err := env.store.StateRoot(ctx)
	if err != nil || root != waitauthority.ComputeStateRoot(env.seed) {
		t.Fatalf("installation state_root=%q err=%v want %q", root, err, waitauthority.ComputeStateRoot(env.seed))
	}
	for _, st := range waitauthority.ActiveBeadStatuses {
		if status, inc, adm, _, _ := env.taskRow(t, "qm-"+string(st)); status != string(st) || inc != 1 || adm != 0 {
			t.Fatalf("task qm-%s row = (%s, %d, %d)", st, status, inc, adm)
		}
	}
	if status, _, adm, _, _ := env.taskRow(t, "qm-legacy-closed"); status != "closed" || adm != 1 {
		t.Fatalf("legacy closed task row = (%s, adm=%d), want closed with 1 admission", status, adm)
	}
	if modes := env.closeProofModes(t, "qm-legacy-closed"); len(modes) != 1 || modes[0] != "import_legacy_closed" {
		t.Fatalf("legacy closed proof modes = %v", modes)
	}
	if err := env.store.SeedSnapshot(ctx, env.seed); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("second SeedSnapshot: want ErrConflict, got %v", err)
	}
	var n int
	if err := env.admin.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_auth.task_authority`).Scan(&n); err != nil || n != len(beads) {
		t.Fatalf("task_authority rows = %d err=%v, want %d", n, err, len(beads))
	}
}

func authTestEngineLifecycleAndCommitLog(t *testing.T, c *authTestCluster) {
	now := authTestTime(t, "2026-12-06T10:00:00Z")
	helper := authTestBead("qm-helper", waitauthority.BeadStatusInProgress)
	helper.Kind = waitauthority.BeadKindInternalReviewHelper
	env := c.newEnv(t, now,
		authTestBead("qm-merge", waitauthority.BeadStatusInProgress),
		authTestBead("qm-verify", waitauthority.BeadStatusOpen),
		helper,
	)
	ctx := context.Background()
	ing := authTestIngress()

	adm, perr := env.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: ing, IdempotencyKey: "k-merge-1", RunKind: "verb", Verb: "MERGE",
		BeadID: "qm-merge", HeadSHA: authTestHead, RunIDHint: authTestRunID,
	})
	if perr != nil {
		t.Fatalf("SubmitRun: %v", perr)
	}
	replay, perr := env.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: ing, IdempotencyKey: "k-merge-1", RunKind: "verb", Verb: "MERGE",
		BeadID: "qm-merge", HeadSHA: authTestHead, RunIDHint: authTestRunID,
	})
	if perr != nil || !replay.Admission.Deduped || replay.Admission.RunID != adm.Admission.RunID {
		t.Fatalf("idempotent replay = %+v err=%v", replay, perr)
	}
	ttl := int64(3600)
	dec, perr := env.engine.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
		FenceTerm: 1, Ingress: ing, DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, BeadID: "qm-merge",
		TargetRef: adm.Admission.RunID, TargetAttempt: 1, OwnedByTargetID: adm.Admission.RunID,
		UseTTLSeconds: &ttl, Class: 4, OwnerActor: "coordinator", RecipientID: "worker:qm-merge",
	})
	if perr != nil {
		t.Fatalf("PublishDecision: %v", perr)
	}
	rcpt, perr := env.engine.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: ing, AgentName: "coordinator", DecisionID: dec.DecisionID, Rev: dec.Rev,
		OptionID: "1", StatedClass: 4, AutonomyLevel: 5, ReceiptIDHint: "rcpt-88aa77bb66cc",
	})
	if perr != nil {
		t.Fatalf("CommitAgentChoice: %v", perr)
	}
	env.clock.Set(now.Add(5 * time.Minute))
	for _, tc := range []struct{ slot, child string }{{"slot-1", ""}, {"slot-2", "child-unique-1"}} {
		if _, perr := env.engine.AdmitEffectSlot(ctx, waitauthority.AdmitEffectSlotRequest{
			FenceTerm: 1, Ingress: ing, TargetID: adm.Admission.RunID, SlotID: tc.slot, ChildInstanceID: tc.child,
			ReceiptID: rcpt.ReceiptID, Attempt: 1, Kind: "github.pr.merge", CurrentHeadSHA: authTestHead, SinkFenceable: true,
		}); perr != nil {
			t.Fatalf("AdmitEffectSlot(%s): %v", tc.slot, perr)
		}
	}
	if _, perr := env.engine.AdmitEffectSlot(ctx, waitauthority.AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: ing, TargetID: adm.Admission.RunID, SlotID: "slot-3", ChildInstanceID: "child-unique-1",
		ReceiptID: rcpt.ReceiptID, Attempt: 1, Kind: "github.pr.merge", CurrentHeadSHA: authTestHead, SinkFenceable: true,
	}); perr == nil || perr.Code != waitauthority.CodeAlreadyAdmitted {
		t.Fatalf("reused child_instance_id: want 409 already_admitted, got %v", perr)
	}

	authMustStandaloneClose(t, env.engine, "qm-verify", "vrd-2200bb", "agy", "verified", now, now.Add(time.Hour))
	if status, inc, admCnt, reason, eval := env.taskRow(t, "qm-verify"); status != "closed" || inc != 1 || admCnt != 1 || reason != "verified" || eval != "verifier_passed" {
		t.Fatalf("closed task row = (%s, %d, %d, %q, %q)", status, inc, admCnt, reason, eval)
	}
	if modes := env.closeProofModes(t, "qm-verify"); len(modes) != 1 || modes[0] != "standalone_verifier_cli" {
		t.Fatalf("close proof modes = %v", modes)
	}

	if _, perr := env.engine.CloseBead(ctx, waitauthority.CloseBeadRequest{
		FenceTerm: 1, Ingress: ing, Mode: waitauthority.CloseModeHelperCleanup, WriterKind: "reviewloop",
		BeadID: "qm-helper", Reason: "review done",
		HelperArtifactSHA256: "sha256:4f83e46b154c44871aed0f2804a0197eab3692367f36b7555c6df0bc8b10b92e",
	}); perr != nil {
		t.Fatalf("helper cleanup: %v", perr)
	}
	if modes := env.closeProofModes(t, "qm-helper"); len(modes) != 1 || modes[0] != "helper_cleanup" {
		t.Fatalf("helper close proof modes = %v", modes)
	}

	reopened, perr := env.engine.ReopenBead(ctx, waitauthority.ReopenBeadRequest{
		FenceTerm: 1, Ingress: ing, BeadID: "qm-verify", NewStatus: waitauthority.BeadStatusOpen, Reason: "regressed",
	})
	if perr != nil || reopened.Incarnation != 2 {
		t.Fatalf("ReopenBead = %+v err=%v", reopened, perr)
	}
	if status, inc, admCnt, reason, _ := env.taskRow(t, "qm-verify"); status != "open" || inc != 2 || admCnt != 1 || reason != "verified" {
		t.Fatalf("reopened task row = (%s, %d, %d, %q)", status, inc, admCnt, reason)
	}

	snap := env.store.Snapshot()
	authAssertGapFreeCommitChain(t, ctx, env.store, waitauthority.ComputeStateRoot(env.seed), snap.Meta.CommitPos)
	frontier, err := env.witness.ReadBarrier(ctx, env.pg.installationID, env.pg.historyLineage)
	if err != nil {
		t.Fatalf("ReadBarrier: %v", err)
	}
	if frontier.FrontierStateRoot != waitauthority.ComputeStateRoot(snap) || frontier.FrontierPos != snap.Meta.CommitPos {
		t.Fatalf("witness frontier diverges from committed state")
	}
	if snap.EffectSlots[waitauthority.EffectSlotKey(adm.Admission.RunID, "slot-1")].ChildInstanceID != "" {
		t.Fatalf("unclaimed child_instance_id did not round-trip as empty")
	}
}

func authMustStandaloneClose(t *testing.T, eng *waitauthority.Engine, beadID, verdictID, backend, reason string, evalAt, freshUntil time.Time) {
	t.Helper()
	resp, perr := eng.CloseBead(context.Background(), waitauthority.CloseBeadRequest{
		FenceTerm: 1, Ingress: authTestIngress(), Mode: waitauthority.CloseModeStandaloneVerifier, WriterKind: "worker",
		BeadID: beadID, AutonomyLevel: 5, Reason: reason,
		CandidateVerdict: &waitauthority.CandidateVerdictInput{
			VerdictID: verdictID, Backend: backend, Mode: "live-readonly", Verdict: "pass",
			EvaluatedCriteria: authTestPassCriteria(), EvaluatedDeliverableDigest: authTestDeliv,
			EvaluatedEvidenceBundleDigest: authTestBundle, VerifierContextDigest: authTestCtxDigest,
			EvaluatedAt: evalAt, FreshnessUntil: freshUntil,
		},
	})
	if perr != nil || resp == nil {
		t.Fatalf("standalone verifier close %s (%s): %v", beadID, verdictID, perr)
	}
}

func authTestCloseGateRejectsRawSQLAllActiveStatuses(t *testing.T, c *authTestCluster) {
	now := authTestTime(t, "2026-12-06T10:00:00Z")
	var beads []*waitauthority.BeadRecord
	for _, st := range waitauthority.ActiveBeadStatuses {
		beads = append(beads, authTestBead("qm-raw-"+string(st), st))
	}
	env := c.newEnv(t, now, beads...)
	ctx := context.Background()
	before := env.store.Snapshot()
	writers := env.rolePools()

	for _, st := range waitauthority.ActiveBeadStatuses {
		id := "qm-raw-" + string(st)
		authAssertRawSQLCloseRejected(t, ctx, writers, id, string(st))
		if status, _, adm, _, _ := env.taskRow(t, id); status != string(st) || adm != 0 {
			t.Fatalf("task %s changed by refused raw writers: (%s, %d)", id, status, adm)
		}
	}
	for _, role := range []string{RoleWorker, RoleApp} {
		db := writers[role]
		if _, err := db.Pool().Exec(ctx, `SELECT * FROM qm_auth.installations`); err == nil {
			t.Fatalf("%s read qm_auth.installations", role)
		}
		if _, err := db.Pool().Exec(ctx, `UPDATE qm_auth.task_authority SET consecutive_fails = 0`); err == nil {
			t.Fatalf("%s wrote qm_auth.task_authority", role)
		}
	}
	if _, err := env.authDB.Pool().Exec(ctx, `DELETE FROM qm_auth.audit_log`); !isPGCode(err, "42501") {
		t.Fatalf("qm_authority DELETE on audit_log: want 42501, got %v", err)
	}
	for _, w := range []string{"raw_sql", "bd_close", "bd_proxy", "orphanfinish", "ticker", "stale_binary", "maintenance"} {
		if _, perr := env.engine.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: authTestIngress(), Mode: waitauthority.CloseModeRawWriter, WriterKind: w, BeadID: "qm-raw-open",
		}); perr == nil || perr.Code != waitauthority.CodeNotAuthorized {
			t.Fatalf("excluded writer %s: want 403, got %v", w, perr)
		}
	}
	if !env.store.Snapshot().Equal(before) {
		t.Fatalf("refused raw/excluded writers changed authority state")
	}
}

func authAssertRawSQLCloseRejected(t *testing.T, ctx context.Context, writers map[string]*DB, beadID, label string) {
	t.Helper()
	for name, db := range writers {
		if _, err := db.Pool().Exec(ctx, `
			UPDATE qm_core.tasks
			SET status = 'closed', close_admissions = close_admissions + 1, closed_at = now(), close_reason = 'raw bypass'
			WHERE id = $1`, beadID); err == nil {
			t.Fatalf("%s raw SQL close of %s (%s) succeeded", name, beadID, label)
		}
		if _, err := db.Pool().Exec(ctx, `
			INSERT INTO qm_core.tasks (id, title, status, close_admissions, closed_at)
			VALUES ($1, 'raw insert', 'closed', 1, now())`, beadID+"-inserted-"+name); err == nil {
			t.Fatalf("%s raw closed INSERT (%s) succeeded", name, label)
		}
	}
}

func authTestRollbackPaths(t *testing.T, c *authTestCluster) {
	now := authTestTime(t, "2026-12-06T10:00:00Z")
	env := c.newEnv(t, now, authTestBead("qm-rb", waitauthority.BeadStatusOpen))
	ctx := context.Background()
	before := env.store.Snapshot()

	boom := errors.New("boom")
	if err := env.store.RunTx(ctx, func(tx waitauthority.StoreTx) error {
		b, _ := tx.GetBead("qm-rb")
		b.Status = waitauthority.BeadStatusBlocked
		tx.PutBead(b)
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("RunTx fn error: got %v", err)
	}
	if err := env.store.RunTx(ctx, func(tx waitauthority.StoreTx) error {
		s := tx.Snapshot()
		delete(s.Beads, "qm-rb")
		tx.ReplaceSnapshot(s)
		return nil
	}); !errors.Is(err, ErrAuthorityUnsupported) {
		t.Fatalf("bead deletion: want ErrAuthorityUnsupported, got %v", err)
	}
	if err := env.store.RunTx(ctx, func(tx waitauthority.StoreTx) error {
		b, _ := tx.GetBead("qm-rb")
		b.Status = waitauthority.BeadStatusClosed
		ts := now
		b.ClosedAt = &ts
		tx.PutBead(b)
		return nil
	}); !errors.Is(err, ErrAuthorityUnsupported) {
		t.Fatalf("close without admission: want ErrAuthorityUnsupported, got %v", err)
	}
	if err := env.store.RunTx(ctx, func(tx waitauthority.StoreTx) error {
		tx.PutTarget(&waitauthority.TargetRecord{
			TargetID: authTestRunID, RunID: authTestRunID, RunKind: "goal", BeadID: "qm-rb", BeadIncarnation: 1,
			Attempt: 1, State: waitauthority.RunStateQueued, CreatedAt: now.Add(1), UpdatedAt: now,
		})
		return nil
	}); !errors.Is(err, ErrAuthorityRoundTrip) {
		t.Fatalf("sub-microsecond timestamp: want ErrAuthorityRoundTrip, got %v", err)
	}
	if !env.store.Snapshot().Equal(before) {
		t.Fatalf("failed transactions leaked writes")
	}

	env.witness.SetFaults(waitauthority.WitnessFaults{LoseQuorum: true})
	if _, perr := env.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: authTestIngress(), IdempotencyKey: "k-quorum", RunKind: "goal", BeadID: "qm-rb",
	}); perr == nil || perr.Code != waitauthority.CodeUnavailable || perr.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("witness loss: want 503 unavailable, got %v", perr)
	}
	after := env.store.Snapshot()
	if after.Meta.Barrier != waitauthority.BarrierStopped || len(after.Targets) != 0 || after.Meta.CommitPos != before.Meta.CommitPos {
		t.Fatalf("witness loss must roll back the write and persist STOPPED: barrier=%s targets=%d pos=%d", after.Meta.Barrier, len(after.Targets), after.Meta.CommitPos)
	}
}

func authTestConcurrentChoiceSingleWinner(t *testing.T, c *authTestCluster) {
	now := authTestTime(t, "2026-12-06T10:00:00Z")
	env := c.newEnv(t, now, authTestBead("qm-race", waitauthority.BeadStatusNeedsMe))
	ctx := context.Background()
	ttl := int64(3600)
	if _, perr := env.engine.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
		FenceTerm: 1, Ingress: authTestIngress(), DecisionID: "dec-1234567890ab", Rev: 1, BeadID: "qm-race",
		UseTTLSeconds: &ttl, Class: 3, OwnerActor: "coordinator", RecipientID: "worker",
	}); perr != nil {
		t.Fatalf("PublishDecision: %v", perr)
	}

	authDB2 := env.pg.openRole(t, RoleAuthority)
	st2, err := NewAuthorityStore(ctx, authDB2, env.pg.installationID)
	if err != nil {
		t.Fatalf("NewAuthorityStore #2: %v", err)
	}
	eng2, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, st2, env.witness, env.clock)
	if err != nil {
		t.Fatalf("NewEngine #2: %v", err)
	}
	engines := []*waitauthority.Engine{env.engine, eng2}

	var (
		wg      sync.WaitGroup
		winners atomic.Int32
	)
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if _, perr := engines[i%2].CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
				FenceTerm: 1, Ingress: authTestIngress(), AgentName: "racer", DecisionID: "dec-1234567890ab", Rev: 1,
				OptionID: "1", StatedClass: 3, AutonomyLevel: 5,
			}); perr == nil {
				winners.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	snap := env.store.Snapshot()
	if winners.Load() != 1 || len(snap.Receipts) != 1 || snap.Decisions[waitauthority.DecisionKey("dec-1234567890ab", 1)].State != waitauthority.DecisionAnswered {
		t.Fatalf("winners=%d receipts=%d, want exactly 1", winners.Load(), len(snap.Receipts))
	}
	if snap.Meta.Barrier != waitauthority.BarrierActive {
		t.Fatalf("concurrent losers must not latch STOPPED: barrier=%s", snap.Meta.Barrier)
	}
}

func authTestRestoreContinuityUsesExternalWitness(t *testing.T, c *authTestCluster) {
	now := authTestTime(t, "2026-12-06T10:00:00Z")
	env := c.newEnv(t, now, authTestBead("qm-h2", waitauthority.BeadStatusOpen))
	ctx := context.Background()
	ing := authTestIngress()
	seedRoot := waitauthority.ComputeStateRoot(env.seed)

	if _, perr := env.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: ing, IdempotencyKey: "k-1", RunKind: "verb", Verb: "MERGE", BeadID: "qm-h2", RunIDHint: authTestRunID,
	}); perr != nil {
		t.Fatalf("commit 1: %v", perr)
	}
	snap1 := env.store.Snapshot()
	env.clock.Set(now.Add(time.Minute))
	if _, perr := env.engine.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
		FenceTerm: 1, Ingress: ing, ObligationID: "obl-223344556677", BeadID: "qm-h2", Issuer: "worker",
		CommandDigest: "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc",
	}); perr != nil {
		t.Fatalf("commit 2: %v", perr)
	}
	env.clock.Set(now.Add(2 * time.Minute))
	if _, perr := env.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: ing, IdempotencyKey: "k-3", RunKind: "goal", BeadID: "qm-h2",
	}); perr != nil {
		t.Fatalf("commit 3: %v", perr)
	}
	snap3 := env.store.Snapshot()

	if err := env.store.ReplaceStateForFaultInjection(ctx, snap1); err != nil {
		t.Fatalf("ReplaceStateForFaultInjection: %v", err)
	}
	if err := env.engine.EnterStoppedBarrier(ctx, waitauthority.UncertaintyHistoryUnproven, "restore_detected"); err != nil {
		t.Fatalf("EnterStoppedBarrier: %v", err)
	}
	if _, perr := env.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: ing, IdempotencyKey: "k-stopped", RunKind: "goal", BeadID: "qm-h2",
	}); perr == nil || perr.Code != waitauthority.CodeUnavailable {
		t.Fatalf("STOPPED barrier: want 503, got %v", perr)
	}
	frontier, perr := env.engine.VerifyRestoreContinuity(ctx)
	if perr != nil || frontier.FrontierPos != snap3.Meta.CommitPos {
		t.Fatalf("VerifyRestoreContinuity = %+v, %v", frontier, perr)
	}
	replayed := env.store.Snapshot()
	if replayed.Meta.Barrier != waitauthority.BarrierStopped || waitauthority.ComputeStateRoot(replayed) != waitauthority.ComputeStateRoot(snap3) {
		t.Fatalf("replay must reach witness frontier root while staying STOPPED")
	}
	authAssertGapFreeCommitChain(t, ctx, env.store, seedRoot, 3)

	if perr := env.engine.ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{
		NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
	}); perr != nil {
		t.Fatalf("ReleaseFromStopped: %v", perr)
	}
	if _, perr := env.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: ing, IdempotencyKey: "k-stale", RunKind: "goal", BeadID: "qm-h2",
	}); perr == nil {
		t.Fatalf("stale fence term must be refused after release")
	}
	if _, perr := env.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 2, Ingress: ing, IdempotencyKey: "k-fresh", RunKind: "goal", BeadID: "qm-h2",
	}); perr != nil {
		t.Fatalf("fresh fence term commit: %v", perr)
	}

	ahead := env.store.Snapshot()
	ahead.Meta.CommitPos += 40
	if err := env.store.ReplaceStateForFaultInjection(ctx, ahead); err != nil {
		t.Fatalf("ReplaceStateForFaultInjection(ahead): %v", err)
	}
	if err := env.engine.EnterStoppedBarrier(ctx, waitauthority.UncertaintyHistoryUnproven, "db_ahead"); err != nil {
		t.Fatalf("EnterStoppedBarrier(ahead): %v", err)
	}
	if _, perr := env.engine.VerifyRestoreContinuity(ctx); perr == nil || perr.Code != waitauthority.CodeUnavailable {
		t.Fatalf("DB ahead of witness frontier: want 503, got %v", perr)
	}
	if perr := env.engine.ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{
		NewFenceTerm: 9, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
	}); perr == nil {
		t.Fatalf("release must stay refused without proved continuity")
	}
}

func authAssertGapFreeCommitChain(t *testing.T, ctx context.Context, st *AuthorityStore, seedRoot string, wantLen uint64) {
	t.Helper()
	log, err := st.CommitLog(ctx)
	if err != nil {
		t.Fatalf("CommitLog: %v", err)
	}
	if uint64(len(log)) != wantLen {
		t.Fatalf("commit log len=%d want %d", len(log), wantLen)
	}
	prev := seedRoot
	for i, c := range log {
		if c.CommitPos != uint64(i+1) || c.PrevStateRoot != prev {
			t.Fatalf("commit %d broken chain: %+v (want prev %s)", i+1, c, prev)
		}
		prev = c.NewStateRoot
	}
	root, err := st.StateRoot(ctx)
	if err != nil || root != prev {
		t.Fatalf("state_root=%q err=%v != commit chain tip %q", root, err, prev)
	}
}

func authTestVerifierVerdictsAndReopenCloseGate(t *testing.T, c *authTestCluster) {
	now := authTestTime(t, "2026-12-06T10:00:00Z")
	priorBundle := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	b := authTestBead("qm-verdict", waitauthority.BeadStatusOpen)
	b.EvidenceBundleDigest = priorBundle
	env := c.newEnv(t, now, b)
	ctx := context.Background()

	failCrit := authTestPassCriteria()
	failCrit[0].BoundEvidenceBundleDigest = priorBundle
	failCrit[1].BoundEvidenceBundleDigest = priorBundle
	failCrit[1].Pass = false
	failCrit[1].Status = "fail"
	if _, perr := env.engine.CloseBead(ctx, waitauthority.CloseBeadRequest{
		FenceTerm: 1, Ingress: authTestIngress(), Mode: waitauthority.CloseModeStandaloneVerifier, WriterKind: "worker",
		BeadID: "qm-verdict", AutonomyLevel: 5,
		CandidateVerdict: &waitauthority.CandidateVerdictInput{
			VerdictID: "vrd-fail-01", Backend: "claude", Mode: "live-readonly", Verdict: "fail",
			EvaluatedCriteria: failCrit, EvaluatedDeliverableDigest: authTestDeliv,
			EvaluatedEvidenceBundleDigest: priorBundle, VerifierContextDigest: authTestCtxDigest, EvaluatedAt: now,
		},
	}); perr == nil || perr.Code != waitauthority.CodeCloseUnproven {
		t.Fatalf("Round-1 fail: want 409 close_unproven, got %v", perr)
	}

	eng2 := authRebaseEvidenceBundle(t, env, "qm-verdict", authTestBundle)
	env.clock.Set(now.Add(time.Minute))
	repairOf := "vrd-fail-01"
	if _, perr := eng2.CloseBead(ctx, waitauthority.CloseBeadRequest{
		FenceTerm: 1, Ingress: authTestIngress(), Mode: waitauthority.CloseModeStandaloneVerifier, WriterKind: "worker",
		BeadID: "qm-verdict", AutonomyLevel: 5, Reason: "repaired and verified",
		CandidateVerdict: &waitauthority.CandidateVerdictInput{
			VerdictID: "vrd-pass-02", Backend: "agy", Mode: "live-readonly", Verdict: "pass",
			RepairOfVerdictID: &repairOf, EvaluatedCriteria: authTestPassCriteria(),
			EvaluatedDeliverableDigest: authTestDeliv, EvaluatedEvidenceBundleDigest: authTestBundle,
			VerifierContextDigest: authTestCtxDigest, EvaluatedAt: now.Add(time.Minute), FreshnessUntil: now.Add(time.Hour),
		},
	}); perr != nil {
		t.Fatalf("Round-2 pass close: %v", perr)
	}

	authAssertVerdictRows(t, env, "qm-verdict", []string{"vrd-fail-01:fail:claude", "vrd-pass-02:pass:agy"})

	// Reopen bumps incarnation to 2: incarnation-1 close_proof must never
	// authorize a raw SQL close of incarnation 2 under any role.
	env.clock.Set(now.Add(2 * time.Minute))
	if reopened, perr := eng2.ReopenBead(ctx, waitauthority.ReopenBeadRequest{
		FenceTerm: 1, Ingress: authTestIngress(), BeadID: "qm-verdict", NewStatus: waitauthority.BeadStatusOpen, Reason: "reopen test",
	}); perr != nil || reopened.Incarnation != 2 {
		t.Fatalf("ReopenBead = %+v err=%v", reopened, perr)
	}
	authAssertRawSQLCloseRejected(t, ctx, env.rolePools(), "qm-verdict", "reopened inc=2")
	if status, inc, _, _, _ := env.taskRow(t, "qm-verdict"); status != "open" || inc != 2 {
		t.Fatalf("reopened bead mutated by raw SQL: (%s, inc=%d)", status, inc)
	}
}

func authRebaseEvidenceBundle(t *testing.T, env *authTestEnv, beadID, bundle string) *waitauthority.Engine {
	t.Helper()
	if err := env.store.RunTx(context.Background(), func(tx waitauthority.StoreTx) error {
		rec, _ := tx.GetBead(beadID)
		rec.EvidenceBundleDigest = bundle
		tx.PutBead(rec)
		return nil
	}); err != nil {
		t.Fatalf("update evidence bundle: %v", err)
	}
	wit, err := waitauthority.NewInMemoryWitness(env.store.Snapshot())
	if err != nil {
		t.Fatalf("NewInMemoryWitness: %v", err)
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, env.store, wit, env.clock)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng
}

func authAssertVerdictRows(t *testing.T, env *authTestEnv, taskID string, want []string) {
	t.Helper()
	rows, err := env.admin.Pool().Query(context.Background(),
		`SELECT verdict_id, outcome, backend FROM qm_auth.verifier_verdicts WHERE task_id = $1 ORDER BY round`, taskID)
	if err != nil {
		t.Fatalf("query verifier_verdicts: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var vid, outcome, backend string
		if err := rows.Scan(&vid, &outcome, &backend); err != nil {
			t.Fatalf("scan verifier_verdicts: %v", err)
		}
		got = append(got, vid+":"+outcome+":"+backend)
	}
	if len(got) != len(want) {
		t.Fatalf("normalized verifier_verdicts = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("normalized verifier_verdicts[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func authTestPreservesExistingTaskColumnsAndDirectHumanEval(t *testing.T, c *authTestCluster) {
	now := authTestTime(t, "2026-12-06T10:00:00Z")
	env := c.newEnv(t, now)
	ctx := context.Background()

	authSeedWorkerTask(t, ctx, c.workerDB, "qm-existing")
	eng, priv := authNewHumanEvalEngine(t, env, "qm-existing")
	chg := authCloseViaDirectHumanEval(t, ctx, eng, priv, "qm-existing", authTestBead("qm-existing", waitauthority.BeadStatusInProgress).CriteriaDigest)

	if modes := env.closeProofModes(t, "qm-existing"); len(modes) != 1 || modes[0] != "direct_local_operator" {
		t.Fatalf("human eval close proof modes = %v", modes)
	}
	var title, desc string
	var prio, labelCount, noteCount int
	var spent bool
	if err := env.admin.Pool().QueryRow(ctx, `SELECT title, description, priority FROM qm_core.tasks WHERE id = 'qm-existing'`).Scan(&title, &desc, &prio); err != nil {
		t.Fatalf("query task metadata: %v", err)
	}
	if title != "Preserve my title" || desc != "Detailed task spec" || prio != 1 {
		t.Fatalf("existing task metadata clobbered: title=%q desc=%q prio=%d", title, desc, prio)
	}
	_ = env.admin.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.task_labels WHERE task_id = 'qm-existing'`).Scan(&labelCount)
	_ = env.admin.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.task_notes WHERE task_id = 'qm-existing'`).Scan(&noteCount)
	_ = env.admin.Pool().QueryRow(ctx, `SELECT spent FROM qm_auth.challenges WHERE challenge_id = $1`, chg.ChallengeID).Scan(&spent)
	if labelCount != 1 || noteCount != 1 || !spent {
		t.Fatalf("labels=%d notes=%d challenge_spent=%v, want 1/1/true", labelCount, noteCount, spent)
	}
}

func authSeedWorkerTask(t *testing.T, ctx context.Context, workerDB *DB, taskID string) {
	t.Helper()
	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, description, priority, status, assignee)
		VALUES ($1, 'Preserve my title', 'Detailed task spec', 1, 'in_progress', 'worker-1')`, taskID); err != nil {
		t.Fatalf("worker insert task: %v", err)
	}
	if _, err := workerDB.Pool().Exec(ctx, `INSERT INTO qm_core.task_labels (task_id, label) VALUES ($1, 'next')`, taskID); err != nil {
		t.Fatalf("worker insert label: %v", err)
	}
	if _, err := workerDB.Pool().Exec(ctx, `INSERT INTO qm_core.task_notes (task_id, seq, actor, body) VALUES ($1, 1, 'worker-1', 'important note')`, taskID); err != nil {
		t.Fatalf("worker insert note: %v", err)
	}
}

func authNewHumanEvalEngine(t *testing.T, env *authTestEnv, taskID string) (*waitauthority.Engine, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	b := authTestBead(taskID, waitauthority.BeadStatusInProgress)
	b.Assignee = "worker-1"
	if err := env.store.RunTx(context.Background(), func(tx waitauthority.StoreTx) error {
		tx.PutBead(b)
		return nil
	}); err != nil {
		t.Fatalf("enroll existing task: %v", err)
	}
	wit, err := waitauthority.NewInMemoryWitness(env.store.Snapshot())
	if err != nil {
		t.Fatalf("NewInMemoryWitness: %v", err)
	}
	custody := waitauthority.CustodyConfig{
		MechanismAConfigured: true,
		MechanismAKeys: map[string]waitauthority.PinnedOperatorKey{
			"op-eval-key-1": {
				OperatorChannelID: "op-eval-key-1",
				Scope:             waitauthority.ScopeHumanEval,
				Algorithm:         "ed25519",
				PublicKey:         pub,
				OperatorName:      "operator",
			},
		},
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{Custody: custody}, env.store, wit, env.clock)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng, priv
}

func authCloseViaDirectHumanEval(t *testing.T, ctx context.Context, eng *waitauthority.Engine, priv ed25519.PrivateKey, taskID, criteriaDigest string) *waitauthority.ChallengeRecord {
	t.Helper()
	opIngress := waitauthority.IngressContext{
		Authenticated: true, PrincipalID: "operator",
		IngressMechanism: waitauthority.MechOperatorSigner, OperatorChannelID: "op-eval-key-1",
		LookupEntitled: true, OperatorDiagnosticEntitled: true, HasRichReadGrant: true,
	}
	chg, perr := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
		FenceTerm: 1, Ingress: opIngress, Scope: waitauthority.ScopeHumanEval, BeadID: taskID,
		EvaluatedDeliverableDigest: authTestDeliv, EvaluatedEvidenceBundleDigest: authTestBundle,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge(human_eval): %v", perr)
	}
	priorDig, _, perr := waitauthority.ComputePriorFailuresAcknowledgedDigest(nil)
	if perr != nil {
		t.Fatalf("ComputePriorFailuresAcknowledgedDigest: %v", perr)
	}
	preimage, perr := (waitauthority.HumanEvalSigningInput{
		BeadID: taskID, BeadIncarnation: 1, CriteriaDigest: criteriaDigest, CriteriaRev: 1,
		EvalChallengeID: chg.ChallengeID, EvalNonce: chg.Nonce,
		EvaluatedDeliverableDigest: authTestDeliv, EvaluatedEvidenceBundleDigest: authTestBundle,
		ExpiresAt: chg.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: chg.HistoryLineage,
		InstallationID: chg.InstallationID, IssuedAt: chg.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-eval-key-1", PriorFailuresAcknowledgedDigest: priorDig,
	}).ValidateAndBuildPreimage()
	if perr != nil {
		t.Fatalf("ValidateAndBuildPreimage: %v", perr)
	}
	if _, perr := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
		FenceTerm: 1, Ingress: opIngress, Mode: waitauthority.CloseModeDirectHumanEval, WriterKind: "operator",
		BeadID: taskID, Reason: "operator verified", EvalChallengeID: chg.ChallengeID, EvalNonce: chg.Nonce,
		EvaluatedDeliverableDigest: authTestDeliv, EvaluatedEvidenceBundleDigest: authTestBundle,
		OperatorProof: &waitauthority.OperatorProof{
			OperatorChannelID: "op-eval-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(priv, preimage),
		},
	}); perr != nil {
		t.Fatalf("CloseBead(direct_local_operator): %v", perr)
	}
	return chg
}

// authTestMultiCommitRestoreReplayCloseReopenReclose verifies that H2 restore
// continuity replays multi-commit close -> reopen -> re-close histories
// atomically through guard_task_lifecycle() and reconstructs a gap-free
// qm_auth.commits hash chain.
func authTestMultiCommitRestoreReplayCloseReopenReclose(t *testing.T, c *authTestCluster) {
	now := authTestTime(t, "2026-12-06T10:00:00Z")
	env := c.newEnv(t, now, authTestBead("qm-cycle", waitauthority.BeadStatusOpen))
	ctx := context.Background()
	seedRoot := waitauthority.ComputeStateRoot(env.seed)

	if _, perr := env.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: authTestIngress(), IdempotencyKey: "k-cycle-1", RunKind: "goal", BeadID: "qm-cycle",
	}); perr != nil {
		t.Fatalf("commit 1: %v", perr)
	}
	snap1 := env.store.Snapshot()

	env.clock.Set(now.Add(time.Minute))
	authMustStandaloneClose(t, env.engine, "qm-cycle", "vrd-inc1", "agy", "close inc 1", now.Add(time.Minute), now.Add(time.Hour))
	snap2 := env.store.Snapshot()

	env.clock.Set(now.Add(2 * time.Minute))
	if _, perr := env.engine.ReopenBead(ctx, waitauthority.ReopenBeadRequest{
		FenceTerm: 1, Ingress: authTestIngress(), BeadID: "qm-cycle", NewStatus: waitauthority.BeadStatusOpen, Reason: "reopen inc 2",
	}); perr != nil {
		t.Fatalf("commit 3 (reopen inc 2): %v", perr)
	}

	env.clock.Set(now.Add(3 * time.Minute))
	authMustStandaloneClose(t, env.engine, "qm-cycle", "vrd-inc2", "claude", "close inc 2", now.Add(3*time.Minute), now.Add(2*time.Hour))
	snap4 := env.store.Snapshot()

	for _, tc := range []struct {
		name string
		snap *waitauthority.StateSnapshot
	}{
		{"from_commit1_open", snap1},
		{"from_commit2_closed_inc1", snap2},
	} {
		authAssertReplayToSnap4(t, ctx, env, tc.name, tc.snap, snap4, seedRoot)
	}

	env.clock.Set(now.Add(4 * time.Minute))
	if perr := env.engine.ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{
		NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
	}); perr != nil {
		t.Fatalf("ReleaseFromStopped: %v", perr)
	}
	authAssertGapFreeCommitChain(t, ctx, env.store, seedRoot, 5)
}

func authAssertReplayToSnap4(t *testing.T, ctx context.Context, env *authTestEnv, name string, baseSnap, snap4 *waitauthority.StateSnapshot, seedRoot string) {
	t.Helper()
	if err := env.store.ReplaceStateForFaultInjection(ctx, baseSnap); err != nil {
		t.Fatalf("%s ReplaceStateForFaultInjection: %v", name, err)
	}
	if err := env.engine.EnterStoppedBarrier(ctx, waitauthority.UncertaintyHistoryUnproven, name); err != nil {
		t.Fatalf("%s EnterStoppedBarrier: %v", name, err)
	}
	frontier, perr := env.engine.VerifyRestoreContinuity(ctx)
	if perr != nil || frontier.FrontierPos != 4 {
		t.Fatalf("%s VerifyRestoreContinuity = %+v, %v", name, frontier, perr)
	}
	if waitauthority.ComputeStateRoot(env.store.Snapshot()) != waitauthority.ComputeStateRoot(snap4) {
		t.Fatalf("%s replayed root mismatch", name)
	}
	authAssertGapFreeCommitChain(t, ctx, env.store, seedRoot, 4)
	rows, err := env.admin.Pool().Query(ctx, `SELECT task_incarnation FROM qm_auth.close_proofs WHERE task_id = 'qm-cycle' ORDER BY id`)
	if err != nil {
		t.Fatalf("%s query close_proofs: %v", name, err)
	}
	defer rows.Close()
	var proofIncs []int
	for rows.Next() {
		var inc int
		_ = rows.Scan(&inc)
		proofIncs = append(proofIncs, inc)
	}
	if len(proofIncs) != 2 || proofIncs[0] != 1 || proofIncs[1] != 2 {
		t.Fatalf("%s close_proof incarnations = %v, want [1 2]", name, proofIncs)
	}
}

func authTestRejectsSecondInstallationAndCommitPosRegression(t *testing.T, c *authTestCluster) {
	now := authTestTime(t, "2026-12-06T10:00:00Z")
	env := c.newEnv(t, now, authTestBead("qm-one", waitauthority.BeadStatusOpen))
	ctx := context.Background()

	otherStore, err := NewAuthorityStore(ctx, env.authDB, "inst-other-0002")
	if err != nil {
		t.Fatalf("NewAuthorityStore(other): %v", err)
	}
	otherSnap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID: "inst-other-0002", HistoryLineage: "lin-other", Mode: waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion: waitauthority.ProtocolVersion, Epoch: 1, FenceTerm: 1, Barrier: waitauthority.BarrierActive,
	})
	if err := otherStore.SeedSnapshot(ctx, otherSnap); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("seeding second installation: want ErrConflict, got %v", err)
	}

	if _, perr := env.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: authTestIngress(), IdempotencyKey: "k-pos-1", RunKind: "goal", BeadID: "qm-one",
	}); perr != nil {
		t.Fatalf("SubmitRun: %v", perr)
	}
	before := env.store.Snapshot()
	if err := env.store.RunTx(ctx, func(tx waitauthority.StoreTx) error {
		m := tx.Meta()
		m.CommitPos = 0
		tx.SetMeta(m)
		return nil
	}); !errors.Is(err, ErrAuthorityUnsupported) {
		t.Fatalf("commit_pos regression: want ErrAuthorityUnsupported, got %v", err)
	}
	if !env.store.Snapshot().Equal(before) {
		t.Fatalf("refused commit_pos regression mutated storage")
	}
}
