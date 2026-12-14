package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func configureLookPath(installed ...string) func(string) (string, error) {
	return func(name string) (string, error) {
		if slices.Contains(installed, name) {
			return "/usr/local/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
}

func testConfigureEnv(t *testing.T, cfgPath string) configureEnv {
	t.Helper()
	dir := t.TempDir()
	self := filepath.Join(dir, "plugin", "bin", "quartermaster")
	if err := os.MkdirAll(filepath.Dir(self), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(self, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	return configureEnv{
		configPath:   cfgPath,
		workspaceCwd: "",
		cwd:          func() string { return "" },
		gitTopLevel:  func(string) string { return "" },
		gitRemoteURL: func(string) string { return "" },
		gitUserName:  func(string) string { return "" },
		osUsername:   func() (string, error) { return "alice", nil },
		lookPath:     configureLookPath("git", "bd", "herdr", "claude", "gh"),
		selfPath:     func() (string, error) { return self, nil },
		binDir:       filepath.Join(dir, "bin"),
		setView:      func() error { return nil },
	}
}

func loadGeneratedConfig(t *testing.T, cfgPath string) Config {
	t.Helper()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", filepath.Dir(cfgPath))
	t.Setenv("BEADS_DIR", "")
	cfg, err := loadConfig()
	if err != nil {
		b, _ := os.ReadFile(cfgPath)
		t.Fatalf("loadConfig(%s) failed: %v\ncontent:\n%s", cfgPath, err, b)
	}
	return cfg
}

func TestEnsureConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "quartermaster", "config.toml")
	top := func(d string) string {
		if d == "/ws/app/sub" {
			return "/ws/app"
		}
		return ""
	}

	if _, err := ensureConfig(path, "", "", func(string) string { return "" }); err == nil {
		t.Fatal("no repo anywhere must be an error")
	}
	msg, err := ensureConfig(path, "", "/ws/app/sub", top)
	if err != nil || !strings.Contains(msg, "repo = /ws/app") {
		t.Fatalf("the workspace's repo should be used: %q %v", msg, err)
	}
	b, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(b), `repo = "/ws/app"`) {
		t.Fatalf("config: %s", b)
	}
	if msg, _ := ensureConfig(path, "/other", "", top); !strings.Contains(msg, "left it alone") {
		t.Fatalf("an existing config must not be rewritten: %q", msg)
	}
	if b2, _ := os.ReadFile(path); string(b2) != string(b) {
		t.Fatal("config changed")
	}

	flagged := filepath.Join(dir, "flag", "config.toml")
	if msg, err := ensureConfig(flagged, "/ws/flag", "/ws/app/sub", top); err != nil || !strings.Contains(msg, "/ws/flag") {
		t.Fatalf("--repo wins over the workspace: %q %v", msg, err)
	}
}

func TestConfigureAutoDetectForge(t *testing.T) {
	cases := []struct {
		name        string
		remoteURL   string
		clis        []string
		wantForge   string
		wantSummary string
	}{
		{
			name:        "github ssh origin with gh on PATH",
			remoteURL:   "git@github.com:org/project.git",
			clis:        []string{"git", "bd", "herdr", "claude", "gh"},
			wantForge:   forgeGitHub,
			wantSummary: "GitHub (forge): on (github",
		},
		{
			name:        "github https origin with gh on PATH",
			remoteURL:   "https://github.com/org/project.git",
			clis:        []string{"git", "bd", "herdr", "claude", "gh"},
			wantForge:   forgeGitHub,
			wantSummary: "GitHub (forge): on (github",
		},
		{
			name:        "github enterprise cloud origin with gh on PATH",
			remoteURL:   "https://acme.ghe.com/org/project.git",
			clis:        []string{"git", "bd", "herdr", "claude", "gh"},
			wantForge:   forgeGitHub,
			wantSummary: "GitHub (forge): on (github",
		},
		{
			name:        "github origin without gh on PATH disables forge",
			remoteURL:   "git@github.com:org/project.git",
			clis:        []string{"git", "bd", "herdr", "claude"},
			wantForge:   forgeNone,
			wantSummary: "GitHub (forge): off (none — GitHub origin, but gh not on PATH)",
		},
		{
			name:        "gitlab origin with gh on PATH disables forge",
			remoteURL:   "git@gitlab.com:org/project.git",
			clis:        []string{"git", "bd", "herdr", "claude", "gh"},
			wantForge:   forgeNone,
			wantSummary: "GitHub (forge): off (none — non-GitHub origin)",
		},
		{
			name:        "bitbucket origin with gh on PATH disables forge",
			remoteURL:   "https://bitbucket.org/org/project.git",
			clis:        []string{"git", "bd", "herdr", "claude", "gh"},
			wantForge:   forgeNone,
			wantSummary: "GitHub (forge): off (none — non-GitHub origin)",
		},
		{
			name:        "local-only repo without origin disables forge",
			remoteURL:   "",
			clis:        []string{"git", "bd", "herdr", "claude", "gh"},
			wantForge:   forgeNone,
			wantSummary: "GitHub (forge): off (none — no origin remote)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "quartermaster", "config.toml")
			env := testConfigureEnv(t, cfgPath)
			env.workspaceCwd = "/ws/project"
			env.gitTopLevel = func(d string) string { return d }
			env.gitRemoteURL = func(string) string { return tc.remoteURL }
			env.lookPath = configureLookPath(tc.clis...)

			lines, err := configureWithEnv(Config{}, configureOpts{}, env)
			if err != nil {
				t.Fatalf("configureWithEnv: %v", err)
			}
			cfg := loadGeneratedConfig(t, cfgPath)
			if cfg.Forge != tc.wantForge {
				t.Fatalf("Forge = %q, want %q", cfg.Forge, tc.wantForge)
			}
			if cfg.Tracker != trackerNone || cfg.linearEnabled() {
				t.Fatalf("expected default tracker=none with linear disabled, got tracker=%q enabled=%v", cfg.Tracker, cfg.linearEnabled())
			}
			joined := strings.Join(lines, "\n")
			if !strings.Contains(joined, tc.wantSummary) {
				t.Fatalf("summary missing %q:\n%s", tc.wantSummary, joined)
			}
			if !strings.Contains(joined, "Linear (tracker): off") {
				t.Fatalf("summary missing Linear off line:\n%s", joined)
			}
			if !strings.Contains(joined, "Tailscale ([tap]): off") {
				t.Fatalf("summary missing Tailscale [tap] off line:\n%s", joined)
			}
		})
	}
}

func TestConfigureAutoDetectAgentCLI(t *testing.T) {
	cases := []struct {
		name        string
		clis        []string
		wantAgent   string
		wantWarning bool
	}{
		{name: "prefers claude when multiple installed", clis: []string{"git", "bd", "herdr", "agy", "pi", "codex", "claude"}, wantAgent: "claude"},
		{name: "picks codex when claude absent", clis: []string{"git", "bd", "herdr", "codex", "pi"}, wantAgent: "codex"},
		{name: "picks pi when claude and codex absent", clis: []string{"git", "bd", "herdr", "pi", "muse", "agy"}, wantAgent: "pi"},
		{name: "picks muse when earlier CLIs absent", clis: []string{"git", "bd", "herdr", "muse", "agy"}, wantAgent: "muse"},
		{name: "picks agy when only agy installed", clis: []string{"git", "bd", "herdr", "agy"}, wantAgent: "agy"},
		{name: "falls back to claude with note when none installed", clis: []string{"git", "bd", "herdr"}, wantAgent: "claude", wantWarning: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "quartermaster", "config.toml")
			env := testConfigureEnv(t, cfgPath)
			env.lookPath = configureLookPath(tc.clis...)

			lines, err := configureWithEnv(Config{}, configureOpts{Repo: "/ws/app"}, env)
			if err != nil {
				t.Fatalf("configureWithEnv: %v", err)
			}
			cfg := loadGeneratedConfig(t, cfgPath)
			if cfg.WorkerAgent != tc.wantAgent || cfg.CoordinatorAgent != tc.wantAgent {
				t.Fatalf("agents = worker:%q coordinator:%q, want %q", cfg.WorkerAgent, cfg.CoordinatorAgent, tc.wantAgent)
			}
			joined := strings.Join(lines, "\n")
			hasWarning := strings.Contains(joined, "no supported agent CLI")
			if hasWarning != tc.wantWarning {
				t.Fatalf("missing-agent warning = %v, want %v:\n%s", hasWarning, tc.wantWarning, joined)
			}
		})
	}
}

func TestConfigureAutoDetectBranchPrefix(t *testing.T) {
	cases := []struct {
		name       string
		osUser     string
		osErr      error
		gitUser    string
		wantPrefix string
	}{
		{name: "uses OS username", osUser: "alice", gitUser: "Alice Smith", wantPrefix: "alice/"},
		{name: "falls back to git user.name on OS error", osErr: errors.New("no user"), gitUser: "Bob Jones", wantPrefix: "bobjones/"},
		{name: "falls back to git user.name when OS username unusable", osUser: "---", gitUser: "carol-dev", wantPrefix: "carol-dev/"},
		{name: "falls back to qm/ when both unavailable", osErr: errors.New("no user"), gitUser: "", wantPrefix: "qm/"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "quartermaster", "config.toml")
			env := testConfigureEnv(t, cfgPath)
			env.osUsername = func() (string, error) { return tc.osUser, tc.osErr }
			env.gitUserName = func(string) string { return tc.gitUser }

			if _, err := configureWithEnv(Config{}, configureOpts{Repo: "/ws/app"}, env); err != nil {
				t.Fatalf("configureWithEnv: %v", err)
			}
			cfg := loadGeneratedConfig(t, cfgPath)
			if cfg.BranchPrefix != tc.wantPrefix {
				t.Fatalf("BranchPrefix = %q, want %q", cfg.BranchPrefix, tc.wantPrefix)
			}
		})
	}
}

func TestConfigureExplicitFlagOverrides(t *testing.T) {
	t.Run("explicit flags override all auto-detected values", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "quartermaster", "config.toml")
		env := testConfigureEnv(t, cfgPath)
		env.workspaceCwd = "/ws/ignored"
		env.gitTopLevel = func(d string) string { return d }
		env.gitRemoteURL = func(string) string { return "git@gitlab.com:org/repo.git" }
		env.lookPath = configureLookPath("git", "bd", "herdr", "claude")

		opts := configureOpts{
			Repo:         "/ws/custom",
			Forge:        "auto",
			Tracker:      "linear",
			Agent:        "pi",
			BranchPrefix: "team/dev/",
			Operator:     "alice",
		}
		lines, err := configureWithEnv(Config{}, opts, env)
		if err != nil {
			t.Fatalf("configureWithEnv: %v", err)
		}
		cfg := loadGeneratedConfig(t, cfgPath)
		if cfg.Repo != "/ws/custom" {
			t.Fatalf("Repo = %q, want /ws/custom", cfg.Repo)
		}
		if cfg.Forge != forgeAuto {
			t.Fatalf("Forge = %q, want auto", cfg.Forge)
		}
		if cfg.Tracker != trackerLinear || !cfg.linearEnabled() {
			t.Fatalf("Tracker = %q linearEnabled=%v, want linear/true", cfg.Tracker, cfg.linearEnabled())
		}
		if cfg.WorkerAgent != "pi" || cfg.CoordinatorAgent != "pi" {
			t.Fatalf("agents = worker:%q coordinator:%q, want pi/pi", cfg.WorkerAgent, cfg.CoordinatorAgent)
		}
		if cfg.BranchPrefix != "team/dev/" {
			t.Fatalf("BranchPrefix = %q, want team/dev/", cfg.BranchPrefix)
		}
		if cfg.Operator != "alice" || cfg.operatorName() != "alice" {
			t.Fatalf("Operator = %q, want alice", cfg.Operator)
		}

		joined := strings.Join(lines, "\n")
		if !strings.Contains(joined, "operator: alice (flag)") {
			t.Fatalf("summary missing operator flag line:\n%s", joined)
		}
		if !strings.Contains(joined, "Linear (tracker): on (linear — flag)") {
			t.Fatalf("summary missing Linear on line:\n%s", joined)
		}
	})

	t.Run("agent=auto keeps concrete coordinator_agent", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "quartermaster", "config.toml")
		env := testConfigureEnv(t, cfgPath)
		env.lookPath = configureLookPath("git", "bd", "herdr", "codex")

		if _, err := configureWithEnv(Config{}, configureOpts{Repo: "/ws/app", Agent: "auto"}, env); err != nil {
			t.Fatalf("configureWithEnv: %v", err)
		}
		cfg := loadGeneratedConfig(t, cfgPath)
		if cfg.WorkerAgent != "auto" {
			t.Fatalf("WorkerAgent = %q, want auto", cfg.WorkerAgent)
		}
		if cfg.CoordinatorAgent != "codex" || !validKinds[cfg.CoordinatorAgent] {
			t.Fatalf("CoordinatorAgent = %q, want concrete valid kind codex", cfg.CoordinatorAgent)
		}
	})

	t.Run("invalid flags fail without writing config", func(t *testing.T) {
		badCases := []struct {
			name string
			opts configureOpts
		}{
			{name: "unknown forge", opts: configureOpts{Repo: "/ws/app", Forge: "gitlab"}},
			{name: "blank forge", opts: configureOpts{Repo: "/ws/app", Forge: "   "}},
			{name: "unknown tracker", opts: configureOpts{Repo: "/ws/app", Tracker: "jira"}},
			{name: "unknown agent", opts: configureOpts{Repo: "/ws/app", Agent: "unknown"}},
			{name: "reserved operator", opts: configureOpts{Repo: "/ws/app", Operator: "coordinator"}},
			{name: "branch prefix with space", opts: configureOpts{Repo: "/ws/app", BranchPrefix: "bad prefix/"}},
			{name: "branch prefix with dotdot", opts: configureOpts{Repo: "/ws/app", BranchPrefix: "a..b/"}},
			{name: "branch prefix starting with dash", opts: configureOpts{Repo: "/ws/app", BranchPrefix: "-bad/"}},
			{name: "branch prefix ending with lock", opts: configureOpts{Repo: "/ws/app", BranchPrefix: "alice.lock/"}},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				cfgPath := filepath.Join(t.TempDir(), "quartermaster", "config.toml")
				env := testConfigureEnv(t, cfgPath)
				if _, err := configureWithEnv(Config{}, tc.opts, env); err == nil {
					t.Fatalf("expected error for %+v", tc.opts)
				}
				if _, err := os.Stat(cfgPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("invalid flags must not write config.toml: err=%v", err)
				}
			})
		}
	})
}

func TestConfigureCommentedExamplesAndIdempotency(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "quartermaster", "config.toml")
	env := testConfigureEnv(t, cfgPath)
	env.gitRemoteURL = func(string) string { return "git@gitlab.com:org/app.git" }

	lines1, err := configureWithEnv(Config{}, configureOpts{Repo: "/ws/app"}, env)
	if err != nil {
		t.Fatalf("first configure: %v", err)
	}
	raw1, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw1)
	for _, snippet := range []string{
		`# tracker = "linear"`,
		`# linear_prefixes = ["ENG"]`,
		`# linear_workspace = "your-workspace"`,
		`# [tap]`,
		`# operator = "human"`,
	} {
		if !strings.Contains(text, snippet) {
			t.Errorf("generated config missing commented example %q:\n%s", snippet, text)
		}
	}
	if !strings.Contains(strings.Join(lines1, "\n"), "wrote "+cfgPath) {
		t.Fatalf("expected wrote message:\n%s", strings.Join(lines1, "\n"))
	}

	// Second run with override flags must never modify existing config.toml.
	lines2, err := configureWithEnv(Config{}, configureOpts{
		Repo:         "/ws/other",
		Forge:        "github",
		Tracker:      "linear",
		Agent:        "codex",
		BranchPrefix: "other/",
		Operator:     "bob",
	}, env)
	if err != nil {
		t.Fatalf("second configure: %v", err)
	}
	raw2, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw2) != text {
		t.Fatalf("second configure overwrote config.toml!\nbefore:\n%s\nafter:\n%s", text, raw2)
	}
	joined2 := strings.Join(lines2, "\n")
	if !strings.Contains(joined2, "left it alone") {
		t.Fatalf("expected left-it-alone notice when flags passed on existing config:\n%s", joined2)
	}
	if !strings.Contains(joined2, "repo: /ws/app (configured)") {
		t.Fatalf("summary should reflect existing configured repo:\n%s", joined2)
	}
}

func TestConfigureExistingConfigSummaryAndViewFailure(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "quartermaster", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `repo = "/ws/existing"
branch_prefix = "ops/"
operator = "alice"
worker_agent = "pi"
coordinator_agent = "claude"
forge = "github"
gh_seconds = 0
tracker = "linear"
linear_prefixes = ["OPS"]
linear_workspace = "myteam"

[tap]
enabled = true
devices = ["myphone"]
`
	if err := os.WriteFile(cfgPath, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := loadGeneratedConfig(t, cfgPath)
	env := testConfigureEnv(t, cfgPath)
	env.lookPath = configureLookPath("git", "claude") // herdr missing on PATH
	env.setView = func() error { return errors.New("connection refused") }

	lines, err := configureWithEnv(cfg, configureOpts{}, env)
	if err != nil {
		t.Fatalf("configureWithEnv should succeed when herdr is not running: %v", err)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		cfgPath + " exists",
		"agent view not set (is herdr running?)",
		"repo: /ws/existing (configured)",
		"branch_prefix: ops/ (configured)",
		"operator: alice (configured)",
		"agents: worker=pi, coordinator=claude (configured)",
		"GitHub (forge): on (github; periodic gh polling disabled (gh_seconds = 0))",
		"Linear (tracker): on (linear, prefixes=OPS, workspace=myteam)",
		"Tailscale ([tap]): on (devices: myphone)",
		"required CLI(s) not found on PATH: herdr",
		"Next steps:",
		"quartermaster store init && quartermaster store doctor",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("summary missing %q:\n%s", want, joined)
		}
	}
	if !strings.Contains(configTemplate("/ws/app"), "[store]\nbackend = \"postgres\"\n") {
		t.Errorf("configTemplate missing [store] backend = postgres:\n%s", configTemplate("/ws/app"))
	}
	after, _ := os.ReadFile(cfgPath)
	if string(after) != existing {
		t.Fatal("existing config.toml was modified")
	}
}

func TestConfigureMainFlagWiring(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	stateDir := filepath.Join(tmp, "state")
	homeDir := filepath.Join(tmp, "home")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("HERDR_SOCKET_PATH", filepath.Join(tmp, "missing.sock"))
	t.Setenv("HERDR_PLUGIN_CONTEXT_JSON", "")

	err := run([]string{
		"configure",
		"--repo", "/ws/wired",
		"--forge", "none",
		"--tracker", "none",
		"--agent", "pi",
		"--branch-prefix", "wired/",
		"--operator", "alice",
	})
	if err != nil {
		t.Fatalf("run(configure): %v", err)
	}

	cfgPath := filepath.Join(cfgDir, "config.toml")
	var parsed Config
	if _, err := toml.DecodeFile(cfgPath, &parsed); err != nil {
		t.Fatalf("decode generated config: %v", err)
	}
	if parsed.Repo != "/ws/wired" || parsed.Forge != forgeNone || parsed.Tracker != trackerNone ||
		parsed.WorkerAgent != "pi" || parsed.CoordinatorAgent != "pi" ||
		parsed.BranchPrefix != "wired/" || parsed.Operator != "alice" {
		t.Fatalf("parsed config = %+v", parsed)
	}
	if _, err := os.Lstat(filepath.Join(homeDir, ".local", "bin", "quartermaster")); err != nil {
		t.Fatalf("expected CLI symlink: %v", err)
	}

	if err := run([]string{"configure", "--forge", "invalid"}); err == nil {
		t.Fatal("expected error for invalid --forge flag")
	}
}

func TestConfigureLiveGitDetection(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	initRepo := func(t *testing.T, remoteURL, userName string) string {
		t.Helper()
		repo := t.TempDir()
		runGit := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
		}
		runGit("init")
		if remoteURL != "" {
			runGit("remote", "add", "origin", remoteURL)
		}
		if userName != "" {
			runGit("config", "user.name", userName)
		}
		return repo
	}

	t.Run("real github repo detects repo root and github forge", func(t *testing.T) {
		repo := initRepo(t, "git@github.com:example/app.git", "Alice Example")
		sub := filepath.Join(repo, "pkg", "sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(t.TempDir(), "quartermaster", "config.toml")
		env := testConfigureEnv(t, cfgPath)
		env.workspaceCwd = sub
		env.gitTopLevel = gitTopLevel
		env.gitRemoteURL = gitRemoteOriginURL
		env.gitUserName = gitUserName
		env.lookPath = configureLookPath("git", "bd", "herdr", "claude", "gh")

		if _, err := configureWithEnv(Config{}, configureOpts{}, env); err != nil {
			t.Fatalf("configureWithEnv: %v", err)
		}
		cfg := loadGeneratedConfig(t, cfgPath)
		realRepo, _ := filepath.EvalSymlinks(repo)
		realCfgRepo, _ := filepath.EvalSymlinks(cfg.Repo)
		if realCfgRepo != realRepo {
			t.Fatalf("Repo = %q (%q), want %q", cfg.Repo, realCfgRepo, realRepo)
		}
		if cfg.Forge != forgeGitHub {
			t.Fatalf("Forge = %q, want github", cfg.Forge)
		}
	})

	t.Run("real gitlab repo falls back to git user.name and forge none", func(t *testing.T) {
		repo := initRepo(t, "https://gitlab.com/example/app.git", "Grace Hopper")
		cfgPath := filepath.Join(t.TempDir(), "quartermaster", "config.toml")
		env := testConfigureEnv(t, cfgPath)
		env.workspaceCwd = repo
		env.gitTopLevel = gitTopLevel
		env.gitRemoteURL = gitRemoteOriginURL
		env.gitUserName = gitUserName
		env.osUsername = func() (string, error) { return "", errors.New("unavailable") }
		env.lookPath = configureLookPath("git", "bd", "herdr", "codex", "gh")

		if _, err := configureWithEnv(Config{}, configureOpts{}, env); err != nil {
			t.Fatalf("configureWithEnv: %v", err)
		}
		cfg := loadGeneratedConfig(t, cfgPath)
		if cfg.Forge != forgeNone {
			t.Fatalf("Forge = %q, want none", cfg.Forge)
		}
		if cfg.BranchPrefix != "gracehopper/" {
			t.Fatalf("BranchPrefix = %q, want gracehopper/", cfg.BranchPrefix)
		}
		if cfg.WorkerAgent != "codex" || cfg.CoordinatorAgent != "codex" {
			t.Fatalf("agents = worker:%q coordinator:%q, want codex/codex", cfg.WorkerAgent, cfg.CoordinatorAgent)
		}
	})
}

func TestLinkCLI(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "plugin", "bin", "quartermaster")
	os.MkdirAll(filepath.Dir(self), 0o755)
	os.WriteFile(self, []byte("x"), 0o755)
	target := filepath.Join(dir, "bin", "quartermaster")

	if msg, err := linkCLI(self, target); err != nil || !strings.HasPrefix(msg, "linked") {
		t.Fatalf("%q %v", msg, err)
	}
	if msg, _ := linkCLI(self, target); !strings.Contains(msg, "already links") {
		t.Fatalf("repeat should be a no-op: %q", msg)
	}

	old := filepath.Join(dir, "old", "quartermaster")
	os.MkdirAll(filepath.Dir(old), 0o755)
	os.WriteFile(old, []byte("y"), 0o755)
	os.Remove(target)
	os.Symlink(old, target)
	if msg, err := linkCLI(self, target); err != nil || !strings.HasPrefix(msg, "linked") {
		t.Fatalf("an old link should be replaced: %q %v", msg, err)
	}
	// On macOS t.TempDir is under /var, a link to /private/var.
	realSelf, _ := filepath.EvalSymlinks(self)
	if dest, _ := filepath.EvalSymlinks(target); dest != realSelf {
		t.Fatalf("points at %s", dest)
	}

	os.Remove(target)
	os.WriteFile(target, []byte("mine"), 0o755)
	if msg, _ := linkCLI(self, target); !strings.Contains(msg, "real file") {
		t.Fatalf("a real file must be left alone: %q", msg)
	}
	if b, _ := os.ReadFile(target); string(b) != "mine" {
		t.Fatal("overwrote a real file")
	}
}
