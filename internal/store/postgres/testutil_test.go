package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/testleak"
)

type pgBins struct {
	InitDB    string
	Postgres  string
	PGCtl     string
	PSQL      string
	PGDump    string
	PGRestore string
}

func findPGBins(t *testing.T) pgBins {
	t.Helper()
	var searchDirs []string
	if p := os.Getenv("PATH"); p != "" {
		searchDirs = append(searchDirs, filepath.SplitList(p)...)
	}
	if matches, err := filepath.Glob("/usr/lib/postgresql/*/bin"); err == nil {
		sort.Sort(sort.Reverse(sort.StringSlice(matches)))
		searchDirs = append(searchDirs, matches...)
	}
	searchDirs = append(searchDirs, "/usr/bin", "/usr/local/bin", "/opt/homebrew/bin")

	lookup := func(name string) string {
		for _, dir := range searchDirs {
			if dir == "" {
				continue
			}
			cand := filepath.Join(dir, name)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
				return cand
			}
		}
		return ""
	}

	bins := pgBins{
		InitDB:    lookup("initdb"),
		Postgres:  lookup("postgres"),
		PGCtl:     lookup("pg_ctl"),
		PSQL:      lookup("psql"),
		PGDump:    lookup("pg_dump"),
		PGRestore: lookup("pg_restore"),
	}
	if bins.InitDB == "" || bins.Postgres == "" || bins.PGCtl == "" || bins.PSQL == "" {
		t.Skip("PostgreSQL server binaries (initdb/postgres/pg_ctl/psql) not installed")
	}
	return bins
}

type pgClusterOpts struct {
	DisableChecksums    bool
	ExtraConf           string
	SkipDatabaseComment bool
	InstallationID      string
	HistoryLineage      string
	Database            string
	Port                int
	// FreshInitDB runs initdb for this cluster instead of copying the
	// package's template, so it gets its own system identifier.
	FreshInitDB bool
}

// pgTemplate is one initdb'd data directory per checksum setting, made once per
// package run. initdb dominates cluster startup, and a copied data directory
// is an independent cluster; only its system identifier is shared.
type pgTemplate struct {
	once sync.Once
	dir  string
	err  error
}

var (
	pgTemplates   = map[bool]*pgTemplate{true: {}, false: {}}
	pgTemplateDir string
)

// pgTestBaseDir is where test clusters live: QM_PG_TEST_DIR if set, else
// /dev/shm when writable, else os.TempDir(). Open requires fsync=on, and on a
// disk-backed filesystem every commit's fsync dominates the store tests; on
// tmpfs it costs nothing. The path stays short for the Unix socket limit.
func pgTestBaseDir() string {
	if d := os.Getenv("QM_PG_TEST_DIR"); d != "" {
		return d
	}
	if st, err := os.Stat("/dev/shm"); err == nil && st.IsDir() {
		if f, err := os.CreateTemp("/dev/shm", "qmpg-probe-*"); err == nil {
			name := f.Name()
			_ = f.Close()
			_ = os.Remove(name)
			return "/dev/shm"
		}
	}
	return os.TempDir()
}

func runInitDB(bins pgBins, pgData string, checksums bool) error {
	initArgs := []string{"-D", pgData, "--encoding=UTF8", "--locale=C", "--auth=peer", "--no-sync"}
	if checksums {
		initArgs = append(initArgs, "--data-checksums")
	} else {
		initArgs = append(initArgs, "--no-data-checksums")
	}
	if _, stderr, err := runScrubbedCmdNoFatal(bins.InitDB, initArgs...); err != nil {
		return fmt.Errorf("initdb failed: %v\nstderr:\n%s", err, stderr)
	}
	return nil
}

// initPGData fills pgData with a fresh cluster, copying the template unless
// fresh is set or QM_PG_TEST_FRESH_INITDB=1.
func initPGData(bins pgBins, pgData string, checksums, fresh bool) error {
	if fresh || os.Getenv("QM_PG_TEST_FRESH_INITDB") == "1" || pgTemplateDir == "" {
		return runInitDB(bins, pgData, checksums)
	}
	tpl := pgTemplates[checksums]
	tpl.once.Do(func() {
		dir := filepath.Join(pgTemplateDir, fmt.Sprintf("data-checksums-%t", checksums))
		tpl.err = runInitDB(bins, dir, checksums)
		tpl.dir = dir
	})
	if tpl.err != nil {
		return tpl.err
	}
	if out, err := exec.Command("cp", "-Rp", tpl.dir, pgData).CombinedOutput(); err != nil {
		return fmt.Errorf("copy template cluster: %v\n%s", err, out)
	}
	return nil
}

type ephemeralPG struct {
	bins           pgBins
	rootDir        string
	pgData         string
	socketDir      string
	logFile        string
	osUser         string
	database       string
	port           int
	installationID string
	historyLineage string
}

// pgClusterSem bounds concurrent ephemeral PostgreSQL processes during parallel
// test runs so host memory stays predictable.
var pgClusterSem = make(chan struct{}, 4)

func startEphemeralPG(t *testing.T, opts pgClusterOpts) *ephemeralPG {
	t.Helper()
	bins := findPGBins(t)

	pgClusterSem <- struct{}{}
	released := false
	release := func() {
		if !released {
			released = true
			<-pgClusterSem
		}
	}

	u, err := user.Current()
	if err != nil || strings.TrimSpace(u.Username) == "" {
		release()
		t.Fatalf("resolve current OS user: %v", err)
	}
	if opts.Database == "" {
		opts.Database = DefaultDatabase
	}
	if opts.Port == 0 {
		opts.Port = DefaultPort
	}
	if opts.InstallationID == "" {
		opts.InstallationID = "inst-test-0001"
	}
	if opts.HistoryLineage == "" {
		opts.HistoryLineage = "lin-test-0001"
	}

	// Use a short root path under os.TempDir() so Unix socket paths stay well
	// below the 103-byte sun_path limit regardless of test name length.
	rootDir, err := os.MkdirTemp(pgTestBaseDir(), "qmpg-*")
	if err != nil {
		release()
		t.Fatalf("mktemp for ephemeral postgres: %v", err)
	}
	testleak.Track(rootDir)
	if err := os.Chmod(rootDir, 0o700); err != nil {
		_ = os.RemoveAll(rootDir)
		release()
		t.Fatalf("chmod temp root: %v", err)
	}

	pgData := filepath.Join(rootDir, "data")
	sockDir := filepath.Join(rootDir, "sock")
	logFile := filepath.Join(rootDir, "pg.log")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		_ = os.RemoveAll(rootDir)
		release()
		t.Fatalf("mkdir sock dir: %v", err)
	}

	pg := &ephemeralPG{
		bins:           bins,
		rootDir:        rootDir,
		pgData:         pgData,
		socketDir:      sockDir,
		logFile:        logFile,
		osUser:         u.Username,
		database:       opts.Database,
		port:           opts.Port,
		installationID: opts.InstallationID,
		historyLineage: opts.HistoryLineage,
	}

	if err := initPGData(bins, pgData, !opts.DisableChecksums, opts.FreshInitDB); err != nil {
		_ = os.RemoveAll(rootDir)
		release()
		t.Fatalf("%v", err)
	}

	conf := fmt.Sprintf(`
listen_addresses = ''
port = %d
unix_socket_directories = '%s'
unix_socket_permissions = 0700
max_connections = 40
shared_buffers = 32MB
fsync = on
synchronous_commit = on
full_page_writes = on
logging_collector = off
%s
`, opts.Port, strings.ReplaceAll(sockDir, "'", "''"), opts.ExtraConf)
	if err := os.WriteFile(filepath.Join(pgData, "postgresql.conf"), []byte(conf), 0o600); err != nil {
		_ = os.RemoveAll(rootDir)
		release()
		t.Fatalf("write postgresql.conf: %v", err)
	}

	hba := fmt.Sprintf(
		"local   postgres         %s              peer\n"+
			"local   %s all             peer map=qm_local\n",
		pgAuthIdent(u.Username),
		pgAuthIdent(opts.Database),
	)
	if err := os.WriteFile(filepath.Join(pgData, "pg_hba.conf"), []byte(hba), 0o600); err != nil {
		_ = os.RemoveAll(rootDir)
		release()
		t.Fatalf("write pg_hba.conf: %v", err)
	}

	var ident strings.Builder
	sysTok := pgAuthIdent(u.Username)
	fmt.Fprintf(&ident, "qm_local %s %s\n", sysTok, sysTok)
	for _, role := range append(slices.Clone(ManagedRoles), "qm_authority") {
		fmt.Fprintf(&ident, "qm_local %s %s\n", sysTok, role)
	}
	if err := os.WriteFile(filepath.Join(pgData, "pg_ident.conf"), []byte(ident.String()), 0o600); err != nil {
		_ = os.RemoveAll(rootDir)
		release()
		t.Fatalf("write pg_ident.conf: %v", err)
	}

	if _, stderr, err := runScrubbedCmd(t, bins.PGCtl, "-D", pgData, "-l", logFile, "-w", "-t", "30", "start"); err != nil {
		logBytes, _ := os.ReadFile(logFile)
		_ = os.RemoveAll(rootDir)
		release()
		t.Fatalf("pg_ctl start failed: %v\nstderr:\n%s\npg.log:\n%s", err, stderr, string(logBytes))
	}

	t.Cleanup(func() {
		_, _, _ = runScrubbedCmdNoFatal(bins.PGCtl, "-D", pgData, "-m", "fast", "-w", "-t", "30", "stop")
		_ = os.RemoveAll(rootDir)
		release()
	})

	psqlArgs := []string{
		"-h", sockDir, "-p", strconv.Itoa(opts.Port), "-U", u.Username, "-d", "postgres",
		"-X", "-v", "ON_ERROR_STOP=1",
		"-c", fmt.Sprintf(`CREATE DATABASE %s ENCODING 'UTF8';`, pgQuoteIdent(opts.Database)),
	}
	if !opts.SkipDatabaseComment {
		marker := IdentityCommentPrefix + opts.InstallationID
		psqlArgs = append(psqlArgs, "-c", fmt.Sprintf("COMMENT ON DATABASE %s IS %s;", pgQuoteIdent(opts.Database), pgQuoteLiteral(marker)))
	}
	if _, stderr, err := runScrubbedCmd(t, bins.PSQL, psqlArgs...); err != nil {
		t.Fatalf("create test database failed: %v\nstderr:\n%s", err, stderr)
	}

	return pg
}

func (pg *ephemeralPG) baseConfig(role string) Config {
	return Config{
		SocketDir:              pg.socketDir,
		Port:                   pg.port,
		Database:               pg.database,
		Role:                   role,
		ExpectedInstallationID: pg.installationID,
		ExpectedPGData:         pg.pgData,
	}
}

func (pg *ephemeralPG) openAdmin(t *testing.T, mutate ...func(*Config)) *DB {
	t.Helper()
	cfg := pg.baseConfig(pg.osUser)
	for _, fn := range mutate {
		fn(&cfg)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

func (pg *ephemeralPG) openRole(t *testing.T, role string, mutate ...func(*Config)) *DB {
	t.Helper()
	cfg := pg.baseConfig(role)
	// Non-superuser roles do not see data_directory; ExpectedPGData is skipped when unreadable.
	for _, fn := range mutate {
		fn(&cfg)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open db as role %s: %v", role, err)
	}
	t.Cleanup(db.Close)
	return db
}

func (pg *ephemeralPG) migrateAndSeedIdentity(t *testing.T) *DB {
	t.Helper()
	db := pg.openAdmin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := db.Migrate(ctx)
	if err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}
	if len(res.Applied) == 0 {
		t.Fatalf("expected initial Migrate to apply migrations, got %+v", res)
	}
	if _, err := db.EnsureIdentity(ctx, pg.installationID, pg.historyLineage); err != nil {
		t.Fatalf("EnsureIdentity failed: %v", err)
	}
	return db
}

func pgQuoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func pgQuoteLiteral(s string) string {
	return `'` + strings.ReplaceAll(s, `'`, `''`) + `'`
}

func pgAuthIdent(s string) string {
	if strings.ContainsAny(s, " \t#\"'") {
		return pgQuoteIdent(s)
	}
	return s
}

func scrubbedEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(k, "PG") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "LC_ALL=C")
}

func runScrubbedCmd(t *testing.T, bin string, args ...string) (string, string, error) {
	t.Helper()
	return runScrubbedCmdNoFatal(bin, args...)
}

func runScrubbedCmdNoFatal(bin string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = scrubbedEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return stdout.String(), stderr.String(), fmt.Errorf("timeout running %s: %w", bin, err)
	}
	return stdout.String(), stderr.String(), err
}
