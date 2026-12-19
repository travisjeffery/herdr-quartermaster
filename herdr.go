package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// source tags every sidebar token this tool writes, so clearing ours never
// touches another plugin's.
const source = toolName

type Agent struct {
	Name        string `json:"name"`
	Backend     string `json:"backend,omitempty"`
	Kind        string `json:"agent"`
	Status      string `json:"agent_status"`
	PaneID      string `json:"pane_id"`
	TabID       string `json:"tab_id"`
	WorkspaceID string `json:"workspace_id"`
	Cwd         string `json:"cwd"`
	Seq         int64  `json:"state_change_seq"`
	// Focused is herdr's view of the operator's current pane; the pane
	// reaper never closes a focused pane.
	Focused bool `json:"focused"`
	// Session is the conversation running in the pane, when herdr knows it.
	Session AgentSession `json:"agent_session"`
	// Host is the quartermaster host whose herdr server listed the agent.
	// Names and pane ids are only unique per server.
	Host string `json:"-"`
}

type Herdr struct {
	bin string
	// socket, when set, pins every call to that server instead of the one in
	// the environment.
	socket string
	// machine, when set, forwards every call to that herdr machine over SSH
	// (herdr --machine <label> ...); host is the quartermaster host it is.
	machine string
	host    string
}

func newHerdr() Herdr {
	bin := os.Getenv("HERDR_BIN_PATH")
	if bin == "" {
		bin = "herdr"
	}
	return Herdr{bin: bin}
}

// on returns h pinned to the herdr server at socket.
func (h Herdr) on(socket string) Herdr {
	h.socket = socket
	return h
}

// onMachine returns h forwarding every call to the herdr server on a saved
// machine. Herdr never falls back to local, so a call either reaches that
// server or fails. An empty label is the local server.
func (h Herdr) onMachine(label string) Herdr {
	h.machine = label
	return h
}

// hostName is the host this client talks to.
func (h Herdr) hostName() string {
	if h.host != "" {
		return h.host
	}
	if h.machine != "" {
		return h.machine
	}
	return localHost
}

// pinSocket rewrites env so herdr targets socket. HERDR_SESSION goes too: herdr
// resolves a session name to its own socket when HERDR_SOCKET_PATH is unset.
func pinSocket(env []string, socket string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, "HERDR_SOCKET_PATH=") || strings.HasPrefix(kv, "HERDR_SESSION=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "HERDR_SOCKET_PATH="+socket)
}

// herdrClientEnv is the environment of a herdr CLI process: ours less the
// coordinator layer variables, pinned to socket when it is set. A pane is
// never a layer by inheritance: a worker it runs serves none, and Layer 2
// and the desk session get theirs from the line typed into their own pane
// (layerEnvCommand). So nothing herdr could carry from its client into a
// pane or a server it starts names one.
func herdrClientEnv(env []string, socket string) []string {
	env = withoutLayerEnv(env)
	if socket != "" {
		env = pinSocket(env, socket)
	}
	return env
}

// output runs a herdr command and returns what it printed.
func (h Herdr) output(timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	argv := args
	if h.machine != "" {
		argv = append([]string{"--machine", h.machine}, args...)
	}
	cmd := exec.CommandContext(ctx, h.bin, argv...)
	cmd.Env = herdrClientEnv(os.Environ(), h.socket)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		where := ""
		if h.machine != "" {
			where = " on " + h.hostName()
		}
		return nil, fmt.Errorf("herdr %s%s: %v: %s", strings.Join(args[:min(2, len(args))], " "), where, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// call runs a herdr API command and returns its .result object.
func (h Herdr) call(timeout time.Duration, args ...string) (json.RawMessage, error) {
	out, err := h.output(timeout, args...)
	if err != nil {
		return nil, err
	}
	// Some commands (pane report-metadata) print nothing on success.
	if len(bytes.TrimSpace(out)) == 0 {
		return json.RawMessage("{}"), nil
	}
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return nil, fmt.Errorf("herdr %s: decoding: %w", strings.Join(args[:min(2, len(args))], " "), err)
	}
	return env.Result, nil
}

// directSocketPath returns the local Herdr Unix socket path when h should talk
// directly over JSON-RPC instead of spawning the CLI binary. Remote --machine
// calls and custom HERDR_BIN_PATH / non-default binary stubs always use CLI.
func (h Herdr) directSocketPath() string {
	if h.machine != "" {
		return ""
	}
	if h.bin != "" && h.bin != "herdr" {
		return ""
	}
	if os.Getenv("HERDR_BIN_PATH") != "" {
		return ""
	}
	if h.socket != "" {
		return h.socket
	}
	if p := os.Getenv("HERDR_SOCKET_PATH"); p != "" {
		return p
	}
	if sess := strings.TrimSpace(os.Getenv("HERDR_SESSION")); sess != "" {
		if filepath.Base(sess) != sess || sess == "." || sess == ".." {
			return ""
		}
		return filepath.Join(configBase(), "herdr", "sessions", sess, "herdr.sock")
	}
	return defaultHerdrSocket()
}

// callRPC routes local calls over the Herdr Unix socket when available and
// falls back to h.call(timeout, cliArgs...) for remote --machine calls, custom
// HERDR_BIN_PATH stubs, absent sockets, or unrecognized methods.
func (h Herdr) callRPC(timeout time.Duration, method string, params any, cliArgs ...string) (json.RawMessage, error) {
	if sock := h.directSocketPath(); sock != "" {
		if res, handled, err := trySocketRPC(sock, timeout, method, params); handled {
			return res, err
		}
	}
	return h.call(timeout, cliArgs...)
}

const callTimeout = 10 * time.Second

func (h Herdr) Agents() ([]Agent, error) {
	agents, _, err := h.observedAgents()
	return agents, err
}

// observedAgents keeps native workers usable during a Herdr outage, while
// reporting that absence from a partial list is not evidence of an exit.
func (h Herdr) observedAgents() ([]Agent, bool, error) {
	var native []Agent
	if h.hostName() == localHost {
		native = append(rpcAgents(), headlessWorkerAgents()...)
	}
	return h.agentsWithNative(native)
}

func (h Herdr) agentsWithNative(native []Agent) ([]Agent, bool, error) {
	res, err := h.callRPC(callTimeout, "agent.list", map[string]any{}, "agent", "list")
	if err != nil {
		if len(native) > 0 {
			return native, false, nil
		}
		return nil, false, err
	}
	var out struct {
		Agents []Agent `json:"agents"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, false, err
	}
	for i := range out.Agents {
		out.Agents[i].Host = h.hostName()
	}
	return append(out.Agents, native...), true, nil
}

type Opened struct {
	WorkspaceID string
	PaneID      string
	Path        string
}

func parseOpened(res json.RawMessage) (Opened, error) {
	var r struct {
		Workspace struct {
			ID       string `json:"workspace_id"`
			Worktree struct {
				Path string `json:"checkout_path"`
			} `json:"worktree"`
		} `json:"workspace"`
		Worktree struct {
			Path string `json:"path"`
		} `json:"worktree"`
		RootPane struct {
			ID string `json:"pane_id"`
		} `json:"root_pane"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return Opened{}, err
	}
	o := Opened{WorkspaceID: r.Workspace.ID, PaneID: r.RootPane.ID, Path: r.Worktree.Path}
	if o.Path == "" {
		o.Path = r.Workspace.Worktree.Path
	}
	if o.PaneID == "" {
		return o, fmt.Errorf("herdr returned no root pane")
	}
	return o, nil
}

func focusFlag(focus bool) string {
	if focus {
		return "--focus"
	}
	return "--no-focus"
}

func (h Herdr) WorktreeCreate(repo, branch, base, label string, focus bool) (Opened, error) {
	res, err := h.call(60*time.Second, "worktree", "create", "--cwd", repo, "--branch", branch, "--base", base, "--label", label, focusFlag(focus))
	if err != nil {
		return Opened{}, err
	}
	return parseOpened(res)
}

func (h Herdr) WorktreeOpen(repo, branch, label string, focus bool) (Opened, error) {
	res, err := h.call(60*time.Second, "worktree", "open", "--cwd", repo, "--branch", branch, "--label", label, focusFlag(focus))
	if err != nil {
		return Opened{}, err
	}
	return parseOpened(res)
}

// WorktreeOpenPath opens an existing Git worktree at an exact checkout path.
// Herdr's `worktree open` treats --path and --branch as mutually exclusive.
func (h Herdr) WorktreeOpenPath(repo, path, label string, focus bool) (Opened, error) {
	res, err := h.call(60*time.Second, "worktree", "open", "--cwd", repo, "--path", path, "--label", label, focusFlag(focus))
	if err != nil {
		return Opened{}, err
	}
	return parseOpened(res)
}

// WorktreeRemove removes a workspace's worktree checkout. herdr refuses one
// with modified or untracked files unless force is set.
func (h Herdr) WorktreeRemove(workspace string, force bool) error {
	args := []string{"worktree", "remove", "--workspace", workspace}
	if force {
		args = append(args, "--force")
	}
	_, err := h.call(30*time.Second, args...)
	return err
}

type Worktree struct {
	Branch      string `json:"branch"`
	Path        string `json:"path"`
	Linked      bool   `json:"is_linked_worktree"`
	Prunable    bool   `json:"is_prunable"`
	WorkspaceID string `json:"open_workspace_id"`
}

func (h Herdr) Worktrees(repo string) ([]Worktree, error) {
	params := map[string]any{}
	if repo != "" {
		params["cwd"] = repo
	}
	res, err := h.callRPC(callTimeout, "worktree.list", params, "worktree", "list", "--cwd", repo)
	if err != nil {
		return nil, err
	}
	var out struct {
		Worktrees []Worktree `json:"worktrees"`
	}
	return out.Worktrees, json.Unmarshal(res, &out)
}

type Workspace struct {
	ID          string `json:"workspace_id"`
	Label       string `json:"label"`
	HasWorktree bool   `json:"-"`
}

func (h Herdr) Workspaces() ([]Workspace, error) {
	res, err := h.callRPC(callTimeout, "workspace.list", map[string]any{}, "workspace", "list")
	if err != nil {
		return nil, err
	}
	var out struct {
		Workspaces []struct {
			ID       string          `json:"workspace_id"`
			Label    string          `json:"label"`
			Worktree json.RawMessage `json:"worktree"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, err
	}
	ws := make([]Workspace, 0, len(out.Workspaces))
	for _, w := range out.Workspaces {
		wt := bytes.TrimSpace(w.Worktree)
		ws = append(ws, Workspace{
			ID:          w.ID,
			Label:       w.Label,
			HasWorktree: len(wt) > 0 && string(wt) != "null",
		})
	}
	return ws, nil
}

func (h Herdr) WorkspaceClose(workspace string) error {
	_, err := h.callRPC(callTimeout, "workspace.close", map[string]any{"workspace_id": workspace}, "workspace", "close", workspace)
	return err
}

func (h Herdr) WorkspaceCreate(cwd, label string, focus bool) (Opened, error) {
	res, err := h.call(callTimeout, "workspace", "create", "--cwd", cwd, "--label", label, focusFlag(focus))
	if err != nil {
		return Opened{}, err
	}
	return parseOpened(res)
}

// WorkspaceLabel is the label of a workspace.
func (h Herdr) WorkspaceLabel(workspace string) (string, error) {
	res, err := h.callRPC(callTimeout, "workspace.get", map[string]any{"workspace_id": workspace}, "workspace", "get", workspace)
	if err != nil {
		return "", err
	}
	var out struct {
		Workspace struct {
			Label string `json:"label"`
		} `json:"workspace"`
	}
	return out.Workspace.Label, json.Unmarshal(res, &out)
}

func (h Herdr) WorkspaceRename(workspace, label string) error {
	_, err := h.callRPC(callTimeout, "workspace.rename", map[string]any{"workspace_id": workspace, "label": label}, "workspace", "rename", workspace, label)
	return err
}

// TabCreate opens a tab in workspace and returns its root pane.
func (h Herdr) TabCreate(workspace, cwd, label string, focus bool) (string, error) {
	res, err := h.call(callTimeout, "tab", "create", "--workspace", workspace, "--cwd", cwd, "--label", label, focusFlag(focus))
	if err != nil {
		return "", err
	}
	var r struct {
		RootPane struct {
			ID string `json:"pane_id"`
		} `json:"root_pane"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return "", err
	}
	if r.RootPane.ID == "" {
		return "", fmt.Errorf("herdr tab create returned no root pane")
	}
	return r.RootPane.ID, nil
}

func (h Herdr) TabRename(tab, label string) error {
	_, err := h.callRPC(callTimeout, "tab.rename", map[string]any{"tab_id": tab, "label": label}, "tab", "rename", tab, label)
	return err
}

// Run types a command into a pane's shell and presses Enter.
func (h Herdr) Run(pane, command string) error {
	_, err := h.call(10*time.Second, "pane", "run", pane, command)
	return err
}

// AgentStart starts an agent in a pane; agentArgs go to the agent's own CLI.
func (h Herdr) AgentStart(name, kind, pane string, agentArgs ...string) error {
	args := []string{"agent", "start", name, "--kind", kind, "--pane", pane, "--timeout", "30000"}
	if len(agentArgs) > 0 {
		args = append(append(args, "--"), agentArgs...)
	}
	_, err := h.call(40*time.Second, args...)
	return err
}

// ForegroundArgv is the argv of each process in a pane's foreground group:
// for an idle agent, the agent itself.
func (h Herdr) ForegroundArgv(pane string) ([][]string, error) {
	params := map[string]any{}
	if pane != "" {
		params["pane_id"] = pane
	}
	res, err := h.callRPC(callTimeout, "pane.process_info", params, "pane", "process-info", "--pane", pane)
	if err != nil {
		return nil, err
	}
	var out struct {
		Info struct {
			Procs []struct {
				Argv []string `json:"argv"`
			} `json:"foreground_processes"`
		} `json:"process_info"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, err
	}
	var argv [][]string
	for _, p := range out.Info.Procs {
		argv = append(argv, p.Argv)
	}
	return argv, nil
}

type Pane struct {
	ID    string `json:"pane_id"`
	Agent string `json:"agent"`
	Cwd   string `json:"cwd"`
}

func (h Herdr) Panes(workspace string) ([]Pane, error) {
	params := map[string]any{}
	if workspace != "" {
		params["workspace_id"] = workspace
	}
	res, err := h.callRPC(callTimeout, "pane.list", params, "pane", "list", "--workspace", workspace)
	if err != nil {
		return nil, err
	}
	var out struct {
		Panes []Pane `json:"panes"`
	}
	return out.Panes, json.Unmarshal(res, &out)
}

func (h Herdr) Prompt(target, text string) error {
	if h.hostName() == localHost {
		gate, err := adoptionAdmission(false)
		if err != nil {
			return err
		}
		defer gate.Close()
	}
	if h.hostName() == localHost && adoptionHeldAgent(Agent{PaneID: target, Name: target}) {
		return fmt.Errorf("worker reserved for migration; no legacy prompt sent")
	}
	if id, ok := rpcAgentID(target); ok {
		_, err := rpcTell(id, text)
		return err
	}
	if h.hostName() == localHost {
		// A worker without a pane (workers.go).
		if handled, err := promptHeadlessWorker(target, text); handled {
			return err
		}
	}
	_, err := h.callRPC(callTimeout, "agent.prompt", map[string]any{"target": target, "text": text}, "agent", "prompt", target, text)
	return err
}

// Read is the last lines of what an agent's pane shows, as plain text.
func (h Herdr) Read(target string, lines int, timeout time.Duration) (string, error) {
	if id, ok := rpcAgentID(target); ok {
		return rpcRead(id, lines)
	}
	if sock := h.directSocketPath(); sock != "" {
		params := map[string]any{
			"target": target,
			"source": "visible",
			"format": "text",
		}
		if lines >= 0 {
			params["lines"] = lines
		}
		if res, handled, err := trySocketRPC(sock, timeout, "agent.read", params); handled {
			if err != nil {
				return "", err
			}
			var out struct {
				Read struct {
					Text string `json:"text"`
				} `json:"read"`
			}
			if err := json.Unmarshal(res, &out); err != nil {
				return "", fmt.Errorf("herdr agent.read: decoding: %w", err)
			}
			return out.Read.Text, nil
		}
	}
	out, err := h.output(timeout, "agent", "read", target, "--source", "visible", "--lines", strconv.Itoa(lines), "--format", "text")
	return string(out), err
}

// SendKeys presses keys in an agent's pane: names such as enter, down and esc,
// or literal characters.
func (h Herdr) SendKeys(target string, keys ...string) error {
	if _, ok := rpcAgentID(target); ok {
		return fmt.Errorf("native RPC workers have no terminal; use rpc cancel/stop")
	}
	if keys == nil {
		keys = []string{}
	}
	_, err := h.callRPC(callTimeout, "agent.send_keys", map[string]any{"target": target, "keys": keys}, append([]string{"agent", "send-keys", target}, keys...)...)
	return err
}

func (h Herdr) Rename(pane, name string) error {
	_, err := h.callRPC(callTimeout, "agent.rename", map[string]any{"target": pane, "name": name}, "agent", "rename", pane, name)
	return err
}

func (h Herdr) Focus(target string) error {
	if _, ok := rpcAgentID(target); ok {
		return fmt.Errorf("native RPC workers have no terminal; use rpc output/events")
	}
	_, err := h.callRPC(callTimeout, "agent.focus", map[string]any{"target": target}, "agent", "focus", target)
	return err
}

// Notify reports submission errors, not evidence that a human saw the alert.
func (h Herdr) Notify(title, body string) error {
	_, err := h.callRPC(callTimeout, "notification.show", map[string]any{"title": title, "body": body}, "notification", "show", title, "--body", body)
	return err
}

// ReportState sets this tool's sidebar tokens on a pane. A TTL makes stale rows
// disappear on their own if the ticker dies.
func (h Herdr) ReportState(pane string, tokens map[string]string, ttl time.Duration) error {
	if _, ok := rpcAgentID(pane); ok {
		return nil
	}
	args := []string{"pane", "report-metadata", pane, "--source", source, "--ttl-ms", strconv.FormatInt(ttl.Milliseconds(), 10)}
	for k, v := range tokens {
		args = append(args, "--token", k+"="+v)
	}
	params := map[string]any{
		"pane_id": pane,
		"source":  source,
		"tokens":  tokens,
	}
	if ms := ttl.Milliseconds(); ms > 0 {
		params["ttl_ms"] = ms
	}
	_, err := h.callRPC(callTimeout, "pane.report_metadata", params, args...)
	return err
}

func (h Herdr) ClearState(pane string) {
	if _, ok := rpcAgentID(pane); ok {
		return
	}
	for _, src := range append([]string{source}, legacyNames...) {
		params := map[string]any{
			"pane_id": pane,
			"source":  src,
			"tokens":  map[string]any{"sh_state": nil, "sh_rank": nil, "sh_title": nil},
		}
		_, _ = h.callRPC(callTimeout, "pane.report_metadata", params, "pane", "report-metadata", pane, "--source", src, "--clear-token", "sh_state", "--clear-token", "sh_rank", "--clear-token", "sh_title")
	}
}

func (h Herdr) OpenPane(entrypoint string) error {
	_, err := h.call(callTimeout, "plugin", "pane", "open", "--plugin", source, "--entrypoint", entrypoint)
	return err
}

// agentName maps a task id onto herdr's agent-name alphabet
// [a-z][a-z0-9_-]{0,31}: the dot of a sub-task becomes a dash.
func agentName(taskID string) string {
	return strings.ReplaceAll(strings.ToLower(taskID), ".", "-")
}
