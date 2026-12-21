package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// `quartermaster desk metrics` reports where a desk prompt's time goes and
// how long each hop of a delegation to Layer 2 takes, from records the desk
// daemon and the delegation store already keep:
//
//   - <state>/desk/daemon/inputs/*.json: each submitted prompt's admitted,
//     sent, accepted and completed times;
//   - <state>/desk/daemon/events.jsonl and the rotated events.jsonl.1: every
//     pi RPC event, stamped _quartermaster.at (agent and turn starts and
//     ends, assistant messages, tool executions, compactions);
//   - the delegations and their events, and the lifecycle stamps sidecar
//     (delegations.go);
//   - unless [desk] metrics_sessions is false, every role's session
//     records (desk_metrics_tokens.go): for token totals by role and
//     session, and for the desk's busy time from before its event log,
//     which rotates within a day or so, from the desk's pi sessions.
//
// It is read-only and prints aggregates only: never a prompt's, a
// message's or a tool call's text. Layer 2 may run it as well as the desk
// session: it acts for no one.

const (
	deskMetricsVersion = 2
	deskMetricsUsage   = "usage: quartermaster desk metrics [--since 24h|Nd|YYYY-MM-DD] [--sessions N] [--json]"
	// deskMetricsLookback is how far before --since the transcript is read,
	// so a turn or a compaction already running when the first prompt in
	// the window came in still counts as one it queued behind.
	deskMetricsLookback = 6 * time.Hour
)

func init() {
	registerSubcommand(cmdParentDesk, registeredCommand{
		Name:  "metrics",
		Usage: "[--since 24h|Nd|YYYY-MM-DD] [--sessions N] [--json]",
		Run:   deskMetricsCmd,
	})
}

// deskMetricsCmd is `quartermaster desk metrics`.
func deskMetricsCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk metrics", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sinceArg := fs.String("since", "24h", "report prompts submitted and delegations created since then: Nh, Nd or YYYY-MM-DD")
	rows := fs.Int("sessions", deskMetricsSessionRows, "sessions each role lists in the text report, most tokens first (0: all)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		_, err := fmt.Fprintln(env.Stdout, deskMetricsUsage)
		return err
	case err != nil:
		return fmt.Errorf("%v (%s)", err, deskMetricsUsage)
	case len(pos) > 0:
		return fmt.Errorf("desk metrics takes no arguments, got %q (%s)", pos, deskMetricsUsage)
	case *rows < 0:
		return fmt.Errorf("--sessions must be 0 or more (%s)", deskMetricsUsage)
	}
	now := time.Now()
	since, err := parseSince(*sinceArg, now)
	if err != nil {
		return err
	}
	doc, err := loadDeskMetrics(env.Cfg, since, now)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(env.Stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		return enc.Encode(doc)
	}
	_, err = io.WriteString(env.Stdout, renderDeskMetrics(doc, *rows))
	return err
}

// loadDeskMetrics reads the records and summarizes them. A delegation store
// that can't be read leaves the prompt figures standing.
func loadDeskMetrics(cfg Config, since, now time.Time) (deskMetricsDoc, error) {
	inputs, err := listDeskInputs()
	if err != nil {
		return deskMetricsDoc{}, fmt.Errorf("desk inputs: %w", err)
	}
	path := deskDaemonTranscriptPath()
	paths := []string{path + ".1", path}
	from := since.Add(-deskMetricsLookback)
	events, err := readDeskTranscript(paths, from)
	if err != nil {
		return deskMetricsDoc{}, fmt.Errorf("desk transcript: %w", err)
	}
	recs := deskMetricsRecords{Inputs: inputs, Events: events, EventsFrom: deskTranscriptFirstStamp(paths)}
	recs.Delegations, recs.DelegationsErr = ListDelegations()
	if recs.DelegationsErr == nil {
		recs.Stamps, recs.DelegationsErr = readDelegationStamps()
	}
	if cfg.Desk.metricsSessions() {
		sessions := readTokenSessions(cfg, from)
		recs.Sessions = &sessions
	}
	recs.Coordination = loadCoordinationRecords(since)
	return computeDeskMetrics(recs, since, now), nil
}

// deskMetricsDoc is what `quartermaster desk metrics --json` prints.
// Durations are in seconds.
type deskMetricsDoc struct {
	V           int                   `json:"v"`
	Since       time.Time             `json:"since"`
	Now         time.Time             `json:"now"`
	Prompts     deskPromptMetrics     `json:"prompts"`
	Busy        deskBusyMetrics       `json:"busy"`
	Compactions deskCompactionMetrics `json:"compactions"`
	Delegations deskDelegationMetrics `json:"delegations"`
	// Tokens is left out when [desk] metrics_sessions is false.
	Tokens *deskTokenMetrics `json:"tokens,omitempty"`
	// Coordination is the sideways-delivery readout (coordination_metrics.go).
	Coordination *coordinationMetrics `json:"coordination,omitempty"`
}

// deskDist summarizes a set of values: seconds, or counts.
type deskDist struct {
	N     int     `json:"n"`
	P50   float64 `json:"p50"`
	P90   float64 `json:"p90"`
	Max   float64 `json:"max"`
	Total float64 `json:"total"`
}

func deskDistOf(xs []float64) deskDist {
	if len(xs) == 0 {
		return deskDist{}
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	at := func(q float64) float64 { return s[int(q*float64(len(s)-1)+0.5)] }
	d := deskDist{N: len(s), P50: at(0.5), P90: at(0.9), Max: s[len(s)-1]}
	for _, x := range s {
		d.Total += x
	}
	return d
}

// deskPromptMetrics covers the prompts submitted since the window opened.
// Latencies, model calls and tool calls are over the completed ones.
type deskPromptMetrics struct {
	Total    int            `json:"total"`
	BySource map[string]int `json:"by_source"`
	ByState  map[string]int `json:"by_state"`
	// SubmitToAccepted splits on whether the desk was busy (a turn, a
	// compaction or another prompt running) when the prompt came in.
	SubmitToAcceptedIdle   deskDist `json:"submit_to_accepted_idle_seconds"`
	SubmitToAcceptedQueued deskDist `json:"submit_to_accepted_queued_seconds"`
	AcceptedToCompleted    deskDist `json:"accepted_to_completed_seconds"`
	// ModelCalls and ToolCalls count each call toward one prompt: the
	// latest-accepted prompt whose window holds it. ToolCalls counts every
	// tool execution, a codemode call and each call inside it alike.
	ModelCalls deskDist `json:"model_calls"`
	ToolCalls  deskDist `json:"tool_calls"`
	// Delegated prompts' windows hold a Layer 2 ask; StatusOnly ones only
	// a Layer 2 status or wait; DeskAlone ones neither.
	Delegated  deskPromptGroup `json:"delegated"`
	StatusOnly deskPromptGroup `json:"layer2_status_only"`
	DeskAlone  deskPromptGroup `json:"desk_alone"`
}

type deskPromptGroup struct {
	Prompts             int      `json:"prompts"`
	AcceptedToCompleted deskDist `json:"accepted_to_completed_seconds"`
}

// deskBusyMetrics splits the desk's busy time, the union of the prompts'
// windows (a steered prompt's window lies inside the turn's, and counts
// once), by what the desk was doing.
type deskBusyMetrics struct {
	Seconds float64 `json:"seconds"`
	// Parts are five coarse groups of the categories: compaction,
	// layer2_tools, other_tools, model_calls and other.
	Parts []deskBusyPart `json:"parts"`
	// Categories split the busy time finer, in deskBusyCategoryOrder,
	// leaving out the empty ones. They add up to Seconds.
	Categories []deskBusyPart `json:"categories"`
	// Unattributed is what no record explains: in a turn with no step
	// recorded, or covered by no event and no session record.
	UnattributedSeconds float64 `json:"unattributed_seconds"`
	UnattributedShare   float64 `json:"unattributed_share"`
	// EventsFrom is the desk event log's oldest stamp. The busy time
	// before it, BeforeEventsSeconds, comes from the desk's session
	// records when [desk] metrics_sessions allows, else is no_record.
	EventsFrom          time.Time `json:"events_from,omitzero"`
	BeforeEventsSeconds float64   `json:"before_events_seconds"`
	// OutsidePromptsSeconds is desk turn time in no prompt's window, such
	// as a turn a wakeup started.
	OutsidePromptsSeconds float64 `json:"outside_prompts_seconds"`
}

type deskBusyPart struct {
	Name    string  `json:"name"`
	Seconds float64 `json:"seconds"`
	Share   float64 `json:"share"`
}

type deskCompactionMetrics struct {
	Count    int            `json:"count"`
	ByReason map[string]int `json:"by_reason"`
	Duration deskDist       `json:"duration_seconds"`
	// DuringPrompts counts the compactions that overlapped a prompt's
	// window.
	DuringPrompts int `json:"during_prompts"`
}

// deskDelegationMetrics covers the delegations created since the window
// opened, but for the supervisor's action delegations.
type deskDelegationMetrics struct {
	Unavailable bool   `json:"unavailable,omitempty"`
	Error       string `json:"error,omitempty"`
	Total       int    `json:"total"`
	Actions     int    `json:"actions_excluded"`
	Open        int    `json:"open"`
	// Stamped counts the delegations carrying each lifecycle stamp.
	Stamped map[string]int      `json:"stamped"`
	Gaps    []deskDelegationGap `json:"gaps"`
}

type deskDelegationGap struct {
	From    string   `json:"from"`
	To      string   `json:"to"`
	Seconds deskDist `json:"seconds"`
}

// deskMetricsRecords is everything the report is computed from.
type deskMetricsRecords struct {
	Inputs         []DeskInputRecord
	Events         []deskTranscriptEvent
	Delegations    []Delegation
	DelegationsErr error
	Stamps         map[string]delegationStamps
	// EventsFrom is the event log's oldest stamp; zero takes the first
	// event's.
	EventsFrom time.Time
	// Sessions are the session records; nil when [desk] metrics_sessions
	// is false, which leaves tokens out of the report.
	Sessions *tokenSessionRecords
	// Coordination carries the messages, tasks and review loops the
	// coordination section reads; nil in records built before it existed.
	Coordination *coordinationRecords
}

// deskTranscriptEvent is the timing of one desk RPC event: never its
// content.
type deskTranscriptEvent struct {
	At   time.Time
	Type string
	// Role is a message's role, on message_start and message_end.
	Role string
	// RequestAt is when an assistant message's request went out (pi's
	// message.timestamp), on message_start and message_end.
	RequestAt time.Time
	// ToolID is the tool call's id, on tool_execution_start and _end.
	ToolID string
	// ToolName is the tool's name, and Nested marks a call inside another
	// (a codemode call's), on tool_execution_start.
	ToolName string
	Nested   bool
	// Layer2 is "ask", "wait" or "status" on a tool_execution_start whose
	// command calls Layer 2.
	Layer2 string
	// Reason is why a compaction ran, on compaction_start.
	Reason string
}

var deskTranscriptKinds = map[string]bool{
	"agent_start": true, "agent_end": true, "agent_settled": true, "turn_start": true,
	"message_start": true, "message_end": true,
	"tool_execution_start": true, "tool_execution_end": true,
	"compaction_start": true, "compaction_end": true,
}

// deskLayer2CallRE finds a Layer 2 call in a desk tool call's command,
// however the command wraps it (`d=$(quartermaster desk status ...)`,
// `timeout 15 quartermaster desk ask ...`).
var deskLayer2CallRE = regexp.MustCompile(`\bquartermaster\s+(?:desk|coordinator)\s+(ask|status|wait)\b`)

// deskLayer2Call names the Layer 2 call in cmd, an ask over a wait over a
// status, or "".
func deskLayer2Call(cmd string) string {
	kind := ""
	for _, m := range deskLayer2CallRE.FindAllStringSubmatch(cmd, -1) {
		switch {
		case m[1] == "ask":
			return "ask"
		case m[1] == "wait" || kind == "":
			kind = m[1]
		}
	}
	return kind
}

// deskCompactionReason keeps a compaction's reason to pi's known ones.
func deskCompactionReason(r string) string {
	switch r {
	case "threshold", "manual", "overflow":
		return r
	case "":
		return "unknown"
	}
	return "other"
}

// readDeskTranscript reads the desk daemon's RPC transcripts in order (the
// rotated one first) into the timing of the events stamped at or after
// from. A missing transcript is no events.
func readDeskTranscript(paths []string, from time.Time) ([]deskTranscriptEvent, error) {
	var out []deskTranscriptEvent
	for _, p := range paths {
		f, err := os.Open(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		forEachLine(f, deskDaemonRPCMaxRecord, func(line []byte) bool {
			if ev, ok := parseDeskTranscriptLine(line, from); ok {
				out = append(out, ev)
			}
			return true
		})
		f.Close()
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

// deskTranscriptFirstStamp is the oldest stamp in the transcripts (the
// rotated one first): the first line of the first that has one. Zero when
// there is none.
func deskTranscriptFirstStamp(paths []string) time.Time {
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		var first time.Time
		forEachLine(f, deskDaemonRPCMaxRecord, func(line []byte) bool {
			if at, _, ok := deskTranscriptHead(line); ok {
				first = at
				return false
			}
			var h struct {
				Q struct {
					At time.Time `json:"at"`
				} `json:"_quartermaster"`
			}
			if json.Unmarshal(line, &h) == nil && !h.Q.At.IsZero() {
				first = h.Q.At
				return false
			}
			return true
		})
		f.Close()
		if !first.IsZero() {
			return first
		}
	}
	return time.Time{}
}

// deskTranscriptHead reads a transcript line's stamp and type from the
// prefix writeTranscriptLocked writes ({"_quartermaster":{"at":...},
// then pi's record, which leads with its type), without decoding the
// rest, which can be a large tool result.
func deskTranscriptHead(line []byte) (time.Time, string, bool) {
	const pre, mid = `{"_quartermaster":{"at":"`, `"},"type":"`
	rest, ok := bytes.CutPrefix(line, []byte(pre))
	if !ok {
		return time.Time{}, "", false
	}
	i := bytes.IndexByte(rest, '"')
	if i < 0 {
		return time.Time{}, "", false
	}
	at, err := time.Parse(time.RFC3339Nano, string(rest[:i]))
	if err != nil {
		return time.Time{}, "", false
	}
	rest, ok = bytes.CutPrefix(rest[i:], []byte(mid))
	if !ok {
		return time.Time{}, "", false
	}
	j := bytes.IndexByte(rest, '"')
	if j < 0 {
		return time.Time{}, "", false
	}
	return at, string(rest[:j]), true
}

// parseDeskTranscriptLine reads one transcript line's timing, for an event
// kind desk metrics uses stamped at or after from.
func parseDeskTranscriptLine(line []byte, from time.Time) (deskTranscriptEvent, bool) {
	at, typ, ok := deskTranscriptHead(line)
	if !ok {
		var h struct {
			Q struct {
				At   time.Time `json:"at"`
				Lane string    `json:"lane"`
			} `json:"_quartermaster"`
			Type string `json:"type"`
		}
		// A parallel lane's records (desk_daemon_lanes.go) overlap the
		// main lane's; the timings are the main lane's.
		if json.Unmarshal(line, &h) != nil || h.Q.At.IsZero() || h.Q.Lane != "" {
			return deskTranscriptEvent{}, false
		}
		at, typ = h.Q.At, h.Type
	}
	if at.Before(from) || !deskTranscriptKinds[typ] {
		return deskTranscriptEvent{}, false
	}
	ev := deskTranscriptEvent{At: at, Type: typ}
	switch typ {
	case "message_start", "message_end":
		// Only an assistant message is a model call: skip decoding the
		// others, which carry tool results.
		if !bytes.Contains(line, []byte("assistant")) {
			return deskTranscriptEvent{}, false
		}
		var m struct {
			Message struct {
				Role      string `json:"role"`
				Timestamp int64  `json:"timestamp"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &m) != nil || m.Message.Role != "assistant" {
			return deskTranscriptEvent{}, false
		}
		ev.Role = m.Message.Role
		if m.Message.Timestamp > 0 {
			ev.RequestAt = time.UnixMilli(m.Message.Timestamp)
		}
	case "tool_execution_start":
		var t struct {
			ToolCallID string          `json:"toolCallId"`
			ToolName   string          `json:"toolName"`
			Parent     string          `json:"parentToolCallId"`
			Args       json.RawMessage `json:"args"`
		}
		if json.Unmarshal(line, &t) != nil {
			return deskTranscriptEvent{}, false
		}
		var args struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(t.Args, &args)
		ev.ToolID, ev.Layer2 = t.ToolCallID, deskLayer2Call(args.Command)
		ev.ToolName, ev.Nested = t.ToolName, t.Parent != ""
	case "tool_execution_end":
		var t struct {
			ToolCallID string `json:"toolCallId"`
		}
		if json.Unmarshal(line, &t) != nil {
			return deskTranscriptEvent{}, false
		}
		ev.ToolID = t.ToolCallID
	case "compaction_start":
		var c struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(line, &c)
		ev.Reason = deskCompactionReason(c.Reason)
	}
	return ev, true
}

// deskSpan is a stretch of time, [Start, End].
type deskSpan struct {
	Start, End time.Time
}

// holds reports whether t falls in s, both ends included.
func (s deskSpan) holds(t time.Time) bool { return !t.Before(s.Start) && !t.After(s.End) }

// during reports whether t falls in s before its end.
func (s deskSpan) during(t time.Time) bool { return !t.Before(s.Start) && t.Before(s.End) }

func (s deskSpan) overlaps(o deskSpan) bool { return s.Start.Before(o.End) && o.Start.Before(s.End) }

type deskCompaction struct {
	Span   deskSpan
	Reason string
}

type deskToolCall struct {
	Span   deskSpan
	Layer2 string
	// Kind is the tool's kind (deskToolKind); Nested marks a call inside
	// another, a codemode call's.
	Kind   string
	Nested bool
}

// deskTimeline is the desk's activity, folded from its transcript events.
type deskTimeline struct {
	runs        []deskSpan // agent_start to agent_end
	compactions []deskCompaction
	// model are the model calls: each from its turn's start (or, for a
	// second call in one turn, its request or message_start) to its
	// message_end. Each splits into setup, from the turn's start to the
	// request; firstEvent, from the request to message_start; and
	// streaming, from message_start to message_end. A call whose request
	// time is unknown counts its setup as firstEvent.
	model      []deskSpan
	setup      []deskSpan
	firstEvent []deskSpan
	streaming  []deskSpan
	tools      []deskToolCall
}

// deskToolKind sorts a desk tool by name into the kinds its busy time is
// split by.
func deskToolKind(name string) string {
	switch name {
	case "codemode", "bash", "read", "edit", "write", "grep", "find", "ls":
		return name
	case "web_search", "web_fetch":
		return "web"
	}
	if strings.HasPrefix(name, "mcp_") {
		return "mcp"
	}
	return "other"
}

// deskToolKinds are deskToolKind's kinds, in their precedence.
var deskToolKinds = []string{"codemode", "bash", "read", "edit", "write", "grep", "find", "ls", "web", "mcp", "other"}

func deskTimelineOf(events []deskTranscriptEvent) deskTimeline {
	var (
		tl                                        deskTimeline
		runStart, compStart, turnStart, callStart time.Time
		requestAt, messageStart                   time.Time
		lastModelEnd, lastAt                      time.Time
		compReason                                string
		open                                      = map[string]deskToolCall{}
	)
	for _, e := range events {
		switch e.Type {
		case "agent_start":
			if !runStart.IsZero() {
				// The last run never ended (the daemon stopped): it ran
				// to its last event.
				tl.runs = append(tl.runs, deskSpan{runStart, lastAt})
			}
			runStart = e.At
		case "agent_end", "agent_settled":
			if !runStart.IsZero() {
				tl.runs = append(tl.runs, deskSpan{runStart, e.At})
				runStart = time.Time{}
			}
		case "compaction_start":
			compStart, compReason = e.At, e.Reason
		case "compaction_end":
			if !compStart.IsZero() {
				tl.compactions = append(tl.compactions, deskCompaction{deskSpan{compStart, e.At}, compReason})
				compStart = time.Time{}
			}
		case "turn_start":
			turnStart = e.At
		case "message_start":
			if e.Role != "assistant" {
				break
			}
			messageStart, callStart, requestAt = e.At, e.At, time.Time{}
			if r := e.RequestAt; !r.IsZero() && !r.After(e.At) && !r.Before(lastModelEnd) {
				requestAt, callStart = r, r
			}
			if !turnStart.IsZero() && !turnStart.After(e.At) && !turnStart.Before(lastModelEnd) {
				callStart = turnStart
				if requestAt.Before(turnStart) {
					requestAt = turnStart
				}
			}
			if requestAt.IsZero() {
				requestAt = callStart
			}
		case "message_end":
			if e.Role == "assistant" && !callStart.IsZero() {
				tl.model = append(tl.model, deskSpan{callStart, e.At})
				tl.setup = append(tl.setup, deskSpan{callStart, requestAt})
				tl.firstEvent = append(tl.firstEvent, deskSpan{requestAt, messageStart})
				tl.streaming = append(tl.streaming, deskSpan{messageStart, e.At})
				lastModelEnd, callStart = e.At, time.Time{}
			}
		case "tool_execution_start":
			if e.ToolID != "" {
				open[e.ToolID] = deskToolCall{Span: deskSpan{Start: e.At}, Layer2: e.Layer2, Kind: deskToolKind(e.ToolName), Nested: e.Nested}
			}
		case "tool_execution_end":
			if c, ok := open[e.ToolID]; ok {
				c.Span.End = e.At
				tl.tools = append(tl.tools, c)
				delete(open, e.ToolID)
			}
		}
		lastAt = e.At
	}
	if !runStart.IsZero() {
		tl.runs = append(tl.runs, deskSpan{runStart, lastAt})
	}
	if !compStart.IsZero() {
		tl.compactions = append(tl.compactions, deskCompaction{deskSpan{compStart, lastAt}, compReason})
	}
	for _, c := range open {
		c.Span.End = lastAt
		tl.tools = append(tl.tools, c)
	}
	sort.SliceStable(tl.tools, func(i, j int) bool { return tl.tools[i].Span.Start.Before(tl.tools[j].Span.Start) })
	return tl
}

// deskPromptWindow is when the desk worked on rec: from its acceptance
// (its send, when pi settled it at once) to its completion, or to now
// while it runs. A rejected or uncertain prompt has none.
func deskPromptWindow(rec DeskInputRecord, now time.Time) (deskSpan, bool) {
	start := rec.AcceptedAt
	if start.IsZero() {
		start = rec.SentAt
	}
	end := rec.CompletedAt
	switch {
	case start.IsZero():
		return deskSpan{}, false
	case rec.State == DeskInputCompleted && !end.IsZero():
	case rec.State == DeskInputAccepted || rec.State == DeskInputInFlight:
		end = now
	default:
		return deskSpan{}, false
	}
	if end.Before(start) {
		return deskSpan{}, false
	}
	return deskSpan{start, end}, true
}

// deskInputSource is where a prompt came from, by its client's id.
func deskInputSource(rec DeskInputRecord) string {
	for _, id := range []string{rec.ClientID, rec.InputID} {
		switch {
		case strings.HasPrefix(id, "web-"):
			return "web"
		case strings.HasPrefix(id, "tty-"):
			return "tty"
		}
	}
	return "other"
}

func deskInputStateName(s string) string {
	switch s {
	case DeskInputAdmitted, DeskInputInFlight, DeskInputAccepted, DeskInputCompleted,
		DeskInputRejected, DeskInputUncertain, DeskInputReconciled:
		return s
	}
	return "other"
}

// deskBusyAt reports whether the desk was busy at t for a prompt other
// than self: in a turn, a compaction, or another prompt's window.
func deskBusyAt(t time.Time, self string, tl deskTimeline, windows map[string]deskSpan) bool {
	for _, s := range tl.runs {
		if s.during(t) {
			return true
		}
	}
	for _, c := range tl.compactions {
		if c.Span.during(t) {
			return true
		}
	}
	for id, w := range windows {
		if id != self && w.during(t) {
			return true
		}
	}
	return false
}

// The categories of the desk's busy time. Each instant counts toward the
// first category active then, in the order computeDeskMetrics stacks
// them: compaction; Layer 2 calls; tool calls by kind, a codemode call's
// inner calls before it; the model call's parts; the gaps around a turn;
// and last, what no record explains.
const (
	deskCatCompaction   = "compaction"
	deskCatLayer2       = "layer2_" // + ask, wait or status
	deskCatTool         = "tool_"   // + a deskToolKinds kind
	deskCatFirstEvent   = "model_first_event"
	deskCatStreaming    = "model_streaming"
	deskCatModelSession = "model_session"
	deskCatTurnSetup    = "turn_setup"
	deskCatBeforeTurn   = "before_turn"
	deskCatAfterTurn    = "after_turn"
	deskCatBetweenTurns = "between_turns"
	// Unattributed: a turn running with no step recorded, and time no
	// event or session record covers.
	deskCatInTurn   = "in_turn_unrecorded"
	deskCatNoRecord = "no_record"
)

var deskLayer2Calls = []string{"ask", "wait", "status"}

// deskBusyCategoryOrder is the order the categories are reported in.
var deskBusyCategoryOrder = func() []string {
	out := []string{deskCatCompaction}
	for _, c := range deskLayer2Calls {
		out = append(out, deskCatLayer2+c)
	}
	for _, k := range deskToolKinds {
		out = append(out, deskCatTool+k)
	}
	return append(out, deskCatFirstEvent, deskCatStreaming, deskCatModelSession, deskCatTurnSetup,
		deskCatBeforeTurn, deskCatAfterTurn, deskCatBetweenTurns, deskCatInTurn, deskCatNoRecord)
}()

// deskBusyUnattributed reports whether a category leaves the time
// unexplained.
func deskBusyUnattributed(cat string) bool { return cat == deskCatInTurn || cat == deskCatNoRecord }

// The coarse parts of the busy time, each a group of categories.
var deskBusyNames = []string{"compaction", "layer2_tools", "other_tools", "model_calls", "other"}

func deskBusyGroup(cat string) string {
	switch {
	case cat == deskCatCompaction:
		return "compaction"
	case strings.HasPrefix(cat, deskCatLayer2):
		return "layer2_tools"
	case strings.HasPrefix(cat, deskCatTool):
		return "other_tools"
	case cat == deskCatFirstEvent, cat == deskCatStreaming, cat == deskCatModelSession, cat == deskCatTurnSetup:
		return "model_calls"
	}
	return "other"
}

// deskBusyLayer is a category's spans.
type deskBusyLayer struct {
	Name  string
	Spans []deskSpan
}

// classifyDeskBusy splits the union of windows by category: each instant
// in a window counts toward the first of layers active then, else toward
// fallback. The categories add up to the union exactly.
func classifyDeskBusy(windows []deskSpan, layers []deskBusyLayer, fallback string) map[string]time.Duration {
	type edge struct {
		at    time.Time
		layer int // -1: a window
		delta int
	}
	var edges []edge
	add := func(layer int, s deskSpan) {
		if s.End.After(s.Start) {
			edges = append(edges, edge{s.Start, layer, 1}, edge{s.End, layer, -1})
		}
	}
	for _, w := range windows {
		add(-1, w)
	}
	for l, layer := range layers {
		for _, s := range layer.Spans {
			add(l, s)
		}
	}
	sort.SliceStable(edges, func(i, j int) bool { return edges[i].at.Before(edges[j].at) })
	var (
		out       = map[string]time.Duration{}
		active    = make([]int, len(layers))
		inWindows int
		prev      time.Time
	)
	for _, e := range edges {
		if inWindows > 0 && e.at.After(prev) {
			name := fallback
			for l, n := range active {
				if n > 0 {
					name = layers[l].Name
					break
				}
			}
			out[name] += e.at.Sub(prev)
		}
		if e.layer < 0 {
			inWindows += e.delta
		} else {
			active[e.layer] += e.delta
		}
		prev = e.at
	}
	return out
}

// clipBefore keeps the parts of spans before t.
func clipBefore(spans []deskSpan, t time.Time) []deskSpan {
	var out []deskSpan
	for _, s := range spans {
		if s.End.After(t) {
			s.End = t
		}
		if s.End.After(s.Start) {
			out = append(out, s)
		}
	}
	return out
}

// deskTurnGaps are, for each window, its time before the first turn that
// overlaps it starts and after the last one ends. A window no turn
// overlaps has neither.
func deskTurnGaps(windows, runs []deskSpan) (before, after []deskSpan) {
	for _, w := range windows {
		var first, last time.Time
		for _, r := range runs {
			if !r.overlaps(w) {
				continue
			}
			if first.IsZero() || r.Start.Before(first) {
				first = r.Start
			}
			if r.End.After(last) {
				last = r.End
			}
		}
		if first.IsZero() {
			continue
		}
		if first.After(w.Start) {
			before = append(before, deskSpan{w.Start, first})
		}
		if last.Before(w.End) {
			after = append(after, deskSpan{last, w.End})
		}
	}
	return before, after
}

// deskUncovered is how long spans cover, at or after from, that cover
// does not.
func deskUncovered(spans, cover []deskSpan, from time.Time) time.Duration {
	type edge struct {
		at    time.Time
		cover bool
		delta int
	}
	var edges []edge
	for _, s := range spans {
		if s.End.After(s.Start) {
			edges = append(edges, edge{s.Start, false, 1}, edge{s.End, false, -1})
		}
	}
	for _, s := range cover {
		if s.End.After(s.Start) {
			edges = append(edges, edge{s.Start, true, 1}, edge{s.End, true, -1})
		}
	}
	sort.SliceStable(edges, func(i, j int) bool { return edges[i].at.Before(edges[j].at) })
	var (
		out  time.Duration
		n, c int
		prev time.Time
	)
	for _, e := range edges {
		if n > 0 && c == 0 {
			start := prev
			if start.Before(from) {
				start = from
			}
			if e.at.After(start) {
				out += e.at.Sub(start)
			}
		}
		if e.cover {
			c += e.delta
		} else {
			n += e.delta
		}
		prev = e.at
	}
	return out
}

func computeDeskMetrics(r deskMetricsRecords, since, now time.Time) deskMetricsDoc {
	doc := deskMetricsDoc{V: deskMetricsVersion, Since: since.UTC(), Now: now.UTC()}
	tl := deskTimelineOf(r.Events)

	// Every prompt's window, for what the desk was busy with; the selected
	// prompts are those submitted in the report's window.
	windows := map[string]deskSpan{}
	var allWindows []deskSpan
	for _, rec := range r.Inputs {
		if w, ok := deskPromptWindow(rec, now); ok {
			windows[rec.InputID] = w
			allWindows = append(allWindows, w)
		}
	}
	type prompt struct {
		rec           DeskInputRecord
		window        deskSpan
		models, tools int
		layer2        string // "ask", or "status" for a status or wait only
	}
	var sel []*prompt
	p := &doc.Prompts
	p.BySource, p.ByState = map[string]int{}, map[string]int{}
	var idle, queued []float64
	for _, rec := range r.Inputs {
		if rec.AdmittedAt.Before(since) || rec.AdmittedAt.After(now) {
			continue
		}
		p.Total++
		p.BySource[deskInputSource(rec)]++
		p.ByState[deskInputStateName(rec.State)]++
		if !rec.AcceptedAt.IsZero() && !rec.AcceptedAt.Before(rec.AdmittedAt) {
			wait := rec.AcceptedAt.Sub(rec.AdmittedAt).Seconds()
			if deskBusyAt(rec.AdmittedAt, rec.InputID, tl, windows) {
				queued = append(queued, wait)
			} else {
				idle = append(idle, wait)
			}
		}
		if w, ok := windows[rec.InputID]; ok {
			sel = append(sel, &prompt{rec: rec, window: w})
		}
	}
	p.SubmitToAcceptedIdle, p.SubmitToAcceptedQueued = deskDistOf(idle), deskDistOf(queued)

	// The calls are the event log's, and before its oldest stamp the desk
	// sessions' (a codemode call counts once there: its inner calls are
	// not recorded).
	eventsFrom := r.EventsFrom
	if eventsFrom.IsZero() {
		eventsFrom = now
		if len(r.Events) > 0 {
			eventsFrom = r.Events[0].At
		}
	}
	modelCalls, toolCalls := slices.Clone(tl.model), slices.Clone(tl.tools)
	var sessionModel []deskSpan
	sessionTools := map[string][]deskSpan{} // by category
	if r.Sessions != nil {
		for _, s := range r.Sessions.DeskSpans {
			if !s.Span.Start.Before(eventsFrom) {
				continue
			}
			switch {
			case s.Model:
				modelCalls = append(modelCalls, s.Span)
				sessionModel = append(sessionModel, s.Span)
			case s.Layer2 != "":
				toolCalls = append(toolCalls, deskToolCall{Span: s.Span, Layer2: s.Layer2, Kind: s.Tool})
				sessionTools[deskCatLayer2+s.Layer2] = append(sessionTools[deskCatLayer2+s.Layer2], s.Span)
			default:
				toolCalls = append(toolCalls, deskToolCall{Span: s.Span, Kind: s.Tool})
				sessionTools[deskCatTool+s.Tool] = append(sessionTools[deskCatTool+s.Tool], s.Span)
			}
		}
	}

	// Each call counts toward the latest-accepted prompt whose window
	// holds it; a prompt is delegated when its window holds a Layer 2 ask.
	owner := func(t time.Time) *prompt {
		var best *prompt
		for _, sp := range sel {
			if sp.window.holds(t) && (best == nil || sp.window.Start.After(best.window.Start)) {
				best = sp
			}
		}
		return best
	}
	for _, m := range modelCalls {
		if sp := owner(m.End); sp != nil {
			sp.models++
		}
	}
	for _, c := range toolCalls {
		if sp := owner(c.Span.Start); sp != nil {
			sp.tools++
		}
		if c.Layer2 == "" {
			continue
		}
		for _, sp := range sel {
			if sp.window.holds(c.Span.Start) && sp.layer2 != "ask" {
				sp.layer2 = "status"
				if c.Layer2 == "ask" {
					sp.layer2 = "ask"
				}
			}
		}
	}
	var done, models, tools, delegated, statusOnly, alone []float64
	var selWindows []deskSpan
	for _, sp := range sel {
		selWindows = append(selWindows, sp.window)
		group := &p.DeskAlone
		into := &alone
		switch sp.layer2 {
		case "ask":
			group, into = &p.Delegated, &delegated
		case "status":
			group, into = &p.StatusOnly, &statusOnly
		}
		group.Prompts++
		if sp.rec.State != DeskInputCompleted {
			continue
		}
		secs := sp.window.End.Sub(sp.window.Start).Seconds()
		done = append(done, secs)
		*into = append(*into, secs)
		models = append(models, float64(sp.models))
		tools = append(tools, float64(sp.tools))
	}
	p.AcceptedToCompleted = deskDistOf(done)
	p.ModelCalls, p.ToolCalls = deskDistOf(models), deskDistOf(tools)
	p.Delegated.AcceptedToCompleted = deskDistOf(delegated)
	p.StatusOnly.AcceptedToCompleted = deskDistOf(statusOnly)
	p.DeskAlone.AcceptedToCompleted = deskDistOf(alone)

	// Busy time: the union of the selected prompts' windows, by category.
	doc.Busy = deskBusyOf(tl, selWindows, eventsFrom, sessionModel, sessionTools)
	if eventsFrom.Before(now) {
		doc.Busy.EventsFrom = eventsFrom.UTC()
	}
	doc.Busy.OutsidePromptsSeconds = deskUncovered(tl.runs, allWindows, since).Seconds()

	// Compactions that started in the window.
	cm := &doc.Compactions
	cm.ByReason = map[string]int{}
	var comp []float64
	for _, c := range tl.compactions {
		if c.Span.Start.Before(since) || c.Span.Start.After(now) {
			continue
		}
		cm.Count++
		cm.ByReason[c.Reason]++
		comp = append(comp, c.Span.End.Sub(c.Span.Start).Seconds())
		if slices.ContainsFunc(allWindows, c.Span.overlaps) {
			cm.DuringPrompts++
		}
	}
	cm.Duration = deskDistOf(comp)

	doc.Delegations = deskDelegationMetricsOf(r, since, now)
	if r.Sessions != nil {
		tokens := computeTokenMetrics(*r.Sessions, since, now)
		doc.Tokens = &tokens
	}
	if r.Coordination != nil {
		doc.Coordination = computeCoordinationMetrics(*r.Coordination, r.Sessions, since, now)
	}
	return doc
}

// deskBusyOf splits the union of windows by category. The event log's
// layers stack first; the desk sessions' model calls and tool executions
// (by category) count only before eventsFrom, the log's oldest stamp, and
// what nothing covers before it is no_record.
func deskBusyOf(tl deskTimeline, windows []deskSpan, eventsFrom time.Time, sessionModel []deskSpan, sessionTools map[string][]deskSpan) deskBusyMetrics {
	var layers []deskBusyLayer
	add := func(name string, spans []deskSpan) { layers = append(layers, deskBusyLayer{name, spans}) }
	tools := func(keep func(deskToolCall) bool) []deskSpan {
		var out []deskSpan
		for _, c := range tl.tools {
			if keep(c) {
				out = append(out, c.Span)
			}
		}
		return out
	}
	var compactions []deskSpan
	for _, c := range tl.compactions {
		compactions = append(compactions, c.Span)
	}
	add(deskCatCompaction, compactions)
	for _, call := range deskLayer2Calls {
		spans := tools(func(c deskToolCall) bool { return c.Layer2 == call })
		add(deskCatLayer2+call, append(spans, clipBefore(sessionTools[deskCatLayer2+call], eventsFrom)...))
	}
	// A codemode call's inner calls stack above it, so it keeps only its
	// own time.
	for _, nested := range []bool{true, false} {
		for _, kind := range deskToolKinds {
			spans := tools(func(c deskToolCall) bool { return c.Layer2 == "" && c.Nested == nested && c.Kind == kind })
			if !nested {
				spans = append(spans, clipBefore(sessionTools[deskCatTool+kind], eventsFrom)...)
			}
			add(deskCatTool+kind, spans)
		}
	}
	add(deskCatFirstEvent, tl.firstEvent)
	add(deskCatStreaming, tl.streaming)
	add(deskCatModelSession, clipBefore(sessionModel, eventsFrom))
	add(deskCatTurnSetup, tl.setup)
	beforeTurn, afterTurn := deskTurnGaps(windows, tl.runs)
	add(deskCatBeforeTurn, beforeTurn)
	add(deskCatAfterTurn, afterTurn)
	add(deskCatInTurn, tl.runs)
	var earliest time.Time
	for _, w := range windows {
		if earliest.IsZero() || w.Start.Before(earliest) {
			earliest = w.Start
		}
	}
	var preLog []deskSpan
	if !earliest.IsZero() && earliest.Before(eventsFrom) {
		preLog = []deskSpan{{earliest, eventsFrom}}
	}
	add(deskCatNoRecord, preLog)
	cats := classifyDeskBusy(windows, layers, deskCatBetweenTurns)

	var busy, unattributed time.Duration
	for _, d := range cats {
		busy += d
	}
	share := func(d time.Duration) float64 {
		if busy <= 0 {
			return 0
		}
		return float64(d) / float64(busy)
	}
	out := deskBusyMetrics{Seconds: busy.Seconds(), Parts: []deskBusyPart{}, Categories: []deskBusyPart{}}
	groups := map[string]time.Duration{}
	for _, name := range deskBusyCategoryOrder {
		d := cats[name]
		groups[deskBusyGroup(name)] += d
		if deskBusyUnattributed(name) {
			unattributed += d
		}
		if d > 0 {
			out.Categories = append(out.Categories, deskBusyPart{Name: name, Seconds: d.Seconds(), Share: share(d)})
		}
	}
	for _, name := range deskBusyNames {
		out.Parts = append(out.Parts, deskBusyPart{Name: name, Seconds: groups[name].Seconds(), Share: share(groups[name])})
	}
	out.UnattributedSeconds, out.UnattributedShare = unattributed.Seconds(), share(unattributed)
	out.BeforeEventsSeconds = classifyDeskBusy(windows, []deskBusyLayer{{"before", preLog}}, "")["before"].Seconds()
	return out
}

// deskDelegationHops are the gaps the report times, by lifecycle stamp.
var deskDelegationHops = [][2]string{
	{"created", "delivered"},
	{"delivered", "replied"},
	{"replied", "acked"},
	{"created", "acked"},
}

func deskDelegationMetricsOf(r deskMetricsRecords, since, now time.Time) deskDelegationMetrics {
	dm := deskDelegationMetrics{Stamped: map[string]int{}}
	if r.DelegationsErr != nil {
		dm.Unavailable, dm.Error = true, r.DelegationsErr.Error()
		return dm
	}
	gaps := make([][]float64, len(deskDelegationHops))
	for _, d := range r.Delegations {
		if d.CreatedAt.Before(since) || d.CreatedAt.After(now) {
			continue
		}
		if d.CreatedBy == actionCreator {
			dm.Actions++
			continue
		}
		dm.Total++
		if !d.Terminal {
			dm.Open++
		}
		lc := delegationLifecycleOf(d, r.Stamps[d.ID])
		stamps := map[string]time.Time{"created": lc.Created, "delivered": lc.Delivered, "replied": lc.Replied, "acked": lc.Acked}
		for _, name := range []string{"delivered", "replied", "acked"} {
			if !stamps[name].IsZero() {
				dm.Stamped[name]++
			}
		}
		for i, hop := range deskDelegationHops {
			from, to := stamps[hop[0]], stamps[hop[1]]
			if !from.IsZero() && !to.IsZero() && !to.Before(from) {
				gaps[i] = append(gaps[i], to.Sub(from).Seconds())
			}
		}
	}
	for i, hop := range deskDelegationHops {
		dm.Gaps = append(dm.Gaps, deskDelegationGap{From: hop[0], To: hop[1], Seconds: deskDistOf(gaps[i])})
	}
	return dm
}

// fmtDeskSeconds prints seconds as a duration, to the millisecond under a
// second, a tenth under a minute, and the second above.
func fmtDeskSeconds(s float64) string {
	d := time.Duration(s * float64(time.Second))
	switch {
	case d < time.Second:
		d = d.Round(time.Millisecond)
	case d < time.Minute:
		d = d.Round(100 * time.Millisecond)
	default:
		d = d.Round(time.Second)
	}
	return d.String()
}

// fmtDeskCounts prints a count map as "k n, k n", largest first.
func fmtDeskCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s %d", k, m[k])
	}
	return strings.Join(parts, ", ")
}

// deskBusyLabel is how the text report names a busy-time category.
func deskBusyLabel(cat string) string {
	switch cat {
	case deskCatFirstEvent:
		return "model request to first event"
	case deskCatStreaming:
		return "model streaming"
	case deskCatModelSession:
		return "model calls (session record, not split)"
	case deskCatTurnSetup:
		return "turn setup before the request"
	case deskCatBeforeTurn:
		return "accepted, turn not started"
	case deskCatAfterTurn:
		return "turn ended, prompt not completed"
	case deskCatBetweenTurns:
		return "between turns"
	case deskCatInTurn:
		return "in a turn, no step recorded"
	case deskCatNoRecord:
		return "no event or session record"
	case deskCatTool + "other":
		return "other tools"
	case deskCatTool + "mcp":
		return "MCP tools"
	}
	if call, ok := strings.CutPrefix(cat, deskCatLayer2); ok {
		return "Layer 2 " + call
	}
	if kind, ok := strings.CutPrefix(cat, deskCatTool); ok {
		return kind + " tool"
	}
	return cat
}

// renderDeskMetrics prints the report, listing up to rows sessions a role
// in its tokens (all of them for rows <= 0).
func renderDeskMetrics(doc deskMetricsDoc, rows int) string {
	var b strings.Builder
	secs := func(d deskDist) string {
		return fmt.Sprintf("p50 %s, p90 %s, max %s", fmtDeskSeconds(d.P50), fmtDeskSeconds(d.P90), fmtDeskSeconds(d.Max))
	}
	counts := func(d deskDist) string {
		return fmt.Sprintf("p50 %.0f, p90 %.0f, max %.0f (%.0f in all)", d.P50, d.P90, d.Max, d.Total)
	}
	group := func(n int, what string, g deskPromptGroup) string {
		s := fmt.Sprintf("%d %s", n, what)
		if g.AcceptedToCompleted.N > 0 {
			s += ", " + secs(g.AcceptedToCompleted)
		}
		return s
	}
	since := doc.Since.Local().Format("2006-01-02 15:04")
	p := doc.Prompts
	if p.Total == 0 {
		fmt.Fprintf(&b, "No desk prompts since %s.\n", since)
	} else {
		fmt.Fprintf(&b, "Desk prompts since %s: %d (%s); %s.\n", since, p.Total, fmtDeskCounts(p.BySource), fmtDeskCounts(p.ByState))
		fmt.Fprintf(&b, "Submit to accepted: idle %d", p.SubmitToAcceptedIdle.N)
		if p.SubmitToAcceptedIdle.N > 0 {
			fmt.Fprintf(&b, ", %s", secs(p.SubmitToAcceptedIdle))
		}
		fmt.Fprintf(&b, "; queued behind a running turn %d", p.SubmitToAcceptedQueued.N)
		if p.SubmitToAcceptedQueued.N > 0 {
			fmt.Fprintf(&b, ", %s", secs(p.SubmitToAcceptedQueued))
		}
		b.WriteString(".\n")
		if p.AcceptedToCompleted.N > 0 {
			fmt.Fprintf(&b, "Accepted to completed: %s (%d completed).\n", secs(p.AcceptedToCompleted), p.AcceptedToCompleted.N)
			fmt.Fprintf(&b, "Per completed prompt: model calls %s; tool calls %s.\n", counts(p.ModelCalls), counts(p.ToolCalls))
		}
		fmt.Fprintf(&b, "Layer 2: %s; %s; %s.\n",
			group(p.Delegated.Prompts, "delegated (a Layer 2 ask)", p.Delegated),
			group(p.StatusOnly.Prompts, "only checked Layer 2 (status or wait)", p.StatusOnly),
			group(p.DeskAlone.Prompts, "answered by the desk alone", p.DeskAlone))
	}
	if doc.Busy.Seconds > 0 {
		labels := map[string]string{
			"compaction": "compaction", "layer2_tools": "Layer 2 ask/status/wait",
			"other_tools": "other tools", "model_calls": "model calls", "other": "other",
		}
		var parts []string
		for _, part := range doc.Busy.Parts {
			parts = append(parts, fmt.Sprintf("%s %.1f%%", labels[part.Name], 100*part.Share))
		}
		fmt.Fprintf(&b, "Desk busy %s (prompt windows, overlaps counted once): %s.\n", fmtDeskSeconds(doc.Busy.Seconds), strings.Join(parts, ", "))
		cats := slices.Clone(doc.Busy.Categories)
		sort.SliceStable(cats, func(i, j int) bool { return cats[i].Seconds > cats[j].Seconds })
		var named, unattributed []string
		for _, c := range cats {
			s := fmt.Sprintf("%s %s (%.1f%%)", deskBusyLabel(c.Name), fmtDeskSeconds(c.Seconds), 100*c.Share)
			if deskBusyUnattributed(c.Name) {
				unattributed = append(unattributed, s)
			} else {
				named = append(named, s)
			}
		}
		if len(named) > 0 {
			fmt.Fprintf(&b, "  By category: %s.\n", strings.Join(named, ", "))
		}
		fmt.Fprintf(&b, "  Unattributed: %.1f%%", 100*doc.Busy.UnattributedShare)
		if len(unattributed) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(unattributed, ", "))
		}
		b.WriteString(".\n")
		if doc.Busy.BeforeEventsSeconds > 0 {
			from := "there is none"
			if !doc.Busy.EventsFrom.IsZero() {
				from = "it starts " + doc.Busy.EventsFrom.Local().Format("2006-01-02 15:04")
			}
			src := "it comes from the desk's session records"
			if doc.Tokens == nil {
				src = "[desk] metrics_sessions is off, so no session record fills it in"
			}
			fmt.Fprintf(&b, "  %s of it predates the event log (%s); %s.\n", fmtDeskSeconds(doc.Busy.BeforeEventsSeconds), from, src)
		}
	}
	if doc.Busy.OutsidePromptsSeconds > 0 {
		fmt.Fprintf(&b, "Desk turns outside any prompt window: %s.\n", fmtDeskSeconds(doc.Busy.OutsidePromptsSeconds))
	}
	if c := doc.Compactions; c.Count > 0 {
		fmt.Fprintf(&b, "Compactions: %d (%s), %s, %s in all; %d during a prompt.\n",
			c.Count, fmtDeskCounts(c.ByReason), secs(c.Duration), fmtDeskSeconds(c.Duration.Total), c.DuringPrompts)
	} else {
		b.WriteString("Compactions: none.\n")
	}
	d := doc.Delegations
	switch {
	case d.Unavailable:
		fmt.Fprintf(&b, "Delegations: unavailable (%s).\n", d.Error)
	case d.Total == 0:
		fmt.Fprintf(&b, "No delegations created since %s.\n", since)
	default:
		fmt.Fprintf(&b, "Delegations created since %s: %d, %d open", since, d.Total, d.Open)
		if d.Actions > 0 {
			fmt.Fprintf(&b, " (%d desk actions not counted)", d.Actions)
		}
		fmt.Fprintf(&b, "; stamped delivered %d, replied %d, acked %d.\n", d.Stamped["delivered"], d.Stamped["replied"], d.Stamped["acked"])
		for _, g := range d.Gaps {
			hop := g.From + " -> " + g.To
			if g.Seconds.N == 0 {
				fmt.Fprintf(&b, "  %-22s none\n", hop)
				continue
			}
			fmt.Fprintf(&b, "  %-22s %d, p50 %s, p90 %s, max %s\n", hop, g.Seconds.N,
				fmtDeskSeconds(g.Seconds.P50), fmtDeskSeconds(g.Seconds.P90), fmtDeskSeconds(g.Seconds.Max))
		}
	}
	if doc.Tokens != nil {
		renderTokenMetrics(&b, *doc.Tokens, since, rows)
	}
	if doc.Coordination != nil {
		renderCoordinationMetrics(&b, *doc.Coordination, since)
	}
	return b.String()
}
