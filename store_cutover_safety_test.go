package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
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
	cleanupWait := registerDelegationWait("dlg-0123456789ab", now.Add(5*time.Minute))
	cleanupWait()
	if _, ok := readDelegationWait("dlg-0123456789ab", now); ok {
		t.Errorf("readDelegationWait unexpectedly returned a wait when PG was down")
	}
	if _, _, err := inspectRunCreator(stDir, WorkRunRef{
		CanonicalID: "run-g-0123456789ab",
		Kind:        WorkRunKindGoal,
		Store:       WorkRunStoreDelegations,
		NativeID:    "dlg-0123456789ab",
	}); err == nil {
		t.Errorf("inspectRunCreator unexpectedly succeeded when PG was down")
	}
	if isForeignRunSpec(stDir, WorkRunRef{
		CanonicalID: "run-g-0123456789ab",
		Kind:        WorkRunKindGoal,
		Store:       WorkRunStoreDelegations,
		NativeID:    "dlg-0123456789ab",
	}, "leg-1") {
		t.Errorf("isForeignRunSpec unexpectedly returned true when PG was down")
	}
	if _, err := CancelWorkRun(WorkCancelRequest{
		V:              qmpVersion,
		Op:             WorkOpRunCancel,
		IdempotencyKey: "fc-cancel-1",
		TargetKind:     WorkCancelTargetRun,
		TargetID:       "run-g-0123456789ab",
		Reason:         "must fail",
	}, WorkWriteOptions{
		StateDir: stDir,
		Now:      func() time.Time { return now },
		Caller:   WorkCaller{PrincipalID: "test:coord", ActorName: coordinatorExecActor},
	}); err == nil {
		t.Errorf("CancelWorkRun unexpectedly succeeded when PG was down")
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

// TestStorePostgresRound2RegressionSuite verifies the Postgres-mode runtime
// regressions caught during round-2 review against a live PostgreSQL cluster:
//  1. MCP qm_run_cancel ownership (not_run_owner) and operator protection
//     (operator_run_protected) plus cross-bead qm_run_get SCOPE_DENIED
//     journaling for both delegations and jobs.
//  2. Tailnet T3 target manifests and idempotency keys stay in Postgres with
//     zero writes under <state>/keys/t3/.
//  3. registerDelegationWait / readDelegationWait track concurrent deadlines in
//     Postgres without touching <state>/delegations/ or breaking post-rollback
//     legacy ListRuns.
//  4. CancelWorkRun succeeds for Postgres delegations and jobs even when
//     QUARTERMASTER_STATE_DIR has never been materialized on disk.
func TestStorePostgresRound2RegressionSuite(t *testing.T) {
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	fx := newEphemeralStoreFixture(t)
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(opsEnv, fx.flags, false)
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
	if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-round2-reg"); err != nil {
		adminDB.Close()
		t.Fatalf("EnsureIdentity: %v", err)
	}
	adminDB.Close()

	cfgDir := filepath.Join(fx.root, "qm-cfg")
	beadsDir := filepath.Join(fx.root, "legacy-beads")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", fx.stateDir)
	t.Setenv(storeBackendEnv, "")

	writeBackend := func(backend string) Config {
		t.Helper()
		cfgBody := fmt.Sprintf(`repo = %q
beads_dir = %q
operator = "alice"

[store]
backend = %q
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
`, fx.root, beadsDir, backend, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir, fx.flags.backupDir, fx.flags.socketDir, fx.flags.database, fx.flags.port)
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig(%s): %v", backend, err)
		}
		return cfg
	}

	cfg := writeBackend("postgres")
	now := time.Now().UTC().Truncate(time.Second)

	targetTask, err := (Beads{}).Create(BeadCreateOpts{Title: "Target task for PG round-2 tests", Type: "task", Priority: 2})
	if err != nil {
		t.Fatalf("Beads.Create(target): %v", err)
	}
	targetBead := targetTask.ID
	workerTask, err := (Beads{}).Create(BeadCreateOpts{Title: "Worker scope task for PG round-2 tests", Type: "task", Priority: 2})
	if err != nil {
		t.Fatalf("Beads.Create(worker): %v", err)
	}
	workerBead := workerTask.ID

	// 1. MCP qm_run_cancel authorization & cross-bead qm_run_get SCOPE_DENIED.
	t.Run("mcp_run_cancel_auth_and_scope_denied", func(t *testing.T) {
		var deniedLogs []string
		logDenied := func(bead, tool, detail string) {
			deniedLogs = append(deniedLogs, bead+":"+tool+":"+detail)
		}
		deskSrv := mcpNewTestServer(t, mcpProfileDesk, cfg, mcpTestEnvMap(layerEnv, layerDesk), func(sc *mcpServerConfig) {
			sc.StateDir = fx.stateDir
			sc.Now = func() time.Time { return now }
			sc.JournalScopeDenied = logDenied
		})
		coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, cfg, mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
			sc.StateDir = fx.stateDir
			sc.Now = func() time.Time { return now }
			sc.JournalScopeDenied = logDenied
		})
		workerEnv := mcpTestEnvMap("QUARTERMASTER_BEAD", workerBead, "QUARTERMASTER_ROLE", roleInvestigator)
		workerSrv := mcpNewTestServer(t, roleInvestigator, cfg, workerEnv, func(sc *mcpServerConfig) {
			sc.StateDir = fx.stateDir
			sc.Now = func() time.Time { return now }
			sc.JournalScopeDenied = logDenied
		})

		deskDlg, err := CreateDelegation(DelegationRequest{Goal: "Desk owned PG goal", Bead: targetBead, CreatedBy: qmpKindDesk}, now)
		if err != nil {
			t.Fatalf("CreateDelegation(desk): %v", err)
		}
		deskRunID, _ := CanonicalDelegationRunID(deskDlg.ID)

		coordDlg, err := CreateDelegation(DelegationRequest{Goal: "Coord owned PG goal", Bead: targetBead, CreatedBy: coordinatorExecActor}, now)
		if err != nil {
			t.Fatalf("CreateDelegation(coord): %v", err)
		}
		coordRunID, _ := CanonicalDelegationRunID(coordDlg.ID)

		opDlg, err := CreateDelegation(DelegationRequest{Goal: "Operator owned PG goal", Bead: targetBead, CreatedBy: "alice"}, now)
		if err != nil {
			t.Fatalf("CreateDelegation(op): %v", err)
		}
		opRunID, _ := CanonicalDelegationRunID(opDlg.ID)

		opJob, err := submitJob(JobRequest{Verb: JobVerbStatus, Target: targetBead, Why: "op status", Class: -1, By: "alice"}, "pg-op-job-1", now)
		if err != nil {
			t.Fatalf("submitJob(op): %v", err)
		}
		opJobRunID, _ := CanonicalJobRunID(opJob.Job)

		// Desk cannot cancel coordinator-owned or operator-owned runs.
		for _, foreignID := range []string{coordRunID, opRunID, opJobRunID} {
			errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "desk-"+foreignID, mcpProtocolVersion, "qm_run_cancel", map[string]any{
				"v": 1, "run_id": foreignID, "idempotency_key": "pg-desk-deny-" + foreignID[len(foreignID)-6:], "reason": "no",
			})))
			if errEnv.Error.Code != qmpNotAuthorized {
				t.Fatalf("desk canceling %s got %q, want not_authorized", foreignID, errEnv.Error.Code)
			}
			if got := fmt.Sprint(errEnv.Error.Details["reason"]); got != "not_run_owner" {
				t.Fatalf("desk canceling %s reason = %q, want not_run_owner", foreignID, got)
			}
		}

		// Coordinator cannot cancel operator-owned delegation or job.
		for _, opID := range []string{opRunID, opJobRunID} {
			errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "coord-"+opID, mcpProtocolVersion, "qm_run_cancel", map[string]any{
				"v": 1, "run_id": opID, "idempotency_key": "pg-coord-deny-" + opID[len(opID)-6:], "reason": "no",
			})))
			if errEnv.Error.Code != qmpNotAuthorized {
				t.Fatalf("coordinator canceling %s got %q, want not_authorized", opID, errEnv.Error.Code)
			}
			if got := fmt.Sprint(errEnv.Error.Details["reason"]); got != "operator_run_protected" {
				t.Fatalf("coordinator canceling %s reason = %q, want operator_run_protected", opID, got)
			}
		}

		// Verify refused runs remained queued in Postgres.
		if cur, err := GetDelegation(opDlg.ID); err != nil || cur.State != DelegationQueued {
			t.Fatalf("operator delegation mutated after refused cancel: %+v err=%v", cur, err)
		}
		if cur, err := GetDelegation(coordDlg.ID); err != nil || cur.State != DelegationQueued {
			t.Fatalf("coordinator delegation mutated after refused cancel: %+v err=%v", cur, err)
		}

		// Desk CAN cancel its own queued PG delegation.
		cancelRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "desk-own-ok", mcpProtocolVersion, "qm_run_cancel", map[string]any{
			"v": 1, "run_id": deskRunID, "idempotency_key": "pg-desk-own-cancel", "reason": "superseded",
		})))
		var adm WorkAdmissionEnvelope
		if err := json.Unmarshal(cancelRes.StructuredContent, &adm); err != nil {
			t.Fatalf("unmarshal cancel admission: %v", err)
		}
		if adm.Admission.Status != WorkAdmissionStatusCanceled {
			t.Fatalf("desk cancel own run status = %q, want canceled", adm.Admission.Status)
		}

		// Cross-bead worker qm_run_get on PG delegation and PG job returns not_found and journals SCOPE_DENIED.
		beforeDenied := len(deniedLogs)
		for _, foreignID := range []string{opRunID, opJobRunID} {
			errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, workerSrv, mcpTestCallReq(t, "w-"+foreignID, mcpProtocolVersion, "qm_run_get", map[string]any{
				"v": 1, "run_id": foreignID,
			})))
			if errEnv.Error.Code != qmpNotFound {
				t.Fatalf("worker foreign qm_run_get(%s) code = %q, want not_found", foreignID, errEnv.Error.Code)
			}
		}
		if len(deniedLogs) != beforeDenied+2 {
			t.Fatalf("expected 2 SCOPE_DENIED logs for cross-bead PG delegation + job, got %v", deniedLogs[beforeDenied:])
		}
		for _, entry := range deniedLogs[beforeDenied:] {
			if !strings.Contains(entry, workerBead+":qm_run_get:") {
				t.Fatalf("unexpected SCOPE_DENIED log entry %q", entry)
			}
		}
	})

	// 2. Tailnet T3 frozen target manifests & idempotency keys live in Postgres only.
	t.Run("tap_t3_manifests_and_keys_in_postgres", func(t *testing.T) {
		lineage, err := WorkInstallationLineage(fx.stateDir)
		if err != nil {
			t.Fatalf("WorkInstallationLineage: %v", err)
		}
		runID := "run-a-0123456789abcdef0123456789abcdef"
		manifest := tapV1T3TargetManifest{
			V:          qmpVersion,
			Lineage:    lineage,
			RunID:      runID,
			Verb:       JobVerbMerge,
			EffectKind: "github.pr.merge",
			Target:     "github:owner/repo#42",
		}
		if err := writeTapV1T3TargetManifest(fx.stateDir, manifest); err != nil {
			t.Fatalf("writeTapV1T3TargetManifest: %v", err)
		}
		exists, err := tapV1T3TargetExists(fx.stateDir, runID)
		if err != nil || !exists {
			t.Fatalf("tapV1T3TargetExists = (%v, %v), want (true, nil)", exists, err)
		}
		gotM, err := readTapV1T3TargetManifest(fx.stateDir, lineage, runID)
		if err != nil || gotM == nil || gotM.Target != manifest.Target {
			t.Fatalf("readTapV1T3TargetManifest = (%+v, %v), want target %q", gotM, err, manifest.Target)
		}

		keyHash := sha256Hex([]byte("t3-key-1"))
		krec := tapV1T3KeyRecord{
			V:             qmpVersion,
			Lineage:       lineage,
			PrincipalID:   "t3:phone-1",
			Family:        WorkOpRunCancel,
			Key:           "k-t3-1",
			RequestDigest: sha256Hex([]byte("payload")),
			AcceptedAt:    now,
		}
		if err := writeTapV1T3KeyRecord(fx.stateDir, keyHash, krec); err != nil {
			t.Fatalf("writeTapV1T3KeyRecord: %v", err)
		}
		gotK, err := readTapV1T3KeyRecord(fx.stateDir, keyHash, lineage, "t3:phone-1", WorkOpRunCancel, "k-t3-1")
		if err != nil || gotK == nil || gotK.RequestDigest != krec.RequestDigest {
			t.Fatalf("readTapV1T3KeyRecord = (%+v, %v), want digest %q", gotK, err, krec.RequestDigest)
		}
		if _, err := os.Stat(filepath.Join(fx.stateDir, "keys", "t3")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected <state>/keys/t3 to remain absent under Postgres, got err=%v", err)
		}
	})

	// 3. registerDelegationWait / readDelegationWait stay in Postgres and never break rollback ListRuns.
	t.Run("delegation_waits_in_postgres_rollback_clean", func(t *testing.T) {
		dlg, err := CreateDelegation(DelegationRequest{Goal: "Wait sidecar test", Bead: targetBead, CreatedBy: qmpKindDesk}, now)
		if err != nil {
			t.Fatalf("CreateDelegation: %v", err)
		}
		sooner := now.Add(2 * time.Minute)
		later := now.Add(5 * time.Minute)
		expired := now.Add(-1 * time.Minute)

		cleanExpired := registerDelegationWait(dlg.ID, expired)
		defer cleanExpired()
		cleanLater := registerDelegationWait(dlg.ID, later)
		cleanSooner := registerDelegationWait(dlg.ID, sooner)

		if _, err := os.Stat(filepath.Join(fx.stateDir, "delegations", dlg.ID)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("registerDelegationWait created legacy dir under Postgres: err=%v", err)
		}
		st, ok := readDelegationWait(dlg.ID, now)
		if !ok || !st.Deadline.Equal(sooner) {
			t.Fatalf("readDelegationWait = (%+v, %v), want sooner %v", st, ok, sooner)
		}
		cleanSooner()
		st, ok = readDelegationWait(dlg.ID, now)
		if !ok || !st.Deadline.Equal(later) {
			t.Fatalf("after removing sooner wait: readDelegationWait = (%+v, %v), want later %v", st, ok, later)
		}
		cleanLater()
		if st, ok := readDelegationWait(dlg.ID, now); ok {
			t.Fatalf("expected no active waits after cleanup, got %+v", st)
		}

		// Flip temporarily to legacy and prove ListRuns sees zero missing_spec corrupt records.
		writeBackend("legacy")
		t.Cleanup(func() { writeBackend("postgres") })
		listEnv, err := ListRuns(WorkRunListFilter{}, WorkRunOptions{StateDir: fx.stateDir, Now: now})
		if err != nil {
			t.Fatalf("legacy ListRuns after Postgres waits: %v", err)
		}
		if listEnv.AsOf.Uncertainty != nil {
			t.Fatalf("legacy ListRuns reported corrupt diagnostics after Postgres waits: quality=%q uncertainty=%+v", listEnv.AsOf.Quality, listEnv.AsOf.Uncertainty)
		}
		writeBackend("postgres")
	})

	// 4. CancelWorkRun succeeds under Postgres even when stateRoot does not exist on disk.
	t.Run("cancel_work_run_unmaterialized_state_dir", func(t *testing.T) {
		dlg, err := CreateDelegation(DelegationRequest{Goal: "Unmaterialized cancel goal", Bead: targetBead, CreatedBy: coordinatorExecActor}, now)
		if err != nil {
			t.Fatalf("CreateDelegation: %v", err)
		}
		dlgRunID, _ := CanonicalDelegationRunID(dlg.ID)

		jv, err := submitJob(JobRequest{Verb: JobVerbStatus, Target: targetBead, Why: "unmat status", Class: -1, By: coordinatorExecActor}, "unmat-job-1", now)
		if err != nil {
			t.Fatalf("submitJob: %v", err)
		}
		jobRunID, _ := CanonicalJobRunID(jv.Job)

		unmatState := filepath.Join(fx.root, "never-materialized-state")
		t.Setenv("QUARTERMASTER_STATE_DIR", unmatState)
		if _, err := os.Stat(unmatState); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("precondition failed: %s exists (%v)", unmatState, err)
		}

		wopts := WorkWriteOptions{
			StateDir: unmatState,
			Now:      func() time.Time { return now },
			Caller:   WorkCaller{PrincipalID: "test:coord", ActorName: coordinatorExecActor},
		}
		// Absent run returns not_found without creating unmatState.
		if _, err := CancelWorkRun(WorkCancelRequest{
			V:              qmpVersion,
			Op:             WorkOpRunCancel,
			IdempotencyKey: "unmat-cancel-missing",
			TargetKind:     WorkCancelTargetRun,
			TargetID:       "run-g-000000000000",
			Reason:         "absent",
		}, wopts); err == nil {
			t.Fatalf("expected not_found canceling absent run")
		} else if qe, ok := asQMPError(err); !ok || qe.Code != qmpNotFound {
			t.Fatalf("expected qmpNotFound canceling absent run, got %v", err)
		}
		if _, err := os.Stat(unmatState); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("absent CancelWorkRun materialized %s on disk: err=%v", unmatState, err)
		}

		// Queued Postgres delegation and job both cancel cleanly when unmatState does not exist on disk.
		for i, runID := range []string{dlgRunID, jobRunID} {
			adm, err := CancelWorkRun(WorkCancelRequest{
				V:              qmpVersion,
				Op:             WorkOpRunCancel,
				IdempotencyKey: fmt.Sprintf("unmat-cancel-%d", i),
				TargetKind:     WorkCancelTargetRun,
				TargetID:       runID,
				Reason:         "cancel without local state dir",
			}, wopts)
			if err != nil {
				t.Fatalf("CancelWorkRun(%s) against unmaterialized stateDir: %v", runID, err)
			}
			if adm.Admission.Status != WorkAdmissionStatusCanceled {
				t.Fatalf("CancelWorkRun(%s) status = %q, want canceled", runID, adm.Admission.Status)
			}
		}
		for _, sub := range []string{"delegations", "jobs", "keys"} {
			if _, err := os.Stat(filepath.Join(unmatState, sub)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("CancelWorkRun created legacy %s dir under Postgres: err=%v", sub, err)
			}
		}
	})
}
