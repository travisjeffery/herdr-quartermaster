package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// [verifier] env is laid over the closer's environment after scrubbing, so
// it wins; the verifier's own identity keys stay pinned after it.
func TestVerifierEnvOverridesInheritedEnv(t *testing.T) {
	t.Parallel()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	in := []string{
		"PATH=/usr/bin",
		"AWS_PROFILE=admin",
		"KUBECONFIG=/home/x/.kube/config",
		"AWS_PROFILE=admin-again",
		"BEADS_ACTOR=worker",
		"HERDR_PANE_ID=p1",
	}
	got := verifierEnv(in, map[string]string{
		"AWS_PROFILE": "viewer",
		"KUBECONFIG":  "~/.kube/verifier.config",
		// Reserved keys that got past validation (a Config built in code)
		// are still dropped.
		"BEADS_ACTOR": "worker",
		"BD_READONLY": "0",
		"LD_PRELOAD":  "/tmp/x.so",
	})
	want := []string{
		"PATH=/usr/bin",
		"AWS_PROFILE=viewer",
		"KUBECONFIG=" + filepath.Join(home, ".kube/verifier.config"),
		"QUARTERMASTER_ACTOR=verifier",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("verifierEnv:\ngot  %v\nwant %v", got, want)
	}
}

func TestVerifierEnvValidation(t *testing.T) {
	t.Parallel()
	ok := VerifierConfig{Backend: "pi", Env: map[string]string{"AWS_PROFILE": "viewer", "KUBECONFIG": "/abs/verifier.config", "EMPTY": ""}}
	if err := ok.validate(); err != nil {
		t.Fatalf("valid env rejected: %v", err)
	}
	for _, key := range []string{
		"QUARTERMASTER_ACTOR", "BEADS_ACTOR", "BD_READONLY", "PI_SESSION_ID", "PI_MODEL", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT",
		"ANTIGRAVITY_CSRF_TOKEN", "HERDR_PANE_ID", "QUARTERMASTER_BEAD", "QUARTERMASTER_ROLE", "RIPGREP_CONFIG_PATH",
		"QUARTERMASTER_LAYER", "QUARTERMASTER_COORDINATOR_LAYER",
		"LD_PRELOAD", "LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES",
	} {
		for name, cfg := range map[string]VerifierConfig{
			"primary":  {Env: map[string]string{key: "x"}},
			"fallback": {Backend: "pi", Fallback: []string{"claude"}, FallbackConfig: map[string]VerifierFallbackConfig{"claude": {Env: map[string]string{key: "x"}}}},
		} {
			if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "reserved for the verifier") {
				t.Errorf("%s env %s: validate() = %v, want reserved", name, key, err)
			}
		}
	}
	for key, val := range map[string]string{"A-B": "x", "1X": "x", "": "x", "MULTI": "a\nb"} {
		if err := (VerifierConfig{Env: map[string]string{key: val}}).validate(); err == nil {
			t.Errorf("env %q=%q accepted", key, val)
		}
	}
}

// Env applies to every attempt; a fallback's table lays its own env over it.
func TestVerifierEnvReachesEveryAttempt(t *testing.T) {
	t.Parallel()
	v := VerifierConfig{
		Backend: "pi", Minutes: 9,
		Env:      map[string]string{"AWS_PROFILE": "viewer", "KUBECONFIG": "/k/verifier.config"},
		Fallback: []string{"claude", "agy"},
		FallbackConfig: map[string]VerifierFallbackConfig{
			"agy": {Env: map[string]string{"AWS_PROFILE": "other-viewer"}},
		},
	}
	if err := v.validate(); err != nil {
		t.Fatal(err)
	}
	chain := v.chain()
	if len(chain) != 3 {
		t.Fatalf("chain: %+v", chain)
	}
	if !reflect.DeepEqual(chain[1], VerifierConfig{Backend: "claude", Minutes: 9, Env: v.Env}) {
		t.Fatalf("claude fallback: %+v", chain[1])
	}
	if want := map[string]string{"AWS_PROFILE": "other-viewer", "KUBECONFIG": "/k/verifier.config"}; !reflect.DeepEqual(chain[2].Env, want) {
		t.Fatalf("agy fallback env: %v, want %v", chain[2].Env, want)
	}
	if v.Env["AWS_PROFILE"] != "viewer" {
		t.Fatalf("merging a fallback's env changed the primary's: %v", v.Env)
	}
}

// A real run: the child sees the configured env, not the closer's.
func TestRunVerifierAppliesConfiguredEnv(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\nprintf '%s|%s|%s:%s' \"$AWS_PROFILE\" \"$KUBECONFIG\" \"$QUARTERMASTER_ACTOR\" \"${BD_READONLY:-unset}\" > \"$FIXTURE/env\"\nprintf '%s\\n' \"$FIXTURE_OUT\"\n"
	if err := os.WriteFile(filepath.Join(dir, "verifier-stub"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FIXTURE", dir)
	t.Setenv("FIXTURE_OUT", passOut)
	t.Setenv("AWS_PROFILE", "admin")
	t.Setenv("KUBECONFIG", "/home/x/.kube/config")
	setActorEnv(t, "worker")
	v := VerifierConfig{Command: []string{filepath.Join(dir, "verifier-stub")}, Env: map[string]string{"AWS_PROFILE": "viewer", "KUBECONFIG": "/k/verifier.config"}}
	if out, err := runVerifier(v, dir, "prompt"); err != nil || strings.TrimSpace(out) != passOut {
		t.Fatalf("runVerifier = %q, %v", out, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "env"))
	if err != nil || string(got) != "viewer|/k/verifier.config|verifier:unset" {
		t.Fatalf("child env = %q, %v", got, err)
	}
}

// A verdict binds to the env it ran under, and a config without env keeps
// the contexts it had.
func TestVerifierContextBindsEnv(t *testing.T) {
	t.Parallel()
	base := VerifierConfig{Backend: "agy", Mode: "live-readonly", AllowCommands: []string{"dig"}}
	withEnv := base
	withEnv.Env = map[string]string{"AWS_PROFILE": "viewer"}
	otherEnv := base
	otherEnv.Env = map[string]string{"AWS_PROFILE": "other"}
	emptyEnv := base
	emptyEnv.Env = map[string]string{}
	if liveVerifierContext(base, "p") != liveVerifierContext(emptyEnv, "p") {
		t.Error("an empty env changed the live context")
	}
	if liveVerifierContext(base, "p") == liveVerifierContext(withEnv, "p") || liveVerifierContext(withEnv, "p") == liveVerifierContext(otherEnv, "p") {
		t.Error("the live context does not bind env")
	}
	pi := VerifierConfig{Backend: "pi"}
	piEnv := VerifierConfig{Backend: "pi", Env: map[string]string{"A": "b"}}
	if piVerifierContext(pi, "p") == piVerifierContext(piEnv, "p") {
		t.Error("the pi context does not bind env")
	}
	fam := VerifierConfig{Backend: "pi", ModelFamilies: []string{"astra"}}
	famEnv := VerifierConfig{Backend: "pi", ModelFamilies: []string{"astra"}, Env: map[string]string{"A": "b"}}
	if piVerifierContext(fam, "p") == piVerifierContext(famEnv, "p") {
		t.Error("the pi families context does not bind env")
	}
}

func liveClaudeFallback() VerifierConfig {
	return VerifierConfig{
		Backend: "pi", ModelFamilies: []string{"astra"}, Minutes: 15,
		Env:      map[string]string{"AWS_PROFILE": "viewer"},
		Fallback: []string{"claude"},
		FallbackConfig: map[string]VerifierFallbackConfig{"claude": {
			Mode:    "live-readonly",
			Minutes: 20,
			AllowCommands: []string{
				"kubectl config get-contexts",
				"kubectl --context arn:aws:eks:us-east-2:123456789012:cluster/example get",
				"kubectl --context arn:aws:eks:us-east-2:123456789012:cluster/example logs",
				"aws --profile viewer * describe-*",
				"linear issue view",
			},
			DenyPaths: []string{"/home/x/.kube/verifier.config"},
		}},
	}
}

// A fallback table runs the fallback live-readonly with its own allowlist,
// under the same built-in denies a live-readonly primary has.
func TestVerifierFallbackConfigRunsLiveReadOnly(t *testing.T) {
	t.Parallel()
	v := liveClaudeFallback()
	if err := v.validate(); err != nil {
		t.Fatal(err)
	}
	chain := v.chain()
	fb := chain[1]
	if fb.Backend != "claude" || !fb.isLiveReadOnly() || fb.Minutes != 20 || fb.Env["AWS_PROFILE"] != "viewer" || len(fb.Fallback) != 0 || len(fb.Command) != 0 {
		t.Fatalf("fallback link: %+v", fb)
	}
	argv, err := fb.command()
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{
		"--permission-mode dontAsk", "--strict-mcp-config", "--setting-sources",
		"Bash(kubectl config get-contexts:*)",
		"Bash(kubectl --context arn:aws:eks:us-east-2:123456789012:cluster/example get:*)",
		"Bash(aws --profile viewer * describe-*)",
		"Bash(linear issue view:*)",
		// Built-in denies are kept.
		"Bash(kubectl delete:*)", "Bash(kubectl exec:*)", "Bash(kubectl *secret*)",
		"Bash(quartermaster close:*)", "Bash(bd close:*)", "Bash(git push:*)",
		"Bash(aws *secretsmanager*)", "Bash(curl:*)",
		"Bash(kubectl *--kubeconfig*)", "Bash(kubectl *--as*)", "Bash(kubectl *config view*)", "Bash(kubectl *config set*)",
		"Read(/home/x/.kube/verifier.config)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("claude fallback argv missing %q", want)
		}
	}
	assertNoMixedClaudeBashRules(t, argv)
	// The primary is unchanged by its fallback's table.
	if chain[0].isLiveReadOnly() || len(chain[0].AllowCommands) != 0 {
		t.Fatalf("primary picked up the fallback's settings: %+v", chain[0])
	}
	// The fallback's prompt describes its own live tools.
	cfg := defaultConfig()
	cfg.Verifier = v
	links := verifierChain(cfg, (&fakeClose{task: noPRTask()}).env(), noPRTask())
	if !strings.Contains(links[1].prompt, `mode = "live-readonly"`) || !strings.Contains(links[1].prompt, "kubectl config get-contexts") ||
		strings.Contains(links[0].prompt, `mode = "live-readonly"`) {
		t.Fatalf("prompts do not follow each link's own config:\nprimary: %s\nfallback: %s", links[0].prompt, links[1].prompt)
	}
}

func TestVerifierFallbackTableValidation(t *testing.T) {
	t.Parallel()
	withFallback := func(name string, fc VerifierFallbackConfig) VerifierConfig {
		return VerifierConfig{Backend: "pi", Fallback: []string{name}, FallbackConfig: map[string]VerifierFallbackConfig{name: fc}}
	}
	for name, tc := range map[string]struct {
		cfg  VerifierConfig
		want string
	}{
		"table for a backend not in fallback": {
			VerifierConfig{Backend: "pi", Fallback: []string{"claude"}, FallbackConfig: map[string]VerifierFallbackConfig{"agy": {}}},
			`fallback_config "agy": not a backend named in fallback`,
		},
		"table without any fallback": {
			VerifierConfig{Backend: "pi", FallbackConfig: map[string]VerifierFallbackConfig{"claude": {}}},
			`fallback_config "claude": not a backend named in fallback`,
		},
		"mutating allow command": {
			withFallback("claude", VerifierFallbackConfig{Mode: "live-readonly", AllowCommands: []string{"kubectl delete"}}),
			"mutating subcommand",
		},
		"kubectl config view": {
			withFallback("claude", VerifierFallbackConfig{Mode: "live-readonly", AllowCommands: []string{"kubectl config view"}}),
			"mutating subcommand",
		},
		"allowlist without live-readonly": {
			withFallback("claude", VerifierFallbackConfig{AllowCommands: []string{"dig"}}),
			`require mode = "live-readonly"`,
		},
		"pi stays filesystem-only": {
			VerifierConfig{Fallback: []string{"pi"}, FallbackConfig: map[string]VerifierFallbackConfig{"pi": {Mode: "live-readonly"}}},
			"strictly filesystem-only",
		},
		"agy keeps its kubectl config deny": {
			withFallback("agy", VerifierFallbackConfig{Mode: "live-readonly", AllowCommands: []string{"kubectl config get-contexts"}}),
			"kubectl config reads require backend",
		},
		"claude model": {
			withFallback("claude", VerifierFallbackConfig{Model: "x"}),
			"verifier model requires backend pi or agy",
		},
		"negative minutes": {
			withFallback("claude", VerifierFallbackConfig{Minutes: -1}),
			"minutes -1 is negative",
		},
		"claude mcp without mcp_config": {
			withFallback("claude", VerifierFallbackConfig{Mode: "live-readonly", AllowMCP: []string{"victoriametrics/query"}}),
			"requires mcp_config",
		},
	} {
		if err := tc.cfg.validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: validate() = %v, want substring %q", name, err, tc.want)
		}
		if _, err := tc.cfg.command(); err == nil {
			t.Errorf("%s: command() ran an invalid config", name)
		}
	}
}

func TestParseAllowCommandKubectlReads(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{
		"kubectl config get-contexts",
		"kubectl config current-context",
		"kubectl --context arn:aws:eks:us-east-2:123456789012:cluster/name_x-1 get",
		"kubectl --context user@cluster describe",
		"kubectl --context short logs",
	} {
		if _, err := parseAllowCommand(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"kubectl config view",
		"kubectl config view --raw",
		"kubectl config get-contexts --kubeconfig",
		"kubectl config set-context x",
		"kubectl config use-context x",
		"kubectl --context a;b get",
		"kubectl --context * get",
		"kubectl --context -x get",
		"kubectl --context ctx delete",
		"kubectl --context ctx get secrets",
		"aws --profile a:b * describe-*",
	} {
		if _, err := parseAllowCommand(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Every claude verifier, strict default included, keeps kubectl on the
// credentials its environment selects; agy denies the same flags.
func TestVerifierDeniesKubectlCredentialOverrides(t *testing.T) {
	t.Parallel()
	joined := strings.Join(defaultVerifierCommand, " ")
	for _, want := range []string{"--disallowedTools", "Bash(kubectl *--kubeconfig*)", "Bash(kubectl *--token*)", "Bash(kubectl *--as*)", "Bash(kubectl *config view*)"} {
		if !strings.Contains(joined, want) {
			t.Errorf("default claude verifier lacks %q", want)
		}
	}
	settings, err := (VerifierConfig{Backend: "agy"}).agySettings()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(settings.Permissions.Deny, func(r string) bool {
		return strings.HasPrefix(r, "command(regex:^kubectl$") && strings.Contains(r, "kubeconfig|token|as|")
	}) {
		t.Error("agy settings lack the kubectl credential-flag deny")
	}
	// The core allow of "kubectl get" matches by prefix, so without the deny
	// a trailing --kubeconfig would get through.
	for _, cmd := range []string{
		"kubectl get pods --kubeconfig /home/x/.kube/config",
		"kubectl get pods --kubeconfig=/home/x/.kube/config",
		"kubectl --context c get pods --as admin",
		"kubectl describe pod p --token abc",
	} {
		if _, denied := evalAgyCommandPolicy(t, settings, cmd); !denied {
			t.Errorf("agy does not deny %q", cmd)
		}
	}
	for _, cmd := range []string{"kubectl get pods -A", "kubectl --context c get pods --all-namespaces"} {
		if allowed, denied := evalAgyCommandPolicy(t, settings, cmd); !allowed || denied {
			t.Errorf("agy %q: allowed=%v denied=%v", cmd, allowed, denied)
		}
	}
}

func TestVerifierDryRunRecordsNothing(t *testing.T) {
	t.Parallel()
	cfg := defaultConfig()
	cfg.Verifier = VerifierConfig{Backend: "pi", Fallback: []string{"claude"}, Env: map[string]string{"AWS_PROFILE": "viewer"},
		FallbackConfig: map[string]VerifierFallbackConfig{"claude": {Mode: "live-readonly", AllowCommands: []string{"dig"}}}}
	f := &fakeClose{task: noPRTask(), outs: []string{blockedOut}, fallback: map[string]fakeVerifierRun{"claude": {out: passOut}}}
	full := f.env()
	// Only what a dry run may use; anything that writes would panic.
	env := closeEnv{verify: full.verify, verifyFallback: full.verifyFallback, now: full.now}
	var out bytes.Buffer
	if err := verifierCmd(cfg, full.show, env, []string{"dry-run", f.task.ID}, &out); err != nil {
		t.Fatalf("dry run: %v\n%s", err, out.String())
	}
	text := out.String()
	for _, want := range []string{
		"nothing is recorded", "chain[0] backend=pi", "chain[1] backend=claude mode=live-readonly",
		"env=AWS_PROFILE", "attempt 0 pi: unverifiable", "attempt 1 claude: pass", "outcome pass",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("dry run output lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "viewer") {
		t.Errorf("dry run printed an env value:\n%s", text)
	}
	if len(f.notes) != 0 || len(f.journal) != 0 || f.closed != "" || f.status != "" || len(f.events) != 0 {
		t.Fatalf("dry run changed state: notes=%v journal=%v closed=%q status=%q events=%v", f.notes, f.journal, f.closed, f.status, f.events)
	}
	if len(f.fallbackRuns) != 1 || f.fallbackRuns[0].Env["AWS_PROFILE"] != "viewer" || !f.fallbackRuns[0].isLiveReadOnly() {
		t.Fatalf("fallback ran with %+v", f.fallbackRuns)
	}

	// A run that does not pass says so, and still records nothing.
	f2 := &fakeClose{task: noPRTask(), outs: []string{failOut}}
	full2 := f2.env()
	env2 := closeEnv{verify: full2.verify, verifyFallback: full2.verifyFallback, now: full2.now}
	if err := verifierDryRun(cfg, env2, f2.task, io.Discard); !errors.Is(err, errVerifierDryRunNotPassed) {
		t.Fatalf("failing dry run: %v", err)
	}
	if len(f2.notes) != 0 || len(f2.journal) != 0 {
		t.Fatalf("failing dry run changed state: %v %v", f2.notes, f2.journal)
	}

	for _, args := range [][]string{nil, {"dry-run"}, {"run", "x"}, {"dry-run", "--yes"}, {"dry-run", "a", "b"}} {
		if err := verifierCmd(cfg, full.show, env, args, io.Discard); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("args %q: %v", args, err)
		}
	}
}

func TestLoadConfigVerifierEnvAndFallbackTables(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeCfg(t, `
repo = "/tmp/repo"

[verifier]
backend = "pi"
model_families = ["astra", "fable"]
fallback = ["claude"]

[verifier.env]
AWS_PROFILE = "viewer"
KUBECONFIG = "~/.kube/verifier.config"

[verifier.fallback_config.claude]
mode = "live-readonly"
minutes = 20
allow_commands = ["kubectl config get-contexts", "kubectl --context arn:aws:eks:us-east-2:123456789012:cluster/example get"]
deny_paths = ["~/.kube/verifier.config"]

[verifier.fallback_config.claude.env]
EXTRA = "1"
`)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	fb := cfg.Verifier.chain()[1]
	if !fb.isLiveReadOnly() || fb.Minutes != 20 || len(fb.AllowCommands) != 2 ||
		!reflect.DeepEqual(fb.Env, map[string]string{"AWS_PROFILE": "viewer", "KUBECONFIG": "~/.kube/verifier.config", "EXTRA": "1"}) ||
		!slices.Equal(fb.DenyPaths, []string{filepath.Join(home, ".kube/verifier.config")}) {
		t.Fatalf("fallback link: %+v", fb)
	}

	for name, tc := range map[string]struct{ body, want string }{
		"command in a fallback table": {
			"repo = \"/tmp/repo\"\n[verifier]\nbackend = \"pi\"\nfallback = [\"claude\"]\n[verifier.fallback_config.claude]\ncommand = [\"sh\"]\n",
			`unknown key "command"`,
		},
		"nested fallback": {
			"repo = \"/tmp/repo\"\n[verifier]\nbackend = \"pi\"\nfallback = [\"claude\"]\n[verifier.fallback_config.claude]\nfallback = [\"agy\"]\n",
			`unknown key "fallback"`,
		},
		"reserved env key": {
			"repo = \"/tmp/repo\"\n[verifier]\nbackend = \"pi\"\n[verifier.env]\nBD_READONLY = \"0\"\n",
			"reserved for the verifier",
		},
	} {
		t.Run(name, func(t *testing.T) {
			writeCfg(t, tc.body)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig = %v, want %q", err, tc.want)
			}
		})
	}
}
