package postgres

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPlainStoreTaskCloseReopenAndRoles(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	pg.migrateAndSeedIdentity(t)

	workerDB := pg.openRole(t, RoleWorker)
	appDB := pg.openRole(t, RoleApp)
	roDB := pg.openRole(t, RoleReadOnly)
	backupDB := pg.openRole(t, RoleBackup)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, w := range []struct {
		name string
		db   *DB
		id   string
	}{{"qm_worker", workerDB, "qm-plain-w"}, {"qm_app", appDB, "qm-plain-a"}} {
		if _, err := w.db.Pool().Exec(ctx, `INSERT INTO qm_core.tasks (id, title, status) VALUES ($1, 'Plain task', 'open')`, w.id); err != nil {
			t.Fatalf("%s insert task: %v", w.name, err)
		}
		if _, err := w.db.Pool().Exec(ctx, `UPDATE qm_core.tasks
			SET status = 'closed', closed_at = now(), close_reason = 'done', close_admissions = close_admissions + 1
			WHERE id = $1`, w.id); err != nil {
			t.Fatalf("%s close task: %v", w.name, err)
		}
		if _, err := w.db.Pool().Exec(ctx, `UPDATE qm_core.tasks
			SET status = 'open', closed_at = NULL, close_reason = '', incarnation = incarnation + 1
			WHERE id = $1`, w.id); err != nil {
			t.Fatalf("%s reopen task: %v", w.name, err)
		}
		var status string
		var inc int
		if err := w.db.Pool().QueryRow(ctx, `SELECT status, incarnation FROM qm_core.tasks WHERE id = $1`, w.id).Scan(&status, &inc); err != nil {
			t.Fatalf("%s read task: %v", w.name, err)
		}
		if status != "open" || inc != 2 {
			t.Fatalf("%s task after close and reopen: status=%s incarnation=%d, want open/2", w.name, status, inc)
		}
	}

	// qm_readonly sees only qm_views; qm_backup reads qm_core but never writes.
	if _, err := roDB.Pool().Exec(ctx, `SELECT 1 FROM qm_core.tasks LIMIT 1`); err == nil {
		t.Fatalf("qm_readonly must not read qm_core.tasks")
	}
	var n int
	if err := roDB.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_views.tasks_v`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("qm_readonly tasks_v count = %d (%v), want 2", n, err)
	}
	if err := backupDB.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.tasks`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("qm_backup tasks count = %d (%v), want 2", n, err)
	}
	if _, err := backupDB.Pool().Exec(ctx, `UPDATE qm_core.tasks SET title = 'x'`); err == nil {
		t.Fatalf("qm_backup must stay read-only")
	}
}

// A cluster at migration 10, with the custody schema in use and a task closed
// through it, upgrades to the plain store with its data intact, and the
// operational roles can then close and reopen tasks directly.
func TestMigrationPlainStoreUpgradesFromTen(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	adminDB := pg.openAdmin(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	migs, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	var upTo10 []Migration
	for _, m := range migs {
		if m.Version <= 10 {
			upTo10 = append(upTo10, m)
		}
	}
	if res, err := adminDB.migrateWith(ctx, upTo10); err != nil || res.CurrentVersion != 10 {
		t.Fatalf("migrate to 10: %+v, %v", res, err)
	}
	if _, err := adminDB.EnsureIdentity(ctx, pg.installationID, pg.historyLineage); err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}

	workerDB := pg.openRole(t, RoleWorker)
	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, status) VALUES
			('qm-up-open', 'Open task', 'open'),
			('qm-up-closed', 'Closed task', 'in_progress');
		INSERT INTO qm_core.task_notes (task_id, seq, actor, body) VALUES
			('qm-up-open', 1, 'w1', 'note 1'),
			('qm-up-closed', 1, 'w1', 'ready');
		INSERT INTO qm_core.task_labels (task_id, label) VALUES ('qm-up-open', 'repo:x');
	`); err != nil {
		t.Fatalf("seed tasks: %v", err)
	}
	authDB := pg.openRole(t, "qm_authority")
	tx, err := authDB.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin authority tx: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_auth.close_proofs (task_id, task_incarnation, close_mode, eval_state, commit_pos, fence_term, verifier_status, proof_json)
		VALUES ('qm-up-closed', 1, 'direct_local_operator', 'verifier_passed', 1, 1, 'pass', '{}'::jsonb)`); err != nil {
		t.Fatalf("seed close proof: %v", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE qm_core.tasks
		SET status = 'closed', close_admissions = 1, closed_at = now(), close_reason = 'verified'
		WHERE id = 'qm-up-closed'`); err != nil {
		t.Fatalf("authority close: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit authority close: %v", err)
	}
	authDB.Close()

	// An open restore barrier (with the connection limit its fence lowers)
	// refuses the migration; once released, it applies and the limit resets.
	if _, err := adminDB.Pool().Exec(ctx, `INSERT INTO qm_core.restore_barriers (id, state, reason, observed_incarnation, original_conn_limit)
		VALUES ('rb-0123456789abcdef', 'fenced', 'operator_fence', '{}'::jsonb, -1)`); err != nil {
		t.Fatalf("seed barrier: %v", err)
	}
	if _, err := adminDB.Pool().Exec(ctx, `ALTER DATABASE `+pgQuoteIdent(pg.database)+` CONNECTION LIMIT 7`); err != nil {
		t.Fatalf("lower connection limit: %v", err)
	}
	if _, err := adminDB.Migrate(ctx); err == nil || !strings.Contains(err.Error(), "unreleased barrier") {
		t.Fatalf("Migrate with an open barrier = %v, want the unreleased-barrier refusal", err)
	}
	if _, err := adminDB.Pool().Exec(ctx, `UPDATE qm_core.restore_barriers
		SET state = 'released', released_at = now(), frontier_sha256 = repeat('a', 64), release_report = '{}'::jsonb`); err != nil {
		t.Fatalf("release barrier: %v", err)
	}

	res, err := adminDB.Migrate(ctx)
	if err != nil {
		t.Fatalf("upgrade Migrate: %v", err)
	}
	if !slices.Contains(res.Applied, 11) {
		t.Fatalf("upgrade did not apply migration 11: %+v", res)
	}

	var authSchema, authRole, rls bool
	if err := adminDB.Pool().QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_auth'),
			EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_authority'),
			(SELECT relrowsecurity OR relforcerowsecurity FROM pg_class WHERE oid = 'qm_core.tasks'::regclass)`).Scan(&authSchema, &authRole, &rls); err != nil {
		t.Fatalf("query posture: %v", err)
	}
	if authSchema || authRole || rls {
		t.Fatalf("after upgrade: qm_auth=%v qm_authority=%v rls=%v; want all false", authSchema, authRole, rls)
	}
	var connLimit int
	if err := adminDB.Pool().QueryRow(ctx, `SELECT datconnlimit FROM pg_database WHERE datname = current_database()`).Scan(&connLimit); err != nil || connLimit != -1 {
		t.Fatalf("connection limit after upgrade = %d (%v), want -1", connLimit, err)
	}

	var tasks, notes, labels int
	var closedStatus, closedReason string
	if err := workerDB.Pool().QueryRow(ctx, `SELECT
			(SELECT count(*) FROM qm_core.tasks WHERE id LIKE 'qm-up-%'),
			(SELECT count(*) FROM qm_core.task_notes WHERE task_id LIKE 'qm-up-%'),
			(SELECT count(*) FROM qm_core.task_labels WHERE task_id LIKE 'qm-up-%'),
			(SELECT status FROM qm_core.tasks WHERE id = 'qm-up-closed'),
			(SELECT close_reason FROM qm_core.tasks WHERE id = 'qm-up-closed')`).Scan(&tasks, &notes, &labels, &closedStatus, &closedReason); err != nil {
		t.Fatalf("read upgraded data: %v", err)
	}
	if tasks != 2 || notes != 2 || labels != 1 || closedStatus != "closed" || closedReason != "verified" {
		t.Fatalf("upgraded data: tasks=%d notes=%d labels=%d closed=%s/%q", tasks, notes, labels, closedStatus, closedReason)
	}
	if _, err := workerDB.Pool().Exec(ctx, `UPDATE qm_core.tasks SET status = 'open', closed_at = NULL, close_reason = '' WHERE id = 'qm-up-closed'`); err != nil {
		t.Fatalf("worker reopen after upgrade: %v", err)
	}
	if _, err := workerDB.Pool().Exec(ctx, `UPDATE qm_core.tasks SET status = 'closed', closed_at = now(), close_reason = 'done', close_admissions = close_admissions + 1 WHERE id = 'qm-up-open'`); err != nil {
		t.Fatalf("worker close after upgrade: %v", err)
	}

	// The upgrade is idempotent.
	res, err = adminDB.Migrate(ctx)
	if err != nil || len(res.Applied) != 0 {
		t.Fatalf("second Migrate after upgrade: %+v, %v", res, err)
	}
}

func TestBackupRolePGDumpAndRestore(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	if pg.bins.PGDump == "" || pg.bins.PGRestore == "" {
		t.Skip("pg_dump / pg_restore not installed")
	}
	pg.migrateAndSeedIdentity(t)

	workerDB := pg.openRole(t, RoleWorker)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, status) VALUES
			('qm-open-1', 'Open task', 'open'),
			('qm-close-1', 'Task to close', 'in_progress');
		INSERT INTO qm_core.task_notes (task_id, seq, actor, body) VALUES
			('qm-open-1', 1, 'w1', 'note 1'),
			('qm-close-1', 1, 'w1', 'ready to close');
		UPDATE qm_core.tasks SET status = 'closed', closed_at = now(), close_reason = 'done', close_admissions = 1
			WHERE id = 'qm-close-1';
	`); err != nil {
		t.Fatalf("seed tasks/notes: %v", err)
	}

	dumpPath := filepath.Join(t.TempDir(), "quartermaster.dump")
	if _, stderr, err := runScrubbedCmd(t, pg.bins.PGDump,
		"-h", pg.socketDir,
		"-p", strconv.Itoa(pg.port),
		"-U", RoleBackup,
		"--format=custom",
		"--lock-wait-timeout=15000",
		"--file="+dumpPath,
		pg.database,
	); err != nil {
		t.Fatalf("pg_dump -U qm_backup failed: %v\nstderr:\n%s", err, stderr)
	}

	targetPG := startEphemeralPG(t, pgClusterOpts{
		InstallationID: pg.installationID,
		HistoryLineage: pg.historyLineage,
	})
	targetAdmin := targetPG.openAdmin(t)
	if err := targetAdmin.BootstrapRoles(ctx); err != nil {
		t.Fatalf("bootstrap roles on restore target: %v", err)
	}
	if _, err := targetAdmin.Pool().Exec(ctx, `DROP SCHEMA IF EXISTS qm_views, qm_auth, qm_core CASCADE`); err != nil {
		t.Fatalf("drop empty schemas before restore: %v", err)
	}
	if _, stderr, err := runScrubbedCmd(t, pg.bins.PGRestore,
		"-h", targetPG.socketDir,
		"-p", strconv.Itoa(targetPG.port),
		"-U", targetPG.osUser,
		"-d", targetPG.database,
		"--exit-on-error",
		"--single-transaction",
		dumpPath,
	); err != nil {
		t.Fatalf("pg_restore failed: %v\nstderr:\n%s", err, stderr)
	}

	var restoredTasks, restoredNotes, maxVer int
	if err := targetAdmin.Pool().QueryRow(ctx, `
		SELECT (SELECT count(*) FROM qm_core.tasks),
		       (SELECT count(*) FROM qm_core.task_notes),
		       (SELECT COALESCE(MAX(version), 0) FROM qm_core.schema_migrations)
	`).Scan(&restoredTasks, &restoredNotes, &maxVer); err != nil {
		t.Fatalf("verify restored state: %v", err)
	}
	migsAll, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	wantHead := migsAll[len(migsAll)-1].Version
	if restoredTasks != 2 || restoredNotes != 2 || maxVer != wantHead {
		t.Fatalf("unexpected restored state: tasks=%d notes=%d maxVer=%d (want %d)", restoredTasks, restoredNotes, maxVer, wantHead)
	}
	restoredWorker := targetPG.openRole(t, RoleWorker)
	if _, err := restoredWorker.Pool().Exec(ctx, `UPDATE qm_core.tasks SET status = 'closed', closed_at = now(), close_admissions = close_admissions + 1 WHERE id = 'qm-open-1'`); err != nil {
		t.Fatalf("qm_worker close on restored database: %v", err)
	}
}
