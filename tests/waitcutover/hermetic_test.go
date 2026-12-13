package waitcutover

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveRepoRoot(t *testing.T) {
	realRoot := repoRoot(t)
	callerInRepo := filepath.Join(realRoot, "tests", "waitcutover", "harness_test.go")

	t.Run("from_caller_source_path_when_cwd_outside_repo", func(t *testing.T) {
		foreignDir := t.TempDir()
		for _, wd := range []string{"/", foreignDir} {
			got, err := resolveRepoRoot("", callerInRepo, wd, filepath.Join(foreignDir, "waitcutover.test"))
			if err != nil {
				t.Fatalf("resolveRepoRoot(wd=%q): %v", wd, err)
			}
			if got != realRoot {
				t.Fatalf("resolveRepoRoot(wd=%q) = %q, want %q", wd, got, realRoot)
			}
		}
	})

	t.Run("from_wd_ancestors_under_trimpath", func(t *testing.T) {
		trimCaller := "github.com/travisjeffery/herdr-quartermaster/tests/waitcutover/harness_test.go"
		foreignExe := filepath.Join(t.TempDir(), "waitcutover.test")
		for _, wd := range []string{
			realRoot,
			filepath.Join(realRoot, "tests"),
			filepath.Join(realRoot, "tests", "waitcutover"),
		} {
			got, err := resolveRepoRoot("", trimCaller, wd, foreignExe)
			if err != nil {
				t.Fatalf("resolveRepoRoot(wd=%q): %v", wd, err)
			}
			if got != realRoot {
				t.Fatalf("resolveRepoRoot(wd=%q) = %q, want %q", wd, got, realRoot)
			}
		}
	})

	t.Run("from_executable_ancestors_under_trimpath", func(t *testing.T) {
		trimCaller := "tests/waitcutover/harness_test.go"
		foreignDir := t.TempDir()
		exeInRepo := filepath.Join(realRoot, "tests", "waitcutover", "waitcutover.test")
		got, err := resolveRepoRoot("", trimCaller, foreignDir, exeInRepo)
		if err != nil {
			t.Fatalf("resolveRepoRoot(exe=%q): %v", exeInRepo, err)
		}
		if got != realRoot {
			t.Fatalf("resolveRepoRoot(exe=%q) = %q, want %q", exeInRepo, got, realRoot)
		}
	})

	t.Run("explicit_env_root_used_and_invalid_env_fails_closed", func(t *testing.T) {
		foreignDir := t.TempDir()
		got, err := resolveRepoRoot(realRoot, "non-abs", foreignDir, filepath.Join(foreignDir, "waitcutover.test"))
		if err != nil {
			t.Fatalf("resolveRepoRoot(valid env): %v", err)
		}
		if got != realRoot {
			t.Fatalf("resolveRepoRoot(valid env) = %q, want %q", got, realRoot)
		}

		if _, err := resolveRepoRoot(foreignDir, callerInRepo, realRoot, ""); err == nil {
			t.Fatalf("resolveRepoRoot with invalid WAITCUTOVER_REPO_ROOT unexpectedly succeeded")
		}
	})

	t.Run("ignores_unrelated_go_mod_and_reports_diagnostic_error", func(t *testing.T) {
		unrelated := t.TempDir()
		if err := os.WriteFile(filepath.Join(unrelated, "go.mod"), []byte("module example.com/other\n"), 0o600); err != nil {
			t.Fatalf("write unrelated go.mod: %v", err)
		}
		got, err := resolveRepoRoot("", callerInRepo, unrelated, filepath.Join(unrelated, "waitcutover.test"))
		if err != nil || got != realRoot {
			t.Fatalf("resolveRepoRoot with unrelated go.mod in cwd = (%q, %v), want (%q, nil)", got, err, realRoot)
		}
		_, err = resolveRepoRoot("", "tests/waitcutover/harness_test.go", unrelated, filepath.Join(unrelated, "waitcutover.test"))
		if err == nil || !strings.Contains(err.Error(), "WAITCUTOVER_REPO_ROOT") {
			t.Fatalf("expected WAITCUTOVER_REPO_ROOT diagnostic error, got %v", err)
		}
	})
}

func TestQualIsolatedEnvHermetic(t *testing.T) {
	t.Setenv("HOME", "/nonexistent/ambient-home")
	t.Setenv("XDG_CONFIG_HOME", "/nonexistent/ambient-xdg-config")
	t.Setenv("XDG_STATE_HOME", "/nonexistent/ambient-xdg-state")
	t.Setenv("XDG_DATA_HOME", "/nonexistent/ambient-xdg-data")
	t.Setenv("XDG_CACHE_HOME", "/nonexistent/ambient-xdg-cache")
	t.Setenv("QUARTERMASTER_CONFIG_DIR", "/nonexistent/ambient-qm-config")
	t.Setenv("QUARTERMASTER_STATE_DIR", "/nonexistent/ambient-qm-state")
	t.Setenv("QUARTERMASTER_STORE", "postgres")
	t.Setenv("FLATCIRCLE_CONFIG_DIR", "/nonexistent/legacy-config")
	t.Setenv("KELPIE_STATE_DIR", "/nonexistent/legacy-state")
	t.Setenv("SHEPHERD_CONFIG_DIR", "/nonexistent/legacy-config")
	t.Setenv("BEADS_DIR", "/nonexistent/ambient-beads")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("PGHOST", "/nonexistent/ambient-pg")

	stateDir := t.TempDir()
	env := qualIsolatedEnv(t, stateDir, "QUARTERMASTER_LAYER=desk", "QUARTERMASTER_ROLE=implementer")

	envMap := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		if _, dup := envMap[k]; dup {
			t.Fatalf("duplicate env key %q", k)
		}
		envMap[k] = v
	}

	for _, stripped := range []string{
		"QUARTERMASTER_STORE",
		"FLATCIRCLE_CONFIG_DIR",
		"KELPIE_STATE_DIR",
		"SHEPHERD_CONFIG_DIR",
		"BEADS_DIR",
		"HERDR_ENV",
		"PGHOST",
	} {
		if v, exists := envMap[stripped]; exists {
			t.Fatalf("ambient env var %s=%q leaked into isolated env", stripped, v)
		}
	}

	for _, isolated := range []string{
		"HOME",
		"XDG_CONFIG_HOME",
		"XDG_STATE_HOME",
		"XDG_DATA_HOME",
		"XDG_CACHE_HOME",
		"QUARTERMASTER_CONFIG_DIR",
	} {
		v := envMap[isolated]
		if v == "" || strings.HasPrefix(v, "/nonexistent/") {
			t.Fatalf("isolated env var %s=%q not redirected to test scratch", isolated, v)
		}
		fi, err := os.Stat(v)
		if err != nil || !fi.IsDir() {
			t.Fatalf("isolated env dir %s=%q missing: %v", isolated, v, err)
		}
	}

	if envMap["QUARTERMASTER_STATE_DIR"] != stateDir {
		t.Fatalf("QUARTERMASTER_STATE_DIR=%q want %q", envMap["QUARTERMASTER_STATE_DIR"], stateDir)
	}
	if envMap["QUARTERMASTER_LAYER"] != "desk" || envMap["QUARTERMASTER_ROLE"] != "implementer" {
		t.Fatalf("caller overrides missing: layer=%q role=%q", envMap["QUARTERMASTER_LAYER"], envMap["QUARTERMASTER_ROLE"])
	}

	cfgBytes, err := os.ReadFile(filepath.Join(envMap["QUARTERMASTER_CONFIG_DIR"], "config.toml"))
	if err != nil {
		t.Fatalf("read synthetic config.toml: %v", err)
	}
	if !strings.HasPrefix(string(cfgBytes), "repo = \"") {
		t.Fatalf("synthetic config.toml missing repo setting: %q", string(cfgBytes))
	}
}
