package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Token totals by role and session, for `quartermaster desk metrics` when
// [desk] metrics_sessions allows (the default). They come from the session
// records the agents already keep:
//
//   - pi sessions, one JSON entry a line: the desk daemon's
//     (<state>/desk/daemon/sessions), the pi-rpc coordinator's
//     (<state>/coordinator/exec/sessions, and exec/tasks/sessions for its
//     task lanes), and each pi worker's (<state>/rpc/<task>/sessions);
//   - Claude Code transcripts (<claude home>/projects/<cwd>/<id>.jsonl, and
//     their subagents' under <id>/subagents), whose role is the working
//     directory they record: the coordinator's home, the desk's directory,
//     or a worktree under the worktree root (a worker's).
//
// Each assistant message is one model call. Its usage splits into fresh
// input, cache read, cache write and output; its context is the prompt it
// sent: input plus cache read plus cache write. Only usage, model names,
// tool names and stamps are kept: never content. Codex sessions are not
// read.

const (
	tokenRoleDesk        = "desk"
	tokenRoleCoordinator = "coordinator"
	tokenRoleWorker      = "worker"

	tokenHarnessPi     = "pi"
	tokenHarnessClaude = "claude"

	// deskMetricsSessionRows is how many sessions a role lists in the text
	// report unless --sessions says otherwise.
	deskMetricsSessionRows = 10
)

var tokenRoles = []string{tokenRoleDesk, tokenRoleCoordinator, tokenRoleWorker}

// deskTokenMetrics is the tokens part of `desk metrics --json`.
type deskTokenMetrics struct {
	Roles []tokenRoleMetrics `json:"roles"`
	// Unreadable counts session files that could not be opened.
	Unreadable int `json:"unreadable,omitempty"`
}

// tokenTotals adds up model calls' usage. Calls counts the calls in a
// session's main context; SideCalls those outside it (a Claude Code
// subagent's, a pi compaction's summary). The token counts cover both.
type tokenTotals struct {
	Calls      int   `json:"calls"`
	SideCalls  int   `json:"side_calls"`
	Input      int64 `json:"input"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	Output     int64 `json:"output"`
}

func (t *tokenTotals) merge(o tokenTotals) {
	t.Calls += o.Calls
	t.SideCalls += o.SideCalls
	t.Input += o.Input
	t.CacheRead += o.CacheRead
	t.CacheWrite += o.CacheWrite
	t.Output += o.Output
}

// all is every token the calls read or wrote.
func (t tokenTotals) all() int64 { return t.Input + t.CacheRead + t.CacheWrite + t.Output }

type tokenRoleMetrics struct {
	Role   string      `json:"role"`
	Totals tokenTotals `json:"totals"`
	// ContextPerCall is over the main-context calls of all the role's
	// sessions.
	ContextPerCall deskDist `json:"context_per_call"`
	// Sessions are those with a call in the window, most tokens first.
	Sessions []tokenSessionMetrics `json:"sessions"`
}

type tokenSessionMetrics struct {
	Harness string `json:"harness"`
	Session string `json:"session"`
	// Label is the session's task, or what it serves: "desk", "layer2",
	// "task lane", or a Claude Code worker's worktree when no worker record
	// names its task.
	Label string `json:"label"`
	// Model is the model most of its main-context calls used.
	Model string    `json:"model,omitempty"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
	// Totals and ContextPerCall cover its calls in the window;
	// ContextPerCall only the main-context ones.
	Totals         tokenTotals `json:"totals"`
	ContextPerCall deskDist    `json:"context_per_call"`
}

// tokenUsage is one model call's usage.
type tokenUsage struct {
	Input, CacheRead, CacheWrite, Output int64
}

// context is the prompt the call sent.
func (u tokenUsage) context() int64 { return u.Input + u.CacheRead + u.CacheWrite }

type tokenCall struct {
	At    time.Time
	Model string
	Usage tokenUsage
	// Side marks a call outside the session's main context.
	Side bool
	// Tools are the names of the tool calls the message made, in order.
	// Names only, never arguments: the coordination section needs to
	// know when a worker first edited, and nothing more.
	Tools []string
}

// tokenSession is one session's calls, as read.
type tokenSession struct {
	Role, Harness, Session, Label string
	Calls                         []tokenCall
	// Truncated marks a session with main-context calls before the read
	// window, so a first-edit figure never mistakes a resumed session
	// for a fresh one.
	Truncated bool
}

// tokenSessionRecords is what desk metrics read from the session records.
type tokenSessionRecords struct {
	Sessions []tokenSession
	// DeskSpans are the desk sessions' model calls and tool executions,
	// for its busy time before its event log.
	DeskSpans  []deskSessionSpan
	Unreadable int
}

// deskSessionSpan is a model call or tool execution a desk pi session
// records.
type deskSessionSpan struct {
	Span deskSpan
	// Model marks a model call; otherwise it is a tool execution of kind
	// Tool (deskToolKind), and Layer2 names the Layer 2 call it makes.
	Model  bool
	Tool   string
	Layer2 string
}

// computeTokenMetrics totals the sessions' calls stamped from since to
// now, by role and by session. A session with no call then is left out.
func computeTokenMetrics(recs tokenSessionRecords, since, now time.Time) deskTokenMetrics {
	byRole := map[string]*tokenRoleMetrics{}
	contexts := map[string][]float64{}
	for _, role := range tokenRoles {
		byRole[role] = &tokenRoleMetrics{Role: role, Sessions: []tokenSessionMetrics{}}
	}
	for _, s := range recs.Sessions {
		r, ok := byRole[s.Role]
		if !ok {
			continue
		}
		sm := tokenSessionMetrics{Harness: s.Harness, Session: s.Session, Label: s.Label}
		var ctx []float64
		models := map[string]int{}
		for _, c := range s.Calls {
			if c.At.Before(since) || c.At.After(now) {
				continue
			}
			if sm.First.IsZero() || c.At.Before(sm.First) {
				sm.First = c.At
			}
			if c.At.After(sm.Last) {
				sm.Last = c.At
			}
			sm.Totals.Input += c.Usage.Input
			sm.Totals.CacheRead += c.Usage.CacheRead
			sm.Totals.CacheWrite += c.Usage.CacheWrite
			sm.Totals.Output += c.Usage.Output
			if c.Side {
				sm.Totals.SideCalls++
				continue
			}
			sm.Totals.Calls++
			ctx = append(ctx, float64(c.Usage.context()))
			if c.Model != "" {
				models[c.Model]++
			}
		}
		if sm.Totals.Calls+sm.Totals.SideCalls == 0 {
			continue
		}
		for m, n := range models {
			if n > models[sm.Model] || (n == models[sm.Model] && m < sm.Model) {
				sm.Model = m
			}
		}
		sm.ContextPerCall = deskDistOf(ctx)
		r.Totals.merge(sm.Totals)
		contexts[s.Role] = append(contexts[s.Role], ctx...)
		r.Sessions = append(r.Sessions, sm)
	}
	out := deskTokenMetrics{Unreadable: recs.Unreadable}
	for _, role := range tokenRoles {
		r := byRole[role]
		r.ContextPerCall = deskDistOf(contexts[role])
		sort.SliceStable(r.Sessions, func(i, j int) bool {
			a, b := r.Sessions[i], r.Sessions[j]
			if a.Totals.all() != b.Totals.all() {
				return a.Totals.all() > b.Totals.all()
			}
			if a.Label != b.Label {
				return a.Label < b.Label
			}
			return a.Session < b.Session
		})
		out.Roles = append(out.Roles, *r)
	}
	return out
}

// readTokenSessions reads every role's session records modified at or
// after from, keeping the calls stamped then and, for the desk's pi
// sessions, their model calls' and tool executions' spans.
func readTokenSessions(cfg Config, from time.Time) tokenSessionRecords {
	var recs tokenSessionRecords
	for _, f := range piTokenSessionFiles(from) {
		r, err := readPiSessionUsage(f.Path, from, f.Role == tokenRoleDesk)
		if err != nil {
			recs.Unreadable++
			continue
		}
		id := r.ID
		if id == "" {
			id = strings.TrimSuffix(filepath.Base(f.Path), ".jsonl")
		}
		recs.Sessions = append(recs.Sessions, tokenSession{Role: f.Role, Harness: tokenHarnessPi, Session: id, Label: f.Label, Calls: r.Calls, Truncated: r.Truncated})
		recs.DeskSpans = append(recs.DeskSpans, r.Spans...)
	}
	root, _ := resolveWorktreeRoot(cfg)
	tasks := map[string]string{}
	for _, w := range listWorkerSessions() {
		if w.SessionID != "" && w.Task != "" {
			tasks[w.SessionID] = w.Task
		}
	}
	for _, path := range claudeTokenSessionFiles(root, from) {
		cwd, calls, truncated, err := readClaudeTranscriptUsage(path, from, false)
		if err != nil {
			recs.Unreadable++
			continue
		}
		role := tokenRoleOfCwd(cwd, root)
		if role == "" {
			continue
		}
		id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		for _, sub := range jsonlFiles(filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents"), from) {
			_, side, _, err := readClaudeTranscriptUsage(sub, from, true)
			if err != nil {
				recs.Unreadable++
				continue
			}
			calls = append(calls, side...)
		}
		label := map[string]string{tokenRoleDesk: "desk", tokenRoleCoordinator: "layer2"}[role]
		if role == tokenRoleWorker {
			if label = tasks[id]; label == "" {
				label = filepath.Base(cwd)
			}
		}
		recs.Sessions = append(recs.Sessions, tokenSession{Role: role, Harness: tokenHarnessClaude, Session: id, Label: label, Calls: calls, Truncated: truncated})
	}
	return recs
}

// tokenSessionFile is a session record to read.
type tokenSessionFile struct {
	Role, Label, Path string
}

// piTokenSessionFiles lists each role's pi session files modified at or
// after from.
func piTokenSessionFiles(from time.Time) []tokenSessionFile {
	var out []tokenSessionFile
	add := func(role, label, dir string) {
		for _, p := range jsonlFiles(dir, from) {
			out = append(out, tokenSessionFile{Role: role, Label: label, Path: p})
		}
	}
	add(tokenRoleDesk, "desk", deskDaemonSessionsDir())
	add(tokenRoleCoordinator, "layer2", filepath.Join(coordinatorExecDir(), "sessions"))
	add(tokenRoleCoordinator, "task lane", filepath.Join(coordinatorExecDir(), "tasks", "sessions"))
	entries, _ := os.ReadDir(rpcRoot())
	for _, e := range entries {
		if e.IsDir() {
			add(tokenRoleWorker, e.Name(), filepath.Join(rpcRoot(), e.Name(), "sessions"))
		}
	}
	return out
}

// jsonlFiles lists dir's .jsonl files modified at or after from.
func jsonlFiles(dir string, from time.Time) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if info, err := e.Info(); err == nil && !info.ModTime().Before(from) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// claudeProjectSlugRE is what Claude Code replaces with "-" when it names
// a project's directory after its working directory.
var claudeProjectSlugRE = regexp.MustCompile(`[^a-zA-Z0-9]`)

func claudeProjectSlug(dir string) string {
	return claudeProjectSlugRE.ReplaceAllString(filepath.Clean(dir), "-")
}

// claudeTokenSessionFiles lists the Claude Code transcripts modified at or
// after from in the project directories named for the coordinator's home,
// the desk's directory, or a worktree under root. Their role is settled
// from the working directory they record (tokenRoleOfCwd).
func claudeTokenSessionFiles(root string, from time.Time) []string {
	projects := filepath.Join(claudeHome(), "projects")
	entries, err := os.ReadDir(projects)
	if err != nil {
		return nil
	}
	coord, desk := claudeProjectSlug(coordinatorHome()), claudeProjectSlug(deskStateDir())
	worktrees := ""
	if root != "" {
		worktrees = claudeProjectSlug(root) + "-"
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || (name != coord && name != desk && (worktrees == "" || !strings.HasPrefix(name, worktrees))) {
			continue
		}
		out = append(out, jsonlFiles(filepath.Join(projects, name), from)...)
	}
	return out
}

// tokenRoleOfCwd is the role of a Claude Code session working in cwd, or
// "" for none.
func tokenRoleOfCwd(cwd, root string) string {
	switch {
	case cwd == "":
		return ""
	case inside(cwd, coordinatorHome()):
		return tokenRoleCoordinator
	case inside(cwd, deskStateDir()):
		return tokenRoleDesk
	case root != "" && inside(cwd, root) && filepath.Clean(cwd) != filepath.Clean(root):
		return tokenRoleWorker
	}
	return ""
}

// readClaudeTranscriptUsage reads a Claude Code transcript's working
// directory and its assistant calls stamped at or after from, all marked
// side when it is a subagent's. Claude Code writes a line per content
// block, each with its message's usage, so a message counts once, with
// its last line's usage.
func readClaudeTranscriptUsage(path string, from time.Time, side bool) (string, []tokenCall, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil, false, err
	}
	defer f.Close()
	var (
		cwd       string
		calls     []tokenCall
		truncated bool
		byID      = map[string]int{}
	)
	forEachLine(f, deskDaemonRPCMaxRecord, func(line []byte) bool {
		if cwd == "" && bytes.Contains(line, []byte(`"cwd":"`)) {
			var h struct {
				Cwd string `json:"cwd"`
			}
			if json.Unmarshal(line, &h) == nil {
				cwd = h.Cwd
			}
		}
		if !bytes.Contains(line, []byte(`"type":"assistant"`)) || !bytes.Contains(line, []byte(`"usage"`)) {
			return true
		}
		var e struct {
			Type        string    `json:"type"`
			Timestamp   time.Time `json:"timestamp"`
			IsSidechain bool      `json:"isSidechain"`
			RequestID   string    `json:"requestId"`
			Message     struct {
				ID    string `json:"id"`
				Model string `json:"model"`
				Usage *struct {
					Input      int64 `json:"input_tokens"`
					CacheWrite int64 `json:"cache_creation_input_tokens"`
					CacheRead  int64 `json:"cache_read_input_tokens"`
					Output     int64 `json:"output_tokens"`
				} `json:"usage"`
				Content []struct {
					Type string `json:"type"`
					Name string `json:"name"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.Message.Usage == nil {
			return true
		}
		u := tokenUsage{Input: e.Message.Usage.Input, CacheRead: e.Message.Usage.CacheRead, CacheWrite: e.Message.Usage.CacheWrite, Output: e.Message.Usage.Output}
		if u == (tokenUsage{}) {
			return true // a synthetic message: no model call
		}
		if e.Timestamp.Before(from) {
			if !side && !e.IsSidechain {
				truncated = true
			}
			return true
		}
		c := tokenCall{At: e.Timestamp, Model: e.Message.Model, Usage: u, Side: side || e.IsSidechain}
		for _, b := range e.Message.Content {
			if b.Type == "tool_use" && b.Name != "" {
				c.Tools = append(c.Tools, b.Name)
			}
		}
		key := e.Message.ID
		if key == "" {
			key = e.RequestID
		}
		if i, ok := byID[key]; ok && key != "" {
			// A line per content block: keep the last line's usage and
			// every block's tool.
			c.Tools = append(calls[i].Tools, c.Tools...)
			calls[i] = c
			return true
		}
		byID[key] = len(calls)
		calls = append(calls, c)
		return true
	})
	return cwd, calls, truncated, nil
}

// piSessionUsage is what desk metrics read from a pi session file.
type piSessionUsage struct {
	ID    string
	Calls []tokenCall
	// Spans are kept when asked for.
	Spans []deskSessionSpan
	// Truncated marks main-context calls before the read window (a
	// fork's copied entries, before its header, don't count).
	Truncated bool
}

// piTokenUsage is a pi message's or compaction's usage.
type piTokenUsage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
}

func (u piTokenUsage) usage() tokenUsage {
	return tokenUsage{Input: u.Input, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output}
}

// readPiSessionUsage reads a pi session file's id and its model calls
// stamped at or after from: each assistant message, and each compaction's
// summary as a side call. With spans it keeps each assistant message's
// span, from its request (message.timestamp) for its durationMs, and each
// tool result's, its durationMs up to its timestamp, with the Layer 2 call
// the tool call's command or code makes. Nothing stamped before the
// session's header counts: a fork (rpcforksession.go) copies its source's
// entries, stamps and usage included, and they are the source's calls.
func readPiSessionUsage(path string, from time.Time, spans bool) (piSessionUsage, error) {
	f, err := os.Open(path)
	if err != nil {
		return piSessionUsage{}, err
	}
	defer f.Close()
	var out piSessionUsage
	var header time.Time
	layer2 := map[string]string{} // tool call id -> its Layer 2 call
	forEachLine(f, deskDaemonRPCMaxRecord, func(line []byte) bool {
		switch {
		case out.ID == "" && bytes.Contains(line, []byte(`"type":"session"`)):
			var h struct {
				Type      string    `json:"type"`
				ID        string    `json:"id"`
				Timestamp time.Time `json:"timestamp"`
			}
			if json.Unmarshal(line, &h) == nil && h.Type == "session" {
				out.ID = h.ID
				header = h.Timestamp
				if h.Timestamp.After(from) {
					from = h.Timestamp
				}
			}
			return true
		case bytes.Contains(line, []byte(`"type":"compaction"`)),
			bytes.Contains(line, []byte(`"role":"assistant"`)),
			spans && bytes.Contains(line, []byte(`"role":"toolResult"`)):
		default:
			return true
		}
		var e struct {
			Type      string        `json:"type"`
			Timestamp time.Time     `json:"timestamp"`
			Usage     *piTokenUsage `json:"usage"`
			Message   *struct {
				Role       string        `json:"role"`
				Model      string        `json:"model"`
				Usage      *piTokenUsage `json:"usage"`
				Timestamp  int64         `json:"timestamp"`
				DurationMs int64         `json:"durationMs"`
				ToolCallID string        `json:"toolCallId"`
				ToolName   string        `json:"toolName"`
				Content    []struct {
					Type string `json:"type"`
					Name string `json:"name"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil {
			return true
		}
		if e.Type == "compaction" {
			if e.Usage != nil && !e.Timestamp.Before(from) {
				out.Calls = append(out.Calls, tokenCall{At: e.Timestamp, Usage: e.Usage.usage(), Side: true})
			}
			return true
		}
		m := e.Message
		if e.Type != "message" || m == nil {
			return true
		}
		switch m.Role {
		case "assistant":
			if m.Usage != nil {
				if u := m.Usage.usage(); u != (tokenUsage{}) {
					if e.Timestamp.Before(from) {
						// Before the header is a fork's copied
						// source; between header and window is this
						// session's own earlier work.
						if header.IsZero() || !e.Timestamp.Before(header) {
							out.Truncated = true
						}
					} else {
						c := tokenCall{At: e.Timestamp, Model: m.Model, Usage: u}
						for _, b := range m.Content {
							if b.Type == "toolCall" && b.Name != "" {
								c.Tools = append(c.Tools, b.Name)
							}
						}
						out.Calls = append(out.Calls, c)
					}
				}
			}
			if !spans {
				return true
			}
			if m.Timestamp > 0 {
				start, end := time.UnixMilli(m.Timestamp), e.Timestamp
				if m.DurationMs > 0 {
					end = start.Add(time.Duration(m.DurationMs) * time.Millisecond)
				}
				if end.After(start) && !end.Before(from) {
					out.Spans = append(out.Spans, deskSessionSpan{Span: deskSpan{start, end}, Model: true})
				}
			}
			if bytes.Contains(line, []byte(`"toolCall"`)) {
				maps.Copy(layer2, piToolCallsLayer2(line))
			}
		case "toolResult":
			end := e.Timestamp
			if m.Timestamp > 0 {
				end = time.UnixMilli(m.Timestamp)
			}
			if m.DurationMs > 0 && !end.Before(from) {
				start := end.Add(-time.Duration(m.DurationMs) * time.Millisecond)
				out.Spans = append(out.Spans, deskSessionSpan{Span: deskSpan{start, end}, Tool: deskToolKind(m.ToolName), Layer2: layer2[m.ToolCallID]})
			}
			delete(layer2, m.ToolCallID)
		}
		return true
	})
	return out, nil
}

// piToolCallsLayer2 maps an assistant message's tool calls that call
// Layer 2, by the command or code they run, to the call they make.
func piToolCallsLayer2(line []byte) map[string]string {
	var a struct {
		Message struct {
			Content []struct {
				Type      string          `json:"type"`
				ID        string          `json:"id"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &a) != nil {
		return nil
	}
	out := map[string]string{}
	for _, c := range a.Message.Content {
		if c.Type != "toolCall" || c.ID == "" {
			continue
		}
		var args struct {
			Command json.RawMessage `json:"command"`
			Code    json.RawMessage `json:"code"`
		}
		_ = json.Unmarshal(c.Arguments, &args)
		var cmd, code string
		_ = json.Unmarshal(args.Command, &cmd)
		_ = json.Unmarshal(args.Code, &code)
		if call := deskLayer2Call(cmd + "\n" + code); call != "" {
			out[c.ID] = call
		}
	}
	return out
}

// fmtTokenCount prints a token count to three significant figures or so:
// 950, 12.3k, 568M, 1.20B. Each bound is where the shorter form would
// round up to the next.
func fmtTokenCount(n float64) string {
	switch {
	case n < 999.5:
		return fmt.Sprintf("%.0f", n)
	case n < 99950:
		return fmt.Sprintf("%.1fk", n/1e3)
	case n < 999500:
		return fmt.Sprintf("%.0fk", n/1e3)
	case n < 99.95e6:
		return fmt.Sprintf("%.1fM", n/1e6)
	case n < 999.5e6:
		return fmt.Sprintf("%.0fM", n/1e6)
	}
	return fmt.Sprintf("%.2fB", n/1e9)
}

// renderTokenMetrics prints the token totals, listing up to rows sessions
// a role (all of them for rows <= 0).
func renderTokenMetrics(b *strings.Builder, t deskTokenMetrics, since string, rows int) {
	totals := func(x tokenTotals) string {
		return fmt.Sprintf("input %s, cache read %s, cache write %s, output %s",
			fmtTokenCount(float64(x.Input)), fmtTokenCount(float64(x.CacheRead)), fmtTokenCount(float64(x.CacheWrite)), fmtTokenCount(float64(x.Output)))
	}
	calls := func(x tokenTotals) string {
		s := fmt.Sprintf("%d %s", x.Calls, plural(x.Calls, "call"))
		if x.SideCalls > 0 {
			s += fmt.Sprintf(" (+%d side)", x.SideCalls)
		}
		return s
	}
	context := func(d deskDist) string {
		if d.N == 0 {
			return ""
		}
		return fmt.Sprintf("; context p50 %s, p90 %s, max %s", fmtTokenCount(d.P50), fmtTokenCount(d.P90), fmtTokenCount(d.Max))
	}
	fmt.Fprintf(b, "Tokens since %s (input is fresh input; context per call is input plus cache read and write):\n", since)
	for _, r := range t.Roles {
		if len(r.Sessions) == 0 {
			fmt.Fprintf(b, "  %s: none.\n", r.Role)
			continue
		}
		fmt.Fprintf(b, "  %s: %d %s, %s: %s%s.\n", r.Role, len(r.Sessions), plural(len(r.Sessions), "session"), calls(r.Totals), totals(r.Totals), context(r.ContextPerCall))
		for i, s := range r.Sessions {
			if rows > 0 && i == rows {
				fmt.Fprintf(b, "    ... %d more (--sessions 0 lists them all).\n", len(r.Sessions)-rows)
				break
			}
			id := s.Session
			if len(id) > 8 {
				id = id[:8]
			}
			model := ""
			if s.Model != "" {
				model = " " + s.Model
			}
			fmt.Fprintf(b, "    %s %s %s%s: %s: %s%s.\n", s.Label, s.Harness, id, model, calls(s.Totals), totals(s.Totals), context(s.ContextPerCall))
		}
	}
	if t.Unreadable > 0 {
		fmt.Fprintf(b, "  %d session %s could not be read.\n", t.Unreadable, plural(t.Unreadable, "file"))
	}
}
