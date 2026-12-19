package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"
)

// A "plugin:<id>" source makes the view plugin-owned: herdr clears it itself
// when the plugin is unlinked, uninstalled or disabled, so it cannot outlive
// quartermaster the way herdr-projects' plain-source view did.
const (
	viewSource = "plugin:" + toolName
	viewLabel  = toolName
)

// legacyViewSources are cleared too: flatcircle's, kelpie's and shepherd's plugin views from
// before the renames, and a view set under a bare name by hand.
var legacyViewSources = func() []string {
	out := []string{toolName}
	for _, n := range legacyNames {
		out = append(out, "plugin:"+n, n)
	}
	return out
}()

// rpc is herdr's socket API: one JSON request per line, one response per line.
// Views have no CLI subcommand.
type rpc interface {
	Call(method string, params any) (json.RawMessage, error)
}

type socketRPC struct{ path string }

// herdrSocket is the socket of the herdr server this process runs under.
func herdrSocket() string {
	if p := os.Getenv("HERDR_SOCKET_PATH"); p != "" {
		return p
	}
	return defaultHerdrSocket()
}

// defaultHerdrSocket is the socket of herdr's default (unnamed) session.
func defaultHerdrSocket() string {
	return filepath.Join(configBase(), "herdr", "herdr.sock")
}

type herdrRPCError struct {
	method  string
	code    string
	message string
}

func (e *herdrRPCError) Error() string {
	return fmt.Sprintf("herdr %s: %s: %s", e.method, e.code, e.message)
}

func (s socketRPC) Call(method string, params any) (json.RawMessage, error) {
	return s.CallTimeout(10*time.Second, method, params)
}

func (s socketRPC) CallTimeout(timeout time.Duration, method string, params any) (json.RawMessage, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dialTimeout := min(5*time.Second, timeout)
	conn, err := net.DialTimeout("unix", s.path, dialTimeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if params == nil {
		params = map[string]any{}
	}
	req, err := json.Marshal(map[string]any{"id": toolName, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return nil, err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, &herdrRPCError{method: method, code: resp.Error.Code, message: resp.Error.Message}
	}
	return resp.Result, nil
}

// trySocketRPC invokes method directly on a local Herdr Unix socket. It
// returns handled=false when the socket is absent, not a socket, refuses the
// connection, or the running server does not recognize method, signaling the
// caller to fall back to the herdr CLI.
func trySocketRPC(path string, timeout time.Duration, method string, params any) (json.RawMessage, bool, error) {
	fi, err := os.Stat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return nil, false, nil
	}
	res, err := (socketRPC{path: path}).CallTimeout(timeout, method, params)
	if err == nil {
		return res, true, nil
	}
	var rpcErr *herdrRPCError
	if errors.As(err, &rpcErr) {
		if rpcErr.code == "unknown_method" || rpcErr.code == "method_not_found" {
			return nil, false, nil
		}
		return nil, true, err
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return nil, false, nil
	}
	return nil, true, err
}

type viewSort struct {
	Field any    `json:"field"`
	Order string `json:"order"`
}

type viewSpec struct {
	Source string     `json:"source"`
	Label  string     `json:"label"`
	Sort   []viewSort `json:"sort"`
}

// quartermasterView sorts threads by the ticker's sh_rank token ("<group>-<task>",
// needs you first). Herdr orders an agent without the token after every agent
// with it, so non-thread agents follow the threads and nothing is hidden. A
// view's sort replaces agent_panel_sort, so attention and recency come back as
// tie-breakers.
func quartermasterView() viewSpec {
	return viewSpec{
		Source: viewSource,
		Label:  viewLabel,
		Sort: []viewSort{
			{Field: map[string]string{"token": "sh_rank"}, Order: "asc"},
			{Field: "attention", Order: "desc"},
			{Field: "state_change_seq", Order: "desc"},
		},
	}
}

// setView installs quartermaster's view. Herdr holds a single view and a set
// replaces it, so calling this on every startup or configure is idempotent.
func setView(c rpc) error {
	_, err := c.Call("agent.view.set", quartermasterView())
	return err
}

// clearView removes quartermaster's view and leaves any other source's view alone.
func clearView(c rpc) error {
	for _, source := range append([]string{viewSource}, legacyViewSources...) {
		if _, err := c.Call("agent.view.clear", map[string]string{"source": source}); err != nil {
			return err
		}
	}
	return nil
}

// unconfigure removes everything quartermaster put into herdr: its view and the
// sidebar tokens on every agent pane.
func unconfigure(c rpc, agents func() ([]Agent, error), clearTokens func(pane string)) error {
	if err := clearView(c); err != nil {
		return err
	}
	list, err := agents()
	if err != nil {
		return err
	}
	for _, a := range list {
		clearTokens(a.PaneID)
	}
	return nil
}

// `quartermaster action`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it. It is herdr's plugin hook,
// never in the usage text; documented keeps it out of "More commands" too.
func init() {
	registerCommand(registeredCommand{Name: "action", documented: true, Run: func(env commandEnv, args []string) error {
		h := env.Herdr
		_, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		// Plugin actions: open one of this plugin's panes.
		if len(pos) != 1 {
			return fmt.Errorf("usage: quartermaster action board|digest")
		}
		return h.OpenPane(pos[0])
	}})
}

// `quartermaster startup`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it. It is herdr's plugin hook,
// never in the usage text; documented keeps it out of "More commands" too.
func init() {
	registerCommand(registeredCommand{Name: "startup", documented: true, Run: func(env commandEnv, args []string) error {
		cfg := env.Cfg
		_, _, _, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		// Herdr runs this when the plugin loads. Views don't survive a server
		// restart, so the view is set again here.
		if err := setView(socketRPC{herdrSocket()}); err != nil {
			fmt.Fprintln(os.Stderr, "quartermaster: agent view:", err)
		}
		return tickerStart(cfg)
	}})
}

// `quartermaster unconfigure`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "unconfigure", documented: true, Run: func(env commandEnv, args []string) error {
		h := env.Herdr
		_, _, _, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		if err := tickerStop(); err != nil {
			return err
		}
		if err := unconfigure(socketRPC{herdrSocket()}, h.Agents, h.ClearState); err != nil {
			return err
		}
		fmt.Println("agent view and sidebar tokens removed")
		return nil
	}})
}
