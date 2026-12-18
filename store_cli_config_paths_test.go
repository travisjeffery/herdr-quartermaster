package main

import (
	"flag"
	"testing"
)

// The store lifecycle subcommands take config.toml's [store] overrides as
// their path defaults, as the daemons and the CLI do, so `store doctor`
// checks the cluster that is actually configured; a flag still wins.
func TestStorePathFlagsDefaultFromStoreConfig(t *testing.T) {
	cfg := StoreConfig{DataDir: "/srv/qm/data", ConfigDir: "/srv/qm/config", BackupDir: "/srv/qm/backups", SocketDir: "/srv/qm/sock", Port: 5433, Database: "qmtest"}
	parse := func(args ...string) storePathFlags {
		t.Helper()
		fs := flag.NewFlagSet("store doctor", flag.ContinueOnError)
		var pf storePathFlags
		bindStorePathFlags(fs, &pf, cfg)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return pf
	}
	pf := parse()
	if pf.dataDir != cfg.DataDir || pf.configDir != cfg.ConfigDir || pf.backupDir != cfg.BackupDir || pf.socketDir != cfg.SocketDir || pf.port != 5433 || pf.database != "qmtest" {
		t.Fatalf("defaults = %+v", pf)
	}
	paths, err := resolveStorePathsOn(platformEnv{goos: "linux", getenv: func(string) string { return "" }, homeDir: func() (string, error) { return "/home/op", nil }}, pf, 18)
	if err != nil {
		t.Fatal(err)
	}
	if paths.ConfigDir != "/srv/qm/config" || paths.BackupDir != "/srv/qm/backups" || paths.PGData != "/srv/qm/data/pg18" || paths.SocketDir != "/srv/qm/sock" || paths.Port != 5433 {
		t.Fatalf("paths = %+v", paths)
	}
	if pf := parse("--config-dir", "/elsewhere/config", "--port", "5432"); pf.configDir != "/elsewhere/config" || pf.port != 5432 || pf.backupDir != cfg.BackupDir {
		t.Fatalf("flags over config = %+v", pf)
	}
	// An empty [store] keeps the old defaults.
	empty := flag.NewFlagSet("store doctor", flag.ContinueOnError)
	var def storePathFlags
	bindStorePathFlags(empty, &def, StoreConfig{})
	if err := empty.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if def != (storePathFlags{database: storeDefaultDatabase, port: storeDefaultPort}) {
		t.Fatalf("empty [store] defaults = %+v", def)
	}
}
