package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

// `quartermaster events poll|wait`: the CLI binding of the sequenced event log
// (eventlog.go), registered through cmdregistry.go with zero main.go edits.

func init() {
	registerCommand(registeredCommand{
		Name:  "events",
		Usage: "poll|wait ...   read or long-poll the sequenced event log (quartermaster events help)",
		Run:   func(env commandEnv, args []string) error { return eventsCmd(liveEventsCmdEnv(env), args) },
	})
}

const eventsUsage = `usage:
  quartermaster events poll [--since <seq> | --cursor <cur1.*>] [--scoped] [--kinds K] [--audience A] [--bead B] [--limit N] [--json]
  quartermaster events wait [--since <seq> | --cursor <cur1.*>] [--scoped] [--kinds K] [--audience A] [--bead B] [--limit N] [--timeout D] [--json]

Read or long-poll the sequenced event log (<state>/events/log.jsonl).

  --since N       return events strictly after sequence N (0 for oldest retained)
  --cursor C      resume a confidential, scope-bound cur1.* cursor (TTL <= 10m)
  --scoped        return a confidential scoped page with a cur1.* next_cursor
  --kinds K       comma-separated event kinds (e.g. signal.set,lease.*)
  --audience A    comma-separated audiences (e.g. desk,coordinator,device)
  --bead B        filter to one bead (workers are restricted to their own bead)
  --limit N       maximum events per page (default 50; max 500, or 100 scoped)
  --timeout D     wait timeout (wait only; default 25s; exits 6 when no events arrive)
  --json          emit qmp/1 JSON envelopes
`

type eventsCmdEnv struct {
	Cfg    Config
	Getenv func(string) string
	Stdout io.Writer
	TTY    *bool
	Now    func() time.Time
	Ctx    context.Context
}

func liveEventsCmdEnv(env commandEnv) eventsCmdEnv {
	var tty *bool
	if f, ok := env.Stdin.(*os.File); ok {
		v := term.IsTerminal(int(f.Fd()))
		tty = &v
	}
	return eventsCmdEnv{
		Cfg:    env.Cfg,
		Getenv: env.Getenv,
		Stdout: env.Stdout,
		TTY:    tty,
		Now:    time.Now,
		Ctx:    context.Background(),
	}
}

func (e eventsCmdEnv) getenv(k string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(k)
}

func (e eventsCmdEnv) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e eventsCmdEnv) ctx() context.Context {
	if e.Ctx != nil {
		return e.Ctx
	}
	return context.Background()
}

// callerScope derives the launcher-trusted caller principal and bead scope
// strictly from environment variables (never from caller-supplied --by or
// request payloads).
func (e eventsCmdEnv) callerScope() (CursorScope, bool) {
	ownBead := strings.TrimSpace(e.getenv("QUARTERMASTER_BEAD"))
	if ownBead != "" {
		return CursorScope{
			PrincipalID: "worker:" + ownBead,
			Bead:        ownBead,
			Projection:  "worker",
			StreamKind:  cursorStreamEvents,
			Sort:        "seq_asc",
		}, true
	}
	layer := strings.TrimSpace(e.getenv(layerEnv))
	if layer == "" {
		layer = strings.TrimSpace(e.getenv(layerEnvLegacy))
	}
	principal := "local:cli"
	switch {
	case layer2Caller(e.getenv):
		principal = "local:coordinator:exec"
	case layer == layerDesk:
		principal = "local:desk"
	}
	return CursorScope{
		PrincipalID: principal,
		Projection:  "full",
		StreamKind:  cursorStreamEvents,
		Sort:        "seq_asc",
	}, false
}

func eventsCmd(e eventsCmdEnv, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprint(e.Stdout, eventsUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "poll":
		return eventsPollOrWaitCmd(e, rest, false)
	case "wait":
		return eventsPollOrWaitCmd(e, rest, true)
	}
	err := qmpErr(qmpInvalidRequest, map[string]any{"subcommand": sub},
		"unknown events subcommand %q (poll or wait)", sub)
	asJSON := slices.Contains(rest, "--json") || slices.Contains(rest, "--json=true")
	return qmpExit(err, asJSON, e.Stdout)
}

func eventsSplitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func eventsPollOrWaitCmd(e eventsCmdEnv, args []string, wait bool) error {
	name := "events poll"
	if wait {
		name = "events wait"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sinceRaw := fs.String("since", "", "return events strictly after sequence N")
	cursorRaw := fs.String("cursor", "", "resume confidential scoped cur1.* cursor")
	scopedFlag := fs.Bool("scoped", false, "return a confidential scoped page with a cur1.* next_cursor")
	kindsRaw := fs.String("kinds", "", "comma-separated event kinds")
	audienceRaw := fs.String("audience", "", "comma-separated audiences")
	beadFlag := fs.String("bead", "", "filter to one bead")
	limitFlag := fs.Int("limit", 0, "maximum events per page")
	jsonFlag := fs.Bool("json", false, "emit JSON")
	_ = fs.String("by", "", "caller claim (ignored for principal isolation)")
	var timeoutRaw *string
	if wait {
		timeoutRaw = fs.String("timeout", eventLogDefaultWait.String(), "maximum time to wait for an event")
	}

	pos, err := interspersed(fs, args)
	asJSON := *jsonFlag
	switch {
	case errors.Is(err, flag.ErrHelp):
		_, err := fmt.Fprint(e.Stdout, eventsUsage)
		return err
	case err != nil:
		return qmpExit(qmpErr(qmpInvalidRequest, nil, "%s: %v", name, err), flagArgsAskJSON(fs, args), e.Stdout)
	case len(pos) > 0:
		return qmpExit(qmpErr(qmpInvalidRequest, nil, "%s takes no positional arguments, got %q", name, pos), asJSON, e.Stdout)
	}

	sinceSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "since" {
			sinceSet = true
		}
	})
	cursorStr := strings.TrimSpace(*cursorRaw)
	if sinceSet && (cursorStr != "" || *scopedFlag) {
		return qmpExit(qmpErr(qmpInvalidRequest, map[string]any{"field": "since"},
			"--since cannot be combined with --cursor or --scoped"), asJSON, e.Stdout)
	}

	var timeout time.Duration
	if wait {
		d, perr := parseWatchDuration(*timeoutRaw)
		if perr != nil || d <= 0 || d > eventLogMaxWait {
			return qmpExit(qmpErr(qmpInvalidRequest, map[string]any{"field": "timeout", "max": eventLogMaxWait.String()},
				"--timeout %q: want a positive duration <= %s", *timeoutRaw, eventLogMaxWait), asJSON, e.Stdout)
		}
		timeout = d
	}

	scope, isWorker := e.callerScope()
	filter := EventFilter{
		Kinds:     eventsSplitCSV(*kindsRaw),
		Audiences: eventsSplitCSV(*audienceRaw),
		Bead:      strings.TrimSpace(*beadFlag),
	}
	if isWorker {
		if filter.Bead != "" && filter.Bead != scope.Bead {
			return qmpExit(qmpErr(qmpNotAuthorized, nil,
				"worker %s may not read events for another bead", scope.Bead), asJSON, e.Stdout)
		}
		filter.Bead = scope.Bead
	}

	useScoped := cursorStr != "" || *scopedFlag || (isWorker && !sinceSet)
	if useScoped {
		req := ScopedEventPollRequest{
			Scope:      scope,
			Filter:     filter,
			Cursor:     cursorStr,
			Limit:      *limitFlag,
			FromLatest: wait && cursorStr == "",
		}
		if wait {
			req.NowFn = e.now
			page, timedOut, werr := waitEventLogScoped(e.ctx(), req, timeout, nil)
			if werr != nil {
				return qmpExit(werr, asJSON, e.Stdout)
			}
			if err := writeScopedEventPage(e.Stdout, page, asJSON); err != nil {
				return err
			}
			if timedOut {
				return &exitError{code: delegationExitTimeout}
			}
			return nil
		}
		req.Now = e.now()
		page, perr := pollEventLogScoped(req)
		if perr != nil {
			return qmpExit(perr, asJSON, e.Stdout)
		}
		return writeScopedEventPage(e.Stdout, page, asJSON)
	}

	var since int64
	if sinceSet {
		v, perr := strconv.ParseInt(strings.TrimSpace(*sinceRaw), 10, 64)
		if perr != nil || v < 0 {
			return qmpExit(qmpErr(qmpInvalidRequest, map[string]any{"field": "since"},
				"--since %q must be a non-negative integer", *sinceRaw), asJSON, e.Stdout)
		}
		since = v
	}

	// Workers using --since still stay pinned to their own bead and receive
	// scoped output without global sequence-gap disclosure if requested via
	// --scoped/--cursor; for explicit --since, validate non-worker scope.
	if isWorker {
		return qmpExit(qmpErr(qmpNotAuthorized, nil,
			"workers must poll with --scoped or --cursor rather than raw global --since"), asJSON, e.Stdout)
	}

	req := EventPollRequest{
		Since:  since,
		Limit:  *limitFlag,
		Filter: filter,
	}
	if wait {
		resp, timedOut, werr := waitEventLog(e.ctx(), req, timeout, nil)
		if werr != nil {
			return qmpExit(werr, asJSON, e.Stdout)
		}
		if err := writeEventPollResponse(e.Stdout, resp, asJSON); err != nil {
			return err
		}
		if timedOut {
			return &exitError{code: delegationExitTimeout}
		}
		return nil
	}
	resp, perr := pollEventLog(req)
	if perr != nil {
		return qmpExit(perr, asJSON, e.Stdout)
	}
	return writeEventPollResponse(e.Stdout, resp, asJSON)
}

func writeEventPollResponse(w io.Writer, resp EventPollResponse, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		return enc.Encode(resp)
	}
	fmt.Fprintf(w, "events: %d %s (next_since=%d, latest_seq=%d, has_more=%t, truncated=%t)\n",
		len(resp.Events), plural(len(resp.Events), "event"), resp.NextSince, resp.LatestSeq, resp.HasMore, resp.Truncated)
	for _, ev := range resp.Events {
		bead := ev.Subject.Bead
		if bead == "" {
			bead = "-"
		}
		fmt.Fprintf(w, "#%d  %s  %s  %s  %s\n", ev.Seq, ev.At.UTC().Format(time.RFC3339), ev.Kind, bead, ev.Text)
	}
	return nil
}

func writeScopedEventPage(w io.Writer, page ScopedEventPage, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		return enc.Encode(page)
	}
	fmt.Fprintf(w, "events: %d %s (has_more=%t, next_cursor=%s)\n",
		len(page.Events), plural(len(page.Events), "event"), page.HasMore, page.NextCursor)
	for _, ev := range page.Events {
		bead := ev.Subject.Bead
		if bead == "" {
			bead = "-"
		}
		fmt.Fprintf(w, "%s  %s  %s  %s\n", ev.At.UTC().Format(time.RFC3339), ev.Kind, bead, ev.Text)
	}
	return nil
}
