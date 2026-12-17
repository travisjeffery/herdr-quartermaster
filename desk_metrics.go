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
//     (delegations.go).
//
// It is read-only and prints aggregates only: never a prompt's, a
// message's or a tool call's text. Layer 2 may run it as well as the desk
// session: it acts for no one.

const (
	deskMetricsVersion = 1
	deskMetricsUsage   = "usage: quartermaster desk metrics [--since 24h|Nd|YYYY-MM-DD] [--json]"
	// deskMetricsLookback is how far before --since the transcript is read,
	// so a turn or a compaction already running when the first prompt in
	// the window came in still counts as one it queued behind.
	deskMetricsLookback = 6 * time.Hour
)

func init() {
	registerSubcommand(cmdParentDesk, registeredCommand{
		Name:  "metrics",
		Usage: "[--since 24h|Nd|YYYY-MM-DD] [--json]",
		Run:   deskMetricsCmd,
	})
}

// deskMetricsCmd is `quartermaster desk metrics`.
func deskMetricsCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk metrics", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sinceArg := fs.String("since", "24h", "report prompts submitted and delegations created since then: Nh, Nd or YYYY-MM-DD")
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
	}
	now := time.Now()
	since, err := parseSince(*sinceArg, now)
	if err != nil {
		return err
	}
	doc, err := loadDeskMetrics(since, now)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(env.Stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		return enc.Encode(doc)
	}
	_, err = io.WriteString(env.Stdout, renderDeskMetrics(doc))
	return err
}

// loadDeskMetrics reads the records and summarizes them. A delegation store
// that can't be read leaves the prompt figures standing.
func loadDeskMetrics(since, now time.Time) (deskMetricsDoc, error) {
	inputs, err := listDeskInputs()
	if err != nil {
		return deskMetricsDoc{}, fmt.Errorf("desk inputs: %w", err)
	}
	path := deskDaemonTranscriptPath()
	events, err := readDeskTranscript([]string{path + ".1", path}, since.Add(-deskMetricsLookback))
	if err != nil {
		return deskMetricsDoc{}, fmt.Errorf("desk transcript: %w", err)
	}
	recs := deskMetricsRecords{Inputs: inputs, Events: events}
	recs.Delegations, recs.DelegationsErr = ListDelegations()
	if recs.DelegationsErr == nil {
		recs.Stamps, recs.DelegationsErr = readDelegationStamps()
	}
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
	Seconds float64        `json:"seconds"`
	Parts   []deskBusyPart `json:"parts"`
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
}

// deskTranscriptEvent is the timing of one desk RPC event: never its
// content.
type deskTranscriptEvent struct {
	At   time.Time
	Type string
	// Role is a message's role, on message_start and message_end.
	Role string
	// ToolID is the tool call's id, on tool_execution_start and _end.
	ToolID string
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
				At time.Time `json:"at"`
			} `json:"_quartermaster"`
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &h) != nil || h.Q.At.IsZero() {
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
				Role string `json:"role"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &m) != nil || m.Message.Role != "assistant" {
			return deskTranscriptEvent{}, false
		}
		ev.Role = m.Message.Role
	case "tool_execution_start":
		var t struct {
			ToolCallID string          `json:"toolCallId"`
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
}

// deskTimeline is the desk's activity, folded from its transcript events.
type deskTimeline struct {
	runs        []deskSpan // agent_start to agent_end
	compactions []deskCompaction
	// model are the model calls: each from its turn's start (or, for a
	// second call in one turn, its message_start) to its message_end.
	model []deskSpan
	tools []deskToolCall
}

func deskTimelineOf(events []deskTranscriptEvent) deskTimeline {
	var (
		tl                                        deskTimeline
		runStart, compStart, turnStart, callStart time.Time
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
			callStart = e.At
			if !turnStart.IsZero() && !turnStart.After(e.At) && !turnStart.Before(lastModelEnd) {
				callStart = turnStart
			}
		case "message_end":
			if e.Role == "assistant" && !callStart.IsZero() {
				tl.model = append(tl.model, deskSpan{callStart, e.At})
				lastModelEnd, callStart = e.At, time.Time{}
			}
		case "tool_execution_start":
			if e.ToolID != "" {
				open[e.ToolID] = deskToolCall{Span: deskSpan{Start: e.At}, Layer2: e.Layer2}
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

// The parts of the desk's busy time, highest precedence first: an instant
// in several (a Layer 2 call inside a codemode call, a model call spanning
// a compaction) counts toward the first.
const (
	deskBusyCompaction = iota
	deskBusyLayer2
	deskBusyTools
	deskBusyModel
	deskBusyOther
	deskBusyParts
)

var deskBusyNames = [deskBusyParts]string{"compaction", "layer2_tools", "other_tools", "model_calls", "other"}

// classifyDeskBusy splits the union of windows into the busy parts: each
// instant in a window counts toward the first layer active then, else
// toward other. The parts add up to the union exactly.
func classifyDeskBusy(windows []deskSpan, layers [deskBusyOther][]deskSpan) [deskBusyParts]time.Duration {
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
	for l, spans := range layers {
		for _, s := range spans {
			add(l, s)
		}
	}
	sort.SliceStable(edges, func(i, j int) bool { return edges[i].at.Before(edges[j].at) })
	var (
		out       [deskBusyParts]time.Duration
		active    [deskBusyOther]int
		inWindows int
		prev      time.Time
	)
	for _, e := range edges {
		if inWindows > 0 && e.at.After(prev) {
			part := deskBusyOther
			for l := range active {
				if active[l] > 0 {
					part = l
					break
				}
			}
			out[part] += e.at.Sub(prev)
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
	for _, m := range tl.model {
		if sp := owner(m.End); sp != nil {
			sp.models++
		}
	}
	for _, c := range tl.tools {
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

	// Busy time: the union of the selected prompts' windows, by part.
	var layers [deskBusyOther][]deskSpan
	for _, c := range tl.compactions {
		layers[deskBusyCompaction] = append(layers[deskBusyCompaction], c.Span)
	}
	for _, c := range tl.tools {
		if c.Layer2 != "" {
			layers[deskBusyLayer2] = append(layers[deskBusyLayer2], c.Span)
		} else {
			layers[deskBusyTools] = append(layers[deskBusyTools], c.Span)
		}
	}
	layers[deskBusyModel] = tl.model
	parts := classifyDeskBusy(selWindows, layers)
	var busy time.Duration
	for _, d := range parts {
		busy += d
	}
	doc.Busy.Seconds = busy.Seconds()
	doc.Busy.Parts = make([]deskBusyPart, 0, deskBusyParts)
	for i, d := range parts {
		part := deskBusyPart{Name: deskBusyNames[i], Seconds: d.Seconds()}
		if busy > 0 {
			part.Share = float64(d) / float64(busy)
		}
		doc.Busy.Parts = append(doc.Busy.Parts, part)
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
	return doc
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

func renderDeskMetrics(doc deskMetricsDoc) string {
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
	return b.String()
}
