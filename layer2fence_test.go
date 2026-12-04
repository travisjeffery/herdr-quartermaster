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
	got := withoutLayerEnv([]string{"A=1", layerEnv + "=exec", layerEnvLegacy + "=exec", "B=2"})
	if !slices.Equal(got, []string{"A=1", "B=2"}) {
		t.Errorf("withoutLayerEnv = %q", got)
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
		"or `<bead>...` for bulk",
	} {
		if strings.Contains(g, license) {
			t.Errorf("Layer 2 guide still says %q", license)
		}
	}
}
