package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// store_runtime.go manages the process-wide persistence backend selection and
// pooled PostgreSQL connections when [store] backend = "postgres" (or
// QUARTERMASTER_STORE=postgres) is active.
//
// Invariant: retired legacy Dolt/MySQL backend names ("legacy", "dolt",
// "mysql", "beads") fail closed. When [store] is omitted in isolated test
// configs, nothing in this file opens a Postgres connection, reads
// cluster.json, creates files, or writes Postgres state. When Postgres is
// active, callers fail closed on durability, identity, or connectivity errors
// rather than silently falling back to legacy Dolt or state-dir files.

type runtimeConfigSlice struct {
	Repo         string            `toml:"repo"`
	Repos        map[string]string `toml:"repos"`
	RepoPrefixes map[string]string `toml:"repo_prefixes"`
	Store        StoreConfig       `toml:"store"`
}

type runtimeConfigCacheEntry struct {
	mtimeNS int64
	size    int64
	mode    fs.FileMode
	exists  bool
	slice   runtimeConfigSlice
	err     error
	lastPG  *runtimeConfigSlice
}

var (
	runtimeCfgCacheMu sync.RWMutex
	runtimeCfgCache   = map[string]runtimeConfigCacheEntry{}

	pgRuntimeMu    sync.Mutex
	pgRuntimeCache = map[pgRuntimeKey]*pgRuntime{}
)

type pgRuntimeKey struct {
	socketDir      string
	port           int
	database       string
	installationID string
	stateDir       string
	defaultRepoKey string
	bundleDir      string
	bundleServer   string
	bundleSerial   string
}

type pgRuntime struct {
	key      pgRuntimeKey
	remote   bool
	paths    storePaths
	meta     storeClusterMeta
	repoCfg  atomic.Pointer[Config]
	appDB    *postgres.DB
	tasks    *postgres.TaskStore
	events   *postgres.EventStore
	runs     *postgres.RunStore
	reviews  *postgres.ReviewStore
	verify   *postgres.VerifyStore
	friction *postgres.FrictionStore
	ops      *postgres.OpsStore
	activity *postgres.ActivityStore

	tickerListenMu sync.Mutex
	tickerLn       *postgres.Listener

	activityListenMu sync.Mutex
	activityLn       *postgres.Listener
}

// configDirWith resolves quartermaster's config directory strictly from getenv.
// When getenv has neither a *_CONFIG_DIR nor XDG_CONFIG_HOME nor HOME, it
// returns "" so synthetic test getenv closures never read the host user's live
// ~/.config/quartermaster/config.toml.
func configDirWith(getenv func(string) string) string {
	if getenv == nil {
		return configDir()
	}
	for _, k := range envNames("CONFIG_DIR") {
		if d := strings.TrimSpace(getenv(k)); d != "" {
			return d
		}
	}
	var base string
	if d := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); filepath.IsAbs(d) {
		base = d
	} else if home := strings.TrimSpace(getenv("HOME")); home != "" {
		base = filepath.Join(home, ".config")
	} else {
		return ""
	}
	return pickDir(base)
}

func readRuntimeConfigSlice(configPath string) (runtimeConfigSlice, bool, error) {
	if configPath == "" {
		return runtimeConfigSlice{}, false, nil
	}
	fi, statErr := os.Stat(configPath)
	if errors.Is(statErr, fs.ErrNotExist) {
		runtimeCfgCacheMu.Lock()
		delete(runtimeCfgCache, configPath)
		runtimeCfgCacheMu.Unlock()
		return runtimeConfigSlice{}, false, nil
	}
	if statErr != nil {
		return runtimeConfigSlice{}, false, statErr
	}
	mtimeNS := fi.ModTime().UnixNano()
	size := fi.Size()
	mode := fi.Mode()

	runtimeCfgCacheMu.RLock()
	cached, ok := runtimeCfgCache[configPath]
	runtimeCfgCacheMu.RUnlock()
	if ok && cached.exists && cached.mtimeNS == mtimeNS && cached.size == size && cached.mode == mode {
		return cached.slice, true, cached.err
	}

	var slice runtimeConfigSlice
	_, decodeErr := toml.DecodeFile(configPath, &slice)
	if decodeErr != nil {
		// Unreadable or syntactically broken config.toml fails closed in
		// loadConfig() and operator_prefs reload. Low-level store lookups
		// (such as recording SourceOperatorPrefs degradation in source-health)
		// keep the last valid Postgres config if this process was already on
		// Postgres, and otherwise leave the store inactive so source-health.json
		// can still record the failure.
		if ok && cached.lastPG != nil {
			lp := *cached.lastPG
			return lp, true, nil
		}
		return runtimeConfigSlice{}, false, nil
	}

	slice.Repo = expandHome(slice.Repo)
	for k, p := range slice.Repos {
		slice.Repos[k] = expandHome(p)
	}
	tmpCfg := Config{
		Repo:         slice.Repo,
		Repos:        slice.Repos,
		RepoPrefixes: slice.RepoPrefixes,
		Store:        slice.Store,
	}
	var err error
	if verr := tmpCfg.validateStore(nil); verr != nil {
		err = verr
	} else {
		slice.Store = tmpCfg.Store
	}

	var lastPG *runtimeConfigSlice
	if ok && cached.lastPG != nil {
		lastPG = cached.lastPG
	}
	if err == nil && slice.Store.effectiveBackend() == storeBackendPG {
		cp := slice
		lastPG = &cp
	} else if err == nil {
		lastPG = nil
	}

	runtimeCfgCacheMu.Lock()
	runtimeCfgCache[configPath] = runtimeConfigCacheEntry{
		mtimeNS: mtimeNS,
		size:    size,
		mode:    mode,
		exists:  true,
		slice:   slice,
		err:     err,
		lastPG:  lastPG,
	}
	runtimeCfgCacheMu.Unlock()
	return slice, true, err
}

func runtimePGConfigSlice(getenv func(string) string) (string, StoreConfig, Config, error) {
	cfgDir := configDirWith(getenv)
	if cfgDir != "" {
		slice, ok, err := readRuntimeConfigSlice(filepath.Join(cfgDir, "config.toml"))
		if err != nil {
			return "", StoreConfig{}, Config{}, err
		}
		if ok {
			repoCfg := Config{Repo: slice.Repo, Repos: slice.Repos, RepoPrefixes: slice.RepoPrefixes, Store: slice.Store}
			return storeBackendPG, slice.Store, repoCfg, nil
		}
	}
	return storeBackendPG, StoreConfig{Backend: storeBackendPG}, Config{}, nil
}

// runtimeStoreResolution returns the active backend ("postgres" or "" when
// [store] is omitted), [store] overrides, and lightweight repo/prefix metadata
// resolved from getenv and config.toml. Retired legacy Dolt/MySQL backend
// values fail closed; a non-empty QUARTERMASTER_STORE_BUNDLE selects
// "postgres" when QUARTERMASTER_STORE is unset.
func runtimeStoreResolution(getenv func(string) string) (string, StoreConfig, Config, error) {
	if getenv != nil {
		if raw := strings.TrimSpace(getenv(storeBackendEnv)); raw != "" {
			switch strings.ToLower(raw) {
			case storeBackendPG:
				if _, err := remoteStoreBundleDir(getenv); err != nil {
					return "", StoreConfig{}, Config{}, err
				}
				return runtimePGConfigSlice(getenv)
			default:
				if isRetiredStoreBackend(raw) {
					return "", StoreConfig{}, Config{}, retiredStoreBackendErr(storeBackendEnv, raw)
				}
				return "", StoreConfig{}, Config{}, fmt.Errorf("%w: %s=%q: want %q", store.ErrInvalidInput, storeBackendEnv, raw, storeBackendPG)
			}
		}
		bundleDir, err := remoteStoreBundleDir(getenv)
		if err != nil {
			return "", StoreConfig{}, Config{}, err
		}
		if bundleDir != "" {
			return runtimePGConfigSlice(getenv)
		}
	}
	cfgDir := configDirWith(getenv)
	if cfgDir == "" {
		return "", StoreConfig{}, Config{}, nil
	}
	slice, ok, err := readRuntimeConfigSlice(filepath.Join(cfgDir, "config.toml"))
	if err != nil {
		return "", StoreConfig{}, Config{}, err
	}
	if !ok || slice.Store.effectiveBackend() != storeBackendPG {
		return "", StoreConfig{}, Config{}, nil
	}
	repoCfg := Config{Repo: slice.Repo, Repos: slice.Repos, RepoPrefixes: slice.RepoPrefixes, Store: slice.Store}
	return storeBackendPG, slice.Store, repoCfg, nil
}

// runtimeStoreIsPostgres reports whether the active store backend is Postgres
// without opening any database connection.
func runtimeStoreIsPostgres() (bool, error) {
	backend, _, _, err := runtimeStoreResolution(os.Getenv)
	if err != nil {
		return false, err
	}
	return backend == storeBackendPG, nil
}

func resolveConfiguredStorePaths(storeCfg StoreConfig, getenv func(string) string) (storePaths, storeClusterMeta, error) {
	p := defaultPlatform
	if getenv != nil {
		p.getenv = getenv
	}
	paths, err := resolveStorePathsOn(p, storeCfg.pathFlags(), 0)
	if err != nil {
		return storePaths{}, storeClusterMeta{}, err
	}
	meta, ok, err := loadStoreClusterMeta(paths.ClusterMetaPath())
	if err != nil {
		return storePaths{}, storeClusterMeta{}, err
	}
	if !ok || strings.TrimSpace(meta.InstallationID) == "" {
		return storePaths{}, storeClusterMeta{}, fmt.Errorf("%w: no Postgres store at %s (run `quartermaster store init`)", store.ErrUnavailable, filepath.Dir(paths.ClusterMetaPath()))
	}
	if strings.TrimSpace(meta.Database) != "" && strings.TrimSpace(storeCfg.Database) == "" {
		paths.Database = meta.Database
	}
	return paths, meta, nil
}

// openRuntimePG returns the pooled Postgres runtime handle when the active
// backend is "postgres", or (nil, false, nil) when the active backend is
// "legacy". Under "legacy", no Postgres socket, file, or pool is ever touched.
func openRuntimePG(ctx context.Context) (*pgRuntime, bool, error) {
	backend, storeCfg, repoCfg, err := runtimeStoreResolution(os.Getenv)
	if err != nil {
		return nil, false, err
	}
	if backend != storeBackendPG {
		return nil, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	bundleDir, err := remoteStoreBundleDir(os.Getenv)
	if err != nil {
		return nil, true, err
	}
	if bundleDir != "" {
		return openRemoteRuntimePG(ctx, bundleDir, repoCfg)
	}
	paths, meta, err := resolveConfiguredStorePaths(storeCfg, os.Getenv)
	if err != nil {
		return nil, true, err
	}
	stDir := filepath.Clean(stateDir())
	defRepo := defaultRepoKey(repoCfg)
	key := pgRuntimeKey{
		socketDir:      paths.SocketDir,
		port:           paths.Port,
		database:       paths.Database,
		installationID: meta.InstallationID,
		stateDir:       stDir,
		defaultRepoKey: defRepo,
	}

	pgRuntimeMu.Lock()
	if cached, ok := pgRuntimeCache[key]; ok {
		cached.setRepoCfg(repoCfg)
		pgRuntimeMu.Unlock()
		return cached, true, nil
	}
	pgRuntimeMu.Unlock()

	openCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	appDB, err := postgres.Open(openCtx, postgres.Config{
		SocketDir:              paths.SocketDir,
		Port:                   paths.Port,
		Database:               paths.Database,
		Role:                   postgres.RoleApp,
		ExpectedInstallationID: meta.InstallationID,
		ExpectedPGData:         meta.PGData,
		ApplicationName:        "quartermaster",
		MaxConns:               16,
	})
	if err != nil {
		return nil, true, err
	}
	tasks, err := postgres.NewTaskStore(appDB, postgres.TaskStoreOptions{
		DefaultRepoKey: defRepo,
	})
	if err != nil {
		appDB.Close()
		return nil, true, err
	}
	cursorKeyPath := filepath.Join(stDir, "events", "cursor.key")
	events, err := postgres.NewEventStore(appDB, postgres.EventStoreConfig{
		CursorKeyPath: cursorKeyPath,
	})
	if err != nil {
		appDB.Close()
		return nil, true, err
	}
	opOpts := postgres.OperationalOptions{}
	rt := &pgRuntime{
		key:      key,
		paths:    paths,
		meta:     meta,
		appDB:    appDB,
		tasks:    tasks,
		events:   events,
		runs:     postgres.NewRunStore(appDB, opOpts),
		reviews:  postgres.NewReviewStore(appDB, opOpts),
		verify:   postgres.NewVerifyStore(appDB, opOpts),
		friction: postgres.NewFrictionStore(appDB, opOpts),
		ops:      postgres.NewOpsStore(appDB, opOpts),
		activity: postgres.NewActivityStore(appDB, opOpts),
	}
	rt.setRepoCfg(repoCfg)

	pgRuntimeMu.Lock()
	if existing, ok := pgRuntimeCache[key]; ok {
		existing.setRepoCfg(repoCfg)
		pgRuntimeMu.Unlock()
		rt.close()
		return existing, true, nil
	}
	pgRuntimeCache[key] = rt
	pgRuntimeMu.Unlock()
	return rt, true, nil
}

// openRemoteRuntimePG opens a pooled Postgres runtime handle from a remote
// worker's Tailnet mTLS bundle (QUARTERMASTER_STORE_BUNDLE). It connects only
// as qm_worker over TLS 1.3 and never opens local sockets.
func openRemoteRuntimePG(ctx context.Context, bundleDir string, repoCfg Config) (*pgRuntime, bool, error) {
	openCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	policy, resolve := currentRemoteStoreBundleNet()
	pgCfg, bundle, err := remoteWorkerBundleConfig(openCtx, bundleDir, os.Getuid(), policy, resolve)
	if err != nil {
		return nil, true, err
	}
	stDir := filepath.Clean(stateDir())
	if !filepath.IsAbs(stDir) {
		if abs, aerr := filepath.Abs(stDir); aerr == nil {
			stDir = abs
		}
	}
	bundleSerial := bundle.Serial
	if pgCfg.TLSConfig != nil && len(pgCfg.TLSConfig.Certificates) > 0 && pgCfg.TLSConfig.Certificates[0].Leaf != nil {
		bundleSerial = pgCfg.TLSConfig.Certificates[0].Leaf.SerialNumber.String()
	}
	defRepo := defaultRepoKey(repoCfg)
	key := pgRuntimeKey{
		socketDir:      bundle.addr.String(),
		port:           bundle.Port,
		database:       bundle.Database,
		installationID: bundle.InstallationID,
		stateDir:       stDir,
		defaultRepoKey: defRepo,
		bundleDir:      bundleDir,
		bundleServer:   bundle.Server,
		bundleSerial:   bundleSerial,
	}

	pgRuntimeMu.Lock()
	if cached, ok := pgRuntimeCache[key]; ok {
		cached.setRepoCfg(repoCfg)
		pgRuntimeMu.Unlock()
		return cached, true, nil
	}
	pgRuntimeMu.Unlock()

	workerDB, err := postgres.Open(openCtx, pgCfg)
	if err != nil {
		return nil, true, err
	}
	if got := workerDB.Durability().CurrentUser; got != "" && got != postgres.RoleWorker {
		workerDB.Close()
		return nil, true, fmt.Errorf("%w: remote store bundle connected as %q, want %s", store.ErrUnauthorized, got, postgres.RoleWorker)
	}
	tasks, err := postgres.NewTaskStore(workerDB, postgres.TaskStoreOptions{
		DefaultRepoKey: defRepo,
	})
	if err != nil {
		workerDB.Close()
		return nil, true, err
	}
	cursorKeyPath := filepath.Join(stDir, "events", "cursor.key")
	events, err := postgres.NewEventStore(workerDB, postgres.EventStoreConfig{
		CursorKeyPath: cursorKeyPath,
		ReadOnly:      true,
	})
	if err != nil {
		workerDB.Close()
		return nil, true, err
	}
	opOpts := postgres.OperationalOptions{}
	rt := &pgRuntime{
		key:      key,
		remote:   true,
		meta:     storeClusterMeta{InstallationID: bundle.InstallationID, Database: bundle.Database},
		appDB:    workerDB,
		tasks:    tasks,
		events:   events,
		runs:     postgres.NewRunStore(workerDB, opOpts),
		reviews:  postgres.NewReviewStore(workerDB, opOpts),
		verify:   postgres.NewVerifyStore(workerDB, opOpts),
		friction: postgres.NewFrictionStore(workerDB, opOpts),
		ops:      postgres.NewOpsStore(workerDB, opOpts),
		activity: postgres.NewActivityStore(workerDB, opOpts),
	}
	rt.setRepoCfg(repoCfg)

	pgRuntimeMu.Lock()
	if existing, ok := pgRuntimeCache[key]; ok {
		existing.setRepoCfg(repoCfg)
		pgRuntimeMu.Unlock()
		rt.close()
		return existing, true, nil
	}
	pgRuntimeCache[key] = rt
	pgRuntimeMu.Unlock()
	return rt, true, nil
}

func cloneRuntimeRepoCfg(c Config) *Config {
	cp := c
	if c.Repos != nil {
		cp.Repos = maps.Clone(c.Repos)
	}
	if c.RepoPrefixes != nil {
		cp.RepoPrefixes = maps.Clone(c.RepoPrefixes)
	}
	return &cp
}

func (rt *pgRuntime) setRepoCfg(c Config) {
	if rt == nil {
		return
	}
	rt.repoCfg.Store(cloneRuntimeRepoCfg(c))
}

func (rt *pgRuntime) getRepoCfg() Config {
	if rt == nil {
		return Config{}
	}
	if p := rt.repoCfg.Load(); p != nil {
		return *p
	}
	return Config{}
}

func (rt *pgRuntime) close() {
	if rt == nil {
		return
	}
	rt.tickerListenMu.Lock()
	if rt.tickerLn != nil {
		rt.tickerLn.Close()
		rt.tickerLn = nil
	}
	rt.tickerListenMu.Unlock()
	rt.activityListenMu.Lock()
	if rt.activityLn != nil {
		rt.activityLn.Close()
		rt.activityLn = nil
	}
	rt.activityListenMu.Unlock()
	if rt.events != nil {
		rt.events.Close()
	}
	if rt.appDB != nil {
		rt.appDB.Close()
	}
}

func (rt *pgRuntime) tickerListener() (*postgres.Listener, error) {
	if rt == nil || rt.appDB == nil {
		return nil, fmt.Errorf("%w: postgres runtime is nil", store.ErrUnavailable)
	}
	if rt.remote {
		return nil, fmt.Errorf("%w: remote worker store bundle does not support ticker LISTEN", store.ErrUnauthorized)
	}
	rt.tickerListenMu.Lock()
	defer rt.tickerListenMu.Unlock()
	if rt.tickerLn != nil {
		return rt.tickerLn, nil
	}
	ln, err := postgres.NewListener(rt.appDB, postgres.ChannelTicker)
	if err != nil {
		return nil, err
	}
	rt.tickerLn = ln
	return ln, nil
}

// activityListener is the shared LISTEN session on the activity feed's
// wakeup channel (local runtimes only).
func (rt *pgRuntime) activityListener() (*postgres.Listener, error) {
	if rt == nil || rt.appDB == nil {
		return nil, fmt.Errorf("%w: postgres runtime is nil", store.ErrUnavailable)
	}
	if rt.remote {
		return nil, fmt.Errorf("%w: remote worker store bundle does not support activity LISTEN", store.ErrUnauthorized)
	}
	rt.activityListenMu.Lock()
	defer rt.activityListenMu.Unlock()
	if rt.activityLn != nil {
		return rt.activityLn, nil
	}
	ln, err := postgres.NewListener(rt.appDB, postgres.ChannelActivity)
	if err != nil {
		return nil, err
	}
	rt.activityLn = ln
	return ln, nil
}

// closeRuntimeStores closes all cached Postgres pools and LISTEN sessions and
// clears the config slice cache. Safe to call repeatedly and a no-op under
// the legacy backend.
func closeRuntimeStores() {
	pgRuntimeMu.Lock()
	handles := make([]*pgRuntime, 0, len(pgRuntimeCache))
	for k, rt := range pgRuntimeCache {
		handles = append(handles, rt)
		delete(pgRuntimeCache, k)
	}
	pgRuntimeMu.Unlock()
	for _, rt := range handles {
		rt.close()
	}
	runtimeCfgCacheMu.Lock()
	clear(runtimeCfgCache)
	runtimeCfgCacheMu.Unlock()
}

// storeConvert round-trips JSON-aligned wire DTOs between package main and
// internal/store.
func storeConvert[Dst any](src any) (Dst, error) {
	var dst Dst
	b, err := json.Marshal(src)
	if err != nil {
		return dst, err
	}
	// A strict type (Plan) has no UnmarshalJSON, so it reads only its old
	// tags; B1's doubled keys hid that, and a B2 writer names the task once.
	// Normalizing first is what every other strict reader does, and a type
	// with its own unmarshaler accepts the old keys anyway.
	b, _ = compatjson.Normalize(b, &dst)
	if err := json.Unmarshal(b, &dst); err != nil {
		return dst, err
	}
	return dst, nil
}

// qmpErrFromStore translates a *store.CodedError into the matching *qmpError
// without losing code, retryability, or details. Non-coded errors pass through.
func qmpErrFromStore(err error) error {
	if err == nil {
		return nil
	}
	var ce *store.CodedError
	if !errors.As(err, &ce) || ce == nil {
		return err
	}
	code := qmpCode(ce.Code)
	spec, ok := qmpCatalog[code]
	if !ok {
		return qmpErr(qmpUnavailable, nil, "%s", ce.Message)
	}
	var details map[string]any
	if len(ce.Details) > 0 {
		details = make(map[string]any, len(ce.Details))
		for k, v := range ce.Details {
			details[k] = v
		}
	}
	return &qmpError{
		Code:      code,
		Message:   ce.Message,
		Retryable: spec.Retryable,
		Details:   details,
	}
}

// ensureLocalCursorKey loads <state>/events/cursor.key or creates a fresh
// 32-byte 0600 key atomically via temp+link without touching events/lock.
func ensureLocalCursorKey(path string) ([]byte, error) {
	if b, err := loadEventCursorKey(); err == nil {
		return b, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := ensurePrivateDir(dir); err != nil {
		return nil, err
	}
	key := make([]byte, cursorKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".cursor.key.tmp-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	_, werr := tmp.Write(key)
	if werr == nil {
		werr = tmp.Chmod(0o600)
	}
	if werr == nil {
		werr = tmp.Sync()
	}
	if err := errors.Join(werr, tmp.Close()); err != nil {
		return nil, err
	}
	if err := os.Link(tmpName, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return loadEventCursorKey()
		}
		return nil, err
	}
	_ = os.Remove(tmpName)
	syncDir(dir)
	return key, nil
}

// ensureEventMetaAndKey initializes qm_core.event_log_meta (when absent) and
// the local 0600 <state>/events/cursor.key outside PGDATA.
func (rt *pgRuntime) ensureEventMetaAndKey(ctx context.Context) (eventLogMeta, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key, err := ensureLocalCursorKey(eventCursorKeyPath())
	if err != nil {
		return eventLogMeta{}, nil, err
	}
	lin, err := mintHexTag("lin", 8)
	if err != nil {
		return eventLogMeta{}, nil, err
	}
	ep, err := mintHexTag("ep", 8)
	if err != nil {
		return eventLogMeta{}, nil, err
	}
	tx, err := rt.appDB.Pool().Begin(ctx)
	if err != nil {
		return eventLogMeta{}, nil, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.event_log_meta (id, lineage, epoch)
		VALUES (1, $1, $2)
		ON CONFLICT (id) DO NOTHING`, lin, ep); err != nil {
		return eventLogMeta{}, nil, err
	}
	var (
		lineage, epoch        string
		floorSeq, notifyCount int64
	)
	if err := tx.QueryRow(ctx, `
		SELECT lineage, epoch, floor_seq, notify_count
		FROM qm_core.event_log_meta WHERE id = 1
		FOR UPDATE`).Scan(&lineage, &epoch, &floorSeq, &notifyCount); err != nil {
		return eventLogMeta{}, nil, err
	}
	if lineage == "" || epoch == "" {
		if lineage == "" {
			lineage = lin
		}
		if epoch == "" {
			epoch = ep
		}
		if _, err := tx.Exec(ctx, `
			UPDATE qm_core.event_log_meta SET lineage = $1, epoch = $2, updated_at = now() WHERE id = 1`,
			lineage, epoch); err != nil {
			return eventLogMeta{}, nil, err
		}
	}
	var latestSeq *int64
	if err := tx.QueryRow(ctx, `SELECT max(seq) FROM qm_core.events`).Scan(&latestSeq); err != nil {
		return eventLogMeta{}, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return eventLogMeta{}, nil, err
	}
	var hi int64
	if latestSeq != nil {
		hi = *latestSeq
	}
	if floorSeq > 1 && hi < floorSeq-1 {
		hi = floorSeq - 1
	}
	return eventLogMeta{
		V:           eventLogVersion,
		Lineage:     lineage,
		Epoch:       epoch,
		LatestSeq:   hi,
		FloorSeq:    floorSeq,
		NotifyCount: uint64(max(notifyCount, 0)),
	}, key, nil
}

// readEventSnapshot reads event bounds and all events with seq > minSeq from
// one REPEATABLE READ read-only transaction.
func (rt *pgRuntime) readEventSnapshot(ctx context.Context, minSeq int64) (eventLogSnapshot, error) {
	return rt.readEventSnapshotWhere(ctx, minSeq, "", nil, 0)
}

// readEventSnapshotMatching is readEventSnapshot with the events narrowed in
// SQL to those matching f and, with workerSafe, to those a worker's stream
// may carry (isWorkerSafeEvent). The bounds are still the whole log's. It
// exists so a reader that keeps a few kinds does not fetch and decode the
// whole log, which task.* events make many times larger; every event it
// returns is one the unfiltered read followed by the same Go filter returns.
// A limit above zero keeps only the first limit of them, for a reader that
// pages.
func (rt *pgRuntime) readEventSnapshotMatching(ctx context.Context, minSeq int64, f EventFilter, workerSafe bool, limit int) (eventLogSnapshot, error) {
	var (
		conds []string
		args  []any
	)
	if f.Task != "" {
		args = append(args, f.Task)
		// Payloads written before B2 name the subject under the old key
		// (or both), so the narrowing reads either, the new one first.
		conds = append(conds, fmt.Sprintf("coalesce(payload->'subject'->>'task', payload->'subject'->>'bead') = $%d", len(args)+1))
	}
	if len(f.Kinds) > 0 {
		var exact, prefixes []string
		for _, k := range f.Kinds {
			if p, ok := strings.CutSuffix(k, ".*"); ok {
				prefixes = append(prefixes, p+".")
			} else {
				exact = append(exact, k)
			}
		}
		args = append(args, exact, prefixes)
		conds = append(conds, fmt.Sprintf(
			"(kind = ANY($%d::text[]) OR EXISTS (SELECT 1 FROM unnest($%d::text[]) AS p(prefix) WHERE starts_with(kind, p.prefix)))",
			len(args), len(args)+1))
	}
	if len(f.Audiences) > 0 {
		args = append(args, f.Audiences)
		conds = append(conds, fmt.Sprintf("audiences && $%d::text[]", len(args)+1))
	}
	if workerSafe {
		conds = append(conds, "NOT (audiences && ARRAY['device','"+qmpKindOperator+"']::text[])",
			"NOT starts_with(kind, 'notify.')", "NOT starts_with(kind, '"+qmpTaskEventPrefix+"')")
	}
	snap, err := rt.readEventSnapshotWhere(ctx, minSeq, strings.Join(conds, " AND "), args, limit)
	if err != nil {
		return eventLogSnapshot{}, err
	}
	// The SQL predicate and the canonical matchers must agree.
	snap.Events = slices.DeleteFunc(snap.Events, func(ev qmpEvent) bool {
		return !f.matches(ev) || (workerSafe && !isWorkerSafeEvent(ev))
	})
	return snap, nil
}

// readEventSnapshotWhere reads the log's bounds and the events with seq >
// minSeq that satisfy cond (all of them when cond is ""), from one
// REPEATABLE READ read-only transaction. cond's parameters are args,
// numbered from $2. A limit above zero stops after that many events.
func (rt *pgRuntime) readEventSnapshotWhere(ctx context.Context, minSeq int64, cond string, args []any, limit int) (eventLogSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tx, err := rt.appDB.Pool().BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return eventLogSnapshot{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var (
		lin, ep       *string
		floor, notify *int64
		lo, hi        *int64
		snap          eventLogSnapshot
	)
	if err := tx.QueryRow(ctx, `
		SELECT m.lineage, m.epoch, m.floor_seq, m.notify_count, e.lo, e.hi
		FROM (SELECT min(seq) AS lo, max(seq) AS hi FROM qm_core.events) e
		LEFT JOIN qm_core.event_log_meta m ON m.id = 1`).Scan(&lin, &ep, &floor, &notify, &lo, &hi); err != nil {
		return eventLogSnapshot{}, err
	}
	if lin != nil {
		snap.HasMeta = true
		snap.Meta = eventLogMeta{
			V:           eventLogVersion,
			Lineage:     *lin,
			Epoch:       *ep,
			FloorSeq:    *floor,
			NotifyCount: uint64(max(*notify, 0)),
		}
	}
	if hi != nil {
		snap.LatestSeq = *hi
	}
	if snap.HasMeta && snap.Meta.FloorSeq > 1 && snap.LatestSeq < snap.Meta.FloorSeq-1 {
		snap.LatestSeq = snap.Meta.FloorSeq - 1
	}
	switch {
	case snap.HasMeta && snap.Meta.FloorSeq > 0:
		snap.FloorSeq = snap.Meta.FloorSeq
	case lo != nil:
		snap.FloorSeq = *lo
	case snap.LatestSeq > 0:
		snap.FloorSeq = snap.LatestSeq + 1
	}
	snap.Meta.LatestSeq = snap.LatestSeq
	snap.Meta.FloorSeq = snap.FloorSeq

	query := `SELECT seq, payload FROM qm_core.events WHERE seq > $1`
	if cond != "" {
		query += ` AND ` + cond
	}
	query += ` ORDER BY seq`
	if limit > 0 {
		query += fmt.Sprintf(` LIMIT %d`, limit)
	}
	rows, err := tx.Query(ctx, query, append([]any{minSeq}, args...)...)
	if err != nil {
		return eventLogSnapshot{}, err
	}
	for rows.Next() {
		var (
			seq     int64
			payload []byte
		)
		if err := rows.Scan(&seq, &payload); err != nil {
			rows.Close()
			return eventLogSnapshot{}, err
		}
		var ev qmpEvent
		if err := json.Unmarshal(payload, &ev); err != nil {
			rows.Close()
			return eventLogSnapshot{}, fmt.Errorf("event seq %d payload: %w", seq, err)
		}
		ev.Seq = seq
		snap.Events = append(snap.Events, ev)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return eventLogSnapshot{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return eventLogSnapshot{}, err
	}
	return snap, nil
}

type mainLockEntry struct {
	ch   chan struct{}
	refs int
}

var (
	mainAdvisoryMu  sync.Mutex
	mainAdvisoryMap = map[string]*mainLockEntry{}
)

func mainAdvisoryKeyID(key string) int64 {
	sum := sha256.Sum256([]byte("qm:main:" + key))
	return int64(binary.BigEndian.Uint64(sum[:8]))
}

func acquireLocalMainLock(ctx context.Context, key string, try bool, busyMsg string) (func(), error) {
	mainAdvisoryMu.Lock()
	e := mainAdvisoryMap[key]
	if e == nil {
		e = &mainLockEntry{ch: make(chan struct{}, 1)}
		mainAdvisoryMap[key] = e
	}
	e.refs++
	mainAdvisoryMu.Unlock()

	releaseRef := func() {
		mainAdvisoryMu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(mainAdvisoryMap, key)
		}
		mainAdvisoryMu.Unlock()
	}

	if try {
		select {
		case e.ch <- struct{}{}:
		default:
			releaseRef()
			return nil, fmt.Errorf("%w: %s", errBusy, busyMsg)
		}
	} else {
		select {
		case e.ch <- struct{}{}:
		case <-ctx.Done():
			releaseRef()
			return nil, ctx.Err()
		}
	}
	return func() {
		<-e.ch
		releaseRef()
	}, nil
}

// acquireAdvisoryLock takes a PostgreSQL session advisory lock on a dedicated
// pooled connection and returns an unlock closure. When try is true, contention
// returns errBusy with busyMsg.
func (rt *pgRuntime) acquireAdvisoryLock(ctx context.Context, key string, try bool, busyMsg string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	localKey := rt.key.installationID + ":" + key
	localUnlock, err := acquireLocalMainLock(ctx, localKey, try, busyMsg)
	if err != nil {
		return nil, err
	}
	conn, err := rt.appDB.Pool().Acquire(ctx)
	if err != nil {
		localUnlock()
		return nil, err
	}
	lockID := mainAdvisoryKeyID(key)
	if try {
		var ok bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, lockID).Scan(&ok); err != nil {
			conn.Release()
			localUnlock()
			return nil, err
		}
		if !ok {
			conn.Release()
			localUnlock()
			return nil, fmt.Errorf("%w: %s", errBusy, busyMsg)
		}
	} else if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockID); err != nil {
		_ = conn.Conn().Close(context.Background())
		conn.Release()
		localUnlock()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var released bool
			if err := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock($1)`, lockID).Scan(&released); err != nil || !released {
				_ = conn.Conn().Close(context.Background())
			}
			conn.Release()
			localUnlock()
		})
	}, nil
}

func (rt *pgRuntime) withAdvisoryLock(ctx context.Context, key string, fn func() error) error {
	unlock, err := rt.acquireAdvisoryLock(ctx, key, false, key)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

// writeDelegationAtReservedID publishes a queued delegation at spec.ID in a
// single ACID transaction (used by bounded work submit).
func (rt *pgRuntime) writeDelegationAtReservedID(ctx context.Context, spec DelegationSpec, onAfterEvents func() error) (Delegation, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validDelegationID(spec.ID); err != nil {
		return Delegation{}, false, err
	}
	spec.CreatedAt = spec.CreatedAt.UTC().Truncate(time.Microsecond)
	if spec.Deadline != nil {
		d := spec.Deadline.UTC().Truncate(time.Microsecond)
		spec.Deadline = &d
	}
	var (
		out     Delegation
		existed bool
	)
	tx, err := rt.appDB.Pool().Begin(ctx)
	if err != nil {
		return Delegation{}, false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var existingGoal, existingBy string
	var existingTask *string
	var existingCreated time.Time
	err = tx.QueryRow(ctx, `SELECT goal, task_id, created_by, created_at FROM qm_core.delegations WHERE id = $1 FOR UPDATE`, spec.ID).
		Scan(&existingGoal, &existingTask, &existingBy, &existingCreated)
	if err == nil {
		eb := ""
		if existingTask != nil {
			eb = *existingTask
		}
		wantTask := ""
		if spec.Task != "" {
			var resolved *string
			if rerr := tx.QueryRow(ctx, `SELECT t.id FROM qm_core.tasks t WHERE t.id = $1`, spec.Task).Scan(&resolved); rerr == nil && resolved != nil {
				wantTask = *resolved
			}
		}
		if existingGoal == spec.Goal && (eb == spec.Task || eb == wantTask) && existingBy == spec.CreatedBy &&
			existingCreated.UTC().Truncate(time.Microsecond).Equal(spec.CreatedAt) {
			_ = tx.Commit(ctx)
			d, gerr := rt.runs.GetDelegation(ctx, spec.ID)
			if gerr != nil {
				return Delegation{}, false, gerr
			}
			out, gerr = storeConvert[Delegation](d)
			return out, true, gerr
		}
		return Delegation{}, false, fmt.Errorf("%w: delegation id %s already exists with different spec", errDelegation, spec.ID)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Delegation{}, false, err
	}
	var keyPtr *string
	if strings.TrimSpace(spec.Key) != "" {
		k := strings.TrimSpace(spec.Key)
		keyPtr = &k
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.delegations (id, client_key, goal, task_id, created_by, state, created_at, updated_at, deadline)
		VALUES ($1, $2, $3, (SELECT t.id FROM qm_core.tasks t WHERE t.id = NULLIF($4, '')), $5, 'queued', $6, $6, $7)`,
		spec.ID, keyPtr, spec.Goal, spec.Task, spec.CreatedBy, spec.CreatedAt, spec.Deadline); err != nil {
		return Delegation{}, false, err
	}
	ev := DelegationEvent{At: spec.CreatedAt, State: DelegationQueued, By: spec.CreatedBy}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.delegation_events (delegation_id, at, state, by_actor)
		VALUES ($1, $2, $3, $4)`,
		spec.ID, ev.At, ev.State, ev.By); err != nil {
		return Delegation{}, false, err
	}
	if onAfterEvents != nil {
		if err := onAfterEvents(); err != nil {
			return Delegation{}, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Delegation{}, false, err
	}
	out = foldDelegation(spec, []DelegationEvent{ev})
	emitDelegationLifecycleEvent(qmpEventRunCreated, out, spec.CreatedAt, spec.CreatedBy, spec.Goal)
	return out, existed, nil
}

// writeQueuedJobWithSpec publishes a content-addressed queued job in a single
// ACID transaction (used by bounded work submit).
func (rt *pgRuntime) writeQueuedJobWithSpec(ctx context.Context, spec JobSpec, onAfterEvents func() error) (JobView, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	spec.CreatedAt = spec.CreatedAt.UTC().Truncate(time.Microsecond)
	reqRaw, err := json.Marshal(spec.Request)
	if err != nil {
		return JobView{}, false, err
	}
	tx, err := rt.appDB.Pool().Begin(ctx)
	if err != nil {
		return JobView{}, false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var existingID string
	err = tx.QueryRow(ctx, `SELECT id FROM qm_core.jobs WHERE id = $1 FOR UPDATE`, spec.ID).Scan(&existingID)
	if err == nil {
		_ = tx.Commit(ctx)
		sSpec, sEvs, _, gerr := rt.runs.GetJob(ctx, spec.ID)
		if gerr != nil {
			return JobView{}, false, gerr
		}
		ms, cerr := storeConvert[JobSpec](sSpec)
		if cerr != nil {
			return JobView{}, false, cerr
		}
		me, cerr := storeConvert[[]jobEvent](sEvs)
		if cerr != nil {
			return JobView{}, false, cerr
		}
		return reconstructJob(ms, me, ms.CreatedAt), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return JobView{}, false, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.jobs (id, client_key, verb, target, task_id, request_json, state, created_at, updated_at)
		VALUES ($1, $2, $3, $4, (SELECT t.id FROM qm_core.tasks t WHERE t.id = NULLIF($4, '')), $5, 'queued', $6, $6)`,
		spec.ID, spec.Key, spec.Request.Verb, spec.Request.Target, reqRaw, spec.CreatedAt); err != nil {
		return JobView{}, false, err
	}
	task := ""
	if taskName.MatchString(spec.Request.Target) {
		task = spec.Request.Target
	}
	queuedEv := jobEvent{
		At:          spec.CreatedAt,
		Kind:        jobEventQueued,
		Task:        task,
		Class:       -1,
		Level:       -1,
		EffectiveBy: spec.Request.By,
	}
	evRaw, err := json.Marshal(queuedEv)
	if err != nil {
		return JobView{}, false, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.job_events (job_id, kind, payload, created_at)
		VALUES ($1, $2, $3, $4)`,
		spec.ID, queuedEv.Kind, evRaw, queuedEv.At); err != nil {
		return JobView{}, false, err
	}
	if onAfterEvents != nil {
		if err := onAfterEvents(); err != nil {
			return JobView{}, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return JobView{}, false, err
	}
	if terr := emitJobEventTelemetry(spec, queuedEv); terr != nil {
		return JobView{}, false, terr
	}
	return reconstructJob(spec, []jobEvent{queuedEv}, spec.CreatedAt), false, nil
}

func (rt *pgRuntime) listJobSpecs(ctx context.Context) ([]JobSpec, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := rt.appDB.Pool().Query(ctx, `SELECT id, client_key, request_json, created_at FROM qm_core.jobs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var specs []JobSpec
	for rows.Next() {
		var (
			spec    JobSpec
			reqRaw  []byte
			created time.Time
		)
		if err := rows.Scan(&spec.ID, &spec.Key, &reqRaw, &created); err != nil {
			return nil, err
		}
		spec.Version = jobSchemaVersion
		spec.CreatedAt = created.UTC()
		if err := json.Unmarshal(reqRaw, &spec.Request); err != nil {
			continue
		}
		if want, derr := spec.digest(); derr != nil || want != spec.ID {
			continue
		}
		specs = append(specs, spec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(specs, func(i, j int) bool {
		if !specs[i].CreatedAt.Equal(specs[j].CreatedAt) {
			return specs[i].CreatedAt.After(specs[j].CreatedAt)
		}
		return specs[i].ID > specs[j].ID
	})
	return specs, nil
}

func (rt *pgRuntime) listOutboxRemoteHosts(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := rt.appDB.Pool().Query(ctx, `
		SELECT DISTINCT host FROM qm_core.outbox_messages
		WHERE delivered_at IS NULL AND host <> 'local'
		ORDER BY host`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hosts []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		hosts = append(hosts, h)
	}
	return hosts, rows.Err()
}

func (rt *pgRuntime) deskEventExists(ctx context.Context, cursor string, at time.Time) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := rt.appDB.Pool().Query(ctx, `
		SELECT id, payload_json FROM qm_core.desk_events
		WHERE starts_with(id, $1)`, cursor+"-")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id  string
			raw []byte
		)
		if err := rows.Scan(&id, &raw); err != nil {
			return false, err
		}
		var e DeskEvent
		if json.Unmarshal(raw, &e) == nil && e.At.Equal(at) && deskEventNamed(id, e) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (rt *pgRuntime) listCardTasks(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := rt.appDB.Pool().Query(ctx, `
		SELECT task_id FROM qm_core.question_cards
		UNION
		SELECT DISTINCT task_id FROM qm_core.task_milestones
		ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (rt *pgRuntime) listLatestSignals(ctx context.Context, task string) ([]signalRecord, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		rows pgx.Rows
		err  error
	)
	if task != "" {
		rows, err = rt.appDB.Pool().Query(ctx, `
			SELECT DISTINCT ON (task_id, name)
				signal_id, task_id, name, seq, value, source, by_json, evidence_json, note, created_at
			FROM qm_core.signals
			WHERE task_id = $1
			ORDER BY task_id, name, id DESC`, task)
	} else {
		rows, err = rt.appDB.Pool().Query(ctx, `
			SELECT DISTINCT ON (task_id, name)
				signal_id, task_id, name, seq, value, source, by_json, evidence_json, note, created_at
			FROM qm_core.signals
			ORDER BY task_id, name, id DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []signalRecord
	for rows.Next() {
		var (
			r      signalRecord
			by, ev []byte
			at     time.Time
		)
		r.V = qmpVersion
		if err := rows.Scan(&r.ID, &r.Task, &r.Name, &r.Seq, &r.Value, &r.Source, &by, &ev, &r.Note, &at); err != nil {
			return nil, err
		}
		r.At = at.UTC()
		if len(by) > 0 {
			var a qmpActor
			if json.Unmarshal(by, &a) == nil {
				r.By = &a
			}
		}
		if len(ev) > 0 {
			_ = json.Unmarshal(ev, &r.Evidence)
			if len(r.Evidence) == 0 {
				r.Evidence = nil
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (rt *pgRuntime) setLeaseFence(ctx context.Context, resource string, n int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := rt.appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.resource_leases (resource, fencing, updated_at)
		VALUES ($1, $2, now())
		ON CONFLICT (resource) DO UPDATE SET fencing = GREATEST(qm_core.resource_leases.fencing, EXCLUDED.fencing), updated_at = now()`,
		resource, n)
	return err
}

func (rt *pgRuntime) findLease(ctx context.Context, id string) (leaseFound, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		res string
		raw []byte
	)
	err := rt.appDB.Pool().QueryRow(ctx, `
		SELECT resource, lease_json FROM qm_core.resource_leases
		WHERE lease_id = $1 LIMIT 1`, id).Scan(&res, &raw)
	if err == nil && len(raw) > 0 {
		var l leaseRecord
		if uerr := json.Unmarshal(raw, &l); uerr != nil {
			return leaseFound{}, false, uerr
		}
		return leaseFound{Dir: leaseDirFor(res), Resource: res, Current: &l}, true, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return leaseFound{}, false, err
	}
	var evRaw []byte
	err = rt.appDB.Pool().QueryRow(ctx, `
		SELECT resource, payload_json FROM qm_core.resource_lease_events
		WHERE lease_id = $1 ORDER BY id DESC LIMIT 1`, id).Scan(&res, &evRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return leaseFound{}, false, nil
	}
	if err != nil {
		return leaseFound{}, false, err
	}
	var ev leaseEvent
	if uerr := json.Unmarshal(evRaw, &ev); uerr != nil {
		return leaseFound{}, false, uerr
	}
	var cur *leaseRecord
	if sl, gerr := rt.ops.GetLease(ctx, res); gerr == nil && sl != nil {
		if conv, cerr := storeConvert[leaseRecord](sl); cerr == nil {
			cur = &conv
		}
	}
	return leaseFound{Dir: leaseDirFor(res), Resource: res, Current: cur, Last: &ev}, true, nil
}

func (rt *pgRuntime) inboxEventExists(ctx context.Context, cursor string, at time.Time) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := rt.appDB.Pool().Query(ctx, `
		SELECT id, COALESCE(task_id, ''), kind, created_at FROM qm_core.inbox_items
		WHERE starts_with(id, $1)`, cursor+"-")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	wantPrefix := fmt.Sprintf("%d-", at.UnixNano())
	wantMicro := at.UTC().Truncate(time.Microsecond)
	for rows.Next() {
		var (
			id, task, kind string
			createdAt      time.Time
		)
		if err := rows.Scan(&id, &task, &kind, &createdAt); err != nil {
			return false, err
		}
		if !strings.HasPrefix(id, wantPrefix) || !strings.HasSuffix(id, "-"+kind+".json") {
			continue
		}
		if !createdAt.UTC().Truncate(time.Microsecond).Equal(wantMicro) {
			continue
		}
		if task == "" || id == fmt.Sprintf("%d-%s-%s.json", at.UnixNano(), agentName(task), kind) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (rt *pgRuntime) listDelegationIDs(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := rt.appDB.Pool().Query(ctx, `SELECT id FROM qm_core.delegations ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (rt *pgRuntime) readDelegationSpec(ctx context.Context, id string) (DelegationSpec, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		spec     DelegationSpec
		key      string
		task     string
		created  time.Time
		deadline *time.Time
	)
	spec.Version = delegationSchemaVersion
	err := rt.appDB.Pool().QueryRow(ctx, `
		SELECT id, COALESCE(client_key, ''), goal, COALESCE(task_id, ''), created_by, created_at, deadline
		FROM qm_core.delegations
		WHERE id = $1`, id).
		Scan(&spec.ID, &key, &spec.Goal, &task, &spec.CreatedBy, &created, &deadline)
	if errors.Is(err, pgx.ErrNoRows) {
		return DelegationSpec{}, false, nil
	}
	if err != nil {
		return DelegationSpec{}, false, err
	}
	spec.Key = key
	spec.Task = task
	spec.CreatedAt = created.UTC()
	if deadline != nil {
		d := deadline.UTC()
		spec.Deadline = &d
	}
	return spec, true, nil
}

func (rt *pgRuntime) readDelegationSpecAndEvents(ctx context.Context, id string) (DelegationSpec, []DelegationEvent, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	spec, found, err := rt.readDelegationSpec(ctx, id)
	if err != nil || !found {
		return DelegationSpec{}, nil, found, err
	}

	rows, err := rt.appDB.Pool().Query(ctx, `
		SELECT at, state, canceled, notified, amended, summary, tasks, error_text, by_actor, result_json
		FROM qm_core.delegation_events
		WHERE delegation_id = $1
		ORDER BY id`, id)
	if err != nil {
		return DelegationSpec{}, nil, false, err
	}
	defer rows.Close()
	var events []DelegationEvent
	for rows.Next() {
		var (
			ev     DelegationEvent
			at     time.Time
			tasks  []string
			resRaw []byte
		)
		if err := rows.Scan(&at, &ev.State, &ev.Canceled, &ev.Notified, &ev.Amended, &ev.Summary, &tasks, &ev.Error, &ev.By, &resRaw); err != nil {
			return DelegationSpec{}, nil, false, err
		}
		ev.At = at.UTC()
		if len(tasks) > 0 {
			ev.Tasks = tasks
		}
		if len(resRaw) > 0 {
			var res RunResult
			if uerr := json.Unmarshal(resRaw, &res); uerr != nil {
				return DelegationSpec{}, nil, false, uerr
			}
			ev.Result = &res
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return DelegationSpec{}, nil, false, err
	}
	return spec, events, true, nil
}

func (rt *pgRuntime) readJobSpec(ctx context.Context, id string) (JobSpec, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		spec    JobSpec
		reqRaw  []byte
		created time.Time
	)
	spec.Version = jobSchemaVersion
	err := rt.appDB.Pool().QueryRow(ctx, `
		SELECT id, client_key, request_json, created_at
		FROM qm_core.jobs
		WHERE id = $1`, id).
		Scan(&spec.ID, &spec.Key, &reqRaw, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		return JobSpec{}, false, nil
	}
	if err != nil {
		return JobSpec{}, false, err
	}
	spec.CreatedAt = created.UTC()
	if err := json.Unmarshal(reqRaw, &spec.Request); err != nil {
		return JobSpec{}, false, err
	}
	return spec, true, nil
}

func (rt *pgRuntime) listDelegationWaits(ctx context.Context, id string) ([]delegationWaitState, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := rt.appDB.Pool().Query(ctx, `
		SELECT result_json FROM qm_core.idempotency_keys
		WHERE family = 'delegation-wait' AND object_id = $1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []delegationWaitState
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var st delegationWaitState
		if json.Unmarshal(raw, &st) != nil || st.Deadline.IsZero() {
			continue
		}
		st.Deadline = st.Deadline.UTC()
		out = append(out, st)
	}
	return out, rows.Err()
}

func (rt *pgRuntime) listJobIDs(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := rt.appDB.Pool().Query(ctx, `SELECT id FROM qm_core.jobs ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (rt *pgRuntime) hasWatches(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var exists bool
	err := rt.appDB.Pool().QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM qm_core.watches LIMIT 1)`).Scan(&exists)
	return exists, err
}

func (rt *pgRuntime) deleteDeskEscalations(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := rt.appDB.Pool().Exec(ctx, `DELETE FROM qm_core.desk_escalations WHERE id = 1`)
	return err
}

func (rt *pgRuntime) findDeskDelegationEvent(ctx context.Context, id string, kind DeskEventKind) (DeskEvent, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var raw []byte
	err := rt.appDB.Pool().QueryRow(ctx, `
		SELECT payload_json FROM qm_core.desk_events
		WHERE kind = $1 AND (delegation_id = $2 OR payload_json->>'delegation_id' = $2)
		ORDER BY created_at DESC
		LIMIT 1`, string(kind), id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeskEvent{}, false, nil
	}
	if err != nil {
		return DeskEvent{}, false, err
	}
	var e DeskEvent
	if uerr := json.Unmarshal(raw, &e); uerr != nil {
		return DeskEvent{}, false, uerr
	}
	return e, e.Kind == kind && e.DelegationID == id, nil
}

func (rt *pgRuntime) deskEventArchivedByID(ctx context.Context, id string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var exists bool
	err := rt.appDB.Pool().QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM qm_core.desk_events
			WHERE archived_at IS NOT NULL AND (id = $1 OR id = $2)
		)`, id+deskEventFileSuffix, id).Scan(&exists)
	return exists, err
}
