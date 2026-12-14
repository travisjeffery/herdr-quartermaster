package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func makeLegacyBeadsMetadataForTest(t *testing.T, metadataJSON string) Beads {
	t.Helper()
	root := t.TempDir()
	beadsDir := filepath.Join(root, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(metadataJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	return Beads{dir: root}
}

func TestBeadsAuthorityEmbeddedModeRefused(t *testing.T) {
	t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir())
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv(storeBackendEnv, "")
	t.Setenv(storeBundleEnv, "")
	closeRuntimeStores()

	embedded := makeLegacyBeadsMetadataForTest(t, `{"backend":"dolt","dolt_mode":"embedded","dolt_database":"test"}`)
	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID: "inst-auth-0000000000000001",
		HistoryLineage: "inst-auth-0000000000000001",
		Epoch:          1,
		FenceTerm:      1,
		Barrier:        waitauthority.BarrierActive,
	})
	witness, _ := waitauthority.NewInMemoryWitness(snap)
	_, perr := NewBeadsAuthority(embedded, "inst-auth-0000000000000001", waitauthority.EngineConfig{}, witness, waitauthority.NewFixedClock(time.Now().UTC()))
	if perr == nil || perr.Code != waitauthority.CodeUnsupportedAuthority || perr.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("embedded mode must fail closed with 503 unsupported_authority, got %v", perr)
	}
	if perr.Details["reason"] != "postgres_store_required" || perr.Details["required_backend"] != storeBackendPG {
		t.Fatalf("unexpected unsupported_authority details: %+v", perr.Details)
	}
}

func TestBeadsAuthorityLegacyDoltServerModeRefused(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv(storeBackendEnv, "")
	t.Setenv(storeBundleEnv, "")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "1")
	closeRuntimeStores()

	doltServer := makeLegacyBeadsMetadataForTest(t, `{"backend":"dolt","dolt_mode":"server","dolt_database":"test","dolt_server_host":"127.0.0.1","dolt_server_port":3307,"dolt_server_user":"root"}`)
	_, perr := NewBeadsAuthority(doltServer, "inst-auth-0000000000000001", waitauthority.EngineConfig{}, nil, nil)
	if perr == nil || perr.Code != waitauthority.CodeUnsupportedAuthority || perr.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("legacy Dolt server mode must fail closed with 503 unsupported_authority, got %v", perr)
	}

	// Explicit retired legacy/dolt/mysql store backends fail closed with 503.
	for _, retired := range []string{"legacy", "dolt", "mysql", "beads"} {
		t.Setenv(storeBackendEnv, retired)
		closeRuntimeStores()
		_, perr = NewBeadsAuthority(doltServer, "inst-auth-0000000000000001", waitauthority.EngineConfig{}, nil, nil)
		if perr == nil || perr.HTTPStatus() != http.StatusServiceUnavailable || !strings.Contains(perr.Message, "retired") {
			t.Fatalf("retired backend %q must fail closed with 503 retired error, got %v", retired, perr)
		}
	}
}

func TestBeadsAuthorityDirectCloseExclusionsAllFiveStatuses(t *testing.T) {
	fx := newEphemeralStoreFixture(t)
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(opsEnv, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-beads-auth-5statuses"); err != nil {
		adminDB.Close()
		t.Fatalf("EnsureIdentity: %v", err)
	}
	adminDB.Close()

	cfgDir := filepath.Join(fx.root, "qm-cfg")
	repoDir := filepath.Join(fx.root, "repo")
	witnessDir := filepath.Join(fx.root, "witness")
	for _, d := range []string{cfgDir, repoDir, witnessDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfgBody := fmt.Sprintf(`repo = %q
operator = "alice"

[store]
backend = "postgres"
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
authority_witness_dir = %q
`, repoDir, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir, fx.flags.backupDir,
		fx.flags.socketDir, fx.flags.database, fx.flags.port, witnessDir)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv(storeBackendEnv, "")
	t.Setenv(storeBundleEnv, "")
	prevSameDevice := authorityWitnessAllowSameDevice
	authorityWitnessAllowSameDevice = true
	t.Cleanup(func() {
		authorityWitnessAllowSameDevice = prevSameDevice
		closeRuntimeStores()
	})
	closeRuntimeStores()

	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok {
		t.Fatalf("openRuntimePG = (%v, %v, %v), want active postgres runtime", rt, ok, err)
	}
	if _, err := rt.enrollAuthorityWitness(ctx, witnessDir, "alice"); err != nil {
		t.Fatalf("enrollAuthorityWitness: %v", err)
	}

	auth, perr := NewBeadsAuthority(Beads{}, rt.meta.InstallationID, waitauthority.EngineConfig{}, nil, nil)
	if perr != nil || auth == nil || auth.Engine() == nil || auth.Backend() == nil {
		t.Fatalf("NewBeadsAuthority under postgres = (%v, %v)", auth, perr)
	}

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	workerDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              fx.paths.SocketDir,
		Port:                   fx.paths.Port,
		Database:               fx.paths.Database,
		Role:                   postgres.RoleWorker,
		ExpectedInstallationID: initRes.InstallationID,
		ExpectedPGData:         fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open worker db: %v", err)
	}
	defer workerDB.Close()

	// Exercise all 5 active statuses: direct raw SQL close by qm_worker/qm_app
	// and unguarded task/bd-compat closes must fail closed; guarded close via
	// closeBead (qm_authority) succeeds and writes a close_proofs row.
	for i, st := range waitauthority.ActiveBeadStatuses {
		created, err := rt.tasks.Create(ctx, store.TaskCreateInput{
			Title:       fmt.Sprintf("close-guard-%d-%s", i, st),
			Description: "## Acceptance\n- guarded close verified\n",
			Priority:    2,
		})
		if err != nil {
			t.Fatalf("create task for %s: %v", st, err)
		}
		if st != waitauthority.BeadStatusOpen {
			targetStatus := string(st)
			if _, err := rt.tasks.Update(ctx, created.ID, store.TaskUpdateInput{Status: &targetStatus}); err != nil {
				t.Fatalf("set status %s on %s: %v", st, created.ID, err)
			}
		}

		// Raw SQL UPDATE as qm_worker must fail closed.
		if _, err := workerDB.Pool().Exec(ctx, `UPDATE qm_core.tasks SET status = 'closed', close_reason = 'bypass' WHERE id = $1`, created.ID); err == nil {
			t.Fatalf("status=%s: direct raw SQL close as qm_worker succeeded!", st)
		}
		// Raw SQL UPDATE as qm_app must also fail closed.
		if _, err := rt.appDB.Pool().Exec(ctx, `UPDATE qm_core.tasks SET status = 'closed', close_reason = 'bypass' WHERE id = $1`, created.ID); err == nil {
			t.Fatalf("status=%s: direct raw SQL close as qm_app succeeded!", st)
		}

		// TaskStore.Update to closed must fail with ErrCloseRequiresAuthority.
		closedStatus := store.StatusClosed
		if _, err := rt.tasks.Update(ctx, created.ID, store.TaskUpdateInput{Status: &closedStatus}); !errors.Is(err, store.ErrCloseRequiresAuthority) {
			t.Fatalf("status=%s: TaskStore.Update(closed) err = %v, want ErrCloseRequiresAuthority", st, err)
		}

		// Verify task is still at its original non-closed status.
		before, err := Beads{}.Show(created.ID)
		if err != nil || before.Status != string(st) {
			t.Fatalf("status=%s: task mutated after refused closes: %+v err=%v", st, before, err)
		}

		// Guarded operator close succeeds via qm_authority and records close_proofs.
		var out bytes.Buffer
		if err := closeBead(cfg, liveCloseEnv(cfg), created.ID, "verified "+string(st), "alice", &out); err != nil {
			t.Fatalf("status=%s: guarded closeBead(%s): %v", st, created.ID, err)
		}
		after, err := Beads{}.Show(created.ID)
		if err != nil || after.Status != StatusClosed {
			t.Fatalf("status=%s: task after guarded close = (%+v, %v), want closed", st, after, err)
		}
		proofs := strings.TrimSpace(fx.execSQL(t, fmt.Sprintf("SELECT count(*) FROM qm_auth.close_proofs WHERE task_id = '%s';", created.ID)))
		if !strings.Contains(proofs, "1") {
			t.Fatalf("status=%s: expected close_proofs row for %s, got %q", st, created.ID, proofs)
		}
	}
}
