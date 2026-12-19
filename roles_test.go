package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBuiltinRolePresetsAndOverrides(t *testing.T) {
	cfg := defaultConfig()

	wantBuiltins := []struct {
		name     string
		worktree bool
		agent    string
		thinking string
		brief    string
	}{
		{roleImplementer, true, "", "", roleImplementer},
		{roleReviewer, false, "", effortHigh, roleReviewer},
		{roleInvestigator, false, "", effortMedium, roleInvestigator},
		{roleRollout, false, "", effortLow, roleRollout},
		{roleAutoresearch, true, "pi", effortHigh, roleAutoresearch},
	}
	for _, want := range wantBuiltins {
		got, err := cfg.resolveRole(want.name)
		if err != nil {
			t.Fatalf("resolveRole(%q): %v", want.name, err)
		}
		if got.Name != want.name || got.Worktree != want.worktree || got.Agent != want.agent || got.Thinking != want.thinking || got.Brief != want.brief || got.Custom || got.Configured {
			t.Errorf("resolveRole(%q) = %+v, want worktree=%v agent=%q thinking=%q brief=%q custom=false configured=false", want.name, got, want.worktree, want.agent, want.thinking, want.brief)
		}
	}

	// Empty role name defaults to implementer with no forced thinking override.
	def, err := cfg.resolveRole("")
	if err != nil || def.Name != roleImplementer || !def.Worktree || def.Thinking != "" || def.Brief != roleImplementer {
		t.Fatalf("resolveRole(\"\") = %+v, %v", def, err)
	}

	// User overrides on a built-in preset plus a custom role loaded via TOML.
	cfgDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	conf := `
repo = "/r"

[roles.reviewer]
agent = "pi"
model = "anthropic/claude-opus-5-5"
thinking = "high"
args = ["--no-lens-context"]
exclude_tools = ["edit", "write", "edit"]
instructions = "Focus on concurrency bugs."
instructions_file = "~/review-checklist.md"

[roles.security-audit]
worktree = false
agent = "claude"
model = "claude-opus-5-5"
thinking = "max"
brief = "investigator"
instructions = "Report findings with CWE references."
`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	rev, err := loaded.resolveRole("reviewer")
	if err != nil {
		t.Fatalf("resolveRole(reviewer): %v", err)
	}
	if rev.Worktree || rev.Agent != "pi" || rev.Model != "anthropic/claude-opus-5-5" || rev.Thinking != "high" ||
		rev.Brief != roleReviewer || rev.Custom || !rev.Configured {
		t.Errorf("overridden reviewer = %+v", rev)
	}
	if !slices.Equal(rev.ExcludeTools, []string{"edit", "write"}) {
		t.Errorf("reviewer exclude_tools = %q, want [edit write]", rev.ExcludeTools)
	}
	if !slices.Equal(rev.Args, []string{"--no-lens-context"}) {
		t.Errorf("reviewer args = %q", rev.Args)
	}
	if wantFile := filepath.Join(home, "review-checklist.md"); rev.InstructionsFile != wantFile {
		t.Errorf("instructions_file = %q, want %q", rev.InstructionsFile, wantFile)
	}

	custom, err := loaded.resolveRole("security-audit")
	if err != nil {
		t.Fatalf("resolveRole(security-audit): %v", err)
	}
	if custom.Worktree || custom.Agent != "claude" || custom.Model != "claude-opus-5-5" ||
		custom.Thinking != "max" || custom.Brief != roleInvestigator || !custom.Custom || !custom.Configured {
		t.Errorf("custom role = %+v", custom)
	}

	// Custom role with no worktree/brief/effort explicitly set defaults to implementer behavior (no forced effort).
	loaded.Roles["custom-default"] = RoleConfig{Model: "sonnet"}
	cd, err := loaded.resolveRole("custom-default")
	if err != nil {
		t.Fatalf("resolveRole(custom-default): %v", err)
	}
	if !cd.Worktree || cd.Brief != roleImplementer || cd.Thinking != "" || !cd.Custom {
		t.Errorf("custom-default = %+v, want worktree=true brief=implementer thinking=\"\" custom=true", cd)
	}

	// effort alias, "inherit" opt-out, and calibrated custom-role defaults.
	loaded.Review.SecurityRole = "appsec"
	loaded.Roles[roleRollout] = RoleConfig{Effort: effortInherit}
	loaded.Roles[roleImplementer] = RoleConfig{Effort: effortMedium}
	loaded.Roles["appsec"] = RoleConfig{Worktree: boolPtr(false), Brief: roleInvestigator}
	loaded.Roles["security-cleanup"] = RoleConfig{}
	loaded.Roles["housekeeping"] = RoleConfig{}
	loaded.Roles["repo-cleanup"] = RoleConfig{}
	loaded.Roles["chore-sweep"] = RoleConfig{}
	loaded.Roles["triage"] = RoleConfig{Worktree: boolPtr(false), Brief: roleInvestigator}
	loaded.Roles["deploy"] = RoleConfig{Worktree: boolPtr(false), Brief: roleRollout}
	loaded.Roles["deep-review"] = RoleConfig{Worktree: boolPtr(false), Brief: roleReviewer}
	loaded.Roles["bench-opt"] = RoleConfig{Brief: roleAutoresearch}
	wantEfforts := map[string]string{
		roleRollout:        "",
		roleImplementer:    effortMedium,
		"appsec":           effortHigh,
		"security-cleanup": effortHigh,
		"housekeeping":     effortLow,
		"repo-cleanup":     effortLow,
		"chore-sweep":      effortLow,
		"triage":           effortMedium,
		"deploy":           effortLow,
		"deep-review":      effortHigh,
		"bench-opt":        effortHigh,
	}
	for name, wantThinking := range wantEfforts {
		got, err := loaded.resolveRole(name)
		if err != nil {
			t.Fatalf("resolveRole(%q): %v", name, err)
		}
		if got.Thinking != wantThinking {
			t.Errorf("resolveRole(%q).Thinking = %q, want %q", name, got.Thinking, wantThinking)
		}
	}

	// Overriding a built-in worktree=false role to worktree=true preserves calibrated effort.
	loaded.Roles["reviewer"] = RoleConfig{Worktree: boolPtr(true)}
	revWT, err := loaded.resolveRole("reviewer")
	if err != nil || !revWT.Worktree || revWT.Thinking != effortHigh {
		t.Errorf("reviewer worktree=true override: %+v, %v", revWT, err)
	}
}

func TestValidateRolesFailClosed(t *testing.T) {
	cases := []struct {
		name  string
		roles map[string]RoleConfig
		want  string
	}{
		{"bad uppercase name", map[string]RoleConfig{"Reviewer": {}}, "invalid role name"},
		{"bad leading dash", map[string]RoleConfig{"-rev": {}}, "invalid role name"},
		{"bad colon in name", map[string]RoleConfig{"role:rev": {}}, "invalid role name"},
		{"bad space in name", map[string]RoleConfig{"my role": {}}, "invalid role name"},
		{"unknown agent", map[string]RoleConfig{"reviewer": {Agent: "bogus"}}, "unknown agent"},
		{"unknown brief", map[string]RoleConfig{"custom": {Brief: "architect"}}, "unknown brief"},
		{"model whitespace", map[string]RoleConfig{"reviewer": {Model: "a b"}}, "invalid model"},
		{"thinking invalid token", map[string]RoleConfig{"reviewer": {Thinking: "HIGH!"}}, "invalid thinking"},
		{"effort invalid token", map[string]RoleConfig{"reviewer": {Effort: "HIGH!"}}, "invalid effort"},
		{"both thinking and effort", map[string]RoleConfig{"reviewer": {Thinking: "high", Effort: "low"}}, "set at most one of thinking or effort"},
		{"pi invalid thinking", map[string]RoleConfig{"reviewer": {Agent: "pi", Thinking: "turbo"}}, "invalid pi thinking level"},
		{"pi invalid effort", map[string]RoleConfig{"reviewer": {Agent: "pi", Effort: "turbo"}}, "invalid pi effort level"},
		{"autoresearch implicit pi invalid effort", map[string]RoleConfig{roleAutoresearch: {Effort: "turbo"}}, "invalid pi effort level"},
		{"exclude_tools empty", map[string]RoleConfig{"reviewer": {ExcludeTools: []string{""}}}, "invalid exclude_tools"},
		{"exclude_tools comma", map[string]RoleConfig{"reviewer": {ExcludeTools: []string{"edit,write"}}}, "invalid exclude_tools"},
		{"exclude_tools space", map[string]RoleConfig{"reviewer": {ExcludeTools: []string{"edit write"}}}, "invalid exclude_tools"},
		{"instructions_file whitespace", map[string]RoleConfig{"reviewer": {InstructionsFile: "   "}}, "instructions_file"},
		{"valid auto agent", map[string]RoleConfig{"custom": {Agent: "auto", Brief: "rollout", Thinking: "high", ExcludeTools: []string{"edit", "mcp__mem__*"}}}, ""},
		{"valid effort inherit on pi and autoresearch", map[string]RoleConfig{
			roleReviewer:     {Agent: "pi", Effort: effortInherit},
			roleAutoresearch: {Effort: effortInherit},
			roleRollout:      {Effort: effortLow},
		}, ""},
	}
	for _, tc := range cases {
		cfg := defaultConfig()
		cfg.Roles = tc.roles
		err := cfg.validateRoles()
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected err: %v", tc.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want substring %q", tc.name, err, tc.want)
		}
	}
}

func TestResolveRoleForTaskPrecedenceAndFailClosed(t *testing.T) {
	cfg := defaultConfig()
	cfg.Roles = map[string]RoleConfig{"audit": {Worktree: boolPtr(false), Brief: roleInvestigator}}

	// Default -> implementer.
	r, err := cfg.resolveRoleForTask(Task{ID: "b-1"}, "")
	if err != nil || r.Name != roleImplementer {
		t.Fatalf("default: %+v, %v", r, err)
	}
	// Label selects role when flag omitted.
	r, err = cfg.resolveRoleForTask(Task{ID: "b-1", Labels: []string{"next", "role:reviewer"}}, "")
	if err != nil || r.Name != roleReviewer || r.Worktree {
		t.Fatalf("label: %+v, %v", r, err)
	}
	// --role flag overrides role:<name> label.
	r, err = cfg.resolveRoleForTask(Task{ID: "b-1", Labels: []string{"role:reviewer"}}, "audit")
	if err != nil || r.Name != "audit" || r.Brief != roleInvestigator {
		t.Fatalf("flag override: %+v, %v", r, err)
	}
	// Multiple role:* labels fail closed even when --role is supplied.
	for _, flag := range []string{"", "reviewer"} {
		if _, err := cfg.resolveRoleForTask(Task{ID: "b-1", Labels: []string{"role:reviewer", "role:investigator"}}, flag); err == nil || !strings.Contains(err.Error(), "multiple role labels") {
			t.Errorf("multiple labels (flag=%q): err = %v", flag, err)
		}
	}
	// Empty role: label fails closed.
	if _, err := cfg.resolveRoleForTask(Task{ID: "b-1", Labels: []string{"role:"}}, ""); err == nil || !strings.Contains(err.Error(), "empty role:") {
		t.Errorf("empty role label: err = %v", err)
	}
	// Unknown --role or unknown role:<name> label fails closed.
	if _, err := cfg.resolveRoleForTask(Task{ID: "b-1"}, "nonexistent"); err == nil || !strings.Contains(err.Error(), "unknown role") {
		t.Errorf("unknown flag role: err = %v", err)
	}
	if _, err := cfg.resolveRoleForTask(Task{ID: "b-1", Labels: []string{"role:nonexistent"}}, ""); err == nil || !strings.Contains(err.Error(), "unknown role") {
		t.Errorf("unknown label role: err = %v", err)
	}
}

func TestBriefGenerationInvariants(t *testing.T) {
	b := Task{ID: "task-42", Title: "Review gateway retry logic", Status: StatusInProgress}
	instrDir := t.TempDir()
	instrPath := filepath.Join(instrDir, "role-extra.md")
	if err := os.WriteFile(instrPath, []byte("Always verify timeout bounds."), 0o644); err != nil {
		t.Fatal(err)
	}

	// Implementer with worktree=true and no role instructions preserves brief(defaultConfig(), ) verbatim.
	imp := builtinRolePreset(roleImplementer)
	wantImp := brief(defaultConfig(), b, "tj/task-42-review", "/wt/task-42", "ENG-10", "Global rule.")
	gotImp := briefForRole(defaultConfig(), b, imp, "tj/task-42-review", "/wt/task-42", "", "ENG-10", "Global rule.", "")
	if gotImp != wantImp {
		t.Errorf("implementer brief diverged from brief(defaultConfig(), ):\ngot:\n%s\nwant:\n%s", gotImp, wantImp)
	}

	// Non-implementer briefs must omit PR-authoring and auto-merge boilerplate.
	forbidden := []string{
		"When you open a PR",
		"gh pr merge",
		"--auto --squash",
		"auto-merge",
		"Prefix the PR title",
		"Before your first push",
	}

	for _, name := range []string{roleReviewer, roleInvestigator, roleRollout} {
		role := builtinRolePreset(name)
		role.Instructions = "Inline role rule."
		role.InstructionsFile = instrPath
		roleInstr, err := loadRoleInstructions(role)
		if err != nil {
			t.Fatalf("loadRoleInstructions(%s): %v", name, err)
		}
		got := briefForRole(defaultConfig(), b, role, "", "/state/roles/task-42", "/src/app", "ENG-10", "Global standing rule.", roleInstr)
		for _, bad := range forbidden {
			if strings.Contains(got, bad) {
				t.Errorf("%s brief unexpectedly contains PR-authoring/auto-merge text %q:\n%s", name, bad, got)
			}
		}
		for _, must := range []string{
			"Working directory: /state/roles/task-42",
			"Configured repository (read-only reference only",
			"/src/app",
			"quartermaster close task-42 --by worker",
			"Global standing rule.",
			"Role instructions (" + name + "):",
			"Inline role rule.",
			"Always verify timeout bounds.",
		} {
			if !strings.Contains(got, must) {
				t.Errorf("%s brief missing %q:\n%s", name, must, got)
			}
		}
	}

	// Role-specific semantic requirements.
	revText := briefForRole(defaultConfig(), b, builtinRolePreset(roleReviewer), "", "/state/roles/task-42", "/src/app", "", "", "")
	for _, must := range []string{"skeptical", "head commit SHA", "needs_me", "file/line", "never include task IDs", "only when"} {
		if !strings.Contains(strings.ToLower(revText), strings.ToLower(must)) {
			t.Errorf("reviewer brief missing %q", must)
		}
	}
	if strings.Contains(revText, "ONLY when") {
		t.Errorf("reviewer brief still contains shouted prose booster ONLY")
	}
	invText := briefForRole(defaultConfig(), b, builtinRolePreset(roleInvestigator), "", "/state/roles/task-42", "/src/app", "", "", "")
	for _, must := range []string{"strictly read-only", "Make no mutations", "follow-up tasks"} {
		if !strings.Contains(invText, must) {
			t.Errorf("investigator brief missing %q", must)
		}
	}
	if strings.Contains(invText, "ZERO mutations") {
		t.Errorf("investigator brief still contains shouted prose booster ZERO")
	}
	rollText := briefForRole(defaultConfig(), b, builtinRolePreset(roleRollout), "", "/state/roles/task-42", "/src/app", "", "", "")
	for _, must := range []string{"rolling-out", "Actions run URL", "quartermaster gate plan", "Acceptance"} {
		if !strings.Contains(rollText, must) {
			t.Errorf("rollout brief missing %q", must)
		}
	}
	arText := briefForRole(defaultConfig(), b, builtinRolePreset(roleAutoresearch), "tj/task-42-opt", "/wt/task-42", "", "", "", "")
	for _, must := range []string{"pi-autoresearch", "QUARTERMASTER_AUTORESEARCH_MANIFEST", "run_experiment", "lock:bench-cpu", "autoresearch:running", "quartermaster autoresearch check-clean"} {
		if !strings.Contains(arText, must) {
			t.Errorf("autoresearch brief missing %q", must)
		}
	}

	// Missing instructions_file fails closed.
	badRole := builtinRolePreset(roleReviewer)
	badRole.InstructionsFile = filepath.Join(instrDir, "does-not-exist.md")
	if _, err := loadRoleInstructions(badRole); err == nil {
		t.Error("expected missing instructions_file to fail closed")
	}
}

func TestWorkerArgsMergingAndPiExcludeTools(t *testing.T) {
	cfg := defaultConfig()
	cfg.Agents = map[string]AgentConfig{
		"pi": {
			Args: []string{
				"--approve",
				"--model", "quartermaster/worker-auto",
				"--thinking", "medium",
				"--exclude-tools", "mcp__memory__memory_delete,mcp__memory__memory_cleanup",
			},
		},
		"claude": {Args: []string{"--model=opus", "--effort", "low"}},
		"muse":   {Args: []string{"--disable-sandbox", "--effort=low"}},
		"codex":  {Args: []string{"-m", "gpt-5", "-c", "model_reasoning_effort=low"}},
		"agy":    {Args: []string{"--mode", "auto", "--model", "gemini-old"}},
	}

	// pi: replaces model & thinking, appends extra args, merges exclude_tools preserving base without dupes.
	piRole := EffectiveRole{
		Name:         roleInvestigator,
		Model:        "anthropic/claude-opus-5-5",
		Thinking:     "xhigh",
		Args:         []string{"--no-lens-context"},
		ExcludeTools: []string{"edit", "mcp__memory__memory_delete", "write"},
	}
	gotPi := cfg.workerArgs("pi", piRole)
	wantPi := []string{
		"--approve",
		"--model", "anthropic/claude-opus-5-5",
		"--thinking", "xhigh",
		"--exclude-tools", "mcp__memory__memory_delete,mcp__memory__memory_cleanup,edit,write",
		"--no-lens-context",
	}
	if !slices.Equal(gotPi, wantPi) {
		t.Errorf("pi workerArgs:\n got %q\nwant %q", gotPi, wantPi)
	}

	// pi with -xt= form and no existing --model.
	gotPiShort := applyRoleArgs("pi", []string{"--approve", "-xt=bash,edit"}, EffectiveRole{
		Model:        "openai/gpt-5",
		ExcludeTools: []string{"write", "edit"},
	})
	wantPiShort := []string{"--approve", "--exclude-tools", "bash,edit,write", "--model", "openai/gpt-5"}
	if !slices.Equal(gotPiShort, wantPiShort) {
		t.Errorf("pi -xt merge:\n got %q\nwant %q", gotPiShort, wantPiShort)
	}

	// pi with no base exclusions appends --exclude-tools.
	gotPiFresh := applyRoleArgs("pi", []string{"--approve"}, EffectiveRole{ExcludeTools: []string{"edit", "write"}})
	wantPiFresh := []string{"--approve", "--exclude-tools", "edit,write"}
	if !slices.Equal(gotPiFresh, wantPiFresh) {
		t.Errorf("pi fresh exclude_tools:\n got %q\nwant %q", gotPiFresh, wantPiFresh)
	}

	// claude: replaces --model= and --effort, keeps --continue last.
	gotClaude := cfg.workerArgs("claude", EffectiveRole{Model: "sonnet", Thinking: "high"}, resumeArgs["claude"]...)
	wantClaude := []string{"--model", "sonnet", "--effort", "high", "--continue"}
	if !slices.Equal(gotClaude, wantClaude) {
		t.Errorf("claude workerArgs:\n got %q\nwant %q", gotClaude, wantClaude)
	}

	// muse: replaces --effort= with --reasoning-effort, keeps resume --last at end.
	gotMuse := cfg.workerArgs("muse", EffectiveRole{Model: "m1", Thinking: "high"}, resumeArgs["muse"]...)
	wantMuse := []string{"--disable-sandbox", "--reasoning-effort", "high", "--model", "m1", "resume", "--last"}
	if !slices.Equal(gotMuse, wantMuse) {
		t.Errorf("muse workerArgs:\n got %q\nwant %q", gotMuse, wantMuse)
	}

	// codex: replaces -m with --model and -c/-c=/--config/--config= model_reasoning_effort=... with --config, keeps resume --last at end.
	gotCodex := cfg.workerArgs("codex", EffectiveRole{Model: "o4", Thinking: "high"}, resumeArgs["codex"]...)
	wantCodex := []string{"--model", "o4", "--config", "model_reasoning_effort=high", "resume", "--last"}
	if !slices.Equal(gotCodex, wantCodex) {
		t.Errorf("codex workerArgs:\n got %q\nwant %q", gotCodex, wantCodex)
	}
	for _, in := range [][]string{
		{"-c=model_reasoning_effort=low"},
		{"--config", "model_reasoning_effort=low"},
		{"--config=model_reasoning_effort=low"},
	} {
		got := applyRoleArgs("codex", in, EffectiveRole{Thinking: "high"})
		want := []string{"--config", "model_reasoning_effort=high"}
		if !slices.Equal(got, want) {
			t.Errorf("codex replacement for %q:\n got %q\nwant %q", in, got, want)
		}
	}

	// agy: replaces --model and appends --effort.
	gotAgy := cfg.workerArgs("agy", EffectiveRole{Model: "gemini-4-neon-xhigh", Thinking: "xhigh"}, resumeArgs["agy"]...)
	wantAgy := []string{"--mode", "auto", "--model", "gemini-4-neon-xhigh", "--effort", "xhigh", "--continue"}
	if !slices.Equal(gotAgy, wantAgy) {
		t.Errorf("agy workerArgs:\n got %q\nwant %q", gotAgy, wantAgy)
	}

	// Calibrated role presets wire cleanly across all agent kinds, while implementer and
	// "inherit" opt-outs preserve base [agents.<kind>] effort settings.
	cleanCfg := defaultConfig()
	cleanCfg.Agents = map[string]AgentConfig{
		"claude": {Effort: effortMedium},
	}
	cleanCfg.Roles = map[string]RoleConfig{
		roleRollout: {Effort: effortInherit},
	}
	revRole, _ := cleanCfg.resolveRole(roleReviewer)
	invRole, _ := cleanCfg.resolveRole(roleInvestigator)
	rollInherit, _ := cleanCfg.resolveRole(roleRollout)
	impRole, _ := cleanCfg.resolveRole(roleImplementer)
	if got := cleanCfg.workerArgs("claude", revRole); !slices.Equal(got, []string{"--effort", "high"}) {
		t.Errorf("claude reviewer calibrated args = %q", got)
	}
	if got := cleanCfg.workerArgs("claude", invRole); !slices.Equal(got, []string{"--effort", "medium"}) {
		t.Errorf("claude investigator calibrated args = %q", got)
	}
	if got := cleanCfg.workerArgs("claude", rollInherit); !slices.Equal(got, []string{"--effort", "medium"}) {
		t.Errorf("claude rollout inherit args = %q, want base [--effort medium]", got)
	}
	if got := cleanCfg.workerArgs("claude", impRole); !slices.Equal(got, []string{"--effort", "medium"}) {
		t.Errorf("claude implementer args = %q, want base [--effort medium]", got)
	}
	if got := defaultConfig().workerArgs("codex", builtinRolePreset(roleRollout)); !slices.Equal(got, []string{"--config", "model_reasoning_effort=low"}) {
		t.Errorf("codex rollout calibrated args = %q", got)
	}
	if got := defaultConfig().workerArgs("muse", builtinRolePreset(roleReviewer)); !slices.Contains(got, "--reasoning-effort") || !slices.Contains(got, "high") {
		t.Errorf("muse reviewer calibrated args = %q", got)
	}
	if got := defaultConfig().workerArgs("agy", builtinRolePreset(roleInvestigator)); !slices.Equal(got, []string{"--mode", "auto", "--effort", "medium"}) {
		t.Errorf("agy investigator calibrated args = %q", got)
	}
	if got := defaultConfig().workerArgs("pi", builtinRolePreset(roleReviewer)); !slices.Contains(got, "--thinking") || !slices.Contains(got, "high") {
		t.Errorf("pi reviewer calibrated args = %q", got)
	}
}

// fakeRoleTools extends fakeTools with workspace create/list/close and bd list
// support so worktree = false dispatch, resume, and resolve run end-to-end.
func fakeRoleTools(t *testing.T) string {
	t.Helper()
	dir := fakeTools(t)
	herdrScript := `#!/bin/sh
echo "$*" >> "$LOG/herdr.log"
remote=
if [ "$1" = --machine ]; then remote=1; shift 2; fi
case "$1 $2" in
"agent list")
  if [ -n "$remote" ]; then echo "{\"result\":{\"agents\":${FAKE_REMOTE_AGENTS:-[]}}}"; else echo "{\"result\":{\"agents\":${FAKE_LOCAL_AGENTS:-[]}}}"; fi ;;
"worktree create"|"worktree open")
  echo '{"result":{"workspace":{"workspace_id":"w9"},"worktree":{"path":"/home/u/worktrees/x"},"root_pane":{"pane_id":"w9:p1"}}}' ;;
"worktree list")
  echo "{\"result\":{\"worktrees\":${FAKE_WORKTREES:-[]}}}" ;;
"workspace create")
  echo '{"result":{"workspace":{"workspace_id":"w5"},"root_pane":{"pane_id":"w5:p1"}}}' ;;
"workspace list")
  echo "{\"result\":{\"workspaces\":${FAKE_WORKSPACES:-[]}}}" ;;
"pane list")
  echo "{\"result\":{\"panes\":${FAKE_PANES:-[]}}}" ;;
"pane process-info")
  echo "{\"result\":{\"process_info\":{\"foreground_processes\":${FAKE_PROCS:-[]}}}}" ;;
*)
  echo '{"result":{}}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(herdrScript), 0o755); err != nil {
		t.Fatal(err)
	}
	tasksScript := `#!/bin/sh
echo "$*" >> "$LOG/tasks.log"
case "$1" in
show) echo "$FAKE_TASK" ;;
list) echo "${FAKE_TASKS_LIST:-[]}" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "tasks-stub"), []byte(tasksScript), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestWorktreeFalseDispatchResumeResolveLifecycle(t *testing.T) {
	dir := fakeRoleTools(t)
	fakePiTool(t, dir, piAutoListing, 0)

	cfg := hostsConfig()
	cfg.WorkerAgent = "pi"
	cfg.Agents = map[string]AgentConfig{
		"pi": {
			Args: []string{"--approve", "--model", piWorkerVirtualModel, "--exclude-tools", "mcp__memory__memory_delete"},
		},
	}
	cfg.Roles = map[string]RoleConfig{
		roleReviewer: {
			Model:        "anthropic/claude-opus-5-5",
			Thinking:     "high",
			Args:         []string{"--no-lens-context"},
			ExcludeTools: []string{"edit", "write"},
			Instructions: "Check edge cases.",
		},
	}

	// Task references an uncloned repo label: worktree = false must still dispatch cleanly!
	t.Setenv("FAKE_TASK", `[{"id":"task-7","title":"Review PR #99","status":"open","labels":["next","repo:uncloned"]}]`)
	msg, err := dispatch(cfg, newHerdr(), "task-7", DispatchOpts{Role: roleReviewer})
	if err != nil {
		t.Fatalf("dispatch reviewer: %v", err)
	}
	rdir, err := roleDir("task-7")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "role reviewer") || !strings.Contains(msg, rdir) {
		t.Errorf("dispatch msg = %q, want role reviewer and dir %s", msg, rdir)
	}

	// Verify <state>/roles/task-7 exists with mode 0700.
	fi, err := os.Stat(rdir)
	if err != nil {
		t.Fatalf("role dir not created: %v", err)
	}
	if !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Errorf("role dir mode = %v, want dir 0700", fi.Mode())
	}

	// Zero git worktree/branch creation; workspace created at roleDir instead.
	herdrLog := logLines(t, dir, "herdr")
	if hasLine(herdrLog, "worktree create") || hasLine(herdrLog, "worktree open") {
		t.Errorf("worktree = false unexpectedly created/opened a git worktree:\n%s", strings.Join(herdrLog, "\n"))
	}
	if !hasLine(herdrLog, "workspace create --cwd "+rdir+" --label task-7 --no-focus") {
		t.Errorf("workspace create missing:\n%s", strings.Join(herdrLog, "\n"))
	}
	// Agent started with role model, thinking, merged exclude_tools, and extra args.
	wantStart := "agent start task-7 --kind pi --pane w5:p1 --timeout 30000 -- --approve --model anthropic/claude-opus-5-5 --exclude-tools mcp__memory__memory_delete,edit,write --thinking high --no-lens-context"
	if !hasLine(herdrLog, wantStart) {
		t.Errorf("agent start missing role args:\nwant prefix: %s\ngot:\n%s", wantStart, strings.Join(herdrLog, "\n"))
	}
	// Env includes QUARTERMASTER_ROLE.
	if !slices.ContainsFunc(herdrLog, func(l string) bool {
		return strings.HasPrefix(l, "pane run w5:p1 ") && strings.Contains(l, "QUARTERMASTER_ROLE='reviewer'")
	}) {
		t.Errorf("QUARTERMASTER_ROLE not exported:\n%s", strings.Join(herdrLog, "\n"))
	}
	// Brief uses reviewer template (no auto-merge) and appends role instructions.
	fullHerdrLog := strings.Join(herdrLog, "\n")
	if !strings.Contains(fullHerdrLog, "agent prompt task-7 You are the quartermaster reviewer worker (role: reviewer) for task task-7") ||
		!strings.Contains(fullHerdrLog, "Role instructions (reviewer):\nCheck edge cases.") ||
		strings.Contains(fullHerdrLog, "auto-merge") {
		t.Errorf("reviewer brief not sent properly:\n%s", fullHerdrLog)
	}
	// Persists role:reviewer label on the task.
	tasksLog := logLines(t, dir, "tasks")
	if !slices.Contains(tasksLog, "label add task-7 role:reviewer") {
		t.Errorf("role:reviewer label not persisted: %q", tasksLog)
	}

	// Clear logs and test resume discovery & relaunch with role settings.
	_ = os.Remove(filepath.Join(dir, "herdr.log"))
	_ = os.Remove(filepath.Join(dir, "tasks.log"))

	// orphans must discover task-7 via <state>/roles/task-7 without calling worktree list!
	wtListCalls := 0
	resList, bareList, err := orphans(cfg, []Task{{
		ID:       "task-7",
		Title:    "Review PR #99",
		Status:   StatusInProgress,
		Assignee: "pi",
		Labels:   []string{"role:reviewer", "repo:uncloned"},
	}}, map[string]bool{}, nil, func(repo string) ([]Worktree, error) {
		wtListCalls++
		return nil, nil
	})
	if err != nil {
		t.Fatalf("orphans: %v", err)
	}
	if wtListCalls != 0 {
		t.Errorf("orphans called worktree list %d times for worktree=false task", wtListCalls)
	}
	if len(bareList) != 0 || len(resList) != 1 || resList[0].RoleDir != rdir {
		t.Fatalf("orphans got res=%+v bare=%+v", resList, bareList)
	}

	// Run resume() end-to-end for task-7.
	t.Setenv("FAKE_TASKS_LIST", `[{"id":"task-7","title":"Review PR #99","status":"in_progress","assignee":"pi","labels":["role:reviewer","repo:uncloned"]}]`)
	t.Setenv("FAKE_WORKSPACES", `[{"workspace_id":"w5","label":"task-7","worktree":null}]`)
	t.Setenv("FAKE_PANES", `[{"pane_id":"w5:p1","agent":""}]`)
	lines, err := resume(cfg, newHerdr(), []string{"task-7"}, "", "TJ")
	if err != nil {
		t.Fatalf("resume: %v (%v)", err, lines)
	}
	herdrLog = logLines(t, dir, "herdr")
	if hasLine(herdrLog, "worktree open") || hasLine(herdrLog, "worktree list") {
		t.Errorf("resume touched git worktrees for worktree=false task:\n%s", strings.Join(herdrLog, "\n"))
	}
	if !hasLine(herdrLog, wantStart) {
		t.Errorf("resume did not preserve role args:\nwant prefix: %s\ngot:\n%s", wantStart, strings.Join(herdrLog, "\n"))
	}

	// resolve refuses while task is still open/in_progress without --force.
	t.Setenv("FAKE_TASK", `[{"id":"task-7","title":"Review PR #99","status":"in_progress","labels":["role:reviewer","repo:uncloned"]}]`)
	if _, err := resolve(cfg, newHerdr(), "task-7", false); err == nil {
		t.Fatal("resolve should refuse open worktree=false task without --force")
	}

	// Close task and resolve: closes non-worktree workspace and deletes <state>/roles/task-7 cleanly without touching git.
	_ = os.Remove(filepath.Join(dir, "herdr.log"))
	t.Setenv("FAKE_TASK", `[{"id":"task-7","title":"Review PR #99","status":"closed","labels":["role:reviewer","repo:uncloned"]}]`)
	resMsg, err := resolve(cfg, newHerdr(), "task-7", false)
	if err != nil {
		t.Fatalf("resolve closed role task: %v", err)
	}
	if !strings.Contains(resMsg, "removed role directory "+rdir) {
		t.Errorf("resolve msg = %q", resMsg)
	}
	if _, err := os.Stat(rdir); !os.IsNotExist(err) {
		t.Errorf("role dir still exists after resolve: %v", err)
	}
	herdrLog = logLines(t, dir, "herdr")
	if !slices.Contains(herdrLog, "workspace close w5") {
		t.Errorf("resolve did not close role workspace:\n%s", strings.Join(herdrLog, "\n"))
	}
	if hasLine(herdrLog, "worktree list") || hasLine(herdrLog, "worktree remove") {
		t.Errorf("resolve touched git worktrees for worktree=false task:\n%s", strings.Join(herdrLog, "\n"))
	}

	// Second resolve is clean and idempotent.
	resMsg2, err := resolve(cfg, newHerdr(), "task-7", false)
	if err != nil || !strings.Contains(resMsg2, "nothing to remove: no role directory for task-7") {
		t.Errorf("idempotent resolve: %q, %v", resMsg2, err)
	}

	// Resume when no open workspace exists calls workspace create (never worktree open).
	if _, err := ensureRoleDir("task-8"); err != nil {
		t.Fatal(err)
	}
	rdir8, _ := roleDir("task-8")
	_ = os.Remove(filepath.Join(dir, "herdr.log"))
	t.Setenv("FAKE_TASKS_LIST", `[{"id":"task-8","title":"Investigate spike","status":"in_progress","assignee":"pi","labels":["role:investigator"]}]`)
	t.Setenv("FAKE_WORKSPACES", `[]`)
	t.Setenv("FAKE_PANES", `[]`)
	if _, err := resume(cfg, newHerdr(), []string{"task-8"}, "", "TJ"); err != nil {
		t.Fatalf("resume without open workspace: %v", err)
	}
	herdrLog = logLines(t, dir, "herdr")
	if !hasLine(herdrLog, "workspace create --cwd "+rdir8+" --label task-8 --no-focus") {
		t.Errorf("resume did not open workspace at role dir:\n%s", strings.Join(herdrLog, "\n"))
	}
	if !hasLine(herdrLog, "agent start task-8 --kind pi --pane w5:p1 --timeout 30000 -- --approve --model quartermaster/worker-auto --exclude-tools mcp__memory__memory_delete --thinking medium") {
		t.Errorf("resume did not apply investigator calibrated effort (--thinking medium):\n%s", strings.Join(herdrLog, "\n"))
	}
	if hasLine(herdrLog, "worktree open") {
		t.Errorf("resume called worktree open for worktree=false task:\n%s", strings.Join(herdrLog, "\n"))
	}
}

func TestWorktreeFalseConfiguredRepoRefAndMissingInstructionsFile(t *testing.T) {
	dir := fakeRoleTools(t)
	cfg := hostsConfig()

	// Configured repo:infra is referenced strictly read-only in the brief.
	t.Setenv("FAKE_TASK", `[{"id":"b-ref","title":"Audit infra","status":"open","labels":["next","repo:infra"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "b-ref", DispatchOpts{Role: roleInvestigator}); err != nil {
		t.Fatalf("dispatch investigator with repo:infra: %v", err)
	}
	fullLog := strings.Join(logLines(t, dir, "herdr"), "\n")
	if !strings.Contains(fullLog, "Configured repository (read-only reference only — never edit, checkout, commit, or dirty it): /home/u/src/infra.") {
		t.Errorf("brief missing read-only repo reference:\n%s", fullLog)
	}

	// Missing instructions_file fails closed before claiming or creating role dir.
	_ = os.Remove(filepath.Join(dir, "tasks.log"))
	cfg.Roles = map[string]RoleConfig{
		roleRollout: {InstructionsFile: filepath.Join(t.TempDir(), "missing.md")},
	}
	t.Setenv("FAKE_TASK", `[{"id":"b-miss","title":"Rollout","status":"open","labels":["next"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "b-miss", DispatchOpts{Role: roleRollout}); err == nil || !strings.Contains(err.Error(), "instructions_file") {
		t.Fatalf("expected missing instructions_file error, got %v", err)
	}
	if _, ok := hasRoleDir("b-miss"); ok {
		t.Error("failed dispatch still created role dir")
	}
	if hasLine(logLines(t, dir, "tasks"), "update b-miss --claim") {
		t.Error("failed dispatch still claimed task")
	}
}

func TestRunRolesWithoutRepoConfigured(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	conf := "[roles.triage]\nworktree = false\nbrief = \"investigator\"\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"roles", "--json"}); err != nil {
		t.Fatalf("run(roles --json) without repo failed: %v", err)
	}
}

func TestDispatchRoleFailClosedAndLabelReplacement(t *testing.T) {
	dir := fakeRoleTools(t)
	cfg := hostsConfig()

	// Unknown --role fails closed before creating anything.
	t.Setenv("FAKE_TASK", `[{"id":"b-1","title":"T","status":"open"}]`)
	if _, err := dispatch(cfg, newHerdr(), "b-1", DispatchOpts{Role: "unknown"}); err == nil || !strings.Contains(err.Error(), "unknown role") {
		t.Fatalf("unknown --role: err=%v", err)
	}
	if hasLine(logLines(t, dir, "tasks"), "update b-1 --claim") {
		t.Error("failed unknown --role still claimed task")
	}

	// Multiple role:* labels on task fail closed.
	t.Setenv("FAKE_TASK", `[{"id":"b-2","title":"T","status":"open","labels":["role:reviewer","role:rollout"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "b-2", DispatchOpts{}); err == nil || !strings.Contains(err.Error(), "multiple role labels") {
		t.Fatalf("multiple role labels: err=%v", err)
	}

	// Overriding existing role:reviewer label with --role investigator replaces the label.
	t.Setenv("FAKE_TASK", `[{"id":"b-3","title":"Diagnose","status":"open","labels":["next","role:reviewer"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "b-3", DispatchOpts{Role: roleInvestigator}); err != nil {
		t.Fatalf("override role: %v", err)
	}
	tasksLog := logLines(t, dir, "tasks")
	if !slices.Contains(tasksLog, "label remove b-3 role:reviewer") || !slices.Contains(tasksLog, "label add b-3 role:investigator") {
		t.Errorf("role label replacement failed: %q", tasksLog)
	}
}

func TestRolesCmdTextAndJSON(t *testing.T) {
	cfg := defaultConfig()
	cfg.Roles = map[string]RoleConfig{
		roleReviewer: {
			Agent:        "pi",
			Model:        "anthropic/claude-opus-5-5",
			Thinking:     "high",
			ExcludeTools: []string{"edit", "write"},
		},
		"triage": {
			Worktree: boolPtr(false),
			Brief:    roleInvestigator,
			Agent:    "claude",
			Model:    "sonnet",
		},
	}

	// JSON output parses structurally with all built-ins + custom roles and required fields.
	var jsonBuf bytes.Buffer
	if err := rolesCmd(cfg, nil, true, &jsonBuf); err != nil {
		t.Fatalf("rolesCmd --json: %v", err)
	}
	var got []EffectiveRole
	if err := json.Unmarshal(jsonBuf.Bytes(), &got); err != nil {
		t.Fatalf("json.Unmarshal: %v\n%s", err, jsonBuf.String())
	}
	if len(got) != 6 {
		t.Fatalf("got %d roles, want 6: %+v", len(got), got)
	}
	byName := map[string]EffectiveRole{}
	for _, r := range got {
		byName[r.Name] = r
	}
	if r := byName[roleImplementer]; !r.Worktree || r.Thinking != "" || r.Brief != roleImplementer || r.Custom {
		t.Errorf("implementer = %+v", r)
	}
	if r := byName[roleReviewer]; r.Worktree || r.Agent != "pi" || r.Model != "anthropic/claude-opus-5-5" ||
		r.Thinking != effortHigh || r.Brief != roleReviewer || !slices.Equal(r.ExcludeTools, []string{"edit", "write"}) || r.Custom || !r.Configured {
		t.Errorf("reviewer = %+v", r)
	}
	if r := byName[roleInvestigator]; r.Worktree || r.Thinking != effortMedium || r.Brief != roleInvestigator || r.Custom {
		t.Errorf("investigator = %+v", r)
	}
	if r := byName[roleRollout]; r.Worktree || r.Thinking != effortLow || r.Brief != roleRollout || r.Custom {
		t.Errorf("rollout = %+v", r)
	}
	if r := byName[roleAutoresearch]; !r.Worktree || r.Agent != "pi" || r.Thinking != effortHigh || r.Brief != roleAutoresearch || r.Custom {
		t.Errorf("autoresearch = %+v", r)
	}
	if r := byName["triage"]; r.Worktree || r.Agent != "claude" || r.Model != "sonnet" || r.Thinking != effortMedium || r.Brief != roleInvestigator || !r.Custom || !r.Configured {
		t.Errorf("triage = %+v", r)
	}

	// Text table output includes headers, calibrated effort levels, and roles.
	var textBuf bytes.Buffer
	if err := rolesCmd(cfg, nil, false, &textBuf); err != nil {
		t.Fatalf("rolesCmd text: %v", err)
	}
	txt := textBuf.String()
	for _, want := range []string{"ROLE", "WORKTREE", "THINKING", "EXCLUDE_TOOLS", "CUSTOM", "implementer", "reviewer", "investigator", "rollout", "autoresearch", "triage", "edit,write", effortHigh, effortMedium, effortLow} {
		if !strings.Contains(txt, want) {
			t.Errorf("roles table missing %q:\n%s", want, txt)
		}
	}

	// Extra positional args return usage error.
	if err := rolesCmd(cfg, []string{"extra"}, false, &textBuf); err == nil {
		t.Error("expected usage error on extra args")
	}
}

func TestContextAndCoordinatorGuideRoles(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{Repo: "/r"}
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

	threads := []Thread{
		{
			Task:  Task{ID: "b-rev", Title: "Review auth PR", Status: StatusInProgress, Labels: []string{"role:reviewer"}, UpdatedAt: now},
			Agent: &Agent{Name: "b-rev", Kind: "pi", Status: "working"},
		},
		{
			Task:  Task{ID: "b-bad", Title: "Conflicting roles", Status: StatusInProgress, Labels: []string{"role:reviewer", "role:rollout"}, UpdatedAt: now},
			Agent: &Agent{Name: "b-bad", Kind: "pi", Status: "idle"},
		},
	}

	out := renderContext(cfg, threads, nil, nil, nil, TickerState{}, nil, now)
	if !strings.Contains(out, "- b-rev [role:reviewer] · ") {
		t.Errorf("context text missing role tag:\n%s", out)
	}
	if !strings.Contains(out, "WARNING: b-bad has multiple role labels") {
		t.Errorf("context text missing multiple-role warning:\n%s", out)
	}

	// JSON context carries role field on non-default role thread.
	jsonOut, err := renderContextWith(cfg, threads, nil, nil, nil, TickerState{}, nil, now, ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("renderContextWith JSON: %v", err)
	}
	var doc struct {
		Threads []struct {
			Task string `json:"task"` // compat: phase B (#434)
			Role string `json:"role"`
		} `json:"threads"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &doc); err != nil {
		t.Fatalf("unmarshal context JSON: %v", err)
	}
	foundRev := false
	for _, th := range doc.Threads {
		if th.Task == "b-rev" && th.Role == roleReviewer {
			foundRev = true
		}
	}
	if !foundRev {
		t.Errorf("context JSON did not include role=reviewer for b-rev: %+v", doc.Threads)
	}

	// coordinatorGuide documents --role, role:<name>, quartermaster roles, ping-pong review, and chained rollout.
	guide := coordinatorGuide(cfg)
	for _, want := range []string{
		"--role implementer|reviewer|investigator|rollout",
		"role:<name>",
		"quartermaster roles",
		"quartermaster review request",
		"quartermaster review verdict",
		"quartermaster rollout chain",
		"--rollout-target",
		"rollout-target:<target>",
	} {
		if !strings.Contains(guide, want) {
			t.Errorf("coordinatorGuide missing %q", want)
		}
	}
}

func TestRolloutTargetLabelParsingBriefAndContext(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{Repo: "/r"}
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	// Valid target parsing.
	b := Task{ID: "roll-1", Title: "Deploy to dev", Status: StatusInProgress, Labels: []string{"role:rollout", "rollout-target:dev"}}
	if got, err := rolloutTarget(b); err != nil || got != "dev" {
		t.Fatalf("rolloutTarget = %q, %v; want dev", got, err)
	}
	// Rollout brief surfaces target and the gate-plan interlock.
	rb := briefForRole(defaultConfig(), b, builtinRolePreset(roleRollout), "", "/state/roles/roll-1", "/r", "", "", "")
	for _, want := range []string{"Target environment/stack: `dev`", "Gate every preview for `dev`", "rolling-out"} {
		if !strings.Contains(rb, want) {
			t.Errorf("rolloutBrief missing %q:\n%s", want, rb)
		}
	}
	// Reviewer brief surfaces ping-pong verdict handoff and profile-governed approval without PR-authoring boilerplate.
	revText := briefForRole(defaultConfig(), Task{ID: "rev-1", Title: "Review change"}, builtinRolePreset(roleReviewer), "", "/state/roles/rev-1", "/r", "", "", "")
	if !strings.Contains(revText, "quartermaster review verdict") || !strings.Contains(revText, "only when the task or profile says approving is part of the job") || strings.Contains(revText, "auto-merge") {
		t.Errorf("reviewerBrief missing verdict/approve command or leaked auto-merge:\n%s", revText)
	}

	// Fail closed on empty, invalid, or duplicate rollout-target:* labels.
	for _, tc := range []struct {
		name   string
		labels []string
		want   string
	}{
		{"empty target", []string{"rollout-target:"}, "empty rollout-target:"},
		{"bad whitespace target", []string{"rollout-target:dev east"}, "invalid rollout target"},
		{"multiple targets", []string{"rollout-target:dev", "rollout-target:staging"}, "multiple rollout target labels"},
	} {
		if _, err := rolloutTarget(Task{ID: "b-x", Labels: tc.labels}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err=%v, want %q", tc.name, err, tc.want)
		}
	}

	// Context renders [target:dev] tag and JSON rollout_target field, plus warnings for duplicate target labels.
	bad := Task{ID: "roll-bad", Title: "Bad targets", Status: StatusInProgress, Labels: []string{"role:rollout", "rollout-target:dev", "rollout-target:prod"}}
	threads := []Thread{
		{Task: b, Agent: &Agent{Name: "roll-1", Kind: "pi", Status: "working"}},
		{Task: bad, Agent: &Agent{Name: "roll-bad", Kind: "pi", Status: "idle"}},
	}
	out := renderContext(cfg, threads, nil, nil, nil, TickerState{}, nil, now)
	if !strings.Contains(out, "- roll-1 [role:rollout] [target:dev] · ") {
		t.Errorf("context text missing target tag:\n%s", out)
	}
	if !strings.Contains(out, "WARNING: roll-bad has multiple rollout target labels") {
		t.Errorf("context text missing duplicate target warning:\n%s", out)
	}
	jsonOut, err := renderContextWith(cfg, threads, nil, nil, nil, TickerState{}, nil, now, ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("context JSON: %v", err)
	}
	var doc struct {
		Threads []struct {
			Task          string `json:"task"` // compat: phase B (#434)
			RolloutTarget string `json:"rollout_target"`
		} `json:"threads"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &doc); err != nil {
		t.Fatalf("unmarshal context JSON: %v", err)
	}
	found := false
	for _, th := range doc.Threads {
		if th.Task == "roll-1" && th.RolloutTarget == "dev" {
			found = true
		}
	}
	if !found {
		t.Errorf("context JSON missing rollout_target=dev: %+v", doc.Threads)
	}
}

func TestRoleUnknownErrorHintAndAutoresearchForgeAgnosticBrief(t *testing.T) {
	cfg := Config{Repo: "/r"}
	if _, err := cfg.resolveRole("nonexistent"); err == nil || !strings.Contains(err.Error(), "quartermaster roles") {
		t.Errorf("unknown role err = %v, want quartermaster roles hint", err)
	}
	ar := briefForRoleWithForge(defaultConfig(),
		Task{ID: "ar-2", Title: "Tune parser"},
		builtinRolePreset(roleAutoresearch),
		"alice/ar-2-tune", "/wt/ar-2", "", "", "", "", false,
	)
	for _, bad := range []string{"gh pr merge", "gh` shims", "PR merge"} {
		if strings.Contains(ar, bad) {
			t.Errorf("forge-agnostic autoresearch brief leaked GitHub token %q:\n%s", bad, ar)
		}
	}
	for _, want := range []string{"QUARTERMASTER_AUTORESEARCH_MANIFEST", "quartermaster autoresearch check-clean", "record the finalized commit SHA"} {
		if !strings.Contains(ar, want) {
			t.Errorf("forge-agnostic autoresearch brief missing %q:\n%s", want, ar)
		}
	}
}

func TestStreamlinedRoleGuidanceAndNoMandatoryHandoffs(t *testing.T) {
	directCfg := Config{Repo: "/r", Operator: "alice"}
	delegatedCfg := directCfg
	delegatedCfg.CoordinatorMode = coordinatorModeDelegated

	for name, guide := range map[string]string{
		"direct":    coordinatorGuide(directCfg),
		"delegated": coordinatorGuide(delegatedCfg),
	} {
		for _, want := range []string{
			"Keep diagnosis→fix in one `implementer` worker by default",
			"strict read-only isolation",
			"rather than mandatory investigator→implementer handoffs",
			"avoid stacking intermediate review loops on routine PRs already covered by an automated review gate",
			"high-risk `security_paths`",
			"auto-trigger skips routine non-`security_paths` PRs covered by an automated review gate while always escalating `security_paths`",
			"read-only verifier",
		} {
			if !strings.Contains(guide, want) {
				t.Errorf("%s coordinatorGuide missing streamlined guidance %q", name, want)
			}
		}
	}

	b := Task{ID: "task-stream", Title: "Diagnose and fix cache race", Status: StatusInProgress}
	inv := briefForRole(defaultConfig(), b, builtinRolePreset(roleInvestigator), "", "/state/roles/task-stream", "/r", "", "", "")
	for _, want := range []string{
		"strict read-only isolation boundary",
		"one implementer can own the fix end-to-end",
		"Make no mutations",
	} {
		if !strings.Contains(inv, want) {
			t.Errorf("investigatorBrief missing %q:\n%s", want, inv)
		}
	}

	rev := briefForRole(defaultConfig(), b, builtinRolePreset(roleReviewer), "", "/state/roles/task-stream", "/r", "", "", "")
	for _, want := range []string{
		"avoid redundant churn over passing automated checks",
		"respect any configured review-loop round cap",
	} {
		if !strings.Contains(rev, want) {
			t.Errorf("reviewerBrief missing %q:\n%s", want, rev)
		}
	}
}
