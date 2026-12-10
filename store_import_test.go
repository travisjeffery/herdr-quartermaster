package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/importer"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/legacy"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func TestStoreImportCLIValidation(t *testing.T) {
	t.Run("help lists import and export-legacy", func(t *testing.T) {
		var out bytes.Buffer
		if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"help"}); err != nil {
			t.Fatalf("store help: %v", err)
		}
		text := out.String()
		for _, want := range []string{"quartermaster store import", "quartermaster store export-legacy"} {
			if !strings.Contains(text, want) {
				t.Errorf("store help missing %q", want)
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

	t.Run("export-legacy requires --out and rejects --all with --since", func(t *testing.T) {
		if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
			[]string{"export-legacy"}); err == nil || !strings.Contains(err.Error(), "--out") {
			t.Fatalf("expected --out required error, got %v", err)
		}
		if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
			[]string{"export-legacy", "--out", t.TempDir(), "--all", "--since", "2026-01-01T00:00:00Z"}); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("expected mutually exclusive error, got %v", err)
		}
	})
}

func TestStoreImportDoltServerReaderMock(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-time.Hour)
	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID:    "qm-mock-dolt",
		HistoryLineage:    "lin-mock-dolt",
		Epoch:             1,
		Mode:              waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:        1,
		FenceTerm:         2,
		CommitPos:         1,
		Barrier:           waitauthority.BarrierActive,
		ContinuityProved:  true,
		LastTimeHighWater: now,
	})
	snap.Beads["demo-1"] = &waitauthority.BeadRecord{
		BeadID:      "demo-1",
		Kind:        waitauthority.BeadKindTask,
		Incarnation: 1,
		Status:      waitauthority.BeadStatusOpen,
	}
	snapRaw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	root := waitauthority.ComputeStateRoot(snap)

	f := func(s string) mysqlField { return mysqlField{valid: true, val: s} }
	nullF := mysqlField{}

	var workMu sync.Mutex
	workingHash := "work111initial"

	srv := startFakeMySQLServer(t, "mysql_native_password", "", true, func(q string) ([]string, [][]mysqlField, string) {
		switch {
		case strings.Contains(q, "dolt_hashof"):
			return []string{"h"}, [][]mysqlField{{f("abc123head")}}, ""
		case strings.Contains(q, "SHOW VARIABLES") && strings.Contains(q, "_working"):
			workMu.Lock()
			wh := workingHash
			workMu.Unlock()
			return []string{"Variable_name", "Value"}, [][]mysqlField{{f("demo_working"), f(wh)}}, ""
		case strings.HasPrefix(q, "SHOW COLUMNS FROM issues"):
			cols := []string{"id", "title", "notes", "description", "design", "acceptance_criteria",
				"created_at", "status", "priority", "issue_type", "assignee", "updated_at",
				"closed_at", "close_reason", "defer_until", "pinned", "ephemeral", "is_template"}
			rows := make([][]mysqlField, len(cols))
			for i, c := range cols {
				rows[i] = []mysqlField{f(c)}
			}
			return []string{"Field"}, rows, ""
		case strings.Contains(q, "FROM issues ORDER BY id"):
			return []string{"id", "title", "notes", "description", "design", "acceptance_criteria",
					"created_at", "status", "priority", "issue_type", "assignee", "updated_at",
					"closed_at", "close_reason", "defer_until", "pinned", "ephemeral", "is_template"},
				[][]mysqlField{
					{
						f("demo-1"), f("First"), f("note-a\nnote-b"), f("desc"), f("design-1"), f("acc-1"),
						f(t0.Format("2006-01-02 15:04:05")), f("open"), f("1"), f("task"), f("alice"),
						f(now.Format("2006-01-02 15:04:05")), nullF, f(""), nullF, f("0"), f("0"), f("0"),
					},
					{
						f("demo-2"), f("Closed"), f(""), f(""), f(""), f(""),
						f(t0.Format("2006-01-02 15:04:05")), f("closed"), f("2"), f("bug"), f(""),
						f(now.Format("2006-01-02 15:04:05")), f(now.Format("2006-01-02 15:04:05")), f("done"),
						nullF, f("0"), f("0"), f("0"),
					},
				}, ""
		case strings.Contains(q, "FROM labels"):
			return []string{"issue_id", "label"}, [][]mysqlField{{f("demo-1"), f("repo:core")}}, ""
		case strings.Contains(q, "FROM dependencies"):
			return []string{"issue_id", "type", "d1", "d2", "d3"}, [][]mysqlField{
				{f("demo-1"), f("blocks"), f("demo-2"), f(""), f("")},
				{f("demo-1"), f("related"), f(""), f(""), f("external:org/repo#9")},
			}, ""
		case strings.Contains(q, "FROM ready_issues"):
			return []string{"id"}, [][]mysqlField{{f("demo-1")}}, ""
		case strings.Contains(q, "FROM config"):
			return []string{"key", "value"}, [][]mysqlField{{f("kv.memory.prefs"), f("use postgres")}}, ""
		case strings.Contains(q, "SHOW TABLES LIKE 'wait_authority_state'"):
			return []string{"t"}, [][]mysqlField{{f("wait_authority_state")}}, ""
		case strings.Contains(q, "FROM wait_authority_state"):
			return []string{"installation_id", "state_json"}, [][]mysqlField{{f("qm-mock-dolt"), f(string(snapRaw))}}, ""
		case strings.Contains(q, "SHOW TABLES LIKE 'wait_authority_commits'"):
			return []string{"t"}, [][]mysqlField{{f("wait_authority_commits")}}, ""
		case strings.Contains(q, "FROM wait_authority_commits"):
			return []string{"installation_id", "commit_pos", "fence_term", "state_root", "committed_at"}, [][]mysqlField{
				{f("qm-mock-dolt"), f("0"), f("1"), f("sha256:gen"), f(t0.Format(time.RFC3339))},
				{f("qm-mock-dolt"), f("1"), f("2"), f(root), f(now.Format(time.RFC3339))},
			}, ""
		default:
			return nil, nil, "unexpected query: " + q
		}
	})

	beadsDir := t.TempDir()
	metaJSON := `{"backend":"dolt","dolt_mode":"server","dolt_database":"demo","dolt_server_host":"127.0.0.1","dolt_server_port":` + strconv.Itoa(srv.port()) + `,"dolt_server_user":"root"}`
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(metaJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	r := buildLegacyBeadsReader(ctx, beadsDir, false)
	fp, err := r.Fingerprint(ctx)
	if err != nil {
		t.Fatalf("Fingerprint: %v", err)
	}
	if fp.DoltHead != "abc123head" || fp.DoltWorking != "work111initial" || fp.Digest == "" {
		t.Fatalf("unexpected fingerprint: %+v", fp)
	}
	// Mutating only the working-set hash (without changing dolt_hashof('HEAD'))
	// must change Fingerprint().Digest so uncommitted SQL writes trigger ErrSourceMutated.
	workMu.Lock()
	workingHash = "work222uncommitted"
	workMu.Unlock()
	fp2, err := r.Fingerprint(ctx)
	if err != nil {
		t.Fatalf("Fingerprint after working-set change: %v", err)
	}
	if fp2.DoltHead != fp.DoltHead || fp2.DoltWorking != "work222uncommitted" || fp2.Digest == fp.Digest {
		t.Fatalf("working-set mutation with unchanged HEAD did not alter fingerprint: before=%+v after=%+v", fp, fp2)
	}

	data, err := r.Read(ctx)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if data.BackendMode != "dolt-server" || len(data.Tasks) != 2 || !slices.Equal(data.ReadyIDs, []string{"demo-1"}) {
		t.Fatalf("unexpected Dolt server data: mode=%q tasks=%d ready=%v", data.BackendMode, len(data.Tasks), data.ReadyIDs)
	}
	if data.Tasks[0].Design != "design-1" || data.Tasks[0].AcceptanceCriteria != "acc-1" || len(data.Tasks[0].Dependencies) != 2 {
		t.Fatalf("unexpected task[0]: %+v", data.Tasks[0])
	}
	if len(data.Memories) != 1 || data.Memories[0].Key != "prefs" || data.Memories[0].Value != "use postgres" {
		t.Fatalf("unexpected memories: %+v", data.Memories)
	}
	if data.Authority == nil || data.Authority.Snapshot == nil || len(data.Authority.Commits) != 2 {
		t.Fatalf("unexpected authority data: %+v", data.Authority)
	}
	if got := waitauthority.ComputeStateRoot(data.Authority.Snapshot); got != root {
		t.Fatalf("authority snapshot root = %s, want %s", got, root)
	}
}

func TestStoreImportAndExportLegacyEndToEndCLI(t *testing.T) {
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

	// 4. Write a post-cutover task, note, and memory, then run `store export-legacy --out <dir> --json`.
	time.Sleep(10 * time.Millisecond)
	appDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              fx.paths.SocketDir,
		Port:                   fx.paths.Port,
		Database:               fx.paths.Database,
		Role:                   postgres.RoleApp,
		ExpectedInstallationID: initRes.InstallationID,
		ExpectedPGData:         fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open qm_app: %v", err)
	}
	defer appDB.Close()

	ts, err := postgres.NewTaskStore(appDB, postgres.TaskStoreOptions{Actor: "cli-test"})
	if err != nil {
		t.Fatal(err)
	}
	postTask, err := ts.Create(ctx, store.TaskCreateInput{Title: "Post-cutover CLI task", Priority: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.AddNote(ctx, postTask.ID, "cli-test", "post-cutover note"); err != nil {
		t.Fatal(err)
	}
	if err := ts.RememberMemory(ctx, "post.cli", "exported cleanly", "cli-test"); err != nil {
		t.Fatal(err)
	}

	exportDir := filepath.Join(t.TempDir(), "legacy-export")
	var expBuf bytes.Buffer
	expArgs := append([]string{"export-legacy", "--out", exportDir, "--json"}, commonArgs...)
	if err := storeCmd(storeOpsEnv{Stdout: &expBuf, Stderr: &bytes.Buffer{}}, expArgs); err != nil {
		t.Fatalf("store export-legacy failed: %v\nout: %s", err, expBuf.String())
	}
	var expRep importer.ExportReport
	if err := json.Unmarshal(expBuf.Bytes(), &expRep); err != nil {
		t.Fatalf("parse export-legacy JSON: %v", err)
	}
	if !expRep.OK || expRep.SinceSource != "latest_import_run" || expRep.TaskCount != 1 || expRep.NoteCount != 1 || expRep.MemoryCount != 1 {
		t.Fatalf("unexpected export-legacy report: %+v", expRep)
	}
	for _, name := range []string{"tasks.jsonl", "notes.jsonl", "memories.jsonl", "replay.sh", "manifest.json"} {
		if _, err := os.Stat(filepath.Join(exportDir, name)); err != nil {
			t.Errorf("missing export file %s: %v", name, err)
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
	root, err := mkShortTempDir("qmf", storeDefaultPort)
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
	if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
		append([]string{"export-legacy", "--out", filepath.Join(t.TempDir(), "forbid")}, foreignArgs...)); !errors.Is(err, postgres.ErrForeignInstance) {
		t.Fatalf("store export-legacy on unmarked foreign cluster err = %v, want ErrForeignInstance", err)
	}
}

func TestStoreImportDoltServerReaderPropagatesAllQueryErrors(t *testing.T) {
	f := func(s string) mysqlField { return mysqlField{valid: true, val: s} }
	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID: "qm-err-test",
		HistoryLineage: "lin-err-test",
		Epoch:          1,
		Mode:           waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:     1,
		FenceTerm:      1,
		CommitPos:      0,
		Barrier:        waitauthority.BarrierActive,
	})
	snapRaw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}

	failCases := []struct {
		name     string
		match    string
		callFP   bool
		wantPart string
	}{
		{name: "working_set_fingerprint", match: "SHOW VARIABLES", callFP: true, wantPart: "working-set"},
		{name: "show_columns", match: "SHOW COLUMNS FROM issues", wantPart: "issues columns"},
		{name: "labels", match: "FROM labels", wantPart: "labels"},
		{name: "dependencies", match: "FROM dependencies", wantPart: "dependencies"},
		{name: "ready_issues", match: "FROM ready_issues", wantPart: "ready_issues"},
		{name: "memories_config", match: "FROM config", wantPart: "memories"},
		{name: "wait_authority_state_show", match: "SHOW TABLES LIKE 'wait_authority_state'", wantPart: "wait_authority_state"},
		{name: "wait_authority_commits_show", match: "SHOW TABLES LIKE 'wait_authority_commits'", wantPart: "wait_authority_commits"},
	}

	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := startFakeMySQLServer(t, "mysql_native_password", "", true, func(q string) ([]string, [][]mysqlField, string) {
				if strings.Contains(q, tc.match) {
					return nil, nil, "injected SQL failure for " + tc.name
				}
				switch {
				case strings.Contains(q, "dolt_hashof"):
					return []string{"h"}, [][]mysqlField{{f("head123")}}, ""
				case strings.Contains(q, "SHOW VARIABLES"):
					return []string{"Variable_name", "Value"}, [][]mysqlField{{f("demo_working"), f("work123")}}, ""
				case strings.HasPrefix(q, "SHOW COLUMNS FROM issues"):
					return []string{"Field"}, [][]mysqlField{{f("id")}}, ""
				case strings.Contains(q, "FROM issues ORDER BY id"):
					return []string{"id", "title", "notes", "description", "design", "acceptance_criteria",
						"created_at", "status", "priority", "issue_type", "assignee", "updated_at",
						"closed_at", "close_reason", "defer_until", "pinned", "ephemeral", "is_template"}, nil, ""
				case strings.Contains(q, "FROM labels"):
					return []string{"issue_id", "label"}, nil, ""
				case strings.Contains(q, "FROM dependencies"):
					return []string{"issue_id", "type", "d1", "d2", "d3"}, nil, ""
				case strings.Contains(q, "FROM ready_issues"):
					return []string{"id"}, nil, ""
				case strings.Contains(q, "FROM config"):
					return []string{"key", "value"}, nil, ""
				case strings.Contains(q, "SHOW TABLES LIKE 'wait_authority_state'"):
					return []string{"t"}, [][]mysqlField{{f("wait_authority_state")}}, ""
				case strings.Contains(q, "FROM wait_authority_state"):
					return []string{"installation_id", "state_json"}, [][]mysqlField{{f("qm-err-test"), f(string(snapRaw))}}, ""
				case strings.Contains(q, "SHOW TABLES LIKE 'wait_authority_commits'"):
					return []string{"t"}, nil, ""
				default:
					return nil, nil, "unexpected query: " + q
				}
			})

			r := &doltServerBeadsReader{
				beadsDir: t.TempDir(),
				cfg: mysqlConnConfig{
					Host:     "127.0.0.1",
					Port:     srv.port(),
					User:     "root",
					Database: "demo",
				},
			}
			ctx := context.Background()
			var gotErr error
			if tc.callFP {
				_, gotErr = r.Fingerprint(ctx)
			} else {
				_, gotErr = r.Read(ctx)
			}
			if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantPart) {
				t.Fatalf("%s: err = %v, want error containing %q", tc.name, gotErr, tc.wantPart)
			}
		})
	}
}

func TestStoreImportCLIWithStoreInitAndWaitAuthorityVerifyOnly(t *testing.T) {
	// Exercise the real `store init` cluster lifecycle (random qm-<24hex> in
	// cluster.json + database comment) importing from a server-mode Dolt carrying
	// an independent wait_authority_state installation_id AND a legacy closed bead
	// lacking ClosedAt, then certifying with CLI `--verify-only` at a different
	// wall-clock time (e.Now == nil -> aligns planNow with store_import_runs.started_at).
	fx := newEphemeralStoreFixture(t)
	initRes, err := storeInit(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	importTime := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour)
	t0 := importTime.Add(-30 * time.Minute)
	const (
		legacyAuthID      = "qm-legacy-witness-42"
		legacyAuthLineage = "lin-legacy-witness-42"
	)
	if legacyAuthID == initRes.InstallationID {
		t.Fatal("test invariant: legacy authority installation_id must differ from store init cluster ID")
	}

	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID:    legacyAuthID,
		HistoryLineage:    legacyAuthLineage,
		Epoch:             2,
		Mode:              waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:        1,
		FenceTerm:         5,
		CommitPos:         1,
		Barrier:           waitauthority.BarrierActive,
		ContinuityProved:  true,
		LastTimeHighWater: t0,
	})
	snap.Beads["auth-open"] = &waitauthority.BeadRecord{
		BeadID:      "auth-open",
		Kind:        waitauthority.BeadKindTask,
		Incarnation: 1,
		Status:      waitauthority.BeadStatusOpen,
	}
	// Legacy closed bead missing ClosedAt and CloseProof: NormalizeLegacyClosedForImport
	// stamps ClosedAt = planNow, so CLI --verify-only MUST align planNow to
	// store_import_runs.started_at rather than the current wall clock.
	snap.Beads["auth-closed-no-ts"] = &waitauthority.BeadRecord{
		BeadID:      "auth-closed-no-ts",
		Kind:        waitauthority.BeadKindTask,
		Incarnation: 1,
		Status:      waitauthority.BeadStatusClosed,
	}
	snapRaw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	preNormRoot := waitauthority.ComputeStateRoot(snap)

	f := func(s string) mysqlField { return mysqlField{valid: true, val: s} }
	nullF := mysqlField{}

	srv := startFakeMySQLServer(t, "mysql_native_password", "", true, func(q string) ([]string, [][]mysqlField, string) {
		switch {
		case strings.Contains(q, "dolt_hashof"):
			return []string{"h"}, [][]mysqlField{{f("head-auth-cli-1")}}, ""
		case strings.Contains(q, "SHOW VARIABLES") && strings.Contains(q, "_working"):
			return []string{"Variable_name", "Value"}, [][]mysqlField{{f("demo_working"), f("work-auth-cli-1")}}, ""
		case strings.HasPrefix(q, "SHOW COLUMNS FROM issues"):
			cols := []string{"id", "title", "notes", "description", "design", "acceptance_criteria",
				"created_at", "status", "priority", "issue_type", "assignee", "updated_at",
				"closed_at", "close_reason", "defer_until", "pinned", "ephemeral", "is_template"}
			rows := make([][]mysqlField, len(cols))
			for i, c := range cols {
				rows[i] = []mysqlField{f(c)}
			}
			return []string{"Field"}, rows, ""
		case strings.Contains(q, "FROM issues ORDER BY id"):
			return []string{"id", "title", "notes", "description", "design", "acceptance_criteria",
					"created_at", "status", "priority", "issue_type", "assignee", "updated_at",
					"closed_at", "close_reason", "defer_until", "pinned", "ephemeral", "is_template"},
				[][]mysqlField{
					{
						f("auth-open"), f("Open auth task"), f(""), f(""), f(""), f(""),
						f(t0.Format("2006-01-02 15:04:05")), f("open"), f("1"), f("task"), f(""),
						f(t0.Format("2006-01-02 15:04:05")), nullF, f(""), nullF, f("0"), f("0"), f("0"),
					},
					{
						f("auth-closed-no-ts"), f("Legacy closed missing ClosedAt"), f(""), f(""), f(""), f(""),
						f(t0.Format("2006-01-02 15:04:05")), f("closed"), f("2"), f("task"), f(""),
						f(t0.Format("2006-01-02 15:04:05")), nullF, f("legacy done"), nullF, f("0"), f("0"), f("0"),
					},
				}, ""
		case strings.Contains(q, "FROM labels"):
			return []string{"issue_id", "label"}, nil, ""
		case strings.Contains(q, "FROM dependencies"):
			return []string{"issue_id", "type", "d1", "d2", "d3"}, nil, ""
		case strings.Contains(q, "FROM ready_issues"):
			return []string{"id"}, [][]mysqlField{{f("auth-open")}}, ""
		case strings.Contains(q, "FROM config"):
			return []string{"key", "value"}, [][]mysqlField{{f("kv.memory.auth"), f("preserved")}}, ""
		case strings.Contains(q, "SHOW TABLES LIKE 'wait_authority_state'"):
			return []string{"t"}, [][]mysqlField{{f("wait_authority_state")}}, ""
		case strings.Contains(q, "FROM wait_authority_state"):
			return []string{"installation_id", "state_json"}, [][]mysqlField{{f(legacyAuthID), f(string(snapRaw))}}, ""
		case strings.Contains(q, "SHOW TABLES LIKE 'wait_authority_commits'"):
			return []string{"t"}, [][]mysqlField{{f("wait_authority_commits")}}, ""
		case strings.Contains(q, "FROM wait_authority_commits"):
			return []string{"installation_id", "commit_pos", "fence_term", "state_root", "committed_at"}, [][]mysqlField{
				{f(legacyAuthID), f("0"), f("1"), f("sha256:gen"), f(t0.Add(-time.Hour).Format(time.RFC3339))},
				{f(legacyAuthID), f("1"), f("5"), f(preNormRoot), f(t0.Format(time.RFC3339))},
			}, ""
		default:
			return nil, nil, "unexpected query: " + q
		}
	})

	beadsDir := t.TempDir()
	stateDir := t.TempDir()
	metaJSON := `{"backend":"dolt","dolt_mode":"server","dolt_database":"demo","dolt_server_host":"127.0.0.1","dolt_server_port":` + strconv.Itoa(srv.port()) + `,"dolt_server_user":"root"}`
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(metaJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	commonArgs := []string{
		"--data-dir", fx.flags.dataDir,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}

	// 1. CLI `store import --dry-run --json` with NO --installation-id flag must succeed
	// even though cluster.json has storeInit's random ID and Dolt has legacyAuthID.
	var dryBuf bytes.Buffer
	if err := storeCmd(storeOpsEnv{Stdout: &dryBuf, Stderr: &bytes.Buffer{}, Now: func() time.Time { return importTime }},
		append([]string{"import", "--dry-run", "--from-beads", beadsDir, "--from-state", stateDir, "--from-snapshot", "--json"}, commonArgs...)); err != nil {
		t.Fatalf("store import --dry-run failed: %v\nout: %s", err, dryBuf.String())
	}
	var dryRep importer.ImportReport
	if err := json.Unmarshal(dryBuf.Bytes(), &dryRep); err != nil {
		t.Fatalf("parse dry-run JSON: %v", err)
	}
	if !dryRep.OK || !dryRep.Verified || dryRep.Committed || !dryRep.StateRootParity || dryRep.InstallationID != initRes.InstallationID {
		t.Fatalf("unexpected dry-run report: %+v", dryRep)
	}

	// 2. Live CLI `store import --json` at importTime (2 hours ago).
	var impBuf bytes.Buffer
	if err := storeCmd(storeOpsEnv{Stdout: &impBuf, Stderr: &bytes.Buffer{}, Now: func() time.Time { return importTime }},
		append([]string{"import", "--from-beads", beadsDir, "--from-state", stateDir, "--from-snapshot", "--json"}, commonArgs...)); err != nil {
		t.Fatalf("store import failed: %v\nout: %s", err, impBuf.String())
	}
	var impRep importer.ImportReport
	if err := json.Unmarshal(impBuf.Bytes(), &impRep); err != nil {
		t.Fatalf("parse import JSON: %v", err)
	}
	if !impRep.OK || !impRep.Verified || !impRep.Committed || !impRep.StateRootParity || impRep.InstallationID != initRes.InstallationID {
		t.Fatalf("unexpected import report: %+v", impRep)
	}
	if !slices.Equal(impRep.NormalizedLegacyClosed, []string{"auth-closed-no-ts"}) {
		t.Fatalf("NormalizedLegacyClosed = %v, want [auth-closed-no-ts]", impRep.NormalizedLegacyClosed)
	}

	// Confirm cluster store_identity kept initRes.InstallationID while qm_auth.installations
	// preserved legacyAuthID verbatim.
	idCheck := strings.TrimSpace(fx.execSQL(t, "SELECT installation_id FROM qm_core.store_identity WHERE id = 1;"))
	if !strings.Contains(idCheck, initRes.InstallationID) {
		t.Fatalf("qm_core.store_identity = %q, want %q", idCheck, initRes.InstallationID)
	}
	authCheck := strings.TrimSpace(fx.execSQL(t, "SELECT installation_id FROM qm_auth.installations;"))
	if !strings.Contains(authCheck, legacyAuthID) {
		t.Fatalf("qm_auth.installations = %q, want %q", authCheck, legacyAuthID)
	}

	// 3. CLI `store import --verify-only --json` through the real production
	// liveStoreOpsEnv (where Now: time.Now is ~2 hours AFTER importTime). Must
	// align planNow to store_import_runs.started_at and pass 3-tier parity
	// including ComputeStateRoot and memory CreatedAt!
	var verBuf bytes.Buffer
	liveEnv := liveStoreOpsEnv(commandEnv{Stdout: &verBuf, Stderr: &bytes.Buffer{}})
	if err := storeCmd(liveEnv,
		append([]string{"import", "--verify-only", "--from-beads", beadsDir, "--from-state", stateDir, "--json"}, commonArgs...)); err != nil {
		t.Fatalf("store import --verify-only (liveStoreOpsEnv wall clock) failed: %v\nout: %s", err, verBuf.String())
	}
	var verRep importer.ImportReport
	if err := json.Unmarshal(verBuf.Bytes(), &verRep); err != nil {
		t.Fatalf("parse verify-only JSON: %v", err)
	}
	if !verRep.OK || !verRep.Verified || verRep.Committed || !verRep.StateRootParity || verRep.StateRootTarget != impRep.StateRootTarget {
		t.Fatalf("unexpected verify-only report: %+v (import root=%s)", verRep, impRep.StateRootTarget)
	}
}
