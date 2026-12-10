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
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/legacy"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func testFileSHA256(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestStoreLegacyDefaultZeroPostgresTouch proves that with [store] omitted or
// set to backend = "legacy", Quartermaster opens zero PostgreSQL connections,
// creates zero Postgres files or directories, and writes zero Postgres state.
func TestStoreLegacyDefaultZeroPostgresTouch(t *testing.T) {
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	for _, mode := range []string{"omitted", "explicit_legacy"} {
		t.Run(mode, func(t *testing.T) {
			closeRuntimeStores()
			root, err := os.MkdirTemp("/tmp", "qm-leg-*")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			cfgDir := filepath.Join(root, "cfg")
			stDir := filepath.Join(root, "state")
			pgDataDir := filepath.Join(root, "no-pg")
			pgSockDir := filepath.Join(root, "no-sock")
			if err := os.MkdirAll(cfgDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(stDir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
			t.Setenv("QUARTERMASTER_STATE_DIR", stDir)
			t.Setenv(storeBackendEnv, "")

			cfgText := "repo = \"/tmp/app\"\n"
			if mode == "explicit_legacy" {
				cfgText += fmt.Sprintf("\n[store]\nbackend = \"legacy\"\ndata_dir = %q\nsocket_dir = %q\n", pgDataDir, pgSockDir)
			}
			if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgText), 0o600); err != nil {
				t.Fatal(err)
			}

			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.isPostgresStore(os.Getenv) {
				t.Fatalf("legacy config unexpectedly enabled postgres")
			}
			if rt, ok, err := openRuntimePG(context.Background()); err != nil || ok || rt != nil {
				t.Fatalf("openRuntimePG under legacy = (%v, %v, %v), want (nil, false, nil)", rt, ok, err)
			}

			// Exercise state/autonomy/events/journal/inbox/friction/shims under legacy.
			now := time.Now().UTC().Truncate(time.Second)
			if err := saveCoreState(TickerState{LastTick: now, Threads: map[string]Snapshot{}, PRs: map[string]PR{}}); err != nil {
				t.Fatalf("saveCoreState: %v", err)
			}
			if st := loadState(); !st.LastTick.Equal(now) {
				t.Fatalf("loadState LastTick = %v, want %v", st.LastTick, now)
			}
			lvl := 5
			if err := saveAutonomy(autonomyState{Level: &lvl}); err != nil {
				t.Fatalf("saveAutonomy: %v", err)
			}
			if a, err := loadAutonomy(); err != nil || a.Level == nil || *a.Level != 5 {
				t.Fatalf("loadAutonomy = (%+v, %v)", a, err)
			}
			if autonomyStopped() {
				t.Fatalf("autonomyStopped unexpectedly true")
			}
			if _, err := eventLogAppend(qmpEvent{Kind: qmpEventRunCreated, Audience: []string{"desk"}, Text: "legacy event"}); err != nil {
				t.Fatalf("eventLogAppend: %v", err)
			}
			if err := appendJournal(journalRecord{At: now, Kind: journalCheck, Bead: "t-1", Class: 2, Pass: true, Text: "legacy check"}); err != nil {
				t.Fatalf("appendJournal: %v", err)
			}
			if err := writeEvent(Event{Bead: "t-1", Kind: EventReady, Summary: "legacy inbox", At: now}); err != nil {
				t.Fatalf("writeEvent: %v", err)
			}
			if _, _, err := recordFrictionInDir(stDir, FrictionInput{Category: "tooling", Summary: "legacy friction", Source: "cli", At: now}); err != nil {
				t.Fatalf("recordFrictionInDir: %v", err)
			}
			if _, err := writeShims(filepath.Join(root, "quartermaster")); err != nil {
				t.Fatalf("writeShims: %v", err)
			}
			if _, err := os.Stat(filepath.Join(stDir, "shims", "bd")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("shims/bd must not exist in legacy mode: %v", err)
			}

			// Zero Postgres pools cached and zero Postgres directories/files created.
			pgRuntimeMu.Lock()
			cachedPools := len(pgRuntimeCache)
			pgRuntimeMu.Unlock()
			if cachedPools != 0 {
				t.Fatalf("pgRuntimeCache has %d entries under legacy, want 0", cachedPools)
			}
			for _, p := range []string{pgDataDir, pgSockDir} {
				if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("Postgres path %s must not be created under legacy: %v", p, err)
				}
			}
		})
	}
}

// TestStoreCutoverParityAndRollbackE2E exercises the complete cutover and
// rollback lifecycle against ONE shared ephemeral local PostgreSQL cluster:
//  1. Seed legacy Dolt + state-dir fixture and snapshot frozen file hashes.
//  2. Run `store import --dry-run`, live `store import`, and `--verify-only`.
//  3. Flip `[store] backend = "postgres"` in config.toml and verify parity
//     across tasks, [repo_prefixes], guarded close/authority, autonomy, ticker
//     + LISTEN qm_ticker, review loops (idle marker + --reset same-head),
//     event log + LISTEN qm_events + cur1.* + notify feed + D9 local keys,
//     delegations/jobs/QMP keys, all operational stores, and `query`.
//  4. Verify frozen legacy files remained byte-identical during Postgres runs.
//  5. Run `store export-legacy`, test `QUARTERMASTER_STORE=legacy` override,
//     flip config back to `"legacy"`, stop Postgres, and verify legacy resumes.
func TestStoreCutoverParityAndRollbackE2E(t *testing.T) {
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	fx := newEphemeralStoreFixture(t)
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	if _, err := storeInit(opsEnv, fx.flags, false); err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	// Separate config dir, legacy beads dir, and shared state dir.
	cfgDir := filepath.Join(fx.root, "qm-cfg")
	beadsDir := filepath.Join(fx.root, "legacy-beads")
	binDir := filepath.Join(fx.root, "stub-bin")
	repoMain := filepath.Join(fx.root, "repo-app")
	repoInfra := filepath.Join(fx.root, "repo-infra")
	for _, d := range []string{cfgDir, beadsDir, binDir, repoMain, repoInfra} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", fx.stateDir)
	t.Setenv(storeBackendEnv, "")

	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-20 * time.Minute)

	// 1. Seed legacy Dolt fixture + legacy state-dir files.
	if err := os.WriteFile(filepath.Join(beadsDir, "last-touched"), []byte("1730000001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"embedded"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tasksJSON, err := json.Marshal([]store.Task{
		{
			ID: "leg-1", Title: "Legacy imported open task", Notes: "initial note",
			Status: store.StatusOpen, Priority: 1, Type: "task", Labels: []string{"repo:infra"},
			CreatedAt: t0, UpdatedAt: t0,
		},
		{
			ID: "leg-2", Title: "Legacy imported closed task",
			Status: store.StatusClosed, Priority: 2, Type: "bug", CloseReason: "shipped",
			CreatedAt: t0, UpdatedAt: t0, ClosedAt: t0,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	readyJSON, err := json.Marshal([]store.Task{
		{ID: "leg-1", Title: "Legacy imported open task", Status: store.StatusOpen, Priority: 1, CreatedAt: t0, UpdatedAt: t0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "tasks.json"), tasksJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "ready.json"), readyJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "memories.json"), []byte(`[{"key":"seed.pref","value":"keep-safe"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	bdStub := "#!/usr/bin/env bash\n" +
		"set -euo pipefail\n" +
		"if [[ \"${1:-}\" == \"--readonly\" ]]; then shift; fi\n" +
		"case \"${1:-}\" in\n" +
		"  list) cat " + strconv.Quote(filepath.Join(fx.root, "tasks.json")) + " ;;\n" +
		"  ready) cat " + strconv.Quote(filepath.Join(fx.root, "ready.json")) + " ;;\n" +
		"  memories) cat " + strconv.Quote(filepath.Join(fx.root, "memories.json")) + " ;;\n" +
		"  *) echo \"unexpected bd subcommand: $*\" >&2; exit 2 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(bdStub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx := context.Background()
	leg, err := legacy.Open(legacy.Config{StateDir: fx.stateDir, Now: func() time.Time { return t0 }})
	if err != nil {
		t.Fatalf("legacy.Open: %v", err)
	}
	if _, err := leg.Events().Append(ctx, store.ProtocolEvent{
		Kind: store.EventKindRunCreated, Audience: []string{"desk"}, Subject: store.EventSubject{Bead: "leg-1"}, Text: "pre-cutover event",
	}); err != nil {
		t.Fatalf("legacy event append: %v", err)
	}
	seedLevel := 5
	if err := leg.Ops().SaveAutonomy(ctx, store.AutonomyState{
		Level: &seedLevel,
		Leases: map[string]store.AutonomyLease{
			"":      {Level: 8, Until: now.Add(2 * time.Hour)},
			"leg-1": {Level: 8, Until: now.Add(3 * time.Hour)},
		},
	}); err != nil {
		t.Fatalf("legacy SaveAutonomy: %v", err)
	}
	if _, _, err := leg.Friction().Record(ctx, store.FrictionInput{
		Category: "tooling", Summary: "pre-cutover friction", Bead: "leg-1", Source: "cli", At: t0,
	}); err != nil {
		t.Fatalf("legacy Friction.Record: %v", err)
	}
	// Seed D9 local 0600 tap/secret outside PGDATA.
	if err := os.MkdirAll(filepath.Join(fx.stateDir, "tap"), 0o700); err != nil {
		t.Fatal(err)
	}
	tapSecretPath := filepath.Join(fx.stateDir, "tap", "secret")
	if err := os.WriteFile(tapSecretPath, bytes.Repeat([]byte("s"), 32), 0o600); err != nil {
		t.Fatal(err)
	}
	cursorKeyPath := filepath.Join(fx.stateDir, "events", "cursor.key")

	// Seed frozen legacy desk/escalations.json and outbox notice files to prove
	// Postgres operations never delete or mutate frozen legacy state-dir files.
	legacyEscPath := deskEscalationsPath()
	if err := os.MkdirAll(filepath.Dir(legacyEscPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyEscPath, []byte(`{"version":1,"seen":{},"routed":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyNoticePath := noticePath(localHost, "leg-1")
	if err := os.MkdirAll(filepath.Dir(legacyNoticePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyNoticePath, []byte("frozen legacy notice\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Capture checksums of frozen legacy files before cutover.
	frozenFiles := []string{
		filepath.Join(fx.stateDir, "autonomy.json"),
		filepath.Join(fx.stateDir, "events", "log.jsonl"),
		filepath.Join(fx.stateDir, "friction.jsonl"),
		legacyEscPath,
		legacyNoticePath,
		tapSecretPath,
		cursorKeyPath,
	}
	frozenBefore := make(map[string]string, len(frozenFiles))
	for _, p := range frozenFiles {
		frozenBefore[p] = testFileSHA256(t, p)
	}

	// 2. Run dry-run, live import, and --verify-only.
	importArgs := func(extra ...string) []string {
		base := []string{
			"--from-beads", beadsDir,
			"--from-state", fx.stateDir,
			"--data-dir", fx.flags.dataDir,
			"--config-dir", fx.flags.configDir,
			"--backup-dir", fx.flags.backupDir,
			"--socket-dir", fx.flags.socketDir,
			"--database", fx.flags.database,
			"--port", strconv.Itoa(fx.flags.port),
		}
		return append(base, extra...)
	}
	if err := storeImportCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, importArgs("--dry-run", "--json")); err != nil {
		t.Fatalf("store import --dry-run: %v", err)
	}
	if err := storeImportCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, importArgs("--json")); err != nil {
		t.Fatalf("store import: %v", err)
	}
	if err := storeImportCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, importArgs("--verify-only", "--json")); err != nil {
		t.Fatalf("store import --verify-only: %v", err)
	}

	// 3. Flip config.toml to [store] backend = "postgres".
	writeBackendConfig := func(backend string) Config {
		t.Helper()
		cfgBody := fmt.Sprintf(`repo = %q
beads_dir = %q
operator = "alice"

[repos]
repo-app = %q
infra = %q

[repo_prefixes]
repo-app = "app"
infra = "inf"

[store]
backend = %q
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
`, repoMain, beadsDir, repoMain, repoInfra, backend,
			fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir, fx.flags.backupDir,
			fx.flags.socketDir, fx.flags.database, fx.flags.port)
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig(%s): %v", backend, err)
		}
		return cfg
	}

	cfg := writeBackendConfig(storeBackendPG)
	if !cfg.isPostgresStore(os.Getenv) {
		t.Fatalf("expected postgres store active after config flip")
	}
	if _, err := writeShims(filepath.Join(fx.root, "quartermaster")); err != nil {
		t.Fatalf("writeShims(postgres): %v", err)
	}
	if _, err := os.Stat(filepath.Join(fx.stateDir, "shims", "bd")); err != nil {
		t.Fatalf("expected shims/bd written under postgres: %v", err)
	}

	// 3a. Tasks, memories, [repo_prefixes], and imported ID preservation.
	t.Run("tasks_prefixes_and_memories", func(t *testing.T) {
		bd := Beads{}
		got, err := bd.Show("leg-1")
		if err != nil || got.ID != "leg-1" || got.Title != "Legacy imported open task" {
			t.Fatalf("Show(leg-1) = (%+v, %v)", got, err)
		}
		if v, err := bd.Recall("seed.pref"); err != nil || v != "keep-safe" {
			t.Fatalf("Recall(seed.pref) = (%q, %v)", v, err)
		}
		if err := bd.Remember("post.cutover", "pg-live"); err != nil {
			t.Fatalf("Remember: %v", err)
		}
		if v, err := bd.Recall("post.cutover"); err != nil || v != "pg-live" {
			t.Fatalf("Recall(post.cutover) = (%q, %v)", v, err)
		}
		created, err := bd.Create(BeadCreateOpts{
			Title:  "Infra Postgres task",
			Type:   "task",
			Labels: []string{"repo:infra"},
		})
		if err != nil {
			t.Fatalf("Create infra task: %v", err)
		}
		if !strings.HasPrefix(created.ID, "inf-") {
			t.Fatalf("created.ID = %q, want inf-*", created.ID)
		}
		sameChild, err := bd.Create(BeadCreateOpts{
			Title:  "Same-repo child",
			Parent: created.ID,
			Labels: []string{"repo:infra"},
		})
		if err != nil || sameChild.ID != created.ID+".1" {
			t.Fatalf("same-repo child = (%+v, %v), want %s.1", sameChild, err, created.ID)
		}
		crossChild, err := bd.Create(BeadCreateOpts{
			Title:  "Cross-repo child",
			Parent: created.ID,
			Labels: []string{"repo:repo-app"},
		})
		if err != nil || !strings.HasPrefix(crossChild.ID, "app-") {
			t.Fatalf("cross-repo child = (%+v, %v), want app-*", crossChild, err)
		}
		if err := bd.Note(created.ID, "post-cutover note"); err != nil {
			t.Fatalf("Note: %v", err)
		}
		if err := bd.SetPriority(created.ID, 0); err != nil {
			t.Fatalf("SetPriority: %v", err)
		}
		if err := bd.SetStatus(created.ID, StatusInProgress); err != nil {
			t.Fatalf("SetStatus: %v", err)
		}
		if err := bd.AddDep(sameChild.ID, created.ID); err != nil {
			t.Fatalf("AddDep: %v", err)
		}
		reloaded, err := bd.Show(created.ID)
		if err != nil || reloaded.Status != StatusInProgress || reloaded.Priority != 0 || !strings.Contains(reloaded.Notes, "post-cutover note") {
			t.Fatalf("reloaded created task = (%+v, %v)", reloaded, err)
		}
	})

	// 3b. Guarded close & PostgresAuthorityStore.
	t.Run("guarded_close_and_authority", func(t *testing.T) {
		// Unauthenticated/direct task & bd-compat close MUST fail closed.
		if err := run([]string{"task", "update", "leg-1", "--status", "closed"}); !errors.Is(err, store.ErrCloseRequiresAuthority) {
			t.Fatalf("task update --status closed err = %v, want ErrCloseRequiresAuthority", err)
		}
		if err := run([]string{"bd-compat", "close", "leg-1"}); !errors.Is(err, store.ErrCloseRequiresAuthority) {
			t.Fatalf("bd-compat close err = %v, want ErrCloseRequiresAuthority", err)
		}
		// Operator close via closeBead succeeds through qm_authority and writes qm_auth.close_proofs.
		var out bytes.Buffer
		env := liveCloseEnv(cfg)
		if err := closeBead(cfg, env, "leg-1", "verified cutover close", "alice", &out); err != nil {
			t.Fatalf("closeBead(leg-1): %v", err)
		}
		closed, err := Beads{}.Show("leg-1")
		if err != nil || closed.Status != StatusClosed {
			t.Fatalf("leg-1 after close = (%+v, %v), want closed", closed, err)
		}
		proofCount := strings.TrimSpace(fx.execSQL(t, "SELECT count(*) FROM qm_auth.close_proofs WHERE task_id = 'leg-1' AND close_mode = 'direct_local_operator';"))
		if !strings.Contains(proofCount, "1") {
			t.Fatalf("expected close_proofs row for leg-1, psql output = %q", proofCount)
		}
		// NewBeadsAuthority opens PostgresAuthorityStore (never embedded Dolt error).
		snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
			InstallationID:    "inst-pg-e2e-0001",
			HistoryLineage:    "inst-pg-e2e-0001",
			Mode:              waitauthority.AuthorityGradeAuthoritativeV2,
			MinVersion:        waitauthority.ProtocolVersion,
			Epoch:             1,
			FenceTerm:         1,
			Barrier:           waitauthority.BarrierActive,
			LastTimeHighWater: now,
		})
		wit, werr := waitauthority.NewInMemoryWitness(snap)
		if werr != nil {
			t.Fatalf("NewInMemoryWitness: %v", werr)
		}
		auth, perr := NewBeadsAuthority(Beads{}, "inst-pg-e2e-0001", waitauthority.EngineConfig{}, wit, waitauthority.NewFixedClock(now))
		if perr != nil || auth == nil || auth.Engine() == nil || auth.Backend() == nil {
			t.Fatalf("NewBeadsAuthority under postgres = (%v, %v)", auth, perr)
		}
	})

	// 3c. Autonomy (global "" <-> "*" lease mapping + stop flag).
	t.Run("autonomy_and_stop", func(t *testing.T) {
		st, err := loadAutonomy()
		if err != nil {
			t.Fatalf("loadAutonomy: %v", err)
		}
		if st.Level == nil || *st.Level != 5 {
			t.Fatalf("imported global level = %v, want 5", st.Level)
		}
		if _, ok := st.Leases[""]; !ok {
			t.Fatalf("expected global \"\" lease preserved across Postgres \"*\" mapping: %+v", st.Leases)
		}
		if _, ok := st.Leases["leg-1"]; !ok {
			t.Fatalf("expected per-task lease leg-1: %+v", st.Leases)
		}
		if st.Breakers == nil {
			st.Breakers = map[string]autonomyBreaker{}
		}
		st.Breakers["leg-1"] = autonomyBreaker{At: now, Reason: "test breaker"}
		if err := saveAutonomy(st); err != nil {
			t.Fatalf("saveAutonomy: %v", err)
		}
		reloaded, err := loadAutonomy()
		if err != nil || reloaded.Breakers["leg-1"].Reason != "test breaker" || reloaded.Leases[""].Level != 8 {
			t.Fatalf("reloaded autonomy = (%+v, %v)", reloaded, err)
		}
		if err := setAutonomyStopped(true, now); err != nil {
			t.Fatalf("setAutonomyStopped(true): %v", err)
		}
		if !autonomyStopped() {
			t.Fatalf("autonomyStopped() = false after set true")
		}
		if _, err := os.Stat(autonomyStopPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("autonomy-off file must not be created under postgres: %v", err)
		}
		if err := setAutonomyStopped(false, now); err != nil {
			t.Fatalf("setAutonomyStopped(false): %v", err)
		}
		if autonomyStopped() {
			t.Fatalf("autonomyStopped() = true after set false")
		}
	})

	// 3d. Ticker state, heartbeat skip, verify, inbox, and LISTEN qm_ticker.
	t.Run("ticker_inbox_verify_and_listen", func(t *testing.T) {
		var ts tickerStateStore
		st := ts.load()
		st.LastTick = now
		st.Login = "alice"
		st.Verified = map[string]VerifyMark{"leg-1": {Updated: now, Line: "ok"}}
		wrote, err := ts.save(st)
		if err != nil || !wrote {
			t.Fatalf("first tickerStateStore.save = (%v, %v), want (true, nil)", wrote, err)
		}
		st.LastTick = now.Add(15 * time.Second)
		wrote, err = ts.save(st)
		if err != nil || wrote {
			t.Fatalf("unchanged tick save = (%v, %v), want (false, nil) heartbeat-only", wrote, err)
		}
		loaded := loadState()
		if !loaded.LastTick.Equal(now.Add(15*time.Second)) || loaded.Login != "alice" {
			t.Fatalf("loadState = %+v", loaded)
		}
		loadVerifyStateInto(&loaded)
		if loaded.Verified["leg-1"].Line != "ok" {
			t.Fatalf("loadVerifyStateInto = %+v", loaded.Verified)
		}

		ev := Event{Bead: "leg-1", Kind: EventReady, Summary: "pg inbox item", At: now}
		if err := writeEvent(ev); err != nil {
			t.Fatalf("writeEvent: %v", err)
		}
		items, err := readInbox()
		if err != nil || len(items) != 1 || items[0].Summary != "pg inbox item" {
			t.Fatalf("readInbox = (%+v, %v)", items, err)
		}
		cursor := fmt.Sprintf("%d", ev.At.UnixNano())
		if !coordinatorEventExists(cursor, ev.At) {
			t.Fatalf("coordinatorEventExists(%s) = false", cursor)
		}
		if n, err := inboxDoneFiles([]string{items[0].File}); err != nil || n != 1 {
			t.Fatalf("inboxDoneFiles = (%d, %v)", n, err)
		}
		if after, err := readInbox(); err != nil || len(after) != 0 {
			t.Fatalf("readInbox after archive = (%+v, %v)", after, err)
		}

		// LISTEN qm_ticker wakes immediately on a task insert.
		rt, ok, err := openRuntimePG(ctx)
		if err != nil || !ok {
			t.Fatalf("openRuntimePG: ok=%v err=%v", ok, err)
		}
		ln, err := rt.tickerListener()
		if err != nil {
			t.Fatalf("tickerListener: %v", err)
		}
		wakeCh, _ := ln.Subscribe(ctx)
		if _, err := (Beads{}).Create(BeadCreateOpts{Title: "Wake ticker task"}); err != nil {
			t.Fatalf("Create wake task: %v", err)
		}
		select {
		case <-wakeCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for LISTEN qm_ticker wakeup on task insert")
		}
	})

	// 3e. Review loops: pre-round idle marker save AND --reset re-review of same head SHA.
	t.Run("review_loops_idle_marker_and_reset_same_head", func(t *testing.T) {
		target, err := (Beads{}).Create(BeadCreateOpts{Title: "Review loop task"})
		if err != nil {
			t.Fatalf("Create review target: %v", err)
		}
		headA := strings.Repeat("a", 40)
		// Pre-round idle marker save (State == "") must succeed cleanly under migration 0006.
		if err := saveReviewLoop(ReviewLoopState{
			Version:         reviewLoopSchemaVersion,
			Bead:            target.ID,
			State:           "",
			NotifiedHeadSHA: headA,
			UpdatedAt:       now,
		}); err != nil {
			t.Fatalf("saveReviewLoop idle marker: %v", err)
		}
		rEnv := reviewLoopEnv{
			cfg:  cfg,
			show: Beads{}.Show,
			note: Beads{}.Note,
			now:  func() time.Time { return now },
		}
		res1, err := requestReview(cfg, rEnv, target.ID, ReviewRequestOpts{HeadSHA: headA, By: "coordinator"})
		if err != nil || res1.State.CurrentRound != 1 || res1.State.State != reviewStatePending {
			t.Fatalf("requestReview round 1 = (%+v, %v)", res1, err)
		}
		if _, err := recordReviewVerdict(rEnv, target.ID, ReviewVerdictInput{
			HeadSHA:  headA,
			Verdict:  reviewVerdictCannotMerge,
			Summary:  "blocking findings",
			Findings: []ReviewFinding{{Summary: "needs fix"}},
			By:       "reviewer",
		}); err != nil {
			t.Fatalf("recordReviewVerdict: %v", err)
		}
		// Operator --reset allows re-reviewing the exact same headA without UNIQUE constraint collision.
		resReset, err := requestReview(cfg, rEnv, target.ID, ReviewRequestOpts{HeadSHA: headA, Reset: true, By: "alice"})
		if err != nil || resReset.State.CurrentRound != 1 || len(resReset.State.Rounds) != 1 {
			t.Fatalf("requestReview after --reset on same head = (%+v, %v)", resReset, err)
		}
		recs, err := readJournal(now.Add(-time.Minute))
		if err != nil {
			t.Fatalf("readJournal: %v", err)
		}
		foundReset := false
		for _, r := range recs {
			if r.Kind == journalReview && r.Bead == target.ID && r.Action == "reset" {
				foundReset = true
				break
			}
		}
		if !foundReset {
			t.Fatalf("expected review reset audit entry in journal, got %+v", recs)
		}
	})

	// 3f. Events, LISTEN qm_events, cur1.* scoped wait, notify feed, tap nonces, and D9 local keys.
	t.Run("events_listen_notify_tap_and_d9_keys", func(t *testing.T) {
		boundsBefore, err := readEventLogBounds()
		if err != nil || boundsBefore.LatestSeq < 1 {
			t.Fatalf("readEventLogBounds = (%+v, %v)", boundsBefore, err)
		}
		waitCh := make(chan EventPollResponse, 1)
		errCh := make(chan error, 1)
		go func() {
			resp, timedOut, werr := waitEventLog(ctx, EventPollRequest{
				Since:  boundsBefore.LatestSeq,
				Filter: EventFilter{Kinds: []string{"signal.*"}},
			}, 3*time.Second, nil)
			if werr != nil {
				errCh <- werr
				return
			}
			if timedOut {
				errCh <- errors.New("waitEventLog timed out")
				return
			}
			waitCh <- resp
		}()
		time.Sleep(100 * time.Millisecond)
		if _, err := eventLogAppend(qmpEvent{
			Kind:     qmpEventSignalSet,
			Audience: []string{"coordinator"},
			Subject:  qmpSubject{Bead: "leg-1"},
			Text:     "pg notify wakeup",
		}); err != nil {
			t.Fatalf("eventLogAppend: %v", err)
		}
		select {
		case werr := <-errCh:
			t.Fatalf("waitEventLog: %v", werr)
		case resp := <-waitCh:
			if len(resp.Events) != 1 || resp.Events[0].Text != "pg notify wakeup" {
				t.Fatalf("waitEventLog resp = %+v", resp)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("waitEventLog goroutine hung")
		}

		// Scoped cur1.* pagination over Postgres.
		scope := CursorScope{PrincipalID: "device:test-phone", Audience: "coordinator", StreamKind: cursorStreamEvents}
		page1, err := pollEventLogScoped(ScopedEventPollRequest{Scope: scope, Limit: 10, Now: now})
		if err != nil || len(page1.Events) == 0 || !strings.HasPrefix(page1.NextCursor, cursorPrefix) {
			t.Fatalf("pollEventLogScoped = (%+v, %v)", page1, err)
		}

		// Notify feed writes to Postgres events without creating notify/events.json.
		if err := appendNotifyFeedEvents([]NotifyEnvelope{{
			Version: 1, Event: "pr_ready", At: now.Format(time.RFC3339), Title: "PR ready", Body: "all checks green",
		}}); err != nil {
			t.Fatalf("appendNotifyFeedEvents: %v", err)
		}
		feed, err := loadNotifyFeed()
		if err != nil || len(feed.Events) == 0 || feed.Events[len(feed.Events)-1].Event != "pr_ready" {
			t.Fatalf("loadNotifyFeed = (%+v, %v)", feed, err)
		}
		if _, err := os.Stat(notifyEventsPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("notify/events.json must not be created under postgres: %v", err)
		}

		// Tap replay nonces via Postgres; tap/secret and cursor.key stay local 0600 outside PGDATA.
		spent1, err := consumeTapNonce("nonce-pg-1", now.Add(time.Hour), now)
		if err != nil || spent1 {
			t.Fatalf("first consumeTapNonce = (%v, %v), want (false, nil)", spent1, err)
		}
		spent2, err := consumeTapNonce("nonce-pg-1", now.Add(time.Hour), now)
		if err != nil || !spent2 {
			t.Fatalf("second consumeTapNonce = (%v, %v), want (true, nil)", spent2, err)
		}
		for _, kp := range []string{tapSecretPath, cursorKeyPath} {
			fi, err := os.Stat(kp)
			if err != nil {
				t.Fatalf("stat D9 key %s: %v", kp, err)
			}
			if fi.Mode().Perm() != 0o600 {
				t.Fatalf("D9 key %s mode = %04o, want 0600", kp, fi.Mode().Perm())
			}
			if strings.HasPrefix(filepath.Clean(kp), filepath.Clean(fx.paths.PGData)+string(filepath.Separator)) {
				t.Fatalf("D9 key %s must live outside PGDATA %s", kp, fx.paths.PGData)
			}
		}
	})

	// 3g. Delegations, jobs, QMP idempotency keys, and operational stores.
	t.Run("runs_and_operational_stores", func(t *testing.T) {
		// Delegations.
		dlg, err := CreateDelegation(DelegationRequest{Key: "req-k1", Goal: "Ship cutover", Bead: "leg-1", CreatedBy: "desk"}, now)
		if err != nil || dlg.State != DelegationQueued {
			t.Fatalf("CreateDelegation = (%+v, %v)", dlg, err)
		}
		dup, err := CreateDelegation(DelegationRequest{Key: "req-k1", Goal: "Ship cutover", Bead: "leg-1", CreatedBy: "desk"}, now)
		if err != nil || !dup.Deduped || dup.ID != dlg.ID {
			t.Fatalf("CreateDelegation dedupe = (%+v, %v)", dup, err)
		}
		if _, err := TransitionDelegation(dlg.ID, DelegationRunning, "started", "coordinator", now); err != nil {
			t.Fatalf("TransitionDelegation: %v", err)
		}
		if _, err := ReplyDelegation(dlg.ID, DelegationReply{State: DelegationDone, Summary: "all good", By: "coordinator"}, now, nil); err != nil {
			t.Fatalf("ReplyDelegation: %v", err)
		}
		if _, changed, err := AmendDelegation(dlg.ID, DelegationAmend{
			Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"all good amended"`)},
			By:    "coordinator",
		}, now); err != nil || !slices.Contains(changed, "summary") {
			t.Fatalf("AmendDelegation = (changed=%v, err=%v)", changed, err)
		}

		// Jobs, answer claims, task holds.
		jv, err := submitJob(JobRequest{Verb: JobVerbStatus, Target: "leg-1", By: "coordinator", Class: 0}, "job-k1", now)
		if err != nil || jv.State != JobStateQueued {
			t.Fatalf("submitJob = (%+v, %v)", jv, err)
		}
		if _, _, err := loadJob(jv.Job[:8]); err != nil {
			t.Fatalf("loadJob prefix: %v", err)
		}
		if owner, claimed, err := claimJobAnswer("prompt", "leg-1", "deadbeef", jv.Job, now); err != nil || !claimed || owner != jv.Job {
			t.Fatalf("claimJobAnswer = (%q, %v, %v)", owner, claimed, err)
		}
		if err := setJobHold(jobHoldRecord{Bead: "leg-1", JobID: jv.Job, By: "alice", Why: "hold", At: now}); err != nil {
			t.Fatalf("setJobHold: %v", err)
		}
		if h, ok := isJobHeld("leg-1"); !ok || h.Why != "hold" {
			t.Fatalf("isJobHeld = (%+v, %v)", h, ok)
		}
		if had, err := clearJobHold("leg-1"); err != nil || !had {
			t.Fatalf("clearJobHold = (%v, %v)", had, err)
		}

		// Cards & milestones, messages, signals, leases.
		if _, err := appendMilestone(cardEnv{now: func() time.Time { return now }}, "leg-1", milestoneInput{Phase: "verified", Summary: "pg ok"}); err != nil {
			t.Fatalf("appendMilestone: %v", err)
		}
		if ms, err := readMilestones("leg-1"); err != nil || len(ms) != 1 {
			t.Fatalf("readMilestones = (%+v, %v)", ms, err)
		}
		msg := messageRecord{V: qmpVersion, ID: "msg-0123456789ab", To: messageTo{Bead: "leg-1"}, Text: "hello", State: messageQueued, CreatedAt: now}
		if err := writeMessage(msg); err != nil {
			t.Fatalf("writeMessage: %v", err)
		}
		if gotMsg, err := readMessage(msg.ID); err != nil || gotMsg.Text != "hello" {
			t.Fatalf("readMessage = (%+v, %v)", gotMsg, err)
		}
		if _, _, err := emitSignal(signalEmitRequest{V: qmpVersion, Bead: "leg-1", Name: "deploy", Value: "ok", Source: "asserted"}, nil, now); err != nil {
			t.Fatalf("emitSignal: %v", err)
		}
		if sigs, err := listSignals("leg-1"); err != nil || len(sigs) != 1 || sigs[0].Value != "ok" {
			t.Fatalf("listSignals = (%+v, %v)", sigs, err)
		}
		lRes, err := acquireLease(leaseAcquireRequest{V: qmpVersion, Resource: "deploy:cutover-test", Bead: "leg-1", TTLSeconds: 300}, nil, now)
		if err != nil || lRes.Fencing != 1 {
			t.Fatalf("acquireLease = (%+v, %v)", lRes, err)
		}
		if _, err := renewLease(lRes.ID, "leg-1", 600*time.Second, nil, now); err != nil {
			t.Fatalf("renewLease: %v", err)
		}
		if _, err := releaseLease(lRes.ID, "leg-1", nil, now); err != nil {
			t.Fatalf("releaseLease: %v", err)
		}

		// Watches, timers, schedules, snoozes, source health, plans, workflows, councils, distill, friction, outbox, desk, notify, desktop, inbox runner, digest, layer2 decisions.
		if err := withWatchStoreLock(func(s *watchStore) (bool, error) {
			s.Watches = append(s.Watches, Watch{ID: "w-1", Bead: "leg-1", Kind: WatchKindSignal, Status: WatchStatusActive, CreatedAt: now})
			return true, nil
		}); err != nil {
			t.Fatalf("withWatchStoreLock: %v", err)
		}
		if ws, err := loadWatches(); err != nil || len(ws) != 1 {
			t.Fatalf("loadWatches = (%+v, %v)", ws, err)
		}
		tm, err := addTimer(timerAddRequest{Bead: "leg-1", DueAt: now.Add(time.Hour), Reason: "check back", Now: now})
		if err != nil {
			t.Fatalf("addTimer: %v", err)
		}
		if _, _, err := cancelTimer(tm.ID, "", now); err != nil {
			t.Fatalf("cancelTimer: %v", err)
		}
		if err := withScheduleLock(func(st *ScheduleState) (bool, error) {
			st.Schedules["nightly"] = ScheduleStateEntry{LastFiredAt: now}
			return true, nil
		}); err != nil {
			t.Fatalf("withScheduleLock: %v", err)
		}
		if err := mutateSnoozeState(now, func(st *SnoozeState) error {
			st.Beads["leg-1"] = SnoozeEntry{Until: now.Add(time.Hour), CreatedAt: now}
			return nil
		}); err != nil {
			t.Fatalf("mutateSnoozeState: %v", err)
		}
		if err := recordSourceError(SourceGitHub, errors.New("rate limit"), now, false); err != nil {
			t.Fatalf("recordSourceError: %v", err)
		}
		if err := recordSourceOK(SourceGitHub, now.Add(time.Second)); err != nil {
			t.Fatalf("recordSourceOK: %v", err)
		}
		pl := Plan{
			Bead: "leg-1",
			Steps: []Step{{
				Op:     "github.pr.merge",
				Target: "github:org/repo#1",
				Pre:    map[string]string{"head_sha": strings.Repeat("b", 40)},
			}},
		}
		pDigest, err := pl.digest()
		if err != nil {
			t.Fatalf("plan digest: %v", err)
		}
		if err := storePlan(pl, pDigest); err != nil {
			t.Fatalf("storePlan: %v", err)
		}
		if err := appendPlanEvent(pDigest, planEvent{At: now, Kind: planChecked, Class: 4}); err != nil {
			t.Fatalf("appendPlanEvent: %v", err)
		}
		if _, d, err := loadPlan(pDigest[:10]); err != nil || d != pDigest {
			t.Fatalf("loadPlan = (%q, %v)", d, err)
		}
		wf := WorkflowSpec{Version: workflowSchemaVersion, ID: "wf-20261210-120000-abcd1234", Bead: "leg-1", Created: now, Steps: []WorkflowStep{{Name: "s1", Kind: wfStepPlan}}}
		wf.Digest, err = wf.digest()
		if err != nil {
			t.Fatalf("wf digest: %v", err)
		}
		if err := storeWorkflowSpec(wf); err != nil {
			t.Fatalf("storeWorkflowSpec: %v", err)
		}
		if _, _, err := loadWorkflow(wf.ID[:10]); err != nil {
			t.Fatalf("loadWorkflow: %v", err)
		}
		if err := saveCouncil(CouncilState{Version: councilSchemaVersion, Bead: "leg-1", Phase: councilPhaseDone, UpdatedAt: now}); err != nil {
			t.Fatalf("saveCouncil: %v", err)
		}
		if c, ok, err := loadCouncil("leg-1"); err != nil || !ok || c.Phase != councilPhaseDone {
			t.Fatalf("loadCouncil = (%+v, %v, %v)", c, ok, err)
		}
		if err := saveDistillStore(DistillStore{Version: distillSchemaVersion, LastScanAt: now, Proposals: []DistillProposal{}}); err != nil {
			t.Fatalf("saveDistillStore: %v", err)
		}
		if _, _, err := recordFrictionInDir(fx.stateDir, FrictionInput{Category: "ci", Summary: "post-cutover friction", Bead: "leg-1", Source: "cli", At: now}); err != nil {
			t.Fatalf("recordFrictionInDir(pg): %v", err)
		}
		if frs, err := readFrictionFromDir(fx.stateDir, time.Time{}); err != nil || len(frs) < 2 {
			t.Fatalf("readFrictionFromDir(pg) = (%d items, %v), want >= 2", len(frs), err)
		}
		if err := queueBriefOn(localHost, "worker-a", "brief text"); err != nil {
			t.Fatalf("queueBriefOn: %v", err)
		}
		moveQueuedBrief("worker-a", "worker-b")
		if err := clearQueuedOutbox("worker-b"); err != nil {
			t.Fatalf("clearQueuedOutbox: %v", err)
		}
		if err := withOutboxLedgerLock(func() error {
			l, err := loadOutboxLedger()
			if err != nil {
				return err
			}
			l.Channels[OutboxSurfaceDesk] = OutboxSurfaceState{Cursor: "c1", UpdatedAt: now, Entries: map[string]OutboxEntry{}}
			return saveOutboxLedgerLocked(l)
		}); err != nil {
			t.Fatalf("outbox ledger: %v", err)
		}
		deskName, err := writeDeskEvent(DeskEvent{Kind: DeskDelegationDone, DelegationID: dlg.ID, Summary: "done", At: now})
		if err != nil || deskName == "" {
			t.Fatalf("writeDeskEvent = (%q, %v)", deskName, err)
		}
		deskItems, err := readDeskEvents()
		if err != nil || len(deskItems) != 1 {
			t.Fatalf("readDeskEvents = (%+v, %v)", deskItems, err)
		}
		deskCursor := fmt.Sprintf("%019d", deskItems[0].At.UnixNano())
		if !deskEventExists(deskCursor, deskItems[0].At) {
			t.Fatalf("deskEventExists(%s) = false", deskCursor)
		}
		if n, err := deskEventsDoneFiles([]string{deskName}); err != nil || n != 1 {
			t.Fatalf("deskEventsDoneFiles = (%d, %v)", n, err)
		}
		if err := saveNotifyStatus(notifyStatusFile{Version: notifyStatusVersion, Sinks: map[string]notifySinkState{"s1": {LastState: "submitted"}}, Episodes: map[string]notifyEpisode{}}); err != nil {
			t.Fatalf("saveNotifyStatus: %v", err)
		}
		if err := saveDesktop(desktopJournal{Version: 1, Items: map[string]desktopReceipt{}}); err != nil {
			t.Fatalf("saveDesktop: %v", err)
		}
		if err := saveInboxRunnerState(InboxRunnerState{Version: 1, LastRunAt: now, Attempts: map[string]InboxRunnerAttempt{}}); err != nil {
			t.Fatalf("saveInboxRunnerState: %v", err)
		}
		if err := saveDigestState(digestState{At: now}); err != nil {
			t.Fatalf("saveDigestState: %v", err)
		}
		if err := saveLayer2Decision(layer2Decision{Hash: "12345678", RaisedAt: now, LastRaisedAt: now, Raised: 1}); err != nil {
			t.Fatalf("saveLayer2Decision: %v", err)
		}
		if d2, err := loadLayer2Decision("12345678"); err != nil || d2.Raised != 1 {
			t.Fatalf("loadLayer2Decision = (%+v, %v)", d2, err)
		}
	})

	// 3g2. Strict work run reads (ListRuns/GetRunLocal/GetRunCanonical), CancelWorkRun, and absent-bead delegation retry.
	t.Run("work_runs_strict_and_cancel", func(t *testing.T) {
		caller := WorkCaller{PrincipalID: "local:test", ActorKind: qmpKindCoordinator, ActorName: "coordinator"}
		wOpts := WorkWriteOptions{StateDir: fx.stateDir, Now: func() time.Time { return now }, Caller: caller}
		subGoal, err := SubmitWorkRun(WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: "sub-goal-e2e-1",
			Kind:           WorkRunKindGoal,
			Goal:           "Verify Postgres strict work run reads",
			Bead:           "leg-1",
		}, wOpts)
		if err != nil {
			t.Fatalf("SubmitWorkRun(goal): %v", err)
		}
		subVerb, err := SubmitWorkRun(WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: "sub-verb-e2e-1",
			Kind:           WorkRunKindVerb,
			Verb:           JobVerbStatus,
			Target:         "leg-1",
		}, wOpts)
		if err != nil {
			t.Fatalf("SubmitWorkRun(verb): %v", err)
		}

		// ListRuns / GetRunLocal / GetRunCanonical must see Postgres runs with zero legacy files.
		listEnv, err := ListRuns(WorkRunListFilter{}, WorkRunOptions{StateDir: fx.stateDir, Now: now})
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}
		var sawGoal, sawVerb bool
		for _, r := range listEnv.Runs {
			if r.RunID == subGoal.Admission.RunID {
				sawGoal = true
			}
			if r.RunID == subVerb.Admission.RunID {
				sawVerb = true
			}
		}
		if !sawGoal || !sawVerb {
			t.Fatalf("ListRuns missing submitted Postgres runs: goal=%v verb=%v total=%d", sawGoal, sawVerb, len(listEnv.Runs))
		}
		gotGoal, err := GetRunCanonical(subGoal.Admission.RunID, WorkRunOptions{StateDir: fx.stateDir, Now: now})
		if err != nil || gotGoal.State != DelegationQueued {
			t.Fatalf("GetRunCanonical(goal) = (%+v, %v)", gotGoal, err)
		}
		gotVerb, err := GetRunLocal(subVerb.Admission.LegacyRef.ID, WorkRunOptions{StateDir: fx.stateDir, Now: now})
		if err != nil || gotVerb.State != JobStateQueued {
			t.Fatalf("GetRunLocal(verb) = (%+v, %v)", gotVerb, err)
		}

		// CancelWorkRun cancels queued Postgres goal run and records done idempotency key in Postgres.
		canceled, err := CancelWorkRun(WorkCancelRequest{
			V:              qmpVersion,
			Op:             WorkOpRunCancel,
			IdempotencyKey: "cancel-goal-e2e-1",
			TargetKind:     WorkCancelTargetRun,
			TargetID:       subGoal.Admission.RunID,
			Reason:         "cutover cancel check",
		}, wOpts)
		if err != nil || canceled.Admission.Status != WorkAdmissionStatusCanceled {
			t.Fatalf("CancelWorkRun = (%+v, %v)", canceled, err)
		}
		afterCancel, err := GetRunCanonical(subGoal.Admission.RunID, WorkRunOptions{StateDir: fx.stateDir, Now: now})
		if err != nil || !afterCancel.Canceled || !afterCancel.Terminal {
			t.Fatalf("GetRunCanonical after cancel = (%+v, %v)", afterCancel, err)
		}

		// Failed cancel against an already-terminal run must NOT leave a stuck pending Postgres idempotency key.
		if _, err := CancelWorkRun(WorkCancelRequest{
			V:              qmpVersion,
			Op:             WorkOpRunCancel,
			IdempotencyKey: "cancel-terminal-retry-1",
			TargetKind:     WorkCancelTargetRun,
			TargetID:       subGoal.Admission.RunID,
			Reason:         "already terminal",
		}, wOpts); err == nil {
			t.Fatalf("expected CancelWorkRun on terminal run to fail")
		}
		lineage, err := WorkInstallationLineage(fx.stateDir)
		if err != nil {
			t.Fatalf("WorkInstallationLineage: %v", err)
		}
		failHash := WorkScopedKeyHash(lineage, caller.PrincipalID, WorkFamilyRunCancel, "cancel-terminal-retry-1")
		if exists, err := workKeyExists(fx.stateDir, failHash); err != nil || exists {
			t.Fatalf("workKeyExists after failed cancel = (%v, %v), want (false, nil)", exists, err)
		}

		// writeDelegationAtReservedID idempotent retry when spec.Bead is absent from qm_core.tasks.
		rt, ok, err := openRuntimePG(ctx)
		if err != nil || !ok {
			t.Fatalf("openRuntimePG: ok=%v err=%v", ok, err)
		}
		absSpec := DelegationSpec{
			Version:   delegationSchemaVersion,
			ID:        "dlg-aabbccddeeff",
			Goal:      "Absent task idempotent retry",
			Bead:      "missing-999",
			CreatedBy: "coordinator",
			CreatedAt: now,
		}
		if _, existed, err := rt.writeDelegationAtReservedID(ctx, absSpec, nil); err != nil || existed {
			t.Fatalf("first writeDelegationAtReservedID = (existed=%v, err=%v)", existed, err)
		}
		if _, existed, err := rt.writeDelegationAtReservedID(ctx, absSpec, nil); err != nil || !existed {
			t.Fatalf("retry writeDelegationAtReservedID = (existed=%v, err=%v), want (true, nil)", existed, err)
		}
	})

	// 3g3. Tap Inbox cards/milestones/plans and executor.resumeAll over Postgres without legacy dirs.
	t.Run("tapinbox_cards_plans_and_executor_resume", func(t *testing.T) {
		cardTarget, err := (Beads{}).Create(BeadCreateOpts{Title: "Tap card target"})
		if err != nil {
			t.Fatalf("Create card target: %v", err)
		}
		classTwo := 2
		if _, err := writeQuestionCard(cfg, cardEnv{
			show:      Beads{}.Show,
			note:      Beads{}.Note,
			setStatus: Beads{}.SetStatus,
			now:       func() time.Time { return now },
		}, cardTarget.ID, questionCardInput{
			Question: "Proceed with Postgres tap card?",
			Class:    &classTwo,
			Options:  []CardOption{{Number: 1, Label: "Yes"}, {Number: 2, Label: "No"}},
		}, "", "", ""); err != nil {
			t.Fatalf("writeQuestionCard: %v", err)
		}
		if _, err := appendMilestone(cardEnv{now: func() time.Time { return now }}, cardTarget.ID, milestoneInput{
			Phase: "verified", Summary: "tap milestone visible",
		}); err != nil {
			t.Fatalf("appendMilestone: %v", err)
		}
		if qc, ok := loadQuestionCard(cardTarget.ID); !ok || qc.Question != "Proceed with Postgres tap card?" {
			t.Fatalf("tap loadQuestionCard = (%+v, %v)", qc, ok)
		}
		if ms := loadMilestones(cardTarget.ID, 5); len(ms) != 1 || ms[0].Summary != "tap milestone visible" {
			t.Fatalf("tap loadMilestones = %+v", ms)
		}

		// Tap collectPendingPlans discovers checked pending plan stored only in Postgres.
		pendingPlan := Plan{
			Bead: cardTarget.ID,
			Steps: []Step{{
				Op:     "github.pr.merge",
				Target: "github:org/repo#42",
				Pre:    map[string]string{"head_sha": strings.Repeat("c", 40)},
			}},
		}
		pendingDigest, err := pendingPlan.digest()
		if err != nil {
			t.Fatalf("pendingPlan.digest: %v", err)
		}
		if err := storePlan(pendingPlan, pendingDigest); err != nil {
			t.Fatalf("storePlan(pending): %v", err)
		}
		if err := appendPlanEvent(pendingDigest, planEvent{At: now, Kind: planChecked, Class: 4, Level: 2, Pass: false, Why: "needs operator"}); err != nil {
			t.Fatalf("appendPlanEvent(pending): %v", err)
		}
		srv := &tapServer{fullCfg: cfg, env: promptEnv{show: Beads{}.Show}, logf: func(string, ...any) {}}
		pendingItems := srv.collectPendingPlans(map[string]Bead{cardTarget.ID: cardTarget}, now)
		foundPending := false
		for _, it := range pendingItems {
			if it.Digest == pendingDigest {
				foundPending = true
				break
			}
		}
		if !foundPending {
			t.Fatalf("tapServer.collectPendingPlans missed Postgres plan %s: got %+v", pendingDigest, pendingItems)
		}

		// executor.resumeAll discovers and completes an unfinished Postgres plan without legacy plans/.
		resumePlan := Plan{
			Bead: cardTarget.ID,
			Steps: []Step{{
				Op:     "github.pr.merge",
				Target: "github:org/repo#43",
				Pre:    map[string]string{"head_sha": strings.Repeat("d", 40)},
			}},
		}
		resumeDigest, err := resumePlan.digest()
		if err != nil {
			t.Fatalf("resumePlan.digest: %v", err)
		}
		if err := storePlan(resumePlan, resumeDigest); err != nil {
			t.Fatalf("storePlan(resume): %v", err)
		}
		if err := appendPlanEvent(resumeDigest, planEvent{At: now, Kind: planChecked, Class: 4, Level: 8, Pass: true}); err != nil {
			t.Fatalf("appendPlanEvent(checked): %v", err)
		}
		if err := appendPlanEvent(resumeDigest, planEvent{At: now, Kind: planApproved, Class: 4, Level: 8, By: "alice", Expires: now.Add(time.Hour)}); err != nil {
			t.Fatalf("appendPlanEvent(approved): %v", err)
		}
		// Record an in-flight intent so unfinished(events) is true (simulating crash mid-step).
		if err := appendPlanEvent(resumeDigest, planEvent{At: now, Kind: planIntent, Class: 4, Step: 1, Attempt: 1}); err != nil {
			t.Fatalf("appendPlanEvent(intent): %v", err)
		}
		var ranStep bool
		x := &executor{
			cfg:    cfg,
			show:   Beads{}.Show,
			active: Beads{}.Active,
			needsMe: func(id, note string) error {
				return nil
			},
			runners: map[string]opRunner{
				"github.pr.merge": e2eFakeOpRunner{doFn: func() (string, error) {
					ranStep = true
					return "merged", nil
				}},
			},
			now:   func() time.Time { return now },
			sleep: func(context.Context, time.Duration) {},
			logf:  func(string, ...any) {},
		}
		x.resumeAll(ctx)
		if !ranStep {
			t.Fatalf("executor.resumeAll did not resume unfinished Postgres plan %s", resumeDigest)
		}
		resumeEvs, err := readPlanEvents(resumeDigest)
		if err != nil || unfinished(resumeEvs) {
			t.Fatalf("plan %s still unfinished after executor.resumeAll: evs=%+v err=%v", resumeDigest, resumeEvs, err)
		}
	})

	// 3g4. Watch pass/settle, desk pending/archive/retire, source-health clear, notify reconcile, and autonomy notice clearing.
	t.Run("watch_desk_sourcehealth_notify_and_notice_guards", func(t *testing.T) {
		wTarget, err := (Beads{}).Create(BeadCreateOpts{Title: "Watch target"})
		if err != nil {
			t.Fatalf("Create watch target: %v", err)
		}
		if _, _, err := emitSignal(signalEmitRequest{V: qmpVersion, Bead: wTarget.ID, Name: "ready", Value: "yes", Source: "asserted"}, nil, now); err != nil {
			t.Fatalf("emitSignal: %v", err)
		}
		if err := withWatchStoreLock(func(s *watchStore) (bool, error) {
			s.Watches = append(s.Watches,
				Watch{ID: "w-pg-trig", Bead: wTarget.ID, Kind: WatchKindSignal, Label: "ready", Params: WatchParams{Signal: &SignalWatchParams{Bead: wTarget.ID, Name: "ready", Values: []string{"yes"}}}, Status: WatchStatusActive, OnTrigger: WatchOnTriggerInbox, Every: "30s", CreatedAt: now, NextCheck: now},
				Watch{ID: "w-pg-settle", Bead: wTarget.ID, Kind: WatchKindSignal, Label: "other", Params: WatchParams{Signal: &SignalWatchParams{Bead: wTarget.ID, Name: "other", Values: []string{"wait"}}}, Status: WatchStatusActive, OnTrigger: WatchOnTriggerInbox, Every: "30s", CreatedAt: now, NextCheck: now.Add(time.Hour)},
			)
			return true, nil
		}); err != nil {
			t.Fatalf("seed watches: %v", err)
		}
		wEnv := WatchEnv{
			Now:  func() time.Time { return now },
			Show: Beads{}.Show,
			Note: Beads{}.Note,
			Logf: func(string, ...any) {},
		}
		outcomes, err := runWatchesPassOf(cfg, wEnv, []Thread{{Bead: wTarget}}, nil, watchFilter{Kinds: []WatchKind{WatchKindSignal}}, true)
		if err != nil {
			t.Fatalf("runWatchesPassOf: %v", err)
		}
		triggered := false
		for _, o := range outcomes {
			if o.Watch.ID == "w-pg-trig" && o.Action == "triggered" {
				triggered = true
			}
		}
		if !triggered {
			t.Fatalf("expected w-pg-trig to trigger under Postgres without watches.json, got %+v", outcomes)
		}
		settled, err := settleLocalWatches(wTarget.ID, WatchKindSignal, func(w Watch) bool { return w.ID == "w-pg-settle" }, "settled in test")
		if err != nil || settled != 1 {
			t.Fatalf("settleLocalWatches = (%d, %v), want (1, nil)", settled, err)
		}

		// Desk pendingDeskEventsAfter, emitDeskDelegationEvent dedup, deskEventArchived, and retireDeskDecisions.
		dFin, err := CreateDelegation(DelegationRequest{Key: "desk-dedup-k1", Goal: "Desk dedup", Bead: wTarget.ID, CreatedBy: "desk"}, now)
		if err != nil {
			t.Fatalf("CreateDelegation(desk): %v", err)
		}
		if _, err := TransitionDelegation(dFin.ID, DelegationRunning, "go", "coordinator", now); err != nil {
			t.Fatalf("TransitionDelegation: %v", err)
		}
		dFin, err = ReplyDelegation(dFin.ID, DelegationReply{State: DelegationDone, Summary: "ok", By: "coordinator"}, now, nil)
		if err != nil {
			t.Fatalf("ReplyDelegation: %v", err)
		}
		if _, wrote, err := emitDeskDelegationEvent(dFin, now); err != nil || !wrote {
			t.Fatalf("first emitDeskDelegationEvent = (wrote=%v, err=%v)", wrote, err)
		}
		if _, wrote, err := emitDeskDelegationEvent(dFin, now.Add(time.Second)); err != nil || wrote {
			t.Fatalf("second emitDeskDelegationEvent = (wrote=%v, err=%v), want dedup (false, nil)", wrote, err)
		}
		pendItems, pendCount, issued, err := pendingDeskEventsAfter(0)
		if err != nil || pendCount == 0 || len(pendItems) == 0 || issued == 0 {
			t.Fatalf("pendingDeskEventsAfter(0) = (%d items, pending=%d, issued=%d, err=%v)", len(pendItems), pendCount, issued, err)
		}
		// Add a decision_needed desk event + escalation entry, then retireDeskDecisions().
		decFile, err := writeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Bead: wTarget.ID, Key: "k-retire", Question: "Q?", At: now.Add(2 * time.Second)})
		if err != nil || decFile == "" {
			t.Fatalf("writeDeskEvent(decision): %v", err)
		}
		if err := (deskEscalations{Version: 1, Seen: map[string]time.Time{"k-retire": now}, Routed: map[string]string{"k-retire": decFile}}).save(); err != nil {
			t.Fatalf("deskEscalations.save: %v", err)
		}
		if retiredN, err := retireDeskDecisions(); err != nil || retiredN < 1 {
			t.Fatalf("retireDeskDecisions = (%d, %v)", retiredN, err)
		}
		if !deskEventArchived(deskEventID(decFile)) {
			t.Fatalf("deskEventArchived(%s) = false after retireDeskDecisions", deskEventID(decFile))
		}
		escAfter, err := loadDeskEscalations()
		if err != nil || len(escAfter.Seen) != 0 || len(escAfter.Routed) != 0 {
			t.Fatalf("deskEscalations after retireDeskDecisions = (%+v, %v), want empty", escAfter, err)
		}

		// clearSourceHealth removes Postgres row when source-health.json is absent.
		if err := recordSourceError(SourceWatch, errors.New("boom"), now, true); err != nil {
			t.Fatalf("recordSourceError: %v", err)
		}
		if err := clearSourceHealth(SourceWatch); err != nil {
			t.Fatalf("clearSourceHealth: %v", err)
		}
		shAfter, err := loadSourceHealth()
		if err != nil {
			t.Fatalf("loadSourceHealth: %v", err)
		}
		if _, still := shAfter.Sources[SourceWatch]; still {
			t.Fatalf("expected SourceWatch cleared from Postgres source_health, got %+v", shAfter.Sources)
		}

		// reconcileNotifyWith clears resolved Postgres episodes even when notify/status.json is absent.
		if err := saveNotifyStatus(notifyStatusFile{
			Version: notifyStatusVersion,
			Sinks:   map[string]notifySinkState{},
			Episodes: map[string]notifyEpisode{
				wTarget.ID: {Bead: wTarget.ID, Reason: "needs_me", Detected: now, Active: true},
			},
		}); err != nil {
			t.Fatalf("saveNotifyStatus(active ep): %v", err)
		}
		if err := reconcileNotifyWith(ctx, cfg, notifyEnv{}, nil, nil, now.Add(time.Minute), nil); err != nil {
			t.Fatalf("reconcileNotifyWith: %v", err)
		}
		nsAfter, err := loadNotifyStatus()
		if err != nil || nsAfter.Episodes[wTarget.ID].Active {
			t.Fatalf("expected resolved episode inactive after reconcileNotifyWith, got %+v err=%v", nsAfter.Episodes, err)
		}

		// clearAutonomyNotice consumes Postgres autonomy outbox row without deleting frozen legacy notice file.
		rt, ok, err := openRuntimePG(ctx)
		if err != nil || !ok {
			t.Fatalf("openRuntimePG: ok=%v err=%v", ok, err)
		}
		if err := rt.ops.QueueOutbox(ctx, store.OutboxMessage{Host: localHost, Agent: "leg-1", Kind: "autonomy", Body: "level 8"}); err != nil {
			t.Fatalf("QueueOutbox(autonomy): %v", err)
		}
		clearAutonomyNotice(localHost, "leg-1")
		if _, had, err := rt.ops.ConsumeOutbox(ctx, localHost, "leg-1", "autonomy"); err != nil || had {
			t.Fatalf("expected autonomy outbox consumed by clearAutonomyNotice, got had=%v err=%v", had, err)
		}
	})

	// 3g5. shims/bd PATH injection without executor + coordinator/rpc envs + concurrent repoCfg -race check.
	t.Run("shims_bd_path_without_executor_and_repocfg_race", func(t *testing.T) {
		bdDir := bdShimDir()
		// With NO executor running, agentEnv, execEnv, rpcWorkerEnv, coordinatorExecEnv, and inboxRunnerProcessEnv
		// must prepend bd-shims on PATH and must NOT export BEADS_DIR.
		agentCmd := cfg.agentEnv("pi")
		if !strings.Contains(agentCmd, bdDir) || !strings.Contains(agentCmd, "unset BEADS_DIR") || strings.Contains(agentCmd, "BEADS_DIR=") {
			t.Fatalf("agentEnv(postgres) = %q, want bd-shims on PATH and no BEADS_DIR=", agentCmd)
		}
		if ex := execEnv("leg-1"); !strings.Contains(ex, bdDir) || strings.Contains(ex, "QUARTERMASTER_EXEC_SOCKET") {
			t.Fatalf("execEnv(no executor, postgres) = %q, want bd-shims only", ex)
		}
		if _, err := os.Stat(filepath.Join(bdDir, "bd")); err != nil {
			t.Fatalf("expected bd-shims/bd executable: %v", err)
		}
		if _, err := os.Stat(filepath.Join(bdDir, "gh")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("bd-shims must not contain gh shim: %v", err)
		}

		checkEnvSlice := func(label string, env []string) {
			t.Helper()
			var pathVal string
			for _, kv := range env {
				if strings.HasPrefix(kv, "BEADS_DIR=") {
					t.Fatalf("%s exported BEADS_DIR under postgres: %s", label, kv)
				}
				if v, ok := strings.CutPrefix(kv, "PATH="); ok {
					pathVal = v
				}
			}
			if !strings.HasPrefix(pathVal, bdDir+string(os.PathListSeparator)) && pathVal != bdDir {
				t.Fatalf("%s PATH = %q, want prefix %q", label, pathVal, bdDir)
			}
		}
		t.Setenv("BEADS_DIR", beadsDir)
		checkEnvSlice("rpcWorkerEnv", rpcWorkerEnv(cfg, "leg-1"))
		checkEnvSlice("coordinatorExecEnv", coordinatorExecEnv(cfg))
		checkEnvSlice("inboxRunnerProcessEnv", inboxRunnerProcessEnv(cfg, "pi", os.Environ()))

		// Concurrent openRuntimePG + Beads.Create exercises atomic pgRuntime.repoCfg under -race.
		var wg sync.WaitGroup
		errCh := make(chan error, 16)
		for i := range 4 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				for j := range 5 {
					if _, ok, err := openRuntimePG(ctx); err != nil || !ok {
						errCh <- fmt.Errorf("openRuntimePG: ok=%v err=%v", ok, err)
						return
					}
					if _, err := (Beads{}).Create(BeadCreateOpts{
						Title:  fmt.Sprintf("Concurrent task %d-%d", idx, j),
						Labels: []string{"repo:infra"},
					}); err != nil {
						errCh <- err
						return
					}
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent openRuntimePG/Create error: %v", err)
		}
	})

	// 3h. Read-only `quartermaster query` using configured [store] paths.
	t.Run("readonly_query", func(t *testing.T) {
		var qOut bytes.Buffer
		if err := queryCmd(liveQueryEnv(commandEnv{Cfg: cfg, Stdout: &qOut, Stderr: io.Discard}), []string{"--json", "SELECT count(*) AS n FROM qm_views.tasks_v"}); err != nil {
			t.Fatalf("queryCmd: %v", err)
		}
		var qr struct {
			Rows [][]any `json:"rows"`
		}
		if err := json.Unmarshal(qOut.Bytes(), &qr); err != nil || len(qr.Rows) != 1 {
			t.Fatalf("queryResult = (%+v, %v) raw=%s", qr, err, qOut.String())
		}
		if err := queryCmd(liveQueryEnv(commandEnv{Cfg: cfg, Stdout: io.Discard, Stderr: io.Discard}), []string{"DELETE FROM qm_core.tasks"}); err == nil {
			t.Fatalf("expected qm_readonly to refuse write query")
		}
	})

	// 4. Verify frozen legacy files remained byte-identical during all Postgres operations.
	for _, p := range frozenFiles {
		if after := testFileSHA256(t, p); after != frozenBefore[p] {
			t.Fatalf("frozen legacy file %s was modified during postgres mode: before=%s after=%s", p, frozenBefore[p], after)
		}
	}

	// 5. Export post-cutover deltas via `store export-legacy` and verify rollback toggle.
	t.Run("export_legacy_and_rollback", func(t *testing.T) {
		exportDir := filepath.Join(fx.root, "export-legacy")
		var expOut bytes.Buffer
		if err := storeExportLegacyCmd(storeOpsEnv{Stdout: &expOut, Stderr: &bytes.Buffer{}}, []string{
			"--out", exportDir,
			"--data-dir", fx.flags.dataDir,
			"--config-dir", fx.flags.configDir,
			"--backup-dir", fx.flags.backupDir,
			"--socket-dir", fx.flags.socketDir,
			"--database", fx.flags.database,
			"--port", strconv.Itoa(fx.flags.port),
			"--json",
		}); err != nil {
			t.Fatalf("store export-legacy: %v", err)
		}
		if _, err := os.Stat(filepath.Join(exportDir, "tasks.jsonl")); err != nil {
			t.Fatalf("expected exported tasks.jsonl: %v", err)
		}
		exportedTasks, err := os.ReadFile(filepath.Join(exportDir, "tasks.jsonl"))
		if err != nil || !strings.Contains(string(exportedTasks), "Infra Postgres task") {
			t.Fatalf("expected post-cutover task in export-legacy bundle, got %s", string(exportedTasks))
		}

		// Env override QUARTERMASTER_STORE=legacy immediately disables Postgres while config still says postgres.
		t.Setenv(storeBackendEnv, storeBackendLegacy)
		if pg, err := runtimeStoreIsPostgres(); err != nil || pg {
			t.Fatalf("QUARTERMASTER_STORE=legacy override failed: pg=%v err=%v", pg, err)
		}
		if _, err := writeShims(filepath.Join(fx.root, "quartermaster")); err != nil {
			t.Fatalf("writeShims on env rollback: %v", err)
		}
		if _, err := os.Stat(filepath.Join(fx.stateDir, "shims", "bd")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected shims/bd removed on rollback, stat err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(fx.stateDir, "bd-shims", "bd")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected bd-shims/bd removed on rollback, stat err = %v", err)
		}

		// Config rollback to backend = "legacy" + stopping Postgres resumes cleanly on frozen legacy files.
		t.Setenv(storeBackendEnv, "")
		writeBackendConfig(storeBackendLegacy)
		closeRuntimeStores()
		fx.stopPG()

		if rt, ok, err := openRuntimePG(ctx); err != nil || ok || rt != nil {
			t.Fatalf("openRuntimePG after rollback = (%v, %v, %v), want (nil, false, nil)", rt, ok, err)
		}
		// Legacy state reads still see the intact pre-cutover state with Postgres stopped!
		legAuto, err := loadAutonomy()
		if err != nil || legAuto.Level == nil || *legAuto.Level != 5 || len(legAuto.Breakers) != 0 {
			t.Fatalf("legacy loadAutonomy after rollback = (%+v, %v), want pre-cutover state", legAuto, err)
		}
		legFrs, err := readFrictionFromDir(fx.stateDir, time.Time{})
		if err != nil || len(legFrs) != 1 || legFrs[0].Summary != "pre-cutover friction" {
			t.Fatalf("legacy friction after rollback = (%+v, %v), want pre-cutover friction only", legFrs, err)
		}
	})
}

type e2eFakeOpRunner struct {
	doFn func() (string, error)
}

func (r e2eFakeOpRunner) retrySafe() bool                 { return true }
func (r e2eFakeOpRunner) pre(context.Context, Step) error { return nil }
func (r e2eFakeOpRunner) do(context.Context, Step, string) (string, error) {
	return r.doFn()
}
func (r e2eFakeOpRunner) probe(context.Context, Step, string) (bool, bool, string, error) {
	return false, true, "", nil
}
