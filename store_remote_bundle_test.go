package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func setRemoteStoreBundlePolicyForTest(t *testing.T, policy storeTLSNetPolicy, resolve storeTLSResolver) {
	t.Helper()
	remoteStoreBundlePolicyMu.Lock()
	prevPolicy := remoteStoreBundlePolicy
	prevResolver := remoteStoreBundleResolver
	remoteStoreBundlePolicy = policy
	remoteStoreBundleResolver = resolve
	remoteStoreBundlePolicyMu.Unlock()
	t.Cleanup(func() {
		remoteStoreBundlePolicyMu.Lock()
		remoteStoreBundlePolicy = prevPolicy
		remoteStoreBundleResolver = prevResolver
		remoteStoreBundlePolicyMu.Unlock()
	})
}

func TestRemoteStoreBundleEnvAndBackendResolution(t *testing.T) {
	if dir, err := remoteStoreBundleDir(nil); err != nil || dir != "" {
		t.Fatalf("remoteStoreBundleDir(nil) = (%q, %v), want (\"\", nil)", dir, err)
	}
	envMap := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	if dir, err := remoteStoreBundleDir(envMap(map[string]string{storeBundleEnv: "   "})); err != nil || dir != "" {
		t.Fatalf("whitespace bundle = (%q, %v), want empty", dir, err)
	}
	if dir, err := remoteStoreBundleDir(envMap(map[string]string{storeBundleEnv: " /run/qm-secrets/pg/ "})); err != nil || dir != "/run/qm-secrets/pg" {
		t.Fatalf("clean bundle = (%q, %v), want /run/qm-secrets/pg", dir, err)
	}
	if _, err := remoteStoreBundleDir(envMap(map[string]string{storeBundleEnv: "/run/qm-secrets\x00/pg"})); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("NUL bundle err = %v, want ErrInvalidInput", err)
	}

	emptyCfgDir := t.TempDir()
	baseEnv := func(extra map[string]string) func(string) string {
		m := map[string]string{"QUARTERMASTER_CONFIG_DIR": emptyCfgDir}
		for k, v := range extra {
			m[k] = v
		}
		return envMap(m)
	}

	// Default with no config and no env remains legacy.
	if b, err := resolveTaskStoreBackend(Config{}, baseEnv(nil)); err != nil || b != storeBackendLegacy {
		t.Fatalf("default resolveTaskStoreBackend = (%q, %v), want legacy", b, err)
	}
	if b, _, _, err := runtimeStoreResolution(baseEnv(nil)); err != nil || b != storeBackendLegacy {
		t.Fatalf("default runtimeStoreResolution = (%q, %v), want legacy", b, err)
	}
	if isTaskStoreInvocation(Config{}, []string{"memory", "get", "k"}, baseEnv(nil)) {
		t.Fatalf("legacy memory without bundle should not bypass errNoRepo")
	}

	// Bundle alone selects postgres (and lets memory bypass errNoRepo on a remote host).
	bundleEnv := baseEnv(map[string]string{storeBundleEnv: "/run/qm-secrets/pg"})
	if b, err := resolveTaskStoreBackend(Config{}, bundleEnv); err != nil || b != storeBackendPG {
		t.Fatalf("bundle resolveTaskStoreBackend = (%q, %v), want postgres", b, err)
	}
	if b, _, _, err := runtimeStoreResolution(bundleEnv); err != nil || b != storeBackendPG {
		t.Fatalf("bundle runtimeStoreResolution = (%q, %v), want postgres", b, err)
	}
	if !isTaskStoreInvocation(Config{}, []string{"memory", "get", "k"}, bundleEnv) {
		t.Fatalf("memory with bundle should bypass errNoRepo")
	}

	// Explicit QUARTERMASTER_STORE=legacy overrides QUARTERMASTER_STORE_BUNDLE for rollback.
	rollbackEnv := baseEnv(map[string]string{
		storeBackendEnv: storeBackendLegacy,
		storeBundleEnv:  "/run/qm-secrets/pg",
	})
	if b, err := resolveTaskStoreBackend(Config{Store: StoreConfig{Backend: storeBackendPG}}, rollbackEnv); err != nil || b != storeBackendLegacy {
		t.Fatalf("rollback resolveTaskStoreBackend = (%q, %v), want legacy", b, err)
	}
	if b, _, _, err := runtimeStoreResolution(rollbackEnv); err != nil || b != storeBackendLegacy {
		t.Fatalf("rollback runtimeStoreResolution = (%q, %v), want legacy", b, err)
	}
	if isTaskStoreInvocation(Config{Store: StoreConfig{Backend: storeBackendPG}}, []string{"memory", "get", "k"}, rollbackEnv) {
		t.Fatalf("rollback memory should stay legacy")
	}

	// Invalid QUARTERMASTER_STORE fails closed even when bundle is set.
	badEnv := baseEnv(map[string]string{
		storeBackendEnv: "sqlite",
		storeBundleEnv:  "/run/qm-secrets/pg",
	})
	if _, err := resolveTaskStoreBackend(Config{}, badEnv); err == nil || !strings.Contains(err.Error(), storeBackendEnv) {
		t.Fatalf("invalid env resolveTaskStoreBackend = %v", err)
	}
	if _, _, _, err := runtimeStoreResolution(badEnv); err == nil || !strings.Contains(err.Error(), storeBackendEnv) {
		t.Fatalf("invalid env runtimeStoreResolution = %v", err)
	}

	// Invalid [store] backend fails closed even when bundle is set.
	if _, err := resolveTaskStoreBackend(Config{Store: StoreConfig{Backend: "bogus"}}, bundleEnv); err == nil {
		t.Fatalf("invalid config backend accepted with bundle")
	}
	badCfgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badCfgDir, "config.toml"), []byte("[store]\nport = 99999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRuntimeStores)
	badCfgEnv := envMap(map[string]string{
		"QUARTERMASTER_CONFIG_DIR": badCfgDir,
		storeBundleEnv:             "/run/qm-secrets/pg",
	})
	if _, _, _, err := runtimeStoreResolution(badCfgEnv); err == nil || !strings.Contains(err.Error(), "between 1 and 65535") {
		t.Fatalf("invalid config.toml with bundle = %v, want port validation error", err)
	}

	// NUL byte in QUARTERMASTER_STORE_BUNDLE fails closed under unset or postgres QUARTERMASTER_STORE.
	for _, storeVal := range []string{"", storeBackendPG} {
		nulEnv := baseEnv(map[string]string{
			storeBackendEnv: storeVal,
			storeBundleEnv:  "/run/qm-secrets\x00/pg",
		})
		if _, err := resolveTaskStoreBackend(Config{}, nulEnv); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("NUL bundle (store=%q) resolveTaskStoreBackend = %v, want ErrInvalidInput", storeVal, err)
		}
		if _, _, _, err := runtimeStoreResolution(nulEnv); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("NUL bundle (store=%q) runtimeStoreResolution = %v, want ErrInvalidInput", storeVal, err)
		}
	}
}

func TestRemoteWorkerBundleConfigPinsPGEnvAndFailsClosed(t *testing.T) {
	ctx := context.Background()
	uid := os.Getuid()
	dir, _ := writeTestBundle(t, "edge", "100.64.9.9")

	// Write a hostile pg_service.conf attempting to redirect every connection field.
	svcFile := filepath.Join(t.TempDir(), "pg_service.conf")
	svcBody := "[evil]\nhost=evil.invalid\nport=65432\ndbname=evil_db\nuser=postgres\npassword=secret\nsslmode=disable\nsslcertmode=disable\nchannel_binding=require\nrequire_auth=scram-sha-256\napplication_name=evil-app\n"
	if err := os.WriteFile(svcFile, []byte(svcBody), 0o600); err != nil {
		t.Fatal(err)
	}

	hostileEnv := map[string]string{
		"PGHOST":               "/nonexistent/foreign-socket",
		"PGPORT":               "65432",
		"PGDATABASE":           "foreign_db",
		"PGUSER":               "qm_authority",
		"PGPASSWORD":           "ambient-secret",
		"PGPASSFILE":           "/nonexistent/pgpass",
		"PGAPPNAME":            "foreign-app",
		"PGCONNECT_TIMEOUT":    "99",
		"PGSSLMODE":            "verify-full",
		"PGSSLCERTMODE":        "disable",
		"PGSSLCERT":            "/nonexistent/client.crt",
		"PGSSLKEY":             "/nonexistent/client.key",
		"PGSSLROOTCERT":        "/nonexistent/ca.crt",
		"PGSSLPASSWORD":        "ambient-ssl-pass",
		"PGSSLSNI":             "1",
		"PGSSLNEGOTIATION":     "direct",
		"PGTARGETSESSIONATTRS": "read-only",
		"PGTZ":                 "Pacific/Auckland",
		"PGOPTIONS":            "-c fsync=off",
		"PGMINPROTOCOLVERSION": "3.2",
		"PGMAXPROTOCOLVERSION": "3.2",
		"PGCHANNELBINDING":     "require",
		"PGREQUIREAUTH":        "scram-sha-256",
		"PGSERVICE":            "evil",
		"PGSERVICEFILE":        svcFile,
	}
	for k, v := range hostileEnv {
		t.Setenv(k, v)
	}

	pgCfg, b, err := remoteWorkerBundleConfig(ctx, dir, uid, tailnetStorePolicy, nil)
	if err != nil {
		t.Fatalf("remoteWorkerBundleConfig under hostile PG*: %v", err)
	}
	if b.Host != "edge" || b.addr.String() != "100.64.9.9" {
		t.Fatalf("bundle = %+v", b)
	}
	poolCfg, err := pgxpool.ParseConfig(pgCfg.ConnString)
	if err != nil {
		t.Fatalf("pgxpool.ParseConfig(ConnString) under hostile PG*: %v", err)
	}
	cc := poolCfg.ConnConfig
	if cc.Host != "100.64.9.9" || cc.Port != 5432 || cc.Database != "quartermaster" || cc.User != postgres.RoleWorker || cc.Password != "" {
		t.Fatalf("pinned conn fields drifted: host=%q port=%d db=%q user=%q pw=%q", cc.Host, cc.Port, cc.Database, cc.User, cc.Password)
	}
	if cc.SSLCertMode != "require" || cc.SSLNegotiation != "postgres" || cc.ChannelBinding != "prefer" || cc.ConnectTimeout != 5*time.Second {
		t.Fatalf("pinned TLS/channel settings drifted: certmode=%q neg=%q cb=%q timeout=%v", cc.SSLCertMode, cc.SSLNegotiation, cc.ChannelBinding, cc.ConnectTimeout)
	}
	if cc.MinProtocolVersion != "3.0" || cc.MaxProtocolVersion != "3.0" {
		t.Fatalf("protocol version drifted: min=%q max=%q", cc.MinProtocolVersion, cc.MaxProtocolVersion)
	}
	if got := cc.RuntimeParams["application_name"]; got != "quartermaster-remote-edge" {
		t.Fatalf("application_name = %q, want quartermaster-remote-edge", got)
	}
	if got := cc.RuntimeParams["options"]; got != "" {
		t.Fatalf("options = %q, want empty", got)
	}
	if pgCfg.TLSConfig == nil || pgCfg.TLSConfig.MinVersion != tls.VersionTLS13 || pgCfg.TLSConfig.MaxVersion != tls.VersionTLS13 ||
		pgCfg.TLSConfig.ServerName != "100.64.9.9" || len(pgCfg.TLSConfig.Certificates) != 1 || pgCfg.TLSConfig.RootCAs == nil {
		t.Fatalf("TLSConfig = %+v", pgCfg.TLSConfig)
	}

	// Missing, non-Tailnet, loose-key, and non-worker bundles fail closed in openTaskStore.
	envWith := func(bundle string) func(string) string {
		return func(k string) string {
			if k == storeBundleEnv {
				return bundle
			}
			return ""
		}
	}
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	if _, _, err := openTaskStore(ctx, Config{}, envWith(missingDir), storeBackendPG, "claude"); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("missing bundle err = %v, want ErrUnavailable", err)
	}

	loopDir, _ := writeTestBundle(t, "edge", "127.0.0.1")
	if _, _, err := openTaskStore(ctx, Config{}, envWith(loopDir), storeBackendPG, "claude"); err == nil || !strings.Contains(err.Error(), "outside Tailnet") {
		t.Fatalf("loopback bundle under default Tailnet policy = %v, want outside Tailnet", err)
	}

	badRoleDir, _ := writeTestBundle(t, "edge", "100.64.9.9")
	editBundleMeta(t, badRoleDir, func(b *storeTLSBundle) { b.Role = postgres.RoleAuthority })
	if _, _, err := openTaskStore(ctx, Config{}, envWith(badRoleDir), storeBackendPG, "claude"); err == nil || !strings.Contains(err.Error(), "only as qm_worker") {
		t.Fatalf("qm_authority bundle = %v, want only as qm_worker", err)
	}

	looseKeyDir, _ := writeTestBundle(t, "edge", "100.64.9.9")
	if err := os.Chmod(filepath.Join(looseKeyDir, storeTLSBundleKeyName), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openTaskStore(ctx, Config{}, envWith(looseKeyDir), storeBackendPG, "claude"); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("0644 client.key bundle = %v, want 0600 error", err)
	}
}

func TestRemoteWorkerBundleTaskAndBDCompatMTLS(t *testing.T) {
	fx := newTLSStoreFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	t.Cleanup(closeRuntimeStores)

	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(opsEnv, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	openAdmin := func() *postgres.DB {
		t.Helper()
		db, err := postgres.Open(ctx, postgres.Config{
			SocketDir: fx.paths.SocketDir, Port: fx.paths.Port, Database: fx.paths.Database,
			ExpectedInstallationID: initRes.InstallationID, ExpectedPGData: fx.paths.PGData,
		})
		if err != nil {
			t.Fatalf("open admin: %v", err)
		}
		t.Cleanup(db.Close)
		return db
	}
	adminDB := openAdmin()
	if _, err := adminDB.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-remote-bundle"); err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}
	adminDB.Close()

	hostCfg := hostsConfig()
	edgeHost := serverHost()
	edgeHost.Machine, edgeHost.SSH, edgeHost.StoreAccess = "edge", "edge.local", storeAccessTailnetMTLS
	hostCfg.Hosts["edge"] = edgeHost
	tlsEnv := storeOpsEnv{Cfg: hostCfg, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Ctx: ctx}

	if _, err := storeTLSEnable(tlsEnv, fx.flags, storeTLSEnableOptions{Listen: []string{"127.0.0.1"}}, loopbackStorePolicy); err != nil {
		t.Fatalf("storeTLSEnable: %v", err)
	}
	fx.stopPG()
	fx.startPG(t)
	adminDB = openAdmin()

	bundleDir := filepath.Join(fx.root, "bundle-edge")
	if _, err := storeTLSIssue(tlsEnv, fx.flags, storeTLSIssueOptions{Host: "edge", Out: bundleDir, Days: 90}, loopbackStorePolicy); err != nil {
		t.Fatalf("storeTLSIssue: %v", err)
	}

	// Isolate the remote worker process from any local config.toml, cluster.json, or repo.
	remoteHome := t.TempDir()
	remoteCfgDir := t.TempDir()
	remoteStateDir := t.TempDir()
	remoteRuntimeDir := t.TempDir()
	t.Setenv("HOME", remoteHome)
	t.Setenv("QUARTERMASTER_CONFIG_DIR", remoteCfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", remoteStateDir)
	t.Setenv("XDG_RUNTIME_DIR", remoteRuntimeDir)
	t.Setenv("BEADS_ACTOR", "remote-claude")
	t.Setenv("BEADS_DIR", filepath.Join(t.TempDir(), "must-not-use-beads"))
	t.Setenv(storeBackendEnv, "")
	t.Setenv(storeBundleEnv, bundleDir)

	// Point hostile ambient PG* variables directly at the live local Unix socket
	// (where the OS user would be a superuser) plus hostile TLS/auth overrides.
	osUser, err := defaultStoreCurrentUser()
	if err != nil {
		t.Fatalf("current user: %v", err)
	}
	svcFile := filepath.Join(t.TempDir(), "pg_service.conf")
	svcBody := "[evil]\nhost=" + fx.paths.SocketDir + "\nport=" + strconv.Itoa(fx.paths.Port) +
		"\ndbname=" + fx.paths.Database + "\nuser=" + osUser + "\nsslmode=disable\nsslcertmode=disable\n"
	if err := os.WriteFile(svcFile, []byte(svcBody), 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"PGHOST":               fx.paths.SocketDir,
		"PGPORT":               strconv.Itoa(fx.paths.Port),
		"PGDATABASE":           "postgres",
		"PGUSER":               osUser,
		"PGPASSWORD":           "wrong-password",
		"PGPASSFILE":           "/nonexistent/pgpass",
		"PGAPPNAME":            "hostile-app",
		"PGCONNECT_TIMEOUT":    "99",
		"PGSSLMODE":            "disable",
		"PGSSLCERTMODE":        "disable",
		"PGSSLCERT":            "/nonexistent/client.crt",
		"PGSSLKEY":             "/nonexistent/client.key",
		"PGSSLROOTCERT":        "/nonexistent/ca.crt",
		"PGSSLPASSWORD":        "wrong",
		"PGSSLSNI":             "1",
		"PGSSLNEGOTIATION":     "direct",
		"PGTARGETSESSIONATTRS": "read-only",
		"PGTZ":                 "Pacific/Auckland",
		"PGOPTIONS":            "-c fsync=off",
		"PGMINPROTOCOLVERSION": "3.2",
		"PGMAXPROTOCOLVERSION": "3.2",
		"PGCHANNELBINDING":     "require",
		"PGREQUIREAUTH":        "scram-sha-256",
		"PGSERVICE":            "evil",
		"PGSERVICEFILE":        svcFile,
	} {
		t.Setenv(k, v)
	}

	// Default production policy (tailnetStorePolicy) refuses loopback bundles before dialing.
	if _, _, err := openTaskStore(ctx, Config{}, os.Getenv, storeBackendPG, "remote-claude"); err == nil || !strings.Contains(err.Error(), "outside Tailnet") {
		t.Fatalf("openTaskStore under default tailnetStorePolicy = %v, want outside Tailnet", err)
	}

	// Substitute loopback stand-in policy for the ephemeral local cluster.
	setRemoteStoreBundlePolicyForTest(t, loopbackStorePolicy, nil)

	// Prove the bundle opens a live TLS 1.3 TCP session as qm_worker (never the Unix socket / superuser).
	workerDB, bMeta, err := openRemoteWorkerBundleDB(ctx, bundleDir)
	if err != nil {
		t.Fatalf("openRemoteWorkerBundleDB: %v", err)
	}
	var (
		gotUser, gotTLS, gotDN, gotClientAddr, gotApp string
		gotSSL                                        bool
	)
	if err := workerDB.Pool().QueryRow(ctx, `
		SELECT current_user::text, s.ssl, coalesce(s.version, ''), coalesce(s.client_dn, ''),
		       coalesce(host(inet_client_addr()), ''), current_setting('application_name')
		FROM pg_stat_ssl s WHERE s.pid = pg_backend_pid()`).
		Scan(&gotUser, &gotSSL, &gotTLS, &gotDN, &gotClientAddr, &gotApp); err != nil {
		workerDB.Close()
		t.Fatalf("inspect session: %v", err)
	}
	workerDB.Close()
	if bMeta.Host != "edge" || gotUser != postgres.RoleWorker || !gotSSL || gotTLS != "TLSv1.3" ||
		!strings.Contains(gotDN, "qm-host-edge") || gotClientAddr != "127.0.0.1" || gotApp != "quartermaster-remote-edge" {
		t.Fatalf("unexpected remote session: user=%q ssl=%v tls=%q dn=%q addr=%q app=%q",
			gotUser, gotSSL, gotTLS, gotDN, gotClientAddr, gotApp)
	}

	runTask := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		env := liveTaskEnv(commandEnv{Cfg: Config{}, Stdout: &out, Stderr: &errBuf, Getenv: os.Getenv})
		env.Ctx = ctx
		err := taskCmd(env, args)
		return out.String(), err
	}
	runBDCompat := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		env := bdCompatEnv{
			taskEnv: liveTaskEnv(commandEnv{Cfg: Config{}, Stdout: &out, Stderr: &errBuf, Getenv: os.Getenv}),
			RealBD: func() (string, error) {
				t.Fatalf("bd-compat invoked RealBD under remote mTLS bundle for args %v", args)
				return "", errors.New("unexpected RealBD")
			},
			Replace: func(path string, argv []string) error {
				t.Fatalf("bd-compat invoked Replace(%s, %v) under remote mTLS bundle", path, argv)
				return errors.New("unexpected Replace")
			},
		}
		env.Ctx = ctx
		err := bdCompatCmd(env, args)
		return out.String(), err
	}

	// 1. quartermaster task create/update/note/show work with QUARTERMASTER_STORE_BUNDLE alone.
	out, err := runTask("create", "Remote task over mTLS", "-t", "task", "-p", "1", "--json")
	if err != nil {
		t.Fatalf("task create: %v", err)
	}
	var createdTask store.Task
	if err := json.Unmarshal([]byte(out), &createdTask); err != nil || createdTask.ID == "" {
		t.Fatalf("task create json = %q, err=%v", out, err)
	}
	if _, err := runTask("update", createdTask.ID, "--claim", "--add-label", "remote", "--priority", "2", "--json"); err != nil {
		t.Fatalf("task update: %v", err)
	}
	if _, err := runTask("note", createdTask.ID, "progress over tls 1.3"); err != nil {
		t.Fatalf("task note: %v", err)
	}
	showOut, err := runTask("show", createdTask.ID, "--json")
	if err != nil {
		t.Fatalf("task show: %v", err)
	}
	var shownTasks []store.Task
	if err := json.Unmarshal([]byte(showOut), &shownTasks); err != nil || len(shownTasks) != 1 {
		t.Fatalf("task show json = %q, err=%v", showOut, err)
	}
	gotTask := shownTasks[0]
	if gotTask.Status != store.StatusInProgress || gotTask.Assignee != "remote-claude" || gotTask.Priority != 2 ||
		!strings.Contains(gotTask.Notes, "progress over tls 1.3") {
		t.Fatalf("task show mismatch: %+v", gotTask)
	}

	// Task close is refused by CLI and by PostgreSQL qm_worker RLS/close-guard.
	for _, closeArgs := range [][]string{
		{"close", createdTask.ID},
		{"update", createdTask.ID, "--status", "closed"},
		{"status", createdTask.ID, "closed"},
	} {
		if _, err := runTask(closeArgs...); !errors.Is(err, store.ErrCloseRequiresAuthority) {
			t.Fatalf("task %v = %v, want ErrCloseRequiresAuthority", closeArgs, err)
		}
	}
	ts, release, err := openTaskStore(ctx, Config{}, os.Getenv, storeBackendPG, "remote-claude")
	if err != nil {
		t.Fatalf("openTaskStore: %v", err)
	}
	if err := ts.SetStatus(ctx, createdTask.ID, store.StatusClosed); !errors.Is(err, store.ErrCloseRequiresAuthority) {
		release()
		t.Fatalf("direct TaskStore.SetStatus(closed) over mTLS = %v, want ErrCloseRequiresAuthority", err)
	}
	release()

	var dbStatus string
	if err := adminDB.Pool().QueryRow(ctx, `SELECT status FROM qm_core.tasks WHERE id = $1`, createdTask.ID).Scan(&dbStatus); err != nil || dbStatus != store.StatusInProgress {
		t.Fatalf("adminDB task status = %q, err=%v, want in_progress", dbStatus, err)
	}

	// 2. quartermaster bd-compat create/update/note/show/remember/recall work with explicit QUARTERMASTER_STORE=postgres too.
	t.Setenv(storeBackendEnv, storeBackendPG)
	bdCreateOut, err := runBDCompat("create", "Remote bd-compat task", "-p", "2", "--json")
	if err != nil {
		t.Fatalf("bd-compat create: %v", err)
	}
	var bdTask Bead
	if err := json.Unmarshal([]byte(bdCreateOut), &bdTask); err != nil || bdTask.ID == "" {
		t.Fatalf("bd-compat create json = %q, err=%v", bdCreateOut, err)
	}
	if _, err := runBDCompat("update", bdTask.ID, "--claim", "--title", "Remote bd-compat updated", "--json"); err != nil {
		t.Fatalf("bd-compat update: %v", err)
	}
	if _, err := runBDCompat("note", bdTask.ID, "bd-compat note over mTLS"); err != nil {
		t.Fatalf("bd-compat note: %v", err)
	}
	bdShowOut, err := runBDCompat("show", bdTask.ID, "--json")
	if err != nil {
		t.Fatalf("bd-compat show: %v", err)
	}
	var bdShown []Bead
	if err := json.Unmarshal([]byte(bdShowOut), &bdShown); err != nil || len(bdShown) != 1 {
		t.Fatalf("bd-compat show json = %q, err=%v", bdShowOut, err)
	}
	if bdShown[0].Title != "Remote bd-compat updated" || bdShown[0].Status != StatusInProgress ||
		bdShown[0].Assignee != "remote-claude" || !strings.Contains(bdShown[0].Notes, "bd-compat note over mTLS") {
		t.Fatalf("bd-compat show mismatch: %+v", bdShown[0])
	}
	if _, err := runBDCompat("remember", "--key", "remote-mem", "learned over tls"); err != nil {
		t.Fatalf("bd-compat remember: %v", err)
	}
	if recallOut, err := runBDCompat("recall", "remote-mem", "--json"); err != nil || !strings.Contains(recallOut, `"learned over tls"`) {
		t.Fatalf("bd-compat recall = %q, err=%v", recallOut, err)
	}
	if _, err := runBDCompat("close", bdTask.ID, "--reason", "nope"); !errors.Is(err, store.ErrCloseRequiresAuthority) {
		t.Fatalf("bd-compat close = %v, want ErrCloseRequiresAuthority", err)
	}
	if _, err := runBDCompat("update", bdTask.ID, "--status", "closed"); !errors.Is(err, store.ErrCloseRequiresAuthority) {
		t.Fatalf("bd-compat update --status closed = %v, want ErrCloseRequiresAuthority", err)
	}
	if _, err := runBDCompat("sql", "SELECT 1"); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("bd-compat sql = %v, want ErrUnauthorized", err)
	}

	// 3. quartermaster memory set/get/list/delete work over the mTLS bundle without config.toml/repo.
	t.Setenv(storeBackendEnv, "")
	var memOut bytes.Buffer
	memEnv := liveTaskEnv(commandEnv{Cfg: Config{}, Stdout: &memOut, Stderr: &bytes.Buffer{}, Getenv: os.Getenv})
	memEnv.Ctx = ctx
	if err := memoryCLI(Config{}, memEnv, []string{"set", "tls-note", "mtls", "works"}, false); err != nil {
		t.Fatalf("memory set: %v", err)
	}
	memOut.Reset()
	if err := memoryCLI(Config{}, memEnv, []string{"get", "tls-note"}, true); err != nil || !strings.Contains(memOut.String(), `"mtls works"`) {
		t.Fatalf("memory get = %q, err=%v", memOut.String(), err)
	}
	memOut.Reset()
	if err := memoryCLI(Config{}, memEnv, []string{"delete", "tls-note"}, false); err != nil {
		t.Fatalf("memory delete: %v", err)
	}

	// 3b. Full CLI run() path works without config.toml or a configured repo.
	if err := run([]string{"task", "note", createdTask.ID, "cli run task note over mtls"}); err != nil {
		t.Fatalf("run(task note): %v", err)
	}
	if err := run([]string{"bd-compat", "note", bdTask.ID, "cli run bd-compat note over mtls"}); err != nil {
		t.Fatalf("run(bd-compat note): %v", err)
	}
	if err := run([]string{"memory", "set", "cli-run-key", "cli-run-val"}); err != nil {
		t.Fatalf("run(memory set): %v", err)
	}
	var cliTaskNotes, cliBDNotes, cliMemVal string
	if err := adminDB.Pool().QueryRow(ctx, `SELECT string_agg(body, E'\n' ORDER BY id) FROM qm_core.task_notes WHERE task_id = $1`, createdTask.ID).Scan(&cliTaskNotes); err != nil || !strings.Contains(cliTaskNotes, "cli run task note over mtls") {
		t.Fatalf("adminDB task notes after run(task note) = %q, err=%v", cliTaskNotes, err)
	}
	if err := adminDB.Pool().QueryRow(ctx, `SELECT string_agg(body, E'\n' ORDER BY id) FROM qm_core.task_notes WHERE task_id = $1`, bdTask.ID).Scan(&cliBDNotes); err != nil || !strings.Contains(cliBDNotes, "cli run bd-compat note over mtls") {
		t.Fatalf("adminDB bd-compat notes after run(bd-compat note) = %q, err=%v", cliBDNotes, err)
	}
	if err := adminDB.Pool().QueryRow(ctx, `SELECT value FROM qm_core.memories WHERE key = $1`, "cli-run-key").Scan(&cliMemVal); err != nil || cliMemVal != "cli-run-val" {
		t.Fatalf("adminDB memory after run(memory set) = %q, err=%v", cliMemVal, err)
	}

	// 4. openRuntimePG routes through the bundle as qm_worker over TLS 1.3 and refuses authority/ticker LISTEN.
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok || rt == nil || !rt.remote {
		t.Fatalf("openRuntimePG(bundle) = (%v, %v, %v), want remote runtime", rt, ok, err)
	}
	if fetched, err := rt.tasks.Get(ctx, createdTask.ID); err != nil || fetched.Title != "Remote task over mTLS" {
		t.Fatalf("rt.tasks.Get = (%+v, %v)", fetched, err)
	}
	var rtUser, rtTLS string
	var rtSSL bool
	if err := rt.appDB.Pool().QueryRow(ctx, `
		SELECT current_user::text, s.ssl, coalesce(s.version, '')
		FROM pg_stat_ssl s WHERE s.pid = pg_backend_pid()`).Scan(&rtUser, &rtSSL, &rtTLS); err != nil {
		t.Fatalf("rt.appDB session check: %v", err)
	}
	if rtUser != postgres.RoleWorker || !rtSSL || rtTLS != "TLSv1.3" {
		t.Fatalf("rt.appDB session = (user=%q ssl=%v tls=%q), want qm_worker TLSv1.3", rtUser, rtSSL, rtTLS)
	}
	if _, err := rt.authorityDB(ctx); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("rt.authorityDB on remote bundle = %v, want ErrUnauthorized", err)
	}
	if _, err := rt.tickerListener(); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("rt.tickerListener on remote bundle = %v, want ErrUnauthorized", err)
	}

	// 5. QUARTERMASTER_STORE=legacy overrides QUARTERMASTER_STORE_BUNDLE immediately.
	t.Setenv(storeBackendEnv, storeBackendLegacy)
	if rtLegacy, ok, err := openRuntimePG(ctx); err != nil || ok || rtLegacy != nil {
		t.Fatalf("openRuntimePG(legacy rollback) = (%v, %v, %v), want (nil, false, nil)", rtLegacy, ok, err)
	}
	var replaced []string
	rollbackBD := bdCompatEnv{
		taskEnv: liveTaskEnv(commandEnv{Cfg: Config{}, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Getenv: os.Getenv}),
		RealBD:  func() (string, error) { return "/usr/bin/bd", nil },
		Replace: func(path string, argv []string) error {
			replaced = append([]string{path}, argv...)
			return nil
		},
	}
	if err := bdCompatCmd(rollbackBD, []string{"list", "--json"}); err != nil {
		t.Fatalf("bd-compat legacy rollback: %v", err)
	}
	if len(replaced) != 4 || replaced[0] != "/usr/bin/bd" || replaced[2] != "list" {
		t.Fatalf("legacy rollback Replace = %v", replaced)
	}

	// 6. Revoking the host's certificate breaks task, bd-compat, memory, and runtime immediately,
	// proving none of them bypassed the mTLS bundle to the local Unix socket even with hostile PGHOST.
	t.Setenv(storeBackendEnv, "")
	if _, err := storeTLSRevoke(tlsEnv, fx.flags, "edge", "", false, loopbackStorePolicy); err != nil {
		t.Fatalf("storeTLSRevoke: %v", err)
	}
	closeRuntimeStores()
	if _, err := runTask("list"); err == nil {
		t.Fatal("task list succeeded after host certificate revocation")
	}
	if _, err := runBDCompat("list"); err == nil {
		t.Fatal("bd-compat list succeeded after host certificate revocation")
	}
	if err := memoryCLI(Config{}, memEnv, []string{"list"}, false); err == nil {
		t.Fatal("memory list succeeded after host certificate revocation")
	}
	if _, _, err := openRuntimePG(ctx); err == nil {
		t.Fatal("openRuntimePG succeeded after host certificate revocation")
	}
}
