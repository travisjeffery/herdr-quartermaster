package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAutoresearchConfigValidation(t *testing.T) {
	// Default config sets bounded iteration defaults and bench lock enforcement.
	def := defaultConfig()
	if def.Autoresearch.DefaultMaxIterations != 30 || def.Autoresearch.MaxIterationsCap != 100 || !def.Autoresearch.requireBenchLock() {
		t.Fatalf("unexpected default [autoresearch]: %+v", def.Autoresearch)
	}

	writeAndLoad := func(t *testing.T, extraTOML string) (Config, error) {
		t.Helper()
		cfgDir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		raw := "repo = \"/r\"\n" + extraTOML
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		return loadConfig()
	}

	// Valid pinned local config with ~ expansion and SHA-256 passes.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	validSHA := strings.Repeat("a", 64)
	cfg, err := writeAndLoad(t, `
[autoresearch]
extension_path = "~/ext/pi-autoresearch/index.ts"
extension_sha256 = "`+validSHA+`"
default_max_iterations = 25
max_iterations_cap = 80
default_max_minutes = 45
default_spend_usd = "15.50"
`)
	if err != nil {
		t.Fatalf("valid [autoresearch] failed: %v", err)
	}
	if want := filepath.Join(home, "ext/pi-autoresearch/index.ts"); cfg.Autoresearch.ExtensionPath != want {
		t.Errorf("ExtensionPath = %q, want %q", cfg.Autoresearch.ExtensionPath, want)
	}
	if cfg.Autoresearch.DefaultMaxIterations != 25 || cfg.Autoresearch.MaxIterationsCap != 80 || cfg.Autoresearch.DefaultSpendUSD != "15.50" {
		t.Errorf("loaded [autoresearch] = %+v", cfg.Autoresearch)
	}

	// Fail-closed invalid cases.
	badCases := []struct {
		name string
		toml string
		want string
	}{
		{"floating npm spec", "[autoresearch]\nextension_path = \"npm:pi-autoresearch\"\n", "floating package"},
		{"floating https url", "[autoresearch]\nextension_path = \"https://example.com/index.ts\"\n", "floating package"},
		{"floating git spec", "[autoresearch]\nextension_path = \"git:github.com/user/repo\"\n", "floating package"},
		{"relative path", "[autoresearch]\nextension_path = \"./ext/index.ts\"\n", "absolute"},
		{"sha without path", "[autoresearch]\nextension_sha256 = \"" + validSHA + "\"\n", "requires extension_path"},
		{"bad sha format", "[autoresearch]\nextension_path = \"/opt/ext/index.ts\"\nextension_sha256 = \"not-hex\"\n", "64-character hex"},
		{"zero default_max_iterations", "[autoresearch]\ndefault_max_iterations = 0\n", "default_max_iterations"},
		{"zero max_iterations_cap", "[autoresearch]\nmax_iterations_cap = 0\n", "max_iterations_cap"},
		{"default exceeds cap", "[autoresearch]\ndefault_max_iterations = 50\nmax_iterations_cap = 20\n", "exceeds max_iterations_cap"},
		{"negative minutes", "[autoresearch]\ndefault_max_minutes = -5\n", "default_max_minutes"},
		{"bad default spend", "[autoresearch]\ndefault_spend_usd = \"abc\"\n", "default_spend_usd"},
	}
	for _, tc := range badCases {
		if _, err := writeAndLoad(t, tc.toml); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want substring %q", tc.name, err, tc.want)
		}
	}
}

func fakeAutoresearchTools(t *testing.T, worktreeDir string) string {
	t.Helper()
	dir := fakeRoleTools(t)
	herdrScript := `#!/bin/sh
echo "$*" >> "$LOG/herdr.log"
remote=
if [ "$1" = --machine ]; then remote=1; shift 2; fi
case "$1 $2" in
"agent list")
  if [ -n "$remote" ]; then echo "{\"result\":{\"agents\":${FAKE_REMOTE_AGENTS:-[]}}}"; else echo "{\"result\":{\"agents\":${FAKE_LOCAL_AGENTS:-[]}}}"; fi ;;
"worktree create")
  echo "{\"result\":{\"workspace\":{\"workspace_id\":\"w9\"},\"worktree\":{\"path\":\"` + worktreeDir + `\"},\"root_pane\":{\"pane_id\":\"w9:p1\"}}}" ;;
"worktree open")
  echo "{\"result\":{\"workspace\":{\"workspace_id\":\"w9\"},\"worktree\":{\"path\":\"` + worktreeDir + `\"},\"root_pane\":{\"pane_id\":\"w9:p1\"}}}" ;;
"worktree list")
  echo "{\"result\":{\"worktrees\":${FAKE_WORKTREES:-[]}}}" ;;
"workspace list")
  echo "{\"result\":{\"workspaces\":${FAKE_WORKSPACES:-[]}}}" ;;
"pane list")
  echo "{\"result\":{\"panes\":${FAKE_PANES:-[]}}}" ;;
*)
  echo '{"result":{}}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(herdrScript), 0o755); err != nil {
		t.Fatal(err)
	}
	fakePiTool(t, dir, piAutoListing, 0)
	return dir
}

func makeSampleHarnessDir(t *testing.T) string {
	t.Helper()
	hdir := t.TempDir()
	auto := filepath.Join(hdir, ".auto")
	if err := os.MkdirAll(auto, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auto, "measure.sh"), []byte("#!/usr/bin/env bash\necho METRIC score=100\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auto, "checks.sh"), []byte("#!/usr/bin/env bash\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auto, "config.json"), []byte(`{"maxIterations": 12, "compactAtPercent": 70}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return hdir
}

func TestAutoresearchDispatchGatesManifestLockAndResume(t *testing.T) {
	wtDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wtDir, "frozen.txt"), []byte("IMMUTABLE=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := fakeAutoresearchTools(t, wtDir)
	harnessDir := makeSampleHarnessDir(t)

	extFile := filepath.Join(t.TempDir(), "pi-autoresearch-index.ts")
	if err := os.WriteFile(extFile, []byte("export default function () {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	extSHA, err := sha256FileHex(extFile)
	if err != nil {
		t.Fatal(err)
	}

	cfg := hostsConfig()
	cfg.Autonomy.Level = 5
	cfg.Autonomy.Max = 7
	cfg.Autoresearch = AutoresearchConfig{
		ExtensionPath:        extFile,
		ExtensionSHA256:      extSHA,
		DefaultMaxIterations: 30,
		MaxIterationsCap:     50,
	}

	t.Setenv("FAKE_BEAD", `[{"id":"ar-1","title":"Optimize parser","status":"open","labels":["role:autoresearch"]}]`)

	// 1. Fails closed when extension_path is missing or hash mismatches.
	noExt := cfg
	noExt.Autoresearch.ExtensionPath = ""
	if _, err := dispatch(noExt, newHerdr(), "ar-1", DispatchOpts{SpendUSD: "15", HarnessDir: harnessDir, By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "extension_path") {
		t.Fatalf("missing extension_path: err = %v", err)
	}
	badSHA := cfg
	badSHA.Autoresearch.ExtensionSHA256 = strings.Repeat("0", 64)
	if _, err := dispatch(badSHA, newHerdr(), "ar-1", DispatchOpts{SpendUSD: "15", HarnessDir: harnessDir, By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("bad extension sha: err = %v", err)
	}

	// 2. Fails closed for non-pi agent or worktree=false override.
	if _, err := dispatch(cfg, newHerdr(), "ar-1", DispatchOpts{Kind: "claude", SpendUSD: "15", HarnessDir: harnessDir, By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "requires --agent pi") {
		t.Fatalf("non-pi agent: err = %v", err)
	}
	noWT := cfg
	noWT.Roles = map[string]RoleConfig{roleAutoresearch: {Worktree: boolPtr(false)}}
	if _, err := dispatch(noWT, newHerdr(), "ar-1", DispatchOpts{SpendUSD: "15", HarnessDir: harnessDir, By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "requires worktree = true") {
		t.Fatalf("worktree=false: err = %v", err)
	}

	// 3. Fails closed when maxIterations exceeds cap or is unset without default.
	if _, err := dispatch(cfg, newHerdr(), "ar-1", DispatchOpts{MaxIterations: 99, SpendUSD: "15", HarnessDir: harnessDir, By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "max_iterations_cap") {
		t.Fatalf("over-cap maxIterations: err = %v", err)
	}
	noDefaultIter := cfg
	noDefaultIter.Autoresearch.DefaultMaxIterations = 0
	if _, err := dispatch(noDefaultIter, newHerdr(), "ar-1", DispatchOpts{SpendUSD: "15", By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "maxIterations") {
		t.Fatalf("missing maxIterations: err = %v", err)
	}

	// 4. Fails closed when spend-dial bound is missing (class 7) or exceeds bead level.
	if _, err := dispatch(cfg, newHerdr(), "ar-1", DispatchOpts{MaxIterations: 10, HarnessDir: harnessDir, By: "coordinator"}); !errors.Is(err, errNotAutonomous) || !strings.Contains(err.Error(), "--action spend") {
		t.Fatalf("missing spend bound: err = %v", err)
	}
	if _, err := dispatch(cfg, newHerdr(), "ar-1", DispatchOpts{MaxIterations: 10, SpendUSD: "600", HarnessDir: harnessDir, By: "coordinator"}); !errors.Is(err, errNotAutonomous) {
		t.Fatalf("spend $600 (class 7) at level 5 should fail closed: err = %v", err)
	}
	lowCfg := cfg
	lowCfg.Autonomy.Level = 3
	if _, err := dispatch(lowCfg, newHerdr(), "ar-1", DispatchOpts{MaxIterations: 10, SpendUSD: "20", HarnessDir: harnessDir, By: "coordinator"}); !errors.Is(err, errNotAutonomous) {
		t.Fatalf("spend $20 (class 4) at level 3 should fail closed: err = %v", err)
	}

	// 5. lock:bench-cpu serialization blocks concurrent autoresearch dispatch.
	t.Setenv("FAKE_BEADS_LIST", `[{"id":"ar-other","title":"Active bench","status":"in_progress","labels":["role:autoresearch","lock:bench-cpu"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "ar-1", DispatchOpts{MaxIterations: 10, SpendUSD: "20", HarnessDir: harnessDir, By: "coordinator"}); !errors.Is(err, errResourceLocked) || !strings.Contains(err.Error(), "lock:bench-cpu") {
		t.Fatalf("held lock:bench-cpu should block dispatch: err = %v", err)
	}
	t.Setenv("FAKE_BEADS_LIST", `[]`)

	// 6. Prior passing `autonomy check --action spend --amount 20` satisfies spend-dial gate!
	var checkOut bytes.Buffer
	env := autonomyEnv{
		show: func(id string) (Bead, error) {
			return Bead{ID: id, Title: "Optimize parser", Status: StatusOpen, Labels: []string{"role:autoresearch"}}, nil
		},
	}
	if err := autonomyCmd(cfg, env, []string{"check", "ar-1"}, autonomyOpts{Class: -1, Action: "spend", Amount: "20"}, &checkOut); err != nil {
		t.Fatalf("autonomy check spend: %v", err)
	}

	// 7. Dispatch succeeds, writes 0600 manifest, pins both extensions, exports env, and labels bead.
	msg, err := dispatch(cfg, newHerdr(), "ar-1", DispatchOpts{
		MaxIterations: 15,
		HarnessDir:    harnessDir,
		FrozenPaths:   []string{"frozen.txt"},
		By:            "coordinator",
	})
	if err != nil {
		t.Fatalf("dispatch autoresearch: %v", err)
	}
	if !strings.Contains(msg, "role autoresearch") {
		t.Errorf("dispatch msg = %q, want role autoresearch", msg)
	}

	// Verify manifest exists with 0600 permissions inside 0700 directory.
	m, mPath, err := loadAutoresearchManifest("ar-1")
	if err != nil {
		t.Fatalf("loadAutoresearchManifest: %v", err)
	}
	fi, err := os.Stat(mPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("manifest mode = %v (%v), want 0600", fi.Mode().Perm(), err)
	}
	dirFI, err := os.Stat(filepath.Dir(mPath))
	if err != nil || dirFI.Mode().Perm() != 0o700 {
		t.Fatalf("manifest dir mode = %v (%v), want 0700", dirFI.Mode().Perm(), err)
	}
	if m.MaxIterations != 15 || m.SpendUSD != "20" || m.ExtensionPath != extFile || m.ExtensionSHA256 != extSHA {
		t.Errorf("manifest fields = %+v", m)
	}
	for _, wantKey := range []string{".auto/measure.sh", ".auto/checks.sh", ".auto/config.json", ".auto/hooks/after.sh"} {
		if m.HarnessFiles[wantKey] == "" {
			t.Errorf("manifest missing harness hash for %s: %+v", wantKey, m.HarnessFiles)
		}
	}
	if m.FrozenFileHashes["frozen.txt"] == "" {
		t.Errorf("manifest missing frozen_file_hashes[frozen.txt]: %+v", m.FrozenFileHashes)
	}
	if err := verifyAutoresearchManifest(m); err != nil {
		t.Errorf("verifyAutoresearchManifest: %v", err)
	}
	// Default after.sh hook installed executable.
	hookFI, err := os.Stat(filepath.Join(wtDir, ".auto", "hooks", "after.sh"))
	if err != nil || hookFI.Mode().Perm()&0o111 == 0 {
		t.Errorf("after.sh hook missing or non-executable: %v", err)
	}

	// Verify pi launch includes quartermaster.ts followed by pinned autoresearch extension.
	herdrLog := logLines(t, dir, "herdr")
	qmExt := filepath.Join(stateDir(), "pi", "quartermaster.ts")
	wantExtPair := "-e " + qmExt + " -e " + extFile
	if !slices.ContainsFunc(herdrLog, func(l string) bool {
		return strings.HasPrefix(l, "agent start ar-1 --kind pi ") && strings.Contains(l, wantExtPair)
	}) {
		t.Errorf("agent start missing extension pair %q:\n%s", wantExtPair, strings.Join(herdrLog, "\n"))
	}
	if !slices.ContainsFunc(herdrLog, func(l string) bool {
		return strings.HasPrefix(l, "pane run w9:p1 ") &&
			strings.Contains(l, "QUARTERMASTER_ROLE='autoresearch'") &&
			strings.Contains(l, "QUARTERMASTER_AUTORESEARCH_MANIFEST='"+mPath+"'")
	}) {
		t.Errorf("pane env missing autoresearch vars:\n%s", strings.Join(herdrLog, "\n"))
	}

	// Verify role:autoresearch, autoresearch:running, and lock:bench-cpu labels persisted.
	bdLog := logLines(t, dir, "bd")
	for _, wantLabel := range []string{"label add ar-1 autoresearch:running", "label add ar-1 lock:bench-cpu"} {
		if !slices.Contains(bdLog, wantLabel) {
			t.Errorf("bd log missing %q:\n%s", wantLabel, strings.Join(bdLog, "\n"))
		}
	}

	// 8. Verify resume preserves pinned extension and QUARTERMASTER_AUTORESEARCH_MANIFEST.
	_ = os.Remove(filepath.Join(dir, "herdr.log"))
	branch := branchFor(cfg.BranchPrefix, Bead{ID: "ar-1", Title: "Optimize parser"})
	t.Setenv("FAKE_BEADS_LIST", `[{"id":"ar-1","title":"Optimize parser","status":"in_progress","assignee":"pi","labels":["role:autoresearch","autoresearch:running","lock:bench-cpu"]}]`)
	t.Setenv("FAKE_WORKTREES", `[{"branch":"`+branch+`","path":"`+wtDir+`","is_linked_worktree":true,"open_workspace_id":""}]`)
	if _, err := resume(cfg, newHerdr(), []string{"ar-1"}, "", "human"); err != nil {
		t.Fatalf("resume autoresearch: %v", err)
	}
	resLog := logLines(t, dir, "herdr")
	if !slices.ContainsFunc(resLog, func(l string) bool {
		return strings.HasPrefix(l, "agent start ar-1 --kind pi ") && strings.Contains(l, wantExtPair)
	}) {
		t.Errorf("resume missing pinned extension pair:\n%s", strings.Join(resLog, "\n"))
	}
	if !slices.ContainsFunc(resLog, func(l string) bool {
		return strings.HasPrefix(l, "pane run w9:p1 ") && strings.Contains(l, "QUARTERMASTER_AUTORESEARCH_MANIFEST='"+mPath+"'")
	}) {
		t.Errorf("resume missing QUARTERMASTER_AUTORESEARCH_MANIFEST:\n%s", strings.Join(resLog, "\n"))
	}
}

func TestAutoresearchReviewLoopSuppressionAndResumption(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	headSHA := strings.Repeat("a", 40)

	var autoCalls []string
	var events []Event
	env := reviewLoopTriggerEnv{
		resolveHead: func(th Thread) (string, bool) { return headSHA, true },
		autoRequest: func(b Bead, sha, prURL string) (ReviewRequestResult, error) {
			autoCalls = append(autoCalls, b.ID+"@"+sha[:7])
			return ReviewRequestResult{Message: "requested " + b.ID}, nil
		},
		event: func(ev Event) error {
			events = append(events, ev)
			return nil
		},
	}

	// Active campaign with autoresearch:running MUST NOT trigger review rounds or review_needed events.
	runningThreads := []Thread{
		{Bead: Bead{ID: "ar-run", Title: "Opt test speed", Status: StatusInProgress, Labels: []string{"role:autoresearch", reviewRequiredLabel, autoresearchRunningLabel}}},
		{Bead: Bead{ID: "impl-run", Title: "Impl running opt", Status: StatusInProgress, Labels: []string{reviewRequiredLabel, autoresearchRunningLabel}}},
	}
	lines := checkReviewLoopsPass(cfg, env, runningThreads, now)
	if len(lines) != 0 || len(autoCalls) != 0 || len(events) != 0 {
		t.Fatalf("autoresearch:running should suppress review auto-trigger: lines=%v calls=%v events=%v", lines, autoCalls, events)
	}

	// Explicit requestReview also fails closed while autoresearch:running is present or .auto/ is in diff.
	revEnv := reviewLoopEnv{
		cfg: cfg,
		show: func(id string) (Bead, error) {
			if id == "ar-run" {
				return Bead{ID: id, Title: "Opt", Status: StatusInProgress, Labels: []string{"role:autoresearch", autoresearchRunningLabel}}, nil
			}
			return Bead{ID: id, Title: "Opt", Status: StatusInProgress, Labels: []string{"role:autoresearch"}}, nil
		},
		changedFiles: func(b Bead, info reviewHeadInfo) ([]string, error) {
			return []string{"work.go", ".auto/log.jsonl"}, nil
		},
	}
	if _, err := requestReview(cfg, revEnv, "ar-run", ReviewRequestOpts{HeadSHA: headSHA}); err == nil || !strings.Contains(err.Error(), autoresearchRunningLabel) {
		t.Fatalf("requestReview while autoresearch:running should fail closed: err=%v", err)
	}
	if _, err := requestReview(cfg, revEnv, "ar-dirty", ReviewRequestOpts{HeadSHA: headSHA}); err == nil || !strings.Contains(err.Error(), ".auto/log.jsonl") {
		t.Fatalf("requestReview with .auto/ in diff should fail closed: err=%v", err)
	}

	// Once autoresearch:running is removed, finalized role:autoresearch + review:required triggers review cleanly!
	finalizedThreads := []Thread{
		{Bead: Bead{ID: "ar-done", Title: "Opt finalized", Status: StatusInProgress, Labels: []string{"role:autoresearch", reviewRequiredLabel}}},
	}
	lines = checkReviewLoopsPass(cfg, env, finalizedThreads, now)
	if len(autoCalls) != 1 || autoCalls[0] != "ar-done@aaaaaaa" || len(lines) != 1 {
		t.Fatalf("finalized role:autoresearch should auto-trigger review: calls=%v lines=%v", autoCalls, lines)
	}
}

func TestAutoresearchAfterHookMilestoneAndStopBridge(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	autoDir := filepath.Join(workDir, ".auto")
	if err := os.MkdirAll(autoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(autoDir, "config.json"), []byte(`{"maxIterations": 5}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fake quartermaster binary logging all invocations cleanly as JSON lines.
	binDir := t.TempDir()
	qmLog := filepath.Join(binDir, "qm-calls.jsonl")
	fakeQM := filepath.Join(binDir, "quartermaster")
	script := `#!/usr/bin/env python3
import json, os, sys
with open(os.environ["FAKE_QM_LOG"], "a") as f:
    f.write(json.dumps(sys.argv[1:]) + "\n")
`
	if err := os.WriteFile(fakeQM, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	hookPath, err := filepath.Abs("pi/autoresearch-after.sh")
	if err != nil {
		t.Fatal(err)
	}
	runHook := func(t *testing.T, payload map[string]any, extraEnv ...string) (string, [][]string) {
		t.Helper()
		_ = os.Remove(qmLog)
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", hookPath)
		cmd.Dir = workDir
		cmd.Stdin = bytes.NewReader(raw)
		cmd.Env = append(os.Environ(),
			"QUARTERMASTER_BEAD=task-99",
			"QUARTERMASTER_BIN="+fakeQM,
			"FAKE_QM_LOG="+qmLog,
			"QM_AUTORESEARCH_MIN_WIN_PCT=2.0",
			"QM_AUTORESEARCH_PLATEAU_RUNS=3",
		)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("after.sh failed: %v", err)
		}
		var calls [][]string
		if b, err := os.ReadFile(qmLog); err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
				if line == "" {
					continue
				}
				var argv []string
				if err := json.Unmarshal([]byte(line), &argv); err != nil {
					t.Fatal(err)
				}
				calls = append(calls, argv)
			}
		}
		return strings.TrimSpace(string(out)), calls
	}

	// 1. Baseline keep -> emits experiment_baseline milestone, empty stdout.
	logPath := filepath.Join(autoDir, "log.jsonl")
	r1 := map[string]any{"run": 1, "commit": "1111111", "metric": 100.0, "status": "keep", "description": "baseline", "segment": 0, "timestamp": 1}
	b1, _ := json.Marshal(r1)
	if err := os.WriteFile(logPath, append(b1, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	steer, calls := runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": r1,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 100.0, "best_metric": 100.0, "run_count": 1},
	})
	if steer != "" || len(calls) != 1 || !slices.Contains(calls[0], "experiment_baseline") || !slices.Contains(calls[0], "1111111") {
		t.Fatalf("baseline hook: steer=%q calls=%v", steer, calls)
	}

	// 2. Small keep (+1% < 2%) -> no milestone, no steer.
	r2 := map[string]any{"run": 2, "commit": "2222222", "metric": 99.0, "status": "keep", "description": "tiny tweak", "segment": 0, "timestamp": 2}
	b2, _ := json.Marshal(r2)
	if err := os.WriteFile(logPath, append(append(b1, '\n'), append(b2, '\n')...), 0o644); err != nil {
		t.Fatal(err)
	}
	steer, calls = runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": r2,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 100.0, "best_metric": 99.0, "run_count": 2},
	})
	if steer != "" || len(calls) != 0 {
		t.Fatalf("small keep should not emit milestone or steer: steer=%q calls=%v", steer, calls)
	}

	// 3. Significant keep (99 -> 70, ~29% win) -> emits experiment_win milestone.
	r3 := map[string]any{"run": 3, "commit": "3333333", "metric": 70.0, "status": "keep", "description": "parallelize suite", "segment": 0, "timestamp": 3}
	b3, _ := json.Marshal(r3)
	logLines := bytes.Join([][]byte{b1, b2, b3}, []byte("\n"))
	if err := os.WriteFile(logPath, append(logLines, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	steer, calls = runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": r3,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 100.0, "best_metric": 70.0, "run_count": 3},
	})
	if steer != "" || len(calls) != 1 || !slices.Contains(calls[0], "experiment_win") {
		t.Fatalf("significant keep hook: steer=%q calls=%v", steer, calls)
	}

	// 4. Plateau after 3 consecutive non-keeps (discard + crash + checks_failed) -> milestone + card ask + STOP steer.
	if err := os.WriteFile(filepath.Join(autoDir, "config.json"), []byte(`{"maxIterations": 10}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r4 := map[string]any{"run": 4, "metric": 75.0, "status": "discard", "description": "slower", "segment": 0, "timestamp": 4}
	r5 := map[string]any{"run": 5, "metric": 0.0, "status": "crash", "description": "oom", "segment": 0, "timestamp": 5}
	r6 := map[string]any{"run": 6, "metric": 40.0, "status": "checks_failed", "description": "broke test", "segment": 0, "timestamp": 6}
	b4, _ := json.Marshal(r4)
	b5, _ := json.Marshal(r5)
	b6, _ := json.Marshal(r6)
	logLines = bytes.Join([][]byte{b1, b2, b3, b4, b5, b6}, []byte("\n"))
	if err := os.WriteFile(logPath, append(logLines, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	steer, calls = runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": r6,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 100.0, "best_metric": 70.0, "run_count": 6},
	})
	if !strings.Contains(steer, "STOP:") || !strings.Contains(steer, "plateau") || len(calls) != 2 ||
		!slices.Contains(calls[0], "experiment_plateau") || calls[1][0] != "card" || calls[1][1] != "ask" {
		t.Fatalf("plateau hook: steer=%q calls=%v", steer, calls)
	}

	// 5. Budget cap reached (run 6 of maxIterations=6) -> experiment_budget_reached + ask_user steer when ASK_ON_STOP=0.
	if err := os.WriteFile(filepath.Join(autoDir, "config.json"), []byte(`{"maxIterations": 6}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	steer, calls = runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": r6,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 100.0, "best_metric": 70.0, "run_count": 6},
	}, "QM_AUTORESEARCH_ASK_ON_STOP=0")
	if !strings.Contains(steer, "STOP:") || !strings.Contains(steer, "ask_user") || len(calls) != 1 || !slices.Contains(calls[0], "experiment_budget_reached") {
		t.Fatalf("budget hook: steer=%q calls=%v", steer, calls)
	}
}

func TestAutoresearchCleanDiffCloseAndShimGates(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.txt")
	runGit("commit", "-m", "initial")
	runGit("checkout", "-b", "opt-branch")

	// Commit .auto/ and autoresearch.md alongside code change.
	if err := os.MkdirAll(filepath.Join(repo, ".auto"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".auto", "measure.sh"), []byte("#!/bin/sh\necho METRIC x=1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".auto", "config.json"), []byte(`{"maxIterations": 5}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "autoresearch.md"), []byte("# notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "wip with artifacts")

	cfg := defaultConfig()
	cfg.Repo = repo
	cfg.BaseBranch = "main"

	// Prepare manifest pointing at repo.
	if _, _, err := prepareAutoresearchCampaign(cfg, AutoresearchPrepareOpts{
		Bead:          "ar-clean",
		Workdir:       repo,
		MaxIterations: 5,
		SpendUSD:      "10",
	}); err != nil {
		t.Fatalf("prepareAutoresearchCampaign: %v", err)
	}

	// 1. CLI check-clean fails closed and reports both .auto/ and autoresearch.md.
	var checkOut bytes.Buffer
	if err := autoresearchCmd(cfg, []string{"check-clean", repo, "--json"}, &checkOut); err == nil {
		t.Fatalf("check-clean should fail on dirty branch; out=%s", checkOut.String())
	}
	var checkDoc struct {
		Clean     bool     `json:"clean"`
		Artifacts []string `json:"artifacts"`
	}
	if err := json.Unmarshal(checkOut.Bytes(), &checkDoc); err != nil {
		t.Fatalf("decode check-clean json: %v\n%s", err, checkOut.String())
	}
	if checkDoc.Clean || !slices.Contains(checkDoc.Artifacts, ".auto/measure.sh") || !slices.Contains(checkDoc.Artifacts, "autoresearch.md") {
		t.Errorf("unexpected check-clean JSON: %+v", checkDoc)
	}

	// 2. gh pr create shim fails closed before invoking real gh.
	replaced := false
	shimEnv := map[string]string{
		"QUARTERMASTER_ROLE": roleAutoresearch,
		"QUARTERMASTER_BEAD": "ar-clean",
	}
	sr := shimRun{
		dir:    repo,
		getenv: func(k string) string { return shimEnv[k] },
		replace: func(path string, argv []string) error {
			replaced = true
			return nil
		},
		lookup: func(dir string) ghLookup { return ghLookup{dir: dir} },
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
	}
	if err := runCmd([]string{"gh", "pr", "create", "--title", "Optimize", "--body", "test"}, sr); err == nil || !strings.Contains(err.Error(), "unfinalized autoresearch artifacts") {
		t.Fatalf("gh pr create shim should fail closed: err=%v", err)
	}
	if err := runCmd([]string{"gh", "pr", "-R", "owner/repo", "create", "--title", "Optimize"}, sr); err == nil || !strings.Contains(err.Error(), "unfinalized autoresearch artifacts") {
		t.Fatalf("gh pr -R owner/repo create shim should fail closed: err=%v", err)
	}
	if replaced {
		t.Fatal("gh pr create shim must not exec real gh when artifacts remain")
	}

	// 3. closeBead fails closed before running verifier or closing.
	closed := false
	verified := false
	removedLabels := []string{}
	cEnv := closeEnv{
		show: func(id string) (Bead, error) {
			return Bead{ID: id, Title: "Opt", Status: StatusInProgress, Labels: []string{"role:autoresearch", autoresearchRunningLabel}}, nil
		},
		enforce: func(b Bead, by string) (string, error) { return "", nil },
		verify: func(dir, prompt string) (string, error) {
			verified = true
			return `VERDICT {"verdict":"pass","criteria":[{"criterion":"ok","pass":true,"evidence":"verified"}]}`, nil
		},
		close:     func(id, reason string) error { closed = true; return nil },
		note:      func(id, text string) error { return nil },
		setStatus: func(id, status string) error { return nil },
		setLabel: func(id, label string, on bool) error {
			if !on {
				removedLabels = append(removedLabels, label)
			}
			return nil
		},
		journal:                readJournal,
		record:                 appendJournal,
		now:                    time.Now,
		checkAutoresearchClean: func(b Bead) error { return checkBeadAutoresearchClean(cfg, b) },
	}
	var closeOut bytes.Buffer
	if err := closeBead(cfg, cEnv, "ar-clean", "done", "worker", &closeOut); err == nil || !strings.Contains(err.Error(), "unfinalized autoresearch artifacts") {
		t.Fatalf("closeBead should fail closed on dirty branch: err=%v", err)
	}
	if closed || verified {
		t.Fatalf("dirty closeBead should not verify (%v) or close (%v)", verified, closed)
	}

	// 4. Finalize cleanly: strip .auto/ and autoresearch.md from history & tree, keep only app.txt v2.
	runGit("reset", "--hard", "main")
	_ = os.RemoveAll(filepath.Join(repo, ".auto"))
	_ = os.Remove(filepath.Join(repo, "autoresearch.md"))
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.txt")
	runGit("commit", "-m", "final clean optimization")

	// check-clean passes!
	checkOut.Reset()
	if err := autoresearchCmd(cfg, []string{"check-clean", repo, "--json"}, &checkOut); err != nil {
		t.Fatalf("clean check-clean failed: %v\n%s", err, checkOut.String())
	}
	// gh pr create shim now passes through to real gh!
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "gh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := runCmd([]string{"gh", "pr", "create", "--title", "Optimize", "--body", "test"}, sr); err != nil {
		t.Fatalf("clean gh pr create shim failed: %v", err)
	}
	if !replaced {
		t.Fatal("clean gh pr create shim should pass through to real gh")
	}
	// closeBead now passes clean check, removes autoresearch:running, and closes!
	if err := closeBead(cfg, cEnv, "ar-clean", "verified clean diff", "human", &closeOut); err != nil {
		t.Fatalf("clean closeBead failed: %v", err)
	}
	if !closed || !slices.Contains(removedLabels, autoresearchRunningLabel) {
		t.Fatalf("clean closeBead: closed=%v removedLabels=%v", closed, removedLabels)
	}
}

func TestAutoresearchCLIAndInboxRunnerSuppression(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	wtDir := t.TempDir()
	hdir := makeSampleHarnessDir(t)
	if err := os.WriteFile(filepath.Join(wtDir, "frozen.txt"), []byte("CONTRACT=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()

	// prepare -> status -> verify passes; tampering a frozen file causes verify to fail closed.
	var buf bytes.Buffer
	if err := autoresearchCmd(cfg, []string{"prepare", "ar-cli", "--workdir", wtDir, "--harness-dir", hdir, "--max-iterations", "10", "--spend", "12", "--freeze", "frozen.txt", "--json"}, &buf); err != nil {
		t.Fatalf("autoresearch prepare: %v", err)
	}
	var prepDoc struct {
		ManifestPath string               `json:"manifest_path"`
		Manifest     AutoresearchManifest `json:"manifest"`
	}
	if err := json.Unmarshal(buf.Bytes(), &prepDoc); err != nil {
		t.Fatalf("decode prepare json: %v\n%s", err, buf.String())
	}
	if prepDoc.Manifest.MaxIterations != 10 || prepDoc.Manifest.FrozenFileHashes["frozen.txt"] == "" {
		t.Fatalf("unexpected prepared manifest: %+v", prepDoc.Manifest)
	}
	buf.Reset()
	if err := autoresearchCmd(cfg, []string{"status", "ar-cli"}, &buf); err != nil || !strings.Contains(buf.String(), "max_iterations: 10") {
		t.Fatalf("autoresearch status: err=%v out=%q", err, buf.String())
	}
	buf.Reset()
	if err := autoresearchCmd(cfg, []string{"verify", "ar-cli", "--json"}, &buf); err != nil {
		t.Fatalf("autoresearch verify clean: %v\n%s", err, buf.String())
	}
	if err := os.WriteFile(filepath.Join(wtDir, "frozen.txt"), []byte("TAMPERED\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := autoresearchCmd(cfg, []string{"verify", "ar-cli"}, &buf); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("autoresearch verify after tamper should fail closed: err=%v", err)
	}

	// Inbox runner suppresses EventReviewNeeded while autoresearch:running is set,
	// and allows auto-trigger for finalized role:autoresearch once removed.
	item := InboxItem{
		Event: Event{
			Bead:   "ar-cli",
			Kind:   EventReviewNeeded,
			Clears: &InboxCondition{Kind: "review_needed", Bead: "ar-cli", Key: strings.Repeat("b", 40)},
		},
	}
	runningEnv := inboxRunnerEnv{
		showBead: func(id string) (Bead, error) {
			return Bead{ID: id, Status: StatusInProgress, Labels: []string{"role:autoresearch", reviewRequiredLabel, autoresearchRunningLabel}}, nil
		},
	}
	if el, reason := evaluateReviewItemEligibility(cfg, runningEnv, item); el != nil || reason != "autoresearch_running" {
		t.Fatalf("running inbox review eligibility = (%+v, %q), want (nil, autoresearch_running)", el, reason)
	}
	finalizedEnv := inboxRunnerEnv{
		showBead: func(id string) (Bead, error) {
			return Bead{ID: id, Status: StatusInProgress, Labels: []string{"role:autoresearch", reviewRequiredLabel}}, nil
		},
	}
	if el, reason := evaluateReviewItemEligibility(cfg, finalizedEnv, item); el == nil || !el.AutoTrigger || reason != "" {
		t.Fatalf("finalized inbox review eligibility = (%+v, %q), want AutoTrigger=true", el, reason)
	}
}

func TestPiAutoresearchNodeExtensionGuards(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	cmd := exec.Command("node", "--test", "testdata/pi-autoresearch.test.mjs")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node pi-autoresearch guard tests failed: %v\n%s", err, out)
	}
}
