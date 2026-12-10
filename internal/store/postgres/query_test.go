package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func TestQueryOptionsNormalize(t *testing.T) {
	def, err := (QueryOptions{}).Normalize()
	if err != nil {
		t.Fatalf("default Normalize failed: %v", err)
	}
	if def.Limit != DefaultQueryRowLimit || def.MaxBytes != DefaultQueryMaxBytes || def.Timeout != DefaultQueryTimeout {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	custom, err := (QueryOptions{Limit: 1000, MaxBytes: 1024, Timeout: 250 * time.Millisecond}).Normalize()
	if err != nil {
		t.Fatalf("custom Normalize failed: %v", err)
	}
	if custom.Limit != 1000 || custom.MaxBytes != 1024 || custom.Timeout != 250*time.Millisecond {
		t.Fatalf("unexpected custom opts: %+v", custom)
	}

	bad := []QueryOptions{
		{Limit: -1},
		{Limit: MaxQueryRowLimit + 1},
		{MaxBytes: -1},
		{MaxBytes: MaxQueryMaxBytes + 1},
		{Timeout: -1 * time.Second},
		{Timeout: 500 * time.Microsecond},
		{Timeout: MaxQueryTimeout + time.Millisecond},
	}
	for i, tc := range bad {
		if _, err := tc.Normalize(); !errors.Is(err, store.ErrInvalidInput) {
			t.Errorf("case %d (%+v): expected ErrInvalidInput, got %v", i, tc, err)
		}
	}
}

func TestPrepareReadOnlySQL(t *testing.T) {
	good := []struct {
		name      string
		sql       string
		wantCur   bool
		wantClean string
	}{
		{"plain select", "SELECT 1", true, "SELECT 1"},
		{"trailing semicolon", "  select * from tasks_v ;  ", true, "select * from tasks_v"},
		{"cte", "WITH a AS (SELECT 1 AS n) SELECT * FROM a;", true, "WITH a AS (SELECT 1 AS n) SELECT * FROM a"},
		{"values", "VALUES (1, 'a;b'), (2, 'c')", true, "VALUES (1, 'a;b'), (2, 'c')"},
		{"table", "TABLE tasks_v;", true, "TABLE tasks_v"},
		{"parenthesized union", "(SELECT 1) UNION (SELECT 2)", true, "(SELECT 1) UNION (SELECT 2)"},
		{"explain", "EXPLAIN SELECT * FROM tasks_v", false, "EXPLAIN SELECT * FROM tasks_v"},
		{"leading comments", "-- lead\n/* outer /* inner */ still */ SELECT 'a;b' AS \"c;d\", $$e;f$$, $tag$g;h$tag$, E'i\\';j'", true, "-- lead\n/* outer /* inner */ still */ SELECT 'a;b' AS \"c;d\", $$e;f$$, $tag$g;h$tag$, E'i\\';j'"},
	}
	for _, tc := range good {
		t.Run(tc.name, func(t *testing.T) {
			clean, useCur, err := prepareReadOnlySQL(tc.sql)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if useCur != tc.wantCur {
				t.Errorf("useCursor = %v, want %v", useCur, tc.wantCur)
			}
			if clean != tc.wantClean {
				t.Errorf("clean = %q, want %q", clean, tc.wantClean)
			}
		})
	}

	bad := []struct {
		name    string
		sql     string
		wantErr error
	}{
		{"empty", "   ", store.ErrInvalidInput},
		{"comments only", "-- just a comment\n/* block */", store.ErrInvalidInput},
		{"nul byte", "SELECT 'a\x00b'", store.ErrInvalidInput},
		{"oversized", "SELECT '" + strings.Repeat("a", MaxQuerySQLBytes) + "'", store.ErrInvalidInput},
		{"unterminated string", "SELECT 'unterminated", store.ErrInvalidInput},
		{"unterminated ident", `SELECT "unterminated`, store.ErrInvalidInput},
		{"unterminated block comment", "/* open SELECT 1", store.ErrInvalidInput},
		{"unterminated dollar quote", "SELECT $tag$open", store.ErrInvalidInput},
		{"multi statement", "SELECT 1; SELECT 2", ErrQueryNotReadOnly},
		{"multi statement set", "SELECT 1; SET statement_timeout = 0", ErrQueryNotReadOnly},
		{"insert", "INSERT INTO tasks_v (id) VALUES ('x')", ErrQueryNotReadOnly},
		{"update", "UPDATE tasks_v SET status = 'closed'", ErrQueryNotReadOnly},
		{"delete", "DELETE FROM tasks_v", ErrQueryNotReadOnly},
		{"drop", "DROP VIEW tasks_v", ErrQueryNotReadOnly},
		{"create", "CREATE TABLE public.x (id int)", ErrQueryNotReadOnly},
		{"set", "SET statement_timeout = '1h'", ErrQueryNotReadOnly},
		{"reset", "RESET default_transaction_read_only", ErrQueryNotReadOnly},
		{"copy", "COPY tasks_v TO STDOUT", ErrQueryNotReadOnly},
		{"do block", "DO $$ BEGIN END $$", ErrQueryNotReadOnly},
		{"commit escape", "COMMIT", ErrQueryNotReadOnly},
		{"declare", "DECLARE c CURSOR FOR SELECT 1", ErrQueryNotReadOnly},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := prepareReadOnlySQL(tc.sql); !errors.Is(err, tc.wantErr) {
				t.Errorf("prepareReadOnlySQL(%q) = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestOpenReadOnlyConfigValidation(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		cfg     Config
		wantErr error
	}{
		{"connstring refused", Config{ConnString: "postgres://qm_readonly@localhost/quartermaster"}, store.ErrInvalidInput},
		{"tcp host refused", Config{Host: "127.0.0.1"}, store.ErrInvalidInput},
		{"missing socket dir", Config{}, store.ErrInvalidInput},
		{"privileged role refused", Config{SocketDir: "/tmp/sock", Role: RoleApp}, ErrQueryRoleViolation},
		{"worker role refused", Config{SocketDir: "/tmp/sock", Role: RoleWorker}, ErrQueryRoleViolation},
		{"password refused", Config{SocketDir: "/tmp/sock", Password: "secret"}, store.ErrInvalidInput},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := OpenReadOnly(ctx, tc.cfg)
			if db != nil {
				db.Close()
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("OpenReadOnly(%s) = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

// TestViewsAndReadOnlyQuery shares one migrated ephemeral PostgreSQL cluster
// across all view, redaction, role-isolation, timeout, and capping subtests.
func TestViewsAndReadOnlyQuery(t *testing.T) {
	pg := startEphemeralPG(t, pgClusterOpts{})
	adminDB := pg.migrateAndSeedIdentity(t)
	appDB := pg.openRole(t, RoleApp)
	workerDB := pg.openRole(t, RoleWorker)
	authDB := pg.openRole(t, RoleAuthority)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	roDB, err := OpenReadOnly(ctx, Config{
		SocketDir:              pg.socketDir,
		Port:                   pg.port,
		Database:               pg.database,
		ExpectedInstallationID: pg.installationID,
	})
	if err != nil {
		t.Fatalf("OpenReadOnly failed: %v", err)
	}
	t.Cleanup(roDB.Close)

	runner, err := NewQueryRunner(roDB)
	if err != nil {
		t.Fatalf("NewQueryRunner(roDB) failed: %v", err)
	}

	// Seed comprehensive fixtures covering all 14 views plus excluded tables/secrets.
	seedSecrets := seedViewsTestData(t, ctx, pg, adminDB, appDB, workerDB, authDB)

	t.Run("catalog_security_barrier_and_acl", func(t *testing.T) {
		views, err := runner.ListViews(ctx)
		if err != nil {
			t.Fatalf("ListViews failed: %v", err)
		}
		gotNames := make([]string, len(views))
		colsByView := make(map[string][]string, len(views))
		for i, v := range views {
			gotNames[i] = v.Name
			for _, c := range v.Columns {
				colsByView[v.Name] = append(colsByView[v.Name], c.Name)
			}
		}
		if !slices.Equal(gotNames, CuratedViews) {
			t.Fatalf("qm_views catalog = %v, want %v", gotNames, CuratedViews)
		}

		// Verify excluded sensitive columns never appear on any view.
		forbiddenCols := map[string]bool{
			"payload":                        true,
			"nonce":                          true,
			"bindings_json":                  true,
			"expected_successor_terms_bytes": true,
			"response_json":                  true,
			"request_json":                   true,
			"result_json":                    true,
			"proof_json":                     true,
			"verdict_json":                   true,
			"verifier_context":               true,
			"inputs_json":                    true,
			"evidence_json":                  true,
			"action_json":                    true,
		}
		for viewName, cols := range colsByView {
			for _, c := range cols {
				if forbiddenCols[c] {
					t.Errorf("view qm_views.%s exposes forbidden column %q", viewName, c)
				}
			}
		}

		// Verify every curated view is owned by qm_owner, sets security_barrier=true
		// and security_invoker=false, denies PUBLIC, and grants SELECT-only to qm_readonly.
		rows, err := adminDB.Pool().Query(ctx, `
			SELECT c.relname,
			       pg_get_userbyid(c.relowner),
			       COALESCE(c.reloptions, '{}'::text[]),
			       has_table_privilege('public', c.oid, 'SELECT'),
			       has_table_privilege('qm_readonly', c.oid, 'SELECT'),
			       has_table_privilege('qm_readonly', c.oid, 'INSERT'),
			       has_table_privilege('qm_readonly', c.oid, 'UPDATE'),
			       has_table_privilege('qm_readonly', c.oid, 'DELETE'),
			       has_table_privilege('qm_readonly', c.oid, 'TRUNCATE')
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'qm_views'
			  AND c.relkind = 'v'
			ORDER BY c.relname
		`)
		if err != nil {
			t.Fatalf("inspect qm_views metadata: %v", err)
		}
		defer rows.Close()

		count := 0
		for rows.Next() {
			var name, owner string
			var opts []string
			var pubSel, roSel, roIns, roUpd, roDel, roTrunc bool
			if err := rows.Scan(&name, &owner, &opts, &pubSel, &roSel, &roIns, &roUpd, &roDel, &roTrunc); err != nil {
				t.Fatalf("scan view metadata: %v", err)
			}
			count++
			if owner != RoleOwner {
				t.Errorf("view %s owner = %q, want %q", name, owner, RoleOwner)
			}
			if !slices.Contains(opts, "security_barrier=true") {
				t.Errorf("view %s missing security_barrier=true in reloptions %v", name, opts)
			}
			if !slices.Contains(opts, "security_invoker=false") {
				t.Errorf("view %s missing security_invoker=false in reloptions %v", name, opts)
			}
			if pubSel {
				t.Errorf("view %s unexpectedly grants SELECT to PUBLIC", name)
			}
			if !roSel || roIns || roUpd || roDel || roTrunc {
				t.Errorf("view %s qm_readonly privileges unexpected: sel=%v ins=%v upd=%v del=%v trunc=%v",
					name, roSel, roIns, roUpd, roDel, roTrunc)
			}
		}
		if count != len(CuratedViews) {
			t.Fatalf("checked %d views, want %d", count, len(CuratedViews))
		}

		// Verify qm_readonly has zero CREATE on public, zero USAGE on qm_core/qm_auth,
		// no pg_read_all_stats membership, and cannot invoke qm_core.redact_text directly.
		var pubCreate, coreUsage, authUsage, viewsUsage, statsMember bool
		if err := adminDB.Pool().QueryRow(ctx, `
			SELECT has_schema_privilege('qm_readonly', 'public', 'CREATE'),
			       has_schema_privilege('qm_readonly', 'qm_core', 'USAGE'),
			       has_schema_privilege('qm_readonly', 'qm_auth', 'USAGE'),
			       has_schema_privilege('qm_readonly', 'qm_views', 'USAGE'),
			       pg_has_role('qm_readonly', 'pg_read_all_stats', 'MEMBER')
		`).Scan(&pubCreate, &coreUsage, &authUsage, &viewsUsage, &statsMember); err != nil {
			t.Fatalf("check qm_readonly schema privileges: %v", err)
		}
		if pubCreate || coreUsage || authUsage || !viewsUsage || statsMember {
			t.Fatalf("unexpected qm_readonly posture: public_create=%v core=%v auth=%v views=%v stats=%v",
				pubCreate, coreUsage, authUsage, viewsUsage, statsMember)
		}
		if _, err := roDB.Pool().Exec(ctx, `SELECT qm_core.redact_text('abc')`); !isPGCode(err, "42501") {
			t.Fatalf("expected 42501 when qm_readonly calls qm_core.redact_text directly, got %v", err)
		}
	})

	t.Run("security_barrier_blocks_side_channel", func(t *testing.T) {
		// Hidden ephemeral and template rows carry titles matching 'hidden-secret'.
		// With security_barrier=true, Postgres filters them BEFORE running the
		// leaky division-by-zero predicate, so no error occurs and zero hidden rows leak.
		res, err := runner.Query(ctx, `
			SELECT id, title
			FROM tasks_v
			WHERE 1 / CASE WHEN title LIKE '%hidden-secret%' THEN 0 ELSE 1 END = 1
			ORDER BY id
		`, QueryOptions{})
		if err != nil {
			t.Fatalf("security_barrier query failed (side-channel leak?): %v", err)
		}
		for _, row := range res.Rows {
			id := row[0].(string)
			if id == "qm-ephem-1" || id == "qm-tmpl-1" {
				t.Fatalf("tasks_v leaked filtered row %q", id)
			}
		}
		if res.RowCount != 2 {
			t.Fatalf("tasks_v row count = %d, want 2 visible tasks (rows=%v)", res.RowCount, res.Rows)
		}
	})

	t.Run("all_14_views_data_and_redaction", func(t *testing.T) {
		// Query every curated view via unqualified name (proving search_path=qm_views,pg_catalog)
		// and verify zero seeded secrets appear anywhere in any view's serialized output.
		for _, view := range CuratedViews {
			res, err := runner.Query(ctx, "SELECT * FROM "+view, QueryOptions{})
			if err != nil {
				t.Fatalf("SELECT * FROM %s failed: %v", view, err)
			}
			if res.RowCount == 0 {
				t.Errorf("view %s returned 0 rows (expected seeded test data)", view)
			}
			encoded, err := json.Marshal(res)
			if err != nil {
				t.Fatalf("marshal %s result: %v", view, err)
			}
			blob := string(encoded)
			for _, secret := range seedSecrets {
				if strings.Contains(blob, secret) {
					t.Errorf("view %s leaked secret substring %q in output:\n%s", view, secret, blob)
				}
			}
		}

		// Verify tasks_v labels aggregation and visible task fields.
		tasksRes, err := runner.Query(ctx, `SELECT id, status, labels FROM tasks_v ORDER BY id`, QueryOptions{})
		if err != nil {
			t.Fatalf("query tasks_v: %v", err)
		}
		if tasksRes.RowCount != 2 {
			t.Fatalf("tasks_v rows = %d, want 2", tasksRes.RowCount)
		}
		if gotID := tasksRes.Rows[0][0]; gotID != "qm-vis-1" {
			t.Fatalf("tasks_v[0].id = %v, want qm-vis-1", gotID)
		}
		labels, ok := tasksRes.Rows[0][2].([]any)
		if !ok || len(labels) != 2 || labels[0] != "alpha" || labels[1] != "next" {
			t.Fatalf("tasks_v[0].labels = %#v, want [alpha next]", tasksRes.Rows[0][2])
		}

		// Verify task_notes_v preserves benign multiline text while redacting every secret.
		notesRes, err := runner.Query(ctx, `
			SELECT seq, body_redacted FROM task_notes_v WHERE task_id = 'qm-vis-1' ORDER BY seq
		`, QueryOptions{})
		if err != nil {
			t.Fatalf("query task_notes_v: %v", err)
		}
		if notesRes.RowCount != 2 {
			t.Fatalf("task_notes_v rows = %d, want 2", notesRes.RowCount)
		}
		benignNote := notesRes.Rows[0][1].(string)
		wantBenign := "PR: https://github.com/example/repo/pull/42\nAll checks passed cleanly."
		if benignNote != wantBenign {
			t.Fatalf("benign note altered by redact_text:\ngot:  %q\nwant: %q", benignNote, wantBenign)
		}
		redactedNote := notesRes.Rows[1][1].(string)
		if !strings.Contains(redactedNote, "[redacted]") {
			t.Fatalf("expected redacted note to contain [redacted], got %q", redactedNote)
		}
		if !strings.Contains(redactedNote, "https://api.example.com/hook?[redacted]") {
			t.Fatalf("expected URL query string to redact query part only, got %q", redactedNote)
		}

		// Verify redact_text edge cases (two PEM blocks with text between, unclosed
		// trailing PEM block, empty string, NULL, ANSI/bidi removal, and idempotence).
		var twoPEM, unclosedPEM, emptyOut, ansiClean, once, twice string
		var nullOut *string
		if err := adminDB.Pool().QueryRow(ctx, `
			SELECT qm_core.redact_text($1),
			       qm_core.redact_text($2),
			       qm_core.redact_text(''),
			       qm_core.redact_text(NULL),
			       qm_core.redact_text($3),
			       qm_core.redact_text(body),
			       qm_core.redact_text(qm_core.redact_text(body))
			FROM qm_core.task_notes
			WHERE task_id = 'qm-vis-1' AND seq = 2
		`,
			"-----BEGIN RSA PRIVATE KEY-----\nSEC1\n-----END RSA PRIVATE KEY-----\nbetween\n-----BEGIN EC PRIVATE KEY-----\nSEC2\n-----END EC PRIVATE KEY-----",
			"safe prefix\n-----BEGIN PRIVATE KEY-----\nUNCLOSED_SECRET",
			"\x1b[31mcolored\x1b[0m\u202ebidi",
		).Scan(&twoPEM, &unclosedPEM, &emptyOut, &nullOut, &ansiClean, &once, &twice); err != nil {
			t.Fatalf("check redact_text edge cases: %v", err)
		}
		if twoPEM != "[redacted]\nbetween\n[redacted]" {
			t.Errorf("twoPEM = %q, want %q", twoPEM, "[redacted]\\nbetween\\n[redacted]")
		}
		if unclosedPEM != "safe prefix\n[redacted]" {
			t.Errorf("unclosedPEM = %q, want %q", unclosedPEM, "safe prefix\\n[redacted]")
		}
		if emptyOut != "" || nullOut != nil {
			t.Errorf("empty/null redact_text = %q / %v, want '' / nil", emptyOut, nullOut)
		}
		if ansiClean != "coloredbidi" {
			t.Errorf("ansiClean = %q, want %q", ansiClean, "coloredbidi")
		}
		if once != twice {
			t.Fatalf("qm_core.redact_text is not idempotent:\nonce:  %q\ntwice: %q", once, twice)
		}

		// Verify runs_v unions delegation + job cleanly.
		runsRes, err := runner.Query(ctx, `
			SELECT id, run_kind, verb, actor, summary_redacted, duration_seconds
			FROM runs_v ORDER BY run_kind, id
		`, QueryOptions{})
		if err != nil {
			t.Fatalf("query runs_v: %v", err)
		}
		if runsRes.RowCount != 2 {
			t.Fatalf("runs_v row count = %d, want 2", runsRes.RowCount)
		}
		if runsRes.Rows[0][1] != "delegation" || runsRes.Rows[1][1] != "job" || runsRes.Rows[1][3] != "coordinator" {
			t.Fatalf("unexpected runs_v rows: %#v", runsRes.Rows)
		}

		// Verify review_rounds_v finding_count (2 for array, 0 for JSON null) and turnaround_seconds.
		rrRes, err := runner.Query(ctx, `
			SELECT round, finding_count, turnaround_seconds FROM review_rounds_v ORDER BY round
		`, QueryOptions{})
		if err != nil {
			t.Fatalf("query review_rounds_v: %v", err)
		}
		if rrRes.RowCount != 2 {
			t.Fatalf("review_rounds_v row count = %d, want 2", rrRes.RowCount)
		}
		if rrRes.Rows[0][1] != int64(2) || rrRes.Rows[0][2] != int64(120) {
			t.Fatalf("review_rounds_v round 1 = %#v, want finding_count=2 turnaround=120", rrRes.Rows[0])
		}
		if rrRes.Rows[1][1] != int64(0) {
			t.Fatalf("review_rounds_v round 2 (JSON null) finding_count = %#v, want 0", rrRes.Rows[1][1])
		}

		// Verify authority_summary_v returns coarse counts only (open_decisions=1, pending_obligations=1).
		authRes, err := runner.Query(ctx, `
			SELECT installation_id, mode, barrier_state, commit_pos, fence_term,
			       continuity_proved, open_decisions, pending_obligations
			FROM authority_summary_v
		`, QueryOptions{})
		if err != nil {
			t.Fatalf("query authority_summary_v: %v", err)
		}
		if authRes.RowCount != 1 {
			t.Fatalf("authority_summary_v rows = %d, want 1", authRes.RowCount)
		}
		row := authRes.Rows[0]
		if row[0] != pg.installationID || row[1] != "local_store" || row[2] != "active" ||
			row[3] != int64(5) || row[4] != int64(2) || row[5] != true ||
			row[6] != int64(1) || row[7] != int64(1) {
			t.Fatalf("unexpected authority_summary_v row: %#v", row)
		}
	})

	t.Run("negative_privileges_and_role_enforcement", func(t *testing.T) {
		// QueryRunner refuses any *DB not authenticated as qm_readonly.
		for _, pair := range []struct {
			name string
			db   *DB
		}{
			{"admin", adminDB},
			{RoleApp, appDB},
			{RoleWorker, workerDB},
			{RoleAuthority, authDB},
		} {
			if _, err := NewQueryRunner(pair.db); !errors.Is(err, ErrQueryRoleViolation) {
				t.Errorf("NewQueryRunner(%s) = %v, want ErrQueryRoleViolation", pair.name, err)
			}
		}

		// Direct qm_readonly connection cannot SELECT base tables, write through views,
		// create temp/public objects, escalate roles, or raise temp_file_limit.
		directForbidden := []struct {
			name string
			sql  string
		}{
			{"select qm_core.tasks", `SELECT * FROM qm_core.tasks`},
			{"select qm_core.task_notes", `SELECT * FROM qm_core.task_notes`},
			{"select qm_core.events", `SELECT * FROM qm_core.events`},
			{"select qm_core.tap_used_nonces", `SELECT * FROM qm_core.tap_used_nonces`},
			{"select qm_core.store_identity", `SELECT * FROM qm_core.store_identity`},
			{"select qm_core.jobs", `SELECT * FROM qm_core.jobs`},
			{"select qm_core.autonomy_config", `SELECT * FROM qm_core.autonomy_config`},
			{"select qm_auth.installations", `SELECT * FROM qm_auth.installations`},
			{"select qm_auth.challenges", `SELECT * FROM qm_auth.challenges`},
			{"select qm_auth.decisions", `SELECT * FROM qm_auth.decisions`},
			{"select qm_auth.receipts", `SELECT * FROM qm_auth.receipts`},
			{"select qm_auth.obligations", `SELECT * FROM qm_auth.obligations`},
			{"select qm_auth.close_proofs", `SELECT * FROM qm_auth.close_proofs`},
			{"select qm_auth.idempotency_keys", `SELECT * FROM qm_auth.idempotency_keys`},
			{"insert via view", `INSERT INTO qm_views.memories_v (key, value_redacted, updated_by, updated_at) VALUES ('bad', 'x', 'ro', now())`},
			{"update via view", `UPDATE qm_views.review_loops_v SET state = 'can_merge'`},
			{"delete via view", `DELETE FROM qm_views.tasks_v`},
			{"drop view", `DROP VIEW qm_views.tasks_v`},
			{"create view in qm_views", `CREATE VIEW qm_views.evil_v AS SELECT 1`},
			{"create table in public", `CREATE TABLE public.ro_should_fail (id int)`},
			{"create temp table", `CREATE TEMP TABLE ro_temp_fail (id int)`},
			{"set role qm_owner", `SET ROLE qm_owner`},
			{"set role qm_app", `SET ROLE qm_app`},
			{"set role qm_worker", `SET ROLE qm_worker`},
			{"set role qm_authority", `SET ROLE qm_authority`},
			{"set role qm_backup", `SET ROLE qm_backup`},
			{"raise temp_file_limit", `SET temp_file_limit = '1GB'`},
		}
		for _, tc := range directForbidden {
			if _, err := roDB.Pool().Exec(ctx, tc.sql); err == nil {
				t.Errorf("direct qm_readonly unexpectedly succeeded: %s", tc.name)
			}
		}

		// Even if a session flips default_transaction_read_only=off, Postgres
		// privileges still block every base read, write, DDL, and temp table.
		conn, err := roDB.Pool().Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire qm_readonly conn: %v", err)
		}
		if _, err := conn.Exec(ctx, `SET default_transaction_read_only = off`); err != nil {
			conn.Release()
			t.Fatalf("SET default_transaction_read_only = off: %v", err)
		}
		for _, tc := range []struct {
			name string
			sql  string
		}{
			{"base core read", `SELECT * FROM qm_core.tasks`},
			{"base auth read", `SELECT * FROM qm_auth.challenges`},
			{"view delete", `DELETE FROM qm_views.tasks_v`},
			{"view update", `UPDATE qm_views.review_loops_v SET state = 'can_merge'`},
			{"temp table", `CREATE TEMP TABLE ro_temp_bypass (id int)`},
			{"public table", `CREATE TABLE public.ro_pub_bypass (id int)`},
		} {
			if _, err := conn.Exec(ctx, tc.sql); err == nil {
				t.Errorf("qm_readonly bypassed after default_transaction_read_only=off: %s", tc.name)
			}
		}
		if _, err := conn.Exec(ctx, `RESET default_transaction_read_only`); err != nil {
			_ = conn.Conn().Close(ctx)
		}
		conn.Release()

		// Through QueryRunner: writes, locking clauses, base-table reads, and
		// multi-statement attempts all fail closed.
		runnerForbidden := []struct {
			name    string
			sql     string
			wantErr error
		}{
			{"direct base core table", `SELECT * FROM qm_core.tasks`, store.ErrUnauthorized},
			{"direct base auth table", `SELECT * FROM qm_auth.challenges`, store.ErrUnauthorized},
			{"direct nonces table", `SELECT * FROM qm_core.tap_used_nonces`, store.ErrUnauthorized},
			{"insert statement", `INSERT INTO memories_v VALUES ('k', 'v', 'a', now())`, ErrQueryNotReadOnly},
			{"set timeout bypass", `SET statement_timeout = '1h'`, ErrQueryNotReadOnly},
			{"multi statement", `SELECT 1; SELECT 2`, ErrQueryNotReadOnly},
			{"data-modifying CTE", `WITH d AS (DELETE FROM tasks_v RETURNING id) SELECT * FROM d`, store.ErrReadOnly},
			{"select for update", `SELECT id FROM tasks_v FOR UPDATE`, store.ErrUnauthorized},
			{"explain analyze delete", `EXPLAIN ANALYZE DELETE FROM tasks_v`, store.ErrUnauthorized},
			{"explain insert base table", `EXPLAIN INSERT INTO qm_core.tasks (id, title) VALUES ('x', 'y')`, store.ErrUnauthorized},
		}
		for _, tc := range runnerForbidden {
			if _, err := runner.Query(ctx, tc.sql, QueryOptions{}); !errors.Is(err, tc.wantErr) {
				t.Errorf("QueryRunner(%s) = %v, want %v", tc.name, err, tc.wantErr)
			}
		}

		// Session-scoped set_config attempts inside SELECT cannot weaken future
		// queries on the pooled connection (RESET ALL restores role defaults) and
		// cannot bypass client-side context timeout.
		if _, err := runner.Query(ctx, `
			SELECT set_config('statement_timeout', '1h', false),
			       set_config('default_transaction_read_only', 'off', false)
		`, QueryOptions{}); err != nil {
			t.Fatalf("set_config probe query: %v", err)
		}
		postRes, err := runner.Query(ctx, `
			SELECT current_setting('default_transaction_read_only'),
			       current_setting('transaction_read_only'),
			       current_setting('statement_timeout')
		`, QueryOptions{})
		if err != nil {
			t.Fatalf("post-set_config check failed: %v", err)
		}
		if postRes.Rows[0][0] != "on" || postRes.Rows[0][1] != "on" || postRes.Rows[0][2] != "5s" {
			t.Fatalf("session GUC leaked across pooled queries: %#v", postRes.Rows[0])
		}
		if _, err := runner.Query(ctx, `
			SELECT set_config('statement_timeout', '1h', false), pg_sleep(2)
		`, QueryOptions{Timeout: 200 * time.Millisecond}); !errors.Is(err, ErrQueryTimeout) {
			t.Fatalf("client deadline failed to stop set_config statement_timeout bypass: %v", err)
		}

		// Valid CTE, EXPLAIN, duplicate column names, and diverse PG types serialize cleanly.
		typeRes, err := runner.Query(ctx, `
			SELECT 1::int AS dup,
			       2::int AS dup,
			       3.14159::numeric AS dec,
			       'NaN'::numeric AS nan_num,
			       'Infinity'::float8 AS inf_f,
			       INTERVAL '2 hours 30 minutes' AS dur,
			       DATE '2026-12-10' AS day,
			       '01234567-89ab-cdef-0123-456789abcdef'::uuid AS uid,
			       E'\\xdeadbeef'::bytea AS raw_bytes,
			       ARRAY['a','b']::text[] AS arr,
			       '{"k":1}'::jsonb AS obj,
			       NULL::text AS empty
		`, QueryOptions{})
		if err != nil {
			t.Fatalf("diverse types query failed: %v", err)
		}
		if len(typeRes.Columns) != 12 || typeRes.Columns[0] != "dup" || typeRes.Columns[1] != "dup" {
			t.Fatalf("unexpected columns: %v", typeRes.Columns)
		}
		if _, err := json.Marshal(typeRes); err != nil {
			t.Fatalf("json.Marshal(diverse types) failed: %v", err)
		}
		if gotUID := typeRes.Rows[0][7]; gotUID != "01234567-89ab-cdef-0123-456789abcdef" {
			t.Fatalf("uuid = %#v, want formatted uuid string", gotUID)
		}
		if gotDay := typeRes.Rows[0][6]; gotDay != "2026-12-10" {
			t.Fatalf("date = %#v, want 2026-12-10", gotDay)
		}

		expRes, err := runner.Query(ctx, `EXPLAIN SELECT id FROM tasks_v`, QueryOptions{})
		if err != nil {
			t.Fatalf("EXPLAIN query failed: %v", err)
		}
		if expRes.RowCount == 0 {
			t.Fatalf("EXPLAIN returned 0 plan lines")
		}
	})

	t.Run("statement_timeout_enforcement", func(t *testing.T) {
		// 1. Short query timeout enforced inside BEGIN READ ONLY.
		start := time.Now()
		_, err := runner.Query(ctx, `SELECT pg_sleep(3)`, QueryOptions{Timeout: 200 * time.Millisecond})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrQueryTimeout) {
			t.Fatalf("expected ErrQueryTimeout for pg_sleep(3) with 200ms timeout, got %v", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("200ms statement_timeout took too long: %s", elapsed)
		}

		// 2. Role-level qm_readonly statement_timeout ('5s') enforced by PostgreSQL
		// itself even on a direct connection with a generous client context.
		var roleTimeout string
		if err := roDB.Pool().QueryRow(ctx, `SHOW statement_timeout`).Scan(&roleTimeout); err != nil {
			t.Fatalf("SHOW statement_timeout: %v", err)
		}
		if roleTimeout != "5s" {
			t.Fatalf("qm_readonly statement_timeout = %q, want 5s", roleTimeout)
		}
		longCtx, longCancel := context.WithTimeout(ctx, 15*time.Second)
		defer longCancel()
		start = time.Now()
		_, err = roDB.Pool().Exec(longCtx, `SELECT pg_sleep(8)`)
		elapsed = time.Since(start)
		if !isPGCode(err, "57014") {
			t.Fatalf("expected SQLSTATE 57014 from qm_readonly 5s statement_timeout, got %v", err)
		}
		if elapsed < 4*time.Second || elapsed > 8*time.Second {
			t.Fatalf("expected ~5s role statement_timeout, elapsed=%s", elapsed)
		}
	})

	t.Run("row_limit_and_256kib_byte_cap", func(t *testing.T) {
		// Default limit caps at 200 rows.
		res200, err := runner.Query(ctx, `SELECT g FROM generate_series(1, 500) AS g`, QueryOptions{})
		if err != nil {
			t.Fatalf("default row cap query failed: %v", err)
		}
		if res200.RowCount != DefaultQueryRowLimit || !res200.Truncated || res200.TruncatedReason != QueryTruncatedRowLimit {
			t.Fatalf("unexpected default row cap result: count=%d trunc=%v reason=%q",
				res200.RowCount, res200.Truncated, res200.TruncatedReason)
		}

		// Explicit limit up to 1000 returns all 500 rows untruncated.
		res500, err := runner.Query(ctx, `SELECT g FROM generate_series(1, 500) AS g`, QueryOptions{Limit: MaxQueryRowLimit})
		if err != nil {
			t.Fatalf("max row limit query failed: %v", err)
		}
		if res500.RowCount != 500 || res500.Truncated || res500.TruncatedReason != "" {
			t.Fatalf("unexpected 500-row result: count=%d trunc=%v reason=%q",
				res500.RowCount, res500.Truncated, res500.TruncatedReason)
		}

		// Cursor stops transmitting rows early on large scans.
		start := time.Now()
		resLarge, err := runner.Query(ctx, `SELECT g FROM generate_series(1, 50000) AS g`, QueryOptions{Limit: 25})
		if err != nil {
			t.Fatalf("large scan cursor cap failed: %v", err)
		}
		if resLarge.RowCount != 25 || !resLarge.Truncated || resLarge.TruncatedReason != QueryTruncatedRowLimit {
			t.Fatalf("unexpected large scan result: count=%d trunc=%v reason=%q",
				resLarge.RowCount, resLarge.Truncated, resLarge.TruncatedReason)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("cursor cap on 50k-row scan was unexpectedly slow: %s", time.Since(start))
		}

		// Runaway spill exceeding qm_readonly's 64MB temp_file_limit fails closed (SQLSTATE 53400).
		if _, err := runner.Query(ctx, `
			SELECT g, repeat('y', 100) FROM generate_series(1, 1500000) AS g ORDER BY 2, 1
		`, QueryOptions{Limit: 10}); !isPGCode(err, "53400") && !errors.Is(err, ErrQueryTimeout) {
			t.Fatalf("expected temp_file_limit (53400) or statement_timeout on runaway sort, got %v", err)
		}

		// 256 KiB serialized byte cap truncates wide rows safely.
		resWide, err := runner.Query(ctx, `
			SELECT g, repeat('x', 4000) AS pad FROM generate_series(1, 200) AS g
		`, QueryOptions{Limit: 200})
		if err != nil {
			t.Fatalf("wide row byte cap query failed: %v", err)
		}
		if !resWide.Truncated || resWide.TruncatedReason != QueryTruncatedByteLimit {
			t.Fatalf("expected byte_limit truncation, got count=%d trunc=%v reason=%q",
				resWide.RowCount, resWide.Truncated, resWide.TruncatedReason)
		}
		if resWide.RowCount == 0 || resWide.RowCount >= 200 {
			t.Fatalf("expected partial rows under 256 KiB cap, got %d", resWide.RowCount)
		}
		encoded, err := json.Marshal(resWide)
		if err != nil {
			t.Fatalf("marshal wide result: %v", err)
		}
		if len(encoded) > DefaultQueryMaxBytes {
			t.Fatalf("serialized result %d bytes exceeds %d byte cap", len(encoded), DefaultQueryMaxBytes)
		}

		// Single row exceeding 256 KiB returns 0 rows with byte_limit truncation.
		resOversize, err := runner.Query(ctx, `SELECT repeat('z', 300000) AS big`, QueryOptions{})
		if err != nil {
			t.Fatalf("single oversized row query failed: %v", err)
		}
		if resOversize.RowCount != 0 || !resOversize.Truncated || resOversize.TruncatedReason != QueryTruncatedByteLimit {
			t.Fatalf("unexpected oversized row result: count=%d trunc=%v reason=%q",
				resOversize.RowCount, resOversize.Truncated, resOversize.TruncatedReason)
		}
		encodedOver, err := json.Marshal(resOversize)
		if err != nil {
			t.Fatalf("marshal oversized result: %v", err)
		}
		if len(encodedOver) > DefaultQueryMaxBytes {
			t.Fatalf("oversized result %d bytes exceeds %d byte cap", len(encodedOver), DefaultQueryMaxBytes)
		}
	})
}

// seedViewsTestData populates all tables backing the 14 curated views plus
// excluded tables and returns secret marker strings that must never appear in
// any qm_views.* query output.
func seedViewsTestData(t *testing.T, ctx context.Context, pg *ephemeralPG, adminDB, appDB, workerDB, authDB *DB) []string {
	t.Helper()

	const (
		pemSecret      = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjSECRET"
		querySecret    = "qs_secret_987654"
		userInfoSecret = "uinfo_pw_987654"
		connSecret     = "pgconn_pw_987654"
		tapSecret      = "tap_secret_token_987654"
		tailnetHost    = "workstation-01.tail9999.ts.net"
		tailnetIP      = "100.64.99.88:8443"
		tailnetV6      = "fd7a:115c:a1e0::99"
		bearerSecret   = "bearer_super_secret_987654"
		cookieSecret   = "cookie_sid_secret_987654"
		cliSecret      = "cli_flag_secret_987654"
		curlSecret     = "curl_basic_secret_987654"
		ghToken        = "ghp_1234567890abcdefSECRET"
		skToken        = "sk-proj-abcdefghijklSECRET"
		awsKey         = "AKIAIOSFODNN7EXAMPLE"
		jwtSecret      = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJzZWNyZXQifQ.sig_secret_987654"
		curSecret      = "cur1.abcdefghijklmnopqrstuvwxyz123456"
		hmacSecret     = "payloadpart1234567890.hmacsignature0123456789abcdef01234567"
		kvSecret       = "kv_secret_value_987654"
		eventSecret    = "event_payload_secret_987654"
		tapNonce       = "tap_used_nonce_secret_987654"
		authNonce      = "auth_challenge_nonce_987654"
		idemSecret     = "auth_idempotency_resp_secret_987654"
		jobReqSecret   = "job_request_secret_987654"
		verifSecret    = "verifier_context_secret_987654"
		actionSecret   = "distill_action_secret_987654"
		frictionSecret = "friction_raw_secret_987654"
	)

	// Tasks (2 visible + 1 ephemeral + 1 template) and labels/dependencies.
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, status, priority, assignee, ephemeral, is_template) VALUES
			('qm-vis-1', 'Visible open task', 'open', 1, 'worker-a', false, false),
			('qm-vis-2', 'Visible active task', 'in_progress', 2, 'worker-b', false, false),
			('qm-ephem-1', 'ephemeral-hidden-secret', 'open', 2, '', true, false),
			('qm-tmpl-1', 'template-hidden-secret', 'open', 2, '', false, true);
		INSERT INTO qm_core.task_labels (task_id, label) VALUES
			('qm-vis-1', 'next'),
			('qm-vis-1', 'alpha');
		INSERT INTO qm_core.task_dependencies (task_id, depends_on_task_id, dep_type)
		VALUES ('qm-vis-2', 'qm-vis-1', 'blocks');
		INSERT INTO qm_core.task_dependencies (task_id, depends_on_external, dep_type)
		VALUES ('qm-vis-1', 'ext:pr#99', 'related');
	`); err != nil {
		t.Fatalf("seed tasks/labels/deps: %v", err)
	}

	secretBlob := strings.Join([]string{
		"-----BEGIN RSA PRIVATE KEY-----\n" + pemSecret + "\n-----END RSA PRIVATE KEY-----",
		"hook https://api.example.com/hook?sig=" + querySecret + "&exp=1",
		"repo https://alice:" + userInfoSecret + "@example.com/repo.git",
		"db postgres://admin:" + connSecret + "@db.internal:5432/prod",
		"tap link: https://box.example.com/tap/" + tapSecret,
		"tailnet " + tailnetHost + "/inbox/plan/x and " + tailnetIP + "/tap/y and https://[" + tailnetV6 + "]:8443/z",
		"Authorization: Bearer " + bearerSecret,
		"Cookie: session=" + cookieSecret + "; theme=dark",
		"cmd --token=" + cliSecret + " curl -u bob:" + curlSecret,
		"tokens " + ghToken + " " + skToken + " " + awsKey,
		"jwt " + jwtSecret + " cursor " + curSecret + " signed " + hmacSecret,
		"api_key=" + kvSecret,
		"\x1b[31mcolored\x1b[0m\u202ebidi",
	}, "\n")

	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.task_notes (task_id, seq, actor, body) VALUES
			('qm-vis-1', 1, 'worker-a', $1),
			('qm-vis-1', 2, 'worker-a', $2)
	`,
		"PR: https://github.com/example/repo/pull/42\nAll checks passed cleanly.",
		secretBlob,
	); err != nil {
		t.Fatalf("seed notes: %v", err)
	}
	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.memories (key, value, updated_by) VALUES
			('mem-secret', $1, 'worker-a')
	`, "remember token="+kvSecret+" url https://example.com/x?k="+querySecret); err != nil {
		t.Fatalf("seed memories: %v", err)
	}

	// Operational tables: delegations, jobs, review loops/rounds, friction, distill,
	// journal, events, verify marks, source health, tap nonces.
	opSeeds := []struct {
		name string
		sql  string
		args []any
	}{
		{
			"delegations",
			`INSERT INTO qm_core.delegations (id, goal, task_id, created_by, state, summary, created_at, finished_at)
			 VALUES ('dlg-1', 'ship', 'qm-vis-1', 'desk', 'done', $1, now() - interval '60 seconds', now())`,
			[]any{"done with Bearer " + bearerSecret},
		},
		{
			"jobs",
			`INSERT INTO qm_core.jobs (id, client_key, verb, target, task_id, request_json, state, created_at, finished_at)
			 VALUES ('job-1', 'ck-1', 'DISPATCH', 'qm-vis-1', 'qm-vis-1', $1::jsonb, 'done', now() - interval '30 seconds', now())`,
			[]any{`{"by":"coordinator","secret":"` + jobReqSecret + `"}`},
		},
		{
			"review_loops",
			`INSERT INTO qm_core.review_loops (task_id, reviewer_task_id, reviewer_role, state, current_round, max_rounds, last_head_sha, passed_head_sha)
			 VALUES ('qm-vis-1', 'qm-vis-2', 'reviewer', 'can_merge', 2, 3, repeat('a', 40), repeat('b', 40))`,
			nil,
		},
		{
			"review_rounds",
			`INSERT INTO qm_core.review_rounds (task_id, round, head_sha, pr_url, reviewer_role, requested_at, verdict, findings_json, verdict_at)
			 VALUES
			 	('qm-vis-1', 1, repeat('a', 40), 'https://github.com/example/repo/pull/42', 'reviewer',
			 	 now() - interval '120 seconds', 'cannot_merge', '[{"id":1},{"id":2}]'::jsonb, now()),
			 	('qm-vis-1', 2, repeat('b', 40), 'https://github.com/example/repo/pull/42', 'reviewer',
			 	 now() - interval '60 seconds', 'can_merge', 'null'::jsonb, now())`,
			nil,
		},
		{
			"friction_reports",
			`INSERT INTO qm_core.friction_reports (category, summary, detail, tool, task_id, role, source, fingerprint)
			 VALUES ('tooling', $1, 'token=' || $2, 'go test', 'qm-vis-1', 'implementer', 'cli', 'fr-0123456789ab')`,
			[]any{"slow test with https://example.com/ci?token=" + frictionSecret, frictionSecret},
		},
		{
			"distill_proposals",
			`INSERT INTO qm_core.distill_proposals (id, kind, status, class, signal, normalized_key, summary, occurrences, first_seen, last_seen, source_tasks, action_json)
			 VALUES ('prop-1', 'memory', 'pending', 2, 'repeated_note', 'norm-1', $1, 3, now() - interval '1 day', now(), ARRAY['qm-vis-1'], $2::jsonb)`,
			[]any{"proposal with password=" + kvSecret, `{"secret":"` + actionSecret + `"}`},
		},
		{
			"journal_entries",
			`INSERT INTO qm_core.journal_entries (kind, task_id, class, action, amount, pass, text, verifier_context)
			 VALUES ('check', 'qm-vis-1', 2, 'push', '', true, $1, $2)`,
			[]any{"audit entry Authorization: Bearer " + bearerSecret, verifSecret},
		},
		{
			"events",
			`INSERT INTO qm_core.events (lineage, epoch, kind, task_id, run_id, actor, payload)
			 VALUES ($1, 'ep-1', 'run.done', 'qm-vis-1', 'dlg-1', 'coordinator', $2::jsonb)`,
			[]any{pg.historyLineage, `{"secret_nonce":"` + eventSecret + `"}`},
		},
		{
			"verify_marks",
			`INSERT INTO qm_core.verify_marks (task_id, task_updated_at, main_head_sha, line, acted, rejected_count, full_at, checked_at)
			 VALUES ('qm-vis-1', now(), repeat('c', 40), $1, 'kept', 0, now(), now())`,
			[]any{"checked https://example.com/check?key=" + querySecret},
		},
		{
			"source_health",
			`INSERT INTO qm_core.source_health (source, state, last_ok_at, last_error_at, last_error, consecutive_failures, bookmark_frozen)
			 VALUES ('github', 'degraded', now() - interval '1 hour', now(), $1, 2, false)`,
			[]any{"GET https://api.example.com/status?api_key=" + querySecret + " failed"},
		},
		{
			"tap_used_nonces",
			`INSERT INTO qm_core.tap_used_nonces (nonce, expires_at) VALUES ($1, now() + interval '1 hour')`,
			[]any{tapNonce},
		},
	}
	for _, s := range opSeeds {
		if _, err := appDB.Pool().Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %s: %v", s.name, err)
		}
	}

	// Authority tables: installation, open+answered decisions, pending+resolved obligations,
	// challenge with secret nonce, idempotency_keys with secret response_json.
	authSeeds := []struct {
		name string
		sql  string
		args []any
	}{
		{
			"installations",
			`INSERT INTO qm_auth.installations (installation_id, history_lineage, epoch, mode, fence_term, commit_pos, barrier_state, continuity_proved, state_root)
			 VALUES ($1, $2, 1, 'local_store', 2, 5, 'active', true, 'root-5')`,
			[]any{pg.installationID, pg.historyLineage},
		},
		{
			"decisions",
			`INSERT INTO qm_auth.decisions (decision_id, rev, task_id, task_incarnation, target_ref, target_attempt, target_cancel_gen, auth_digest, state, owner_actor, allowed_text_mode, class)
			 VALUES
			 	('dec-open', 1, 'qm-vis-1', 1, 'run-1', 1, 0, 'dig-1', 'open', 'operator', 'none', 4),
			 	('dec-ans',  1, 'qm-vis-1', 1, 'run-1', 1, 0, 'dig-2', 'answered', 'operator', 'none', 4)`,
			nil,
		},
		{
			"obligations",
			`INSERT INTO qm_auth.obligations (obligation_id, task_id, task_incarnation, kind, state, issuer, target_ref, command_digest)
			 VALUES
			 	('obl-pend', 'qm-vis-1', 1, 'human_command', 'pending', 'worker', 'run-1', 'cmd-1'),
			 	('obl-done', 'qm-vis-1', 1, 'human_command', 'resolved', 'worker', 'run-1', 'cmd-2')`,
			nil,
		},
		{
			"challenges",
			`INSERT INTO qm_auth.challenges (challenge_id, scope, nonce, channel_mechanism, operator_channel_id, issued_at, expires_at, installation_id, history_lineage, task_id, task_incarnation, bindings_json)
			 VALUES ('chal-1', 'human_choice', $3, 'tap', 'chan-1', now(), now() + interval '10 minutes', $1, $2, 'qm-vis-1', 1, '{"secret":"hidden"}'::jsonb)`,
			[]any{pg.installationID, pg.historyLineage, authNonce},
		},
		{
			"idempotency_keys",
			`INSERT INTO qm_auth.idempotency_keys (key_hash, lineage, principal_id, family, client_key, request_digest, state, response_json)
			 VALUES ('kh-1', $1, 'p1', 'wait', 'ck-auth-1', 'rd-1', 'done', $2::jsonb)`,
			[]any{pg.historyLineage, `{"secret":"` + idemSecret + `"}`},
		},
	}
	for _, s := range authSeeds {
		if _, err := authDB.Pool().Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed qm_auth.%s: %v", s.name, err)
		}
	}

	_ = adminDB // kept in signature for symmetry
	return []string{
		pemSecret,
		querySecret,
		userInfoSecret,
		connSecret,
		tapSecret,
		tailnetHost,
		tailnetIP,
		tailnetV6,
		bearerSecret,
		cookieSecret,
		cliSecret,
		curlSecret,
		ghToken,
		skToken,
		awsKey,
		jwtSecret,
		curSecret,
		hmacSecret,
		kvSecret,
		eventSecret,
		tapNonce,
		authNonce,
		idemSecret,
		jobReqSecret,
		verifSecret,
		actionSecret,
		frictionSecret,
		"ephemeral-hidden-secret",
		"template-hidden-secret",
	}
}
