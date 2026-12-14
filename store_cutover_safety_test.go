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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/importer"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitconsumer"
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

// TestStoreLegacyDefaultZeroPostgresTouch proves that with [store] omitted
// (isolated test configs), Quartermaster opens zero PostgreSQL connections,
// creates zero Postgres files or directories, and writes zero Postgres state,
// while explicit retired backend names ("legacy", "dolt", "mysql", "beads")
// fail closed without touching PostgreSQL.
func TestStoreLegacyDefaultZeroPostgresTouch(t *testing.T) {
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	t.Run("omitted_store_inert", func(t *testing.T) {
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
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgText), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.isPostgresStore(os.Getenv) {
			t.Fatalf("omitted [store] unexpectedly enabled postgres")
		}
		if rt, ok, err := openRuntimePG(context.Background()); err != nil || ok || rt != nil {
			t.Fatalf("openRuntimePG with omitted [store] = (%v, %v, %v), want (nil, false, nil)", rt, ok, err)
		}

		// Exercise state/autonomy/events/journal/inbox/friction/shims without [store].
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
		if _, err := eventLogAppend(qmpEvent{Kind: qmpEventRunCreated, Audience: []string{"desk"}, Text: "local event"}); err != nil {
			t.Fatalf("eventLogAppend: %v", err)
		}
		if err := appendJournal(journalRecord{At: now, Kind: journalCheck, Bead: "t-1", Class: 2, Pass: true, Text: "local check"}); err != nil {
			t.Fatalf("appendJournal: %v", err)
		}
		if err := writeEvent(Event{Bead: "t-1", Kind: EventReady, Summary: "local inbox", At: now}); err != nil {
			t.Fatalf("writeEvent: %v", err)
		}
		if _, _, err := recordFrictionInDir(stDir, FrictionInput{Category: "tooling", Summary: "local friction", Source: "cli", At: now}); err != nil {
			t.Fatalf("recordFrictionInDir: %v", err)
		}
		if _, err := writeShims(filepath.Join(root, "quartermaster")); err != nil {
			t.Fatalf("writeShims: %v", err)
		}
		if _, err := os.Stat(filepath.Join(stDir, "shims", "bd")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("shims/bd must not exist when [store] omitted: %v", err)
		}
		if _, err := os.Stat(filepath.Join(stDir, "bd-shims", "bd")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("bd-shims/bd must not exist when [store] omitted: %v", err)
		}

		// Zero Postgres pools cached and zero Postgres directories/files created.
		pgRuntimeMu.Lock()
		cachedPools := len(pgRuntimeCache)
		pgRuntimeMu.Unlock()
		if cachedPools != 0 {
			t.Fatalf("pgRuntimeCache has %d entries when [store] omitted, want 0", cachedPools)
		}
		for _, p := range []string{pgDataDir, pgSockDir} {
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Postgres path %s must not be created: %v", p, err)
			}
		}
	})

	for _, retired := range []string{"legacy", "dolt", "mysql", "beads"} {
		t.Run("retired_"+retired+"_fails_closed", func(t *testing.T) {
			closeRuntimeStores()
			root, err := os.MkdirTemp("/tmp", "qm-ret-*")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			cfgDir := filepath.Join(root, "cfg")
			if err := os.MkdirAll(cfgDir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
			t.Setenv(storeBackendEnv, "")
			cfgText := fmt.Sprintf("repo = \"/tmp/app\"\n\n[store]\nbackend = %q\n", retired)
			if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgText), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadConfig(); !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "retired") {
				t.Fatalf("loadConfig(%s) err = %v, want retired ErrInvalidInput", retired, err)
			}
			if _, _, err := openRuntimePG(context.Background()); !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "retired") {
				t.Fatalf("openRuntimePG(%s) err = %v, want retired ErrInvalidInput", retired, err)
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
		var cfgBody string
		if backend == "" {
			cfgBody = fmt.Sprintf("repo = %q\nbeads_dir = %q\noperator = \"alice\"\n", fx.root, beadsDir)
		} else {
			cfgBody = fmt.Sprintf(`repo = %q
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
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		closeRuntimeStores()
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

		// With [store] omitted, prove filesystem ListRuns sees zero missing_spec corrupt records.
		writeBackend("")
		t.Cleanup(func() { writeBackend("postgres") })
		listEnv, err := ListRuns(WorkRunListFilter{}, WorkRunOptions{StateDir: fx.stateDir, Now: now})
		if err != nil {
			t.Fatalf("filesystem ListRuns after Postgres waits: %v", err)
		}
		if listEnv.AsOf.Uncertainty != nil {
			t.Fatalf("filesystem ListRuns reported corrupt diagnostics after Postgres waits: quality=%q uncertainty=%+v", listEnv.AsOf.Quality, listEnv.AsOf.Uncertainty)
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

type staticImportBeadsReader struct {
	beadsDir string
	data     importer.BeadsData
}

func (r *staticImportBeadsReader) Read(context.Context) (importer.BeadsData, error) {
	return r.data, nil
}

func (r *staticImportBeadsReader) Fingerprint(context.Context) (importer.BeadsFingerprint, error) {
	return importer.CaptureBeadsDirFingerprint(r.beadsDir, "dolthead-t3-regression", "")
}

// TestStorePostgresImportedLegacyT3TargetManifestEnforced verifies that legacy
// <state>/keys/t3 and <state>/keys/t3/targets records are imported into
// qm_core.idempotency_keys (families "t3" and "t3-target") with parity
// verification, that pre-cutover frozen target manifests and idempotency keys
// are enforced by the T3 HTTP handler under the Postgres backend, and that the
// frozen legacy state tree remains byte-identical throughout import and
// post-cutover Postgres operations.
func TestStorePostgresImportedLegacyT3TargetManifestEnforced(t *testing.T) {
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
	defer adminDB.Close()
	if _, err := adminDB.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	cfgDir := filepath.Join(fx.root, "qm-cfg")
	beadsDir := filepath.Join(fx.root, "legacy-beads")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fx.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", fx.stateDir)
	t.Setenv(storeBackendEnv, "")

	writeBackend := func(backend string) {
		t.Helper()
		var cfgBody string
		if backend == "" {
			cfgBody = fmt.Sprintf("repo = %q\nbeads_dir = %q\noperator = \"alice\"\n", fx.root, beadsDir)
		} else {
			cfgBody = fmt.Sprintf(`repo = %q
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
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		closeRuntimeStores()
	}

	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	lineage := testT3Lineage1
	altPlanDigest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tapCfg := TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunAllowedVerbs:  []string{JobVerbMerge, JobVerbDispatch},
		V1RemoteRunPolicies: []TapRemoteRunPolicy{{
			Device:            testV1PeerDevice,
			AllowGoal:         true,
			AllowedVerbs:      []string{JobVerbMerge, JobVerbDispatch},
			AllowCancel:       true,
			CancelTargetKinds: []string{"run", "effect_slot", "pending_submission", "message_delivery"},
		}},
	}
	custody := waitauthority.CustodyConfig{
		RemoteDevices: map[string]waitauthority.RemoteDeviceConfig{
			testV1PeerDevice: {
				DeviceID:                  testV1PeerDevice,
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: true,
				AllowedScopes:             []waitauthority.CapabilityScope{waitauthority.ScopeHumanChoice},
			},
		},
	}

	newT3Server := func(eng *waitauthority.Engine, clk *waitauthority.FixedClock) *tapServer {
		t.Helper()
		s := newTestV1Server(t, tapCfg.Devices, nil)
		s.setTapConfig(tapCfg)
		s.v1StateDir = fx.stateDir
		s.now = func() time.Time { tm, _ := clk.Now(); return tm }
		s.v1Authority = eng
		s.v1FenceTerm = 1
		return s
	}

	// Phase 1 (pre-cutover filesystem state): admit queued MERGE and DISPATCH targets
	// and a receipt-backed DISPATCH execution so legacy keys/t3/targets/<run_id>.json
	// and keys/t3/<keyHash>.json exist on disk before cutover.
	writeBackend("")

	const authInstID = "inst-auth-1"
	meta := waitauthority.InstallationMeta{
		InstallationID:   authInstID,
		HistoryLineage:   lineage,
		Epoch:            1,
		Mode:             waitauthority.AuthorityGrade(WorkAuthorityV2),
		MinVersion:       1,
		FenceTerm:        1,
		CommitPos:        1,
		Barrier:          waitauthority.BarrierActive,
		ContinuityProved: true,
	}
	initSnap := waitauthority.NewStateSnapshot(meta)
	initSnap.Beads["work-0142"] = &waitauthority.BeadRecord{
		BeadID: "work-0142", Kind: waitauthority.BeadKindTask, Incarnation: 1, Status: waitauthority.BeadStatusOpen,
	}
	initSnap.Beads["work-9999"] = &waitauthority.BeadRecord{
		BeadID: "work-9999", Kind: waitauthority.BeadKindTask, Incarnation: 1, Status: waitauthority.BeadStatusInProgress,
	}
	legStore := waitauthority.NewMemoryStore(initSnap)
	legWit, err := waitauthority.NewInMemoryWitness(initSnap)
	if err != nil {
		t.Fatal(err)
	}
	clk := waitauthority.NewFixedClock(t0)
	legEng, err := waitauthority.NewEngine(waitauthority.EngineConfig{Custody: custody}, legStore, legWit, clk)
	if err != nil {
		t.Fatal(err)
	}
	legSrv := newT3Server(legEng, clk)
	legSrv.setV1T3Sink(JobVerbMerge, waitconsumer.NewInMemoryConditionalSink(1, testT3HeadSHA1, clk))
	legSrv.setV1T3Sink(JobVerbDispatch, waitconsumer.NewInMemoryConditionalSink(1, "", clk))

	// 1a. Pre-cutover queued MERGE target (persists keys/t3/targets/<mRunID>.json).
	recMQ := v1JSONPost(legSrv, "/v1/runs", fmt.Sprintf(
		`{"v":1,"idempotency_key":"pre-cut-mq","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m"}`,
		testT3HeadSHA1, testT3PlanDigest,
	), testV1PeerAddr)
	if recMQ.Code != http.StatusOK {
		t.Fatalf("legacy queued MERGE = %d %s", recMQ.Code, recMQ.Body.String())
	}
	mAdm, err := DecodeWorkAdmissionEnvelopeJSON(recMQ.Body.Bytes())
	if err != nil {
		t.Fatalf("decode MERGE admission: %v", err)
	}
	head := testT3HeadSHA1
	rcptM := issuePositiveReceiptForTarget(t, legEng, "work-0142", mAdm.Admission.RunID, "dec-1a2b3c4d5e6f", "slot-m", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))

	// 1b. Pre-cutover queued DISPATCH target (persists keys/t3/targets/<dRunID>.json).
	recDQ := v1JSONPost(legSrv, "/v1/runs", `{"v":1,"idempotency_key":"pre-cut-dq","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"role":"worker","workspace_mode":"worktree","slot_id":"slot-d"}`, testV1PeerAddr)
	if recDQ.Code != http.StatusOK {
		t.Fatalf("legacy queued DISPATCH = %d %s", recDQ.Code, recDQ.Body.String())
	}
	dAdm, err := DecodeWorkAdmissionEnvelopeJSON(recDQ.Body.Bytes())
	if err != nil {
		t.Fatalf("decode DISPATCH admission: %v", err)
	}
	rcptD := issuePositiveReceiptForTarget(t, legEng, "work-9999", dAdm.Admission.RunID, "dec-2b3c4d5e6f7a", "slot-d", "dispatch", nil, t0.Add(60*time.Minute), t0.Add(30*time.Minute))

	// 1c. Pre-cutover receipt-backed DISPATCH execution (persists keys/t3/<keyHash>.json).
	recDQ2 := v1JSONPost(legSrv, "/v1/runs", `{"v":1,"idempotency_key":"pre-cut-dq2","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"role":"worker","workspace_mode":"worktree","slot_id":"slot-d2"}`, testV1PeerAddr)
	if recDQ2.Code != http.StatusOK {
		t.Fatalf("legacy queued DISPATCH #2 = %d %s", recDQ2.Code, recDQ2.Body.String())
	}
	d2Adm, err := DecodeWorkAdmissionEnvelopeJSON(recDQ2.Body.Bytes())
	if err != nil {
		t.Fatalf("decode DISPATCH #2 admission: %v", err)
	}
	rcptD2 := issuePositiveReceiptForTarget(t, legEng, "work-9999", d2Adm.Admission.RunID, "dec-3c4d5e6f7a8b", "slot-d2", "dispatch", nil, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	preExecBody := fmt.Sprintf(
		`{"v":1,"idempotency_key":"pre-cut-exec-d2","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"role":"worker","workspace_mode":"worktree","slot_id":"slot-d2"}`,
		d2Adm.Admission.RunID, rcptD2.ReceiptID,
	)
	recPreExec := v1JSONPost(legSrv, "/v1/runs", preExecBody, testV1PeerAddr)
	if recPreExec.Code != http.StatusOK {
		t.Fatalf("legacy receipt-backed DISPATCH #2 = %d %s", recPreExec.Code, recPreExec.Body.String())
	}

	preKeyHash := waitauthority.HashIdempotencyKey(lineage, v1T3PrincipalID(testV1PeerDevice), WorkOpRunSubmit, "pre-cut-exec-d2")
	for _, wantFile := range []string{
		tapV1T3TargetPath(fx.stateDir, mAdm.Admission.RunID),
		tapV1T3TargetPath(fx.stateDir, dAdm.Admission.RunID),
		tapV1T3TargetPath(fx.stateDir, d2Adm.Admission.RunID),
		tapV1T3KeyPath(fx.stateDir, preKeyHash),
	} {
		if _, err := os.Stat(wantFile); err != nil {
			t.Fatalf("expected seeded legacy T3 file %s: %v", wantFile, err)
		}
	}

	beforeTree := testTreeSHA256(t, fx.stateDir)
	beforeFP, err := importer.CaptureStateFingerprint(fx.stateDir)
	if err != nil {
		t.Fatalf("CaptureStateFingerprint before import: %v", err)
	}

	// Phase 2: One-shot verified import into PostgreSQL + read-only --verify-only.
	legSnap := legStore.Snapshot()
	bReader := &staticImportBeadsReader{
		beadsDir: beadsDir,
		data: importer.BeadsData{
			BackendMode: "dolt-server",
			Tasks: []store.Task{
				{ID: "work-0142", Title: "Merge task", Status: store.StatusOpen, Type: "task", Priority: 2, CreatedAt: t0, UpdatedAt: t0},
				{ID: "work-9999", Title: "Dispatch task", Status: store.StatusInProgress, Type: "task", Priority: 2, CreatedAt: t0, UpdatedAt: t0},
			},
			ReadyIDs:  []string{"work-0142"},
			Authority: &importer.AuthorityData{Snapshot: legSnap},
		},
	}
	impOpts := importer.Options{
		FromBeads:      beadsDir,
		FromState:      fx.stateDir,
		FromSnapshot:   true,
		InstallationID: initRes.InstallationID,
		HistoryLineage: lineage,
		ExpectedPGData: fx.paths.PGData,
		BeadsReader:    bReader,
		Now:            func() time.Time { return t0.Add(time.Minute) },
	}
	impRep, err := importer.Import(ctx, adminDB, impOpts)
	if err != nil || !impRep.OK || !impRep.Verified || !impRep.Committed {
		t.Fatalf("importer.Import failed: err=%v rep=%+v", err, impRep)
	}
	if impRep.TableCounts["idempotency_keys"] != 4 {
		t.Fatalf("imported idempotency_keys = %d, want 4 (3 t3-target + 1 t3)", impRep.TableCounts["idempotency_keys"])
	}
	verOpts := impOpts
	verOpts.VerifyOnly = true
	verOpts.Now = nil
	if verRep, err := importer.Import(ctx, adminDB, verOpts); err != nil || !verRep.OK || !verRep.Verified {
		t.Fatalf("importer --verify-only failed: err=%v rep=%+v", err, verRep)
	}
	if afterImpTree := testTreeSHA256(t, fx.stateDir); !maps.Equal(beforeTree, afterImpTree) {
		t.Fatalf("import mutated frozen legacy state tree: before=%v after=%v", beforeTree, afterImpTree)
	}

	// Phase 3 (post-cutover Postgres mode): switch config to postgres on the same
	// state dir and prove pre-cutover frozen manifests and T3 idempotency keys are
	// enforced strictly from PostgreSQL while legacy files remain byte-identical.
	writeBackend("postgres")

	authDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              fx.paths.SocketDir,
		Port:                   fx.paths.Port,
		Database:               fx.paths.Database,
		Role:                   postgres.RoleAuthority,
		ExpectedInstallationID: initRes.InstallationID,
		ExpectedPGData:         fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open qm_authority db: %v", err)
	}
	defer authDB.Close()
	pgAuthStore, err := postgres.NewAuthorityStore(ctx, authDB, authInstID)
	if err != nil {
		t.Fatalf("NewAuthorityStore: %v", err)
	}
	pgSnap, err := pgAuthStore.LoadSnapshot(ctx)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	pgWit, err := waitauthority.NewInMemoryWitness(pgSnap)
	if err != nil {
		t.Fatalf("NewInMemoryWitness(pgSnap): %v", err)
	}
	pgEng, err := waitauthority.NewEngine(waitauthority.EngineConfig{Custody: custody}, pgAuthStore, pgWit, clk)
	if err != nil {
		t.Fatalf("NewEngine(postgres): %v", err)
	}

	pgSrv := newT3Server(pgEng, clk)
	pgMergeSink := waitconsumer.NewInMemoryConditionalSink(1, testT3HeadSHA1, clk)
	pgDispatchSink := waitconsumer.NewInMemoryConditionalSink(1, "", clk)
	pgSrv.setV1T3Sink(JobVerbMerge, pgMergeSink)
	pgSrv.setV1T3Sink(JobVerbDispatch, pgDispatchSink)

	var (
		obsMu    sync.Mutex
		obsCalls int
	)
	pgSrv.setV1T3HeadObserver(func(ctx context.Context, bead, repo string, pr int, targetID string) (string, error) {
		obsMu.Lock()
		defer obsMu.Unlock()
		obsCalls++
		return testT3HeadSHA1, nil
	})

	// 3a. Tampered MERGE requests against the pre-cutover target MUST fail 409
	// against the imported frozen manifest with 0 headObserver calls and 0 sink sends.
	for _, tc := range []struct {
		name       string
		body       string
		wantReason string
	}{
		{
			name:       "substituted attacker repo/pr/target",
			body:       fmt.Sprintf(`{"v":1,"idempotency_key":"pg-m-atk-1","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"attacker/other#99","repo":"attacker/other","pr":99,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m"}`, mAdm.Admission.RunID, rcptM.ReceiptID, testT3HeadSHA1, testT3PlanDigest),
			wantReason: "target_manifest_mismatch",
		},
		{
			name:       "substituted merge method",
			body:       fmt.Sprintf(`{"v":1,"idempotency_key":"pg-m-atk-2","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"rebase","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m"}`, mAdm.Admission.RunID, rcptM.ReceiptID, testT3HeadSHA1, testT3PlanDigest),
			wantReason: "target_manifest_mismatch",
		},
		{
			name:       "substituted base_ref",
			body:       fmt.Sprintf(`{"v":1,"idempotency_key":"pg-m-atk-3","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"release","checked_plan_digest":%q,"slot_id":"slot-m"}`, mAdm.Admission.RunID, rcptM.ReceiptID, testT3HeadSHA1, testT3PlanDigest),
			wantReason: "target_manifest_mismatch",
		},
		{
			name:       "substituted checked_plan_digest",
			body:       fmt.Sprintf(`{"v":1,"idempotency_key":"pg-m-atk-4","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m"}`, mAdm.Admission.RunID, rcptM.ReceiptID, testT3HeadSHA1, altPlanDigest),
			wantReason: "checked_plan_digest_mismatch",
		},
	} {
		rec := v1JSONPost(pgSrv, "/v1/runs", tc.body, testV1PeerAddr)
		if rec.Code != http.StatusConflict || decodeV1Error(t, rec).Error.Details["reason"] != tc.wantReason {
			t.Fatalf("MERGE %s = %d %s, want 409 %s", tc.name, rec.Code, rec.Body.String(), tc.wantReason)
		}
	}
	if obsCalls != 0 || pgMergeSink.SendCount() != 0 {
		t.Fatalf("tampered MERGE invoked observer/sink: obs=%d sends=%d", obsCalls, pgMergeSink.SendCount())
	}
	if curSnap, err := pgAuthStore.LoadSnapshot(ctx); err != nil || curSnap.Targets[mAdm.Admission.RunID].HeadDrifted {
		t.Fatalf("tampered MERGE poisoned HeadDrifted: err=%v drifted=%v", err, curSnap != nil && curSnap.Targets[mAdm.Admission.RunID].HeadDrifted)
	}

	// Exact matching MERGE against the imported frozen manifest succeeds under Postgres.
	recMOK := v1JSONPost(pgSrv, "/v1/runs", fmt.Sprintf(
		`{"v":1,"idempotency_key":"pg-m-ok","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m"}`,
		mAdm.Admission.RunID, rcptM.ReceiptID, testT3HeadSHA1, testT3PlanDigest,
	), testV1PeerAddr)
	if recMOK.Code != http.StatusOK || pgMergeSink.SendCount() != 1 || obsCalls != 1 {
		t.Fatalf("valid post-cutover MERGE = %d %s (sends=%d obs=%d)", recMOK.Code, recMOK.Body.String(), pgMergeSink.SendCount(), obsCalls)
	}

	// 3b. Tampered DISPATCH requests against the pre-cutover target MUST fail 409
	// target_manifest_mismatch (without the imported manifest, DISPATCH would have
	// skipped frozen manifest validation completely).
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "substituted role",
			body: fmt.Sprintf(`{"v":1,"idempotency_key":"pg-d-atk-1","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"role":"reviewer","workspace_mode":"worktree","slot_id":"slot-d"}`, dAdm.Admission.RunID, rcptD.ReceiptID),
		},
		{
			name: "substituted workspace_mode",
			body: fmt.Sprintf(`{"v":1,"idempotency_key":"pg-d-atk-2","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"role":"worker","workspace_mode":"shared","slot_id":"slot-d"}`, dAdm.Admission.RunID, rcptD.ReceiptID),
		},
	} {
		rec := v1JSONPost(pgSrv, "/v1/runs", tc.body, testV1PeerAddr)
		if rec.Code != http.StatusConflict || decodeV1Error(t, rec).Error.Details["reason"] != "target_manifest_mismatch" {
			t.Fatalf("DISPATCH %s = %d %s, want 409 target_manifest_mismatch", tc.name, rec.Code, rec.Body.String())
		}
	}
	if pgDispatchSink.SendCount() != 0 {
		t.Fatalf("tampered DISPATCH sent to sink: %d", pgDispatchSink.SendCount())
	}

	// Exact matching DISPATCH succeeds under Postgres.
	recDOK := v1JSONPost(pgSrv, "/v1/runs", fmt.Sprintf(
		`{"v":1,"idempotency_key":"pg-d-ok","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"role":"worker","workspace_mode":"worktree","slot_id":"slot-d"}`,
		dAdm.Admission.RunID, rcptD.ReceiptID,
	), testV1PeerAddr)
	if recDOK.Code != http.StatusOK || pgDispatchSink.SendCount() != 1 {
		t.Fatalf("valid post-cutover DISPATCH = %d %s (sends=%d)", recDOK.Code, recDOK.Body.String(), pgDispatchSink.SendCount())
	}

	// 3c. Pre-cutover T3 idempotency key imported from keys/t3/<hash>.json replays
	// identically (deduped=true, 0 extra sends) and rejects payload conflict (409).
	recReplay := v1JSONPost(pgSrv, "/v1/runs", preExecBody, testV1PeerAddr)
	if recReplay.Code != http.StatusOK {
		t.Fatalf("replay of pre-cutover T3 key = %d %s", recReplay.Code, recReplay.Body.String())
	}
	replayAdm, err := DecodeWorkAdmissionEnvelopeJSON(recReplay.Body.Bytes())
	if err != nil || !replayAdm.Admission.Deduped || replayAdm.Admission.RunID != d2Adm.Admission.RunID {
		t.Fatalf("unexpected pre-cutover T3 replay envelope: %+v err=%v", replayAdm, err)
	}
	if pgDispatchSink.SendCount() != 1 {
		t.Fatalf("replayed pre-cutover T3 key invoked sink: sends=%d", pgDispatchSink.SendCount())
	}
	conflictBody := strings.Replace(preExecBody, `"role":"worker"`, `"role":"reviewer"`, 1)
	recConflict := v1JSONPost(pgSrv, "/v1/runs", conflictBody, testV1PeerAddr)
	if recConflict.Code != http.StatusConflict || decodeV1Error(t, recConflict).Error.Code != qmpKeyConflict {
		t.Fatalf("conflicting pre-cutover T3 key = %d %s, want 409 key_conflict", recConflict.Code, recConflict.Body.String())
	}

	// 3d. Frozen legacy state tree MUST remain byte-identical after import and all
	// post-cutover Postgres-mode T3 operations.
	afterPGTree := testTreeSHA256(t, fx.stateDir)
	if !maps.Equal(beforeTree, afterPGTree) {
		t.Fatalf("Postgres-mode T3 operations mutated frozen legacy tree:\nbefore=%v\nafter=%v", beforeTree, afterPGTree)
	}
	afterPGFP, err := importer.CaptureStateFingerprint(fx.stateDir)
	if err != nil {
		t.Fatalf("CaptureStateFingerprint after PG ops: %v", err)
	}
	if afterPGFP.Digest != beforeFP.Digest {
		t.Fatalf("legacy state fingerprint changed after PG ops: %s != %s", afterPGFP.Digest, beforeFP.Digest)
	}
}
