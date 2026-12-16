package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func TestActivityParseClaudeHookEvents(t *testing.T) {
	for _, tc := range []struct {
		name, payload                string
		kind, tool, summary, session string
		notInSummary                 []string
	}{
		{"session start", `{"hook_event_name":"SessionStart","session_id":"s1","cwd":"/w","source":"startup"}`,
			store.ActivitySessionStart, "", "session started startup", "s1", nil},
		{"prompt keeps no text", `{"hook_event_name":"UserPromptSubmit","session_id":"s1","prompt":"deploy with password hunter2"}`,
			store.ActivityPrompt, "", "prompt submitted (28 chars)", "s1", []string{"hunter2", "deploy"}},
		{"edit is a relative path", `{"hook_event_name":"PreToolUse","session_id":"s1","cwd":"/w","tool_name":"Edit","tool_input":{"file_path":"/w/pkg/a.go","old_string":"SECRET_OLD","new_string":"SECRET_NEW"}}`,
			store.ActivityToolStart, "Edit", "Edit: pkg/a.go", "s1", []string{"SECRET"}},
		{"write outside cwd keeps the path, never content", `{"hook_event_name":"PreToolUse","session_id":"s1","cwd":"/w","tool_name":"Write","tool_input":{"file_path":"/etc/x.conf","content":"apikey=abc"}}`,
			store.ActivityToolStart, "Write", "Write: /etc/x.conf", "s1", []string{"apikey"}},
		{"bash first line, scrubbed", `{"hook_event_name":"PreToolUse","session_id":"s1","tool_name":"Bash","tool_input":{"command":"curl -H 'Authorization: Bearer ghp_abcdefghijklmnopqrstuvwxyz0123' https://x\necho second"}}`,
			store.ActivityToolStart, "Bash", "Bash: curl", "s1", []string{"ghp_", "second", "abcdefghij"}},
		{"post tool use", `{"hook_event_name":"PostToolUse","session_id":"s1","tool_name":"Read","cwd":"/w","tool_input":{"file_path":"/w/README.md"},"tool_response":{"content":"private"}}`,
			store.ActivityToolEnd, "Read", "Read: README.md", "s1", []string{"private"}},
		{"web fetch host only", `{"hook_event_name":"PreToolUse","session_id":"s1","tool_name":"WebFetch","tool_input":{"url":"https://example.com/p?token=abc","prompt":"x"}}`,
			store.ActivityToolStart, "WebFetch", "WebFetch: https://example.com", "s1", []string{"token"}},
		{"mcp tool name only", `{"hook_event_name":"PreToolUse","session_id":"s1","tool_name":"mcp__x__y","tool_input":{"q":"secret"}}`,
			store.ActivityToolStart, "mcp__x__y", "mcp__x__y", "s1", []string{"secret"}},
		{"permission notification waits", `{"hook_event_name":"Notification","session_id":"s1","message":"Claude needs your permission to use Bash"}`,
			store.ActivityWaitingOnUser, "", "Claude needs your permission to use Bash", "s1", nil},
		{"idle prompt waits", `{"hook_event_name":"Notification","session_id":"s1","message":"Claude is waiting for your input","notification_type":"idle_prompt"}`,
			store.ActivityWaitingOnUser, "", "Claude is waiting for your input", "s1", nil},
		{"plain notification", `{"hook_event_name":"Notification","session_id":"s1","message":"Compacting"}`,
			store.ActivityNotification, "", "Compacting", "s1", nil},
		{"stop", `{"hook_event_name":"Stop","session_id":"s1","stop_hook_active":false}`,
			store.ActivityStop, "", "turn complete", "s1", nil},
		{"session end", `{"hook_event_name":"SessionEnd","session_id":"s1","reason":"logout"}`,
			store.ActivitySessionEnd, "", "session ended logout", "s1", nil},
		{"unknown event is a notification", `{"hook_event_name":"FutureEvent","session_id":"s1"}`,
			store.ActivityNotification, "", "FutureEvent", "s1", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev, err := parseActivityPayload([]byte(tc.payload), "")
			if err != nil {
				t.Fatal(err)
			}
			if ev.Harness != "claude" || ev.Kind != tc.kind || ev.Tool != tc.tool || ev.SessionID != tc.session {
				t.Fatalf("event = %+v, want harness claude kind %s tool %q session %s", ev, tc.kind, tc.tool, tc.session)
			}
			if !strings.HasPrefix(ev.Summary, tc.summary) {
				t.Fatalf("summary = %q, want prefix %q", ev.Summary, tc.summary)
			}
			for _, bad := range tc.notInSummary {
				if strings.Contains(ev.Summary, bad) {
					t.Fatalf("summary %q leaks %q", ev.Summary, bad)
				}
			}
		})
	}
}

func TestActivityParseCodexAndGeneric(t *testing.T) {
	ev, err := parseActivityPayload([]byte(`{"type":"agent-turn-complete","thread-id":"th-1","turn-id":"t1","cwd":"/w","input-messages":["secret plan"],"last-assistant-message":"done with key sk-ant-abcdefghijklmnop"}`), "")
	if err != nil {
		t.Fatal(err)
	}
	if ev.Harness != "codex" || ev.Kind != store.ActivityStop || ev.SessionID != "th-1" || ev.Summary != "turn complete" || ev.Cwd != "/w" {
		t.Fatalf("codex event = %+v", ev)
	}
	ev, err = parseActivityPayload([]byte(`{"type":"tool_start","session_id":"p1","tool":"bash","summary":"run tests"}`), "pi")
	if err != nil || ev.Harness != "pi" || ev.Kind != store.ActivityToolStart || ev.Tool != "bash" || ev.Summary != "run tests" {
		t.Fatalf("generic event = (%+v, %v)", ev, err)
	}
	ev, err = parseActivityPayload([]byte(`{"type":"approval-requested","session":"g1"}`), "")
	if err != nil || ev.Harness != "other" || ev.Kind != store.ActivityWaitingOnUser || ev.SessionID != "g1" {
		t.Fatalf("generic alias = (%+v, %v)", ev, err)
	}
	ev, err = parseActivityPayload([]byte(`{"type":"something-new"}`), "bogus")
	if err != nil || ev.Harness != "other" || ev.Kind != store.ActivityNotification {
		t.Fatalf("unknown type = (%+v, %v)", ev, err)
	}
	for _, bad := range []string{``, `nope`, `[1]`, `{}`} {
		if _, err := parseActivityPayload([]byte(bad), ""); err == nil {
			t.Errorf("parse %q succeeded, want error", bad)
		}
	}
}

// blockingReader never returns until closed.
type blockingReader struct{ ch chan struct{} }

func (b blockingReader) Read([]byte) (int, error) { <-b.ch; return 0, io.EOF }

func TestActivityEmitNeverFailsOrBlocks(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "emit.log")
	env := func(stdin io.Reader, rec func(context.Context, ActivityEvent) (ActivityEvent, error)) activityEmitEnv {
		return activityEmitEnv{
			Stdin: stdin,
			Getenv: func(k string) string {
				return map[string]string{"QUARTERMASTER_BEAD": "task-9", "HERDR_PANE_ID": "w2:p3"}[k]
			},
			Timeout: 200 * time.Millisecond,
			Record:  rec,
			LogPath: logPath,
		}
	}
	var mu sync.Mutex
	var got []ActivityEvent
	ok := func(_ context.Context, ev ActivityEvent) (ActivityEvent, error) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, ev)
		return ev, nil
	}

	activityEmit(env(strings.NewReader(`{"hook_event_name":"Stop","session_id":"s9"}`), ok), []string{"--harness", "claude"})
	if len(got) != 1 || got[0].Task != "task-9" || got[0].Pane != "w2:p3" || got[0].Kind != store.ActivityStop || got[0].At.IsZero() {
		t.Fatalf("recorded = %+v", got)
	}
	// Codex passes the payload as its last argument; no session id falls back to the pane.
	activityEmit(env(nil, ok), []string{"--harness", "codex", `{"type":"agent-turn-complete"}`})
	if len(got) != 2 || got[1].Harness != "codex" || got[1].SessionID != "pane:w2:p3" {
		t.Fatalf("codex recorded = %+v", got[1])
	}

	cases := []struct {
		name  string
		stdin io.Reader
		rec   func(context.Context, ActivityEvent) (ActivityEvent, error)
		log   string
	}{
		{"bad json", strings.NewReader(`{not json`), ok, "not a JSON object"},
		{"store down", strings.NewReader(`{"hook_event_name":"Stop","session_id":"s"}`),
			func(context.Context, ActivityEvent) (ActivityEvent, error) {
				return ActivityEvent{}, errors.New("store unavailable: dial unix")
			}, "store unavailable"},
		{"store hangs", strings.NewReader(`{"hook_event_name":"Stop","session_id":"s"}`),
			func(ctx context.Context, _ ActivityEvent) (ActivityEvent, error) {
				time.Sleep(5 * time.Second)
				return ActivityEvent{}, nil
			}, "gave up after"},
		{"stdin never closes", blockingReader{make(chan struct{})}, ok, "gave up after"},
		{"record panics", strings.NewReader(`{"hook_event_name":"Stop","session_id":"s"}`),
			func(context.Context, ActivityEvent) (ActivityEvent, error) { panic("boom") }, "emit panic: boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			activityEmit(env(tc.stdin, tc.rec), []string{"--harness", "claude", "--future-flag"})
			if d := time.Since(start); d > time.Second {
				t.Fatalf("emit took %s, want under the timeout", d)
			}
			raw, _ := os.ReadFile(logPath)
			if !strings.Contains(string(raw), tc.log) {
				t.Fatalf("log = %q, want %q", raw, tc.log)
			}
		})
	}
}

func TestActivityEmitBinaryExitsZero(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "quartermaster")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	state := t.TempDir()
	run := func(stdin string, env ...string) {
		t.Helper()
		cmd := exec.Command(bin, "activity", "emit", "--harness", "claude")
		cmd.Stdin = strings.NewReader(stdin)
		cmd.Env = append(os.Environ(), append([]string{"QUARTERMASTER_STATE_DIR=" + state, "QUARTERMASTER_BEAD=task-1", "HERDR_PANE_ID=w1:p1"}, env...)...)
		start := time.Now()
		out, err := cmd.CombinedOutput()
		if err != nil || len(out) != 0 {
			t.Fatalf("emit = (%v, %q), want exit 0 and no output", err, out)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("emit took %s", d)
		}
	}
	run(`{"hook_event_name":"PreToolUse","session_id":"s1","tool_name":"Bash","tool_input":{"command":"go test ./..."}}`)
	run(`garbage`)
	// A configured Postgres store that isn't there: dropped and logged, never an error.
	run(`{"hook_event_name":"Stop","session_id":"s1"}`, "QUARTERMASTER_STORE=postgres")
	raw, err := os.ReadFile(filepath.Join(state, "activity", "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(raw), "\n"); lines != 1 || !strings.Contains(string(raw), `"summary":"Bash: go test ./..."`) {
		t.Fatalf("events.jsonl = %q, want the one Bash event", raw)
	}
	log, _ := os.ReadFile(filepath.Join(state, "activity", "emit.log"))
	if !strings.Contains(string(log), "not a JSON object") || strings.Count(string(log), "\n") != 2 {
		t.Fatalf("emit.log = %q, want the bad payload and the missing store", log)
	}
}

func TestActivityJSONLFallbackListTailPrune(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for i, ev := range []ActivityEvent{
		{At: now.Add(-9 * 24 * time.Hour), SessionID: "old", Harness: "claude", Kind: store.ActivityStop},
		{At: now.Add(-3 * time.Minute), SessionID: "a", Harness: "claude", Kind: store.ActivitySessionStart, Task: "task-1"},
		{At: now.Add(-2 * time.Minute), SessionID: "a", Harness: "claude", Kind: store.ActivityToolStart, Tool: "Bash", Task: "task-1"},
		{At: now.Add(-time.Minute), SessionID: "b", Harness: "codex", Kind: store.ActivityStop},
	} {
		if _, err := recordActivity(ctx, ev); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	if _, err := recordActivity(ctx, ActivityEvent{SessionID: "x", Kind: "bogus"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("bad kind err = %v", err)
	}
	// A damaged line never blocks reading the rest.
	f, err := os.OpenFile(filepath.Join(activityDir(), activityFileName), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{torn\n")
	_ = f.Close()

	task, err := listActivity(ctx, store.ActivityFilter{Task: "task-1"})
	if err != nil || len(task) != 2 {
		t.Fatalf("list task = (%d, %v), want 2", len(task), err)
	}
	tail, err := tailActivity(ctx, now.Add(-time.Hour), 1)
	if err != nil || len(tail) != 2 || tail[0].Tool != "Bash" || tail[1].SessionID != "b" {
		t.Fatalf("tail = (%+v, %v)", tail, err)
	}
	n, err := pruneActivity(ctx, now.Add(-activityRetention))
	if err != nil || n != 2 { // the old event and the torn line
		t.Fatalf("prune = (%d, %v), want 2", n, err)
	}
	all, err := listActivity(ctx, store.ActivityFilter{})
	if err != nil || len(all) != 3 {
		t.Fatalf("after prune = (%d, %v), want 3", len(all), err)
	}
	if st, err := os.Stat(filepath.Join(activityDir(), activityFileName)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("events.jsonl mode = (%v, %v), want 0600", st, err)
	}

	// The tick hook prunes at most once an hour.
	activityLastPrune.Store(0)
	if err := activityPruneTickHook(Ticker{}, tickPass{Now: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := recordActivity(ctx, ActivityEvent{At: now.Add(-30 * 24 * time.Hour), SessionID: "z", Harness: "pi", Kind: store.ActivityStop}); err != nil {
		t.Fatal(err)
	}
	_ = activityPruneTickHook(Ticker{}, tickPass{Now: now.Add(time.Minute)})
	if all, _ := listActivity(ctx, store.ActivityFilter{}); len(all) != 4 {
		t.Fatalf("hook pruned again within the hour: %d events", len(all))
	}
	_ = activityPruneTickHook(Ticker{}, tickPass{Now: now.Add(2 * time.Hour)})
	if all, _ := listActivity(ctx, store.ActivityFilter{}); len(all) != 3 {
		t.Fatalf("hook did not prune after an hour: %d events", len(all))
	}
}

func TestActivityDeriveSessions(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	at := func(ago time.Duration) time.Time { return now.Add(-ago) }
	ev := func(id int64, sess, kind, tool string, ago time.Duration) ActivityEvent {
		return ActivityEvent{ID: id, SessionID: sess, Harness: "claude", Kind: kind, Tool: tool, At: at(ago)}
	}
	events := []ActivityEvent{
		// working: mid tool
		ev(1, "work", store.ActivitySessionStart, "", 10*time.Minute),
		{ID: 2, SessionID: "work", Harness: "claude", Kind: store.ActivityPrompt, At: at(9 * time.Minute), Task: "task-w", Pane: "w1:p1"},
		ev(3, "work", store.ActivityToolStart, "Bash", time.Minute),
		ev(4, "work", store.ActivityNotification, "", 30*time.Second), // plain notification keeps the state
		// waiting on a permission prompt
		ev(5, "wait", store.ActivityToolStart, "Bash", 5*time.Minute),
		ev(6, "wait", store.ActivityWaitingOnUser, "", 4*time.Minute),
		// idle after stop, last tool kept
		ev(7, "idle", store.ActivityToolEnd, "Edit", 3*time.Minute),
		ev(8, "idle", store.ActivityStop, "", 2*time.Minute),
		// ended
		ev(9, "end", store.ActivitySessionEnd, "", time.Hour),
		// stale: working, but quiet past the threshold
		ev(10, "quiet", store.ActivityToolEnd, "Read", 40*time.Minute),
	}
	got := deriveActivitySessions(events, now, 15*time.Minute)
	want := map[string]struct{ state, tool, last string }{
		"work":  {activityStateWorking, "Bash", "Bash"},
		"wait":  {activityStateWaiting, "", "Bash"},
		"idle":  {activityStateIdle, "", "Edit"},
		"end":   {activityStateEnded, "", ""},
		"quiet": {activityStateStale, "", "Read"},
	}
	if len(got) != len(want) {
		t.Fatalf("sessions = %+v", got)
	}
	for _, s := range got {
		w := want[s.SessionID]
		if s.State != w.state || s.Tool != w.tool || s.LastTool != w.last {
			t.Errorf("%s = state %s tool %q last %q, want %+v", s.SessionID, s.State, s.Tool, s.LastTool, w)
		}
	}
	order := []string{}
	for _, s := range got {
		order = append(order, s.SessionID)
	}
	if strings.Join(order, ",") != "wait,work,quiet,idle,end" {
		t.Fatalf("order = %v, want waiting first, then working, stale, idle, ended", order)
	}
	if got[1].Task != "task-w" || got[1].Pane != "w1:p1" || got[1].AgeSeconds != 30 || got[1].LastKind != store.ActivityNotification {
		t.Fatalf("work session = %+v", got[1])
	}
}

func TestActivitySettingsLocalMerge(t *testing.T) {
	existing := []byte(`{
  "permissions": {"allow": ["Bash(go test:*)"]},
  "hooks": {
    "Stop": [{"hooks": [{"type": "command", "command": "notify-send done"}]}],
    "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "/old/qm activity emit --harness claude"}, {"type":"command","command":"guard"}]}]
  }
}`)
	once, err := mergeClaudeActivityHooks(existing, "/usr/local/bin/quartermaster")
	if err != nil {
		t.Fatal(err)
	}
	twice, err := mergeClaudeActivityHooks(once, "/usr/local/bin/quartermaster")
	if err != nil || !bytes.Equal(once, twice) {
		t.Fatalf("merge is not idempotent:\n%s\n---\n%s (%v)", once, twice, err)
	}
	var doc struct {
		Permissions map[string][]string `json:"permissions"`
		Hooks       map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct{ Type, Command string }
		} `json:"hooks"`
	}
	if err := json.Unmarshal(once, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Permissions["allow"]) != 1 {
		t.Fatalf("permissions lost: %s", once)
	}
	for _, ev := range claudeActivityHookEvents {
		ours := 0
		for _, g := range doc.Hooks[ev] {
			for _, h := range g.Hooks {
				if isActivityHookCommand(h.Command) {
					ours++
					if h.Command != `'/usr/local/bin/quartermaster' activity emit --harness claude` {
						t.Errorf("%s command = %q", ev, h.Command)
					}
				}
			}
		}
		if ours != 1 {
			t.Errorf("%s has %d activity hooks, want 1", ev, ours)
		}
	}
	if stop := doc.Hooks["Stop"]; len(stop) != 2 || stop[0].Hooks[0].Command != "notify-send done" {
		t.Errorf("Stop hooks = %+v, want the existing one kept first", stop)
	}
	if pre := doc.Hooks["PreToolUse"]; len(pre) != 2 || pre[0].Matcher != "Bash" || len(pre[0].Hooks) != 1 || pre[0].Hooks[0].Command != "guard" || pre[1].Matcher != "*" {
		t.Errorf("PreToolUse = %+v, want the old emit replaced and guard kept", pre)
	}
	for _, bad := range []string{`[1]`, `{"hooks": []}`, `nope`} {
		if _, err := mergeClaudeActivityHooks([]byte(bad), "/bin/qm"); err == nil {
			t.Errorf("merge into %q succeeded, want refusal", bad)
		}
	}
}

func TestActivityInstallWorkerHooksGitExclude(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = isolatedGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	git("-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git("worktree", "add", "-q", wt, "-b", "feature")

	if err := os.MkdirAll(filepath.Join(wt, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, claudeSettingsLocalRel), []byte(`{"model":"opus"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := installClaudeActivityHooks(wt, "/opt/qm/quartermaster"); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := os.ReadFile(filepath.Join(wt, claudeSettingsLocalRel))
	if !strings.Contains(string(raw), `"model": "opus"`) || strings.Count(string(raw), "activity emit") != len(claudeActivityHookEvents) {
		t.Fatalf("settings.local.json = %s", raw)
	}
	cmd := exec.Command("git", "-C", wt, "status", "--porcelain", "--untracked-files=all")
	cmd.Env = isolatedGitEnv()
	out, err := cmd.Output()
	if err != nil || len(bytes.TrimSpace(out)) != 0 {
		t.Fatalf("git status = (%q, %v), want clean (settings excluded)", out, err)
	}
	exclude, _ := exec.Command("git", "-C", wt, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude").Output()
	ex, _ := os.ReadFile(strings.TrimSpace(string(exclude)))
	if strings.Count(string(ex), "/.claude/settings.local.json") != 1 {
		t.Fatalf("info/exclude = %q, want the path once", ex)
	}
	if _, err := os.Stat(filepath.Join(repo, ".gitignore")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the repo's .gitignore was touched")
	}

	// A plain directory (a role workspace) gets the file without git.
	plain := t.TempDir()
	if err := installClaudeActivityHooks(plain, "/opt/qm/quartermaster"); err != nil {
		t.Fatal(err)
	}
	if err := installClaudeActivityHooks(filepath.Join(plain, "missing"), "/opt/qm/quartermaster"); err == nil {
		t.Fatal("install into a missing dir succeeded")
	}
	if _, err := os.Stat(filepath.Join(plain, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("install created the missing worker dir")
	}
}

func TestActivityHooksPrint(t *testing.T) {
	old := activityHookBinary
	activityHookBinary = func() (string, error) { return "/home/op/.local/bin/quartermaster", nil }
	t.Cleanup(func() { activityHookBinary = old })
	var out bytes.Buffer
	if err := activityCmd(nil, &out, nil, []string{"hooks", "--print"}); err != nil {
		t.Fatal(err)
	}
	var doc map[string]map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("print is not JSON: %v\n%s", err, out.String())
	}
	if len(doc["hooks"]) != len(claudeActivityHookEvents) {
		t.Fatalf("hooks = %v", doc["hooks"])
	}
	out.Reset()
	if err := activityCmd(nil, &out, nil, []string{"hooks", "--print", "--harness", "codex"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `notify = ["/home/op/.local/bin/quartermaster","activity","emit","--harness","codex"]`) {
		t.Fatalf("codex print = %q", out.String())
	}
	if err := activityCmd(nil, &out, nil, []string{"hooks"}); err == nil {
		t.Fatal("hooks without --print succeeded")
	}
}

func TestActivityCLIListAndSessions(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	ctx := context.Background()
	now := time.Now()
	for _, ev := range []ActivityEvent{
		{At: now.Add(-2 * time.Minute), SessionID: "s1", Harness: "claude", Kind: store.ActivityToolStart, Tool: "Bash", Summary: "Bash: go test", Task: "task-1", Pane: "w1:p1"},
		{At: now.Add(-time.Minute), SessionID: "s2", Harness: "codex", Kind: store.ActivityStop, Task: "task-2"},
	} {
		if _, err := recordActivity(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := activityCmd(nil, &out, nil, []string{"--task", "task-1"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Bash: go test") || strings.Contains(out.String(), "task-2") {
		t.Fatalf("list = %q", out.String())
	}
	out.Reset()
	if err := activityCmd(nil, &out, nil, []string{"sessions", "--json"}); err != nil {
		t.Fatal(err)
	}
	var sessions []ActivitySession
	if err := json.Unmarshal(out.Bytes(), &sessions); err != nil || len(sessions) != 2 || sessions[0].State != activityStateWorking || sessions[0].Tool != "Bash" {
		t.Fatalf("sessions = (%+v, %v)", sessions, err)
	}
	out.Reset()
	if err := activityCmd(nil, &out, nil, []string{"--since", "1x"}); err == nil {
		t.Fatal("bad --since accepted")
	}
}

func TestActivityDeskEndpoints(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	testTapOwnIP(t)
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) { return nil, false })
	s.base = tapGuardName
	ctx := context.Background()
	if _, err := recordActivity(ctx, ActivityEvent{SessionID: "s1", Harness: "claude", Kind: store.ActivityWaitingOnUser, Task: "task-1", Summary: "<b>needs permission</b>"}); err != nil {
		t.Fatal(err)
	}

	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/activity/sessions", nil, nil, tapPhoneAddr)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("GET sessions = %d %s", rec.Code, rec.Body.String())
	}
	assertDeskSecurityHeaders(t, "GET /desk/activity/sessions", rec.Header())
	var doc activitySessionsDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || len(doc.Sessions) != 1 || doc.Sessions[0].State != activityStateWaiting || doc.Sessions[0].Summary != "<b>needs permission</b>" {
		t.Fatalf("doc = (%+v, %v)", doc, err)
	}
	if rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/activity/sessions", nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST sessions = %d, want 405", rec.Code)
	}
	for _, path := range []string{"/desk/activity/sessions", "/desk/activity/sessions/stream"} {
		if rec := doDeskReq(s, http.MethodGet, tapGuardName+path, nil, nil, "127.0.0.1:4000"); rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s from non-tailnet = %d, want 403", path, rec.Code)
		}
	}

	// The stream sends a snapshot at once, then a new one when the feed changes.
	oldPoll := activitySSEPoll
	activitySSEPoll = 20 * time.Millisecond
	t.Cleanup(func() { activitySSEPoll = oldPoll })
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pr, pw := io.Pipe()
	w := &sseRecorder{header: http.Header{}, w: pw}
	req := httptestRequest(sctx, tapGuardName+"/desk/activity/sessions/stream")
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handler().ServeHTTP(w, req)
		_ = pw.Close()
	}()
	frames := readSSEFrames(pr)
	first := <-frames
	if !strings.Contains(first, "event: sessions") || !strings.Contains(first, "waiting_on_user") {
		t.Fatalf("first frame = %q", first)
	}
	if _, err := recordActivity(ctx, ActivityEvent{SessionID: "s1", Harness: "claude", Kind: store.ActivityStop, Task: "task-1"}); err != nil {
		t.Fatal(err)
	}
	select {
	case next := <-frames:
		if !strings.Contains(next, `"state":"idle"`) {
			t.Fatalf("next frame = %q", next)
		}
	case <-sctx.Done():
		t.Fatal("no frame after the feed changed")
	}
	cancel()
	<-done
	if ct := w.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("stream content type = %q", ct)
	}
}

type sseRecorder struct {
	header http.Header
	w      io.Writer
	code   int
}

func (r *sseRecorder) Header() http.Header         { return r.header }
func (r *sseRecorder) Write(b []byte) (int, error) { return r.w.Write(b) }
func (r *sseRecorder) WriteHeader(code int)        { r.code = code }
func (r *sseRecorder) Flush()                      {}

func httptestRequest(ctx context.Context, target string) *http.Request {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	req.RemoteAddr = tapPhoneAddr
	return req
}

// readSSEFrames yields each "event:" frame (blank-line terminated).
func readSSEFrames(r io.Reader) <-chan string {
	ch := make(chan string, 16)
	go func() {
		defer close(ch)
		var buf bytes.Buffer
		chunk := make([]byte, 4096)
		for {
			n, err := r.Read(chunk)
			buf.Write(chunk[:n])
			for {
				i := bytes.Index(buf.Bytes(), []byte("\n\n"))
				if i < 0 {
					break
				}
				frame := string(buf.Next(i + 2))
				if strings.HasPrefix(frame, "event:") {
					ch <- frame
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return ch
}
