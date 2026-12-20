package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func TestLoadMigrationsValid(t *testing.T) {
	migs, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations failed: %v", err)
	}
	if len(migs) < 4 {
		t.Fatalf("expected at least 4 embedded migrations, got %d", len(migs))
	}
	for i, m := range migs {
		if m.Version != i+1 {
			t.Errorf("migration[%d].Version = %d, want %d", i, m.Version, i+1)
		}
		if m.Name == "" || strings.HasSuffix(m.Name, ".sql") {
			t.Errorf("migration[%d].Name = %q, want non-empty slug without .sql", i, m.Name)
		}
		if len(m.Checksum) != 64 {
			t.Errorf("migration[%d].Checksum len = %d, want 64", i, len(m.Checksum))
		}
		if strings.TrimSpace(m.SQL) == "" {
			t.Errorf("migration[%d].SQL is empty", i)
		}
	}
}

func TestLoadMigrationsRejectsInvalidFS(t *testing.T) {
	cases := []struct {
		name  string
		files fstest.MapFS
	}{
		{
			name:  "empty dir",
			files: fstest.MapFS{},
		},
		{
			name: "bad filename",
			files: fstest.MapFS{
				"migrations/bad.sql": {Data: []byte("SELECT 1;")},
			},
		},
		{
			name: "duplicate version",
			files: fstest.MapFS{
				"migrations/0001_a.sql": {Data: []byte("SELECT 1;")},
				"migrations/0001_b.sql": {Data: []byte("SELECT 2;")},
			},
		},
		{
			name: "version gap",
			files: fstest.MapFS{
				"migrations/0001_a.sql": {Data: []byte("SELECT 1;")},
				"migrations/0003_c.sql": {Data: []byte("SELECT 3;")},
			},
		},
		{
			name: "empty file",
			files: fstest.MapFS{
				"migrations/0001_empty.sql": {Data: []byte("   \n\t ")},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.files) == 0 {
				tc.files = fstest.MapFS{"migrations/readme.txt": {Data: []byte("ignored")}}
			}
			_, err := loadMigrationsFromFS(tc.files, "migrations")
			if !errors.Is(err, ErrMigrationDirty) {
				t.Fatalf("expected ErrMigrationDirty, got %v", err)
			}
		})
	}
}

func TestEvaluateDurabilityMatrix(t *testing.T) {
	baseSnap := func() DurabilitySnapshot {
		return DurabilitySnapshot{
			FSync:                "on",
			SynchronousCommit:    "on",
			FullPageWrites:       "on",
			DataChecksums:        "on",
			ServerVersionNum:     180007,
			ServerVersion:        "18.7",
			ListenAddresses:      "",
			DataDirectory:        "/tmp/qm-pgdata",
			DatabaseComment:      IdentityCommentPrefix + "inst-1",
			HasStoreIdentity:     true,
			CanReadStoreIdentity: true,
			IdentityRowCount:     1,
			InstallationID:       "inst-1",
			HistoryLineage:       "lin-1",
			SchemaEpoch:          1,
			CurrentUser:          RoleApp,
		}
	}
	baseCfg := func() Config {
		return Config{
			ExpectedInstallationID: "inst-1",
			ExpectedHistoryLineage: "lin-1",
			ExpectedPGData:         "/tmp/qm-pgdata",
		}
	}

	if err := EvaluateDurability(baseSnap(), baseCfg()); err != nil {
		t.Fatalf("healthy snapshot rejected: %v", err)
	}

	for _, sc := range []string{"on", "remote_write", "remote_apply"} {
		s := baseSnap()
		s.SynchronousCommit = sc
		if err := EvaluateDurability(s, baseCfg()); err != nil {
			t.Errorf("synchronous_commit=%q should pass, got %v", sc, err)
		}
	}

	// qm_readonly fallback to database_comment passes when RequireIdentityTable=false.
	roSnap := baseSnap()
	roSnap.CurrentUser = RoleReadOnly
	roSnap.CanReadStoreIdentity = false
	roSnap.InstallationID = ""
	roSnap.HistoryLineage = ""
	roSnap.IdentityRowCount = 0
	roCfg := baseCfg()
	roCfg.ExpectedHistoryLineage = ""
	if err := EvaluateDurability(roSnap, roCfg); err != nil {
		t.Fatalf("qm_readonly database_comment fallback should pass: %v", err)
	}
	roCfg.RequireIdentityTable = true
	if err := EvaluateDurability(roSnap, roCfg); !errors.Is(err, ErrForeignInstance) {
		t.Fatalf("qm_readonly with RequireIdentityTable=true should fail with ErrForeignInstance, got %v", err)
	}

	// Empty store_identity (0 rows, e.g. right after Migrate before EnsureIdentity)
	// falls back to database_comment when RequireIdentityTable=false, fails closed
	// when RequireIdentityTable=true or when database_comment is absent.
	emptyIDSnap := baseSnap()
	emptyIDSnap.IdentityRowCount = 0
	emptyIDSnap.InstallationID = ""
	emptyIDSnap.HistoryLineage = ""
	emptyIDCfg := baseCfg()
	emptyIDCfg.ExpectedHistoryLineage = ""
	if err := EvaluateDurability(emptyIDSnap, emptyIDCfg); err != nil {
		t.Fatalf("empty store_identity with valid database_comment should pass when RequireIdentityTable=false: %v", err)
	}
	emptyIDCfg.RequireIdentityTable = true
	if err := EvaluateDurability(emptyIDSnap, emptyIDCfg); !errors.Is(err, ErrForeignInstance) {
		t.Fatalf("empty store_identity with RequireIdentityTable=true must fail with ErrForeignInstance, got %v", err)
	}
	emptyIDSnap.DatabaseComment = ""
	emptyIDCfg.RequireIdentityTable = false
	if err := EvaluateDurability(emptyIDSnap, emptyIDCfg); !errors.Is(err, ErrForeignInstance) {
		t.Fatalf("empty store_identity with missing database_comment must fail with ErrForeignInstance, got %v", err)
	}

	failCases := []struct {
		name        string
		mutateSnap  func(*DurabilitySnapshot)
		mutateCfg   func(*Config)
		wantForeign bool
	}{
		{
			name:       "fsync off",
			mutateSnap: func(s *DurabilitySnapshot) { s.FSync = "off" },
		},
		{
			name:       "synchronous_commit off",
			mutateSnap: func(s *DurabilitySnapshot) { s.SynchronousCommit = "off" },
		},
		{
			name:       "synchronous_commit local",
			mutateSnap: func(s *DurabilitySnapshot) { s.SynchronousCommit = "local" },
		},
		{
			name:       "full_page_writes off",
			mutateSnap: func(s *DurabilitySnapshot) { s.FullPageWrites = "off" },
		},
		{
			name:       "data_checksums off",
			mutateSnap: func(s *DurabilitySnapshot) { s.DataChecksums = "off" },
		},
		{
			name:       "server_version too old",
			mutateSnap: func(s *DurabilitySnapshot) { s.ServerVersionNum = 150009; s.ServerVersion = "15.9" },
		},
		{
			name:       "wildcard star listen",
			mutateSnap: func(s *DurabilitySnapshot) { s.ListenAddresses = "*" },
		},
		{
			name:       "wildcard 0.0.0.0 listen",
			mutateSnap: func(s *DurabilitySnapshot) { s.ListenAddresses = "100.64.0.1, 0.0.0.0" },
		},
		{
			name:       "wildcard ipv6 :: listen",
			mutateSnap: func(s *DurabilitySnapshot) { s.ListenAddresses = "::" },
		},
		{
			name:        "pgdata mismatch",
			mutateSnap:  func(s *DurabilitySnapshot) { s.DataDirectory = "/var/lib/foreign" },
			wantForeign: true,
		},
		{
			name:        "store_identity installation mismatch",
			mutateSnap:  func(s *DurabilitySnapshot) { s.InstallationID = "other-inst" },
			wantForeign: true,
		},
		{
			name:        "store_identity lineage mismatch",
			mutateSnap:  func(s *DurabilitySnapshot) { s.HistoryLineage = "other-lin" },
			wantForeign: true,
		},
		{
			name: "missing database comment when identity table absent",
			mutateSnap: func(s *DurabilitySnapshot) {
				s.HasStoreIdentity = false
				s.CanReadStoreIdentity = false
				s.DatabaseComment = ""
			},
			wantForeign: true,
		},
	}
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			s := baseSnap()
			c := baseCfg()
			if tc.mutateSnap != nil {
				tc.mutateSnap(&s)
			}
			if tc.mutateCfg != nil {
				tc.mutateCfg(&c)
			}
			err := EvaluateDurability(s, c)
			if err == nil {
				t.Fatalf("expected failure for %s, got nil", tc.name)
			}
			if !errors.Is(err, ErrDurabilityPreflight) || !errors.Is(err, store.ErrUnavailable) {
				t.Errorf("expected ErrDurabilityPreflight + ErrUnavailable, got %v", err)
			}
			if tc.wantForeign && !errors.Is(err, ErrForeignInstance) {
				t.Errorf("expected ErrForeignInstance for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestBuildPoolConfigValidation(t *testing.T) {
	bad := []Config{
		{},
		{SocketDir: "relative/sock"},
		{SocketDir: "/tmp/sock-a", Host: "/tmp/sock-b"},
		{SocketDir: "/tmp/sock", Port: -1},
		{SocketDir: "/tmp/sock", Port: 70000},
		{ConnString: "postgres://u:p@localhost/db\x00"},
		{ConnString: "postgres://u@localhost/db", SocketDir: "/tmp/sock"},
		{ConnString: "postgres://u@localhost/db", Role: RoleWorker},
	}
	for i, cfg := range bad {
		if _, err := buildPoolConfig(cfg); !errors.Is(err, store.ErrInvalidInput) {
			t.Errorf("case %d (%+v): expected ErrInvalidInput, got %v", i, cfg, err)
		}
	}
}

func TestOpenRejectsUnsafeDurabilityLive(t *testing.T) {
	cases := []struct {
		name        string
		opts        pgClusterOpts
		mutateCfg   func(*Config)
		wantForeign bool
	}{
		{
			name: "fsync=off rejected fail-closed",
			opts: pgClusterOpts{ExtraConf: "fsync = off\n"},
		},
		{
			name: "synchronous_commit=off rejected fail-closed",
			opts: pgClusterOpts{ExtraConf: "synchronous_commit = off\n"},
		},
		{
			name: "full_page_writes=off rejected fail-closed",
			opts: pgClusterOpts{ExtraConf: "full_page_writes = off\n"},
		},
		{
			name: "data_checksums=off rejected fail-closed",
			opts: pgClusterOpts{DisableChecksums: true},
		},
		{
			name:        "unmarked foreign database rejected fail-closed",
			opts:        pgClusterOpts{SkipDatabaseComment: true},
			wantForeign: true,
		},
		{
			name:        "wrong expected installation_id rejected fail-closed",
			opts:        pgClusterOpts{InstallationID: "inst-actual"},
			mutateCfg:   func(c *Config) { c.ExpectedInstallationID = "inst-expected" },
			wantForeign: true,
		},
		{
			name:        "wrong expected PGDATA rejected fail-closed",
			opts:        pgClusterOpts{},
			mutateCfg:   func(c *Config) { c.ExpectedPGData = "/nonexistent/other/pgdata" },
			wantForeign: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pg := startEphemeralPG(t, tc.opts)
			cfg := pg.baseConfig(pg.osUser)
			if tc.mutateCfg != nil {
				tc.mutateCfg(&cfg)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			db, err := Open(ctx, cfg)
			if db != nil {
				db.Close()
			}
			if err == nil {
				t.Fatalf("expected Open to fail closed for %s, succeeded", tc.name)
			}
			if !errors.Is(err, ErrDurabilityPreflight) {
				t.Fatalf("expected ErrDurabilityPreflight for %s, got %v", tc.name, err)
			}
			if tc.wantForeign && !errors.Is(err, ErrForeignInstance) {
				t.Fatalf("expected ErrForeignInstance for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestOpenIgnoresAmbientPGEnvVars(t *testing.T) {
	pg := startEphemeralPG(t, pgClusterOpts{Port: 5439})

	svcFile := filepath.Join(t.TempDir(), "pg_service.conf")
	svcBody := "[foreign]\nhost=/nonexistent-foreign-sock\nport=1\ndbname=foreign_db\nuser=foreign_user\nsslmode=verify-full\n"
	if err := os.WriteFile(svcFile, []byte(svcBody), 0o600); err != nil {
		t.Fatalf("write pg_service.conf: %v", err)
	}

	t.Setenv("PGHOST", "/nonexistent-ambient-sock")
	t.Setenv("PGPORT", "1")
	t.Setenv("PGDATABASE", "ambient_foreign")
	t.Setenv("PGUSER", "ambient_wrong")
	t.Setenv("PGPASSWORD", "ambient_secret")
	t.Setenv("PGSSLMODE", "verify-full")
	t.Setenv("PGOPTIONS", "-c synchronous_commit=off")
	t.Setenv("PGSERVICEFILE", svcFile)
	t.Setenv("PGSERVICE", "foreign")

	db := pg.openAdmin(t)
	snap := db.Durability()
	if snap.FSync != "on" || snap.SynchronousCommit != "on" || snap.FullPageWrites != "on" || snap.DataChecksums != "on" {
		t.Fatalf("unexpected durability snapshot under poisoned PG* env: %+v", snap)
	}
}

func TestMigrationsIdempotentOwnershipAndChecks(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	db := pg.openAdmin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Initial migration run applies all embedded migrations cleanly.
	migsAll, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	wantAll := make([]int, len(migsAll))
	for i, m := range migsAll {
		wantAll[i] = m.Version
	}
	wantHead := wantAll[len(wantAll)-1]

	res1, err := db.Migrate(ctx)
	if err != nil {
		t.Fatalf("first Migrate failed: %v", err)
	}
	if !slices.Equal(res1.Applied, wantAll) || len(res1.AlreadyApplied) != 0 || res1.CurrentVersion != wantHead {
		t.Fatalf("unexpected first Migrate result: %+v", res1)
	}

	// 2. Re-running Migrate is strictly idempotent.
	res2, err := db.Migrate(ctx)
	if err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}
	if len(res2.Applied) != 0 || !slices.Equal(res2.AlreadyApplied, wantAll) || res2.CurrentVersion != wantHead {
		t.Fatalf("unexpected second Migrate result: %+v", res2)
	}

	// 3. Concurrent Migrate calls serialize safely on the advisory lock.
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, merr := db.Migrate(ctx); merr != nil {
				errCh <- merr
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for merr := range errCh {
		t.Fatalf("concurrent Migrate failed: %v", merr)
	}

	// 4. Verify schema/table/view/sequence/function ownership is 100% qm_owner.
	var badOwners []string
	rows, err := db.Pool().Query(ctx, `
		SELECT 'schema:' || nspname || ':' || pg_get_userbyid(nspowner)
		FROM pg_namespace
		WHERE nspname IN ('qm_core', 'qm_auth', 'qm_views')
		  AND pg_get_userbyid(nspowner) <> 'qm_owner'
		UNION ALL
		SELECT 'rel:' || n.nspname || '.' || c.relname || ':' || pg_get_userbyid(c.relowner)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname IN ('qm_core', 'qm_auth', 'qm_views')
		  AND c.relkind IN ('r', 'p', 'v', 'm', 'S')
		  AND pg_get_userbyid(c.relowner) <> 'qm_owner'
		UNION ALL
		SELECT 'func:' || n.nspname || '.' || p.proname || ':' || pg_get_userbyid(p.proowner)
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname IN ('qm_core', 'qm_auth', 'qm_views')
		  AND pg_get_userbyid(p.proowner) <> 'qm_owner'
	`)
	if err != nil {
		t.Fatalf("query object ownership: %v", err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan ownership: %v", err)
		}
		badOwners = append(badOwners, s)
	}
	rows.Close()
	if len(badOwners) > 0 {
		t.Fatalf("objects not owned by qm_owner: %v", badOwners)
	}

	// 5. Verify key core, auth, and operational tables exist.
	requiredRelations := []string{
		"qm_core.store_identity",
		"qm_core.schema_migrations",
		"qm_core.store_import_runs",
		"qm_core.tasks",
		"qm_core.task_notes",
		"qm_core.task_labels",
		"qm_core.task_dependencies",
		"qm_core.memories",
		"qm_core.memory_proposals",
		"qm_core.decisions",
		"qm_core.ready_tasks",
		"qm_core.events",
		"qm_core.event_log_meta",
		"qm_core.delegations",
		"qm_core.delegation_events",
		"qm_core.jobs",
		"qm_core.job_events",
		"qm_core.job_answer_claims",
		"qm_core.task_holds",
		"qm_core.idempotency_keys",
		"qm_core.outbox_messages",
		"qm_core.outbox_channel_cursors",
		"qm_core.outbox_ledger_entries",
		"qm_core.review_loops",
		"qm_core.review_rounds",
		"qm_core.verify_marks",
		"qm_core.verify_repos",
		"qm_core.distill_proposals",
		"qm_core.distill_scan_state",
		"qm_core.friction_reports",
		"qm_core.inbox_items",
		"qm_core.desk_events",
		"qm_core.desk_escalations",
		"qm_core.desk_cursors",
		"qm_core.ticker_meta",
		"qm_core.ticker_snapshots",
		"qm_core.autonomy_config",
		"qm_core.autonomy_leases",
		"qm_core.autonomy_breakers",
		"qm_core.journal_entries",
		"qm_core.question_cards",
		"qm_core.task_milestones",
		"qm_core.worker_messages",
		"qm_core.worker_message_events",
		"qm_core.signals",
		"qm_core.resource_leases",
		"qm_core.resource_lease_events",
		"qm_core.watches",
		"qm_core.timers",
		"qm_core.schedule_runs",
		"qm_core.task_snoozes",
		"qm_core.source_health",
		"qm_core.execution_plans",
		"qm_core.execution_plan_events",
		"qm_core.workflows",
		"qm_core.workflow_events",
		"qm_core.councils",
		"qm_core.council_members",
		"qm_core.tap_used_nonces",
		"qm_core.notify_deliveries",
		"qm_core.desktop_notifications",
		"qm_core.inbox_runner_state",
		"qm_core.digest_state",
		"qm_core.layer2_decisions",
	}
	for _, rel := range requiredRelations {
		var reg *string
		if err := db.Pool().QueryRow(ctx, `SELECT to_regclass($1)::text`, rel).Scan(&reg); err != nil || reg == nil {
			t.Errorf("missing expected relation %s (err=%v)", rel, err)
		}
	}
	// The plain store has no custody schema, no authority role and no
	// row-level security on tasks.
	var authSchema, authRole, rls bool
	if err := db.Pool().QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_auth'),
			EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_authority'),
			(SELECT relrowsecurity OR relforcerowsecurity FROM pg_class WHERE oid = 'qm_core.tasks'::regclass)`).Scan(&authSchema, &authRole, &rls); err != nil {
		t.Fatalf("query plain-store posture: %v", err)
	}
	if authSchema || authRole || rls {
		t.Fatalf("plain store posture: qm_auth schema=%v qm_authority role=%v tasks RLS=%v; want all false", authSchema, authRole, rls)
	}

	// 6. Verify RequireIdentityTable fails closed before EnsureIdentity, then
	// EnsureIdentity is idempotent and fails closed on conflicting ID/lineage.
	reqCfg := pg.baseConfig(pg.osUser)
	reqCfg.RequireIdentityTable = true
	if badDB, oerr := Open(ctx, reqCfg); oerr == nil {
		badDB.Close()
		t.Fatalf("expected Open(RequireIdentityTable=true) to fail before EnsureIdentity")
	} else if !errors.Is(oerr, ErrForeignInstance) {
		t.Fatalf("expected ErrForeignInstance before EnsureIdentity, got %v", oerr)
	}

	id1, err := db.EnsureIdentity(ctx, pg.installationID, pg.historyLineage)
	if err != nil {
		t.Fatalf("EnsureIdentity #1 failed: %v", err)
	}
	reqDB, err := Open(ctx, reqCfg)
	if err != nil {
		t.Fatalf("Open(RequireIdentityTable=true) failed after EnsureIdentity: %v", err)
	}
	reqDB.Close()
	id2, err := db.EnsureIdentity(ctx, pg.installationID, pg.historyLineage)
	if err != nil {
		t.Fatalf("EnsureIdentity #2 (idempotent) failed: %v", err)
	}
	if id1.InstallationID != id2.InstallationID || id1.HistoryLineage != id2.HistoryLineage || id1.SchemaEpoch != 1 {
		t.Fatalf("EnsureIdentity mismatch: %+v vs %+v", id1, id2)
	}
	if _, err := db.EnsureIdentity(ctx, "different-inst", pg.historyLineage); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict on mismatched installation_id, got %v", err)
	}
	if _, err := db.EnsureIdentity(ctx, pg.installationID, "different-lineage"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict on mismatched history_lineage, got %v", err)
	}
	if err := db.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck after EnsureIdentity failed: %v", err)
	}
	if !db.Durability().HasStoreIdentity || db.Durability().InstallationID != pg.installationID {
		t.Fatalf("Durability did not capture store_identity: %+v", db.Durability())
	}

	// 7. Verify checksum mismatch and unknown DB migration version fail closed.
	migs, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	tampered := slices.Clone(migs)
	tampered[0].Checksum = strings.Repeat("0", 64)
	if _, err := db.migrateWith(ctx, tampered); !errors.Is(err, ErrMigrationChecksumMismatch) {
		t.Fatalf("expected ErrMigrationChecksumMismatch, got %v", err)
	}

	truncated := migs[:len(migs)-1]
	if _, err := db.migrateWith(ctx, truncated); !errors.Is(err, ErrMigrationDirty) {
		t.Fatalf("expected ErrMigrationDirty when DB has unknown version, got %v", err)
	}

	// 8. Verify a failing migration rolls back completely (no partial table, no migration row).
	failing := append(slices.Clone(migs), Migration{
		Version:  len(migs) + 1,
		Name:     fmt.Sprintf("%04d_failing_rollback_test", len(migs)+1),
		SQL:      "CREATE TABLE qm_core.should_rollback (id int); SELECT 1 / 0;",
		Checksum: strings.Repeat("f", 64),
	})
	if _, err := db.migrateWith(ctx, failing); err == nil {
		t.Fatalf("expected failing migration to return an error")
	}
	var leaked *string
	if err := db.Pool().QueryRow(ctx, `SELECT to_regclass('qm_core.should_rollback')::text`).Scan(&leaked); err != nil {
		t.Fatalf("check rolled back table: %v", err)
	}
	if leaked != nil {
		t.Fatalf("failed migration leaked table %q", *leaked)
	}
	appliedAfterFail, err := db.AppliedMigrations(ctx)
	if err != nil {
		t.Fatalf("AppliedMigrations after failure: %v", err)
	}
	if len(appliedAfterFail) != len(migs) {
		t.Fatalf("expected %d applied migrations after rollback, got %d", len(migs), len(appliedAfterFail))
	}
}

func TestRoleBootstrapAttributesAndConvergence(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	db := pg.migrateAndSeedIdentity(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Intentionally drift role posture (strip BYPASSRLS from qm_backup, add a
	// forbidden role membership), then verify BootstrapRoles converges back cleanly.
	if _, err := db.Pool().Exec(ctx, `ALTER ROLE qm_backup NOBYPASSRLS; GRANT qm_owner TO qm_worker;`); err != nil {
		t.Fatalf("drift role setup failed: %v", err)
	}
	if err := db.BootstrapRoles(ctx); err != nil {
		t.Fatalf("BootstrapRoles convergence failed: %v", err)
	}

	type roleRow struct {
		name      string
		super     bool
		inherit   bool
		createrol bool
		createdb  bool
		canlogin  bool
		repl      bool
		bypassrls bool
	}
	want := map[string]roleRow{
		RoleOwner:    {name: RoleOwner, canlogin: false, bypassrls: false},
		RoleApp:      {name: RoleApp, canlogin: true, bypassrls: false},
		RoleWorker:   {name: RoleWorker, canlogin: true, bypassrls: false},
		RoleBackup:   {name: RoleBackup, canlogin: true, bypassrls: true},
		RoleReadOnly: {name: RoleReadOnly, canlogin: true, bypassrls: false},
	}

	rows, err := db.Pool().Query(ctx, `
		SELECT rolname, rolsuper, rolinherit, rolcreaterole, rolcreatedb, rolcanlogin, rolreplication, rolbypassrls
		FROM pg_roles
		WHERE rolname = ANY($1)
	`, ManagedRoles)
	if err != nil {
		t.Fatalf("query pg_roles: %v", err)
	}
	defer rows.Close()

	seen := 0
	for rows.Next() {
		var r roleRow
		if err := rows.Scan(&r.name, &r.super, &r.inherit, &r.createrol, &r.createdb, &r.canlogin, &r.repl, &r.bypassrls); err != nil {
			t.Fatalf("scan pg_roles: %v", err)
		}
		seen++
		exp, ok := want[r.name]
		if !ok {
			t.Errorf("unexpected role %q", r.name)
			continue
		}
		if r != exp {
			t.Errorf("role %s posture = %+v, want %+v", r.name, r, exp)
		}
	}
	if seen != len(ManagedRoles) {
		t.Fatalf("saw %d managed roles, want %d", seen, len(ManagedRoles))
	}

	// Verify zero memberships exist among the 6 managed roles.
	var memberships int
	if err := db.Pool().QueryRow(ctx, `
		SELECT count(*)
		FROM pg_auth_members m
		JOIN pg_roles p ON p.oid = m.roleid
		JOIN pg_roles u ON u.oid = m.member
		WHERE p.rolname = ANY($1) AND u.rolname = ANY($1)
	`, ManagedRoles).Scan(&memberships); err != nil {
		t.Fatalf("query role memberships: %v", err)
	}
	if memberships != 0 {
		t.Fatalf("expected 0 inter-role memberships among managed roles, got %d", memberships)
	}

	// Verify qm_readonly role GUCs are active on a real qm_readonly connection.
	roDB := pg.openRole(t, RoleReadOnly)
	var roMode, stmtTimeout, idleTxTimeout, lockTimeout, workMem, tempLimit, searchPath string
	if err := roDB.Pool().QueryRow(ctx, `
		SELECT current_setting('default_transaction_read_only'),
		       current_setting('statement_timeout'),
		       current_setting('idle_in_transaction_session_timeout'),
		       current_setting('lock_timeout'),
		       current_setting('work_mem'),
		       current_setting('temp_file_limit'),
		       current_setting('search_path')
	`).Scan(&roMode, &stmtTimeout, &idleTxTimeout, &lockTimeout, &workMem, &tempLimit, &searchPath); err != nil {
		t.Fatalf("query qm_readonly session settings: %v", err)
	}
	if roMode != "on" || stmtTimeout != "5s" || idleTxTimeout != "10s" || lockTimeout != "1s" ||
		workMem != "8MB" || tempLimit != "64MB" || searchPath != "qm_views, pg_catalog" {
		t.Fatalf("unexpected qm_readonly settings: ro=%q stmt=%q idle=%q lock=%q work_mem=%q temp=%q search_path=%q",
			roMode, stmtTimeout, idleTxTimeout, lockTimeout, workMem, tempLimit, searchPath)
	}
}

func TestOption1TaskIDsNotesAndReadyTasks(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	pg.migrateAndSeedIdentity(t)

	workerDB := pg.openRole(t, RoleWorker, func(c *Config) { c.RequireIdentityTable = true })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Insert arbitrary normalized repo-prefixed IDs, dotted same-repo subtasks,
	// cross-repo subtasks whose prefix differs from parent_id, and legacy IDs verbatim.
	tasks := []struct {
		id       string
		title    string
		parentID *string
	}{
		{id: "qm-a3f8k", title: "Root repo-prefixed task"},
		{id: "qm-a3f8k.1", title: "Dotted same-repo child", parentID: ptrStr("qm-a3f8k")},
		{id: "app-7e4b2", title: "Cross-repo child with distinct prefix", parentID: ptrStr("qm-a3f8k")},
		{id: "t-9c2d1", title: "Repo-less fallback task"},
		{id: "legacy_proj-2025.42", title: "Imported legacy ID verbatim"},
	}
	for _, tc := range tasks {
		if _, err := workerDB.Pool().Exec(ctx, `
			INSERT INTO qm_core.tasks (id, title, parent_id) VALUES ($1, $2, $3)
		`, tc.id, tc.title, tc.parentID); err != nil {
			t.Fatalf("insert task %q failed: %v", tc.id, err)
		}
	}

	// Self-parent is rejected by CHECK constraint.
	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, parent_id) VALUES ('qm-self', 'Self', 'qm-self')
	`); err == nil {
		t.Fatalf("expected self-parent insert to fail")
	}

	// Normalized append-only notes preserve deterministic seq ordering and newline compatibility.
	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.task_notes (task_id, seq, actor, body) VALUES
			('qm-a3f8k', 1, 'worker-1', 'first note'),
			('qm-a3f8k', 2, 'worker-1', 'second note')
	`); err != nil {
		t.Fatalf("insert task_notes failed: %v", err)
	}
	// Duplicate (task_id, seq) rejected.
	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.task_notes (task_id, seq, actor, body) VALUES ('qm-a3f8k', 1, 'worker-1', 'dup')
	`); err == nil {
		t.Fatalf("expected duplicate (task_id, seq) note to fail")
	}
	// Append-only: qm_worker cannot UPDATE or DELETE task_notes.
	if _, err := workerDB.Pool().Exec(ctx, `UPDATE qm_core.task_notes SET body = 'tampered' WHERE task_id = 'qm-a3f8k'`); err == nil {
		t.Fatalf("expected qm_worker UPDATE on task_notes to fail")
	}
	if _, err := workerDB.Pool().Exec(ctx, `DELETE FROM qm_core.task_notes WHERE task_id = 'qm-a3f8k'`); err == nil {
		t.Fatalf("expected qm_worker DELETE on task_notes to fail")
	}

	var joined string
	if err := workerDB.Pool().QueryRow(ctx, `
		SELECT string_agg(body, E'\n' ORDER BY seq) FROM qm_core.task_notes WHERE task_id = 'qm-a3f8k'
	`).Scan(&joined); err != nil {
		t.Fatalf("aggregate task_notes: %v", err)
	}
	if joined != "first note\nsecond note" {
		t.Fatalf("unexpected aggregated notes %q", joined)
	}

	// Dependencies: block qm-a3f8k.1 on t-9c2d1 and verify qm_core.ready_tasks
	// works under FORCE ROW LEVEL SECURITY for qm_worker (proving tasks_owner_select).
	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.task_dependencies (task_id, depends_on_task_id, dep_type)
		VALUES ('qm-a3f8k.1', 't-9c2d1', 'blocks')
	`); err != nil {
		t.Fatalf("insert local dependency failed: %v", err)
	}
	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.task_dependencies (task_id, depends_on_external, dep_type)
		VALUES ('qm-a3f8k', 'ext:pr#42', 'related')
	`); err != nil {
		t.Fatalf("insert external dependency failed: %v", err)
	}
	// Self-dependency rejected.
	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.task_dependencies (task_id, depends_on_task_id, dep_type)
		VALUES ('qm-a3f8k', 'qm-a3f8k', 'blocks')
	`); err == nil {
		t.Fatalf("expected self-dependency to fail")
	}

	rows, err := workerDB.Pool().Query(ctx, `SELECT id FROM qm_core.ready_tasks ORDER BY id`)
	if err != nil {
		t.Fatalf("query qm_core.ready_tasks as qm_worker failed: %v", err)
	}
	defer rows.Close()
	var readyIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan ready_tasks: %v", err)
		}
		readyIDs = append(readyIDs, id)
	}
	wantReady := []string{"app-7e4b2", "legacy_proj-2025.42", "qm-a3f8k", "t-9c2d1"}
	if !slices.Equal(readyIDs, wantReady) {
		t.Fatalf("ready_tasks = %v, want %v", readyIDs, wantReady)
	}
}

func TestListenNotifyAndDedicatedDial(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	pg.migrateAndSeedIdentity(t)

	appDB := pg.openRole(t, RoleApp)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	listenConn, err := appDB.DialDedicated(ctx)
	if err != nil {
		t.Fatalf("DialDedicated failed: %v", err)
	}
	defer func() { _ = listenConn.Close(context.Background()) }()

	if _, err := listenConn.Exec(ctx, `LISTEN qm_events; LISTEN qm_ticker;`); err != nil {
		t.Fatalf("LISTEN failed: %v", err)
	}

	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, status) VALUES ('qm-notify-1', 'Notify test', 'open')
	`); err != nil {
		t.Fatalf("insert task for notify: %v", err)
	}
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.events (lineage, epoch, kind, task_id, payload)
		VALUES ('lin-1', 'ep-1', 'run.created', 'qm-notify-1', '{"secret":"never-in-notify"}'::jsonb)
	`); err != nil {
		t.Fatalf("insert event for notify: %v", err)
	}

	// The task insert wakes the ticker and, through its task.created event
	// (migration 0012), the event log's listeners; the direct insert wakes
	// them again.
	got := make(map[string][]string, 2)
	for len(got["qm_ticker"]) < 1 || len(got["qm_events"]) < 2 {
		waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
		n, err := listenConn.WaitForNotification(waitCtx)
		waitCancel()
		if err != nil {
			t.Fatalf("WaitForNotification failed (got=%v): %v", got, err)
		}
		got[n.Channel] = append(got[n.Channel], n.Payload)
	}

	if !strings.Contains(got["qm_ticker"][0], "task:qm-notify-1:open") {
		t.Errorf("unexpected qm_ticker payload: %q", got["qm_ticker"])
	}
	if !strings.HasSuffix(got["qm_events"][0], ":task.created:qm-notify-1") {
		t.Errorf("unexpected qm_events payload for the task insert: %q", got["qm_events"][0])
	}
	if !strings.Contains(got["qm_events"][1], ":run.created:qm-notify-1") {
		t.Errorf("unexpected qm_events payload: %q", got["qm_events"][1])
	}
	if strings.Contains(strings.Join(got["qm_events"], " "), "secret") {
		t.Errorf("qm_events payload leaked secret JSON payload: %q", got["qm_events"])
	}
}

func TestMigration0008JournalEntriesDropTaskFKAndReviewSchemaConstraints(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := Open(ctx, pg.baseConfig(pg.osUser))
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	t.Cleanup(db.Close)

	if err := db.BootstrapRoles(ctx); err != nil {
		t.Fatalf("BootstrapRoles: %v", err)
	}

	migs, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migs) < 8 || migs[7].Name != "0008_journal_entries_drop_task_fk" {
		t.Fatalf("expected migration 0008_journal_entries_drop_task_fk, got len=%d", len(migs))
	}

	// Apply migrations 0001..0007 first so we exercise upgrading an existing DB.
	res7, err := db.migrateWith(ctx, migs[:7])
	if err != nil {
		t.Fatalf("migrate 0001..0007: %v", err)
	}
	if res7.CurrentVersion != 7 {
		t.Fatalf("CurrentVersion after 0001..0007 = %d, want 7", res7.CurrentVersion)
	}
	if _, err := db.EnsureIdentity(ctx, pg.installationID, pg.historyLineage); err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}
	if _, err := db.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, status) VALUES ('qm-j-1', 'Existing task', 'open')
	`); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	if _, err := db.Pool().Exec(ctx, `
		INSERT INTO qm_core.journal_entries (kind, task_id, class, text) VALUES
			('check', 'qm-j-1', 2, 'pre-upgrade task entry'),
			('fleet', NULL, -1, 'pre-upgrade global entry')
	`); err != nil {
		t.Fatalf("seed pre-upgrade journal_entries: %v", err)
	}

	// Pre-0008 rejects non-task subjects with foreign_key_violation (23503).
	if _, err := db.Pool().Exec(ctx, `
		INSERT INTO qm_core.journal_entries (kind, task_id, class, text)
		VALUES ('prompt', 'quartermaster-exec', -1, 'blocked before 0008')
	`); !isPGCode(err, "23503") {
		t.Fatalf("pre-0008 non-task journal_entries insert = %v, want PG 23503", err)
	}

	// Migration 0006 already allows empty pre-round-1 state ('') on review_loops
	// while still rejecting invalid states and preserving active-cycle review_rounds
	// uniqueness on (task_id, round) and (task_id, head_sha).
	appDB := pg.openRole(t, RoleApp)
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.review_loops (task_id, state, notified_head_sha)
		VALUES ('qm-j-1', '', $1)
	`, strings.Repeat("a", 40)); err != nil {
		t.Fatalf("insert empty pre-round-1 review_loops state failed: %v", err)
	}
	if _, err := appDB.Pool().Exec(ctx, `
		UPDATE qm_core.review_loops SET state = 'bogus' WHERE task_id = 'qm-j-1'
	`); !isPGCode(err, "23514") {
		t.Fatalf("bogus review_loops state = %v, want PG 23514", err)
	}
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.review_rounds (task_id, round, head_sha, requested_at)
		VALUES ('qm-j-1', 1, $1, now())
	`, shaA); err != nil {
		t.Fatalf("insert review_rounds round 1: %v", err)
	}
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.review_rounds (task_id, round, head_sha, requested_at)
		VALUES ('qm-j-1', 1, $1, now())
	`, shaB); !isPGCode(err, "23505") {
		t.Fatalf("duplicate (task_id, round) = %v, want PG 23505", err)
	}
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.review_rounds (task_id, round, head_sha, requested_at)
		VALUES ('qm-j-1', 2, $1, now())
	`, shaA); !isPGCode(err, "23505") {
		t.Fatalf("duplicate (task_id, head_sha) = %v, want PG 23505", err)
	}

	// Apply remaining migrations (including 0008) and verify idempotency.
	resAll, err := db.Migrate(ctx)
	if err != nil {
		t.Fatalf("Migrate to latest: %v", err)
	}
	if !slices.Contains(resAll.Applied, 8) || resAll.CurrentVersion != len(migs) {
		t.Fatalf("Migrate result = %+v, want Applied containing 8 and CurrentVersion %d", resAll, len(migs))
	}
	resIdem, err := db.Migrate(ctx)
	if err != nil || len(resIdem.Applied) != 0 {
		t.Fatalf("idempotent Migrate = (%+v, %v), want 0 newly applied", resIdem, err)
	}

	// Verify zero FK constraints remain on qm_core.journal_entries and index survives.
	var fkCount int
	if err := db.Pool().QueryRow(ctx, `
		SELECT count(*)
		FROM pg_constraint c
		JOIN pg_class r ON r.oid = c.conrelid
		JOIN pg_namespace n ON n.oid = r.relnamespace
		WHERE n.nspname = 'qm_core' AND r.relname = 'journal_entries' AND c.contype = 'f'
	`).Scan(&fkCount); err != nil {
		t.Fatalf("query journal_entries FK constraints: %v", err)
	}
	if fkCount != 0 {
		t.Fatalf("qm_core.journal_entries still has %d FK constraint(s), want 0", fkCount)
	}
	var taskIdx *string
	if err := db.Pool().QueryRow(ctx, `SELECT to_regclass('qm_core.idx_journal_entries_task')::text`).Scan(&taskIdx); err != nil || taskIdx == nil {
		t.Fatalf("idx_journal_entries_task missing after 0008 (err=%v)", err)
	}

	// Post-0008: qm_app can insert non-task subjects while qm_worker remains denied.
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.journal_entries (kind, task_id, class, text) VALUES
			('prompt', 'quartermaster-exec', -1, 'layer2 answer'),
			('tap', 'unknown-refused-target', -1, 'TAP REFUSED: bad signature')
	`); err != nil {
		t.Fatalf("post-0008 qm_app non-task journal_entries insert: %v", err)
	}
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.journal_entries (kind, task_id, class, text)
		VALUES ('tap', 'deleted-task-refusal', -1, 'TAP REFUSED: expired')
	`); err != nil {
		t.Fatalf("post-0008 qm_app deleted-task journal_entries insert: %v", err)
	}
	workerDB := pg.openRole(t, RoleWorker)
	if _, err := workerDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.journal_entries (kind, task_id, class, text)
		VALUES ('prompt', 'quartermaster-exec', -1, 'must fail')
	`); !isPGCode(err, "42501") {
		t.Fatalf("post-0008 qm_worker journal_entries insert = %v, want PG 42501", err)
	}

	// Verify pre-upgrade and non-task rows are all visible through qm_views.journal_v.
	roDB := pg.openRole(t, RoleReadOnly)
	rows, err := roDB.Pool().Query(ctx, `SELECT COALESCE(task_id, ''), text_redacted FROM qm_views.journal_v ORDER BY id`)
	if err != nil {
		t.Fatalf("query qm_views.journal_v: %v", err)
	}
	defer rows.Close()
	var gotTasks []string
	for rows.Next() {
		var taskID, text string
		if err := rows.Scan(&taskID, &text); err != nil {
			t.Fatalf("scan journal_v: %v", err)
		}
		gotTasks = append(gotTasks, taskID)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("journal_v rows err: %v", err)
	}
	wantTasks := []string{"qm-j-1", "", "quartermaster-exec", "unknown-refused-target", "deleted-task-refusal"}
	if !slices.Equal(gotTasks, wantTasks) {
		t.Fatalf("qm_views.journal_v task_ids = %v, want %v", gotTasks, wantTasks)
	}
}

type pgExplainPlanNode struct {
	NodeType  string              `json:"Node Type"`
	IndexName string              `json:"Index Name"`
	Plans     []pgExplainPlanNode `json:"Plans"`
}

func explainPlanUsesIndex(t *testing.T, rawJSON []byte, wantIndex string) bool {
	t.Helper()
	var top []struct {
		Plan pgExplainPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(rawJSON, &top); err != nil {
		t.Fatalf("unmarshal EXPLAIN JSON: %v\nraw=%s", err, string(rawJSON))
	}
	var walk func(n pgExplainPlanNode) bool
	walk = func(n pgExplainPlanNode) bool {
		if n.IndexName == wantIndex {
			return true
		}
		for _, child := range n.Plans {
			if walk(child) {
				return true
			}
		}
		return false
	}
	for _, entry := range top {
		if walk(entry.Plan) {
			return true
		}
	}
	return false
}

func verifyMigration0009IndexesAndPlans(t *testing.T, ctx context.Context, pg *ephemeralPG, adminDB *DB) {
	t.Helper()
	wantIndexes := []string{
		"idx_idempotency_keys_family_object",
		"idx_idempotency_keys_delegation_wait_pending_created",
	}
	for _, idxName := range wantIndexes {
		var (
			valid bool
			ready bool
			owner string
			def   string
		)
		err := adminDB.Pool().QueryRow(ctx, `
			SELECT i.indisvalid, i.indisready, pg_get_userbyid(c.relowner), pg_get_indexdef(c.oid)
			FROM pg_index i
			JOIN pg_class c ON c.oid = i.indexrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'qm_core' AND c.relname = $1
		`, idxName).Scan(&valid, &ready, &owner, &def)
		if err != nil {
			t.Fatalf("inspect index qm_core.%s: %v", idxName, err)
		}
		if !valid || !ready {
			t.Fatalf("index %s invalid/not ready: valid=%v ready=%v def=%s", idxName, valid, ready, def)
		}
		if owner != RoleOwner {
			t.Fatalf("index %s owner = %q, want %q", idxName, owner, RoleOwner)
		}
	}

	// Seed realistic multi-family rows so the planner chooses both indexes
	// naturally after ANALYZE without forcing enable_seqscan=off.
	appDB := pg.openRole(t, RoleApp)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.idempotency_keys (family, client_key, request_digest, object_id, state, result_json, created_at)
		SELECT
			CASE WHEN g % 4 = 0 THEN 'delegation-wait'
			     WHEN g % 4 = 1 THEN 'lease'
			     WHEN g % 4 = 2 THEN 'work'
			     ELSE 'tap-t3' END,
			'plan-key-' || g,
			repeat('a', 64),
			'dlg-' || lpad(to_hex(g), 12, '0'),
			CASE WHEN g % 4 = 0 AND g <= 40 THEN 'pending' ELSE 'done' END,
			jsonb_build_object('deadline', to_char($1::timestamptz - make_interval(mins => g), 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), 'nonce', lpad(to_hex(g), 16, '0')),
			$1::timestamptz - make_interval(mins => g)
		FROM generate_series(1, 600) AS g
		ON CONFLICT (family, client_key) DO NOTHING
	`, now); err != nil {
		t.Fatalf("seed idempotency_keys for plan check: %v", err)
	}
	if _, err := adminDB.Pool().Exec(ctx, `ANALYZE qm_core.idempotency_keys`); err != nil {
		t.Fatalf("ANALYZE qm_core.idempotency_keys: %v", err)
	}

	// 1. listDelegationWaits query selects idx_idempotency_keys_family_object.
	var listPlan []byte
	if err := appDB.Pool().QueryRow(ctx, `
		EXPLAIN (FORMAT JSON)
		SELECT result_json FROM qm_core.idempotency_keys
		WHERE family = 'delegation-wait' AND object_id = 'dlg-000000000004'
	`).Scan(&listPlan); err != nil {
		t.Fatalf("EXPLAIN listDelegationWaits: %v", err)
	}
	if !explainPlanUsesIndex(t, listPlan, "idx_idempotency_keys_family_object") {
		t.Fatalf("listDelegationWaits plan did not use idx_idempotency_keys_family_object:\n%s", string(listPlan))
	}

	// 2. SweepStaleDelegationWaits query selects idx_idempotency_keys_delegation_wait_pending_created.
	tx, err := appDB.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin EXPLAIN tx: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var sweepPlan []byte
	if err := tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+sweepStaleDelegationWaitsSQL, now.Add(-15*time.Minute), 25).Scan(&sweepPlan); err != nil {
		t.Fatalf("EXPLAIN sweepStaleDelegationWaitsSQL: %v", err)
	}
	if !explainPlanUsesIndex(t, sweepPlan, "idx_idempotency_keys_delegation_wait_pending_created") {
		t.Fatalf("sweepStaleDelegationWaitsSQL plan did not use idx_idempotency_keys_delegation_wait_pending_created:\n%s", string(sweepPlan))
	}
	_ = tx.Rollback(ctx)

	// Role boundary check: qm_worker remains denied on qm_core.idempotency_keys.
	workerDB := pg.openRole(t, RoleWorker)
	if _, err := workerDB.Pool().Exec(ctx, `DELETE FROM qm_core.idempotency_keys WHERE family = 'delegation-wait'`); !isPGCode(err, "42501") {
		t.Fatalf("qm_worker delete idempotency_keys = %v, want PG 42501", err)
	}
}

func TestMigration0009IdempotencyKeysDelegationWaitIndexes(t *testing.T) {
	t.Parallel()

	t.Run("fresh", func(t *testing.T) {
		t.Parallel()
		pg := startEphemeralPG(t, pgClusterOpts{})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		db := pg.migrateAndSeedIdentity(t)
		resIdem, err := db.Migrate(ctx)
		if err != nil || len(resIdem.Applied) != 0 {
			t.Fatalf("idempotent Migrate on fresh DB = (%+v, %v), want 0 newly applied", resIdem, err)
		}
		verifyMigration0009IndexesAndPlans(t, ctx, pg, db)
	})

	t.Run("upgrade_0008_to_0009", func(t *testing.T) {
		t.Parallel()
		pg := startEphemeralPG(t, pgClusterOpts{})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		db, err := Open(ctx, pg.baseConfig(pg.osUser))
		if err != nil {
			t.Fatalf("open admin db: %v", err)
		}
		t.Cleanup(db.Close)

		if err := db.BootstrapRoles(ctx); err != nil {
			t.Fatalf("BootstrapRoles: %v", err)
		}
		migs, err := LoadMigrations()
		if err != nil {
			t.Fatalf("LoadMigrations: %v", err)
		}
		if len(migs) < 9 || migs[8].Name != "0009_idempotency_keys_delegation_wait_indexes" {
			t.Fatalf("expected migration 0009_idempotency_keys_delegation_wait_indexes, got len=%d", len(migs))
		}

		res8, err := db.migrateWith(ctx, migs[:8])
		if err != nil {
			t.Fatalf("migrate 0001..0008: %v", err)
		}
		if res8.CurrentVersion != 8 {
			t.Fatalf("CurrentVersion after 0001..0008 = %d, want 8", res8.CurrentVersion)
		}
		if _, err := db.EnsureIdentity(ctx, pg.installationID, pg.historyLineage); err != nil {
			t.Fatalf("EnsureIdentity: %v", err)
		}

		// Seed pre-upgrade rows before applying 0009.
		if _, err := db.Pool().Exec(ctx, `
			INSERT INTO qm_core.idempotency_keys (family, client_key, request_digest, object_id, state, result_json)
			VALUES
				('delegation-wait', 'dlg-000000000001:pre1', repeat('b', 64), 'dlg-000000000001', 'pending', '{"deadline":"2026-12-10T10:00:00Z","nonce":"pre1"}'::jsonb),
				('lease', 'lease-pre1', repeat('c', 64), 'ls-1', 'done', '{"ok":true}'::jsonb)
		`); err != nil {
			t.Fatalf("seed pre-0009 idempotency_keys: %v", err)
		}

		for _, idxName := range []string{"idx_idempotency_keys_family_object", "idx_idempotency_keys_delegation_wait_pending_created"} {
			var reg *string
			if err := db.Pool().QueryRow(ctx, `SELECT to_regclass($1)::text`, "qm_core."+idxName).Scan(&reg); err != nil {
				t.Fatalf("check pre-0009 index %s: %v", idxName, err)
			}
			if reg != nil {
				t.Fatalf("expected %s absent before 0009, got %q", idxName, *reg)
			}
		}

		resAll, err := db.Migrate(ctx)
		if err != nil {
			t.Fatalf("Migrate to latest: %v", err)
		}
		if !slices.Contains(resAll.Applied, 9) || resAll.CurrentVersion != len(migs) {
			t.Fatalf("Migrate result = %+v, want Applied containing 9 and CurrentVersion %d", resAll, len(migs))
		}
		resIdem, err := db.Migrate(ctx)
		if err != nil || len(resIdem.Applied) != 0 {
			t.Fatalf("idempotent Migrate after upgrade = (%+v, %v), want 0 newly applied", resIdem, err)
		}

		verifyMigration0009IndexesAndPlans(t, ctx, pg, db)
	})
}

func ptrStr(s string) *string { return &s }

func isPGCode(err error, want string) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == want
	}
	return strings.Contains(fmt.Sprint(err), want)
}
