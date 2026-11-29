package main

import (
	"bytes"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func initTestGitRepo(t *testing.T, originURL string) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
		}
	}
	runGit("init", "-b", "main")
	if originURL != "" {
		runGit("remote", "add", "origin", originURL)
	}
	return dir
}

func TestIsGitHubRemoteURL(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"https://github.com/acme/app.git", true},
		{"https://github.com/acme/app", true},
		{"http://github.com/acme/app.git", true},
		{"https://user:token@github.com/acme/app.git", true},
		{"HTTPS://GitHub.COM/acme/app.git", true},
		{"ssh://git@github.com/acme/app.git", true},
		{"ssh://git@ssh.github.com:443/acme/app.git", true},
		{"git://github.com/acme/app.git", true},
		{"git@github.com:acme/app.git", true},
		{"git@ssh.github.com:acme/app.git", true},
		{"github.com:acme/app.git", true},
		{"https://acme.ghe.com/team/app.git", true},
		{"git@acme.ghe.com:team/app.git", true},

		{"https://gitlab.com/acme/app.git", false},
		{"git@gitlab.com:acme/app.git", false},
		{"https://bitbucket.org/acme/app.git", false},
		{"ssh://gerrit.example.com:29418/app", false},
		{"https://gitlab.com/github.com/app.git", false},
		{"https://github.com.evil.example/acme/app.git", false},
		{"https://notgithub.com/acme/app.git", false},
		{"git@github.com.evil.example:acme/app.git", false},
		{"https://.ghe.com/acme/app.git", false},
		{"file:///tmp/github.com/acme/app.git", false},
		{"/tmp/github.com/acme/app", false},
		{"./github.com:acme/app", false},
		{"git@github.com:", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isGitHubRemoteURL(tc.raw); got != tc.want {
			t.Errorf("isGitHubRemoteURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestLoadConfigForgeAndGHSeconds(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("unset forge defaults to github and unset gh_seconds defaults to 60s", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if cfg.forgeMode() != forgeGitHub || !cfg.forgeEnabled() {
			t.Fatalf("forgeMode=%q enabled=%v, want github/true", cfg.forgeMode(), cfg.forgeEnabled())
		}
		if !cfg.repoUsesGitHub("/nonexistent/repo") {
			t.Fatal("default github forge should treat repos as GitHub")
		}
		if got := cfg.ghEvery(); got != 60*time.Second {
			t.Fatalf("ghEvery() = %s, want 60s", got)
		}
		if !cfg.ghPollingEnabled() {
			t.Fatal("ghPollingEnabled() = false, want true")
		}
	})

	t.Run("explicit gh_seconds = 0 disables periodic polling cleanly", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\ngh_seconds = 0\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if got := cfg.ghEvery(); got != 0 {
			t.Fatalf("ghEvery() = %s, want 0", got)
		}
		if cfg.ghPollingEnabled() {
			t.Fatal("ghPollingEnabled() = true, want false when gh_seconds = 0")
		}
		if iv := intervalsOf(cfg); iv.GH != 0 {
			t.Fatalf("intervalsOf.GH = %s, want 0", iv.GH)
		}
	})

	t.Run("positive gh_seconds clamps to >=30s and preserves larger values", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\ngh_seconds = 10\n")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if got := cfg.ghEvery(); got != 30*time.Second {
			t.Fatalf("ghEvery() = %s, want 30s", got)
		}

		writeCfg(t, "repo = \"/tmp/repo\"\ngh_seconds = 120\n")
		cfg, err = loadConfig()
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		if got := cfg.ghEvery(); got != 120*time.Second {
			t.Fatalf("ghEvery() = %s, want 120s", got)
		}
	})

	t.Run("negative gh_seconds fails validation", func(t *testing.T) {
		writeCfg(t, "repo = \"/tmp/repo\"\ngh_seconds = -5\n")
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "gh_seconds") {
			t.Fatalf("loadConfig() err = %v, want gh_seconds validation error", err)
		}
	})

	t.Run("valid forge modes load cleanly", func(t *testing.T) {
		for _, mode := range []string{"github", "none", "auto"} {
			writeCfg(t, "repo = \"/tmp/repo\"\nforge = \""+mode+"\"\n")
			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("forge=%q: loadConfig failed: %v", mode, err)
			}
			if cfg.forgeMode() != mode {
				t.Fatalf("forgeMode() = %q, want %q", cfg.forgeMode(), mode)
			}
			if wantEnabled := mode != "none"; cfg.forgeEnabled() != wantEnabled {
				t.Fatalf("forge=%q: forgeEnabled() = %v, want %v", mode, cfg.forgeEnabled(), wantEnabled)
			}
		}
	})

	t.Run("invalid forge fails validation", func(t *testing.T) {
		for _, bad := range []string{"gitlab", "bitbucket", "GITHUB", "disabled", " true "} {
			writeCfg(t, "repo = \"/tmp/repo\"\nforge = \""+bad+"\"\n")
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "unknown forge") {
				t.Fatalf("forge=%q: loadConfig() err = %v, want unknown forge error", bad, err)
			}
		}
	})
}

func TestRepoUsesGitHubModes(t *testing.T) {
	ghSSH := initTestGitRepo(t, "git@github.com:acme/app.git")
	ghHTTPS := initTestGitRepo(t, "https://github.com/acme/web.git")
	gitlab := initTestGitRepo(t, "git@gitlab.com:acme/service.git")
	localOnly := initTestGitRepo(t, "")
	nonGit := t.TempDir()

	t.Run("forge = github", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Forge = forgeGitHub
		for _, dir := range []string{ghSSH, ghHTTPS, gitlab, localOnly, nonGit} {
			if !cfg.repoUsesGitHub(dir) {
				t.Errorf("forge=github: repoUsesGitHub(%s) = false, want true", dir)
			}
		}
	})

	t.Run("forge = none", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Forge = forgeNone
		for _, dir := range []string{ghSSH, ghHTTPS, gitlab, localOnly, nonGit} {
			if cfg.repoUsesGitHub(dir) {
				t.Errorf("forge=none: repoUsesGitHub(%s) = true, want false", dir)
			}
		}
	})

	t.Run("forge = auto", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Forge = forgeAuto
		for _, dir := range []string{ghSSH, ghHTTPS} {
			if !cfg.repoUsesGitHub(dir) {
				t.Errorf("forge=auto: repoUsesGitHub(%s) = false, want true", dir)
			}
		}
		for _, dir := range []string{gitlab, localOnly, nonGit, ""} {
			if cfg.repoUsesGitHub(dir) {
				t.Errorf("forge=auto: repoUsesGitHub(%q) = true, want false", dir)
			}
		}
	})
}

func TestTickerForgeSkipsGHAndAutoPollsOnlyGitHubRepos(t *testing.T) {
	ghRepo := initTestGitRepo(t, "git@github.com:acme/app.git")
	gitlabRepo := initTestGitRepo(t, "git@gitlab.com:acme/service.git")
	localRepo := initTestGitRepo(t, "")
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	setupFakeTools := func(t *testing.T, ghLog string, ghExit int) string {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		bdScript := "#!/bin/sh\nif [ \"$1\" = \"list\" ]; then\n  printf '[{\"id\":\"task-gh\",\"title\":\"GH task\",\"status\":\"in_progress\",\"labels\":[\"repo:gh\"]},{\"id\":\"task-gl\",\"title\":\"GL task\",\"status\":\"in_progress\",\"labels\":[\"repo:gl\"]}]\\n'\n  exit 0\nfi\nprintf '{}\\n'\n"
		if err := os.WriteFile(filepath.Join(dir, "bd"), []byte(bdScript), 0o700); err != nil {
			t.Fatal(err)
		}
		herdrScript := "#!/bin/sh\nprintf '{\"result\":{\"agents\":[]}}\\n'\n"
		if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(herdrScript), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HERDR_BIN_PATH", filepath.Join(dir, "herdr"))
		ghScript := "#!/bin/sh\nprintf '%s|%s\\n' \"$PWD\" \"$*\" >> " + shellQuote(ghLog) + "\n"
		if ghExit != 0 {
			ghScript += "echo 'gh unavailable' >&2\nexit 1\n"
		} else {
			ghScript += "case \"$1\" in\n  api) echo 'alice' ;;\n  pr) echo '[]' ;;\n  *) echo '{}' ;;\nesac\n"
		}
		if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(ghScript), 0o700); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	t.Run("forge = none skips gh completely and clears stale failure state", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		ghLog := filepath.Join(t.TempDir(), "gh.log")
		setupFakeTools(t, ghLog, 1)

		cfg := defaultConfig()
		cfg.Repo = gitlabRepo
		cfg.Forge = forgeNone
		tk := Ticker{cfg: cfg, herdr: newHerdr(), beads: Beads{}, gh: GH{repo: cfg.Repo}, log: log.New(io.Discard, "", 0), now: func() time.Time { return now }}
		st := TickerState{
			Threads:      map[string]Snapshot{},
			PRs:          map[string]PR{},
			GHFailingFor: now.Add(-10 * time.Minute),
			GHFailingIn:  []string{gitlabRepo},
		}
		_, _, _, _, _, _, ghRefreshed, err := tk.gatherAll(&st, now)
		if err != nil {
			t.Fatalf("gatherAll: %v", err)
		}
		if ghRefreshed {
			t.Fatal("ghRefreshed = true, want false under forge = none")
		}
		if len(st.GHFailingIn) != 0 || !st.GHFailingFor.IsZero() {
			t.Fatalf("stale GH failure not cleared: in=%v for=%v", st.GHFailingIn, st.GHFailingFor)
		}
		if raw, err := os.ReadFile(ghLog); err == nil && len(raw) > 0 {
			t.Fatalf("gh was unexpectedly invoked under forge = none:\n%s", string(raw))
		}
	})

	t.Run("explicit gh_seconds = 0 skips gh completely", func(t *testing.T) {
		cfgDir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("repo = "+strconvQuote(ghRepo)+"\ngh_seconds = 0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		ghLog := filepath.Join(t.TempDir(), "gh.log")
		setupFakeTools(t, ghLog, 1)

		tk := Ticker{cfg: cfg, herdr: newHerdr(), beads: Beads{}, gh: GH{repo: cfg.Repo}, log: log.New(io.Discard, "", 0), now: func() time.Time { return now }}
		st := TickerState{Threads: map[string]Snapshot{}, PRs: map[string]PR{}}
		_, _, _, _, _, _, ghRefreshed, err := tk.gatherAll(&st, now)
		if err != nil {
			t.Fatalf("gatherAll: %v", err)
		}
		if ghRefreshed || len(st.GHFailingIn) != 0 || !st.GHFailingFor.IsZero() {
			t.Fatalf("gh should be skipped: refreshed=%v failingIn=%v failingFor=%v", ghRefreshed, st.GHFailingIn, st.GHFailingFor)
		}
		if raw, err := os.ReadFile(ghLog); err == nil && len(raw) > 0 {
			t.Fatalf("gh was unexpectedly invoked with gh_seconds = 0:\n%s", string(raw))
		}
	})

	t.Run("forge = auto with only non-GitHub repos skips gh with empty GHFailingIn", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		ghLog := filepath.Join(t.TempDir(), "gh.log")
		setupFakeTools(t, ghLog, 1)

		cfg := defaultConfig()
		cfg.Forge = forgeAuto
		cfg.Repo = gitlabRepo
		cfg.Repos = map[string]string{"local": localRepo}
		tk := Ticker{cfg: cfg, herdr: newHerdr(), beads: Beads{}, gh: GH{repo: cfg.Repo}, log: log.New(io.Discard, "", 0), now: func() time.Time { return now }}
		st := TickerState{Threads: map[string]Snapshot{}, PRs: map[string]PR{}}
		_, _, _, _, _, _, ghRefreshed, err := tk.gatherAll(&st, now)
		if err != nil {
			t.Fatalf("gatherAll: %v", err)
		}
		if ghRefreshed || len(st.GHFailingIn) != 0 || !st.GHFailingFor.IsZero() {
			t.Fatalf("non-GitHub auto repos should skip gh: refreshed=%v in=%v for=%v", ghRefreshed, st.GHFailingIn, st.GHFailingFor)
		}
		if raw, err := os.ReadFile(ghLog); err == nil && len(raw) > 0 {
			t.Fatalf("gh was unexpectedly invoked for non-GitHub auto repos:\n%s", string(raw))
		}
	})

	t.Run("forge = auto polls only GitHub repos and never adds non-GitHub repos to GHFailingIn", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		ghLog := filepath.Join(t.TempDir(), "gh.log")
		setupFakeTools(t, ghLog, 0)

		cfg := defaultConfig()
		cfg.Forge = forgeAuto
		cfg.Repo = gitlabRepo
		cfg.Repos = map[string]string{"gh": ghRepo, "gl": gitlabRepo, "local": localRepo}
		tk := Ticker{cfg: cfg, herdr: newHerdr(), beads: Beads{}, gh: GH{repo: cfg.Repo}, log: log.New(io.Discard, "", 0), now: func() time.Time { return now }}
		st := TickerState{Threads: map[string]Snapshot{}, PRs: map[string]PR{}}
		_, _, _, _, _, _, ghRefreshed, err := tk.gatherAll(&st, now)
		if err != nil {
			t.Fatalf("gatherAll: %v", err)
		}
		if !ghRefreshed {
			t.Fatal("ghRefreshed = false, want true when GitHub repo is present")
		}
		if len(st.GHFailingIn) != 0 || !st.GHFailingFor.IsZero() {
			t.Fatalf("unexpected gh failures: in=%v for=%v", st.GHFailingIn, st.GHFailingFor)
		}
		raw, err := os.ReadFile(ghLog)
		if err != nil {
			t.Fatalf("expected gh to be called for GitHub repo: %v", err)
		}
		logText := string(raw)
		if !strings.Contains(logText, ghRepo+"|pr list") {
			t.Fatalf("expected gh pr list in %s, got:\n%s", ghRepo, logText)
		}
		if strings.Contains(logText, gitlabRepo+"|pr list") || strings.Contains(logText, localRepo+"|pr list") {
			t.Fatalf("gh pr list must not run on non-GitHub repos:\n%s", logText)
		}
	})
}

func strconvQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

func TestStatusAndContextSuppressGHBannersWhenForgeDisabledOrUnpolled(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	gitlabRepo := initTestGitRepo(t, "git@gitlab.com:acme/service.git")
	ghRepo := initTestGitRepo(t, "git@github.com:acme/app.git")
	staleGH := TickerState{
		LastTick:     now.Add(-5 * time.Second),
		LastGH:       now.Add(-20 * time.Minute),
		LastVerify:   now.Add(-5 * time.Minute),
		GHFailingFor: now.Add(-15 * time.Minute),
		GHFailingIn:  []string{gitlabRepo},
		GHLeft:       100,
		GHLeftAt:     now.Add(-5 * time.Minute),
	}

	cases := []struct {
		name string
		cfg  Config
	}{
		{
			name: "forge none",
			cfg: func() Config {
				c := defaultConfig()
				c.Repo = gitlabRepo
				c.Forge = forgeNone
				return c
			}(),
		},
		{
			name: "gh_seconds 0",
			cfg: func() Config {
				c := defaultConfig()
				c.Repo = ghRepo
				c.GHSeconds = 0
				c.ghSecondsSet = true
				return c
			}(),
		},
		{
			name: "forge auto with only non-GitHub repo",
			cfg: func() Config {
				c := defaultConfig()
				c.Repo = gitlabRepo
				c.Forge = forgeAuto
				return c
			}(),
		},
		{
			name: "forge auto mixed repos with only stale non-GitHub entry in GHFailingIn",
			cfg: func() Config {
				c := defaultConfig()
				c.Repo = gitlabRepo
				c.Repos = map[string]string{"gh": ghRepo}
				c.Forge = forgeAuto
				return c
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw := statusWarnings(tc.cfg, staleGH, now)
			for _, w := range sw {
				if strings.Contains(w, "gh PR listing failing") {
					t.Errorf("statusWarnings unexpectedly included gh failing banner: %q", w)
				}
				if tc.name != "forge auto mixed repos with only stale non-GitHub entry in GHFailingIn" && strings.Contains(w, "last gh pass") {
					t.Errorf("statusWarnings unexpectedly included late gh warning: %q", w)
				}
			}
			cw := contextWarnings(tc.cfg, nil, nil, nil, staleGH)
			for _, w := range cw {
				if strings.Contains(w, "gh has been failing") {
					t.Errorf("contextWarnings unexpectedly included gh failing banner: %q", w)
				}
			}
		})
	}

	t.Run("forge auto mixed repos still surfaces failing GitHub repo", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Repo = gitlabRepo
		cfg.Repos = map[string]string{"gh": ghRepo}
		cfg.Forge = forgeAuto
		st := staleGH
		st.GHFailingIn = []string{ghRepo}
		sw := statusWarnings(cfg, st, now)
		if !slices.ContainsFunc(sw, func(w string) bool {
			return strings.Contains(w, "gh PR listing failing") && strings.Contains(w, ghRepo)
		}) {
			t.Fatalf("statusWarnings = %q, want gh failing warning for %s", sw, ghRepo)
		}
		cw := contextWarnings(cfg, nil, nil, nil, st)
		if !slices.ContainsFunc(cw, func(w string) bool { return strings.Contains(w, "gh has been failing") && strings.Contains(w, ghRepo) }) {
			t.Fatalf("contextWarnings = %q, want gh failing warning for %s", cw, ghRepo)
		}
	})
}

func TestForgeAgnosticWorkerBriefs(t *testing.T) {
	b := Bead{ID: "app-42", Title: "Add retry backoff"}

	t.Run("implementer brief without GitHub omits gh pr merge and GitHub Actions", func(t *testing.T) {
		got := briefWithForge(b, "alice/app-42-retry", "/wt/app-42", "", "", false)
		for _, forbidden := range []string{
			"gh pr merge",
			"gh pr edit",
			"gh api",
			"Actions run URL",
			"GitHub mergeability",
			"Your `gh` may be quartermaster's shim",
			"When you open a PR",
		} {
			if strings.Contains(got, forbidden) {
				t.Errorf("forge-agnostic brief must not contain %q:\n%s", forbidden, got)
			}
		}
		for _, want := range []string{
			"not using GitHub forge automation",
			"branch `alice/app-42-retry`",
			"quartermaster autonomy check app-42 --action merge",
			"quartermaster close app-42 --by worker",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("forge-agnostic brief missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("implementer brief with GitHub preserves gh pr merge instructions", func(t *testing.T) {
		got := briefWithForge(b, "alice/app-42-retry", "/wt/app-42", "", "", true)
		if !strings.Contains(got, "gh pr merge <url> --auto --squash") {
			t.Errorf("GitHub brief missing gh pr merge instructions:\n%s", got)
		}
	})

	t.Run("implementer brief with Linear key and without GitHub stays forge-agnostic", func(t *testing.T) {
		got := briefWithForge(b, "alice/app-42-retry", "/wt/app-42", "TEAM-42", "", false)
		if strings.Contains(got, "gh pr merge") || strings.Contains(got, "Prefix the PR title") {
			t.Errorf("forge-agnostic Linear brief leaked PR/gh guidance:\n%s", got)
		}
		if !strings.Contains(got, "Reference `TEAM-42` in your change title/commits") {
			t.Errorf("forge-agnostic Linear brief missing TEAM-42 guidance:\n%s", got)
		}
	})

	t.Run("rollout, reviewer, investigator, and shift briefs without GitHub omit GitHub Actions and gh pr merge", func(t *testing.T) {
		for _, roleName := range []string{roleReviewer, roleInvestigator, roleRollout} {
			rb := briefForRoleWithForge(b, builtinRolePreset(roleName), "", "/state/roles/app-42", "/repo/gitlab", "", "", "", false)
			if strings.Contains(rb, "GitHub Actions") || strings.Contains(rb, "gh pr merge") {
				t.Errorf("forge-agnostic %s brief leaked GitHub instructions:\n%s", roleName, rb)
			}
		}
		roll := briefForRoleWithForge(b, builtinRolePreset(roleRollout), "", "/state/roles/app-42", "/repo/gitlab", "", "", "", false)
		if !strings.Contains(roll, "pipeline URLs") {
			t.Errorf("forge-agnostic rollout brief missing pipeline URL guidance:\n%s", roll)
		}

		sh := buildShiftBriefWithForge(b, builtinRolePreset(roleImplementer), ShiftHandoff{
			Bead:        b.ID,
			Title:       b.Title,
			Role:        roleImplementer,
			ShiftNumber: 2,
			Worktree:    true,
			Workdir:     "/wt/app-42",
			Branch:      "alice/app-42-retry",
			PR:          &ShiftPRSummary{URL: "https://github.com/acme/app/pull/1"},
		}, "/state/handoffs/app-42.json", "", "", "", false)
		if strings.Contains(sh, "gh pr merge") || strings.Contains(sh, "### Pull request") {
			t.Errorf("forge-agnostic shift brief leaked GitHub PR guidance:\n%s", sh)
		}
	})
}

func TestVerifySkipsGitHubProbesWhenForgeDisabled(t *testing.T) {
	gitlabRepo := initTestGitRepo(t, "git@gitlab.com:acme/service.git")
	ghRepo := initTestGitRepo(t, "git@github.com:acme/app.git")

	makeBead := func(id, repoLabelName string) Bead {
		var labels []string
		if repoLabelName != "" {
			labels = []string{repoLabel + repoLabelName}
		}
		return Bead{
			ID:          id,
			Title:       "Fix retry loop",
			Status:      StatusOpen,
			Type:        "bug",
			Labels:      labels,
			Description: "Broken symbol `retryLoopHandler` in retry.go.",
			Notes:       "PR: https://github.com/acme/app/pull/77\nRun: https://github.com/acme/app/actions/runs/999",
			CreatedAt:   vNow.Add(-14 * 24 * time.Hour),
			UpdatedAt:   vNow.Add(-14 * 24 * time.Hour),
		}
	}

	t.Run("forge = none skips all gh probes but keeps local duplicate and code checks", func(t *testing.T) {
		b := makeBead("app-1", "")
		dup := b
		dup.ID, dup.Status, dup.CloseReason = "app-0", StatusClosed, "fixed locally"
		f := newFake(b)
		f.closedB = []Bead{dup}
		f.code["then"] = "retryLoopHandler"
		f.code["main2"] = ""
		env := f.env()
		env.graphqlLeft = func() (int, error) {
			f.calls["graphqlLeft"]++
			return 0, errors.New("gh must not be called")
		}
		env.github = func([]string, map[string]string) (map[string]prRef, map[string][]prRef, error) {
			f.calls["github"]++
			return nil, nil, errors.New("gh must not be called")
		}
		env.runView = func(string) (Run, error) {
			f.calls["runView"]++
			return Run{}, errors.New("gh must not be called")
		}
		env.laterPass = func(Run) (Run, bool, error) {
			f.calls["laterPass"]++
			return Run{}, false, errors.New("gh must not be called")
		}

		cfg := vcfg(true)
		cfg.Forge = forgeNone
		cfg.Repo = gitlabRepo
		st := TickerState{
			Verified: map[string]VerifyMark{
				b.ID: {
					At:       vNow.Add(-time.Hour),
					FullAt:   vNow.Add(-time.Hour),
					Updated:  b.UpdatedAt,
					PRs:      "https://github.com/acme/app/pull/77=MERGED@abc",
					Evidence: map[string]evidence{evPR: {Class: evPR, Detail: "merged"}},
				},
			},
		}
		if _, err := verifyPass(cfg, env, &st, nil, true, vNow); err != nil {
			t.Fatalf("verifyPass failed under forge = none: %v", err)
		}
		for _, key := range []string{"graphqlLeft", "github", "runView", "laterPass"} {
			if f.calls[key] != 0 {
				t.Errorf("%s calls = %d, want 0 under forge = none", key, f.calls[key])
			}
		}
		if m := st.Verified[b.ID]; m.PRs != "" || m.Evidence[evPR].Class != "" {
			t.Errorf("stale PR evidence was not cleared: %+v", m)
		}
		if len(f.events) != 1 || !strings.Contains(f.events[0].Summary, "app-0 closed") {
			t.Errorf("expected local duplicate evidence to still flag, got events=%+v", f.events)
		}
	})

	t.Run("forge = auto skips gh probes for GitLab repo while polling GitHub repo", func(t *testing.T) {
		glBead := makeBead("app-gl", "gl")
		ghBead := makeBead("app-gh", "gh")
		f := newFake(glBead, ghBead)
		f.prs["https://github.com/acme/app/pull/77"] = prRef{URL: "https://github.com/acme/app/pull/77", State: "MERGED"}

		cfg := vcfg(false)
		cfg.Forge = forgeAuto
		cfg.Repo = gitlabRepo
		cfg.Repos = map[string]string{"gl": gitlabRepo, "gh": ghRepo}
		st := TickerState{}
		if _, err := verifyPass(cfg, f.env(), &st, nil, true, vNow); err != nil {
			t.Fatalf("verifyPass failed under forge = auto: %v", err)
		}
		if m := st.Verified[glBead.ID]; m.Evidence[evPR].Class != "" {
			t.Errorf("GitLab bead unexpectedly got GitHub PR evidence: %+v", m)
		}
		if m := st.Verified[ghBead.ID]; m.Evidence[evPR].Class != evPR {
			t.Errorf("GitHub bead missing PR evidence under forge = auto: %+v", m)
		}
	})
}

func TestOrphanFinishSkipsGitHubWhenForgeDisabled(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	gitlabRepo := initTestGitRepo(t, "git@gitlab.com:acme/service.git")
	b := Bead{
		ID:        "app-orph",
		Title:     "Old task",
		Status:    StatusOpen,
		Notes:     "PR: https://github.com/acme/app/pull/12\nRun: https://github.com/acme/app/actions/runs/321",
		UpdatedAt: now.Add(-2 * time.Hour),
	}

	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{
			name: "forge none",
			cfg: func() Config {
				c := defaultConfig()
				c.Repo = gitlabRepo
				c.Forge = forgeNone
				return c
			}(),
		},
		{
			name: "forge auto non-GitHub repo",
			cfg: func() Config {
				c := defaultConfig()
				c.Repo = gitlabRepo
				c.Forge = forgeAuto
				return c
			}(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookupCalls, runCalls, closeCalls := 0, 0, 0
			env := orphanFinishEnv{
				lookupPRs: func([]string) (map[string]PR, error) {
					lookupCalls++
					return nil, errors.New("gh must not be called")
				},
				runView: func(string, string) (Run, error) {
					runCalls++
					return Run{}, errors.New("gh must not be called")
				},
				closeBead: func(string, string) error {
					closeCalls++
					return nil
				},
			}
			st := TickerState{
				PRs: map[string]PR{
					b.ID: {Number: 12, URL: "https://github.com/acme/app/pull/12", State: "MERGED", MergedAt: now.Add(-time.Hour)},
				},
			}
			lines := orphanFinishPass(tc.cfg, env, &st, []Bead{b}, nil, true, now)
			if len(lines) != 0 || lookupCalls != 0 || runCalls != 0 || closeCalls != 0 {
				t.Fatalf("expected orphanFinishPass to skip GitHub: lines=%v lookup=%d run=%d close=%d", lines, lookupCalls, runCalls, closeCalls)
			}
		})
	}
}

func TestAcceptCloseAndVerifierPromptWithoutGitHub(t *testing.T) {
	gitlabRepo := initTestGitRepo(t, "git@gitlab.com:acme/service.git")
	b := Bead{
		ID:          "app-close",
		Title:       "Ship local fix",
		Status:      StatusInProgress,
		Description: "Fix parser.\n\n## Acceptance\n- Unit tests pass\n",
		Notes:       "PR: https://github.com/acme/app/pull/5\nRun: https://github.com/acme/app/actions/runs/55",
	}

	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{
			name: "forge none",
			cfg: func() Config {
				c := defaultConfig()
				c.Repo = gitlabRepo
				c.Forge = forgeNone
				return c
			}(),
		},
		{
			name: "forge auto non-GitHub repo",
			cfg: func() Config {
				c := defaultConfig()
				c.Repo = gitlabRepo
				c.Forge = forgeAuto
				return c
			}(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inScope, why := verifierScopeFor(tc.cfg, b)
			if !inScope || !strings.Contains(why, "GitHub forge disabled") {
				t.Fatalf("verifierScopeFor = (%v, %q), want (true, GitHub forge disabled...)", inScope, why)
			}
			prompt := verifierPrompt(tc.cfg, b)
			for _, forbidden := range []string{
				"gh pr/run/issue/release",
				"- PR: https://github.com/acme/app/pull/5",
				"- Actions run: https://github.com/acme/app/actions/runs/55",
			} {
				if strings.Contains(prompt, forbidden) {
					t.Errorf("verifierPrompt must omit %q when forge disabled:\n%s", forbidden, prompt)
				}
			}
			if !strings.Contains(prompt, "do not run gh commands") {
				t.Errorf("verifierPrompt missing no-gh guidance:\n%s", prompt)
			}

			var out bytes.Buffer
			verified := false
			closed := false
			env := closeEnv{
				show:      func(string) (Bead, error) { return b, nil },
				close:     func(string, string) error { closed = true; return nil },
				note:      func(string, string) error { return nil },
				setStatus: func(string, string) error { return nil },
				setLabel:  func(string, string, bool) error { return nil },
				enforce:   func(Bead, string) (string, error) { return "AUTO: [worker L4 C3]", nil },
				verify: func(_, p string) (string, error) {
					verified = true
					if strings.Contains(p, "gh pr/run/issue/release") {
						return "", errors.New("prompt leaked gh commands")
					}
					return `VERDICT {"verdict":"pass","derived":false,"criteria":[{"criterion":"Unit tests pass","pass":true,"evidence":"ran locally"}]}`, nil
				},
				journal: func(time.Time) ([]journalRecord, error) { return nil, nil },
				record:  func(journalRecord) error { return nil },
				now:     func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) },
			}
			if err := closeBead(tc.cfg, env, b.ID, "verified locally", "worker", &out); err != nil {
				t.Fatalf("closeBead failed: %v", err)
			}
			if !verified || !closed {
				t.Fatalf("verified=%v closed=%v, want both true", verified, closed)
			}

			liveCfg := tc.cfg
			liveCfg.Verifier = VerifierConfig{Backend: "agy", Mode: verifierModeLiveReadOnly}
			livePrompt := verifierPrompt(liveCfg, b)
			if strings.Contains(livePrompt, "gh pr/run/issue/release") || !strings.Contains(livePrompt, "do not run gh commands") {
				t.Errorf("live-readonly verifierPrompt leaked gh commands when forge disabled:\n%s", livePrompt)
			}
		})
	}
}

func TestOrphanFinishAutoMixedRepos(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	gitlabRepo := initTestGitRepo(t, "git@gitlab.com:acme/service.git")
	ghRepo := initTestGitRepo(t, "git@github.com:acme/app.git")
	glBead := Bead{
		ID:        "app-gl-orph",
		Title:     "GitLab task",
		Status:    StatusOpen,
		Labels:    []string{repoLabel + "gl"},
		Notes:     "PR: https://github.com/acme/gl/pull/1",
		UpdatedAt: now.Add(-2 * time.Hour),
	}
	ghBead := Bead{
		ID:        "app-gh-orph",
		Title:     "GitHub task",
		Status:    StatusOpen,
		Labels:    []string{repoLabel + "gh"},
		Notes:     "PR: https://github.com/acme/app/pull/2",
		UpdatedAt: now.Add(-2 * time.Hour),
	}
	cfg := defaultConfig()
	cfg.Forge = forgeAuto
	cfg.Repo = gitlabRepo
	cfg.Repos = map[string]string{"gl": gitlabRepo, "gh": ghRepo}

	var lookedUp []string
	var closed []string
	env := orphanFinishEnv{
		lookupPRs: func(urls []string) (map[string]PR, error) {
			lookedUp = append(lookedUp, urls...)
			return map[string]PR{
				"https://github.com/acme/app/pull/2": {
					Number:   2,
					URL:      "https://github.com/acme/app/pull/2",
					State:    "MERGED",
					MergedAt: now.Add(-time.Hour),
				},
			}, nil
		},
		show: func(id string) (Bead, error) {
			if id == ghBead.ID {
				return ghBead, nil
			}
			return glBead, nil
		},
		agents:        func() ([]Agent, bool, error) { return nil, true, nil },
		canCloseLevel: func(Bead) bool { return true },
		enforce:       func(Bead, string, string) (string, error) { return "AUTO: [ticker L4 C3]", nil },
		closeBead: func(id, _ string) error {
			closed = append(closed, id)
			return nil
		},
		note: func(string, string) error { return nil },
	}
	st := TickerState{}
	orphanFinishPass(cfg, env, &st, []Bead{glBead, ghBead}, nil, true, now)
	if !slices.Equal(lookedUp, []string{"https://github.com/acme/app/pull/2"}) {
		t.Fatalf("lookedUp = %v, want only GitHub bead PR", lookedUp)
	}
	if !slices.Equal(closed, []string{ghBead.ID}) {
		t.Fatalf("closed = %v, want only %s", closed, ghBead.ID)
	}
}

func TestLiveVerifyHeadFallbackLocalOnlyRepo(t *testing.T) {
	repo := initTestGitRepo(t, "")
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "file.txt")
	runGit("commit", "-m", "initial")

	cfg := defaultConfig()
	cfg.Repo = repo
	cfg.Forge = forgeNone
	env := liveVerifyEnv(cfg, Herdr{})
	head, err := env.head(repo)
	if err != nil || len(head) < 7 {
		t.Fatalf("head(local-only repo) = %q, %v; want commit SHA", head, err)
	}
	rev, err := env.revAt(repo, time.Now().Add(time.Minute))
	if err != nil || rev != head {
		t.Fatalf("revAt(local-only repo) = %q, %v; want %q", rev, err, head)
	}
}

func TestGitMergedBranchLocalCheck(t *testing.T) {
	repo := initTestGitRepo(t, "")
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")

	runGit("checkout", "-b", "topic/unmerged")
	if err := os.WriteFile(filepath.Join(repo, "unmerged.txt"), []byte("wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "unmerged.txt")
	runGit("commit", "-m", "wip")

	runGit("checkout", "main")
	runGit("checkout", "-b", "topic/merged")
	if err := os.WriteFile(filepath.Join(repo, "merged.txt"), []byte("done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "merged.txt")
	runGit("commit", "-m", "done")
	runGit("checkout", "main")
	runGit("merge", "--ff-only", "topic/merged")

	if !gitMergedBranch(repo, "topic/merged", "main") {
		t.Fatal("gitMergedBranch(topic/merged) = false, want true")
	}
	if gitMergedBranch(repo, "topic/unmerged", "main") {
		t.Fatal("gitMergedBranch(topic/unmerged) = true, want false")
	}
}
