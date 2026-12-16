package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// An isolated config dir holding a cluster.json must never resolve to the
// default socket and port, which belong to the default (live) store.
func TestStorePathsIsolatedConfigNeverReachesDefaultSocket(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"}
	p := platformEnv{
		goos:    "linux",
		getenv:  func(k string) string { return env[k] },
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 1000 },
	}
	writeMeta := func(t *testing.T, dir string, meta storeClusterMeta) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(meta)
		if err := os.WriteFile(filepath.Join(dir, "cluster.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	liveSocket := "/run/user/1000/qm-pg"

	// A scratch config dir whose cluster.json records no endpoint is refused,
	// even when its installation ID matches the live store's.
	scratch := filepath.Join(t.TempDir(), "qmcfg")
	env["QUARTERMASTER_CONFIG_DIR"] = scratch
	writeMeta(t, filepath.Join(scratch, "pg"), storeClusterMeta{InstallationID: "qm-same", PGData: "/scratch/pg18"})
	if _, err := resolveStorePathsOn(p, storePathFlags{}, 18); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("isolated cluster.json without an endpoint resolved: %v", err)
	}

	// Explicit flags (or [store] overrides, which become flags) win.
	paths, err := resolveStorePathsOn(p, storePathFlags{socketDir: "/scratch/s", port: 5491}, 18)
	if err != nil || paths.SocketDir != "/scratch/s" || paths.Port != 5491 {
		t.Fatalf("explicit endpoint = %+v, %v", paths, err)
	}

	// A recorded endpoint is used.
	writeMeta(t, filepath.Join(scratch, "pg"), storeClusterMeta{InstallationID: "qm-same", PGData: "/scratch/pg18", SocketDir: "/scratch/s", Port: 5491})
	paths, err = resolveStorePathsOn(p, storePathFlags{}, 18)
	if err != nil || paths.SocketDir != "/scratch/s" || paths.Port != 5491 {
		t.Fatalf("recorded endpoint = %+v, %v", paths, err)
	}

	// The default config dir keeps the default endpoint, as the live store
	// (whose cluster.json predates the recorded endpoint) needs.
	delete(env, "QUARTERMASTER_CONFIG_DIR")
	writeMeta(t, filepath.Join(home, ".config", toolName, "pg"), storeClusterMeta{InstallationID: "qm-live", PGData: "/live/pg18"})
	paths, err = resolveStorePathsOn(p, storePathFlags{}, 18)
	if err != nil || paths.SocketDir != liveSocket || paths.Port != storeDefaultPort {
		t.Fatalf("default config dir endpoint = %+v, %v", paths, err)
	}
}
