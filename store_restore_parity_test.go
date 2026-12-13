package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func setupMigratedStoreForParityTest(t *testing.T) (*ephemeralPGFixture, string, int) {
	t.Helper()
	fx := newEphemeralStoreFixture(t)
	env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(env, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	u, err := user.Current()
	if err != nil {
		t.Fatalf("current user: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              fx.paths.SocketDir,
		Port:                   fx.paths.Port,
		Database:               fx.paths.Database,
		Role:                   u.Username,
		ExpectedInstallationID: initRes.InstallationID,
		ExpectedPGData:         fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	defer admin.Close()

	if _, err := admin.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := admin.EnsureIdentity(ctx, initRes.InstallationID, "lin-restore-parity"); err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}

	tx, err := admin.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `INSERT INTO qm_core.tasks (id, title, status) VALUES ('rp-00001', 'alpha task', 'open'), ('rp-00002', 'beta task', 'in_progress')`); err != nil {
		t.Fatalf("seed tasks: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO qm_core.task_notes (task_id, seq, body) VALUES ('rp-00001', 1, 'initial note')`); err != nil {
		t.Fatalf("seed notes: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO qm_core.memories (key, value) VALUES ('baseline', 'v1')`); err != nil {
		t.Fatalf("seed memory: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO qm_auth.installations (installation_id, history_lineage, epoch, mode, commit_pos, state_root) VALUES ($1, 'lin-restore-parity', 1, 'local_store', 1, 'root-1')`, initRes.InstallationID); err != nil {
		t.Fatalf("seed auth installation: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO qm_auth.commits (installation_id, commit_pos, fence_term, prev_state_root, new_state_root, operation, committed_at) VALUES ($1, 1, 1, '', 'root-1', 'seed', now())`, initRes.InstallationID); err != nil {
		t.Fatalf("seed auth commit: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}

	var tableCount int
	if err := admin.Pool().QueryRow(ctx, `
		SELECT count(*)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname IN ('qm_core', 'qm_auth')
		  AND c.relkind IN ('r', 'p')
		  AND NOT c.relispartition`).Scan(&tableCount); err != nil {
		t.Fatalf("count schema tables: %v", err)
	}
	return fx, initRes.InstallationID, tableCount
}

func mustSHA256FileHex(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func TestStoreBackupParityAndRestoreVerifyEndToEnd(t *testing.T) {
	fx, installID, wantTables := setupMigratedStoreForParityTest(t)

	// Run `store backup --tag pre-cutover --json` via CLI dispatch and verify
	// companion .sha256 and .parity.json files and full qm_core/qm_auth coverage.
	var bakBuf bytes.Buffer
	bakEnv := storeOpsEnv{Stdout: &bakBuf, Stderr: &bytes.Buffer{}}
	if err := storeCmd(bakEnv, []string{
		"backup", "--tag", "pre-cutover", "--no-health", "--json",
		"--data-dir", fx.flags.dataDir,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}); err != nil {
		t.Fatalf("store backup --json failed: %v\nout=%s", err, bakBuf.String())
	}
	var bakRes storeBackupResult
	if err := json.Unmarshal(bakBuf.Bytes(), &bakRes); err != nil {
		t.Fatalf("unmarshal backup json: %v\n%s", err, bakBuf.String())
	}
	if !bakRes.OK || bakRes.User != postgres.RoleBackup || bakRes.ParityTables != wantTables || bakRes.ParityRows <= 0 {
		t.Fatalf("unexpected backup result: %+v (want tables=%d)", bakRes, wantTables)
	}
	if err := checkStorePrivateFile(bakRes.ParityManifestFile, os.Getuid()); err != nil {
		t.Fatalf("parity manifest permissions: %v", err)
	}

	// Verify manifest contents bind exact archive identity and installation metadata.
	_, manifest, err := readAndVerifyBackupParityManifest(bakRes.Archive, bakRes.SHA256, fx.paths.Database)
	if err != nil {
		t.Fatalf("readAndVerifyBackupParityManifest: %v", err)
	}
	if manifest.InstallationID != installID || manifest.HistoryLineage != "lin-restore-parity" {
		t.Fatalf("manifest identity = %s/%s, want %s/lin-restore-parity", manifest.InstallationID, manifest.HistoryLineage, installID)
	}
	if manifest.Tables["qm_core.tasks"].Rows != 2 || manifest.Tables["qm_auth.commits"].Rows != 1 {
		t.Fatalf("unexpected manifest counts: tasks=%+v commits=%+v", manifest.Tables["qm_core.tasks"], manifest.Tables["qm_auth.commits"])
	}

	// Commit writes AFTER backup T (proving restore-verify verifies exact parity
	// against the backup-time snapshot T regardless of subsequent live writes).
	fx.execSQL(t, `
		INSERT INTO qm_core.tasks (id, title, status) VALUES ('rp-00003', 'post-backup task', 'open');
		UPDATE qm_core.tasks SET title = 'alpha mutated after backup' WHERE id = 'rp-00001';
		INSERT INTO qm_core.memories (key, value) VALUES ('post-backup', 'v2');
	`)

	var rvBuf bytes.Buffer
	rvEnv := storeOpsEnv{Stdout: &rvBuf, Stderr: &bytes.Buffer{}}
	if err := storeCmd(rvEnv, []string{
		"restore-verify", "--file", bakRes.Archive, "--no-health", "--json",
		"--data-dir", fx.flags.dataDir,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}); err != nil {
		t.Fatalf("store restore-verify --json failed: %v\nout=%s", err, rvBuf.String())
	}
	var rvRes storeRestoreVerifyResult
	if err := json.Unmarshal(rvBuf.Bytes(), &rvRes); err != nil {
		t.Fatalf("unmarshal restore-verify json: %v\n%s", err, rvBuf.String())
	}
	if !rvRes.OK || rvRes.ParityTablesChecked != wantTables || rvRes.ParityRowsChecked != bakRes.ParityRows || rvRes.ParityTablesSHA256 != bakRes.ParityTablesSHA256 {
		t.Fatalf("unexpected restore-verify result: %+v", rvRes)
	}
	if len(rvRes.ParityMismatches) != 0 {
		t.Fatalf("expected 0 parity mismatches, got %+v", rvRes.ParityMismatches)
	}
}

func TestStoreRestoreVerifyParityFailClosed(t *testing.T) {
	fx, _, _ := setupMigratedStoreForParityTest(t)
	env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}

	bak1, err := storeBackup(env, fx.flags, "snap1", "", false)
	if err != nil {
		t.Fatalf("backup snap1: %v", err)
	}

	// Mutate both row count (memories) and equal-count row content (tasks title
	// replaced in place) then take a second valid dump snap2.
	fx.execSQL(t, `
		UPDATE qm_core.tasks SET title = 'alpha replaced equal-count' WHERE id = 'rp-00001';
		INSERT INTO qm_core.memories (key, value) VALUES ('extra-key', 'extra-val');
	`)
	bak2, err := storeBackup(env, fx.flags, "snap2", "", false)
	if err != nil {
		t.Fatalf("backup snap2: %v", err)
	}

	copyArchive := func(t *testing.T, src storeBackupResult, name string) string {
		t.Helper()
		dst := filepath.Join(fx.paths.BackupDir, name)
		raw, err := os.ReadFile(src.Archive)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeStorePrivateFile(dst, raw); err != nil {
			t.Fatal(err)
		}
		if err := writeStorePrivateFile(dst+".sha256", []byte(fmt.Sprintf("%s  %s\n", src.SHA256, filepath.Base(dst)))); err != nil {
			t.Fatal(err)
		}
		return dst
	}

	t.Run("missing parity manifest fails closed", func(t *testing.T) {
		dst := copyArchive(t, bak1, "missing-parity.dump")
		t.Cleanup(func() {
			_ = os.Remove(dst)
			_ = os.Remove(dst + ".sha256")
		})
		res, verr := storeRestoreVerify(env, fx.flags, dst, true, true)
		if verr == nil || res.OK || !strings.Contains(verr.Error(), "missing backup row-parity manifest") {
			t.Fatalf("expected missing parity manifest error, got err=%v res=%+v", verr, res)
		}
		sh, _ := loadSourceHealth()
		if sh.Sources[SourcePGRestoreVerify].State != SourceStateDegraded {
			t.Fatalf("pg_restore_verify state = %q, want degraded", sh.Sources[SourcePGRestoreVerify].State)
		}
	})

	t.Run("symlink parity manifest fails closed", func(t *testing.T) {
		dst := copyArchive(t, bak1, "symlink-parity.dump")
		linkPath := backupParityManifestPath(dst)
		if err := os.Symlink(bak1.ParityManifestFile, linkPath); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Remove(dst)
			_ = os.Remove(dst + ".sha256")
			_ = os.Remove(linkPath)
		})
		if _, verr := storeRestoreVerify(env, fx.flags, dst, true, false); verr == nil || !strings.Contains(verr.Error(), "symlink") {
			t.Fatalf("expected symlink refusal, got %v", verr)
		}
	})

	t.Run("unknown json field in parity manifest fails closed", func(t *testing.T) {
		dst := copyArchive(t, bak1, "unknown-field.dump")
		t.Cleanup(func() {
			_ = os.Remove(dst)
			_ = os.Remove(dst + ".sha256")
			_ = os.Remove(backupParityManifestPath(dst))
		})
		raw, err := os.ReadFile(bak1.ParityManifestFile)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		m["archive_name"] = filepath.Base(dst)
		m["unexpected_extra"] = true
		encoded, _ := json.Marshal(m)
		if err := writeStorePrivateFile(backupParityManifestPath(dst), encoded); err != nil {
			t.Fatal(err)
		}
		if _, verr := storeRestoreVerify(env, fx.flags, dst, true, false); verr == nil || !strings.Contains(verr.Error(), "unknown field") {
			t.Fatalf("expected unknown field error, got %v", verr)
		}
	})

	t.Run("swapped dump fails closed on archive_sha256 binding", func(t *testing.T) {
		dst := copyArchive(t, bak2, "swapped-dump.dump")
		t.Cleanup(func() {
			_ = os.Remove(dst)
			_ = os.Remove(dst + ".sha256")
			_ = os.Remove(backupParityManifestPath(dst))
		})
		_, m1, err := readAndVerifyBackupParityManifest(bak1.Archive, bak1.SHA256, fx.paths.Database)
		if err != nil {
			t.Fatal(err)
		}
		m1.ArchiveName = filepath.Base(dst)
		if _, err := writeBackupParityManifest(dst, m1); err != nil {
			t.Fatal(err)
		}
		if _, verr := storeRestoreVerify(env, fx.flags, dst, true, false); verr == nil || !strings.Contains(verr.Error(), "archive_sha256") {
			t.Fatalf("expected archive_sha256 mismatch error, got %v", verr)
		}
	})

	t.Run("tampered dump with matching archive sha256 fails closed on row_parity", func(t *testing.T) {
		// Pair dump2 (with recomputed .sha256 and forged archive_sha256/size in
		// manifest) with dump1's table row counts & digests. SHA-256, manifest
		// validation, and pg_restore all succeed, and row_parity MUST fail closed
		// catching both the equal-count digest change (qm_core.tasks) and the
		// row-count change (qm_core.memories).
		dst := copyArchive(t, bak2, "tampered-rows.dump")
		t.Cleanup(func() {
			_ = os.Remove(dst)
			_ = os.Remove(dst + ".sha256")
			_ = os.Remove(backupParityManifestPath(dst))
		})
		_, m1, err := readAndVerifyBackupParityManifest(bak1.Archive, bak1.SHA256, fx.paths.Database)
		if err != nil {
			t.Fatal(err)
		}
		m1.ArchiveName = filepath.Base(dst)
		m1.ArchiveSHA256 = bak2.SHA256
		m1.ArchiveSizeBytes = bak2.SizeBytes
		if _, err := writeBackupParityManifest(dst, m1); err != nil {
			t.Fatal(err)
		}
		res, verr := storeRestoreVerify(env, fx.flags, dst, true, false)
		if verr == nil || res.OK {
			t.Fatalf("expected row_parity failure, got err=%v res=%+v", verr, res)
		}
		if !hasFailedCheck(res.Checks, "row_parity") {
			t.Fatalf("expected failed row_parity check, got %+v", res.Checks)
		}
		if !strings.Contains(verr.Error(), "qm_core.tasks") || !strings.Contains(verr.Error(), "qm_core.memories") {
			t.Fatalf("row_parity error %q did not report both qm_core.tasks and qm_core.memories", verr.Error())
		}
		if len(res.ParityMismatches) != 2 {
			t.Fatalf("expected 2 ParityMismatches, got %+v", res.ParityMismatches)
		}
	})

	t.Run("tampered table digest in manifest fails closed on self-hash and row_parity", func(t *testing.T) {
		dst := copyArchive(t, bak1, "tampered-manifest.dump")
		t.Cleanup(func() {
			_ = os.Remove(dst)
			_ = os.Remove(dst + ".sha256")
			_ = os.Remove(backupParityManifestPath(dst))
		})
		_, m1, err := readAndVerifyBackupParityManifest(bak1.Archive, bak1.SHA256, fx.paths.Database)
		if err != nil {
			t.Fatal(err)
		}
		m1.ArchiveName = filepath.Base(dst)
		m1.Tables["qm_core.tasks"] = postgres.TableDigest{Rows: 2, SHA256: strings.Repeat("e", 64)}
		// First without updating tables_sha256: caught immediately by manifest validation.
		if _, err := writeBackupParityManifest(dst, m1); err != nil {
			t.Fatal(err)
		}
		if _, verr := storeRestoreVerify(env, fx.flags, dst, true, false); verr == nil || !strings.Contains(verr.Error(), "tables_sha256") {
			t.Fatalf("expected tables_sha256 mismatch error, got %v", verr)
		}
		// Now recompute tables_sha256 too: caught by row_parity after pg_restore.
		m1.TablesSHA256 = postgres.ComputeBackupTablesSHA256(m1.Tables)
		if _, err := writeBackupParityManifest(dst, m1); err != nil {
			t.Fatal(err)
		}
		res, verr := storeRestoreVerify(env, fx.flags, dst, true, false)
		if verr == nil || res.OK || !hasFailedCheck(res.Checks, "row_parity") || !strings.Contains(verr.Error(), "qm_core.tasks") {
			t.Fatalf("expected row_parity failure on qm_core.tasks, got err=%v res=%+v", verr, res)
		}
	})
}

func TestStoreLiveRestoreProcedureEndToEnd(t *testing.T) {
	fx, installID, wantTables := setupMigratedStoreForParityTest(t)

	// Seed outside-PGDATA cryptographic keys and a configured witness dir to
	// prove `store restore` never modifies or overlaps them.
	tapSecretPath := filepath.Join(fx.stateDir, "tap", "secret")
	cursorKeyPath := filepath.Join(fx.stateDir, "events", "cursor.key")
	witnessDir := filepath.Join(fx.root, "wit")
	for _, d := range []string{filepath.Dir(tapSecretPath), filepath.Dir(cursorKeyPath), witnessDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeStorePrivateFile(tapSecretPath, []byte("tap-secret-outside-pgdata-0123456789")); err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(cursorKeyPath, []byte("cursor-key-outside-pgdata-0123456789")); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envNames(authorityWitnessDirSuffix)[0], witnessDir)

	tapBefore := mustSHA256FileHex(t, tapSecretPath)
	cursorBefore := mustSHA256FileHex(t, cursorKeyPath)
	pgConfBefore := mustSHA256FileHex(t, fx.paths.PostgreSQLConf())
	metaBefore := mustSHA256FileHex(t, fx.paths.ClusterMetaPath())

	env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	bak, err := storeBackup(env, fx.flags, "pre-cutover", "", false)
	if err != nil {
		t.Fatalf("storeBackup: %v", err)
	}
	if rv, rerr := storeRestoreVerify(env, fx.flags, bak.Archive, false, false); rerr != nil || !rv.OK {
		t.Fatalf("pre-flip storeRestoreVerify failed: err=%v res=%+v", rerr, rv)
	}

	// Mutate live DB after backup so we can prove restored PGDATA returns to exact backup state.
	fx.execSQL(t, `INSERT INTO qm_core.tasks (id, title, status) VALUES ('rp-after', 'post-backup write', 'open');`)

	// Fail-closed guards BEFORE stopping live PG:
	// 1. Missing --file is refused.
	if _, rerr := storeRestore(env, fx.flags, storeRestoreOptions{}); rerr == nil || !strings.Contains(rerr.Error(), "--file") {
		t.Fatalf("expected missing --file refusal, got %v", rerr)
	}
	// 2. Existing PGDATA is refused.
	if _, rerr := storeRestore(env, fx.flags, storeRestoreOptions{File: bak.Archive}); rerr == nil || !strings.Contains(rerr.Error(), "already exists") {
		t.Fatalf("expected existing PGDATA refusal, got %v", rerr)
	}
	// 3. Destination overlapping outside-PGDATA protected dirs is refused.
	for name, badInto := range map[string]string{
		"config_dir":  filepath.Join(fx.paths.ConfigDir, "nested-pgdata"),
		"backup_dir":  filepath.Join(fx.paths.BackupDir, "nested-pgdata"),
		"state_dir":   filepath.Join(fx.stateDir, "nested-pgdata"),
		"witness_dir": filepath.Join(witnessDir, "nested-pgdata"),
	} {
		if _, rerr := storeRestore(env, fx.flags, storeRestoreOptions{File: bak.Archive, Into: badInto}); rerr == nil || !strings.Contains(rerr.Error(), "overlaps protected outside-PGDATA") {
			t.Fatalf("overlap %s (%s) must be refused, got %v", name, badInto, rerr)
		}
	}

	// 4. Moving PGDATA while postmaster is STILL running on target socket must
	// still fail closed via the quiescence check.
	movedWhileRunning := fx.paths.PGData + ".moved-live"
	if err := os.Rename(fx.paths.PGData, movedWhileRunning); err != nil {
		t.Fatal(err)
	}
	if _, rerr := storeRestore(env, fx.flags, storeRestoreOptions{File: bak.Archive}); rerr == nil || !strings.Contains(rerr.Error(), "still accepting connections") {
		// Put PGDATA back before failing so cleanup stops PG cleanly.
		_ = os.Rename(movedWhileRunning, fx.paths.PGData)
		t.Fatalf("expected live-postmaster quiescence refusal, got %v", rerr)
	}
	if err := os.Rename(movedWhileRunning, fx.paths.PGData); err != nil {
		t.Fatal(err)
	}

	// 5. Cross-installation archive mismatch in cluster.json is refused.
	origMeta, err := os.ReadFile(fx.paths.ClusterMetaPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(fx.paths.ClusterMetaPath(), []byte(`{"version":1,"installation_id":"qm-other-installation"}`+"\n")); err != nil {
		t.Fatal(err)
	}
	altInto := filepath.Join(fx.root, "other-pgdata")
	if _, rerr := storeRestore(env, fx.flags, storeRestoreOptions{File: bak.Archive, Into: altInto}); rerr == nil || !strings.Contains(rerr.Error(), "cross-installation") {
		_ = writeStorePrivateFile(fx.paths.ClusterMetaPath(), origMeta)
		t.Fatalf("expected cross-installation refusal, got %v", rerr)
	}
	if err := writeStorePrivateFile(fx.paths.ClusterMetaPath(), origMeta); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(altInto); !os.IsNotExist(err) {
		t.Fatalf("refused restore must leave %s absent", altInto)
	}

	// 6. Tampered dump / row-parity mismatch fails closed BEFORE publishing --into
	// and leaves zero staging directories behind.
	tamperedInto := filepath.Join(fx.root, "tampered-pgdata")
	tamperedArchive := filepath.Join(fx.paths.BackupDir, "tampered-live-restore.dump")
	rawBak, err := os.ReadFile(bak.Archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(tamperedArchive, rawBak); err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(tamperedArchive+".sha256", []byte(fmt.Sprintf("%s  %s\n", bak.SHA256, filepath.Base(tamperedArchive)))); err != nil {
		t.Fatal(err)
	}
	_, badManifest, err := readAndVerifyBackupParityManifest(bak.Archive, bak.SHA256, fx.paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	badManifest.ArchiveName = filepath.Base(tamperedArchive)
	badManifest.Tables["qm_core.tasks"] = postgres.TableDigest{Rows: 2, SHA256: strings.Repeat("d", 64)}
	badManifest.TablesSHA256 = postgres.ComputeBackupTablesSHA256(badManifest.Tables)
	if _, err := writeBackupParityManifest(tamperedArchive, badManifest); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Remove(tamperedArchive)
		_ = os.Remove(tamperedArchive + ".sha256")
		_ = os.Remove(backupParityManifestPath(tamperedArchive))
	})
	if res, rerr := storeRestore(env, fx.flags, storeRestoreOptions{File: tamperedArchive, Into: tamperedInto}); rerr == nil || res.OK || !hasFailedCheck(res.Checks, "row_parity") {
		t.Fatalf("expected row_parity failure in storeRestore, got err=%v res=%+v", rerr, res)
	}
	if _, err := os.Lstat(tamperedInto); !os.IsNotExist(err) {
		t.Fatalf("failed storeRestore must leave destination %s absent", tamperedInto)
	}
	if entries, err := os.ReadDir(filepath.Dir(tamperedInto)); err == nil {
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), ".tampered-pgdata-restore-") {
				t.Fatalf("failed storeRestore leaked staging dir %s", ent.Name())
			}
		}
	}

	// Now follow the live restore procedure: quiesce & stop PG, retire old PGDATA,
	// run `quartermaster store restore --file <archive> --json`, start restored PG,
	// and verify doctor, data parity, outside-PGDATA preservation, and writer fence.
	fx.stopPG()
	retiredPGData := fx.paths.PGData + ".retired"
	if err := os.Rename(fx.paths.PGData, retiredPGData); err != nil {
		t.Fatalf("retire old PGDATA: %v", err)
	}

	var outBuf bytes.Buffer
	cliEnv := storeOpsEnv{Stdout: &outBuf, Stderr: &bytes.Buffer{}}
	if err := storeCmd(cliEnv, []string{
		"restore", "--file", bak.Archive, "--json",
		"--data-dir", fx.flags.dataDir,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}); err != nil {
		t.Fatalf("store restore --json failed: %v\nout=%s", err, outBuf.String())
	}
	var restRes storeRestoreResult
	if err := json.Unmarshal(outBuf.Bytes(), &restRes); err != nil {
		t.Fatalf("unmarshal restore json: %v\n%s", err, outBuf.String())
	}
	if !restRes.OK || restRes.InstallationID != installID || restRes.ParityTablesChecked != wantTables || restRes.ParityRowsChecked != bak.ParityRows {
		t.Fatalf("unexpected restore result: %+v", restRes)
	}
	if restRes.RPOStatement == "" || len(restRes.NextSteps) == 0 {
		t.Fatalf("restore result missing RPO statement or next steps: %+v", restRes)
	}
	if err := checkStorePrivateDir(fx.paths.PGData, os.Getuid()); err != nil {
		t.Fatalf("restored PGDATA permissions: %v", err)
	}

	// Confirm outside-PGDATA keys and managed configs are byte-for-byte untouched.
	if got := mustSHA256FileHex(t, tapSecretPath); got != tapBefore {
		t.Fatalf("tap/secret modified during restore: got %s want %s", got, tapBefore)
	}
	if got := mustSHA256FileHex(t, cursorKeyPath); got != cursorBefore {
		t.Fatalf("events/cursor.key modified during restore: got %s want %s", got, cursorBefore)
	}
	if got := mustSHA256FileHex(t, fx.paths.PostgreSQLConf()); got != pgConfBefore {
		t.Fatalf("postgresql.conf modified during restore")
	}
	if got := mustSHA256FileHex(t, fx.paths.ClusterMetaPath()); got != metaBefore {
		t.Fatalf("cluster.json modified during restore")
	}

	// Start PostgreSQL on the restored PGDATA and verify doctor, restored rows,
	// and automatic writer fencing (new cluster incarnation).
	fx.startPG(t)
	docRep, err := storeDoctor(env, fx.flags, "", true)
	if err != nil || !docRep.OK {
		t.Fatalf("storeDoctor(--require-identity) on restored PGDATA failed: err=%v rep=%+v", err, docRep)
	}

	// Restored DB has exact snapshot state (2 tasks, no 'rp-after').
	gotTasks := strings.TrimSpace(fx.execSQL(t, `SELECT string_agg(id || ':' || title, ',' ORDER BY id) FROM qm_core.tasks;`))
	if !strings.Contains(gotTasks, "rp-00001:alpha task,rp-00002:beta task") || strings.Contains(gotTasks, "rp-after") {
		t.Fatalf("unexpected restored tasks: %q", gotTasks)
	}

	// Ordinary writer role (qm_app) MUST be automatically refused by the
	// incarnation gate because the freshly restored PGDATA changed system_identifier / anchor_oid.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if db, oerr := postgres.Open(ctx, postgres.Config{
		SocketDir:              fx.paths.SocketDir,
		Port:                   fx.paths.Port,
		Database:               fx.paths.Database,
		Role:                   postgres.RoleApp,
		ExpectedInstallationID: installID,
	}); oerr == nil {
		db.Close()
		t.Fatalf("expected writer role qm_app to be fenced on restored PGDATA incarnation")
	} else if !errors.Is(oerr, postgres.ErrRestoreBarrier) {
		t.Fatalf("expected ErrRestoreBarrier for qm_app on restored PGDATA, got %v", oerr)
	}

	// Verify `store reopen status` sees the changed incarnation (writers fenced),
	// and `store reopen fence` succeeds cleanly on the restored PGDATA
	// (confirming datconnlimit=-1 was preserved for the barrier state machine).
	var statusBuf bytes.Buffer
	statusEnv := storeOpsEnv{Stdout: &statusBuf, Stderr: &bytes.Buffer{}}
	if err := storeCmd(statusEnv, []string{
		"reopen", "status", "--json",
		"--data-dir", fx.flags.dataDir,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}); err != nil {
		t.Fatalf("store reopen status on restored PGDATA failed: %v\nout=%s", err, statusBuf.String())
	}
	var statusWrap struct {
		OK     bool                  `json:"ok"`
		Result postgres.ReopenStatus `json:"result"`
	}
	if err := json.Unmarshal(statusBuf.Bytes(), &statusWrap); err != nil {
		t.Fatalf("unmarshal reopen status: %v\n%s", err, statusBuf.String())
	}
	if !statusWrap.OK || statusWrap.Result.WritersAllowed || statusWrap.Result.IncarnationMatches {
		t.Fatalf("expected fenced changed-incarnation status on restored PGDATA, got %+v", statusWrap)
	}

	var fenceBuf bytes.Buffer
	fenceEnv := storeOpsEnv{Stdout: &fenceBuf, Stderr: &bytes.Buffer{}}
	if err := storeCmd(fenceEnv, []string{
		"reopen", "fence", "--reason", "live restore target", "--json",
		"--data-dir", fx.flags.dataDir,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}); err != nil {
		t.Fatalf("store reopen fence on restored PGDATA failed: %v\nout=%s", err, fenceBuf.String())
	}
	var fenceWrap struct {
		OK     bool             `json:"ok"`
		Result postgres.Barrier `json:"result"`
	}
	if err := json.Unmarshal(fenceBuf.Bytes(), &fenceWrap); err != nil {
		t.Fatalf("unmarshal barrier: %v\n%s", err, fenceBuf.String())
	}
	if !fenceWrap.OK || fenceWrap.Result.State != postgres.BarrierFenced || fenceWrap.Result.OriginalConnLimit != -1 {
		t.Fatalf("unexpected barrier after fencing restored PGDATA: %+v", fenceWrap)
	}
}

func TestStoreRestoreHelp(t *testing.T) {
	var out bytes.Buffer
	env := storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}
	if err := storeCmd(env, []string{"restore", "--help"}); err != nil {
		t.Fatalf("store restore --help failed: %v", err)
	}
	if !strings.Contains(out.String(), "quartermaster store restore") || !strings.Contains(out.String(), "--file PATH") {
		t.Fatalf("unexpected store restore help:\n%s", out.String())
	}
}

func TestStoreRestoreSymlinkAncestorQuiescenceAndPreMigrationBinding(t *testing.T) {
	fx := newEphemeralStoreFixture(t)
	env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}

	initRes, err := storeInit(env, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	// Pre-migration cluster backup must still bind database_installation_id from
	// shobj_description(oid, 'pg_database') and pass storeRestoreVerify.
	bak, err := storeBackup(env, fx.flags, "pre-mig", "", false)
	if err != nil {
		t.Fatalf("pre-migration storeBackup: %v", err)
	}
	_, manifest, err := readAndVerifyBackupParityManifest(bak.Archive, bak.SHA256, fx.paths.Database)
	if err != nil {
		t.Fatalf("readAndVerifyBackupParityManifest: %v", err)
	}
	if manifest.InstallationID != "" || manifest.DatabaseInstallationID != initRes.InstallationID || manifest.EffectiveInstallationID() != initRes.InstallationID {
		t.Fatalf("pre-migration manifest identity = (%q, %q), want db_id=%q",
			manifest.InstallationID, manifest.DatabaseInstallationID, initRes.InstallationID)
	}
	if rv, verr := storeRestoreVerify(env, fx.flags, bak.Archive, false, false); verr != nil || !rv.OK {
		t.Fatalf("pre-migration storeRestoreVerify failed: err=%v res=%+v", verr, rv)
	}

	// Symlinked --data-dir pointing to the real data dir paired with --into
	// naming the resolved PGDATA path (absent leaf) while PG is STILL running
	// MUST recognize intoIsStore=true and fail closed on the quiescence guard.
	linkDataDir := filepath.Join(fx.root, "data-symlink")
	if err := os.Symlink(fx.flags.dataDir, linkDataDir); err != nil {
		t.Fatalf("create dataDir symlink: %v", err)
	}
	movedWhileRunning := fx.paths.PGData + ".moved-live-sym"
	if err := os.Rename(fx.paths.PGData, movedWhileRunning); err != nil {
		t.Fatalf("rename live PGDATA: %v", err)
	}
	symFlags := fx.flags
	symFlags.dataDir = linkDataDir
	if _, rerr := storeRestore(env, symFlags, storeRestoreOptions{
		File: bak.Archive,
		Into: fx.paths.PGData, // resolved real path while --data-dir is a symlink
	}); rerr == nil || !strings.Contains(rerr.Error(), "still accepting connections") {
		_ = os.Rename(movedWhileRunning, fx.paths.PGData)
		t.Fatalf("symlinked ancestor --into must fail closed on live postmaster quiescence guard, got %v", rerr)
	}
	if err := os.Rename(movedWhileRunning, fx.paths.PGData); err != nil {
		t.Fatalf("restore live PGDATA path: %v", err)
	}

	// Staging into a separate --into directory must not claim the target socket
	// was checked in the quiescence check detail.
	stagedInto := filepath.Join(fx.root, "staged-pre-mig-pgdata")
	stageRes, serr := storeRestore(env, fx.flags, storeRestoreOptions{
		File: bak.Archive,
		Into: stagedInto,
	})
	if serr != nil || !stageRes.OK {
		t.Fatalf("staging pre-migration restore into separate dir failed: err=%v res=%+v", serr, stageRes)
	}
	foundQuiescence := false
	for _, c := range stageRes.Checks {
		if c.Name == "quiescence" {
			foundQuiescence = true
			if !strings.Contains(c.Detail, "target socket not checked") {
				t.Fatalf("separate-dir quiescence check should not claim target socket was checked: %q", c.Detail)
			}
		}
	}
	if !foundQuiescence {
		t.Fatalf("missing quiescence check in restore result: %+v", stageRes.Checks)
	}

	// Pre-migration cross-installation mismatch must be refused via
	// database_installation_id even without qm_core.store_identity.
	origMeta, err := os.ReadFile(fx.paths.ClusterMetaPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(fx.paths.ClusterMetaPath(), []byte(`{"version":1,"installation_id":"qm-foreign-inst"}`+"\n")); err != nil {
		t.Fatal(err)
	}
	if _, rerr := storeRestore(env, fx.flags, storeRestoreOptions{
		File: bak.Archive,
		Into: filepath.Join(fx.root, "refused-pre-mig"),
	}); rerr == nil || !strings.Contains(rerr.Error(), "cross-installation") {
		_ = writeStorePrivateFile(fx.paths.ClusterMetaPath(), origMeta)
		t.Fatalf("expected pre-migration cross-installation refusal, got %v", rerr)
	}
	// Removing cluster.json still succeeds by using database_installation_id.
	if err := os.Remove(fx.paths.ClusterMetaPath()); err != nil {
		t.Fatal(err)
	}
	noMetaInto := filepath.Join(fx.root, "pre-mig-no-meta")
	noMetaRes, nerr := storeRestore(env, fx.flags, storeRestoreOptions{
		File: bak.Archive,
		Into: noMetaInto,
	})
	if nerr != nil || !noMetaRes.OK || noMetaRes.InstallationID != initRes.InstallationID {
		t.Fatalf("pre-migration restore without cluster.json failed: err=%v res=%+v", nerr, noMetaRes)
	}
	_ = writeStorePrivateFile(fx.paths.ClusterMetaPath(), origMeta)
}

func TestStoreRestoreNextStepsOrdering(t *testing.T) {
	t.Parallel()
	ver := 9
	res := storeRestoreResult{
		Into:                  "/var/lib/qm/pg18",
		RestoredSchemaVersion: &ver,
	}
	steps := storeRestoreNextSteps(res, true, "/mnt/backup/qm/wal", "/mnt/backup/qm/backups", true)
	indexOf := func(sub string) int {
		for i, s := range steps {
			if strings.Contains(s, sub) {
				return i
			}
		}
		return -1
	}

	idxFence := indexOf("store reopen fence")
	idxWitnessVerify := indexOf("store witness verify")
	idxReopenRelease := indexOf("store reopen release")
	idxMaintStop := indexOf("pg_ctl -m fast stop")
	idxNewArchive := indexOf("store init --archive-dir <NEW_ARCHIVE_DIR>")
	idxStartPG := indexOf("start `" + storePostgresService + "`")
	idxWitnessRelease := indexOf("store witness release")
	idxDoctor := indexOf("store doctor --require-identity")
	idxTickerStart := indexOf("quartermaster ticker start")
	idxBaseBackup := indexOf("quartermaster store basebackup")

	for name, idx := range map[string]int{
		"fence":           idxFence,
		"witness_verify":  idxWitnessVerify,
		"reopen_release":  idxReopenRelease,
		"maint_stop":      idxMaintStop,
		"new_archive":     idxNewArchive,
		"start_pg":        idxStartPG,
		"witness_release": idxWitnessRelease,
		"doctor":          idxDoctor,
		"ticker_start":    idxTickerStart,
		"basebackup":      idxBaseBackup,
	} {
		if idx < 0 {
			t.Fatalf("missing expected next step %s in:\n%s", name, strings.Join(steps, "\n"))
		}
	}

	if !(idxFence < idxWitnessVerify && idxWitnessVerify < idxReopenRelease) {
		t.Fatalf("store witness verify must run after fence and BEFORE reopen release: fence=%d verify=%d release=%d",
			idxFence, idxWitnessVerify, idxReopenRelease)
	}
	if !(idxReopenRelease < idxMaintStop && idxMaintStop < idxNewArchive && idxNewArchive < idxStartPG) {
		t.Fatalf("new WAL archive dir must be configured after stopping maintenance PG and BEFORE starting %s: release=%d stop=%d archive=%d start=%d",
			storePostgresService, idxReopenRelease, idxMaintStop, idxNewArchive, idxStartPG)
	}
	if !(idxStartPG < idxWitnessRelease && idxWitnessRelease < idxTickerStart) {
		t.Fatalf("store witness release must run AFTER starting %s (managed HBA/ident) and BEFORE starting services: start=%d witness_release=%d ticker=%d",
			storePostgresService, idxStartPG, idxWitnessRelease, idxTickerStart)
	}
	if idxDoctor >= idxTickerStart {
		t.Fatalf("store doctor should run before restarting services: doctor=%d ticker=%d", idxDoctor, idxTickerStart)
	}
}
