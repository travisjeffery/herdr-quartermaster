package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// activity.go is the harness activity feed: harness hooks (Claude Code's
// hooks, Codex's notify program, or anything that can pipe JSON) report what
// a session is doing through `quartermaster activity emit`, one short,
// secret-free row per event, so the ticker, the CLI and the Desk read a
// session's state instead of inferring it from transcripts and pane screens.
// Rows land in qm_core.activity_events under the Postgres store, else in
// <state dir>/activity/events.jsonl. See docs/activity.md.

// ActivityEvent is one recorded hook event.
type ActivityEvent = store.ActivityEvent

const (
	activityDirName       = "activity"
	activityFileName      = "events.jsonl"
	activityLockName      = "events.lock"
	activityLogName       = "emit.log"
	activityLogMaxBytes   = 1 << 20
	activityInputMaxBytes = 1 << 20

	activityRetention      = 7 * 24 * time.Hour
	activityPruneEvery     = time.Hour
	activityStaleAfter     = 15 * time.Minute
	activitySessionsWindow = 24 * time.Hour
	activityTailPerSession = 20
)

// activityEmitTimeout bounds one emit end to end: a hook never waits longer.
var activityEmitTimeout = 2 * time.Second

func init() {
	registerCommand(registeredCommand{
		Name:  "activity",
		Usage: "[--task T] [--since 1h] [--json] | sessions | emit | hooks --print   harness activity feed (docs/activity.md)",
		Run: func(env commandEnv, args []string) error {
			return activityCmd(env.Stdin, env.Stdout, env.Getenv, args)
		},
	})
	registerTickHook(tickHook{Name: "activity.prune", Run: activityPruneTickHook})
}

const activityUsage = `usage:
  quartermaster activity [--task T] [--since 1h] [--limit N] [--json]
  quartermaster activity sessions [--since 24h] [--stale 15m] [--json]
  quartermaster activity emit [--harness claude|codex|pi|other] [JSON]
  quartermaster activity hooks --print [--harness claude|codex]
  quartermaster activity prune [--keep 7d]

emit reads one hook payload (from its argument, else stdin), records one
short event and always exits 0 within 2s. hooks --print prints the harness
configuration that wires a session's hooks to emit. See docs/activity.md.
`

// isActivityInvocation reports whether args run the activity command, which
// needs no repo, config or directory migration (main runs it first).
func isActivityInvocation(args []string) bool {
	return len(args) > 0 && args[0] == "activity"
}

func activityCmd(stdin io.Reader, stdout io.Writer, getenv func(string) string, args []string) error {
	if getenv == nil {
		getenv = os.Getenv
	}
	sub := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "":
		return activityListCmd(stdout, args)
	case "emit":
		activityEmit(activityEmitEnv{Stdin: stdin, Getenv: getenv}, args)
		return nil
	case "sessions":
		return activitySessionsCmd(stdout, args)
	case "hooks":
		return activityHooksCmd(stdout, args)
	case "prune":
		return activityPruneCmd(stdout, args)
	case "help":
		_, err := io.WriteString(stdout, activityUsage)
		return err
	}
	return fmt.Errorf("unknown activity command %q\n\n%s", sub, activityUsage)
}

// ---------------------------------------------------------------------------
// Persistence: Postgres when configured, else JSONL under the state dir.

func activityDir() string { return filepath.Join(stateDir(), activityDirName) }

// recordActivity normalizes and stores ev. Under a configured Postgres store
// that can't be opened it fails rather than splitting the feed into a file.
func recordActivity(ctx context.Context, ev ActivityEvent) (ActivityEvent, error) {
	ev, err := store.NormalizeActivityEvent(ev)
	if err != nil {
		return ActivityEvent{}, err
	}
	rt, ok, err := openRuntimePG(ctx)
	if err != nil {
		return ActivityEvent{}, err
	}
	if ok {
		if rt.activity == nil {
			return ActivityEvent{}, fmt.Errorf("%w: activity store unavailable", store.ErrUnavailable)
		}
		return rt.activity.Append(ctx, ev)
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return ActivityEvent{}, err
	}
	return ev, withActivityFileLock(func() error { return appendActivityLine(b) })
}

func withActivityFileLock(fn func() error) error {
	dir := activityDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lf, err := os.OpenFile(filepath.Join(dir, activityLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock activity feed: %w", err)
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func appendActivityLine(line []byte) error {
	if bytes.ContainsAny(line, "\r\n") {
		return errors.New("activity record contains embedded newline")
	}
	f, err := os.OpenFile(filepath.Join(activityDir(), activityFileName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return errors.Join(err, f.Close())
}

// readActivityFile returns every well-formed event in file order; damaged
// lines are skipped.
func readActivityFile() ([]ActivityEvent, error) {
	f, err := os.Open(filepath.Join(activityDir(), activityFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []ActivityEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	var seq int64
	for sc.Scan() {
		var ev ActivityEvent
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.At.IsZero() || ev.SessionID == "" {
			continue
		}
		seq++
		ev.ID = seq
		out = append(out, ev)
	}
	return out, sc.Err()
}

func listActivity(ctx context.Context, filter store.ActivityFilter) ([]ActivityEvent, error) {
	rt, ok, err := openRuntimePG(ctx)
	if err != nil {
		return nil, err
	}
	if ok && rt.activity != nil {
		return rt.activity.List(ctx, filter)
	}
	all, err := readActivityFile()
	if err != nil {
		return nil, err
	}
	var out []ActivityEvent
	for _, ev := range all {
		if (!filter.Since.IsZero() && ev.At.Before(filter.Since)) || (filter.Task != "" && ev.Task != filter.Task) {
			continue
		}
		out = append(out, ev)
	}
	if filter.Limit > 0 && len(out) > filter.Limit {
		out = out[len(out)-filter.Limit:]
	}
	return out, nil
}

func tailActivity(ctx context.Context, since time.Time, perSession int) ([]ActivityEvent, error) {
	rt, ok, err := openRuntimePG(ctx)
	if err != nil {
		return nil, err
	}
	if ok && rt.activity != nil {
		return rt.activity.Tail(ctx, since, perSession)
	}
	all, err := listActivity(ctx, store.ActivityFilter{Since: since})
	if err != nil {
		return nil, err
	}
	count := map[string]int{}
	var keep []ActivityEvent
	for i := len(all) - 1; i >= 0; i-- {
		k := activitySessionKey(all[i])
		if count[k] < perSession {
			count[k]++
			keep = append(keep, all[i])
		}
	}
	slices.Reverse(keep)
	return keep, nil
}

func pruneActivity(ctx context.Context, before time.Time) (int64, error) {
	rt, ok, err := openRuntimePG(ctx)
	if err != nil {
		return 0, err
	}
	if ok {
		if rt.remote || rt.activity == nil {
			return 0, nil
		}
		return rt.activity.Prune(ctx, before)
	}
	path := filepath.Join(activityDir(), activityFileName)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	var pruned int64
	err = withActivityFileLock(func() error {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var kept bytes.Buffer
		for line := range bytes.Lines(raw) {
			var ev ActivityEvent
			if json.Unmarshal(bytes.TrimSpace(line), &ev) != nil || ev.At.IsZero() || ev.At.Before(before) {
				pruned++
				continue
			}
			kept.Write(bytes.TrimRight(line, "\n"))
			kept.WriteByte('\n')
		}
		if pruned == 0 {
			return nil
		}
		return writeAtomicPrivate(path, kept.Bytes())
	})
	return pruned, err
}

// activityLastPrune is when the tick hook last pruned (unix nanoseconds).
var activityLastPrune atomic.Int64

// activityPruneTickHook drops events past retention at most once an hour.
func activityPruneTickHook(t Ticker, p tickPass) error {
	last := activityLastPrune.Load()
	if last != 0 && p.Now.Sub(time.Unix(0, last)) < activityPruneEvery {
		return nil
	}
	if !activityLastPrune.CompareAndSwap(last, p.Now.UnixNano()) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	n, err := pruneActivity(ctx, p.Now.Add(-activityRetention))
	if err != nil {
		return fmt.Errorf("prune activity: %w", err)
	}
	if n > 0 && t.log != nil {
		t.log.Printf("activity: pruned %d event(s) older than %s", n, activityRetention)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Session state.

// Session states.
const (
	activityStateWorking = "working"
	activityStateWaiting = "waiting_on_user"
	activityStateIdle    = "idle"
	activityStateEnded   = "ended"
	activityStateStale   = "stale"
)

// ActivitySession is one session's current state, derived from its latest
// events.
type ActivitySession struct {
	SessionID  string    `json:"session_id"`
	Harness    string    `json:"harness"`
	Task       string    `json:"task,omitempty"`
	Pane       string    `json:"pane,omitempty"`
	Cwd        string    `json:"cwd,omitempty"`
	State      string    `json:"state"`
	Tool       string    `json:"tool,omitempty"`
	LastTool   string    `json:"last_tool,omitempty"`
	LastKind   string    `json:"last_kind"`
	Summary    string    `json:"summary,omitempty"`
	LastAt     time.Time `json:"last_at"`
	AgeSeconds int64     `json:"age_seconds"`
}

func activitySessionKey(ev ActivityEvent) string { return ev.Harness + "\x00" + ev.SessionID }

var activityStateRank = map[string]int{
	activityStateWaiting: 0, activityStateWorking: 1, activityStateStale: 2, activityStateIdle: 3, activityStateEnded: 4,
}

// deriveActivitySessions folds events (oldest first) into one state per
// session: working after session_start, prompt or a tool event (stale once
// quiet for staleAfter), waiting_on_user after a permission or idle prompt,
// idle after stop, ended after session_end. A plain notification never
// changes the state. Sessions waiting on the user sort first, then by
// recency.
func deriveActivitySessions(events []ActivityEvent, now time.Time, staleAfter time.Duration) []ActivitySession {
	sorted := slices.Clone(events)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].At.Equal(sorted[j].At) {
			return sorted[i].At.Before(sorted[j].At)
		}
		return sorted[i].ID < sorted[j].ID
	})
	byKey := map[string]*ActivitySession{}
	stateKind := map[string]string{}
	var order []string
	for _, ev := range sorted {
		k := activitySessionKey(ev)
		s := byKey[k]
		if s == nil {
			s = &ActivitySession{SessionID: ev.SessionID, Harness: ev.Harness}
			byKey[k] = s
			order = append(order, k)
		}
		if ev.Task != "" {
			s.Task = ev.Task
		}
		if ev.Pane != "" {
			s.Pane = ev.Pane
		}
		if ev.Cwd != "" {
			s.Cwd = ev.Cwd
		}
		s.LastAt, s.LastKind = ev.At, ev.Kind
		if ev.Summary != "" {
			s.Summary = ev.Summary
		}
		switch ev.Kind {
		case store.ActivityToolStart:
			s.Tool, s.LastTool = ev.Tool, ev.Tool
		case store.ActivityToolEnd:
			s.Tool = ""
			if ev.Tool != "" {
				s.LastTool = ev.Tool
			}
		case store.ActivityPrompt, store.ActivityStop, store.ActivitySessionStart, store.ActivitySessionEnd:
			s.Tool = ""
		}
		if ev.Kind != store.ActivityNotification {
			stateKind[k] = ev.Kind
		}
	}
	out := make([]ActivitySession, 0, len(order))
	for _, k := range order {
		s := byKey[k]
		age := now.Sub(s.LastAt)
		if age < 0 {
			age = 0
		}
		s.AgeSeconds = int64(age / time.Second)
		switch stateKind[k] {
		case store.ActivityWaitingOnUser:
			s.State = activityStateWaiting
		case store.ActivityStop:
			s.State = activityStateIdle
		case store.ActivitySessionEnd:
			s.State = activityStateEnded
		default:
			s.State = activityStateWorking
			if staleAfter > 0 && age > staleAfter {
				s.State = activityStateStale
			}
		}
		if s.State != activityStateWorking {
			s.Tool = ""
		}
		out = append(out, *s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := activityStateRank[out[i].State], activityStateRank[out[j].State]
		if ri != rj {
			return ri < rj
		}
		return out[i].LastAt.After(out[j].LastAt)
	})
	return out
}

// loadActivitySessions derives every session seen within window.
func loadActivitySessions(ctx context.Context, now time.Time, window, staleAfter time.Duration) ([]ActivitySession, error) {
	events, err := tailActivity(ctx, now.Add(-window), activityTailPerSession)
	if err != nil {
		return nil, err
	}
	return deriveActivitySessions(events, now, staleAfter), nil
}

// activityWake returns a channel closed on the next recorded event and
// whether that wakeup is live (Postgres LISTEN); when it isn't, callers poll.
func activityWake(ctx context.Context) (<-chan struct{}, bool) {
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok || rt.remote {
		return nil, false
	}
	ln, err := rt.activityListener()
	if err != nil {
		return nil, false
	}
	return ln.Subscribe(ctx)
}

// ---------------------------------------------------------------------------
// emit: hook payload -> one event. Never fails, never blocks a hook.

type activityEmitEnv struct {
	Stdin   io.Reader
	Getenv  func(string) string
	Now     func() time.Time
	Timeout time.Duration
	// Record stores the event (recordActivity when nil).
	Record func(context.Context, ActivityEvent) (ActivityEvent, error)
	// LogPath receives failures (<state dir>/activity/emit.log when "").
	LogPath string
}

// activityEmit records the hook payload in args (its last argument, as Codex
// passes it) or on stdin (as Claude Code passes it). Every failure is
// logged and swallowed, and it returns within the timeout whatever the
// store does, so a hook can never break or stall its session.
func activityEmit(env activityEmitEnv, args []string) {
	timeout := env.Timeout
	if timeout <= 0 {
		timeout = activityEmitTimeout
	}
	logf := func(format string, a ...any) { activityEmitLog(env.LogPath, fmt.Sprintf(format, a...)) }
	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				logf("emit panic: %v", r)
			}
		}()
		if err := activityEmitOnce(ctx, env, args); err != nil {
			logf("emit: %v", err)
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
		logf("emit: gave up after %s", timeout)
	}
}

func activityEmitOnce(ctx context.Context, env activityEmitEnv, args []string) error {
	getenv := env.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	harness := ""
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--harness" && i+1 < len(args):
			harness = args[i+1]
			i++
		case strings.HasPrefix(a, "--harness="):
			harness = strings.TrimPrefix(a, "--harness=")
		case strings.HasPrefix(a, "-"):
			// Unknown flags are ignored: a newer hook config never fails.
		default:
			pos = append(pos, a)
		}
	}
	var raw []byte
	if len(pos) > 0 && strings.HasPrefix(strings.TrimSpace(pos[len(pos)-1]), "{") {
		raw = []byte(pos[len(pos)-1])
	} else if env.Stdin != nil {
		b, err := activityReadInput(ctx, env.Stdin)
		if err != nil {
			return fmt.Errorf("read payload: %w", err)
		}
		raw = b
	}
	ev, err := parseActivityPayload(raw, harness)
	if err != nil {
		return err
	}
	ev.Task = strings.TrimSpace(getenv("QUARTERMASTER_BEAD"))
	// Only a session in a herdr pane has one; a headless worker never claims
	// the pane of whoever dispatched it (workers.go).
	if getenv(workerModeEnv) != "headless" {
		ev.Pane = strings.TrimSpace(getenv("HERDR_PANE_ID"))
	}
	if ev.SessionID == "" {
		ev.SessionID = "unknown"
		if ev.Pane != "" {
			ev.SessionID = "pane:" + ev.Pane
		}
	}
	if env.Now != nil {
		ev.At = env.Now()
	} else {
		ev.At = time.Now()
	}
	record := env.Record
	if record == nil {
		record = recordActivity
	}
	// The task's session record learns the session ID before the event is
	// stored, so a failed store write never loses the resume handle.
	noteWorkerSessionEvent(ev)
	noteLayer2SessionEvent(getenv, ev.SessionID, ev.At) // coordinator_claude.go
	_, err = record(ctx, ev)
	return err
}

// activityReadInput reads at most activityInputMaxBytes, giving up with ctx
// (a hook whose stdin never closes still returns).
func activityReadInput(ctx context.Context, r io.Reader) ([]byte, error) {
	type res struct {
		b   []byte
		err error
	}
	ch := make(chan res, 1)
	go func() {
		b, err := io.ReadAll(io.LimitReader(r, activityInputMaxBytes))
		ch <- res{b, err}
	}()
	select {
	case r := <-ch:
		return r.b, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func activityEmitLog(path, msg string) {
	if path == "" {
		path = filepath.Join(activityDir(), activityLogName)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	if st, err := os.Stat(path); err == nil && st.Size() > activityLogMaxBytes {
		_ = os.Truncate(path, 0)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	msg, _ = sanitizeFrictionText(msg)
	_, _ = fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format(time.RFC3339), store.ActivityClip(msg, 500))
}

// activityPayload is the union of the shapes emit accepts: Claude Code hook
// input, Codex's notify argument, and the generic {type, ...} shape.
type activityPayload struct {
	// Claude Code.
	HookEventName    string          `json:"hook_event_name"`
	SessionID        string          `json:"session_id"`
	Cwd              string          `json:"cwd"`
	ToolName         string          `json:"tool_name"`
	ToolInput        json.RawMessage `json:"tool_input"`
	Message          string          `json:"message"`
	NotificationType string          `json:"notification_type"`
	Source           string          `json:"source"`
	Reason           string          `json:"reason"`
	Prompt           string          `json:"prompt"`
	// Codex notify and generic.
	Type     string `json:"type"`
	ThreadID string `json:"thread-id"`
	Session  string `json:"session"`
	Tool     string `json:"tool"`
	Summary  string `json:"summary"`
}

var claudeActivityKinds = map[string]string{
	"SessionStart":      store.ActivitySessionStart,
	"UserPromptSubmit":  store.ActivityPrompt,
	"PreToolUse":        store.ActivityToolStart,
	"PostToolUse":       store.ActivityToolEnd,
	"Notification":      store.ActivityNotification,
	"PermissionRequest": store.ActivityWaitingOnUser,
	"Stop":              store.ActivityStop,
	"SubagentStop":      store.ActivityNotification,
	"PreCompact":        store.ActivityNotification,
	"SessionEnd":        store.ActivitySessionEnd,
}

// genericActivityKinds maps a generic or Codex "type" to a kind; the kind
// names themselves are accepted too.
var genericActivityKinds = map[string]string{
	"agent-turn-complete": store.ActivityStop,
	"turn-complete":       store.ActivityStop,
	"session-start":       store.ActivitySessionStart,
	"session-end":         store.ActivitySessionEnd,
	"user-prompt":         store.ActivityPrompt,
	"tool-start":          store.ActivityToolStart,
	"tool-end":            store.ActivityToolEnd,
	"approval-requested":  store.ActivityWaitingOnUser,
	"permission":          store.ActivityWaitingOnUser,
	"waiting-on-user":     store.ActivityWaitingOnUser,
}

// parseActivityPayload maps one payload to an event without task, pane or
// time. harness may be "" to detect it from the shape.
func parseActivityPayload(raw []byte, harness string) (ActivityEvent, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ActivityEvent{}, errors.New("empty payload")
	}
	var p activityPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return ActivityEvent{}, fmt.Errorf("payload is not a JSON object: %w", err)
	}
	harness = strings.ToLower(strings.TrimSpace(harness))
	if harness == "" {
		switch {
		case p.HookEventName != "":
			harness = store.ActivityHarnessClaude
		case p.Type == "agent-turn-complete" || p.ThreadID != "":
			harness = store.ActivityHarnessCodex
		default:
			harness = store.ActivityHarnessOther
		}
	}
	if !slices.Contains(store.ActivityHarnesses, harness) {
		harness = store.ActivityHarnessOther
	}
	ev := ActivityEvent{Harness: harness, SessionID: strings.TrimSpace(firstNonEmpty(p.SessionID, p.ThreadID, p.Session)), Cwd: p.Cwd}
	if p.HookEventName != "" {
		kind, ok := claudeActivityKinds[p.HookEventName]
		if !ok {
			kind = store.ActivityNotification
		}
		ev.Kind = kind
		switch p.HookEventName {
		case "SessionStart":
			ev.Summary = activitySafeText("session started " + p.Source)
		case "UserPromptSubmit":
			ev.Summary = fmt.Sprintf("prompt submitted (%d chars)", len([]rune(p.Prompt)))
		case "PreToolUse", "PostToolUse", "PermissionRequest":
			ev.Tool = p.ToolName
			ev.Summary = activityToolSummary(p.ToolName, p.ToolInput, p.Cwd)
		case "Notification":
			if activityIsUserWait(p.NotificationType, p.Message) {
				ev.Kind = store.ActivityWaitingOnUser
			}
			ev.Summary = activitySafeText(p.Message)
		case "Stop":
			ev.Summary = "turn complete"
		case "SessionEnd":
			ev.Summary = activitySafeText("session ended " + p.Reason)
		default:
			ev.Summary = activitySafeText(p.HookEventName)
		}
		return ev, nil
	}
	t := strings.ToLower(strings.TrimSpace(p.Type))
	switch {
	case t == "":
		return ActivityEvent{}, errors.New("payload has neither hook_event_name nor type")
	case slices.Contains(store.ActivityKinds, t):
		ev.Kind = t
	case genericActivityKinds[t] != "":
		ev.Kind = genericActivityKinds[t]
	default:
		ev.Kind = store.ActivityNotification
	}
	ev.Tool = activitySafeText(p.Tool)
	switch {
	case p.Summary != "":
		ev.Summary = activitySafeText(p.Summary)
	case t == "agent-turn-complete":
		ev.Summary = "turn complete"
	case ev.Kind == store.ActivityNotification:
		ev.Summary = activitySafeText(p.Type)
	}
	return ev, nil
}

// activityIsUserWait reports whether a Notification asks for the user: a
// permission prompt, an idle prompt or an elicitation.
func activityIsUserWait(kind, msg string) bool {
	switch kind {
	case "permission_prompt", "idle_prompt", "elicitation_dialog":
		return true
	}
	m := strings.ToLower(msg)
	return strings.Contains(m, "permission") || strings.Contains(m, "waiting for your input")
}

// activitySafeText is one secret-scrubbed line within the summary bound.
func activitySafeText(s string) string {
	s, _ = sanitizeFrictionText(s)
	return store.ActivityClip(s, store.ActivityMaxSummaryRunes)
}

// activityToolSummary is the tool name plus a short, safe description of its
// input: a path for file tools, the first line of a Bash command, a pattern,
// a URL's host. Never the full input, file contents, or edit strings.
func activityToolSummary(tool string, input json.RawMessage, cwd string) string {
	var in map[string]any
	_ = json.Unmarshal(input, &in)
	str := func(k string) string {
		v, _ := in[k].(string)
		return strings.TrimSpace(v)
	}
	desc := ""
	switch tool {
	case "Read", "Write", "Edit", "MultiEdit":
		desc = activityRelPath(str("file_path"), cwd)
	case "NotebookEdit", "NotebookRead":
		desc = activityRelPath(firstNonEmpty(str("notebook_path"), str("file_path")), cwd)
	case "Bash", "BashOutput":
		line, _, _ := strings.Cut(str("command"), "\n")
		desc = store.ActivityClip(line, 120)
	case "Grep", "Glob":
		desc = store.ActivityClip(str("pattern"), 80)
		if p := str("path"); p != "" {
			desc += " in " + activityRelPath(p, cwd)
		}
	case "WebFetch":
		if u, err := url.Parse(str("url")); err == nil && u.Host != "" {
			desc = u.Scheme + "://" + u.Host
		}
	case "WebSearch":
		desc = store.ActivityClip(str("query"), 80)
	case "Task", "Agent":
		desc = store.ActivityClip(str("description"), 80)
	}
	if desc == "" {
		return activitySafeText(tool)
	}
	return activitySafeText(tool + ": " + desc)
}

func activityRelPath(p, cwd string) string {
	if p == "" {
		return ""
	}
	if cwd != "" {
		if rel, err := filepath.Rel(cwd, p); err == nil && !strings.HasPrefix(rel, "..") {
			return rel
		}
	}
	return p
}

// ---------------------------------------------------------------------------
// Read commands.

func activityListCmd(stdout io.Writer, args []string) error {
	var task, sinceRaw string
	limit := 200
	jsonOut := false
	for i := 0; i < len(args); i++ {
		v := func() (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s needs a value\n\n%s", args[i], activityUsage)
			}
			i++
			return args[i], nil
		}
		var err error
		switch args[i] {
		case "--task":
			task, err = v()
		case "--since":
			sinceRaw, err = v()
		case "--limit":
			var s string
			if s, err = v(); err == nil {
				if _, serr := fmt.Sscanf(s, "%d", &limit); serr != nil || limit <= 0 {
					err = fmt.Errorf("--limit %q: want a positive number", s)
				}
			}
		case "--json":
			jsonOut = true
		default:
			err = fmt.Errorf("unknown activity flag %q\n\n%s", args[i], activityUsage)
		}
		if err != nil {
			return err
		}
	}
	now := time.Now()
	since := now.Add(-time.Hour)
	if sinceRaw != "" {
		d, err := parseActivityDuration(sinceRaw)
		if err != nil {
			return fmt.Errorf("--since: %w", err)
		}
		since = now.Add(-d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	events, err := listActivity(ctx, store.ActivityFilter{Since: since, Task: task, Limit: limit})
	if err != nil {
		return err
	}
	if jsonOut {
		if events == nil {
			events = []ActivityEvent{}
		}
		return writeActivityJSON(stdout, events)
	}
	if len(events) == 0 {
		_, err := fmt.Fprintln(stdout, "no activity")
		return err
	}
	for _, ev := range events {
		fmt.Fprintf(stdout, "%s  %-8s %-10s %-8s %-15s %s\n", ev.At.Local().Format("15:04:05"),
			orDash(ev.Task), orDash(ev.Pane), ev.Harness, ev.Kind, orDash(ev.Summary))
	}
	return nil
}

func activitySessionsCmd(stdout io.Writer, args []string) error {
	window, stale := activitySessionsWindow, activityStaleAfter
	jsonOut := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
			jsonOut = true
		case "--since", "--stale":
			if i+1 >= len(args) {
				return fmt.Errorf("%s needs a value", args[i])
			}
			d, err := parseActivityDuration(args[i+1])
			if err != nil {
				return fmt.Errorf("%s: %w", args[i], err)
			}
			if args[i] == "--since" {
				window = d
			} else {
				stale = d
			}
			i++
		default:
			return fmt.Errorf("unknown activity sessions flag %q\n\n%s", args[i], activityUsage)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sessions, err := loadActivitySessions(ctx, time.Now(), window, stale)
	if err != nil {
		return err
	}
	if jsonOut {
		return writeActivityJSON(stdout, sessions)
	}
	if len(sessions) == 0 {
		_, err := fmt.Fprintln(stdout, "no sessions")
		return err
	}
	for _, s := range sessions {
		tool := s.Tool
		if tool == "" && s.LastTool != "" {
			tool = "last " + s.LastTool
		}
		fmt.Fprintf(stdout, "%-15s %6s  %-7s %-10s %-10s %-14s %s\n", s.State, activityAge(time.Duration(s.AgeSeconds)*time.Second),
			s.Harness, orDash(s.Task), orDash(s.Pane), orDash(tool), orDash(s.Summary))
	}
	return nil
}

func activityPruneCmd(stdout io.Writer, args []string) error {
	keep := activityRetention
	for i := 0; i < len(args); i++ {
		if args[i] != "--keep" || i+1 >= len(args) {
			return fmt.Errorf("usage: quartermaster activity prune [--keep 7d]")
		}
		d, err := parseActivityDuration(args[i+1])
		if err != nil {
			return fmt.Errorf("--keep: %w", err)
		}
		keep = d
		i++
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	n, err := pruneActivity(ctx, time.Now().Add(-keep))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "pruned %d event(s)\n", n)
	return err
}

func writeActivityJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// parseActivityDuration accepts Go durations plus whole days ("7d").
func parseActivityDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if n, ok := strings.CutSuffix(s, "d"); ok {
		var d int
		if _, err := fmt.Sscanf(n, "%d", &d); err == nil && d > 0 && fmt.Sprint(d) == n {
			return time.Duration(d) * 24 * time.Hour, nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%q: want a positive duration like 30m, 1h or 7d", s)
	}
	return d, nil
}

func activityAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
}
