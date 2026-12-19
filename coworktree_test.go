package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func captureCowWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	cowTestMu.Lock()
	prev := cowWarnWriter
	cowWarnWriter = &buf
	cowTestMu.Unlock()
	t.Cleanup(func() {
		cowTestMu.Lock()
		cowWarnWriter = prev
		cowTestMu.Unlock()
	})
	return &buf
}

func stubCowLookPath(t *testing.T, fn func(string) (string, error)) {
	t.Helper()
	cowTestMu.Lock()
	prev := cowLookPath
	cowLookPath = fn
	cowTestMu.Unlock()
	t.Cleanup(func() {
		cowTestMu.Lock()
		cowLookPath = prev
		cowTestMu.Unlock()
	})
}

func stubCoworktreeTimeouts(t *testing.T, add, grace, pipe time.Duration) {
	t.Helper()
	cowTestMu.Lock()
	prevAdd, prevGrace, prevPipe := coworktreeAddTimeout, coworktreeKillGrace, coworktreePipeGrace
	coworktreeAddTimeout, coworktreeKillGrace, coworktreePipeGrace = add, grace, pipe
	cowTestMu.Unlock()
	t.Cleanup(func() {
		cowTestMu.Lock()
		coworktreeAddTimeout, coworktreeKillGrace, coworktreePipeGrace = prevAdd, prevGrace, prevPipe
		cowTestMu.Unlock()
	})
}

// requirePIDGone fails the test if the process whose pid is in pidFile is still
// alive shortly after the call, killing it so it doesn't outlive the test.
func requirePIDGone(t *testing.T, pidFile string) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid pid %q", b)
	}
	for range 600 {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("pid %d survived the timed-out git coworktree add", pid)
}

func gitOut(t *testing.T, repo string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initTempGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial commit")
}

// setupCowDispatchHarness creates a real temp git repo, fake herdr/bd scripts
// that support both `worktree create` (creating a real git worktree) and
// `worktree open --path`, and an optional fake `git-coworktree` script.
func setupCowDispatchHarness(t *testing.T, cowScript string) (binDir, repo, wtRoot string) {
	t.Helper()
	base := t.TempDir()
	binDir = filepath.Join(base, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	repo = filepath.Join(base, "my-app")
	wtRoot = filepath.Join(base, "worktrees")
	initTempGitRepo(t, repo)

	herdrScript := `#!/bin/sh
echo "$*" >> "$LOG/herdr.log"
remote=
if [ "$1" = --machine ]; then remote=1; shift 2; fi
case "$1 $2" in
"agent list")
  echo '{"result":{"agents":[]}}' ;;
"worktree create")
  if [ -n "$remote" ]; then
    echo '{"result":{"workspace":{"workspace_id":"w9"},"worktree":{"path":"/remote/worktrees/x"},"root_pane":{"pane_id":"w9:p1"}}}'
    exit 0
  fi
  shift 2
  cwd=""
  branch=""
  base_ref="main"
  while [ $# -gt 0 ]; do
    case "$1" in
      --cwd) cwd="$2"; shift 2 ;;
      --branch) branch="$2"; shift 2 ;;
      --base) base_ref="$2"; shift 2 ;;
      *) shift ;;
    esac
  done
  slug=$(printf '%s' "$branch" | tr '[:upper:]' '[:lower:]' | sed 's/[^a-z0-9]/-/g; s/--*/-/g; s/^-//; s/-$//')
  target="$FAKE_LEGACY_WT_ROOT/$slug"
  mkdir -p "$(dirname "$target")"
  git -C "$cwd" worktree add -b "$branch" "$target" "$base_ref" >/dev/null 2>&1 || exit 1
  printf '{"result":{"workspace":{"workspace_id":"w9"},"worktree":{"path":"%s"},"root_pane":{"pane_id":"w9:p1"}}}\n' "$target" ;;
"worktree open")
  shift 2
  wt_path=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --path) wt_path="$2"; shift 2 ;;
      *) shift ;;
    esac
  done
  printf '{"result":{"workspace":{"workspace_id":"w10"},"worktree":{"path":"%s"},"root_pane":{"pane_id":"w10:p1"}}}\n' "$wt_path" ;;
"worktree list")
  echo '{"result":{"worktrees":[]}}' ;;
"pane process-info")
  echo '{"result":{"process_info":{"foreground_processes":[]}}}' ;;
*)
  echo '{"result":{}}' ;;
esac
`
	tasksScript := `#!/bin/sh
echo "$*" >> "$LOG/tasks.log"
case "$1" in
show) echo "$FAKE_TASK" ;;
list) echo "[]" ;;
esac
`
	sshScript := `#!/bin/sh
echo "$*" >> "$LOG/ssh.log"
`
	files := map[string]string{
		"herdr":      herdrScript,
		"tasks-stub": tasksScript,
		"ssh":        sshScript,
	}
	if cowScript != "" {
		files["git-coworktree"] = cowScript
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("LOG", binDir)
	t.Setenv("FAKE_LEGACY_WT_ROOT", filepath.Join(base, "legacy-worktrees"))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HERDR_BIN_PATH", filepath.Join(binDir, "herdr"))
	t.Setenv("HERDR_CONFIG_PATH", filepath.Join(base, "missing-herdr-config.toml"))
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(base, "state"))
	t.Setenv("QUARTERMASTER_CONFIG_DIR", filepath.Join(base, "config"))
	return binDir, repo, wtRoot
}

func TestResolveWorktreeTargetPath(t *testing.T) {
	home := t.TempDir()
	xdg := filepath.Join(home, ".config")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("HERDR_CONFIG_PATH", "")

	t.Run("explicit quartermaster directory overrides herdr config", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Worktrees.Directory = "~/custom-wt"
		got, err := resolveWorktreeTargetPath(cfg, "/src/my_repo.name", "User_1/Feat.Foo--Bar")
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(home, "custom-wt", "my_repo.name", "user-1-feat-foo-bar")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("reads herdr config worktrees directory when quartermaster directory is unset", func(t *testing.T) {
		herdrCfgDir := filepath.Join(xdg, "herdr")
		if err := os.MkdirAll(herdrCfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(herdrCfgDir, "config.toml"), []byte("[worktrees]\ndirectory = \"/data/worktrees\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := resolveWorktreeTargetPath(defaultConfig(), "/home/u/src/herdr-quartermaster", "alice/task-1-add-cow")
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join("/data/worktrees", "herdr-quartermaster", "alice-task-1-add-cow")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("HERDR_CONFIG_PATH overrides default XDG herdr config", func(t *testing.T) {
		customHerdrCfg := filepath.Join(t.TempDir(), "custom-herdr.toml")
		if err := os.WriteFile(customHerdrCfg, []byte("[worktrees]\ndirectory = \"~/from-env-herdr\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HERDR_CONFIG_PATH", customHerdrCfg)
		got, err := resolveWorktreeTargetPath(defaultConfig(), "/src/api", "feat/fast")
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(home, "from-env-herdr", "api", "feat-fast")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("falls back to ~/.herdr/worktrees when no config sets directory", func(t *testing.T) {
		t.Setenv("HERDR_CONFIG_PATH", filepath.Join(t.TempDir(), "nonexistent.toml"))
		got, err := resolveWorktreeTargetPath(defaultConfig(), "/src/service", "alice/demo")
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(home, ".herdr", "worktrees", "service", "alice-demo")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestDispatchCowAutoPresentCreatesAndOpensInHerdr(t *testing.T) {
	cowScript := `#!/bin/sh
echo "$*" >> "$LOG/coworktree.log"
exec git worktree "$@"
`
	binDir, repo, wtRoot := setupCowDispatchHarness(t, cowScript)
	warns := captureCowWarnings(t)

	// Add an ignored file to verify [worktrees.include] runs after git-coworktree add.
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", repo, "add", ".gitignore")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add .gitignore: %v\n%s", err, out)
	}
	cmd = exec.Command("git", "-C", repo, "commit", "-m", "add gitignore")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("TOKEN=demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := defaultConfig()
	cfg.BranchPrefix = "alice/"
	cfg.Repo = repo
	cfg.Worktrees = WorktreesConfig{
		Cow:       worktreeCowAuto,
		Directory: wtRoot,
		Include:   map[string][]string{"my-app": {".env"}},
	}

	t.Setenv("FAKE_TASK", `[{"id":"task-1","title":"Add CoW worktrees","status":"open","labels":["next"]}]`)
	msg, err := dispatch(cfg, newHerdr(), "task-1", DispatchOpts{})
	if err != nil {
		t.Fatalf("dispatch: %v (warnings: %s)", err, warns.String())
	}
	if !strings.Contains(msg, "w10:p1") {
		t.Fatalf("dispatch msg = %q, want w10:p1 from worktree open", msg)
	}

	cowLines := logLines(t, binDir, "coworktree")
	if len(cowLines) != 1 || !strings.HasPrefix(cowLines[0], "add -b alice/task-1-add-cow-worktrees ") || !strings.HasSuffix(cowLines[0], " main") {
		t.Fatalf("unexpected coworktree args: %v", cowLines)
	}

	herdrLines := logLines(t, binDir, "herdr")
	if hasLine(herdrLines, "worktree create") {
		t.Fatalf("auto mode with git-coworktree present should not call herdr worktree create:\n%s", strings.Join(herdrLines, "\n"))
	}
	wantTarget := filepath.Join(wtRoot, "my-app", "alice-task-1-add-cow-worktrees")
	if realWT, err := filepath.EvalSymlinks(filepath.Dir(wantTarget)); err == nil {
		wantTarget = filepath.Join(realWT, filepath.Base(wantTarget))
	}
	if !hasLine(herdrLines, "worktree open --cwd "+repo+" --path "+wantTarget+" --label task-1 --no-focus") {
		t.Fatalf("missing expected herdr worktree open --path call:\n%s", strings.Join(herdrLines, "\n"))
	}

	gotEnv, err := os.ReadFile(filepath.Join(wantTarget, ".env"))
	if err != nil || string(gotEnv) != "TOKEN=demo\n" {
		t.Fatalf("expected .env cloned into CoW worktree: content=%q err=%v", string(gotEnv), err)
	}
	if warns.Len() != 0 {
		t.Errorf("unexpected warnings: %s", warns.String())
	}
}

func TestDispatchCowAutoMissingFallsBackToHerdrCreateAndAppliesIncludes(t *testing.T) {
	binDir, repo, wtRoot := setupCowDispatchHarness(t, "")
	warns := captureCowWarnings(t)
	stubCowLookPath(t, func(string) (string, error) {
		return "", exec.ErrNotFound
	})

	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "add", ".gitignore").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", repo, "commit", "-m", "gitignore").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("FALLBACK=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := defaultConfig()
	cfg.BranchPrefix = "alice/"
	cfg.Repo = repo
	cfg.Worktrees = WorktreesConfig{
		Cow:       worktreeCowAuto,
		Directory: wtRoot,
		Include:   map[string][]string{"*": {".env"}},
	}

	t.Setenv("FAKE_TASK", `[{"id":"task-2","title":"Fallback test","status":"open","labels":["next"]}]`)
	msg, err := dispatch(cfg, newHerdr(), "task-2", DispatchOpts{})
	if err != nil {
		t.Fatalf("dispatch fallback failed: %v", err)
	}
	if !strings.Contains(msg, "w9:p1") {
		t.Fatalf("dispatch msg = %q, want w9:p1 from legacy worktree create", msg)
	}
	if !strings.Contains(warns.String(), "git-coworktree not found on PATH") {
		t.Fatalf("expected diagnostic warning on missing git-coworktree, got %q", warns.String())
	}
	herdrLines := logLines(t, binDir, "herdr")
	if !hasLine(herdrLines, "worktree create --cwd "+repo+" --branch alice/task-2-fallback-test --base main --label task-2 --no-focus") {
		t.Fatalf("expected fallback to herdr worktree create:\n%s", strings.Join(herdrLines, "\n"))
	}
	legacyTarget := filepath.Join(os.Getenv("FAKE_LEGACY_WT_ROOT"), "alice-task-2-fallback-test")
	gotEnv, err := os.ReadFile(filepath.Join(legacyTarget, ".env"))
	if err != nil || string(gotEnv) != "FALLBACK=1\n" {
		t.Fatalf("expected .env cloned after legacy herdr worktree create: content=%q err=%v", string(gotEnv), err)
	}
}

func TestDispatchCowAutoFailingFallsBackToHerdrCreate(t *testing.T) {
	failingCow := `#!/bin/sh
echo "$*" >> "$LOG/coworktree.log"
echo "simulated coworktree failure" >&2
exit 1
`
	binDir, repo, wtRoot := setupCowDispatchHarness(t, failingCow)
	warns := captureCowWarnings(t)

	cfg := defaultConfig()
	cfg.BranchPrefix = "alice/"
	cfg.Repo = repo
	cfg.Worktrees = WorktreesConfig{
		Cow:       worktreeCowAuto,
		Directory: wtRoot,
	}

	t.Setenv("FAKE_TASK", `[{"id":"task-3","title":"Cow failure fallback","status":"open","labels":["next"]}]`)
	msg, err := dispatch(cfg, newHerdr(), "task-3", DispatchOpts{})
	if err != nil {
		t.Fatalf("expected auto mode fallback to succeed, got %v", err)
	}
	if !strings.Contains(msg, "w9:p1") {
		t.Fatalf("dispatch msg = %q, want w9:p1", msg)
	}
	if !strings.Contains(warns.String(), "simulated coworktree failure") {
		t.Fatalf("expected warning to include stderr, got %q", warns.String())
	}
	herdrLines := logLines(t, binDir, "herdr")
	if !hasLine(herdrLines, "worktree create ") {
		t.Fatalf("expected fallback to herdr worktree create:\n%s", strings.Join(herdrLines, "\n"))
	}
}

func TestDispatchCowAlwaysFailsClosedWhenMissingOrFailing(t *testing.T) {
	t.Run("missing binary fails closed", func(t *testing.T) {
		binDir, repo, wtRoot := setupCowDispatchHarness(t, "")
		stubCowLookPath(t, func(string) (string, error) {
			return "", exec.ErrNotFound
		})

		cfg := defaultConfig()
		cfg.BranchPrefix = "alice/"
		cfg.Repo = repo
		cfg.Worktrees = WorktreesConfig{Cow: worktreeCowAlways, Directory: wtRoot}

		t.Setenv("FAKE_TASK", `[{"id":"task-4","title":"Must fail","status":"open","labels":["next"]}]`)
		_, err := dispatch(cfg, newHerdr(), "task-4", DispatchOpts{})
		if err == nil || !strings.Contains(err.Error(), "git-coworktree not found on PATH") {
			t.Fatalf("expected fail-closed error, got %v", err)
		}
		if hasLine(logLines(t, binDir, "herdr"), "worktree create") {
			t.Fatal("cow=always must never fall back to herdr worktree create")
		}
		if hasLine(logLines(t, binDir, "tasks"), "update task-4 --claim") {
			t.Fatal("failed cow=always dispatch must not claim task")
		}
	})

	t.Run("failing coworktree command fails closed with stderr", func(t *testing.T) {
		failingCow := `#!/bin/sh
echo "coworktree boom" >&2
exit 1
`
		binDir, repo, wtRoot := setupCowDispatchHarness(t, failingCow)

		cfg := defaultConfig()
		cfg.BranchPrefix = "alice/"
		cfg.Repo = repo
		cfg.Worktrees = WorktreesConfig{Cow: worktreeCowAlways, Directory: wtRoot}

		t.Setenv("FAKE_TASK", `[{"id":"task-5","title":"Must fail on err","status":"open","labels":["next"]}]`)
		_, err := dispatch(cfg, newHerdr(), "task-5", DispatchOpts{})
		if err == nil || !strings.Contains(err.Error(), "coworktree boom") {
			t.Fatalf("expected stderr in fail-closed error, got %v", err)
		}
		if hasLine(logLines(t, binDir, "herdr"), "worktree create") {
			t.Fatal("cow=always must never fall back to herdr worktree create")
		}
	})
}

func TestDispatchCowOffSkipsCoworktree(t *testing.T) {
	poisonCow := `#!/bin/sh
echo "SHOULD NOT RUN" >> "$LOG/coworktree.log"
exit 99
`
	binDir, repo, wtRoot := setupCowDispatchHarness(t, poisonCow)

	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "add", ".gitignore").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", repo, "commit", "-m", "gitignore").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("OFF_MODE=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := defaultConfig()
	cfg.BranchPrefix = "alice/"
	cfg.Repo = repo
	cfg.Worktrees = WorktreesConfig{
		Cow:       worktreeCowOff,
		Directory: wtRoot,
		Include:   map[string][]string{"my-app": {".env"}},
	}

	t.Setenv("FAKE_TASK", `[{"id":"task-6","title":"Off mode","status":"open","labels":["next"]}]`)
	msg, err := dispatch(cfg, newHerdr(), "task-6", DispatchOpts{})
	if err != nil {
		t.Fatalf("dispatch cow=off: %v", err)
	}
	if !strings.Contains(msg, "w9:p1") {
		t.Fatalf("dispatch msg = %q, want w9:p1", msg)
	}
	if _, err := os.Stat(filepath.Join(binDir, "coworktree.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cow=off must not invoke git-coworktree")
	}
	if !hasLine(logLines(t, binDir, "herdr"), "worktree create ") {
		t.Fatal("cow=off should invoke herdr worktree create")
	}
	legacyTarget := filepath.Join(os.Getenv("FAKE_LEGACY_WT_ROOT"), "alice-task-6-off-mode")
	gotEnv, err := os.ReadFile(filepath.Join(legacyTarget, ".env"))
	if err != nil || string(gotEnv) != "OFF_MODE=1\n" {
		t.Fatalf("cow=off should still apply [worktrees.include] after creation: content=%q err=%v", string(gotEnv), err)
	}
}

func TestDispatchCowExistingWorktreeAndExistingBranch(t *testing.T) {
	t.Run("reopens existing linked worktree without rerunning git-coworktree", func(t *testing.T) {
		poisonCow := `#!/bin/sh
echo "SHOULD NOT RUN" >> "$LOG/coworktree.log"
exit 99
`
		binDir, repo, wtRoot := setupCowDispatchHarness(t, poisonCow)
		branch := "alice/task-7-resume-worktree"
		existing := filepath.Join(wtRoot, "my-app", "existing-custom-dir")
		if err := os.MkdirAll(filepath.Dir(existing), 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-b", branch, existing, "main").CombinedOutput(); err != nil {
			t.Fatalf("git worktree add: %v\n%s", err, out)
		}

		cfg := defaultConfig()
		cfg.BranchPrefix = "alice/"
		cfg.Repo = repo
		cfg.Worktrees = WorktreesConfig{Cow: worktreeCowAlways, Directory: wtRoot}

		t.Setenv("FAKE_TASK", `[{"id":"task-7","title":"Resume worktree","status":"open","labels":["next"]}]`)
		msg, err := dispatch(cfg, newHerdr(), "task-7", DispatchOpts{})
		if err != nil {
			t.Fatalf("dispatch existing worktree: %v", err)
		}
		if !strings.Contains(msg, "w10:p1") {
			t.Fatalf("msg = %q, want w10:p1", msg)
		}
		if _, err := os.Stat(filepath.Join(binDir, "coworktree.log")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("existing worktree should not invoke git-coworktree")
		}
		realExisting := existing
		if r, err := filepath.EvalSymlinks(existing); err == nil {
			realExisting = r
		}
		if !hasLine(logLines(t, binDir, "herdr"), "worktree open --cwd "+repo+" --path "+realExisting+" --label task-7 --no-focus") {
			t.Fatalf("expected herdr worktree open --path for existing worktree:\n%s", strings.Join(logLines(t, binDir, "herdr"), "\n"))
		}
	})

	t.Run("existing local branch without worktree omits -b", func(t *testing.T) {
		cowScript := `#!/bin/sh
echo "$*" >> "$LOG/coworktree.log"
exec git worktree "$@"
`
		binDir, repo, wtRoot := setupCowDispatchHarness(t, cowScript)
		branch := "alice/task-8-existing-branch"
		if out, err := exec.Command("git", "-C", repo, "branch", branch, "main").CombinedOutput(); err != nil {
			t.Fatalf("git branch: %v\n%s", err, out)
		}

		cfg := defaultConfig()
		cfg.BranchPrefix = "alice/"
		cfg.Repo = repo
		cfg.Worktrees = WorktreesConfig{Cow: worktreeCowAlways, Directory: wtRoot}

		t.Setenv("FAKE_TASK", `[{"id":"task-8","title":"Existing branch","status":"open","labels":["next"]}]`)
		if _, err := dispatch(cfg, newHerdr(), "task-8", DispatchOpts{}); err != nil {
			t.Fatalf("dispatch existing branch: %v", err)
		}
		cowLines := logLines(t, binDir, "coworktree")
		if len(cowLines) != 1 || strings.Contains(cowLines[0], " -b ") || !strings.HasSuffix(cowLines[0], " "+branch) {
			t.Fatalf("expected `add <path> <branch>` without -b, got %v", cowLines)
		}
	})
}

func TestDispatchRemoteHostBypassesCowAndIncludes(t *testing.T) {
	binDir, repo, wtRoot := setupCowDispatchHarness(t, "")
	stubCowLookPath(t, func(string) (string, error) {
		return "", exec.ErrNotFound
	})

	cfg := defaultConfig()
	cfg.BranchPrefix = "alice/"
	cfg.Repo = repo
	cfg.Hosts = map[string]HostConfig{
		"server": {
			Machine: "server",
			SSH:     "server.local",
			Repos:   map[string]string{"my-app": "~/src/my-app"},
		},
	}
	cfg.Worktrees = WorktreesConfig{
		Cow:       worktreeCowAlways,
		Directory: wtRoot,
		Include:   map[string][]string{"*": {".env"}},
	}

	t.Setenv("FAKE_TASK", `[{"id":"task-9","title":"Remote build","status":"open","labels":["next"]}]`)
	msg, err := dispatch(cfg, newHerdr(), "task-9", DispatchOpts{Host: "server"})
	if err != nil {
		t.Fatalf("remote dispatch should bypass local CoW settings: %v", err)
	}
	if !strings.Contains(msg, "w9:p1 on server") {
		t.Fatalf("msg = %q, want w9:p1 on server", msg)
	}
	herdrLines := logLines(t, binDir, "herdr")
	if !hasLine(herdrLines, "--machine server worktree create --cwd ~/src/my-app --branch alice/task-9-remote-build --base main --label task-9 --no-focus") {
		t.Fatalf("missing remote worktree create call:\n%s", strings.Join(herdrLines, "\n"))
	}
}

func TestWorktreeIncludesSafetyAndCloning(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP-SECRET\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	repo := filepath.Join(base, "web-app")
	initTempGitRepo(t, repo)

	gitignore := strings.Join([]string{
		".env",
		".env.local",
		"node_modules/",
		".venv/",
		"packages/*/node_modules/",
		"deep/sub/cache/",
		"forced_dir/",
		"escape_link",
		"link_dir/",
		"nested_wt/",
		"dst_link/",
		"intra_link",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(gitignore), 0o644); err != nil {
		t.Fatal(err)
	}
	// Force-added tracked file inside an ignored directory.
	if err := os.MkdirAll(filepath.Join(repo, "forced_dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "forced_dir", "kept.txt"), []byte("tracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", ".gitignore"},
		{"add", "-f", "forced_dir/kept.txt"},
		{"commit", "-m", "add gitignore and forced tracked file"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	// Ignored files/dirs that SHOULD be cloned.
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("API=ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env.local"), []byte("FROM_BASE=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "node_modules", "pkg", "index.js"), []byte("module.exports = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "node_modules", ".bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../pkg/index.js", filepath.Join(repo, "node_modules", ".bin", "tool")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "packages", "ui", "node_modules", "dep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "packages", "ui", "node_modules", "dep", "x.js"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "deep", "sub", "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "deep", "sub", "cache", "item.bin"), []byte("cached"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Valid intra-repo symlink to an ignored file.
	if err := os.Symlink(".env", filepath.Join(repo, "intra_link")); err != nil {
		t.Fatal(err)
	}

	// Untracked NON-ignored file (must be rejected).
	if err := os.WriteFile(filepath.Join(repo, "scratch.txt"), []byte("not ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ignored file inside forced_dir (forced_dir contains a tracked file -> must be rejected).
	if err := os.WriteFile(filepath.Join(repo, "forced_dir", "extra.tmp"), []byte("tmp"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink escape at leaf.
	if err := os.Symlink(outsideFile, filepath.Join(repo, "escape_link")); err != nil {
		t.Fatal(err)
	}
	// Symlink escape at ancestor directory.
	if err := os.Symlink(outside, filepath.Join(repo, "link_dir")); err != nil {
		t.Fatal(err)
	}
	// Ignored source for destination symlink escape test.
	if err := os.MkdirAll(filepath.Join(repo, "dst_link"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "dst_link", "pwn.txt"), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nested linked worktree inside an ignored directory (must never be cloned).
	nestedWT := filepath.Join(repo, "nested_wt", "wt1")
	if err := os.MkdirAll(filepath.Dir(nestedWT), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-b", "nested-branch", nestedWT, "main").CombinedOutput(); err != nil {
		t.Fatalf("git worktree add nested: %v\n%s", err, out)
	}

	// Target worktree under test.
	workdir := filepath.Join(base, "wt-target")
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-b", "feat/test-includes", workdir, "main").CombinedOutput(); err != nil {
		t.Fatalf("git worktree add target: %v\n%s", err, out)
	}

	// Pre-populate .env.local in worktree to verify non-overwrite.
	if err := os.WriteFile(filepath.Join(workdir, ".env.local"), []byte("WORKTREE_KEEP=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Pre-plant a destination symlink pointing outside workdir to verify confinement.
	if err := os.Symlink(outside, filepath.Join(workdir, "dst_link")); err != nil {
		t.Fatal(err)
	}

	cfg := defaultConfig()
	cfg.Repo = repo
	cfg.Worktrees = WorktreesConfig{
		Include: map[string][]string{
			"*": {
				".env",
				".env.local",
				".venv/", // nonexistent -> silently skipped
			},
			"web-app": {
				"node_modules/",
				"packages/*/node_modules/",
				"**/cache/",
				"intra_link",
				// Unsafe / ineligible entries that MUST be rejected:
				"README.md",
				"scratch.txt",
				"forced_dir/",
				"escape_link",
				"link_dir/secret.txt",
				"nested_wt/",
				"dst_link/pwn.txt",
				"../outside/secret.txt",
				"sub/../../outside/secret.txt",
				"/etc/passwd",
				".",
				".git",
				".git/config",
			},
		},
	}

	res := applyWorktreeIncludes(cfg, repo, workdir)

	wantCloned := []string{".env", "deep/sub/cache", "intra_link", "node_modules", "packages/ui/node_modules"}
	if !slices.Equal(res.Cloned, wantCloned) {
		t.Fatalf("Cloned = %v, want %v\nSkipped = %v\nRejected = %v\nWarnings = %v", res.Cloned, wantCloned, res.Skipped, res.Rejected, res.Warnings)
	}

	// Verify cloned contents & preserved internal symlink.
	if got, err := os.ReadFile(filepath.Join(workdir, ".env")); err != nil || string(got) != "API=ok\n" {
		t.Fatalf("workdir .env = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(workdir, "node_modules", "pkg", "index.js")); err != nil || string(got) != "module.exports = 1;\n" {
		t.Fatalf("workdir node_modules/pkg/index.js = %q, %v", got, err)
	}
	if target, err := os.Readlink(filepath.Join(workdir, "node_modules", ".bin", "tool")); err != nil || target != "../pkg/index.js" {
		t.Fatalf("workdir symlink target = %q, %v", target, err)
	}
	if got, err := os.ReadFile(filepath.Join(workdir, "packages", "ui", "node_modules", "dep", "x.js")); err != nil || string(got) != "x\n" {
		t.Fatalf("workdir packages/ui/node_modules = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(workdir, "deep", "sub", "cache", "item.bin")); err != nil || string(got) != "cached" {
		t.Fatalf("workdir deep/sub/cache = %q, %v", got, err)
	}

	// Verify existing target was NEVER overwritten.
	if got, err := os.ReadFile(filepath.Join(workdir, ".env.local")); err != nil || string(got) != "WORKTREE_KEEP=1\n" {
		t.Fatalf(".env.local was overwritten: %q, %v", got, err)
	}
	if !slices.Contains(res.Skipped, ".env.local") {
		t.Errorf("expected .env.local in Skipped, got %v", res.Skipped)
	}

	// Verify rejected entries were NOT cloned and outside dir was NOT written to.
	for _, mustReject := range []string{
		"README.md",
		"scratch.txt",
		"forced_dir",
		"escape_link",
		"link_dir/secret.txt",
		"nested_wt",
		"dst_link/pwn.txt",
		"../outside/secret.txt",
		"sub/../../outside/secret.txt",
		"/etc/passwd",
		".",
		".git",
		".git/config",
	} {
		if !slices.Contains(res.Rejected, mustReject) {
			t.Errorf("expected %q in Rejected, got %v", mustReject, res.Rejected)
		}
	}
	for _, absent := range []string{"scratch.txt", "escape_link", "link_dir", "nested_wt", "forced_dir/extra.tmp"} {
		if _, err := os.Lstat(filepath.Join(workdir, absent)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s to stay absent in workdir, lstat err=%v", absent, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(outside, "pwn.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination symlink escape wrote into outside directory! err=%v", err)
	}

	// Remove the test's synthetic dst_link symlink before asserting clean git status.
	_ = os.Remove(filepath.Join(workdir, "dst_link"))
	statusOut, err := exec.Command("git", "-C", workdir, "status", "--porcelain").Output()
	if err != nil {
		t.Fatalf("git status: %v", err)
	}
	if strings.TrimSpace(string(statusOut)) != "" {
		t.Fatalf("expected clean git status in workdir after includes, got:\n%s", string(statusOut))
	}
}

func TestCowCloneArgsAndFallback(t *testing.T) {
	// cp --reflink=auto already falls back to a regular copy, so Linux has no
	// second cp.
	prim, fb := cowCloneArgs("linux", "/src", "/dst")
	if !slices.Equal(prim, []string{"--reflink=auto", "-a", "--", "/src", "/dst"}) || fb != nil {
		t.Fatalf("linux args = %v / %v", prim, fb)
	}
	prim, fb = cowCloneArgs("darwin", "/src", "/dst")
	if !slices.Equal(prim, []string{"-c", "-a", "--", "/src", "/dst"}) || !slices.Equal(fb, []string{"-a", "--", "/src", "/dst"}) {
		t.Fatalf("darwin args = %v / %v", prim, fb)
	}

	// Simulate darwin `cp -c` failing (non-APFS / cross-volume) and falling back cleanly to `cp -a`.
	dir := t.TempDir()
	realCP, err := exec.LookPath("cp")
	if err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	cpScript := `#!/bin/sh
echo "$*" >> "$LOG/cp.log"
if [ "$1" = "-c" ]; then
  echo "cp: clonefile not supported" >&2
  exit 1
fi
exec ` + shellQuote(realCP) + ` "$@"
`
	if err := os.WriteFile(filepath.Join(fakeBin, "cp"), []byte(cpScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOG", dir)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	src := filepath.Join(dir, "src.txt")
	dst := filepath.Join(dir, "dst.txt")
	if err := os.WriteFile(src, []byte("payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cowClonePath(context.Background(), "darwin", src, dst); err != nil {
		t.Fatalf("cowClonePath darwin fallback failed: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "payload\n" {
		t.Fatalf("copied content = %q, %v", got, err)
	}
	cpLines := logLines(t, dir, "cp")
	if len(cpLines) != 2 || !strings.HasPrefix(cpLines[0], "-c -a -- ") || !strings.HasPrefix(cpLines[1], "-a -- ") {
		t.Fatalf("unexpected cp fallback invocations: %v", cpLines)
	}
}

func TestCowClonePathLinuxRunsCPOnceOnFailure(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	cpScript := `#!/bin/sh
echo "$*" >> "$LOG/cp.log"
echo "cp: simulated copy failure" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(fakeBin, "cp"), []byte(cpScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOG", dir)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	src := filepath.Join(dir, "src.txt")
	if err := os.WriteFile(src, []byte("payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := cowClonePath(context.Background(), "linux", src, filepath.Join(dir, "dst.txt"))
	if err == nil || !strings.Contains(err.Error(), "simulated copy failure") {
		t.Fatalf("cowClonePath linux = %v, want the cp failure", err)
	}
	cpLines := logLines(t, dir, "cp")
	if len(cpLines) != 1 || !strings.HasPrefix(cpLines[0], "--reflink=auto -a -- ") {
		t.Fatalf("want exactly one cp --reflink=auto invocation, got %v", cpLines)
	}
}

func TestRunGitCoworktreeAddTimeoutBoundsHungGrandchild(t *testing.T) {
	for _, tc := range []struct {
		name string
		trap string
	}{
		{name: "group exits on SIGTERM"},
		{name: "group ignoring SIGTERM gets SIGKILL", trap: "trap '' TERM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			repo := filepath.Join(base, "repo")
			initTempGitRepo(t, repo)
			binDir := filepath.Join(base, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			// The grandchild inherits stdout and stderr, so it holds the pipes
			// open for as long as it lives.
			cowScript := "#!/bin/sh\n" + tc.trap + `
sleep 600 &
echo $! > "$LOG/grandchild.pid"
wait
`
			if err := os.WriteFile(filepath.Join(binDir, "git-coworktree"), []byte(cowScript), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("LOG", base)
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			stubCoworktreeTimeouts(t, 0, 300*time.Millisecond, time.Second)

			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			type result struct{ err error }
			done := make(chan result, 1)
			start := time.Now()
			go func() {
				_, err := runGitCoworktreeAdd(ctx, repo, filepath.Join(base, "wt"), "feat/hang", "main", false)
				done <- result{err}
			}()
			var res result
			select {
			case res = <-done:
			case <-time.After(20 * time.Second):
				requirePIDGone(t, filepath.Join(base, "grandchild.pid"))
				t.Fatal("runGitCoworktreeAdd did not return after its timeout")
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("timed-out add took %s", elapsed)
			}
			if !errors.Is(res.err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want it to wrap context.DeadlineExceeded", res.err)
			}
			requirePIDGone(t, filepath.Join(base, "grandchild.pid"))
		})
	}
}

// A fake git-coworktree for the add-failure tests. It is called as
// `git-coworktree add -b <branch> <path> <base>`.
const (
	// The add registers the worktree locked as initializing, as
	// git-coworktree does, then hangs ignoring SIGTERM with a grandchild
	// holding the pipes, so only SIGKILL stops it and the lock stays.
	cowHangsAfterRegistering = `#!/bin/sh
trap '' TERM
echo "$*" >> "$LOG/coworktree.log"
shift
git worktree add --no-checkout --lock --reason initializing "$@" >/dev/null 2>&1 || exit 1
sleep 600 &
echo $! > "$LOG/grandchild.pid"
wait
`
	// Populating fails after git created the branch; the worktree is gone and
	// the branch stays, as with git-coworktree.
	cowFailsLeavingBranch = `#!/bin/sh
echo "$*" >> "$LOG/coworktree.log"
git branch "$3" "$5" || exit 1
echo "populate failed" >&2
exit 1
`
	// As cowFailsLeavingBranch, but the branch ends up off its start commit.
	cowFailsLeavingMovedBranch = `#!/bin/sh
echo "$*" >> "$LOG/coworktree.log"
git branch "$3" "$5" || exit 1
c=$(git commit-tree "$5^{tree}" -p "$5" -m moved) || exit 1
git update-ref "refs/heads/$3" "$c" || exit 1
echo "$c" > "$LOG/moved.oid"
echo "populate failed" >&2
exit 1
`
	// The add fails leaving the worktree registered, unlocked, at the target.
	cowFailsLeavingWorktree = `#!/bin/sh
echo "$*" >> "$LOG/coworktree.log"
shift
git worktree add "$@" >/dev/null 2>&1 || exit 1
echo "post-checkout hook failed" >&2
exit 1
`
	// The add fails leaving a worktree for the branch somewhere other than
	// the target, which the cleanup does not remove.
	cowFailsLeavingWorktreeElsewhere = `#!/bin/sh
echo "$*" >> "$LOG/coworktree.log"
git worktree add -b "$3" "$4-elsewhere" "$5" >/dev/null 2>&1 || exit 1
echo "populate failed" >&2
exit 1
`
)

func TestDispatchCowAutoTimeoutCleansUpAndFallsBack(t *testing.T) {
	binDir, repo, wtRoot := setupCowDispatchHarness(t, cowHangsAfterRegistering)
	warns := captureCowWarnings(t)
	stubCoworktreeTimeouts(t, 500*time.Millisecond, 300*time.Millisecond, time.Second)

	cfg := defaultConfig()
	cfg.BranchPrefix = "alice/"
	cfg.Repo = repo
	cfg.Worktrees = WorktreesConfig{Cow: worktreeCowAuto, Directory: wtRoot}

	t.Setenv("FAKE_TASK", `[{"id":"task-10","title":"Hung add","status":"open","labels":["next"]}]`)
	start := time.Now()
	msg, err := dispatch(cfg, newHerdr(), "task-10", DispatchOpts{})
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Fatalf("dispatch with a hung git-coworktree took %s", elapsed)
	}
	if err != nil {
		t.Fatalf("dispatch: %v (warnings: %s)", err, warns.String())
	}
	requirePIDGone(t, filepath.Join(binDir, "grandchild.pid"))
	if !strings.Contains(msg, "w9:p1") {
		t.Fatalf("dispatch msg = %q, want w9:p1 from herdr worktree create", msg)
	}
	if !strings.Contains(warns.String(), "timed out after 500ms") {
		t.Fatalf("warnings = %q, want the timeout", warns.String())
	}
	target := filepath.Join(wtRoot, "my-app", "alice-task-10-hung-add")
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the killed add's worktree %s should be removed, lstat err=%v", target, err)
	}
	list := gitOut(t, repo, "worktree", "list", "--porcelain")
	if strings.Contains(list, "initializing") || strings.Contains(list, target) {
		t.Fatalf("worktree list still has the killed add's worktree:\n%s", list)
	}
	legacy := filepath.Join(os.Getenv("FAKE_LEGACY_WT_ROOT"), "alice-task-10-hung-add")
	if got := gitOut(t, legacy, "rev-parse", "--abbrev-ref", "HEAD"); got != "alice/task-10-hung-add" {
		t.Fatalf("fallback worktree is on %q", got)
	}
}

func TestDispatchCowFailedAddCleanup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
		mode   string
		// wantMsg is the pane dispatch reports; empty means dispatch fails.
		wantMsg  string
		wantErr  string
		wantWarn string
	}{
		{
			name:     "branch created by add -b is deleted so the fallback can create it",
			script:   cowFailsLeavingBranch,
			mode:     worktreeCowAuto,
			wantMsg:  "w9:p1",
			wantWarn: "populate failed",
		},
		{
			name:     "worktree left at the target is removed before the fallback",
			script:   cowFailsLeavingWorktree,
			mode:     worktreeCowAuto,
			wantMsg:  "w9:p1",
			wantWarn: "post-checkout hook failed",
		},
		{
			name:    "worktree left elsewhere stops the fallback",
			script:  cowFailsLeavingWorktreeElsewhere,
			mode:    worktreeCowAuto,
			wantErr: "not falling back to herdr worktree create",
		},
		{
			name:    "always mode still cleans up before failing closed",
			script:  cowFailsLeavingWorktree,
			mode:    worktreeCowAlways,
			wantErr: "post-checkout hook failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binDir, repo, wtRoot := setupCowDispatchHarness(t, tc.script)
			warns := captureCowWarnings(t)

			cfg := defaultConfig()
			cfg.BranchPrefix = "alice/"
			cfg.Repo = repo
			cfg.Worktrees = WorktreesConfig{Cow: tc.mode, Directory: wtRoot}

			const branch = "alice/task-11-failed-add"
			t.Setenv("FAKE_TASK", `[{"id":"task-11","title":"Failed add","status":"open","labels":["next"]}]`)
			msg, err := dispatch(cfg, newHerdr(), "task-11", DispatchOpts{})
			cowLines := logLines(t, binDir, "coworktree")
			if len(cowLines) != 1 || !strings.HasPrefix(cowLines[0], "add -b "+branch+" ") {
				t.Fatalf("coworktree calls = %v", cowLines)
			}
			target := filepath.Join(wtRoot, "my-app", "alice-task-11-failed-add")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("dispatch err = %v, want %q", err, tc.wantErr)
				}
				if hasLine(logLines(t, binDir, "herdr"), "worktree ") {
					t.Fatalf("a failed add must not create or open a worktree in herdr:\n%s", strings.Join(logLines(t, binDir, "herdr"), "\n"))
				}
			} else {
				if err != nil {
					t.Fatalf("dispatch: %v (warnings: %s)", err, warns.String())
				}
				if !strings.Contains(msg, tc.wantMsg) {
					t.Fatalf("dispatch msg = %q, want %s from herdr worktree create", msg, tc.wantMsg)
				}
				if !strings.Contains(warns.String(), tc.wantWarn) {
					t.Fatalf("warnings = %q, want %q", warns.String(), tc.wantWarn)
				}
				legacy := filepath.Join(os.Getenv("FAKE_LEGACY_WT_ROOT"), "alice-task-11-failed-add")
				if got := gitOut(t, legacy, "rev-parse", "--abbrev-ref", "HEAD"); got != branch {
					t.Fatalf("fallback worktree is on %q, want %q", got, branch)
				}
			}
			if tc.script == cowFailsLeavingWorktreeElsewhere {
				return
			}
			if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the failed add's worktree %s should be removed, lstat err=%v", target, err)
			}
			if list := gitOut(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, target) {
				t.Fatalf("worktree list still has the failed add's worktree:\n%s", list)
			}
			if tc.mode == worktreeCowAlways {
				if out, err := exec.Command("git", "-C", repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).CombinedOutput(); err == nil {
					t.Fatalf("the branch the failed add created should be deleted: %s", out)
				}
			}
		})
	}
}

func TestDispatchCowFailedAddKeepsMovedBranch(t *testing.T) {
	binDir, repo, wtRoot := setupCowDispatchHarness(t, cowFailsLeavingMovedBranch)
	warns := captureCowWarnings(t)

	cfg := defaultConfig()
	cfg.BranchPrefix = "alice/"
	cfg.Repo = repo
	cfg.Worktrees = WorktreesConfig{Cow: worktreeCowAuto, Directory: wtRoot}

	const branch = "alice/task-12-moved-branch"
	t.Setenv("FAKE_TASK", `[{"id":"task-12","title":"Moved branch","status":"open","labels":["next"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "task-12", DispatchOpts{}); err != nil {
		t.Fatalf("dispatch: %v (warnings: %s)", err, warns.String())
	}
	moved, err := os.ReadFile(filepath.Join(binDir, "moved.oid"))
	if err != nil {
		t.Fatal(err)
	}
	if got := gitOut(t, repo, "rev-parse", "refs/heads/"+branch); got != strings.TrimSpace(string(moved)) {
		t.Fatalf("branch %s = %s, want it kept at %s", branch, got, moved)
	}
	if !strings.Contains(warns.String(), "keeping branch "+branch) {
		t.Fatalf("warnings = %q, want the kept branch named", warns.String())
	}
}

func TestRealGitCoworktreeIntegration(t *testing.T) {
	if _, err := exec.LookPath("git-coworktree"); err != nil {
		t.Skip("git-coworktree not installed on PATH")
	}

	base := t.TempDir()
	repo := filepath.Join(base, "demo-repo")
	wtRoot := filepath.Join(base, "worktrees")
	initTempGitRepo(t, repo)

	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("node_modules/\n.env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "add", ".gitignore").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", repo, "commit", "-m", "add gitignore").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(repo, "node_modules", "leftpad"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "node_modules", "leftpad", "index.js"), []byte("exports.ok = true;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("MODE=base\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Stub only herdr so openOrCreateWorktree runs the real `git coworktree add`
	// binary end to end without opening a workspace in a live Herdr UI.
	fakeBin := filepath.Join(base, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	herdrStub := `#!/bin/sh
echo "$*" >> "$LOG/herdr.log"
shift 2
wt_path=""
while [ $# -gt 0 ]; do
  case "$1" in
    --path) wt_path="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf '{"result":{"workspace":{"workspace_id":"w42"},"worktree":{"path":"%s"},"root_pane":{"pane_id":"w42:p1"}}}\n' "$wt_path"
`
	if err := os.WriteFile(filepath.Join(fakeBin, "herdr"), []byte(herdrStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOG", base)
	t.Setenv("HERDR_BIN_PATH", filepath.Join(fakeBin, "herdr"))
	warns := captureCowWarnings(t)

	cfg := defaultConfig()
	cfg.Repo = repo
	cfg.Worktrees = WorktreesConfig{
		Cow:       worktreeCowAlways,
		Directory: wtRoot,
		Include:   map[string][]string{"demo-repo": {"node_modules/", ".env"}},
	}

	opened, err := openOrCreateWorktree(cfg, newHerdr(), localHost, repo, "alice/cow-smoke", "task-smoke", false)
	if err != nil {
		t.Fatalf("openOrCreateWorktree: %v (warnings: %s)", err, warns.String())
	}
	if opened.PaneID != "w42:p1" || opened.Path == "" {
		t.Fatalf("unexpected opened result: %+v", opened)
	}

	// Verify tracked files, cloned ignored paths, copy-on-write independence,
	// and zero tracked-file drift.
	if got, err := os.ReadFile(filepath.Join(opened.Path, "README.md")); err != nil || string(got) != "hello\n" {
		t.Fatalf("README.md = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(opened.Path, "node_modules", "leftpad", "index.js")); err != nil || string(got) != "exports.ok = true;\n" {
		t.Fatalf("node_modules clone = %q, %v", got, err)
	}
	// Mutate cloned .env in the new worktree and ensure base repo's .env is untouched.
	if err := os.WriteFile(filepath.Join(opened.Path, ".env"), []byte("MODE=worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(repo, ".env")); err != nil || string(got) != "MODE=base\n" {
		t.Fatalf("base repo .env mutated! got %q, %v", got, err)
	}

	statusOut, err := exec.Command("git", "-C", opened.Path, "status", "--porcelain").Output()
	if err != nil {
		t.Fatalf("git status: %v", err)
	}
	if strings.TrimSpace(string(statusOut)) != "" {
		t.Fatalf("expected clean git status in CoW worktree, got:\n%s", string(statusOut))
	}
}
