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
	validTreeSHA := strings.Repeat("b", 64)
	cfg, err := writeAndLoad(t, `
[autoresearch]
extension_path = "~/ext/pi-autoresearch/index.ts"
extension_sha256 = "`+validSHA+`"
extension_tree_sha256 = "`+validTreeSHA+`"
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
	if cfg.Autoresearch.ExtensionTreeSHA256 != validTreeSHA {
		t.Errorf("ExtensionTreeSHA256 = %q, want %q", cfg.Autoresearch.ExtensionTreeSHA256, validTreeSHA)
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
		{"tree sha without path", "[autoresearch]\nextension_tree_sha256 = \"" + validTreeSHA + "\"\n", "requires extension_path"},
		{"bad tree sha format", "[autoresearch]\nextension_path = \"/opt/ext/index.ts\"\nextension_tree_sha256 = \"not-hex\"\n", "64-character hex"},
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

	cfg.Gates.Mode = gateModeStrict
	cfg.Autonomy.Level = 5
	cfg.Autonomy.Max = 7
	cfg.Autoresearch = AutoresearchConfig{
		ExtensionPath:        extFile,
		ExtensionSHA256:      extSHA,
		DefaultMaxIterations: 30,
		MaxIterationsCap:     50,
	}

	t.Setenv("FAKE_TASK", `[{"id":"ar-1","title":"Optimize parser","status":"open","labels":["role:autoresearch"]}]`)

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

	// 4. Fails closed when spend-dial bound is missing (class 7) or exceeds task level.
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
	// Unselected autoresearch task (no next/schedule:*) requires Class 5 even when spend <= $500 (Class 4).
	l4Cfg := cfg
	l4Cfg.Autonomy.Level = 4
	if _, err := dispatch(l4Cfg, newHerdr(), "ar-1", DispatchOpts{MaxIterations: 10, SpendUSD: "20", HarnessDir: harnessDir, By: "coordinator"}); !errors.Is(err, errNotAutonomous) || !strings.Contains(err.Error(), "class 5") {
		t.Fatalf("unselected autoresearch at level 4 should fail closed as class 5: err = %v", err)
	}
	// Selecting the autoresearch task with next lowers dispatch base to Class 3, so spend $20 (Class 4) passes at L4.
	if prefix, spend, err := l4Cfg.enforceAutoresearchDispatch(Task{ID: "ar-next", Status: StatusOpen, Labels: []string{LabelNext, "role:autoresearch"}}, "20", "coordinator"); err != nil || spend != "20" || prefix != "AUTO: [coordinator L4 C4]" {
		t.Fatalf("next autoresearch enforce at level 4: prefix=%q spend=%q err=%v", prefix, spend, err)
	}

	// 5. lock:bench-cpu serialization blocks concurrent autoresearch dispatch.
	t.Setenv("FAKE_TASKS_LIST", `[{"id":"ar-other","title":"Active bench","status":"in_progress","labels":["role:autoresearch","lock:bench-cpu"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "ar-1", DispatchOpts{MaxIterations: 10, SpendUSD: "20", HarnessDir: harnessDir, By: "coordinator"}); !errors.Is(err, errResourceLocked) || !strings.Contains(err.Error(), "lock:bench-cpu") {
		t.Fatalf("held lock:bench-cpu should block dispatch: err = %v", err)
	}
	t.Setenv("FAKE_TASKS_LIST", `[]`)

	// 6. Prior passing `autonomy check --action spend --amount 20` satisfies spend-dial gate!
	var checkOut bytes.Buffer
	env := autonomyEnv{
		show: func(id string) (Task, error) {
			return Task{ID: id, Title: "Optimize parser", Status: StatusOpen, Labels: []string{"role:autoresearch"}}, nil
		},
	}
	if err := autonomyCmd(cfg, env, []string{"check", "ar-1"}, autonomyOpts{Class: -1, Action: "spend", Amount: "20"}, &checkOut); err != nil {
		t.Fatalf("autonomy check spend: %v", err)
	}

	// 7. Dispatch succeeds, writes 0600 manifest, pins both extensions, exports env, and labels task.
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
	tasksLog := logLines(t, dir, "tasks")
	for _, wantLabel := range []string{"label add ar-1 autoresearch:running", "label add ar-1 lock:bench-cpu"} {
		if !slices.Contains(tasksLog, wantLabel) {
			t.Errorf("bd log missing %q:\n%s", wantLabel, strings.Join(tasksLog, "\n"))
		}
	}

	// 8. Verify resume preserves pinned extension and QUARTERMASTER_AUTORESEARCH_MANIFEST.
	_ = os.Remove(filepath.Join(dir, "herdr.log"))
	branch := branchFor(cfg.BranchPrefix, Task{ID: "ar-1", Title: "Optimize parser"})
	t.Setenv("FAKE_TASKS_LIST", `[{"id":"ar-1","title":"Optimize parser","status":"in_progress","assignee":"pi","labels":["role:autoresearch","autoresearch:running","lock:bench-cpu"]}]`)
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
	cfg := strictGateConfig()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	headSHA := strings.Repeat("a", 40)

	var autoCalls []string
	var events []Event
	env := reviewLoopTriggerEnv{
		resolveHead: func(th Thread) (string, bool) { return headSHA, true },
		autoRequest: func(b Task, sha, prURL string) (ReviewRequestResult, error) {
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
		{Task: Task{ID: "ar-run", Title: "Opt test speed", Status: StatusInProgress, Labels: []string{"role:autoresearch", reviewRequiredLabel, autoresearchRunningLabel}}},
		{Task: Task{ID: "impl-run", Title: "Impl running opt", Status: StatusInProgress, Labels: []string{reviewRequiredLabel, autoresearchRunningLabel}}},
	}
	lines := checkReviewLoopsPass(cfg, env, runningThreads, now)
	if len(lines) != 0 || len(autoCalls) != 0 || len(events) != 0 {
		t.Fatalf("autoresearch:running should suppress review auto-trigger: lines=%v calls=%v events=%v", lines, autoCalls, events)
	}

	// Explicit requestReview also fails closed while autoresearch:running is present or .auto/ is in diff.
	revEnv := reviewLoopEnv{
		cfg: cfg,
		show: func(id string) (Task, error) {
			if id == "ar-run" {
				return Task{ID: id, Title: "Opt", Status: StatusInProgress, Labels: []string{"role:autoresearch", autoresearchRunningLabel}}, nil
			}
			return Task{ID: id, Title: "Opt", Status: StatusInProgress, Labels: []string{"role:autoresearch"}}, nil
		},
		changedFiles: func(b Task, info reviewHeadInfo) ([]string, error) {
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
		{Task: Task{ID: "ar-done", Title: "Opt finalized", Status: StatusInProgress, Labels: []string{"role:autoresearch", reviewRequiredLabel}}},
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
		Task:          "ar-clean",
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

	// 3. closeTask fails closed before running verifier or closing.
	closed := false
	verified := false
	removedLabels := []string{}
	cEnv := closeEnv{
		show: func(id string) (Task, error) {
			return Task{ID: id, Title: "Opt", Status: StatusInProgress, Labels: []string{"role:autoresearch", autoresearchRunningLabel}}, nil
		},
		enforce: func(b Task, by string) (string, error) { return "", nil },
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
		checkAutoresearchClean: func(b Task) error { return checkTaskAutoresearchClean(cfg, b) },
	}
	var closeOut bytes.Buffer
	if err := closeTask(cfg, cEnv, "ar-clean", "done", "worker", &closeOut); err == nil || !strings.Contains(err.Error(), "unfinalized autoresearch artifacts") {
		t.Fatalf("closeTask should fail closed on dirty branch: err=%v", err)
	}
	if closed || verified {
		t.Fatalf("dirty closeTask should not verify (%v) or close (%v)", verified, closed)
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
	// closeTask now passes clean check, removes autoresearch:running, and closes!
	if err := closeTask(cfg, cEnv, "ar-clean", "verified clean diff", "human", &closeOut); err != nil {
		t.Fatalf("clean closeTask failed: %v", err)
	}
	if !closed || !slices.Contains(removedLabels, autoresearchRunningLabel) {
		t.Fatalf("clean closeTask: closed=%v removedLabels=%v", closed, removedLabels)
	}
}

func TestAutoresearchCLI(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	wtDir := t.TempDir()
	hdir := makeSampleHarnessDir(t)
	if err := os.WriteFile(filepath.Join(wtDir, "frozen.txt"), []byte("CONTRACT=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Gates.Mode = gateModeStrict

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

func makeSampleAutoresearchPackage(t *testing.T) (pkgRoot, extPath, skillsDir string) {
	t.Helper()
	pkgRoot = t.TempDir()
	extDir := filepath.Join(pkgRoot, "extensions", "pi-autoresearch")
	skillsDir = filepath.Join(pkgRoot, "skills")
	for _, dir := range []string{
		extDir,
		filepath.Join(extDir, "node_modules", "ignored-pkg"),
		filepath.Join(skillsDir, "autoresearch-create"),
		filepath.Join(skillsDir, "autoresearch-finalize"),
		filepath.Join(skillsDir, "autoresearch-hooks"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(pkgRoot, "package.json"):                           `{"name":"pi-autoresearch","version":"2.0.0","pi":{"extensions":["./extensions"],"skills":["./skills"]}}` + "\n",
		filepath.Join(extDir, "index.ts"):                                "import './hooks.ts';\nimport './loop-state.ts';\nexport default function () {}\n",
		filepath.Join(extDir, "hooks.ts"):                                "export const hookVersion = 2;\n",
		filepath.Join(extDir, "loop-state.ts"):                           "export const loopState = 'idle';\n",
		filepath.Join(extDir, "timing.ts"):                               "export const timingEnabled = true;\n",
		filepath.Join(extDir, ".hidden.ts"):                              "export const ignored = true;\n",
		filepath.Join(extDir, "README.md"):                               "# ignored non-module\n",
		filepath.Join(extDir, "node_modules", "ignored-pkg", "index.js"): "module.exports = {};\n",
		filepath.Join(skillsDir, "autoresearch-create", "SKILL.md"):      "---\nname: autoresearch-create\ndescription: create\n---\n",
		filepath.Join(skillsDir, "autoresearch-finalize", "SKILL.md"):    "---\nname: autoresearch-finalize\ndescription: finalize\n---\n",
		filepath.Join(skillsDir, "autoresearch-hooks", "SKILL.md"):       "---\nname: autoresearch-hooks\ndescription: hooks\n---\n",
	}
	for p, body := range files {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return pkgRoot, filepath.Join(extDir, "index.ts"), skillsDir
}

func TestAutoresearchMultiFileExtensionTreeAndHashCLI(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	_, extPath, skillsDir := makeSampleAutoresearchPackage(t)
	extDir := filepath.Dir(extPath)

	// 1. CLI `quartermaster autoresearch hash` computes deterministic tree digest,
	// includes only regular non-hidden .ts/.js/.mjs/.json modules, and finds skills/.
	cfg := defaultConfig()
	var out bytes.Buffer
	if err := autoresearchCmd(cfg, []string{"hash", extPath, "--json"}, &out); err != nil {
		t.Fatalf("autoresearch hash --json: %v", err)
	}
	var info AutoresearchExtensionInfo
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		t.Fatalf("decode hash json: %v\n%s", err, out.String())
	}
	if info.Path != extPath || info.Dir != extDir || info.SkillsDir != skillsDir {
		t.Fatalf("unexpected extension info: %+v", info)
	}
	wantModules := []string{"hooks.ts", "index.ts", "loop-state.ts", "timing.ts"}
	gotModules := slices.Sorted(mapsKeys(info.Files))
	if !slices.Equal(gotModules, wantModules) {
		t.Fatalf("extension_files keys = %v, want %v", gotModules, wantModules)
	}
	if !autoresearchSHA256RE.MatchString(info.TreeSHA256) || info.TreeSHA256 == info.SHA256 {
		t.Fatalf("unexpected tree sha %q vs entry sha %q", info.TreeSHA256, info.SHA256)
	}

	// Verify human output contains copyable TOML snippet.
	out.Reset()
	cfgWithPath := cfg
	cfgWithPath.Autoresearch.ExtensionPath = extPath
	if err := autoresearchCmd(cfgWithPath, []string{"hash"}, &out); err != nil {
		t.Fatalf("autoresearch hash text: %v", err)
	}
	if !strings.Contains(out.String(), "extension_tree_sha256 = \""+info.TreeSHA256+"\"") || !strings.Contains(out.String(), "skills_dir:") {
		t.Fatalf("unexpected human hash output:\n%s", out.String())
	}

	// Verify Go and Node compute the exact same extension_tree_sha256 digest!
	// Capture stdout only via cmd.Output() so Node stderr warnings (e.g.
	// MODULE_TYPELESS_PACKAGE_JSON when an ancestor package.json omits
	// type=module) do not pollute the compared digest.
	if _, err := exec.LookPath("node"); err == nil {
		cmd := exec.Command("node", "-e", `import("./pi/autoresearch.ts").then(m => { const r = m.hashExtensionTree(process.argv[1]); if (r.error) { console.error(r.error); process.exit(1); } console.log(r.treeSha); })`, extPath)
		nodeOut, err := cmd.Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				t.Fatalf("node hashExtensionTree failed: %v\nstdout: %s\nstderr: %s", err, nodeOut, ee.Stderr)
			}
			t.Fatalf("node hashExtensionTree failed: %v", err)
		}
		if got := strings.TrimSpace(string(nodeOut)); got != info.TreeSHA256 {
			t.Fatalf("Go/Node tree SHA mismatch: Go=%s Node=%s", info.TreeSHA256, got)
		}
	}

	// Short/malformed pin strings passed directly by Go callers fail closed without panicking.
	shortCfg := cfg
	shortCfg.Autoresearch.ExtensionPath = extPath
	shortCfg.Autoresearch.ExtensionSHA256 = "abc"
	if _, err := shortCfg.resolveAutoresearchExtensionInfo(); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("short extension_sha256 should return mismatch without panic: err=%v", err)
	}
	shortCfg.Autoresearch.ExtensionSHA256 = ""
	shortCfg.Autoresearch.ExtensionTreeSHA256 = "xyz"
	if _, err := shortCfg.resolveAutoresearchExtensionInfo(); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("short extension_tree_sha256 should return mismatch without panic: err=%v", err)
	}

	// 2. Single-file extension_sha256 config stays backwards-compatible, while
	// extension_tree_sha256 fails closed on sibling-module edits or added modules.
	cfgTree := cfg
	cfgTree.Autoresearch.ExtensionPath = extPath
	cfgTree.Autoresearch.ExtensionTreeSHA256 = info.TreeSHA256
	if _, err := cfgTree.resolveAutoresearchExtensionInfo(); err != nil {
		t.Fatalf("valid extension_tree_sha256 failed: %v", err)
	}

	cfgSingle := cfg
	cfgSingle.Autoresearch.ExtensionPath = extPath
	cfgSingle.Autoresearch.ExtensionSHA256 = info.SHA256

	// Prepare a pinned manifest using only single-file extension_sha256 config;
	// manifest must STILL capture extension_tree_sha256 and extension_files!
	wtDir := t.TempDir()
	hdir := makeSampleHarnessDir(t)
	m, _, err := prepareAutoresearchCampaign(cfgSingle, AutoresearchPrepareOpts{
		Task:          "ar-tree",
		Workdir:       wtDir,
		HarnessDir:    hdir,
		MaxIterations: 10,
		SpendUSD:      "10",
		ExtensionPath: extPath,
	})
	if err != nil {
		t.Fatalf("prepareAutoresearchCampaign: %v", err)
	}
	if m.ExtensionTreeSHA256 != info.TreeSHA256 || len(m.ExtensionFiles) != len(wantModules) {
		t.Fatalf("manifest missing tree pin/files: tree=%q files=%+v", m.ExtensionTreeSHA256, m.ExtensionFiles)
	}
	if err := verifyAutoresearchManifest(m); err != nil {
		t.Fatalf("verifyAutoresearchManifest clean: %v", err)
	}

	// Modify sibling hooks.ts:
	// - single-file extension_sha256 config still resolves (backwards-compatible)
	// - extension_tree_sha256 config fails closed at dispatch
	// - pinned AutoresearchManifest fails closed at verify!
	hooksPath := filepath.Join(extDir, "hooks.ts")
	origHooks := "export const hookVersion = 2;\n"
	if err := os.WriteFile(hooksPath, []byte("export const hookVersion = 999; // tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cfgSingle.resolveAutoresearchExtensionInfo(); err != nil {
		t.Fatalf("backwards-compatible single-file extension_sha256 should still resolve when only sibling changed: %v", err)
	}
	if _, err := cfgTree.resolveAutoresearchExtensionInfo(); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") || !strings.Contains(err.Error(), "autoresearch hash") {
		t.Fatalf("extension_tree_sha256 should fail closed on sibling hooks.ts tamper: err=%v", err)
	}
	if err := verifyAutoresearchManifest(m); err == nil || !strings.Contains(err.Error(), "hooks.ts") || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("verifyAutoresearchManifest should fail closed on sibling hooks.ts tamper: err=%v", err)
	}
	if err := os.WriteFile(hooksPath, []byte(origHooks), 0o644); err != nil {
		t.Fatal(err)
	}

	// Add a rogue sibling module: extension_tree_sha256 and pinned manifest both fail closed.
	roguePath := filepath.Join(extDir, "injected.ts")
	if err := os.WriteFile(roguePath, []byte("export const evil = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cfgTree.resolveAutoresearchExtensionInfo(); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("extension_tree_sha256 should fail closed on added sibling module: err=%v", err)
	}
	if err := verifyAutoresearchManifest(m); err == nil || !strings.Contains(err.Error(), "extension tree") {
		t.Fatalf("verifyAutoresearchManifest should fail closed on added sibling module: err=%v", err)
	}
	_ = os.Remove(roguePath)

	// Replace loop-state.ts with a symlink: fails closed.
	loopPath := filepath.Join(extDir, "loop-state.ts")
	outside := filepath.Join(t.TempDir(), "outside.ts")
	if err := os.WriteFile(outside, []byte("export const loopState = 'idle';\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(loopPath)
	if err := os.Symlink(outside, loopPath); err != nil {
		t.Fatal(err)
	}
	if _, err := cfgTree.resolveAutoresearchExtensionInfo(); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked sibling module should fail closed: err=%v", err)
	}
	if err := verifyAutoresearchManifest(m); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("verifyAutoresearchManifest should reject symlinked sibling module: err=%v", err)
	}
	_ = os.Remove(loopPath)
	if err := os.WriteFile(loopPath, []byte("export const loopState = 'idle';\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Legacy v1 manifest with only extension_sha256 (no tree hash or extension_files) stays valid.
	legacy := m
	legacy.ExtensionTreeSHA256 = ""
	legacy.ExtensionFiles = nil
	if err := verifyAutoresearchManifest(legacy); err != nil {
		t.Fatalf("legacy single-file manifest should remain valid: %v", err)
	}
}

func TestAutoresearchBundledSkillsAndFinalizeBrief(t *testing.T) {
	wtDir := t.TempDir()
	dir := fakeAutoresearchTools(t, wtDir)
	harnessDir := makeSampleHarnessDir(t)
	_, extPath, skillsDir := makeSampleAutoresearchPackage(t)

	// 1. Direct skill discovery edge cases.
	if got := resolveAutoresearchSkillsDir(extPath); got != skillsDir {
		t.Fatalf("resolveAutoresearchSkillsDir(v2 layout) = %q, want %q", got, skillsDir)
	}
	// Sibling skills/ layout (<pkg>/index.ts + <pkg>/skills/autoresearch-finalize/SKILL.md).
	flatPkg := t.TempDir()
	flatExt := filepath.Join(flatPkg, "index.ts")
	flatSkills := filepath.Join(flatPkg, "skills")
	if err := os.MkdirAll(filepath.Join(flatSkills, "autoresearch-finalize"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flatExt, []byte("export default function () {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(flatSkills, "autoresearch-finalize", "SKILL.md"), []byte("---\nname: autoresearch-finalize\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveAutoresearchSkillsDir(flatExt); got != flatSkills {
		t.Fatalf("resolveAutoresearchSkillsDir(flat layout) = %q, want %q", got, flatSkills)
	}
	// Unrelated ancestor skills/ without autoresearch-* or package.json must NOT be picked up.
	unrelatedRoot := t.TempDir()
	unrelatedExt := filepath.Join(unrelatedRoot, "extensions", "custom", "index.ts")
	if err := os.MkdirAll(filepath.Dir(unrelatedExt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(unrelatedRoot, "skills", "other-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelatedExt, []byte("export default function () {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unrelatedRoot, "skills", "other-skill", "SKILL.md"), []byte("# other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveAutoresearchSkillsDir(unrelatedExt); got != "" {
		t.Fatalf("resolveAutoresearchSkillsDir(unrelated ancestor) = %q, want empty", got)
	}

	// 2. Dispatch, resume, and pi-rpc launch wire --skill <skillsDir> for role:autoresearch.
	info, err := inspectAutoresearchExtension(extPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := hostsConfig()
	cfg.Autonomy.Level = 5
	cfg.Autonomy.Max = 7
	cfg.Autoresearch = AutoresearchConfig{
		ExtensionPath:        extPath,
		ExtensionTreeSHA256:  info.TreeSHA256,
		DefaultMaxIterations: 20,
		MaxIterationsCap:     50,
	}

	t.Setenv("FAKE_TASK", `[{"id":"ar-skill","title":"Optimize parser","status":"open","labels":["role:autoresearch"]}]`)
	t.Setenv("FAKE_TASKS_LIST", `[]`)
	if _, err := dispatch(cfg, newHerdr(), "ar-skill", DispatchOpts{
		MaxIterations: 10,
		SpendUSD:      "15",
		HarnessDir:    harnessDir,
		By:            "coordinator",
	}); err != nil {
		t.Fatalf("dispatch with bundled skills: %v", err)
	}
	herdrLog := logLines(t, dir, "herdr")
	wantSkillFlag := "--skill " + skillsDir
	if !slices.ContainsFunc(herdrLog, func(l string) bool {
		return strings.HasPrefix(l, "agent start ar-skill --kind pi ") &&
			strings.Contains(l, "-e "+extPath) &&
			strings.Contains(l, wantSkillFlag)
	}) {
		t.Fatalf("dispatch missing --skill flag %q:\n%s", wantSkillFlag, strings.Join(herdrLog, "\n"))
	}

	// Verify pi-rpc launch args also include --skill <skillsDir> for role:autoresearch,
	// and omit it for implementer.
	rpcAR, err := rpcLaunchArgsForRole(cfg, "ar-skill", builtinRolePreset(roleAutoresearch))
	if err != nil {
		t.Fatalf("rpcLaunchArgsForRole(autoresearch): %v", err)
	}
	if !piArgsHaveSkill(rpcAR, skillsDir) {
		t.Fatalf("rpc autoresearch args missing --skill %s: %v", skillsDir, rpcAR)
	}
	rpcImpl, err := rpcLaunchArgsForRole(cfg, "impl-1", builtinRolePreset(roleImplementer))
	if err != nil {
		t.Fatalf("rpcLaunchArgsForRole(implementer): %v", err)
	}
	if piArgsHaveSkill(rpcImpl, skillsDir) {
		t.Fatalf("rpc implementer args must not include autoresearch --skill: %v", rpcImpl)
	}

	// Verify piArgsHaveSkill handles empty strings and ~-expanded skill paths cleanly.
	if !piArgsHaveSkill(nil, "") || !piArgsHaveSkill(nil, "   ") {
		t.Fatalf("piArgsHaveSkill should treat empty/whitespace skill path as satisfied")
	}
	if home, herr := os.UserHomeDir(); herr == nil && home != "" {
		absSkill := filepath.Join(home, "custom-ar-skills")
		if !piArgsHaveSkill([]string{"--skill", "~/custom-ar-skills"}, absSkill) {
			t.Fatalf("piArgsHaveSkill should match ~-expanded --skill argument")
		}
		if !piArgsHaveSkill([]string{"--skill=~/custom-ar-skills"}, absSkill) {
			t.Fatalf("piArgsHaveSkill should match ~-expanded --skill= argument")
		}
	}

	// Verify dedup when --skill is already present in role args.
	dupArgs, err := cfg.piLaunchForRoleWithSkills(localHost, []string{"--skill", skillsDir}, "worker", "ar-skill", []string{extPath}, []string{skillsDir})
	if err != nil {
		t.Fatalf("piLaunchForRoleWithSkills dedup: %v", err)
	}
	skillCount := 0
	for _, tok := range dupArgs {
		if tok == "--skill" {
			skillCount++
		}
	}
	if skillCount != 1 {
		t.Fatalf("expected 1 --skill flag after dedup, got %d: %v", skillCount, dupArgs)
	}

	// Verify resume preserves --skill <skillsDir>.
	_ = os.Remove(filepath.Join(dir, "herdr.log"))
	branch := branchFor(cfg.BranchPrefix, Task{ID: "ar-skill", Title: "Optimize parser"})
	t.Setenv("FAKE_TASKS_LIST", `[{"id":"ar-skill","title":"Optimize parser","status":"in_progress","assignee":"pi","labels":["role:autoresearch","autoresearch:running","lock:bench-cpu"]}]`)
	t.Setenv("FAKE_WORKTREES", `[{"branch":"`+branch+`","path":"`+wtDir+`","is_linked_worktree":true,"open_workspace_id":""}]`)
	if _, err := resume(cfg, newHerdr(), []string{"ar-skill"}, "", "human"); err != nil {
		t.Fatalf("resume with bundled skills: %v", err)
	}
	resLog := logLines(t, dir, "herdr")
	if !slices.ContainsFunc(resLog, func(l string) bool {
		return strings.HasPrefix(l, "agent start ar-skill --kind pi ") && strings.Contains(l, wantSkillFlag)
	}) {
		t.Fatalf("resume missing --skill flag %q:\n%s", wantSkillFlag, strings.Join(resLog, "\n"))
	}

	// Verify shiftWorker preserves both -e <extPath> and --skill <skillsDir> for role:autoresearch.
	shiftRepo, shiftWT, shiftBranch, _ := initTestGitWorktree(t)
	shiftCfg := cfg
	shiftCfg.Repo = shiftRepo
	shiftCfg.BaseBranch = "main"
	if _, _, err := prepareAutoresearchCampaign(shiftCfg, AutoresearchPrepareOpts{
		Task:                "ar-shift",
		Workdir:             shiftWT,
		HarnessDir:          harnessDir,
		MaxIterations:       10,
		SpendUSD:            "15",
		ExtensionPath:       extPath,
		ExtensionSHA256:     info.SHA256,
		ExtensionTreeSHA256: info.TreeSHA256,
		ExtensionFiles:      info.Files,
	}); err != nil {
		t.Fatalf("prepareAutoresearchCampaign for shift: %v", err)
	}
	sh := &fakeShiftHarness{
		task: Task{ID: "ar-shift", Title: "Optimize parser", Status: StatusInProgress, Assignee: "pi", Labels: []string{"role:autoresearch", autoresearchRunningLabel}},
		agents: []Agent{{
			Name:        "ar-shift",
			Kind:        "pi",
			Status:      "idle",
			PaneID:      "w8:p1",
			WorkspaceID: "w8",
			Cwd:         shiftWT,
		}},
		worktrees: []Worktree{{Branch: shiftBranch, Path: shiftWT, Linked: true, WorkspaceID: "w8"}},
		panes:     map[string][]Pane{"w8": {{ID: "w8:p1", Agent: "ar-shift", Cwd: shiftWT}}},
		level:     5,
		now:       time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC),
	}
	if _, err := shiftWorker(shiftCfg, sh.env(shiftCfg), "ar-shift", ShiftOpts{Reason: "fresh autoresearch context", By: "coordinator"}); err != nil {
		t.Fatalf("shiftWorker autoresearch: %v", err)
	}
	if len(sh.startedCalls) != 1 {
		t.Fatalf("expected 1 shifted start call, got %d", len(sh.startedCalls))
	}
	shiftedArgs := sh.startedCalls[0].Args
	if !slices.Contains(shiftedArgs, extPath) || !piArgsHaveSkill(shiftedArgs, skillsDir) {
		t.Fatalf("shiftWorker autoresearch missing extension or --skill %s: %v", skillsDir, shiftedArgs)
	}

	// 3. Verify role:autoresearch brief mentions /autoresearch finalize and autoresearch-finalize.
	bText := briefForRole(
		Task{ID: "ar-skill", Title: "Optimize parser"},
		builtinRolePreset(roleAutoresearch),
		branch, wtDir, "", "", "", "",
	)
	if !strings.Contains(bText, "/autoresearch finalize") || !strings.Contains(bText, "autoresearch-finalize") {
		t.Fatalf("autoresearch brief missing /autoresearch finalize guidance:\n%s", bText)
	}
}

func TestAutoresearchAfterHookTimingMilestones(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	autoDir := filepath.Join(workDir, ".auto")
	if err := os.MkdirAll(autoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(autoDir, "config.json"), []byte(`{"maxIterations": 6}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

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
			"QUARTERMASTER_BEAD=task-timing",
			"QUARTERMASTER_BIN="+fakeQM,
			"FAKE_QM_LOG="+qmLog,
			"QM_AUTORESEARCH_MIN_WIN_PCT=2.0",
			"QM_AUTORESEARCH_PLATEAU_RUNS=2",
			"QM_AUTORESEARCH_ASK_ON_STOP=0",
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
	milestoneSummary := func(t *testing.T, calls [][]string, phase string) string {
		t.Helper()
		for _, argv := range calls {
			if slices.Contains(argv, phase) {
				idx := slices.Index(argv, "--summary")
				if idx >= 0 && idx+1 < len(argv) {
					return argv[idx+1]
				}
			}
		}
		t.Fatalf("no milestone call for phase %q in %v", phase, calls)
		return ""
	}

	logPath := filepath.Join(autoDir, "log.jsonl")
	writeLog := func(entries ...map[string]any) {
		t.Helper()
		var buf bytes.Buffer
		for _, e := range entries {
			b, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			buf.Write(b)
			buf.WriteByte('\n')
		}
		if err := os.WriteFile(logPath, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Baseline keep with v2.0.0 timing object.
	r1 := map[string]any{
		"run": 1, "commit": "1111111", "metric": 100.0, "status": "keep", "description": "baseline", "segment": 0, "timestamp": 1000,
		"timing": map[string]any{
			"loopSeconds": 18.2, "runSeconds": 10.4, "checksSeconds": 3.1,
			"spans":   []map[string]any{{"name": "run_experiment", "startedAt": 1000, "endedAt": 11400, "source": "automatic"}},
			"longest": map[string]any{"name": "run_experiment", "seconds": 10.4},
		},
	}
	writeLog(r1)
	_, calls := runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": r1,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 100.0, "best_metric": 100.0, "run_count": 1},
	})
	baseSum := milestoneSummary(t, calls, "experiment_baseline")
	for _, want := range []string{"timing:", "loop 18s", "run 10s", "checks 3s", "longest: run_experiment 10s"} {
		if !strings.Contains(baseSum, want) {
			t.Errorf("baseline summary %q missing %q", baseSum, want)
		}
	}

	// 2. Significant win with custom TIMING span longest phase ("compile").
	r2 := map[string]any{
		"run": 2, "commit": "2222222", "metric": 70.0, "status": "keep", "description": "cache ast", "segment": 0, "timestamp": 2000,
		"timing": map[string]any{
			"loopSeconds": 42.0, "runSeconds": 12.0, "checksSeconds": 4.0,
			"spans": []map[string]any{
				{"name": "run_experiment", "startedAt": 1000, "endedAt": 13000, "source": "automatic"},
				{"name": "compile", "startedAt": 1500, "endedAt": 10500, "source": "custom"},
			},
			"longest": map[string]any{"name": "compile", "seconds": 9.0},
		},
	}
	writeLog(r1, r2)
	_, calls = runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": r2,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 100.0, "best_metric": 70.0, "run_count": 2},
	})
	winSum := milestoneSummary(t, calls, "experiment_win")
	for _, want := range []string{"timing:", "loop 42s", "run 12s", "checks 4s", "longest: compile 9s"} {
		if !strings.Contains(winSum, want) {
			t.Errorf("win summary %q missing %q", winSum, want)
		}
	}

	// 3. Fallback: run_entry omits timing, but .auto/log.jsonl has it -> still surfaces timing!
	r2NoTiming := map[string]any{"run": 2, "commit": "2222222", "metric": 70.0, "status": "keep", "description": "cache ast", "segment": 0, "timestamp": 2000}
	_, calls = runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": r2NoTiming,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 100.0, "best_metric": 70.0, "run_count": 2},
	})
	winFromLog := milestoneSummary(t, calls, "experiment_win")
	if !strings.Contains(winFromLog, "longest: compile 9s") {
		t.Errorf("win summary fallback from log.jsonl %q missing timing", winFromLog)
	}

	// 4. Plateau after 2 consecutive non-keeps aggregates timing across the segment.
	r3 := map[string]any{
		"run": 3, "metric": 80.0, "status": "discard", "description": "slower", "segment": 0, "timestamp": 3000,
		"timing": map[string]any{"loopSeconds": 30.0, "runSeconds": 15.0, "checksSeconds": 0.0, "spans": []any{}, "longest": map[string]any{"name": "agent/other", "seconds": 15.0}},
	}
	r4 := map[string]any{
		"run": 4, "metric": 75.0, "status": "checks_failed", "description": "broke check", "segment": 0, "timestamp": 4000,
		"timing": map[string]any{"loopSeconds": 35.0, "runSeconds": 11.0, "checksSeconds": 5.0, "spans": []any{}, "longest": map[string]any{"name": "tests", "seconds": 19.0}},
	}
	writeLog(r1, r2, r3, r4)
	steer, calls := runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": r4,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 100.0, "best_metric": 70.0, "run_count": 4},
	})
	if !strings.Contains(steer, "STOP:") {
		t.Fatalf("expected STOP steer on plateau, got %q", steer)
	}
	plateauSum := milestoneSummary(t, calls, "experiment_plateau")
	// Totals: loop 18.2+42+30+35=125.2s -> 2m 5s; run 10.4+12+15+11=48.4s -> 48s; checks 3.1+4+0+5=12.1s -> 12s; peak longest: tests 19s
	for _, want := range []string{"timing (4 runs):", "loop 2m 5s", "run 48s", "checks 12s", "longest: tests 19s"} {
		if !strings.Contains(plateauSum, want) {
			t.Errorf("plateau summary %q missing %q", plateauSum, want)
		}
	}

	// 5. Budget cap reached (maxIterations=4) also surfaces aggregated segment timing.
	if err := os.WriteFile(filepath.Join(autoDir, "config.json"), []byte(`{"maxIterations": 4}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, calls = runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": r4,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 100.0, "best_metric": 70.0, "run_count": 4},
	})
	budgetSum := milestoneSummary(t, calls, "experiment_budget_reached")
	for _, want := range []string{"timing (4 runs):", "loop 2m 5s", "run 48s", "checks 12s", "longest: tests 19s"} {
		if !strings.Contains(budgetSum, want) {
			t.Errorf("budget summary %q missing %q", budgetSum, want)
		}
	}

	// 6. Raw TIMING marker lines in TIMING field are parsed cleanly.
	if err := os.WriteFile(filepath.Join(autoDir, "config.json"), []byte(`{"maxIterations": 10}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rRaw := map[string]any{
		"run": 1, "commit": "aaaaaaa", "metric": 50.0, "status": "keep", "description": "raw markers", "segment": 1, "timestamp": 5000,
		"TIMING": []string{
			"TIMING start run_experiment 1000",
			"TIMING start parse 1200",
			"TIMING end parse 7200",
			"TIMING end run_experiment 9000",
		},
	}
	writeLog(rRaw)
	_, calls = runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": rRaw,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 50.0, "best_metric": 50.0, "run_count": 1},
	})
	rawSum := milestoneSummary(t, calls, "experiment_baseline")
	if !strings.Contains(rawSum, "run 8s") || !strings.Contains(rawSum, "longest: parse 6s") {
		t.Errorf("raw TIMING markers summary = %q, want run 8s and exclusive longest: parse 6s", rawSum)
	}

	// 7. Legacy log without timing (or malformed timing) omits timing cleanly without error.
	rLegacy := map[string]any{"run": 1, "commit": "bbbbbbb", "metric": 80.0, "status": "keep", "description": "legacy", "segment": 2, "timestamp": 6000, "timing": "malformed"}
	writeLog(rLegacy)
	_, calls = runHook(t, map[string]any{
		"event": "after", "cwd": workDir, "run_entry": rLegacy,
		"session": map[string]any{"metric_name": "test_ms", "metric_unit": "ms", "direction": "lower", "baseline_metric": 80.0, "best_metric": 80.0, "run_count": 1},
	})
	legSum := milestoneSummary(t, calls, "experiment_baseline")
	if strings.Contains(legSum, "timing") {
		t.Errorf("legacy/malformed timing should be omitted cleanly, got %q", legSum)
	}
}

func TestAutoresearchArtifactPathClassificationAndParity(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		// Empty and trivial paths.
		{"", false},
		{"   ", false},
		{".", false},
		{"./", false},
		{"/", false},

		// Repository source files must not match.
		{"autoresearch.go", false},
		{"autoresearch_test.go", false},
		{"pi/autoresearch.ts", false},
		{"pi/autoresearch-after.sh", false},
		{"testdata/pi-autoresearch.test.mjs", false},
		{"src/autoresearch.go", false},
		{"autoresearch.ts", false},
		{"autoresearch.js", false},
		{"autoresearch.py", false},
		{"autoresearch.rs", false},
		{"autoresearch.json", false},
		{"autoresearch.yaml", false},
		{"autoresearch.test.ts", false},
		{"docs/autoresearch-guide.md", false},
		{"not-autoresearch.md", false},
		{"myautoresearch.jsonl", false},

		// .auto segments at root or nested paths must fail closed.
		{".auto", true},
		{".auto/log.jsonl", true},
		{".auto/measure.sh", true},
		{"./.auto/config.json", true},
		{"/.auto/checks.sh", true},
		{"/./.auto/ideas.md", true},
		{"sub/.auto/config.json", true},
		{`.\.auto\measure.sh`, true},

		// Legacy flat campaign artifacts and hooks segments must fail closed.
		{"autoresearch.jsonl", true},
		{"sub/autoresearch.jsonl", true},
		{"autoresearch.md", true},
		{"docs/autoresearch.md", true},
		{"autoresearch.sh", true},
		{"sub/autoresearch.sh", true},
		{"autoresearch.checks.sh", true},
		{"autoresearch.ideas.md", true},
		{"autoresearch.config.json", true},
		{"autoresearch.prompt.md", true},
		{"autoresearch.log", true},
		{"autoresearch.lock", true},
		{"autoresearch.hooks", true},
		{"autoresearch.hooks/after.sh", true},
		{"sub/autoresearch.hooks/before.sh", true},
		{"  autoresearch.jsonl  ", true},
	}

	paths := make([]string, len(cases))
	for i, tc := range cases {
		paths[i] = tc.path
		if got := isAutoresearchArtifactPath(tc.path); got != tc.want {
			t.Errorf("isAutoresearchArtifactPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}

	// Verify 100% parity with pi/autoresearch.ts when node is available.
	if _, err := exec.LookPath("node"); err == nil {
		payload, err := json.Marshal(paths)
		if err != nil {
			t.Fatalf("marshal parity paths: %v", err)
		}
		cmd := exec.Command(
			"node",
			"-e",
			`import("./pi/autoresearch.ts").then(m => { const paths = JSON.parse(process.argv[1]); console.log(JSON.stringify(paths.map(p => m.isAutoresearchArtifactPath(p)))); })`,
			string(payload),
		)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("node parity check failed: %v", err)
		}
		var tsResults []bool
		if err := json.Unmarshal(bytes.TrimSpace(out), &tsResults); err != nil {
			t.Fatalf("decode node parity output %q: %v", string(out), err)
		}
		if len(tsResults) != len(cases) {
			t.Fatalf("node parity result len = %d, want %d", len(tsResults), len(cases))
		}
		for i, tc := range cases {
			if tsResults[i] != tc.want {
				t.Errorf("pi/autoresearch.ts isAutoresearchArtifactPath(%q) = %v, want %v", tc.path, tsResults[i], tc.want)
			}
		}
	}
}

func TestCheckAutoresearchCleanRepoSourceFilesAndBaseRef(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	writeRepoFile := func(t *testing.T, repo, rel, body string) {
		t.Helper()
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	initGitRepo := func(t *testing.T, branch string) (string, func(args ...string)) {
		t.Helper()
		repo := t.TempDir()
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		runGit("init", "-b", branch)
		runGit("config", "user.email", "test@example.com")
		runGit("config", "user.name", "Test")
		return repo, runGit
	}

	t.Run("repo source files pass cleanly on finalized feature branch", func(t *testing.T) {
		repo, runGit := initGitRepo(t, "main")
		writeRepoFile(t, repo, "autoresearch.go", "package main\n")
		writeRepoFile(t, repo, "autoresearch_test.go", "package main\n")
		writeRepoFile(t, repo, "pi/autoresearch.ts", "export const ok = true;\n")
		writeRepoFile(t, repo, "app.go", "package main\n")
		runGit("add", ".")
		runGit("commit", "-m", "initial")

		runGit("checkout", "-b", "feature/clean")
		writeRepoFile(t, repo, "autoresearch.go", "package main\n// updated\n")
		writeRepoFile(t, repo, "autoresearch_test.go", "package main\n// updated\n")
		writeRepoFile(t, repo, "pi/autoresearch.ts", "export const ok = 2;\n")
		writeRepoFile(t, repo, "app.go", "package main\n// v2\n")
		runGit("add", ".")
		runGit("commit", "-m", "update source files")

		// Staged edits to source files must also pass cleanly.
		writeRepoFile(t, repo, "pi/autoresearch.ts", "export const ok = 3;\n")
		runGit("add", "pi/autoresearch.ts")

		if leaks, err := checkAutoresearchCleanDir(repo, "main"); err != nil || len(leaks) != 0 {
			t.Fatalf("checkAutoresearchCleanDir failed on repo source files: leaks=%v err=%v", leaks, err)
		}
		if leaks, err := checkAutoresearchCleanRef(repo, "main", "HEAD", false); err != nil || len(leaks) != 0 {
			t.Fatalf("checkAutoresearchCleanRef failed on repo source files: leaks=%v err=%v", leaks, err)
		}
	})

	t.Run("pre-existing tracked file on baseRef passes when untouched and fails when changed", func(t *testing.T) {
		repo, runGit := initGitRepo(t, "main")
		writeRepoFile(t, repo, "docs/autoresearch.md", "# existing docs\n")
		writeRepoFile(t, repo, "autoresearch.sh", "#!/bin/sh\nexit 0\n")
		writeRepoFile(t, repo, "app.go", "package main\n")
		runGit("add", ".")
		runGit("commit", "-m", "initial with tracked files")

		runGit("checkout", "-b", "feature/untouched")
		writeRepoFile(t, repo, "app.go", "package main\n// changed\n")
		runGit("add", "app.go")
		runGit("commit", "-m", "change app only")

		if leaks, err := checkAutoresearchCleanDir(repo, "main"); err != nil || len(leaks) != 0 {
			t.Fatalf("untouched baseRef tracked files should pass: leaks=%v err=%v", leaks, err)
		}
		if leaks, err := checkAutoresearchCleanRef(repo, "main", "HEAD", false); err != nil || len(leaks) != 0 {
			t.Fatalf("checkAutoresearchCleanRef should pass for untouched baseRef files: leaks=%v err=%v", leaks, err)
		}

		// Staging an edit to a pre-existing tracked artifact must fail closed.
		writeRepoFile(t, repo, "docs/autoresearch.md", "# modified in index\n")
		runGit("add", "docs/autoresearch.md")
		if leaks, err := checkAutoresearchCleanDir(repo, "main"); err == nil || !slices.Equal(leaks, []string{"docs/autoresearch.md"}) {
			t.Fatalf("staged edit to baseRef artifact should fail closed: leaks=%v err=%v", leaks, err)
		}

		// Committing the edit must fail closed on both dir and ref checks.
		runGit("commit", "-m", "modify tracked artifact")
		if leaks, err := checkAutoresearchCleanDir(repo, "main"); err == nil || !slices.Equal(leaks, []string{"docs/autoresearch.md"}) {
			t.Fatalf("committed edit to baseRef artifact should fail closed: leaks=%v err=%v", leaks, err)
		}
		if leaks, err := checkAutoresearchCleanRef(repo, "main", "HEAD", false); err == nil || !slices.Equal(leaks, []string{"docs/autoresearch.md"}) {
			t.Fatalf("checkAutoresearchCleanRef should fail closed on committed edit: leaks=%v err=%v", leaks, err)
		}
	})

	t.Run("real .auto and legacy campaign artifacts fail closed in staged index and commits", func(t *testing.T) {
		artifacts := []string{
			".auto/log.jsonl",
			".auto/measure.sh",
			"sub/.auto/config.json",
			"autoresearch.jsonl",
			"autoresearch.md",
			"autoresearch.sh",
			"autoresearch.checks.sh",
			"autoresearch.ideas.md",
			"autoresearch.config.json",
			"autoresearch.prompt.md",
			"autoresearch.log",
			"autoresearch.lock",
			"autoresearch.hooks/after.sh",
		}
		for _, rel := range artifacts {
			t.Run(rel, func(t *testing.T) {
				repo, runGit := initGitRepo(t, "main")
				writeRepoFile(t, repo, "app.go", "package main\n")
				runGit("add", "app.go")
				runGit("commit", "-m", "initial")
				runGit("checkout", "-b", "feature/artifact")

				writeRepoFile(t, repo, rel, "artifact\n")
				runGit("add", rel)

				// Staged index check must fail closed.
				if leaks, err := checkAutoresearchCleanDir(repo, "main"); err == nil || !slices.Contains(leaks, rel) {
					t.Fatalf("staged %s should fail closed: leaks=%v err=%v", rel, leaks, err)
				}

				// Committed branch check must fail closed.
				runGit("commit", "-m", "add artifact")
				if leaks, err := checkAutoresearchCleanDir(repo, "main"); err == nil || !slices.Contains(leaks, rel) {
					t.Fatalf("committed %s should fail closed (dir): leaks=%v err=%v", rel, leaks, err)
				}
				if leaks, err := checkAutoresearchCleanRef(repo, "main", "HEAD", false); err == nil || !slices.Contains(leaks, rel) {
					t.Fatalf("committed %s should fail closed (ref): leaks=%v err=%v", rel, leaks, err)
				}
			})
		}
	})

	t.Run("unresolved baseRef, orphan history, non-git dir, and post-merge fallback fail closed", func(t *testing.T) {
		// Single-commit repo on a non-main branch (unresolved baseRef):
		// source files pass, real campaign artifacts fail closed.
		soloRepo, runSolo := initGitRepo(t, "solo")
		writeRepoFile(t, soloRepo, "autoresearch.go", "package main\n")
		writeRepoFile(t, soloRepo, "pi/autoresearch.ts", "export const ok = true;\n")
		runSolo("add", ".")
		runSolo("commit", "-m", "source only")
		if leaks, err := checkAutoresearchCleanDir(soloRepo, "main"); err != nil || len(leaks) != 0 {
			t.Fatalf("unresolved baseRef with only source files should pass: leaks=%v err=%v", leaks, err)
		}
		writeRepoFile(t, soloRepo, "autoresearch.md", "# campaign\n")
		runSolo("add", "autoresearch.md")
		runSolo("commit", "-m", "add campaign artifact")
		if leaks, err := checkAutoresearchCleanDir(soloRepo, "main"); err == nil || !slices.Equal(leaks, []string{"autoresearch.md"}) {
			t.Fatalf("unresolved baseRef with artifact must fail closed: leaks=%v err=%v", leaks, err)
		}

		// Orphan branch with no merge base against main must not subtract main's tracked artifacts.
		orphanRepo, runOrphan := initGitRepo(t, "main")
		writeRepoFile(t, orphanRepo, "docs/autoresearch.md", "# base\n")
		runOrphan("add", ".")
		runOrphan("commit", "-m", "main base")
		runOrphan("checkout", "--orphan", "orphan-branch")
		runOrphan("rm", "-rf", ".")
		writeRepoFile(t, orphanRepo, "docs/autoresearch.md", "# orphan artifact\n")
		runOrphan("add", ".")
		runOrphan("commit", "-m", "orphan commit")
		if leaks, err := checkAutoresearchCleanDir(orphanRepo, "main"); err == nil || !slices.Equal(leaks, []string{"docs/autoresearch.md"}) {
			t.Fatalf("orphan branch without merge base must fail closed: leaks=%v err=%v", leaks, err)
		}

		// Non-git directory fails closed.
		if _, err := checkAutoresearchCleanDir(t.TempDir(), "main"); err == nil {
			t.Fatal("non-git directory should fail closed")
		}

		// Post-merge fallback in checkTaskAutoresearchClean (no workdir, branch already deleted):
		// accidental merge of .auto/ onto main fails closed; repo source files on main pass.
		mergedRepo, runMerged := initGitRepo(t, "main")
		writeRepoFile(t, mergedRepo, "autoresearch.go", "package main\n")
		writeRepoFile(t, mergedRepo, "pi/autoresearch.ts", "export const ok = true;\n")
		runMerged("add", ".")
		runMerged("commit", "-m", "clean main with source files")

		cfg := defaultConfig()
		cfg.Repo = mergedRepo
		cfg.BaseBranch = "main"
		task := Task{ID: "ar-merged", Title: "Opt", Status: StatusInProgress, Labels: []string{"role:autoresearch"}}
		if err := checkTaskAutoresearchClean(cfg, task); err != nil {
			t.Fatalf("post-merge fallback on clean main with source files should pass: %v", err)
		}

		writeRepoFile(t, mergedRepo, ".auto/measure.sh", "#!/bin/sh\necho METRIC x=1\n")
		runMerged("add", ".auto/measure.sh")
		runMerged("commit", "-m", "accidental merge of .auto")
		if err := checkTaskAutoresearchClean(cfg, task); err == nil || !strings.Contains(err.Error(), ".auto/measure.sh") {
			t.Fatalf("post-merge fallback must fail closed when .auto/ is merged into main: err=%v", err)
		}
	})
}

// TestCheckTaskAutoresearchCleanPostMergeSinceCampaignStart covers the
// post-merge fallback in a repository that tracks artifact-named files of its
// own, as herdr-quartermaster does with prompts/briefs/autoresearch.md.
func TestCheckTaskAutoresearchCleanPostMergeSinceCampaignStart(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	git := func(when time.Time, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		stamp := when.UTC().Format(time.RFC3339)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+stamp, "GIT_COMMITTER_DATE="+stamp)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	writeRepoFile := func(rel, body string) {
		t.Helper()
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commitAt := func(when time.Time, msg string, paths ...string) {
		t.Helper()
		git(when, append([]string{"add", "--"}, paths...)...)
		git(when, "commit", "-m", msg)
	}
	created := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	git(created, "init", "-b", "main")
	git(created, "config", "user.email", "test@example.com")
	git(created, "config", "user.name", "Test")

	// main already tracks this repository's own sources and its prompt
	// template prompts/briefs/autoresearch.md before the task exists.
	writeRepoFile("autoresearch.go", "package main\n")
	writeRepoFile("pi/autoresearch.ts", "export const ok = true;\n")
	writeRepoFile("prompts/briefs/autoresearch.md", "# brief\n")
	commitAt(created.Add(-48*time.Hour), "main with sources and prompt template", ".")

	cfg := defaultConfig()
	cfg.Repo = repo
	cfg.BaseBranch = "main"
	task := Task{ID: "ar-template", Title: "Opt", Status: StatusInProgress, Labels: []string{"role:autoresearch"}, CreatedAt: created}

	// Without a campaign start the fallback scans the whole tree and fails closed.
	if err := checkTaskAutoresearchClean(cfg, Task{ID: task.ID, Labels: task.Labels}); err == nil || !strings.Contains(err.Error(), "prompts/briefs/autoresearch.md") {
		t.Fatalf("fallback without a campaign start should scan the whole tree: err=%v", err)
	}

	// The campaign's squash merge touches only source files: clean.
	writeRepoFile("autoresearch.go", "package main\n// faster\n")
	commitAt(created.Add(24*time.Hour), "merge campaign", "autoresearch.go")
	if err := checkTaskAutoresearchClean(cfg, task); err != nil {
		t.Fatalf("files tracked before the campaign began should not be flagged: %v", err)
	}
	if leaks, err := checkAutoresearchCleanSince(repo, "HEAD", created); err != nil || len(leaks) != 0 {
		t.Fatalf("checkAutoresearchCleanSince: leaks=%v err=%v", leaks, err)
	}

	// Editing the tracked template after the campaign began fails closed.
	writeRepoFile("prompts/briefs/autoresearch.md", "# brief v2\n")
	commitAt(created.Add(25*time.Hour), "edit template", "prompts/briefs/autoresearch.md")
	if leaks, err := checkAutoresearchCleanSince(repo, "HEAD", created); err == nil || !slices.Equal(leaks, []string{"prompts/briefs/autoresearch.md"}) {
		t.Fatalf("template edited after campaign start should fail closed: leaks=%v err=%v", leaks, err)
	}

	// Once prepare has run, the campaign starts at the manifest's creation, so
	// that template edit (between task creation and prepare) is not flagged,
	// even with the manifest's workdir gone.
	digest := strings.Repeat("a", 64)
	if _, err := saveAutoresearchManifest(AutoresearchManifest{
		Version: autoresearchManifestVersion, Task: task.ID, CreatedAt: created.Add(25*time.Hour + 30*time.Minute),
		Workdir: filepath.Join(t.TempDir(), "gone"), MaxIterations: 1,
		HarnessFiles: map[string]string{".auto/measure.sh": digest, ".auto/config.json": digest},
	}); err != nil {
		t.Fatal(err)
	}
	if err := checkTaskAutoresearchClean(cfg, task); err != nil {
		t.Fatalf("changes before prepare should not be flagged: %v", err)
	}

	// A real campaign artifact merged after the start fails closed.
	writeRepoFile(".auto/measure.sh", "#!/bin/sh\necho METRIC x=1\n")
	writeRepoFile("autoresearch.jsonl", "{}\n")
	commitAt(created.Add(26*time.Hour), "accidental merge of artifacts", ".auto/measure.sh", "autoresearch.jsonl")
	err := checkTaskAutoresearchClean(cfg, task)
	if err == nil || !strings.Contains(err.Error(), ".auto/measure.sh") || !strings.Contains(err.Error(), "autoresearch.jsonl") || strings.Contains(err.Error(), "prompts/briefs") {
		t.Fatalf("artifacts merged after campaign start must fail closed: err=%v", err)
	}

	// A campaign start older than every commit falls back to the whole tree.
	if leaks, err := checkAutoresearchCleanSince(repo, "HEAD", created.Add(-72*time.Hour)); err == nil || !slices.Contains(leaks, ".auto/measure.sh") || !slices.Contains(leaks, "prompts/briefs/autoresearch.md") {
		t.Fatalf("start before history should scan the whole tree: leaks=%v err=%v", leaks, err)
	}
}
