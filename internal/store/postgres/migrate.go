package postgres

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

const (
	migrationLockKey     = "quartermaster:schema_migrations"
	roleBootstrapLockKey = "quartermaster:bootstrap_roles"
)

var migrationFileRE = regexp.MustCompile(`^([0-9]{4})_([a-z0-9_]+)\.sql$`)

// Migration is one immutable, version-ordered embedded SQL migration.
type Migration struct {
	Version  int
	Name     string
	SQL      string
	Checksum string
}

// AppliedMigration records one row from qm_core.schema_migrations.
type AppliedMigration struct {
	Version   int
	Name      string
	Checksum  string
	AppliedAt time.Time
}

// MigrateResult summarizes one Migrate run.
type MigrateResult struct {
	Applied        []int
	AlreadyApplied []int
	CurrentVersion int
}

// LoadMigrations loads, validates, and SHA-256-hashes all embedded SQL
// migrations under migrations/*.sql in strictly ascending version order.
func LoadMigrations() ([]Migration, error) {
	return loadMigrationsFromFS(migrationFS, "migrations")
}

func loadMigrationsFromFS(fsys fs.FS, dir string) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations dir %q: %w", dir, err)
	}
	var out []Migration
	seen := make(map[int]string, len(entries))
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		m := migrationFileRE.FindStringSubmatch(name)
		if m == nil {
			return nil, fmt.Errorf("%w: invalid migration filename %q (expected NNNN_slug.sql)", ErrMigrationDirty, name)
		}
		ver, err := strconv.Atoi(m[1])
		if err != nil || ver <= 0 {
			return nil, fmt.Errorf("%w: invalid migration version in %q", ErrMigrationDirty, name)
		}
		if prev, dup := seen[ver]; dup {
			return nil, fmt.Errorf("%w: duplicate migration version %d (%q and %q)", ErrMigrationDirty, ver, prev, name)
		}
		seen[ver] = name

		raw, err := fs.ReadFile(fsys, dir+"/"+name)
		if err != nil {
			return nil, fmt.Errorf("read embedded migration %q: %w", name, err)
		}
		if strings.TrimSpace(string(raw)) == "" {
			return nil, fmt.Errorf("%w: migration %q is empty", ErrMigrationDirty, name)
		}
		sum := sha256.Sum256(raw)
		out = append(out, Migration{
			Version:  ver,
			Name:     strings.TrimSuffix(name, ".sql"),
			SQL:      string(raw),
			Checksum: hex.EncodeToString(sum[:]),
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no embedded SQL migrations found", ErrMigrationDirty)
	}
	slices.SortFunc(out, func(a, b Migration) int {
		return a.Version - b.Version
	})
	for i, m := range out {
		want := i + 1
		if m.Version != want {
			return nil, fmt.Errorf("%w: expected sequential migration version %d, found %d (%s)", ErrMigrationDirty, want, m.Version, m.Name)
		}
	}
	return out, nil
}

// roleBootstrapSQL idempotently creates and converges the store's roles,
// session GUCs, database grants, public-schema lockdowns, and the qm_owner-owned
// schemas (qm_core, qm_views).
//
// A cluster that has not yet applied migration 11 (the plain store) also gets
// the retired qm_authority role and qm_auth schema, which migrations 2 to 10
// still reference; migration 11 drops the schema and retireAuthoritySQL then
// drops the role.
//
// qm_backup explicitly holds BYPASSRLS so `pg_dump -U qm_backup` succeeds when
// qm_core.tasks has ENABLE/FORCE ROW LEVEL SECURITY, while remaining strictly
// read-only (default_transaction_read_only = on, zero write grants).
const roleBootstrapSQL = `
DO $$
DECLARE
    db_name TEXT := current_database();
    r_parent TEXT;
    r_member TEXT;
    managed TEXT[] := ARRAY['qm_owner','qm_app','qm_worker','qm_backup','qm_readonly'];
    plain BOOLEAN := false;
BEGIN
    IF to_regclass('qm_core.schema_migrations') IS NOT NULL THEN
        EXECUTE 'SELECT EXISTS (SELECT 1 FROM qm_core.schema_migrations WHERE version >= 11)' INTO plain;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'qm_owner') THEN
        CREATE ROLE qm_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    ELSE
        ALTER ROLE qm_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    END IF;

    IF NOT plain THEN
        IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'qm_authority') THEN
            CREATE ROLE qm_authority LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
        ELSE
            ALTER ROLE qm_authority LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
        END IF;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'qm_authority') THEN
        managed := managed || 'qm_authority'::TEXT;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'qm_app') THEN
        CREATE ROLE qm_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    ELSE
        ALTER ROLE qm_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'qm_worker') THEN
        CREATE ROLE qm_worker LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    ELSE
        ALTER ROLE qm_worker LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'qm_backup') THEN
        CREATE ROLE qm_backup LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT BYPASSRLS;
    ELSE
        ALTER ROLE qm_backup LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT BYPASSRLS;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'qm_readonly') THEN
        CREATE ROLE qm_readonly LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    ELSE
        ALTER ROLE qm_readonly LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    END IF;

    -- Ensure zero role memberships exist among the six managed roles so no role
    -- can SET ROLE into a more privileged role.
    FOREACH r_parent IN ARRAY managed LOOP
        FOREACH r_member IN ARRAY managed LOOP
            IF r_parent <> r_member AND EXISTS (
                SELECT 1
                FROM pg_catalog.pg_auth_members m
                JOIN pg_catalog.pg_roles p ON p.oid = m.roleid
                JOIN pg_catalog.pg_roles u ON u.oid = m.member
                WHERE p.rolname = r_parent AND u.rolname = r_member
            ) THEN
                EXECUTE format('REVOKE %I FROM %I', r_parent, r_member);
            END IF;
        END LOOP;
    END LOOP;

    -- Harden qm_readonly session defaults (RFC Section 5.1).
    ALTER ROLE qm_readonly SET default_transaction_read_only = on;
    ALTER ROLE qm_readonly SET statement_timeout = '5s';
    ALTER ROLE qm_readonly SET idle_in_transaction_session_timeout = '10s';
    ALTER ROLE qm_readonly SET lock_timeout = '1s';
    ALTER ROLE qm_readonly SET work_mem = '8MB';
    ALTER ROLE qm_readonly SET temp_file_limit = '64MB';
    ALTER ROLE qm_readonly SET search_path = qm_views, pg_catalog;

    -- Enforce read-only transactions on qm_backup as defense-in-depth.
    ALTER ROLE qm_backup SET default_transaction_read_only = on;

    -- Lock down public schema and database privileges.
    REVOKE CREATE ON SCHEMA public FROM PUBLIC;
    REVOKE ALL ON SCHEMA public FROM qm_readonly;

    EXECUTE format('REVOKE ALL ON DATABASE %I FROM PUBLIC', db_name);
    EXECUTE format('REVOKE ALL ON DATABASE %I FROM %s', db_name, array_to_string(managed, ', '));
    EXECUTE format('GRANT CONNECT, TEMP ON DATABASE %I TO qm_app, qm_worker', db_name);
    IF NOT plain THEN
        EXECUTE format('GRANT CONNECT, TEMP ON DATABASE %I TO qm_authority', db_name);
    END IF;
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO qm_backup, qm_readonly', db_name);

    -- Create and lock down the canonical schemas owned by qm_owner.
    CREATE SCHEMA IF NOT EXISTS qm_core AUTHORIZATION qm_owner;
    CREATE SCHEMA IF NOT EXISTS qm_views AUTHORIZATION qm_owner;
    ALTER SCHEMA qm_core OWNER TO qm_owner;
    ALTER SCHEMA qm_views OWNER TO qm_owner;
    REVOKE ALL ON SCHEMA qm_core, qm_views FROM PUBLIC;
    IF NOT plain THEN
        CREATE SCHEMA IF NOT EXISTS qm_auth AUTHORIZATION qm_owner;
        ALTER SCHEMA qm_auth OWNER TO qm_owner;
        REVOKE ALL ON SCHEMA qm_auth FROM PUBLIC;
    END IF;
END
$$;
`

// retireAuthoritySQL drops the qm_authority role once migration 11 has
// removed everything that used it. Anything it still owns moves to qm_owner
// first, and its remaining privileges in this database are dropped. An empty
// qm_auth schema left by a role bootstrap that ran before a restore goes too.
const retireAuthoritySQL = `
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM qm_core.schema_migrations WHERE version >= 11) THEN
        DROP SCHEMA IF EXISTS qm_auth CASCADE;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'qm_authority')
       AND EXISTS (SELECT 1 FROM qm_core.schema_migrations WHERE version >= 11) THEN
        REASSIGN OWNED BY qm_authority TO qm_owner;
        DROP OWNED BY qm_authority;
        DROP ROLE qm_authority;
    END IF;
END
$$;
`

const ensureMigrationsTableSQL = `
CREATE TABLE IF NOT EXISTS qm_core.schema_migrations (
    version            INTEGER PRIMARY KEY CHECK (version > 0),
    name               TEXT NOT NULL CHECK (name <> ''),
    checksum_sha256    TEXT NOT NULL CHECK (checksum_sha256 ~ '^[0-9a-f]{64}$'),
    applied_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
`

// BootstrapRoles idempotently provisions and converges the six Quartermaster
// roles (including qm_backup BYPASSRLS and qm_readonly session guardrails),
// database/public lockdowns, and qm_core/qm_auth/qm_views schemas owned by
// qm_owner. Must be called on a superuser/admin connection.
func BootstrapRoles(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return fmt.Errorf("%w: nil postgres pool", store.ErrUnavailable)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("%w: acquire connection for role bootstrap: %v", store.ErrUnavailable, err)
	}
	defer conn.Release()
	return bootstrapRolesOnConn(ctx, conn.Conn())
}

// BootstrapRoles runs BootstrapRoles on db after verifying durability preflight.
func (db *DB) BootstrapRoles(ctx context.Context) error {
	if db == nil || db.pool == nil {
		return fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	if err := db.HealthCheck(ctx); err != nil {
		return err
	}
	return BootstrapRoles(ctx, db.pool)
}

func bootstrapRolesOnConn(ctx context.Context, conn *pgx.Conn) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin role bootstrap tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, roleBootstrapLockKey); err != nil {
		return fmt.Errorf("acquire role bootstrap lock: %w", err)
	}
	if _, err := tx.Exec(ctx, roleBootstrapSQL); err != nil {
		return fmt.Errorf("bootstrap postgres roles and schemas: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit role bootstrap tx: %w", err)
	}
	return nil
}

// Migrate verifies fail-closed durability preflight, idempotently bootstraps
// the six roles and three schemas, and applies all pending embedded SQL
// migrations under SET LOCAL ROLE qm_owner with SHA-256 checksum verification.
func (db *DB) Migrate(ctx context.Context) (MigrateResult, error) {
	migrations, err := LoadMigrations()
	if err != nil {
		return MigrateResult{}, err
	}
	return db.migrateWith(ctx, migrations)
}

// AppliedMigrations returns all rows currently recorded in qm_core.schema_migrations
// in ascending version order.
func (db *DB) AppliedMigrations(ctx context.Context) ([]AppliedMigration, error) {
	if db == nil || db.pool == nil {
		return nil, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	return queryAppliedMigrations(ctx, db.pool)
}

func (db *DB) migrateWith(ctx context.Context, migrations []Migration) (MigrateResult, error) {
	if db == nil || db.pool == nil {
		return MigrateResult{}, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	if err := db.HealthCheck(ctx); err != nil {
		return MigrateResult{}, err
	}
	if len(migrations) == 0 {
		return MigrateResult{}, fmt.Errorf("%w: no migrations supplied", ErrMigrationDirty)
	}

	pooled, err := db.pool.Acquire(ctx)
	if err != nil {
		return MigrateResult{}, fmt.Errorf("%w: acquire connection for migrations: %v", store.ErrUnavailable, err)
	}
	conn := pooled.Conn()
	lockHeld := false
	defer func() {
		if lockHeld {
			unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, uerr := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtext($1))`, migrationLockKey); uerr != nil {
				// Never return a pooled connection that might still hold a session lock.
				_ = conn.Close(context.Background())
			}
		}
		pooled.Release()
	}()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtext($1))`, migrationLockKey); err != nil {
		return MigrateResult{}, fmt.Errorf("acquire migration advisory lock: %w", err)
	}
	lockHeld = true

	if err := bootstrapRolesOnConn(ctx, conn); err != nil {
		return MigrateResult{}, err
	}

	if err := ensureMigrationsTable(ctx, conn); err != nil {
		return MigrateResult{}, err
	}

	appliedRows, err := queryAppliedMigrations(ctx, conn)
	if err != nil {
		return MigrateResult{}, err
	}
	appliedByVer := make(map[int]AppliedMigration, len(appliedRows))
	for _, row := range appliedRows {
		appliedByVer[row.Version] = row
	}
	knownByVer := make(map[int]Migration, len(migrations))
	for _, m := range migrations {
		knownByVer[m.Version] = m
	}

	// Verify every already-applied row matches the embedded migration catalog.
	for _, row := range appliedRows {
		want, ok := knownByVer[row.Version]
		if !ok {
			return MigrateResult{}, fmt.Errorf(
				"%w: database records unknown migration version %d (%q)",
				ErrMigrationDirty, row.Version, row.Name,
			)
		}
		if row.Name != want.Name || row.Checksum != want.Checksum {
			return MigrateResult{}, fmt.Errorf(
				"%w: version %d (%q, sha256=%s) does not match embedded migration (%q, sha256=%s)",
				ErrMigrationChecksumMismatch, row.Version, row.Name, row.Checksum, want.Name, want.Checksum,
			)
		}
	}

	var res MigrateResult
	for _, m := range migrations {
		if _, done := appliedByVer[m.Version]; done {
			res.AlreadyApplied = append(res.AlreadyApplied, m.Version)
			if m.Version > res.CurrentVersion {
				res.CurrentVersion = m.Version
			}
			continue
		}
		if err := applyOneMigration(ctx, conn, m); err != nil {
			return res, err
		}
		res.Applied = append(res.Applied, m.Version)
		if m.Version > res.CurrentVersion {
			res.CurrentVersion = m.Version
		}
	}
	if slices.Contains(res.Applied, 11) {
		// Migration 11 dropped the restore barrier, so nothing will restore a
		// connection limit a barrier fence lowered.
		if _, err := conn.Exec(ctx, `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I CONNECTION LIMIT -1', current_database()); END $$`); err != nil {
			return res, fmt.Errorf("reset database connection limit: %w", err)
		}
	}
	if res.CurrentVersion >= 11 {
		if _, err := conn.Exec(ctx, retireAuthoritySQL); err != nil {
			return res, fmt.Errorf("retire qm_authority role: %w", err)
		}
	}
	return res, nil
}

func ensureMigrationsTable(ctx context.Context, conn *pgx.Conn) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin schema_migrations bootstrap tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, `SET LOCAL ROLE qm_owner`); err != nil {
		return fmt.Errorf("set local role qm_owner: %w", err)
	}
	if _, err := tx.Exec(ctx, ensureMigrationsTableSQL); err != nil {
		return fmt.Errorf("ensure qm_core.schema_migrations: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit schema_migrations bootstrap tx: %w", err)
	}
	return nil
}

func applyOneMigration(ctx context.Context, conn *pgx.Conn, m Migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin migration %04d (%s): %w", m.Version, m.Name, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, `SET LOCAL ROLE qm_owner`); err != nil {
		return fmt.Errorf("migration %04d (%s): set local role qm_owner: %w", m.Version, m.Name, err)
	}
	if _, err := tx.Exec(ctx, m.SQL); err != nil {
		return fmt.Errorf("migration %04d (%s): execute sql: %w", m.Version, m.Name, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.schema_migrations (version, name, checksum_sha256)
		VALUES ($1, $2, $3)
	`, m.Version, m.Name, m.Checksum); err != nil {
		return fmt.Errorf("migration %04d (%s): record schema_migrations: %w", m.Version, m.Name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit migration %04d (%s): %w", m.Version, m.Name, err)
	}
	return nil
}

type queryRows interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func queryAppliedMigrations(ctx context.Context, q queryRows) ([]AppliedMigration, error) {
	rows, err := q.Query(ctx, `
		SELECT version, name, checksum_sha256, applied_at
		FROM qm_core.schema_migrations
		ORDER BY version ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("query qm_core.schema_migrations: %w", err)
	}
	defer rows.Close()

	var out []AppliedMigration
	for rows.Next() {
		var m AppliedMigration
		if err := rows.Scan(&m.Version, &m.Name, &m.Checksum, &m.AppliedAt); err != nil {
			return nil, fmt.Errorf("scan qm_core.schema_migrations: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate qm_core.schema_migrations: %w", err)
	}
	return out, nil
}
