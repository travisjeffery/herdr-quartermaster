package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// Issue 447, the config piece B1 left open. Both spellings are accepted, the
// new one wins, a disagreement is an error where one can be reported, and
// anything written for bd or an older build carries both.

func compatConfigDir(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
	t.Setenv("QUARTERMASTER_STORE", "")
	for _, k := range []string{envTasksDir, compatEnvTasksDir, envActor, compatEnvTasksActor} {
		t.Setenv(k, "")
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestTasksDirTOMLBothSpellings(t *testing.T) {
	for _, c := range []struct {
		name string
		body string
		want string
		err  string
	}{
		{"old key only", "beads_dir = \"/tmp/old-tasks\"\n", "/tmp/old-tasks", ""},
		{"new key only", "tasks_dir = \"/tmp/new-tasks\"\n", "/tmp/new-tasks", ""},
		{"both equal", "tasks_dir = \"/tmp/same\"\nbeads_dir = \"/tmp/same\"\n", "/tmp/same", ""},
		{"neither", "", "/tmp/repo/.beads", ""},
		{"both different", "tasks_dir = \"/tmp/new\"\nbeads_dir = \"/tmp/old\"\n", "", "they name the same directory"},
		// An empty new key is a value someone wrote, not an absence.
		{"new empty beside an old path", "tasks_dir = \"\"\nbeads_dir = \"/tmp/old\"\n", "", "they name the same directory"},
	} {
		t.Run(c.name, func(t *testing.T) {
			compatConfigDir(t, "repo = \"/tmp/repo\"\n"+c.body)
			cfg, err := loadConfig()
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) ||
					!strings.Contains(err.Error(), "tasks_dir") || !strings.Contains(err.Error(), "beads_dir") {
					t.Fatalf("loadConfig = %v, want an error naming both keys", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.TasksDir != c.want {
				t.Errorf("TasksDir = %q, want %q", cfg.TasksDir, c.want)
			}
			if cfg.LegacyTasksDir != nil {
				t.Errorf("the old spelling survived the load: %q", *cfg.LegacyTasksDir)
			}
		})
	}
}

// The operator-preferences reload and the router's write check decode the
// config themselves, so a disagreement has to fail there too, not only in
// loadConfig.
func TestConfigNameConflictFailsEveryDecode(t *testing.T) {
	body := []byte("repo = \"/tmp/repo\"\ntasks_dir = \"/tmp/new\"\nbeads_dir = \"/tmp/old\"\n")
	if _, err := decodeAndValidateOperatorConfig(body, "config.toml"); err == nil ||
		!strings.Contains(err.Error(), "they name the same directory") {
		t.Errorf("operator prefs decode = %v, want the conflict", err)
	}
	old := []byte("repo = \"/tmp/repo\"\nbeads_dir = \"/tmp/old\"\n")
	cfg, err := decodeAndValidateOperatorConfig(old, "config.toml")
	if err != nil || cfg.TasksDir != "/tmp/old" {
		t.Errorf("operator prefs with the old key = %q, %v", cfg.TasksDir, err)
	}
}

// allowed_tasks lives in a retired table. It decodes under both spellings and
// takes part in the conflict check, and the table stays retired either way.
func TestAllowedTasksBothSpellingsStayRetired(t *testing.T) {
	policy := func(keys string) string {
		return "repo = \"/tmp/repo\"\n[[tap.v1_remote_run_policies]]\ndevice = \"phone\"\n" + keys
	}
	for _, c := range []struct {
		name string
		keys string
		want []string
	}{
		{"old key only", "allowed_beads = [\"a\", \"b\"]\n", []string{"a", "b"}},
		{"new key only", "allowed_tasks = [\"a\"]\n", []string{"a"}},
		{"both equal", "allowed_tasks = [\"a\"]\nallowed_beads = [\"a\"]\n", []string{"a"}},
		{"new empty list", "allowed_tasks = []\n", []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var cfg Config
			md, err := toml.Decode(policy(c.keys), &cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.reconcileConfigNames(&md); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			got := cfg.Tap.V1RemoteRunPolicies[0]
			if !slices.Equal(got.AllowedTasks, c.want) || got.AllowedTasks == nil {
				t.Errorf("AllowedTasks = %#v, want %#v", got.AllowedTasks, c.want)
			}
			if got.LegacyAllowedTasks != nil {
				t.Errorf("the old spelling survived: %v", got.LegacyAllowedTasks)
			}
			// And through the real loader it's still the retirement error, not
			// a policy that came back to life.
			compatConfigDir(t, policy(c.keys))
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "has been retired") {
				t.Errorf("loadConfig = %v, want the retirement error", err)
			}
		})
	}
	t.Run("both different", func(t *testing.T) {
		compatConfigDir(t, policy("allowed_tasks = [\"a\"]\nallowed_beads = [\"b\"]\n"))
		_, err := loadConfig()
		if err == nil || !strings.Contains(err.Error(), "they name the same tasks") ||
			!strings.Contains(err.Error(), "allowed_tasks") || !strings.Contains(err.Error(), "allowed_beads") {
			t.Fatalf("loadConfig = %v, want an error naming both keys", err)
		}
	})
	t.Run("the live tap loader refuses it too", func(t *testing.T) {
		dir := compatConfigDir(t, policy("allowed_tasks = [\"a\"]\nallowed_beads = [\"b\"]\n"))
		if _, err := liveTapConfigLoader(filepath.Join(dir, "config.toml"))(); err == nil ||
			!strings.Contains(err.Error(), "they name the same tasks") {
			t.Errorf("live tap loader = %v, want the conflict", err)
		}
	})
}

// A config written with the new keys round-trips, and what quartermaster
// encodes names only the current keys, because the old fields are cleared at
// load.
func TestNewConfigKeysRoundTrip(t *testing.T) {
	compatConfigDir(t, "repo = \"/tmp/repo\"\ntasks_dir = \"/tmp/tasks\"\n")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Tap.V1RemoteRunPolicies = []TapRemoteRunPolicy{{Device: "phone", AllowedTasks: []string{"a", "b"}}}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"tasks_dir", "allowed_tasks"} {
		if !strings.Contains(out, want) {
			t.Errorf("encoded config lacks %s", want)
		}
	}
	for _, gone := range []string{"beads_dir", "allowed_beads"} {
		if strings.Contains(out, gone) {
			t.Errorf("encoded config still names %s", gone)
		}
	}
	var back Config
	md, err := toml.Decode(out, &back)
	if err != nil {
		t.Fatal(err)
	}
	if err := back.reconcileConfigNames(&md); err != nil {
		t.Fatalf("reconcile the round trip: %v", err)
	}
	if back.TasksDir != "/tmp/tasks" || !slices.Equal(back.Tap.V1RemoteRunPolicies[0].AllowedTasks, []string{"a", "b"}) {
		t.Errorf("round trip = %q, %v", back.TasksDir, back.Tap.V1RemoteRunPolicies[0].AllowedTasks)
	}
}

func TestConfigEnvPair(t *testing.T) {
	getenv := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
		err  bool
	}{
		{"neither", nil, "", false},
		{"old only", map[string]string{"BEADS_DIR": "/old"}, "/old", false},
		{"new only", map[string]string{"QUARTERMASTER_TASKS_DIR": "/new"}, "/new", false},
		{"both equal", map[string]string{"QUARTERMASTER_TASKS_DIR": "/x", "BEADS_DIR": "/x"}, "/x", false},
		{"both different", map[string]string{"QUARTERMASTER_TASKS_DIR": "/new", "BEADS_DIR": "/old"}, "/new", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := tasksDirEnv(getenv(c.env))
			if got != c.want || (err != nil) != c.err {
				t.Errorf("tasksDirEnv = %q, %v; want %q, err=%v", got, err, c.want, c.err)
			}
			if err != nil && (!strings.Contains(err.Error(), "QUARTERMASTER_TASKS_DIR") || !strings.Contains(err.Error(), "BEADS_DIR")) {
				t.Errorf("the error doesn't name both variables: %v", err)
			}
		})
	}
	// The actor's readers have always trimmed it, so whitespace isn't a
	// disagreement. A path keeps its trailing space.
	if got, err := actorEnv(getenv(map[string]string{"QUARTERMASTER_ACTOR": " pi ", "BEADS_ACTOR": "pi"})); got != "pi" || err != nil {
		t.Errorf("actorEnv = %q, %v", got, err)
	}
	if _, err := tasksDirEnv(getenv(map[string]string{"QUARTERMASTER_TASKS_DIR": "/x ", "BEADS_DIR": "/x"})); err == nil {
		t.Error("a directory differing by a trailing space was accepted")
	}
}

func TestLoadConfigEnvironment(t *testing.T) {
	t.Run("a disagreeing pair is refused before a command runs", func(t *testing.T) {
		for _, env := range []map[string]string{
			{envTasksDir: "/new", compatEnvTasksDir: "/old"},
			{envActor: "pi", compatEnvTasksActor: "claude"},
		} {
			compatConfigDir(t, "repo = \"/tmp/repo\"\n")
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "disagree") {
				t.Errorf("loadConfig with %v = %v", env, err)
			}
		}
	})
	t.Run("one spelling fills in the other, with its own value", func(t *testing.T) {
		for _, given := range []string{envTasksDir, compatEnvTasksDir} {
			compatConfigDir(t, "repo = \"/tmp/repo\"\ntasks_dir = \"/tmp/from-config\"\n")
			t.Setenv(given, "/tmp/from-env")
			cfg, err := loadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.TasksDir != "/tmp/from-config" {
				t.Errorf("the environment overrode the config: %q", cfg.TasksDir)
			}
			// The other spelling gets the environment's value, not the
			// config's, so the next load in this process doesn't find a
			// disagreement this one manufactured.
			if os.Getenv(envTasksDir) != "/tmp/from-env" || os.Getenv(compatEnvTasksDir) != "/tmp/from-env" {
				t.Errorf("env after load = %q / %q", os.Getenv(envTasksDir), os.Getenv(compatEnvTasksDir))
			}
			if _, err := loadConfig(); err != nil {
				t.Errorf("the second load failed: %v", err)
			}
		}
	})
	t.Run("neither spelling gets the config's directory", func(t *testing.T) {
		compatConfigDir(t, "repo = \"/tmp/repo\"\nbeads_dir = \"/tmp/old\"\n")
		if _, err := loadConfig(); err != nil {
			t.Fatal(err)
		}
		if os.Getenv(envTasksDir) != "/tmp/old" || os.Getenv(compatEnvTasksDir) != "/tmp/old" {
			t.Errorf("env after load = %q / %q", os.Getenv(envTasksDir), os.Getenv(compatEnvTasksDir))
		}
	})
	t.Run("Postgres leaves both unset", func(t *testing.T) {
		compatConfigDir(t, "repo = \"/tmp/repo\"\ntasks_dir = \"/tmp/tasks\"\n[store]\nbackend = \"postgres\"\n")
		if _, err := loadConfig(); err != nil {
			t.Fatal(err)
		}
		if os.Getenv(envTasksDir) != "" || os.Getenv(compatEnvTasksDir) != "" {
			t.Errorf("env after load = %q / %q", os.Getenv(envTasksDir), os.Getenv(compatEnvTasksDir))
		}
	})
}

// The sites that scrub or omit a setting have to take both spellings. One
// left behind outranks what's pinned, because the reader prefers the current
// name.
func TestConfigEnvScrubsTakeBothSpellings(t *testing.T) {
	t.Run("bd subprocess", func(t *testing.T) {
		stale := []string{"PATH=/bin", "QUARTERMASTER_TASKS_DIR=/stale", "BEADS_DIR=/stale",
			"BEADS_DB=/stale.db", "QUARTERMASTER_ACTOR=worker", "BEADS_ACTOR=worker", "BD_JSON_ENVELOPE=1"}
		got := tasksEnv(stale, "/pinned", "pi")
		want := []string{"PATH=/bin", "QUARTERMASTER_TASKS_DIR=/pinned", "BEADS_DIR=/pinned",
			"QUARTERMASTER_ACTOR=pi", "BEADS_ACTOR=pi"}
		if !slices.Equal(got, want) {
			t.Errorf("tasksEnv =\n%v\nwant\n%v", got, want)
		}
		// With nothing to pin, a directory that arrived under the current name
		// alone still reaches bd, which can't see that name.
		got = tasksEnv([]string{"QUARTERMASTER_TASKS_DIR=/only-new", "QUARTERMASTER_ACTOR=pi"}, "", "")
		if !slices.Contains(got, "BEADS_DIR=/only-new") || !slices.Contains(got, "BEADS_ACTOR=pi") {
			t.Errorf("unpinned tasksEnv = %v", got)
		}
	})
	t.Run("verifier", func(t *testing.T) {
		got := verifierEnv([]string{"PATH=/bin", "QUARTERMASTER_ACTOR=worker", "BEADS_ACTOR=worker",
			"QUARTERMASTER_TASKS_DIR=/tasks"}, nil)
		for _, want := range []string{"QUARTERMASTER_ACTOR=verifier", "BEADS_ACTOR=verifier",
			"QUARTERMASTER_TASKS_DIR=/tasks", "BEADS_DIR=/tasks", "BD_READONLY=1"} {
			if !slices.Contains(got, want) {
				t.Errorf("verifierEnv lacks %s: %v", want, got)
			}
		}
		for _, kv := range got {
			if strings.Contains(kv, "worker") {
				t.Errorf("the closer's identity survived: %v", got)
			}
		}
		// An override for one spelling replaces both inherited ones.
		got = verifierEnv([]string{"QUARTERMASTER_TASKS_DIR=/inherited", "BEADS_DIR=/inherited"},
			map[string]string{"BEADS_DIR": "/configured"})
		if !slices.Contains(got, "QUARTERMASTER_TASKS_DIR=/configured") || slices.Contains(got, "QUARTERMASTER_TASKS_DIR=/inherited") {
			t.Errorf("verifier override = %v", got)
		}
		if err := validateVerifierEnv("[verifier] env", map[string]string{"QUARTERMASTER_ACTOR": "worker"}); err == nil {
			t.Error("[verifier] env may set the actor under its current name")
		}
		if err := validateVerifierEnv("[verifier] env", map[string]string{envTasksDir: "/a", compatEnvTasksDir: "/b"}); err == nil {
			t.Error("[verifier] env may name two directories")
		}
	})
	t.Run("bd-proxy", func(t *testing.T) {
		base := func(k string) string {
			return map[string]string{envActor: "desktop-user", compatEnvTasksActor: "desktop-user",
				envTasksDir: "/tasks", compatEnvTasksDir: "/tasks", "BEADS_DB": "/x.db", "HOME": "/home/u"}[k]
		}
		getenv := bdProxyPostgresGetenv(base, "server")
		if getenv(envActor) != "server" || getenv(compatEnvTasksActor) != "server" {
			t.Errorf("proxy actor = %q / %q, want the requesting host under both", getenv(envActor), getenv(compatEnvTasksActor))
		}
		for _, k := range []string{envTasksDir, compatEnvTasksDir, "BEADS_DB"} {
			if getenv(k) != "" {
				t.Errorf("proxy getenv(%s) = %q", k, getenv(k))
			}
		}
		if getenv("HOME") != "/home/u" {
			t.Error("proxy getenv lost the rest of the environment")
		}
	})
	t.Run("headless worker", func(t *testing.T) {
		got := headlessEnv([]string{"PATH=/bin", "QUARTERMASTER_TASKS_DIR=/d", "BEADS_DIR=/d",
			"QUARTERMASTER_ACTOR=claude", "BEADS_ACTOR=claude", "QUARTERMASTER_STATE_DIR=/s"})
		for _, kv := range got {
			if k, _, _ := strings.Cut(kv, "="); isConfigEnvName(k) {
				t.Errorf("the dispatcher's %s reached the worker: %v", k, got)
			}
		}
	})
}

func TestAgentEnvBothSpellings(t *testing.T) {
	cfg := hostsConfig()
	cfg.TasksDir = "/home/u/.beads"
	if got := cfg.agentEnv("claude"); !strings.Contains(got, "QUARTERMASTER_ACTOR='claude' BEADS_ACTOR='claude'") ||
		!strings.Contains(got, "QUARTERMASTER_TASKS_DIR='/home/u/.beads' BEADS_DIR='/home/u/.beads'") {
		t.Errorf("local pane = %q", got)
	}
	if got := cfg.agentEnvOn("server", "claude"); strings.Contains(got, "TASKS_DIR=") || strings.Contains(got, "BEADS_DIR=") {
		t.Errorf("a remote pane got a tasks directory: %q", got)
	}
	cfg.Store.Backend = storeBackendPG
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if got := cfg.agentEnv("claude"); !strings.HasPrefix(got, "unset QUARTERMASTER_TASKS_DIR BEADS_DIR && ") {
		t.Errorf("a Postgres pane doesn't unset both spellings: %q", got)
	}
	for _, name := range []string{envTasksDir, compatEnvTasksDir, envActor, compatEnvTasksActor} {
		bad := hostsConfig()
		bad.Agents = map[string]AgentConfig{"pi": {Env: []string{name + "=/evil"}}}
		if err := bad.validateAgents(); err == nil {
			t.Errorf("[agents.pi] env may set %s", name)
		}
		if err := validateRPCAgentEnv([]string{name + "=/evil"}); err == nil {
			t.Errorf("the rpc guard allows %s", name)
		}
	}
}

func TestProcessEnvsBothSpellings(t *testing.T) {
	builders := map[string]func(Config) []string{
		"rpc worker":  func(c Config) []string { return rpcWorkerEnv(c, "b-1") },
		"coordinator": coordinatorExecEnv,
		"desk":        deskDaemonEnv,
	}
	for name, build := range builders {
		t.Run(name, func(t *testing.T) {
			t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
			t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir())
			t.Setenv("QUARTERMASTER_STORE", "")
			t.Setenv(envTasksDir, "/stale")
			t.Setenv(compatEnvTasksDir, "/stale")
			t.Setenv(envActor, "claude")
			t.Setenv(compatEnvTasksActor, "claude")

			cfg := Config{TasksDir: "/fixture/beads"}
			got := build(cfg)
			for _, want := range []string{"QUARTERMASTER_TASKS_DIR=/fixture/beads", "BEADS_DIR=/fixture/beads",
				"QUARTERMASTER_ACTOR=pi", "BEADS_ACTOR=pi"} {
				if !slices.Contains(got, want) {
					t.Errorf("lacks %s", want)
				}
			}
			for _, kv := range got {
				if strings.Contains(kv, "/stale") || strings.HasSuffix(kv, "=claude") {
					t.Errorf("inherited identity survived: %q", kv)
				}
			}

			cfg.Store.Backend = storeBackendPG
			for _, kv := range build(cfg) {
				if k, _, _ := strings.Cut(kv, "="); isTasksDirEnvName(k) {
					t.Errorf("Postgres kept %q", kv)
				}
			}

			// No directory configured: the inherited one carries over under
			// both spellings, whichever name it arrived under.
			t.Setenv(compatEnvTasksDir, "")
			got = build(Config{})
			if !slices.Contains(got, "BEADS_DIR=/stale") || !slices.Contains(got, "QUARTERMASTER_TASKS_DIR=/stale") {
				t.Errorf("an inherited directory didn't carry over: %v", got)
			}
		})
	}
}

func TestServiceFilesCarryQuartermastersSpellingAlone(t *testing.T) {
	drop := unitDropIn("digest install", "/home/me/.beads", []string{"/usr/bin"})
	// Only quartermaster reads a unit, and loadConfig covers any bd it
	// spawns, so B2 drops bd's name here while the panes keep it.
	if !strings.Contains(drop, "Environment=QUARTERMASTER_TASKS_DIR=/home/me/.beads\n") || strings.Contains(drop, "BEADS_DIR") {
		t.Errorf("drop-in should carry one spelling:\n%s", drop)
	}
	for _, tmpl := range []string{"desk-daemon", "digest", "executor", "tap", "ticker"} {
		raw, err := launchdTemplates.ReadFile("launchd/com.travisjeffery.quartermaster." + tmpl + ".plist.tmpl")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "<key>QUARTERMASTER_TASKS_DIR</key>") ||
			strings.Contains(string(raw), "<key>BEADS_DIR</key>") {
			t.Errorf("the %s plist should carry one spelling", tmpl)
		}
	}
}

// A forbidden MCP launcher has to be caught under either spelling, including
// the one that wouldn't have won.
func TestMCPActorBothSpellings(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"current name", map[string]string{envActor: "verifier"}, "forbidden"},
		{"old name beside an innocent current one", map[string]string{envActor: "pi", compatEnvTasksActor: "verifier"}, "forbidden"},
		{"a disagreement", map[string]string{envActor: "pi", compatEnvTasksActor: "claude"}, "disagree"},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.env[envTask] = "work-0142"
			_, err := resolveMCPProfile(Config{}, roleImplementer, func(k string) string { return c.env[k] })
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("resolveMCPProfile = %v, want %q", err, c.want)
			}
		})
	}
}

func TestActorReadersPreferTheCurrentName(t *testing.T) {
	e := taskEnv{Getenv: func(k string) string {
		return map[string]string{compatEnvTasksActor: "claude"}[k]
	}}
	if got := e.actor(""); got != "claude" {
		t.Errorf("an older build's actor = %q", got)
	}
	e.Getenv = func(k string) string {
		return map[string]string{envActor: "pi", compatEnvTasksActor: "claude"}[k]
	}
	if got := e.actor(""); got != "pi" {
		t.Errorf("actor = %q, want the current spelling", got)
	}
	if got := e.actor("human"); got != "human" {
		t.Errorf("an explicit actor lost: %q", got)
	}
	t.Setenv(envActor, "")
	t.Setenv(compatEnvTasksActor, "claude")
	if got := (Tasks{}).effectiveActor(); got != "claude" {
		t.Errorf("effectiveActor with the old name = %q", got)
	}
	t.Setenv(envActor, "pi")
	if got := (Tasks{}).effectiveActor(); got != "pi" {
		t.Errorf("effectiveActor = %q", got)
	}
}

// scripts/bd-shim runs on a worker host, where the pane may have been started
// by an older build. It takes the actor from either spelling and refuses two
// different ones, the same rule the binary applies.
func TestBDShimActorSpellings(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, []byte("not a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// ssh stands in for the desktop: it prints the command it would have sent.
	ssh := filepath.Join(dir, "ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\nwhile [ \"$1\" != \"--\" ]; do shift; done\nshift\nshift\necho \"$*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	shim, err := filepath.Abs("scripts/bd-shim")
	if err != nil {
		t.Fatal(err)
	}
	run := func(env ...string) (string, error) {
		cmd := exec.Command("bash", shim, "show", "t-1")
		cmd.Env = append([]string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"HOME=" + dir, "QM_BEADS_KEY=" + key, "QM_BEADS_TARGET=desktop.example"}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, c := range []struct {
		name string
		env  []string
		want string
		fail bool
	}{
		{"an older build's pane", []string{"BEADS_ACTOR=claude"}, "'--actor' 'claude' 'show' 't-1'", false},
		{"the current name alone", []string{"QUARTERMASTER_ACTOR=pi"}, "'--actor' 'pi' 'show' 't-1'", false},
		{"both, as quartermaster exports them", []string{"QUARTERMASTER_ACTOR=pi", "BEADS_ACTOR=pi"}, "'--actor' 'pi' 'show' 't-1'", false},
		{"neither", nil, "'show' 't-1'", false},
		{"two different actors", []string{"QUARTERMASTER_ACTOR=pi", "BEADS_ACTOR=claude"}, "disagree", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, err := run(c.env...)
			if (err != nil) != c.fail || !strings.Contains(out, c.want) {
				t.Errorf("bd-shim = %q, %v; want %q", strings.TrimSpace(out), err, c.want)
			}
		})
	}
}
