package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var resumeCfg = Config{Repo: "/r", BranchPrefix: "tj/", WorkerAgent: "claude"}

func ids(tasks []Task) []string {
	var out []string
	for _, b := range tasks {
		out = append(out, b.ID)
	}
	return out
}

func TestTaskWorktreeMatchesOwnBranchOrPRHead(t *testing.T) {
	b := Task{ID: "backend-ab12", Title: "Fix the thing"}
	own := Worktree{Branch: "tj/backend-ab12-fix-the-thing", Path: "/w/own", Linked: true}
	moved := Worktree{Branch: "tj/renamed", Path: "/w/moved", Linked: true}
	checkout := Worktree{Branch: "tj/backend-ab12-fix-the-thing", Path: "/r"}
	if w, ok := taskWorktree(resumeCfg, b, nil, []Worktree{checkout, own}); !ok || w.Path != "/w/own" {
		t.Fatalf("own branch: %+v %v; the main checkout must never match", w, ok)
	}
	prs := map[string]PR{b.ID: {Head: "tj/renamed"}}
	if w, ok := taskWorktree(resumeCfg, b, prs, []Worktree{moved}); !ok || w.Path != "/w/moved" {
		t.Fatalf("PR head: %+v %v", w, ok)
	}
	if _, ok := taskWorktree(resumeCfg, b, nil, []Worktree{moved}); ok {
		t.Fatal("an unrelated branch matched")
	}
}

func TestOrphansSkipLiveAgentsAndSplitOnWorktree(t *testing.T) {
	tasks := []Task{
		{ID: "backend-live", Title: "a"},
		{ID: "backend-wt.1", Title: "b"},
		{ID: "backend-none", Title: "c"},
	}
	calls := 0
	list := cachedWorktrees(func(repo string) ([]Worktree, error) {
		calls++
		return []Worktree{
			{Branch: "tj/backend-live-a", Linked: true},
			{Branch: "tj/backend-wt-1-b", Linked: true, WorkspaceID: "w3"},
		}, nil
	})
	res, bare, err := orphans(resumeCfg, tasks, map[string]bool{"backend-live": true}, nil, list)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Task.ID != "backend-wt.1" || res[0].Worktree.WorkspaceID != "w3" {
		t.Fatalf("resumable: %+v", res)
	}
	if !slices.Equal(ids(bare), []string{"backend-none"}) {
		t.Fatalf("bare: %v", ids(bare))
	}
	if calls != 1 {
		t.Fatalf("listed worktrees %d times for one repo", calls)
	}
}

func TestStaleClaimsAreOldInProgressOnly(t *testing.T) {
	old := t0.Add(-8 * 24 * time.Hour)
	bare := []Task{
		{ID: "old", Status: StatusInProgress, UpdatedAt: old},
		{ID: "young", Status: StatusInProgress, UpdatedAt: t0.Add(-6 * 24 * time.Hour)},
		{ID: "old-blocked", Status: StatusBlocked, UpdatedAt: old},
		{ID: "old-needs-me", Status: StatusNeedsMe, UpdatedAt: old},
		{ID: "old-merged", Status: StatusInProgress, UpdatedAt: old},
	}
	prs := map[string]PR{"old-merged": {Number: 7, State: "MERGED"}}
	if got := ids(staleClaims(bare, prs, t0, 7*24*time.Hour)); !slices.Equal(got, []string{"old"}) {
		t.Fatalf("got %v", got)
	}
}

func TestPickResumable(t *testing.T) {
	res := []Resumable{{Task: Task{ID: "a"}}, {Task: Task{ID: "b"}}}
	if got, missing := pickResumable(res, nil); len(got) != 2 || missing != nil {
		t.Fatalf("no names should pick all: %v %v", got, missing)
	}
	got, missing := pickResumable(res, []string{"b", "zz"})
	if len(got) != 1 || got[0].Task.ID != "b" || !slices.Equal(missing, []string{"zz"}) {
		t.Fatalf("got %v missing %v", got, missing)
	}
}

func TestResumeKind(t *testing.T) {
	codexClaimed := Task{Assignee: "codex"}
	cases := []struct {
		b    Task
		kind string
		want string
	}{
		{codexClaimed, "claude", "claude"},
		{codexClaimed, "", "codex"},
		{Task{Assignee: "tj"}, "", "claude"},
	}
	for _, c := range cases {
		if got := resumeKind(resumeCfg, c.b, c.kind); got != c.want {
			t.Errorf("resumeKind(%q, %q) = %q, want %q", c.b.Assignee, c.kind, got, c.want)
		}
	}
}

func TestFreePaneSkipsAgentPanes(t *testing.T) {
	if p, ok := freePane([]Pane{{ID: "w1:p1", Agent: "claude"}, {ID: "w1:p2"}}); !ok || p != "w1:p2" {
		t.Fatalf("got %q %v", p, ok)
	}
	if _, ok := freePane([]Pane{{ID: "w1:p1", Agent: "codex"}}); ok {
		t.Fatal("an agent's pane was offered")
	}
}

func TestAgentStartPassesResumeArgsAfterDashes(t *testing.T) {
	dir := t.TempDir()
	argv := filepath.Join(dir, "argv")
	bin := filepath.Join(dir, "herdr")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argv + "\necho '{\"result\":{}}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := (Herdr{bin: bin}).AgentStart("backend-ab12", "codex", "w1:p1", resumeArgs["codex"]...); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(argv)
	want := "agent start backend-ab12 --kind codex --pane w1:p1 --timeout 30000 -- resume --last"
	if s := strings.Join(strings.Fields(string(got)), " "); s != want {
		t.Fatalf("got %q, want %q", s, want)
	}
}

func TestContextSplitsNoAgentThreads(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	threads := []Thread{
		{Task: Task{ID: "backend-wt", Status: StatusInProgress, UpdatedAt: t0.Add(-time.Hour)}},
		{Task: Task{ID: "backend-old", Status: StatusInProgress, UpdatedAt: t0.Add(-30 * 24 * time.Hour)}},
		{Task: Task{ID: "backend-older", Status: StatusInProgress, UpdatedAt: t0.Add(-40 * 24 * time.Hour)}},
	}
	out := renderContext(Config{Repo: "/r"}, threads, nil, nil, nil, TickerState{}, map[string]bool{"backend-wt": true}, t0)
	for _, want := range []string{
		"- resumable (1): backend-wt  → quartermaster resume\n",
		"- stale claims (2): backend-old, backend-older — no agent, no worktree, no PR, untouched 7d+  → quartermaster stale\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if out := renderContext(Config{Repo: "/r"}, threads, nil, nil, nil, TickerState{}, nil, t0); !strings.Contains(out, "- claimed, no agent (3): ") {
		t.Errorf("unknown worktrees should not call anything stale:\n%s", out)
	}
}

func TestResumeKindResolvesAuto(t *testing.T) {
	cfg := Config{WorkerAgent: "auto"}
	for _, k := range []string{resumeKind(cfg, Task{Assignee: "tj@example.com"}, ""), resumeKind(cfg, Task{}, "auto")} {
		if !validKinds[k] {
			t.Fatalf("auto must resolve to a real agent kind, got %q", k)
		}
	}
	if k := resumeKind(cfg, Task{Assignee: "codex"}, ""); k != "codex" {
		t.Fatalf("the claimer's kind wins over auto, got %q", k)
	}
}

func TestMuseResumesItsLastSession(t *testing.T) {
	if !validKinds["muse"] {
		t.Fatal("muse is not a valid kind")
	}
	if got := strings.Join(resumeArgs["muse"], " "); got != "resume --last" {
		t.Fatalf("muse resume args = %q", got)
	}
	if k := resumeKind(resumeCfg, Task{Assignee: "muse"}, ""); k != "muse" {
		t.Fatalf("a muse-claimed task resumes as %q", k)
	}
}

func TestEveryKindResumes(t *testing.T) {
	for _, k := range kinds {
		if _, ok := resumeArgs[k]; !ok {
			t.Errorf("%s has no resume args", k)
		}
	}
}

func TestKindList(t *testing.T) {
	if got := kindList(); got != "claude, codex, muse, pi or agy" {
		t.Errorf("kindList() = %q", got)
	}
	if got := kindList("auto"); got != "claude, codex, muse, pi, agy or auto" {
		t.Errorf(`kindList("auto") = %q`, got)
	}
}

func TestAgentArgs(t *testing.T) {
	var cfg Config
	if got := strings.Join(cfg.agentArgs("muse", false), " "); got != "--disable-sandbox --permission-profile :auto-review" {
		t.Errorf("muse default args = %q", got)
	}
	if got := strings.Join(cfg.agentArgs("muse", false, resumeArgs["muse"]...), " "); got != "--disable-sandbox --permission-profile :auto-review resume --last" {
		t.Errorf("muse resume args = %q", got)
	}
	if got := cfg.agentArgs("claude", false); len(got) != 0 {
		t.Errorf("claude has no default args, got %q", got)
	}
	cfg.Agents = map[string]AgentConfig{"muse": {Args: []string{}}, "codex": {Args: []string{"-m", "x"}}}
	if got := cfg.agentArgs("muse", false); len(got) != 0 {
		t.Errorf("an empty [agents.muse] args clears the default, got %q", got)
	}
	if got := strings.Join(cfg.agentArgs("codex", false, resumeArgs["codex"]...), " "); got != "-m x resume --last" {
		t.Errorf("codex args = %q", got)
	}
	// Bypass args go after the configured args and before a subcommand.
	if got := strings.Join(cfg.agentArgs("codex", true, resumeArgs["codex"]...), " "); got != "-m x --dangerously-bypass-approvals-and-sandbox resume --last" {
		t.Errorf("codex bypass args = %q", got)
	}
	if got := strings.Join(cfg.agentArgs("claude", true, "--continue"), " "); got != "--dangerously-skip-permissions --continue" {
		t.Errorf("claude bypass args = %q", got)
	}
	if got := cfg.agentArgs("muse", true); len(got) != 0 {
		t.Errorf("muse has no bypass default, got %q", got)
	}
	cfg.Agents["claude"] = AgentConfig{BypassArgs: []string{}}
	if got := cfg.agentArgs("claude", true); len(got) != 0 {
		t.Errorf("an empty bypass_args keeps claude off bypass, got %q", got)
	}
}

func TestAgentArgsFromConfigFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
	conf := "repo = \"/r\"\n[agents.muse]\nargs = [\"--disable-sandbox\", \"--sandbox-network\", \"enabled\"]\n[agents.claude]\nargs = [\"--model\", \"opus\"]\nbypass_args = []\n"
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.agentArgs("muse", false), " "); got != "--disable-sandbox --sandbox-network enabled" {
		t.Errorf("muse args = %q", got)
	}
	if got := strings.Join(cfg.agentArgs("claude", true, "--continue"), " "); got != "--model opus --continue" {
		t.Errorf("claude args with bypass_args = [] = %q", got)
	}
}

func TestCoordinatorArgs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
	conf := "repo = \"/r\"\n[agents.claude]\nargs = [\"--model\", \"opus\"]\ncoordinator_args = [\"--model\", \"fable\"]\nenv = [\"X=1\"]\n[agents.codex]\nargs = [\"-m\", \"x\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.coordinatorArgs("claude"), " "); got != "--model fable" {
		t.Errorf("claude coordinator args = %q", got)
	}
	// Workers keep the kind's args, with or without bypass.
	if got := strings.Join(cfg.agentArgs("claude", false), " "); got != "--model opus" {
		t.Errorf("claude worker args = %q", got)
	}
	if got := strings.Join(cfg.agentArgs("claude", true, "--continue"), " "); got != "--model opus --dangerously-skip-permissions --continue" {
		t.Errorf("claude worker bypass args = %q", got)
	}
	// Without coordinator_args the coordinator starts like a worker, unbypassed.
	if got := strings.Join(cfg.coordinatorArgs("codex"), " "); got != "-m x" {
		t.Errorf("codex coordinator args = %q", got)
	}
	if got := strings.Join(cfg.coordinatorArgs("muse"), " "); got != "--disable-sandbox --permission-profile :auto-review" {
		t.Errorf("muse coordinator args = %q", got)
	}
	// The kind's env still goes to the coordinator's pane.
	if got := cfg.agentEnv("claude"); !strings.HasSuffix(got, " X='1'") {
		t.Errorf("claude env = %q", got)
	}
	cfg.Agents["codex"] = AgentConfig{Args: []string{"-m", "x"}, CoordinatorArgs: []string{}}
	if got := cfg.coordinatorArgs("codex"); len(got) != 0 {
		t.Errorf("an empty coordinator_args starts the coordinator with none, got %q", got)
	}
}

func TestAgentEnvExportsTasksDirAndActor(t *testing.T) {
	cfg := Config{TasksDir: "/home/me/it's/.beads"}
	want := `export QUARTERMASTER_ACTOR='muse' BEADS_ACTOR='muse' QUARTERMASTER_TASKS_DIR='/home/me/it'\''s/.beads' BEADS_DIR='/home/me/it'\''s/.beads'`
	if got := cfg.agentEnv("muse"); got != want {
		t.Fatalf("agentEnv = %s, want %s", got, want)
	}
	out, err := exec.Command("sh", "-c", want+`; printf '%s|%s|%s|%s' "$QUARTERMASTER_ACTOR" "$BEADS_ACTOR" "$QUARTERMASTER_TASKS_DIR" "$BEADS_DIR"`).Output()
	if err != nil || string(out) != "muse|muse|/home/me/it's/.beads|/home/me/it's/.beads" {
		t.Fatalf("the shell read it as %q (%v)", out, err)
	}
}

func TestResolveResumeTarget(t *testing.T) {
	t.Parallel()
	cfgRPC := Config{
		WorkerBackend: rpcBackend,
		WorkerAgent:   "claude",
		Roles: map[string]RoleConfig{
			"browser": {Agent: "claude"},
		},
	}
	cfgHerdr := Config{
		WorkerBackend: "",
		WorkerAgent:   "pi",
		Roles: map[string]RoleConfig{
			"browser": {Agent: "claude"},
		},
	}
	implRole, _ := cfgRPC.resolveRole(roleImplementer)
	browserRole, _ := cfgRPC.resolveRole("browser")

	cases := []struct {
		name     string
		cfg      Config
		task     Task
		role     EffectiveRole
		kind     string
		backend  string
		wantRPC  bool
		wantKind string
		wantErr  string
	}{
		{"implicit pi-rpc pi assignee", cfgRPC, Task{ID: "b-1", Assignee: "pi"}, implRole, "", "", true, "pi", ""},
		{"implicit pi-rpc human assignee ignores worker_agent", cfgRPC, Task{ID: "b-1", Assignee: "human"}, implRole, "", "", true, "pi", ""},
		{"implicit pi-rpc claude assignee falls back to herdr", cfgRPC, Task{ID: "b-1", Assignee: "claude"}, implRole, "", "", false, "claude", ""},
		{"implicit pi-rpc explicit claude agent falls back to herdr", cfgRPC, Task{ID: "b-1", Assignee: "pi"}, implRole, "claude", "", false, "claude", ""},
		{"implicit pi-rpc explicit codex agent falls back to herdr", cfgRPC, Task{ID: "b-1", Assignee: "pi"}, implRole, "codex", "", false, "codex", ""},
		{"implicit pi-rpc explicit muse agent falls back to herdr", cfgRPC, Task{ID: "b-1", Assignee: "pi"}, implRole, "muse", "", false, "muse", ""},
		{"implicit pi-rpc explicit agy agent falls back to herdr", cfgRPC, Task{ID: "b-1", Assignee: "pi"}, implRole, "agy", "", false, "agy", ""},
		{"implicit pi-rpc non-pi role falls back to herdr", cfgRPC, Task{ID: "b-1", Assignee: "human"}, browserRole, "", "", false, "claude", ""},
		{"implicit pi-rpc remote host falls back to herdr", cfgRPC, Task{ID: "b-1", Assignee: "pi", Labels: []string{"host:remote"}}, implRole, "", "", false, "pi", ""},
		{"implicit pi-rpc remote host human assignee uses worker_agent", cfgRPC, Task{ID: "b-1", Assignee: "human", Labels: []string{"host:remote"}}, implRole, "", "", false, "claude", ""},
		{"explicit herdr overrides worker_backend=pi-rpc", cfgRPC, Task{ID: "b-1", Assignee: "pi"}, implRole, "", "herdr", false, "pi", ""},
		{"explicit pi-rpc opts in under herdr default", cfgHerdr, Task{ID: "b-1", Assignee: "pi"}, implRole, "", rpcBackend, true, "pi", ""},
		{"explicit pi-rpc with --agent pi overrides claude assignee", cfgHerdr, Task{ID: "b-1", Assignee: "claude"}, implRole, "pi", rpcBackend, true, "pi", ""},
		{"explicit pi-rpc fails closed on claude agent", cfgRPC, Task{ID: "b-1", Assignee: "pi"}, implRole, "claude", rpcBackend, false, "", "pi-rpc requires --agent pi"},
		{"explicit pi-rpc fails closed on claude assignee", cfgRPC, Task{ID: "b-1", Assignee: "claude"}, implRole, "", rpcBackend, false, "", "pi-rpc requires --agent pi"},
		{"explicit pi-rpc fails closed on non-pi role", cfgRPC, Task{ID: "b-1", Assignee: "pi"}, browserRole, "pi", rpcBackend, false, "", `sets agent "claude"`},
		{"explicit pi-rpc fails closed on remote host", cfgRPC, Task{ID: "b-1", Assignee: "pi", Labels: []string{"host:remote"}}, implRole, "pi", rpcBackend, false, "", "local only"},
		{"unknown backend fails closed", cfgRPC, Task{ID: "b-1"}, implRole, "", "bogus", false, "", "unknown backend"},
		{"unknown agent fails closed", cfgRPC, Task{ID: "b-1"}, implRole, "bogus", "", false, "", "unknown agent kind"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useRPC, kind, err := resolveResumeTarget(tc.cfg, tc.task, tc.role, tc.kind, tc.backend)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if useRPC != tc.wantRPC || kind != tc.wantKind {
				t.Fatalf("got (useRPC=%v, kind=%q), want (%v, %q)", useRPC, kind, tc.wantRPC, tc.wantKind)
			}
		})
	}
}

func startStubPiControl(t *testing.T, name string) {
	t.Helper()
	sock := piControlSocket(name)
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		l.Close()
		t.Fatal(err)
	}
	const tok = "stub-token"
	if err := os.WriteFile(sock+".token", []byte(tok), 0o600); err != nil {
		l.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = l.Close()
		_ = os.Remove(sock)
		_ = os.Remove(sock + ".token")
	})
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				line, err := bufio.NewReader(conn).ReadBytes('\n')
				if err != nil {
					return
				}
				var req piRequest
				if json.Unmarshal(line, &req) != nil || req.Token != tok {
					_, _ = conn.Write([]byte(`{"ok":false,"error":"bad token"}` + "\n"))
					return
				}
				switch req.Op {
				case "ping":
					_, _ = conn.Write([]byte(`{"ok":true,"idle":true}` + "\n"))
				case "ask":
					_, _ = conn.Write([]byte(`{"ok":true,"ask":null}` + "\n"))
				default:
					_, _ = conn.Write([]byte(`{"ok":false,"error":"unsupported"}` + "\n"))
				}
			}(c)
		}
	}()
}

func installFakePiRPCBinary(t *testing.T, binDir string) {
	t.Helper()
	exe, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  if [ \"$arg\" = \"--list-models\" ]; then\n" +
		"    printf '%s\\n' " + shellQuote(piAutoListing) + "\n" +
		"    exit 0\n" +
		"  fi\n" +
		"done\n" +
		"export QM_RPC_CHILD=1\n" +
		"export QM_RPC_TRACE=1\n" +
		"exec " + shellQuote(exe) + " -test.run=^TestRPCChildProcess$ -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "pi"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

func stubInProcessRPCSupervisor(t *testing.T, cfg Config) {
	t.Helper()
	prev := startRPCSupervisor
	var started []string
	startRPCSupervisor = func(id string) error {
		started = append(started, id)
		errCh := make(chan error, 1)
		go func() { errCh <- rpcServe(cfg, id) }()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case err := <-errCh:
				return err
			default:
			}
			if r, err := rpcClient(id, rpcRequest{Op: "status"}); err == nil && r.Status != nil {
				return nil
			}
			time.Sleep(15 * time.Millisecond)
		}
		return errors.New("timed out waiting for in-process rpcServe")
	}
	t.Cleanup(func() {
		startRPCSupervisor = prev
		for _, id := range started {
			_, _ = rpcClient(id, rpcRequest{Op: "stop"})
		}
	})
}

func TestResumeLegacyOntoPiRPCWorktreeSavedAndFreshSession(t *testing.T) {
	dir := fakeRoleTools(t)
	installFakePiRPCBinary(t, dir)
	state := rpcTestDir(t)
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	sessDir := filepath.Join(t.TempDir(), "sessions")
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", sessDir)

	repo, _ := initRPCTestGitRepo(t, "main")
	cfg := hostsConfig()
	cfg.Repo = repo
	cfg.BaseBranch = "main"
	cfg.WorkerBackend = rpcBackend
	cfg.WorkerAgent = "pi"

	stubInProcessRPCSupervisor(t, cfg)

	t.Run("reuses exact saved pi session in existing worktree without clobbering files", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		b := Task{ID: "leg-1.2", Title: "Legacy worktree", Status: StatusInProgress, Assignee: "pi"}
		branch := branchFor(cfg.BranchPrefix, b)
		wt := filepath.Join(t.TempDir(), "wt-leg-1-2")
		runRPCGit(t, repo, "worktree", "add", "-b", branch, wt, "main")
		cwd, err := filepath.EvalSymlinks(wt)
		if err != nil {
			t.Fatal(err)
		}
		// Keep both modified tracked and untracked files untouched.
		if err := os.WriteFile(filepath.Join(cwd, "README.md"), []byte("dirty local work\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cwd, "notes.txt"), []byte("keep untracked\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Record a shift handoff and exact matching saved v3 pi session.
		shiftSessID := "leg-1.2-shift-2"
		if _, err := saveShiftHandoff(ShiftHandoff{
			Version:       shiftSchemaVersion,
			Task:          b.ID,
			ShiftNumber:   2,
			NextAgent:     "pi",
			NextSessionID: shiftSessID,
			Workdir:       cwd,
		}); err != nil {
			t.Fatal(err)
		}
		subDir := filepath.Join(sessDir, "worktree-leg-1-2")
		if err := os.MkdirAll(subDir, 0o700); err != nil {
			t.Fatal(err)
		}
		savedFile := filepath.Join(subDir, "20261214_"+shiftSessID+".jsonl")
		hdr, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": shiftSessID, "cwd": cwd})
		if err := os.WriteFile(savedFile, append(hdr, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		realSavedFile, err := filepath.EvalSymlinks(savedFile)
		if err != nil {
			t.Fatal(err)
		}

		startStubPiControl(t, agentName(b.ID))
		t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
		t.Setenv("FAKE_BEADS_LIST", `[{"id":"leg-1.2","title":"Legacy worktree","status":"in_progress","assignee":"pi"}]`)
		t.Setenv("FAKE_BEAD", `[{"id":"leg-1.2","title":"Legacy worktree","status":"in_progress","assignee":"pi"}]`)
		t.Setenv("FAKE_WORKTREES", `[{"branch":"`+branch+`","path":"`+cwd+`","is_linked_worktree":true,"open_workspace_id":""}]`)

		lines, err := resumeWithBackend(cfg, newHerdr(), []string{b.ID}, "", "", cfg.operatorName())
		if err != nil {
			t.Fatalf("resumeWithBackend: %v (lines=%v)", err, lines)
		}
		if len(lines) != 1 || !strings.Contains(lines[0], "resumed pi-rpc on leg-1.2") || !strings.Contains(lines[0], "saved session "+shiftSessID) {
			t.Fatalf("lines = %v, want resumed pi-rpc with saved session %s", lines, shiftSessID)
		}
		herdrLog := logLines(t, dir, "herdr")
		if hasLine(herdrLog, "worktree open") || hasLine(herdrLog, "workspace create") || hasLine(herdrLog, "agent start") {
			t.Fatalf("herdr unexpectedly opened workspace/started pane:\n%s", strings.Join(herdrLog, "\n"))
		}

		// Verify worker.json reservation and live status preserved exact saved session.
		var w rpcWorker
		if err := rpcLoad(filepath.Join(rpcDir(b.ID), "worker.json"), &w); err != nil {
			t.Fatal(err)
		}
		if w.Cwd != cwd || w.Branch != branch || !slices.Contains(w.Args, "--mode") || !slices.Contains(w.Args, "rpc") {
			t.Fatalf("worker.json = %+v", w)
		}
		st, err := rpcClient(b.ID, rpcRequest{Op: "status"})
		if err != nil || st.Status == nil || st.Status.SessionID != shiftSessID || st.Status.SessionFile != realSavedFile {
			t.Fatalf("rpc status = %+v err=%v, want (%s, %s)", st, err, shiftSessID, realSavedFile)
		}
		// Verify standard resume prompt was delivered.
		events, err := os.ReadFile(filepath.Join(rpcDir(b.ID), "events.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(events), resumePrompt(b.ID)) {
			t.Fatalf("events.jsonl missing resume prompt %q:\n%s", resumePrompt(b.ID), events)
		}
		// Verify existing files and branch were untouched.
		if got, _ := os.ReadFile(filepath.Join(cwd, "README.md")); string(got) != "dirty local work\n" {
			t.Fatalf("dirty tracked file clobbered: %q", got)
		}
		if got, _ := os.ReadFile(filepath.Join(cwd, "notes.txt")); string(got) != "keep untracked\n" {
			t.Fatalf("untracked file clobbered: %q", got)
		}
		if gotBranch := runRPCGit(t, cwd, "symbolic-ref", "--short", "HEAD"); gotBranch != branch {
			t.Fatalf("branch changed: got %q want %q", gotBranch, branch)
		}

		// Subsequent resume on already-reserved native task hits rpcResume with no replay
		// and refuses --backend herdr without touching Herdr.
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		reLines, err := resumeWithBackend(cfg, newHerdr(), []string{b.ID}, "", "", cfg.operatorName())
		if err != nil || len(reLines) != 1 || !strings.Contains(reLines[0], "reconnected to leg-1.2") || !strings.Contains(reLines[0], "no prompt sent") {
			t.Fatalf("second resume = %v, %v", reLines, err)
		}
		if _, err := resumeWithBackend(cfg, newHerdr(), []string{b.ID}, "", "herdr", cfg.operatorName()); err == nil || !strings.Contains(err.Error(), "belongs to pi-rpc") {
			t.Fatalf("resume --backend herdr on native task = %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "herdr.log")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("herdr was called on already-reserved native resume:\n%s", strings.Join(logLines(t, dir, "herdr"), "\n"))
		}
		_, _ = rpcClient(b.ID, rpcRequest{Op: "stop"})
	})

	t.Run("launches fresh guarded pi-rpc session when saved session is absent or ambiguous", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		b := Task{ID: "leg-fresh", Title: "Fresh session fallback", Status: StatusInProgress, Assignee: "pi"}
		branch := branchFor(cfg.BranchPrefix, b)
		wt := filepath.Join(t.TempDir(), "wt-leg-fresh")
		runRPCGit(t, repo, "worktree", "add", "-b", branch, wt, "main")
		cwd, err := filepath.EvalSymlinks(wt)
		if err != nil {
			t.Fatal(err)
		}
		// Create two ambiguous matching session files so discovery refuses to guess.
		for _, sub := range []string{"dup-a", "dup-b"} {
			d := filepath.Join(sessDir, sub)
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
			hdr, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": b.ID, "cwd": cwd})
			if err := os.WriteFile(filepath.Join(d, "20261214_"+b.ID+".jsonl"), append(hdr, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		startStubPiControl(t, agentName(b.ID))
		t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
		t.Setenv("FAKE_BEADS_LIST", `[{"id":"leg-fresh","title":"Fresh session fallback","status":"in_progress","assignee":"pi"}]`)
		t.Setenv("FAKE_WORKTREES", `[{"branch":"`+branch+`","path":"`+cwd+`","is_linked_worktree":true,"open_workspace_id":""}]`)

		lines, err := resumeWithBackend(cfg, newHerdr(), []string{b.ID}, "", "", cfg.operatorName())
		if err != nil {
			t.Fatalf("resumeWithBackend fresh: %v (lines=%v)", err, lines)
		}
		if len(lines) != 1 || !strings.Contains(lines[0], "fresh session") {
			t.Fatalf("lines = %v, want fresh session", lines)
		}
		st, err := rpcClient(b.ID, rpcRequest{Op: "status"})
		if err != nil || st.Status == nil || !inside(st.Status.SessionFile, filepath.Join(rpcDir(b.ID), "sessions")) {
			t.Fatalf("expected fresh session inside rpcDir/sessions, got %+v err=%v", st, err)
		}
		_, _ = rpcClient(b.ID, rpcRequest{Op: "stop"})
	})
}

func TestResumeLegacyOntoPiRPCRoleDir(t *testing.T) {
	dir := fakeRoleTools(t)
	installFakePiRPCBinary(t, dir)
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", filepath.Join(t.TempDir(), "sessions"))

	cfg := hostsConfig()
	cfg.WorkerBackend = rpcBackend
	cfg.WorkerAgent = "pi"

	stubInProcessRPCSupervisor(t, cfg)

	id := "role-leg-1"
	rdir, err := ensureRoleDir(id)
	if err != nil {
		t.Fatal(err)
	}
	canonRoleDir, err := filepath.EvalSymlinks(rdir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canonRoleDir, "findings.md"), []byte("keep role notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	startStubPiControl(t, agentName(id))
	t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
	t.Setenv("FAKE_BEADS_LIST", `[{"id":"role-leg-1","title":"Investigate outage","status":"in_progress","assignee":"pi","labels":["role:investigator","repo:uncloned"]}]`)

	lines, err := resumeWithBackend(cfg, newHerdr(), []string{id}, "", "", cfg.operatorName())
	if err != nil {
		t.Fatalf("resume role dir onto pi-rpc: %v (%v)", err, lines)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "resumed pi-rpc on role-leg-1 (role investigator") {
		t.Fatalf("lines = %v", lines)
	}
	herdrLog := logLines(t, dir, "herdr")
	if hasLine(herdrLog, "workspace create") || hasLine(herdrLog, "worktree list") || hasLine(herdrLog, "worktree open") || hasLine(herdrLog, "agent start") {
		t.Fatalf("herdr touched workspace/worktree for role-dir pi-rpc resume:\n%s", strings.Join(herdrLog, "\n"))
	}
	var w rpcWorker
	if err := rpcLoad(filepath.Join(rpcDir(id), "worker.json"), &w); err != nil {
		t.Fatal(err)
	}
	if w.Cwd != canonRoleDir || w.Branch != "" || !slices.Contains(w.Args, "--thinking") || !slices.Contains(w.Args, effortMedium) {
		t.Fatalf("role worker.json = %+v", w)
	}
	if got, _ := os.ReadFile(filepath.Join(canonRoleDir, "findings.md")); string(got) != "keep role notes\n" {
		t.Fatalf("role dir file clobbered: %q", got)
	}
	_, _ = rpcClient(id, rpcRequest{Op: "stop"})
}

func TestResumeLegacyOntoPiRPCExplicitAndFallback(t *testing.T) {
	dir := fakeRoleTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", filepath.Join(t.TempDir(), "sessions"))

	repo, _ := initRPCTestGitRepo(t, "main")
	cfg := hostsConfig()
	cfg.Repo = repo
	cfg.BaseBranch = "main"
	cfg.WorkerBackend = rpcBackend
	cfg.WorkerAgent = "pi"
	cfg.Roles = map[string]RoleConfig{
		"browser": {Agent: "claude"},
	}

	makeWT := func(t *testing.T, id, title string) (string, string) {
		t.Helper()
		b := Task{ID: id, Title: title}
		br := branchFor(cfg.BranchPrefix, b)
		wt := filepath.Join(t.TempDir(), "wt-"+id)
		runRPCGit(t, repo, "worktree", "add", "-b", br, wt, "main")
		cwd, err := filepath.EvalSymlinks(wt)
		if err != nil {
			t.Fatal(err)
		}
		return cwd, br
	}

	t.Run("explicit --backend herdr keeps pi task on Herdr even under worker_backend=pi-rpc", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		cwd, br := makeWT(t, "exp-herdr", "Force herdr")
		t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
		t.Setenv("FAKE_BEADS_LIST", `[{"id":"exp-herdr","title":"Force herdr","status":"in_progress","assignee":"pi"}]`)
		t.Setenv("FAKE_WORKTREES", `[{"branch":"`+br+`","path":"`+cwd+`","is_linked_worktree":true,"open_workspace_id":""}]`)
		lines, err := resumeWithBackend(cfg, newHerdr(), []string{"exp-herdr"}, "", "herdr", cfg.operatorName())
		if err != nil {
			t.Fatalf("resume --backend herdr: %v (%v)", err, lines)
		}
		if rpcExists("exp-herdr") {
			t.Fatal("explicit --backend herdr created pi-rpc reservation")
		}
		if !hasLine(logLines(t, dir, "herdr"), "agent start exp-herdr --kind pi") {
			t.Fatalf("herdr.log missing agent start:\n%s", strings.Join(logLines(t, dir, "herdr"), "\n"))
		}
	})

	t.Run("implicit worker_backend=pi-rpc falls back to Herdr for non-pi --agent, non-pi role, and remote host", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			id       string
			assignee string
			labels   string
			kindFlag string
			wantKind string
		}{
			{"explicit claude", "fb-c", "pi", `[]`, "claude", "claude"},
			{"explicit codex", "fb-x", "pi", `[]`, "codex", "codex"},
			{"explicit muse", "fb-m", "pi", `[]`, "muse", "muse"},
			{"explicit agy", "fb-a", "pi", `[]`, "agy", "agy"},
			{"claude assignee", "fb-asg", "claude", `[]`, "", "claude"},
			{"browser role", "fb-br", "human", `["role:browser"]`, "", "claude"},
			{"remote host", "fb-rem", "pi", `["host:remote"]`, "", "pi"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_ = os.Remove(filepath.Join(dir, "herdr.log"))
				cwd, br := makeWT(t, tc.id, "Fallback "+tc.id)
				t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
				t.Setenv("FAKE_BEADS_LIST", `[{"id":"`+tc.id+`","title":"Fallback `+tc.id+`","status":"in_progress","assignee":"`+tc.assignee+`","labels":`+tc.labels+`}]`)
				t.Setenv("FAKE_WORKTREES", `[{"branch":"`+br+`","path":"`+cwd+`","is_linked_worktree":true,"open_workspace_id":""}]`)
				lines, err := resumeWithBackend(cfg, newHerdr(), []string{tc.id}, tc.kindFlag, "", cfg.operatorName())
				if err != nil {
					t.Fatalf("resume fallback: %v (%v)", err, lines)
				}
				if rpcExists(tc.id) {
					t.Fatalf("%s unexpectedly created pi-rpc reservation", tc.id)
				}
				if !hasLine(logLines(t, dir, "herdr"), "agent start "+tc.id+" --kind "+tc.wantKind) {
					t.Fatalf("herdr.log missing agent start %s:\n%s", tc.wantKind, strings.Join(logLines(t, dir, "herdr"), "\n"))
				}
			})
		}
	})

	t.Run("explicit --backend pi-rpc fails closed on non-pi agent, role, or remote host", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			id       string
			assignee string
			labels   string
			kindFlag string
			wantErr  string
		}{
			{"explicit claude", "deny-c", "pi", `[]`, "claude", "pi-rpc requires --agent pi"},
			{"claude assignee", "deny-asg", "claude", `[]`, "", "pi-rpc requires --agent pi"},
			{"browser role", "deny-br", "pi", `["role:browser"]`, "pi", `sets agent "claude"`},
			{"remote host", "deny-rem", "pi", `["host:remote"]`, "pi", "local only"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cwd, br := makeWT(t, tc.id, "Deny "+tc.id)
				t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
				t.Setenv("FAKE_BEADS_LIST", `[{"id":"`+tc.id+`","title":"Deny `+tc.id+`","status":"in_progress","assignee":"`+tc.assignee+`","labels":`+tc.labels+`}]`)
				t.Setenv("FAKE_WORKTREES", `[{"branch":"`+br+`","path":"`+cwd+`","is_linked_worktree":true,"open_workspace_id":""}]`)
				if _, err := resumeWithBackend(cfg, newHerdr(), []string{tc.id}, tc.kindFlag, rpcBackend, cfg.operatorName()); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				if rpcExists(tc.id) {
					t.Fatalf("failed explicit --backend pi-rpc left reservation for %s", tc.id)
				}
			})
		}
	})

	t.Run("explicit --backend pi-rpc opts in even when worker_backend is herdr", func(t *testing.T) {
		herdrCfg := cfg
		herdrCfg.WorkerBackend = ""
		cwd, br := makeWT(t, "optin-1", "Opt in")
		t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
		t.Setenv("FAKE_BEADS_LIST", `[{"id":"optin-1","title":"Opt in","status":"in_progress","assignee":"pi"}]`)
		t.Setenv("FAKE_WORKTREES", `[{"branch":"`+br+`","path":"`+cwd+`","is_linked_worktree":true,"open_workspace_id":""}]`)

		stopSentinel := errors.New("test-stop-before-supervisor")
		prevStart := startRPCSupervisor
		startRPCSupervisor = func(string) error { return stopSentinel }
		t.Cleanup(func() { startRPCSupervisor = prevStart })

		_, err := resumeWithBackend(herdrCfg, newHerdr(), []string{"optin-1"}, "", rpcBackend, herdrCfg.operatorName())
		if !errors.Is(err, stopSentinel) {
			t.Fatalf("err = %v, want %v", err, stopSentinel)
		}
		if !rpcExists("optin-1") {
			t.Fatal("expected worker.json reservation to be written before supervisor launch")
		}
	})

	t.Run("batch resume refuses already-reserved stopped native task without opening Herdr pane", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		cwd, br := makeWT(t, "batch-nat", "Reserved native")
		if err := writeTestJSON(filepath.Join(rpcDir("batch-nat"), "worker.json"), rpcWorker{Task: "batch-nat", Cwd: cwd, Branch: br}); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
		t.Setenv("FAKE_BEADS_LIST", `[{"id":"batch-nat","title":"Reserved native","status":"in_progress","assignee":"pi"}]`)
		t.Setenv("FAKE_WORKTREES", `[{"branch":"`+br+`","path":"`+cwd+`","is_linked_worktree":true,"open_workspace_id":""}]`)
		if _, err := resumeWithBackend(cfg, newHerdr(), nil, "", "", cfg.operatorName()); err == nil || !strings.Contains(err.Error(), "native worker: use quartermaster rpc resume explicitly") {
			t.Fatalf("batch resume err = %v", err)
		}
		herdrLog := logLines(t, dir, "herdr")
		if hasLine(herdrLog, "worktree open") || hasLine(herdrLog, "agent start") {
			t.Fatalf("batch resume opened Herdr pane for native worker:\n%s", strings.Join(herdrLog, "\n"))
		}
	})
}

func TestVerifyResumeRPCTargetRefusals(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	repo, _ := initRPCTestGitRepo(t, "main")
	cfg := Config{Repo: repo, BranchPrefix: "tj/"}
	implRole, _ := cfg.resolveRole(roleImplementer)
	b := Task{ID: "v-1", Title: "Verify target", Status: StatusInProgress}
	br := branchFor(cfg.BranchPrefix, b)

	// Main checkout must be refused.
	if _, _, err := verifyResumeRPCTarget(cfg, b, implRole, Resumable{
		Task:     b,
		Worktree: Worktree{Linked: true, Path: repo, Branch: "main"},
	}); err == nil || !strings.Contains(err.Error(), "main repository checkout") {
		t.Fatalf("main checkout accepted: %v", err)
	}

	// Branch mismatch must be refused.
	wt := filepath.Join(t.TempDir(), "wt-v1")
	runRPCGit(t, repo, "worktree", "add", "-b", br, wt, "main")
	if _, _, err := verifyResumeRPCTarget(cfg, b, implRole, Resumable{
		Task:     b,
		Worktree: Worktree{Linked: true, Path: wt, Branch: "tj/other-branch"},
	}); err == nil || !strings.Contains(err.Error(), "does not match expected") {
		t.Fatalf("mismatched branch accepted: %v", err)
	}

	// Already reserved worktree path must be refused.
	canonWT, _ := filepath.EvalSymlinks(wt)
	if err := writeTestJSON(filepath.Join(rpcDir("other-bead"), "worker.json"), rpcWorker{Task: "other-bead", Cwd: canonWT}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := verifyResumeRPCTarget(cfg, b, implRole, Resumable{
		Task:     b,
		Worktree: Worktree{Linked: true, Path: wt, Branch: br},
	}); err == nil || !strings.Contains(err.Error(), "already reserved") {
		t.Fatalf("reserved worktree accepted: %v", err)
	}
}

func TestResumeUnattendedFailsClosedWhenHerdrIncomplete(t *testing.T) {
	dir := fakeRoleTools(t)
	installFakePiRPCBinary(t, dir)
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))

	cfg := hostsConfig()
	cfg.WorkerBackend = rpcBackend
	stubInProcessRPCSupervisor(t, cfg)

	// Start one live native worker so Herdr.observedAgents() returns complete=false
	// (native-only fallback) when Herdr itself fails.
	liveDir := t.TempDir()
	if err := writeTestJSON(filepath.Join(rpcDir("live-rpc"), "worker.json"), rpcWorker{Task: "live-rpc", Cwd: liveDir, Args: []string{"--mode", "rpc"}}); err != nil {
		t.Fatal(err)
	}
	if err := startRPCSupervisor("live-rpc"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = rpcClient("live-rpc", rpcRequest{Op: "stop"}) }()

	t.Setenv("FAKE_BEADS_LIST", `[{"id":"leg-down","title":"Legacy task","status":"in_progress","assignee":"pi","labels":["role:investigator"]}]`)
	if _, err := ensureRoleDir("leg-down"); err != nil {
		t.Fatal(err)
	}
	badHerdr := Herdr{bin: "/nonexistent-herdr-bin"}
	if _, _, err := unattended(cfg, badHerdr, nil); err == nil || !strings.Contains(err.Error(), "herdr agent listing unavailable") {
		t.Fatalf("unattended succeeded despite incomplete Herdr listing: %v", err)
	}
}

func TestDiscoverResumePiSessionCorruptShiftHandoffFailsClosed(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	sessRoot := filepath.Join(t.TempDir(), "sessions")
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", sessRoot)
	cwd := t.TempDir()
	canonCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatal(err)
	}
	sessDir := filepath.Join(sessRoot, "proj")
	if err := os.MkdirAll(sessDir, 0700); err != nil {
		t.Fatal(err)
	}
	preShift := filepath.Join(sessDir, "20261214_shf-1.jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": "shf-1", "cwd": canonCwd})
	if err := os.WriteFile(preShift, append(header, '\n'), 0600); err != nil {
		t.Fatal(err)
	}

	// Corrupt shift handoff on disk must fail closed to ok=false (fresh session)
	// rather than resurrecting the stale pre-shift session.
	hp, err := handoffPath("shf-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(hp), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hp, []byte("{corrupt shift handoff"), 0600); err != nil {
		t.Fatal(err)
	}
	if sid, sf, ok := discoverResumePiSession("shf-1", canonCwd); ok || sid != "" || sf != "" {
		t.Fatalf("corrupt shift handoff resurrected pre-shift session: sid=%q sf=%q ok=%v", sid, sf, ok)
	}

	// Removing the corrupt handoff restores normal pre-shift discovery.
	if err := os.Remove(hp); err != nil {
		t.Fatal(err)
	}
	if sid, sf, ok := discoverResumePiSession("shf-1", canonCwd); !ok || sid != "shf-1" || sf != preShift {
		t.Fatalf("expected normal discovery without handoff: sid=%q sf=%q ok=%v", sid, sf, ok)
	}
}

func TestResumeOneRPCFailsClosedOnOrphanedStatus(t *testing.T) {
	dir := fakeRoleTools(t)
	installFakePiRPCBinary(t, dir)
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	repo, _ := initRPCTestGitRepo(t, "main")

	cfg := hostsConfig()
	cfg.Repo = repo
	cfg.Repos = nil
	cfg.WorkerBackend = rpcBackend
	cfg.WorkerAgent = "pi"
	cfg.Agents = map[string]AgentConfig{"pi": {Args: []string{}}}

	b := Task{ID: "orph-1", Title: "Orphaned status", Status: StatusInProgress, Assignee: "pi"}
	br := branchFor(cfg.BranchPrefix, b)
	wt := filepath.Join(t.TempDir(), "wt-orph")
	runRPCGit(t, repo, "worktree", "add", "-b", br, wt, "main")
	cwd, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
	t.Setenv("FAKE_BEADS_LIST", `[{"id":"orph-1","title":"Orphaned status","status":"in_progress","assignee":"pi"}]`)
	t.Setenv("FAKE_WORKTREES", `[{"branch":"`+br+`","path":"`+cwd+`","is_linked_worktree":true,"open_workspace_id":""}]`)

	// Plant an orphaned status.json with non-empty session identity while worker.json is absent.
	orphaned := rpcStatus{
		Task:        "orph-1",
		Phase:       "stopped",
		SessionID:   "orph-1",
		SessionFile: filepath.Join(t.TempDir(), "orph-1.jsonl"),
	}
	statusPath := filepath.Join(rpcDir("orph-1"), "status.json")
	if err := writeTestJSON(statusPath, orphaned); err != nil {
		t.Fatal(err)
	}
	origBytes, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := resumeWithBackend(cfg, newHerdr(), []string{"orph-1"}, "", rpcBackend, cfg.operatorName()); err == nil || !strings.Contains(err.Error(), "orphaned saved status exists without worker.json") {
		t.Fatalf("orphaned status.json accepted: %v", err)
	}
	if rpcExists("orph-1") {
		t.Fatal("failed resume created worker.json despite orphaned status.json")
	}
	afterBytes, err := os.ReadFile(statusPath)
	if err != nil || string(afterBytes) != string(origBytes) {
		t.Fatalf("orphaned status.json modified on failed resume: err=%v", err)
	}
}
