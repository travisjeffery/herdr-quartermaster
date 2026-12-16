package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// storePGTestEnv points the production runtime at an isolated, migrated
// ephemeral store fixture with a config that selects the Postgres store.
type storePGTestEnv struct {
	fx  *ephemeralPGFixture
	cfg Config
}

func newStorePGTestEnv(t *testing.T) *storePGTestEnv {
	t.Helper()
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)
	fx := newEphemeralStoreFixture(t)
	initRes, err := storeInit(storeOpsEnv{Stdout: io.Discard, Stderr: io.Discard}, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	adminDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              fx.paths.SocketDir,
		Port:                   fx.paths.Port,
		Database:               fx.paths.Database,
		ExpectedInstallationID: initRes.InstallationID,
		ExpectedPGData:         fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	if _, err := adminDB.Migrate(ctx); err != nil {
		adminDB.Close()
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-store-fixture"); err != nil {
		adminDB.Close()
		t.Fatalf("EnsureIdentity: %v", err)
	}
	adminDB.Close()

	cfgDir := filepath.Join(fx.root, "qcfg")
	repoDir := filepath.Join(fx.root, "repo")
	for _, d := range []string{cfgDir, repoDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", fx.stateDir)
	t.Setenv(storeBackendEnv, "")
	body := fmt.Sprintf(`repo = %q
operator = "alice"

[repos]
app = %q

[repo_prefixes]
app = "wt"

[store]
backend = "postgres"
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
`, repoDir, repoDir, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir, fx.flags.backupDir,
		fx.flags.socketDir, fx.flags.database, fx.flags.port)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if !cfg.isPostgresStore(os.Getenv) {
		t.Fatal("fixture config did not select the postgres store")
	}
	return &storePGTestEnv{fx: fx, cfg: cfg}
}

func (e *storePGTestEnv) create(t *testing.T, title string) string {
	t.Helper()
	b, err := Beads{}.Create(BeadCreateOpts{Title: title, Type: "task", Labels: []string{"repo:app"}})
	if err != nil {
		t.Fatalf("Create %q: %v", title, err)
	}
	return b.ID
}

// restart simulates a new process: every pooled runtime is dropped.
func (e *storePGTestEnv) restart() { closeRuntimeStores() }

func (e *storePGTestEnv) sql(t *testing.T, q string) string {
	t.Helper()
	return strings.TrimSpace(e.fx.execSQL(t, "\\set QUIET on\n\\pset format unaligned\n\\pset tuples_only on\n"+q))
}
