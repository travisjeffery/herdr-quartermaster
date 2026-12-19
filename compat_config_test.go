package main

import (
	"bytes"
	"os"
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

// bd's own variables aren't read any more. An environment isn't a file on
// disk, so there's nothing to be compatible with: a stale BEADS_DIR in an
// agent's settings is ignored rather than argued with.
func TestConfigEnvIgnoresBDsNames(t *testing.T) {
	getenv := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	if got := tasksDirEnv(getenv(map[string]string{"BEADS_DIR": "/old"})); got != "" {
		t.Errorf("tasksDirEnv read BEADS_DIR: %q", got)
	}
	if got := tasksDirEnv(getenv(map[string]string{"QUARTERMASTER_TASKS_DIR": "/new ", "BEADS_DIR": "/old"})); got != "/new " {
		t.Errorf("tasksDirEnv = %q; a path keeps its trailing space", got)
	}
	if got := actorEnvValue(getenv(map[string]string{"BEADS_ACTOR": "claude"})); got != "" {
		t.Errorf("actorEnvValue read BEADS_ACTOR: %q", got)
	}
	if got := actorEnvValue(getenv(map[string]string{"QUARTERMASTER_ACTOR": " pi "})); got != "pi" {
		t.Errorf("actorEnvValue = %q", got)
	}
}

func TestLoadConfigEnvironment(t *testing.T) {
	t.Run("a stale bd variable doesn't stop a command", func(t *testing.T) {
		compatConfigDir(t, "repo = \"/tmp/repo\"\n")
		t.Setenv(compatEnvTasksDir, "/old")
		t.Setenv(compatEnvTasksActor, "claude")
		t.Setenv(envActor, "pi")
		if _, err := loadConfig(); err != nil {
			t.Errorf("loadConfig refused a stale bd environment: %v", err)
		}
	})
	t.Run("the environment's directory stands", func(t *testing.T) {
		compatConfigDir(t, "repo = \"/tmp/repo\"\ntasks_dir = \"/tmp/from-config\"\n")
		t.Setenv(envTasksDir, "/tmp/from-env")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.TasksDir != "/tmp/from-config" {
			t.Errorf("the environment overrode the config: %q", cfg.TasksDir)
		}
		if os.Getenv(envTasksDir) != "/tmp/from-env" {
			t.Errorf("env after load = %q", os.Getenv(envTasksDir))
		}
		if _, err := loadConfig(); err != nil {
			t.Errorf("the second load failed: %v", err)
		}
	})
	t.Run("an old TOML key still names the directory", func(t *testing.T) {
		compatConfigDir(t, "repo = \"/tmp/repo\"\nbeads_dir = \"/tmp/old\"\n")
		if _, err := loadConfig(); err != nil {
			t.Fatal(err)
		}
		if os.Getenv(envTasksDir) != "/tmp/old" || os.Getenv(compatEnvTasksDir) != "" {
			t.Errorf("env after load = %q / %q", os.Getenv(envTasksDir), os.Getenv(compatEnvTasksDir))
		}
	})
	t.Run("Postgres leaves it unset", func(t *testing.T) {
		compatConfigDir(t, "repo = \"/tmp/repo\"\ntasks_dir = \"/tmp/tasks\"\n[store]\nbackend = \"postgres\"\n")
		if _, err := loadConfig(); err != nil {
			t.Fatal(err)
		}
		if os.Getenv(envTasksDir) != "" {
			t.Errorf("env after load = %q", os.Getenv(envTasksDir))
		}
	})
}

// Nothing reads bd's names, but the sites that scrub or omit a setting still
// take them. A stale BEADS_ACTOR=worker in a verifier's environment would be
// a lie about who that process is, even if no code here believes it.
func TestConfigEnvScrubsTakeBothSpellings(t *testing.T) {
	t.Run("tasks command", func(t *testing.T) {
		stale := []string{"PATH=/bin", "QUARTERMASTER_TASKS_DIR=/stale", "BEADS_DIR=/stale",
			"QUARTERMASTER_ACTOR=worker", "BEADS_ACTOR=worker"}
		got := tasksEnv(stale, "/pinned", "pi")
		want := []string{"PATH=/bin", "QUARTERMASTER_TASKS_DIR=/pinned", "QUARTERMASTER_ACTOR=pi"}
		if !slices.Equal(got, want) {
			t.Errorf("tasksEnv =\n%v\nwant\n%v", got, want)
		}
		got = tasksEnv([]string{"QUARTERMASTER_TASKS_DIR=/inherited", "BEADS_ACTOR=worker"}, "", "")
		if !slices.Contains(got, "QUARTERMASTER_TASKS_DIR=/inherited") || slices.Contains(got, "BEADS_ACTOR=worker") {
			t.Errorf("unpinned tasksEnv = %v", got)
		}
	})
	t.Run("verifier", func(t *testing.T) {
		got := verifierEnv([]string{"PATH=/bin", "QUARTERMASTER_ACTOR=worker", "BEADS_ACTOR=worker",
			"QUARTERMASTER_TASKS_DIR=/tasks"}, nil)
		for _, want := range []string{"QUARTERMASTER_ACTOR=verifier", "QUARTERMASTER_TASKS_DIR=/tasks"} {
			if !slices.Contains(got, want) {
				t.Errorf("verifierEnv lacks %s: %v", want, got)
			}
		}
		for _, kv := range got {
			if strings.Contains(kv, "worker") || strings.HasPrefix(kv, "BEADS_") || strings.HasPrefix(kv, "BD_") {
				t.Errorf("the closer's identity or bd's name survived: %v", got)
			}
		}
		// An override under bd's name is dropped, not honoured.
		got = verifierEnv([]string{"QUARTERMASTER_TASKS_DIR=/inherited"},
			map[string]string{"BEADS_DIR": "/configured"})
		if !slices.Contains(got, "QUARTERMASTER_TASKS_DIR=/inherited") {
			t.Errorf("verifier override = %v", got)
		}
		if err := validateVerifierEnv("[verifier] env", map[string]string{"QUARTERMASTER_ACTOR": "worker"}); err == nil {
			t.Error("[verifier] env may set the actor")
		}
		if err := validateVerifierEnv("[verifier] env", map[string]string{"BEADS_ACTOR": "worker"}); err == nil {
			t.Error("[verifier] env may set the actor under bd's name")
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

func TestAgentEnvOneSpelling(t *testing.T) {
	cfg := hostsConfig()
	cfg.TasksDir = "/home/u/.beads"
	if got := cfg.agentEnv("claude"); !strings.Contains(got, "QUARTERMASTER_ACTOR='claude'") ||
		!strings.Contains(got, "QUARTERMASTER_TASKS_DIR='/home/u/.beads'") || strings.Contains(got, "BEADS_") {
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

func TestProcessEnvsOneSpelling(t *testing.T) {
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
			for _, want := range []string{"QUARTERMASTER_TASKS_DIR=/fixture/beads", "QUARTERMASTER_ACTOR=pi"} {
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

			// No directory configured: the inherited one carries over, and
			// bd's name for it doesn't.
			got = build(Config{})
			if slices.Contains(got, "BEADS_DIR=/stale") || !slices.Contains(got, "QUARTERMASTER_TASKS_DIR=/stale") {
				t.Errorf("an inherited directory didn't carry over: %v", got)
			}
		})
	}
}

func TestServiceFilesCarryQuartermastersSpellingAlone(t *testing.T) {
	drop := unitDropIn("digest install", "/home/me/.beads", []string{"/usr/bin"})
	// A unit carries quartermaster's name alone.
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

// A forbidden MCP launcher is caught by the actor it names. bd's variable
// isn't an identity any more, so a stale one neither forbids nor admits.
func TestMCPActor(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		fail bool
	}{
		{"a verifier", map[string]string{envActor: "verifier"}, true},
		{"a stale bd actor beside an innocent one", map[string]string{envActor: "pi", compatEnvTasksActor: "verifier"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.env[envTask] = "work-0142"
			_, err := resolveMCPProfile(Config{}, roleImplementer, func(k string) string { return c.env[k] })
			if (err != nil) != c.fail {
				t.Errorf("resolveMCPProfile = %v, want fail=%v", err, c.fail)
			}
		})
	}
}

func TestActorReaders(t *testing.T) {
	e := taskEnv{Getenv: func(k string) string {
		return map[string]string{compatEnvTasksActor: "claude"}[k]
	}, User: func() (string, error) { return "os-user", nil }}
	if got := e.actor(""); got != "os-user" {
		t.Errorf("bd's actor was believed: %q", got)
	}
	e.Getenv = func(k string) string {
		return map[string]string{envActor: "pi", compatEnvTasksActor: "claude"}[k]
	}
	if got := e.actor(""); got != "pi" {
		t.Errorf("actor = %q", got)
	}
	if got := e.actor("human"); got != "human" {
		t.Errorf("an explicit actor lost: %q", got)
	}
	t.Setenv(envActor, "")
	t.Setenv(compatEnvTasksActor, "claude")
	if got := (Tasks{}).effectiveActor(); got != toolName {
		t.Errorf("effectiveActor with bd's name = %q", got)
	}
	t.Setenv(envActor, "pi")
	if got := (Tasks{}).effectiveActor(); got != "pi" {
		t.Errorf("effectiveActor = %q", got)
	}
}
