package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var updateGuides = flag.Bool("update-guides", false, "rewrite testdata/guides/*.golden from the current guides")

// layer2FenceConfig writes a config whose operator is alice and returns the
// state/config dir.
func layer2FenceConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("repo = \"/tmp/r\"\noperator = \"alice\"\ncoordinator_mode = \"delegated\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// With QUARTERMASTER_LAYER=exec, every command line that would act with the
// operator's authority is refused before it does anything: the five that
// take a --by step (dispatch, resume, answer, close, stale --release) in
// every flag form and operator alias, and those that act as the operator
// without one.
func TestLayer2FenceRefusesOperatorAuthority(t *testing.T) {
	layer2FenceConfig(t)
	cases := [][]string{
		{"dispatch", "b-1", "--by", "alice"},
		{"dispatch", "b-1", "--by=alice"},
		{"dispatch", "-by", "human", "b-1"},
		{"resume", "b-1", "--by", "operator"},
		{"answer", "b-1", "1", "--expect", "abcd1234", "--by", "human"},
		{"answer", "b-1", "2", "--question", "--expect", "abcd1234", "--by", "TJ"},
		{"answer", "quartermaster-exec", "1", "--expect", "abcd1234", "--by", "alice"},
		{"close", "b-1", "--reason", "shipped", "--by", "alice"},
		{"stale", "--release", "--by", "alice"},
		{"plan", "approve", "0123abcd", "--by", "alice"},
		{"job", "submit", "--by", "alice", "--", "CLOSE", "b-1"},
		{"job", "cancel", "j-1"},
		{"focus", "b-1"},
		{"board"},
		{"autonomy", "level", "9", "b-1", "--for", "1h"},
		{"autonomy", "level", "--for", "4h", "8"},
		{"autonomy", "level", "-", "b-1"},
		{"autonomy", "on"},
		{"autonomy", "grant", "b-1"},
		{"autonomy", "revoke", "b-1"},
		// A value flag's value is not taken for the level, and a flag ahead
		// of the subcommand does not hide it: the command reads both so.
		{"autonomy", "level", "--by", "coordinator", "5", "b-1"},
		{"autonomy", "--probe", "level", "5", "b-1"},
		{"autonomy", "--for", "1h", "level", "8"},
		{"autonomy", "--json", "grant", "b-1"},
		{"autonomy", "--by=coordinator", "on"},
		{"autonomy", "--class", "3", "revoke", "b-1"},
		// One the command's flag set refuses fails closed.
		{"autonomy", "level", "--no-such-flag", "5", "b-1"},
	}
	for _, layer := range []string{layerEnv, layerEnvLegacy} {
		t.Run(layer, func(t *testing.T) {
			t.Setenv(layerEnv, "")
			t.Setenv(layerEnvLegacy, "")
			t.Setenv(layer, layerExec)
			for _, args := range cases {
				err := run(args)
				if !errors.Is(err, errLayer2Operator) {
					t.Errorf("run(%q) = %v, want the operator fence", args, err)
					continue
				}
				if !strings.Contains(err.Error(), "as yourself (--by coordinator") {
					t.Errorf("run(%q) refusal does not say what to do instead: %v", args, err)
				}
			}
		})
	}
}

// The fence stops only the operator's authority, only for Layer 2: Layer 2
// still runs every step as itself, and the desk session and a direct-mode
// coordinator still pass --by <operator>.
func TestLayer2FenceAllows(t *testing.T) {
	cfg := Config{Operator: "alice"}
	env := func(kv map[string]string) func(string) string {
		return func(k string) string { return kv[k] }
	}
	exec := env(map[string]string{layerEnv: layerExec})
	for _, args := range [][]string{
		{"dispatch", "b-1"},
		{"dispatch", "b-1", "--by", "coordinator"},
		{"answer", "b-1", "1", "--expect", "abcd1234", "--class", "3"},
		{"close", "b-1", "--reason", "shipped", "--by", "worker"},
		{"stale", "--release"},
		{"job", "cancel", "j-1", "--by", "coordinator"},
		{"coordinator", "reply", "dlg-0123456789ab", "--status", "done", "--summary", "by alice's request"},
		{"tell", "b-1", "--by alice is not a flag here"},
		{"context"},
		{"autonomy", "level"},
		{"autonomy", "status"},
		{"autonomy", "off"},
		{"autonomy", "check", "b-1", "--class", "3"},
		{"autonomy", "check", "b-1", "--action", "merge", "--probe"},
		// Value flags are read as the command reads them: their values are
		// not a level to set.
		{"autonomy", "level", "--by", "coordinator"},
		{"autonomy", "level", "-by", "coordinator"},
		{"autonomy", "level", "--by=coordinator"},
		{"autonomy", "level", "--for", "4h"},
		{"autonomy", "level", "--since", "24h", "--json"},
		{"autonomy", "status", "--json"},
		{"autonomy", "--by", "coordinator", "level"},
		{"autonomy", "--probe", "check", "b-1", "--class", "3"},
		{"autonomy", "check", "b-1", "--action", "apply", "--target", "dev"},
		{"autonomy", "check", "b-1", "--action", "spend", "--amount", "40"},
		{"autonomy", "--json", "off"},
		{"autonomy", "level", "-h"},
	} {
		if err := layer2OperatorFence(cfg, exec, args); err != nil {
			t.Errorf("Layer 2 %q refused: %v", args, err)
		}
	}
	operatorArgs := []string{"dispatch", "b-1", "--by", "alice"}
	for name, getenv := range map[string]func(string) string{
		"direct coordinator": env(nil),
		"desk session":       env(map[string]string{layerEnv: layerDesk}),
		"other layer value":  env(map[string]string{layerEnv: "execs"}),
	} {
		if err := layer2OperatorFence(cfg, getenv, operatorArgs); err != nil {
			t.Errorf("%s: --by alice refused: %v", name, err)
		}
		if err := layer2OperatorFence(cfg, getenv, []string{"focus", "b-1"}); err != nil {
			t.Errorf("%s: focus refused: %v", name, err)
		}
	}
}

func TestByFlagValue(t *testing.T) {
	for _, c := range []struct {
		args  []string
		by    string
		given bool
	}{
		{nil, "", false},
		{[]string{"b-1", "--reason", "x"}, "", false},
		{[]string{"b-1", "--by", "alice"}, "alice", true},
		{[]string{"--by=alice", "b-1"}, "alice", true},
		{[]string{"-by", "human"}, "human", true},
		{[]string{"-by=coordinator", "--by", "alice"}, "alice", true}, // the last wins, as in flag
		{[]string{"--", "VERB", "--by", "alice"}, "alice", true},      // read past --
		{[]string{"--by"}, "", true},
		{[]string{"--byte", "x", "--by-who", "alice"}, "", false},
	} {
		by, given := byFlagValue(c.args)
		if by != c.by || given != c.given {
			t.Errorf("byFlagValue(%q) = %q %v, want %q %v", c.args, by, given, c.by, c.given)
		}
	}
}

// A worker Layer 2 dispatches, and the ticker it starts, serve no layer: the
// role must not leak into them, or they would be fenced and read the wrong
// context view.
func TestLayerEnvDoesNotLeakIntoWorkersOrTheTicker(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv(layerEnv, layerExec)
	t.Setenv(layerEnvLegacy, layerExec)
	for _, kv := range rpcWorkerEnv(Config{}, "b-1") {
		if k, _, _ := strings.Cut(kv, "="); k == layerEnv || k == layerEnvLegacy {
			t.Errorf("rpc worker env carries %s", kv)
		}
	}
	for _, kv := range rpcSupervisorEnv() {
		if k, _, _ := strings.Cut(kv, "="); k == layerEnv || k == layerEnvLegacy {
			t.Errorf("rpc supervisor env carries %s", kv)
		}
	}
	got := withoutLayerEnv([]string{"A=1", layerEnv + "=exec", layerEnvLegacy + "=exec", "B=2"})
	if !slices.Equal(got, []string{"A=1", "B=2"}) {
		t.Errorf("withoutLayerEnv = %q", got)
	}
}

// The desk session is often what starts quartermaster-exec, so neither the
// supervisor nor Layer 2's pi may inherit its layer: the supervisor serves
// no layer itself, and pi's only layer is the exec one pinned for it, or it
// would read the desk context view and the MCP profiles would refuse the
// conflict between the two spellings.
func TestDeskLayerDoesNotReachCoordinatorExec(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv(layerEnv, layerDesk)
	t.Setenv(layerEnvLegacy, layerDesk)
	for _, kv := range coordinatorExecSupervisorEnv() {
		if k, _, _ := strings.Cut(kv, "="); k == layerEnv || k == layerEnvLegacy {
			t.Errorf("exec supervisor env carries %s", kv)
		}
	}
	var layers []string
	for _, kv := range coordinatorExecEnv(Config{}) {
		if k, _, _ := strings.Cut(kv, "="); k == layerEnv || k == layerEnvLegacy {
			layers = append(layers, kv)
		}
	}
	if want := []string{layerEnvLegacy + "=" + layerExec}; !slices.Equal(layers, want) {
		t.Errorf("Layer 2 env layers = %q, want %q", layers, want)
	}
}

// Each herdr CLI process gets our environment less the layer variables,
// pinned to the socket when there is one.
func TestHerdrClientEnv(t *testing.T) {
	in := []string{"A=1", layerEnv + "=exec", "HERDR_SOCKET_PATH=/old.sock", layerEnvLegacy + "=exec", "HERDR_SESSION=s"}
	if got, want := herdrClientEnv(in, ""), []string{"A=1", "HERDR_SOCKET_PATH=/old.sock", "HERDR_SESSION=s"}; !slices.Equal(got, want) {
		t.Errorf("herdrClientEnv(no socket) = %q, want %q", got, want)
	}
	if got, want := herdrClientEnv(in, "/new.sock"), []string{"A=1", "HERDR_SOCKET_PATH=/new.sock"}; !slices.Equal(got, want) {
		t.Errorf("herdrClientEnv(socket) = %q, want %q", got, want)
	}
}

// A herdr-pane worker dispatched by Layer 2 (QUARTERMASTER_LAYER=exec, and
// quartermaster-exec's legacy variable) never sees the layer: a pane's
// environment is the herdr server's plus the line typed into it, and
// neither the line nor any herdr process quartermaster runs carries it, so
// herdr has nothing to pass on. (The socket path sends only a call's
// parameters.)
func TestHerdrPaneWorkerDispatchCarriesNoLayer(t *testing.T) {
	dir := fakeTools(t)
	real := filepath.Join(dir, "herdr-real")
	if err := os.Rename(filepath.Join(dir, "herdr"), real); err != nil {
		t.Fatal(err)
	}
	// One record per herdr process: its subcommand and the layer variables
	// it was given.
	wrapper := "#!/bin/sh\nprintf '%s %s|%s|%s\\n' \"$1\" \"$2\" \"${" + layerEnv + "-unset}\" \"${" + layerEnvLegacy + "-unset}\" >> \"$LOG/herdr-env.log\"\nexec " + shellQuote(real) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_TASK", `[{"id":"b-1","title":"Do it","status":"open","labels":["next"]}]`)
	t.Setenv(layerEnv, layerExec)
	t.Setenv(layerEnvLegacy, layerExec)
	if _, err := dispatch(hostsConfig(), newHerdr(), "b-1", DispatchOpts{}); err != nil {
		t.Fatal(err)
	}
	calls := logLines(t, dir, "herdr")
	for _, want := range []string{"worktree create", "pane run w9:p1 export ", "agent start b-1 "} {
		if !hasLine(calls, want) {
			t.Fatalf("no %q among the herdr calls %q", want, calls)
		}
	}
	for _, c := range calls {
		if strings.Contains(c, layerEnv) || strings.Contains(c, layerEnvLegacy) {
			t.Errorf("herdr call names the layer: %q", c)
		}
	}
	records := logLines(t, dir, "herdr-env")
	for _, want := range []string{"worktree create|", "pane run|", "agent start|"} {
		if !hasLine(records, want) {
			t.Fatalf("no %q among the herdr env records %q", want, records)
		}
	}
	for _, r := range records {
		if !strings.HasSuffix(r, "|unset|unset") {
			t.Errorf("herdr ran with the layer set (subcommand|%s|%s): %q", layerEnv, layerEnvLegacy, r)
		}
	}
}

// checkGuideGolden compares got with testdata/guides/<name>.golden, or
// rewrites it under -update-guides.
func checkGuideGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "guides", name+".golden")
	if *updateGuides {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs from %s; review the change, then rerun with -update-guides", name, path)
	}
}

// guideGoldenConfig is the configuration the guide goldens are rendered
// with: a configured operator, so the --by lines name it.
func guideGoldenConfig(t *testing.T) Config {
	t.Setenv("QUARTERMASTER_STATE_DIR", "/state")
	return Config{Repo: "/r", BranchPrefix: "alice/", Operator: "alice", CoordinatorName: "quartermaster", CoordinatorAgent: "pi"}
}

// Direct mode's coordinator guide is exactly what it was before delegated
// mode: the golden was rendered from the guide as it stood then.
func TestCoordinatorGuideDirectGolden(t *testing.T) {
	checkGuideGolden(t, "coordinator-direct", coordinatorGuide(guideGoldenConfig(t)))
}

// Layer 2's guide in delegated mode states its four rules and nowhere
// licenses the operator's authority or talking to the operator.
func TestCoordinatorGuideLayer2Golden(t *testing.T) {
	cfg := guideGoldenConfig(t)
	cfg.CoordinatorMode = coordinatorModeDelegated
	g := coordinatorGuide(cfg)
	checkGuideGolden(t, "coordinator-delegated", g)
	for _, rule := range []string{
		"1. No human is here.",
		"never pass\n   `--by alice` (quartermaster refuses it under QUARTERMASTER_LAYER=exec)",
		"2. Never relay or ask.",
		"3. Leave human-gated items to the desk session.",
		"never `quartermaster inbox done` its item",
		coordinatorExecAnswerTag,
		"4. Finish every delegation with `quartermaster coordinator reply`.",
	} {
		if !strings.Contains(g, rule) {
			t.Errorf("Layer 2 guide lacks %q", rule)
		}
	}
	for _, license := range []string{
		"needs no check: pass `--by",
		"answer with `--by alice`",
		"Answer the operator.",
		"Relay it to the operator",
		"relay those links verbatim",
		"Relay the command verbatim",
		"Change a level only when the operator says so",
		"tell the operator",
		"offer the operator",
		"When the operator talks to you through the app agent",
		"or `<task>...` for bulk",
	} {
		if strings.Contains(g, license) {
			t.Errorf("Layer 2 guide still says %q", license)
		}
	}
}
