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
// can read the brief dispatch sent, and opens worktrees at $FAKE_WT_PATH.
const briefHerdr = `#!/bin/sh
echo "$*" >> "$LOG/herdr.log"
case "$1 $2" in
"agent prompt") printf '%s' "$4" > "$LOG/prompt.txt"; echo '{"result":{}}' ;;
"agent list") echo '{"result":{"agents":[]}}' ;;
"worktree create"|"worktree open") echo "{\"result\":{\"workspace\":{\"workspace_id\":\"w9\"},\"worktree\":{\"path\":\"$FAKE_WT_PATH\"},\"root_pane\":{\"pane_id\":\"w9:p1\"}}}" ;;
"workspace create") echo '{"result":{"workspace":{"workspace_id":"w5"},"root_pane":{"pane_id":"w5:p1"}}}' ;;
*) echo '{"result":{}}' ;;
esac
`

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
	cfg.Worktrees.Directory = "/home/u/worktrees"
	for _, c := range []struct {
		name, id, title, role, wantDir string
		markers                        []string
	}{
		{"implementer in a worktree", "b-9", "Ship it", "", "/home/u/worktrees/herdr-quartermaster/tj-b-9-ship-it", []string{"PROFILE-MARKER", "STANDING-MARKER", "Stop lines.", "Worktree /home/u/worktrees/herdr-quartermaster/tj-b-9-ship-it on branch tj/b-9-ship-it."}},
		{"reviewer in its role dir", "b-8", "Review it", roleReviewer, "", []string{"PROFILE-MARKER", "STANDING-MARKER", "ROLE-MARKER", "role: reviewer"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("FAKE_TASK", fmt.Sprintf(`[{"id":%q,"title":%q,"status":"open"}]`, c.id, c.title))
			t.Setenv("FAKE_WT_PATH", c.wantDir)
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
			_ = os.Remove(filepath.Join(dir, "prompt.txt"))
			if _, err := dispatch(cfg, newHerdr(), c.id, DispatchOpts{Kind: "codex", Role: c.role, By: "coordinator"}); err != nil {
				t.Fatalf("dispatch: %v", err)
			}
			sent, err := os.ReadFile(filepath.Join(dir, "prompt.txt"))
			if err != nil {
				t.Fatalf("dispatch sent no brief: %v", err)
			}
			if string(sent) != preview {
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
	if !strings.Contains(out.String(), "Standing guidance for herdr-quartermaster (profile: default)") ||
		!strings.Contains(out.String(), "Worktree /home/u/worktrees/herdr-quartermaster/tj-herdr-quartermaster-preview-hypothetical-task on branch") ||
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
