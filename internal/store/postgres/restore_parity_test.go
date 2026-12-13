package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBackupParityManifestValidation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	archiveSHA := strings.Repeat("a", 64)
	rowSHA := strings.Repeat("b", 64)
	head := 9
	epoch := int64(1)
	snap := BackupParitySnapshot{
		InstallationID: "inst-1",
		HistoryLineage: "lin-1",
		SchemaHead:     &head,
		SchemaEpoch:    &epoch,
		Schemas:        []string{"qm_core", "qm_auth"},
		TableCount:     2,
		TotalRows:      5,
		Tables: map[string]TableDigest{
			"qm_core.tasks":         {Rows: 3, SHA256: rowSHA},
			"qm_auth.installations": {Rows: 2, SHA256: rowSHA},
		},
	}
	snap.TablesSHA256 = ComputeBackupTablesSHA256(snap.Tables)

	base := NewBackupParityManifest("quartermaster-2026-12-13T06-00-00Z.dump", archiveSHA, 4096, DefaultDatabase, snap, now)
	if err := base.Validate("quartermaster-2026-12-13T06-00-00Z.dump", archiveSHA, 4096, DefaultDatabase); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*BackupParityManifest)
		want   string
	}{
		{
			name:   "wrong format",
			mutate: func(m *BackupParityManifest) { m.Format = "other/v1" },
			want:   "format",
		},
		{
			name:   "wrong version",
			mutate: func(m *BackupParityManifest) { m.Version = 2 },
			want:   "version",
		},
		{
			name:   "missing captured_at",
			mutate: func(m *BackupParityManifest) { m.CapturedAt = time.Time{} },
			want:   "captured_at",
		},
		{
			name:   "archive name mismatch",
			mutate: func(m *BackupParityManifest) { m.ArchiveName = "other.dump" },
			want:   "archive_name",
		},
		{
			name:   "archive sha256 mismatch",
			mutate: func(m *BackupParityManifest) { m.ArchiveSHA256 = strings.Repeat("f", 64) },
			want:   "archive_sha256",
		},
		{
			name:   "archive size mismatch",
			mutate: func(m *BackupParityManifest) { m.ArchiveSizeBytes = 999 },
			want:   "archive_size_bytes",
		},
		{
			name:   "database mismatch",
			mutate: func(m *BackupParityManifest) { m.Database = "other_db" },
			want:   "database",
		},
		{
			name:   "schemas tampered",
			mutate: func(m *BackupParityManifest) { m.Schemas = []string{"qm_core"} },
			want:   "schemas",
		},
		{
			name:   "nil tables",
			mutate: func(m *BackupParityManifest) { m.Tables = nil },
			want:   "tables",
		},
		{
			name:   "table_count mismatch",
			mutate: func(m *BackupParityManifest) { m.TableCount = 99 },
			want:   "table_count",
		},
		{
			name: "out-of-scope table",
			mutate: func(m *BackupParityManifest) {
				m.Tables["public.evil"] = TableDigest{Rows: 0, SHA256: rowSHA}
				m.TableCount = len(m.Tables)
				m.TablesSHA256 = ComputeBackupTablesSHA256(m.Tables)
			},
			want: "out-of-scope",
		},
		{
			name: "negative row count",
			mutate: func(m *BackupParityManifest) {
				m.Tables["qm_core.tasks"] = TableDigest{Rows: -1, SHA256: rowSHA}
				m.TotalRows = 1
				m.TablesSHA256 = ComputeBackupTablesSHA256(m.Tables)
			},
			want: "negative",
		},
		{
			name: "invalid table digest hex",
			mutate: func(m *BackupParityManifest) {
				m.Tables["qm_core.tasks"] = TableDigest{Rows: 3, SHA256: "not-hex"}
				m.TablesSHA256 = ComputeBackupTablesSHA256(m.Tables)
			},
			want: "invalid sha256",
		},
		{
			name:   "total_rows mismatch",
			mutate: func(m *BackupParityManifest) { m.TotalRows = 999 },
			want:   "total_rows",
		},
		{
			name:   "tables_sha256 mismatch",
			mutate: func(m *BackupParityManifest) { m.TablesSHA256 = strings.Repeat("c", 64) },
			want:   "tables_sha256",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := base
			cp.Schemas = append([]string(nil), base.Schemas...)
			if base.Tables != nil {
				cp.Tables = make(map[string]TableDigest, len(base.Tables))
				for k, v := range base.Tables {
					cp.Tables[k] = v
				}
			}
			tc.mutate(&cp)
			err := cp.Validate("quartermaster-2026-12-13T06-00-00Z.dump", archiveSHA, 4096, DefaultDatabase)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestCompareBackupParity(t *testing.T) {
	t.Parallel()
	sha1 := strings.Repeat("1", 64)
	sha2 := strings.Repeat("2", 64)
	sha3 := strings.Repeat("3", 64)
	head := 9
	epoch := int64(2)

	snap := BackupParitySnapshot{
		InstallationID: "inst-a",
		HistoryLineage: "lin-a",
		SchemaHead:     &head,
		SchemaEpoch:    &epoch,
		Schemas:        []string{"qm_core", "qm_auth"},
		TableCount:     2,
		TotalRows:      4,
		Tables: map[string]TableDigest{
			"qm_core.tasks":         {Rows: 3, SHA256: sha1},
			"qm_auth.installations": {Rows: 1, SHA256: sha2},
		},
	}
	snap.TablesSHA256 = ComputeBackupTablesSHA256(snap.Tables)
	manifest := NewBackupParityManifest("bak.dump", strings.Repeat("a", 64), 1024, DefaultDatabase, snap, time.Now().UTC())

	if diff := CompareBackupParity(manifest, snap); !diff.OK || diff.ErrorSummary() != "" {
		t.Fatalf("expected clean parity match, got %+v", diff)
	}

	// Equal-count content replacement must fail closed.
	t.Run("equal count digest mismatch", func(t *testing.T) {
		alt := snap
		alt.Tables = map[string]TableDigest{
			"qm_core.tasks":         {Rows: 3, SHA256: sha3},
			"qm_auth.installations": {Rows: 1, SHA256: sha2},
		}
		alt.TablesSHA256 = ComputeBackupTablesSHA256(alt.Tables)
		diff := CompareBackupParity(manifest, alt)
		if diff.OK || len(diff.TableMismatches) != 1 || diff.TableMismatches[0].Table != "qm_core.tasks" {
			t.Fatalf("expected qm_core.tasks digest mismatch, got %+v", diff)
		}
		if !strings.Contains(diff.ErrorSummary(), "content digest mismatch") {
			t.Fatalf("unexpected error summary: %s", diff.ErrorSummary())
		}
	})

	// Missing and unexpected tables must fail closed.
	t.Run("missing and extra tables", func(t *testing.T) {
		alt := snap
		alt.Tables = map[string]TableDigest{
			"qm_core.tasks":    {Rows: 2, SHA256: sha1},
			"qm_core.memories": {Rows: 1, SHA256: sha3},
		}
		alt.TableCount = 2
		alt.TotalRows = 3
		alt.TablesSHA256 = ComputeBackupTablesSHA256(alt.Tables)
		diff := CompareBackupParity(manifest, alt)
		if diff.OK || len(diff.TableMismatches) != 3 {
			t.Fatalf("expected 3 table mismatches, got %+v", diff)
		}
		summary := diff.ErrorSummary()
		for _, want := range []string{"qm_auth.installations missing", "qm_core.memories unexpected", "qm_core.tasks row count mismatch"} {
			if !strings.Contains(summary, want) {
				t.Fatalf("summary %q missing %q", summary, want)
			}
		}
	})

	// Identity / schema head drift must fail closed.
	t.Run("metadata mismatch", func(t *testing.T) {
		alt := snap
		otherHead := 8
		alt.SchemaHead = &otherHead
		alt.InstallationID = "inst-other"
		diff := CompareBackupParity(manifest, alt)
		if diff.OK || len(diff.MetadataMismatches) != 2 {
			t.Fatalf("expected 2 metadata mismatches, got %+v", diff)
		}
	})
}

func TestBackupParityExportedSnapshotConcurrencyAndRestore(t *testing.T) {
	ctx := context.Background()
	src := startEphemeralPG(t, pgClusterOpts{
		InstallationID: "inst-parity-snap",
		HistoryLineage: "lin-parity-snap",
	})
	if src.bins.PGDump == "" || src.bins.PGRestore == "" {
		t.Skip("pg_dump/pg_restore not available")
	}

	admin := src.migrateAndSeedIdentity(t)

	// Seed rows across both qm_core and qm_auth.
	seedTx, err := admin.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	defer func() { _ = seedTx.Rollback(context.Background()) }()
	if _, err := seedTx.Exec(ctx, `INSERT INTO qm_core.tasks (id, title, status) VALUES ('par-00001', 'task one', 'open'), ('par-00002', 'task two', 'in_progress')`); err != nil {
		t.Fatalf("seed tasks: %v", err)
	}
	if _, err := seedTx.Exec(ctx, `INSERT INTO qm_core.task_notes (task_id, seq, body) VALUES ('par-00001', 1, 'initial note')`); err != nil {
		t.Fatalf("seed notes: %v", err)
	}
	if _, err := seedTx.Exec(ctx, `INSERT INTO qm_auth.installations (installation_id, history_lineage, epoch, mode, commit_pos, state_root) VALUES ($1, $2, 1, 'local_store', 1, 'root-1')`, src.installationID, src.historyLineage); err != nil {
		t.Fatalf("seed installation: %v", err)
	}
	if _, err := seedTx.Exec(ctx, `INSERT INTO qm_auth.commits (installation_id, commit_pos, fence_term, prev_state_root, new_state_root, operation, committed_at) VALUES ($1, 1, 1, '', 'root-1', 'seed', now())`, src.installationID); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	if err := seedTx.Commit(ctx); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}

	// Count every base/partitioned table in qm_core and qm_auth directly to
	// confirm CollectBackupParitySnapshot excludes zero tables.
	var wantTableCount int
	if err := admin.Pool().QueryRow(ctx, `
		SELECT count(*)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname IN ('qm_core', 'qm_auth')
		  AND c.relkind IN ('r', 'p')
		  AND NOT c.relispartition`).Scan(&wantTableCount); err != nil {
		t.Fatalf("count schema tables: %v", err)
	}

	dumpPath := filepath.Join(t.TempDir(), "snapshot.dump")
	// Run WithExportedBackupSnapshot as non-superuser qm_backup (which has
	// default_transaction_read_only=on and BYPASSRLS), and commit concurrent
	// writes AFTER the snapshot is exported and BEFORE pg_dump runs.
	snap, err := WithExportedBackupSnapshot(ctx, src.socketDir, src.port, src.database, RoleBackup, func(snapshotID string) error {
		// Commit live writes while the exported snapshot is held open.
		if _, werr := admin.Pool().Exec(ctx, `INSERT INTO qm_core.tasks (id, title, status) VALUES ('par-00003', 'post-snapshot task', 'open')`); werr != nil {
			return werr
		}
		if _, werr := admin.Pool().Exec(ctx, `UPDATE qm_core.tasks SET title = 'mutated after snapshot' WHERE id = 'par-00001'`); werr != nil {
			return werr
		}
		if _, werr := admin.Pool().Exec(ctx, `INSERT INTO qm_core.memories (key, value) VALUES ('after-snap', 'must not enter dump')`); werr != nil {
			return werr
		}
		cmd := exec.CommandContext(ctx, src.bins.PGDump,
			"-h", src.socketDir,
			"-p", strconv.Itoa(src.port),
			"-U", RoleBackup,
			"--format=custom",
			"--snapshot="+snapshotID,
			"--file="+dumpPath,
			src.database,
		)
		cmd.Env = scrubbedEnv()
		if out, derr := cmd.CombinedOutput(); derr != nil {
			t.Fatalf("pg_dump --snapshot failed: %v\n%s", derr, string(out))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithExportedBackupSnapshot: %v", err)
	}
	if snap.TableCount != wantTableCount {
		t.Fatalf("parity snapshot covered %d tables, want all %d qm_core/qm_auth tables", snap.TableCount, wantTableCount)
	}
	if snap.Tables["qm_core.tasks"].Rows != 2 {
		t.Fatalf("snapshot saw %d tasks, want 2 (pre-concurrent-write)", snap.Tables["qm_core.tasks"].Rows)
	}
	if snap.Tables["qm_core.memories"].Rows != 0 {
		t.Fatalf("snapshot saw %d memories, want 0", snap.Tables["qm_core.memories"].Rows)
	}
	if snap.Tables["qm_auth.commits"].Rows != 1 {
		t.Fatalf("snapshot saw %d auth commits, want 1", snap.Tables["qm_auth.commits"].Rows)
	}
	if snap.InstallationID != src.installationID || snap.HistoryLineage != src.historyLineage {
		t.Fatalf("snapshot identity = %s/%s, want %s/%s", snap.InstallationID, snap.HistoryLineage, src.installationID, src.historyLineage)
	}
	if snap.DatabaseInstallationID != src.installationID {
		t.Fatalf("snapshot database_installation_id = %q, want %q", snap.DatabaseInstallationID, src.installationID)
	}
	if snap.SchemaHead == nil || *snap.SchemaHead <= 0 {
		t.Fatalf("snapshot schema_head = %v, want > 0", snap.SchemaHead)
	}

	rawDump, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatalf("read dump: %v", err)
	}
	sum := sha256.Sum256(rawDump)
	manifest := NewBackupParityManifest(filepath.Base(dumpPath), hex.EncodeToString(sum[:]), int64(len(rawDump)), src.database, snap, time.Now().UTC())
	if err := manifest.Validate(filepath.Base(dumpPath), hex.EncodeToString(sum[:]), int64(len(rawDump)), src.database); err != nil {
		t.Fatalf("manifest validate: %v", err)
	}

	// Comparing against the mutated live source MUST fail closed (tasks & memories diverged).
	liveAfter, err := CollectBackupParityFromLocal(ctx, src.socketDir, src.port, src.database, RoleBackup)
	if err != nil {
		t.Fatalf("CollectBackupParityFromLocal(liveAfter): %v", err)
	}
	liveDiff := CompareBackupParity(manifest, liveAfter)
	if liveDiff.OK {
		t.Fatalf("expected parity diff against post-write live DB, got OK")
	}
	liveSummary := liveDiff.ErrorSummary()
	if !strings.Contains(liveSummary, "qm_core.tasks") || !strings.Contains(liveSummary, "qm_core.memories") {
		t.Fatalf("live diff %q did not name qm_core.tasks and qm_core.memories", liveSummary)
	}

	// Restore into a second clean ephemeral cluster and verify bit-for-bit parity.
	dst := startEphemeralPG(t, pgClusterOpts{
		InstallationID: src.installationID,
		HistoryLineage: src.historyLineage,
	})
	dstAdmin := dst.openAdmin(t)
	if err := BootstrapRoles(ctx, dstAdmin.Pool()); err != nil {
		t.Fatalf("dst BootstrapRoles: %v", err)
	}
	if _, err := dstAdmin.Pool().Exec(ctx, `DROP SCHEMA IF EXISTS qm_views, qm_auth, qm_core CASCADE`); err != nil {
		t.Fatalf("drop empty schemas before pg_restore: %v", err)
	}
	restoreCmd := exec.CommandContext(ctx, dst.bins.PGRestore,
		"--exit-on-error",
		"--single-transaction",
		"-h", dst.socketDir,
		"-p", strconv.Itoa(dst.port),
		"-U", dst.osUser,
		"-d", dst.database,
		dumpPath,
	)
	restoreCmd.Env = scrubbedEnv()
	if out, rerr := restoreCmd.CombinedOutput(); rerr != nil {
		t.Fatalf("pg_restore failed: %v\n%s", rerr, string(out))
	}

	restoredSnap, err := CollectBackupParityFromLocal(ctx, dst.socketDir, dst.port, dst.database, dst.osUser)
	if err != nil {
		t.Fatalf("CollectBackupParityFromLocal(restored): %v", err)
	}
	if diff := CompareBackupParity(manifest, restoredSnap); !diff.OK {
		t.Fatalf("restored dump parity mismatch: %s", diff.ErrorSummary())
	}

	// Mutate a single restored row without changing row count and confirm
	// CompareBackupParity fails closed on content digest mismatch.
	if _, err := dstAdmin.Pool().Exec(ctx, `UPDATE qm_core.tasks SET title = 'tampered title' WHERE id = 'par-00001'`); err != nil {
		t.Fatalf("tamper restored row: %v", err)
	}
	tamperedSnap, err := CollectBackupParityFromLocal(ctx, dst.socketDir, dst.port, dst.database, dst.osUser)
	if err != nil {
		t.Fatalf("CollectBackupParityFromLocal(tampered): %v", err)
	}
	tamperedDiff := CompareBackupParity(manifest, tamperedSnap)
	if tamperedDiff.OK || len(tamperedDiff.TableMismatches) != 1 || tamperedDiff.TableMismatches[0].Table != "qm_core.tasks" {
		t.Fatalf("expected single qm_core.tasks mismatch after in-place tamper, got %+v", tamperedDiff)
	}
	if tamperedDiff.TableMismatches[0].ManifestRows != 2 || tamperedDiff.TableMismatches[0].RestoredRows != 2 {
		t.Fatalf("expected equal row counts 2/2 with digest mismatch, got %+v", tamperedDiff.TableMismatches[0])
	}

	// Verify digestFullTable hashes the whole composite row even when a table
	// has a column literally named "t" (using _qm_row alias avoids shadowing).
	colTx, err := dstAdmin.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin column-name test tx: %v", err)
	}
	defer func() { _ = colTx.Rollback(context.Background()) }()
	if _, err := colTx.Exec(ctx, `CREATE TEMP TABLE col_t_check (id INT NOT NULL, t TEXT NOT NULL) ON COMMIT DROP`); err != nil {
		t.Fatalf("create temp table: %v", err)
	}
	if _, err := colTx.Exec(ctx, `INSERT INTO col_t_check (id, t) VALUES (1, 'same')`); err != nil {
		t.Fatalf("insert row 1: %v", err)
	}
	d1, err := digestFullTable(ctx, colTx, "col_t_check")
	if err != nil {
		t.Fatalf("digestFullTable(1): %v", err)
	}
	if _, err := colTx.Exec(ctx, `UPDATE col_t_check SET id = 2 WHERE id = 1`); err != nil {
		t.Fatalf("update non-t column: %v", err)
	}
	d2, err := digestFullTable(ctx, colTx, "col_t_check")
	if err != nil {
		t.Fatalf("digestFullTable(2): %v", err)
	}
	if d1.Rows != 1 || d2.Rows != 1 || d1.SHA256 == d2.SHA256 {
		t.Fatalf("digestFullTable failed to hash non-t column when column 't' exists: d1=%+v d2=%+v", d1, d2)
	}
}
