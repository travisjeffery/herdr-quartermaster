package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/importer"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/legacy"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func TestStoreImportCLIValidation(t *testing.T) {
	t.Run("help lists import and omits retired commands", func(t *testing.T) {
		var out bytes.Buffer
		if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"help"}); err != nil {
			t.Fatalf("store help: %v", err)
		}
		text := out.String()
		if !strings.Contains(text, "quartermaster store import") {
			t.Errorf("store help missing %q", "quartermaster store import")
		}
		for _, retired := range []string{"quartermaster store export-legacy", "quartermaster store rollback-check"} {
			if strings.Contains(text, retired) {
				t.Errorf("store help still lists retired command %q", retired)
			}
		}
	})

	t.Run("import rejects --dry-run with --verify-only", func(t *testing.T) {
		err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
			[]string{"import", "--dry-run", "--verify-only"})
		if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("expected mutually exclusive error, got %v", err)
		}
	})

	t.Run("retired export-legacy and rollback-check fail closed", func(t *testing.T) {
		for _, sub := range []string{"export-legacy", "rollback-check"} {
			err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{sub})
			if !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "retired") {
				t.Fatalf("store %s err = %v, want retired ErrInvalidInput", sub, err)
			}
		}
	})
}

func TestStoreImportEndToEndCLI(t *testing.T) {
	// One shared ephemeral dedicated Postgres cluster initialized via real `storeInit` + `startPG`.
	fx := newEphemeralStoreFixture(t)
	env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(env, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	// Build an isolated legacy snapshot directory (beadsDir + stateDir) and stub `bd`
	// so the CLI exercises `BDBeadsReader` (`bd --readonly`) end-to-end without
	// touching any live host .beads/ or state directory.
	snapRoot := t.TempDir()
	beadsDir := filepath.Join(snapRoot, "beads")
	stateDir := filepath.Join(snapRoot, "state")
	binDir := filepath.Join(snapRoot, "bin")
	for _, d := range []string{beadsDir, stateDir, binDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "last-touched"), []byte("1730000001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"embedded"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-30 * time.Minute)
	tasksJSON, err := json.Marshal([]store.Task{
		{
			ID: "cli-1", Title: "Ready CLI task", Notes: "n1\nn2",
			Status: store.StatusOpen, Priority: 1, Type: "task", Labels: []string{"repo:cli"},
			CreatedAt: t0, UpdatedAt: t0,
		},
		{
			ID: "cli-2", Title: "Closed legacy CLI task", Status: store.StatusClosed,
			Priority: 2, Type: "bug", CloseReason: "shipped", CreatedAt: t0, UpdatedAt: t0,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	readyJSON, err := json.Marshal([]store.Task{
		{ID: "cli-1", Title: "Ready CLI task", Status: store.StatusOpen, Priority: 1, CreatedAt: t0, UpdatedAt: t0},
	})
	if err != nil {
		t.Fatal(err)
	}
	memJSON := `[{"key":"cli.mem","value":"hello"}]`

	if err := os.WriteFile(filepath.Join(snapRoot, "tasks.json"), tasksJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapRoot, "ready.json"), readyJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapRoot, "memories.json"), []byte(memJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Fake `bd` enforcing --readonly and returning the fixture JSONs.
	bdStub := "#!/usr/bin/env bash\n" +
		"set -euo pipefail\n" +
		"if [[ \"${1:-}\" != \"--readonly\" ]]; then echo \"expected --readonly\" >&2; exit 2; fi\n" +
		"shift\n" +
		"case \"${1:-}\" in\n" +
		"  list) cat " + strconv.Quote(filepath.Join(snapRoot, "tasks.json")) + " ;;\n" +
		"  ready) cat " + strconv.Quote(filepath.Join(snapRoot, "ready.json")) + " ;;\n" +
		"  memories) cat " + strconv.Quote(filepath.Join(snapRoot, "memories.json")) + " ;;\n" +
		"  *) echo \"unexpected bd subcommand: $*\" >&2; exit 2 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(bdStub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Populate legacy stateDir with events, autonomy (global "" scope), friction, and D9 tap/secret.
	ctx := context.Background()
	leg, err := legacy.Open(legacy.Config{StateDir: stateDir, Now: func() time.Time { return t0 }})
	if err != nil {
		t.Fatalf("legacy.Open: %v", err)
	}
	if _, err := leg.Events().Append(ctx, store.ProtocolEvent{
		Kind: store.EventKindRunCreated, Audience: []string{"desk"}, Subject: store.EventSubject{Bead: "cli-1"}, Text: "cli evt",
	}); err != nil {
		t.Fatal(err)
	}
	lv := 4
	if err := leg.Ops().SaveAutonomy(ctx, store.AutonomyState{
		Level:  &lv,
		Leases: map[string]store.AutonomyLease{"": {Level: 5, Until: now.Add(time.Hour)}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "tap"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "tap", "secret"), []byte("cli-tap-secret-stays-local"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = leg.Close()

	commonArgs := []string{
		"--data-dir", fx.flags.dataDir,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}

	// 1. CLI `store import --dry-run --json` on freshly `store init`'d (unmigrated) cluster.
	var dryBuf bytes.Buffer
	dryArgs := append([]string{"import", "--dry-run", "--from-beads", beadsDir, "--from-state", stateDir, "--from-snapshot", "--json"}, commonArgs...)
	if err := storeCmd(storeOpsEnv{Stdout: &dryBuf, Stderr: &bytes.Buffer{}}, dryArgs); err != nil {
		t.Fatalf("store import --dry-run failed: %v\nout: %s", err, dryBuf.String())
	}
	var dryRep importer.ImportReport
	if err := json.Unmarshal(dryBuf.Bytes(), &dryRep); err != nil {
		t.Fatalf("parse dry-run JSON: %v\nraw: %s", err, dryBuf.String())
	}
	if !dryRep.OK || !dryRep.Verified || dryRep.Committed || dryRep.Mode != "dry-run" || !dryRep.ReadyTasksParity || !dryRep.KeyHygiene.OK {
		t.Fatalf("unexpected dry-run report: %+v", dryRep)
	}
	if dryRep.InstallationID != initRes.InstallationID {
		t.Fatalf("dry-run installation_id = %q, want %q", dryRep.InstallationID, initRes.InstallationID)
	}
	// Confirm zero schema persisted after dry-run on freshly init'd DB.
	checkOut := strings.TrimSpace(fx.execSQL(t, "SELECT CASE WHEN to_regclass('qm_core.tasks') IS NULL THEN 'clean' ELSE 'leaked' END;"))
	if !strings.Contains(checkOut, "clean") {
		t.Fatalf("dry-run leaked schema into live DB: %s", checkOut)
	}

	// 2. CLI `store import --json` (auto-migrates + imports atomically + records store_import_runs).
	var impBuf bytes.Buffer
	impArgs := append([]string{"import", "--from-beads", beadsDir, "--from-state", stateDir, "--from-snapshot", "--json"}, commonArgs...)
	if err := storeCmd(storeOpsEnv{Stdout: &impBuf, Stderr: &bytes.Buffer{}}, impArgs); err != nil {
		t.Fatalf("store import failed: %v\nout: %s", err, impBuf.String())
	}
	var impRep importer.ImportReport
	if err := json.Unmarshal(impBuf.Bytes(), &impRep); err != nil {
		t.Fatalf("parse import JSON: %v", err)
	}
	if !impRep.OK || !impRep.Verified || !impRep.Committed || impRep.Mode != "import" || impRep.TableCounts["tasks"] != 2 {
		t.Fatalf("unexpected import report: %+v", impRep)
	}

	// 3. CLI `store import --verify-only --json`.
	var verBuf bytes.Buffer
	verArgs := append([]string{"import", "--verify-only", "--from-beads", beadsDir, "--from-state", stateDir, "--json"}, commonArgs...)
	if err := storeCmd(storeOpsEnv{Stdout: &verBuf, Stderr: &bytes.Buffer{}}, verArgs); err != nil {
		t.Fatalf("store import --verify-only failed: %v\nout: %s", err, verBuf.String())
	}
	var verRep importer.ImportReport
	if err := json.Unmarshal(verBuf.Bytes(), &verRep); err != nil {
		t.Fatalf("parse verify-only JSON: %v", err)
	}
	if !verRep.OK || !verRep.Verified || verRep.Committed || verRep.Mode != "verify-only" {
		t.Fatalf("unexpected verify-only report: %+v", verRep)
	}

	// 4. Retired `store export-legacy` and `store rollback-check` fail closed.
	for _, sub := range []string{"export-legacy", "rollback-check"} {
		if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, append([]string{sub}, commonArgs...)); !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "retired") {
			t.Fatalf("store %s err = %v, want retired ErrInvalidInput", sub, err)
		}
	}

	// 5. Mismatched cluster metadata or conflicting --installation-id must fail closed.
	wrongCfgDir := t.TempDir()
	wrongMeta := storeClusterMeta{
		Version:        1,
		InstallationID: "qm-other-installation",
		PGMajor:        fx.bins.Major,
		PGData:         fx.paths.PGData,
		Database:       fx.flags.database,
	}
	wrongMetaRaw, err := json.Marshal(wrongMeta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wrongCfgDir, "cluster.json"), wrongMetaRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	wrongMetaFlags := []string{
		"--data-dir", fx.flags.dataDir,
		"--config-dir", wrongCfgDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}
	if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
		append([]string{"import", "--dry-run", "--from-beads", beadsDir, "--from-state", stateDir, "--from-snapshot"}, wrongMetaFlags...)); !errors.Is(err, postgres.ErrForeignInstance) {
		t.Fatalf("store import with mismatched cluster.json installation_id err = %v, want ErrForeignInstance", err)
	}
	if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
		append([]string{"import", "--installation-id", "qm-wrong-id", "--from-beads", beadsDir, "--from-state", stateDir, "--from-snapshot"}, commonArgs...)); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("store import with conflicting --installation-id err = %v, want ErrConflict", err)
	}
}

func TestStoreImportRefusesUnmarkedForeignClusterBeforeMigrate(t *testing.T) {
	bins := requireLocalPostgres(t)
	root, err := trackedShortTempDir("qmf", storeDefaultPort)
	if err != nil {
		t.Fatalf("mkShortTempDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	pgData := filepath.Join(root, "pg")
	sockDir := filepath.Join(root, "s")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Initialize an ordinary fsync=on, data_checksums=on PostgreSQL cluster with
	// NO Quartermaster database ownership marker and NO qm_core.store_identity.
	if out, err := runPGCmd(ctx, nil, bins.InitDB, "-D", pgData, "--auth=peer", "--encoding=UTF8", "--data-checksums", "--no-instructions"); err != nil {
		t.Fatalf("initdb foreign cluster: %v\n%s", err, string(out))
	}
	logFile := filepath.Join(root, "pg.log")
	opts := "-c listen_addresses='' -c unix_socket_directories=" + pgConfQuote(sockDir) +
		" -c unix_socket_permissions=0700 -c port=5432 -c fsync=on -c synchronous_commit=on -c full_page_writes=on -c shared_buffers=32MB"
	if out, err := runPGCmd(ctx, nil, bins.PGCtl, "-D", pgData, "-l", logFile, "-w", "-t", "30", "-o", opts, "start"); err != nil {
		t.Fatalf("start foreign cluster: %v\n%s", err, string(out))
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer stopCancel()
		_, _ = runPGCmd(stopCtx, nil, bins.PGCtl, "-D", pgData, "-m", "fast", "-w", "-t", "30", "stop")
	})

	if _, stderr, err := runPGCmdSplit(ctx, nil, "CREATE DATABASE foreign_app;", bins.PSQL,
		"-h", sockDir, "-p", "5432", "-d", "postgres", "-X", "-v", "ON_ERROR_STOP=1"); err != nil {
		t.Fatalf("create foreign_app db: %v (%s)", err, strings.TrimSpace(stderr))
	}

	emptyCfgDir := t.TempDir()
	foreignArgs := []string{
		"--pgdata", pgData,
		"--config-dir", emptyCfgDir,
		"--backup-dir", t.TempDir(),
		"--socket-dir", sockDir,
		"--database", "foreign_app",
		"--port", "5432",
	}
	stateDir := t.TempDir()

	if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
		append([]string{"import", "--dry-run", "--from-state", stateDir, "--from-snapshot"}, foreignArgs...)); !errors.Is(err, postgres.ErrForeignInstance) {
		t.Fatalf("store import --dry-run on unmarked foreign cluster err = %v, want ErrForeignInstance", err)
	}
	if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
		append([]string{"import", "--from-state", stateDir, "--from-snapshot"}, foreignArgs...)); !errors.Is(err, postgres.ErrForeignInstance) {
		t.Fatalf("store import on unmarked foreign cluster err = %v, want ErrForeignInstance", err)
	}
	// Verify db.Migrate did NOT execute against the unmarked foreign database.
	stdout, stderr, err := runPGCmdSplit(ctx, nil,
		"SELECT CASE WHEN to_regclass('qm_core.tasks') IS NULL THEN 'clean' ELSE 'migrated' END;",
		bins.PSQL, "-h", sockDir, "-p", "5432", "-d", "foreign_app", "-X", "-v", "ON_ERROR_STOP=1")
	if err != nil {
		t.Fatalf("inspect foreign_app: %v (%s)", err, strings.TrimSpace(stderr))
	}
	if !strings.Contains(stdout, "clean") {
		t.Fatalf("store import leaked migrations into unmarked foreign cluster: %s", stdout)
	}
}
