package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRPCLaunchArgsCalibratedRoleEffort(t *testing.T) {
	dir := fakeTools(t)
	fakePiTool(t, dir, piAutoListing, 0)

	// Fake autoresearch extension so role:autoresearch preflight passes cleanly.
	arDir := t.TempDir()
	arExt := filepath.Join(arDir, "index.ts")
	if err := os.WriteFile(arExt, []byte("export default function() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	thinkingFlagValue := func(args []string) (string, bool) {
		for i := 0; i < len(args); i++ {
			if args[i] == "--thinking" && i+1 < len(args) {
				return args[i+1], true
			}
			if v, ok := strings.CutPrefix(args[i], "--thinking="); ok {
				return v, true
			}
		}
		return "", false
	}

	baseCfg := func() Config {
		cfg := defaultConfig()
		cfg.Repo = "/r"
		cfg.WorkerAgent = "pi"
		cfg.Autoresearch.ExtensionPath = arExt
		return cfg
	}

	t.Run("rpcLaunchArgs inherits default implementer and respects [roles.implementer] effort", func(t *testing.T) {
		cfg := baseCfg()
		args, err := rpcLaunchArgs(cfg, "rpc-1")
		if err != nil {
			t.Fatalf("rpcLaunchArgs default: %v", err)
		}
		if v, ok := thinkingFlagValue(args); ok {
			t.Errorf("default rpcLaunchArgs unexpectedly set --thinking=%q: %q", v, args)
		}
		if !slices.Contains(args, "--mode") || !slices.Contains(args, "rpc") {
			t.Errorf("rpcLaunchArgs missing --mode rpc: %q", args)
		}

		cfg.Roles = map[string]RoleConfig{
			roleImplementer: {Effort: effortMedium},
		}
		args, err = rpcLaunchArgs(cfg, "rpc-1")
		if err != nil {
			t.Fatalf("rpcLaunchArgs with implementer effort: %v", err)
		}
		if v, ok := thinkingFlagValue(args); !ok || v != effortMedium {
			t.Errorf("rpcLaunchArgs --thinking = %q (%v), want %q in %q", v, ok, effortMedium, args)
		}
	})

	t.Run("rpcLaunchArgsForRole wires calibrated presets and custom defaults", func(t *testing.T) {
		cfg := baseCfg()
		cfg.Roles = map[string]RoleConfig{
			"security-review": {Worktree: boolPtr(false), Brief: roleReviewer},
			"housekeeping":    {Worktree: boolPtr(false)},
			"rev-inherit":     {Worktree: boolPtr(false), Brief: roleReviewer, Effort: effortInherit},
		}
		cases := []struct {
			role         string
			wantThinking string
		}{
			{roleImplementer, ""},
			{roleReviewer, effortHigh},
			{roleInvestigator, effortMedium},
			{roleRollout, effortLow},
			{roleAutoresearch, effortHigh},
			{"security-review", effortHigh},
			{"housekeeping", effortLow},
			{"rev-inherit", ""},
		}
		for _, tc := range cases {
			role, err := cfg.resolveRole(tc.role)
			if err != nil {
				t.Fatalf("resolveRole(%q): %v", tc.role, err)
			}
			args, err := rpcLaunchArgsForRole(cfg, "rpc-2", role)
			if err != nil {
				t.Fatalf("rpcLaunchArgsForRole(%q): %v", tc.role, err)
			}
			got, ok := thinkingFlagValue(args)
			if tc.wantThinking == "" {
				if ok {
					t.Errorf("role %q unexpectedly passed --thinking %q: %q", tc.role, got, args)
				}
			} else if !ok || got != tc.wantThinking {
				t.Errorf("role %q --thinking = %q (%v), want %q in %q", tc.role, got, ok, tc.wantThinking, args)
			}
		}
	})

	t.Run("rpcLaunchArgsForRole fails closed on invalid pi thinking level", func(t *testing.T) {
		cfg := baseCfg()
		bad := EffectiveRole{Name: "custom", Thinking: "turbo"}
		if _, err := rpcLaunchArgsForRole(cfg, "rpc-3", bad); err == nil || !strings.Contains(err.Error(), "invalid pi thinking level") {
			t.Fatalf("rpcLaunchArgsForRole(turbo) err = %v, want invalid pi thinking level", err)
		}
	})
}

func runRPCGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initRPCTestGitRepo(t *testing.T, defaultBranch string) (repo, remote string) {
	t.Helper()
	root := t.TempDir()
	remote = filepath.Join(root, "remote.git")
	repo = filepath.Join(root, "repo")
	if out, err := exec.Command("git", "init", "--bare", "-b", defaultBranch, remote).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "init", "-b", defaultBranch, repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runRPCGit(t, repo, "add", "README.md")
	runRPCGit(t, repo, "commit", "-m", "initial")
	runRPCGit(t, repo, "remote", "add", "origin", remote)
	runRPCGit(t, repo, "push", "-u", "origin", defaultBranch)
	runRPCGit(t, repo, "remote", "set-head", "origin", defaultBranch)
	return repo, remote
}

func TestRPCDispatchResolveBaseRef(t *testing.T) {
	t.Run("master repo with origin/HEAD ahead of local master and stale local main", func(t *testing.T) {
		repo, remote := initRPCTestGitRepo(t, "master")
		// Create a stale local main branch at the initial commit.
		runRPCGit(t, repo, "branch", "main", "master")
		// Advance origin/master via a second clone so local master and main both lag.
		other := filepath.Join(t.TempDir(), "other")
		if out, err := exec.Command("git", "clone", remote, other).CombinedOutput(); err != nil {
			t.Fatalf("git clone: %v\n%s", err, out)
		}
		if err := os.WriteFile(filepath.Join(other, "README.md"), []byte("v2-master\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runRPCGit(t, other, "add", "README.md")
		runRPCGit(t, other, "commit", "-m", "advance master")
		runRPCGit(t, other, "push", "origin", "master")
		runRPCGit(t, repo, "fetch", "origin")

		startRef, baseBranch := resolveRPCBaseRef(repo, "main")
		if startRef != "origin/master" || baseBranch != "master" {
			t.Fatalf("resolveRPCBaseRef = (%q, %q), want (origin/master, master)", startRef, baseBranch)
		}
	})

	t.Run("master repo with local master at origin/master and stale local main", func(t *testing.T) {
		repo, _ := initRPCTestGitRepo(t, "master")
		runRPCGit(t, repo, "branch", "main", "master")
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("v2-local-master\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runRPCGit(t, repo, "add", "README.md")
		runRPCGit(t, repo, "commit", "-m", "advance local master")
		runRPCGit(t, repo, "push", "origin", "master")

		startRef, baseBranch := resolveRPCBaseRef(repo, "main")
		if startRef != "master" || baseBranch != "master" {
			t.Fatalf("resolveRPCBaseRef = (%q, %q), want (master, master)", startRef, baseBranch)
		}
	})

	t.Run("master repo without origin/HEAD still prefers origin/master over stale local main", func(t *testing.T) {
		repo, _ := initRPCTestGitRepo(t, "master")
		runRPCGit(t, repo, "branch", "main", "master")
		runRPCGit(t, repo, "remote", "set-head", "origin", "--delete")

		startRef, baseBranch := resolveRPCBaseRef(repo, "main")
		if startRef != "master" || baseBranch != "master" {
			t.Fatalf("resolveRPCBaseRef = (%q, %q), want (master, master)", startRef, baseBranch)
		}
	})

	t.Run("main repo prefers fresher origin/main when local main lags", func(t *testing.T) {
		repo, remote := initRPCTestGitRepo(t, "main")
		other := filepath.Join(t.TempDir(), "other")
		if out, err := exec.Command("git", "clone", remote, other).CombinedOutput(); err != nil {
			t.Fatalf("git clone: %v\n%s", err, out)
		}
		if err := os.WriteFile(filepath.Join(other, "README.md"), []byte("v2-main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runRPCGit(t, other, "add", "README.md")
		runRPCGit(t, other, "commit", "-m", "advance main")
		runRPCGit(t, other, "push", "origin", "main")
		runRPCGit(t, repo, "fetch", "origin")

		startRef, baseBranch := resolveRPCBaseRef(repo, "main")
		if startRef != "origin/main" || baseBranch != "main" {
			t.Fatalf("resolveRPCBaseRef = (%q, %q), want (origin/main, main)", startRef, baseBranch)
		}
	})

	t.Run("dangling origin/HEAD falls back to live origin/main", func(t *testing.T) {
		repo, _ := initRPCTestGitRepo(t, "main")
		runRPCGit(t, repo, "branch", "master", "main")
		runRPCGit(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/master")

		startRef, baseBranch := resolveRPCBaseRef(repo, "main")
		if startRef != "main" || baseBranch != "main" {
			t.Fatalf("resolveRPCBaseRef = (%q, %q), want (main, main)", startRef, baseBranch)
		}
	})

	t.Run("custom non-default base_branch on origin is honored over origin/HEAD", func(t *testing.T) {
		repo, _ := initRPCTestGitRepo(t, "main")
		runRPCGit(t, repo, "checkout", "-b", "release/v2")
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("v2-release\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runRPCGit(t, repo, "add", "README.md")
		runRPCGit(t, repo, "commit", "-m", "release commit")
		runRPCGit(t, repo, "push", "-u", "origin", "release/v2")
		runRPCGit(t, repo, "checkout", "main")

		startRef, baseBranch := resolveRPCBaseRef(repo, "release/v2")
		if startRef != "release/v2" || baseBranch != "release/v2" {
			t.Fatalf("resolveRPCBaseRef = (%q, %q), want (release/v2, release/v2)", startRef, baseBranch)
		}
	})

	t.Run("offline repo without origin uses local main or falls back to local master", func(t *testing.T) {
		mainRepo := filepath.Join(t.TempDir(), "offline-main")
		if out, err := exec.Command("git", "init", "-b", "main", mainRepo).CombinedOutput(); err != nil {
			t.Fatalf("git init main: %v\n%s", err, out)
		}
		if err := os.WriteFile(filepath.Join(mainRepo, "a.txt"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runRPCGit(t, mainRepo, "add", "a.txt")
		runRPCGit(t, mainRepo, "commit", "-m", "init")
		if s, b := resolveRPCBaseRef(mainRepo, "main"); s != "main" || b != "main" {
			t.Fatalf("offline main resolveRPCBaseRef = (%q, %q), want (main, main)", s, b)
		}

		masterRepo := filepath.Join(t.TempDir(), "offline-master")
		if out, err := exec.Command("git", "init", "-b", "master", masterRepo).CombinedOutput(); err != nil {
			t.Fatalf("git init master: %v\n%s", err, out)
		}
		if err := os.WriteFile(filepath.Join(masterRepo, "a.txt"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runRPCGit(t, masterRepo, "add", "a.txt")
		runRPCGit(t, masterRepo, "commit", "-m", "init")
		if s, b := resolveRPCBaseRef(masterRepo, "main"); s != "master" || b != "master" {
			t.Fatalf("offline master resolveRPCBaseRef = (%q, %q), want (master, master)", s, b)
		}
	})
}

func TestRPCDispatchWorktreeBranchesFromResolvedMasterAndKeepsAutoresearchBaseRef(t *testing.T) {
	dir := fakeRoleTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))

	repo, remote := initRPCTestGitRepo(t, "master")
	staleMainSHA := runRPCGit(t, repo, "rev-parse", "HEAD")
	runRPCGit(t, repo, "branch", "main", staleMainSHA)

	// Advance origin/master ahead of both stale local main and local master.
	other := filepath.Join(t.TempDir(), "other")
	if out, err := exec.Command("git", "clone", remote, other).CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(other, "README.md"), []byte("fresh-master\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runRPCGit(t, other, "add", "README.md")
	runRPCGit(t, other, "commit", "-m", "fresh origin/master")
	runRPCGit(t, other, "push", "origin", "master")
	runRPCGit(t, repo, "fetch", "origin")
	originMasterSHA := runRPCGit(t, repo, "rev-parse", "origin/master")
	if originMasterSHA == staleMainSHA {
		t.Fatal("expected origin/master to advance past stale local main")
	}

	arDir := t.TempDir()
	arExt := filepath.Join(arDir, "index.ts")
	if err := os.WriteFile(arExt, []byte("export default function() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	harnessDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(harnessDir, "measure.sh"), []byte("#!/bin/sh\necho 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := hostsConfig()
	cfg.Repo = repo
	cfg.BaseBranch = "main"
	cfg.WorkerAgent = "pi"
	cfg.WorkerBackend = rpcBackend
	cfg.Autoresearch.ExtensionPath = arExt
	t.Setenv("FAKE_BEAD", `[{"id":"rpc-m1","title":"Master repo autoresearch","status":"open","labels":["next","role:autoresearch"]}]`)

	// Stub supervisor launch so the unit test stops right after worktree,
	// autoresearch manifest, and worker.json creation without execing go test.
	stopSentinel := errors.New("test-stop-before-supervisor")
	prevStart := startRPCSupervisor
	startRPCSupervisor = func(string) error { return stopSentinel }
	t.Cleanup(func() { startRPCSupervisor = prevStart })

	_, err := dispatchRPC(cfg, newHerdr(), "rpc-m1", DispatchOpts{
		Role:          roleAutoresearch,
		MaxIterations: 5,
		SpendUSD:      "10",
		HarnessDir:    harnessDir,
		By:            cfg.operatorName(),
	})
	if !errors.Is(err, stopSentinel) {
		t.Fatalf("dispatchRPC err = %v, want %v", err, stopSentinel)
	}

	wt := filepath.Join(rpcDir("rpc-m1"), "worktree")
	gotSHA := runRPCGit(t, wt, "rev-parse", "HEAD")
	if gotSHA != originMasterSHA {
		t.Fatalf("worktree HEAD = %s, want origin/master %s (stale main %s)", gotSHA, originMasterSHA, staleMainSHA)
	}
	// --no-track ensures the new branch does not track origin/master.
	if out, err := exec.Command("git", "-C", wt, "rev-parse", "--abbrev-ref", "@{u}").CombinedOutput(); err == nil {
		t.Fatalf("expected --no-track worktree branch, got upstream %q", strings.TrimSpace(string(out)))
	}
	manifest, _, err := loadAutoresearchManifest("rpc-m1")
	if err != nil {
		t.Fatalf("loadAutoresearchManifest: %v", err)
	}
	if manifest.BaseRef != "master" {
		t.Fatalf("autoresearch manifest BaseRef = %q, want %q", manifest.BaseRef, "master")
	}
}

func TestRPCDispatchExplicitRefusals(t *testing.T) {
	dir := fakeRoleTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))

	cfg := hostsConfig()
	cfg.WorkerBackend = rpcBackend
	cfg.Roles = map[string]RoleConfig{
		"browser": {Agent: "claude"},
	}

	t.Run("explicit --backend pi-rpc --focus fails closed", func(t *testing.T) {
		if _, err := dispatch(cfg, newHerdr(), "rpc-f1", DispatchOpts{Backend: rpcBackend, Focus: true}); err == nil || !strings.Contains(err.Error(), "pi-rpc has no pane") {
			t.Fatalf("err = %v, want pi-rpc has no pane", err)
		}
	})

	t.Run("explicit --backend pi-rpc --agent claude fails closed", func(t *testing.T) {
		if _, err := dispatch(cfg, newHerdr(), "rpc-a1", DispatchOpts{Backend: rpcBackend, Kind: "claude"}); err == nil || !strings.Contains(err.Error(), "pi-rpc requires --agent pi") {
			t.Fatalf("err = %v, want pi-rpc requires --agent pi", err)
		}
	})

	t.Run("explicit --backend pi-rpc --role browser fails closed", func(t *testing.T) {
		t.Setenv("FAKE_BEAD", `[{"id":"rpc-r1","title":"Browser task","status":"open","labels":["next"]}]`)
		if _, err := dispatch(cfg, newHerdr(), "rpc-r1", DispatchOpts{Backend: rpcBackend, Role: "browser"}); err == nil || !strings.Contains(err.Error(), `role "browser" sets agent "claude", but pi-rpc requires pi`) {
			t.Fatalf("err = %v, want non-pi role refusal", err)
		}
	})

	t.Run("explicit --backend pi-rpc with role:browser task label fails closed", func(t *testing.T) {
		t.Setenv("FAKE_BEAD", `[{"id":"rpc-r2","title":"Browser label task","status":"open","labels":["next","role:browser"]}]`)
		if _, err := dispatch(cfg, newHerdr(), "rpc-r2", DispatchOpts{Backend: rpcBackend}); err == nil || !strings.Contains(err.Error(), `role "browser" sets agent "claude", but pi-rpc requires pi`) {
			t.Fatalf("err = %v, want non-pi role refusal", err)
		}
	})
}
