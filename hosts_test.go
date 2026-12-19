package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func serverHost() HostConfig {
	return HostConfig{
		Machine: "server", SSH: "server.local", Cores: 24, RAMGiB: 15,
		Labels: []string{"go-heavy"},
		Repos:  map[string]string{"herdr-quartermaster": "~/src/herdr-quartermaster"},
	}
}

func hostsConfig() Config {
	cfg := defaultConfig()
	cfg.BranchPrefix = "tj/"
	cfg.Repo = "/home/u/src/herdr-quartermaster"
	cfg.Repos = map[string]string{"infra": "/home/u/src/infra"}
	cfg.Hosts = map[string]HostConfig{"server": serverHost()}
	return cfg
}

func TestValidateHosts(t *testing.T) {
	off := false
	for _, c := range []struct {
		name string
		edit func(*Config)
		want string
	}{
		{"valid", func(*Config) {}, ""},
		{"disabled is valid", func(c *Config) { h := c.Hosts["server"]; h.Enabled = &off; c.Hosts["server"] = h }, ""},
		{"manual", func(c *Config) { c.Schedule = "manual" }, ""},
		{"auto not yet", func(c *Config) { c.Schedule = "auto" }, "not implemented"},
		{"bad schedule", func(c *Config) { c.Schedule = "random" }, "want"},
		{"no machine", func(c *Config) { h := c.Hosts["server"]; h.Machine = ""; c.Hosts["server"] = h }, "set machine"},
		{"bad runtime", func(c *Config) { h := c.Hosts["server"]; h.Runtime = "lxc"; c.Hosts["server"] = h }, "runtime"},
		{"relative repo", func(c *Config) {
			h := c.Hosts["server"]
			h.Repos = map[string]string{"x": "src/x"}
			c.Hosts["server"] = h
		}, "absolute or ~/"},
		{"bad name", func(c *Config) { c.Hosts["Server"] = serverHost() }, "host name"},
		{"local with machine", func(c *Config) { c.Hosts["local"] = HostConfig{Machine: "x"} }, "local takes no machine"},
		{"bd-proxy store access", func(c *Config) { h := c.Hosts["server"]; h.StoreAccess = "bd-proxy"; c.Hosts["server"] = h }, ""},
		{"tailnet-mtls store access", func(c *Config) { h := c.Hosts["server"]; h.StoreAccess = "tailnet-mtls"; c.Hosts["server"] = h }, ""},
		{"bad store access", func(c *Config) { h := c.Hosts["server"]; h.StoreAccess = "tcp"; c.Hosts["server"] = h }, "store_access"},
		{"local with store access", func(c *Config) { c.Hosts["local"] = HostConfig{StoreAccess: "tailnet-mtls"} }, "local takes no store_access"},
	} {
		cfg := hostsConfig()
		c.edit(&cfg)
		err := cfg.validateHosts()
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}

func TestSlots(t *testing.T) {
	cfg := hostsConfig()
	if got := cfg.slots("server"); got != 3 {
		t.Errorf("server: derived %d, want min(24/4, (15-3)/4) = 3", got)
	}
	cfg.Hosts["local"] = HostConfig{Cores: 32, RAMGiB: 30}
	if got := cfg.slots("local"); got != 5 {
		t.Errorf("local: derived %d, want min(32/4, (30-8)/4) = 5", got)
	}
	cfg.RAMPerWorkerGiB = 2
	if got := cfg.slots("server"); got != 6 {
		t.Errorf("server with 2 GiB a worker: %d, want min(6, 6) = 6", got)
	}
	h := cfg.Hosts["server"]
	h.Slots = 2
	cfg.Hosts["server"] = h
	if got := cfg.slots("server"); got != 2 {
		t.Errorf("configured slots: %d", got)
	}
	cfg.Hosts["tiny"] = HostConfig{Machine: "tiny", SSH: "tiny", Cores: 2, RAMGiB: 4}
	if got := cfg.slots("tiny"); got != 1 {
		t.Errorf("a host smaller than one worker still gets one slot: %d", got)
	}
}

func TestHostFor(t *testing.T) {
	off := false
	cfg := hostsConfig()
	cfg.Hosts["off"] = HostConfig{Machine: "off", SSH: "off", Enabled: &off, Repos: serverHost().Repos}
	cfg.RepoNeeds = map[string][]string{"infra": {"aws"}}
	task := func(labels ...string) Task { return Task{ID: "b-1", Labels: labels} }
	for _, c := range []struct {
		name     string
		b        Task
		explicit string
		force    bool
		want     string
		err      string
	}{
		{"default local", task(), "", false, "local", ""},
		{"local carries every label", task("needs:aws"), "", false, "local", ""},
		{"explicit", task(), "server", false, "server", ""},
		{"sticky", task("host:server"), "", false, "server", ""},
		{"explicit moves a sticky task", task("host:server"), "local", false, "local", ""},
		{"unknown", task(), "nope", false, "", `no host "nope"`},
		{"disabled", task(), "off", false, "", "off: disabled"},
		{"repo missing on host", task("repo:infra"), "server", false, "", "no repo infra"},
		{"needs label", task("needs:aws"), "server", false, "", "lacks label aws"},
		{"force skips labels", task("needs:aws"), "server", true, "server", ""},
		{"has label", task("needs:go-heavy"), "server", false, "server", ""},
	} {
		got, err := cfg.hostFor(c.b, c.explicit, c.force)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: got %q, %v; want error %q", c.name, got, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got %q, %v; want %q", c.name, got, err, c.want)
		}
	}
	// repo_needs apply to local too once local lists its labels.
	cfg.Hosts["local"] = HostConfig{Labels: []string{"go-heavy"}}
	if _, err := cfg.hostFor(task("repo:infra"), "", false); err == nil || !strings.Contains(err.Error(), "lacks label aws") {
		t.Errorf("repo_needs on a labelled local: %v", err)
	}
}

func TestHostStoreAccess(t *testing.T) {
	off := false
	cfg := hostsConfig()
	cfg.Hosts["edge"] = HostConfig{Machine: "edge", SSH: "edge", StoreAccess: storeAccessTailnetMTLS}
	cfg.Hosts["parked"] = HostConfig{Machine: "parked", SSH: "parked", StoreAccess: storeAccessTailnetMTLS, Enabled: &off}
	for name, want := range map[string]string{"local": "", "server": storeAccessBDProxy, "edge": storeAccessTailnetMTLS, "parked": storeAccessTailnetMTLS} {
		if got := cfg.storeAccess(name); got != want {
			t.Errorf("storeAccess(%s) = %q, want %q", name, got, want)
		}
	}
	if got := cfg.tailnetStoreHosts(); !slices.Equal(got, []string{"edge"}) {
		t.Errorf("tailnetStoreHosts = %q, want only the enabled edge", got)
	}
	if got := storeHostCN("edge"); got != "qm-host-edge" {
		t.Errorf("storeHostCN = %q", got)
	}
	list := hostList(cfg)
	for _, want := range []string{"store=socket\n", "server     machine=server", "store=bd-proxy\n", "store=tailnet-mtls\n"} {
		if !strings.Contains(list, want) {
			t.Errorf("host list lacks %q:\n%s", want, list)
		}
	}
}

func TestHostExec(t *testing.T) {
	cfg := hostsConfig()
	if got := cfg.hostExec("local", "git", "-C", "/r", "fetch").Args; !slices.Equal(got, []string{"git", "-C", "/r", "fetch"}) {
		t.Errorf("local: %q", got)
	}
	got := cfg.hostExec("server", "git", "-C", "~/src/my repo", "branch", "-D", "tj/it's").Args
	want := []string{"ssh", "-o", "BatchMode=yes", "server.local", `podman exec -i 'qm-worker' 'git' '-C' ~/'src/my repo' 'branch' '-D' 'tj/it'\''s'`}
	if !slices.Equal(got, want) {
		t.Errorf("remote:\n got %q\nwant %q", got, want)
	}
}

func TestRepoOn(t *testing.T) {
	cfg := hostsConfig()
	if p, ok := cfg.repoOn("server", Task{}); !ok || p != "~/src/herdr-quartermaster" {
		t.Errorf("default repo by directory name: %q %v", p, ok)
	}
	if p, ok := cfg.repoOn("local", Task{Labels: []string{"repo:infra"}}); !ok || p != "/home/u/src/infra" {
		t.Errorf("local: %q %v", p, ok)
	}
}

func TestAgentEnvOnRemoteLeavesTasksDirToProxy(t *testing.T) {
	t.Setenv(storeBackendEnv, "")
	t.Setenv(storeBundleEnv, "")
	cfg := Config{TasksDir: "/home/u/.beads"}
	if got := cfg.agentEnvOn("server", "claude"); got != "export QUARTERMASTER_ACTOR='claude' BEADS_ACTOR='claude'" {
		t.Errorf("remote: %q", got)
	}
	if got := cfg.agentEnv("claude"); !strings.Contains(got, "BEADS_DIR='/home/u/.beads'") {
		t.Errorf("local: %q", got)
	}
}

func TestAgentEnvOnTailnetMTLSAndBDProxy(t *testing.T) {
	t.Setenv(storeBundleEnv, "")
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	makeCfg := func(backend string) Config {
		cfg := hostsConfig()
		cfg.TasksDir = "/home/u/.beads"
		cfg.Store.Backend = backend
		cfg.Hosts["edge"] = HostConfig{
			Machine:     "edge",
			SSH:         "edge.local",
			StoreAccess: storeAccessTailnetMTLS,
			Repos:       serverHost().Repos,
		}
		cfg.Hosts["proxy"] = HostConfig{
			Machine:     "proxy",
			SSH:         "proxy.local",
			StoreAccess: storeAccessBDProxy,
			Repos:       serverHost().Repos,
		}
		cfg.Agents = map[string]AgentConfig{
			"claude": {Env: []string{"OTEL_LOGS_EXPORTER=otlp"}},
		}
		return cfg
	}

	// Legacy default: neither tailnet-mtls nor bd-proxy remote hosts get bundle env.
	t.Setenv(storeBackendEnv, "")
	legacyCfg := makeCfg("")
	if got := legacyCfg.agentEnvOn("edge", "codex"); got != "export QUARTERMASTER_ACTOR='codex' BEADS_ACTOR='codex'" {
		t.Errorf("legacy tailnet-mtls host = %q, want unchanged remote env", got)
	}
	if got := legacyCfg.agentEnvOn("server", "codex"); got != "export QUARTERMASTER_ACTOR='codex' BEADS_ACTOR='codex'" {
		t.Errorf("legacy bd-proxy host = %q, want unchanged remote env", got)
	}
	if got := legacyCfg.agentEnv("codex"); !strings.Contains(got, "BEADS_DIR='/home/u/.beads'") || strings.Contains(got, storeBundleEnv) {
		t.Errorf("legacy local = %q, want BEADS_DIR and no bundle env", got)
	}

	// Postgres via [store] backend = "postgres": tailnet-mtls hosts get bundle env; bd-proxy unchanged.
	pgCfg := makeCfg(storeBackendPG)
	wantEdge := "unset QUARTERMASTER_TASKS_DIR BEADS_DIR && export QUARTERMASTER_ACTOR='codex' BEADS_ACTOR='codex' QUARTERMASTER_STORE='postgres' QUARTERMASTER_STORE_BUNDLE='/run/qm-secrets/pg'"
	if got := pgCfg.agentEnvOn("edge", "codex"); got != wantEdge {
		t.Errorf("postgres tailnet-mtls host:\n got %s\nwant %s", got, wantEdge)
	}
	const wantEdgeWithAgentEnv = "unset QUARTERMASTER_TASKS_DIR BEADS_DIR && export QUARTERMASTER_ACTOR='claude' BEADS_ACTOR='claude' QUARTERMASTER_STORE='postgres' QUARTERMASTER_STORE_BUNDLE='/run/qm-secrets/pg' OTEL_LOGS_EXPORTER='otlp'"
	gotEdgeWithAgentEnv := pgCfg.agentEnvOn("edge", "claude")
	if gotEdgeWithAgentEnv != wantEdgeWithAgentEnv {
		t.Errorf("postgres tailnet-mtls host with agent env:\n got %s\nwant %s", gotEdgeWithAgentEnv, wantEdgeWithAgentEnv)
	}
	shCmd := exec.Command("sh")
	shCmd.Stdin = strings.NewReader(gotEdgeWithAgentEnv + " QUARTERMASTER_BEAD='t-1'\nprintf '%s|%s|%s|%s|%s|%s|%s' \"${QUARTERMASTER_TASKS_DIR-unset}\" \"${BEADS_DIR-unset}\" \"$BEADS_ACTOR\" \"$QUARTERMASTER_STORE\" \"$QUARTERMASTER_STORE_BUNDLE\" \"$OTEL_LOGS_EXPORTER\" \"$QUARTERMASTER_BEAD\"\n")
	shCmd.Env = append(os.Environ(), "QUARTERMASTER_TASKS_DIR=/stale/.beads", "BEADS_DIR=/stale/.beads")
	if out, err := shCmd.Output(); err != nil || string(out) != "unset|unset|claude|postgres|/run/qm-secrets/pg|otlp|t-1" {
		t.Errorf("shell eval of tailnet-mtls agentEnvOn = %q, err=%v", out, err)
	}
	for _, host := range []string{"server", "proxy"} {
		if got := pgCfg.agentEnvOn(host, "codex"); got != "export QUARTERMASTER_ACTOR='codex' BEADS_ACTOR='codex'" {
			t.Errorf("postgres bd-proxy host %s = %q, want unchanged", host, got)
		}
	}
	if got := pgCfg.agentEnv("codex"); !strings.HasPrefix(got, "unset QUARTERMASTER_TASKS_DIR BEADS_DIR && export QUARTERMASTER_ACTOR='codex' BEADS_ACTOR='codex'") || strings.Contains(got, storeBundleEnv) {
		t.Errorf("postgres local = %q, want local shim without remote bundle env", got)
	}

	// Postgres via QUARTERMASTER_STORE=postgres env override exports bundle env on tailnet-mtls hosts too.
	t.Setenv(storeBackendEnv, storeBackendPG)
	if got := legacyCfg.agentEnvOn("edge", "codex"); got != wantEdge {
		t.Errorf("env postgres tailnet-mtls host:\n got %s\nwant %s", got, wantEdge)
	}
	if got := legacyCfg.agentEnvOn("server", "codex"); got != "export QUARTERMASTER_ACTOR='codex' BEADS_ACTOR='codex'" {
		t.Errorf("env postgres bd-proxy host = %q, want unchanged", got)
	}

	// Retired QUARTERMASTER_STORE=legacy does not emit remote bundle env.
	t.Setenv(storeBackendEnv, storeBackendLegacy)
	if got := pgCfg.agentEnvOn("edge", "codex"); got != "export QUARTERMASTER_ACTOR='codex' BEADS_ACTOR='codex'" {
		t.Errorf("retired store env tailnet-mtls host = %q, want unchanged", got)
	}
}

func TestDispatchToTailnetMTLSHostExportsBundleEnv(t *testing.T) {
	dir := fakeTools(t)
	t.Setenv(storeBackendEnv, "")
	t.Setenv(storeBundleEnv, "")
	t.Setenv("FAKE_BEAD", `[{"id":"b-1","title":"Do it","status":"open","labels":["next"]}]`)

	cfg := hostsConfig()
	cfg.TasksDir = "/home/u/.beads"
	cfg.Store.Backend = storeBackendPG
	cfg.Hosts["edge"] = HostConfig{
		Machine:     "edge",
		SSH:         "edge.local",
		StoreAccess: storeAccessTailnetMTLS,
		Repos:       serverHost().Repos,
	}

	if _, err := dispatch(cfg, newHerdr(), "b-1", DispatchOpts{Host: "edge"}); err != nil {
		t.Fatalf("dispatch to tailnet-mtls host: %v", err)
	}
	herdr := logLines(t, dir, "herdr")
	wantPane := "--machine edge pane run w9:p1 unset QUARTERMASTER_TASKS_DIR BEADS_DIR && export QUARTERMASTER_ACTOR='claude' BEADS_ACTOR='claude' QUARTERMASTER_STORE='postgres' QUARTERMASTER_STORE_BUNDLE='/run/qm-secrets/pg' QUARTERMASTER_TASK='b-1' QUARTERMASTER_BEAD='b-1'"
	if !slices.Contains(herdr, wantPane) {
		t.Fatalf("missing expected pane env line %q in:\n%s", wantPane, strings.Join(herdr, "\n"))
	}

	// Dispatch to a bd-proxy host under Postgres leaves its pane env unchanged.
	dir2 := fakeTools(t)
	t.Setenv("FAKE_BEAD", `[{"id":"b-2","title":"Proxy it","status":"open","labels":["next"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "b-2", DispatchOpts{Host: "server"}); err != nil {
		t.Fatalf("dispatch to bd-proxy host: %v", err)
	}
	herdr2 := logLines(t, dir2, "herdr")
	wantProxyPane := "--machine server pane run w9:p1 export QUARTERMASTER_ACTOR='claude' BEADS_ACTOR='claude' QUARTERMASTER_TASK='b-2' QUARTERMASTER_BEAD='b-2'"
	if !slices.Contains(herdr2, wantProxyPane) {
		t.Fatalf("missing expected bd-proxy pane env line %q in:\n%s", wantProxyPane, strings.Join(herdr2, "\n"))
	}
}

// fakeTools puts fake herdr, bd and ssh first on PATH. Each logs its argv,
// one call per line, to <name>.log in the returned dir. herdr answers agent
// list on a remote machine with $FAKE_REMOTE_AGENTS and locally with
// $FAKE_LOCAL_AGENTS, and worktree list with $FAKE_WORKTREES; bd show prints
// $FAKE_BEAD; gh finds no merged PR.
func fakeTools(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	scripts := map[string]string{
		"herdr": `echo "$*" >> "$LOG/herdr.log"
remote=
if [ "$1" = --machine ]; then remote=1; shift 2; fi
case "$1 $2" in
"agent list") if [ -n "$remote" ]; then echo "{\"result\":{\"agents\":${FAKE_REMOTE_AGENTS:-[]}}}"; else echo "{\"result\":{\"agents\":${FAKE_LOCAL_AGENTS:-[]}}}"; fi ;;
"worktree create") echo '{"result":{"workspace":{"workspace_id":"w9"},"worktree":{"path":"/home/u/worktrees/x"},"root_pane":{"pane_id":"w9:p1"}}}' ;;
"worktree list") echo "{\"result\":{\"worktrees\":${FAKE_WORKTREES:-[]}}}" ;;
"pane process-info") echo "{\"result\":{\"process_info\":{\"foreground_processes\":${FAKE_PROCS:-[]}}}}" ;;
*) echo '{"result":{}}' ;;
esac
`,
		"bd": `echo "$*" >> "$LOG/bd.log"
case "$1" in show) echo "$FAKE_BEAD" ;; esac
`,
		"ssh": `echo "$*" >> "$LOG/ssh.log"
`,
		"gh": `echo "$*" >> "$LOG/gh.log"
echo 0
`,
		"notify-send": `echo "$*" >> "$LOG/notify-send.log"
`,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LOG", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HERDR_BIN_PATH", filepath.Join(dir, "herdr"))
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir())
	return dir
}

func logLines(t *testing.T, dir, name string) []string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, name+".log"))
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func hasLine(lines []string, prefix string) bool {
	return slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix) })
}

func TestHerdrOnMachine(t *testing.T) {
	dir := fakeTools(t)
	t.Setenv("FAKE_REMOTE_AGENTS", `[{"name":"b-1","pane_id":"w1:p1"}]`)
	agents, err := hostsConfig().herdrOn(newHerdr(), "server").Agents()
	if err != nil || len(agents) != 1 || agents[0].Host != "server" {
		t.Fatalf("got %+v, %v", agents, err)
	}
	if got := logLines(t, dir, "herdr"); got[0] != "--machine server agent list" {
		t.Fatalf("herdr ran with %q", got[0])
	}
	local, _ := hostsConfig().herdrOn(newHerdr(), "local").Agents()
	if got := logLines(t, dir, "herdr"); got[1] != "agent list" || len(local) != 0 {
		t.Fatalf("local ran with %q", got[1])
	}
}

func TestDispatchToRemoteHost(t *testing.T) {
	dir := fakeTools(t)
	t.Setenv("FAKE_BEAD", `[{"id":"b-1","title":"Do it","status":"open","labels":["next","host:old"]}]`)
	cfg := hostsConfig()
	cfg.TasksDir = "/home/u/.beads"
	cfg.Hosts["old"] = HostConfig{Machine: "old", SSH: "old", Repos: serverHost().Repos}
	msg, err := dispatch(cfg, newHerdr(), "b-1", DispatchOpts{Host: "server"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "w9:p1 on server") {
		t.Errorf("message: %q", msg)
	}
	herdr := logLines(t, dir, "herdr")
	for _, want := range []string{
		"--machine server worktree create --cwd ~/src/herdr-quartermaster --branch tj/b-1-do-it --base main --label b-1",
		"--machine server pane run w9:p1 export QUARTERMASTER_ACTOR='claude' BEADS_ACTOR='claude'",
		"--machine server agent start b-1 --kind claude --pane w9:p1",
		"--machine server agent prompt b-1 You are the quartermaster worker for task b-1",
		"--machine server tab rename w9:t1",
		"--machine old agent list",
		"agent list",
	} {
		if !hasLine(herdr, want) {
			t.Errorf("no herdr call %q in\n%s", want, strings.Join(herdr, "\n"))
		}
	}
	for _, name := range []string{"QUARTERMASTER_TASKS_DIR", "BEADS_DIR"} {
		if hasLine(herdr, "--machine server pane run w9:p1 export QUARTERMASTER_ACTOR='claude' BEADS_ACTOR='claude' "+name) {
			t.Errorf("%s exported on a remote host", name)
		}
	}
	if ssh := logLines(t, dir, "ssh"); !hasLine(ssh, "-o BatchMode=yes server.local podman exec -i 'qm-worker' 'git' '-C' ~/'src/herdr-quartermaster' 'fetch' 'origin' 'main'") {
		t.Errorf("no fetch before worktree create: %q", ssh)
	}
	bd := logLines(t, dir, "bd")
	for _, want := range []string{"update b-1 --claim", "label remove b-1 host:old", "label add b-1 host:server"} {
		if !slices.Contains(bd, want) {
			t.Errorf("no bd %q in %q", want, bd)
		}
	}
}

func TestDispatchLocalAddsNoHostLabel(t *testing.T) {
	dir := fakeTools(t)
	t.Setenv("FAKE_BEAD", `[{"id":"b-1","title":"Do it","status":"open","labels":["next"]}]`)
	if _, err := dispatch(hostsConfig(), newHerdr(), "b-1", DispatchOpts{}); err != nil {
		t.Fatal(err)
	}
	if bd := logLines(t, dir, "bd"); hasLine(bd, "label") {
		t.Errorf("local dispatch labelled the task: %q", bd)
	}
	if !hasLine(logLines(t, dir, "herdr"), "worktree create --cwd /home/u/src/herdr-quartermaster") {
		t.Error("local worktree not created from the local repo")
	}
	if _, err := os.Stat(filepath.Join(dir, "ssh.log")); err == nil {
		t.Error("local dispatch used ssh")
	}
}

func TestDispatchFindsAgentOnAnyHost(t *testing.T) {
	fakeTools(t)
	t.Setenv("FAKE_REMOTE_AGENTS", `[{"name":"b-1","pane_id":"w3:p1"}]`)
	msg, err := dispatch(hostsConfig(), newHerdr(), "b-1", DispatchOpts{})
	if err != nil || msg != "b-1 already has an agent (w3:p1) on server" {
		t.Fatalf("got %q, %v", msg, err)
	}
}

func TestDeliverOutboxOnRemoteHost(t *testing.T) {
	dir := fakeTools(t)
	t.Setenv("FAKE_REMOTE_AGENTS", `[{"name":"b-1","pane_id":"w3:p1","agent_status":"idle"}]`)
	if err := queueBriefOn("server", "b-1", "brief"); err != nil {
		t.Fatal(err)
	}
	if err := queueBrief("b-2", "local brief"); err != nil {
		t.Fatal(err)
	}
	sent := deliverOutbox(hostsConfig(), newHerdr(), map[string]Agent{"b-2": {Name: "b-2", PaneID: "w1:p1", Status: "done"}}, nil, nil)
	if !slices.Equal(sent, []string{"b-2", "b-1 on server"}) {
		t.Fatalf("sent %q", sent)
	}
	herdr := logLines(t, dir, "herdr")
	if !slices.Contains(herdr, "--machine server agent prompt w3:p1 brief") || !slices.Contains(herdr, "agent prompt w1:p1 local brief") {
		t.Fatalf("prompts: %q", herdr)
	}
	if _, err := os.Stat(filepath.Join(outboxDir(), "server", "b-1.md")); err == nil {
		t.Fatal("delivered brief left in the outbox")
	}
}

func TestAgentEnvAppendsConfiguredEnv(t *testing.T) {
	cfg := Config{TasksDir: "/home/u/.beads", Agents: map[string]AgentConfig{
		"claude": {Env: []string{"OTEL_LOGS_EXPORTER=otlp", "ATTRS=a=1,b='2'"}},
	}}
	want := `export QUARTERMASTER_ACTOR='claude' BEADS_ACTOR='claude' QUARTERMASTER_TASKS_DIR='/home/u/.beads' BEADS_DIR='/home/u/.beads' OTEL_LOGS_EXPORTER='otlp' ATTRS='a=1,b='\''2'\'''`
	if got := cfg.agentEnv("claude"); got != want {
		t.Errorf("local:\n got %s\nwant %s", got, want)
	}
	if got := cfg.agentEnvOn("server", "claude"); got != `export QUARTERMASTER_ACTOR='claude' BEADS_ACTOR='claude' OTEL_LOGS_EXPORTER='otlp' ATTRS='a=1,b='\''2'\'''` {
		t.Errorf("remote: %s", got)
	}
	if got := cfg.agentEnvOn("server", "codex"); got != "export QUARTERMASTER_ACTOR='codex' BEADS_ACTOR='codex'" {
		t.Errorf("other kind: %s", got)
	}
}

func TestValidateAgentsEnv(t *testing.T) {
	for _, tc := range []struct {
		env []string
		ok  bool
	}{
		{[]string{"A=1", "B_2="}, true},
		{[]string{"NOEQUALS"}, false},
		{[]string{"A;rm -rf ~=1"}, false},
		{[]string{"1A=x"}, false},
		{[]string{"BEADS_DIR=/x"}, false},
		{[]string{"BEADS_ACTOR=x"}, false},
		{[]string{"QUARTERMASTER_TASKS_DIR=/x"}, false},
		{[]string{"QUARTERMASTER_ACTOR=x"}, false},
	} {
		cfg := Config{Agents: map[string]AgentConfig{"claude": {Env: tc.env}}}
		if err := cfg.validateAgents(); (err == nil) != tc.ok {
			t.Errorf("%q: err %v, want ok=%v", tc.env, err, tc.ok)
		}
	}
}

// resolve forwards --force to herdr worktree remove, which otherwise refuses a
// worktree with untracked files, and never forces without it.
func TestResolveForwardsForce(t *testing.T) {
	for _, force := range []bool{false, true} {
		dir := fakeTools(t)
		t.Setenv("FAKE_BEAD", `[{"id":"b-1","title":"Do it","status":"closed"}]`)
		t.Setenv("FAKE_WORKTREES", `[{"branch":"tj/b-1-do-it","path":"/wt/b-1","is_linked_worktree":true,"open_workspace_id":"w7"}]`)
		msg, err := resolve(hostsConfig(), newHerdr(), "b-1", force)
		if err != nil || !strings.HasPrefix(msg, "removed worktree /wt/b-1") {
			t.Fatalf("force=%v: %q, %v", force, msg, err)
		}
		want := "worktree remove --workspace w7"
		if force {
			want += " --force"
		}
		if got := logLines(t, dir, "herdr"); !slices.Contains(got, want) {
			t.Fatalf("force=%v: herdr ran %q, want %q", force, got, want)
		}
	}
}

func TestGitWorktreeRemoveForce(t *testing.T) {
	if got := gitWorktreeRemove("/r", "/wt", false); !slices.Equal(got, []string{"-C", "/r", "worktree", "remove", "/wt"}) {
		t.Fatalf("got %q", got)
	}
	if got := gitWorktreeRemove("/r", "/wt", true); !slices.Equal(got, []string{"-C", "/r", "worktree", "remove", "--force", "/wt"}) {
		t.Fatalf("got %q", got)
	}
}
