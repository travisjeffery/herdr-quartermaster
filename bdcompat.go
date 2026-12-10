package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// `quartermaster bd-compat` is what the shims/bd wrapper runs (shim.go)
// during the move to the Postgres store. Under the legacy backend it execs
// the real bd unchanged, so rollback is one environment variable. Under the
// Postgres store it serves the bd subcommands workers and hooks use
// directly against qm_core as qm_worker, emitting bd's Bead wire JSON, and
// refuses bd close (closing stays on `quartermaster close`) and bd's raw SQL,
// Dolt, and admin commands fail-closed.

func init() {
	registerCommand(registeredCommand{
		Name:  "bd-compat",
		Usage: "<bd args>   bd-compatible task commands on the configured store (what shims/bd runs)",
		Run: func(env commandEnv, args []string) error {
			return bdCompatCmd(liveBDCompatEnv(env), args)
		},
	})
}

// bdCompatEnv is taskEnv plus how to hand off to the real bd.
type bdCompatEnv struct {
	taskEnv
	// RealBD finds the real bd outside the shim directory.
	RealBD func() (string, error)
	// Replace runs the real bd in place of this process; it returns only on error.
	Replace func(path string, argv []string) error
}

func liveBDCompatEnv(env commandEnv) bdCompatEnv {
	return bdCompatEnv{
		taskEnv: liveTaskEnv(env),
		RealBD:  func() (string, error) { return realBinary("bd") },
		Replace: func(path string, argv []string) error { return syscall.Exec(path, argv, os.Environ()) },
	}
}

// bdRefused are bd subcommands bd-compat never serves under the Postgres
// store: closing bypasses the guarded gate, and the rest reach raw SQL, the
// Dolt database, or bulk administration.
var bdRefused = map[string]bool{
	"close": true, "delete": true, "sql": true, "dolt": true, "sync": true, "init": true,
	"gc": true, "compact": true, "migrate": true, "admin": true, "import": true,
	"export": true, "rename-prefix": true, "repair": true, "reset": true, "restore": true,
}

// bdGlobal adds bd's global flags; --db and --dir are deliberately absent,
// so a database path override is refused as an unknown flag.
func bdGlobal(s *flagSpec) *flagSpec {
	return s.flag("json", false, "--json").
		flag("readonly", false, "--readonly").
		flag("actor", true, "--actor").
		flag("quiet", false, "--quiet", "-q").
		flag("ignored", false, "--sandbox", "--no-daemon", "--no-auto-flush", "--no-auto-import", "--allow-stale")
}

func bdSpecFor(verb string) *flagSpec {
	var s *flagSpec
	switch verb {
	case "list", "search", "count", "blocked":
		s = filterSpec()
	case "ready":
		s = newFlagSpec().flag("limit", true, "--limit", "-n")
	case "create":
		s = createSpec()
	case "update":
		s = updateSpec()
	case "reopen":
		s = newFlagSpec().flag("reason", true, "--reason", "-r")
	case "dep":
		s = newFlagSpec().flag("type", true, "--type", "-t")
	case "remember":
		s = newFlagSpec().flag("key", true, "--key", "-k")
	default:
		s = newFlagSpec()
	}
	return bdGlobal(s)
}

// bdVerb is the first positional argument, skipping leading global flags.
func bdVerb(args []string) (string, []string) {
	takesValue := map[string]bool{"--actor": true}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "-") {
			if takesValue[a] {
				i++
			}
			continue
		}
		return a, append(append([]string{}, args[:i]...), args[i+1:]...)
	}
	return "", args
}

func bdCompatCmd(e bdCompatEnv, args []string) error {
	e.taskEnv = e.taskEnv.withDefaults()
	backend, err := e.Backend()
	if err != nil {
		return err
	}
	if backend == storeBackendLegacy {
		bin, err := e.RealBD()
		if err != nil {
			return err
		}
		return e.Replace(bin, append([]string{"bd"}, args...))
	}

	verb, rest := bdVerb(args)
	switch {
	case verb == "":
		return errors.New("bd-compat: a bd subcommand is required (show, list, ready, search, create, update, note, label, dep, remember, recall, memories, forget, prime, ...)")
	case verb == "close":
		return closeRefusal("bd close")
	case bdRefused[verb]:
		return fmt.Errorf("%w: bd %s is refused under the Postgres store (administration and raw SQL go through `quartermaster store`)", store.ErrUnauthorized, verb)
	}
	switch verb {
	case "show", "list", "ready", "search", "children", "blocked", "count", "create", "update",
		"assign", "unclaim", "reopen", "note", "label", "dep", "remember", "recall", "memories",
		"forget", "prime":
	default:
		return fmt.Errorf("bd %s is not supported by quartermaster bd-compat under the Postgres store", verb)
	}
	a, err := parseCLIArgs(rest, bdSpecFor(verb))
	if err != nil {
		return fmt.Errorf("bd %s: %w", verb, err)
	}
	actorFlag, _ := a.str("actor")
	actor := e.actor(actorFlag)
	ts, release, err := e.Open(e.Ctx, backend, actor)
	if err != nil {
		return err
	}
	defer release()
	out := e.Stdout
	if a.bools["quiet"] && !a.bools["json"] {
		out = io.Discard
	}
	r := taskRun{ctx: e.Ctx, ts: ts, out: out, json: a.bools["json"], bd: true, actor: actor, cfg: e.Cfg, readonly: a.bools["readonly"]}
	switch verb {
	case "show":
		return r.show(a)
	case "list":
		return r.list(a, "")
	case "search":
		if len(a.pos) == 0 {
			return errors.New("usage: bd search <query>")
		}
		q := strings.Join(a.pos, " ")
		a.pos = nil
		return r.list(a, q)
	case "ready":
		return r.ready(a)
	case "children":
		return r.children(a)
	case "blocked":
		return r.blocked(a)
	case "count":
		return r.count(a)
	case "create":
		return r.create(a)
	case "update":
		return r.update(a)
	case "assign":
		return r.assign(a)
	case "unclaim":
		return r.unclaim(a)
	case "reopen":
		return r.reopen(a)
	case "note":
		return r.note(a)
	case "label":
		return r.label(a)
	case "dep":
		return r.dep(a)
	case "remember":
		if len(a.pos) == 0 {
			return errors.New(`usage: bd remember "<insight>" [--key KEY]`)
		}
		value := strings.Join(a.pos, " ")
		key, _ := a.str("key")
		if strings.TrimSpace(key) == "" {
			key = memoryKeyFrom(value)
		}
		return r.remember(key, value)
	case "recall":
		if len(a.pos) != 1 {
			return errors.New("usage: bd recall <key>")
		}
		v, err := ts.RecallMemory(e.Ctx, a.pos[0])
		if err != nil {
			if r.json && errors.Is(err, store.ErrMemoryNotFound) {
				_ = r.writeJSON(map[string]any{"found": false, "key": a.pos[0], "value": ""})
			}
			return err
		}
		if r.json {
			return r.writeJSON(map[string]any{"found": true, "key": a.pos[0], "value": v})
		}
		_, err = fmt.Fprintln(out, strings.TrimSuffix(v, "\n"))
		return err
	case "memories":
		return r.memories()
	case "forget":
		if len(a.pos) != 1 {
			return errors.New("usage: bd forget <key>")
		}
		return r.forget(a.pos[0])
	case "prime":
		return r.prime("bd")
	}
	return nil
}

// memoryKeyFrom derives a memory key from the first words of value, the way
// bd remember does when no --key is given.
func memoryKeyFrom(value string) string {
	var words []string
	for _, w := range strings.Fields(strings.ToLower(value)) {
		var b strings.Builder
		for _, r := range w {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
			}
		}
		if b.Len() > 0 {
			words = append(words, b.String())
		}
		if len(words) == 8 {
			break
		}
	}
	key := strings.Join(words, "-")
	if len(key) > 60 {
		key = strings.TrimRight(key[:60], "-")
	}
	if key == "" {
		key = "memory"
	}
	return key
}
