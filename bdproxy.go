package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// bd-proxy is the forced command behind a worker host's Beads key on the
// desktop (docs/design/worker-hosts.md §5):
//
//	command="quartermaster bd-proxy --host server",restrict ssh-ed25519 AAAA… qm-beads@server
//
// The host's bd shim sends its arguments, each single-quoted, as the SSH
// command; sshd hands them over in SSH_ORIGINAL_COMMAND. bd-proxy splits them
// without a shell, refuses anything but an allowlisted bd subcommand and the
// flags that would point bd at another database, and runs the request against
// the configured store. Under the Postgres store backend it serves the request
// through `quartermaster bd-compat` as qm_worker (ignoring --bd and never
// setting BEADS_DIR or exec'ing legacy bd); under the legacy backend it pins
// BEADS_DIR to the configured beads_dir and execs bd, so stdin, stdout and the
// exit code pass straight through. The host name comes from the key line,
// never the request.

// bdProxyCommands are the bd subcommands a worker may run: reading and
// updating issues, notes, labels, dependencies and memories. "close" is
// unconditionally excluded so beads close only through the guarded close gate.
// Everything else (close, dolt, sync, init, config, flatten, gc, sql, delete,
// edit, ...) is refused.
var bdProxyCommands = []string{
	"assign", "blocked", "children", "comment", "comments", "count",
	"create", "defer", "dep", "duplicate", "forget", "graph", "heartbeat",
	"help", "history", "label", "link", "list", "memories", "note", "ping",
	"prime", "priority", "q", "query", "ready", "recall", "remember", "reopen",
	"search", "show", "stale", "status", "statuses", "supersede", "tag",
	"types", "unclaim", "undefer", "update", "version",
}

// bdProxyGlobals are the global flags allowed ahead of the subcommand; any
// other flag there is refused.
var bdProxyGlobals = []string{"--json", "-q", "--quiet", "-v", "--verbose", "--no-color", "--readonly", "--sandbox"}

// bdProxyDenied are bd's persistent flags that would leave the pinned
// database or write files on the desktop. Persistent flags parse anywhere on
// the command line, so they are refused anywhere before a "--".
var bdProxyDenied = []string{
	"--db", "--database", "--directory", "--global", "--dolt-auto-commit",
	"--cpu-profile", "--mem-profile", "--ignore-schema-skew",
}

var hostNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// bdRequest is what the proxy decided to run.
type bdRequest struct {
	Command string   // the bd subcommand
	Actor   string   // --actor as sent, else the host
	Argv    []string // bd's arguments, without the program name
}

// planBD checks a request's words and returns the bd invocation for it. An
// optional leading "bd" is dropped; a request without --actor acts as host.
func planBD(host string, words []string) (bdRequest, error) {
	if len(words) > 0 && words[0] == "bd" {
		words = words[1:]
	}
	var req bdRequest
	i := 0
	for ; i < len(words) && strings.HasPrefix(words[i], "-"); i++ {
		w := words[i]
		switch {
		case w == "--actor":
			if i+1 >= len(words) {
				return req, errors.New("--actor needs a value")
			}
			i++
			req.Actor = words[i]
		case strings.HasPrefix(w, "--actor="):
			req.Actor = strings.TrimPrefix(w, "--actor=")
		case slices.Contains(bdProxyGlobals, w):
		default:
			return req, fmt.Errorf("flag %s is not allowed before the subcommand", w)
		}
	}
	if i == len(words) {
		return req, errors.New("no bd subcommand")
	}
	req.Command = words[i]
	if !slices.Contains(bdProxyCommands, req.Command) {
		return req, fmt.Errorf("bd %s is not allowed through the proxy", req.Command)
	}
	for _, w := range words[i+1:] {
		if w == "--" {
			break
		}
		if f := deniedFlag(w); f != "" {
			return req, fmt.Errorf("flag %s is not allowed through the proxy", f)
		}
		if w == "--actor" || strings.HasPrefix(w, "--actor=") {
			return req, errors.New("--actor goes before the subcommand")
		}
	}
	if req.Actor == "" {
		req.Actor = host
	}
	// --actor is re-added in one place so the logged actor is the one bd uses.
	req.Argv = append([]string{"--actor", req.Actor}, dropActor(words[:i])...)
	req.Argv = append(req.Argv, words[i:]...)
	return req, nil
}

// dropActor removes --actor and its value from the global flags.
func dropActor(globals []string) []string {
	var out []string
	for i := 0; i < len(globals); i++ {
		switch {
		case globals[i] == "--actor":
			i++
		case strings.HasPrefix(globals[i], "--actor="):
		default:
			out = append(out, globals[i])
		}
	}
	return out
}

// deniedFlag is the denied persistent flag w sets, "" if none. -C (the short
// --directory) counts inside a cluster of short flags such as -qC/tmp. Words
// are checked without knowing which are flag values, so a value that looks
// like one of these flags is refused too: failing closed is the point.
func deniedFlag(w string) string {
	if name, ok := strings.CutPrefix(w, "--"); ok {
		name, _, _ = strings.Cut(name, "=")
		if slices.Contains(bdProxyDenied, "--"+name) {
			return "--" + name
		}
		return ""
	}
	if strings.HasPrefix(w, "-") && strings.Contains(w, "C") {
		return "-C"
	}
	return ""
}

// splitCommand splits an SSH command into words the way a POSIX shell would
// for quoting alone: single quotes, double quotes and backslashes. Nothing is
// expanded, so characters a shell would act on are refused unquoted (and $
// and ` inside double quotes) rather than passed on with a different meaning.
func splitCommand(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("unterminated single quote")
			}
			cur.WriteString(s[i+1 : i+1+end])
			i += end + 1
			inWord = true
		case c == '"':
			inWord = true
			for i++; ; i++ {
				if i >= len(s) {
					return nil, errors.New("unterminated double quote")
				}
				d := s[i]
				if d == '"' {
					break
				}
				if d == '$' || d == '`' {
					return nil, fmt.Errorf("%c is not allowed in double quotes", d)
				}
				if d == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`\n", s[i+1]) >= 0 {
					i++
					if s[i] == '\n' {
						continue
					}
					d = s[i]
				}
				cur.WriteByte(d)
			}
		case c == '\\':
			if i+1 >= len(s) {
				return nil, errors.New("trailing backslash")
			}
			i++
			if s[i] != '\n' {
				cur.WriteByte(s[i])
				inWord = true
			}
		case strings.IndexByte("$`;|&<>(){}*?[]~#!", c) >= 0:
			return nil, fmt.Errorf("unquoted %c is not allowed", c)
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}

// bdProxyEnv is environ with every BEADS_ variable replaced by the pinned
// database and the request's actor.
func bdProxyEnv(environ []string, beadsDir, actor string) []string {
	env := slices.DeleteFunc(slices.Clone(environ), func(kv string) bool { return strings.HasPrefix(kv, "BEADS_") })
	return append(env, "BEADS_DIR="+beadsDir, "BEADS_ACTOR="+actor)
}

func bdProxyLog() string { return filepath.Join(stateDir(), "bd-proxy.log") }

// logBDProxy appends one line per request: when, which host, the actor, the
// subcommand and the verdict. Arguments are not logged; notes can be long.
func logBDProxy(host string, req bdRequest, verdict string) {
	f, err := os.OpenFile(bdProxyLog(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s host=%s actor=%q cmd=%q %s\n", time.Now().UTC().Format(time.RFC3339), host, req.Actor, req.Command, verdict)
}

// bdProxyPostgresGetenv wraps base so every BEADS_* variable is hidden except
// BEADS_ACTOR, ensuring the Postgres compat path never observes BEADS_DIR or
// competing legacy database overrides.
func bdProxyPostgresGetenv(base func(string) string, actor string) func(string) string {
	if base == nil {
		base = os.Getenv
	}
	return func(key string) string {
		if key == "BEADS_ACTOR" {
			return actor
		}
		if strings.HasPrefix(key, "BEADS_") {
			return ""
		}
		return base(key)
	}
}

// bdProxyRuntime holds side-effecting hooks for bdProxy so unit tests can
// verify backend routing without replacing the test process via syscall.Exec.
type bdProxyRuntime struct {
	getenv   func(string) string
	stdout   io.Writer
	stderr   io.Writer
	execBD   func(host, bdPath, beadsDir string, req bdRequest) error
	openTask func(ctx context.Context, cfg Config, getenv func(string) string, backend, actor string) (store.TaskStore, func(), error)
}

// bdProxy runs as the forced command: quartermaster bd-proxy --host <name>
// [--bd <path>]. Under the legacy backend it returns only on refusal or
// failure; otherwise bd replaces it. Under the Postgres store backend it runs
// the request through `quartermaster bd-compat` without exec'ing legacy bd.
func bdProxy(cfg Config, args []string) error {
	return bdProxyWith(cfg, args, bdProxyRuntime{})
}

func bdProxyWith(cfg Config, args []string, rt bdProxyRuntime) error {
	if rt.getenv == nil {
		rt.getenv = os.Getenv
	}
	if rt.stdout == nil {
		rt.stdout = os.Stdout
	}
	if rt.stderr == nil {
		rt.stderr = os.Stderr
	}
	if rt.execBD == nil {
		rt.execBD = execBD
	}

	fs := flag.NewFlagSet("bd-proxy", flag.ContinueOnError)
	host := fs.String("host", "", "the worker host this key belongs to (from authorized_keys)")
	bdPath := fs.String("bd", "", "legacy bd binary (default: bd on PATH; ignored under the Postgres store)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !hostNameRE.MatchString(*host) {
		return fmt.Errorf("bd-proxy: --host %q is not a host name", *host)
	}
	backend, err := cfg.resolvedStoreBackend(rt.getenv)
	if err != nil {
		return fmt.Errorf("bd-proxy: %w", err)
	}
	if backend == storeBackendLegacy && cfg.BeadsDir == "" {
		return errors.New("bd-proxy: no beads_dir configured")
	}
	words, err := splitCommand(rt.getenv("SSH_ORIGINAL_COMMAND"))
	if err == nil {
		var req bdRequest
		req, err = planBD(*host, words)
		if err == nil {
			switch backend {
			case storeBackendPG:
				return runBDProxyCompat(*host, cfg, rt, req)
			case storeBackendLegacy:
				return rt.execBD(*host, *bdPath, cfg.BeadsDir, req)
			default:
				return fmt.Errorf("bd-proxy: unsupported store backend %q", backend)
			}
		}
		logBDProxy(*host, req, "denied: "+err.Error())
	} else {
		logBDProxy(*host, bdRequest{}, "denied: "+err.Error())
	}
	return fmt.Errorf("bd-proxy: %w", err)
}

func bdProxyCompatEnv(host string, cfg Config, rt bdProxyRuntime, actor string) bdCompatEnv {
	pgCfg := cfg
	pgCfg.BeadsDir = ""
	getenv := bdProxyPostgresGetenv(rt.getenv, actor)
	env := liveBDCompatEnv(commandEnv{
		Cfg:    pgCfg,
		Stdout: rt.stdout,
		Stderr: rt.stderr,
		Getenv: getenv,
	})
	env.Backend = func() (string, error) { return storeBackendPG, nil }
	env.User = func() (string, error) { return host, nil }
	env.RealBD = func() (string, error) {
		return "", errors.New("legacy bd is disabled under the Postgres store")
	}
	env.Replace = func(string, []string) error {
		return errors.New("legacy bd exec is disabled under the Postgres store")
	}
	if rt.openTask != nil {
		env.Open = func(ctx context.Context, backend, openActor string) (store.TaskStore, func(), error) {
			return rt.openTask(ctx, pgCfg, getenv, backend, openActor)
		}
	}
	return env
}

func runBDProxyCompat(host string, cfg Config, rt bdProxyRuntime, req bdRequest) error {
	logBDProxy(host, req, "allowed")
	env := bdProxyCompatEnv(host, cfg, rt, req.Actor)
	if err := bdCompatCmd(env, req.Argv); err != nil {
		return fmt.Errorf("bd-proxy: %w", err)
	}
	return nil
}

func execBD(host, bdPath, beadsDir string, req bdRequest) error {
	if bdPath == "" {
		p, err := exec.LookPath("bd")
		if err != nil {
			logBDProxy(host, req, "failed: bd not on PATH")
			return errors.New("bd-proxy: bd is not on PATH; pass --bd in the authorized_keys command")
		}
		bdPath = p
	}
	logBDProxy(host, req, "allowed")
	env := bdProxyEnv(os.Environ(), beadsDir, req.Actor)
	if err := syscall.Exec(bdPath, append([]string{"bd"}, req.Argv...), env); err != nil {
		logBDProxy(host, req, "failed: "+err.Error())
		return fmt.Errorf("bd-proxy: exec %s: %w", bdPath, err)
	}
	return nil
}
