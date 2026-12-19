package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// TestPostgresWorkInstallationLineageStableAcrossStateDirMaterialization proves
// that under the Postgres store backend:
//   - WorkInstallationLineage is derived from the verified Postgres store
//     installation identity and never drifts when stateRoot transitions from
//     unmaterialized to materialized (or is recreated with a new inode, or when
//     qm_core.store_identity is populated later).
//   - SubmitWorkRun (goal and verb) and CancelWorkRun compute identical scoped
//     idempotency keys and derived job IDs before and after stateRoot
//     materialization, including across crash-after-pending retries and
//     concurrent submit + materialization races, without duplicating runs.
//   - Frozen legacy state-dir trees remain byte-identical under Postgres, and
//     legacy mode preserves its existing zero-Postgres behavior.
func TestPostgresWorkInstallationLineageStableAcrossStateDirMaterialization(t *testing.T) {
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	fx := newEphemeralStoreFixture(t)
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(opsEnv, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	adminDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              fx.paths.SocketDir,
		Port:                   fx.paths.Port,
		Database:               fx.paths.Database,
		ExpectedInstallationID: initRes.InstallationID,
		ExpectedPGData:         fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	if _, err := adminDB.Migrate(ctx); err != nil {
		adminDB.Close()
		t.Fatalf("Migrate: %v", err)
	}
	t.Cleanup(adminDB.Close)

	cfgDir := filepath.Join(fx.root, "qm-cfg")
	tasksDir := filepath.Join(fx.root, "legacy-beads")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tasksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv(storeBackendEnv, "")

	writeBackend := func(backend string) {
		t.Helper()
		cfgBody := fmt.Sprintf(`repo = %q
beads_dir = %q
operator = "alice"

[store]
backend = %q
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
`, fx.root, tasksDir, backend, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir, fx.flags.backupDir, fx.flags.socketDir, fx.flags.database, fx.flags.port)
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(); err != nil {
			t.Fatalf("loadConfig(%s): %v", backend, err)
		}
	}
	writeBackend("postgres")

	countRows := func(t *testing.T, table string) int {
		t.Helper()
		var n int
		if err := adminDB.Pool().QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}

	var pgLineage string

	// 1. Lineage is identical before/after EnsureIdentity, before/after stateRoot
	// materialization, after inode replacement, and across alternate state paths,
	// while never creating stateRoot on read and never affecting unrelated dirs.
	t.Run("lineage_stable_across_identity_and_materialization", func(t *testing.T) {
		unmat := filepath.Join(fx.root, "unmat-lineage-only")
		t.Setenv("QUARTERMASTER_STATE_DIR", unmat)
		closeRuntimeStores()

		if _, err := os.Stat(unmat); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("precondition failed: %s exists (%v)", unmat, err)
		}

		// Before qm_core.store_identity is populated (only DB ownership comment exists).
		linBeforeID, err := WorkInstallationLineage(unmat)
		if err != nil {
			t.Fatalf("WorkInstallationLineage(unmat) before EnsureIdentity: %v", err)
		}
		if !strings.HasPrefix(linBeforeID, "inst-local-") || len(linBeforeID) != len("inst-local-")+16 {
			t.Fatalf("unexpected lineage format: %q", linBeforeID)
		}
		if strings.Contains(linBeforeID, fx.root) || strings.Contains(linBeforeID, initRes.InstallationID) || strings.Contains(linBeforeID, "/") {
			t.Fatalf("lineage leaked host path or raw installation id: %q", linBeforeID)
		}
		if _, err := os.Stat(unmat); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("WorkInstallationLineage materialized %s on disk: err=%v", unmat, err)
		}
		linEmptyArg, err := WorkInstallationLineage("")
		if err != nil || linEmptyArg != linBeforeID {
			t.Fatalf("WorkInstallationLineage(\"\") = (%q, %v), want %q", linEmptyArg, err, linBeforeID)
		}

		// Populate qm_core.store_identity and reconnect; lineage must not drift.
		if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-stable-work-lineage"); err != nil {
			t.Fatalf("EnsureIdentity: %v", err)
		}
		closeRuntimeStores()

		linAfterID, err := WorkInstallationLineage(unmat)
		if err != nil {
			t.Fatalf("WorkInstallationLineage(unmat) after EnsureIdentity: %v", err)
		}
		if linAfterID != linBeforeID {
			t.Fatalf("lineage drifted after EnsureIdentity: before=%q after=%q", linBeforeID, linAfterID)
		}
		if _, err := os.Stat(unmat); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("WorkInstallationLineage materialized %s after EnsureIdentity: err=%v", unmat, err)
		}

		// Fallback to appDB.Identity when meta.InstallationID is empty produces the exact same token.
		rt, ok, err := openRuntimePG(ctx)
		if err != nil || !ok {
			t.Fatalf("openRuntimePG: ok=%v err=%v", ok, err)
		}
		linFromIdentity, err := pgWorkInstallationLineage(&pgRuntime{appDB: rt.appDB})
		if err != nil || linFromIdentity != linBeforeID {
			t.Fatalf("pgWorkInstallationLineage(appDB fallback) = (%q, %v), want %q", linFromIdentity, err, linBeforeID)
		}

		// Materialize stateRoot on disk, reconnect, and confirm lineage and MCP scoped keys stay identical.
		mcpSrv := &mcpServer{profile: mcpProfile{PrincipalID: "agent:mcp-lineage-test"}}
		mcpKeyBefore, err := mcpSrv.scopedMCPKey(unmat, qmpFamilyMessage, "k-mcp-stable-1")
		if err != nil {
			t.Fatalf("scopedMCPKey before materialization: %v", err)
		}
		if _, err := os.Stat(unmat); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("scopedMCPKey materialized %s on disk: err=%v", unmat, err)
		}
		if err := os.MkdirAll(unmat, 0o700); err != nil {
			t.Fatal(err)
		}
		closeRuntimeStores()
		linMaterialized, err := WorkInstallationLineage(unmat)
		if err != nil || linMaterialized != linBeforeID {
			t.Fatalf("lineage drifted after materializing stateRoot: before=%q after=%q err=%v", linBeforeID, linMaterialized, err)
		}
		mcpKeyAfter, err := mcpSrv.scopedMCPKey(unmat, qmpFamilyMessage, "k-mcp-stable-1")
		if err != nil || mcpKeyAfter != mcpKeyBefore {
			t.Fatalf("scopedMCPKey drifted after materializing stateRoot: before=%q after=%q err=%v", mcpKeyBefore, mcpKeyAfter, err)
		}

		// Relative path pointing at the same active stateDir resolves to the same PG lineage.
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if rel, rerr := filepath.Rel(cwd, unmat); rerr == nil {
			linRel, err := WorkInstallationLineage(rel)
			if err != nil || linRel != linBeforeID {
				t.Fatalf("WorkInstallationLineage(rel=%q) = (%q, %v), want %q", rel, linRel, err, linBeforeID)
			}
		}

		// Remove and recreate stateRoot (changing inode); lineage stays identical.
		if err := os.RemoveAll(unmat); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(unmat, 0o700); err != nil {
			t.Fatal(err)
		}
		linRecreated, err := WorkInstallationLineage(unmat)
		if err != nil || linRecreated != linBeforeID {
			t.Fatalf("lineage drifted after recreating stateRoot: before=%q after=%q err=%v", linBeforeID, linRecreated, err)
		}

		// Alternate unmaterialized stateDir pointing at the same Postgres store shares the same lineage.
		unmatAlt := filepath.Join(fx.root, "unmat-alt-state")
		t.Setenv("QUARTERMASTER_STATE_DIR", unmatAlt)
		closeRuntimeStores()
		linAlt, err := WorkInstallationLineage(unmatAlt)
		if err != nil || linAlt != linBeforeID {
			t.Fatalf("alternate stateDir on same Postgres cluster drifted: want %q got %q err=%v", linBeforeID, linAlt, err)
		}
		if _, err := os.Stat(unmatAlt); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("WorkInstallationLineage materialized %s: err=%v", unmatAlt, err)
		}

		// Unrelated non-active directory still uses legacy filesystem lineage (isolated from Postgres).
		foreignDir := filepath.Join(fx.root, "foreign-legacy-dir")
		linForeignMissing, err := WorkInstallationLineage(foreignDir)
		if err != nil {
			t.Fatalf("WorkInstallationLineage(foreign missing): %v", err)
		}
		if linForeignMissing == linBeforeID {
			t.Fatalf("unrelated directory unexpectedly inherited active Postgres lineage %q", linBeforeID)
		}
		if _, err := os.Stat(foreignDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("WorkInstallationLineage materialized foreign dir: err=%v", err)
		}

		pgLineage = linBeforeID
	})

	targetTask, err := (Tasks{}).Create(TaskCreateOpts{Title: "Stable lineage target task", Type: "task", Priority: 2})
	if err != nil {
		t.Fatalf("Tasks.Create: %v", err)
	}
	targetTaskID := targetTask.ID
	now := time.Now().UTC().Truncate(time.Second)
	caller := WorkCaller{PrincipalID: "agent:stable-lineage", ActorKind: qmpKindCoordinator, ActorName: "coordinator"}

	// 2. SubmitWorkRun (goal & verb) stays idempotent across stateRoot materialization
	// both when stateRoot is self-materialized during the first submit (events/cursor.key)
	// and when a crash occurs after pending-key write before stateRoot exists.
	t.Run("submit_goal_and_verb_no_drift_across_materialization", func(t *testing.T) {
		injected := errors.New("simulated crash after pending key")

		// 2a. Goal submit: crash after pending while stateRoot is absent -> materialize -> retry -> replay -> conflict.
		goalCrashState := filepath.Join(fx.root, "unmat-goal-crash")
		t.Setenv("QUARTERMASTER_STATE_DIR", goalCrashState)
		closeRuntimeStores()
		if _, err := os.Stat(goalCrashState); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("precondition failed: %s exists", goalCrashState)
		}

		beforeDlgs := countRows(t, "qm_core.delegations")
		goalCrashReq := WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: "pg-goal-crash-1",
			Kind:           WorkRunKindGoal,
			Goal:           "Goal survives crash and stateRoot creation",
			Task:           targetTaskID,
		}
		if _, err := SubmitWorkRun(goalCrashReq, WorkWriteOptions{
			StateDir:          goalCrashState,
			Caller:            caller,
			Now:               func() time.Time { return now },
			OnAfterKeyPending: func() error { return injected },
		}); !errors.Is(err, injected) {
			t.Fatalf("expected injected crash after pending key, got %v", err)
		}
		if _, err := os.Stat(goalCrashState); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pending key write materialized %s on disk: err=%v", goalCrashState, err)
		}

		// Materialize stateRoot on disk and drop cached runtime before retrying.
		if err := os.MkdirAll(goalCrashState, 0o700); err != nil {
			t.Fatal(err)
		}
		closeRuntimeStores()

		wOpts := WorkWriteOptions{StateDir: goalCrashState, Caller: caller, Now: func() time.Time { return now.Add(time.Second) }}
		g1, err := SubmitWorkRun(goalCrashReq, wOpts)
		if err != nil {
			t.Fatalf("retry SubmitWorkRun(goal) after materialization: %v", err)
		}
		if g1.InstallationLineage != pgLineage {
			t.Fatalf("goal InstallationLineage = %q, want %q", g1.InstallationLineage, pgLineage)
		}
		g2, err := SubmitWorkRun(goalCrashReq, wOpts)
		if err != nil {
			t.Fatalf("replay SubmitWorkRun(goal) after materialization: %v", err)
		}
		if !g2.Admission.Deduped || g2.Admission.RunID != g1.Admission.RunID || g2.InstallationLineage != pgLineage {
			t.Fatalf("goal replay drifted: first=%+v second=%+v", g1, g2)
		}
		goalConflict := goalCrashReq
		goalConflict.Goal = "Different goal reusing key"
		if _, err := SubmitWorkRun(goalConflict, wOpts); err == nil {
			t.Fatalf("expected key_conflict on reused goal key with different payload")
		} else if qe, ok := asQMPError(err); !ok || qe.Code != qmpKeyConflict || qe.HTTPStatus() != http.StatusConflict {
			t.Fatalf("expected 409 key_conflict, got %v", err)
		}
		if got := countRows(t, "qm_core.delegations"); got != beforeDlgs+1 {
			t.Fatalf("delegations count = %d, want %d (duplicate run created)", got, beforeDlgs+1)
		}

		// 2b. Goal submit normal path starting from unmaterialized stateRoot (self-materialized via events/cursor.key).
		goalSelfState := filepath.Join(fx.root, "unmat-goal-self")
		t.Setenv("QUARTERMASTER_STATE_DIR", goalSelfState)
		closeRuntimeStores()
		beforeDlgs = countRows(t, "qm_core.delegations")

		goalSelfReq := WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: "pg-goal-self-1",
			Kind:           WorkRunKindGoal,
			Goal:           "Goal self-materializes events dir on first submit",
			Task:           targetTaskID,
		}
		selfOpts := WorkWriteOptions{StateDir: goalSelfState, Caller: caller, Now: func() time.Time { return now.Add(2 * time.Second) }}
		gs1, err := SubmitWorkRun(goalSelfReq, selfOpts)
		if err != nil {
			t.Fatalf("first SubmitWorkRun(goal) on unmaterialized stateDir: %v", err)
		}
		if gs1.Admission.Deduped || gs1.InstallationLineage != pgLineage {
			t.Fatalf("first goal submit = %+v, want deduped=false lineage=%q", gs1, pgLineage)
		}
		// Ensure stateRoot exists on disk before retry (whether created by event cursor key or explicitly).
		if err := os.MkdirAll(goalSelfState, 0o700); err != nil {
			t.Fatal(err)
		}
		gs2, err := SubmitWorkRun(goalSelfReq, selfOpts)
		if err != nil {
			t.Fatalf("retry SubmitWorkRun(goal) after stateDir exists: %v", err)
		}
		if !gs2.Admission.Deduped || gs2.Admission.RunID != gs1.Admission.RunID || gs2.InstallationLineage != pgLineage {
			t.Fatalf("goal retry drifted after materialization: first=%+v second=%+v", gs1, gs2)
		}
		if got := countRows(t, "qm_core.delegations"); got != beforeDlgs+1 {
			t.Fatalf("delegations count = %d, want %d (duplicate goal run created on retry)", got, beforeDlgs+1)
		}
		for _, sub := range []string{"delegations", "jobs", "keys"} {
			if _, err := os.Stat(filepath.Join(goalSelfState, sub)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("SubmitWorkRun(goal) created legacy %s dir under Postgres: err=%v", sub, err)
			}
		}

		// 2c. Verb (STATUS) submit: crash after pending while stateRoot is absent -> materialize -> retry -> replay -> conflict.
		// Verifies BOTH the scoped idempotency tupleHash AND the derived internal job key / spec digest stay identical.
		verbCrashState := filepath.Join(fx.root, "unmat-verb-crash")
		t.Setenv("QUARTERMASTER_STATE_DIR", verbCrashState)
		closeRuntimeStores()
		beforeJobs := countRows(t, "qm_core.jobs")

		verbCrashReq := WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: "pg-verb-crash-1",
			Kind:           WorkRunKindVerb,
			Verb:           JobVerbStatus,
			Target:         targetTaskID,
			Why:            "status before materialization",
		}
		if _, err := SubmitWorkRun(verbCrashReq, WorkWriteOptions{
			StateDir:          verbCrashState,
			Caller:            caller,
			Now:               func() time.Time { return now.Add(3 * time.Second) },
			OnAfterKeyPending: func() error { return injected },
		}); !errors.Is(err, injected) {
			t.Fatalf("expected injected crash after verb pending key, got %v", err)
		}
		if _, err := os.Stat(verbCrashState); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("verb pending key write materialized %s on disk: err=%v", verbCrashState, err)
		}

		if err := os.MkdirAll(verbCrashState, 0o700); err != nil {
			t.Fatal(err)
		}
		closeRuntimeStores()

		vOpts := WorkWriteOptions{StateDir: verbCrashState, Caller: caller, Now: func() time.Time { return now.Add(4 * time.Second) }}
		v1, err := SubmitWorkRun(verbCrashReq, vOpts)
		if err != nil {
			t.Fatalf("retry SubmitWorkRun(verb) after materialization: %v", err)
		}
		if v1.InstallationLineage != pgLineage {
			t.Fatalf("verb InstallationLineage = %q, want %q", v1.InstallationLineage, pgLineage)
		}
		v2, err := SubmitWorkRun(verbCrashReq, vOpts)
		if err != nil {
			t.Fatalf("replay SubmitWorkRun(verb) after materialization: %v", err)
		}
		if !v2.Admission.Deduped || v2.Admission.RunID != v1.Admission.RunID || v2.InstallationLineage != pgLineage {
			t.Fatalf("verb replay drifted: first=%+v second=%+v", v1, v2)
		}
		verbConflict := verbCrashReq
		verbConflict.Why = "different status payload"
		if _, err := SubmitWorkRun(verbConflict, vOpts); err == nil {
			t.Fatalf("expected key_conflict on reused verb key with different payload")
		} else if qe, ok := asQMPError(err); !ok || qe.Code != qmpKeyConflict || qe.HTTPStatus() != http.StatusConflict {
			t.Fatalf("expected 409 key_conflict, got %v", err)
		}
		if got := countRows(t, "qm_core.jobs"); got != beforeJobs+1 {
			t.Fatalf("jobs count = %d, want %d (duplicate job run created)", got, beforeJobs+1)
		}

		// 2d. Verb normal path starting from unmaterialized stateRoot -> retry after materialization.
		verbSelfState := filepath.Join(fx.root, "unmat-verb-self")
		t.Setenv("QUARTERMASTER_STATE_DIR", verbSelfState)
		closeRuntimeStores()
		beforeJobs = countRows(t, "qm_core.jobs")

		verbSelfReq := WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: "pg-verb-self-1",
			Kind:           WorkRunKindVerb,
			Verb:           JobVerbStatus,
			Target:         targetTaskID,
			Why:            "status self-materialization",
		}
		vSelfOpts := WorkWriteOptions{StateDir: verbSelfState, Caller: caller, Now: func() time.Time { return now.Add(5 * time.Second) }}
		vs1, err := SubmitWorkRun(verbSelfReq, vSelfOpts)
		if err != nil {
			t.Fatalf("first SubmitWorkRun(verb) on unmaterialized stateDir: %v", err)
		}
		if vs1.Admission.Deduped || vs1.InstallationLineage != pgLineage {
			t.Fatalf("first verb submit = %+v, want deduped=false lineage=%q", vs1, pgLineage)
		}
		if err := os.MkdirAll(verbSelfState, 0o700); err != nil {
			t.Fatal(err)
		}
		vs2, err := SubmitWorkRun(verbSelfReq, vSelfOpts)
		if err != nil {
			t.Fatalf("retry SubmitWorkRun(verb) after stateDir exists: %v", err)
		}
		if !vs2.Admission.Deduped || vs2.Admission.RunID != vs1.Admission.RunID || vs2.InstallationLineage != pgLineage {
			t.Fatalf("verb retry drifted after materialization: first=%+v second=%+v", vs1, vs2)
		}
		if got := countRows(t, "qm_core.jobs"); got != beforeJobs+1 {
			t.Fatalf("jobs count = %d, want %d (duplicate verb run created on retry)", got, beforeJobs+1)
		}
		for _, sub := range []string{"delegations", "jobs", "keys"} {
			if _, err := os.Stat(filepath.Join(verbSelfState, sub)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("SubmitWorkRun(verb) created legacy %s dir under Postgres: err=%v", sub, err)
			}
		}

		// Read envelopes report the same stable Postgres lineage.
		gotRun, err := GetRunCanonical(vs1.Admission.RunID, WorkRunOptions{StateDir: verbSelfState, Now: now.Add(5 * time.Second)})
		if err != nil || gotRun.InstallationLineage != pgLineage {
			t.Fatalf("GetRunCanonical lineage = (%q, %v), want %q", gotRun.InstallationLineage, err, pgLineage)
		}
		listEnv, err := ListRuns(WorkRunListFilter{}, WorkRunOptions{StateDir: verbSelfState, Now: now.Add(5 * time.Second)})
		if err != nil || listEnv.InstallationLineage != pgLineage {
			t.Fatalf("ListRuns lineage = (%q, %v), want %q", listEnv.InstallationLineage, err, pgLineage)
		}
	})

	// 3. CancelWorkRun stays idempotent when stateRoot is materialized between initial cancel and retry.
	t.Run("cancel_idempotent_across_materialization", func(t *testing.T) {
		cancelState := filepath.Join(fx.root, "unmat-cancel-stable")
		t.Setenv("QUARTERMASTER_STATE_DIR", cancelState)
		closeRuntimeStores()

		// Seed a queued goal and queued verb in Postgres using an alternate stateDir so cancelState stays absent.
		seedState := filepath.Join(fx.root, "seed-for-cancel")
		if err := os.MkdirAll(seedState, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QUARTERMASTER_STATE_DIR", seedState)
		seedOpts := WorkWriteOptions{StateDir: seedState, Caller: caller, Now: func() time.Time { return now.Add(10 * time.Second) }}
		subGoal, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "seed-cancel-goal-1",
			Kind: WorkRunKindGoal, Goal: "Goal to cancel from unmat dir", Task: targetTaskID,
		}, seedOpts)
		if err != nil {
			t.Fatalf("seed SubmitWorkRun(goal): %v", err)
		}
		subVerb, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "seed-cancel-verb-1",
			Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: targetTaskID, Why: "verb to cancel",
		}, seedOpts)
		if err != nil {
			t.Fatalf("seed SubmitWorkRun(verb): %v", err)
		}

		// Switch back to unmaterialized cancelState.
		t.Setenv("QUARTERMASTER_STATE_DIR", cancelState)
		closeRuntimeStores()
		if _, err := os.Stat(cancelState); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("precondition failed: %s exists", cancelState)
		}

		cOpts := WorkWriteOptions{StateDir: cancelState, Caller: caller, Now: func() time.Time { return now.Add(11 * time.Second) }}
		for i, runID := range []string{subGoal.Admission.RunID, subVerb.Admission.RunID} {
			req := WorkCancelRequest{
				V:              qmpVersion,
				Op:             WorkOpRunCancel,
				IdempotencyKey: fmt.Sprintf("pg-cancel-unmat-%d", i),
				TargetKind:     WorkCancelTargetRun,
				TargetID:       runID,
				Reason:         "cancel before materialization",
			}
			c1, err := CancelWorkRun(req, cOpts)
			if err != nil {
				t.Fatalf("first CancelWorkRun(%s): %v", runID, err)
			}
			if c1.Admission.Status != WorkAdmissionStatusCanceled || c1.Admission.Deduped || c1.InstallationLineage != pgLineage {
				t.Fatalf("first cancel = %+v, want canceled deduped=false lineage=%q", c1, pgLineage)
			}
			// Ensure cancelState exists on disk before retrying.
			if err := os.MkdirAll(cancelState, 0o700); err != nil {
				t.Fatal(err)
			}
			c2, err := CancelWorkRun(req, cOpts)
			if err != nil {
				t.Fatalf("retry CancelWorkRun(%s) after materialization: %v", runID, err)
			}
			if !c2.Admission.Deduped || c2.Admission.Status != WorkAdmissionStatusCanceled || c2.Admission.RunID != runID || c2.InstallationLineage != pgLineage {
				t.Fatalf("cancel retry drifted: first=%+v second=%+v", c1, c2)
			}
		}

		// Cancel crash-after-pending before cancelStateCrash exists -> materialize -> retry -> replay.
		t.Setenv("QUARTERMASTER_STATE_DIR", seedState)
		subCrashGoal, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "seed-cancel-crash-goal-1",
			Kind: WorkRunKindGoal, Goal: "Goal to cancel across pending crash", Task: targetTaskID,
		}, seedOpts)
		if err != nil {
			t.Fatalf("seed SubmitWorkRun(crash cancel goal): %v", err)
		}
		cancelCrashState := filepath.Join(fx.root, "unmat-cancel-crash")
		t.Setenv("QUARTERMASTER_STATE_DIR", cancelCrashState)
		closeRuntimeStores()
		if _, err := os.Stat(cancelCrashState); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("precondition failed: %s exists", cancelCrashState)
		}
		cancelCrashReq := WorkCancelRequest{
			V:              qmpVersion,
			Op:             WorkOpRunCancel,
			IdempotencyKey: "pg-cancel-crash-1",
			TargetKind:     WorkCancelTargetRun,
			TargetID:       subCrashGoal.Admission.RunID,
			Reason:         "cancel crash before materialization",
		}
		injectedCancel := errors.New("simulated crash after cancel pending key")
		if _, err := CancelWorkRun(cancelCrashReq, WorkWriteOptions{
			StateDir:          cancelCrashState,
			Caller:            caller,
			Now:               func() time.Time { return now.Add(12 * time.Second) },
			OnAfterKeyPending: func() error { return injectedCancel },
		}); !errors.Is(err, injectedCancel) {
			t.Fatalf("expected injected cancel crash, got %v", err)
		}
		if _, err := os.Stat(cancelCrashState); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("cancel pending key materialized %s: err=%v", cancelCrashState, err)
		}
		if err := os.MkdirAll(cancelCrashState, 0o700); err != nil {
			t.Fatal(err)
		}
		closeRuntimeStores()
		ccOpts := WorkWriteOptions{StateDir: cancelCrashState, Caller: caller, Now: func() time.Time { return now.Add(13 * time.Second) }}
		cc1, err := CancelWorkRun(cancelCrashReq, ccOpts)
		if err != nil {
			t.Fatalf("retry CancelWorkRun after materialization: %v", err)
		}
		if cc1.Admission.Status != WorkAdmissionStatusCanceled || cc1.InstallationLineage != pgLineage {
			t.Fatalf("cancel retry = %+v, want canceled lineage=%q", cc1, pgLineage)
		}
		cc2, err := CancelWorkRun(cancelCrashReq, ccOpts)
		if err != nil {
			t.Fatalf("replay CancelWorkRun after materialization: %v", err)
		}
		if !cc2.Admission.Deduped || cc2.Admission.RunID != subCrashGoal.Admission.RunID || cc2.InstallationLineage != pgLineage {
			t.Fatalf("cancel replay drifted: first=%+v second=%+v", cc1, cc2)
		}
	})

	// 4. Concurrent submits + WorkInstallationLineage calls racing with stateRoot creation
	// under -race must produce a single goal run and a single verb run with zero drift.
	t.Run("concurrent_submit_and_materialization_race", func(t *testing.T) {
		raceState := filepath.Join(fx.root, "unmat-race-state")
		t.Setenv("QUARTERMASTER_STATE_DIR", raceState)
		closeRuntimeStores()
		if _, err := os.Stat(raceState); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("precondition failed: %s exists", raceState)
		}

		beforeDlgs := countRows(t, "qm_core.delegations")
		beforeJobs := countRows(t, "qm_core.jobs")

		const workers = 6
		goalReq := WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: "pg-race-goal-key",
			Kind:           WorkRunKindGoal,
			Goal:           "Concurrent goal submit during materialization",
			Task:           targetTaskID,
		}
		verbReq := WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: "pg-race-verb-key",
			Kind:           WorkRunKindVerb,
			Verb:           JobVerbStatus,
			Target:         targetTaskID,
			Why:            "Concurrent verb submit during materialization",
		}
		raceOpts := WorkWriteOptions{StateDir: raceState, Caller: caller, Now: func() time.Time { return now.Add(20 * time.Second) }}

		type submitOutcome struct {
			env WorkAdmissionEnvelope
			err error
		}
		type lineageOutcome struct {
			lin string
			err error
		}
		goalCh := make(chan submitOutcome, workers)
		verbCh := make(chan submitOutcome, workers)
		lineageCh := make(chan lineageOutcome, workers)

		start := make(chan struct{})
		var wg sync.WaitGroup

		// Materializer goroutine creates raceState while submits and lineage lookups are in flight.
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = os.MkdirAll(raceState, 0o700)
		}()

		for range workers {
			wg.Add(3)
			go func() {
				defer wg.Done()
				<-start
				env, err := SubmitWorkRun(goalReq, raceOpts)
				goalCh <- submitOutcome{env: env, err: err}
			}()
			go func() {
				defer wg.Done()
				<-start
				env, err := SubmitWorkRun(verbReq, raceOpts)
				verbCh <- submitOutcome{env: env, err: err}
			}()
			go func() {
				defer wg.Done()
				<-start
				lin, err := WorkInstallationLineage(raceState)
				lineageCh <- lineageOutcome{lin: lin, err: err}
			}()
		}

		close(start)
		wg.Wait()
		close(goalCh)
		close(verbCh)
		close(lineageCh)

		var goalResults, verbResults []submitOutcome
		for r := range goalCh {
			goalResults = append(goalResults, r)
		}
		for r := range verbCh {
			verbResults = append(verbResults, r)
		}
		idx := 0
		for r := range lineageCh {
			if r.err != nil || r.lin != pgLineage {
				t.Fatalf("concurrent WorkInstallationLineage[%d] = (%q, %v), want %q", idx, r.lin, r.err, pgLineage)
			}
			idx++
		}

		checkBatch := func(label string, results []submitOutcome) {
			t.Helper()
			var wantRunID string
			freshCount := 0
			for i, r := range results {
				if r.err != nil {
					t.Fatalf("concurrent %s[%d] failed: %v", label, i, r.err)
				}
				if r.env.InstallationLineage != pgLineage {
					t.Fatalf("concurrent %s[%d] lineage = %q, want %q", label, i, r.env.InstallationLineage, pgLineage)
				}
				if wantRunID == "" {
					wantRunID = r.env.Admission.RunID
				} else if r.env.Admission.RunID != wantRunID {
					t.Fatalf("concurrent %s[%d] run_id = %q, want %q (duplicate run)", label, i, r.env.Admission.RunID, wantRunID)
				}
				if !r.env.Admission.Deduped {
					freshCount++
				}
			}
			if freshCount != 1 {
				t.Fatalf("concurrent %s fresh (deduped=false) count = %d, want 1", label, freshCount)
			}
		}
		checkBatch("goal", goalResults)
		checkBatch("verb", verbResults)

		if got := countRows(t, "qm_core.delegations"); got != beforeDlgs+1 {
			t.Fatalf("delegations count after concurrent race = %d, want %d", got, beforeDlgs+1)
		}
		if got := countRows(t, "qm_core.jobs"); got != beforeJobs+1 {
			t.Fatalf("jobs count after concurrent race = %d, want %d", got, beforeJobs+1)
		}
	})

	// 5. Legacy frozen-tree stays byte-identical under Postgres and legacy mode
	// continues to resolve filesystem lineage with zero Postgres interaction.
	t.Run("legacy_frozen_tree_untouched_and_legacy_rollback_preserved", func(t *testing.T) {
		frozenDir := filepath.Join(fx.root, "frozen-legacy-state")
		for _, sub := range []string{"events", "delegations", "jobs", filepath.Join("keys", "work")} {
			if err := os.MkdirAll(filepath.Join(frozenDir, sub), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		cursorKey := bytes.Repeat([]byte{0x42}, cursorKeyBytes)
		if err := os.WriteFile(filepath.Join(frozenDir, "events", "cursor.key"), cursorKey, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(frozenDir, "keys", "work", "sentinel.json"), []byte(`{"frozen":true}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		beforeHashes := testTreeSHA256(t, frozenDir)

		t.Setenv("QUARTERMASTER_STATE_DIR", frozenDir)
		closeRuntimeStores()

		linPG, err := WorkInstallationLineage(frozenDir)
		if err != nil || linPG != pgLineage {
			t.Fatalf("WorkInstallationLineage(frozenDir under PG) = (%q, %v), want %q", linPG, err, pgLineage)
		}
		wOpts := WorkWriteOptions{StateDir: frozenDir, Caller: caller, Now: func() time.Time { return now.Add(30 * time.Second) }}
		sub, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "pg-frozen-tree-goal",
			Kind: WorkRunKindGoal, Goal: "Verify frozen legacy tree untouched", Task: targetTaskID,
		}, wOpts)
		if err != nil {
			t.Fatalf("SubmitWorkRun(goal under PG with frozen legacy dir): %v", err)
		}
		if _, err := CancelWorkRun(WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "pg-frozen-tree-cancel",
			TargetKind: WorkCancelTargetRun, TargetID: sub.Admission.RunID, Reason: "cleanup",
		}, wOpts); err != nil {
			t.Fatalf("CancelWorkRun(under PG with frozen legacy dir): %v", err)
		}

		afterPGHashes := testTreeSHA256(t, frozenDir)
		if !maps.Equal(beforeHashes, afterPGHashes) {
			t.Fatalf("Postgres work operations mutated frozen legacy tree:\nbefore=%v\nafter=%v", beforeHashes, afterPGHashes)
		}

		// Retired QUARTERMASTER_STORE=legacy fails closed without touching frozenDir.
		t.Setenv(storeBackendEnv, storeBackendLegacy)
		if _, _, err := openRuntimePG(ctx); !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "retired") {
			t.Fatalf("openRuntimePG(QUARTERMASTER_STORE=legacy) err = %v, want retired ErrInvalidInput", err)
		}
		if _, err := WorkInstallationLineage(frozenDir); err == nil {
			t.Fatalf("WorkInstallationLineage(frozenDir with QUARTERMASTER_STORE=legacy) succeeded, want error")
		} else if qe, ok := asQMPError(err); !ok || qe.Code != qmpUnavailable {
			t.Fatalf("WorkInstallationLineage(frozenDir with QUARTERMASTER_STORE=legacy) err = %v, want qmpUnavailable", err)
		}
		afterLegacyHashes := testTreeSHA256(t, frozenDir)
		if !maps.Equal(beforeHashes, afterLegacyHashes) {
			t.Fatalf("retired WorkInstallationLineage mutated frozen tree:\nbefore=%v\nafter=%v", beforeHashes, afterLegacyHashes)
		}
	})

	// 6. Fail closed when Postgres is active and unavailable (never fall back to filesystem lineage).
	t.Run("postgres_unavailable_fails_closed", func(t *testing.T) {
		unmatDown := filepath.Join(fx.root, "unmat-pg-down")
		t.Setenv("QUARTERMASTER_STATE_DIR", unmatDown)
		t.Setenv(storeBackendEnv, "")
		closeRuntimeStores()
		adminDB.Close()
		fx.stopPG()

		if _, err := WorkInstallationLineage(unmatDown); err == nil {
			t.Fatalf("expected WorkInstallationLineage to fail closed when Postgres is down")
		} else if qe, ok := asQMPError(err); !ok || qe.Code != qmpUnavailable {
			t.Fatalf("expected qmpUnavailable when Postgres is down, got %v", err)
		}
		if _, err := os.Stat(unmatDown); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("failed WorkInstallationLineage materialized %s: err=%v", unmatDown, err)
		}
	})
}

func TestPGWorkInstallationLineageUnit(t *testing.T) {
	if _, err := pgWorkInstallationLineage(nil); err == nil {
		t.Fatalf("expected error for nil pgRuntime")
	} else if qe, ok := asQMPError(err); !ok || qe.Code != qmpUnavailable {
		t.Fatalf("nil pgRuntime err = %v, want qmpUnavailable", err)
	}
	if _, err := pgWorkInstallationLineage(&pgRuntime{}); err == nil {
		t.Fatalf("expected error for empty installation_id without appDB")
	} else if qe, ok := asQMPError(err); !ok || qe.Code != qmpUnavailable {
		t.Fatalf("empty installation_id err = %v, want qmpUnavailable", err)
	}

	linA, err := pgWorkInstallationLineage(&pgRuntime{meta: storeClusterMeta{InstallationID: "qm-000000000000000000000001"}})
	if err != nil {
		t.Fatalf("pgWorkInstallationLineage(A): %v", err)
	}
	linB, err := pgWorkInstallationLineage(&pgRuntime{meta: storeClusterMeta{InstallationID: "qm-000000000000000000000002"}})
	if err != nil {
		t.Fatalf("pgWorkInstallationLineage(B): %v", err)
	}
	for _, lin := range []string{linA, linB} {
		if !strings.HasPrefix(lin, "inst-local-") || len(lin) != len("inst-local-")+16 {
			t.Fatalf("unexpected format %q", lin)
		}
	}
	if linA == linB {
		t.Fatalf("distinct Postgres installation IDs produced identical lineage %q", linA)
	}
}
