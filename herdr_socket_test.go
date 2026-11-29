package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeHerdrSocketServer struct {
	path string
	ln   net.Listener

	mu   sync.Mutex
	reqs []fakeHerdrRPCReq
}

type fakeHerdrRPCReq struct {
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
}

func startFakeHerdrSocket(t *testing.T, handler func(method string, params map[string]any) (any, *struct {
	Code    string `json:"code"`
	Message string `json:"message"`
})) *fakeHerdrSocketServer {
	t.Helper()
	path := socketPath(t)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeHerdrSocketServer{path: path, ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req struct {
					ID     string         `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if err := json.Unmarshal(line, &req); err != nil {
					return
				}
				s.mu.Lock()
				s.reqs = append(s.reqs, fakeHerdrRPCReq{Method: req.Method, Params: req.Params})
				s.mu.Unlock()
				res, rpcErr := handler(req.Method, req.Params)
				out := map[string]any{"id": req.ID}
				if rpcErr != nil {
					out["error"] = rpcErr
				} else {
					out["result"] = res
				}
				b, _ := json.Marshal(out)
				_, _ = c.Write(append(b, '\n'))
			}(conn)
		}
	}()
	return s
}

func (s *fakeHerdrSocketServer) methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.reqs))
	for _, r := range s.reqs {
		out = append(out, r.Method)
	}
	return out
}

func TestHerdrLocalDirectSocketRPCs(t *testing.T) {
	srv := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}) {
		switch method {
		case "agent.list":
			return map[string]any{"agents": []map[string]any{{"name": "task-1", "agent": "pi", "agent_status": "idle", "pane_id": "w1:p1", "workspace_id": "w1"}}}, nil
		case "worktree.list":
			return map[string]any{"worktrees": []map[string]any{{"branch": "topic/a", "path": "/repo/wt", "is_linked_worktree": true, "open_workspace_id": "w1"}}}, nil
		case "workspace.list":
			return map[string]any{"workspaces": []map[string]any{{"workspace_id": "w1", "label": "task-1", "worktree": map[string]any{"checkout_path": "/repo/wt"}}}}, nil
		case "workspace.get":
			return map[string]any{"workspace": map[string]any{"label": "task-1"}}, nil
		case "pane.list":
			return map[string]any{"panes": []map[string]any{{"pane_id": "w1:p1", "agent": "pi", "cwd": "/repo/wt"}}}, nil
		case "pane.process_info":
			return map[string]any{"process_info": map[string]any{"foreground_processes": []map[string]any{{"argv": []string{"pi", "--approve"}}}}}, nil
		case "agent.read":
			return map[string]any{"read": map[string]any{"text": "hello screen\n"}}, nil
		case "pane.report_metadata", "notification.show", "agent.rename", "agent.focus", "agent.send_keys", "workspace.rename", "workspace.close", "tab.rename":
			return map[string]any{}, nil
		default:
			return nil, &struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}{Code: "unknown_method", Message: "unknown " + method}
		}
	})

	// Put a failing `herdr` binary first on PATH so any accidental subprocess
	// spawn fails the test immediately.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte("#!/bin/sh\necho 'CLI should not run' >&2; exit 99\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HERDR_BIN_PATH", "")

	h := newHerdr().on(srv.path)

	agents, err := h.Agents()
	if err != nil || len(agents) != 1 || agents[0].Name != "task-1" || agents[0].Host != localHost {
		t.Fatalf("Agents = %+v, err=%v", agents, err)
	}
	wts, err := h.Worktrees("/repo")
	if err != nil || len(wts) != 1 || wts[0].Branch != "topic/a" {
		t.Fatalf("Worktrees = %+v, err=%v", wts, err)
	}
	ws, err := h.Workspaces()
	if err != nil || len(ws) != 1 || !ws[0].HasWorktree {
		t.Fatalf("Workspaces = %+v, err=%v", ws, err)
	}
	lbl, err := h.WorkspaceLabel("w1")
	if err != nil || lbl != "task-1" {
		t.Fatalf("WorkspaceLabel = %q, err=%v", lbl, err)
	}
	panes, err := h.Panes("w1")
	if err != nil || len(panes) != 1 || panes[0].ID != "w1:p1" {
		t.Fatalf("Panes = %+v, err=%v", panes, err)
	}
	argv, err := h.ForegroundArgv("w1:p1")
	if err != nil || len(argv) != 1 || !slices.Equal(argv[0], []string{"pi", "--approve"}) {
		t.Fatalf("ForegroundArgv = %+v, err=%v", argv, err)
	}
	screenText, err := h.Read("task-1", 40, 2*time.Second)
	if err != nil || screenText != "hello screen\n" {
		t.Fatalf("Read = %q, err=%v", screenText, err)
	}
	if err := h.Notify("Title", "Body"); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if err := h.ReportState("w1:p1", map[string]string{"sh_state": "working", "sh_rank": "7-task-1"}, 60*time.Second); err != nil {
		t.Fatalf("ReportState: %v", err)
	}
	h.ClearState("w1:p1")
	if err := h.Rename("w1:p1", "task-1"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if err := h.Focus("task-1"); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	if err := h.SendKeys("task-1", "1", "enter"); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}
	if err := h.WorkspaceRename("w1", "new-label"); err != nil {
		t.Fatalf("WorkspaceRename: %v", err)
	}
	if err := h.TabRename("w1:t1", "tab-label"); err != nil {
		t.Fatalf("TabRename: %v", err)
	}
	if err := h.WorkspaceClose("w1"); err != nil {
		t.Fatalf("WorkspaceClose: %v", err)
	}

	gotMethods := srv.methods()
	for _, want := range []string{"agent.list", "worktree.list", "workspace.list", "workspace.get", "pane.list", "pane.process_info", "agent.read", "notification.show", "pane.report_metadata", "agent.rename", "agent.focus", "agent.send_keys", "workspace.rename", "tab.rename", "workspace.close"} {
		if !slices.Contains(gotMethods, want) {
			t.Errorf("missing expected RPC method %q in %v", want, gotMethods)
		}
	}
}

func TestHerdrDirectSocketFallbacksAndErrors(t *testing.T) {
	cliLog := filepath.Join(t.TempDir(), "cli.log")
	binDir := t.TempDir()
	fakeBin := filepath.Join(binDir, "herdr")
	script := `#!/bin/sh
echo "$*" >> ` + shellQuote(cliLog) + `
echo '{"result":{"agents":[{"name":"from-cli","pane_id":"w9:p1"}]}}'
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	srv := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}) {
		switch method {
		case "workspace.get":
			return nil, &struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}{Code: "workspace_not_found", Message: "missing workspace"}
		case "agent.list":
			return nil, &struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}{Code: "unknown_method", Message: "not supported"}
		default:
			return map[string]any{}, nil
		}
	})

	// 1. Live server RPC error (non-unknown_method) returns directly without CLI fallback.
	if _, err := newHerdr().on(srv.path).WorkspaceLabel("w-missing"); err == nil || !strings.Contains(err.Error(), "workspace_not_found") {
		t.Fatalf("WorkspaceLabel err = %v, want workspace_not_found", err)
	}
	if _, err := os.Stat(cliLog); !os.IsNotExist(err) {
		t.Fatal("real RPC error should not trigger CLI fallback")
	}

	// 2. unknown_method falls back to CLI for forward/backward compatibility.
	agents, err := newHerdr().on(srv.path).Agents()
	if err != nil || len(agents) != 1 || agents[0].Name != "from-cli" {
		t.Fatalf("unknown_method fallback = %+v, err=%v", agents, err)
	}

	// 3. Remote --machine always uses CLI even if a local socket is set.
	if _, err := newHerdr().on(srv.path).onMachine("remote-box").Agents(); err != nil {
		t.Fatalf("remote Agents: %v", err)
	}
	raw, _ := os.ReadFile(cliLog)
	if !strings.Contains(string(raw), "--machine remote-box agent list") {
		t.Fatalf("remote call did not run via CLI:\n%s", string(raw))
	}

	// 4. Custom HERDR_BIN_PATH bypasses direct socket.
	t.Setenv("HERDR_BIN_PATH", fakeBin)
	if got := newHerdr().on(srv.path).directSocketPath(); got != "" {
		t.Fatalf("HERDR_BIN_PATH should bypass direct socket, got %q", got)
	}
}
