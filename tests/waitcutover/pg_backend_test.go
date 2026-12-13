package waitcutover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// qualStoreEnv selects the authority storage backend for the qualification
// cases. Unset (the default) uses the in-memory reference store; "postgres"
// runs every case against a real ephemeral PostgreSQL cluster through
// postgres.AuthorityStore, with the Witness kept outside PGDATA.
const qualStoreEnv = "QM_WAITCUTOVER_STORE"

const qualPGTemplateDB = "qm_qual_template"

type qualPGCluster struct {
	root      string
	pgData    string
	socketDir string
	osUser    string
	pgCtl     string
	maint     *postgres.DB
	dbSeq     atomic.Int64

	mu   sync.Mutex
	free []*qualPGDatabase
	all  []*qualPGDatabase
}

// qualPGDatabase is one cloned qualification database with its superuser
// (fault-injection only), qm_authority, qm_app, and qm_worker pools. Databases
// are reset and reused across engines to keep the fsync=on suite fast.
type qualPGDatabase struct {
	name     string
	admin    *postgres.DB
	authDB   *postgres.DB
	appDB    *postgres.DB
	workerDB *postgres.DB
}

// qualPGDBName is the allowlist for every identifier interpolated into
// utility statements (CREATE/COMMENT/DROP DATABASE accept no bind parameters).
var qualPGDBName = regexp.MustCompile(`^qm_qual_[a-z0-9_]+$`)

var qualPG *qualPGCluster

func qualPGMode() bool { return os.Getenv(qualStoreEnv) == "postgres" }

// qualPGFindBins locates initdb and pg_ctl on PATH or in the standard Debian
// and Homebrew locations.
func qualPGFindBins() (initdb, pgCtl string, err error) {
	dirs := filepath.SplitList(os.Getenv("PATH"))
	if matches, gerr := filepath.Glob("/usr/lib/postgresql/*/bin"); gerr == nil {
		sort.Sort(sort.Reverse(sort.StringSlice(matches)))
		dirs = append(dirs, matches...)
	}
	dirs = append(dirs, "/usr/bin", "/usr/local/bin", "/opt/homebrew/bin")
	find := func(name string) string {
		for _, d := range dirs {
			if d == "" {
				continue
			}
			p := filepath.Join(d, name)
			if st, serr := os.Stat(p); serr == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
				return p
			}
		}
		return ""
	}
	initdb, pgCtl = find("initdb"), find("pg_ctl")
	if initdb == "" || pgCtl == "" || find("postgres") == "" {
		return "", "", errors.New("PostgreSQL server binaries (initdb, postgres, pg_ctl) not found on PATH or in /usr/lib/postgresql/*/bin")
	}
	return initdb, pgCtl, nil
}

func qualPGScrubbedEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PG") {
			env = append(env, kv)
		}
	}
	return append(env, "LC_ALL=C")
}

func qualPGRun(bin string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = qualPGScrubbedEnv()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %v\n%s", filepath.Base(bin), strings.Join(args, " "), err, out.String())
	}
	return nil
}

// qualPGUtilityExec runs a database-level utility statement for an
// allowlisted database name; installation markers come from constants.
func (c *qualPGCluster) qualPGUtilityExec(ctx context.Context, stmt, db string) error {
	if !qualPGDBName.MatchString(db) {
		return fmt.Errorf("refusing non-allowlisted database name %q", db)
	}
	if !waitauthority.ValidateIdentifier(qualInstallID) {
		return fmt.Errorf("invalid installation marker %q", qualInstallID)
	}
	var sql string
	switch stmt {
	case "create":
		sql = "CREATE DATABASE " + pgx.Identifier{db}.Sanitize()
	case "clone":
		sql = "CREATE DATABASE " + pgx.Identifier{db}.Sanitize() + " TEMPLATE " + pgx.Identifier{qualPGTemplateDB}.Sanitize()
	case "mark":
		sql = "COMMENT ON DATABASE " + pgx.Identifier{db}.Sanitize() + " IS '" + postgres.IdentityCommentPrefix + qualInstallID + "'"
	case "drop":
		sql = "DROP DATABASE IF EXISTS " + pgx.Identifier{db}.Sanitize() + " WITH (FORCE)"
	default:
		return fmt.Errorf("unknown utility statement %q", stmt)
	}
	_, err := c.maint.Pool().Exec(ctx, sql)
	return err
}

// qualPGStartIfEnabled boots one private fsync=on cluster for the whole test
// process (Unix socket only, peer auth mapped to the six managed roles) and
// migrates a template database that every engine clones.
func qualPGStartIfEnabled() (func(), error) {
	if !qualPGMode() {
		return func() {}, nil
	}
	initdb, pgCtl, err := qualPGFindBins()
	if err != nil {
		return nil, err
	}
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp("", "qmqual-*")
	if err != nil {
		return nil, err
	}
	c := &qualPGCluster{root: root, pgData: filepath.Join(root, "data"), socketDir: filepath.Join(root, "s"), osUser: u.Username, pgCtl: pgCtl}
	fail := func(err error) (func(), error) {
		c.stop()
		return nil, err
	}
	if err := os.MkdirAll(c.socketDir, 0o700); err != nil {
		return fail(err)
	}
	if err := qualPGRun(initdb, "-D", c.pgData, "--encoding=UTF8", "--locale=C", "--auth=peer", "--data-checksums"); err != nil {
		return fail(err)
	}
	conf := fmt.Sprintf("listen_addresses = ''\nunix_socket_directories = '%s'\nunix_socket_permissions = 0700\n"+
		"max_connections = 200\nshared_buffers = 32MB\nfsync = on\nsynchronous_commit = on\nfull_page_writes = on\n",
		strings.ReplaceAll(c.socketDir, "'", "''"))
	if err := os.WriteFile(filepath.Join(c.pgData, "postgresql.conf"), []byte(conf), 0o600); err != nil {
		return fail(err)
	}
	if err := os.WriteFile(filepath.Join(c.pgData, "pg_hba.conf"), []byte("local all all peer map=qm_local\n"), 0o600); err != nil {
		return fail(err)
	}
	var ident strings.Builder
	sysTok := qualPGAuthIdent(u.Username)
	fmt.Fprintf(&ident, "qm_local %s %s\n", sysTok, sysTok)
	for _, role := range postgres.ManagedRoles {
		fmt.Fprintf(&ident, "qm_local %s %s\n", sysTok, role)
	}
	if err := os.WriteFile(filepath.Join(c.pgData, "pg_ident.conf"), []byte(ident.String()), 0o600); err != nil {
		return fail(err)
	}
	if err := qualPGRun(pgCtl, "-D", c.pgData, "-l", filepath.Join(root, "pg.log"), "-w", "-t", "60", "start"); err != nil {
		return fail(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c.maint, err = postgres.Open(ctx, postgres.Config{
		SocketDir: c.socketDir, Database: "postgres", Role: u.Username, AllowEmptyIdentity: true, MaxConns: 2,
	})
	if err != nil {
		return fail(err)
	}
	if err := c.qualPGUtilityExec(ctx, "create", qualPGTemplateDB); err != nil {
		return fail(err)
	}
	if err := c.qualPGUtilityExec(ctx, "mark", qualPGTemplateDB); err != nil {
		return fail(err)
	}
	tmpl, err := postgres.Open(ctx, c.config(qualPGTemplateDB, u.Username))
	if err != nil {
		return fail(err)
	}
	_, merr := tmpl.Migrate(ctx)
	if merr == nil {
		_, merr = tmpl.EnsureIdentity(ctx, qualInstallID, qualInstallID)
	}
	tmpl.Close()
	if merr != nil {
		return fail(merr)
	}
	qualPG = c
	fmt.Printf("waitcutover: authority storage backend = postgres (%s)\n", c.pgData)
	return c.stop, nil
}

func qualPGAuthIdent(s string) string {
	if strings.ContainsAny(s, " \t#\"'") {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return s
}

func (c *qualPGCluster) config(db, role string) postgres.Config {
	return postgres.Config{
		SocketDir:              c.socketDir,
		Database:               db,
		Role:                   role,
		ExpectedInstallationID: qualInstallID,
		MaxConns:               4,
	}
}

// acquire returns a clean qualification database, cloning a new one from the
// migrated template only when none is free.
func (c *qualPGCluster) acquire(ctx context.Context) (*qualPGDatabase, error) {
	c.mu.Lock()
	if n := len(c.free); n > 0 {
		d := c.free[n-1]
		c.free = c.free[:n-1]
		c.mu.Unlock()
		return d, nil
	}
	c.mu.Unlock()
	name := fmt.Sprintf("qm_qual_%d", c.dbSeq.Add(1))
	if err := c.qualPGUtilityExec(ctx, "clone", name); err != nil {
		return nil, fmt.Errorf("clone %s: %w", name, err)
	}
	if err := c.qualPGUtilityExec(ctx, "mark", name); err != nil {
		return nil, fmt.Errorf("mark %s: %w", name, err)
	}
	adminCfg := c.config(name, c.osUser)
	adminCfg.MaxConns = 2
	admin, err := postgres.Open(ctx, adminCfg)
	if err != nil {
		return nil, fmt.Errorf("open %s as admin: %w", name, err)
	}
	authCfg := c.config(name, postgres.RoleAuthority)
	authCfg.RequireIdentityTable = true
	authDB, err := postgres.Open(ctx, authCfg)
	if err != nil {
		admin.Close()
		return nil, fmt.Errorf("open %s as qm_authority: %w", name, err)
	}
	appCfg := c.config(name, postgres.RoleApp)
	appCfg.MaxConns = 1
	appDB, err := postgres.Open(ctx, appCfg)
	if err != nil {
		authDB.Close()
		admin.Close()
		return nil, fmt.Errorf("open %s as qm_app: %w", name, err)
	}
	workerCfg := c.config(name, postgres.RoleWorker)
	workerCfg.MaxConns = 1
	workerDB, err := postgres.Open(ctx, workerCfg)
	if err != nil {
		appDB.Close()
		authDB.Close()
		admin.Close()
		return nil, fmt.Errorf("open %s as qm_worker: %w", name, err)
	}
	d := &qualPGDatabase{name: name, admin: admin, authDB: authDB, appDB: appDB, workerDB: workerDB}
	c.mu.Lock()
	c.all = append(c.all, d)
	c.mu.Unlock()
	return d, nil
}

// release wipes every authority row and task (bypassing triggers as the
// superuser, like a fresh restore) and returns the database to the free list.
func (c *qualPGCluster) release(d *qualPGDatabase) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tx, err := d.admin.Pool().Begin(ctx)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	for _, stmt := range []string{
		`SET LOCAL session_replication_role = replica`,
		`DELETE FROM qm_auth.audit_log`, `DELETE FROM qm_auth.outbox`, `DELETE FROM qm_auth.idempotency_keys`,
		`DELETE FROM qm_auth.cancellations`, `DELETE FROM qm_auth.deliveries`, `DELETE FROM qm_auth.submissions`,
		`DELETE FROM qm_auth.challenges`, `DELETE FROM qm_auth.obligations`, `DELETE FROM qm_auth.used_child_instances`,
		`DELETE FROM qm_auth.effect_slots`, `DELETE FROM qm_auth.receipts`, `DELETE FROM qm_auth.decisions`,
		`DELETE FROM qm_auth.targets`, `DELETE FROM qm_auth.close_proofs`, `DELETE FROM qm_auth.task_authority`,
		`DELETE FROM qm_auth.verifier_verdicts`, `DELETE FROM qm_auth.commits`, `DELETE FROM qm_auth.installations`,
		`DELETE FROM qm_core.tasks`,
	} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return // leave the database out of the free list
		}
	}
	if tx.Commit(ctx) != nil {
		return
	}
	c.mu.Lock()
	c.free = append(c.free, d)
	c.mu.Unlock()
}

func (c *qualPGCluster) stop() {
	c.mu.Lock()
	for _, d := range c.all {
		d.workerDB.Close()
		d.appDB.Close()
		d.authDB.Close()
		d.admin.Close()
	}
	c.mu.Unlock()
	if c.maint != nil {
		c.maint.Close()
	}
	if c.pgCtl != "" {
		_ = qualPGRun(c.pgCtl, "-D", c.pgData, "-m", "fast", "-w", "-t", "60", "stop")
	}
	_ = os.RemoveAll(c.root)
}

// qualPGStore adapts postgres.AuthorityStore to qualStore.
type qualPGStore struct {
	*postgres.AuthorityStore
	t  *testing.T
	db *qualPGDatabase
}

// qualRawSQLProbe is implemented only by SQL-backed qualification stores: it
// attempts storage-level close bypasses that never pass through ApplyWait.
type qualRawSQLProbe interface {
	rawSQLCloseAttempts(beadID string) map[string]error
}

// rawSQLCloseAttempts tries a raw non-closed -> closed UPDATE and a raw closed
// INSERT as qm_worker, qm_app, qm_authority (without a close proof), and the
// superuser.
func (s *qualPGStore) rawSQLCloseAttempts(beadID string) map[string]error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := make(map[string]error)
	roles := map[string]*postgres.DB{
		postgres.RoleWorker:    s.db.workerDB,
		postgres.RoleApp:       s.db.appDB,
		postgres.RoleAuthority: s.db.authDB,
		"superuser":            s.db.admin,
	}
	for role, db := range roles {
		_, err := db.Pool().Exec(ctx, `UPDATE qm_core.tasks
			SET status = 'closed', close_admissions = close_admissions + 1, closed_at = now(), close_reason = 'raw bypass'
			WHERE id = $1`, beadID)
		out[role+"/update"] = err
		_, err = db.Pool().Exec(ctx, `UPDATE qm_core.tasks
			SET status = 'closed'
			WHERE id = $1`, beadID)
		out[role+"/update_status_only"] = err
		_, err = db.Pool().Exec(ctx, `INSERT INTO qm_core.tasks (id, title, status, close_admissions, closed_at)
			VALUES ($1, 'raw closed insert', 'closed', 1, now())`, beadID+"-raw-"+strings.ReplaceAll(role, "_", "-"))
		out[role+"/insert"] = err
		_, err = db.Pool().Exec(ctx, `INSERT INTO qm_core.tasks (id, title, status)
			VALUES ($1, 'raw status-only insert', 'closed')`, beadID+"-raw-min-"+strings.ReplaceAll(role, "_", "-"))
		out[role+"/insert_status_only"] = err
	}
	return out
}

func (s *qualPGStore) ReplaceStateForFaultInjection(snap *waitauthority.StateSnapshot) {
	if err := s.AuthorityStore.ReplaceStateForFaultInjection(context.Background(), snap); err != nil {
		s.t.Errorf("postgres ReplaceStateForFaultInjection: %v", err)
	}
}

// newQualPGStore takes a clean qualification database, binds a qm_authority
// AuthorityStore to it, and seeds snap. Legacy closed beads that predate the
// storage close gate are normalized in place first (as the importer does) so
// the caller's witness is anchored to exactly what storage holds.
func newQualPGStore(t *testing.T, snap *waitauthority.StateSnapshot, now time.Time) qualStore {
	t.Helper()
	c := qualPG
	if c == nil {
		t.Fatalf("postgres authority backend requested but the cluster is not running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	d, err := c.acquire(ctx)
	if err != nil {
		t.Fatalf("acquire qualification database: %v", err)
	}
	t.Cleanup(func() { c.release(d) })
	st, err := postgres.NewAuthorityStore(ctx, d.authDB, qualInstallID, postgres.WithFaultInjectionAdmin(d.admin.Pool()))
	if err != nil {
		t.Fatalf("NewAuthorityStore: %v", err)
	}
	postgres.NormalizeLegacyClosedForImport(snap, now)
	if err := st.SeedSnapshot(ctx, snap); err != nil {
		t.Fatalf("SeedSnapshot: %v", err)
	}
	return &qualPGStore{AuthorityStore: st, t: t, db: d}
}

// TestPostgresStoreQualificationSuite re-runs every manifest qualification
// case (H1-H3, D1, QMP gates, rollback) in a child process whose authority
// StorageBackend is postgres.AuthorityStore on a real fsync=on cluster. It
// fails closed on any missing PostgreSQL binary, skip, failure, or missing case.
func TestPostgresStoreQualificationSuite(t *testing.T) {
	if qualPGMode() {
		return // already the postgres child run; the cases themselves are selected explicitly
	}
	if _, _, err := qualPGFindBins(); err != nil {
		t.Fatalf("postgres qualification requires PostgreSQL server binaries: %v", err)
	}
	root := repoRoot(t)
	m, err := LoadManifest(filepath.Join(root, "testdata", "wait-transition", "manifest.json"))
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	var names []string
	for _, c := range m.Cases {
		names = append(names, regexp.QuoteMeta(c.TestName))
	}
	sort.Strings(names)
	exe, err := os.Executable()
	if err != nil {
		exe, err = filepath.Abs(os.Args[0])
		if err != nil {
			t.Fatalf("resolve test binary path: %v", err)
		}
	}
	cmd := exec.Command(exe, "-test.v", "-test.count=1", "-test.timeout=30m",
		"-test.run", "^("+strings.Join(names, "|")+")$")
	cmd.Dir = filepath.Join(root, "tests", "waitcutover")
	env := setEnvVar(os.Environ(), qualStoreEnv, "postgres")
	env = setEnvVar(env, "WAITCUTOVER_REPO_ROOT", root)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	text := string(out)
	if err != nil {
		t.Fatalf("postgres qualification run failed: %v\n%s", err, text)
	}
	if !strings.Contains(text, "waitcutover: authority storage backend = postgres") {
		t.Fatalf("child run did not activate the postgres backend:\n%s", text)
	}
	for _, bad := range []string{"--- SKIP", "--- FAIL", "testing: warning: no tests to run"} {
		if strings.Contains(text, bad) {
			t.Fatalf("postgres qualification run contains %q:\n%s", bad, text)
		}
	}
	for _, c := range m.Cases {
		if !strings.Contains(text, "--- PASS: "+c.TestName+" ") {
			t.Fatalf("postgres qualification case %s (%s) did not pass:\n%s", c.CaseID, c.TestName, text)
		}
	}
	t.Logf("postgres backend: %d/%d qualification cases passed", len(m.Cases), len(m.Cases))
}
