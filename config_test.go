package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func TestLoadConfigVerifierValidation(t *testing.T) {
	writeCfg := func(t *testing.T, body string) string {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	t.Run("default strict config loads cleanly", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if cfg.Verifier.isLiveReadOnly() {
			t.Fatalf("default mode should stay strict, got %q", cfg.Verifier.effectiveMode())
		}
	})

	t.Run("opt-in live-readonly agy config loads and expands deny_paths", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeCfg(t, `
repo = "/tmp/repo"

[verifier]
backend = "agy"
mode = "live-readonly"
model = "example-model"
allow_commands = [
  "aws --profile viewer * describe-*",
  "aws --profile viewer * list-*",
  "cf --profile personal * get",
  "deployer get environments",
  "kubectl logs",
  "dig",
]
allow_http = true
allow_domains = ["example.com", "status.example.org"]
allow_mcp = ["grafana/query_prometheus", "victorialogs/query"]
deny_commands = ["helm"]
deny_mcp = ["slack/*"]
deny_paths = ["~/private-tokens"]
max_rounds = 3
minutes = 10
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if !cfg.Verifier.isLiveReadOnly() || cfg.Verifier.Backend != "agy" || cfg.Verifier.Model != "example-model" {
			t.Fatalf("unexpected verifier config: %+v", cfg.Verifier)
		}
		wantPath := filepath.Join(home, "private-tokens")
		if !slices.Equal(cfg.Verifier.DenyPaths, []string{wantPath}) {
			t.Fatalf("DenyPaths = %v, want [%s]", cfg.Verifier.DenyPaths, wantPath)
		}
		argv, err := cfg.Verifier.command()
		if err != nil || len(argv) == 0 || argv[0] != "agy" {
			t.Fatalf("command() = %v, %v", argv, err)
		}
	})

	t.Run("opt-in live-readonly claude config expands mcp_config", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeCfg(t, `
repo = "/tmp/repo"

[verifier]
backend = "claude"
mode = "live-readonly"
allow_commands = ["kubectl logs"]
allow_mcp = ["victorialogs/query"]
mcp_config = "~/.config/quartermaster/verifier-mcp.json"
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		wantMCP := filepath.Join(home, ".config/quartermaster/verifier-mcp.json")
		if cfg.Verifier.MCPConfig != wantMCP {
			t.Fatalf("MCPConfig = %q, want %q", cfg.Verifier.MCPConfig, wantMCP)
		}
	})

	t.Run("pi model families chain loads", func(t *testing.T) {
		writeCfg(t, `
repo = "/tmp/repo"

[verifier]
backend = "pi"
model_families = ["neon", "astra", "fable", "muse-wonderful"]
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if !slices.Equal(cfg.Verifier.ModelFamilies, []string{"neon", "astra", "fable", "muse-wonderful"}) {
			t.Fatalf("unexpected family chain: %+v", cfg.Verifier)
		}
	})

	invalid := map[string]struct {
		toml string
		want string
	}{
		"pi unknown model family rejected at load": {
			toml: "repo = \"/tmp/repo\"\n[verifier]\nbackend = \"pi\"\nmodel_families = [\"sonnet\"]\n",
			want: "unknown family",
		},
		"model_families on agy rejected at load": {
			toml: "repo = \"/tmp/repo\"\n[verifier]\nbackend = \"agy\"\nmodel_families = [\"neon\"]\n",
			want: "requires backend pi",
		},
		"model_families with pinned model rejected at load": {
			toml: "repo = \"/tmp/repo\"\n[verifier]\nbackend = \"pi\"\nmodel = \"provider/one\"\nmodel_families = [\"neon\"]\n",
			want: "cannot be combined with model",
		},
		"allow_commands without live-readonly mode": {
			toml: "repo = \"/tmp/repo\"\n[verifier]\nallow_commands = [\"dig\"]\n",
			want: `require mode = "live-readonly"`,
		},
		"allow_http without live-readonly mode": {
			toml: "repo = \"/tmp/repo\"\n[verifier]\nallow_http = true\n",
			want: `require mode = "live-readonly"`,
		},
		"pi backend rejects live-readonly": {
			toml: "repo = \"/tmp/repo\"\n[verifier]\nbackend = \"pi\"\nmode = \"live-readonly\"\n",
			want: "strictly filesystem-only",
		},
		"custom command rejects live-readonly": {
			toml: "repo = \"/tmp/repo\"\n[verifier]\ncommand = [\"/bin/true\"]\nmode = \"live-readonly\"\n",
			want: "cannot be combined",
		},
		"mutating allow_commands rejected": {
			toml: "repo = \"/tmp/repo\"\n[verifier]\nbackend = \"agy\"\nmode = \"live-readonly\"\nallow_commands = [\"kubectl delete\"]\n",
			want: "mutating subcommand",
		},
		"wildcard allow_mcp rejected": {
			toml: "repo = \"/tmp/repo\"\n[verifier]\nbackend = \"agy\"\nmode = \"live-readonly\"\nallow_mcp = [\"grafana/*\"]\n",
			want: "wildcards are forbidden",
		},
		"unknown mode rejected": {
			toml: "repo = \"/tmp/repo\"\n[verifier]\nmode = \"permissive\"\n",
			want: "unknown verifier mode",
		},
		"negative max_rounds rejected": {
			toml: "repo = \"/tmp/repo\"\n[verifier]\nmax_rounds = -1\n",
			want: "max_rounds",
		},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestLoadConfigIgnoreChecksValidation(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("defaults empty and fails closed", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if len(cfg.IgnoreChecks) != 0 {
			t.Fatalf("IgnoreChecks = %v, want empty", cfg.IgnoreChecks)
		}
	})

	t.Run("explicit empty list loads cleanly", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\nignore_checks = []\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if len(cfg.IgnoreChecks) != 0 {
			t.Fatalf("IgnoreChecks = %v, want empty", cfg.IgnoreChecks)
		}
	})

	t.Run("exact names and valid globs load cleanly", func(t *testing.T) {
		writeCfg(t, `
repo = "/tmp/repo"
ignore_checks = [
  "* (report-only)",
  "advisory/*",
  "Coverage Report",
  "check-[0-9]",
  "build [linux]",
]
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		want := []string{"* (report-only)", "advisory/*", "Coverage Report", "check-[0-9]", "build [linux]"}
		if !slices.Equal(cfg.IgnoreChecks, want) {
			t.Fatalf("IgnoreChecks = %v, want %v", cfg.IgnoreChecks, want)
		}
	})

	invalid := map[string]struct {
		toml string
		want string
	}{
		"empty pattern": {
			toml: "repo = \"/tmp/repo\"\nignore_checks = [\"\"]\n",
			want: "ignore_checks",
		},
		"whitespace-only pattern": {
			toml: "repo = \"/tmp/repo\"\nignore_checks = [\"   \"]\n",
			want: "ignore_checks",
		},
		"unclosed bracket": {
			toml: "repo = \"/tmp/repo\"\nignore_checks = [\"[unclosed\"]\n",
			want: "ignore_checks",
		},
		"unclosed bracket after prefix": {
			toml: "repo = \"/tmp/repo\"\nignore_checks = [\"scan-[report-only\"]\n",
			want: "ignore_checks",
		},
		"empty character class": {
			toml: "repo = \"/tmp/repo\"\nignore_checks = [\"scan-[]\"]\n",
			want: "ignore_checks",
		},
		"trailing escape": {
			toml: "repo = \"/tmp/repo\"\nignore_checks = [\"scan\\\\\"]\n",
			want: "ignore_checks",
		},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestLoadConfigReviewValidation(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("defaults load cleanly", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if len(cfg.Review.SecurityPaths) != 0 {
			t.Fatalf("SecurityPaths = %v, want empty", cfg.Review.SecurityPaths)
		}
		if got := cfg.Review.effectiveSecurityRole(); got != defaultReviewSecurityRole {
			t.Fatalf("effectiveSecurityRole() = %q, want %q", got, defaultReviewSecurityRole)
		}
		if !cfg.Review.autoTriggerEnabled() {
			t.Fatal("autoTriggerEnabled() = false, want true by default")
		}
		if cfg.Review.MaxRounds != 0 || cfg.Review.effectiveMaxRounds() != 0 {
			t.Fatalf("MaxRounds = %d, effectiveMaxRounds() = %d, want 0 (uncapped default)", cfg.Review.MaxRounds, cfg.Review.effectiveMaxRounds())
		}
	})

	t.Run("valid security_paths, custom security_role, max_rounds, and auto_trigger=false load cleanly", func(t *testing.T) {
		writeCfg(t, `
repo = "/tmp/repo"

[review]
max_rounds = 4
security_paths = [
  "**/auth/**",
  "**/iam/**",
  "**/.github/workflows/**",
  "**/migrations/**",
  "infra/*.tf",
]
security_role = "sec-reviewer"
auto_trigger = false
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if cfg.Review.MaxRounds != 4 || cfg.Review.effectiveMaxRounds() != 4 {
			t.Fatalf("MaxRounds = %d, effectiveMaxRounds() = %d, want 4", cfg.Review.MaxRounds, cfg.Review.effectiveMaxRounds())
		}
		wantPaths := []string{
			"**/auth/**",
			"**/iam/**",
			"**/.github/workflows/**",
			"**/migrations/**",
			"infra/*.tf",
		}
		if !slices.Equal(cfg.Review.SecurityPaths, wantPaths) {
			t.Fatalf("SecurityPaths = %v, want %v", cfg.Review.SecurityPaths, wantPaths)
		}
		if got := cfg.Review.effectiveSecurityRole(); got != "sec-reviewer" {
			t.Fatalf("effectiveSecurityRole() = %q, want sec-reviewer", got)
		}
		if cfg.Review.autoTriggerEnabled() {
			t.Fatal("autoTriggerEnabled() = true, want false")
		}
	})

	t.Run("explicit max_rounds = 0 loads cleanly as uncapped", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n[review]\nmax_rounds = 0\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if cfg.Review.MaxRounds != 0 || cfg.Review.effectiveMaxRounds() != 0 {
			t.Fatalf("MaxRounds = %d, effectiveMaxRounds() = %d, want 0", cfg.Review.MaxRounds, cfg.Review.effectiveMaxRounds())
		}
	})

	invalid := map[string]struct {
		toml string
		want string
	}{
		"negative max_rounds": {
			toml: "repo = \"/tmp/repo\"\n[review]\nmax_rounds = -1\n",
			want: "[review] max_rounds -1 is negative",
		},
		"empty security_paths entry": {
			toml: "repo = \"/tmp/repo\"\n[review]\nsecurity_paths = [\"\"]\n",
			want: "security_paths",
		},
		"whitespace security_paths entry": {
			toml: "repo = \"/tmp/repo\"\n[review]\nsecurity_paths = [\"   \"]\n",
			want: "security_paths",
		},
		"surrounding whitespace security_paths entry": {
			toml: "repo = \"/tmp/repo\"\n[review]\nsecurity_paths = [\" **/auth/** \"]\n",
			want: "surrounding whitespace",
		},
		"slashes-only security_paths entry": {
			toml: "repo = \"/tmp/repo\"\n[review]\nsecurity_paths = [\"///\"]\n",
			want: "no path segments",
		},
		"malformed glob bracket": {
			toml: "repo = \"/tmp/repo\"\n[review]\nsecurity_paths = [\"**/auth/[unclosed\"]\n",
			want: "security_paths",
		},
		"invalid security_role uppercase": {
			toml: "repo = \"/tmp/repo\"\n[review]\nsecurity_role = \"SecurityReview\"\n",
			want: "invalid security_role",
		},
		"invalid security_role spaces": {
			toml: "repo = \"/tmp/repo\"\n[review]\nsecurity_role = \"security review\"\n",
			want: "invalid security_role",
		},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestMatchPathGlob(t *testing.T) {
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"**/auth/**", "auth/login.go", true},
		{"**/auth/**", "pkg/auth/login.go", true},
		{"**/auth/**", "services/api/auth/v2/jwt.go", true},
		{"**/auth/**", "pkg/authz/login.go", false},
		{"**/auth/**", "myauth/login.go", false},
		{"**/iam/**", "infra/iam/policy.tf", true},
		{"**/iam/**", "iam/role.json", true},
		{"**/.github/workflows/**", ".github/workflows/ci.yml", true},
		{"**/.github/workflows/**", "sub/.github/workflows/deploy/prod.yml", true},
		{"**/.github/workflows/**", ".github/CODEOWNERS", false},
		{"**/migrations/**", "migrations/001_init.sql", true},
		{"**/migrations/**", "db/migrations/2026/up.sql", true},
		{"**/migrations/*.sql", "db/migrations/001.sql", true},
		{"**/migrations/*.sql", "db/migrations/sub/001.sql", false},
		{"**/*.tf", "main.tf", true},
		{"**/*.tf", "infra/network/main.tf", true},
		{"*.tf", "main.tf", true},
		{"*.tf", "infra/main.tf", false},
		{"infra/iam/**", "infra/iam/role.tf", true},
		{"infra/iam/**", "other/infra/iam/role.tf", false},
		{"**/auth/**", "./pkg/auth/token.go", true},
		{"**/auth/**", "", false},
	}
	for _, tc := range cases {
		if got := matchPathGlob(tc.pattern, tc.path); got != tc.want {
			t.Errorf("matchPathGlob(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestLoadConfigCouncilsValidation(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("defaults empty and loads cleanly", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if len(cfg.Councils) != 0 {
			t.Fatalf("Councils = %v, want empty", cfg.Councils)
		}
	})

	t.Run("valid panel with custom and built-in roles and defaults loads cleanly", func(t *testing.T) {
		writeCfg(t, `
repo = "/tmp/repo"

[roles.planner-a]
worktree = false
agent = "pi"
model = "provider/model-a"
brief = "investigator"
exclude_tools = ["edit", "write"]

[roles.planner-b]
worktree = false
agent = "pi"
model = "provider/model-b"
brief = "investigator"
exclude_tools = ["edit", "write"]

[roles.planner-chair]
worktree = false
agent = "pi"
model = "provider/model-chair"
brief = "investigator"
exclude_tools = ["edit", "write"]

[councils.default]
members = ["planner-a", "planner-b", "investigator"]
chair = "planner-chair"

[councils.fast]
members = ["planner-a", "planner-b"]
chair = "planner-a"
anonymize = false
min_quorum = 1
timeout_minutes = 10
auto_cleanup = false
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		def, ok := cfg.Councils["default"]
		if !ok {
			t.Fatal("missing default council")
		}
		if !def.anonymizeEnabled() {
			t.Fatal("default anonymize should be true")
		}
		if !def.autoCleanupEnabled() {
			t.Fatal("default auto_cleanup should be true")
		}
		if got := def.effectiveMinQuorum(); got != 3 {
			t.Fatalf("effectiveMinQuorum() = %d, want 3", got)
		}
		if got := def.effectiveTimeoutMinutes(); got != 20 {
			t.Fatalf("effectiveTimeoutMinutes() = %d, want 20", got)
		}

		fast, ok := cfg.Councils["fast"]
		if !ok {
			t.Fatal("missing fast council")
		}
		if fast.anonymizeEnabled() {
			t.Fatal("fast anonymize should be false")
		}
		if fast.autoCleanupEnabled() {
			t.Fatal("fast auto_cleanup should be false")
		}
		if got := fast.effectiveMinQuorum(); got != 1 {
			t.Fatalf("fast effectiveMinQuorum() = %d, want 1", got)
		}
		if got := fast.effectiveTimeoutMinutes(); got != 10 {
			t.Fatalf("fast effectiveTimeoutMinutes() = %d, want 10", got)
		}
	})

	rolesHeader := `
repo = "/tmp/repo"

[roles.planner-a]
worktree = false
brief = "investigator"

[roles.planner-b]
worktree = false
brief = "investigator"

[roles.planner-chair]
worktree = false
brief = "investigator"
`

	invalid := map[string]struct {
		toml string
		want string
	}{
		"invalid council name": {
			toml: rolesHeader + "\n[councils.\"Bad Name\"]\nmembers = [\"planner-a\", \"planner-b\"]\nchair = \"planner-chair\"\n",
			want: "invalid council name",
		},
		"missing members": {
			toml: rolesHeader + "\n[councils.default]\nchair = \"planner-chair\"\n",
			want: "at least 2 unique roles",
		},
		"single member": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\"]\nchair = \"planner-chair\"\n",
			want: "at least 2 unique roles",
		},
		"duplicate members": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\", \"planner-a\"]\nchair = \"planner-chair\"\n",
			want: "duplicate member role",
		},
		"empty member role": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\", \"\"]\nchair = \"planner-chair\"\n",
			want: "must be non-empty",
		},
		"whitespace member role": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\", \" planner-b \"]\nchair = \"planner-chair\"\n",
			want: "surrounding whitespace",
		},
		"unknown member role": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\", \"does-not-exist\"]\nchair = \"planner-chair\"\n",
			want: "unknown role",
		},
		"missing chair": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\", \"planner-b\"]\n",
			want: "chair role is required",
		},
		"unknown chair role": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\", \"planner-b\"]\nchair = \"mystery-chair\"\n",
			want: "unknown role",
		},
		"explicit zero min_quorum": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\", \"planner-b\"]\nchair = \"planner-chair\"\nmin_quorum = 0\n",
			want: "min_quorum",
		},
		"negative min_quorum": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\", \"planner-b\"]\nchair = \"planner-chair\"\nmin_quorum = -1\n",
			want: "min_quorum",
		},
		"min_quorum exceeds member count": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\", \"planner-b\"]\nchair = \"planner-chair\"\nmin_quorum = 3\n",
			want: "min_quorum",
		},
		"explicit zero timeout_minutes": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\", \"planner-b\"]\nchair = \"planner-chair\"\ntimeout_minutes = 0\n",
			want: "timeout_minutes",
		},
		"negative timeout_minutes": {
			toml: rolesHeader + "\n[councils.default]\nmembers = [\"planner-a\", \"planner-b\"]\nchair = \"planner-chair\"\ntimeout_minutes = -5\n",
			want: "timeout_minutes",
		},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestLoadConfigWorktreesValidation(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("defaults to cow=auto and empty directory/include", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if got := cfg.Worktrees.cowMode(); got != worktreeCowAuto {
			t.Fatalf("cowMode() = %q, want %q", got, worktreeCowAuto)
		}
		if cfg.Worktrees.Directory != "" || len(cfg.Worktrees.Include) != 0 {
			t.Fatalf("unexpected default worktrees config: %+v", cfg.Worktrees)
		}
	})

	t.Run("valid cow, tilde directory expansion, and include patterns load cleanly", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeCfg(t, `
repo = "/tmp/repo"

[worktrees]
cow = "always"
directory = "~/worktrees"

[worktrees.include]
"*" = [".env", ".env.local"]
app = ["node_modules/", ".venv/", "packages/*/node_modules/", "**/cache/"]
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if got := cfg.Worktrees.cowMode(); got != worktreeCowAlways {
			t.Fatalf("cowMode() = %q, want %q", got, worktreeCowAlways)
		}
		wantDir := filepath.Join(home, "worktrees")
		if cfg.Worktrees.Directory != wantDir {
			t.Fatalf("Directory = %q, want %q", cfg.Worktrees.Directory, wantDir)
		}
		if !slices.Equal(cfg.Worktrees.Include["*"], []string{".env", ".env.local"}) {
			t.Fatalf("Include[*] = %v", cfg.Worktrees.Include["*"])
		}
		if !slices.Equal(cfg.Worktrees.Include["app"], []string{"node_modules/", ".venv/", "packages/*/node_modules/", "**/cache/"}) {
			t.Fatalf("Include[app] = %v", cfg.Worktrees.Include["app"])
		}
	})

	t.Run("cow=off loads cleanly", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n[worktrees]\ncow = \"off\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if got := cfg.Worktrees.cowMode(); got != worktreeCowOff {
			t.Fatalf("cowMode() = %q, want %q", got, worktreeCowOff)
		}
	})

	invalid := map[string]struct {
		toml string
		want string
	}{
		"unknown cow mode": {
			toml: "repo = \"/tmp/repo\"\n[worktrees]\ncow = \"force\"\n",
			want: "unknown cow mode",
		},
		"uppercase cow mode": {
			toml: "repo = \"/tmp/repo\"\n[worktrees]\ncow = \"AUTO\"\n",
			want: "unknown cow mode",
		},
		"relative directory": {
			toml: "repo = \"/tmp/repo\"\n[worktrees]\ndirectory = \"worktrees\"\n",
			want: "absolute path or start with ~/",
		},
		"bare tilde directory": {
			toml: "repo = \"/tmp/repo\"\n[worktrees]\ndirectory = \"~\"\n",
			want: "absolute path or start with ~/",
		},
		"whitespace around directory": {
			toml: "repo = \"/tmp/repo\"\n[worktrees]\ndirectory = \" /tmp/wt \"\n",
			want: "surrounding whitespace",
		},
		"invalid include repo key slash": {
			toml: "repo = \"/tmp/repo\"\n[worktrees.include]\n\"a/b\" = [\".env\"]\n",
			want: "invalid repo key",
		},
		"invalid include repo key dotdot": {
			toml: "repo = \"/tmp/repo\"\n[worktrees.include]\n\"..\" = [\".env\"]\n",
			want: "invalid repo key",
		},
		"empty include pattern": {
			toml: "repo = \"/tmp/repo\"\n[worktrees.include]\n\"*\" = [\"\"]\n",
			want: "must be non-empty",
		},
		"surrounding whitespace include pattern": {
			toml: "repo = \"/tmp/repo\"\n[worktrees.include]\n\"*\" = [\" .env \"]\n",
			want: "surrounding whitespace",
		},
		"absolute include pattern": {
			toml: "repo = \"/tmp/repo\"\n[worktrees.include]\n\"*\" = [\"/etc/passwd\"]\n",
			want: "must be relative",
		},
		"parent traversal include pattern": {
			toml: "repo = \"/tmp/repo\"\n[worktrees.include]\n\"*\" = [\"../secret\"]\n",
			want: "invalid path segment",
		},
		"nested traversal include pattern": {
			toml: "repo = \"/tmp/repo\"\n[worktrees.include]\n\"*\" = [\"a/../../b\"]\n",
			want: "invalid path segment",
		},
		"dot include pattern": {
			toml: "repo = \"/tmp/repo\"\n[worktrees.include]\n\"*\" = [\".\"]\n",
			want: "invalid path segment",
		},
		"git dir include pattern": {
			toml: "repo = \"/tmp/repo\"\n[worktrees.include]\n\"*\" = [\".git/config\"]\n",
			want: "must not reference .git",
		},
		"backslash include pattern": {
			toml: "repo = \"/tmp/repo\"\n[worktrees.include]\n\"*\" = [\"foo\\\\bar\"]\n",
			want: "forward slashes",
		},
		"malformed glob include pattern": {
			toml: "repo = \"/tmp/repo\"\n[worktrees.include]\n\"*\" = [\"packages/[unclosed/node_modules\"]\n",
			want: "syntax error",
		},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestLoadConfigScheduleAllowActionsValidation(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("valid allow_actions loads cleanly", func(t *testing.T) {
		writeCfg(t, `
repo = "/tmp/repo"

[schedules.pr-review]
every = "30m"
title = "Periodic PR review"
role = "reviewer"
autonomy = 5
allow_actions = ["approve", "post"]

[schedules.empty-allow]
every = "1h"
title = "Empty allow_actions"
allow_actions = []
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if got := cfg.Schedules["pr-review"].AllowActions; !slices.Equal(got, []string{"approve", "post"}) {
			t.Fatalf("pr-review AllowActions = %v, want [approve post]", got)
		}
		if got := cfg.Schedules["empty-allow"].AllowActions; len(got) != 0 {
			t.Fatalf("empty-allow AllowActions = %v, want empty", got)
		}
	})

	base := "repo = \"/tmp/repo\"\n[schedules.pr-review]\nevery = \"30m\"\ntitle = \"Periodic PR review\"\n"
	invalid := map[string]struct {
		toml string
		want string
	}{
		"empty entry": {
			toml: base + "allow_actions = [\"\"]\n",
			want: "must be non-empty",
		},
		"whitespace-only entry": {
			toml: base + "allow_actions = [\"   \"]\n",
			want: "must be non-empty",
		},
		"surrounding whitespace": {
			toml: base + "allow_actions = [\" approve \"]\n",
			want: "without surrounding whitespace",
		},
		"unknown action": {
			toml: base + "allow_actions = [\"bogus\"]\n",
			want: "unknown action",
		},
		"wildcard action": {
			toml: base + "allow_actions = [\"*\"]\n",
			want: "unknown action",
		},
		"uppercase action": {
			toml: base + "allow_actions = [\"APPROVE\"]\n",
			want: "unknown action",
		},
		"meta classifier action": {
			toml: base + "allow_actions = [\"classifier\"]\n",
			want: "not permitted on standing schedules",
		},
		"meta loosen-settings action": {
			toml: base + "allow_actions = [\"loosen-settings\"]\n",
			want: "not permitted on standing schedules",
		},
		"duplicate action": {
			toml: base + "allow_actions = [\"approve\", \"approve\"]\n",
			want: "duplicate allow_actions entry",
		},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestLoadConfigCoordinatorModeValidation(t *testing.T) {
	writeCfg := func(t *testing.T, body string) string {
		t.Helper()
		dir := t.TempDir()
		state := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		t.Setenv("QUARTERMASTER_STATE_DIR", state)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return state
	}

	t.Run("omitted is direct with inert defaults", func(t *testing.T) {
		state := writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if cfg.CoordinatorMode != "" || cfg.coordinatorMode() != coordinatorModeDirect || cfg.Delegated() {
			t.Fatalf("mode = %q (%q), delegated=%v; want direct", cfg.CoordinatorMode, cfg.coordinatorMode(), cfg.Delegated())
		}
		if cfg.DelegatedConfig != (DelegatedConfig{}) {
			t.Fatalf("Delegated = %+v, want zero", cfg.DelegatedConfig)
		}
		if got := cfg.execBackend(); got != execBackendHerdr {
			t.Fatalf("execBackend() = %q for coordinator_agent %q, want %q", got, cfg.CoordinatorAgent, execBackendHerdr)
		}
		if got := cfg.deskAgent(); got != cfg.CoordinatorAgent {
			t.Fatalf("deskAgent() = %q, want the coordinator agent %q", got, cfg.CoordinatorAgent)
		}
		if got := cfg.deskName(); got != toolName+"-desk" {
			t.Fatalf("deskName() = %q", got)
		}
		if got, want := cfg.deskDir(), filepath.Join(state, "desk"); got != want {
			t.Fatalf("deskDir() = %q, want %q", got, want)
		}
		if got := cfg.escalatePromptAfter(); got != defaultEscalatePromptSeconds*time.Second {
			t.Fatalf("escalatePromptAfter() = %v", got)
		}
		if got := cfg.escalateNeedsMeAfter(); got != defaultEscalateNeedsMeSeconds*time.Second {
			t.Fatalf("escalateNeedsMeAfter() = %v", got)
		}
	})

	t.Run("explicit direct matches omitted", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		omitted, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		writeCfg(t, "repo = \"/tmp/repo\"\ncoordinator_mode = \"direct\"\n")
		direct, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if direct.Delegated() || direct.coordinatorMode() != omitted.coordinatorMode() {
			t.Fatalf("direct = %q, omitted = %q", direct.coordinatorMode(), omitted.coordinatorMode())
		}
		direct.CoordinatorMode = ""
		if !reflect.DeepEqual(direct, omitted) {
			t.Fatalf("coordinator_mode = \"direct\" changed other settings:\n%+v\n%+v", direct, omitted)
		}
	})

	t.Run("delegated with the pi harness and pi defaults to pi-rpc", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\ncoordinator_agent = \"pi\"\ncoordinator_mode = \"delegated\"\ncoordinator_harness = \"pi\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if !cfg.Delegated() || cfg.coordinatorMode() != coordinatorModeDelegated {
			t.Fatalf("mode = %q, want delegated", cfg.coordinatorMode())
		}
		if cfg.execBackend() != rpcBackend || cfg.deskAgent() != "pi" {
			t.Fatalf("execBackend() = %q, deskAgent() = %q", cfg.execBackend(), cfg.deskAgent())
		}
	})

	t.Run("delegated overrides load", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeCfg(t, `
repo = "/tmp/repo"
coordinator_agent = "pi"
coordinator_mode = "delegated"

[delegated]
desk_agent = "claude"
desk_name = "qm-desk"
exec_backend = "herdr"
desk_dir = "~/qm-desk"
escalate_prompt_seconds = 0
escalate_needs_me_seconds = 120
task_coordinators = 3
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if cfg.deskAgent() != "claude" || cfg.deskName() != "qm-desk" || cfg.execBackend() != execBackendHerdr {
			t.Fatalf("desk %q/%q, exec %q", cfg.deskAgent(), cfg.deskName(), cfg.execBackend())
		}
		if got, want := cfg.deskDir(), filepath.Join(home, "qm-desk"); got != want {
			t.Fatalf("deskDir() = %q, want %q", got, want)
		}
		if cfg.escalatePromptAfter() != 0 {
			t.Fatalf("escalatePromptAfter() = %v, want 0", cfg.escalatePromptAfter())
		}
		if cfg.escalateNeedsMeAfter() != 2*time.Minute {
			t.Fatalf("escalateNeedsMeAfter() = %v, want 2m", cfg.escalateNeedsMeAfter())
		}
		if cfg.DelegatedConfig.TaskCoordinators != 3 {
			t.Fatalf("task_coordinators = %d, want 3", cfg.DelegatedConfig.TaskCoordinators)
		}
	})

	t.Run("a long coordinator_name only matters once delegated", func(t *testing.T) {
		long := "coordinator-with-a-long-name-x"
		writeCfg(t, "repo = \"/tmp/repo\"\ncoordinator_name = \""+long+"\"\n")
		if _, err := loadConfig(); err != nil {
			t.Fatalf("direct mode rejected a long coordinator_name: %v", err)
		}
		writeCfg(t, "repo = \"/tmp/repo\"\ncoordinator_mode = \"delegated\"\ncoordinator_name = \""+long+"\"\n")
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "desk_name") {
			t.Fatalf("delegated default desk name over the herdr limit: err = %v", err)
		}
		writeCfg(t, "repo = \"/tmp/repo\"\ncoordinator_mode = \"delegated\"\ncoordinator_name = \""+long+"\"\n[delegated]\ndesk_name = \"desk\"\n")
		if _, err := loadConfig(); err != nil {
			t.Fatalf("explicit desk_name: %v", err)
		}
	})

	invalid := map[string]struct {
		toml string
		want string
	}{
		"unknown mode":               {"coordinator_mode = \"layered\"\n", "unknown coordinator_mode"},
		"uppercase mode":             {"coordinator_mode = \"Delegated\"\n", "unknown coordinator_mode"},
		"unknown exec backend":       {"[delegated]\nexec_backend = \"tmux\"\n", "unknown exec_backend"},
		"pi-rpc without pi":          {"coordinator_agent = \"claude\"\n[delegated]\nexec_backend = \"pi-rpc\"\n", "runs pi only"},
		"desk agent with a space":    {"[delegated]\ndesk_agent = \"pi --x\"\n", "desk_agent"},
		"desk agent path":            {"[delegated]\ndesk_agent = \"../pi\"\n", "desk_agent"},
		"desk name uppercase":        {"[delegated]\ndesk_name = \"Desk\"\n", "desk_name"},
		"desk name too long":         {"[delegated]\ndesk_name = \"" + strings.Repeat("f", herdrNameMax+1) + "\"\n", "desk_name"},
		"desk name is coordinator":   {"coordinator_mode = \"delegated\"\n[delegated]\ndesk_name = \"quartermaster\"\n", "must differ from coordinator_name"},
		"relative desk dir":          {"[delegated]\ndesk_dir = \"desk\"\n", "absolute path or start with ~/"},
		"bare tilde desk dir":        {"[delegated]\ndesk_dir = \"~\"\n", "absolute path or start with ~/"},
		"whitespace desk dir":        {"[delegated]\ndesk_dir = \" /tmp/desk \"\n", "surrounding whitespace"},
		"negative escalation":        {"[delegated]\nescalate_prompt_seconds = -1\n", "negative"},
		"negative needs_me deadline": {"[delegated]\nescalate_needs_me_seconds = -1\n", "escalate_needs_me_seconds -1 is negative"},
		"negative task coordinators": {"[delegated]\ntask_coordinators = -1\n", "task_coordinators must be between 0 (off) and 100"},
		"too many task coordinators": {"[delegated]\ntask_coordinators = 101\n", "task_coordinators must be between 0 (off) and 100"},
		"unknown delegated key":      {"[delegated]\nexec_backed = \"herdr\"\n", "unknown setting \"exec_backed\""},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, "repo = \"/tmp/repo\"\n"+tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}

	t.Run("reject/desk dir is the coordinator home", func(t *testing.T) {
		state := writeCfg(t, "repo = \"/tmp/repo\"\n")
		writeCfg(t, "repo = \"/tmp/repo\"\n[delegated]\ndesk_dir = \""+filepath.Join(state, "coordinator")+"\"\n")
		t.Setenv("QUARTERMASTER_STATE_DIR", state)
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "coordinator's home") {
			t.Fatalf("loadConfig() err = %v, want coordinator home rejection", err)
		}
	})
}

func TestV2AuthB_ConfigDefaultOffT2bAndCustodyValidation(t *testing.T) {
	def := defaultConfig()
	if def.Tap.Enabled || def.Tap.V1DecisionAnswerEnabled || len(def.Tap.ExclusiveNonAgentDevices) != 0 {
		t.Fatalf("default Tap config must keep T2b off and exclusive devices empty: %+v", def.Tap)
	}
	if def.isAuthoritativeV2() || def.Authority.Mode != "" {
		t.Fatalf("default Authority config must be disabled: %+v", def.Authority)
	}

	cfgBadT2b := Config{Tap: TapConfig{Enabled: false, V1DecisionAnswerEnabled: true}}
	if err := cfgBadT2b.validateTap(); err == nil {
		t.Fatalf("expected error enabling v1_decision_answer_enabled while tap is disabled")
	}

	cfgBadExcl := Config{Tap: TapConfig{
		Enabled:                  true,
		Devices:                  []string{"phone-1"},
		ExclusiveNonAgentDevices: []string{"tablet-2"},
	}}
	if err := cfgBadExcl.validateTap(); err == nil {
		t.Fatalf("expected error listing non-allowlisted device in exclusive_non_agent_devices")
	}

	pub1, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	opUID := uint32(1000)

	cfgOK := Config{
		Tap: TapConfig{
			Enabled:                  true,
			Devices:                  []string{"phone-1", "laptop-shared"},
			V1DecisionAnswerEnabled:  true,
			ExclusiveNonAgentDevices: []string{"phone-1"},
		},
		Authority: WaitAuthorityConfig{
			Mode:                  WorkAuthorityV2,
			InstallationID:        "inst-test-1",
			HistoryLineage:        "inst-auth-0000000000000001",
			Epoch:                 1,
			ConfiguredOperatorUID: &opUID,
			WorkerUIDs:            []uint32{2001},
			OperatorKeys: []OperatorKeyConfig{{
				OperatorChannelID: "op-key-choice-1",
				Scope:             string(waitauthority.ScopeHumanChoice),
				Algorithm:         "ed25519",
				PublicKeyHex:      hex.EncodeToString(pub1),
			}},
			OperatorSockets: []OperatorSocketConfig{{
				OperatorChannelID: "op-sock-choice-1",
				Scope:             string(waitauthority.ScopeHumanChoice),
				SocketPath:        "/run/qm-test/choice.sock",
				Mode:              0o600,
			}},
		},
	}
	if err := cfgOK.validateTap(); err != nil {
		t.Fatalf("validateTap: %v", err)
	}
	if err := cfgOK.validateAuthority(); err != nil {
		t.Fatalf("validateAuthority: %v", err)
	}
	custody, err := cfgOK.WaitAuthorityCustodyConfig()
	if err != nil {
		t.Fatalf("WaitAuthorityCustodyConfig: %v", err)
	}
	if !custody.RemoteDevices["phone-1"].ExclusiveNonAgentEndpoint {
		t.Fatalf("phone-1 should be exclusive_non_agent_endpoint=true")
	}
	if custody.RemoteDevices["laptop-shared"].ExclusiveNonAgentEndpoint {
		t.Fatalf("laptop-shared must default to exclusive_non_agent_endpoint=false")
	}

	cfgCollide := cfgOK
	cfgCollide.Authority.OperatorSockets = []OperatorSocketConfig{{
		OperatorChannelID: "op-key-choice-1",
		Scope:             string(waitauthority.ScopeHumanChoice),
		SocketPath:        "/run/qm-test/choice.sock",
		Mode:              0o600,
	}}
	if err := cfgCollide.validateAuthority(); err == nil || !strings.Contains(err.Error(), "disjoint") {
		t.Fatalf("expected disjoint channel_id rejection, got %v", err)
	}

	cfgBadMode := cfgOK
	cfgBadMode.Authority.OperatorSockets = []OperatorSocketConfig{{
		OperatorChannelID: "op-sock-choice-1",
		Scope:             string(waitauthority.ScopeHumanChoice),
		SocketPath:        "/run/qm-test/choice.sock",
		Mode:              0o660,
	}}
	if err := cfgBadMode.validateAuthority(); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("expected 0600 socket mode rejection, got %v", err)
	}
}

func TestT3_ConfigDefaultOffD9AndDeviceCeilingValidation(t *testing.T) {
	def := defaultConfig()
	if def.Tap.V1RemoteRunsEnabled || len(def.Tap.V1RemoteRunAllowedVerbs) != 0 || len(def.Tap.V1RemoteRunPolicies) != 0 {
		t.Fatalf("default Tap config must keep T3 D9 gate off and policies empty: %+v", def.Tap)
	}

	validPolicy := TapRemoteRunPolicy{
		Device:            "phone-1",
		AllowGoal:         true,
		AllowedVerbs:      []string{"MERGE"},
		AllowCancel:       true,
		CancelTargetKinds: []string{"run", "effect_slot"},
		AllowedBeads:      []string{"work-0142"},
	}

	cases := []struct {
		name    string
		tap     TapConfig
		wantErr string
	}{
		{
			name: "t3 enabled without tap enabled",
			tap: TapConfig{
				Enabled:             false,
				V1RemoteRunsEnabled: true,
				V1RemoteRunPolicies: []TapRemoteRunPolicy{validPolicy},
			},
			wantErr: "v1_remote_runs_enabled requires [tap] enabled",
		},
		{
			name: "t3 enabled with zero device policies fails closed",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunsEnabled:      true,
			},
			wantErr: "v1_remote_run_policies",
		},
		{
			name: "server allowed verbs forbids delegated CLOSE",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunsEnabled:      true,
				V1RemoteRunAllowedVerbs:  []string{"CLOSE"},
				V1RemoteRunPolicies:      []TapRemoteRunPolicy{validPolicy},
			},
			wantErr: "forbids CLOSE",
		},
		{
			name: "server allowed verbs forbids ANSWER",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunsEnabled:      true,
				V1RemoteRunAllowedVerbs:  []string{"ANSWER"},
				V1RemoteRunPolicies:      []TapRemoteRunPolicy{validPolicy},
			},
			wantErr: "forbids ANSWER",
		},
		{
			name: "server allowed verbs rejects unknown or padded verbs",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunAllowedVerbs:  []string{" MERGE "},
			},
			wantErr: "unpadded",
		},
		{
			name: "server allowed verbs rejects duplicates",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunAllowedVerbs:  []string{"MERGE", "merge"},
			},
			wantErr: "duplicate verb",
		},
		{
			name: "policy forbids shared device missing from exclusive_non_agent_devices",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1", "laptop-shared"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunsEnabled:      true,
				V1RemoteRunPolicies: []TapRemoteRunPolicy{{
					Device:    "laptop-shared",
					AllowGoal: true,
				}},
			},
			wantErr: "exclusive_non_agent_devices",
		},
		{
			name: "policy forbids device absent from tap devices allowlist",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunsEnabled:      true,
				V1RemoteRunPolicies: []TapRemoteRunPolicy{{
					Device:    "rogue-2",
					AllowGoal: true,
				}},
			},
			wantErr: "must also appear in [tap] devices",
		},
		{
			name: "policy forbids CLOSE in device allowed_verbs",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunsEnabled:      true,
				V1RemoteRunPolicies: []TapRemoteRunPolicy{{
					Device:       "phone-1",
					AllowGoal:    true,
					AllowedVerbs: []string{"CLOSE"},
				}},
			},
			wantErr: "forbids CLOSE",
		},
		{
			name: "policy forbids decision_presentation cancel kind",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunsEnabled:      true,
				V1RemoteRunPolicies: []TapRemoteRunPolicy{{
					Device:            "phone-1",
					AllowCancel:       true,
					CancelTargetKinds: []string{"decision_presentation"},
				}},
			},
			wantErr: "forbids",
		},
		{
			name: "policy rejects cancel_target_kinds when allow_cancel is false",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunsEnabled:      true,
				V1RemoteRunPolicies: []TapRemoteRunPolicy{{
					Device:            "phone-1",
					AllowGoal:         true,
					AllowCancel:       false,
					CancelTargetKinds: []string{"run"},
				}},
			},
			wantErr: "requires allow_cancel",
		},
		{
			name: "policy rejects duplicate devices",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunsEnabled:      true,
				V1RemoteRunPolicies: []TapRemoteRunPolicy{
					{Device: "phone-1", AllowGoal: true},
					{Device: "PHONE-1.example.ts.net", AllowCancel: true},
				},
			},
			wantErr: "duplicate policy",
		},
		{
			name: "policy rejects invalid bead id",
			tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"phone-1"},
				ExclusiveNonAgentDevices: []string{"phone-1"},
				V1RemoteRunsEnabled:      true,
				V1RemoteRunPolicies: []TapRemoteRunPolicy{{
					Device:       "phone-1",
					AllowGoal:    true,
					AllowedBeads: []string{"../escape"},
				}},
			},
			wantErr: "invalid bead id",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Tap: tc.tap}
			err := cfg.validateTap()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateTap() = %v, want substring %q", err, tc.wantErr)
			}
		})
	}

	// Valid TOML load round-trip and helper behavior.
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
	cfgPath := filepath.Join(dir, "config.toml")
	raw := `
repo = "/tmp/repo"

[tap]
enabled = true
devices = ["phone-1", "laptop-shared"]
exclusive_non_agent_devices = ["phone-1"]
v1_remote_runs_enabled = true
v1_remote_run_allowed_verbs = ["MERGE", "DISPATCH"]

[[tap.v1_remote_run_policies]]
device = "phone-1"
allow_goal = true
allowed_verbs = ["MERGE"]
allow_cancel = true
allowed_beads = ["work-0142"]
cancel_own_only = true
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig valid T3 config: %v", err)
	}
	if !loaded.Tap.V1RemoteRunsEnabled || !loaded.Tap.v1RemoteVerbAllowed("MERGE") || !loaded.Tap.v1RemoteVerbAllowed("DISPATCH") || loaded.Tap.v1RemoteVerbAllowed("CLOSE") {
		t.Fatalf("unexpected loaded T3 server verbs: %+v", loaded.Tap)
	}
	pol, ok := loaded.Tap.v1RemoteRunPolicy("PHONE-1.example.ts.net")
	if !ok || !pol.AllowGoal || !pol.allowsVerb("MERGE") || pol.allowsVerb("DISPATCH") || pol.allowsVerb("CLOSE") {
		t.Fatalf("unexpected device policy: ok=%v pol=%+v", ok, pol)
	}
	if !pol.allowsBead("work-0142") || pol.allowsBead("work-9999") || pol.allowsBead("") {
		t.Fatalf("unexpected bead ceiling evaluation for %+v", pol)
	}
	if !pol.allowsCancelTargetKind("run") || !pol.allowsCancelTargetKind("effect_slot") || pol.allowsCancelTargetKind("pending_submission") || pol.allowsCancelTargetKind("decision_presentation") {
		t.Fatalf("unexpected default cancel target kinds for %+v", pol)
	}
	if _, sharedOK := loaded.Tap.v1RemoteRunPolicy("laptop-shared"); sharedOK {
		t.Fatalf("shared device must not have a T3 policy")
	}
}

func TestAgentCoordinatorAndDeskEffortConfig(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("TOML round-trip preserves default args and applies effort hierarchy", func(t *testing.T) {
		writeCfg(t, `
repo = "/tmp/repo"
coordinator_mode = "delegated"
coordinator_agent = "pi"

[agents.pi]
effort = "medium"
coordinator_effort = "high"

[agents.agy]
args = []
thinking = "low"
coordinator_thinking = "inherit"

[delegated]
desk_agent = "pi"
desk_effort = "low"

[review]
security_role = "appsec"

[roles.appsec]
worktree = false
brief = "investigator"

[roles.housekeeping]
worktree = false
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}

		// Omitting args on [agents.pi] preserves defaultAgentArgs["pi"] and adds --thinking medium.
		wantPiWorker := []string{"--approve", "--model", piWorkerVirtualModel, "--thinking", "medium"}
		if got := cfg.agentArgs("pi", false); !slices.Equal(got, wantPiWorker) {
			t.Errorf("agentArgs(pi) = %q, want %q", got, wantPiWorker)
		}
		// Coordinator applies coordinator_effort = "high" on default coordinator args.
		wantPiCoord := []string{"--approve", "--model", piCoordinatorVirtualModel, "--thinking", "high"}
		if got := cfg.coordinatorArgs("pi"); !slices.Equal(got, wantPiCoord) {
			t.Errorf("coordinatorArgs(pi) = %q, want %q", got, wantPiCoord)
		}
		// Desk applies [delegated] desk_effort = "low" over coordinatorArgs.
		wantPiDesk := []string{"--approve", "--model", piCoordinatorVirtualModel, "--thinking", "low"}
		if got := cfg.deskArgs("pi"); !slices.Equal(got, wantPiDesk) {
			t.Errorf("deskArgs(pi) = %q, want %q", got, wantPiDesk)
		}

		// Explicit args = [] clears non-empty defaults (agy defaults to ["--mode", "auto"]) while still applying thinking; coordinator_thinking = "inherit" clears worker effort.
		if got := cfg.agentArgs("agy", false); !slices.Equal(got, []string{"--effort", "low"}) {
			t.Errorf("agentArgs(agy) = %q, want [--effort low]", got)
		}
		if got := cfg.coordinatorArgs("agy"); len(got) != 0 {
			t.Errorf("coordinatorArgs(agy) = %q, want empty after args=[] and inherit", got)
		}

		// Custom [review] security_role gets high effort; housekeeping gets low effort.
		appsec, err := cfg.resolveRole("appsec")
		if err != nil || appsec.Thinking != effortHigh {
			t.Errorf("resolveRole(appsec) = %+v, %v; want thinking=high", appsec, err)
		}
		hk, err := cfg.resolveRole("housekeeping")
		if err != nil || hk.Thinking != effortLow {
			t.Errorf("resolveRole(housekeeping) = %+v, %v; want thinking=low", hk, err)
		}
	})

	t.Run("coordinator inherits worker effort when unset and desk inherit clears coordinator effort", func(t *testing.T) {
		writeCfg(t, `
repo = "/tmp/repo"
coordinator_mode = "delegated"
coordinator_agent = "claude"

[agents.claude]
effort = "medium"

[delegated]
desk_agent = "claude"
desk_effort = "inherit"
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if got := cfg.coordinatorArgs("claude"); !slices.Equal(got, []string{"--effort", "medium"}) {
			t.Errorf("coordinatorArgs(claude) = %q, want inherited [--effort medium]", got)
		}
		if got := cfg.deskArgs("claude"); len(got) != 0 {
			t.Errorf("deskArgs(claude) = %q, want empty after desk_effort=inherit", got)
		}
	})

	t.Run("coordinator_args explicit skips worker effort fallback unless coordinator_effort set", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Agents = map[string]AgentConfig{
			"claude": {
				Effort:          effortLow,
				CoordinatorArgs: []string{"--model", "opus"},
			},
		}
		if got := cfg.coordinatorArgs("claude"); !slices.Equal(got, []string{"--model", "opus"}) {
			t.Errorf("coordinatorArgs(claude) = %q, want [--model opus]", got)
		}
	})

	t.Run("codex coordinator effort survives inboxRunnerCommand without stripping flag", func(t *testing.T) {
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

		cfg := defaultConfig()
		cfg.CoordinatorAgent = "codex"
		cfg.Agents = map[string]AgentConfig{
			"codex": {CoordinatorEffort: effortHigh},
		}
		argv, err := inboxRunnerCommand(cfg, false, now)
		if err != nil {
			t.Fatalf("inboxRunnerCommand(codex coordinator_effort): %v", err)
		}
		want := []string{"codex", "exec", "--config", "model_reasoning_effort=high", "-"}
		if !slices.Equal(argv, want) {
			t.Errorf("inboxRunnerCommand(codex coordinator_effort) = %q, want %q", argv, want)
		}

		cfg.Agents = map[string]AgentConfig{
			"codex": {Effort: effortMedium},
		}
		argv, err = inboxRunnerCommand(cfg, false, now)
		if err != nil {
			t.Fatalf("inboxRunnerCommand(codex worker effort): %v", err)
		}
		want = []string{"codex", "exec", "--config", "model_reasoning_effort=medium", "-"}
		if !slices.Equal(argv, want) {
			t.Errorf("inboxRunnerCommand(codex worker effort) = %q, want %q", argv, want)
		}
	})

	invalid := map[string]struct {
		toml string
		want string
	}{
		"agent both thinking and effort": {
			toml: "repo = \"/tmp/repo\"\n[agents.pi]\nthinking = \"medium\"\neffort = \"high\"\n",
			want: "set at most one of thinking or effort",
		},
		"agent both coordinator_thinking and coordinator_effort": {
			toml: "repo = \"/tmp/repo\"\n[agents.claude]\ncoordinator_thinking = \"medium\"\ncoordinator_effort = \"high\"\n",
			want: "set at most one of coordinator_thinking or coordinator_effort",
		},
		"pi agent invalid effort": {
			toml: "repo = \"/tmp/repo\"\n[agents.pi]\neffort = \"turbo\"\n",
			want: "invalid pi effort level",
		},
		"pi agent invalid coordinator_effort": {
			toml: "repo = \"/tmp/repo\"\n[agents.pi]\ncoordinator_effort = \"turbo\"\n",
			want: "invalid pi coordinator_effort level",
		},
		"claude agent invalid effort token": {
			toml: "repo = \"/tmp/repo\"\n[agents.claude]\neffort = \"HIGH!\"\n",
			want: "invalid effort",
		},
		"delegated both desk_thinking and desk_effort": {
			toml: "repo = \"/tmp/repo\"\n[delegated]\ndesk_thinking = \"low\"\ndesk_effort = \"medium\"\n",
			want: "set at most one of desk_thinking or desk_effort",
		},
		"delegated invalid desk_effort token": {
			toml: "repo = \"/tmp/repo\"\n[delegated]\ndesk_effort = \"LOW!\"\n",
			want: "invalid desk_effort",
		},
		"delegated invalid pi desk_effort via desk_agent": {
			toml: "repo = \"/tmp/repo\"\n[delegated]\ndesk_agent = \"pi\"\ndesk_effort = \"turbo\"\n",
			want: "invalid pi desk_effort level",
		},
		"delegated invalid pi desk_effort via fallback coordinator_agent": {
			toml: "repo = \"/tmp/repo\"\ncoordinator_agent = \"pi\"\n[delegated]\ndesk_effort = \"turbo\"\n",
			want: "invalid pi desk_effort level",
		},
		"invalid review security_role rejected before roles": {
			toml: "repo = \"/tmp/repo\"\n[review]\nsecurity_role = \"Bad Role!\"\n",
			want: "security_role",
		},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestStoreConfigValidationAndPrecedence(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("omitted store stays inert until postgres is configured", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STORE", "")
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.Store.effectiveBackend() != "" {
			t.Fatalf("effectiveBackend = %q, want empty", cfg.Store.effectiveBackend())
		}
		if b, err := cfg.resolvedStoreBackend(os.Getenv); err != nil || b != "" {
			t.Fatalf("resolvedStoreBackend = (%q, %v), want (\"\", nil)", b, err)
		}
		if cfg.isPostgresStore(os.Getenv) {
			t.Fatalf("isPostgresStore = true, want false")
		}
	})

	t.Run("explicit postgres backend and tilde path expansion", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("QUARTERMASTER_STORE", "")
		writeCfg(t, `
repo = "/tmp/repo"

[store]
backend = "postgres"
data_dir = "~/qm-data"
pgdata = "~/qm-data/pgdata"
config_dir = "~/qm-cfg"
backup_dir = "~/qm-bak"
socket_dir = "/tmp/qm-sock"
database = "qm_custom"
port = 55432
authority_witness_dir = "~/qm-witness"
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.Store.effectiveBackend() != storeBackendPG || !cfg.isPostgresStore(os.Getenv) {
			t.Fatalf("expected postgres backend, got %+v", cfg.Store)
		}
		if cfg.Store.DataDir != filepath.Join(home, "qm-data") {
			t.Fatalf("DataDir = %q", cfg.Store.DataDir)
		}
		if cfg.Store.PGData != filepath.Join(home, "qm-data", "pgdata") {
			t.Fatalf("PGData = %q", cfg.Store.PGData)
		}
		if cfg.Store.ConfigDir != filepath.Join(home, "qm-cfg") {
			t.Fatalf("ConfigDir = %q", cfg.Store.ConfigDir)
		}
		if cfg.Store.BackupDir != filepath.Join(home, "qm-bak") {
			t.Fatalf("BackupDir = %q", cfg.Store.BackupDir)
		}
		if cfg.Store.SocketDir != "/tmp/qm-sock" || cfg.Store.Database != "qm_custom" || cfg.Store.Port != 55432 {
			t.Fatalf("unexpected store overrides: %+v", cfg.Store)
		}
		if cfg.Store.AuthorityWitnessDir != filepath.Join(home, "qm-witness") {
			t.Fatalf("AuthorityWitnessDir = %q, want %q", cfg.Store.AuthorityWitnessDir, filepath.Join(home, "qm-witness"))
		}
		flags := cfg.Store.pathFlags()
		if flags.database != "qm_custom" || flags.port != 55432 || flags.socketDir != "/tmp/qm-sock" {
			t.Fatalf("pathFlags = %+v", flags)
		}
	})

	t.Run("authority_witness_dir precedence and fail-closed validation", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(envNames(authorityWitnessDirSuffix)[0], "")
		writeCfg(t, "repo = \"/tmp/repo\"\n[store]\nbackend = \"postgres\"\nauthority_witness_dir = \"~/cfg-wit\"\n")
		closeRuntimeStores()
		t.Cleanup(closeRuntimeStores)

		// Config fallback when flag and env are unset.
		got, err := resolveAuthorityWitnessDir("", StoreConfig{}, os.Getenv)
		if err != nil || got != filepath.Join(home, "cfg-wit") {
			t.Fatalf("config fallback = (%q, %v), want %q", got, err, filepath.Join(home, "cfg-wit"))
		}
		// Env overrides config.
		t.Setenv(envNames(authorityWitnessDirSuffix)[0], "/var/tmp/env-wit")
		got, err = resolveAuthorityWitnessDir("", StoreConfig{AuthorityWitnessDir: filepath.Join(home, "cfg-wit")}, os.Getenv)
		if err != nil || got != "/var/tmp/env-wit" {
			t.Fatalf("env override = (%q, %v), want /var/tmp/env-wit", got, err)
		}
		// Explicit --witness-dir flag overrides env and config.
		got, err = resolveAuthorityWitnessDir("/var/tmp/flag-wit", StoreConfig{AuthorityWitnessDir: filepath.Join(home, "cfg-wit")}, os.Getenv)
		if err != nil || got != "/var/tmp/flag-wit" {
			t.Fatalf("flag override = (%q, %v), want /var/tmp/flag-wit", got, err)
		}
		// Relative --witness-dir fails closed.
		if _, err := resolveAuthorityWitnessDir("relative/wit", StoreConfig{}, os.Getenv); err == nil || !strings.Contains(err.Error(), "must be an absolute path") {
			t.Fatalf("relative flag err = %v, want absolute path error", err)
		}
		// Invalid QUARTERMASTER_AUTHORITY_WITNESS_DIR fails closed up front.
		t.Setenv(envNames(authorityWitnessDirSuffix)[0], "relative/env-wit")
		if _, err := resolveAuthorityWitnessDir("", StoreConfig{}, os.Getenv); err == nil || !strings.Contains(err.Error(), "must be an absolute path") {
			t.Fatalf("relative env err = %v, want absolute path error", err)
		}
		t.Setenv(envNames(authorityWitnessDirSuffix)[0], " /var/tmp/env-wit ")
		if _, err := resolveAuthorityWitnessDir("", StoreConfig{}, os.Getenv); err == nil || !strings.Contains(err.Error(), "surrounding whitespace") {
			t.Fatalf("whitespace env err = %v, want whitespace error", err)
		}
		// Invalid [store] authority_witness_dir on disk fails closed when env/flag unset.
		t.Setenv(envNames(authorityWitnessDirSuffix)[0], "")
		writeCfg(t, "repo = \"/tmp/repo\"\n[store]\nauthority_witness_dir = \"relative/cfg-wit\"\n")
		closeRuntimeStores()
		if _, err := resolveAuthorityWitnessDir("", StoreConfig{}, os.Getenv); err == nil || !strings.Contains(err.Error(), "must be an absolute path") {
			t.Fatalf("invalid disk config err = %v, want absolute path error", err)
		}
	})

	t.Run("QUARTERMASTER_STORE selects postgres and fails closed on retired or invalid values", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n[store]\nbackend = \"postgres\"\n")
		t.Setenv("QUARTERMASTER_STORE", "")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		for _, retired := range []string{"legacy", "dolt", "mysql", "beads", "LEGACY"} {
			t.Setenv("QUARTERMASTER_STORE", retired)
			t.Setenv("BEADS_DIR", "")
			if _, err := cfg.resolvedStoreBackend(os.Getenv); err == nil || !strings.Contains(err.Error(), "retired") {
				t.Fatalf("retired QUARTERMASTER_STORE=%q err = %v, want retired error", retired, err)
			}
			// loadConfig must fail closed on retired QUARTERMASTER_STORE without setting BEADS_DIR.
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "retired") {
				t.Fatalf("loadConfig with retired QUARTERMASTER_STORE=%q err = %v, want retired error", retired, err)
			}
			if got := os.Getenv("BEADS_DIR"); got != "" {
				t.Fatalf("loadConfig with retired QUARTERMASTER_STORE=%q leaked BEADS_DIR=%q", retired, got)
			}
			// agentEnvOn must not fall back to exporting BEADS_DIR when store backend is retired.
			if env := cfg.agentEnv("pi"); strings.Contains(env, "BEADS_DIR=") {
				t.Fatalf("agentEnv with retired QUARTERMASTER_STORE=%q exported BEADS_DIR: %q", retired, env)
			}
		}

		// [store] backend validation still runs even when QUARTERMASTER_STORE=postgres is set.
		badCfg := Config{Store: StoreConfig{Backend: storeBackendLegacy}}
		t.Setenv("QUARTERMASTER_STORE", "postgres")
		if _, err := badCfg.resolvedStoreBackend(os.Getenv); err == nil || !strings.Contains(err.Error(), "retired") {
			t.Fatalf("resolvedStoreBackend(legacy config + postgres env) err = %v, want retired error", err)
		}

		t.Setenv("QUARTERMASTER_STORE", "")
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfgOmitted, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		t.Setenv("QUARTERMASTER_STORE", "POSTGRES")
		if b, err := cfgOmitted.resolvedStoreBackend(os.Getenv); err != nil || b != storeBackendPG {
			t.Fatalf("env postgres override = (%q, %v), want (postgres, nil)", b, err)
		}

		t.Setenv("QUARTERMASTER_STORE", "sqlite")
		if _, err := cfgOmitted.resolvedStoreBackend(os.Getenv); err == nil || !strings.Contains(err.Error(), "QUARTERMASTER_STORE") {
			t.Fatalf("invalid env err = %v, want QUARTERMASTER_STORE error", err)
		}

		// QUARTERMASTER_STORE=postgres must still fail closed if config.toml has an invalid [store] setting.
		writeCfg(t, "repo = \"/tmp/repo\"\n[store]\nport = 70000\n")
		t.Setenv("QUARTERMASTER_STORE", "postgres")
		if _, _, _, err := runtimeStoreResolution(os.Getenv); err == nil || !strings.Contains(err.Error(), "between 1 and 65535") {
			t.Fatalf("runtimeStoreResolution(env postgres + invalid [store]) err = %v, want port error", err)
		}
	})

	invalid := map[string]struct {
		toml string
		want string
	}{
		"retired legacy backend": {
			toml: "repo = \"/tmp/repo\"\n[store]\nbackend = \"legacy\"\n",
			want: "retired",
		},
		"retired dolt backend": {
			toml: "repo = \"/tmp/repo\"\n[store]\nbackend = \"dolt\"\n",
			want: "retired",
		},
		"retired mysql backend": {
			toml: "repo = \"/tmp/repo\"\n[store]\nbackend = \"mysql\"\n",
			want: "retired",
		},
		"retired beads backend": {
			toml: "repo = \"/tmp/repo\"\n[store]\nbackend = \"beads\"\n",
			want: "retired",
		},
		"unknown backend": {
			toml: "repo = \"/tmp/repo\"\n[store]\nbackend = \"sqlite\"\n",
			want: "unknown backend",
		},
		"unknown store key": {
			toml: "repo = \"/tmp/repo\"\n[store]\nbackend = \"postgres\"\nunknown_opt = true\n",
			want: "unknown setting",
		},
		"relative data_dir": {
			toml: "repo = \"/tmp/repo\"\n[store]\ndata_dir = \"relative/path\"\n",
			want: "must be an absolute path",
		},
		"whitespace in pgdata": {
			toml: "repo = \"/tmp/repo\"\n[store]\npgdata = \" /tmp/pgdata \"\n",
			want: "surrounding whitespace",
		},
		"invalid database name": {
			toml: "repo = \"/tmp/repo\"\n[store]\ndatabase = \"bad-db!\"\n",
			want: "invalid database",
		},
		"port zero explicitly set": {
			toml: "repo = \"/tmp/repo\"\n[store]\nport = 0\n",
			want: "between 1 and 65535",
		},
		"port out of range": {
			toml: "repo = \"/tmp/repo\"\n[store]\nport = 70000\n",
			want: "between 1 and 65535",
		},
		"socket_dir exceeds unix socket path limit": {
			toml: "repo = \"/tmp/repo\"\n[store]\nsocket_dir = \"/" + strings.Repeat("a", maxSocketPath) + "\"\n",
			want: "Unix socket path",
		},
		"relative authority_witness_dir": {
			toml: "repo = \"/tmp/repo\"\n[store]\nauthority_witness_dir = \"relative/witness\"\n",
			want: "must be an absolute path",
		},
		"whitespace in authority_witness_dir": {
			toml: "repo = \"/tmp/repo\"\n[store]\nauthority_witness_dir = \" /tmp/witness \"\n",
			want: "surrounding whitespace",
		},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestRepoPrefixesValidationPrecedenceAndRoutingInvariance(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("valid aliases normalize and follow precedence without affecting repo routing", func(t *testing.T) {
		writeCfg(t, `
repo = "/tmp/service-api"

[repos]
service-api = "/tmp/service-api"
herdr-quartermaster = "/tmp/herdr-quartermaster"
docs-site = "/tmp/docs-site"

[repo_prefixes]
herdr-quartermaster = "QM"
service-api = "Api_Svc"
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if got := cfg.repoIDPrefix("herdr-quartermaster"); got != "qm" {
			t.Fatalf("repoIDPrefix(herdr-quartermaster) = %q, want qm", got)
		}
		if got := cfg.repoIDPrefix("service-api"); got != "api-svc" {
			t.Fatalf("repoIDPrefix(service-api) = %q, want api-svc", got)
		}
		if got := cfg.repoIDPrefix("docs-site"); got != "" {
			t.Fatalf("repoIDPrefix(docs-site) = %q, want empty", got)
		}

		// Precedence: explicit --prefix > [repo_prefixes] > repo:<key> (empty returns "" so TaskStore handles it) > default repo alias/key.
		if got := cfg.resolveTaskIDPrefix("custom", "herdr-quartermaster"); got != "custom" {
			t.Fatalf("explicit prefix = %q, want custom", got)
		}
		if got := cfg.resolveTaskIDPrefix("", "herdr-quartermaster"); got != "qm" {
			t.Fatalf("aliased repo prefix = %q, want qm", got)
		}
		if got := cfg.resolveTaskIDPrefix("", "docs-site"); got != "" {
			t.Fatalf("unaliased repo prefix = %q, want empty (TaskStore derives from repo label)", got)
		}
		if got := cfg.resolveTaskIDPrefix("", ""); got != "api-svc" {
			t.Fatalf("default repo aliased prefix = %q, want api-svc", got)
		}

		// Routing invariance: repoName and repoFor inspect only repo:<key>, never task ID prefix.
		bAliased := Bead{ID: "qm-abc123", Labels: []string{"repo:herdr-quartermaster"}}
		if name, ok := cfg.repoName(bAliased); !ok || name != "herdr-quartermaster" {
			t.Fatalf("repoName(aliased) = (%q, %v)", name, ok)
		}
		if got := cfg.repoFor(bAliased); got != "/tmp/herdr-quartermaster" {
			t.Fatalf("repoFor(aliased) = %q, want /tmp/herdr-quartermaster", got)
		}
		// A task whose ID happens to start with an alias prefix but has no repo: label routes to primary repo.
		bNoLabel := Bead{ID: "qm-xyz999"}
		if name, ok := cfg.repoName(bNoLabel); !ok || name != "" {
			t.Fatalf("repoName(no label) = (%q, %v), want (\"\", true)", name, ok)
		}
		if got := cfg.repoFor(bNoLabel); got != "/tmp/service-api" {
			t.Fatalf("repoFor(no label) = %q, want primary /tmp/service-api", got)
		}
	})

	invalid := map[string]struct {
		toml string
		want string
	}{
		"unknown repo key": {
			toml: "repo = \"/tmp/repo\"\n[repos]\napp = \"/tmp/app\"\n[repo_prefixes]\nmissing = \"ms\"\n",
			want: "unknown repo",
		},
		"starts with digit": {
			toml: "repo = \"/tmp/repo\"\n[repos]\napp = \"/tmp/app\"\n[repo_prefixes]\napp = \"9app\"\n",
			want: "starting with an ASCII letter",
		},
		"empty alias": {
			toml: "repo = \"/tmp/repo\"\n[repos]\napp = \"/tmp/app\"\n[repo_prefixes]\napp = \"   \"\n",
			want: "starting with an ASCII letter",
		},
		"exceeds 24 bytes": {
			toml: "repo = \"/tmp/repo\"\n[repos]\napp = \"/tmp/app\"\n[repo_prefixes]\napp = \"" + strings.Repeat("a", 25) + "\"\n",
			want: "max 24 bytes",
		},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestReaperConfigValidationAndDefaults(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("defaults when [reaper] omitted", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if !cfg.Reaper.enabled() || !cfg.Reaper.reapNeedsMe() || !cfg.Reaper.reapBlocked() || !cfg.Reaper.reapIdle() || !cfg.Reaper.reapOnClose() {
			t.Fatalf("reaper defaults should all be enabled: %+v", cfg.Reaper)
		}
		if cfg.Reaper.finishedGrace() != 10*time.Minute {
			t.Errorf("finishedGrace = %v, want 10m", cfg.Reaper.finishedGrace())
		}
		if cfg.Reaper.idleTTL() != 30*time.Minute {
			t.Errorf("idleTTL = %v, want 30m", cfg.Reaper.idleTTL())
		}
		if cfg.Reaper.sidecarTTL() != 6*time.Hour {
			t.Errorf("sidecarTTL = %v, want 6h", cfg.Reaper.sidecarTTL())
		}
		if cfg.Reaper.sidecarInterval() != 5*time.Minute {
			t.Errorf("sidecarInterval = %v, want 5m", cfg.Reaper.sidecarInterval())
		}
	})

	t.Run("explicit valid settings and zero durations", func(t *testing.T) {
		writeCfg(t, `
repo = "/tmp/repo"

[reaper]
enabled = true
finished_grace = "2m"
idle_ttl = "45m"
reap_needs_me = false
reap_blocked = true
reap_idle = false
reap_on_close = false
sidecar_ttl = "0s"
sidecar_interval = "0s"
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if !cfg.Reaper.enabled() || cfg.Reaper.reapNeedsMe() || !cfg.Reaper.reapBlocked() || cfg.Reaper.reapIdle() || cfg.Reaper.reapOnClose() {
			t.Fatalf("unexpected reaper toggles: %+v", cfg.Reaper)
		}
		if cfg.Reaper.finishedGrace() != 2*time.Minute || cfg.Reaper.idleTTL() != 45*time.Minute || cfg.Reaper.sidecarTTL() != 0 || cfg.Reaper.sidecarInterval() != 0 {
			t.Fatalf("unexpected reaper durations: grace=%v idle=%v sidecar=%v interval=%v",
				cfg.Reaper.finishedGrace(), cfg.Reaper.idleTTL(), cfg.Reaper.sidecarTTL(), cfg.Reaper.sidecarInterval())
		}
	})

	t.Run("enabled=false overrides all sub-toggles", func(t *testing.T) {
		writeCfg(t, `
repo = "/tmp/repo"

[reaper]
enabled = false
reap_needs_me = true
reap_blocked = true
reap_idle = true
reap_on_close = true
`)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.Reaper.enabled() || cfg.Reaper.reapNeedsMe() || cfg.Reaper.reapBlocked() || cfg.Reaper.reapIdle() || cfg.Reaper.reapOnClose() {
			t.Fatalf("enabled=false must disable all reaper toggles: %+v", cfg.Reaper)
		}
	})

	invalid := map[string]struct {
		toml string
		want string
	}{
		"unknown key": {
			toml: "repo = \"/tmp/repo\"\n[reaper]\nidle_tl = \"30m\"\n",
			want: "[reaper] unknown setting",
		},
		"malformed finished_grace": {
			toml: "repo = \"/tmp/repo\"\n[reaper]\nfinished_grace = \"soon\"\n",
			want: "[reaper] finished_grace",
		},
		"negative finished_grace": {
			toml: "repo = \"/tmp/repo\"\n[reaper]\nfinished_grace = \"-1m\"\n",
			want: "[reaper] finished_grace",
		},
		"malformed idle_ttl": {
			toml: "repo = \"/tmp/repo\"\n[reaper]\nidle_ttl = \"never\"\n",
			want: "[reaper] idle_ttl",
		},
		"negative idle_ttl": {
			toml: "repo = \"/tmp/repo\"\n[reaper]\nidle_ttl = \"-5m\"\n",
			want: "[reaper] idle_ttl",
		},
		"malformed sidecar_ttl": {
			toml: "repo = \"/tmp/repo\"\n[reaper]\nsidecar_ttl = \"bad\"\n",
			want: "[reaper] sidecar_ttl",
		},
		"negative sidecar_ttl": {
			toml: "repo = \"/tmp/repo\"\n[reaper]\nsidecar_ttl = \"-1h\"\n",
			want: "[reaper] sidecar_ttl",
		},
		"malformed sidecar_interval": {
			toml: "repo = \"/tmp/repo\"\n[reaper]\nsidecar_interval = \"bad\"\n",
			want: "[reaper] sidecar_interval",
		},
		"negative sidecar_interval": {
			toml: "repo = \"/tmp/repo\"\n[reaper]\nsidecar_interval = \"-10s\"\n",
			want: "[reaper] sidecar_interval",
		},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestDeskKeybindsConfig(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("default when omitted is emacs", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig() error = %v", err)
		}
		if cfg.Desk.Keybinds != "" || cfg.Desk.keybindsMode() != deskKeybindsEmacs {
			t.Fatalf("Desk.Keybinds=%q keybindsMode()=%q, want \"\" / %q", cfg.Desk.Keybinds, cfg.Desk.keybindsMode(), deskKeybindsEmacs)
		}
	})

	for _, mode := range []string{deskKeybindsDefault, deskKeybindsEmacs, deskKeybindsVim} {
		t.Run("accept/"+mode, func(t *testing.T) {
			writeCfg(t, "repo = \"/tmp/repo\"\n[desk]\nkeybinds = \""+mode+"\"\n")
			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("loadConfig(%q) error = %v", mode, err)
			}
			if cfg.Desk.Keybinds != mode || cfg.Desk.keybindsMode() != mode {
				t.Fatalf("Desk.Keybinds=%q keybindsMode()=%q, want %q", cfg.Desk.Keybinds, cfg.Desk.keybindsMode(), mode)
			}
		})
	}

	invalid := map[string]struct {
		toml string
		want string
	}{
		"vi alias":       {"[desk]\nkeybinds = \"vi\"\n", "[desk] unknown keybinds"},
		"standard alias": {"[desk]\nkeybinds = \"standard\"\n", "[desk] unknown keybinds"},
		"uppercase":      {"[desk]\nkeybinds = \"Vim\"\n", "[desk] unknown keybinds"},
		"whitespace":     {"[desk]\nkeybinds = \" emacs \"\n", "[desk] unknown keybinds"},
		"unknown value":  {"[desk]\nkeybinds = \"nano\"\n", "[desk] unknown keybinds"},
		"unknown key":    {"[desk]\nkeybind = \"vim\"\n", "[desk] unknown setting \"keybind\""},
	}
	for name, tc := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			writeCfg(t, "repo = \"/tmp/repo\"\n"+tc.toml)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestConfigDeskResponsesOnly(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("default when omitted is true", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig() error = %v", err)
		}
		if cfg.Desk.ResponsesOnly != nil || !cfg.Desk.responsesOnly() {
			t.Fatalf("Desk.ResponsesOnly=%v responsesOnly()=%v, want nil / true", cfg.Desk.ResponsesOnly, cfg.Desk.responsesOnly())
		}
	})

	for _, tc := range []struct {
		name string
		raw  string
		want bool
	}{
		{name: "true", raw: "true", want: true},
		{name: "false", raw: "false", want: false},
	} {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			writeCfg(t, "repo = \"/tmp/repo\"\n[desk]\nresponses_only = "+tc.raw+"\n")
			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("loadConfig(%s) error = %v", tc.raw, err)
			}
			if cfg.Desk.ResponsesOnly == nil || *cfg.Desk.ResponsesOnly != tc.want || cfg.Desk.responsesOnly() != tc.want {
				t.Fatalf("Desk.ResponsesOnly=%v responsesOnly()=%v, want %v", cfg.Desk.ResponsesOnly, cfg.Desk.responsesOnly(), tc.want)
			}
		})
	}

	t.Run("reject typo key", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n[desk]\nresponse_only = true\n")
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), `[desk] unknown setting "response_only"`) {
			t.Fatalf("loadConfig() err = %v, want unknown setting", err)
		}
	})
}
