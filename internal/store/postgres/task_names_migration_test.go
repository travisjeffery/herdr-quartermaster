package postgres

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Migration 15 renames the schema's task columns (issue 434, B3). This seeds
// a store at 14 with every surface the migration touches — a closed task and
// a helper, a delegation with events, an import run, a harness distill
// proposal, a stored execution plan whose JSON predates the rename, and the
// events the 0012/0013 triggers wrote — then migrates and checks the data,
// the catalog, what the triggers write next, and what must not have moved:
// the backup parity digests, the store lineage and the plan digest.
//
// The compat guard skips this file, because seeding a store at 14 means
// writing the names 14 had.
func TestMigrationTaskNamesUpgradesFromFourteen(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	adminDB := pg.openAdmin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	migs, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	var upTo14, upTo15 []Migration
	for _, m := range migs {
		if m.Version <= 14 {
			upTo14 = append(upTo14, m)
		}
		if m.Version <= 15 {
			upTo15 = append(upTo15, m)
		}
	}
	if res, err := adminDB.migrateWith(ctx, upTo14); err != nil || res.CurrentVersion != 14 {
		t.Fatalf("migrate to 14: %+v, %v", res, err)
	}
	if _, err := adminDB.EnsureIdentity(ctx, pg.installationID, pg.historyLineage); err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}

	const planDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	// The plan JSON seeded below is as a build from before B1 stored it: old
	// keys only.
	if _, err := adminDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, status, bead_kind, close_reason, closed_at, close_admissions) VALUES
			('qm-names-open', 'Open task', 'open', 'task', '', NULL, 0),
			('qm-names-closed', 'Closed task', 'closed', 'task', 'done', now(), 1),
			('qm-names-helper', 'Helper', 'open', 'internal_review_helper', '', NULL, 0);
		INSERT INTO qm_core.task_notes (task_id, seq, actor, body) VALUES
			('qm-names-closed', 1, 'w1', 'the note that has to survive');
		INSERT INTO qm_core.task_labels (task_id, label) VALUES ('qm-names-closed', 'repo:x');
		INSERT INTO qm_core.delegations (id, goal, task_id, created_by, state, beads)
			VALUES ('dlg-names', 'do the thing', 'qm-names-open', 'op', 'done',
			        ARRAY['qm-names-open','qm-names-closed']);
		INSERT INTO qm_core.delegation_events (delegation_id, state, beads, by_actor) VALUES
			('dlg-names', 'running', ARRAY['qm-names-open'], 'op'),
			('dlg-names', 'done', ARRAY['qm-names-open','qm-names-closed'], 'op');
		INSERT INTO qm_core.store_import_runs (source_beads_fingerprint, source_state_fingerprint, verified)
			VALUES ('src-fingerprint', 'state-fingerprint', TRUE);
		INSERT INTO qm_core.distill_proposals (id, kind, status, class, signal, normalized_key, summary, first_seen, last_seen, action_json) VALUES
			('dp-harness', 'harness_bead', 'pending', 3, 's', 'k1', 'harness', now(), now(), '{}'::jsonb),
			('dp-memory', 'memory', 'pending', 3, 's', 'k2', 'memory', now(), now(), '{}'::jsonb);
		INSERT INTO qm_core.execution_plans (digest, task_id, actor, plan_json)
			VALUES ('0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef', 'qm-names-closed', 'op',
		        '{"version":1,"steps":[{"op":"bead.close","bead":"qm-names-closed","reason":"done"}]}'::jsonb);
		INSERT INTO qm_core.execution_plan_events (digest, kind, payload_json)
			VALUES ('0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef', 'plan.applied', '{"bead":"qm-names-closed"}'::jsonb);
		INSERT INTO qm_core.decisions (id, kind, task_id) VALUES ('dec-0123456789ab', 'decide', 'qm-names-open');
	`); err != nil {
		t.Fatalf("seed store at 14: %v", err)
	}

	// At 14 the triggers still name their task the old way. That is the writer
	// B2 missed, and the rows it wrote have to stay readable afterwards.
	var oldKeyEvents int
	if err := adminDB.Pool().QueryRow(ctx,
		`SELECT count(*) FROM qm_core.events WHERE payload->'subject' ? 'bead'`).Scan(&oldKeyEvents); err != nil {
		t.Fatalf("count old-key events: %v", err)
	}
	if oldKeyEvents == 0 {
		t.Fatal("expected the 0012/0013 triggers to have written old-key events")
	}

	parity := func() BackupParitySnapshot {
		t.Helper()
		tx, err := adminDB.Pool().Begin(ctx)
		if err != nil {
			t.Fatalf("begin parity tx: %v", err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		snap, err := CollectBackupParitySnapshot(ctx, tx)
		if err != nil {
			t.Fatalf("collect parity: %v", err)
		}
		return snap
	}
	before := parity()

	// To 15, not to the head: the parity digests below say what this
	// migration moved, and a later one that adds a column or a table would
	// honestly move more.
	res, err := adminDB.migrateWith(ctx, upTo15)
	if err != nil {
		t.Fatalf("migrate to 15: %v", err)
	}
	if res.CurrentVersion != 15 || len(res.Applied) != 1 || res.Applied[0] != 15 {
		t.Fatalf("migrate to 15 applied %+v", res)
	}
	if res, err := adminDB.migrateWith(ctx, upTo15); err != nil || len(res.Applied) != 0 || res.CurrentVersion != 15 {
		t.Fatalf("second migrate must be a no-op: %+v, %v", res, err)
	}

	// Nothing in the catalog still carries the old word: not a column on a
	// table or a view, not a relation, index or constraint, not a function
	// body.
	var leftovers []string
	rows, err := adminDB.Pool().Query(ctx, `
		SELECT 'column ' || n.nspname || '.' || c.relname || '.' || a.attname
		  FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname IN ('qm_core','qm_views') AND a.attnum > 0 AND NOT a.attisdropped
		   AND a.attname ILIKE '%bead%'
		UNION ALL
		SELECT 'relation ' || n.nspname || '.' || c.relname FROM pg_class c
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname IN ('qm_core','qm_views') AND c.relname ILIKE '%bead%'
		UNION ALL
		SELECT 'constraint ' || conname || ' ' || pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE connamespace IN ('qm_core'::regnamespace, 'qm_views'::regnamespace)
		   AND (conname ILIKE '%bead%' OR pg_get_constraintdef(oid) ILIKE '%bead%')
		UNION ALL
		SELECT 'function ' || p.proname FROM pg_proc p
		  JOIN pg_namespace n ON n.oid = p.pronamespace
		 WHERE n.nspname = 'qm_core' AND p.prokind IN ('f','p') AND p.prosrc ILIKE '%bead%'
		UNION ALL
		SELECT 'view ' || schemaname || '.' || viewname FROM pg_views
		 WHERE schemaname IN ('qm_core','qm_views') AND definition ILIKE '%bead%'`)
	if err != nil {
		t.Fatalf("catalog sweep: %v", err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan leftover: %v", err)
		}
		leftovers = append(leftovers, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("catalog sweep: %v", err)
	}
	if len(leftovers) > 0 {
		t.Fatalf("old name left in the catalog:\n  %s", strings.Join(leftovers, "\n  "))
	}

	// The data, read the way this build reads it.
	appDB := pg.openRole(t, RoleApp)
	ts, err := NewTaskStore(appDB, TaskStoreOptions{Actor: "op"})
	if err != nil {
		t.Fatalf("task store: %v", err)
	}
	closed, err := ts.Get(ctx, "qm-names-closed")
	if err != nil {
		t.Fatalf("show closed task: %v", err)
	}
	if closed.Status != "closed" || closed.Title != "Closed task" || closed.TaskKind != "task" {
		t.Fatalf("closed task after migration: %+v", closed)
	}
	if !strings.Contains(closed.Notes, "has to survive") || len(closed.Labels) != 1 {
		t.Fatalf("closed task notes/labels after migration: notes=%q labels=%v", closed.Notes, closed.Labels)
	}
	helper, err := ts.Get(ctx, "qm-names-helper")
	if err != nil || helper.TaskKind != "internal_review_helper" {
		t.Fatalf("helper kind = %q (%v)", helper.TaskKind, err)
	}
	ready, err := ts.Ready(ctx, 0)
	if err != nil {
		t.Fatalf("ready (the ready_tasks view): %v", err)
	}
	_ = ready

	var dlgTasks, evTasks []string
	if err := adminDB.Pool().QueryRow(ctx, `SELECT tasks FROM qm_core.delegations WHERE id = 'dlg-names'`).Scan(&dlgTasks); err != nil {
		t.Fatalf("delegation tasks: %v", err)
	}
	if err := adminDB.Pool().QueryRow(ctx,
		`SELECT tasks FROM qm_core.delegation_events WHERE delegation_id = 'dlg-names' ORDER BY id DESC LIMIT 1`).Scan(&evTasks); err != nil {
		t.Fatalf("delegation event tasks: %v", err)
	}
	if strings.Join(dlgTasks, ",") != "qm-names-open,qm-names-closed" ||
		strings.Join(evTasks, ",") != "qm-names-open,qm-names-closed" {
		t.Fatalf("delegation tasks = %v / %v", dlgTasks, evTasks)
	}
	var fingerprint, harnessKind string
	if err := adminDB.Pool().QueryRow(ctx, `SELECT source_tasks_fingerprint FROM qm_core.store_import_runs`).Scan(&fingerprint); err != nil || fingerprint != "src-fingerprint" {
		t.Fatalf("import fingerprint = %q (%v)", fingerprint, err)
	}
	if err := adminDB.Pool().QueryRow(ctx, `SELECT kind FROM qm_core.distill_proposals WHERE id = 'dp-harness'`).Scan(&harnessKind); err != nil || harnessKind != "harness_task" {
		t.Fatalf("distill kind = %q (%v)", harnessKind, err)
	}
	// The check constraint took the new spelling with the rows.
	if _, err := adminDB.Pool().Exec(ctx, `UPDATE qm_core.distill_proposals SET kind = 'harness_bead' WHERE id = 'dp-harness'`); err == nil {
		t.Fatal("distill_proposals still accepts the old kind")
	}

	// Digests. The stored plan is byte for byte what it was, old keys and all,
	// because a column rename is not a hash input. Backup parity hashes row
	// values in column order, so every table digests the same except the two
	// that honestly changed: schema_migrations gained this migration and
	// distill_proposals had a kind rewritten.
	var digest, storedJSON string
	if err := adminDB.Pool().QueryRow(ctx,
		`SELECT digest, plan_json::text FROM qm_core.execution_plans`).Scan(&digest, &storedJSON); err != nil {
		t.Fatalf("stored plan: %v", err)
	}
	if digest != planDigest || !strings.Contains(storedJSON, `"bead": "qm-names-closed"`) {
		t.Fatalf("stored plan moved: digest=%s json=%s", digest, storedJSON)
	}
	after := parity()
	if before.HistoryLineage == "" || after.HistoryLineage != before.HistoryLineage ||
		after.InstallationID != before.InstallationID {
		t.Fatalf("lineage moved: %q/%q -> %q/%q", before.InstallationID, before.HistoryLineage,
			after.InstallationID, after.HistoryLineage)
	}
	if after.SchemaHead == nil || *after.SchemaHead != 15 {
		t.Fatalf("schema head = %v, want 15", after.SchemaHead)
	}
	changed := map[string]bool{}
	for name, d := range after.Tables {
		if b, ok := before.Tables[name]; !ok || b != d {
			changed[name] = true
		}
	}
	for name := range before.Tables {
		if _, ok := after.Tables[name]; !ok {
			changed[name] = true
		}
	}
	for _, want := range []string{"qm_core.schema_migrations", "qm_core.distill_proposals"} {
		if !changed[want] {
			t.Fatalf("%s should have changed across the migration; changed = %v", want, changed)
		}
		delete(changed, want)
	}
	if len(changed) > 0 {
		t.Fatalf("parity digests moved for tables the migration only renamed: %v", changed)
	}

	// What the triggers write next names the task the new way, for a task
	// change and for a decision alike, and the old rows are still there.
	if _, err := appDB.Pool().Exec(ctx, `
		UPDATE qm_core.tasks SET status = 'in_progress' WHERE id = 'qm-names-open';
		UPDATE qm_core.decisions SET state = 'answered', answer = 'go', answered_by = 'op', resolved_at = now()
		 WHERE id = 'dec-0123456789ab';`); err != nil {
		t.Fatalf("write after migration: %v", err)
	}
	for _, kind := range []string{"task.status_changed", "decision.answered"} {
		var subject string
		if err := adminDB.Pool().QueryRow(ctx, `
			SELECT (payload->'subject')::text FROM qm_core.events
			 WHERE kind = $1 ORDER BY seq DESC LIMIT 1`, kind).Scan(&subject); err != nil {
			t.Fatalf("%s event: %v", kind, err)
		}
		if !strings.Contains(subject, `"task": "qm-names-open"`) || strings.Contains(subject, "bead") {
			t.Fatalf("%s subject = %s", kind, subject)
		}
	}
	var stillOld int
	if err := adminDB.Pool().QueryRow(ctx,
		`SELECT count(*) FROM qm_core.events WHERE payload->'subject' ? 'bead'`).Scan(&stillOld); err != nil || stillOld != oldKeyEvents {
		t.Fatalf("append-only event history changed: %d -> %d (%v)", oldKeyEvents, stillOld, err)
	}
	// And the coalescing reader's predicate (events.go) still finds both
	// halves: the event the old trigger wrote and the one the new one did.
	var kinds []string
	evRows, err := adminDB.Pool().Query(ctx, `
		SELECT kind FROM qm_core.events
		 WHERE coalesce(payload->'subject'->>'task', payload->'subject'->>'bead') = $1
		 ORDER BY seq`, "qm-names-open")
	if err != nil {
		t.Fatalf("event query by task: %v", err)
	}
	for evRows.Next() {
		var k string
		if err := evRows.Scan(&k); err != nil {
			t.Fatalf("scan event kind: %v", err)
		}
		kinds = append(kinds, k)
	}
	evRows.Close()
	if err := evRows.Err(); err != nil {
		t.Fatalf("event query by task: %v", err)
	}
	joined := strings.Join(kinds, ",")
	if !strings.Contains(joined, "task.created") || !strings.Contains(joined, "task.status_changed") {
		t.Fatalf("event query by task missed a half: %v", kinds)
	}

	// Grants followed the columns: the read-only role reads the view under its
	// new name and the backup role still reads the tables.
	roDB := pg.openRole(t, RoleReadOnly)
	var kind string
	if err := roDB.Pool().QueryRow(ctx, `SELECT task_kind FROM qm_views.tasks_v WHERE id = 'qm-names-helper'`).Scan(&kind); err != nil || kind != "internal_review_helper" {
		t.Fatalf("qm_readonly tasks_v.task_kind = %q (%v)", kind, err)
	}
	backupDB := pg.openRole(t, RoleBackup)
	if err := backupDB.Pool().QueryRow(ctx, `SELECT task_kind FROM qm_core.tasks WHERE id = 'qm-names-open'`).Scan(&kind); err != nil {
		t.Fatalf("qm_backup tasks.task_kind: %v", err)
	}
}
