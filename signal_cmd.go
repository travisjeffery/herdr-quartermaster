package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"golang.org/x/term"
)

// `quartermaster signal` and `quartermaster lease` (lease_cmd.go): the CLI
// binding of signals and leases, registered through the command registry.
// Both print the protocol object with --json, and exit with the catalog's
// status on a protocol error (lease_held is 12).

func init() {
	registerCommand(registeredCommand{
		Name:  "signal",
		Usage: "emit|get|list|wait ...   named facts workers wait on (quartermaster signal help)",
		Run:   func(env commandEnv, args []string) error { return signalCmd(liveCoordCmdEnv(env), args) },
	})
}

// coordCmdEnv is what the signal and lease commands run with. Tests build
// one with fakes; the live one reads tasks and reaches workers as `watch`
// does.
type coordCmdEnv struct {
	Cfg    Config
	Watch  WatchEnv
	Getenv func(string) string
	Stdout io.Writer
	TTY    *bool // whether stdin is a terminal, recorded on the actor
}

func liveCoordCmdEnv(env commandEnv) coordCmdEnv {
	var tty *bool
	if f, ok := env.Stdin.(*os.File); ok {
		v := term.IsTerminal(int(f.Fd()))
		tty = &v
	}
	return coordCmdEnv{
		Cfg:    env.Cfg,
		Watch:  liveWatchEnv(env.Cfg, env.Herdr.on(env.Cfg.coordSocket())),
		Getenv: env.Getenv,
		Stdout: env.Stdout,
		TTY:    tty,
	}
}

func (e coordCmdEnv) now() time.Time { return e.Watch.now().UTC() }

func (e coordCmdEnv) getenv(k string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(k)
}

// actor stamps the caller from its environment and --by claim.
func (e coordCmdEnv) actor(by string) qmpActor {
	return qmpLocalActor(e.Cfg, e.getenv, by, qmpViaCLI, e.TTY)
}

// coordTask is the task a signal or lease step acts for: --task, or the
// worker's own task. A worker acts only for its own task, and so does a
// worker's process that claims to be the operator (--by human): the task
// its launcher set is what it is, whatever it says. action says what the
// step does ("emit a signal"), for the refusals.
func (e coordCmdEnv) coordTask(flagTask string, a qmpActor, action string) (string, error) {
	own := ""
	switch {
	case a.Kind == qmpKindWorker:
		own = a.Task
	case a.Kind == qmpKindOperator && a.Attestation.Layer == "":
		own = workerTaskEnv(e.getenv)
	}
	task := strings.TrimSpace(flagTask)
	if task == "" {
		task = own
	}
	if task == "" {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": compatTaskKey},
			"name the task to %s for with --task <task> (a worker's own task is the default)", action)
	}
	if err := checkCoordTask(compatTaskKey, task); err != nil {
		return "", err
	}
	if own != "" && task != own {
		return "", qmpErr(qmpNotAuthorized, map[string]any{compatTaskKey: task, compatScopeOwnTask: own},
			"a worker may %s only for its own task (%s), not for %s", action, own, task)
	}
	return task, nil
}

// coordFlags is a subcommand's flag set; --json and --by are on every one.
type coordFlags struct {
	*flag.FlagSet
	json *bool
	by   *string
}

func newCoordFlags(name string) coordFlags {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return coordFlags{
		FlagSet: fs,
		json:    fs.Bool("json", false, "print the protocol object as JSON"),
		by:      fs.String("by", "", "who is acting (the default is read from the environment)"),
	}
}

// parse parses args, a malformed one being invalid_request.
func (f coordFlags) parse(args []string) ([]string, error) {
	pos, err := interspersed(f.FlagSet, args)
	if err != nil {
		return nil, qmpErr(qmpInvalidRequest, nil, "%s: %v", f.Name(), err)
	}
	return pos, nil
}

// coordFail is how a subcommand ends on err: the protocol envelope on
// stdout with --json, the catalog's exit status either way.
func coordFail(e coordCmdEnv, args []string, asJSON *bool, err error) error {
	j := slices.Contains(args, "--json") || slices.Contains(args, "--json=true")
	if asJSON != nil && *asJSON {
		j = true
	}
	return qmpExit(err, j, e.Stdout)
}

func printJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}

// plainText renders English from another agent for a terminal: one line,
// with control and format characters removed.
func plainText(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
	return shortTitle(s, max)
}

// splitValues reads --value: repeated, comma-separated, deduplicated and
// sorted, each checked.
func splitValues(raw []string) ([]string, error) {
	var out []string
	for _, r := range raw {
		for v := range strings.SplitSeq(r, ",") {
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			if err := checkSignalWord("value", v); err != nil {
				return nil, err
			}
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

const signalUsage = `usage:
  quartermaster signal emit <name> <value> [--task B] [--evidence URL|commit:SHA]... [--note TEXT] [--key K] [--json]
  quartermaster signal get <task>/<name> [--history] [--json]
  quartermaster signal list [--task B] [--json]
  quartermaster signal wait <task>/<name> [--value V[,V...]] [--task B] [--expires D] [--json]

A signal is a named fact on a task ("task-11/deploy is verified"), set by
that task's worker: --task defaults to $QUARTERMASTER_TASK, and a worker
emits only for its own task. Its latest value wins; its history is kept.
Names and values are lowercase words ([a-z][a-z0-9_.-]*).

wait registers a watch that wakes B's worker once, when it is next at rest,
after the signal is set to one of the values (any value without --value);
if it already holds one of them, wait says so and registers nothing.

A signal is an observation, never authority: it approves nothing, and the
next step still runs its own autonomy check.
`

func signalCmd(e coordCmdEnv, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprint(e.Stdout, signalUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "emit":
		return signalEmitCmd(e, rest)
	case "get":
		return signalGetCmd(e, rest)
	case "list":
		return signalListCmd(e, rest)
	case "wait":
		return signalWaitCmd(e, rest)
	}
	return coordFail(e, rest, nil, qmpErr(qmpInvalidRequest, map[string]any{"subcommand": sub},
		"unknown signal subcommand %q (emit, get, list or wait)", sub))
}

// signalOut is an emitted signal as printed.
type signalOut struct {
	signalRecord
	Deduped bool `json:"deduped,omitempty"`
}

// signalOutExtra is what signalOut adds to signalRecord.
type signalOutExtra struct {
	Deduped bool `json:"deduped,omitempty"`
}

// MarshalJSON writes the record's members, then deduped: the record's own
// MarshalJSON would otherwise hide deduped.
func (v signalOut) MarshalJSON() ([]byte, error) {
	return compatjson.Merge(v.signalRecord, signalOutExtra{v.Deduped})
}

func (v *signalOut) UnmarshalJSON(data []byte) error {
	var extra signalOutExtra
	if err := json.Unmarshal(data, &extra); err != nil {
		return err
	}
	if err := json.Unmarshal(data, &v.signalRecord); err != nil {
		return err
	}
	v.Deduped = extra.Deduped
	return nil
}

func signalEmitCmd(e coordCmdEnv, args []string) error {
	f := newCoordFlags("signal emit")
	task := taskFlag(f.FlagSet, "the task the signal is on (default $QUARTERMASTER_TASK)")
	var evidence stringSliceFlag
	f.Var(&evidence, "evidence", "an http(s) URL or commit:<sha> a reader can check (repeatable)")
	note := f.String("note", "", "one line of English for a reader")
	key := f.String("key", "", "idempotency key")
	pos, err := f.parse(args)
	if err == nil && len(pos) != 2 {
		err = qmpErr(qmpInvalidRequest, nil, "usage: quartermaster signal emit <name> <value> [--task B] [--evidence URL]... [--note T] [--key K]")
	}
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	actor := e.actor(*f.by)
	b, err := e.coordTask(*task, actor, "emit a signal")
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	var evs []signalEvidence
	for _, raw := range evidence {
		ev, err := parseSignalEvidence(raw)
		if err != nil {
			return coordFail(e, args, f.json, err)
		}
		evs = append(evs, ev)
	}
	req := signalEmitRequest{V: qmpVersion, Task: b, Name: pos[0], Value: pos[1], Source: signalAsserted, Evidence: evs, Note: *note, Key: *key}
	rec, deduped, err := emitSignal(req, &actor, e.now())
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	if *f.json {
		return printJSON(e.Stdout, signalOut{rec, deduped})
	}
	line := fmt.Sprintf("%s = %s (%s, seq %d)", rec.Addr(), rec.Value, rec.ID, rec.Seq)
	if deduped {
		line += fmt.Sprintf("; key %s already set it, nothing changed", *key)
	}
	_, err = fmt.Fprintln(e.Stdout, line)
	return err
}

// signalLine is one signal for a terminal.
func signalLine(s signalRecord) string {
	return fmt.Sprintf("%s = %s  seq %d  %s  %s  %s", s.Addr(), s.Value, s.Seq, signalByText(s), s.At.UTC().Format(time.RFC3339), s.ID)
}

func signalGetCmd(e coordCmdEnv, args []string) error {
	f := newCoordFlags("signal get")
	history := f.Bool("history", false, "every value, oldest first")
	pos, err := f.parse(args)
	if err == nil && len(pos) != 1 {
		err = qmpErr(qmpInvalidRequest, nil, "usage: quartermaster signal get <task>/<name> [--history] [--json]")
	}
	var task, name string
	if err == nil {
		task, name, err = parseSignalAddr(pos[0])
	}
	var hist []signalRecord
	if err == nil {
		hist, err = readSignalHistory(task, name)
	}
	if err == nil && len(hist) == 0 {
		err = qmpErr(qmpNotFound, map[string]any{"signal": task + "/" + name}, "%s/%s has never been set", task, name)
	}
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	if *f.json {
		if *history {
			return printJSON(e.Stdout, map[string]any{"v": qmpVersion, "signal": task + "/" + name, "history": hist})
		}
		return printJSON(e.Stdout, hist[len(hist)-1])
	}
	if !*history {
		hist = hist[len(hist)-1:]
	}
	for _, s := range hist {
		if _, err := fmt.Fprintln(e.Stdout, signalLine(s)); err != nil {
			return err
		}
		for _, ev := range s.Evidence {
			fmt.Fprintf(e.Stdout, "  evidence: %s %s%s\n", ev.Kind, plainText(ev.URL, signalURLMax), ev.SHA)
		}
		if s.Note != "" {
			fmt.Fprintf(e.Stdout, "  note: %s\n", plainText(s.Note, signalNoteMax))
		}
	}
	return nil
}

func signalListCmd(e coordCmdEnv, args []string) error {
	f := newCoordFlags("signal list")
	task := taskFlag(f.FlagSet, "only this task's signals")
	pos, err := f.parse(args)
	if err == nil && len(pos) != 0 {
		err = qmpErr(qmpInvalidRequest, nil, "usage: quartermaster signal list [--task B] [--json]")
	}
	if err == nil && *task != "" {
		err = checkCoordTask(compatTaskKey, *task)
	}
	var sigs []signalRecord
	if err == nil {
		sigs, err = listSignals(*task)
	}
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	if *f.json {
		if sigs == nil {
			sigs = []signalRecord{}
		}
		return printJSON(e.Stdout, map[string]any{"v": qmpVersion, "signals": sigs})
	}
	if len(sigs) == 0 {
		_, err := fmt.Fprintln(e.Stdout, "no signals")
		return err
	}
	for _, s := range sigs {
		if _, err := fmt.Fprintln(e.Stdout, signalLine(s)); err != nil {
			return err
		}
	}
	return nil
}

// signalWaitOut is what `signal wait` did: satisfied (the signal already
// holds a value waited for) or waiting (a watch will wake the waiter).
type signalWaitOut struct {
	V        int           `json:"v"`
	State    string        `json:"state"`
	Signal   string        `json:"signal"`
	Values   []string      `json:"values,omitempty"`
	Waiter   string        `json:"waiter"`
	Watch    string        `json:"watch,omitempty"`
	Existing bool          `json:"existing,omitempty"`
	Current  *signalRecord `json:"current"`
}

func signalWaitCmd(e coordCmdEnv, args []string) error {
	f := newCoordFlags("signal wait")
	var rawValues stringSliceFlag
	f.Var(&rawValues, "value", "a value to wait for (repeatable, or comma-separated); any value when absent")
	waiterFlag := taskFlag(f.FlagSet, "the task whose worker is woken (default $QUARTERMASTER_TASK)")
	expires := f.String("expires", "", "give up waiting after this long (e.g. 4h, 2d)")
	pos, err := f.parse(args)
	if err == nil && len(pos) != 1 {
		err = qmpErr(qmpInvalidRequest, nil, "usage: quartermaster signal wait <task>/<name> [--value V[,V]] [--task B] [--expires D]")
	}
	var task, name string
	if err == nil {
		task, name, err = parseSignalAddr(pos[0])
	}
	var values []string
	if err == nil {
		values, err = splitValues(rawValues)
	}
	var waiter string
	if err == nil {
		waiter, err = e.coordTask(*waiterFlag, e.actor(*f.by), "wait on a signal")
	}
	var expiresAt *time.Time
	if err == nil && *expires != "" {
		d, perr := parseWatchDuration(*expires)
		if perr != nil {
			err = qmpErr(qmpInvalidRequest, map[string]any{"field": "expires"}, "--expires: %v", perr)
		} else {
			t := e.now().Add(d)
			expiresAt = &t
		}
	}
	var cur *signalRecord
	if err == nil {
		cur, err = latestSignal(task, name)
	}
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	out := signalWaitOut{V: qmpVersion, Signal: task + "/" + name, Values: values, Waiter: waiter, Current: cur}
	if cur != nil && len(values) > 0 && slices.Contains(values, cur.Value) {
		out.State = "satisfied"
		if *f.json {
			return printJSON(e.Stdout, out)
		}
		_, err := fmt.Fprintf(e.Stdout, "%s is already %s (%s, seq %d); nothing to wait for\n", out.Signal, cur.Value, cur.ID, cur.Seq)
		return err
	}
	p := SignalWatchParams{Task: task, Name: name, Values: values}
	if cur != nil {
		p.AfterSeq = cur.Seq
	}
	w, existing, err := addLocalWatch(e.Cfg, e.Watch, Watch{Task: waiter, Kind: WatchKindSignal, Params: WatchParams{Signal: &p}, ExpiresAt: expiresAt},
		func(x Watch) bool {
			s := x.Params.Signal
			return s != nil && s.Task == p.Task && s.Name == p.Name && slices.Equal(s.Values, p.Values)
		},
		// Waiting again waits from now: a value set before this wait,
		// which the wait just found does not hold, wakes nobody.
		func(x *Watch) bool {
			if x.Params.Signal.AfterSeq >= p.AfterSeq {
				return false
			}
			x.Params.Signal.AfterSeq = p.AfterSeq
			return true
		})
	if err != nil {
		return coordFail(e, args, f.json, coordWatchErr(waiter, err))
	}
	out.State, out.Watch, out.Existing = "waiting", w.ID, existing
	if *f.json {
		return printJSON(e.Stdout, out)
	}
	what := "set"
	if len(values) > 0 {
		what = "set to " + strings.Join(values, " or ")
	}
	verb := "waiting"
	if existing {
		verb = "already waiting"
	}
	_, err = fmt.Fprintf(e.Stdout, "%s: %s's worker is woken once, at rest, when %s is %s (watch %s)\n", verb, waiter, out.Signal, what, w.ID)
	return err
}

// coordWatchErr gives a failed watch registration its protocol code where
// it has one: the waiter's task missing is not_found, a closed one
// invalid_request.
func coordWatchErr(task string, err error) error {
	if _, ok := asQMPError(err); ok {
		return err
	}
	switch {
	case errors.Is(err, errTaskNotFound):
		return qmpErr(qmpNotFound, map[string]any{compatTaskKey: task}, "%v", err)
	case errors.Is(err, errWatchTaskClosed):
		return qmpErr(qmpInvalidRequest, map[string]any{compatTaskKey: task}, "%v", err)
	}
	return err
}
