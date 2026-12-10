package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func testTreeSHA256(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		out[rel] = testFileSHA256(t, p)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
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
			if _, err := os.Stat(filepath.Join(stDir, "bd-shims", "bd")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("bd-shims/bd must not exist in legacy mode: %v", err)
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

// TestStorePostgresFailClosedNeverTouchesFrozenLegacyTree proves that when
// [store] backend = "postgres" is configured and the Postgres runtime cannot be
// opened, every state-mutating and cleanup path fails closed and leaves the
// entire frozen legacy state-dir and .beads tree byte-for-byte identical (no
// writes, deletes, or new files).
func TestStorePostgresFailClosedNeverTouchesFrozenLegacyTree(t *testing.T) {
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	root, err := os.MkdirTemp("/tmp", "qm-fc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	cfgDir := filepath.Join(root, "cfg")
	stDir := filepath.Join(root, "state")
	beadsDir := filepath.Join(root, "beads")
	unreachPG := filepath.Join(root, "pg-down")
	unreachSock := filepath.Join(root, "sock-down")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", stDir)
	t.Setenv(storeBackendEnv, "")

	seedFiles := map[string]string{
		filepath.Join(beadsDir, "metadata.json"):                                  `{"backend":"dolt","dolt_mode":"embedded"}` + "\n",
		filepath.Join(stDir, "autonomy.json"):                                     `{"level":5}` + "\n",
		filepath.Join(stDir, "autonomy-off"):                                      "2026-12-01T00:00:00Z\n",
		filepath.Join(stDir, "state.json"):                                        `{"threads":{},"prs":{}}` + "\n",
		filepath.Join(stDir, "ticker-heartbeat.json"):                             `{"last_tick":"2026-12-01T00:00:00Z"}` + "\n",
		filepath.Join(stDir, "verify-state.json"):                                 `{"verified":{}}` + "\n",
		filepath.Join(stDir, "events", "log.jsonl"):                               `{"seq":1,"kind":"run.created"}` + "\n",
		filepath.Join(stDir, "friction.jsonl"):                                    `{"category":"ci","summary":"frozen"}` + "\n",
		filepath.Join(stDir, "journal.jsonl"):                                     `{"kind":"check","text":"frozen"}` + "\n",
		filepath.Join(stDir, "desk", "escalations.json"):                          `{"version":1,"seen":{},"routed":{}}` + "\n",
		filepath.Join(stDir, "desk", "cursor.json"):                               `{"version":1,"last":100}` + "\n",
		filepath.Join(stDir, "outbox", "local", "leg-1.autonomy"):                 "frozen notice\n",
		filepath.Join(stDir, "outbox", "local", "leg-1.md"):                       "frozen brief\n",
		filepath.Join(stDir, "outbox-ledger.json"):                                `{"version":1,"channels":{}}` + "\n",
		filepath.Join(stDir, "source-health.json"):                                `{"version":1,"sources":{"watch":{"source":"watch","state":"degraded"}}}` + "\n",
		filepath.Join(stDir, "snooze.json"):                                       `{"version":1,"beads":{}}` + "\n",
		filepath.Join(stDir, "schedules.json"):                                    `{"version":1,"schedules":{}}` + "\n",
		filepath.Join(stDir, "notify", "status.json"):                             `{"version":1,"sinks":{},"episodes":{}}` + "\n",
		filepath.Join(stDir, "desktop", "notifications.json"):                     `{"version":1,"items":{}}` + "\n",
		filepath.Join(stDir, "inbox-runner.json"):                                 `{"version":1,"attempts":{}}` + "\n",
		filepath.Join(stDir, "digest-state.json"):                                 `{"beads":{},"prs":{}}` + "\n",
		filepath.Join(stDir, "watches", "watches.json"):                           `{"version":1,"watches":[]}` + "\n",
		filepath.Join(stDir, "coordinator", "exec", "decisions", "12345678.json"): `{"hash":"12345678","raised":1,"answer":{"choice":1,"by":"alice","at":"2020-01-01T00:00:00Z","expires":"2020-01-01T01:00:00Z"}}` + "\n",
		filepath.Join(stDir, "keys", "work", "deadbeef.json"):                     `{"v":1}` + "\n",
		filepath.Join(stDir, "keys", "t3", "deadbeef.json"):                       `{"v":1}` + "\n",
		filepath.Join(stDir, "keys", "t3", "targets", "run-v-000000000000.json"):  `{"v":1}` + "\n",
		filepath.Join(stDir, "distill", "proposals.json"):                         `{"version":1,"proposals":[]}` + "\n",
		filepath.Join(stDir, "review-loops", "leg-1.json"):                        `{"version":1,"bead":"leg-1"}` + "\n",
	}
	for p, body := range seedFiles {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	beforeState := testTreeSHA256(t, stDir)
	beforeBeads := testTreeSHA256(t, beadsDir)

	cfgBody := fmt.Sprintf(`repo = %q
beads_dir = %q

[store]
backend = "postgres"
data_dir = %q
socket_dir = %q
database = "quartermaster"
port = 55499
`, root, beadsDir, unreachPG, unreachSock)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if _, ok, err := openRuntimePG(context.Background()); err == nil || !ok {
		t.Fatalf("expected openRuntimePG to fail closed with unreachable PG, got ok=%v err=%v", ok, err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	lvl := 7
	// Every write/delete/cleanup path must fail closed and leave legacy files untouched.
	if err := saveCoreState(TickerState{LastTick: now}); err == nil {
		t.Errorf("saveCoreState unexpectedly succeeded with PG down")
	}
	if err := saveTickerHeartbeat(now, nil); err == nil {
		t.Errorf("saveTickerHeartbeat unexpectedly succeeded with PG down")
	}
	if err := saveVerifyState(TickerState{Verified: map[string]VerifyMark{"leg-1": {Updated: now}}}); err == nil {
		t.Errorf("saveVerifyState unexpectedly succeeded with PG down")
	}
	if err := saveAutonomy(autonomyState{Level: &lvl}); err == nil {
		t.Errorf("saveAutonomy unexpectedly succeeded with PG down")
	}
	if err := setAutonomyStopped(false, now); err == nil {
		t.Errorf("setAutonomyStopped unexpectedly succeeded with PG down")
	}
	if !autonomyStopped() {
		t.Errorf("autonomyStopped() must fail closed (true) when PG is down")
	}
	clearAutonomyNotice(localHost, "leg-1")
	if _, err := eventLogAppend(qmpEvent{Kind: qmpEventRunCreated, Audience: []string{"desk"}, Text: "x"}); err == nil {
		t.Errorf("eventLogAppend unexpectedly succeeded with PG down")
	}
	if err := appendJournal(journalRecord{At: now, Kind: journalCheck, Bead: "leg-1", Text: "x"}); err == nil {
		t.Errorf("appendJournal unexpectedly succeeded with PG down")
	}
	if _, _, err := recordFrictionInDir(stDir, FrictionInput{Category: "ci", Summary: "x", Source: "cli", At: now}); err == nil {
		t.Errorf("recordFrictionInDir unexpectedly succeeded with PG down")
	}
	if err := writeEvent(Event{Bead: "leg-1", Kind: EventReady, Summary: "x", At: now}); err == nil {
		t.Errorf("writeEvent unexpectedly succeeded with PG down")
	}
	if _, err := writeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Bead: "leg-1", Question: "Q?", At: now}); err == nil {
		t.Errorf("writeDeskEvent unexpectedly succeeded with PG down")
	}
	if _, err := retireDeskDecisions(); err == nil {
		t.Errorf("retireDeskDecisions unexpectedly succeeded with PG down")
	}
	if err := clearSourceHealth(SourceWatch); err == nil {
		t.Errorf("clearSourceHealth unexpectedly succeeded with PG down")
	}
	if err := reconcileNotifyWith(context.Background(), cfg, notifyEnv{}, nil, nil, now, nil); err == nil {
		t.Errorf("reconcileNotifyWith unexpectedly succeeded with PG down")
	}
	if err := saveNotifyStatus(notifyStatusFile{Version: notifyStatusVersion}); err == nil {
		t.Errorf("saveNotifyStatus unexpectedly succeeded with PG down")
	}
	if err := saveDesktop(desktopJournal{Version: 1}); err == nil {
		t.Errorf("saveDesktop unexpectedly succeeded with PG down")
	}
	if err := saveInboxRunnerState(InboxRunnerState{Version: 1}); err == nil {
		t.Errorf("saveInboxRunnerState unexpectedly succeeded with PG down")
	}
	if err := saveDigestState(digestState{At: now}); err == nil {
		t.Errorf("saveDigestState unexpectedly succeeded with PG down")
	}
	pruneLayer2DecisionsLocked(now)
	if err := saveLayer2Decision(layer2Decision{Hash: "12345678", RaisedAt: now, LastRaisedAt: now, Raised: 2}); err == nil {
		t.Errorf("saveLayer2Decision unexpectedly succeeded with PG down")
	}
	if err := clearQueuedOutbox("leg-1"); err == nil {
		t.Errorf("clearQueuedOutbox unexpectedly succeeded with PG down")
	}
	moveQueuedBrief("leg-1", "leg-2")
	if err := queueBriefOn(localHost, "leg-1", "new brief"); err == nil {
		t.Errorf("queueBriefOn unexpectedly succeeded with PG down")
	}
	deleteWorkKeyRecord(stDir, "deadbeef")
	if err := writeWorkKeyRecord(stDir, "deadbeef", workKeyRecord{V: qmpVersion, State: workKeyStateDone}); err == nil {
		t.Errorf("writeWorkKeyRecord unexpectedly succeeded with PG down")
	}
	if err := writeTapV1T3KeyRecord(stDir, "deadbeef", tapV1T3KeyRecord{V: qmpVersion, RequestDigest: "abc", AcceptedAt: now}); err == nil {
		t.Errorf("writeTapV1T3KeyRecord unexpectedly succeeded with PG down")
	}
	if err := writeTapV1T3TargetManifest(stDir, tapV1T3TargetManifest{V: qmpVersion, RunID: "run-v-000000000000", Verb: JobVerbMerge, EffectKind: "github.pr.merge", Target: "github:o/r#1"}); err == nil {
		t.Errorf("writeTapV1T3TargetManifest unexpectedly succeeded with PG down")
	}
	if err := saveReviewLoop(ReviewLoopState{Version: reviewLoopSchemaVersion, Bead: "leg-1", UpdatedAt: now}); err == nil {
		t.Errorf("saveReviewLoop unexpectedly succeeded with PG down")
	}
	if err := saveDistillStore(DistillStore{Version: distillSchemaVersion}); err == nil {
		t.Errorf("saveDistillStore unexpectedly succeeded with PG down")
	}
	if err := withWatchStoreLock(func(*watchStore) (bool, error) { return true, nil }); err == nil {
		t.Errorf("withWatchStoreLock unexpectedly succeeded with PG down")
	}
	if err := withScheduleLock(func(*ScheduleState) (bool, error) { return true, nil }); err == nil {
		t.Errorf("withScheduleLock unexpectedly succeeded with PG down")
	}
	if err := mutateSnoozeState(now, func(*SnoozeState) error { return nil }); err == nil {
		t.Errorf("mutateSnoozeState unexpectedly succeeded with PG down")
	}
	if err := (Beads{}).Note("leg-1", "must fail"); err == nil {
		t.Errorf("Beads.Note unexpectedly succeeded with PG down")
	}
	if err := (Beads{}).SetStatus("leg-1", StatusInProgress); err == nil {
		t.Errorf("Beads.SetStatus unexpectedly succeeded with PG down")
	}
	if _, err := (Beads{}).Create(BeadCreateOpts{Title: "must fail"}); err == nil {
		t.Errorf("Beads.Create unexpectedly succeeded with PG down")
	}

	// Entire frozen state-dir and .beads trees must be 100% byte-for-byte identical.
	afterState := testTreeSHA256(t, stDir)
	afterBeads := testTreeSHA256(t, beadsDir)
	if !maps.Equal(beforeState, afterState) {
		t.Fatalf("frozen legacy state-dir mutated when PG was unreachable:\nbefore=%v\nafter=%v", beforeState, afterState)
	}
	if !maps.Equal(beforeBeads, afterBeads) {
		t.Fatalf("frozen legacy .beads dir mutated when PG was unreachable:\nbefore=%v\nafter=%v", beforeBeads, afterBeads)
	}
}

// TestStorePostgresBDShimsNeverReachLegacyBD proves that under Postgres (both
// with and without the executor daemon, and across worker, coordinator,
// rpcworker, coordinator-exec, and inbox-runner environments), running `bd`
// invokes `quartermaster bd-compat` via the bd shim, never sees BEADS_DIR,
// never executes the real legacy `bd` binary, and leaves `gh` unshimmed when
// the executor daemon is not running.
func TestStorePostgresBDShimsNeverReachLegacyBD(t *testing.T) {
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	root := t.TempDir()
	homeDir := filepath.Join(root, "home")
	cfgDir := filepath.Join(root, "cfg")
	stDir := filepath.Join(root, "state")
	trapBin := filepath.Join(root, "trap-bin")
	beadsDir := filepath.Join(root, "frozen-beads")
	for _, d := range []string{filepath.Join(homeDir, ".local", "bin"), cfgDir, stDir, trapBin, beadsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	trapSentinel := filepath.Join(root, "legacy-bd-was-executed")
	qmLog := filepath.Join(root, "qm-bd-compat.log")
	ghLog := filepath.Join(root, "real-gh.log")

	// Trap legacy bd binary: fails loudly and leaves sentinel if ever invoked.
	if err := os.WriteFile(filepath.Join(trapBin, "bd"), []byte(fmt.Sprintf("#!/bin/sh\necho TRAP > %s\nexit 99\n", shellQuote(trapSentinel))), 0o755); err != nil {
		t.Fatal(err)
	}
	// Real gh binary: confirms non-executor workers/coordinators are NOT broken by shims/gh.
	if err := os.WriteFile(filepath.Join(trapBin, "gh"), []byte(fmt.Sprintf("#!/bin/sh\nprintf 'real-gh %%s\\n' \"$*\" >> %s\n", shellQuote(ghLog))), 0o755); err != nil {
		t.Fatal(err)
	}
	// Mock quartermaster binary at ~/.local/bin/quartermaster (selected by shimBinary()).
	mockQM := filepath.Join(homeDir, ".local", "bin", toolName)
	if err := os.WriteFile(mockQM, []byte(fmt.Sprintf("#!/bin/sh\nprintf 'BEADS_DIR=%%s ARGS=%%s\\n' \"${BEADS_DIR:-}\" \"$*\" >> %s\n", shellQuote(qmLog))), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", homeDir)
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", stDir)
	t.Setenv(storeBackendEnv, "")
	t.Setenv("BEADS_DIR", beadsDir)
	t.Setenv("PATH", trapBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfgBody := fmt.Sprintf("repo = %q\nbeads_dir = %q\n\n[store]\nbackend = \"postgres\"\n", root, beadsDir)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	bdDir := bdShimDir()

	// 1. Shell pane exports: coordinator/desk (agentEnv) and worker without executor (agentEnv + execEnv).
	paneCmd := cfg.agentEnv("pi")
	if ex := execEnv("leg-1"); ex != "" && !strings.Contains(paneCmd, ex) {
		paneCmd += ex
	}
	if strings.Contains(paneCmd, "QUARTERMASTER_EXEC_SOCKET") {
		t.Fatalf("unexpected executor socket without running executor: %q", paneCmd)
	}
	if _, err := os.Stat(filepath.Join(bdDir, "gh")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bd-shims must not contain gh: %v", err)
	}
	paneScript := filepath.Join(root, "pane-check.sh")
	if err := os.WriteFile(paneScript, []byte("#!/bin/sh\nset -e\n"+paneCmd+"\nbd show leg-1\ngh pr status\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", paneScript).CombinedOutput()
	if err != nil {
		t.Fatalf("pane shell failed: %v\n%s", err, string(out))
	}

	// 2. Process env slices: rpcWorkerEnv (no executor), coordinatorExecEnv, inboxRunnerProcessEnv.
	runBDInEnv := func(name string, env []string, arg string) {
		t.Helper()
		var pathVal string
		for _, kv := range env {
			if strings.HasPrefix(kv, "BEADS_DIR=") {
				t.Fatalf("%s leaked BEADS_DIR under postgres: %s", name, kv)
			}
			if v, ok := strings.CutPrefix(kv, "PATH="); ok {
				pathVal = v
			}
		}
		var resolvedBD string
		for _, dir := range filepath.SplitList(pathVal) {
			cand := filepath.Join(dir, "bd")
			if fi, serr := os.Stat(cand); serr == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
				resolvedBD = cand
				break
			}
		}
		if resolvedBD == "" {
			t.Fatalf("%s: bd not found on PATH=%q", name, pathVal)
		}
		cmd := exec.Command(resolvedBD, "show", arg)
		cmd.Env = env
		if bout, berr := cmd.CombinedOutput(); berr != nil {
			t.Fatalf("%s bd invocation (%s) failed: %v\n%s", name, resolvedBD, berr, string(bout))
		}
	}
	for _, tc := range []struct {
		name string
		env  []string
		arg  string
	}{
		{"rpcWorkerEnv", rpcWorkerEnv(cfg, "leg-1"), "rpc-check"},
		{"coordinatorExecEnv", coordinatorExecEnv(cfg), "coord-check"},
		{"inboxRunnerProcessEnv", inboxRunnerProcessEnv(cfg, "pi", os.Environ()), "inbox-check"},
	} {
		runBDInEnv(tc.name, tc.env, tc.arg)
	}

	// 3. Executor-enabled shims dir also routes bd -> bd-compat without hitting trap bd.
	fullShims, err := writeShims(mockQM)
	if err != nil {
		t.Fatalf("writeShims: %v", err)
	}
	runBDInEnv("shims/bd", prependPathEnv([]string{"PATH=" + trapBin + string(os.PathListSeparator) + "/bin:/usr/bin"}, fullShims), "exec-check")

	// Verify trap legacy bd was NEVER executed.
	if _, err := os.Stat(trapSentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy bd binary was executed under postgres mode!")
	}
	// Verify every invocation reached mock quartermaster bd-compat with empty BEADS_DIR.
	logBytes, err := os.ReadFile(qmLog)
	if err != nil {
		t.Fatalf("read mock qm log: %v", err)
	}
	logStr := string(logBytes)
	for _, want := range []string{
		"BEADS_DIR= ARGS=bd-compat show leg-1",
		"BEADS_DIR= ARGS=bd-compat show rpc-check",
		"BEADS_DIR= ARGS=bd-compat show coord-check",
		"BEADS_DIR= ARGS=bd-compat show inbox-check",
		"BEADS_DIR= ARGS=bd-compat show exec-check",
	} {
		if !strings.Contains(logStr, want) {
			t.Fatalf("mock qm log missing %q:\n%s", want, logStr)
		}
	}
	// Verify real gh ran unblocked when executor is absent.
	if ghBytes, err := os.ReadFile(ghLog); err != nil || !strings.Contains(string(ghBytes), "real-gh pr status") {
		t.Fatalf("expected real gh to run without executor, got %q err=%v", string(ghBytes), err)
	}
}
