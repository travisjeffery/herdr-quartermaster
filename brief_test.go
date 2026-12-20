package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// briefHerdr is a fake herdr that keeps the text of `agent prompt`, so a test
// can read the brief dispatch sent. `worktree open --path` opens that path;
// otherwise a worktree goes where herdr puts one, by herdr's own rule and not
// quartermaster's: <its [worktrees] directory, $FAKE_HERDR_ROOT>/<repo
// directory name>/<branch slug>.
const briefHerdr = `#!/bin/sh
echo "$*" >> "$LOG/herdr.log"
case "$1 $2" in
"agent prompt") printf '%s' "$4" > "$LOG/prompt.txt"; echo '{"result":{}}'; exit 0 ;;
"agent list") echo '{"result":{"agents":[]}}'; exit 0 ;;
"workspace create") echo '{"result":{"workspace":{"workspace_id":"w5"},"root_pane":{"pane_id":"w5:p1"}}}'; exit 0 ;;
"worktree create"|"worktree open") ;;
*) echo '{"result":{}}'; exit 0 ;;
esac
shift 2
cwd= branch= path=
while [ $# -gt 0 ]; do
  case "$1" in
  --cwd) cwd="$2"; shift 2 ;;
  --branch) branch="$2"; shift 2 ;;
  --path) path="$2"; shift 2 ;;
  *) shift ;;
  esac
done
if [ -z "$path" ]; then
  slug=$(printf '%s' "$branch" | tr '[:upper:]' '[:lower:]' | sed 's/[^a-z0-9]/-/g; s/--*/-/g; s/^-//; s/-$//')
  path="$FAKE_HERDR_ROOT/$(basename "$cwd")/$slug"
fi
echo "{\"result\":{\"workspace\":{\"workspace_id\":\"w9\"},\"worktree\":{\"path\":\"$path\"},\"root_pane\":{\"pane_id\":\"w9:p1\"}}}"
`

// fakeHerdrWorktreeRoot gives herdr's config a [worktrees] directory, where
// the fake herdr makes worktrees, and returns it.
func fakeHerdrWorktreeRoot(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "herdr-worktrees")
	conf := filepath.Join(base, "herdr.toml")
	if err := os.WriteFile(conf, []byte(fmt.Sprintf("[worktrees]\ndirectory = %q\n", root)), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_CONFIG_PATH", conf)
	t.Setenv("FAKE_HERDR_ROOT", root)
	return root
}

// briefJSON is `quartermaster brief args --json`.
func briefJSON(t *testing.T, cfg Config, args ...string) briefPreview {
	t.Helper()
	var out, errOut bytes.Buffer
	if err := briefCmd(cfg, (Tasks{}).Show, append(args, "--json"), &out, &errOut); err != nil {
		t.Fatalf("brief %v --json: %v (%s)", args, err, errOut.String())
	}
	var p briefPreview
	if err := json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// dispatchedBrief dispatches id with o and returns the brief herdr was sent.
func dispatchedBrief(t *testing.T, cfg Config, logDir, id string, o DispatchOpts) string {
	t.Helper()
	_ = os.Remove(filepath.Join(logDir, "prompt.txt"))
	if _, err := dispatch(cfg, newHerdr(), id, o); err != nil {
		t.Fatalf("dispatch %s: %v", id, err)
	}
	sent, err := os.ReadFile(filepath.Join(logDir, "prompt.txt"))
	if err != nil {
		t.Fatalf("dispatch %s sent no brief: %v", id, err)
	}
	return string(sent)
}

// briefTestConfig gives every part of a brief a marker: the repo's profile,
// a role's instructions and the standing instructions.md.
func briefTestConfig(t *testing.T, cfg Config, repoKey string) Config {
	t.Helper()
	cfg.Profiles = ProfilesConfig{Groups: map[string]ProfileGroup{"mine": {Repos: []string{repoKey}, Text: "PROFILE-MARKER: finish the job and install it."}}}
	cfg.Roles = map[string]RoleConfig{roleReviewer: {Instructions: "ROLE-MARKER: check the edge cases."}}
	if err := os.WriteFile(instructionsPath(), []byte("STANDING-MARKER: say what you chose.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// treeState is every path under roots with its mode, size and mtime.
func treeState(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				m[p] = "error: " + err.Error()
				return nil
			}
			info, ierr := d.Info()
			if ierr != nil {
				m[p] = "error: " + ierr.Error()
				return nil
			}
			m[p] = fmt.Sprintf("%v %d %d", info.Mode(), info.Size(), info.ModTime().UnixNano())
			return nil
		})
	}
	return m
}

// previewWritesNothing runs `quartermaster brief args` and fails if it
// touched anything under roots, ran herdr or pi, or did more to the task
// store than read the task.
func previewWritesNothing(t *testing.T, cfg Config, logDir string, args []string, roots ...string) string {
	t.Helper()
	for _, log := range []string{"herdr.log", "tasks.log", "pi.log"} {
		_ = os.Remove(filepath.Join(logDir, log))
	}
	before := treeState(t, roots...)
	var out, errOut bytes.Buffer
	if err := briefCmd(cfg, (Tasks{}).Show, args, &out, &errOut); err != nil {
		t.Fatalf("brief %v: %v (%s)", args, err, errOut.String())
	}
	if after := treeState(t, roots...); !maps.Equal(before, after) {
		var diff []string
		for p, v := range after {
			if before[p] != v {
				diff = append(diff, "changed or added "+p)
			}
		}
		for p := range before {
			if _, ok := after[p]; !ok {
				diff = append(diff, "removed "+p)
			}
		}
		slices.Sort(diff)
		t.Fatalf("brief %v wrote:\n%s", args, strings.Join(diff, "\n"))
	}
	for _, log := range []string{"herdr.log", "pi.log"} {
		if b, err := os.ReadFile(filepath.Join(logDir, log)); err == nil {
			t.Fatalf("brief %v ran %s:\n%s", args, strings.TrimSuffix(log, ".log"), b)
		}
	}
	for _, l := range logLines(t, logDir, "tasks") {
		if l != "" && !strings.HasPrefix(l, "show ") {
			t.Fatalf("brief %v did more than read the task: %q", args, l)
		}
	}
	return out.String()
}

func TestBriefPreviewIsTheHerdrDispatchedBrief(t *testing.T) {
	dir := fakeRoleTools(t)
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(briefHerdr), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := briefTestConfig(t, hostsConfig(), "herdr-quartermaster")
	// The repo isn't on this machine, so herdr makes the worktree, under its
	// own root: quartermaster's [worktrees] directory never reaches it.
	herdrRoot := fakeHerdrWorktreeRoot(t)
	cfg.Worktrees.Directory = "/home/u/worktrees"
	herdrDir := filepath.Join(herdrRoot, "herdr-quartermaster", "tj-b-9-ship-it")
	for _, c := range []struct {
		name, id, title, role string
		predicted             bool
		markers               []string
	}{
		{"implementer in a worktree herdr makes", "b-9", "Ship it", "", true, []string{"PROFILE-MARKER", "STANDING-MARKER", "Stop lines.", "Worktree " + herdrDir + " on branch tj/b-9-ship-it."}},
		{"reviewer in its role dir", "b-8", "Review it", roleReviewer, false, []string{"PROFILE-MARKER", "STANDING-MARKER", "ROLE-MARKER", "role: reviewer"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("FAKE_TASK", fmt.Sprintf(`[{"id":%q,"title":%q,"status":"open"}]`, c.id, c.title))
			args := []string{c.id, "--agent", "codex"}
			if c.role != "" {
				args = append(args, "--role", c.role)
			}
			preview := previewWritesNothing(t, cfg, dir, args, stateDir(), configDir())
			for _, m := range c.markers {
				if !strings.Contains(preview, m) {
					t.Errorf("preview lacks %q:\n%s", m, preview)
				}
			}
			if strings.Contains(preview, "Transport: native pi RPC") {
				t.Errorf("a herdr worker's brief names the RPC transport:\n%s", preview)
			}
			if p := briefJSON(t, cfg, args...); p.Predicted != c.predicted || (c.predicted && !strings.Contains(p.PredictedWhy, "falls back to herdr")) {
				t.Errorf("predicted = %v (%q), want %v", p.Predicted, p.PredictedWhy, c.predicted)
			}
			sent := dispatchedBrief(t, cfg, dir, c.id, DispatchOpts{Kind: "codex", Role: c.role, By: "coordinator"})
			if sent != preview {
				t.Fatalf("preview differs from the brief dispatch sent\n--- preview\n%s\n--- sent\n%s", preview, sent)
			}
		})
	}
}

// fakeRPCSupervisor stands in for the supervisor dispatchRPC starts: it
// answers the one request on the task's control socket and hands it over.
func fakeRPCSupervisor(t *testing.T) <-chan rpcRequest {
	t.Helper()
	got := make(chan rpcRequest, 1)
	prev := startRPCSupervisor
	startRPCSupervisor = func(id string) error {
		ln, err := net.Listen("unix", rpcSocket(id))
		if err != nil {
			return err
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			var req rpcRequest
			if json.NewDecoder(c).Decode(&req) == nil {
				got <- req
			}
			_ = json.NewEncoder(c).Encode(rpcReply{OK: true})
		}()
		return nil
	}
	t.Cleanup(func() { startRPCSupervisor = prev })
	return got
}

func TestBriefPreviewIsTheRPCDispatchedBrief(t *testing.T) {
	dir := fakeRoleTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	repo, _ := initRPCTestGitRepo(t, "main")
	cfg := briefTestConfig(t, hostsConfig(), "repo")
	cfg.Repo = repo
	cfg.BaseBranch = "main"
	cfg.WorkerAgent = "pi"
	cfg.WorkerBackend = rpcBackend
	t.Setenv("FAKE_TASK", `[{"id":"rpc-b1","title":"Preview the brief","status":"open","labels":["next"]}]`)

	preview := previewWritesNothing(t, cfg, dir, []string{"rpc-b1"}, stateDir(), configDir(), repo)
	wt := filepath.Join(rpcDir("rpc-b1"), "worktree")
	for _, m := range []string{"PROFILE-MARKER", "STANDING-MARKER", "Worktree " + wt + " on branch tj/rpc-b1-preview-the-brief.", rpcTransportBrief} {
		if !strings.Contains(preview, m) {
			t.Errorf("preview lacks %q:\n%s", m, preview)
		}
	}
	if out, err := exec.Command("git", "-C", repo, "branch", "--list", "tj/rpc-b1-*").Output(); err != nil || len(bytes.TrimSpace(out)) != 0 {
		t.Fatalf("preview cut a branch: %q %v", out, err)
	}

	got := fakeRPCSupervisor(t)
	if _, err := dispatch(cfg, newHerdr(), "rpc-b1", DispatchOpts{By: "coordinator"}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	req := <-got
	if req.Op != "prompt" || !strings.HasPrefix(req.ID, "brief-") {
		t.Fatalf("dispatch sent %+v, want the brief prompt", req)
	}
	if req.Text != preview {
		t.Fatalf("preview differs from the brief dispatch sent\n--- preview\n%s\n--- sent\n%s", preview, req.Text)
	}
}

func TestBriefPreviewHypotheticalAndRefusals(t *testing.T) {
	dir := fakeRoleTools(t)
	cfg := briefTestConfig(t, hostsConfig(), "infra")
	cfg.Worktrees.Directory = "/home/u/worktrees"
	cfg.WorkerBackend = rpcBackend

	// A hypothetical task in a named repo and role: the repo's profile and
	// the role's brief, in that role's directory, without a task to read.
	_ = os.Remove(filepath.Join(dir, "tasks.log"))
	var out, errOut bytes.Buffer
	if err := briefCmd(cfg, (Tasks{}).Show, []string{"--repo", "infra", "--role", roleReviewer, "--title", "Check the cache", "--json"}, &out, &errOut); err != nil {
		t.Fatalf("brief --repo infra: %v", err)
	}
	var p briefPreview
	if err := json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	roleDirPath, _ := roleDir("infra-preview")
	if p.Task != "infra-preview" || p.Title != "Check the cache" || p.Repo != "infra" || p.Profile != "mine" || p.Role != roleReviewer || p.Backend != rpcBackend || p.Workdir != roleDirPath || p.Branch != "" {
		t.Fatalf("hypothetical preview = %+v", p)
	}
	for _, m := range []string{"reviewer worker (role: reviewer) for task infra-preview: Check the cache", "PROFILE-MARKER", "ROLE-MARKER", "Configured repository (read-only reference only — never edit, checkout, commit, or dirty it): /home/u/src/infra.", rpcTransportBrief} {
		if !strings.Contains(p.Brief, m) {
			t.Errorf("hypothetical brief lacks %q:\n%s", m, p.Brief)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "tasks.log")); err == nil {
		t.Errorf("a hypothetical preview read the task store:\n%s", b)
	}
	if _, err := os.Stat(roleDirPath); err == nil {
		t.Errorf("preview made the role dir %s", roleDirPath)
	}

	// The default repo's key needs no repo: label, and gets its profile.
	hyp := cfg.hypotheticalTask(briefPreviewOpts{Repo: "herdr-quartermaster"})
	if len(hyp.Labels) != 0 || hyp.Title != "Hypothetical task" {
		t.Errorf("default-repo hypothetical = %+v", hyp)
	}
	out.Reset()
	if err := briefCmd(cfg, (Tasks{}).Show, []string{"--repo", "herdr-quartermaster", "--backend", "herdr"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	// That repo isn't on this machine, so herdr would make the worktree, under
	// its default root.
	t.Setenv("HERDR_CONFIG_PATH", "")
	herdrDefault := filepath.Join(os.Getenv("HOME"), ".herdr", "worktrees", "herdr-quartermaster", "tj-herdr-quartermaster-preview-hypothetical-task")
	if !strings.Contains(out.String(), "Standing guidance for herdr-quartermaster (profile: default)") ||
		!strings.Contains(out.String(), "Worktree "+herdrDefault+" on branch") ||
		strings.Contains(out.String(), "Transport: native pi RPC") {
		t.Errorf("default-repo herdr preview:\n%s", out.String())
	}

	// What dispatch refuses, the preview refuses.
	t.Setenv("FAKE_TASK", `[{"id":"b-c","title":"Done","status":"closed"}]`)
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "usage: quartermaster brief"},
		{[]string{"b-c", "--repo", "infra"}, "usage: quartermaster brief"},
		{[]string{"--title", "x"}, "usage: quartermaster brief"},
		{[]string{"b-c"}, "b-c is closed"},
		{[]string{"--repo", "nosuch"}, "not in repos"},
		{[]string{"--repo", "infra", "--role", "nosuch"}, "nosuch"},
		{[]string{"--repo", "infra", "--backend", "carrier-pigeon"}, `unknown backend "carrier-pigeon"`},
		{[]string{"--repo", "infra", "--backend", rpcBackend, "--agent", "codex"}, "pi-rpc requires --agent pi"},
		{[]string{"--repo", "infra", "--agent", "nosuch"}, `unknown agent kind "nosuch"`},
	} {
		if err := briefCmd(cfg, (Tasks{}).Show, c.args, &out, &errOut); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("brief %v = %v, want %q", c.args, err, c.want)
		}
	}
}

// dispatchBackend is dispatch's routing, which the preview shares: an
// implicit pi-rpc yields to herdr for an agent that isn't pi.
func TestDispatchBackend(t *testing.T) {
	rpc, herdr := defaultConfig(), defaultConfig()
	rpc.WorkerBackend = rpcBackend
	claudeRole := EffectiveRole{Name: "r", Agent: "claude"}
	for _, c := range []struct {
		cfg      Config
		o        DispatchOpts
		role     EffectiveRole
		haveRole bool
		want     string
	}{
		{herdr, DispatchOpts{}, EffectiveRole{}, false, ""},
		{herdr, DispatchOpts{Backend: rpcBackend}, EffectiveRole{}, false, rpcBackend},
		{rpc, DispatchOpts{}, EffectiveRole{}, false, rpcBackend},
		{rpc, DispatchOpts{Kind: "pi"}, EffectiveRole{}, false, rpcBackend},
		{rpc, DispatchOpts{Kind: "claude"}, EffectiveRole{}, false, "herdr"},
		{rpc, DispatchOpts{}, claudeRole, true, "herdr"},
		{rpc, DispatchOpts{}, claudeRole, false, rpcBackend},
		{rpc, DispatchOpts{Backend: rpcBackend}, claudeRole, true, rpcBackend},
		{rpc, DispatchOpts{Backend: "herdr"}, EffectiveRole{}, false, "herdr"},
	} {
		if got := c.cfg.dispatchBackend(c.o, c.role, c.haveRole); got != c.want {
			t.Errorf("dispatchBackend(%s, %+v, %+v, %v) = %q, want %q", c.cfg.WorkerBackend, c.o, c.role, c.haveRole, got, c.want)
		}
	}
}

// The worktree in a brief is the one dispatch gives the worker: exactly
// where quartermaster makes it, herdr's layout under herdr's own root where
// herdr does (and said to be a prediction), and the worktree itself once it
// exists. What dispatch refuses here, the preview refuses.
func TestBriefPreviewWorktreePathIsDispatchs(t *testing.T) {
	dir := fakeRoleTools(t)
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(briefHerdr), 0o755); err != nil {
		t.Fatal(err)
	}
	cow := "#!/bin/sh\necho \"$*\" >> \"$LOG/coworktree.log\"\nexec git worktree \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git-coworktree"), []byte(cow), 0o755); err != nil {
		t.Fatal(err)
	}
	herdrRoot := fakeHerdrWorktreeRoot(t)
	base := t.TempDir()
	repo := filepath.Join(base, "my-app")
	initTempGitRepo(t, repo)
	// Quartermaster's root is behind a symlink and doesn't exist yet:
	// dispatch makes it, then resolves the link.
	if err := os.MkdirAll(filepath.Join(base, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	cfg := briefTestConfig(t, defaultConfig(), "my-app")
	cfg.Repo, cfg.BranchPrefix = repo, "tj/"
	cfg.Worktrees = WorktreesConfig{Cow: worktreeCowAuto, Directory: filepath.Join(base, "link", "wt")}
	roots := []string{stateDir(), configDir(), base, filepath.Dir(herdrRoot)}
	task := func(id string) {
		t.Setenv("FAKE_TASK", fmt.Sprintf(`[{"id":%q,"title":"Fix it","status":"open"}]`, id))
	}

	t.Run("git-coworktree makes it: exact", func(t *testing.T) {
		task("c-1")
		want := filepath.Join(realBase, "real", "wt", "my-app", "tj-c-1-fix-it")
		preview := previewWritesNothing(t, cfg, dir, []string{"c-1", "--agent", "codex"}, roots...)
		if p := briefJSON(t, cfg, "c-1", "--agent", "codex"); p.Workdir != want || p.Predicted {
			t.Fatalf("preview workdir = %q predicted=%v (%s), want %q exact", p.Workdir, p.Predicted, p.PredictedWhy, want)
		}
		if sent := dispatchedBrief(t, cfg, dir, "c-1", DispatchOpts{Kind: "codex", By: "coordinator"}); sent != preview {
			t.Fatalf("preview differs from the brief dispatch sent\n--- preview\n%s\n--- sent\n%s", preview, sent)
		}
		if len(logLines(t, dir, "coworktree")) != 1 {
			t.Fatalf("dispatch didn't make the worktree with git-coworktree: %v", logLines(t, dir, "coworktree"))
		}
		// Dispatched once, the worktree exists: the preview reads it back.
		again := previewWritesNothing(t, cfg, dir, []string{"c-1", "--agent", "codex"}, roots...)
		if again != preview {
			t.Fatalf("preview after dispatch differs\n--- before\n%s\n--- after\n%s", preview, again)
		}
	})

	t.Run("cow off: herdr makes it under its own root, a prediction", func(t *testing.T) {
		off := cfg
		off.Worktrees.Cow = worktreeCowOff
		task("c-2")
		want := filepath.Join(herdrRoot, "my-app", "tj-c-2-fix-it")
		preview := previewWritesNothing(t, off, dir, []string{"c-2", "--agent", "codex"}, roots...)
		if p := briefJSON(t, off, "c-2", "--agent", "codex"); p.Workdir != want || !p.Predicted || !strings.Contains(p.PredictedWhy, `worktrees.cow = "off"`) {
			t.Fatalf("preview workdir = %q predicted=%v (%s), want %q predicted", p.Workdir, p.Predicted, p.PredictedWhy, want)
		}
		var out, errOut bytes.Buffer
		if err := briefCmd(off, (Tasks{}).Show, []string{"c-2", "--agent", "codex"}, &out, &errOut); err != nil || !strings.Contains(errOut.String(), "is a prediction (herdr creates the worktree") {
			t.Fatalf("brief c-2 = %v, stderr %q: want the prediction named", err, errOut.String())
		}
		if sent := dispatchedBrief(t, off, dir, "c-2", DispatchOpts{Kind: "codex", By: "coordinator"}); sent != preview {
			t.Fatalf("preview differs from the brief dispatch sent\n--- preview\n%s\n--- sent\n%s", preview, sent)
		}
	})

	t.Run("a headless Claude worker's is quartermaster's, whatever cow says", func(t *testing.T) {
		hl := cfg
		hl.Worktrees.Cow = worktreeCowOff
		hl.HerdrWorkers.Workers = herdrWorkersHeadless
		task("c-3")
		p := briefJSON(t, hl, "c-3", "--agent", "claude")
		if want := filepath.Join(realBase, "real", "wt", "my-app", "tj-c-3-fix-it"); p.Workdir != want || p.Predicted || p.Agent != "claude" {
			t.Fatalf("headless preview = %q predicted=%v agent=%s, want %q exact", p.Workdir, p.Predicted, p.Agent, want)
		}
		if p := briefJSON(t, hl, "c-3", "--agent", "codex"); !p.Predicted {
			t.Fatalf("a codex worker gets a pane, so herdr picks: %+v", p)
		}
	})

	t.Run("cow always without git-coworktree is refused, as dispatch refuses it", func(t *testing.T) {
		always := cfg
		always.Worktrees.Cow = worktreeCowAlways
		stubCowLookPath(t, func(string) (string, error) { return "", exec.ErrNotFound })
		task("c-4")
		var out, errOut bytes.Buffer
		if err := briefCmd(always, (Tasks{}).Show, []string{"c-4", "--agent", "codex"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "git-coworktree not found") {
			t.Fatalf("preview = %v, want dispatch's refusal", err)
		}
		if _, err := dispatch(always, newHerdr(), "c-4", DispatchOpts{Kind: "codex", By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "git-coworktree not found") {
			t.Fatalf("dispatch = %v, want the same refusal", err)
		}
	})
}

// `quartermaster brief` through run(), startup included, writes nothing under
// HOME: not even the legacy directory move every other command makes first.
func TestBriefRunWritesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	for _, suffix := range []string{"CONFIG_DIR", "STATE_DIR"} {
		for _, n := range envNames(suffix) {
			t.Setenv(n, "")
		}
	}
	conf := filepath.Join(home, ".config", toolName, "config.toml")
	if err := os.MkdirAll(filepath.Dir(conf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conf, []byte("repo = \"/home/u/src/app\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(stateBase(), legacyNames[0])
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "intake.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := treeState(t, home)
	var runErr error
	out := captureStdout(t, func() { runErr = run([]string{"brief", "--repo", "app", "--role", roleReviewer}) })
	if runErr != nil {
		t.Fatalf("run brief: %v", runErr)
	}
	if !strings.Contains(out, "reviewer worker (role: reviewer) for task app-preview") {
		t.Fatalf("run brief printed:\n%s", out)
	}
	if after := treeState(t, home); !maps.Equal(before, after) {
		t.Fatalf("run brief wrote under HOME:\nbefore %v\nafter  %v", before, after)
	}
	// The fixture is one migrateDirs would move, so the check above isn't
	// passing for want of anything to move.
	if msgs := migrateDirs(); len(msgs) == 0 {
		t.Fatal("migrateDirs found nothing to move; the fixture tests nothing")
	}
}
