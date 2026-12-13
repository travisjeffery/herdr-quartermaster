package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// storeBundleEnv points a remote worker pane at its read-only host mTLS bundle
// directory (ca.crt, client.crt, client.key, store.json; default mount path
// storeTLSDefaultBundleDir = "/run/qm-secrets/pg").
const storeBundleEnv = "QUARTERMASTER_STORE_BUNDLE"

var (
	remoteStoreBundlePolicyMu sync.RWMutex
	remoteStoreBundlePolicy   = tailnetStorePolicy
	remoteStoreBundleResolver storeTLSResolver
)

func currentRemoteStoreBundleNet() (storeTLSNetPolicy, storeTLSResolver) {
	remoteStoreBundlePolicyMu.RLock()
	defer remoteStoreBundlePolicyMu.RUnlock()
	return remoteStoreBundlePolicy, remoteStoreBundleResolver
}

// remoteStoreBundleDir returns the cleaned remote worker bundle directory from
// QUARTERMASTER_STORE_BUNDLE, or "" when unset. A value containing a NUL byte
// fails closed.
func remoteStoreBundleDir(getenv func(string) string) (string, error) {
	if getenv == nil {
		return "", nil
	}
	raw := getenv(storeBundleEnv)
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: %s contains NUL byte", store.ErrInvalidInput, storeBundleEnv)
	}
	dir := strings.TrimSpace(raw)
	if dir == "" {
		return "", nil
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return abs, nil
	}
	return filepath.Clean(dir), nil
}

// resolveTaskStoreBackend resolves the active backend for task, memory, and
// bd-compat invocations:
//  1. Explicit QUARTERMASTER_STORE always wins (so QUARTERMASTER_STORE=legacy
//     remains an immediate rollback even when QUARTERMASTER_STORE_BUNDLE is set).
//  2. Otherwise, cfg.Store.Backend is validated so invalid config fails closed,
//     and a non-empty QUARTERMASTER_STORE_BUNDLE selects postgres.
//  3. Otherwise, cfg.Store.Backend applies (default legacy).
func resolveTaskStoreBackend(cfg Config, getenv func(string) string) (string, error) {
	if getenv != nil && strings.TrimSpace(getenv(storeBackendEnv)) != "" {
		backend, err := cfg.resolvedStoreBackend(getenv)
		if err != nil {
			return "", err
		}
		if backend == storeBackendPG {
			if _, err := remoteStoreBundleDir(getenv); err != nil {
				return "", err
			}
		}
		return backend, nil
	}
	backend, err := cfg.resolvedStoreBackend(getenv)
	if err != nil {
		return "", err
	}
	bundleDir, err := remoteStoreBundleDir(getenv)
	if err != nil {
		return "", err
	}
	if bundleDir != "" {
		return storeBackendPG, nil
	}
	return backend, nil
}

// remoteStoreBundlePaneEnv returns the shell export fragments that route a
// remote worker pane on a tailnet-mtls host to its mounted store bundle.
func remoteStoreBundlePaneEnv() string {
	return " " + storeBackendEnv + "=" + shellQuote(storeBackendPG) +
		" " + storeBundleEnv + "=" + shellQuote(storeTLSDefaultBundleDir)
}

// remoteWorkerBundleConfig loads and validates a host bundle through
// remoteWorkerStoreConfig and pins the remaining libpq environment settings
// (sslsni, channel_binding) so no ambient PG* variable can redirect or alter
// the connection.
func remoteWorkerBundleConfig(ctx context.Context, dir string, uid int, policy storeTLSNetPolicy, resolve storeTLSResolver) (postgres.Config, storeTLSBundle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pgCfg, b, err := remoteWorkerStoreConfig(ctx, dir, uid, policy, resolve)
	if err != nil {
		return postgres.Config{}, b, fmt.Errorf("%w: remote store bundle %s: %w", store.ErrUnavailable, dir, err)
	}
	if !strings.Contains(pgCfg.ConnString, "sslsni=") {
		pgCfg.ConnString += " sslsni=0"
	}
	if !strings.Contains(pgCfg.ConnString, "channel_binding=") {
		pgCfg.ConnString += " channel_binding=prefer"
	}
	return pgCfg, b, nil
}

// openRemoteWorkerBundleDB opens a pooled qm_worker connection to the desktop
// store using the host mTLS bundle in dir. Every CLI path enforces
// tailnetStorePolicy.
func openRemoteWorkerBundleDB(ctx context.Context, dir string) (*postgres.DB, storeTLSBundle, error) {
	policy, resolve := currentRemoteStoreBundleNet()
	return openRemoteWorkerBundleDBWith(ctx, dir, os.Getuid(), policy, resolve)
}

func openRemoteWorkerBundleDBWith(ctx context.Context, dir string, uid int, policy storeTLSNetPolicy, resolve storeTLSResolver) (*postgres.DB, storeTLSBundle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	openCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	pgCfg, b, err := remoteWorkerBundleConfig(openCtx, dir, uid, policy, resolve)
	if err != nil {
		return nil, b, err
	}
	db, err := postgres.Open(openCtx, pgCfg)
	if err != nil {
		return nil, b, err
	}
	if got := db.Durability().CurrentUser; got != "" && got != postgres.RoleWorker {
		db.Close()
		return nil, b, fmt.Errorf("%w: remote store bundle connected as %q, want %s", store.ErrUnauthorized, got, postgres.RoleWorker)
	}
	return db, b, nil
}
