package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

// `quartermaster login`: what is a login, and how one command is treated.

const loginUsage = `Usage:
  quartermaster login [list] [--json]                  the switch, defaults, built-in recognisers, [[logins]] entries and helpers
  quartermaster login check <command|name> [--json]    how a RUN: command (or an entry) is treated and why; runs its verify
                                                       (quote the command, or put it after --)
`

// LoginDefaults are the effective [login] settings.
type LoginDefaults struct {
	Class      int      `json:"class"`
	RetryHours int      `json:"retry_hours"`
	Mode       string   `json:"mode"`
	Vault      string   `json:"vault,omitempty"`
	Hosts      []string `json:"hosts,omitempty"`
	Browser    []string `json:"browser,omitempty"`
}

// LoginRecognizerSummary is a built-in recogniser in `login list`.
type LoginRecognizerSummary struct {
	Name     string `json:"name"`
	Forms    string `json:"forms"`
	Verify   string `json:"verify"`
	NoVerify string `json:"no_verify,omitempty"`
}

// LoginEntrySummary is a [[logins]] entry in `login list`.
type LoginEntrySummary struct {
	Name    string `json:"name"`
	Run     string `json:"run"`
	Enabled bool   `json:"enabled"`
	// Overrides is the built-in recogniser the entry overrides, if any.
	Overrides string `json:"overrides,omitempty"`
}

// LoginHelperSummary is a login command with a helper or a backoff.
type LoginHelperSummary struct {
	Key       string    `json:"key"`
	Command   string    `json:"command"`
	Helper    string    `json:"helper,omitempty"`
	Blocked   bool      `json:"blocked,omitempty"`
	RetryAt   time.Time `json:"retry_at,omitzero"`
	LastError string    `json:"last_error,omitempty"`
}

// LoginList is `quartermaster login list`.
type LoginList struct {
	Enabled     bool                     `json:"enabled"`
	Defaults    LoginDefaults            `json:"defaults"`
	Recognizers []LoginRecognizerSummary `json:"recognizers"`
	Entries     []LoginEntrySummary      `json:"entries"`
	Helpers     []LoginHelperSummary     `json:"helpers"`
}

// LoginCheck is `quartermaster login check`.
type LoginCheck struct {
	Command  string   `json:"command"`
	Enabled  bool     `json:"enabled"`
	Login    bool     `json:"login"`
	Why      string   `json:"why"`
	Source   string   `json:"source,omitempty"`
	Key      string   `json:"key,omitempty"`
	Class    int      `json:"class,omitempty"`
	Role     string   `json:"role,omitempty"`
	Mode     string   `json:"mode,omitempty"`
	Vault    string   `json:"vault,omitempty"`
	Hosts    []string `json:"hosts,omitempty"`
	Browser  []string `json:"browser,omitempty"`
	Verify   []string `json:"verify,omitempty"`
	Verified *bool    `json:"verified,omitempty"`
	Error    string   `json:"error,omitempty"`
}

func loginCmd(cfg Config, env LoginEnv, args []string, out io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "help", "-h", "--help":
			fmt.Fprint(out, loginUsage)
			return nil
		case "list":
			return loginListCmd(cfg, args[1:], out)
		case "check":
			return loginCheckCmd(cfg, env, args[1:], out)
		}
		if !strings.HasPrefix(args[0], "-") {
			return fmt.Errorf("unknown login command %q\n\n%s", args[0], strings.TrimSpace(loginUsage))
		}
	}
	return loginListCmd(cfg, args, out)
}

func loginFlags(name string, args []string) (bool, []string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return false, nil, fmt.Errorf("%v\n\n%s", err, strings.TrimSpace(loginUsage))
	}
	return *asJSON, pos, nil
}

func writeLoginJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func loginDefaultsOf(cfg Config) LoginDefaults {
	g := cfg.Login
	d := LoginDefaults{Class: loginDefaultClass, RetryHours: loginDefaultRetryHours, Mode: loginModeAuto, Hosts: g.Hosts, Browser: g.Browser}
	if g.Class != nil {
		d.Class = *g.Class
	}
	if g.RetryHours != nil {
		d.RetryHours = *g.RetryHours
	}
	if g.Passkey != nil {
		d.Mode = *g.Passkey
	}
	if g.Vault != nil {
		d.Vault = *g.Vault
	}
	return d
}

func loginListOf(cfg Config) (LoginList, error) {
	l := LoginList{Enabled: cfg.Login.Enabled, Defaults: loginDefaultsOf(cfg), Recognizers: []LoginRecognizerSummary{}, Entries: []LoginEntrySummary{}, Helpers: []LoginHelperSummary{}}
	for _, r := range loginRecognizers {
		v := "none"
		if r.verify != nil {
			v = strings.Join(r.verify(map[string]string{}, nil), " ")
		}
		l.Recognizers = append(l.Recognizers, LoginRecognizerSummary{Name: r.Name, Forms: r.Forms, Verify: v, NoVerify: r.NoVerify})
	}
	for _, e := range cfg.Logins {
		s := LoginEntrySummary{Name: e.Name, Run: normalizeRun(e.Run), Enabled: e.Enabled == nil || *e.Enabled}
		if m, why := recognizeLogin(e.Run); why == "" {
			s.Overrides = m.Recognizer
		}
		l.Entries = append(l.Entries, s)
	}
	if !cfg.Login.Enabled {
		return l, nil
	}
	st, err := loadLoginState()
	if err != nil {
		return l, err
	}
	for key, es := range st.Logins {
		l.Helpers = append(l.Helpers, LoginHelperSummary{Key: key, Command: es.Command, Helper: es.Helper, Blocked: es.Blocked, RetryAt: es.RetryAt, LastError: es.LastError})
	}
	sort.Slice(l.Helpers, func(i, j int) bool { return l.Helpers[i].Key < l.Helpers[j].Key })
	return l, nil
}

func loginListCmd(cfg Config, args []string, out io.Writer) error {
	asJSON, pos, err := loginFlags("login list", args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("unexpected argument %q\n\n%s", pos[0], strings.TrimSpace(loginUsage))
	}
	l, err := loginListOf(cfg)
	if err != nil {
		return err
	}
	if asJSON {
		return writeLoginJSON(out, l)
	}
	if !l.Enabled {
		fmt.Fprintln(out, "logins: off ([login] enabled = false): every RUN: stays with the operator")
	} else {
		fmt.Fprintln(out, "logins: on")
	}
	d := l.Defaults
	hosts, browser := "any the flow leads to", "the helper role's own browser tools"
	if len(d.Hosts) > 0 {
		hosts = strings.Join(d.Hosts, ", ")
	}
	if len(d.Browser) > 0 {
		browser = strings.Join(d.Browser, " ")
	}
	fmt.Fprintf(out, "defaults: class %d, retry_hours %d, %s, hosts %s, browser %s\n\n", d.Class, d.RetryHours, loginModeText(d.Mode, d.Vault), hosts, browser)
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "BUILT-IN\tFORMS\tVERIFY")
	for _, r := range l.Recognizers {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", r.Name, r.Forms, r.Verify)
	}
	_ = tw.Flush()
	if len(l.Entries) > 0 {
		fmt.Fprintln(out)
		tw = tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "ENTRY\tRUN\tSTATE")
		for _, e := range l.Entries {
			state := "custom"
			if e.Overrides != "" {
				state = "overrides " + e.Overrides
			}
			if !e.Enabled {
				state += ", enabled = false (stays with the operator)"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\n", e.Name, e.Run, state)
		}
		_ = tw.Flush()
	}
	for _, h := range l.Helpers {
		state := "helper " + h.Helper
		switch {
		case h.Helper != "" && h.Blocked:
			state += " blocked"
		case h.Helper == "":
			state = "no attempt before " + h.RetryAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(out, "%s  %s: %s\n", h.Key, h.Command, state)
	}
	return nil
}

func loginCheckCmd(cfg Config, env LoginEnv, args []string, out io.Writer) error {
	// The command's own flags are not ours: only --json is, and "--" ends
	// it.
	asJSON, pos := false, []string(nil)
	for i, a := range args {
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if a == "--json" {
			asJSON = true
			continue
		}
		pos = append(pos, a)
	}
	if len(pos) == 0 {
		return fmt.Errorf("usage: quartermaster login check <command|name> [--json]")
	}
	cmd := strings.Join(pos, " ")
	if len(pos) == 1 {
		if e, ok := cfg.loginNamed(pos[0]); ok {
			cmd = e.Run
		}
	}
	res := LoginCheck{Command: normalizeRun(cmd), Enabled: cfg.Login.Enabled, Browser: cfg.Login.Browser}
	r, ok, why := cfg.resolveLogin(cmd)
	res.Login = ok
	var verr error
	if ok {
		res.Why = "a login (" + r.Source() + ")"
		if !res.Enabled {
			res.Why += ", but [login] enabled = false, so it stays with the operator"
		}
		res.Source, res.Key, res.Class, res.Role, res.Mode, res.Vault, res.Hosts, res.Verify = r.Source(), r.Key, r.Class, r.Role, r.Mode, r.Vault, r.Hosts, r.Verify
		if len(r.Verify) > 0 && env.verify != nil {
			verr = env.verify(r.Verify)
			v := verr == nil
			res.Verified = &v
			if verr != nil {
				res.Error = verr.Error()
			}
		}
	} else {
		res.Why = "not a login: " + why
	}
	if asJSON {
		if err := writeLoginJSON(out, res); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(out, "%s\n  %s\n", res.Command, res.Why)
		if ok {
			hosts, browser := "any the flow leads to", "the helper role's own browser tools ([login] browser unset)"
			if len(r.Hosts) > 0 {
				hosts = strings.Join(r.Hosts, ", ")
			}
			if len(cfg.Login.Browser) > 0 {
				browser = strings.Join(cfg.Login.Browser, " ")
			}
			fmt.Fprintf(out, "  class:   %d (checked against each waiting task's level)\n  role:    %s\n  mode:    %s\n  hosts:   %s\n  browser: %s\n", r.Class, r.Role, loginModeText(r.Mode, r.Vault), hosts, browser)
			switch {
			case len(r.Verify) == 0:
				fmt.Fprintln(out, "  verify:  none; never assumed signed in, success is the command's own exit status")
			case res.Verified == nil:
				fmt.Fprintf(out, "  verify:  %s (not run)\n", strings.Join(r.Verify, " "))
			case *res.Verified:
				fmt.Fprintf(out, "  verify:  %s: signed in\n", strings.Join(r.Verify, " "))
			default:
				fmt.Fprintf(out, "  verify:  %s: not signed in (%s)\n", strings.Join(r.Verify, " "), res.Error)
			}
		}
	}
	if verr != nil {
		return fmt.Errorf("login %s: %w", res.Command, verr)
	}
	return nil
}

// `quartermaster login`, documented in main.go's usage text.
func init() {
	registerCommand(registeredCommand{Name: "login", documented: true, Run: func(env commandEnv, args []string) error {
		return loginCmd(env.Cfg, LoginEnv{verify: runLoginVerify}, args, env.Stdout)
	}})
}
