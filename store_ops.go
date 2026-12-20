package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// Dedicated PostgreSQL store operations (`quartermaster store ...`):
// systemd --user units, launchd agents, 0700/0600 XDG layout, fail-closed
// durability and ownership preflight, compressed pg_dump backups with
// retention pruning, and throwaway restore verification. Continuous WAL
// archiving, base backups and point-in-time recovery are in store_wal*.go.

//go:embed systemd/quartermaster-postgres.service systemd/quartermaster-pg-backup.service systemd/quartermaster-pg-backup.timer systemd/quartermaster-pg-restore-verify.service systemd/quartermaster-pg-restore-verify.timer systemd/quartermaster-pg-backup-maintain.service systemd/quartermaster-pg-backup-maintain.timer systemd/quartermaster-pg-backup-drill.service systemd/quartermaster-pg-backup-drill.timer
var storeUnits embed.FS

const (
	storePostgresService       = "quartermaster-postgres.service"
	storeBackupService         = "quartermaster-pg-backup.service"
	storeBackupTimer           = "quartermaster-pg-backup.timer"
	storeRestoreVerifyService  = "quartermaster-pg-restore-verify.service"
	storeRestoreVerifyTimer    = "quartermaster-pg-restore-verify.timer"
	storeBackupMaintainService = "quartermaster-pg-backup-maintain.service"
	storeBackupMaintainTimer   = "quartermaster-pg-backup-maintain.timer"
	storeBackupDrillService    = "quartermaster-pg-backup-drill.service"
	storeBackupDrillTimer      = "quartermaster-pg-backup-drill.timer"

	launchdPostgresLabel               = "com.travisjeffery.quartermaster.postgres"
	launchdPostgresBackupLabel         = "com.travisjeffery.quartermaster.postgres-backup"
	launchdPostgresRestoreVerifyLabel  = "com.travisjeffery.quartermaster.postgres-restore-verify"
	launchdPostgresBackupMaintainLabel = "com.travisjeffery.quartermaster.postgres-backup-maintain"
	launchdPostgresBackupDrillLabel    = "com.travisjeffery.quartermaster.postgres-backup-drill"

	launchdPostgresTmpl               = launchdPostgresLabel + ".plist.tmpl"
	launchdPostgresBackupTmpl         = launchdPostgresBackupLabel + ".plist.tmpl"
	launchdPostgresRestoreVerifyTmpl  = launchdPostgresRestoreVerifyLabel + ".plist.tmpl"
	launchdPostgresBackupMaintainTmpl = launchdPostgresBackupMaintainLabel + ".plist.tmpl"
	launchdPostgresBackupDrillTmpl    = launchdPostgresBackupDrillLabel + ".plist.tmpl"

	storeDefaultDatabase       = "quartermaster"
	storeDefaultPort           = 5432
	storeMinPGMajor            = 16
	storeMinPGVersionNum       = 160000
	storeBackupLockWaitMS      = 15000
	storeIdentityCommentPrefix = "quartermaster-store:v1:"
	storeClusterMetaVersion    = 1

	storeRetentionDaily        = 7
	storeRetentionWeekly       = 4
	storeRetentionPreMigration = 3

	SourcePGBackup         = "pg_backup"
	SourcePGRestoreVerify  = "pg_restore_verify"
	SourcePGBackupMaintain = "pg_backup_maintain"
	SourcePGPhysicalDrill  = "pg_physical_drill"
)

var (
	storeDBNameRE       = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,62}$`)
	storeTagRE          = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,47}$`)
	storePGVersionNumRE = regexp.MustCompile(`(\d+)(?:\.\d+|beta\d*|rc\d*|devel)?`)
	storeBackupFileRE   = regexp.MustCompile(`^quartermaster-(\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}Z)(?:-([a-z0-9][a-z0-9._-]{0,47}))?(?:\.(\d+))?\.dump$`)
	storeSHA256HexRE    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	storeManagedRoles   = []string{
		"qm_owner",
		"qm_app",
		"qm_worker",
		"qm_backup",
		"qm_readonly",
	}
)

func init() {
	registerCommand(registeredCommand{
		Name:  "store",
		Usage: "init|doctor|backup|basebackup|backup-maintain|backup-drill|recover|restore|restore-verify|wal|migrate|install|uninstall|serve|tls ...   manage the dedicated PostgreSQL store (quartermaster store help)",
		Run:   func(env commandEnv, args []string) error { return storeCmd(liveStoreOpsEnv(env), args) },
	})
}

// isStoreInvocation reports whether argv invokes `quartermaster store ...`.
func isStoreInvocation(args []string) bool {
	return len(args) > 0 && args[0] == "store"
}

const storeUsage = `usage:
  quartermaster store init [options] [--archive-timeout DUR] [--wal-helper PATH] [--force-config] [--json]
  quartermaster store doctor [options] [--require-identity] [--require-wal-archive] [--allow-same-device] [--json]
  quartermaster store backup [options] [--tag NAME] [--user ROLE] [--no-health] [--json]
  quartermaster store basebackup [options] [--allow-same-device] [--wait DUR] [--json]
  quartermaster store backup-maintain [options] [--dry-run] [--no-health] [--json]
  quartermaster store backup-drill [options] [--timeout DUR] [--no-health] [--json]
  quartermaster store recover [options] (--target-lsn LSN | --target-latest) [--base ID]
                              [--target-timeline latest|N] [--into DIR | --drill] [--timeout DUR] [--json]
  quartermaster store wal status [options] [--ack-lsn LSN | --ack-current] [--switch] [--wait DUR] [--timeout DUR] [--json]
  quartermaster store wal push --archive-dir DIR PATH NAME   (the managed archive_command)
  quartermaster store restore [options] --file PATH [--into DIR] [--json]
  quartermaster store restore-verify [options] [--file PATH] [--offline] [--no-health] [--json]
  quartermaster store migrate [options] [--user ROLE] [--i-have-a-backup] [--json]
  quartermaster store install [options] [--no-start] [--json]
  quartermaster store uninstall [options] [--json]
  quartermaster store serve [options] [--postgres-bin PATH]
  quartermaster store tls enable|issue|revoke|refresh-crl|disable|status|check ...

Operate Quartermaster's dedicated fsync=on PostgreSQL store.
store tls adds optional remote worker hosts over Tailnet TLS 1.3 with
per-host client certificates (quartermaster store tls help).

Common options (config.toml [store] keys data_dir, pgdata, config_dir, backup_dir,
socket_dir, database and port are their defaults when set; a flag overrides its key):
  --data-dir DIR      root directory for versioned PGDATA and backups
                      (Linux: ~/.local/share/quartermaster/pg; macOS: ~/Library/Application Support/quartermaster/pg)
  --pgdata DIR        versioned PostgreSQL data directory (default: <data-dir>/pg<major>)
  --config-dir DIR    managed PostgreSQL config directory (default: <config-dir>/pg)
  --backup-dir DIR    pg_dump archive and base backup directory (default: <data-dir>/backups)
  --archive-dir DIR   continuous WAL archive directory; store init records it in cluster.json
                      and turns on archive_mode (put it and --backup-dir on another device)
  --socket-dir DIR    local Unix socket directory (Linux: $XDG_RUNTIME_DIR/qm-pg; macOS: /tmp/qm-pg-<uid>)
  --database NAME     target database name (default: quartermaster)
  --port N            local Unix socket port number (default: 5432)
  --user ROLE         explicit PostgreSQL connection role (doctor/backup)

Safety invariants:
  - Fails closed if fsync != on, synchronous_commit not in (on, remote_write, remote_apply),
    full_page_writes != on, data_checksums != on, or server_version_num < 160000.
  - Never connects over TCP or ambient PGHOST/PGPORT, and refuses foreign or unmarked clusters.
  - Listens on TCP only when store tls enable names Tailnet addresses, and then only
    for qm_worker with a client certificate over TLS 1.3.
  - Enforces 0700 directories and 0600 config/backup files.
  - Uses SIGINT (PostgreSQL Fast Shutdown) rather than SIGTERM (Smart Shutdown).
  - With --archive-dir, doctor also fails closed unless WAL reaches the archive (archive_mode,
    archive_command, archiver not failing or stuck) and the archive and backup dirs are on a
    device other than PGDATA's; store wal status refuses while acknowledged WAL is unarchived.
  - store recover creates an absent PGDATA subdirectory below the replacement mount, after
    checking every WAL segment from the base backup through the target.
  - store backup-maintain takes and verifies a base backup before it deletes anything, keeps
    30 days of point-in-time recovery with a floor of seven bases, and prunes only WAL it can
    prove no retained base needs. store install schedules it and the weekly restore drill.
`

type storeOpsEnv struct {
	// Cfg is the loaded config.toml; store tls reads its [hosts] registry.
	Cfg               Config
	Platform          platformEnv
	Stdout            io.Writer
	Stderr            io.Writer
	Now               func() time.Time
	CurrentUser       func() (string, error)
	ServiceCtl        func(args ...string) error
	RecordSourceOK    func(source string, okAt time.Time) error
	RecordSourceError func(source string, err error, at time.Time, freezeBookmark bool) error
	Ctx               context.Context
	// WALHelperBin is the quartermaster binary the managed archive_command
	// runs (default: the installed binary, else this executable).
	WALHelperBin func() (string, error)
	// The backup maintenance seams, so its tests can run the whole
	// retention and pruning flow against a scratch archive without a
	// server. Production leaves them nil.
	backupTakeBase          func(e storeOpsEnv, pf storePathFlags, o storeBaseBackupOptions) (storeBaseBackupManifest, error)
	backupVerifyBase        func(e storeOpsEnv, bins storeBinaries, b storeBaseBackupManifest) error
	backupRunDrill          func(e storeOpsEnv, pf storePathFlags, o storeRecoverOptions) (storeRecoverResult, error)
	backupHealthDirOverride string
}

func liveStoreOpsEnv(env commandEnv) storeOpsEnv {
	p := defaultPlatform
	if env.Getenv != nil {
		p.getenv = env.Getenv
	}
	return storeOpsEnv{
		Cfg:               env.Cfg,
		Platform:          p,
		Stdout:            env.Stdout,
		Stderr:            env.Stderr,
		Now:               time.Now,
		CurrentUser:       defaultStoreCurrentUser,
		ServiceCtl:        nil, // defaults to p.serviceControl
		RecordSourceOK:    recordSourceOK,
		RecordSourceError: recordSourceError,
		Ctx:               context.Background(),
	}
}

func (e storeOpsEnv) withDefaults() storeOpsEnv {
	e.Platform = e.Platform.withDefaults()
	if e.Stdout == nil {
		e.Stdout = os.Stdout
	}
	if e.Stderr == nil {
		e.Stderr = os.Stderr
	}
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.CurrentUser == nil {
		e.CurrentUser = defaultStoreCurrentUser
	}
	if e.ServiceCtl == nil {
		e.ServiceCtl = e.Platform.serviceControl
	}
	if e.RecordSourceOK == nil {
		e.RecordSourceOK = recordSourceOK
	}
	if e.RecordSourceError == nil {
		e.RecordSourceError = recordSourceError
	}
	if e.Ctx == nil {
		e.Ctx = context.Background()
	}
	if e.backupTakeBase == nil {
		e.backupTakeBase = storeBaseBackup
	}
	if e.backupVerifyBase == nil {
		e.backupVerifyBase = verifyStorePhysicalBase
	}
	if e.backupRunDrill == nil {
		e.backupRunDrill = storeRecover
	}
	if e.WALHelperBin == nil {
		p := e.Platform
		e.WALHelperBin = func() (string, error) { return defaultStoreWALHelper(p) }
	}
	return e
}

func defaultStoreCurrentUser() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("resolve current OS user: %w", err)
	}
	if strings.TrimSpace(u.Username) == "" {
		return "", errors.New("resolve current OS user: empty username")
	}
	return u.Username, nil
}

// storePaths holds the resolved filesystem layout for the dedicated store.
type storePaths struct {
	DataDir   string `json:"data_dir"`
	PGData    string `json:"pgdata"`
	BackupDir string `json:"backup_dir"`
	ConfigDir string `json:"config_dir"`
	SocketDir string `json:"socket_dir"`
	Database  string `json:"database"`
	Port      int    `json:"port"`
	PGMajor   int    `json:"pg_major,omitempty"`

	// ArchiveDir enables continuous WAL archiving (empty: not configured).
	// It comes from --archive-dir, else cluster.json's wal_archive, which
	// also supplies WALHelper and ArchiveTimeoutSec.
	ArchiveDir        string `json:"archive_dir,omitempty"`
	WALHelper         string `json:"wal_helper,omitempty"`
	ArchiveTimeoutSec int    `json:"archive_timeout_s,omitempty"`
}

func (p storePaths) PostgreSQLConf() string  { return filepath.Join(p.ConfigDir, "postgresql.conf") }
func (p storePaths) PGHBAConf() string       { return filepath.Join(p.ConfigDir, "pg_hba.conf") }
func (p storePaths) PGIdentConf() string     { return filepath.Join(p.ConfigDir, "pg_ident.conf") }
func (p storePaths) PGServiceConf() string   { return filepath.Join(p.ConfigDir, "pg_service.conf") }
func (p storePaths) ClusterMetaPath() string { return filepath.Join(p.ConfigDir, "cluster.json") }
func (p storePaths) CertsDir() string        { return filepath.Join(p.ConfigDir, "certs") }
func (p storePaths) SocketFile() string {
	return filepath.Join(p.SocketDir, fmt.Sprintf(".s.PGSQL.%d", p.Port))
}

func (p storePaths) Validate() error {
	if !storeDBNameRE.MatchString(p.Database) {
		return fmt.Errorf("invalid database name %q", p.Database)
	}
	if p.Port < 1 || p.Port > 65535 {
		return fmt.Errorf("invalid port %d (must be 1-65535)", p.Port)
	}
	if p.DataDir == "" || p.PGData == "" || p.BackupDir == "" || p.ConfigDir == "" || p.SocketDir == "" {
		return errors.New("store paths must all be non-empty")
	}
	if sock := p.SocketFile(); len(sock) > maxSocketPath {
		return fmt.Errorf("Unix socket path %q is %d bytes (limit %d); use a shorter --socket-dir", sock, len(sock), maxSocketPath)
	}
	return nil
}

type storePathFlags struct {
	dataDir    string
	pgData     string
	configDir  string
	backupDir  string
	socketDir  string
	database   string
	port       int
	archiveDir string
}

// bindStorePathFlags binds the store path flags with config.toml's [store]
// overrides as their defaults, so the lifecycle subcommands find the same
// cluster the daemons and the CLI use (store_runtime.go); a flag still
// overrides its key. An empty [store] leaves the standard XDG paths.
func bindStorePathFlags(fs *flag.FlagSet, f *storePathFlags, cfg StoreConfig) {
	def := cfg.pathFlags()
	fs.StringVar(&f.dataDir, "data-dir", def.dataDir, "root directory for versioned PGDATA and backups")
	fs.StringVar(&f.pgData, "pgdata", def.pgData, "versioned PostgreSQL data directory")
	fs.StringVar(&f.configDir, "config-dir", def.configDir, "managed PostgreSQL config directory")
	fs.StringVar(&f.backupDir, "backup-dir", def.backupDir, "pg_dump archive and base backup directory")
	fs.StringVar(&f.archiveDir, "archive-dir", "", "continuous WAL archive directory (on another device)")
	fs.StringVar(&f.socketDir, "socket-dir", def.socketDir, "local Unix socket directory")
	fs.StringVar(&f.database, "database", def.database, "target database name")
	fs.IntVar(&f.port, "port", def.port, "local Unix socket port number")
}

func absStorePath(raw string) (string, error) {
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw), nil
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve absolute path %q: %w", raw, err)
	}
	return filepath.Clean(abs), nil
}

func resolveStorePathsOn(p platformEnv, f storePathFlags, pgMajor int) (storePaths, error) {
	p = p.withDefaults()
	home, err := p.homeDir()
	if err != nil || home == "" {
		return storePaths{}, fmt.Errorf("resolve home directory: %w", err)
	}

	dataDir := strings.TrimSpace(f.dataDir)
	if dataDir == "" {
		switch p.goos {
		case "darwin":
			dataDir = filepath.Join(home, "Library", "Application Support", toolName, "pg")
		default:
			base := p.getenv("XDG_DATA_HOME")
			if !filepath.IsAbs(base) {
				base = filepath.Join(home, ".local", "share")
			}
			dataDir = filepath.Join(base, toolName, "pg")
		}
	}
	if dataDir, err = absStorePath(dataDir); err != nil {
		return storePaths{}, err
	}

	cfgDir := strings.TrimSpace(f.configDir)
	if cfgDir == "" {
		if qmCfg := strings.TrimSpace(p.getenv("QUARTERMASTER_CONFIG_DIR")); qmCfg != "" {
			cfgDir = filepath.Join(qmCfg, "pg")
		} else {
			cfgDir = filepath.Join(p.configBaseDir(), toolName, "pg")
		}
	}
	if cfgDir, err = absStorePath(cfgDir); err != nil {
		return storePaths{}, err
	}

	backupDir := strings.TrimSpace(f.backupDir)
	if backupDir == "" {
		backupDir = filepath.Join(dataDir, "backups")
	}
	if backupDir, err = absStorePath(backupDir); err != nil {
		return storePaths{}, err
	}

	socketDir := strings.TrimSpace(f.socketDir)
	if socketDir == "" {
		switch p.goos {
		case "linux":
			if rt := p.getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(rt) {
				socketDir = filepath.Join(rt, "qm-pg")
			} else {
				socketDir = fmt.Sprintf("/tmp/qm-pg-%d", p.getuid())
			}
		case "darwin":
			socketDir = fmt.Sprintf("/tmp/qm-pg-%d", p.getuid())
		default:
			socketDir = fmt.Sprintf("/tmp/qm-pg-%d", p.getuid())
		}
	}
	if socketDir, err = absStorePath(socketDir); err != nil {
		return storePaths{}, err
	}

	if pgMajor <= 0 {
		pgMajor = 18
	}
	pgData := strings.TrimSpace(f.pgData)
	if pgData == "" {
		pgData = filepath.Join(dataDir, fmt.Sprintf("pg%d", pgMajor))
	}
	if pgData, err = absStorePath(pgData); err != nil {
		return storePaths{}, err
	}

	db := strings.TrimSpace(f.database)
	if db == "" {
		db = storeDefaultDatabase
	}
	port := f.port
	if port == 0 {
		port = storeDefaultPort
	}
	if socketDir, port, err = storeEndpointFromMeta(p, cfgDir, f, socketDir, port); err != nil {
		return storePaths{}, err
	}

	paths := storePaths{
		DataDir:   dataDir,
		PGData:    pgData,
		BackupDir: backupDir,
		ConfigDir: cfgDir,
		SocketDir: socketDir,
		Database:  db,
		Port:      port,
		PGMajor:   pgMajor,
	}
	if err := paths.Validate(); err != nil {
		return storePaths{}, err
	}
	if err := resolveStoreWALPaths(&paths, f.archiveDir, f.backupDir); err != nil {
		return storePaths{}, err
	}
	return paths, nil
}

// storeEndpointFromMeta fills the socket directory and port that flags left
// unset from the ones cluster.json in cfgDir records. A cluster.json outside
// the default config directory that records neither must not reach the
// default socket and port, which belong to the default (live) store: that is
// an error rather than a silent fallback.
func storeEndpointFromMeta(p platformEnv, cfgDir string, f storePathFlags, socketDir string, port int) (string, int, error) {
	socketSet := strings.TrimSpace(f.socketDir) != ""
	portSet := f.port != 0
	if socketSet && portSet {
		return socketDir, port, nil
	}
	meta, ok, err := loadStoreClusterMeta(filepath.Join(cfgDir, "cluster.json"))
	if err != nil || !ok {
		return socketDir, port, nil
	}
	defaulted := false
	if !socketSet {
		if d := strings.TrimSpace(meta.SocketDir); d != "" {
			socketDir = d
		} else {
			defaulted = true
		}
	}
	if !portSet {
		if meta.Port != 0 {
			port = meta.Port
		} else {
			defaulted = true
		}
	}
	if defaulted && !storeSameCanonicalPath(cfgDir, filepath.Join(p.configBaseDir(), toolName, "pg")) {
		return "", 0, fmt.Errorf("%w: the store config in %s records no socket directory or port; set [store] socket_dir and port (or --socket-dir and --port) for that cluster, or re-run `quartermaster store init` with them, rather than falling back to the default store at %s",
			store.ErrInvalidInput, cfgDir, filepath.Join(socketDir, fmt.Sprintf(".s.PGSQL.%d", port)))
	}
	return socketDir, port, nil
}

// resolveStoreWALPaths fills the archiving fields from --archive-dir and the
// wal_archive recorded in cluster.json. An unreadable cluster.json is left
// to the callers that load it; values that could not be embedded safely in
// archive_command are an error.
func resolveStoreWALPaths(paths *storePaths, archiveFlag, backupFlag string) error {
	var recorded *storeWALArchiveConfig
	if meta, ok, err := loadStoreClusterMeta(paths.ClusterMetaPath()); err == nil && ok {
		recorded = meta.WALArchive
	}
	archiveDir := strings.TrimSpace(archiveFlag)
	if recorded != nil {
		if archiveDir == "" {
			archiveDir = recorded.ArchiveDir
		}
		if backupFlag == "" && recorded.BackupDir != "" {
			if !filepath.IsAbs(recorded.BackupDir) {
				return errors.New("recorded backup directory is not absolute")
			}
			paths.BackupDir = filepath.Clean(recorded.BackupDir)
		}
		paths.WALHelper = recorded.Helper
		paths.ArchiveTimeoutSec = recorded.ArchiveTimeoutSec
	}
	if archiveDir == "" {
		return nil
	}
	abs, err := absStorePath(archiveDir)
	if err != nil {
		return err
	}
	if err := validateStoreWALShellPath("archive dir", abs); err != nil {
		return err
	}
	if paths.WALHelper != "" {
		if err := validateStoreWALShellPath("WAL helper", paths.WALHelper); err != nil {
			return err
		}
	}
	paths.ArchiveDir = abs
	return nil
}

// storeBinaries holds resolved paths for the required PostgreSQL binaries.
type storeBinaries struct {
	Postgres      string `json:"postgres"`
	InitDB        string `json:"initdb"`
	PGCtl         string `json:"pg_ctl"`
	PGDump        string `json:"pg_dump"`
	PGRestore     string `json:"pg_restore"`
	PSQL          string `json:"psql"`
	PGIsReady     string `json:"pg_isready"`
	PGConfig      string `json:"pg_config,omitempty"`
	PGControlData string `json:"pg_controldata,omitempty"`
	Major         int    `json:"major"`
	VersionRaw    string `json:"version"`
	Zstd          bool   `json:"zstd_supported"`
}

func extraPGBinDirs(p platformEnv) []string {
	p = p.withDefaults()
	var dirs []string
	switch p.goos {
	case "linux":
		if entries, err := os.ReadDir("/usr/lib/postgresql"); err == nil {
			var vers []int
			for _, e := range entries {
				if v, err := strconv.Atoi(e.Name()); err == nil && v >= storeMinPGMajor {
					vers = append(vers, v)
				}
			}
			sort.Sort(sort.Reverse(sort.IntSlice(vers)))
			for _, v := range vers {
				dirs = append(dirs, fmt.Sprintf("/usr/lib/postgresql/%d/bin", v))
			}
		}
		for _, v := range []int{20, 19, 18, 17, 16} {
			dirs = append(dirs, fmt.Sprintf("/usr/pgsql-%d/bin", v))
		}
		dirs = append(dirs, "/usr/bin", "/usr/local/bin")
	case "darwin":
		for _, root := range []string{"/opt/homebrew/opt", "/usr/local/opt"} {
			for _, v := range []int{20, 19, 18, 17, 16} {
				dirs = append(dirs, filepath.Join(root, fmt.Sprintf("postgresql@%d", v), "bin"))
			}
		}
		dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	}
	return dedupe(dirs)
}

func findPGBin(p platformEnv, name string, preferredDir string) (string, error) {
	if preferredDir != "" {
		cand := filepath.Join(preferredDir, name)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return cand, nil
		}
	}
	if bin, err := p.lookPath(name); err == nil && bin != "" {
		return bin, nil
	}
	for _, dir := range extraPGBinDirs(p) {
		cand := filepath.Join(dir, name)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return cand, nil
		}
	}
	return "", fmt.Errorf("PostgreSQL binary %q not found on PATH or standard install locations", name)
}

func parsePGMajorVersion(output string) (int, error) {
	line := strings.TrimSpace(output)
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	// Strip parenthesized branding such as "(PostgreSQL)" or "(Debian 17.4-1)".
	if idx := strings.Index(line, ")"); idx >= 0 {
		line = strings.TrimSpace(line[idx+1:])
	}
	m := storePGVersionNumRE.FindStringSubmatch(line)
	if len(m) < 2 {
		return 0, fmt.Errorf("could not parse PostgreSQL major version from %q", strings.TrimSpace(output))
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, fmt.Errorf("parse PostgreSQL major version %q: %w", m[1], err)
	}
	return major, nil
}

func resolveStoreBinaries(ctx context.Context, p platformEnv, postgresOverride string) (storeBinaries, error) {
	p = p.withDefaults()
	var bins storeBinaries
	var err error
	if strings.TrimSpace(postgresOverride) != "" {
		bins.Postgres = strings.TrimSpace(postgresOverride)
	} else {
		bins.Postgres, err = findPGBin(p, "postgres", "")
		if err != nil {
			return storeBinaries{}, err
		}
	}
	binDir := filepath.Dir(bins.Postgres)

	var missing []string
	lookup := func(name string, dst *string) {
		path, lerr := findPGBin(p, name, binDir)
		if lerr != nil {
			missing = append(missing, name)
			return
		}
		*dst = path
	}
	lookup("initdb", &bins.InitDB)
	lookup("pg_ctl", &bins.PGCtl)
	lookup("pg_dump", &bins.PGDump)
	lookup("pg_restore", &bins.PGRestore)
	lookup("psql", &bins.PSQL)
	lookup("pg_isready", &bins.PGIsReady)
	if len(missing) > 0 {
		return storeBinaries{}, fmt.Errorf("missing required PostgreSQL binaries: %s", strings.Join(missing, ", "))
	}
	if cfgBin, cerr := findPGBin(p, "pg_config", binDir); cerr == nil {
		bins.PGConfig = cfgBin
	}
	if ctrlBin, cerr := findPGBin(p, "pg_controldata", binDir); cerr == nil {
		bins.PGControlData = ctrlBin
	}

	verOut, err := p.runCmd(ctx, bins.Postgres, "--version")
	if err != nil {
		return storeBinaries{}, fmt.Errorf("run %s --version: %v: %s", bins.Postgres, err, strings.TrimSpace(string(verOut)))
	}
	bins.VersionRaw = strings.TrimSpace(string(verOut))
	major, err := parsePGMajorVersion(bins.VersionRaw)
	if err != nil {
		return storeBinaries{}, err
	}
	if major < storeMinPGMajor {
		return storeBinaries{}, fmt.Errorf("PostgreSQL %d is unsupported (%s); require PostgreSQL %d+", major, bins.VersionRaw, storeMinPGMajor)
	}
	bins.Major = major

	// Detect zstd support cleanly via pg_config --configure when available.
	bins.Zstd = true
	if bins.PGConfig != "" {
		if cfgOut, cerr := p.runCmd(ctx, bins.PGConfig, "--configure"); cerr == nil {
			bins.Zstd = strings.Contains(string(cfgOut), "--with-zstd")
		}
	}
	return bins, nil
}

// scrubPGEnv removes all ambient PG* variables so a foreign PostgreSQL
// environment (e.g. PGHOST, PGPORT, PGDATABASE, PGOPTIONS) can never hijack
// Quartermaster's local Unix-socket store commands.
func scrubPGEnv(base []string, extra ...string) []string {
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(key, "PG") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, extra...)
	return out
}

func runPGCmd(ctx context.Context, extraEnv []string, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = scrubPGEnv(os.Environ(), extraEnv...)
	return cmd.CombinedOutput()
}

func runPGCmdSplit(ctx context.Context, extraEnv []string, stdin string, bin string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = scrubPGEnv(os.Environ(), extraEnv...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func ensureStorePrivateDir(dir string, expectedUID int) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		return os.Chmod(dir, 0o700)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s must not be a symlink", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s exists and is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != expectedUID {
		return fmt.Errorf("%s is owned by uid %d, want %d", dir, st.Uid, expectedUID)
	}
	return os.Chmod(dir, 0o700)
}

func checkStorePrivateDir(dir string, expectedUID int) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s must not be a symlink", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != expectedUID {
		return fmt.Errorf("%s is owned by uid %d, want %d", dir, st.Uid, expectedUID)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		return fmt.Errorf("%s has mode %04o, want 0700", dir, perm)
	}
	return nil
}

func checkStorePrivateFile(path string, expectedUID int) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s must not be a symlink", path)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != expectedUID {
		return fmt.Errorf("%s is owned by uid %d, want %d", path, st.Uid, expectedUID)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		return fmt.Errorf("%s has mode %04o, want 0600", path, perm)
	}
	return nil
}

// writeStorePrivateFile atomically writes path with 0600 permissions, fsyncs
// the file and parent directory, and never alters parent directory permissions.
func writeStorePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".qm-pg-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func pgConfQuote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(s) + "'"
}

func pgAuthToken(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\r\n\"'#") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func pgSQLIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func pgSQLString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// renderPostgreSQLConf generates the managed RFC Section 2.5 server config.
func renderPostgreSQLConf(paths storePaths, zstdSupported bool) string {
	walComp := "zstd"
	if !zstdSupported {
		walComp = "pglz"
	}
	var b strings.Builder
	b.WriteString("# Managed by `quartermaster store init`.\n")
	b.WriteString("# Durability settings below are enforced fail-closed by `quartermaster store doctor`.\n\n")
	b.WriteString("# Transport: local Unix domain socket only by default (zero TCP ports opened)\n")
	b.WriteString("listen_addresses = ''\n")
	fmt.Fprintf(&b, "port = %d\n", paths.Port)
	b.WriteString("max_connections = 64\n")
	fmt.Fprintf(&b, "unix_socket_directories = %s\n", pgConfQuote(paths.SocketDir))
	b.WriteString("unix_socket_permissions = 0700\n\n")

	b.WriteString("# Durability (non-negotiable; verified fail-closed)\n")
	b.WriteString("fsync = on\n")
	b.WriteString("synchronous_commit = on\n")
	b.WriteString("full_page_writes = on\n")
	b.WriteString("wal_level = replica\n")
	fmt.Fprintf(&b, "wal_compression = %s\n\n", walComp)

	if cmd := storeWALArchiveCommand(paths); cmd != "" {
		b.WriteString("# Continuous WAL archiving to another device for media-loss recovery\n")
		b.WriteString("# (store doctor and store wal status fail closed unless WAL reaches it)\n")
		b.WriteString("archive_mode = on\n")
		fmt.Fprintf(&b, "archive_command = %s\n", pgConfQuote(cmd))
		fmt.Fprintf(&b, "archive_timeout = %ds\n\n", int(storeWALArchiveTimeout(paths).Seconds()))
	}

	b.WriteString("# Checkpoints & WAL sizing (smooth desktop I/O)\n")
	b.WriteString("checkpoint_timeout = 10min\n")
	b.WriteString("checkpoint_completion_target = 0.9\n")
	b.WriteString("max_wal_size = 1GB\n")
	b.WriteString("min_wal_size = 256MB\n\n")

	b.WriteString("# Memory (modest workstation budget)\n")
	b.WriteString("shared_buffers = 256MB\n")
	b.WriteString("work_mem = 8MB\n")
	b.WriteString("maintenance_work_mem = 64MB\n")
	b.WriteString("effective_cache_size = 1GB\n\n")

	b.WriteString("# Autovacuum (keep hot snapshot/outbox/event tables bloat-free)\n")
	b.WriteString("autovacuum = on\n")
	b.WriteString("autovacuum_naptime = 30s\n")
	b.WriteString("autovacuum_vacuum_scale_factor = 0.1\n")
	b.WriteString("autovacuum_analyze_scale_factor = 0.05\n\n")

	b.WriteString("# Observability & safety\n")
	b.WriteString("log_min_duration_statement = 250ms\n")
	b.WriteString("log_checkpoints = on\n")
	b.WriteString("log_lock_waits = on\n")
	b.WriteString("deadlock_timeout = 1s\n")
	b.WriteString("idle_in_transaction_session_timeout = 60s\n")
	return b.String()
}

// renderPGHBAConf generates the local-only Unix socket peer authentication rules.
func renderPGHBAConf(database, osUser string) string {
	var b strings.Builder
	b.WriteString("# Managed by `quartermaster store init`.\n")
	b.WriteString("# Local Unix socket via kernel SO_PEERCRED mapped through pg_ident.conf.\n")
	fmt.Fprintf(&b, "local   %-16s all               peer map=qm_local\n", pgAuthToken(database))
	fmt.Fprintf(&b, "local   %-16s %-17s peer\n", "postgres", pgAuthToken(osUser))
	b.WriteString("# Base backups (store basebackup): the owner's replication connection, local only.\n")
	fmt.Fprintf(&b, "local   %-16s %-17s peer\n", "replication", pgAuthToken(osUser))
	b.WriteString("# Explicitly reject all other local and TCP connections.\n")
	b.WriteString("local   all              all               reject\n")
	b.WriteString("host    all              all               0.0.0.0/0   reject\n")
	b.WriteString("host    all              all               ::/0        reject\n")
	return b.String()
}

// renderPGIdentConf maps the local OS user to Quartermaster's logical roles.
func renderPGIdentConf(osUser string) string {
	var b strings.Builder
	b.WriteString("# Managed by `quartermaster store init`.\n")
	b.WriteString("# MAPNAME    SYSTEM-USERNAME    PG-USERNAME\n")
	sysTok := pgAuthToken(osUser)
	fmt.Fprintf(&b, "qm_local     %-18s %s\n", sysTok, sysTok)
	for _, role := range storeManagedRoles {
		fmt.Fprintf(&b, "qm_local     %-18s %s\n", sysTok, role)
	}
	return b.String()
}

// renderPGServiceConf generates a convenience libpq service file for local
// interactive inspection (for example: PGSERVICEFILE=... psql "service=qm-readonly").
func renderPGServiceConf(paths storePaths, osUser string) string {
	var b strings.Builder
	b.WriteString("# Managed by `quartermaster store init`.\n")
	writeSvc := func(name, role string) {
		fmt.Fprintf(&b, "\n[%s]\n", name)
		fmt.Fprintf(&b, "host=%s\n", paths.SocketDir)
		fmt.Fprintf(&b, "port=%d\n", paths.Port)
		fmt.Fprintf(&b, "dbname=%s\n", paths.Database)
		fmt.Fprintf(&b, "user=%s\n", role)
	}
	writeSvc("qm-readonly", "qm_readonly")
	writeSvc("qm-app", "qm_app")
	writeSvc("qm-worker", "qm_worker")
	writeSvc("qm-backup", "qm_backup")
	writeSvc("qm-admin", osUser)
	return b.String()
}

type storeClusterMeta struct {
	Version        int       `json:"version"`
	InstallationID string    `json:"installation_id"`
	PGMajor        int       `json:"pg_major"`
	PGData         string    `json:"pgdata"`
	Database       string    `json:"database"`
	OwnerUser      string    `json:"owner_user"`
	CreatedAt      time.Time `json:"created_at"`
	// SocketDir and Port are where the cluster listens, so a client that
	// finds this file reaches this cluster and not the default one.
	SocketDir string `json:"socket_dir,omitempty"`
	Port      int    `json:"port,omitempty"`
	// WALArchive is the continuous archiving set up by store init
	// --archive-dir; absent when archiving is not configured.
	WALArchive *storeWALArchiveConfig `json:"wal_archive,omitempty"`
}

func newStoreInstallationID() (string, error) {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate installation_id: %w", err)
	}
	return "qm-" + hex.EncodeToString(buf[:]), nil
}

func loadStoreClusterMeta(path string) (storeClusterMeta, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return storeClusterMeta{}, false, nil
		}
		return storeClusterMeta{}, false, err
	}
	var m storeClusterMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return storeClusterMeta{}, false, fmt.Errorf("parse %s: %w", path, err)
	}
	return m, true, nil
}

// mkShortTempDir creates a 0700 temp directory whose nested sock/.s.PGSQL.<port>
// stays strictly within maxSocketPath (103 bytes).
func mkShortTempDir(prefix string, port int) (string, error) {
	base := os.TempDir()
	cand, err := os.MkdirTemp(base, prefix)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(cand, 0o700); err != nil {
		_ = os.RemoveAll(cand)
		return "", err
	}
	sockFile := filepath.Join(cand, "s", fmt.Sprintf(".s.PGSQL.%d", port))
	if len(sockFile) <= maxSocketPath {
		return cand, nil
	}
	_ = os.RemoveAll(cand)
	cand, err = os.MkdirTemp("/tmp", prefix)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(cand, 0o700); err != nil {
		_ = os.RemoveAll(cand)
		return "", err
	}
	sockFile = filepath.Join(cand, "s", fmt.Sprintf(".s.PGSQL.%d", port))
	if len(sockFile) > maxSocketPath {
		_ = os.RemoveAll(cand)
		return "", fmt.Errorf("temp Unix socket path %q exceeds %d bytes", sockFile, maxSocketPath)
	}
	return cand, nil
}

// storeSubcommands holds store subcommands registered from their own files
// (by init) rather than listed in storeCmd's switch.
var storeSubcommands = map[string]func(storeOpsEnv, []string) error{}

// storeCmd dispatches `quartermaster store <subcommand> ...`.
func storeCmd(e storeOpsEnv, args []string) error {
	e = e.withDefaults()
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	if run, ok := storeSubcommands[sub]; ok {
		return run(e, rest)
	}
	switch sub {
	case "init":
		return storeInitCmd(e, rest)
	case "doctor":
		return storeDoctorCmd(e, rest)
	case "backup":
		return storeBackupCmd(e, rest)
	case "basebackup":
		return storeBaseBackupCmd(e, rest)
	case "backup-maintain":
		return storeBackupMaintainCmd(e, rest)
	case "backup-drill":
		return storeBackupDrillCmd(e, rest)
	case "recover":
		return storeRecoverCmd(e, rest)
	case "wal":
		return storeWALCmd(e, rest)
	case "restore-verify":
		return storeRestoreVerifyCmd(e, rest)
	case "import":
		return fmt.Errorf("%w: store import has been retired along with the legacy Dolt/MySQL `bd` backend", store.ErrInvalidInput)
	case "migrate":
		return storeMigrateCmd(e, rest)
	case "export-legacy":
		return fmt.Errorf("%w: store export-legacy has been retired along with the legacy Dolt/MySQL `bd` backend; use PostgreSQL backups (`quartermaster store backup` / `quartermaster store restore`)", store.ErrInvalidInput)
	case "rollback-check":
		return fmt.Errorf("%w: store rollback-check has been retired along with the legacy Dolt/MySQL `bd` backend; use PostgreSQL backups and recovery (`quartermaster store backup` / `quartermaster store restore` / `quartermaster store recover`)", store.ErrInvalidInput)
	case "install":
		return storeInstallCmd(e, rest)
	case "uninstall":
		return storeUninstallCmd(e, rest)
	case "serve":
		return storeServeCmd(e, rest)
	case "tls":
		return storeTLSCmd(e, rest)
	default:
		return fmt.Errorf("unknown store subcommand %q (init, doctor, backup, basebackup, backup-maintain, backup-drill, recover, restore, wal, restore-verify, migrate, install, uninstall, serve, tls, help)", sub)
	}
}

func emitStoreJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// ============================================================================
// quartermaster store init
// ============================================================================

type storeInitResult struct {
	OK             bool       `json:"ok"`
	AlreadyInit    bool       `json:"already_initialized"`
	InstallationID string     `json:"installation_id"`
	PGVersion      string     `json:"pg_version"`
	PGMajor        int        `json:"pg_major"`
	Paths          storePaths `json:"paths"`
	ConfigWritten  []string   `json:"config_written,omitempty"`
	Warnings       []string   `json:"warnings,omitempty"`
}

func storeInitCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	var opts storeInitOptions
	fs.BoolVar(&opts.ForceConfig, "force-config", false, "overwrite existing managed config files (never touches PGDATA)")
	fs.DurationVar(&opts.ArchiveTimeout, "archive-timeout", 0, "with --archive-dir: archive_timeout (default 60s, or the recorded value)")
	fs.StringVar(&opts.WALHelper, "wal-helper", "", "with --archive-dir: quartermaster binary for archive_command (default: installed binary)")
	asJSON := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store init: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store init takes no positional arguments, got %q", pos)
	}

	res, err := storeInitWith(e, pf, opts)
	if err != nil {
		if *asJSON {
			_ = emitStoreJSON(e.Stdout, map[string]any{"ok": false, "error": err.Error()})
			return &exitError{code: 1}
		}
		return err
	}
	if *asJSON {
		return emitStoreJSON(e.Stdout, res)
	}
	state := "initialized"
	if res.AlreadyInit {
		state = "verified existing"
	}
	fmt.Fprintf(e.Stdout, "%s dedicated PostgreSQL %d store (%s)\n", state, res.PGMajor, res.InstallationID)
	fmt.Fprintf(e.Stdout, "  pgdata:     %s (0700)\n", res.Paths.PGData)
	fmt.Fprintf(e.Stdout, "  config:     %s (0700 / 0600 files)\n", res.Paths.ConfigDir)
	fmt.Fprintf(e.Stdout, "  backups:    %s (0700)\n", res.Paths.BackupDir)
	if res.Paths.ArchiveDir != "" {
		fmt.Fprintf(e.Stdout, "  wal:        %s (0700, archive_timeout=%s)\n", res.Paths.ArchiveDir, storeWALArchiveTimeout(res.Paths))
	} else {
		fmt.Fprintf(e.Stdout, "  wal:        not archived (no --archive-dir): not protected against losing the PGDATA volume\n")
	}
	fmt.Fprintf(e.Stdout, "  socket_dir: %s\n", res.Paths.SocketDir)
	fmt.Fprintf(e.Stdout, "  database:   %s\n", res.Paths.Database)
	for _, f := range res.ConfigWritten {
		fmt.Fprintf(e.Stdout, "  wrote:      %s\n", f)
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(e.Stdout, "  WARNING:    %s\n", w)
	}
	return nil
}

// storeInitOptions are store init's flags beyond the shared path flags.
type storeInitOptions struct {
	ForceConfig    bool
	ArchiveTimeout time.Duration
	WALHelper      string
}

func storeInit(e storeOpsEnv, pf storePathFlags, forceConfig bool) (storeInitResult, error) {
	return storeInitWith(e, pf, storeInitOptions{ForceConfig: forceConfig})
}

func storeInitWith(e storeOpsEnv, pf storePathFlags, opts storeInitOptions) (storeInitResult, error) {
	forceConfig := opts.ForceConfig
	e = e.withDefaults()
	bins, err := resolveStoreBinaries(e.Ctx, e.Platform, "")
	if err != nil {
		return storeInitResult{}, err
	}
	paths, err := resolveStorePathsOn(e.Platform, pf, bins.Major)
	if err != nil {
		return storeInitResult{}, err
	}
	osUser, err := e.CurrentUser()
	if err != nil {
		return storeInitResult{}, err
	}
	uid := e.Platform.getuid()

	for _, dir := range []string{paths.DataDir, paths.BackupDir, paths.ConfigDir} {
		if err := ensureStorePrivateDir(dir, uid); err != nil {
			return storeInitResult{}, fmt.Errorf("prepare directory %s: %w", dir, err)
		}
	}

	meta, hasMeta, err := loadStoreClusterMeta(paths.ClusterMetaPath())
	if err != nil {
		return storeInitResult{}, err
	}
	installID := strings.TrimSpace(meta.InstallationID)

	walCfg, err := prepareStoreInitWAL(e, &paths, opts)
	if err != nil {
		return storeInitResult{}, err
	}
	if _, statErr := os.Lstat(paths.PostgreSQLConf()); statErr == nil && !forceConfig && !walCfg.equal(meta.WALArchive) {
		return storeInitResult{}, fmt.Errorf("%s was rendered with different WAL archiving (recorded %s, requested %s); rerun with --force-config, then restart PostgreSQL (archive_mode needs a restart)",
			paths.PostgreSQLConf(), describeStoreWALConfig(meta.WALArchive), describeStoreWALConfig(walCfg))
	}
	if walCfg != nil {
		if err := ensureStorePrivateDir(paths.ArchiveDir, uid); err != nil {
			return storeInitResult{}, fmt.Errorf("prepare archive directory %s: %w", paths.ArchiveDir, err)
		}
	}

	alreadyInit, installID, err := storeInitCluster(e.Ctx, bins, paths, uid, installID)
	if err != nil {
		return storeInitResult{}, err
	}

	// Remote worker hosts (store tls) stay enabled across --force-config:
	// the server files render from the recorded TLS state, and render exactly
	// as before when remote hosts were never enabled. Hold certs/tls.lock
	// across the state read and config write whenever --force-config is set
	// (or certs/ already exists) so store init cannot race with store tls.
	certsExist := false
	if _, statErr := os.Lstat(paths.CertsDir()); statErr == nil {
		certsExist = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return storeInitResult{}, fmt.Errorf("stat %s: %w", paths.CertsDir(), statErr)
	}
	if forceConfig || certsExist {
		if err := ensureStorePrivateDir(paths.CertsDir(), uid); err != nil {
			return storeInitResult{}, fmt.Errorf("prepare %s: %w", paths.CertsDir(), err)
		}
		unlockTLS, err := lockStoreTLS(paths)
		if err != nil {
			return storeInitResult{}, err
		}
		defer unlockTLS()
	}
	tlsState, _, err := loadStoreTLSState(paths)
	if err != nil {
		return storeInitResult{}, err
	}
	configFiles, err := renderManagedStoreConfigs(paths, bins.Zstd, osUser, tlsState, tailnetStorePolicy)
	if err != nil {
		return storeInitResult{}, err
	}
	configFiles = append(configFiles, storeManagedConfig{Path: paths.PGServiceConf(), Content: renderPGServiceConf(paths, osUser)})
	written, err := writeStoreInitConfigs(configFiles, uid, forceConfig)
	if err != nil {
		return storeInitResult{}, err
	}

	if !hasMeta || forceConfig || meta.PGData != paths.PGData || meta.Database != paths.Database || meta.PGMajor != bins.Major || !walCfg.equal(meta.WALArchive) ||
		meta.SocketDir != paths.SocketDir || meta.Port != paths.Port {
		createdAt := meta.CreatedAt
		if createdAt.IsZero() {
			createdAt = e.Now().UTC()
		}
		newMeta := storeClusterMeta{
			Version:        storeClusterMetaVersion,
			InstallationID: installID,
			PGMajor:        bins.Major,
			PGData:         paths.PGData,
			Database:       paths.Database,
			OwnerUser:      osUser,
			CreatedAt:      createdAt,
			SocketDir:      paths.SocketDir,
			Port:           paths.Port,
			WALArchive:     walCfg,
		}
		raw, err := json.MarshalIndent(newMeta, "", "  ")
		if err != nil {
			return storeInitResult{}, err
		}
		raw = append(raw, '\n')
		if err := writeStorePrivateFile(paths.ClusterMetaPath(), raw); err != nil {
			return storeInitResult{}, fmt.Errorf("write %s: %w", paths.ClusterMetaPath(), err)
		}
		written = append(written, paths.ClusterMetaPath())
	}

	var warnings []string
	if walCfg != nil {
		if slices.Contains(written, paths.PostgreSQLConf()) && alreadyInit {
			warnings = append(warnings, "restart PostgreSQL for archive_mode to take effect, then check `quartermaster store doctor`")
		}
		pgDev, perr := storeDeviceID(paths.PGData)
		for _, d := range []struct{ what, dir string }{{"archive dir", paths.ArchiveDir}, {"backup dir", paths.BackupDir}} {
			if dev, derr := storeDeviceID(d.dir); perr == nil && derr == nil && dev == pgDev {
				warnings = append(warnings, fmt.Sprintf("%s %s is on PGDATA's device: store doctor will fail closed until it moves to another device", d.what, d.dir))
			}
		}
	}

	return storeInitResult{
		OK:             true,
		AlreadyInit:    alreadyInit,
		InstallationID: installID,
		PGVersion:      bins.VersionRaw,
		PGMajor:        bins.Major,
		Paths:          paths,
		ConfigWritten:  written,
		Warnings:       warnings,
	}, nil
}

// prepareStoreInitWAL settles the archiving setup store init renders and
// records: nothing when no archive dir is configured, else the archive dir,
// the helper binary and archive_timeout, taking flags over the values
// recorded in cluster.json.
func prepareStoreInitWAL(e storeOpsEnv, paths *storePaths, opts storeInitOptions) (*storeWALArchiveConfig, error) {
	if paths.ArchiveDir == "" {
		if opts.ArchiveTimeout != 0 || opts.WALHelper != "" {
			return nil, errors.New("--archive-timeout and --wal-helper need --archive-dir")
		}
		return nil, nil
	}
	if storePathWithin(paths.ArchiveDir, paths.PGData) {
		return nil, fmt.Errorf("archive dir %s must not be inside PGDATA %s", paths.ArchiveDir, paths.PGData)
	}
	if storePathWithin(paths.PGData, paths.ArchiveDir) {
		return nil, fmt.Errorf("PGDATA %s must not be inside the archive dir %s", paths.PGData, paths.ArchiveDir)
	}
	switch {
	case opts.ArchiveTimeout < 0, opts.ArchiveTimeout > storeWALMaxArchiveTimeout,
		opts.ArchiveTimeout != 0 && (opts.ArchiveTimeout < time.Second || opts.ArchiveTimeout%time.Second != 0):
		return nil, fmt.Errorf("--archive-timeout %s: want whole seconds from 1s to %s", opts.ArchiveTimeout, storeWALMaxArchiveTimeout)
	case opts.ArchiveTimeout > 0:
		paths.ArchiveTimeoutSec = int(opts.ArchiveTimeout / time.Second)
	case paths.ArchiveTimeoutSec <= 0:
		paths.ArchiveTimeoutSec = int(storeWALDefaultArchiveTimeout / time.Second)
	}
	helper := strings.TrimSpace(opts.WALHelper)
	if helper == "" {
		helper = paths.WALHelper
	}
	if helper == "" {
		var err error
		if helper, err = e.WALHelperBin(); err != nil {
			return nil, err
		}
	}
	helper, err := absStorePath(helper)
	if err != nil {
		return nil, err
	}
	if err := validateStoreWALShellPath("WAL helper", helper); err != nil {
		return nil, err
	}
	if fi, err := os.Stat(helper); err != nil || !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0 {
		return nil, fmt.Errorf("WAL helper %s is not an executable file (pass --wal-helper)", helper)
	}
	paths.WALHelper = helper
	return &storeWALArchiveConfig{ArchiveDir: paths.ArchiveDir, BackupDir: paths.BackupDir, Helper: paths.WALHelper, ArchiveTimeoutSec: paths.ArchiveTimeoutSec}, nil
}

func describeStoreWALConfig(c *storeWALArchiveConfig) string {
	if c == nil {
		return "no archiving"
	}
	return fmt.Sprintf("archive to %s via %s every %ds", c.ArchiveDir, c.Helper, c.ArchiveTimeoutSec)
}

// writeStoreInitConfigs writes each managed config file that is missing (or
// every one with forceConfig), and checks the ones it keeps are private.
func writeStoreInitConfigs(configFiles []storeManagedConfig, uid int, forceConfig bool) ([]string, error) {
	var written []string
	for _, cf := range configFiles {
		_, statErr := os.Lstat(cf.Path)
		if statErr == nil && !forceConfig {
			if err := checkStorePrivateFile(cf.Path, uid); err != nil {
				return nil, fmt.Errorf("existing config file %s: %w", cf.Path, err)
			}
			continue
		}
		if statErr != nil && !os.IsNotExist(statErr) {
			return nil, statErr
		}
		if err := writeStorePrivateFile(cf.Path, []byte(cf.Content)); err != nil {
			return nil, fmt.Errorf("write %s: %w", cf.Path, err)
		}
		written = append(written, cf.Path)
	}
	return written, nil
}

func storeInitCluster(ctx context.Context, bins storeBinaries, paths storePaths, uid int, installID string) (bool, string, error) {
	pgVerPath := filepath.Join(paths.PGData, "PG_VERSION")
	if entries, err := os.ReadDir(paths.PGData); err == nil && len(entries) > 0 {
		verBytes, verr := os.ReadFile(pgVerPath)
		if verr != nil {
			return false, "", fmt.Errorf("refusing to initialize non-empty directory %s without PG_VERSION", paths.PGData)
		}
		verStr := strings.TrimSpace(string(verBytes))
		diskMajor, perr := strconv.Atoi(verStr)
		if perr != nil {
			return false, "", fmt.Errorf("invalid PG_VERSION %q in %s", verStr, paths.PGData)
		}
		if diskMajor != bins.Major {
			return false, "", fmt.Errorf("PGDATA %s is PostgreSQL %d but installed binary is PostgreSQL %d; initialize a new pg%d directory for a versioned upgrade", paths.PGData, diskMajor, bins.Major, bins.Major)
		}
		if err := checkStorePrivateDir(paths.PGData, uid); err != nil {
			return false, "", err
		}
		if err := checkPGDataChecksums(ctx, bins.PGControlData, paths.PGData); err != nil {
			return false, "", err
		}
		if installID == "" {
			recovered, rerr := discoverExistingStoreInstallationID(ctx, bins, paths)
			if rerr != nil {
				return false, "", rerr
			}
			installID = recovered
		}
		return true, installID, nil
	} else if err != nil && !os.IsNotExist(err) {
		return false, "", err
	}

	if installID == "" {
		var idErr error
		installID, idErr = newStoreInstallationID()
		if idErr != nil {
			return false, "", idErr
		}
	}

	// Initialize into a sibling staging directory and atomically rename into place
	// once initdb + database/marker bootstrap + fast shutdown all succeed so a
	// partial failure can never leave a half-initialized PGDATA behind.
	var randBuf [6]byte
	if _, err := rand.Read(randBuf[:]); err != nil {
		return false, "", fmt.Errorf("generate staging suffix: %w", err)
	}
	stageDir := filepath.Join(filepath.Dir(paths.PGData), fmt.Sprintf(".%s-init-%s", filepath.Base(paths.PGData), hex.EncodeToString(randBuf[:])))
	if err := ensureStorePrivateDir(stageDir, uid); err != nil {
		return false, "", fmt.Errorf("prepare staging PGDATA %s: %w", stageDir, err)
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	initOut, err := runPGCmd(ctx, nil, bins.InitDB,
		"--data-checksums",
		"--encoding=UTF8",
		"--locale=C.UTF-8",
		"--auth-local=peer",
		"--auth-host=reject",
		"--no-instructions",
		"-D", stageDir,
	)
	if err != nil {
		return false, "", fmt.Errorf("initdb failed: %v: %s", err, strings.TrimSpace(string(initOut)))
	}
	if err := os.Chmod(stageDir, 0o700); err != nil {
		return false, "", err
	}

	// Bootstrap the target database and Quartermaster ownership marker via a
	// short-lived private Unix socket (never opening TCP or touching any live socket).
	tmpDir, err := mkShortTempDir("qmi", paths.Port)
	if err != nil {
		return false, "", fmt.Errorf("create bootstrap temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	tmpSock := filepath.Join(tmpDir, "s")
	if err := os.MkdirAll(tmpSock, 0o700); err != nil {
		return false, "", err
	}
	tmpLog := filepath.Join(tmpDir, "bootstrap.log")
	opts := fmt.Sprintf("-c listen_addresses='' -c unix_socket_directories=%s -c unix_socket_permissions=0700 -c port=%d -c fsync=on -c synchronous_commit=on -c full_page_writes=on -c shared_buffers=32MB -c max_connections=16",
		pgConfQuote(tmpSock), paths.Port)
	if out, err := runPGCmd(ctx, nil, bins.PGCtl, "-D", stageDir, "-l", tmpLog, "-w", "-t", "30", "-o", opts, "start"); err != nil {
		logTail, _ := os.ReadFile(tmpLog)
		return false, "", fmt.Errorf("start bootstrap postgres: %v: %s\n%s", err, strings.TrimSpace(string(out)), strings.TrimSpace(string(logTail)))
	}
	pgStopped := false
	defer func() {
		if !pgStopped {
			stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _ = runPGCmd(stopCtx, nil, bins.PGCtl, "-D", stageDir, "-m", "fast", "-w", "-t", "30", "stop")
		}
	}()

	dbIdent := pgSQLIdent(paths.Database)
	marker := storeIdentityCommentPrefix + installID
	createSQL := fmt.Sprintf("CREATE DATABASE %s ENCODING 'UTF8';\nCOMMENT ON DATABASE %s IS %s;\n",
		dbIdent, dbIdent, pgSQLString(marker))
	if _, stderr, err := runPGCmdSplit(ctx, nil, createSQL, bins.PSQL,
		"-h", tmpSock, "-p", strconv.Itoa(paths.Port), "-d", "postgres",
		"-X", "-v", "ON_ERROR_STOP=1", "-q"); err != nil {
		return false, "", fmt.Errorf("bootstrap database %q: %v: %s", paths.Database, err, strings.TrimSpace(stderr))
	}

	hardenSQL := "REVOKE CREATE ON SCHEMA public FROM PUBLIC;\n"
	if _, stderr, err := runPGCmdSplit(ctx, nil, hardenSQL, bins.PSQL,
		"-h", tmpSock, "-p", strconv.Itoa(paths.Port), "-d", paths.Database,
		"-X", "-v", "ON_ERROR_STOP=1", "-q"); err != nil {
		return false, "", fmt.Errorf("harden schema public in %q: %v: %s", paths.Database, err, strings.TrimSpace(stderr))
	}

	if out, err := runPGCmd(ctx, nil, bins.PGCtl, "-D", stageDir, "-m", "fast", "-w", "-t", "30", "stop"); err != nil {
		return false, "", fmt.Errorf("stop bootstrap postgres: %v: %s", err, strings.TrimSpace(string(out)))
	}
	pgStopped = true

	// If paths.PGData already existed as an empty directory, remove it before atomic rename.
	if fi, serr := os.Lstat(paths.PGData); serr == nil {
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return false, "", fmt.Errorf("PGDATA path %s exists and is not an empty directory", paths.PGData)
		}
		if rerr := os.Remove(paths.PGData); rerr != nil {
			return false, "", fmt.Errorf("remove empty PGDATA placeholder %s: %w", paths.PGData, rerr)
		}
	}
	if err := os.Rename(stageDir, paths.PGData); err != nil {
		return false, "", fmt.Errorf("publish PGDATA %s: %w", paths.PGData, err)
	}
	cleanupStage = false
	return false, installID, nil
}

// discoverExistingStoreInstallationID reads the installation_id from an
// already-initialized Quartermaster PGDATA when cluster.json is absent so
// `store init` never mints a mismatched random ID or adopts a foreign cluster.
func discoverExistingStoreInstallationID(ctx context.Context, bins storeBinaries, paths storePaths) (string, error) {
	extract := func(snap storeDurabilitySnapshot) (string, error) {
		if snap.HasStoreIdentity && snap.CanReadStoreIdentity && snap.IdentityRowCount == 1 && strings.TrimSpace(snap.IdentityID) != "" {
			return strings.TrimSpace(snap.IdentityID), nil
		}
		if commentID, ok := strings.CutPrefix(strings.TrimSpace(snap.DatabaseComment), storeIdentityCommentPrefix); ok && strings.TrimSpace(commentID) != "" {
			return strings.TrimSpace(commentID), nil
		}
		return "", fmt.Errorf("existing PGDATA %s lacks Quartermaster ownership marker in database %q; refusing to adopt foreign cluster or mint a mismatched cluster.json", paths.PGData, paths.Database)
	}

	// If this PGDATA is already running, read from its active socket.
	pidPath := filepath.Join(paths.PGData, "postmaster.pid")
	if raw, err := os.ReadFile(pidPath); err == nil {
		lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		if len(lines) >= 5 {
			pid, perr := strconv.Atoi(strings.TrimSpace(lines[0]))
			pidPort, portErr := strconv.Atoi(strings.TrimSpace(lines[3]))
			pidSock := strings.TrimSpace(lines[4])
			if perr == nil && pid > 0 && syscall.Kill(pid, 0) == nil && portErr == nil && pidPort > 0 && pidSock != "" {
				probePaths := paths
				probePaths.SocketDir = pidSock
				probePaths.Port = pidPort
				snap, qerr := queryStoreDurability(ctx, bins.PSQL, probePaths, "")
				if qerr != nil {
					return "", fmt.Errorf("cluster.json is missing for running PGDATA %s and probing ownership failed: %w", paths.PGData, qerr)
				}
				return extract(snap)
			}
		}
		return "", fmt.Errorf("cluster.json is missing for PGDATA %s and postmaster.pid is stale or malformed", paths.PGData)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("read %s: %w", pidPath, err)
	}

	// Stopped existing PGDATA: briefly start read-only on a private temp socket
	// to recover the Quartermaster ownership marker without modifying data.
	tmpDir, err := mkShortTempDir("qmr", paths.Port)
	if err != nil {
		return "", fmt.Errorf("create recovery temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	tmpSock := filepath.Join(tmpDir, "s")
	if err := os.MkdirAll(tmpSock, 0o700); err != nil {
		return "", err
	}
	tmpLog := filepath.Join(tmpDir, "recover.log")
	opts := fmt.Sprintf("-c listen_addresses='' -c unix_socket_directories=%s -c unix_socket_permissions=0700 -c port=%d -c fsync=on -c synchronous_commit=on -c full_page_writes=on -c shared_buffers=32MB -c max_connections=16 -c default_transaction_read_only=on",
		pgConfQuote(tmpSock), paths.Port)
	if out, serr := runPGCmd(ctx, nil, bins.PGCtl, "-D", paths.PGData, "-l", tmpLog, "-w", "-t", "30", "-o", opts, "start"); serr != nil {
		logTail, _ := os.ReadFile(tmpLog)
		return "", fmt.Errorf("cluster.json is missing for PGDATA %s and read-only probe start failed: %v: %s\n%s", paths.PGData, serr, strings.TrimSpace(string(out)), strings.TrimSpace(string(logTail)))
	}
	pgStopped := false
	defer func() {
		if !pgStopped {
			stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _ = runPGCmd(stopCtx, nil, bins.PGCtl, "-D", paths.PGData, "-m", "fast", "-w", "-t", "30", "stop")
		}
	}()

	probePaths := paths
	probePaths.SocketDir = tmpSock
	snap, qerr := queryStoreDurability(ctx, bins.PSQL, probePaths, "")
	if out, serr := runPGCmd(ctx, nil, bins.PGCtl, "-D", paths.PGData, "-m", "fast", "-w", "-t", "30", "stop"); serr != nil {
		return "", fmt.Errorf("stop recovery probe postgres: %v: %s", serr, strings.TrimSpace(string(out)))
	}
	pgStopped = true
	if qerr != nil {
		return "", fmt.Errorf("cluster.json is missing for PGDATA %s and probing ownership failed: %w", paths.PGData, qerr)
	}
	return extract(snap)
}

// ============================================================================
// quartermaster store doctor (fail-closed durability & ownership preflight)
// ============================================================================

type storeCheckResult struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type storeDurabilitySnapshot struct {
	FSync                string `json:"fsync"`
	SynchronousCommit    string `json:"synchronous_commit"`
	FullPageWrites       string `json:"full_page_writes"`
	DataChecksums        string `json:"data_checksums"`
	ServerVersionNum     int    `json:"server_version_num"`
	ServerVersion        string `json:"server_version"`
	ListenAddresses      string `json:"listen_addresses"`
	SSL                  string `json:"ssl,omitempty"`
	SSLMinProtocol       string `json:"ssl_min_protocol_version,omitempty"`
	DataDirectory        string `json:"data_directory,omitempty"`
	DatabaseComment      string `json:"database_comment,omitempty"`
	HasStoreIdentity     bool   `json:"has_store_identity"`
	CanReadStoreIdentity bool   `json:"can_read_store_identity"`
	IdentityID           string `json:"identity_installation_id,omitempty"`
	IdentityLineage      string `json:"identity_history_lineage,omitempty"`
	IdentityRowCount     int    `json:"identity_row_count"`
	HasQMBackupRole      bool   `json:"has_qm_backup_role"`
	QMBackupCanConn      bool   `json:"qm_backup_can_connect"`
	CurrentUser          string `json:"current_user"`
}

type storeDurabilityPolicy struct {
	ExpectedPGData         string
	ExpectedInstallationID string
	RequireIdentityTable   bool
}

type storeDoctorReport struct {
	OK         bool                     `json:"ok"`
	Paths      storePaths               `json:"paths"`
	Durability *storeDurabilitySnapshot `json:"durability,omitempty"`
	WAL        *storeWALReport          `json:"wal,omitempty"`
	Checks     []storeCheckResult       `json:"checks"`
}

// storeDoctorOptions selects doctor's policy.
type storeDoctorOptions struct {
	Role            string
	RequireIdentity bool
	// RequireWALArchive enforces the archiving checks even before an
	// archive dir is configured. They are enforced anyway once one is, or
	// when the resolved store backend is postgres.
	RequireWALArchive bool
	// AllowSameDevice lets the failure-domain checks pass with the archive
	// or backup dir on PGDATA's device; media_loss_protected stays false.
	AllowSameDevice bool
}

// writeStoreChecks is a check list for a person: the passes are counted,
// the failures are spelled out, because a failure is the one time the
// detail matters. Every check with its detail stays in --json. It returns
// how many failed.
func writeStoreChecks(w io.Writer, checks []storeCheckResult) int {
	failed := 0
	for _, c := range checks {
		if c.OK {
			continue
		}
		failed++
		fmt.Fprintf(w, "  failed: %s: %s\n", strings.ReplaceAll(c.Name, "_", " "), c.Detail)
	}
	return failed
}

func storeCheckFailures(checks []storeCheckResult) int {
	failed := 0
	for _, c := range checks {
		if !c.OK {
			failed++
		}
	}
	return failed
}

// storeChecksSummary counts a check list in words: "27 checks passed", or
// "2 of 27 checks failed".
func storeChecksSummary(checks []storeCheckResult, failed int) string {
	if failed == 0 {
		return fmt.Sprintf("%d %s passed", len(checks), plural(len(checks), "check"))
	}
	return fmt.Sprintf("%d of %d %s failed", failed, len(checks), plural(len(checks), "check"))
}

func storeDoctorCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	userFlag := fs.String("user", "", "PostgreSQL connection role")
	requireIdentity := fs.Bool("require-identity", false, "require qm_core.store_identity table row")
	requireWAL := fs.Bool("require-wal-archive", true, "require continuous WAL archiving (always enforced for store doctor)")
	allowSameDevice := fs.Bool("allow-same-device", false, "pass the failure-domain checks with the archive or backup dir on PGDATA's device (still not media-loss protected)")
	asJSON := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store doctor: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store doctor takes no positional arguments, got %q", pos)
	}

	if !*requireWAL {
		return errors.New("store doctor requires WAL archiving; --allow-same-device only overrides the device check")
	}
	report, err := storeDoctorWith(e, pf, storeDoctorOptions{
		Role:              strings.TrimSpace(*userFlag),
		RequireIdentity:   *requireIdentity,
		RequireWALArchive: *requireWAL,
		AllowSameDevice:   *allowSameDevice,
	})
	if *asJSON {
		_ = emitStoreJSON(e.Stdout, report)
		if !report.OK || err != nil {
			return &exitError{code: 1}
		}
		return nil
	}
	failed := storeCheckFailures(report.Checks)
	if !report.OK {
		fmt.Fprintf(e.Stdout, "the store is not healthy: %s\n", storeChecksSummary(report.Checks, failed))
		writeStoreChecks(e.Stdout, report.Checks)
		fmt.Fprintln(e.Stdout, "`quartermaster store doctor --json` has every check with its detail")
		return errors.New("store doctor failed closed; see failed checks above")
	}
	line := "the store is healthy: " + storeChecksSummary(report.Checks, failed)
	if d := report.Durability; d != nil && d.ServerVersion != "" {
		line += ", PostgreSQL " + d.ServerVersion
	}
	if report.WAL != nil && report.WAL.Configured {
		if report.WAL.MediaLossProtected {
			line += ", WAL archived to another device"
		} else {
			line += ", WAL archived, but not to another device"
		}
	}
	fmt.Fprintln(e.Stdout, line)
	return err
}

func storeDoctor(e storeOpsEnv, pf storePathFlags, role string, requireIdentity bool) (storeDoctorReport, error) {
	return storeDoctorWith(e, pf, storeDoctorOptions{Role: role, RequireIdentity: requireIdentity})
}

func storeDoctorWith(e storeOpsEnv, pf storePathFlags, opts storeDoctorOptions) (storeDoctorReport, error) {
	role, requireIdentity := opts.Role, opts.RequireIdentity
	e = e.withDefaults()
	var report storeDoctorReport
	addCheck := func(name string, ok bool, detail string) {
		report.Checks = append(report.Checks, storeCheckResult{Name: name, OK: ok, Detail: detail})
	}

	bins, binErr := resolveStoreBinaries(e.Ctx, e.Platform, "")
	if binErr != nil {
		addCheck("binaries", false, binErr.Error())
		return report, nil
	}
	addCheck("binaries", true, fmt.Sprintf("%s (%s)", bins.VersionRaw, bins.Postgres))

	paths, pathErr := resolveStorePathsOn(e.Platform, pf, bins.Major)
	if pathErr != nil {
		addCheck("paths", false, pathErr.Error())
		return report, nil
	}
	report.Paths = paths
	addCheck("socket_path_length", true, fmt.Sprintf("%d/%d bytes (%s)", len(paths.SocketFile()), maxSocketPath, paths.SocketFile()))

	uid := e.Platform.getuid()
	checkLayoutPermissions(e.Ctx, &report, bins, paths, uid)
	tlsState, tlsErr := checkStoreRemoteTLSFiles(&report, paths, uid, e.Now().UTC())

	backend, backendErr := e.Cfg.resolvedStoreBackend(e.Platform.getenv)
	if backendErr != nil {
		addCheck("store_backend", false, backendErr.Error())
	}
	wal := &storeWALReport{
		Required:   opts.RequireWALArchive || paths.ArchiveDir != "" || backendErr != nil || backend == storeBackendPG,
		Configured: paths.ArchiveDir != "",
		ArchiveDir: paths.ArchiveDir,
	}
	if wal.Configured {
		wal.ArchiveTimeoutSec = int(storeWALArchiveTimeout(paths).Seconds())
	}
	report.WAL = wal
	if wal.Required {
		report.Checks = append(report.Checks, checkStoreWALLayout(wal, paths, uid, opts.AllowSameDevice, e.Now())...)
	} else {
		addCheck("wal_archive", true, "not configured: this store is not protected against losing the PGDATA volume (store init --archive-dir DIR --force-config enables it; store wal status refuses until then)")
	}

	meta, hasMeta, metaErr := loadStoreClusterMeta(paths.ClusterMetaPath())
	expectedID := ""
	if metaErr != nil {
		addCheck("cluster_meta", false, metaErr.Error())
	} else if hasMeta {
		expectedID = strings.TrimSpace(meta.InstallationID)
		if expectedID == "" {
			addCheck("cluster_meta", false, fmt.Sprintf("%s has empty installation_id", paths.ClusterMetaPath()))
		} else {
			addCheck("cluster_meta", true, fmt.Sprintf("installation_id=%s", expectedID))
		}
	}

	if err := checkStorePrivateDir(paths.SocketDir, uid); err != nil {
		addCheck("socket_dir", false, err.Error())
	} else {
		addCheck("socket_dir", true, fmt.Sprintf("%s (0700)", paths.SocketDir))
	}

	checkPostmasterPID(&report, paths)

	readyArgs := []string{"-h", paths.SocketDir, "-p", strconv.Itoa(paths.Port), "-d", paths.Database}
	if role != "" {
		readyArgs = append(readyArgs, "-U", role)
	}
	readyOut, readyErr := runPGCmd(e.Ctx, nil, bins.PGIsReady, readyArgs...)
	if readyErr != nil {
		addCheck("pg_isready", false, fmt.Sprintf("not accepting connections on %s:%d: %s", paths.SocketDir, paths.Port, strings.TrimSpace(string(readyOut))))
		return report, nil
	}
	addCheck("pg_isready", true, strings.TrimSpace(string(readyOut)))

	snap, snapErr := queryStoreDurability(e.Ctx, bins.PSQL, paths, role)
	if snapErr != nil {
		addCheck("durability_query", false, snapErr.Error())
		return report, nil
	}
	report.Durability = &snap

	policy := storeDurabilityPolicy{
		ExpectedPGData:         paths.PGData,
		ExpectedInstallationID: expectedID,
		RequireIdentityTable:   requireIdentity,
	}
	for _, c := range evaluateStoreDurability(snap, policy) {
		report.Checks = append(report.Checks, c)
	}
	if tlsErr == nil {
		report.Checks = append(report.Checks, evaluateStoreRemoteListen(snap, tlsState, tailnetStorePolicy)...)
	}
	if wal.Required && wal.Configured {
		if walSnap, werr := queryStoreWAL(e.Ctx, bins.PSQL, paths, role); werr != nil {
			addCheck("wal_archive_query", false, werr.Error())
		} else {
			wal.Server = &walSnap
			archive, aerr := readStoreWALArchive(paths.ArchiveDir)
			walChecks := evaluateStoreWALServer(walSnap, paths, archive, aerr)
			wal.serverOK = storeChecksOK(walChecks)
			report.Checks = append(report.Checks, walChecks...)
		}
		wal.MediaLossProtected = wal.layoutOK && wal.serverOK && wal.FailureDomain.Override == "" &&
			wal.FailureDomain.ArchiveSeparate && wal.FailureDomain.BackupSeparate
	}

	report.OK = true
	for _, c := range report.Checks {
		if !c.OK {
			report.OK = false
			break
		}
	}
	return report, nil
}

func checkLayoutPermissions(ctx context.Context, report *storeDoctorReport, bins storeBinaries, paths storePaths, uid int) {
	add := func(name string, ok bool, detail string) {
		report.Checks = append(report.Checks, storeCheckResult{Name: name, OK: ok, Detail: detail})
	}
	if err := checkStorePrivateDir(paths.PGData, uid); err != nil {
		add("pgdata_permissions", false, err.Error())
	} else {
		verBytes, verr := os.ReadFile(filepath.Join(paths.PGData, "PG_VERSION"))
		if verr != nil {
			add("pgdata_permissions", false, fmt.Sprintf("missing PG_VERSION in %s: %v", paths.PGData, verr))
		} else if ver := strings.TrimSpace(string(verBytes)); ver != strconv.Itoa(bins.Major) {
			add("pgdata_permissions", false, fmt.Sprintf("PG_VERSION=%s does not match installed PostgreSQL %d", ver, bins.Major))
		} else {
			add("pgdata_permissions", true, fmt.Sprintf("%s (0700, PG %s)", paths.PGData, ver))
			if cerr := checkPGDataChecksums(ctx, bins.PGControlData, paths.PGData); cerr != nil {
				add("pgdata_checksums", false, cerr.Error())
			} else if bins.PGControlData != "" {
				add("pgdata_checksums", true, "data page checksums enabled in PGDATA")
			}
		}
	}

	if err := checkStorePrivateDir(paths.ConfigDir, uid); err != nil {
		add("config_permissions", false, err.Error())
	} else {
		var bad []string
		for _, f := range []string{paths.PostgreSQLConf(), paths.PGHBAConf(), paths.PGIdentConf()} {
			if err := checkStorePrivateFile(f, uid); err != nil {
				bad = append(bad, err.Error())
			}
		}
		if len(bad) > 0 {
			add("config_permissions", false, strings.Join(bad, "; "))
		} else {
			add("config_permissions", true, fmt.Sprintf("%s (0700) and managed configs (0600)", paths.ConfigDir))
		}
	}

	if _, err := os.Lstat(paths.BackupDir); err == nil {
		if err := checkStorePrivateDir(paths.BackupDir, uid); err != nil {
			add("backup_permissions", false, err.Error())
		} else {
			var bad []string
			if entries, rerr := os.ReadDir(paths.BackupDir); rerr == nil {
				for _, ent := range entries {
					if strings.HasPrefix(ent.Name(), ".") {
						continue
					}
					check := checkStorePrivateFile
					if ent.Name() == storeBaseBackupSubdir || filepath.Join(paths.BackupDir, ent.Name()) == paths.ArchiveDir {
						check = checkStorePrivateDir
					}
					if err := check(filepath.Join(paths.BackupDir, ent.Name()), uid); err != nil {
						bad = append(bad, err.Error())
					}
				}
			} else {
				bad = append(bad, rerr.Error())
			}
			if len(bad) > 0 {
				add("backup_permissions", false, strings.Join(bad, "; "))
			} else {
				add("backup_permissions", true, fmt.Sprintf("%s (0700, archives 0600)", paths.BackupDir))
			}
		}
	} else if !os.IsNotExist(err) {
		add("backup_permissions", false, err.Error())
	}

	if _, err := os.Lstat(paths.CertsDir()); err == nil {
		if err := checkStorePrivateDir(paths.CertsDir(), uid); err != nil {
			add("certs_permissions", false, err.Error())
		} else {
			var bad []string
			if entries, rerr := os.ReadDir(paths.CertsDir()); rerr == nil {
				for _, ent := range entries {
					if strings.HasSuffix(ent.Name(), ".key") {
						if err := checkStorePrivateFile(filepath.Join(paths.CertsDir(), ent.Name()), uid); err != nil {
							bad = append(bad, err.Error())
						}
					}
				}
			}
			if len(bad) > 0 {
				add("certs_permissions", false, strings.Join(bad, "; "))
			} else {
				add("certs_permissions", true, fmt.Sprintf("%s (0700, keys 0600)", paths.CertsDir()))
			}
		}
	}
}

func verifyPostmasterPID(paths storePaths) (string, error) {
	pidPath := filepath.Join(paths.PGData, "postmaster.pid")
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		return "", fmt.Errorf("cannot read %s (store not running or foreign socket): %v", pidPath, err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) < 5 {
		return "", fmt.Errorf("malformed %s (%d lines)", pidPath, len(lines))
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(lines[0]))
	if perr != nil || pid <= 0 {
		return "", fmt.Errorf("invalid pid %q in %s", lines[0], pidPath)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return "", fmt.Errorf("postmaster pid %d is not running: %v", pid, err)
	}
	pidData := evalSymlinksOrClean(strings.TrimSpace(lines[1]))
	wantData := evalSymlinksOrClean(paths.PGData)
	if pidData != wantData {
		return "", fmt.Errorf("postmaster.pid data dir %q != configured PGDATA %q", pidData, wantData)
	}
	pidPort, portErr := strconv.Atoi(strings.TrimSpace(lines[3]))
	if portErr != nil || pidPort != paths.Port {
		return "", fmt.Errorf("postmaster.pid port %q != configured port %d", strings.TrimSpace(lines[3]), paths.Port)
	}
	pidSock := evalSymlinksOrClean(strings.TrimSpace(lines[4]))
	wantSock := evalSymlinksOrClean(paths.SocketDir)
	if pidSock != wantSock {
		return "", fmt.Errorf("postmaster.pid socket dir %q != configured socket dir %q", pidSock, wantSock)
	}
	return fmt.Sprintf("pid=%d port=%d data=%s socket=%s", pid, pidPort, pidData, pidSock), nil
}

func checkPostmasterPID(report *storeDoctorReport, paths storePaths) {
	detail, err := verifyPostmasterPID(paths)
	if err != nil {
		report.Checks = append(report.Checks, storeCheckResult{
			Name:   "postmaster_pid",
			OK:     false,
			Detail: err.Error(),
		})
		return
	}
	report.Checks = append(report.Checks, storeCheckResult{
		Name:   "postmaster_pid",
		OK:     true,
		Detail: detail,
	})
}

func checkPGDataChecksums(ctx context.Context, pgControlDataBin, pgData string) error {
	if pgControlDataBin == "" {
		return nil
	}
	out, err := runPGCmd(ctx, []string{"LC_ALL=C"}, pgControlDataBin, "-D", pgData)
	if err != nil {
		return fmt.Errorf("pg_controldata %s failed: %v: %s", pgData, err, strings.TrimSpace(string(out)))
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "Data page checksum version:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "Data page checksum version:"))
			if val == "" || val == "0" {
				return fmt.Errorf("PGDATA %s has data_checksums disabled (Data page checksum version: %s); initialize with --data-checksums", pgData, val)
			}
			return nil
		}
	}
	return fmt.Errorf("pg_controldata %s output missing Data page checksum version line", pgData)
}

func evalSymlinksOrClean(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
}

func queryStoreDurability(ctx context.Context, psqlBin string, paths storePaths, role string) (storeDurabilitySnapshot, error) {
	query := `
SELECT json_build_object(
    'fsync', current_setting('fsync'),
    'synchronous_commit', current_setting('synchronous_commit'),
    'full_page_writes', current_setting('full_page_writes'),
    'data_checksums', current_setting('data_checksums'),
    'server_version_num', current_setting('server_version_num')::int,
    'server_version', current_setting('server_version'),
    'listen_addresses', current_setting('listen_addresses'),
    'ssl', current_setting('ssl'),
    'ssl_min_protocol_version', CASE
        WHEN current_setting('is_superuser') = 'on'
          OR pg_has_role(current_user, 'pg_read_all_settings', 'USAGE')
        THEN current_setting('ssl_min_protocol_version')
        ELSE ''
    END,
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
    'has_qm_backup_role', EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_backup'),
    'qm_backup_can_connect', CASE
        WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_backup')
        THEN has_database_privilege('qm_backup', current_database(), 'CONNECT')
        ELSE false
    END,
    'current_user', current_user
)::text;`

	args := []string{
		"-h", paths.SocketDir,
		"-p", strconv.Itoa(paths.Port),
		"-d", paths.Database,
		"-X", "-A", "-t",
		"-v", "ON_ERROR_STOP=1",
	}
	if role != "" {
		args = append(args, "-U", role)
	}
	args = append(args, "-c", query)

	stdout, stderr, err := runPGCmdSplit(ctx, nil, "", psqlBin, args...)
	if err != nil {
		return storeDurabilitySnapshot{}, fmt.Errorf("durability preflight query failed: %v: %s", err, strings.TrimSpace(stderr))
	}
	var snap storeDurabilitySnapshot
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &snap); err != nil {
		return storeDurabilitySnapshot{}, fmt.Errorf("parse durability snapshot: %w (raw=%q)", err, strings.TrimSpace(stdout))
	}

	if snap.HasStoreIdentity && snap.CanReadStoreIdentity {
		idQuery := `
SELECT json_build_object(
    'count', (SELECT count(*) FROM qm_core.store_identity),
    'installation_id', COALESCE((SELECT installation_id FROM qm_core.store_identity WHERE id = 1), ''),
    'history_lineage', COALESCE((SELECT history_lineage FROM qm_core.store_identity WHERE id = 1), '')
)::text;`
		idArgs := append([]string(nil), args[:len(args)-2]...)
		idArgs = append(idArgs, "-c", idQuery)
		idOut, idErrStr, idErr := runPGCmdSplit(ctx, nil, "", psqlBin, idArgs...)
		if idErr != nil {
			return storeDurabilitySnapshot{}, fmt.Errorf("query qm_core.store_identity: %v: %s", idErr, strings.TrimSpace(idErrStr))
		}
		var idRow struct {
			Count          int    `json:"count"`
			InstallationID string `json:"installation_id"`
			HistoryLineage string `json:"history_lineage"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(idOut)), &idRow); err != nil {
			return storeDurabilitySnapshot{}, fmt.Errorf("parse qm_core.store_identity: %w", err)
		}
		snap.IdentityRowCount = idRow.Count
		snap.IdentityID = idRow.InstallationID
		snap.IdentityLineage = idRow.HistoryLineage
	}
	return snap, nil
}

// evaluateStoreDurability applies the fail-closed durability and ownership rules
// from RFC Section 2.1 and Section 2.4.
func evaluateStoreDurability(snap storeDurabilitySnapshot, policy storeDurabilityPolicy) []storeCheckResult {
	var checks []storeCheckResult
	add := func(name string, ok bool, detail string) {
		checks = append(checks, storeCheckResult{Name: name, OK: ok, Detail: detail})
	}

	add("fsync", snap.FSync == "on", fmt.Sprintf("fsync=%q (require \"on\")", snap.FSync))

	syncOK := snap.SynchronousCommit == "on" ||
		snap.SynchronousCommit == "remote_write" ||
		snap.SynchronousCommit == "remote_apply"
	add("synchronous_commit", syncOK, fmt.Sprintf("synchronous_commit=%q (require on|remote_write|remote_apply)", snap.SynchronousCommit))

	add("full_page_writes", snap.FullPageWrites == "on", fmt.Sprintf("full_page_writes=%q (require \"on\")", snap.FullPageWrites))
	add("data_checksums", snap.DataChecksums == "on", fmt.Sprintf("data_checksums=%q (require \"on\")", snap.DataChecksums))
	add("server_version", snap.ServerVersionNum >= storeMinPGVersionNum,
		fmt.Sprintf("server_version_num=%d (%s; require >= %d)", snap.ServerVersionNum, snap.ServerVersion, storeMinPGVersionNum))

	listenOK := true
	for _, tok := range strings.Split(snap.ListenAddresses, ",") {
		addr := strings.TrimSpace(tok)
		if addr == "" {
			continue
		}
		if addr == "*" {
			listenOK = false
			break
		}
		if ip := net.ParseIP(addr); ip != nil && ip.IsUnspecified() {
			listenOK = false
			break
		}
	}
	if snap.ListenAddresses == "" {
		add("listen_addresses", true, "local Unix socket only (listen_addresses='')")
	} else if listenOK {
		add("listen_addresses", true, fmt.Sprintf("explicit bind list %q (no wildcard)", snap.ListenAddresses))
	} else {
		add("listen_addresses", false, fmt.Sprintf("wildcard listen_addresses=%q is forbidden", snap.ListenAddresses))
	}

	if snap.DataDirectory != "" && policy.ExpectedPGData != "" {
		got := evalSymlinksOrClean(snap.DataDirectory)
		want := evalSymlinksOrClean(policy.ExpectedPGData)
		if got != want {
			add("data_directory", false, fmt.Sprintf("server data_directory %q != configured PGDATA %q (foreign instance)", got, want))
		} else {
			add("data_directory", true, got)
		}
	}

	switch {
	case snap.HasStoreIdentity && snap.CanReadStoreIdentity:
		switch {
		case snap.IdentityRowCount != 1 || strings.TrimSpace(snap.IdentityID) == "":
			add("store_identity", false, fmt.Sprintf("qm_core.store_identity invalid (rows=%d, installation_id=%q)", snap.IdentityRowCount, snap.IdentityID))
		case policy.ExpectedInstallationID != "" && snap.IdentityID != policy.ExpectedInstallationID:
			add("store_identity", false, fmt.Sprintf("qm_core.store_identity installation_id=%q != expected %q", snap.IdentityID, policy.ExpectedInstallationID))
		default:
			add("store_identity", true, fmt.Sprintf("qm_core.store_identity verified (installation_id=%s)", snap.IdentityID))
		}
	case policy.RequireIdentityTable:
		if !snap.HasStoreIdentity {
			add("store_identity", false, "qm_core.store_identity table is missing")
		} else {
			add("store_identity", false, fmt.Sprintf("role %q lacks USAGE/SELECT on qm_core.store_identity", snap.CurrentUser))
		}
	default:
		commentID, ok := strings.CutPrefix(strings.TrimSpace(snap.DatabaseComment), storeIdentityCommentPrefix)
		commentID = strings.TrimSpace(commentID)
		switch {
		case !ok || commentID == "":
			add("store_identity", false, "database lacks Quartermaster ownership marker (refusing foreign PostgreSQL instance)")
		case policy.ExpectedInstallationID != "" && commentID != policy.ExpectedInstallationID:
			add("store_identity", false, fmt.Sprintf("database ownership marker %q != expected %q", commentID, policy.ExpectedInstallationID))
		default:
			add("store_identity", true, fmt.Sprintf("database ownership marker verified (installation_id=%s)", commentID))
		}
	}

	return checks
}

// ============================================================================
// quartermaster store backup
// ============================================================================

type storeBackupResult struct {
	OK                 bool      `json:"ok"`
	Archive            string    `json:"archive"`
	SHA256File         string    `json:"sha256_file"`
	SHA256             string    `json:"sha256"`
	ParityManifestFile string    `json:"parity_manifest_file"`
	ParityTables       int       `json:"parity_tables"`
	ParityRows         int64     `json:"parity_rows"`
	ParityTablesSHA256 string    `json:"parity_tables_sha256"`
	SizeBytes          int64     `json:"size_bytes"`
	Database           string    `json:"database"`
	User               string    `json:"user"`
	Compression        string    `json:"compression"`
	Tag                string    `json:"tag,omitempty"`
	Pruned             []string  `json:"pruned,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}

func storeBackupCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store backup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	tagFlag := fs.String("tag", "", "optional backup tag (e.g. pre-migration, pre-pg18)")
	userFlag := fs.String("user", "", "PostgreSQL role for pg_dump (default: qm_backup if present, else local owner)")
	noHealth := fs.Bool("no-health", false, "do not update source-health.json")
	asJSON := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store backup: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store backup takes no positional arguments, got %q", pos)
	}

	res, err := storeBackup(e, pf, strings.TrimSpace(*tagFlag), strings.TrimSpace(*userFlag), !*noHealth)
	if err != nil {
		if *asJSON {
			_ = emitStoreJSON(e.Stdout, map[string]any{"ok": false, "error": err.Error()})
			return &exitError{code: 1}
		}
		return err
	}
	if *asJSON {
		return emitStoreJSON(e.Stdout, res)
	}
	// This also runs from the backup timer, so the journal keeps the
	// archive's path and size; its hash is in the .sha256 beside it and
	// in --json.
	fmt.Fprintf(e.Stdout, "backup complete: %s (%s, %d tables, %d rows)\n",
		res.Archive, plainBytes(res.SizeBytes), res.ParityTables, res.ParityRows)
	if len(res.Pruned) > 0 {
		fmt.Fprintf(e.Stdout, "pruned %d old backup archive(s)\n", len(res.Pruned))
	}
	return nil
}

func storeBackup(e storeOpsEnv, pf storePathFlags, tag, explicitUser string, recordHealth bool) (storeBackupResult, error) {
	e = e.withDefaults()
	now := e.Now().UTC()
	fail := func(err error) (storeBackupResult, error) {
		if recordHealth {
			_ = e.RecordSourceError(SourcePGBackup, err, now, false)
		}
		return storeBackupResult{}, err
	}

	if tag != "" && !storeTagRE.MatchString(tag) {
		return fail(fmt.Errorf("invalid backup tag %q (must match %s)", tag, storeTagRE.String()))
	}

	bins, err := resolveStoreBinaries(e.Ctx, e.Platform, "")
	if err != nil {
		return fail(err)
	}
	paths, err := resolveStorePathsOn(e.Platform, pf, bins.Major)
	if err != nil {
		return fail(err)
	}
	uid := e.Platform.getuid()
	if err := ensureStorePrivateDir(paths.BackupDir, uid); err != nil {
		return fail(fmt.Errorf("prepare backup directory %s: %w", paths.BackupDir, err))
	}

	// Fail closed on durability or foreign-instance violations before touching pg_dump.
	if err := checkStorePrivateDir(paths.SocketDir, uid); err != nil {
		return fail(fmt.Errorf("socket directory check failed: %w", err))
	}
	if _, err := verifyPostmasterPID(paths); err != nil {
		return fail(fmt.Errorf("postmaster.pid check failed: %w", err))
	}
	meta, hasMeta, merr := loadStoreClusterMeta(paths.ClusterMetaPath())
	if merr != nil {
		return fail(fmt.Errorf("cluster metadata check failed: %w", merr))
	}
	expectedID := ""
	if hasMeta {
		expectedID = strings.TrimSpace(meta.InstallationID)
		if expectedID == "" {
			return fail(fmt.Errorf("cluster metadata %s has empty installation_id", paths.ClusterMetaPath()))
		}
	}
	snap, err := queryStoreDurability(e.Ctx, bins.PSQL, paths, explicitUser)
	if err != nil {
		return fail(err)
	}
	policy := storeDurabilityPolicy{
		ExpectedPGData:         paths.PGData,
		ExpectedInstallationID: expectedID,
	}
	for _, c := range evaluateStoreDurability(snap, policy) {
		if !c.OK {
			return fail(fmt.Errorf("backup durability/ownership preflight failed (%s): %s", c.Name, c.Detail))
		}
	}

	dumpUser := explicitUser
	if dumpUser == "" {
		if snap.HasQMBackupRole && snap.QMBackupCanConn {
			dumpUser = "qm_backup"
		} else {
			dumpUser = snap.CurrentUser
		}
	}

	compression := "zstd"
	if !bins.Zstd {
		compression = "gzip"
	}

	ts := now.Format("2006-01-02T15-04-05Z")
	baseName := "quartermaster-" + ts
	if tag != "" {
		baseName += "-" + tag
	}
	finalPath := filepath.Join(paths.BackupDir, baseName+".dump")
	for seq := 1; ; seq++ {
		if _, statErr := os.Lstat(finalPath); os.IsNotExist(statErr) {
			break
		}
		finalPath = filepath.Join(paths.BackupDir, fmt.Sprintf("%s.%02d.dump", baseName, seq))
	}

	var randBuf [6]byte
	if _, err := rand.Read(randBuf[:]); err != nil {
		return fail(fmt.Errorf("generate staging suffix: %w", err))
	}
	tmpPath := filepath.Join(paths.BackupDir, fmt.Sprintf(".%s.%s.tmp", filepath.Base(finalPath), hex.EncodeToString(randBuf[:])))
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	paritySnap, err := postgres.WithExportedBackupSnapshot(e.Ctx, paths.SocketDir, paths.Port, paths.Database, dumpUser, func(snapshotID string) error {
		dumpArgs := []string{
			"-h", paths.SocketDir,
			"-p", strconv.Itoa(paths.Port),
			"-U", dumpUser,
			"--format=custom",
			"--compress=" + compression,
			"--lock-wait-timeout=" + strconv.Itoa(storeBackupLockWaitMS),
			"--snapshot=" + snapshotID,
			"--file=" + tmpPath,
			paths.Database,
		}
		if out, derr := runPGCmd(e.Ctx, nil, bins.PGDump, dumpArgs...); derr != nil {
			return fmt.Errorf("pg_dump failed: %v: %s", derr, strings.TrimSpace(string(out)))
		}
		return nil
	})
	if err != nil {
		return fail(err)
	}

	// fsync archive, enforce 0600, compute SHA-256, then atomically rename.
	f, err := os.OpenFile(tmpPath, os.O_RDWR, 0o600)
	if err != nil {
		return fail(fmt.Errorf("open staging archive: %w", err))
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fail(fmt.Errorf("fsync staging archive: %w", err))
	}
	hasher := sha256.New()
	sizeBytes, err := io.Copy(hasher, f)
	if err != nil {
		_ = f.Close()
		return fail(fmt.Errorf("hash staging archive: %w", err))
	}
	if err := f.Close(); err != nil {
		return fail(err)
	}
	digest := hex.EncodeToString(hasher.Sum(nil))

	// Write and fsync the companion .parity.json and .sha256 manifests BEFORE
	// atomically renaming the staged .dump into place so concurrent
	// restore-verify never observes a published archive without its manifests.
	parityManifest := postgres.NewBackupParityManifest(filepath.Base(finalPath), digest, sizeBytes, paths.Database, paritySnap, now)
	parityPath, err := writeBackupParityManifest(finalPath, parityManifest)
	if err != nil {
		return fail(err)
	}
	cleanupParity := true
	defer func() {
		if cleanupParity {
			_ = os.Remove(parityPath)
		}
	}()

	shaPath := finalPath + ".sha256"
	shaLine := fmt.Sprintf("%s  %s\n", digest, filepath.Base(finalPath))
	if err := writeStorePrivateFile(shaPath, []byte(shaLine)); err != nil {
		return fail(fmt.Errorf("write sha256 manifest: %w", err))
	}
	cleanupSHA := true
	defer func() {
		if cleanupSHA {
			_ = os.Remove(shaPath)
		}
	}()

	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fail(fmt.Errorf("publish backup archive: %w", err))
	}
	cleanupTmp = false
	cleanupParity = false
	cleanupSHA = false
	if d, err := os.Open(paths.BackupDir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}

	pruned, err := pruneStoreBackups(paths.BackupDir, filepath.Base(finalPath))
	if err != nil {
		return fail(fmt.Errorf("prune old backups: %w", err))
	}

	if recordHealth {
		if herr := e.RecordSourceOK(SourcePGBackup, now); herr != nil {
			fmt.Fprintf(e.Stderr, "quartermaster: warning: record %s health: %v\n", SourcePGBackup, herr)
		}
	}
	return storeBackupResult{
		OK:                 true,
		Archive:            finalPath,
		SHA256File:         shaPath,
		SHA256:             digest,
		ParityManifestFile: parityPath,
		ParityTables:       parityManifest.TableCount,
		ParityRows:         parityManifest.TotalRows,
		ParityTablesSHA256: parityManifest.TablesSHA256,
		SizeBytes:          sizeBytes,
		Database:           paths.Database,
		User:               dumpUser,
		Compression:        compression,
		Tag:                tag,
		Pruned:             pruned,
		CreatedAt:          now,
	}, nil
}

type parsedBackupFile struct {
	name      string
	timestamp time.Time
	tag       string
	seq       int
}

func parseBackupFileName(name string) (parsedBackupFile, bool) {
	m := storeBackupFileRE.FindStringSubmatch(name)
	if len(m) < 4 {
		return parsedBackupFile{}, false
	}
	ts, err := time.Parse("2006-01-02T15-04-05Z", m[1])
	if err != nil {
		return parsedBackupFile{}, false
	}
	seq := 0
	if m[3] != "" {
		seq, _ = strconv.Atoi(m[3])
	}
	return parsedBackupFile{
		name:      name,
		timestamp: ts.UTC(),
		tag:       m[2],
		seq:       seq,
	}, true
}

// selectBackupsToPrune implements RFC Section 2.6 retention:
// keep 7 daily + 4 weekly + last 3 pre-migration/pre-* archives (plus keepName
// and any custom non-pre-* operator tags).
func selectBackupsToPrune(names []string, keepName string) []string {
	var regular []parsedBackupFile
	var preMig []parsedBackupFile
	for _, n := range names {
		pf, ok := parseBackupFileName(n)
		if !ok {
			continue
		}
		switch {
		case pf.tag == "":
			regular = append(regular, pf)
		case strings.HasPrefix(pf.tag, "pre-"):
			preMig = append(preMig, pf)
		default:
			// Custom operator tags are never auto-pruned.
		}
	}

	sortNewest := func(list []parsedBackupFile) {
		sort.Slice(list, func(i, j int) bool {
			if !list[i].timestamp.Equal(list[j].timestamp) {
				return list[i].timestamp.After(list[j].timestamp)
			}
			if list[i].seq != list[j].seq {
				return list[i].seq > list[j].seq
			}
			return list[i].name > list[j].name
		})
	}
	sortNewest(regular)
	sortNewest(preMig)

	keep := map[string]bool{}
	if keepName != "" {
		keep[keepName] = true
	}

	seenDays := map[string]bool{}
	seenWeeks := map[string]bool{}
	for _, pf := range regular {
		dayKey := pf.timestamp.Format("2006-01-02")
		if !seenDays[dayKey] && len(seenDays) < storeRetentionDaily {
			seenDays[dayKey] = true
			keep[pf.name] = true
		}
		yr, wk := pf.timestamp.ISOWeek()
		weekKey := fmt.Sprintf("%04d-W%02d", yr, wk)
		if !seenWeeks[weekKey] && len(seenWeeks) < storeRetentionWeekly {
			seenWeeks[weekKey] = true
			keep[pf.name] = true
		}
	}

	for i, pf := range preMig {
		if i < storeRetentionPreMigration {
			keep[pf.name] = true
		}
	}

	var prune []string
	for _, pf := range regular {
		if !keep[pf.name] {
			prune = append(prune, pf.name)
		}
	}
	for _, pf := range preMig {
		if !keep[pf.name] {
			prune = append(prune, pf.name)
		}
	}
	sort.Strings(prune)
	return prune
}

func pruneStoreBackups(backupDir, keepName string) ([]string, error) {
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		names = append(names, e.Name())
	}
	toPrune := selectBackupsToPrune(names, keepName)
	var pruned []string
	for _, name := range toPrune {
		p := filepath.Join(backupDir, name)
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return pruned, err
		}
		pruned = append(pruned, p)
		sha := p + ".sha256"
		if err := os.Remove(sha); err != nil && !os.IsNotExist(err) {
			return pruned, err
		}
		parity := backupParityManifestPath(p)
		if err := os.Remove(parity); err != nil && !os.IsNotExist(err) {
			return pruned, err
		}
	}
	return pruned, nil
}

// ============================================================================
// quartermaster store restore-verify
// ============================================================================

type storeRestoreVerifyResult struct {
	OK                    bool                                 `json:"ok"`
	Archive               string                               `json:"archive"`
	SHA256                string                               `json:"sha256"`
	ParityManifestFile    string                               `json:"parity_manifest_file,omitempty"`
	ParityTablesChecked   int                                  `json:"parity_tables_checked"`
	ParityRowsChecked     int64                                `json:"parity_rows_checked"`
	ParityTablesSHA256    string                               `json:"parity_tables_sha256,omitempty"`
	ParityMismatches      []postgres.BackupParityTableMismatch `json:"parity_mismatches,omitempty"`
	LiveSchemaVersion     *int                                 `json:"live_schema_version,omitempty"`
	RestoredSchemaVersion *int                                 `json:"restored_schema_version,omitempty"`
	ValidatedConstraints  int                                  `json:"validated_constraints"`
	AuthCommitsChecked    int                                  `json:"auth_commits_checked"`
	ViewsChecked          int                                  `json:"views_checked"`
	Checks                []storeCheckResult                   `json:"checks"`
	VerifiedAt            time.Time                            `json:"verified_at"`
}

func storeRestoreVerifyCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store restore-verify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	fileFlag := fs.String("file", "", "specific .dump archive to verify (default: latest in --backup-dir)")
	offlineFlag := fs.Bool("offline", false, "skip live schema_migrations head comparison")
	noHealth := fs.Bool("no-health", false, "do not update source-health.json")
	asJSON := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store restore-verify: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store restore-verify takes no positional arguments, got %q", pos)
	}

	res, err := storeRestoreVerify(e, pf, strings.TrimSpace(*fileFlag), *offlineFlag, !*noHealth)
	if *asJSON {
		if err != nil && len(res.Checks) == 0 {
			_ = emitStoreJSON(e.Stdout, map[string]any{"ok": false, "error": err.Error()})
		} else {
			_ = emitStoreJSON(e.Stdout, res)
		}
		if err != nil || !res.OK {
			return &exitError{code: 1}
		}
		return nil
	}
	failed := writeStoreChecks(e.Stdout, res.Checks)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.Stdout, "the latest backup restores cleanly: %s (%s, %d tables, %d rows)\n",
		res.Archive, storeChecksSummary(res.Checks, failed), res.ParityTablesChecked, res.ParityRowsChecked)
	return nil
}

func findLatestBackupArchive(backupDir string) (string, error) {
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		return "", fmt.Errorf("read backup directory %s: %w", backupDir, err)
	}
	var parsed []parsedBackupFile
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if pf, ok := parseBackupFileName(e.Name()); ok {
			parsed = append(parsed, pf)
		}
	}
	if len(parsed) == 0 {
		return "", fmt.Errorf("no quartermaster-*.dump archives found in %s", backupDir)
	}
	sort.Slice(parsed, func(i, j int) bool {
		if !parsed[i].timestamp.Equal(parsed[j].timestamp) {
			return parsed[i].timestamp.After(parsed[j].timestamp)
		}
		if parsed[i].seq != parsed[j].seq {
			return parsed[i].seq > parsed[j].seq
		}
		return parsed[i].name > parsed[j].name
	})
	return filepath.Join(backupDir, parsed[0].name), nil
}

func verifyArchiveSHA256(archivePath string) (string, error) {
	shaPath := archivePath + ".sha256"
	raw, err := os.ReadFile(shaPath)
	if err != nil {
		return "", fmt.Errorf("read sha256 manifest %s: %w", shaPath, err)
	}
	line := strings.TrimSpace(string(raw))
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return "", fmt.Errorf("malformed sha256 manifest %s", shaPath)
	}
	wantHex := strings.ToLower(fields[0])
	if !storeSHA256HexRE.MatchString(wantHex) {
		return "", fmt.Errorf("invalid sha256 digest %q in %s", fields[0], shaPath)
	}
	wantName := filepath.Base(strings.TrimPrefix(fields[1], "*"))
	if wantName != filepath.Base(archivePath) {
		return "", fmt.Errorf("sha256 manifest %s names %q, want %q", shaPath, wantName, filepath.Base(archivePath))
	}

	f, err := os.Open(archivePath)
	if err != nil {
		return "", fmt.Errorf("open archive %s: %w", archivePath, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash archive %s: %w", archivePath, err)
	}
	gotHex := hex.EncodeToString(h.Sum(nil))
	if gotHex != wantHex {
		return "", fmt.Errorf("sha256 mismatch for %s: got %s, manifest has %s", archivePath, gotHex, wantHex)
	}
	return gotHex, nil
}

func querySchemaMigrationHead(ctx context.Context, psqlBin, socketDir string, port int, database string) (bool, int, error) {
	// Use system catalogs so roles without USAGE on qm_core never crash on to_regclass.
	checkSQL := `SELECT json_build_object('exists', EXISTS (
        SELECT 1
        FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'qm_core'
          AND c.relname = 'schema_migrations'
          AND c.relkind IN ('r', 'p')
    ))::text;`
	out, stderr, err := runPGCmdSplit(ctx, nil, "", psqlBin,
		"-h", socketDir, "-p", strconv.Itoa(port), "-d", database,
		"-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", checkSQL)
	if err != nil {
		return false, 0, fmt.Errorf("check schema_migrations: %v: %s", err, strings.TrimSpace(stderr))
	}
	var existsRes struct {
		Exists bool `json:"exists"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &existsRes); err != nil {
		return false, 0, fmt.Errorf("parse schema_migrations existence %q: %w", strings.TrimSpace(out), err)
	}
	if !existsRes.Exists {
		return false, 0, nil
	}
	verOut, verErrStr, verErr := runPGCmdSplit(ctx, nil, "", psqlBin,
		"-h", socketDir, "-p", strconv.Itoa(port), "-d", database,
		"-X", "-A", "-t", "-v", "ON_ERROR_STOP=1",
		"-c", "SELECT COALESCE(MAX(version), 0) FROM qm_core.schema_migrations;")
	if verErr != nil {
		return false, 0, fmt.Errorf("query schema_migrations head: %v: %s", verErr, strings.TrimSpace(verErrStr))
	}
	v, convErr := strconv.Atoi(strings.TrimSpace(verOut))
	if convErr != nil {
		return false, 0, fmt.Errorf("parse schema_migrations head %q: %w", strings.TrimSpace(verOut), convErr)
	}
	return true, v, nil
}

func storeRestoreVerify(e storeOpsEnv, pf storePathFlags, archiveOverride string, offline bool, recordHealth bool) (storeRestoreVerifyResult, error) {
	e = e.withDefaults()
	now := e.Now().UTC()
	res := storeRestoreVerifyResult{VerifiedAt: now}
	add := func(name string, ok bool, detail string) {
		res.Checks = append(res.Checks, storeCheckResult{Name: name, OK: ok, Detail: detail})
	}
	fail := func(name string, err error) (storeRestoreVerifyResult, error) {
		if name != "" {
			add(name, false, err.Error())
		}
		res.OK = false
		if recordHealth {
			_ = e.RecordSourceError(SourcePGRestoreVerify, err, now, false)
		}
		return res, err
	}

	bins, err := resolveStoreBinaries(e.Ctx, e.Platform, "")
	if err != nil {
		return fail("binaries", err)
	}
	paths, err := resolveStorePathsOn(e.Platform, pf, bins.Major)
	if err != nil {
		return fail("paths", err)
	}

	archivePath := archiveOverride
	if archivePath == "" {
		archivePath, err = findLatestBackupArchive(paths.BackupDir)
		if err != nil {
			return fail("select_archive", err)
		}
	} else if archivePath, err = absStorePath(archivePath); err != nil {
		return fail("select_archive", err)
	}
	res.Archive = archivePath

	digest, err := verifyArchiveSHA256(archivePath)
	if err != nil {
		return fail("sha256", err)
	}
	res.SHA256 = digest
	add("sha256", true, fmt.Sprintf("verified %s", digest))

	parityPath, manifest, perr := readAndVerifyBackupParityManifest(archivePath, digest, paths.Database)
	res.ParityManifestFile = parityPath
	if perr != nil {
		return fail("parity_manifest", perr)
	}
	res.ParityTablesSHA256 = manifest.TablesSHA256
	add("parity_manifest", true, fmt.Sprintf("loaded %s (%d table(s), %d row(s), sha256=%s)",
		filepath.Base(parityPath), manifest.TableCount, manifest.TotalRows, manifest.TablesSHA256))

	// Check live schema_migrations head when online so version drift fails closed.
	var liveChecked bool
	var liveHasMigrations bool
	var liveVersion int
	if !offline {
		if checkStorePrivateDir(paths.SocketDir, e.Platform.getuid()) == nil {
			if _, readyErr := runPGCmd(e.Ctx, nil, bins.PGIsReady,
				"-h", paths.SocketDir, "-p", strconv.Itoa(paths.Port), "-d", paths.Database); readyErr == nil {
				hasM, v, merr := querySchemaMigrationHead(e.Ctx, bins.PSQL, paths.SocketDir, paths.Port, paths.Database)
				if merr != nil {
					return fail("live_schema_migrations", merr)
				}
				liveChecked = true
				liveHasMigrations = hasM
				liveVersion = v
				if hasM {
					vCopy := v
					res.LiveSchemaVersion = &vCopy
				}
			}
		}
	}

	// Spin up an isolated throwaway Postgres instance in mktemp -d (never touches live PGDATA).
	tmpDir, err := mkShortTempDir("qmv", storeDefaultPort)
	if err != nil {
		return fail("throwaway_tempdir", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	tmpData := filepath.Join(tmpDir, "d")
	tmpSock := filepath.Join(tmpDir, "s")
	tmpLog := filepath.Join(tmpDir, "postgres.log")
	if err := os.MkdirAll(tmpData, 0o700); err != nil {
		return fail("throwaway_init", err)
	}
	if err := os.MkdirAll(tmpSock, 0o700); err != nil {
		return fail("throwaway_init", err)
	}

	if out, ierr := runPGCmd(e.Ctx, nil, bins.InitDB,
		"--data-checksums",
		"--encoding=UTF8",
		"--locale=C.UTF-8",
		"--auth-local=peer",
		"--auth-host=reject",
		"--no-instructions",
		"-D", tmpData,
	); ierr != nil {
		return fail("throwaway_initdb", fmt.Errorf("throwaway initdb failed: %v: %s", ierr, strings.TrimSpace(string(out))))
	}

	pgOpts := fmt.Sprintf("-c listen_addresses='' -c unix_socket_directories=%s -c unix_socket_permissions=0700 -c port=%d -c fsync=on -c synchronous_commit=on -c full_page_writes=on -c shared_buffers=32MB -c max_connections=16",
		pgConfQuote(tmpSock), storeDefaultPort)
	if out, serr := runPGCmd(e.Ctx, nil, bins.PGCtl, "-D", tmpData, "-l", tmpLog, "-w", "-t", "30", "-o", pgOpts, "start"); serr != nil {
		logTail, _ := os.ReadFile(tmpLog)
		return fail("throwaway_start", fmt.Errorf("start throwaway postgres: %v: %s\n%s", serr, strings.TrimSpace(string(out)), strings.TrimSpace(string(logTail))))
	}
	pgStopped := false
	defer func() {
		if !pgStopped {
			stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _ = runPGCmd(stopCtx, nil, bins.PGCtl, "-D", tmpData, "-m", "fast", "-w", "-t", "30", "stop")
		}
	}()

	// Pre-create Quartermaster roles and target database in the throwaway cluster so
	// pg_restore --exit-on-error --single-transaction restores ownership and grants cleanly.
	bootstrapSQL := buildThrowawayBootstrapSQL(paths.Database)
	if _, stderr, berr := runPGCmdSplit(e.Ctx, nil, bootstrapSQL, bins.PSQL,
		"-h", tmpSock, "-p", strconv.Itoa(storeDefaultPort), "-d", "postgres",
		"-X", "-v", "ON_ERROR_STOP=1", "-q"); berr != nil {
		return fail("throwaway_bootstrap", fmt.Errorf("bootstrap throwaway roles/db: %v: %s", berr, strings.TrimSpace(stderr)))
	}

	if out, rerr := runPGCmd(e.Ctx, nil, bins.PGRestore,
		"--exit-on-error",
		"--single-transaction",
		"-h", tmpSock,
		"-p", strconv.Itoa(storeDefaultPort),
		"-d", paths.Database,
		archivePath,
	); rerr != nil {
		return fail("pg_restore", fmt.Errorf("pg_restore failed: %v: %s", rerr, strings.TrimSpace(string(out))))
	}
	add("pg_restore", true, "pg_restore --exit-on-error --single-transaction succeeded")

	// 1. Check schema_migrations head matches live head (when schema_migrations exists).
	restoredHasM, restoredVer, merr := querySchemaMigrationHead(e.Ctx, bins.PSQL, tmpSock, storeDefaultPort, paths.Database)
	if merr != nil {
		return fail("schema_migrations", merr)
	}
	if restoredHasM {
		vCopy := restoredVer
		res.RestoredSchemaVersion = &vCopy
		switch {
		case !offline && !liveChecked:
			return fail("schema_migrations", errors.New("live PostgreSQL unavailable for schema_migrations head comparison; pass --offline to verify archive standalone"))
		case liveHasMigrations && restoredVer != liveVersion:
			return fail("schema_migrations", fmt.Errorf("restored schema_migrations head (%d) != live head (%d)", restoredVer, liveVersion))
		case !offline && liveChecked && !liveHasMigrations:
			return fail("schema_migrations", fmt.Errorf("restored archive has qm_core.schema_migrations (head %d) but live database does not", restoredVer))
		case liveHasMigrations:
			add("schema_migrations", true, fmt.Sprintf("restored head %d matches live head %d", restoredVer, liveVersion))
		default:
			add("schema_migrations", true, fmt.Sprintf("restored head %d (offline mode)", restoredVer))
		}
	} else if liveHasMigrations {
		return fail("schema_migrations", fmt.Errorf("live database has qm_core.schema_migrations (head %d) but restored archive does not", liveVersion))
	} else {
		add("schema_migrations", true, "no qm_core.schema_migrations table in archive (pre-migration cluster)")
	}

	// 2. Validate all foreign key and CHECK constraints across user schemas.
	validatedCount, cerr := verifyRestoredConstraints(e.Ctx, bins.PSQL, tmpSock, storeDefaultPort, paths.Database)
	if cerr != nil {
		return fail("constraints", cerr)
	}
	res.ValidatedConstraints = validatedCount
	add("constraints", true, fmt.Sprintf("%d FK/CHECK constraint(s) valid, 0 violations", validatedCount))

	// 3. Verify qm_auth.commits hash chain continuity and match with qm_auth.installations.
	commitsChecked, aerr := verifyRestoredAuthHashChain(e.Ctx, bins.PSQL, tmpSock, storeDefaultPort, paths.Database)
	if aerr != nil {
		return fail("auth_hash_chain", aerr)
	}
	res.AuthCommitsChecked = commitsChecked
	if commitsChecked >= 0 {
		add("auth_hash_chain", true, fmt.Sprintf("%d commit(s) verified gap-free with intact state_root chain", commitsChecked))
	} else {
		res.AuthCommitsChecked = 0
		add("auth_hash_chain", true, "no qm_auth.commits table in archive (pre-migration cluster)")
	}

	// 4. Verify qm_views.* execute cleanly under qm_readonly (and base schemas stay denied).
	viewsChecked, verr := verifyRestoredViewsReadonly(e.Ctx, bins.PSQL, tmpSock, storeDefaultPort, paths.Database)
	if verr != nil {
		return fail("qm_views_readonly", verr)
	}
	res.ViewsChecked = viewsChecked
	if viewsChecked >= 0 {
		add("qm_views_readonly", true, fmt.Sprintf("%d view(s) executed cleanly under qm_readonly", viewsChecked))
	} else {
		res.ViewsChecked = 0
		add("qm_views_readonly", true, "no qm_views schema in archive (pre-migration cluster)")
	}

	// 5. Verify row-level parity of every qm_core and qm_auth table against the
	// backup-time manifest captured from the exact pg_dump snapshot.
	restoredParity, parityDiff, rperr := verifyRestoredRowParity(e.Ctx, tmpSock, storeDefaultPort, paths.Database, manifest)
	if rperr != nil {
		return fail("row_parity", rperr)
	}
	res.ParityTablesChecked = restoredParity.TableCount
	res.ParityRowsChecked = restoredParity.TotalRows
	if !parityDiff.OK {
		res.ParityMismatches = parityDiff.TableMismatches
		return fail("row_parity", fmt.Errorf("row-level parity mismatch against %s: %s", filepath.Base(parityPath), parityDiff.ErrorSummary()))
	}
	add("row_parity", true, fmt.Sprintf("%d table(s), %d row(s) matched backup-time manifest (sha256=%s)",
		restoredParity.TableCount, restoredParity.TotalRows, restoredParity.TablesSHA256))

	// Explicitly verify clean fast shutdown before deferred cleanup removes tmpDir.
	if out, serr := runPGCmd(e.Ctx, nil, bins.PGCtl, "-D", tmpData, "-m", "fast", "-w", "-t", "30", "stop"); serr != nil {
		return fail("throwaway_stop", fmt.Errorf("stop throwaway postgres: %v: %s", serr, strings.TrimSpace(string(out))))
	}
	pgStopped = true
	add("throwaway_stop", true, "throwaway postgres stopped cleanly via fast shutdown")

	res.OK = true
	if recordHealth {
		if herr := e.RecordSourceOK(SourcePGRestoreVerify, now); herr != nil {
			fmt.Fprintf(e.Stderr, "quartermaster: warning: record %s health: %v\n", SourcePGRestoreVerify, herr)
		}
	}
	return res, nil
}

func buildThrowawayBootstrapSQL(database string) string {
	var b strings.Builder
	b.WriteString(`DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_owner') THEN
        CREATE ROLE qm_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    ELSE
        ALTER ROLE qm_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_authority') THEN
        CREATE ROLE qm_authority LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    ELSE
        ALTER ROLE qm_authority LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_app') THEN
        CREATE ROLE qm_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    ELSE
        ALTER ROLE qm_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_worker') THEN
        CREATE ROLE qm_worker LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    ELSE
        ALTER ROLE qm_worker LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_backup') THEN
        CREATE ROLE qm_backup LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT BYPASSRLS;
    ELSE
        ALTER ROLE qm_backup LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT BYPASSRLS;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_readonly') THEN
        CREATE ROLE qm_readonly LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    ELSE
        ALTER ROLE qm_readonly LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT NOBYPASSRLS;
    END IF;
END
$$;
ALTER ROLE qm_readonly SET default_transaction_read_only = on;
ALTER ROLE qm_readonly SET statement_timeout = '5s';
ALTER ROLE qm_readonly SET idle_in_transaction_session_timeout = '10s';
ALTER ROLE qm_readonly SET lock_timeout = '1s';
ALTER ROLE qm_readonly SET work_mem = '8MB';
ALTER ROLE qm_readonly SET temp_file_limit = '64MB';
ALTER ROLE qm_readonly SET search_path = qm_views, pg_catalog;
ALTER ROLE qm_backup SET default_transaction_read_only = on;
`)
	dbIdent := pgSQLIdent(database)
	fmt.Fprintf(&b, "CREATE DATABASE %s ENCODING 'UTF8';\n", dbIdent)
	fmt.Fprintf(&b, "REVOKE ALL ON DATABASE %s FROM PUBLIC;\n", dbIdent)
	fmt.Fprintf(&b, "GRANT CONNECT, TEMP ON DATABASE %s TO qm_authority, qm_app, qm_worker;\n", dbIdent)
	fmt.Fprintf(&b, "GRANT CONNECT ON DATABASE %s TO qm_backup, qm_readonly;\n", dbIdent)
	return b.String()
}

func verifyRestoredConstraints(ctx context.Context, psqlBin, socketDir string, port int, database string) (int, error) {
	// Refuse any NOT VALID FK or CHECK constraint, and verify all FK/CHECK rows hold.
	sql := `
DO $$
DECLARE
    rec RECORD;
BEGIN
    FOR rec IN
        SELECT n.nspname, cl.relname, c.conname, c.convalidated
        FROM pg_constraint c
        JOIN pg_class cl ON cl.oid = c.conrelid
        JOIN pg_namespace n ON n.oid = cl.relnamespace
        WHERE c.contype IN ('c', 'f')
          AND n.nspname NOT IN ('pg_catalog', 'information_schema')
          AND n.nspname NOT LIKE 'pg_toast%'
        ORDER BY n.nspname, cl.relname, c.conname
    LOOP
        IF NOT rec.convalidated THEN
            EXECUTE format('ALTER TABLE %I.%I VALIDATE CONSTRAINT %I', rec.nspname, rec.relname, rec.conname);
        END IF;
    END LOOP;
END
$$;
SELECT json_build_object(
    'total', count(*),
    'unvalidated', count(*) FILTER (WHERE NOT c.convalidated)
)::text
FROM pg_constraint c
JOIN pg_class cl ON cl.oid = c.conrelid
JOIN pg_namespace n ON n.oid = cl.relnamespace
WHERE c.contype IN ('c', 'f')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname NOT LIKE 'pg_toast%';`

	out, stderr, err := runPGCmdSplit(ctx, nil, sql, psqlBin,
		"-h", socketDir, "-p", strconv.Itoa(port), "-d", database,
		"-X", "-A", "-t", "-v", "ON_ERROR_STOP=1")
	if err != nil {
		return 0, fmt.Errorf("constraint validation failed: %v: %s", err, strings.TrimSpace(stderr))
	}
	lines := nonEmptyLines(out)
	if len(lines) == 0 {
		return 0, errors.New("constraint validation returned no output")
	}
	var stats struct {
		Total       int `json:"total"`
		Unvalidated int `json:"unvalidated"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &stats); err != nil {
		return 0, fmt.Errorf("parse constraint validation stats: %w", err)
	}
	if stats.Unvalidated > 0 {
		return stats.Total, fmt.Errorf("%d unvalidated FK/CHECK constraint(s)", stats.Unvalidated)
	}
	return stats.Total, nil
}

// verifyRestoredAuthHashChain verifies RFC Section 2.6: qm_auth.commits hash chain
// (prev_state_root -> new_state_root) is gap-free and matches qm_auth.installations.commit_pos.
// Returns -1 if qm_auth tables are not yet present in the archive.
func verifyRestoredAuthHashChain(ctx context.Context, psqlBin, socketDir string, port int, database string) (int, error) {
	checkSQL := `SELECT json_build_object('exists',
        EXISTS (
            SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
            WHERE n.nspname = 'qm_auth' AND c.relname = 'commits' AND c.relkind IN ('r', 'p')
        ) AND EXISTS (
            SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
            WHERE n.nspname = 'qm_auth' AND c.relname = 'installations' AND c.relkind IN ('r', 'p')
        )
    )::text;`
	out, stderr, err := runPGCmdSplit(ctx, nil, "", psqlBin,
		"-h", socketDir, "-p", strconv.Itoa(port), "-d", database,
		"-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", checkSQL)
	if err != nil {
		return 0, fmt.Errorf("check qm_auth tables: %v: %s", err, strings.TrimSpace(stderr))
	}
	var existsRes struct {
		Exists bool `json:"exists"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &existsRes); err != nil {
		return 0, fmt.Errorf("parse qm_auth existence %q: %w", strings.TrimSpace(out), err)
	}
	if !existsRes.Exists {
		return -1, nil
	}

	verifySQL := `
WITH ordered AS (
    SELECT installation_id,
           commit_pos,
           prev_state_root,
           new_state_root,
           LAG(commit_pos) OVER (PARTITION BY installation_id ORDER BY commit_pos) AS prev_pos,
           LAG(new_state_root) OVER (PARTITION BY installation_id ORDER BY commit_pos) AS expected_prev_root
    FROM qm_auth.commits
),
chain_violations AS (
    SELECT installation_id || ':' || commit_pos::text || ':' ||
           CASE
               WHEN prev_pos IS NOT NULL AND commit_pos <> prev_pos + 1 THEN 'commit_pos_gap'
               WHEN prev_pos IS NOT NULL AND prev_state_root <> expected_prev_root THEN 'prev_state_root_mismatch'
               WHEN new_state_root = '' THEN 'empty_new_state_root'
           END AS msg
    FROM ordered
    WHERE (prev_pos IS NOT NULL AND commit_pos <> prev_pos + 1)
       OR (prev_pos IS NOT NULL AND prev_state_root <> expected_prev_root)
       OR new_state_root = ''
),
inst_summary AS (
    SELECT i.installation_id,
           i.commit_pos AS inst_commit_pos,
           i.state_root AS inst_state_root,
           count(c.commit_pos) AS commit_count,
           MIN(c.commit_pos) AS min_pos,
           MAX(c.commit_pos) AS max_pos,
           (SELECT c2.new_state_root
            FROM qm_auth.commits c2
            WHERE c2.installation_id = i.installation_id
              AND c2.commit_pos = i.commit_pos) AS head_root
    FROM qm_auth.installations i
    LEFT JOIN qm_auth.commits c ON c.installation_id = i.installation_id
    GROUP BY i.installation_id, i.commit_pos, i.state_root
),
inst_violations AS (
    SELECT installation_id || ':' ||
           CASE
               WHEN inst_commit_pos > 0 AND commit_count = 0 THEN 'missing_commits_for_nonzero_commit_pos'
               WHEN inst_commit_pos > 0 AND min_pos NOT IN (0, 1) THEN 'non_genesis_start_pos_' || min_pos::text
               WHEN inst_commit_pos > 0 AND max_pos <> inst_commit_pos THEN 'max_commit_pos_mismatch_' || max_pos::text || '_vs_' || inst_commit_pos::text
               WHEN inst_commit_pos = 0 AND COALESCE(max_pos, 0) > 0 THEN 'unexpected_commits_for_zero_commit_pos'
               WHEN inst_commit_pos > 0 AND inst_state_root <> '' AND COALESCE(head_root, '') <> inst_state_root THEN 'head_state_root_mismatch'
           END AS msg
    FROM inst_summary
    WHERE (inst_commit_pos > 0 AND commit_count = 0)
       OR (inst_commit_pos > 0 AND min_pos NOT IN (0, 1))
       OR (inst_commit_pos > 0 AND max_pos <> inst_commit_pos)
       OR (inst_commit_pos = 0 AND COALESCE(max_pos, 0) > 0)
       OR (inst_commit_pos > 0 AND inst_state_root <> '' AND COALESCE(head_root, '') <> inst_state_root)
),
all_violations AS (
    SELECT msg FROM chain_violations
    UNION ALL
    SELECT msg FROM inst_violations
)
SELECT json_build_object(
    'commits', (SELECT count(*) FROM qm_auth.commits),
    'violations', COALESCE((SELECT json_agg(msg ORDER BY msg) FROM all_violations), '[]'::json)
)::text;`

	vOut, vErrStr, vErr := runPGCmdSplit(ctx, nil, verifySQL, psqlBin,
		"-h", socketDir, "-p", strconv.Itoa(port), "-d", database,
		"-X", "-A", "-t", "-v", "ON_ERROR_STOP=1")
	if vErr != nil {
		return 0, fmt.Errorf("verify qm_auth.commits hash chain: %v: %s", vErr, strings.TrimSpace(vErrStr))
	}
	lines := nonEmptyLines(vOut)
	if len(lines) == 0 {
		return 0, errors.New("verify qm_auth.commits returned no output")
	}
	var res struct {
		Commits    int      `json:"commits"`
		Violations []string `json:"violations"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &res); err != nil {
		return 0, fmt.Errorf("parse qm_auth.commits verification result: %w", err)
	}
	if len(res.Violations) > 0 {
		return res.Commits, fmt.Errorf("qm_auth.commits hash chain violations: %s", strings.Join(res.Violations, ", "))
	}
	return res.Commits, nil
}

// verifyRestoredViewsReadonly executes every view in qm_views under qm_readonly
// inside a READ ONLY transaction and confirms qm_readonly has no USAGE on raw
// qm_core or qm_auth schemas. Returns -1 if qm_views does not exist.
func verifyRestoredViewsReadonly(ctx context.Context, psqlBin, socketDir string, port int, database string) (int, error) {
	checkSQL := `SELECT json_build_object('exists', EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_views'))::text;`
	out, stderr, err := runPGCmdSplit(ctx, nil, "", psqlBin,
		"-h", socketDir, "-p", strconv.Itoa(port), "-d", database,
		"-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", checkSQL)
	if err != nil {
		return 0, fmt.Errorf("check qm_views schema: %v: %s", err, strings.TrimSpace(stderr))
	}
	var existsRes struct {
		Exists bool `json:"exists"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &existsRes); err != nil {
		return 0, fmt.Errorf("parse qm_views existence %q: %w", strings.TrimSpace(out), err)
	}
	if !existsRes.Exists {
		return -1, nil
	}

	// Ensure qm_readonly never holds USAGE on raw base schemas.
	privSQL := `
SELECT json_build_object(
    'qm_core_usage', CASE WHEN EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_core')
                          THEN has_schema_privilege('qm_readonly', 'qm_core', 'USAGE') ELSE false END,
    'qm_auth_usage', CASE WHEN EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_auth')
                          THEN has_schema_privilege('qm_readonly', 'qm_auth', 'USAGE') ELSE false END
)::text;`
	pOut, pErrStr, pErr := runPGCmdSplit(ctx, nil, "", psqlBin,
		"-h", socketDir, "-p", strconv.Itoa(port), "-d", database,
		"-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", privSQL)
	if pErr != nil {
		return 0, fmt.Errorf("check qm_readonly schema privileges: %v: %s", pErr, strings.TrimSpace(pErrStr))
	}
	var privs struct {
		QMCoreUsage bool `json:"qm_core_usage"`
		QMAuthUsage bool `json:"qm_auth_usage"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(pOut)), &privs); err != nil {
		return 0, fmt.Errorf("parse qm_readonly privilege check: %w", err)
	}
	if privs.QMCoreUsage || privs.QMAuthUsage {
		return 0, fmt.Errorf("qm_readonly privilege violation: qm_core_usage=%v qm_auth_usage=%v", privs.QMCoreUsage, privs.QMAuthUsage)
	}

	listSQL := `SELECT viewname FROM pg_views WHERE schemaname = 'qm_views' ORDER BY viewname;`
	vOut, vErrStr, vErr := runPGCmdSplit(ctx, nil, "", psqlBin,
		"-h", socketDir, "-p", strconv.Itoa(port), "-d", database,
		"-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", listSQL)
	if vErr != nil {
		return 0, fmt.Errorf("list qm_views: %v: %s", vErr, strings.TrimSpace(vErrStr))
	}
	views := nonEmptyLines(vOut)
	if len(views) == 0 {
		return 0, nil
	}

	var probe strings.Builder
	probe.WriteString("BEGIN READ ONLY;\n")
	probe.WriteString("SET LOCAL ROLE qm_readonly;\n")
	for _, v := range views {
		fmt.Fprintf(&probe, "SELECT count(*) FROM (SELECT * FROM qm_views.%s LIMIT 1) _q;\n", pgSQLIdent(v))
	}
	probe.WriteString("COMMIT;\n")

	if _, stderr, err := runPGCmdSplit(ctx, nil, probe.String(), psqlBin,
		"-h", socketDir, "-p", strconv.Itoa(port), "-d", database,
		"-X", "-q", "-v", "ON_ERROR_STOP=1"); err != nil {
		return 0, fmt.Errorf("execute qm_views under qm_readonly: %v: %s", err, strings.TrimSpace(stderr))
	}
	return len(views), nil
}

func nonEmptyLines(s string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// ============================================================================
// quartermaster store install / uninstall
// ============================================================================

type storeLaunchdPlistData struct {
	Label       string
	Binary      string
	PostgresBin string
	DataDir     string
	PGData      string
	ConfigDir   string
	BackupDir   string
	SocketDir   string
	Database    string
	Port        string
	ConfigEnv   string
	StateEnv    string
	Path        string
	LogPath     string
}

func renderStoreLaunchAgentPlist(name string, data storeLaunchdPlistData) ([]byte, error) {
	raw, err := launchdTemplates.ReadFile("launchd/" + name)
	if err != nil {
		return nil, err
	}
	tmpl, err := template.New(name).Funcs(template.FuncMap{"xml": xmlEscape}).Parse(string(raw))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func storeSearchPathOn(p platformEnv, postgresBin string) []string {
	p = p.withDefaults()
	var dirs []string
	if postgresBin != "" {
		dirs = append(dirs, filepath.Dir(postgresBin))
	}
	for _, tool := range []string{"postgres", "initdb", "pg_ctl", "pg_dump", "pg_restore", "psql", "pg_isready"} {
		if bin, err := findPGBin(p, tool, filepath.Dir(postgresBin)); err == nil {
			dirs = append(dirs, filepath.Dir(bin))
		}
	}
	defaults := []string{"/usr/local/bin", "/usr/bin", "/bin"}
	if p.goos == "darwin" {
		defaults = []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin"}
	}
	return dedupe(append(dirs, defaults...))
}

func systemdEscapeLiteral(s string) string {
	return systemdQuote(strings.ReplaceAll(s, "%", "%%"))
}

func storePostgresDropIn(postgresBin string, paths storePaths, explicitSocketDir string, searchPath []string) string {
	socketArg := "unix_socket_directories=%t/qm-pg"
	if strings.TrimSpace(explicitSocketDir) != "" {
		socketArg = systemdEscapeLiteral("unix_socket_directories=" + paths.SocketDir)
	}
	var s strings.Builder
	s.WriteString("# Written by `quartermaster store install`; run it again to refresh.\n")
	s.WriteString("[Service]\n")
	fmt.Fprintf(&s, "Environment=%s\n", systemdEscapeLiteral("PGDATA="+paths.PGData))
	fmt.Fprintf(&s, "Environment=%s\n", systemdEscapeLiteral("PATH="+strings.Join(searchPath, ":")))
	s.WriteString("ExecStart=\n")
	fmt.Fprintf(&s, "ExecStart=%s -D %s -c %s -c %s -c %s -c %s -c %s\n",
		systemdEscapeLiteral(postgresBin),
		systemdEscapeLiteral(paths.PGData),
		systemdEscapeLiteral("config_file="+paths.PostgreSQLConf()),
		systemdEscapeLiteral("hba_file="+paths.PGHBAConf()),
		systemdEscapeLiteral("ident_file="+paths.PGIdentConf()),
		socketArg,
		systemdEscapeLiteral("port="+strconv.Itoa(paths.Port)),
	)
	return s.String()
}

func storeHelperDropIn(p platformEnv, qmBin, subcmd string, paths storePaths, explicitSocketDir string, searchPath []string) string {
	socketArg := "%t/qm-pg"
	if strings.TrimSpace(explicitSocketDir) != "" {
		socketArg = systemdEscapeLiteral(paths.SocketDir)
	}
	var s strings.Builder
	s.WriteString("# Written by `quartermaster store install`; run it again to refresh.\n")
	s.WriteString("[Service]\n")
	fmt.Fprintf(&s, "Environment=%s\n", systemdEscapeLiteral("PATH="+strings.Join(searchPath, ":")))
	if cfgEnv := strings.TrimSpace(p.getenv("QUARTERMASTER_CONFIG_DIR")); cfgEnv != "" {
		fmt.Fprintf(&s, "Environment=%s\n", systemdEscapeLiteral("QUARTERMASTER_CONFIG_DIR="+cfgEnv))
	}
	if stateEnv := strings.TrimSpace(p.getenv("QUARTERMASTER_STATE_DIR")); stateEnv != "" {
		fmt.Fprintf(&s, "Environment=%s\n", systemdEscapeLiteral("QUARTERMASTER_STATE_DIR="+stateEnv))
	}
	s.WriteString("ExecStart=\n")
	fmt.Fprintf(&s, "ExecStart=%s store %s --data-dir %s --pgdata %s --config-dir %s --backup-dir %s --socket-dir %s --database %s --port %d\n",
		systemdEscapeLiteral(qmBin),
		subcmd,
		systemdEscapeLiteral(paths.DataDir),
		systemdEscapeLiteral(paths.PGData),
		systemdEscapeLiteral(paths.ConfigDir),
		systemdEscapeLiteral(paths.BackupDir),
		socketArg,
		systemdEscapeLiteral(paths.Database),
		paths.Port,
	)
	return s.String()
}

func storeInstallCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	noStart := fs.Bool("no-start", false, "write unit/plist files without starting or enabling services")
	asJSON := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store install: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store install takes no positional arguments, got %q", pos)
	}

	lines, err := storeInstallOn(e, pf, e.Platform.userServiceDir(), *noStart)
	if err != nil {
		if *asJSON {
			_ = emitStoreJSON(e.Stdout, map[string]any{"ok": false, "actions": lines, "error": err.Error()})
			return &exitError{code: 1}
		}
		return err
	}
	if *asJSON {
		return emitStoreJSON(e.Stdout, map[string]any{"ok": true, "actions": lines})
	}
	for _, line := range lines {
		fmt.Fprintln(e.Stdout, line)
	}
	return nil
}

func storeInstallOn(e storeOpsEnv, pf storePathFlags, dir string, noStart bool) ([]string, error) {
	e = e.withDefaults()
	p := e.Platform
	bins, err := resolveStoreBinaries(e.Ctx, p, "")
	if err != nil {
		return nil, err
	}
	paths, err := resolveStorePathsOn(p, pf, bins.Major)
	if err != nil {
		return nil, err
	}
	qmBin, err := installedBinaryOn(p)
	if err != nil {
		return nil, err
	}
	searchPath := storeSearchPathOn(p, bins.Postgres)

	switch p.goos {
	case "linux":
		var lines []string
		units := []string{
			storePostgresService,
			storeBackupService,
			storeBackupTimer,
			storeRestoreVerifyService,
			storeRestoreVerifyTimer,
			storeBackupMaintainService,
			storeBackupMaintainTimer,
			storeBackupDrillService,
			storeBackupDrillTimer,
		}
		for _, name := range units {
			b, rerr := storeUnits.ReadFile("systemd/" + name)
			if rerr != nil {
				return lines, rerr
			}
			dst := filepath.Join(dir, name)
			if werr := writeAtomic(dst, b); werr != nil {
				return lines, werr
			}
			lines = append(lines, "wrote "+dst)
		}

		pgDropIn := filepath.Join(dir, storePostgresService+".d", toolName+".conf")
		if err := writeAtomic(pgDropIn, []byte(storePostgresDropIn(bins.Postgres, paths, pf.socketDir, searchPath))); err != nil {
			return lines, err
		}
		lines = append(lines, "wrote "+pgDropIn)

		for _, helper := range []struct {
			svc    string
			subcmd string
		}{
			{storeBackupService, "backup"},
			{storeRestoreVerifyService, "restore-verify"},
			{storeBackupMaintainService, "backup-maintain"},
			{storeBackupDrillService, "backup-drill"},
		} {
			dropIn := filepath.Join(dir, helper.svc+".d", toolName+".conf")
			body := storeHelperDropIn(p, qmBin, helper.subcmd, paths, pf.socketDir, searchPath)
			if err := writeAtomic(dropIn, []byte(body)); err != nil {
				return lines, err
			}
			lines = append(lines, "wrote "+dropIn)
		}

		ctlArgs := [][]string{{"daemon-reload"}}
		if !noStart {
			ctlArgs = append(ctlArgs,
				[]string{"enable", "--now", storePostgresService},
				[]string{"enable", "--now", storeBackupTimer},
				[]string{"enable", "--now", storeRestoreVerifyTimer},
				[]string{"enable", "--now", storeBackupMaintainTimer},
				[]string{"enable", "--now", storeBackupDrillTimer},
			)
		}
		for _, a := range ctlArgs {
			if err := e.ServiceCtl(a...); err != nil {
				return lines, err
			}
			lines = append(lines, "systemctl --user "+strings.Join(a, " "))
		}
		lines = append(lines, storeInstallTailnetNote(paths, p.goos))
		return lines, nil

	case "darwin":
		home, herr := p.homeDir()
		if herr != nil || home == "" {
			return nil, fmt.Errorf("resolve home directory: %v", herr)
		}
		logDir := filepath.Join(home, "Library", "Logs")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			return nil, err
		}
		specs := []struct {
			tmpl    string
			label   string
			logName string
		}{
			{launchdPostgresTmpl, launchdPostgresLabel, "quartermaster-postgres.log"},
			{launchdPostgresBackupTmpl, launchdPostgresBackupLabel, "quartermaster-pg-backup.log"},
			{launchdPostgresRestoreVerifyTmpl, launchdPostgresRestoreVerifyLabel, "quartermaster-pg-restore-verify.log"},
			{launchdPostgresBackupMaintainTmpl, launchdPostgresBackupMaintainLabel, "quartermaster-pg-backup-maintain.log"},
			{launchdPostgresBackupDrillTmpl, launchdPostgresBackupDrillLabel, "quartermaster-pg-backup-drill.log"},
		}
		var lines []string
		uid := p.getuid()
		domain := fmt.Sprintf("gui/%d", uid)
		for _, spec := range specs {
			content, rerr := renderStoreLaunchAgentPlist(spec.tmpl, storeLaunchdPlistData{
				Label:       spec.label,
				Binary:      qmBin,
				PostgresBin: bins.Postgres,
				DataDir:     paths.DataDir,
				PGData:      paths.PGData,
				ConfigDir:   paths.ConfigDir,
				BackupDir:   paths.BackupDir,
				SocketDir:   paths.SocketDir,
				Database:    paths.Database,
				Port:        strconv.Itoa(paths.Port),
				ConfigEnv:   strings.TrimSpace(p.getenv("QUARTERMASTER_CONFIG_DIR")),
				StateEnv:    strings.TrimSpace(p.getenv("QUARTERMASTER_STATE_DIR")),
				Path:        strings.Join(searchPath, ":"),
				LogPath:     filepath.Join(logDir, spec.logName),
			})
			if rerr != nil {
				return lines, rerr
			}
			plistPath := filepath.Join(dir, spec.label+".plist")
			if werr := writeAtomic(plistPath, content); werr != nil {
				return lines, werr
			}
			lines = append(lines, "wrote "+plistPath)
			if !noStart {
				target := fmt.Sprintf("gui/%d/%s", uid, spec.label)
				if err := e.ServiceCtl("bootout", target); err == nil {
					lines = append(lines, "launchctl bootout "+target)
				}
				if err := e.ServiceCtl("bootstrap", domain, plistPath); err != nil {
					return lines, err
				}
				lines = append(lines, "launchctl bootstrap "+domain+" "+plistPath)
			}
		}
		lines = append(lines, storeInstallTailnetNote(paths, p.goos))
		return lines, nil

	default:
		return nil, fmt.Errorf("store install: unsupported OS %q (supported: linux, darwin)", p.goos)
	}
}

// storeInstallTailnetNote reminds operators that when remote worker hosts are
// enabled (store tls enable), PostgreSQL binds literal Tailnet addresses at
// startup and exits if tailscaled is not up yet.
func storeInstallTailnetNote(paths storePaths, goos string) string {
	remedy := "start tailscaled before the user session"
	if goos == "linux" {
		remedy += " (or allow non-local binds with net.ipv4.ip_nonlocal_bind=1; net.ipv6.ip_nonlocal_bind=1 for IPv6)"
	}
	if st, _, err := loadStoreTLSState(paths); err == nil && st.Remote != nil {
		return fmt.Sprintf("note: remote worker hosts are enabled (%s); PostgreSQL exits at startup if tailscaled is not up yet — %s, or run `quartermaster store tls disable` for local-only",
			strings.Join(st.Remote.Listen, ", "), remedy)
	}
	return fmt.Sprintf("note: if remote worker hosts are enabled (`quartermaster store tls enable`), PostgreSQL binds Tailnet addresses at startup and exits if tailscaled is not up yet — %s, or run `quartermaster store tls disable` for local-only",
		remedy)
}

func storeUninstallCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store uninstall", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store uninstall: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store uninstall takes no positional arguments, got %q", pos)
	}

	lines, err := storeUninstallOn(e, e.Platform.userServiceDir())
	if err != nil {
		if *asJSON {
			_ = emitStoreJSON(e.Stdout, map[string]any{"ok": false, "actions": lines, "error": err.Error()})
			return &exitError{code: 1}
		}
		return err
	}
	if *asJSON {
		return emitStoreJSON(e.Stdout, map[string]any{"ok": true, "actions": lines})
	}
	for _, line := range lines {
		fmt.Fprintln(e.Stdout, line)
	}
	return nil
}

func storeUninstallOn(e storeOpsEnv, dir string) ([]string, error) {
	e = e.withDefaults()
	p := e.Platform
	switch p.goos {
	case "linux":
		var lines []string
		for _, unit := range []string{storeBackupDrillTimer, storeBackupMaintainTimer, storeRestoreVerifyTimer, storeBackupTimer, storePostgresService} {
			if err := e.ServiceCtl("disable", "--now", unit); err == nil {
				lines = append(lines, "systemctl --user disable --now "+unit)
			}
		}
		files := []string{
			filepath.Join(dir, storePostgresService+".d", toolName+".conf"),
			filepath.Join(dir, storeBackupService+".d", toolName+".conf"),
			filepath.Join(dir, storeRestoreVerifyService+".d", toolName+".conf"),
			filepath.Join(dir, storeBackupMaintainService+".d", toolName+".conf"),
			filepath.Join(dir, storeBackupDrillService+".d", toolName+".conf"),
			filepath.Join(dir, storePostgresService),
			filepath.Join(dir, storeBackupService),
			filepath.Join(dir, storeBackupTimer),
			filepath.Join(dir, storeRestoreVerifyService),
			filepath.Join(dir, storeRestoreVerifyTimer),
			filepath.Join(dir, storeBackupMaintainService),
			filepath.Join(dir, storeBackupMaintainTimer),
			filepath.Join(dir, storeBackupDrillService),
			filepath.Join(dir, storeBackupDrillTimer),
		}
		for _, f := range files {
			if err := os.Remove(f); err == nil {
				lines = append(lines, "removed "+f)
			} else if !os.IsNotExist(err) {
				return lines, err
			}
		}
		for _, d := range []string{
			filepath.Join(dir, storePostgresService+".d"),
			filepath.Join(dir, storeBackupService+".d"),
			filepath.Join(dir, storeRestoreVerifyService+".d"),
			filepath.Join(dir, storeBackupMaintainService+".d"),
			filepath.Join(dir, storeBackupDrillService+".d"),
		} {
			_ = os.Remove(d)
		}
		if err := e.ServiceCtl("daemon-reload"); err != nil {
			return lines, err
		}
		lines = append(lines, "systemctl --user daemon-reload")
		return lines, nil

	case "darwin":
		var lines []string
		for _, label := range []string{launchdPostgresBackupDrillLabel, launchdPostgresBackupMaintainLabel, launchdPostgresRestoreVerifyLabel, launchdPostgresBackupLabel, launchdPostgresLabel} {
			subLines, err := p.uninstallLaunchAgent(label, dir, e.ServiceCtl)
			lines = append(lines, subLines...)
			if err != nil {
				return lines, err
			}
		}
		return lines, nil

	default:
		return nil, fmt.Errorf("store uninstall: unsupported OS %q (supported: linux, darwin)", p.goos)
	}
}

// ============================================================================
// quartermaster store serve (foreground supervisor translating SIGTERM -> SIGINT)
// ============================================================================

func storeServeCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	pgBinFlag := fs.String("postgres-bin", "", "explicit path to postgres server binary")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store serve: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store serve takes no positional arguments, got %q", pos)
	}
	return storeServe(e, pf, strings.TrimSpace(*pgBinFlag))
}

// storeServe prepares the 0700 Unix socket directory, verifies PGDATA and config
// permissions, runs the dedicated postgres binary in the foreground, and
// translates SIGTERM or SIGINT into SIGINT (PostgreSQL Fast Shutdown) so
// launchd or process supervisors never trigger a hanging Smart Shutdown.
func storeServe(e storeOpsEnv, pf storePathFlags, postgresOverride string) error {
	e = e.withDefaults()
	bins, err := resolveStoreBinaries(e.Ctx, e.Platform, postgresOverride)
	if err != nil {
		return err
	}
	paths, err := resolveStorePathsOn(e.Platform, pf, bins.Major)
	if err != nil {
		return err
	}
	uid := e.Platform.getuid()
	if err := checkStorePrivateDir(paths.PGData, uid); err != nil {
		return fmt.Errorf("PGDATA check failed: %w", err)
	}
	for _, cfgFile := range []string{paths.PostgreSQLConf(), paths.PGHBAConf(), paths.PGIdentConf()} {
		if err := checkStorePrivateFile(cfgFile, uid); err != nil {
			return fmt.Errorf("config file check failed: %w", err)
		}
	}
	if err := ensureStorePrivateDir(paths.SocketDir, uid); err != nil {
		return fmt.Errorf("prepare socket dir %s: %w", paths.SocketDir, err)
	}

	if err := e.Ctx.Err(); err != nil {
		return err
	}

	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	cmd := exec.Command(bins.Postgres,
		"-D", paths.PGData,
		"-c", "config_file="+paths.PostgreSQLConf(),
		"-c", "hba_file="+paths.PGHBAConf(),
		"-c", "ident_file="+paths.PGIdentConf(),
		"-c", "unix_socket_directories="+paths.SocketDir,
		"-c", "port="+strconv.Itoa(paths.Port),
	)
	cmd.Env = scrubPGEnv(os.Environ(), "PGDATA="+paths.PGData)
	cmd.Stdout = e.Stdout
	cmd.Stderr = e.Stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start postgres: %w", err)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	for {
		select {
		case err := <-waitCh:
			return err
		case <-e.Ctx.Done():
			_ = cmd.Process.Signal(syscall.SIGINT)
			return <-waitCh
		case sig := <-sigCh:
			if sig == syscall.SIGHUP {
				_ = cmd.Process.Signal(syscall.SIGHUP)
				continue
			}
			// Translate SIGTERM and SIGINT both into SIGINT (PostgreSQL Fast Shutdown).
			_ = cmd.Process.Signal(syscall.SIGINT)
		}
	}
}
