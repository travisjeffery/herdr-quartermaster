package postgres

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

const (
	// MinPGVersionNum is the minimum supported PostgreSQL server version (16.0).
	MinPGVersionNum = 160000
	// DefaultDatabase is the default PostgreSQL database name for Quartermaster.
	DefaultDatabase = "quartermaster"
	// DefaultPort is the default PostgreSQL port.
	DefaultPort = 5432
	// IdentityCommentPrefix prefixes the database COMMENT ownership marker set by `store init`.
	IdentityCommentPrefix = "quartermaster-store:v1:"

	RoleOwner     = "qm_owner"
	RoleAuthority = "qm_authority"
	RoleApp       = "qm_app"
	RoleWorker    = "qm_worker"
	RoleBackup    = "qm_backup"
	RoleReadOnly  = "qm_readonly"

	defaultMaxConns          int32 = 16
	defaultMinConns          int32 = 0
	defaultMaxConnLifetime         = 30 * time.Minute
	defaultMaxConnIdleTime         = 5 * time.Minute
	defaultHealthCheckPeriod       = 30 * time.Second
	defaultConnectTimeout          = 5 * time.Second
	defaultApplicationName         = "quartermaster"
)

// ManagedRoles lists the six canonical PostgreSQL roles provisioned by role bootstrap.
var ManagedRoles = []string{
	RoleOwner,
	RoleAuthority,
	RoleApp,
	RoleWorker,
	RoleBackup,
	RoleReadOnly,
}

var (
	// ErrDurabilityPreflight indicates one or more fail-closed durability or
	// server-posture checks failed when opening or probing PostgreSQL.
	ErrDurabilityPreflight = errors.New("postgres durability preflight failed")
	// ErrForeignInstance indicates the target PostgreSQL cluster lacks
	// Quartermaster's ownership marker or mismatches the expected identity/PGDATA.
	ErrForeignInstance = errors.New("postgres foreign or unmarked instance refused")
	// ErrMigrationChecksumMismatch indicates an applied migration in the database
	// has a different name or SHA-256 checksum than the embedded SQL migration.
	ErrMigrationChecksumMismatch = errors.New("postgres migration checksum mismatch")
	// ErrMigrationDirty indicates the database contains an unrecognized migration
	// version or inconsistent migration metadata.
	ErrMigrationDirty = errors.New("postgres migration state invalid")
)

// Config configures a fail-closed PostgreSQL connection pool.
type Config struct {
	// ConnString is an optional explicit PostgreSQL DSN/URI. When empty,
	// SocketDir (preferred for local clusters) or Host, Port, Database, and Role
	// build an explicit connection configuration that ignores ambient PG* env vars.
	ConnString string

	// Local Unix socket directory (must be an absolute path when set) or TCP host.
	SocketDir string
	Host      string
	Port      int
	Database  string
	Role      string
	Password  string

	// Optional TLS configuration (e.g. Tailnet TLS 1.3 + mTLS for remote workers).
	TLSConfig *tls.Config

	// Pool sizing and timeouts.
	MaxConns          int32
	MinConns          int32
	MaxConnLifetime   time.Duration
	MaxConnIdleTime   time.Duration
	HealthCheckPeriod time.Duration
	ConnectTimeout    time.Duration
	ApplicationName   string

	// Fail-closed durability & cluster-ownership preflight policy.
	ExpectedInstallationID string
	ExpectedHistoryLineage string
	ExpectedPGData         string
	RequireIdentityTable   bool
	AllowEmptyIdentity     bool
	AllowWildcardListen    bool
}

// DurabilitySnapshot holds the live server settings and ownership markers read
// during fail-closed startup and health preflight.
type DurabilitySnapshot struct {
	FSync                string `json:"fsync"`
	SynchronousCommit    string `json:"synchronous_commit"`
	FullPageWrites       string `json:"full_page_writes"`
	DataChecksums        string `json:"data_checksums"`
	ServerVersionNum     int    `json:"server_version_num"`
	ServerVersion        string `json:"server_version"`
	ListenAddresses      string `json:"listen_addresses"`
	DataDirectory        string `json:"data_directory"`
	DatabaseComment      string `json:"database_comment"`
	HasStoreIdentity     bool   `json:"has_store_identity"`
	CanReadStoreIdentity bool   `json:"can_read_store_identity"`
	IdentityRowCount     int    `json:"identity_row_count"`
	InstallationID       string `json:"installation_id"`
	HistoryLineage       string `json:"history_lineage"`
	SchemaEpoch          int64  `json:"schema_epoch"`
	CurrentUser          string `json:"current_user"`
}

// PreflightError reports one or more fail-closed durability or identity violations.
type PreflightError struct {
	Snapshot DurabilitySnapshot
	Failures []string
	Foreign  bool
}

func (e *PreflightError) Error() string {
	if e == nil {
		return ""
	}
	prefix := ErrDurabilityPreflight.Error()
	if e.Foreign && len(e.Failures) == 1 {
		prefix = ErrForeignInstance.Error()
	}
	return fmt.Sprintf("%s: %s", prefix, strings.Join(e.Failures, "; "))
}

func (e *PreflightError) Unwrap() []error {
	if e == nil {
		return nil
	}
	errs := []error{ErrDurabilityPreflight, store.ErrUnavailable}
	if e.Foreign {
		errs = append(errs, ErrForeignInstance)
	}
	return errs
}

// DB wraps a validated pgxpool.Pool and its verified durability posture.
type DB struct {
	cfg      Config
	poolCfg  *pgxpool.Config
	pool     *pgxpool.Pool
	mu       sync.RWMutex
	snapshot DurabilitySnapshot
	// gated is set for writer roles held behind the restore/reopen barrier.
	gated bool
}

// Open dials PostgreSQL, enforces the fail-closed durability and ownership
// preflight before returning, and closes the pool immediately on any failure.
//
// For the writer roles (qm_app, qm_worker, qm_authority) Open also runs the
// restore/reopen barrier gate after the preflight, and every connection the
// pool opens later runs it again before use, so a writer whose server was
// restored underneath it cannot reconnect until the barrier is released.
func Open(ctx context.Context, cfg Config) (*DB, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	poolCfg, err := buildPoolConfig(cfg)
	if err != nil {
		return nil, err
	}
	gated := IsReopenGatedRole(poolCfg.ConnConfig.User)
	if gated {
		// Check every physical writer session, including initial pool fill and
		// transparent reconnects. Never arm a pool after handing out a conn.
		poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			snap, err := queryDurability(ctx, conn)
			if err != nil {
				return err
			}
			if err := EvaluateDurability(snap, cfg); err != nil {
				return err
			}
			return checkReopenGate(ctx, conn)
		}
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("%w: connect postgres: %v", store.ErrUnavailable, err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("%w: ping postgres: %w", store.ErrUnavailable, err)
	}
	snap, err := queryDurabilityPool(ctx, pool)
	if err != nil {
		pool.Close()
		return nil, err
	}
	if err := EvaluateDurability(snap, cfg); err != nil {
		pool.Close()
		return nil, err
	}
	db := &DB{
		cfg:      cfg,
		poolCfg:  poolCfg.Copy(),
		pool:     pool,
		snapshot: snap,
		gated:    gated,
	}

	return db, nil
}

// Pool returns the underlying pgxpool.Pool.
func (db *DB) Pool() *pgxpool.Pool {
	if db == nil {
		return nil
	}
	return db.pool
}

// Config returns a copy of the Config used to open db.
func (db *DB) Config() Config {
	if db == nil {
		return Config{}
	}
	cp := db.cfg
	if cp.TLSConfig != nil {
		cp.TLSConfig = cp.TLSConfig.Clone()
	}
	return cp
}

// Durability returns the most recently verified DurabilitySnapshot.
func (db *DB) Durability() DurabilitySnapshot {
	if db == nil {
		return DurabilitySnapshot{}
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.snapshot
}

// HealthCheck re-runs the fail-closed durability and ownership preflight against
// the live server and refreshes the cached snapshot on success.
func (db *DB) HealthCheck(ctx context.Context) error {
	if db == nil || db.pool == nil {
		return fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	snap, err := queryDurabilityPool(ctx, db.pool)
	if err != nil {
		return err
	}
	if err := EvaluateDurability(snap, db.cfg); err != nil {
		return err
	}
	if db.gated {
		if err := db.CheckReopenGate(ctx); err != nil {
			return err
		}
	}
	db.mu.Lock()
	db.snapshot = snap
	db.mu.Unlock()
	return nil
}

// DialDedicated opens a dedicated non-pooled *pgx.Conn (for LISTEN/NOTIFY
// consumers) using db's validated connection config and runs the fail-closed
// durability preflight before returning.
func (db *DB) DialDedicated(ctx context.Context) (*pgx.Conn, error) {
	if db == nil || db.poolCfg == nil {
		return nil, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	connCfg := db.poolCfg.ConnConfig.Copy()
	conn, err := pgx.ConnectConfig(ctx, connCfg)
	if err != nil {
		return nil, fmt.Errorf("%w: dial dedicated postgres conn: %v", store.ErrUnavailable, err)
	}
	snap, err := queryDurability(ctx, conn)
	if err != nil {
		_ = conn.Close(context.Background())
		return nil, err
	}
	if err := EvaluateDurability(snap, db.cfg); err != nil {
		_ = conn.Close(context.Background())
		return nil, err
	}
	if db.gated {
		if err := checkReopenGate(ctx, conn); err != nil {
			_ = conn.Close(context.Background())
			return nil, err
		}
	}
	return conn, nil
}

// Close closes the underlying connection pool.
func (db *DB) Close() {
	if db == nil || db.pool == nil {
		return
	}
	db.pool.Close()
}

// EnsureIdentity idempotently creates the singleton qm_core.store_identity row
// (id = 1) and returns it. If a row already exists with a different
// installation_id or history_lineage, EnsureIdentity fails closed with
// store.ErrConflict without modifying the existing row.
func (db *DB) EnsureIdentity(ctx context.Context, installationID, historyLineage string) (store.StoreIdentity, error) {
	if db == nil || db.pool == nil {
		return store.StoreIdentity{}, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	installationID = strings.TrimSpace(installationID)
	historyLineage = strings.TrimSpace(historyLineage)
	if installationID == "" || historyLineage == "" {
		return store.StoreIdentity{}, fmt.Errorf("%w: installation_id and history_lineage are required", store.ErrInvalidInput)
	}

	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return store.StoreIdentity{}, fmt.Errorf("begin ensure identity tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.store_identity (id, installation_id, history_lineage, schema_epoch)
		VALUES (1, $1, $2, 1)
		ON CONFLICT (id) DO NOTHING
	`, installationID, historyLineage); err != nil {
		return store.StoreIdentity{}, fmt.Errorf("insert qm_core.store_identity: %w", err)
	}

	var id store.StoreIdentity
	if err := tx.QueryRow(ctx, `
		SELECT installation_id, history_lineage, schema_epoch, created_at
		FROM qm_core.store_identity
		WHERE id = 1
	`).Scan(&id.InstallationID, &id.HistoryLineage, &id.SchemaEpoch, &id.CreatedAt); err != nil {
		return store.StoreIdentity{}, fmt.Errorf("select qm_core.store_identity: %w", err)
	}

	if id.InstallationID != installationID || id.HistoryLineage != historyLineage {
		return store.StoreIdentity{}, fmt.Errorf(
			"%w: existing qm_core.store_identity (%s / %s) conflicts with requested (%s / %s)",
			store.ErrConflict, id.InstallationID, id.HistoryLineage, installationID, historyLineage,
		)
	}

	if err := tx.Commit(ctx); err != nil {
		return store.StoreIdentity{}, fmt.Errorf("commit ensure identity tx: %w", err)
	}
	return id, nil
}

// Identity reads the singleton qm_core.store_identity row.
func (db *DB) Identity(ctx context.Context) (store.StoreIdentity, error) {
	if db == nil || db.pool == nil {
		return store.StoreIdentity{}, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	var id store.StoreIdentity
	err := db.pool.QueryRow(ctx, `
		SELECT installation_id, history_lineage, schema_epoch, created_at
		FROM qm_core.store_identity
		WHERE id = 1
	`).Scan(&id.InstallationID, &id.HistoryLineage, &id.SchemaEpoch, &id.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.StoreIdentity{}, fmt.Errorf("store identity: %w", store.ErrNotFound)
	}
	if err != nil {
		return store.StoreIdentity{}, fmt.Errorf("query qm_core.store_identity: %w", err)
	}
	return id, nil
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func queryDurabilityPool(ctx context.Context, pool *pgxpool.Pool) (DurabilitySnapshot, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		var rb *RestoreBarrierError
		if errors.As(err, &rb) {
			return DurabilitySnapshot{}, rb
		}
		return DurabilitySnapshot{}, fmt.Errorf("%w: acquire connection for durability preflight: %v", store.ErrUnavailable, err)
	}
	defer conn.Release()
	return queryDurability(ctx, conn.Conn())
}

// queryDurability reads server durability settings, ownership markers, and
// (when visible to current_user without permission errors) qm_core.store_identity.
func queryDurability(ctx context.Context, q queryRower) (DurabilitySnapshot, error) {
	const preflightSQL = `
SELECT json_build_object(
    'fsync', current_setting('fsync'),
    'synchronous_commit', current_setting('synchronous_commit'),
    'full_page_writes', current_setting('full_page_writes'),
    'data_checksums', current_setting('data_checksums'),
    'server_version_num', current_setting('server_version_num')::int,
    'server_version', current_setting('server_version'),
    'listen_addresses', current_setting('listen_addresses'),
    'data_directory', CASE
        WHEN current_setting('is_superuser') = 'on'
          OR pg_has_role(current_user, 'pg_read_all_settings', 'USAGE')
        THEN current_setting('data_directory')
        ELSE ''
    END,
    'database_comment', COALESCE((
        SELECT shobj_description(d.oid, 'pg_database')
        FROM pg_database d
        WHERE d.datname = current_database()
    ), ''),
    'has_store_identity', EXISTS (
        SELECT 1
        FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'qm_core'
          AND c.relname = 'store_identity'
          AND c.relkind IN ('r', 'p', 'v', 'm')
    ),
    'can_read_store_identity', CASE
        WHEN EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_core')
         AND has_schema_privilege(current_user, 'qm_core', 'USAGE')
         AND EXISTS (
             SELECT 1
             FROM pg_class c
             JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'qm_core'
               AND c.relname = 'store_identity'
               AND c.relkind IN ('r', 'p', 'v', 'm')
         )
        THEN has_table_privilege(current_user, 'qm_core.store_identity', 'SELECT')
        ELSE false
    END,
    'current_user', current_user
)::text`

	var raw string
	if err := q.QueryRow(ctx, preflightSQL).Scan(&raw); err != nil {
		return DurabilitySnapshot{}, fmt.Errorf("%w: durability preflight query failed: %v", store.ErrUnavailable, err)
	}
	var snap DurabilitySnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return DurabilitySnapshot{}, fmt.Errorf("%w: parse durability snapshot: %v", store.ErrCorrupt, err)
	}

	if snap.HasStoreIdentity && snap.CanReadStoreIdentity {
		const idSQL = `
SELECT json_build_object(
    'count', (SELECT count(*) FROM qm_core.store_identity),
    'installation_id', COALESCE((SELECT installation_id FROM qm_core.store_identity WHERE id = 1), ''),
    'history_lineage', COALESCE((SELECT history_lineage FROM qm_core.store_identity WHERE id = 1), ''),
    'schema_epoch', COALESCE((SELECT schema_epoch FROM qm_core.store_identity WHERE id = 1), 0)
)::text`
		var idRaw string
		if err := q.QueryRow(ctx, idSQL).Scan(&idRaw); err != nil {
			return DurabilitySnapshot{}, fmt.Errorf("%w: query qm_core.store_identity: %v", store.ErrUnavailable, err)
		}
		var idRow struct {
			Count          int    `json:"count"`
			InstallationID string `json:"installation_id"`
			HistoryLineage string `json:"history_lineage"`
			SchemaEpoch    int64  `json:"schema_epoch"`
		}
		if err := json.Unmarshal([]byte(idRaw), &idRow); err != nil {
			return DurabilitySnapshot{}, fmt.Errorf("%w: parse qm_core.store_identity: %v", store.ErrCorrupt, err)
		}
		snap.IdentityRowCount = idRow.Count
		snap.InstallationID = idRow.InstallationID
		snap.HistoryLineage = idRow.HistoryLineage
		snap.SchemaEpoch = idRow.SchemaEpoch
	}
	return snap, nil
}

// EvaluateDurability enforces the fail-closed durability, version, bind-address,
// PGDATA, and cluster-ownership rules from RFC Section 2.1 & 2.4.
func EvaluateDurability(snap DurabilitySnapshot, cfg Config) error {
	var failures []string
	var foreign bool

	if snap.FSync != "on" {
		failures = append(failures, fmt.Sprintf("fsync=%q (require \"on\")", snap.FSync))
	}
	switch snap.SynchronousCommit {
	case "on", "remote_write", "remote_apply":
	default:
		failures = append(failures, fmt.Sprintf("synchronous_commit=%q (require on|remote_write|remote_apply)", snap.SynchronousCommit))
	}
	if snap.FullPageWrites != "on" {
		failures = append(failures, fmt.Sprintf("full_page_writes=%q (require \"on\")", snap.FullPageWrites))
	}
	if snap.DataChecksums != "on" {
		failures = append(failures, fmt.Sprintf("data_checksums=%q (require \"on\")", snap.DataChecksums))
	}
	if snap.ServerVersionNum < MinPGVersionNum {
		failures = append(failures, fmt.Sprintf("server_version_num=%d (%s; require >= %d)", snap.ServerVersionNum, snap.ServerVersion, MinPGVersionNum))
	}

	if !cfg.AllowWildcardListen && hasWildcardListenAddress(snap.ListenAddresses) {
		failures = append(failures, fmt.Sprintf("wildcard listen_addresses=%q is forbidden", snap.ListenAddresses))
	}

	if cfg.ExpectedPGData != "" && snap.DataDirectory != "" {
		got := evalSymlinksOrClean(snap.DataDirectory)
		want := evalSymlinksOrClean(cfg.ExpectedPGData)
		if got != want {
			foreign = true
			failures = append(failures, fmt.Sprintf("server data_directory %q != configured PGDATA %q", got, want))
		}
	}

	if !cfg.AllowEmptyIdentity {
		idFailures, idForeign := evaluateIdentity(snap, cfg)
		failures = append(failures, idFailures...)
		if idForeign {
			foreign = true
		}
	}

	if len(failures) == 0 {
		return nil
	}
	return &PreflightError{
		Snapshot: snap,
		Failures: failures,
		Foreign:  foreign,
	}
}

func evaluateIdentity(snap DurabilitySnapshot, cfg Config) ([]string, bool) {
	if snap.HasStoreIdentity && snap.CanReadStoreIdentity && snap.IdentityRowCount > 0 {
		switch {
		case snap.IdentityRowCount != 1 || strings.TrimSpace(snap.InstallationID) == "" || strings.TrimSpace(snap.HistoryLineage) == "":
			return []string{fmt.Sprintf("qm_core.store_identity invalid (rows=%d, installation_id=%q, history_lineage=%q)", snap.IdentityRowCount, snap.InstallationID, snap.HistoryLineage)}, true
		case cfg.ExpectedInstallationID != "" && snap.InstallationID != cfg.ExpectedInstallationID:
			return []string{fmt.Sprintf("qm_core.store_identity installation_id=%q != expected %q", snap.InstallationID, cfg.ExpectedInstallationID)}, true
		case cfg.ExpectedHistoryLineage != "" && snap.HistoryLineage != cfg.ExpectedHistoryLineage:
			return []string{fmt.Sprintf("qm_core.store_identity history_lineage=%q != expected %q", snap.HistoryLineage, cfg.ExpectedHistoryLineage)}, true
		default:
			return nil, false
		}
	}
	if cfg.RequireIdentityTable {
		switch {
		case !snap.HasStoreIdentity:
			return []string{"qm_core.store_identity table is missing"}, true
		case !snap.CanReadStoreIdentity:
			return []string{fmt.Sprintf("role %q lacks USAGE/SELECT on qm_core.store_identity", snap.CurrentUser)}, true
		default:
			return []string{fmt.Sprintf("qm_core.store_identity has %d rows (require 1)", snap.IdentityRowCount)}, true
		}
	}
	commentID, ok := strings.CutPrefix(strings.TrimSpace(snap.DatabaseComment), IdentityCommentPrefix)
	commentID = strings.TrimSpace(commentID)
	switch {
	case !ok || commentID == "":
		return []string{"database lacks Quartermaster ownership marker"}, true
	case cfg.ExpectedInstallationID != "" && commentID != cfg.ExpectedInstallationID:
		return []string{fmt.Sprintf("database ownership marker %q != expected %q", commentID, cfg.ExpectedInstallationID)}, true
	default:
		return nil, false
	}
}

func hasWildcardListenAddress(listen string) bool {
	for _, tok := range strings.Split(listen, ",") {
		addr := strings.TrimSpace(tok)
		if addr == "" {
			continue
		}
		if addr == "*" {
			return true
		}
		if ip := net.ParseIP(addr); ip != nil && ip.IsUnspecified() {
			return true
		}
	}
	return false
}

func evalSymlinksOrClean(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
}

func buildPoolConfig(cfg Config) (*pgxpool.Config, error) {
	if strings.ContainsRune(cfg.ConnString, 0) {
		return nil, fmt.Errorf("%w: connection string contains NUL byte", store.ErrInvalidInput)
	}

	var (
		poolCfg *pgxpool.Config
		err     error
	)

	if strings.TrimSpace(cfg.ConnString) != "" {
		if strings.TrimSpace(cfg.SocketDir) != "" || strings.TrimSpace(cfg.Host) != "" ||
			cfg.Port != 0 || strings.TrimSpace(cfg.Database) != "" ||
			strings.TrimSpace(cfg.Role) != "" || cfg.Password != "" {
			return nil, fmt.Errorf("%w: ConnString cannot be combined with SocketDir/Host/Port/Database/Role/Password", store.ErrInvalidInput)
		}
		poolCfg, err = pgxpool.ParseConfig(cfg.ConnString)
		if err != nil {
			return nil, fmt.Errorf("%w: parse postgres connection string: %v", store.ErrInvalidInput, err)
		}
		if cfg.TLSConfig != nil {
			poolCfg.ConnConfig.TLSConfig = cfg.TLSConfig.Clone()
			poolCfg.ConnConfig.Fallbacks = nil
		}
	} else {
		host, err := resolveTargetHost(cfg)
		if err != nil {
			return nil, err
		}
		port := cfg.Port
		if port == 0 {
			port = DefaultPort
		}
		if port < 1 || port > 65535 {
			return nil, fmt.Errorf("%w: invalid postgres port %d", store.ErrInvalidInput, port)
		}
		database := strings.TrimSpace(cfg.Database)
		if database == "" {
			database = DefaultDatabase
		}
		role := strings.TrimSpace(cfg.Role)
		if role == "" {
			u, uerr := user.Current()
			if uerr != nil || strings.TrimSpace(u.Username) == "" {
				return nil, fmt.Errorf("%w: postgres role is required (cannot resolve OS user)", store.ErrInvalidInput)
			}
			role = u.Username
		}
		for _, field := range []struct{ name, val string }{
			{"host", host},
			{"database", database},
			{"role", role},
			{"password", cfg.Password},
		} {
			if strings.ContainsRune(field.val, 0) {
				return nil, fmt.Errorf("%w: postgres %s contains NUL byte", store.ErrInvalidInput, field.name)
			}
		}

		appName := strings.TrimSpace(cfg.ApplicationName)
		if appName == "" {
			appName = defaultApplicationName
		}
		connectTimeout := cfg.ConnectTimeout
		if connectTimeout <= 0 {
			connectTimeout = defaultConnectTimeout
		}
		timeoutSec := max(int(connectTimeout.Seconds()), 1)
		// pgx clears TLSConfig.Certificates and GetClientCertificate when
		// sslcertmode=disable; require client-certificate presentation when
		// the caller supplies client credentials in TLSConfig.
		sslCertMode := sslCertModeForTLSConfig(cfg.TLSConfig)

		// Override every libpq environment-derived setting so ambient PGHOST,
		// PGPORT, PGDATABASE, PGUSER, PGPASSWORD, PGPASSFILE, PGSSL*, PGOPTIONS,
		// or PGSERVICE values can never redirect a connection to a foreign cluster.
		dsn := strings.Join([]string{
			"host=" + quoteConnValue(host),
			"port=" + strconv.Itoa(port),
			"dbname=" + quoteConnValue(database),
			"user=" + quoteConnValue(role),
			"password=" + quoteConnValue(cfg.Password),
			"sslmode=disable",
			"sslcertmode=" + sslCertMode,
			"sslrootcert=''",
			"sslcert=''",
			"sslkey=''",
			"sslpassword=''",
			"sslsni=0",
			"sslnegotiation=postgres",
			"passfile=''",
			"options=''",
			"timezone=''",
			"target_session_attrs=any",
			"channel_binding=prefer",
			"require_auth=''",
			"min_protocol_version=3.0",
			"max_protocol_version=3.0",
			"connect_timeout=" + strconv.Itoa(timeoutSec),
			"application_name=" + quoteConnValue(appName),
		}, " ")

		poolCfg, err = pgxpool.ParseConfig(dsn)
		if err != nil {
			return nil, fmt.Errorf("%w: build postgres config: %v", store.ErrInvalidInput, err)
		}

		// Explicitly pin all connection fields post-parse so zero fallback or
		// ambient runtime parameter can survive.
		poolCfg.ConnConfig.Host = host
		poolCfg.ConnConfig.Port = uint16(port)
		poolCfg.ConnConfig.Database = database
		poolCfg.ConnConfig.User = role
		poolCfg.ConnConfig.Password = cfg.Password
		poolCfg.ConnConfig.Fallbacks = nil
		poolCfg.ConnConfig.SSLCertMode = sslCertMode
		if cfg.TLSConfig != nil {
			poolCfg.ConnConfig.TLSConfig = cfg.TLSConfig.Clone()
		} else {
			poolCfg.ConnConfig.TLSConfig = nil
		}
		poolCfg.ConnConfig.ConnectTimeout = connectTimeout
		poolCfg.ConnConfig.RuntimeParams = map[string]string{
			"application_name": appName,
		}
	}

	applyPoolDefaults(poolCfg, cfg)
	return poolCfg, nil
}

func sslCertModeForTLSConfig(tc *tls.Config) string {
	if tc != nil && (len(tc.Certificates) > 0 || tc.GetClientCertificate != nil) {
		return "require"
	}
	return "disable"
}

func resolveTargetHost(cfg Config) (string, error) {
	sock := strings.TrimSpace(cfg.SocketDir)
	host := strings.TrimSpace(cfg.Host)
	if sock == "" && host == "" {
		return "", fmt.Errorf("%w: postgres SocketDir, Host, or ConnString is required (ambient PGHOST is never inherited)", store.ErrInvalidInput)
	}
	if sock != "" {
		if !filepath.IsAbs(sock) {
			return "", fmt.Errorf("%w: postgres SocketDir %q must be an absolute path", store.ErrInvalidInput, sock)
		}
		sock = filepath.Clean(sock)
		if host != "" && filepath.Clean(host) != sock {
			return "", fmt.Errorf("%w: conflicting postgres SocketDir %q and Host %q", store.ErrInvalidInput, sock, host)
		}
		return sock, nil
	}
	return host, nil
}

func applyPoolDefaults(poolCfg *pgxpool.Config, cfg Config) {
	if cfg.MaxConns > 0 {
		poolCfg.MaxConns = cfg.MaxConns
	} else if poolCfg.MaxConns <= 0 {
		poolCfg.MaxConns = defaultMaxConns
	}
	if cfg.MinConns >= 0 && cfg.MinConns <= poolCfg.MaxConns {
		poolCfg.MinConns = cfg.MinConns
	} else {
		poolCfg.MinConns = defaultMinConns
	}
	if cfg.MaxConnLifetime > 0 {
		poolCfg.MaxConnLifetime = cfg.MaxConnLifetime
	} else {
		poolCfg.MaxConnLifetime = defaultMaxConnLifetime
	}
	if cfg.MaxConnIdleTime > 0 {
		poolCfg.MaxConnIdleTime = cfg.MaxConnIdleTime
	} else {
		poolCfg.MaxConnIdleTime = defaultMaxConnIdleTime
	}
	if cfg.HealthCheckPeriod > 0 {
		poolCfg.HealthCheckPeriod = cfg.HealthCheckPeriod
	} else {
		poolCfg.HealthCheckPeriod = defaultHealthCheckPeriod
	}
	if cfg.ConnectTimeout > 0 {
		poolCfg.ConnConfig.ConnectTimeout = cfg.ConnectTimeout
	} else if poolCfg.ConnConfig.ConnectTimeout <= 0 {
		poolCfg.ConnConfig.ConnectTimeout = defaultConnectTimeout
	}
}

// quoteConnValue formats v as a libpq single-quoted keyword value.
func quoteConnValue(v string) string {
	var b strings.Builder
	b.Grow(len(v) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(v); i++ {
		if v[i] == '\'' || v[i] == '\\' {
			b.WriteByte('\\')
		}
		b.WriteByte(v[i])
	}
	b.WriteByte('\'')
	return b.String()
}
