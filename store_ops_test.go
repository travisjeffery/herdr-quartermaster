package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestStoreServeHelperProcess is invoked as a subprocess by
// TestStoreIntegrationFastShutdownWithListen to verify real OS SIGTERM -> SIGINT
// fast shutdown translation without altering the test binary's own signal state.
func TestStoreServeHelperProcess(t *testing.T) {
	if os.Getenv("QM_TEST_STORE_SERVE_HELPER") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	err := storeCmd(storeOpsEnv{
		Platform: defaultPlatform,
		Stdout:   os.Stdout,
		Stderr:   os.Stderr,
	}, append([]string{"serve"}, args...))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestStorePathsResolution(t *testing.T) {
	t.Run("linux XDG defaults", func(t *testing.T) {
		p := platformEnv{
			goos:    "linux",
			homeDir: func() (string, error) { return "/home/alice", nil },
			getuid:  func() int { return 1000 },
			getenv: fakeEnv(map[string]string{
				"XDG_DATA_HOME":   "/srv/xdg/data",
				"XDG_CONFIG_HOME": "/srv/xdg/config",
				"XDG_RUNTIME_DIR": "/run/user/1000",
			}),
		}
		got, err := resolveStorePathsOn(p, storePathFlags{}, 18)
		if err != nil {
			t.Fatalf("resolveStorePathsOn: %v", err)
		}
		if got.DataDir != "/srv/xdg/data/quartermaster/pg" {
			t.Errorf("DataDir = %q", got.DataDir)
		}
		if got.PGData != "/srv/xdg/data/quartermaster/pg/pg18" {
			t.Errorf("PGData = %q", got.PGData)
		}
		if got.BackupDir != "/srv/xdg/data/quartermaster/pg/backups" {
			t.Errorf("BackupDir = %q", got.BackupDir)
		}
		if got.ConfigDir != "/srv/xdg/config/quartermaster/pg" {
			t.Errorf("ConfigDir = %q", got.ConfigDir)
		}
		if got.SocketDir != "/run/user/1000/qm-pg" {
			t.Errorf("SocketDir = %q", got.SocketDir)
		}
		if got.Database != "quartermaster" || got.Port != 5432 {
			t.Errorf("Database=%q Port=%d", got.Database, got.Port)
		}
	})

	t.Run("linux fallback without XDG", func(t *testing.T) {
		p := platformEnv{
			goos:    "linux",
			homeDir: func() (string, error) { return "/home/alice", nil },
			getuid:  func() int { return 1042 },
			getenv:  fakeEnv(nil),
		}
		got, err := resolveStorePathsOn(p, storePathFlags{}, 17)
		if err != nil {
			t.Fatalf("resolveStorePathsOn: %v", err)
		}
		if got.PGData != "/home/alice/.local/share/quartermaster/pg/pg17" {
			t.Errorf("PGData = %q", got.PGData)
		}
		if got.ConfigDir != "/home/alice/.config/quartermaster/pg" {
			t.Errorf("ConfigDir = %q", got.ConfigDir)
		}
		if got.SocketDir != "/tmp/qm-pg-1042" {
			t.Errorf("SocketDir = %q", got.SocketDir)
		}
	})

	t.Run("darwin parity paths", func(t *testing.T) {
		p := platformEnv{
			goos:    "darwin",
			homeDir: func() (string, error) { return "/Users/alice", nil },
			getuid:  func() int { return 501 },
			getenv:  fakeEnv(nil),
		}
		got, err := resolveStorePathsOn(p, storePathFlags{}, 18)
		if err != nil {
			t.Fatalf("resolveStorePathsOn: %v", err)
		}
		if got.DataDir != "/Users/alice/Library/Application Support/quartermaster/pg" {
			t.Errorf("DataDir = %q", got.DataDir)
		}
		if got.PGData != "/Users/alice/Library/Application Support/quartermaster/pg/pg18" {
			t.Errorf("PGData = %q", got.PGData)
		}
		if got.ConfigDir != "/Users/alice/.config/quartermaster/pg" {
			t.Errorf("ConfigDir = %q", got.ConfigDir)
		}
		if got.SocketDir != "/tmp/qm-pg-501" {
			t.Errorf("SocketDir = %q", got.SocketDir)
		}
	})

	t.Run("rejects overlong socket path and invalid database/port", func(t *testing.T) {
		p := platformEnv{
			goos:    "linux",
			homeDir: func() (string, error) { return "/home/alice", nil },
			getuid:  func() int { return 1000 },
			getenv:  fakeEnv(nil),
		}
		if _, err := resolveStorePathsOn(p, storePathFlags{socketDir: "/" + strings.Repeat("a", 95)}, 18); err == nil {
			t.Errorf("expected error for Unix socket path > %d bytes", maxSocketPath)
		}
		if _, err := resolveStorePathsOn(p, storePathFlags{database: "bad;db"}, 18); err == nil {
			t.Errorf("expected error for invalid database name")
		}
		if _, err := resolveStorePathsOn(p, storePathFlags{port: 70000}, 18); err == nil {
			t.Errorf("expected error for out-of-range port")
		}
	})

	t.Run("resolves relative path flags to absolute paths", func(t *testing.T) {
		tmp, err := trackedShortTempDir("qmp", 5432)
		if err != nil {
			t.Fatalf("mkShortTempDir: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		t.Chdir(tmp)
		p := platformEnv{
			goos:    "linux",
			homeDir: func() (string, error) { return tmp, nil },
			getuid:  func() int { return 1000 },
			getenv:  fakeEnv(nil),
		}
		got, err := resolveStorePathsOn(p, storePathFlags{
			dataDir:   "./d",
			pgData:    "./d/pg",
			configDir: "./c",
			backupDir: "./b",
			socketDir: "./s",
			database:  "quartermaster",
			port:      5432,
		}, 18)
		if err != nil {
			t.Fatalf("resolveStorePathsOn(relative): %v", err)
		}
		for label, path := range map[string]string{
			"DataDir":   got.DataDir,
			"PGData":    got.PGData,
			"ConfigDir": got.ConfigDir,
			"BackupDir": got.BackupDir,
			"SocketDir": got.SocketDir,
		} {
			if !filepath.IsAbs(path) {
				t.Errorf("%s = %q is not absolute", label, path)
			}
		}
		if got.SocketDir != filepath.Join(tmp, "s") {
			t.Errorf("SocketDir = %q, want %q", got.SocketDir, filepath.Join(tmp, "s"))
		}
	})
}

func TestStoreConfigRendering(t *testing.T) {
	paths := storePaths{
		DataDir:   "/home/alice/.local/share/quartermaster/pg",
		PGData:    "/home/alice/.local/share/quartermaster/pg/pg18",
		BackupDir: "/home/alice/.local/share/quartermaster/pg/backups",
		ConfigDir: "/home/alice/.config/quartermaster/pg",
		SocketDir: "/run/user/1000/qm-pg",
		Database:  "quartermaster",
		Port:      5432,
		PGMajor:   18,
	}

	conf := parsePGConf(renderPostgreSQLConf(paths, true))
	want := map[string]string{
		"listen_addresses":                    "''",
		"port":                                "5432",
		"max_connections":                     "64",
		"unix_socket_directories":             "'/run/user/1000/qm-pg'",
		"unix_socket_permissions":             "0700",
		"fsync":                               "on",
		"synchronous_commit":                  "on",
		"full_page_writes":                    "on",
		"wal_level":                           "replica",
		"wal_compression":                     "zstd",
		"checkpoint_timeout":                  "10min",
		"checkpoint_completion_target":        "0.9",
		"max_wal_size":                        "1GB",
		"min_wal_size":                        "256MB",
		"shared_buffers":                      "256MB",
		"work_mem":                            "8MB",
		"maintenance_work_mem":                "64MB",
		"effective_cache_size":                "1GB",
		"autovacuum":                          "on",
		"autovacuum_naptime":                  "30s",
		"autovacuum_vacuum_scale_factor":      "0.1",
		"autovacuum_analyze_scale_factor":     "0.05",
		"log_min_duration_statement":          "250ms",
		"log_checkpoints":                     "on",
		"log_lock_waits":                      "on",
		"deadlock_timeout":                    "1s",
		"idle_in_transaction_session_timeout": "60s",
	}
	for k, v := range want {
		if conf[k] != v {
			t.Errorf("postgresql.conf %s = %q, want %q", k, conf[k], v)
		}
	}

	confNoZstd := parsePGConf(renderPostgreSQLConf(paths, false))
	if confNoZstd["wal_compression"] != "pglz" {
		t.Errorf("wal_compression without zstd = %q, want pglz", confNoZstd["wal_compression"])
	}

	hbaLines := nonCommentLines(renderPGHBAConf("quartermaster", "alice"))
	wantHBA := [][]string{
		{"local", "quartermaster", "all", "peer", "map=qm_local"},
		{"local", "postgres", "alice", "peer"},
		{"local", "replication", "alice", "peer"},
		{"local", "all", "all", "reject"},
		{"host", "all", "all", "0.0.0.0/0", "reject"},
		{"host", "all", "all", "::/0", "reject"},
	}
	if len(hbaLines) != len(wantHBA) {
		t.Fatalf("pg_hba.conf lines = %d, want %d:\n%v", len(hbaLines), len(wantHBA), hbaLines)
	}
	for i, exp := range wantHBA {
		got := strings.Fields(hbaLines[i])
		if !slices.Equal(got, exp) {
			t.Errorf("pg_hba.conf rule %d = %q, want %q", i, got, exp)
		}
	}

	identLines := nonCommentLines(renderPGIdentConf("alice"))
	mappedRoles := map[string]bool{}
	for _, line := range identLines {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "qm_local" || fields[1] != "alice" {
			t.Fatalf("unexpected pg_ident.conf line: %q", line)
		}
		mappedRoles[fields[2]] = true
	}
	for _, r := range append([]string{"alice"}, storeManagedRoles...) {
		if !mappedRoles[r] {
			t.Errorf("pg_ident.conf missing role mapping for %q", r)
		}
	}

	svc := parseINIFile(renderPGServiceConf(paths, "alice"))
	if svc["qm-readonly"]["user"] != "qm_readonly" || svc["qm-readonly"]["host"] != paths.SocketDir {
		t.Errorf("pg_service.conf qm-readonly = %+v", svc["qm-readonly"])
	}
}

func TestStoreSystemdUnitsStructure(t *testing.T) {
	pgRaw, err := storeUnits.ReadFile("systemd/" + storePostgresService)
	if err != nil {
		t.Fatalf("read %s: %v", storePostgresService, err)
	}
	pgUnit := parseINIFile(string(pgRaw))
	for _, tc := range []struct{ section, key, want string }{
		{"Unit", "StartLimitIntervalSec", "300"},
		{"Unit", "StartLimitBurst", "5"},
		{"Service", "Type", "simple"},
		{"Service", "UMask", "0077"},
		{"Service", "RuntimeDirectory", "qm-pg"},
		{"Service", "RuntimeDirectoryMode", "0700"},
		{"Service", "KillSignal", "SIGINT"},
		{"Service", "KillMode", "mixed"},
		{"Service", "TimeoutStartSec", "30s"},
		{"Service", "TimeoutStopSec", "30s"},
		{"Service", "Restart", "on-failure"},
		{"Service", "RestartSec", "3s"},
		{"Install", "WantedBy", "default.target"},
	} {
		if got := pgUnit[tc.section][tc.key]; got != tc.want {
			t.Errorf("%s [%s] %s = %q, want %q", storePostgresService, tc.section, tc.key, got, tc.want)
		}
	}
	if !strings.Contains(pgUnit["Service"]["ExecStart"], "unix_socket_directories=%t/qm-pg") {
		t.Errorf("%s ExecStart missing %%t/qm-pg socket dir: %q", storePostgresService, pgUnit["Service"]["ExecStart"])
	}

	bakSvcRaw, err := storeUnits.ReadFile("systemd/" + storeBackupService)
	if err != nil {
		t.Fatalf("read %s: %v", storeBackupService, err)
	}
	bakSvc := parseINIFile(string(bakSvcRaw))
	if bakSvc["Unit"]["After"] != storePostgresService || bakSvc["Service"]["Type"] != "oneshot" ||
		bakSvc["Service"]["UMask"] != "0077" || bakSvc["Service"]["ExecStart"] != "%h/.local/bin/quartermaster store backup" {
		t.Errorf("unexpected backup service: %+v", bakSvc)
	}

	bakTimerRaw, err := storeUnits.ReadFile("systemd/" + storeBackupTimer)
	if err != nil {
		t.Fatalf("read %s: %v", storeBackupTimer, err)
	}
	bakTimer := parseINIFile(string(bakTimerRaw))
	if bakTimer["Timer"]["OnCalendar"] != "*-*-* 03:30:00" || bakTimer["Timer"]["Persistent"] != "true" || bakTimer["Install"]["WantedBy"] != "timers.target" {
		t.Errorf("unexpected backup timer: %+v", bakTimer)
	}

	rvSvcRaw, err := storeUnits.ReadFile("systemd/" + storeRestoreVerifyService)
	if err != nil {
		t.Fatalf("read %s: %v", storeRestoreVerifyService, err)
	}
	rvSvc := parseINIFile(string(rvSvcRaw))
	if rvSvc["Unit"]["After"] != storePostgresService || rvSvc["Service"]["Type"] != "oneshot" ||
		rvSvc["Service"]["UMask"] != "0077" || rvSvc["Service"]["ExecStart"] != "%h/.local/bin/quartermaster store restore-verify" {
		t.Errorf("unexpected restore-verify service: %+v", rvSvc)
	}

	rvTimerRaw, err := storeUnits.ReadFile("systemd/" + storeRestoreVerifyTimer)
	if err != nil {
		t.Fatalf("read %s: %v", storeRestoreVerifyTimer, err)
	}
	rvTimer := parseINIFile(string(rvTimerRaw))
	if rvTimer["Timer"]["OnCalendar"] != "Sun 04:15:00" || rvTimer["Timer"]["Persistent"] != "true" || rvTimer["Install"]["WantedBy"] != "timers.target" {
		t.Errorf("unexpected restore-verify timer: %+v", rvTimer)
	}

	// The maintain calendar is only a wakeup, four times a day, because
	// the command decides what's due from the newest base's age. The
	// drill runs weekly, after the logical dump's restore check.
	for _, tc := range []struct{ svc, timer, subcmd, calendar string }{
		{storeBackupMaintainService, storeBackupMaintainTimer, "backup-maintain", "*-*-* 00/6:10:00"},
		{storeBackupDrillService, storeBackupDrillTimer, "backup-drill", "Sun 05:00:00"},
	} {
		svcRaw, err := storeUnits.ReadFile("systemd/" + tc.svc)
		if err != nil {
			t.Fatalf("read %s: %v", tc.svc, err)
		}
		svc := parseINIFile(string(svcRaw))
		if svc["Unit"]["After"] != storePostgresService || svc["Service"]["Type"] != "oneshot" ||
			svc["Service"]["UMask"] != "0077" || svc["Service"]["ExecStart"] != "%h/.local/bin/quartermaster store "+tc.subcmd {
			t.Errorf("unexpected %s: %+v", tc.svc, svc)
		}
		timerRaw, err := storeUnits.ReadFile("systemd/" + tc.timer)
		if err != nil {
			t.Fatalf("read %s: %v", tc.timer, err)
		}
		timer := parseINIFile(string(timerRaw))
		if timer["Timer"]["OnCalendar"] != tc.calendar || timer["Timer"]["Persistent"] != "true" || timer["Install"]["WantedBy"] != "timers.target" {
			t.Errorf("unexpected %s: %+v", tc.timer, timer)
		}
	}
}

func TestStoreLaunchdTemplatesAndInstallUninstall(t *testing.T) {
	makeFakePGBins := func(t *testing.T, root string) string {
		t.Helper()
		binDir := filepath.Join(root, "pgbin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"postgres", "initdb", "pg_ctl", "pg_dump", "pg_restore", "psql", "pg_isready", "pg_config"} {
			p := filepath.Join(binDir, name)
			if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return binDir
	}

	t.Run("linux systemd install and uninstall", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		binDir := makeFakePGBins(t, tmp)
		qmBin := filepath.Join(home, ".local", "bin", toolName)
		if err := os.MkdirAll(filepath.Dir(qmBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(qmBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		unitDir := filepath.Join(tmp, "systemd-user")

		var ctlCalls [][]string
		env := storeOpsEnv{
			Platform: platformEnv{
				goos:    "linux",
				homeDir: func() (string, error) { return home, nil },
				getuid:  func() int { return 1000 },
				getenv:  fakeEnv(map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"}),
				lookPath: func(name string) (string, error) {
					cand := filepath.Join(binDir, name)
					if _, err := os.Stat(cand); err == nil {
						return cand, nil
					}
					return "", exec.ErrNotFound
				},
				runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
					switch filepath.Base(name) {
					case "postgres":
						return []byte("postgres (PostgreSQL) 17.4 (Debian 17.4-1)\n"), nil
					case "pg_config":
						return []byte("'--with-zstd'\n"), nil
					}
					return nil, fmt.Errorf("unexpected cmd %s %v", name, args)
				},
			},
			ServiceCtl: func(args ...string) error {
				ctlCalls = append(ctlCalls, slices.Clone(args))
				return nil
			},
		}

		lines, err := storeInstallOn(env, storePathFlags{}, unitDir, false)
		if err != nil {
			t.Fatalf("storeInstallOn(linux): %v", err)
		}
		if len(lines) == 0 {
			t.Fatalf("expected install output lines")
		}
		for _, unit := range []string{
			storePostgresService,
			storeBackupService,
			storeBackupTimer,
			storeRestoreVerifyService,
			storeRestoreVerifyTimer,
			storeBackupMaintainService,
			storeBackupMaintainTimer,
			storeBackupDrillService,
			storeBackupDrillTimer,
		} {
			if _, err := os.Stat(filepath.Join(unitDir, unit)); err != nil {
				t.Errorf("missing installed unit %s: %v", unit, err)
			}
		}
		dropInRaw, err := os.ReadFile(filepath.Join(unitDir, storePostgresService+".d", toolName+".conf"))
		if err != nil {
			t.Fatalf("read postgres drop-in: %v", err)
		}
		dropIn := string(dropInRaw)
		if !strings.Contains(dropIn, filepath.Join(binDir, "postgres")) {
			t.Errorf("drop-in missing resolved postgres bin:\n%s", dropIn)
		}
		if !strings.Contains(dropIn, "pg17") {
			t.Errorf("drop-in missing versioned pg17 PGDATA:\n%s", dropIn)
		}
		if !strings.Contains(dropIn, "unix_socket_directories=%t/qm-pg") {
			t.Errorf("drop-in should keep %%t/qm-pg when socket-dir not overridden:\n%s", dropIn)
		}

		for _, helper := range []struct{ svc, subcmd string }{
			{storeBackupService, "backup"},
			{storeRestoreVerifyService, "restore-verify"},
			{storeBackupMaintainService, "backup-maintain"},
			{storeBackupDrillService, "backup-drill"},
		} {
			hRaw, err := os.ReadFile(filepath.Join(unitDir, helper.svc+".d", toolName+".conf"))
			if err != nil {
				t.Fatalf("read %s drop-in: %v", helper.svc, err)
			}
			hStr := string(hRaw)
			if strings.Contains(hStr, "Environment=PGDATA=") {
				t.Errorf("%s drop-in should not set unused PGDATA env:\n%s", helper.svc, hStr)
			}
			if !strings.Contains(hStr, "ExecStart=\nExecStart="+qmBin+" store "+helper.subcmd) {
				t.Errorf("%s drop-in missing ExecStart override:\n%s", helper.svc, hStr)
			}
			if !strings.Contains(hStr, "--socket-dir %t/qm-pg") || !strings.Contains(hStr, "--database quartermaster --port 5432") {
				t.Errorf("%s drop-in missing default flags:\n%s", helper.svc, hStr)
			}
		}

		// Re-install with custom paths, database, port, and env vars; verify all drop-ins propagate them.
		customEnv := env
		customEnv.Platform.getenv = fakeEnv(map[string]string{
			"XDG_RUNTIME_DIR":          "/run/user/1000",
			"QUARTERMASTER_CONFIG_DIR": "/srv/qm/cfg",
			"QUARTERMASTER_STATE_DIR":  "/srv/qm/state",
		})
		customFlags := storePathFlags{
			dataDir:   filepath.Join(tmp, "custom-data"),
			pgData:    filepath.Join(tmp, "custom-data", "pg17-custom"),
			configDir: filepath.Join(tmp, "custom-cfg"),
			backupDir: filepath.Join(tmp, "custom-bak"),
			socketDir: "/tmp/qm-custom-sock",
			database:  "custom_db",
			port:      55432,
		}
		if _, err := storeInstallOn(customEnv, customFlags, unitDir, true); err != nil {
			t.Fatalf("storeInstallOn(linux custom): %v", err)
		}
		for _, helper := range []struct{ svc, subcmd string }{
			{storeBackupService, "backup"},
			{storeRestoreVerifyService, "restore-verify"},
			{storeBackupMaintainService, "backup-maintain"},
			{storeBackupDrillService, "backup-drill"},
		} {
			hRaw, err := os.ReadFile(filepath.Join(unitDir, helper.svc+".d", toolName+".conf"))
			if err != nil {
				t.Fatalf("read custom %s drop-in: %v", helper.svc, err)
			}
			hStr := string(hRaw)
			for _, wantSub := range []string{
				"Environment=QUARTERMASTER_CONFIG_DIR=/srv/qm/cfg",
				"Environment=QUARTERMASTER_STATE_DIR=/srv/qm/state",
				"--data-dir " + customFlags.dataDir,
				"--pgdata " + customFlags.pgData,
				"--config-dir " + customFlags.configDir,
				"--backup-dir " + customFlags.backupDir,
				"--socket-dir " + customFlags.socketDir,
				"--database custom_db",
				"--port 55432",
			} {
				if !strings.Contains(hStr, wantSub) {
					t.Errorf("custom %s drop-in missing %q:\n%s", helper.svc, wantSub, hStr)
				}
			}
		}

		wantCalls := [][]string{
			{"daemon-reload"},
			{"enable", "--now", storePostgresService},
			{"enable", "--now", storeBackupTimer},
			{"enable", "--now", storeRestoreVerifyTimer},
			{"enable", "--now", storeBackupMaintainTimer},
			{"enable", "--now", storeBackupDrillTimer},
			{"daemon-reload"},
		}
		if !slices.EqualFunc(ctlCalls, wantCalls, slices.Equal) {
			t.Errorf("systemctl calls = %v, want %v", ctlCalls, wantCalls)
		}

		ctlCalls = nil
		if _, err := storeUninstallOn(env, unitDir); err != nil {
			t.Fatalf("storeUninstallOn(linux): %v", err)
		}
		for _, unit := range []string{storePostgresService, storeBackupTimer, storeRestoreVerifyTimer, storeBackupMaintainTimer, storeBackupMaintainService, storeBackupDrillTimer, storeBackupDrillService} {
			if _, err := os.Stat(filepath.Join(unitDir, unit)); !os.IsNotExist(err) {
				t.Errorf("unit %s still present after uninstall", unit)
			}
		}
		wantUninstall := [][]string{
			{"disable", "--now", storeBackupDrillTimer},
			{"disable", "--now", storeBackupMaintainTimer},
			{"disable", "--now", storeRestoreVerifyTimer},
			{"disable", "--now", storeBackupTimer},
			{"disable", "--now", storePostgresService},
			{"daemon-reload"},
		}
		if !slices.EqualFunc(ctlCalls, wantUninstall, slices.Equal) {
			t.Errorf("uninstall systemctl calls = %v, want %v", ctlCalls, wantUninstall)
		}
	})

	t.Run("darwin launchd plists install and uninstall", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		binDir := makeFakePGBins(t, tmp)
		qmBin := filepath.Join(home, ".local", "bin", toolName)
		if err := os.MkdirAll(filepath.Dir(qmBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(qmBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		launchDir := filepath.Join(tmp, "LaunchAgents")

		var ctlCalls [][]string
		env := storeOpsEnv{
			Platform: platformEnv{
				goos:    "darwin",
				homeDir: func() (string, error) { return home, nil },
				getuid:  func() int { return 501 },
				getenv: fakeEnv(map[string]string{
					"QUARTERMASTER_CONFIG_DIR": "/Users/alice/qm-cfg",
					"QUARTERMASTER_STATE_DIR":  "/Users/alice/qm-state",
				}),
				lookPath: func(name string) (string, error) {
					cand := filepath.Join(binDir, name)
					if _, err := os.Stat(cand); err == nil {
						return cand, nil
					}
					return "", exec.ErrNotFound
				},
				runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
					switch filepath.Base(name) {
					case "postgres":
						return []byte("postgres (PostgreSQL) 18.7\n"), nil
					case "pg_config":
						return []byte("'--with-zstd'\n"), nil
					}
					return nil, fmt.Errorf("unexpected cmd %s %v", name, args)
				},
			},
			ServiceCtl: func(args ...string) error {
				ctlCalls = append(ctlCalls, slices.Clone(args))
				return nil
			},
		}

		customDarwinFlags := storePathFlags{
			dataDir:   filepath.Join(tmp, "mac-data"),
			pgData:    filepath.Join(tmp, "mac-data", "pg18-custom"),
			configDir: filepath.Join(tmp, "mac-cfg"),
			backupDir: filepath.Join(tmp, "mac-bak"),
			socketDir: "/tmp/qm-mac-sock",
			database:  "mac_db",
			port:      55433,
		}
		if _, err := storeInstallOn(env, customDarwinFlags, launchDir, false); err != nil {
			t.Fatalf("storeInstallOn(darwin): %v", err)
		}

		assertFlagPair := func(t *testing.T, args []string, flagName, wantVal string) {
			t.Helper()
			idx := slices.Index(args, flagName)
			if idx < 0 || idx+1 >= len(args) || args[idx+1] != wantVal {
				t.Errorf("ProgramArguments %v missing %s %s", args, flagName, wantVal)
			}
		}

		pgPlistRaw, err := os.ReadFile(filepath.Join(launchDir, launchdPostgresLabel+".plist"))
		if err != nil {
			t.Fatalf("read postgres plist: %v", err)
		}
		pgDict := parsePlistDict(t, pgPlistRaw)
		if pgDict["Label"] != launchdPostgresLabel {
			t.Errorf("Label = %v", pgDict["Label"])
		}
		if pgDict["RunAtLoad"] != true {
			t.Errorf("RunAtLoad = %v, want true", pgDict["RunAtLoad"])
		}
		if pgDict["Umask"] != 63 {
			t.Errorf("Umask = %v, want 63 (0077)", pgDict["Umask"])
		}
		if pgDict["ExitTimeOut"] != 30 {
			t.Errorf("ExitTimeOut = %v, want 30", pgDict["ExitTimeOut"])
		}
		progArgs, _ := pgDict["ProgramArguments"].([]string)
		if len(progArgs) < 4 || progArgs[0] != qmBin || progArgs[1] != "store" || progArgs[2] != "serve" {
			t.Errorf("ProgramArguments = %v", progArgs)
		}
		assertFlagPair(t, progArgs, "--port", "55433")
		assertFlagPair(t, progArgs, "--database", "mac_db")
		assertFlagPair(t, progArgs, "--pgdata", customDarwinFlags.pgData)
		assertFlagPair(t, progArgs, "--socket-dir", customDarwinFlags.socketDir)
		pgEnvVars, _ := pgDict["EnvironmentVariables"].(map[string]any)
		if pgEnvVars["QUARTERMASTER_CONFIG_DIR"] != "/Users/alice/qm-cfg" || pgEnvVars["QUARTERMASTER_STATE_DIR"] != "/Users/alice/qm-state" {
			t.Errorf("postgres plist EnvironmentVariables = %+v", pgEnvVars)
		}

		bakRaw, err := os.ReadFile(filepath.Join(launchDir, launchdPostgresBackupLabel+".plist"))
		if err != nil {
			t.Fatalf("read backup plist: %v", err)
		}
		bakDict := parsePlistDict(t, bakRaw)
		bakSched, _ := bakDict["StartCalendarInterval"].(map[string]any)
		if bakSched["Hour"] != 3 || bakSched["Minute"] != 30 {
			t.Errorf("backup StartCalendarInterval = %+v", bakSched)
		}
		bakArgs, _ := bakDict["ProgramArguments"].([]string)
		assertFlagPair(t, bakArgs, "--data-dir", customDarwinFlags.dataDir)
		assertFlagPair(t, bakArgs, "--pgdata", customDarwinFlags.pgData)
		assertFlagPair(t, bakArgs, "--config-dir", customDarwinFlags.configDir)
		assertFlagPair(t, bakArgs, "--backup-dir", customDarwinFlags.backupDir)
		assertFlagPair(t, bakArgs, "--socket-dir", customDarwinFlags.socketDir)
		assertFlagPair(t, bakArgs, "--database", "mac_db")
		assertFlagPair(t, bakArgs, "--port", "55433")
		bakEnvVars, _ := bakDict["EnvironmentVariables"].(map[string]any)
		if bakEnvVars["QUARTERMASTER_CONFIG_DIR"] != "/Users/alice/qm-cfg" || bakEnvVars["QUARTERMASTER_STATE_DIR"] != "/Users/alice/qm-state" {
			t.Errorf("backup plist EnvironmentVariables = %+v", bakEnvVars)
		}

		rvRaw, err := os.ReadFile(filepath.Join(launchDir, launchdPostgresRestoreVerifyLabel+".plist"))
		if err != nil {
			t.Fatalf("read restore-verify plist: %v", err)
		}
		rvDict := parsePlistDict(t, rvRaw)
		rvSched, _ := rvDict["StartCalendarInterval"].(map[string]any)
		if rvSched["Weekday"] != 0 || rvSched["Hour"] != 4 || rvSched["Minute"] != 15 {
			t.Errorf("restore-verify StartCalendarInterval = %+v", rvSched)
		}
		rvArgs, _ := rvDict["ProgramArguments"].([]string)
		assertFlagPair(t, rvArgs, "--data-dir", customDarwinFlags.dataDir)
		assertFlagPair(t, rvArgs, "--backup-dir", customDarwinFlags.backupDir)
		assertFlagPair(t, rvArgs, "--socket-dir", customDarwinFlags.socketDir)
		assertFlagPair(t, rvArgs, "--database", "mac_db")
		assertFlagPair(t, rvArgs, "--port", "55433")
		rvEnvVars, _ := rvDict["EnvironmentVariables"].(map[string]any)
		if rvEnvVars["QUARTERMASTER_CONFIG_DIR"] != "/Users/alice/qm-cfg" || rvEnvVars["QUARTERMASTER_STATE_DIR"] != "/Users/alice/qm-state" {
			t.Errorf("restore-verify plist EnvironmentVariables = %+v", rvEnvVars)
		}

		for _, tc := range []struct{ label, subcmd string }{
			{launchdPostgresBackupMaintainLabel, "backup-maintain"},
			{launchdPostgresBackupDrillLabel, "backup-drill"},
		} {
			raw, err := os.ReadFile(filepath.Join(launchDir, tc.label+".plist"))
			if err != nil {
				t.Fatalf("read %s plist: %v", tc.subcmd, err)
			}
			dict := parsePlistDict(t, raw)
			args, _ := dict["ProgramArguments"].([]string)
			if !slices.Contains(args, tc.subcmd) {
				t.Errorf("%s plist arguments = %v", tc.subcmd, args)
			}
			assertFlagPair(t, args, "--backup-dir", customDarwinFlags.backupDir)
			if dict["StartCalendarInterval"] == nil {
				t.Errorf("%s plist has no schedule", tc.subcmd)
			}
		}
		if len(ctlCalls) != 10 {
			t.Fatalf("expected 10 launchctl calls (bootout+bootstrap x 5), got %d: %v", len(ctlCalls), ctlCalls)
		}

		ctlCalls = nil
		if _, err := storeUninstallOn(env, launchDir); err != nil {
			t.Fatalf("storeUninstallOn(darwin): %v", err)
		}
		for _, label := range []string{launchdPostgresLabel, launchdPostgresBackupLabel, launchdPostgresRestoreVerifyLabel, launchdPostgresBackupMaintainLabel, launchdPostgresBackupDrillLabel} {
			if _, err := os.Stat(filepath.Join(launchDir, label+".plist")); !os.IsNotExist(err) {
				t.Errorf("plist %s still exists after uninstall", label)
			}
		}
	})
}

func TestStoreInstallTailnetBootGuidance(t *testing.T) {
	makeInstallEnv := func(t *testing.T, goos string) (storeOpsEnv, storePathFlags, storePaths, string) {
		t.Helper()
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		binDir := filepath.Join(tmp, "pgbin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"postgres", "initdb", "pg_ctl", "pg_dump", "pg_restore", "psql", "pg_isready", "pg_config"} {
			if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		qmBin := filepath.Join(home, ".local", "bin", toolName)
		if err := os.MkdirAll(filepath.Dir(qmBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(qmBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		svcDir := filepath.Join(tmp, "services")
		plat := platformEnv{
			goos:    goos,
			homeDir: func() (string, error) { return home, nil },
			getuid:  os.Getuid,
			getenv:  fakeEnv(map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"}),
			lookPath: func(name string) (string, error) {
				cand := filepath.Join(binDir, name)
				if _, err := os.Stat(cand); err == nil {
					return cand, nil
				}
				return "", exec.ErrNotFound
			},
			runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
				switch filepath.Base(name) {
				case "postgres":
					return []byte("postgres (PostgreSQL) 18.7\n"), nil
				case "pg_config":
					return []byte("'--with-zstd'\n"), nil
				}
				return nil, fmt.Errorf("unexpected cmd %s %v", name, args)
			},
		}
		flags := storePathFlags{
			dataDir:   filepath.Join(tmp, "data"),
			configDir: filepath.Join(tmp, "cfg"),
			backupDir: filepath.Join(tmp, "bak"),
			socketDir: "/tmp/qm-install-test",
		}
		paths, err := resolveStorePathsOn(plat, flags, 18)
		if err != nil {
			t.Fatal(err)
		}
		env := storeOpsEnv{
			Platform:   plat,
			Stdout:     &bytes.Buffer{},
			Stderr:     &bytes.Buffer{},
			ServiceCtl: func(...string) error { return nil },
		}
		return env, flags, paths, svcDir
	}

	t.Run("linux before and after remote TLS enabled", func(t *testing.T) {
		env, flags, paths, svcDir := makeInstallEnv(t, "linux")
		lines, err := storeInstallOn(env, flags, svcDir, true)
		if err != nil {
			t.Fatalf("storeInstallOn(linux): %v", err)
		}
		joined := strings.Join(lines, "\n")
		for _, want := range []string{"tailscaled", "net.ipv4.ip_nonlocal_bind", "net.ipv6.ip_nonlocal_bind", "store tls disable"} {
			if !strings.Contains(joined, want) {
				t.Errorf("linux install output missing %q:\n%s", want, joined)
			}
		}

		if err := ensureStorePrivateDir(paths.CertsDir(), os.Getuid()); err != nil {
			t.Fatal(err)
		}
		if err := saveStoreTLSState(paths, storeTLSState{
			Remote: &storeTLSRemote{Listen: []string{"100.64.1.2", "fd7a:115c:a1e0::2"}},
		}); err != nil {
			t.Fatal(err)
		}
		lines, err = storeInstallOn(env, flags, svcDir, true)
		if err != nil {
			t.Fatalf("storeInstallOn(linux with remote TLS): %v", err)
		}
		joined = strings.Join(lines, "\n")
		for _, want := range []string{"remote worker hosts are enabled (100.64.1.2, fd7a:115c:a1e0::2)", "tailscaled", "net.ipv4.ip_nonlocal_bind"} {
			if !strings.Contains(joined, want) {
				t.Errorf("linux enabled install output missing %q:\n%s", want, joined)
			}
		}

		// Also verify storeInstallCmd text and --json carry the note.
		var textOut bytes.Buffer
		cmdEnv := env
		cmdEnv.Stdout = &textOut
		if err := storeInstallCmd(cmdEnv, []string{
			"--no-start",
			"--data-dir", flags.dataDir,
			"--config-dir", flags.configDir,
			"--backup-dir", flags.backupDir,
			"--socket-dir", flags.socketDir,
		}); err != nil {
			t.Fatalf("storeInstallCmd text: %v", err)
		}
		if !strings.Contains(textOut.String(), "net.ipv4.ip_nonlocal_bind") || !strings.Contains(textOut.String(), "tailscaled") {
			t.Errorf("storeInstallCmd text missing Tailnet-at-boot guidance:\n%s", textOut.String())
		}

		var jsonOut bytes.Buffer
		cmdEnv.Stdout = &jsonOut
		if err := storeInstallCmd(cmdEnv, []string{
			"--no-start", "--json",
			"--data-dir", flags.dataDir,
			"--config-dir", flags.configDir,
			"--backup-dir", flags.backupDir,
			"--socket-dir", flags.socketDir,
		}); err != nil {
			t.Fatalf("storeInstallCmd json: %v", err)
		}
		var payload struct {
			OK      bool     `json:"ok"`
			Actions []string `json:"actions"`
		}
		if err := json.Unmarshal(jsonOut.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal store install --json: %v\n%s", err, jsonOut.String())
		}
		if !payload.OK || !strings.Contains(strings.Join(payload.Actions, "\n"), "net.ipv4.ip_nonlocal_bind") {
			t.Errorf("store install --json missing Tailnet-at-boot guidance: %+v", payload)
		}
	})

	t.Run("darwin omits Linux sysctl", func(t *testing.T) {
		env, flags, paths, svcDir := makeInstallEnv(t, "darwin")
		if err := ensureStorePrivateDir(paths.CertsDir(), os.Getuid()); err != nil {
			t.Fatal(err)
		}
		if err := saveStoreTLSState(paths, storeTLSState{
			Remote: &storeTLSRemote{Listen: []string{"100.64.1.2"}},
		}); err != nil {
			t.Fatal(err)
		}
		lines, err := storeInstallOn(env, flags, svcDir, true)
		if err != nil {
			t.Fatalf("storeInstallOn(darwin): %v", err)
		}
		joined := strings.Join(lines, "\n")
		if !strings.Contains(joined, "tailscaled") || !strings.Contains(joined, "100.64.1.2") {
			t.Errorf("darwin install output missing Tailnet guidance:\n%s", joined)
		}
		if strings.Contains(joined, "net.ipv4.ip_nonlocal_bind") {
			t.Errorf("darwin install output should not mention Linux sysctl:\n%s", joined)
		}
	})
}

func TestStoreEvaluateDurability(t *testing.T) {
	baseSnap := storeDurabilitySnapshot{
		FSync:             "on",
		SynchronousCommit: "on",
		FullPageWrites:    "on",
		DataChecksums:     "on",
		ServerVersionNum:  180007,
		ServerVersion:     "18.7",
		ListenAddresses:   "",
		DataDirectory:     "/var/lib/qm/pg18",
		DatabaseComment:   storeIdentityCommentPrefix + "qm-abc123",
	}
	basePolicy := storeDurabilityPolicy{
		ExpectedPGData:         "/var/lib/qm/pg18",
		ExpectedInstallationID: "qm-abc123",
	}

	allOK := func(checks []storeCheckResult) bool {
		for _, c := range checks {
			if !c.OK {
				return false
			}
		}
		return true
	}
	failedNames := func(checks []storeCheckResult) []string {
		var out []string
		for _, c := range checks {
			if !c.OK {
				out = append(out, c.Name)
			}
		}
		return out
	}

	if checks := evaluateStoreDurability(baseSnap, basePolicy); !allOK(checks) {
		t.Fatalf("baseline snapshot failed: %v", failedNames(checks))
	}

	for _, sc := range []string{"remote_write", "remote_apply"} {
		s := baseSnap
		s.SynchronousCommit = sc
		if checks := evaluateStoreDurability(s, basePolicy); !allOK(checks) {
			t.Errorf("synchronous_commit=%s should pass, failed: %v", sc, failedNames(checks))
		}
	}

	// Explicit non-wildcard Tailnet bind addresses pass.
	sTailnet := baseSnap
	sTailnet.ListenAddresses = "100.64.0.10, fd7a:115c:a1e0::10"
	if checks := evaluateStoreDurability(sTailnet, basePolicy); !allOK(checks) {
		t.Errorf("explicit Tailnet listen_addresses should pass, failed: %v", failedNames(checks))
	}

	// qm_core.store_identity table row passes when readable, valid, and matching.
	sIdent := baseSnap
	sIdent.DatabaseComment = ""
	sIdent.HasStoreIdentity = true
	sIdent.CanReadStoreIdentity = true
	sIdent.IdentityRowCount = 1
	sIdent.IdentityID = "qm-abc123"
	if checks := evaluateStoreDurability(sIdent, storeDurabilityPolicy{
		ExpectedPGData:         "/var/lib/qm/pg18",
		ExpectedInstallationID: "qm-abc123",
		RequireIdentityTable:   true,
	}); !allOK(checks) {
		t.Errorf("valid qm_core.store_identity should pass, failed: %v", failedNames(checks))
	}

	// Unprivileged role (e.g. qm_readonly) without SELECT on qm_core.store_identity
	// falls back cleanly to database_comment when RequireIdentityTable is false.
	sReadonly := baseSnap
	sReadonly.HasStoreIdentity = true
	sReadonly.CanReadStoreIdentity = false
	sReadonly.CurrentUser = "qm_readonly"
	if checks := evaluateStoreDurability(sReadonly, basePolicy); !allOK(checks) {
		t.Errorf("qm_readonly fallback to database_comment should pass, failed: %v", failedNames(checks))
	}

	negCases := []struct {
		name   string
		mutate func(*storeDurabilitySnapshot, *storeDurabilityPolicy)
		fail   string
	}{
		{"fsync off", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) { s.FSync = "off" }, "fsync"},
		{"synchronous_commit off", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) { s.SynchronousCommit = "off" }, "synchronous_commit"},
		{"synchronous_commit local", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) { s.SynchronousCommit = "local" }, "synchronous_commit"},
		{"full_page_writes off", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) { s.FullPageWrites = "off" }, "full_page_writes"},
		{"data_checksums off", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) { s.DataChecksums = "off" }, "data_checksums"},
		{"pg 15 too old", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) { s.ServerVersionNum = 150009 }, "server_version"},
		{"wildcard star", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) { s.ListenAddresses = "*" }, "listen_addresses"},
		{"wildcard 0.0.0.0", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) { s.ListenAddresses = "100.64.0.1, 0.0.0.0" }, "listen_addresses"},
		{"wildcard ipv6 ::0", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) { s.ListenAddresses = "::0" }, "listen_addresses"},
		{"foreign data_directory", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) {
			s.DataDirectory = "/var/lib/postgres/foreign"
		}, "data_directory"},
		{"missing ownership marker", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) { s.DatabaseComment = "" }, "store_identity"},
		{"mismatched installation_id", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) {
			s.DatabaseComment = storeIdentityCommentPrefix + "qm-other"
		}, "store_identity"},
		{"require store_identity table missing", func(_ *storeDurabilitySnapshot, p *storeDurabilityPolicy) { p.RequireIdentityTable = true }, "store_identity"},
		{"empty store_identity table", func(s *storeDurabilitySnapshot, _ *storeDurabilityPolicy) {
			s.HasStoreIdentity = true
			s.CanReadStoreIdentity = true
			s.IdentityRowCount = 0
		}, "store_identity"},
		{"require store_identity without privilege", func(s *storeDurabilitySnapshot, p *storeDurabilityPolicy) {
			s.HasStoreIdentity = true
			s.CanReadStoreIdentity = false
			s.CurrentUser = "qm_readonly"
			p.RequireIdentityTable = true
		}, "store_identity"},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			s := baseSnap
			p := basePolicy
			tc.mutate(&s, &p)
			failed := failedNames(evaluateStoreDurability(s, p))
			if !slices.Contains(failed, tc.fail) {
				t.Errorf("expected %q to fail, got failed=%v", tc.fail, failed)
			}
		})
	}
}

func TestStoreBackupRetentionPruning(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Create 35 consecutive daily backups (spanning > 5 ISO weeks), 5 pre-migration
	// backups, 1 custom operator tag, 1 in-progress .tmp file, and 1 unrelated file.
	baseDay := time.Date(2026, 12, 10, 3, 30, 0, 0, time.UTC)
	var regular []string
	for i := 0; i < 35; i++ {
		ts := baseDay.AddDate(0, 0, -i).Format("2006-01-02T15-04-05Z")
		name := fmt.Sprintf("quartermaster-%s.dump", ts)
		regular = append(regular, name)
	}
	// Also add an older same-day archive on day 0 (should be pruned in favor of newer day 0).
	sameDayOlder := "quartermaster-2026-12-10T01-00-00Z.dump"
	regular = append(regular, sameDayOlder)

	preMigs := []string{
		"quartermaster-2026-12-10T02-00-00Z-pre-pg18.dump",
		"quartermaster-2026-12-09T02-00-00Z-pre-migration.dump",
		"quartermaster-2026-12-08T02-00-00Z-pre-migration.dump",
		"quartermaster-2026-12-07T02-00-00Z-pre-migration.dump",
		"quartermaster-2026-12-06T02-00-00Z-pre-migration.dump",
	}
	customTag := "quartermaster-2026-11-01T00-00-00Z-manual-snapshot.dump"
	dotTmp := ".quartermaster-2026-12-10T03-30-00Z.tmp"
	unrelated := "notes.txt"

	all := append([]string{}, regular...)
	all = append(all, preMigs...)
	all = append(all, customTag, dotTmp, unrelated)
	for _, n := range all {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(n, ".dump") {
			if err := os.WriteFile(p+".sha256", []byte("sha"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(backupParityManifestPath(p), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	pruned, err := pruneStoreBackups(dir, regular[0])
	if err != nil {
		t.Fatalf("pruneStoreBackups: %v", err)
	}
	if len(pruned) == 0 {
		t.Fatalf("expected old backups to be pruned")
	}

	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}

	// Newest 7 days must all be kept.
	for i := 0; i < 7; i++ {
		if !exists(regular[i]) || !exists(regular[i]+".sha256") || !exists(backupParityManifestPath(regular[i])) {
			t.Errorf("daily backup %d (%s) should be kept with .sha256 and .parity.json", i, regular[i])
		}
	}
	// Earlier same-day duplicate on day 0 must be pruned along with its .sha256 and .parity.json.
	if exists(sameDayOlder) || exists(sameDayOlder+".sha256") || exists(backupParityManifestPath(sameDayOlder)) {
		t.Errorf("same-day older archive %s should have been pruned", sameDayOlder)
	}
	// Last 3 pre-* backups kept; 4th & 5th pruned.
	for i := 0; i < 3; i++ {
		if !exists(preMigs[i]) || !exists(backupParityManifestPath(preMigs[i])) {
			t.Errorf("pre-migration backup %s should be kept", preMigs[i])
		}
	}
	for i := 3; i < len(preMigs); i++ {
		if exists(preMigs[i]) || exists(preMigs[i]+".sha256") || exists(backupParityManifestPath(preMigs[i])) {
			t.Errorf("old pre-migration backup %s should be pruned", preMigs[i])
		}
	}
	// Custom operator tag, dotfile tmp, and unrelated file must never be touched.
	for _, keep := range []string{customTag, dotTmp, unrelated} {
		if !exists(keep) {
			t.Errorf("file %s should not have been pruned", keep)
		}
	}
	// Distinct kept ISO weeks across remaining regular backups must be exactly 4.
	keptWeeks := map[string]bool{}
	keptRegular := 0
	for _, n := range regular {
		if exists(n) {
			keptRegular++
			pf, _ := parseBackupFileName(n)
			yr, wk := pf.timestamp.ISOWeek()
			keptWeeks[fmt.Sprintf("%04d-W%02d", yr, wk)] = true
		}
	}
	if len(keptWeeks) != storeRetentionWeekly {
		t.Errorf("kept ISO weeks = %d (%v), want %d", len(keptWeeks), keptWeeks, storeRetentionWeekly)
	}
	// 7 daily + up to 3 additional older weekly anchors <= 10 regular archives.
	if keptRegular < 7 || keptRegular > 10 {
		t.Errorf("kept regular archives = %d, expected between 7 and 10", keptRegular)
	}
}

func TestStoreScrubPGEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"HOME=/home/alice",
		"PGHOST=evil.example.com",
		"PGPORT=9999",
		"PGDATABASE=foreign",
		"PGUSER=postgres",
		"PGOPTIONS=-c fsync=off",
		"PGSERVICE=foreign",
		"PGDATA=/foreign/data",
		"XDG_RUNTIME_DIR=/run/user/1000",
	}
	got := scrubPGEnv(in, "PGDATA=/owned/pg18")
	gotMap := map[string]string{}
	for _, kv := range got {
		k, v, _ := strings.Cut(kv, "=")
		gotMap[k] = v
	}
	for _, banned := range []string{"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGOPTIONS", "PGSERVICE"} {
		if _, ok := gotMap[banned]; ok {
			t.Errorf("scrubPGEnv leaked %s", banned)
		}
	}
	if gotMap["PGDATA"] != "/owned/pg18" || gotMap["PATH"] != "/usr/bin" || gotMap["XDG_RUNTIME_DIR"] != "/run/user/1000" {
		t.Errorf("scrubPGEnv unexpected result: %+v", gotMap)
	}
}

func TestStoreCLIHelpAndNoRepoDispatch(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", filepath.Join(dir, "config"))
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv(layerEnv, "")
	t.Setenv(layerEnvLegacy, "")

	out := captureStdout(t, func() {
		if err := run([]string{"store", "help"}); err != nil {
			t.Fatalf("run(store help) without repo: %v", err)
		}
	})
	if !strings.Contains(out, "quartermaster store init") || !strings.Contains(out, "restore-verify") {
		t.Fatalf("unexpected store help output:\n%s", out)
	}

	// Layer-2 operator fence still applies to registered store command.
	t.Setenv(layerEnv, layerExec)
	if err := run([]string{"store", "doctor", "--by", "operator"}); !errors.Is(err, errLayer2Operator) {
		t.Fatalf("expected layer2OperatorFence error, got %v", err)
	}
}

// ============================================================================
// Real Ephemeral PostgreSQL Integration Tests
// ============================================================================

func requireLocalPostgres(t *testing.T) storeBinaries {
	t.Helper()
	bins, err := resolveStoreBinaries(context.Background(), defaultPlatform, "")
	if err != nil {
		t.Skipf("skipping ephemeral PostgreSQL integration test: %v", err)
	}
	return bins
}

type ephemeralPGFixture struct {
	root      string
	flags     storePathFlags
	paths     storePaths
	bins      storeBinaries
	stateDir  string
	configDir string
	logFile   string
}

func newEphemeralStoreFixture(t *testing.T) *ephemeralPGFixture {
	t.Helper()
	bins := requireLocalPostgres(t)
	root, err := trackedShortTempDir("qmt", storeDefaultPort)
	if err != nil {
		t.Fatalf("mkShortTempDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	stateDir := filepath.Join(root, "st")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	// Inject hostile ambient PG* vars to verify all store commands scrub them.
	t.Setenv("PGHOST", "/nonexistent/foreign-pg-socket")
	t.Setenv("PGPORT", "65432")
	t.Setenv("PGDATABASE", "foreign_db")
	t.Setenv("PGOPTIONS", "-c fsync=off")

	flags := storePathFlags{
		dataDir:   filepath.Join(root, "d"),
		configDir: filepath.Join(root, "c"),
		backupDir: filepath.Join(root, "b"),
		socketDir: filepath.Join(root, "s"),
		database:  storeDefaultDatabase,
		port:      storeDefaultPort,
	}
	paths, err := resolveStorePathsOn(defaultPlatform, flags, bins.Major)
	if err != nil {
		t.Fatalf("resolveStorePathsOn: %v", err)
	}
	return &ephemeralPGFixture{
		root:      root,
		flags:     flags,
		paths:     paths,
		bins:      bins,
		stateDir:  stateDir,
		configDir: flags.configDir,
		logFile:   filepath.Join(root, "pg.log"),
	}
}

func (f *ephemeralPGFixture) startPG(t *testing.T, extraOpts ...string) {
	t.Helper()
	if err := ensureStorePrivateDir(f.paths.SocketDir, os.Getuid()); err != nil {
		t.Fatalf("prepare socket dir: %v", err)
	}
	opts := []string{
		"-c", "config_file=" + f.paths.PostgreSQLConf(),
		"-c", "hba_file=" + f.paths.PGHBAConf(),
		"-c", "ident_file=" + f.paths.PGIdentConf(),
		"-c", "unix_socket_directories=" + f.paths.SocketDir,
		"-c", "port=" + strconv.Itoa(f.paths.Port),
		"-c", "shared_buffers=32MB",
	}
	opts = append(opts, extraOpts...)
	var optStr strings.Builder
	for i, o := range opts {
		if i > 0 {
			optStr.WriteByte(' ')
		}
		if strings.ContainsAny(o, " '\"") {
			optStr.WriteString(pgConfQuote(o))
		} else {
			optStr.WriteString(o)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := runPGCmd(ctx, nil, f.bins.PGCtl,
		"-D", f.paths.PGData, "-l", f.logFile, "-w", "-t", "30",
		"-o", optStr.String(), "start")
	if err != nil {
		logTail, _ := os.ReadFile(f.logFile)
		t.Fatalf("pg_ctl start failed: %v\nout: %s\nlog: %s", err, strings.TrimSpace(string(out)), strings.TrimSpace(string(logTail)))
	}
	t.Cleanup(func() {
		f.stopPG()
	})
}

func (f *ephemeralPGFixture) stopPG() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = runPGCmd(ctx, nil, f.bins.PGCtl, "-D", f.paths.PGData, "-m", "fast", "-w", "-t", "30", "stop")
}

func (f *ephemeralPGFixture) execSQL(t *testing.T, sql string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stdout, stderr, err := runPGCmdSplit(ctx, nil, sql, f.bins.PSQL,
		"-h", f.paths.SocketDir, "-p", strconv.Itoa(f.paths.Port), "-d", f.paths.Database,
		"-X", "-v", "ON_ERROR_STOP=1")
	if err != nil {
		t.Fatalf("psql failed: %v\nstderr: %s\nsql:\n%s", err, strings.TrimSpace(stderr), sql)
	}
	return stdout
}

func TestStoreIntegrationInitDoctorAndIdempotency(t *testing.T) {
	fx := newEphemeralStoreFixture(t)
	env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}

	res, err := storeInit(env, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	if !res.OK || res.AlreadyInit || !strings.HasPrefix(res.InstallationID, "qm-") {
		t.Fatalf("unexpected storeInit result: %+v", res)
	}

	// Verify strict 0700 directories and 0600 files.
	uid := os.Getuid()
	for _, d := range []string{fx.paths.DataDir, fx.paths.PGData, fx.paths.BackupDir, fx.paths.ConfigDir} {
		if err := checkStorePrivateDir(d, uid); err != nil {
			t.Errorf("dir permission check %s: %v", d, err)
		}
	}
	for _, f := range []string{
		fx.paths.PostgreSQLConf(),
		fx.paths.PGHBAConf(),
		fx.paths.PGIdentConf(),
		fx.paths.PGServiceConf(),
		fx.paths.ClusterMetaPath(),
	} {
		if err := checkStorePrivateFile(f, uid); err != nil {
			t.Errorf("file permission check %s: %v", f, err)
		}
	}

	// Doctor fails closed before server starts.
	stoppedRep, err := storeDoctor(env, fx.flags, "", false)
	if err != nil {
		t.Fatalf("storeDoctor(stopped) returned err: %v", err)
	}
	if stoppedRep.OK {
		t.Fatalf("storeDoctor should fail closed when postgres is not running")
	}

	// A cluster initialized without an archive still passes the local durability
	// checks, but the public doctor command must refuse media-loss readiness.
	fx.startPG(t)
	var docBuf bytes.Buffer
	docEnv := storeOpsEnv{Stdout: &docBuf, Stderr: &bytes.Buffer{}}
	if err := storeCmd(docEnv, []string{
		"doctor", "--json",
		"--data-dir", fx.flags.dataDir,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}); err == nil {
		t.Fatalf("store doctor --json accepted a cluster without archiving: %s", docBuf.String())
	}
	var docRep storeDoctorReport
	if err := json.Unmarshal(docBuf.Bytes(), &docRep); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v\n%s", err, docBuf.String())
	}
	if docRep.OK || docRep.Durability == nil || !hasFailedCheck(docRep.Checks, "wal_archive") {
		t.Fatalf("doctor did not report missing archiving: %+v", docRep)
	}
	if docRep.Durability.FSync != "on" || docRep.Durability.SynchronousCommit != "on" ||
		docRep.Durability.FullPageWrites != "on" || docRep.Durability.DataChecksums != "on" ||
		docRep.Durability.ServerVersionNum < storeMinPGVersionNum || docRep.Durability.ListenAddresses != "" {
		t.Fatalf("unexpected durability snapshot: %+v", docRep.Durability)
	}

	// Seed a row, re-run store init idempotently, and prove existing data & ID survive.
	fx.execSQL(t, `CREATE TABLE public.sentinel (id INT PRIMARY KEY, v TEXT NOT NULL); INSERT INTO public.sentinel VALUES (1, 'intact');`)
	reRes, err := storeInit(env, fx.flags, false)
	if err != nil {
		t.Fatalf("idempotent storeInit failed: %v", err)
	}
	if !reRes.AlreadyInit || reRes.InstallationID != res.InstallationID {
		t.Fatalf("idempotent storeInit unexpected result: %+v (want already_init, id=%s)", reRes, res.InstallationID)
	}
	if got := strings.TrimSpace(fx.execSQL(t, `SELECT v FROM public.sentinel WHERE id = 1;`)); !strings.Contains(got, "intact") {
		t.Fatalf("sentinel row missing after idempotent storeInit: %q", got)
	}

	// Deleting cluster.json on an existing initialized PGDATA recovers the
	// original installation_id instead of minting a mismatched random ID (both
	// while running and while stopped).
	if err := os.Remove(fx.paths.ClusterMetaPath()); err != nil {
		t.Fatal(err)
	}
	recRunning, err := storeInit(env, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit recovering cluster.json while running: %v", err)
	}
	if !recRunning.AlreadyInit || recRunning.InstallationID != res.InstallationID {
		t.Fatalf("recovered running installation_id = %q, want %q", recRunning.InstallationID, res.InstallationID)
	}
	if docAfter, derr := storeDoctor(env, fx.flags, "", false); derr != nil || !docAfter.OK {
		t.Fatalf("storeDoctor failed after running cluster.json recovery: err=%v rep=%+v", derr, docAfter)
	}

	// Relative path flags must resolve to absolute paths so libpq uses Unix
	// sockets and postmaster.pid / data_directory checks pass cleanly.
	t.Chdir(fx.root)
	relFlags := storePathFlags{
		dataDir:   "./d",
		configDir: "./c",
		backupDir: "./b",
		socketDir: "./s",
		database:  fx.flags.database,
		port:      fx.flags.port,
	}
	if relRep, rerr := storeDoctor(env, relFlags, "", false); rerr != nil || !relRep.OK {
		t.Fatalf("storeDoctor with relative path flags failed: err=%v rep=%+v", rerr, relRep)
	}
	relBak, rberr := storeBackup(env, relFlags, "", "", false)
	if rberr != nil || !relBak.OK {
		t.Fatalf("storeBackup with relative path flags failed: err=%v res=%+v", rberr, relBak)
	}
	relArchiveArg := filepath.Join(".", "b", filepath.Base(relBak.Archive))
	if relRV, rvErr := storeRestoreVerify(env, relFlags, relArchiveArg, false, false); rvErr != nil || !relRV.OK {
		t.Fatalf("storeRestoreVerify with relative path flags failed: err=%v res=%+v", rvErr, relRV)
	}

	// Loosening postgresql.conf to 0644 makes doctor fail closed.
	if err := os.Chmod(fx.paths.PostgreSQLConf(), 0o644); err != nil {
		t.Fatal(err)
	}
	badPermRep, _ := storeDoctor(env, fx.flags, "", false)
	if badPermRep.OK {
		t.Fatalf("storeDoctor should fail closed when postgresql.conf has mode 0644")
	}
	if err := os.Chmod(fx.paths.PostgreSQLConf(), 0o600); err != nil {
		t.Fatal(err)
	}

	// Also verify cluster.json recovery when PGDATA is cleanly stopped.
	fx.stopPG()
	if err := os.Remove(fx.paths.ClusterMetaPath()); err != nil {
		t.Fatal(err)
	}
	recStopped, err := storeInit(env, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit recovering cluster.json while stopped: %v", err)
	}
	if !recStopped.AlreadyInit || recStopped.InstallationID != res.InstallationID {
		t.Fatalf("recovered stopped installation_id = %q, want %q", recStopped.InstallationID, res.InstallationID)
	}
}

func TestStoreIntegrationDurabilityAndForeignFailClosed(t *testing.T) {
	t.Run("fsync off fails closed in doctor and backup", func(t *testing.T) {
		fx := newEphemeralStoreFixture(t)
		env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
		if _, err := storeInit(env, fx.flags, false); err != nil {
			t.Fatalf("storeInit: %v", err)
		}
		fx.startPG(t, "-c", "fsync=off")

		rep, err := storeDoctor(env, fx.flags, "", false)
		if err != nil {
			t.Fatalf("storeDoctor err: %v", err)
		}
		if rep.OK {
			t.Fatalf("doctor must fail closed when fsync=off")
		}
		if !hasFailedCheck(rep.Checks, "fsync") {
			t.Fatalf("expected fsync check failure, got %+v", rep.Checks)
		}

		if _, berr := storeBackup(env, fx.flags, "", "", true); berr == nil {
			t.Fatalf("storeBackup must fail closed when fsync=off")
		}
		entries, _ := os.ReadDir(fx.paths.BackupDir)
		if len(entries) != 0 {
			t.Fatalf("failed backup left files behind: %v", entries)
		}
		sh, err := loadSourceHealth()
		if err != nil {
			t.Fatalf("loadSourceHealth: %v", err)
		}
		if sh.Sources[SourcePGBackup].State != SourceStateDegraded {
			t.Errorf("pg_backup health state = %q, want degraded", sh.Sources[SourcePGBackup].State)
		}
	})

	t.Run("synchronous_commit off fails closed", func(t *testing.T) {
		fx := newEphemeralStoreFixture(t)
		env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
		if _, err := storeInit(env, fx.flags, false); err != nil {
			t.Fatalf("storeInit: %v", err)
		}
		fx.startPG(t, "-c", "synchronous_commit=off")

		rep, _ := storeDoctor(env, fx.flags, "", false)
		if rep.OK || !hasFailedCheck(rep.Checks, "synchronous_commit") {
			t.Fatalf("expected synchronous_commit failure, got ok=%v checks=%+v", rep.OK, rep.Checks)
		}
	})

	t.Run("full_page_writes off fails closed", func(t *testing.T) {
		fx := newEphemeralStoreFixture(t)
		env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
		if _, err := storeInit(env, fx.flags, false); err != nil {
			t.Fatalf("storeInit: %v", err)
		}
		fx.startPG(t, "-c", "full_page_writes=off")

		rep, _ := storeDoctor(env, fx.flags, "", false)
		if rep.OK || !hasFailedCheck(rep.Checks, "full_page_writes") {
			t.Fatalf("expected full_page_writes failure, got ok=%v checks=%+v", rep.OK, rep.Checks)
		}
	})

	t.Run("data_checksums off fails closed in doctor and store init", func(t *testing.T) {
		fx := newEphemeralStoreFixture(t)
		env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
		if err := ensureStorePrivateDir(fx.paths.DataDir, os.Getuid()); err != nil {
			t.Fatal(err)
		}
		if err := ensureStorePrivateDir(fx.paths.PGData, os.Getuid()); err != nil {
			t.Fatal(err)
		}
		if err := ensureStorePrivateDir(fx.paths.ConfigDir, os.Getuid()); err != nil {
			t.Fatal(err)
		}
		if err := ensureStorePrivateDir(fx.paths.BackupDir, os.Getuid()); err != nil {
			t.Fatal(err)
		}
		out, err := runPGCmd(context.Background(), nil, fx.bins.InitDB,
			"--no-data-checksums", "--encoding=UTF8", "--locale=C.UTF-8",
			"--auth-local=peer", "--auth-host=reject", "--no-instructions",
			"-D", fx.paths.PGData)
		if err != nil {
			t.Fatalf("initdb --no-data-checksums: %v: %s", err, strings.TrimSpace(string(out)))
		}
		// store init refuses existing PGDATA with data_checksums disabled.
		if _, ierr := storeInit(env, fx.flags, false); ierr == nil {
			t.Fatalf("storeInit must fail closed on existing PGDATA without data_checksums")
		}

		osUser, _ := defaultStoreCurrentUser()
		if err := writeStorePrivateFile(fx.paths.PostgreSQLConf(), []byte(renderPostgreSQLConf(fx.paths, fx.bins.Zstd))); err != nil {
			t.Fatal(err)
		}
		if err := writeStorePrivateFile(fx.paths.PGHBAConf(), []byte(renderPGHBAConf(fx.paths.Database, osUser))); err != nil {
			t.Fatal(err)
		}
		if err := writeStorePrivateFile(fx.paths.PGIdentConf(), []byte(renderPGIdentConf(osUser))); err != nil {
			t.Fatal(err)
		}
		fx.startPG(t)
		if _, stderr, cerr := runPGCmdSplit(context.Background(), nil,
			"CREATE DATABASE quartermaster ENCODING 'UTF8';",
			fx.bins.PSQL, "-h", fx.paths.SocketDir, "-p", strconv.Itoa(fx.paths.Port),
			"-d", "postgres", "-X", "-v", "ON_ERROR_STOP=1"); cerr != nil {
			t.Fatalf("create db: %v: %s", cerr, stderr)
		}

		rep, _ := storeDoctor(env, fx.flags, "", false)
		if rep.OK || !hasFailedCheck(rep.Checks, "data_checksums") {
			t.Fatalf("expected data_checksums failure, got ok=%v checks=%+v", rep.OK, rep.Checks)
		}
	})

	t.Run("foreign unmarked fsync=on instance is rejected by doctor and backup", func(t *testing.T) {
		fx := newEphemeralStoreFixture(t)
		env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
		for _, d := range []string{fx.paths.DataDir, fx.paths.PGData, fx.paths.ConfigDir, fx.paths.BackupDir} {
			if err := ensureStorePrivateDir(d, os.Getuid()); err != nil {
				t.Fatal(err)
			}
		}
		out, err := runPGCmd(context.Background(), nil, fx.bins.InitDB,
			"--data-checksums", "--encoding=UTF8", "--locale=C.UTF-8",
			"--auth-local=peer", "--auth-host=reject", "--no-instructions",
			"-D", fx.paths.PGData)
		if err != nil {
			t.Fatalf("initdb foreign: %v: %s", err, strings.TrimSpace(string(out)))
		}
		osUser, _ := defaultStoreCurrentUser()
		_ = writeStorePrivateFile(fx.paths.PostgreSQLConf(), []byte(renderPostgreSQLConf(fx.paths, fx.bins.Zstd)))
		_ = writeStorePrivateFile(fx.paths.PGHBAConf(), []byte(renderPGHBAConf(fx.paths.Database, osUser)))
		_ = writeStorePrivateFile(fx.paths.PGIdentConf(), []byte(renderPGIdentConf(osUser)))
		fx.startPG(t)
		if _, stderr, cerr := runPGCmdSplit(context.Background(), nil,
			"CREATE DATABASE quartermaster ENCODING 'UTF8';",
			fx.bins.PSQL, "-h", fx.paths.SocketDir, "-p", strconv.Itoa(fx.paths.Port),
			"-d", "postgres", "-X", "-v", "ON_ERROR_STOP=1"); cerr != nil {
			t.Fatalf("create foreign db: %v: %s", cerr, stderr)
		}

		rep, _ := storeDoctor(env, fx.flags, "", false)
		if rep.OK || !hasFailedCheck(rep.Checks, "store_identity") {
			t.Fatalf("expected store_identity failure on foreign unmarked DB, got ok=%v checks=%+v", rep.OK, rep.Checks)
		}
		if _, berr := storeBackup(env, fx.flags, "", "", false); berr == nil {
			t.Fatalf("storeBackup must fail closed on foreign unmarked DB")
		}
		if _, ierr := storeInit(env, fx.flags, false); ierr == nil || !strings.Contains(ierr.Error(), "lacks Quartermaster ownership marker") {
			t.Fatalf("storeInit must fail closed on foreign unmarked PGDATA without cluster.json, got %v", ierr)
		}
	})
}

func TestStoreIntegrationBackupAndRestoreVerify(t *testing.T) {
	fx := newEphemeralStoreFixture(t)
	env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}

	initRes, err := storeInit(env, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	// Provision a representative subset of RFC schemas, roles, constraints,
	// qm_auth.commits hash chain, and qm_views.* to exercise EVERY restore-verify assertion.
	schemaSQL := fmt.Sprintf(`
DO $$
BEGIN
    CREATE ROLE qm_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION;
    CREATE ROLE qm_authority LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION;
    CREATE ROLE qm_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION;
    CREATE ROLE qm_worker LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION;
    CREATE ROLE qm_backup LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION;
    CREATE ROLE qm_readonly LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT;
END
$$;
ALTER ROLE qm_readonly SET default_transaction_read_only = on;
ALTER ROLE qm_readonly SET statement_timeout = '5s';
ALTER ROLE qm_readonly SET search_path = qm_views, pg_catalog;

CREATE SCHEMA qm_core AUTHORIZATION qm_owner;
CREATE SCHEMA qm_auth AUTHORIZATION qm_owner;
CREATE SCHEMA qm_views AUTHORIZATION qm_owner;

CREATE TABLE qm_core.store_identity (
    id SMALLINT PRIMARY KEY CHECK (id = 1),
    installation_id TEXT NOT NULL,
    history_lineage TEXT NOT NULL,
    schema_epoch BIGINT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE qm_core.store_identity OWNER TO qm_owner;
INSERT INTO qm_core.store_identity (id, installation_id, history_lineage)
VALUES (1, %s, 'lineage-1');

CREATE TABLE qm_core.schema_migrations (
    version INTEGER PRIMARY KEY,
    name TEXT NOT NULL,
    checksum_sha256 TEXT NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE qm_core.schema_migrations OWNER TO qm_owner;
INSERT INTO qm_core.schema_migrations (version, name, checksum_sha256)
VALUES (1, '001_init', repeat('a', 64));

CREATE TABLE qm_core.tasks (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('open','in_progress','blocked','needs_me','paused','closed'))
);
ALTER TABLE qm_core.tasks OWNER TO qm_owner;
INSERT INTO qm_core.tasks VALUES ('t-1', 'first task', 'open');

CREATE TABLE qm_core.task_notes (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id TEXT NOT NULL REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    body TEXT NOT NULL,
    UNIQUE (task_id, seq)
);
ALTER TABLE qm_core.task_notes OWNER TO qm_owner;
INSERT INTO qm_core.task_notes (task_id, seq, body) VALUES ('t-1', 1, 'hello');

CREATE TABLE qm_auth.installations (
    installation_id TEXT PRIMARY KEY,
    history_lineage TEXT NOT NULL,
    epoch BIGINT NOT NULL CHECK (epoch >= 0),
    mode TEXT NOT NULL,
    commit_pos BIGINT NOT NULL CHECK (commit_pos >= 0),
    state_root TEXT NOT NULL
);
ALTER TABLE qm_auth.installations OWNER TO qm_owner;
INSERT INTO qm_auth.installations VALUES (%s, 'lineage-1', 1, 'local_store', 3, 'root-3');

CREATE TABLE qm_auth.commits (
    installation_id TEXT NOT NULL REFERENCES qm_auth.installations(installation_id),
    commit_pos BIGINT NOT NULL CHECK (commit_pos >= 0),
    fence_term BIGINT NOT NULL,
    prev_state_root TEXT NOT NULL,
    new_state_root TEXT NOT NULL,
    operation TEXT NOT NULL,
    committed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (installation_id, commit_pos)
);
ALTER TABLE qm_auth.commits OWNER TO qm_owner;
INSERT INTO qm_auth.commits (installation_id, commit_pos, fence_term, prev_state_root, new_state_root, operation) VALUES
    (%s, 1, 1, 'root-0', 'root-1', 'op1'),
    (%s, 2, 1, 'root-1', 'root-2', 'op2'),
    (%s, 3, 1, 'root-2', 'root-3', 'op3');

CREATE VIEW qm_views.tasks_v WITH (security_barrier = true) AS
SELECT id, title, status FROM qm_core.tasks;
ALTER VIEW qm_views.tasks_v OWNER TO qm_owner;

REVOKE ALL ON SCHEMA public, qm_core, qm_auth FROM qm_readonly;
GRANT CONNECT ON DATABASE quartermaster TO qm_readonly;
GRANT USAGE ON SCHEMA qm_views TO qm_readonly;
GRANT SELECT ON ALL TABLES IN SCHEMA qm_views TO qm_readonly;

GRANT CONNECT ON DATABASE quartermaster TO qm_backup;
GRANT USAGE ON SCHEMA qm_core, qm_auth, qm_views TO qm_backup;
GRANT SELECT ON ALL TABLES IN SCHEMA qm_core, qm_auth, qm_views TO qm_backup;
GRANT SELECT ON ALL SEQUENCES IN SCHEMA qm_core, qm_auth TO qm_backup;
`, pgSQLString(initRes.InstallationID), pgSQLString(initRes.InstallationID),
		pgSQLString(initRes.InstallationID), pgSQLString(initRes.InstallationID), pgSQLString(initRes.InstallationID))
	fx.execSQL(t, schemaSQL)

	// Doctor with --require-identity must now pass against qm_core.store_identity.
	docRep, err := storeDoctor(env, fx.flags, "", true)
	if err != nil || !docRep.OK {
		t.Fatalf("storeDoctor(--require-identity) failed: err=%v rep=%+v", err, docRep)
	}

	// Doctor as unprivileged qm_readonly must NOT crash on to_regclass('qm_core.store_identity'):
	// without --require-identity it evaluates durability and falls back cleanly to database_comment;
	// with --require-identity it fails cleanly on store_identity rather than durability_query.
	roRep, err := storeDoctor(env, fx.flags, "qm_readonly", false)
	if err != nil || !roRep.OK {
		t.Fatalf("storeDoctor(--user qm_readonly) failed: err=%v rep=%+v", err, roRep)
	}
	roReqRep, err := storeDoctor(env, fx.flags, "qm_readonly", true)
	if err != nil {
		t.Fatalf("storeDoctor(--user qm_readonly --require-identity) err: %v", err)
	}
	if roReqRep.OK || hasFailedCheck(roReqRep.Checks, "durability_query") || !hasFailedCheck(roReqRep.Checks, "store_identity") {
		t.Fatalf("expected clean store_identity failure for qm_readonly --require-identity, got ok=%v checks=%+v", roReqRep.OK, roReqRep.Checks)
	}

	// Corrupt or empty cluster.json and mismatched PGDATA postmaster.pid must
	// fail closed in storeBackup (never silently falling back to expectedID="").
	origMeta, err := os.ReadFile(fx.paths.ClusterMetaPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(fx.paths.ClusterMetaPath(), []byte("{corrupt json")); err != nil {
		t.Fatal(err)
	}
	if _, berr := storeBackup(env, fx.flags, "", "", false); berr == nil || !strings.Contains(berr.Error(), "cluster metadata") {
		t.Fatalf("storeBackup must fail closed on corrupt cluster.json, got %v", berr)
	}
	if err := writeStorePrivateFile(fx.paths.ClusterMetaPath(), []byte(`{"version":1,"installation_id":""}`+"\n")); err != nil {
		t.Fatal(err)
	}
	if _, berr := storeBackup(env, fx.flags, "", "", false); berr == nil || !strings.Contains(berr.Error(), "empty installation_id") {
		t.Fatalf("storeBackup must fail closed on empty installation_id in cluster.json, got %v", berr)
	}
	if err := writeStorePrivateFile(fx.paths.ClusterMetaPath(), origMeta); err != nil {
		t.Fatal(err)
	}
	wrongPGFlags := fx.flags
	wrongPGFlags.pgData = filepath.Join(fx.root, "other-pgdata")
	if _, berr := storeBackup(env, wrongPGFlags, "", "", false); berr == nil || !strings.Contains(berr.Error(), "postmaster.pid") {
		t.Fatalf("storeBackup must fail closed when postmaster.pid does not match PGDATA, got %v", berr)
	}

	// Backup automatically uses qm_backup, writes 0600 dump + .sha256, and marks pg_backup healthy.
	bakRes, err := storeBackup(env, fx.flags, "", "", true)
	if err != nil {
		t.Fatalf("storeBackup: %v", err)
	}
	if !bakRes.OK || bakRes.User != "qm_backup" || bakRes.SizeBytes <= 0 {
		t.Fatalf("unexpected backup result: %+v", bakRes)
	}
	if err := checkStorePrivateFile(bakRes.Archive, os.Getuid()); err != nil {
		t.Errorf("backup archive permissions: %v", err)
	}
	if err := checkStorePrivateFile(bakRes.SHA256File, os.Getuid()); err != nil {
		t.Errorf("backup sha256 permissions: %v", err)
	}
	if err := checkStorePrivateFile(bakRes.ParityManifestFile, os.Getuid()); err != nil {
		t.Errorf("backup parity manifest permissions: %v", err)
	}
	if bakRes.ParityTables != 6 || bakRes.ParityRows != 8 || bakRes.ParityTablesSHA256 == "" {
		t.Errorf("unexpected backup parity stats: tables=%d rows=%d sha256=%q", bakRes.ParityTables, bakRes.ParityRows, bakRes.ParityTablesSHA256)
	}
	if entries, err := os.ReadDir(fx.paths.BackupDir); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				t.Errorf("stray staging file left in backup dir: %s", e.Name())
			}
		}
	}
	sh, err := loadSourceHealth()
	if err != nil || sh.Sources[SourcePGBackup].State != SourceStateHealthy {
		t.Fatalf("pg_backup health = %+v (err=%v), want healthy", sh.Sources[SourcePGBackup], err)
	}

	// Restore-verify passes all RFC 2.6 invariants against a fresh throwaway Postgres instance.
	rvRes, err := storeRestoreVerify(env, fx.flags, "", false, true)
	if err != nil || !rvRes.OK {
		t.Fatalf("storeRestoreVerify failed: err=%v res=%+v", err, rvRes)
	}
	if rvRes.LiveSchemaVersion == nil || *rvRes.LiveSchemaVersion != 1 ||
		rvRes.RestoredSchemaVersion == nil || *rvRes.RestoredSchemaVersion != 1 {
		t.Errorf("schema versions mismatch: live=%v restored=%v", rvRes.LiveSchemaVersion, rvRes.RestoredSchemaVersion)
	}
	if rvRes.ValidatedConstraints < 3 {
		t.Errorf("validated_constraints = %d, want >= 3", rvRes.ValidatedConstraints)
	}
	if rvRes.AuthCommitsChecked != 3 {
		t.Errorf("auth_commits_checked = %d, want 3", rvRes.AuthCommitsChecked)
	}
	if rvRes.ViewsChecked != 1 {
		t.Errorf("views_checked = %d, want 1", rvRes.ViewsChecked)
	}
	if rvRes.ParityTablesChecked != 6 || rvRes.ParityRowsChecked != 8 {
		t.Errorf("restore-verify parity stats = %d tables/%d rows, want 6/8", rvRes.ParityTablesChecked, rvRes.ParityRowsChecked)
	}
	sh, err = loadSourceHealth()
	if err != nil || sh.Sources[SourcePGRestoreVerify].State != SourceStateHealthy {
		t.Fatalf("pg_restore_verify health = %+v (err=%v), want healthy", sh.Sources[SourcePGRestoreVerify], err)
	}

	// Corrupted archive fails closed on SHA-256 verification and marks pg_restore_verify degraded.
	corruptArchive := filepath.Join(fx.paths.BackupDir, "corrupt.dump")
	rawArchive, err := os.ReadFile(bakRes.Archive)
	if err != nil {
		t.Fatal(err)
	}
	corrupted := slices.Clone(rawArchive)
	corrupted[len(corrupted)/2] ^= 0xff
	if err := writeStorePrivateFile(corruptArchive, corrupted); err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(corruptArchive+".sha256", []byte(fmt.Sprintf("%s  %s\n", bakRes.SHA256, filepath.Base(corruptArchive)))); err != nil {
		t.Fatal(err)
	}
	if _, cerr := storeRestoreVerify(env, fx.flags, corruptArchive, true, true); cerr == nil || !strings.Contains(cerr.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", cerr)
	}
	sh, _ = loadSourceHealth()
	if sh.Sources[SourcePGRestoreVerify].State != SourceStateDegraded {
		t.Errorf("pg_restore_verify should be degraded after sha256 failure, got %q", sh.Sources[SourcePGRestoreVerify].State)
	}
	_ = os.Remove(corruptArchive)
	_ = os.Remove(corruptArchive + ".sha256")

	// Live schema_migrations ahead of backup fails closed online, while --offline succeeds.
	fx.execSQL(t, `INSERT INTO qm_core.schema_migrations (version, name, checksum_sha256) VALUES (2, '002_next', repeat('b', 64));`)
	if _, merr := storeRestoreVerify(env, fx.flags, bakRes.Archive, false, false); merr == nil || !strings.Contains(merr.Error(), "schema_migrations head") {
		t.Fatalf("expected schema_migrations version drift failure, got %v", merr)
	}
	if offRes, oerr := storeRestoreVerify(env, fx.flags, bakRes.Archive, true, false); oerr != nil || !offRes.OK {
		t.Fatalf("offline restore-verify of valid v1 archive failed: err=%v res=%+v", oerr, offRes)
	}

	// Corrupt qm_auth.commits hash chain in live DB, take a new backup explicitly
	// as non-superuser qm_backup, and assert restore-verify catches the broken chain!
	fx.execSQL(t, `UPDATE qm_auth.commits SET prev_state_root = 'root-CORRUPT' WHERE commit_pos = 3;`)
	badChainBak, err := storeBackup(env, fx.flags, "pre-test", "qm_backup", false)
	if err != nil {
		t.Fatalf("backup as explicit qm_backup with broken chain: %v", err)
	}
	if badChainBak.User != "qm_backup" || badChainBak.Tag != "pre-test" {
		t.Errorf("unexpected tagged qm_backup result: %+v", badChainBak)
	}
	if _, chainErr := storeRestoreVerify(env, fx.flags, badChainBak.Archive, false, false); chainErr == nil || !strings.Contains(chainErr.Error(), "prev_state_root_mismatch") {
		t.Fatalf("expected auth hash chain failure, got %v", chainErr)
	}

	// Stopping live Postgres causes online restore-verify of a migrated archive to
	// fail closed (cannot verify live schema_migrations head), while --offline succeeds.
	fx.stopPG()
	if _, downErr := storeRestoreVerify(env, fx.flags, bakRes.Archive, false, false); downErr == nil || !strings.Contains(downErr.Error(), "live PostgreSQL unavailable") {
		t.Fatalf("expected online restore-verify to fail closed when live Postgres is down, got %v", downErr)
	}
	if offRes, oerr := storeRestoreVerify(env, fx.flags, bakRes.Archive, true, false); oerr != nil || !offRes.OK {
		t.Fatalf("offline restore-verify while live Postgres is stopped failed: err=%v res=%+v", oerr, offRes)
	}
}

func TestStoreIntegrationFastShutdownWithListen(t *testing.T) {
	runCase := func(t *testing.T, name string, startFn func(t *testing.T, fx *ephemeralPGFixture) (*exec.Cmd, syscall.Signal)) {
		t.Run(name, func(t *testing.T) {
			fx := newEphemeralStoreFixture(t)
			env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
			if _, err := storeInit(env, fx.flags, false); err != nil {
				t.Fatalf("storeInit: %v", err)
			}
			if err := ensureStorePrivateDir(fx.paths.SocketDir, os.Getuid()); err != nil {
				t.Fatal(err)
			}

			srvCmd, stopSig := startFn(t, fx)
			waitCh := make(chan error, 1)
			go func() { waitCh <- srvCmd.Wait() }()
			t.Cleanup(func() {
				if srvCmd.Process != nil {
					_ = srvCmd.Process.Signal(syscall.SIGKILL)
				}
			})

			// Wait until server is ready on its private Unix socket.
			deadline := time.Now().Add(15 * time.Second)
			for {
				if _, err := runPGCmd(context.Background(), nil, fx.bins.PGIsReady,
					"-h", fx.paths.SocketDir, "-p", strconv.Itoa(fx.paths.Port), "-d", fx.paths.Database); err == nil {
					break
				}
				select {
				case err := <-waitCh:
					t.Fatalf("server exited early before ready: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatalf("timed out waiting for postgres readiness on %s", fx.paths.SocketDir)
				}
				time.Sleep(50 * time.Millisecond)
			}

			// Open an active LISTEN client that stays connected (Smart Shutdown via SIGTERM
			// would hang indefinitely waiting for this session to disconnect).
			listenCmd := exec.Command(fx.bins.PSQL,
				"-h", fx.paths.SocketDir, "-p", strconv.Itoa(fx.paths.Port),
				"-d", fx.paths.Database, "-X", "-A", "-t",
				"-c", "LISTEN qm_events; SELECT 'listening'; SELECT pg_sleep(60);",
			)
			listenCmd.Env = scrubPGEnv(os.Environ())
			listenOut, err := listenCmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := listenCmd.Start(); err != nil {
				t.Fatalf("start LISTEN client: %v", err)
			}
			t.Cleanup(func() {
				if listenCmd.Process != nil {
					_ = listenCmd.Process.Kill()
				}
				_ = listenCmd.Wait()
			})

			// Wait until the LISTEN session is confirmed active in pg_stat_activity.
			listenDeadline := time.Now().Add(10 * time.Second)
			for {
				out, _, qerr := runPGCmdSplit(context.Background(), nil, "", fx.bins.PSQL,
					"-h", fx.paths.SocketDir, "-p", strconv.Itoa(fx.paths.Port),
					"-d", fx.paths.Database, "-X", "-A", "-t",
					"-c", "SELECT count(*) FROM pg_stat_activity WHERE query LIKE '%LISTEN qm_events%' AND pid <> pg_backend_pid();")
				if qerr == nil && strings.TrimSpace(out) != "" && strings.TrimSpace(out) != "0" {
					break
				}
				if time.Now().After(listenDeadline) {
					t.Fatalf("LISTEN client never became active in pg_stat_activity")
				}
				time.Sleep(50 * time.Millisecond)
			}
			go func() { _, _ = io.Copy(io.Discard, listenOut) }()

			// Deliver stop signal and assert clean fast shutdown (exit 0) well within 15s.
			startStop := time.Now()
			if err := srvCmd.Process.Signal(stopSig); err != nil {
				t.Fatalf("signal %v: %v", stopSig, err)
			}
			select {
			case err := <-waitCh:
				if err != nil {
					t.Fatalf("fast shutdown returned non-zero error: %v (elapsed %v)", err, time.Since(startStop))
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("postgres hung on %v with active LISTEN client (elapsed %v)", stopSig, time.Since(startStop))
			}

			// Clean shutdown removes postmaster.pid.
			if _, err := os.Stat(filepath.Join(fx.paths.PGData, "postmaster.pid")); !os.IsNotExist(err) {
				t.Errorf("postmaster.pid still exists after clean fast shutdown")
			}
		})
	}

	runCase(t, "direct postgres SIGINT fast shutdown", func(t *testing.T, fx *ephemeralPGFixture) (*exec.Cmd, syscall.Signal) {
		cmd := exec.Command(fx.bins.Postgres,
			"-D", fx.paths.PGData,
			"-c", "config_file="+fx.paths.PostgreSQLConf(),
			"-c", "hba_file="+fx.paths.PGHBAConf(),
			"-c", "ident_file="+fx.paths.PGIdentConf(),
			"-c", "unix_socket_directories="+fx.paths.SocketDir,
			"-c", "port="+strconv.Itoa(fx.paths.Port),
			"-c", "shared_buffers=32MB",
		)
		cmd.Env = scrubPGEnv(os.Environ(), "PGDATA="+fx.paths.PGData)
		if err := cmd.Start(); err != nil {
			t.Fatalf("start postgres: %v", err)
		}
		return cmd, syscall.SIGINT
	})

	runCase(t, "store serve translates SIGTERM to SIGINT fast shutdown", func(t *testing.T, fx *ephemeralPGFixture) (*exec.Cmd, syscall.Signal) {
		// Lower shared_buffers for fast ephemeral startup in test config.
		rawConf, err := os.ReadFile(fx.paths.PostgreSQLConf())
		if err != nil {
			t.Fatal(err)
		}
		if err := writeStorePrivateFile(fx.paths.PostgreSQLConf(), []byte(strings.ReplaceAll(string(rawConf), "shared_buffers = 256MB", "shared_buffers = 32MB"))); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0],
			"-test.run=^TestStoreServeHelperProcess$",
			"--",
			"--postgres-bin", fx.bins.Postgres,
			"--data-dir", fx.flags.dataDir,
			"--pgdata", fx.paths.PGData,
			"--config-dir", fx.flags.configDir,
			"--backup-dir", fx.flags.backupDir,
			"--socket-dir", fx.flags.socketDir,
			"--database", fx.flags.database,
			"--port", strconv.Itoa(fx.flags.port),
		)
		cmd.Env = append(scrubPGEnv(os.Environ()), "QM_TEST_STORE_SERVE_HELPER=1")
		if err := cmd.Start(); err != nil {
			t.Fatalf("start store serve helper: %v", err)
		}
		return cmd, syscall.SIGTERM
	})
}

func TestStoreVerifyArchiveSHA256Errors(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "quartermaster-2026-12-10T03-30-00Z.dump")
	payload := []byte("fake dump payload")
	if err := os.WriteFile(archive, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	// Missing manifest fails.
	if _, err := verifyArchiveSHA256(archive); err == nil {
		t.Fatalf("expected error when .sha256 is missing")
	}
	// Wrong filename in manifest fails.
	if err := os.WriteFile(archive+".sha256", []byte(hexSum+"  other.dump\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyArchiveSHA256(archive); err == nil {
		t.Fatalf("expected error on filename mismatch")
	}
	// Valid manifest succeeds.
	if err := os.WriteFile(archive+".sha256", []byte(hexSum+"  "+filepath.Base(archive)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := verifyArchiveSHA256(archive)
	if err != nil || got != hexSum {
		t.Fatalf("verifyArchiveSHA256 = (%q, %v), want %q", got, err, hexSum)
	}
}

func TestStoreCheckPGDataChecksumsFailsClosedWhenLineMissing(t *testing.T) {
	dir := t.TempDir()
	fakeCtrl := filepath.Join(dir, "pg_controldata")
	script := "#!/bin/sh\necho 'pg_control version number:            1800'\n"
	if err := os.WriteFile(fakeCtrl, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	err := checkPGDataChecksums(context.Background(), fakeCtrl, dir)
	if err == nil || !strings.Contains(err.Error(), "missing Data page checksum version") {
		t.Fatalf("expected fail-closed error when checksum line is omitted, got %v", err)
	}
}

// ============================================================================
// Test helpers for structural parsing (INI / postgresql.conf)
// ============================================================================

func hasFailedCheck(checks []storeCheckResult, name string) bool {
	for _, c := range checks {
		if c.Name == name && !c.OK {
			return true
		}
	}
	return false
}

func nonCommentLines(s string) []string {
	var out []string
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

func parsePGConf(s string) map[string]string {
	out := map[string]string{}
	for _, line := range nonCommentLines(s) {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

func parseINIFile(s string) map[string]map[string]string {
	out := map[string]map[string]string{}
	section := ""
	lines := strings.Split(s, "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		for strings.HasSuffix(line, `\`) && i+1 < len(lines) {
			i++
			line = strings.TrimSuffix(line, `\`) + " " + strings.TrimSpace(lines[i])
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			if out[section] == nil {
				out[section] = map[string]string{}
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if out[section] == nil {
			out[section] = map[string]string{}
		}
		out[section][strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

func TestStoreDoctorFailsClosedOnRetiredBackend(t *testing.T) {
	requireLocalPostgres(t)
	root, err := trackedShortTempDir("qmdoc", storeDefaultPort)
	if err != nil {
		t.Fatalf("mkShortTempDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	flags := storePathFlags{
		dataDir:   filepath.Join(root, "d"),
		configDir: filepath.Join(root, "c"),
		backupDir: filepath.Join(root, "b"),
		socketDir: filepath.Join(root, "s"),
		database:  storeDefaultDatabase,
		port:      storeDefaultPort,
	}
	cfg := Config{Store: StoreConfig{Backend: storeBackendPG}}
	for _, retired := range []string{storeBackendLegacy, "dolt", "mysql", "beads"} {
		t.Run(retired, func(t *testing.T) {
			env := storeOpsEnv{
				Cfg:    cfg,
				Stdout: &bytes.Buffer{},
				Stderr: &bytes.Buffer{},
				Platform: platformEnv{
					goos: "linux",
					getenv: fakeEnv(map[string]string{
						storeBackendEnv: retired,
					}),
				},
			}
			rep, err := storeDoctorWith(env, flags, storeDoctorOptions{})
			if err != nil {
				t.Fatalf("storeDoctorWith: %v", err)
			}
			if rep.OK {
				t.Fatalf("storeDoctorWith(%q) reported OK=true, want fail-closed false", retired)
			}
			if rep.WAL == nil || !rep.WAL.Required {
				t.Fatalf("storeDoctorWith(%q) WAL.Required = false, want fail-closed true: %+v", retired, rep.WAL)
			}
			foundBackendFail := false
			for _, c := range rep.Checks {
				if c.Name == "store_backend" && !c.OK && strings.Contains(c.Detail, "retired") {
					foundBackendFail = true
				}
			}
			if !foundBackendFail {
				t.Fatalf("storeDoctorWith(%q) missing failing store_backend check: %+v", retired, rep.Checks)
			}
		})
	}
}
