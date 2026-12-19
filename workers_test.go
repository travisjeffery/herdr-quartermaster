package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// fakeWorkersHerdr replaces fakeRoleTools' herdr with one that also answers
// tab create and lists workspaces from $FAKE_WORKSPACES.
func fakeWorkersHerdr(t *testing.T) string {
	t.Helper()
	dir := fakeRoleTools(t)
	script := `#!/bin/sh
echo "$*" >> "$LOG/herdr.log"
case "$1 $2" in
"agent list") echo "{\"result\":{\"agents\":${FAKE_LOCAL_AGENTS:-[]}}}" ;;
"workspace list") echo "{\"result\":{\"workspaces\":${FAKE_WORKSPACES:-[]}}}" ;;
"workspace create") echo '{"result":{"workspace":{"workspace_id":"w5"},"root_pane":{"pane_id":"w5:p1"}}}' ;;
"tab create") echo '{"result":{"tab":{"tab_id":"w5:t2"},"root_pane":{"pane_id":"w5:p2"}}}' ;;
"worktree create"|"worktree open") echo '{"result":{"workspace":{"workspace_id":"w9"},"worktree":{"path":"/home/u/worktrees/x"},"root_pane":{"pane_id":"w9:p1"}}}' ;;
*) echo '{"result":{}}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// stubHeadless records launches instead of starting claude, reporting this
// test process as the worker so it reads as running.
func stubHeadless(t *testing.T) *[]headlessLaunch {
	t.Helper()
	var got []headlessLaunch
	prev := startHeadlessProcess
	startHeadlessProcess = func(l headlessLaunch) (int, error) {
		got = append(got, l)
		return os.Getpid(), nil
	}
	t.Cleanup(func() { startHeadlessProcess = prev })
	return &got
}

func writeWorkerSession(t *testing.T, w workerSession) {
	t.Helper()
	if _, err := updateWorkerSession(w.Name, true, func(r *workerSession) { *r = w }); err != nil {
		t.Fatal(err)
	}
}

func TestHerdrConfigValidationAndDefaults(t *testing.T) {
	write := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("repo = \"/tmp/qm-repo\"\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(t, "")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	h := cfg.HerdrWorkers
	if !h.headless() || h.maxPanes() != 6 || h.workspace() != "quartermaster workers" || h.idleClose() != 10*time.Minute {
		t.Fatalf("defaults = headless %v, max %d, workspace %q, idle %v", h.headless(), h.maxPanes(), h.workspace(), h.idleClose())
	}
	if (Config{}).HerdrWorkers.headless() {
		t.Fatal("a Config built in code runs headless; it should keep panes")
	}
	write(t, "[herdr]\nworkers = \"pane\"\nmax_panes = 0\nworkspace = \"bots\"\nidle_close = \"0s\"\n")
	if cfg, err = loadConfig(); err != nil {
		t.Fatal(err)
	}
	h = cfg.HerdrWorkers
	if h.headless() || h.maxPanes() != 0 || h.workspace() != "bots" || h.idleClose() != 0 {
		t.Fatalf("set = %+v", h)
	}
	for body, want := range map[string]string{
		"[herdr]\nworkers = \"tmux\"\n":     "[herdr] workers",
		"[herdr]\nmax_panes = -1\n":         "[herdr] max_panes",
		"[herdr]\nidle_close = \"soon\"\n":  "[herdr] idle_close",
		"[herdr]\nmax_pains = 3\n":          `[herdr] unknown setting "max_pains"`,
		"[herdr]\nidle_close = \"-1m\"\n":   "[herdr] idle_close",
		"[herdr]\nworkers = \"headless\"\n": "",
	} {
		write(t, body)
		_, err := loadConfig()
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", body, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", body, err, want)
		}
	}
}

func TestDispatchHeadlessClaudeWorker(t *testing.T) {
	dir := fakeWorkersHerdr(t)
	launches := stubHeadless(t)
	repo, _ := initRPCTestGitRepo(t, "main")
	cfg := hostsConfig()
	cfg.Repo = repo
	cfg.BaseBranch = "main"
	cfg.WorkerAgent = "claude"
	cfg.Worktrees.Cow = worktreeCowOff
	cfg.Worktrees.Directory = t.TempDir()
	cfg.HerdrWorkers.Workers = herdrWorkersHeadless
	t.Setenv("FAKE_TASK", `[{"id":"hw-1","title":"Headless work","status":"open","labels":["next"]}]`)

	msg, err := dispatch(cfg, newHerdr(), "hw-1", DispatchOpts{})
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if !strings.Contains(msg, "started claude on hw-1 (headless") {
		t.Fatalf("msg = %q", msg)
	}
	for _, l := range logLines(t, dir, "herdr") {
		for _, bad := range []string{"worktree create", "worktree open", "workspace create", "agent start", "agent prompt", "pane run"} {
			if strings.HasPrefix(l, bad) {
				t.Fatalf("headless dispatch called herdr %q", l)
			}
		}
	}
	if len(*launches) != 1 {
		t.Fatalf("launches = %d", len(*launches))
	}
	l := (*launches)[0]
	if l.Args[0] != "-p" || !slices.Contains(l.Args, "stream-json") || !slices.Contains(l.Args, "--verbose") || slices.Contains(l.Args, "--resume") {
		t.Fatalf("args = %q", l.Args)
	}
	if !strings.Contains(l.Env, "QUARTERMASTER_TASK='hw-1'") || !strings.Contains(l.Prompt, "hw-1") {
		t.Fatalf("env %q / prompt missing the task", l.Env)
	}
	wt := l.Cwd
	if fi, err := os.Stat(filepath.Join(wt, "README.md")); err != nil || fi.IsDir() {
		t.Fatalf("worktree %s not checked out: %v", wt, err)
	}
	if !strings.HasPrefix(wt, cfg.Worktrees.Directory) && !strings.Contains(wt, filepath.Base(cfg.Worktrees.Directory)) {
		t.Fatalf("worktree %s outside %s", wt, cfg.Worktrees.Directory)
	}
	if _, err := os.Stat(filepath.Join(wt, ".claude", "settings.local.json")); err != nil {
		t.Fatalf("activity hooks not installed: %v", err)
	}
	rec, ok := loadWorkerSession(agentName("hw-1"))
	if !ok || rec.Mode != herdrWorkersHeadless || rec.PID != os.Getpid() || rec.Cwd != wt || rec.Task != "hw-1" || !rec.running() {
		t.Fatalf("record = %+v (%v)", rec, ok)
	}

	// The running worker counts as the task's agent: no second dispatch.
	msg, err = dispatch(cfg, newHerdr(), "hw-1", DispatchOpts{})
	if err != nil || !strings.Contains(msg, "already has a headless worker") {
		t.Fatalf("second dispatch = %q, %v", msg, err)
	}
	if len(*launches) != 1 {
		t.Fatalf("second dispatch launched again")
	}

	// A focus dispatch (someone wants to watch) of another task gets a pane.
	t.Setenv("FAKE_TASK", `[{"id":"hw-2","title":"Watched work","status":"open","labels":["next"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "hw-2", DispatchOpts{Focus: true}); err != nil {
		t.Fatal(err)
	}
	if !hasLine(logLines(t, dir, "herdr"), "agent start hw-2") {
		t.Fatalf("focus dispatch didn't start a pane agent:\n%s", strings.Join(logLines(t, dir, "herdr"), "\n"))
	}
	if rec, ok := loadWorkerSession("hw-2"); !ok || rec.Mode != herdrWorkersPane || rec.Pane != "w9:p1" {
		t.Fatalf("pane record = %+v (%v)", rec, ok)
	}
}

func TestDispatchPaneModeKeepsPanes(t *testing.T) {
	dir := fakeWorkersHerdr(t)
	launches := stubHeadless(t)
	cfg := hostsConfig()
	cfg.WorkerAgent = "claude"
	cfg.Worktrees.Cow = worktreeCowOff
	cfg.HerdrWorkers.Workers = herdrWorkersPane
	t.Setenv("FAKE_TASK", `[{"id":"pm-1","title":"Pane work","status":"open","labels":["next"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "pm-1", DispatchOpts{}); err != nil {
		t.Fatal(err)
	}
	if len(*launches) != 0 || !hasLine(logLines(t, dir, "herdr"), "agent start pm-1") {
		t.Fatalf("pane mode launched headless or skipped the pane")
	}
}

func TestActivityEmitRecordsWorkerSession(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	writeWorkerSession(t, workerSession{Task: "es-1", Name: "es-1", Mode: herdrWorkersHeadless, Kind: "claude"})
	at := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	env := activityEmitEnv{
		Getenv: func(k string) string {
			if k == "QUARTERMASTER_BEAD" {
				return "es-1"
			}
			return ""
		},
		Now:    func() time.Time { return at },
		Record: func(context.Context, ActivityEvent) (ActivityEvent, error) { return ActivityEvent{}, nil },
	}
	if err := activityEmitOnce(context.Background(), env, []string{"--harness", "claude", `{"hook_event_name":"Stop","session_id":"sess-9"}`}); err != nil {
		t.Fatal(err)
	}
	rec, _ := loadWorkerSession("es-1")
	if rec.SessionID != "sess-9" || rec.LastKind != store.ActivityStop || !rec.LastStop.Equal(at) {
		t.Fatalf("record = %+v", rec)
	}
	// A tool event of the same session doesn't rewrite the record.
	before := rec.Updated
	noteWorkerSessionEvent(store.ActivityEvent{Task: "es-1", SessionID: "sess-9", Kind: store.ActivityToolStart, At: at.Add(time.Minute)})
	if rec, _ = loadWorkerSession("es-1"); !rec.Updated.Equal(before) {
		t.Fatal("a tool event rewrote the record")
	}
	// Events without a real session or without a record are ignored.
	noteWorkerSessionEvent(store.ActivityEvent{Task: "es-1", SessionID: "pane:w1:p1", Kind: store.ActivityStop, At: at})
	noteWorkerSessionEvent(store.ActivityEvent{Task: "nobody", SessionID: "s", Kind: store.ActivityStop, At: at})
	if _, ok := loadWorkerSession("nobody"); ok {
		t.Fatal("an event created a record")
	}
	if rec, _ = loadWorkerSession("es-1"); rec.SessionID != "sess-9" {
		t.Fatalf("session id = %q", rec.SessionID)
	}
}

func TestFocusWorkerSession(t *testing.T) {
	dir := fakeWorkersHerdr(t)
	cfg := hostsConfig()
	wt := t.TempDir()

	t.Run("running headless asks for a pane when it stops", func(t *testing.T) {
		writeWorkerSession(t, workerSession{Task: "fw-run", Name: "fw-run", Mode: herdrWorkersHeadless, Kind: "claude", Cwd: wt, PID: os.Getpid(), PIDStart: processStartTime(os.Getpid())})
		msg, err := focusTask(cfg, newHerdr(), "fw-run", "", "")
		if err != nil || !strings.Contains(msg, "running headless") || !strings.Contains(msg, "a pane opens when it stops") {
			t.Fatalf("focus = %q, %v", msg, err)
		}
		if rec, _ := loadWorkerSession("fw-run"); !rec.WatchRequested {
			t.Fatal("watch not requested")
		}
	})

	t.Run("stopped session resumes in a new workers workspace", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		writeWorkerSession(t, workerSession{Task: "fw-stop", Name: "fw-stop", Mode: herdrWorkersHeadless, Kind: "claude", Cwd: wt, SessionID: "sess-1", Args: []string{"--model", "opus"}})
		msg, err := focusTask(cfg, newHerdr(), "fw-stop", "", "")
		if err != nil || !strings.Contains(msg, "resumed fw-stop's session sess-1 in w5:p1") {
			t.Fatalf("focus = %q, %v", msg, err)
		}
		lines := logLines(t, dir, "herdr")
		for _, want := range []string{"workspace create --cwd " + wt + " --label quartermaster workers --focus", "pane run w5:p1 cd ", "agent start fw-stop --kind claude --pane w5:p1 --timeout 30000 -- --model opus --resume sess-1", "agent focus fw-stop"} {
			if !hasLine(lines, want) {
				t.Fatalf("missing %q in:\n%s", want, strings.Join(lines, "\n"))
			}
		}
		if rec, _ := loadWorkerSession("fw-stop"); rec.Mode != herdrWorkersPane || rec.Pane != "w5:p1" {
			t.Fatalf("record = %+v", rec)
		}
	})

	t.Run("an existing workers workspace gets a new tab", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		t.Setenv("FAKE_WORKSPACES", `[{"workspace_id":"w5","label":"quartermaster workers"}]`)
		writeWorkerSession(t, workerSession{Task: "fw-tab", Name: "fw-tab", Mode: herdrWorkersHeadless, Kind: "claude", Cwd: wt, SessionID: "sess-2"})
		if _, err := focusTask(cfg, newHerdr(), "fw-tab", "", ""); err != nil {
			t.Fatal(err)
		}
		if !hasLine(logLines(t, dir, "herdr"), "tab create --workspace w5 --cwd "+wt) {
			t.Fatalf("no tab create:\n%s", strings.Join(logLines(t, dir, "herdr"), "\n"))
		}
	})

	t.Run("the desk never dispatches a task without a session", func(t *testing.T) {
		if _, err := openWorkerFromDesk(cfg, newHerdr(), "fw-none"); err == nil || !strings.Contains(err.Error(), "no session to open") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestPickEvictionsLeastRecentlyUsedIdle(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	pane := func(name, status string, focused bool, kind string, used time.Duration, task string) workerPane {
		return workerPane{
			Agent:  Agent{Name: name, Status: status, Focused: focused},
			Rec:    workerSession{Name: name, LastKind: kind, LastEventAt: now.Add(-used)},
			Status: task,
		}
	}
	panes := []workerPane{
		pane("new", "idle", false, store.ActivityStop, 10*time.Minute, StatusInProgress),
		pane("busy", "working", false, store.ActivityStop, 3*time.Hour, StatusInProgress),
		pane("old", "done", false, store.ActivityStop, 2*time.Hour, StatusInProgress),
		pane("watched", "idle", true, store.ActivityStop, 3*time.Hour, StatusInProgress),
		pane("mid", "idle", false, store.ActivitySessionEnd, time.Hour, StatusInProgress),
		pane("asking", "idle", false, store.ActivityStop, 4*time.Hour, StatusNeedsMe),
		pane("midturn", "idle", false, store.ActivityPrompt, 4*time.Hour, StatusInProgress),
		pane("justopened", "idle", false, store.ActivityStop, time.Minute, StatusInProgress),
	}
	var names []string
	for _, p := range pickEvictions(panes, 2, now) {
		names = append(names, p.Agent.Name)
	}
	if !slices.Equal(names, []string{"old", "mid"}) {
		t.Fatalf("evict = %v", names)
	}
	names = nil
	for _, p := range pickEvictions(panes, 10, now) {
		names = append(names, p.Agent.Name)
	}
	// Never: working, focused, needs_me, mid-turn, or used under the floor.
	if !slices.Equal(names, []string{"old", "mid", "new"}) {
		t.Fatalf("evictable = %v", names)
	}
	if pickEvictions(panes, 0, now) != nil {
		t.Fatal("evicted with no need")
	}
}

func TestManagedWorkerPanesNeedTheirRecord(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	writeWorkerSession(t, workerSession{Task: "mp-own", Name: "mp-own", Mode: herdrWorkersPane, Pane: "w5:p1"})
	writeWorkerSession(t, workerSession{Task: "mp-moved", Name: "mp-moved", Mode: herdrWorkersPane, Pane: "w5:p9"})
	writeWorkerSession(t, workerSession{Task: "mp-headless", Name: "mp-headless", Mode: herdrWorkersHeadless})
	agents := []Agent{
		{Name: "mp-own", PaneID: "w5:p1", WorkspaceID: "w5"},
		{Name: "mp-moved", PaneID: "w5:p2", WorkspaceID: "w5"},
		{Name: "mp-headless", PaneID: "w5:p3", WorkspaceID: "w5"},
		{Name: "someone", PaneID: "w5:p4", WorkspaceID: "w5"},
		{Name: "mp-own", PaneID: "", Backend: headlessBackend},
	}
	panes := managedWorkerPanes(agents, func(string) string { return StatusInProgress })
	if len(panes) != 1 || panes[0].Agent.PaneID != "w5:p1" || panes[0].Status != StatusInProgress {
		t.Fatalf("managed = %+v", panes)
	}
}

func TestWorkerPanesPass(t *testing.T) {
	dir := fakeWorkersHerdr(t)
	wt := t.TempDir()
	now := time.Now().UTC()
	cfg := hostsConfig()
	status := map[string]string{}
	var logs []string
	env := workerPaneEnv{
		cfg:    cfg,
		h:      newHerdr(),
		status: func(id string) string { return status[id] },
		logf:   func(f string, a ...any) { logs = append(logs, f) },
	}
	old := now.Add(-time.Hour)

	// Idle after a Stop for longer than idle_close: closed, session kept.
	writeWorkerSession(t, workerSession{Task: "wp-idle", Name: "wp-idle", Mode: herdrWorkersPane, Pane: "w5:p1", Kind: "claude", Cwd: wt, SessionID: "s1", LastKind: store.ActivityStop, LastEventAt: old})
	// Same, but the task needs the operator: stays open.
	writeWorkerSession(t, workerSession{Task: "wp-needs", Name: "wp-needs", Mode: herdrWorkersPane, Pane: "w5:p2", Kind: "claude", Cwd: wt, SessionID: "s2", LastKind: store.ActivityStop, LastEventAt: old})
	// Stopped a minute ago: stays open.
	writeWorkerSession(t, workerSession{Task: "wp-fresh", Name: "wp-fresh", Mode: herdrWorkersPane, Pane: "w5:p3", Kind: "claude", Cwd: wt, SessionID: "s3", LastKind: store.ActivityStop, LastEventAt: now.Add(-time.Minute)})
	// Its pane is gone: back to a stopped session.
	writeWorkerSession(t, workerSession{Task: "wp-gone", Name: "wp-gone", Mode: herdrWorkersPane, Kind: "claude", Cwd: wt, SessionID: "s4", PaneOpenedAt: old})
	// Opened five seconds ago and not listed yet: still starting.
	writeWorkerSession(t, workerSession{Task: "wp-starting", Name: "wp-starting", Mode: herdrWorkersPane, Kind: "claude", Cwd: wt, SessionID: "s6", PaneOpenedAt: now.Add(-5 * time.Second)})
	// A stopped headless session whose task needs the operator: opened once.
	writeWorkerSession(t, workerSession{Task: "wp-ask", Name: "wp-ask", Mode: herdrWorkersHeadless, Kind: "claude", Cwd: wt, SessionID: "s5", LastKind: store.ActivityStop, LastStop: old})
	for id, s := range map[string]string{"wp-idle": StatusInProgress, "wp-needs": StatusNeedsMe, "wp-fresh": StatusInProgress, "wp-gone": StatusInProgress, "wp-starting": StatusNeedsMe, "wp-ask": StatusNeedsMe} {
		status[id] = s
	}

	agents := []Agent{
		{Name: "wp-idle", Status: "idle", PaneID: "w5:p1"},
		{Name: "wp-needs", Status: "idle", PaneID: "w5:p2"},
		{Name: "wp-fresh", Status: "done", PaneID: "w5:p3"},
	}
	t.Setenv("FAKE_LOCAL_AGENTS", `[{"name":"wp-needs","agent_status":"idle","pane_id":"w5:p2"},{"name":"wp-fresh","agent_status":"done","pane_id":"w5:p3"}]`)
	workerPanesPass(env, agents, true, now)

	lines := logLines(t, dir, "herdr")
	if !hasLine(lines, "pane close w5:p1") {
		t.Fatalf("idle pane not closed:\n%s\nlogs %v", strings.Join(lines, "\n"), logs)
	}
	if hasLine(lines, "pane close w5:p2") || hasLine(lines, "pane close w5:p3") {
		t.Fatalf("closed a needs_me or fresh pane:\n%s", strings.Join(lines, "\n"))
	}
	if rec, _ := loadWorkerSession("wp-idle"); rec.Mode != herdrWorkersHeadless || rec.SessionID != "s1" || rec.ShownAt.IsZero() {
		t.Fatalf("closed record = %+v", rec)
	}
	if rec, _ := loadWorkerSession("wp-gone"); rec.Mode != herdrWorkersHeadless || rec.ShownAt.IsZero() {
		t.Fatalf("gone record = %+v", rec)
	}
	if rec, _ := loadWorkerSession("wp-starting"); rec.Mode != herdrWorkersPane {
		t.Fatalf("a starting pane was marked gone: %+v", rec)
	}
	if hasLine(lines, "agent start wp-starting") {
		t.Fatal("a starting pane was opened again")
	}
	if !hasLine(lines, "agent start wp-ask --kind claude --pane w5:p1 --timeout 30000 -- --resume s5") {
		t.Fatalf("needs_me session not reopened:\n%s", strings.Join(lines, "\n"))
	}
	rec, _ := loadWorkerSession("wp-ask")
	if rec.Mode != herdrWorkersPane || rec.Pane != "w5:p1" || rec.ShownAt.IsZero() || rec.PaneOpenedAt.IsZero() {
		t.Fatalf("reopened record = %+v", rec)
	}

	// The operator closes that pane; the killed session fires SessionEnd.
	// Neither the close nor the SessionEnd is a new stop: it stays closed.
	_ = os.Remove(filepath.Join(dir, "herdr.log"))
	_, _ = updateWorkerSession("wp-ask", false, func(w *workerSession) { w.PaneOpenedAt = old })
	later := now.Add(time.Minute)
	noteWorkerSessionEvent(store.ActivityEvent{Task: "wp-ask", SessionID: "s5", Kind: store.ActivitySessionEnd, At: later})
	workerPanesPass(env, nil, true, later)
	workerPanesPass(env, nil, true, later.Add(time.Minute))
	if hasLine(logLines(t, dir, "herdr"), "agent start wp-ask") {
		t.Fatal("reopened a pane the operator closed")
	}
	if rec, _ := loadWorkerSession("wp-ask"); rec.Mode != herdrWorkersHeadless {
		t.Fatalf("closed pane record = %+v", rec)
	}
	// A real new Stop (the session ran again, headless) reopens it.
	noteWorkerSessionEvent(store.ActivityEvent{Task: "wp-ask", SessionID: "s5", Kind: store.ActivityStop, At: time.Now().Add(time.Second)})
	workerPanesPass(env, nil, true, time.Now().Add(2*time.Second))
	if !hasLine(logLines(t, dir, "herdr"), "agent start wp-ask") {
		t.Fatal("a new stop didn't reopen the needs_me session")
	}

	// A partial agent listing changes nothing.
	_ = os.Remove(filepath.Join(dir, "herdr.log"))
	writeWorkerSession(t, workerSession{Task: "wp-part", Name: "wp-part", Mode: herdrWorkersPane, Kind: "claude", Cwd: wt})
	workerPanesPass(env, nil, false, now)
	if rec, _ := loadWorkerSession("wp-part"); rec.Mode != herdrWorkersPane {
		t.Fatal("a partial listing marked a pane gone")
	}
}

func TestWorkerPanesCapClosesLeastRecentlyUsed(t *testing.T) {
	dir := fakeWorkersHerdr(t)
	one := 1
	cfg := hostsConfig()
	cfg.HerdrWorkers.MaxPanes = &one
	cfg.HerdrWorkers.IdleClose = "0s"
	now := time.Now()
	writeWorkerSession(t, workerSession{Task: "cap-a", Name: "cap-a", Mode: herdrWorkersPane, Pane: "w5:p1", Kind: "claude", LastKind: store.ActivityStop, LastEventAt: now.Add(-2 * time.Hour)})
	writeWorkerSession(t, workerSession{Task: "cap-b", Name: "cap-b", Mode: herdrWorkersPane, Pane: "w5:p2", Kind: "claude", LastKind: store.ActivityStop, LastEventAt: now.Add(-10 * time.Minute)})
	writeWorkerSession(t, workerSession{Task: "cap-c", Name: "cap-c", Mode: herdrWorkersPane, Pane: "w5:p3", Kind: "claude", LastKind: store.ActivityStop, LastEventAt: now.Add(-3 * time.Hour)})
	t.Setenv("FAKE_LOCAL_AGENTS", `[{"name":"cap-a","agent_status":"idle","pane_id":"w5:p1"},{"name":"cap-b","agent_status":"idle","pane_id":"w5:p2"},{"name":"cap-c","agent_status":"idle","pane_id":"w5:p3"},{"name":"stranger","agent_status":"idle","pane_id":"w5:p4","workspace_id":"w5"}]`)
	agents, err := newHerdr().Agents()
	if err != nil {
		t.Fatal(err)
	}
	status := func(id string) string {
		if id == "cap-c" {
			return StatusNeedsMe // oldest, but waiting on the operator
		}
		return StatusInProgress
	}
	workerPanesPass(workerPaneEnv{cfg: cfg, h: newHerdr(), status: status, logf: func(string, ...any) {}}, agents, true, now)
	lines := logLines(t, dir, "herdr")
	if !hasLine(lines, "pane close w5:p1") || !hasLine(lines, "pane close w5:p2") {
		t.Fatalf("cap didn't close the idle panes:\n%s", strings.Join(lines, "\n"))
	}
	if hasLine(lines, "pane close w5:p3") || hasLine(lines, "pane close w5:p4") {
		t.Fatalf("cap closed a needs_me pane or one it doesn't manage:\n%s", strings.Join(lines, "\n"))
	}
}

func TestHeadlessEnvStripsDispatcherContext(t *testing.T) {
	got := headlessEnv([]string{
		"PATH=/bin", "HOME=/home/u",
		"HERDR_ENV=1", "HERDR_PANE_ID=wRA:p1", "HERDR_WORKSPACE_ID=wRA", "HERDR_TAB_ID=wRA:t1", "HERDR_SOCKET_PATH=/s", "HERDR_SESSION=x",
		"QUARTERMASTER_TASK=someone-else", "QUARTERMASTER_ROLE=reviewer", "QUARTERMASTER_EXEC_SOCKET=/x",
		"QUARTERMASTER_STATE_DIR=/state", "QUARTERMASTER_CONFIG_DIR=/cfg",
		"CLAUDECODE=1", "CLAUDE_CODE_ENTRYPOINT=cli", "CLAUDE_CODE_USE_BEDROCK=1",
	})
	want := []string{"PATH=/bin", "HOME=/home/u", "QUARTERMASTER_STATE_DIR=/state", "QUARTERMASTER_CONFIG_DIR=/cfg", "CLAUDE_CODE_USE_BEDROCK=1", "QUARTERMASTER_WORKER_MODE=headless"}
	if !slices.Equal(got, want) {
		t.Fatalf("env = %q\nwant %q", got, want)
	}
}

// The real launcher, with a claude stand-in that reports its environment:
// nothing of the dispatcher's pane reaches the worker, and the env line's own
// settings do.
func TestStartHeadlessProcessEnvironment(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	bin := t.TempDir()
	out := filepath.Join(t.TempDir(), "env")
	script := "#!/bin/sh\nenv > " + out + ".tmp\ncat > " + out + ".stdin\nmv " + out + ".tmp " + out + "\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "wRA:p1")
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/herdr.sock")
	t.Setenv("QUARTERMASTER_BEAD", "dispatcher-task")
	if err := os.MkdirAll(workersDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	pid, err := startHeadlessProcess(headlessLaunch{Name: "env-1", Cwd: t.TempDir(), Env: "export QUARTERMASTER_TASK='env-1'", Args: []string{"-p"}, Prompt: "the brief", Log: workerLogPath("env-1")})
	if err != nil || pid <= 0 {
		t.Fatalf("start = %d, %v", pid, err)
	}
	var env string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(out); err == nil {
			env = string(b)
			break
		}
	}
	if env == "" {
		t.Fatal("the stand-in never ran")
	}
	for _, bad := range []string{"HERDR_ENV=", "HERDR_PANE_ID=", "HERDR_SOCKET_PATH=", "QUARTERMASTER_TASK=dispatcher-task"} {
		if strings.Contains(env, bad) {
			t.Errorf("worker inherited %s", bad)
		}
	}
	for _, want := range []string{"QUARTERMASTER_TASK=env-1", "QUARTERMASTER_WORKER_MODE=headless"} {
		if !strings.Contains(env, want) {
			t.Errorf("worker env lacks %s", want)
		}
	}
	if b, _ := os.ReadFile(out + ".stdin"); string(b) != "the brief" {
		t.Errorf("stdin = %q", b)
	}
}

func TestActivityEmitHeadlessWorkerClaimsNoPane(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	var got ActivityEvent
	emit := func(mode string) {
		env := activityEmitEnv{
			Getenv: func(k string) string {
				return map[string]string{"QUARTERMASTER_TASK": "hp-1", "HERDR_PANE_ID": "wRA:p1", workerModeEnv: mode}[k]
			},
			Record: func(_ context.Context, ev ActivityEvent) (ActivityEvent, error) { got = ev; return ev, nil },
		}
		if err := activityEmitOnce(context.Background(), env, []string{"--harness", "claude", `{"hook_event_name":"PreToolUse","tool_name":"Bash","session_id":"s1"}`}); err != nil {
			t.Fatal(err)
		}
	}
	emit("headless")
	if got.Pane != "" {
		t.Fatalf("headless event pane = %q", got.Pane)
	}
	emit("")
	if got.Pane != "wRA:p1" {
		t.Fatalf("pane worker event pane = %q", got.Pane)
	}
}

func TestLaunchHeadlessWorkerKeepsHookFields(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	shown := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	writeWorkerSession(t, workerSession{Task: "lk-1", Name: "lk-1", Mode: herdrWorkersHeadless, ShownAt: shown, LastStop: shown})
	prev := startHeadlessProcess
	t.Cleanup(func() { startHeadlessProcess = prev })
	startHeadlessProcess = func(l headlessLaunch) (int, error) {
		// The worker's first hook fires before the launcher returns.
		noteWorkerSessionEvent(store.ActivityEvent{Task: "lk-1", SessionID: "sess-first", Kind: store.ActivitySessionStart, At: time.Now()})
		return os.Getpid(), nil
	}
	rec, err := launchHeadlessWorker(workerSession{Task: "lk-1", Name: "lk-1", Harness: "claude", Kind: "claude", Cwd: t.TempDir(), Args: []string{"--model", "opus"}}, "true", "brief", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.SessionID != "sess-first" || rec.LastKind != store.ActivitySessionStart || !rec.ShownAt.Equal(shown) || !rec.LastStop.Equal(shown) {
		t.Fatalf("hook fields lost: %+v", rec)
	}
	if rec.PID != os.Getpid() || !rec.running() || !slices.Equal(rec.Args, []string{"--model", "opus"}) {
		t.Fatalf("launch fields = %+v", rec)
	}
	// A brand-new task's SessionStart lands too: the record exists first.
	startHeadlessProcess = func(l headlessLaunch) (int, error) {
		noteWorkerSessionEvent(store.ActivityEvent{Task: "lk-2", SessionID: "sess-new", Kind: store.ActivitySessionStart, At: time.Now()})
		return os.Getpid(), nil
	}
	if rec, err = launchHeadlessWorker(workerSession{Task: "lk-2", Name: "lk-2", Kind: "claude", Cwd: t.TempDir()}, "true", "brief", ""); err != nil || rec.SessionID != "sess-new" {
		t.Fatalf("new task record = %+v, %v", rec, err)
	}
}

func TestStopWorkerProcess(t *testing.T) {
	oldStop, oldKill := workerStopWait, workerKillWait
	workerStopWait, workerKillWait = 300*time.Millisecond, 2*time.Second
	t.Cleanup(func() { workerStopWait, workerKillWait = oldStop, oldKill })
	start := func(t *testing.T, script string) (int, func()) {
		cmd := exec.Command("sh", "-c", script)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-done })
		return cmd.Process.Pid, func() { <-done }
	}

	pid, _ := start(t, "trap '' TERM; while :; do sleep 0.05; done")
	time.Sleep(100 * time.Millisecond) // let the trap install
	if err := stopWorkerProcess(pid, processStartTime(pid)); err != nil {
		t.Fatal(err)
	}
	if processAlive(pid) {
		t.Fatal("a worker that ignores SIGTERM survived")
	}

	// A recycled pid (start time differs) is never signalled.
	pid, _ = start(t, "sleep 30")
	if err := stopWorkerProcess(pid, "proc:1"); err != nil {
		t.Fatal(err)
	}
	if !processAlive(pid) {
		t.Fatal("signalled a process that isn't the recorded worker")
	}
}

func TestDispatchHeadlessResumesStoppedSession(t *testing.T) {
	fakeWorkersHerdr(t)
	launches := stubHeadless(t)
	repo, _ := initRPCTestGitRepo(t, "main")
	cfg := hostsConfig()
	cfg.Repo = repo
	cfg.BaseBranch = "main"
	cfg.WorkerAgent = "claude"
	cfg.Worktrees.Cow = worktreeCowOff
	cfg.Worktrees.Directory = t.TempDir()
	cfg.HerdrWorkers.Workers = herdrWorkersHeadless
	t.Setenv("FAKE_TASK", `[{"id":"rd-1","title":"Again","status":"in_progress","labels":["next"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "rd-1", DispatchOpts{}); err != nil {
		t.Fatal(err)
	}
	// The worker ran, a hook recorded its session, and it exited.
	_, _ = updateWorkerSession("rd-1", false, func(w *workerSession) {
		w.PID, w.PIDStart, w.SessionID, w.LastKind = 0, "", "sess-rd", store.ActivityStop
	})
	msg, err := dispatch(cfg, newHerdr(), "rd-1", DispatchOpts{})
	if err != nil || !strings.Contains(msg, "headless") {
		t.Fatalf("redispatch = %q, %v", msg, err)
	}
	if len(*launches) != 2 {
		t.Fatalf("launches = %d", len(*launches))
	}
	l := (*launches)[1]
	if i := slices.Index(l.Args, "--resume"); i < 0 || l.Args[i+1] != "sess-rd" {
		t.Fatalf("redispatch args = %q", l.Args)
	}
	if !strings.HasPrefix(l.Prompt, "quartermaster dispatched rd-1 to you again") || !strings.Contains(l.Prompt, "rd-1") {
		t.Fatalf("redispatch prompt = %q", l.Prompt[:min(len(l.Prompt), 120)])
	}
	if rec, _ := loadWorkerSession("rd-1"); rec.SessionID != "sess-rd" || rec.LastKind != store.ActivityStop || !rec.running() {
		t.Fatalf("record after redispatch = %+v", rec)
	}
}

func TestPromptHeadlessWorker(t *testing.T) {
	fakeWorkersHerdr(t)
	launches := stubHeadless(t)
	wt := t.TempDir()
	writeWorkerSession(t, workerSession{Task: "ph-run", Name: "ph-run", Mode: herdrWorkersHeadless, Kind: "claude", Cwd: wt, PID: os.Getpid(), PIDStart: processStartTime(os.Getpid())})
	if err := newHerdr().Prompt("ph-run", "hi"); err == nil || !strings.Contains(err.Error(), "takes no input until it stops") {
		t.Fatalf("prompt running = %v", err)
	}
	writeWorkerSession(t, workerSession{Task: "ph-stop", Name: "ph-stop", Mode: herdrWorkersHeadless, Kind: "claude", Cwd: wt, SessionID: "sess-7", Args: []string{"--model", "opus"}})
	if err := newHerdr().Prompt("ph-stop", "carry on"); err != nil {
		t.Fatal(err)
	}
	if len(*launches) != 1 {
		t.Fatalf("launches = %d", len(*launches))
	}
	l := (*launches)[0]
	if l.Prompt != "carry on" || !slices.Equal(l.Args[:5], []string{"-p", "--model", "opus", "--resume", "sess-7"}) || !strings.Contains(l.Env, "QUARTERMASTER_TASK='ph-stop'") {
		t.Fatalf("launch = %+v", l)
	}
	if rec, _ := loadWorkerSession("ph-stop"); !rec.running() || rec.SessionID != "sess-7" {
		t.Fatalf("record = %+v", rec)
	}
}

func TestResolveRefusesRunningHeadlessWorker(t *testing.T) {
	fakeWorkersHerdr(t)
	cfg := hostsConfig()
	t.Setenv("FAKE_TASK", `[{"id":"rs-1","title":"Done","status":"closed","labels":[]}]`)
	writeWorkerSession(t, workerSession{Task: "rs-1", Name: "rs-1", Mode: herdrWorkersHeadless, Kind: "claude", PID: os.Getpid(), PIDStart: processStartTime(os.Getpid())})
	if _, err := resolve(cfg, newHerdr(), "rs-1", false); err == nil || !strings.Contains(err.Error(), "still working") {
		t.Fatalf("resolve = %v", err)
	}
	if _, ok := loadWorkerSession("rs-1"); !ok {
		t.Fatal("a refused resolve removed the record")
	}
}

func TestActivitySessionOpenEndpoint(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	testTapOwnIP(t)
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) { return nil, false })
	s.base = tapGuardName
	var opened []string
	s.workerOpen = func(task string) (string, error) {
		opened = append(opened, task)
		return "resumed " + task, nil
	}
	hdr := func() http.Header {
		return tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json", tapDeskCSRFHeader, tapDeskCSRFValue)
	}
	path := tapGuardName + "/desk/activity/sessions/open"
	rec := doDeskReq(s, http.MethodPost, path, strings.NewReader(`{"task":"task-1"}`), hdr(), tapPhoneAddr)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "resumed task-1") || !slices.Equal(opened, []string{"task-1"}) {
		t.Fatalf("POST open = %d %s (opened %v)", rec.Code, rec.Body.String(), opened)
	}
	assertDeskSecurityHeaders(t, "POST /desk/activity/sessions/open", rec.Header())
	noCSRF := tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json")
	for name, c := range map[string]struct {
		method string
		body   string
		h      http.Header
		addr   string
		want   int
	}{
		"GET":         {http.MethodGet, "", hdr(), tapPhoneAddr, http.StatusMethodNotAllowed},
		"no CSRF":     {http.MethodPost, `{"task":"task-1"}`, noCSRF, tapPhoneAddr, http.StatusForbidden},
		"bad task":    {http.MethodPost, `{"task":"../x"}`, hdr(), tapPhoneAddr, http.StatusBadRequest},
		"extra field": {http.MethodPost, `{"task":"task-1","x":1}`, hdr(), tapPhoneAddr, http.StatusBadRequest},
		"off tailnet": {http.MethodPost, `{"task":"task-1"}`, hdr(), "127.0.0.1:4000", http.StatusForbidden},
	} {
		rec := doDeskReq(s, c.method, path, strings.NewReader(c.body), c.h, c.addr)
		if rec.Code != c.want {
			t.Errorf("%s = %d %s, want %d", name, rec.Code, rec.Body.String(), c.want)
		}
	}
	if len(opened) != 1 {
		t.Fatalf("a refused request opened a session: %v", opened)
	}
}

// ---------------------------------------------------------------------------
// Fresh context ([workers] fresh_context).

func TestWorkersConfigContextBudget(t *testing.T) {
	write := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("repo = \"/tmp/qm-repo\"\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(t, "")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Workers.freshContext() || cfg.Workers.contextBudget() != defaultWorkerContextBudget {
		t.Fatalf("defaults = %+v, budget %d", cfg.Workers, cfg.Workers.contextBudget())
	}
	if (Config{}).Workers.contextBudget() != defaultWorkerContextBudget {
		t.Fatal("a Config built in code has no budget; fresh_context is on by default")
	}
	write(t, "[workers]\nfresh_context = false\ncontext_budget_tokens = 300000\n")
	if cfg, err = loadConfig(); err != nil {
		t.Fatal(err)
	}
	if cfg.Workers.freshContext() || cfg.Workers.contextBudget() != 0 {
		t.Fatalf("off = %+v, budget %d", cfg.Workers, cfg.Workers.contextBudget())
	}
	write(t, "[workers]\ncontext_budget_tokens = 300000\n")
	if cfg, err = loadConfig(); err != nil || cfg.Workers.contextBudget() != 300000 {
		t.Fatalf("set = %+v, %v", cfg.Workers, err)
	}
	for body, want := range map[string]string{
		"[workers]\ncontext_budget_tokens = 99999\n":  "[workers] context_budget_tokens",
		"[workers]\ncontext_budget_tokens = -1\n":     "[workers] context_budget_tokens",
		"[workers]\nfresh_contxt = true\n":            `[workers] unknown setting "fresh_contxt"`,
		"[workers]\ncontext_budget_tokens = 100000\n": "",
	} {
		write(t, body)
		_, err := loadConfig()
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", body, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", body, err, want)
		}
	}
}

func TestClaudeCompactWindowEnv(t *testing.T) {
	cfg := hostsConfig()
	if env := claudeCompactWindowEnv(cfg); env != " CLAUDE_CODE_AUTO_COMPACT_WINDOW=200000" {
		t.Fatalf("default = %q", env)
	}
	// Only headless launches get it: a pane worker's env line is unchanged.
	if env := workerEnvLine(cfg, localHost, "claude", "ce-1", ""); strings.Contains(env, claudeAutoCompactEnv) {
		t.Fatalf("pane env line = %q", env)
	}
	cfg.Workers.ContextBudgetTokens = 150000
	if env := claudeCompactWindowEnv(cfg); env != " CLAUDE_CODE_AUTO_COMPACT_WINDOW=150000" {
		t.Fatalf("budget = %q", env)
	}
	off := false
	cfg.Workers.FreshContext = &off
	if env := claudeCompactWindowEnv(cfg); env != "" {
		t.Fatalf("fresh_context = false still sets the window: %q", env)
	}
	// The operator's own window wins.
	cfg.Workers.FreshContext = nil
	cfg.Agents = map[string]AgentConfig{"claude": {Env: []string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW=400000"}}}
	if env := claudeCompactWindowEnv(cfg); env != "" {
		t.Fatalf("agent env = %q", env)
	}
}

// Claude Code transcript lines for the fresh-context tests.
func ccAssistant(id, stop string, tokens int, blocks ...map[string]any) map[string]any {
	return map[string]any{"type": "assistant", "message": map[string]any{
		"id": id, "model": "claude-opus-5-5", "role": "assistant", "stop_reason": stop, "content": blocks,
		"usage": map[string]any{"input_tokens": 10, "cache_read_input_tokens": tokens - 110, "cache_creation_input_tokens": 0, "output_tokens": 100},
	}}
}
func ccUser(content any) map[string]any {
	return map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}}
}
func ccText(s string) map[string]any { return map[string]any{"type": "text", "text": s} }
func ccToolUse() map[string]any {
	return map[string]any{"type": "tool_use", "id": "tu-1", "name": "Bash", "input": map[string]any{"command": "go test"}}
}
func ccToolResult() any {
	return []map[string]any{{"type": "tool_result", "tool_use_id": "tu-1", "content": "ok"}}
}

func ccTranscript(t *testing.T, lines ...map[string]any) string {
	t.Helper()
	var b strings.Builder
	for _, l := range lines {
		raw, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}

// writeCCTranscript writes session's transcript where Claude Code keeps it
// for a session working in cwd.
func writeCCTranscript(t *testing.T, cwd, session string, lines ...map[string]any) {
	t.Helper()
	dir := filepath.Join(claudeHome(), "projects", claudeProjectSlug(cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, session+".jsonl"), []byte(ccTranscript(t, lines...)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadClaudeSessionTail(t *testing.T) {
	settled := []map[string]any{
		{"type": "session-owner"},
		ccUser("do the task"),
		ccAssistant("m1", "tool_use", 1000, ccToolUse()),
		ccUser(ccToolResult()),
		// One message, one line per block, the same usage on each.
		ccAssistant("m2", "end_turn", 250000, ccText("Shipped X.")),
		ccAssistant("m2", "end_turn", 250000, ccText("## Next\n1. Wait for CI.")),
	}
	tail := readClaudeSessionTail(strings.NewReader(ccTranscript(t, settled...)))
	if !tail.Settled || tail.Tokens != 250000 || tail.Progress != "Shipped X.\n\n## Next\n1. Wait for CI." {
		t.Fatalf("settled tail = %+v", tail)
	}

	sidechain := ccAssistant("s1", "tool_use", 900000, ccToolUse())
	sidechain["isSidechain"] = true
	meta := ccUser("<local-command-caveat>")
	meta["isMeta"] = true
	synthetic := ccAssistant("syn", "end_turn", 0, ccText("No response requested."))
	synthetic["message"].(map[string]any)["model"] = "<synthetic>"
	tail = readClaudeSessionTail(strings.NewReader(ccTranscript(t, append(slices.Clone(settled), sidechain, meta, synthetic)...)))
	if !tail.Settled || tail.Tokens != 250000 || !strings.HasPrefix(tail.Progress, "Shipped X.") {
		t.Fatalf("subagent, meta and synthetic lines are not the session's: %+v", tail)
	}

	for name, lines := range map[string][]map[string]any{
		"a tool call pending":   {ccUser("go"), ccAssistant("m1", "tool_use", 300000, ccText("Running the tests."), ccToolUse())},
		"a tool result pending": {ccUser("go"), ccAssistant("m1", "tool_use", 300000, ccToolUse()), ccUser(ccToolResult())},
		"a prompt unanswered":   append(slices.Clone(settled), ccUser("and one more thing")),
		"empty":                 {{"type": "session-owner"}},
	} {
		if tail := readClaudeSessionTail(strings.NewReader(ccTranscript(t, lines...))); tail.Settled {
			t.Errorf("%s: settled = true (%+v)", name, tail)
		}
	}
}

func TestClipMiddle(t *testing.T) {
	if got := clipMiddle("short", 10); got != "short" {
		t.Fatal(got)
	}
	s := strings.Repeat("é", 50) + strings.Repeat("x", 100) + strings.Repeat("ü", 50)
	got := clipMiddle(s, 120)
	if !utf8.ValidString(got) || !strings.HasPrefix(got, "éé") || !strings.HasSuffix(got, "üü") || !strings.Contains(got, "omitted") {
		t.Fatalf("clipped = %q", got)
	}
	if len(got) > 120+len("\n\n[… middle of the report omitted …]\n\n")+2 {
		t.Fatalf("clipped length %d", len(got))
	}
}

func TestHeadlessRotationDueOnlyAtSafePoint(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	wt := t.TempDir()
	writeCCTranscript(t, wt, "sess-big", ccUser("go"), ccAssistant("m1", "end_turn", 250000, ccText("Done so far.")))
	writeCCTranscript(t, wt, "sess-mid-tool", ccUser("go"), ccAssistant("m1", "tool_use", 250000, ccToolUse()))
	writeCCTranscript(t, wt, "sess-small", ccUser("go"), ccAssistant("m1", "end_turn", 120000, ccText("Small.")))
	base := workerSession{Task: "rd-1", Name: "rd-1", Mode: herdrWorkersHeadless, Kind: "claude", Cwd: wt, SessionID: "sess-big", LastKind: store.ActivityStop}
	if tail, due := headlessRotationDue(base, 200000); !due || tail.Tokens != 250000 || tail.Progress != "Done so far." {
		t.Fatalf("past budget at a safe point: due %v, %+v", due, tail)
	}
	ended := base
	ended.LastKind = store.ActivitySessionEnd
	if _, due := headlessRotationDue(ended, 200000); !due {
		t.Fatal("a session that ended after its Stop is at rest")
	}
	running := base
	running.PID, running.PIDStart = os.Getpid(), processStartTime(os.Getpid())
	for name, c := range map[string]struct {
		rec    workerSession
		budget int
	}{
		"flag off":           {base, 0},
		"under budget":       {base, 300000},
		"small session":      {func() workerSession { r := base; r.SessionID = "sess-small"; return r }(), 200000},
		"tool call pending":  {func() workerSession { r := base; r.SessionID = "sess-mid-tool"; return r }(), 200000},
		"waiting on a reply": {func() workerSession { r := base; r.LastKind = store.ActivityWaitingOnUser; return r }(), 200000},
		"turn never ended":   {func() workerSession { r := base; r.LastKind = store.ActivityPrompt; return r }(), 200000},
		"still running":      {running, 200000},
		"no transcript":      {func() workerSession { r := base; r.SessionID = "sess-gone"; return r }(), 200000},
		"pane session":       {func() workerSession { r := base; r.Mode = herdrWorkersPane; return r }(), 200000},
	} {
		if _, due := headlessRotationDue(c.rec, c.budget); due {
			t.Errorf("%s: rotated", name)
		}
	}
}

func TestPromptHeadlessWorkerRotatesPastBudget(t *testing.T) {
	dir := fakeWorkersHerdr(t)
	launches := stubHeadless(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	// \u000a, not \n: the fake tasks command echoes this through /bin/sh, and dash's
	// echo turns \n into a raw newline, which is not valid JSON.
	t.Setenv("FAKE_TASK", `[{"id":"fc-1","title":"Long task","status":"in_progress","description":"Do it.\u000a\u000a## Acceptance\u000a- tests pass","notes":"PR: https://github.com/o/r/pull/7"}]`)
	wt := t.TempDir()
	writeCCTranscript(t, wt, "sess-big",
		ccUser("brief"),
		ccAssistant("m1", "tool_use", 180000, ccToolUse()),
		ccUser(ccToolResult()),
		ccAssistant("m2", "end_turn", 260000, ccText("PROGRESS-MARKER: pushed the fix; next: watch CI.")))
	writeWorkerSession(t, workerSession{Task: "fc-1", Name: "fc-1", Mode: herdrWorkersHeadless, Kind: "claude", Cwd: wt, Branch: "tj/long-task", SessionID: "sess-big", LastKind: store.ActivityStop, Args: []string{"--model", "opus"}})

	if err := newHerdr().Prompt("fc-1", "CI failed: go vet"); err != nil {
		t.Fatal(err)
	}
	if len(*launches) != 1 {
		t.Fatalf("launches = %d", len(*launches))
	}
	l := (*launches)[0]
	if slices.Contains(l.Args, "--resume") || !slices.Equal(l.Args[:3], []string{"-p", "--model", "opus"}) {
		t.Fatalf("a rotation resumed the old session: %q", l.Args)
	}
	if l.Cwd != wt || !strings.Contains(l.Env, "QUARTERMASTER_TASK='fc-1'") || !strings.Contains(l.Env, "CLAUDE_CODE_AUTO_COMPACT_WINDOW=200000") {
		t.Fatalf("launch cwd %q env %q", l.Cwd, l.Env)
	}
	for _, want := range []string{"fc-1", "Shift Handoff (Shift #1", "PROGRESS-MARKER: pushed the fix", "tj/long-task", "tests pass", "CI failed: go vet", "context budget: the previous session reached 260000 tokens (budget 200000)"} {
		if !strings.Contains(l.Prompt, want) {
			t.Errorf("fresh brief lacks %q", want)
		}
	}
	rec, _ := loadWorkerSession("fc-1")
	if rec.SessionID != "" || rec.RotatedFrom != "sess-big" || rec.Rotations != 1 || !rec.running() || rec.Cwd != wt || rec.Branch != "tj/long-task" {
		t.Fatalf("record = %+v", rec)
	}
	h, ok, err := loadShiftHandoff("fc-1")
	if err != nil || !ok || h.ShiftNumber != 1 || h.PreviousSession != "sess-big" || h.Workdir != wt || h.Branch != "tj/long-task" || !strings.Contains(h.Progress, "PROGRESS-MARKER") {
		t.Fatalf("handoff = %+v, %v, %v", h, ok, err)
	}
	bd := strings.Join(logLines(t, dir, "tasks"), "\n")
	if !strings.Contains(bd, "note fc-1 HANDOFF: shift #1 (claude)") || !strings.Contains(bd, "reason: context budget") {
		t.Fatalf("no HANDOFF note:\n%s", bd)
	}
	if strings.Contains(bd, "PROGRESS-MARKER") {
		t.Fatal("session text reached the task's notes")
	}

	// The fresh session's first hook records its own session; it is not
	// rotated again until it, too, passes the budget.
	noteWorkerSessionEvent(store.ActivityEvent{Task: "fc-1", SessionID: "sess-fresh", Kind: store.ActivitySessionStart, At: time.Now()})
	_, _ = updateWorkerSession("fc-1", false, func(w *workerSession) { w.PID, w.PIDStart, w.LastKind = 0, "", store.ActivityStop })
	writeCCTranscript(t, wt, "sess-fresh", ccUser("handoff"), ccAssistant("f1", "end_turn", 40000, ccText("Watching CI.")))
	if err := newHerdr().Prompt("fc-1", "CI passed"); err != nil {
		t.Fatal(err)
	}
	if l := (*launches)[1]; l.Prompt != "CI passed" || !slices.Contains(l.Args, "--resume") || l.Args[slices.Index(l.Args, "--resume")+1] != "sess-fresh" {
		t.Fatalf("under budget the fresh session resumes: %q / %q", l.Args, l.Prompt)
	}
}

func TestPromptHeadlessWorkerKeepsSessionWhenWaitingOnAnswer(t *testing.T) {
	fakeWorkersHerdr(t)
	launches := stubHeadless(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("FAKE_TASK", `[{"id":"fc-2","title":"Asked","status":"needs_me"}]`)
	wt := t.TempDir()
	writeCCTranscript(t, wt, "sess-q", ccUser("brief"), ccAssistant("m1", "end_turn", 300000, ccText("QUESTION: which option?")))
	writeWorkerSession(t, workerSession{Task: "fc-2", Name: "fc-2", Mode: herdrWorkersHeadless, Kind: "claude", Cwd: wt, SessionID: "sess-q", LastKind: store.ActivityStop})
	if err := newHerdr().Prompt("fc-2", "option 2"); err != nil {
		t.Fatal(err)
	}
	if l := (*launches)[0]; l.Prompt != "option 2" || l.Args[slices.Index(l.Args, "--resume")+1] != "sess-q" {
		t.Fatalf("a task waiting on an answer rotated: %q / %q", l.Args, l.Prompt)
	}
	if _, ok, _ := loadShiftHandoff("fc-2"); ok {
		t.Fatal("wrote a handoff without rotating")
	}
}

func TestDispatchHeadlessRotatesPastBudget(t *testing.T) {
	fakeWorkersHerdr(t)
	launches := stubHeadless(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo, _ := initRPCTestGitRepo(t, "main")
	cfg := hostsConfig()
	cfg.Repo = repo
	cfg.BaseBranch = "main"
	cfg.WorkerAgent = "claude"
	cfg.Worktrees.Cow = worktreeCowOff
	cfg.Worktrees.Directory = t.TempDir()
	cfg.HerdrWorkers.Workers = herdrWorkersHeadless
	t.Setenv("FAKE_TASK", `[{"id":"rr-1","title":"Again","status":"in_progress","labels":["next"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "rr-1", DispatchOpts{}); err != nil {
		t.Fatal(err)
	}
	first := (*launches)[0]
	if !strings.Contains(first.Env, " CLAUDE_CODE_AUTO_COMPACT_WINDOW=200000") {
		t.Fatalf("headless env = %q", first.Env)
	}
	_, _ = updateWorkerSession("rr-1", false, func(w *workerSession) {
		w.PID, w.PIDStart, w.SessionID, w.LastKind = 0, "", "sess-long", store.ActivityStop
	})
	writeCCTranscript(t, first.Cwd, "sess-long", ccUser("brief"), ccAssistant("m1", "end_turn", 410000, ccText("PROGRESS-MARKER: halfway.")))
	if _, err := dispatch(cfg, newHerdr(), "rr-1", DispatchOpts{}); err != nil {
		t.Fatal(err)
	}
	l := (*launches)[1]
	if slices.Contains(l.Args, "--resume") || l.Cwd != first.Cwd {
		t.Fatalf("redispatch past budget: args %q cwd %q (first %q)", l.Args, l.Cwd, first.Cwd)
	}
	for _, want := range []string{"Shift Handoff (Shift #1", "PROGRESS-MARKER: halfway.", "quartermaster dispatched rr-1 to you again"} {
		if !strings.Contains(l.Prompt, want) {
			t.Errorf("redispatch brief lacks %q", want)
		}
	}
	h, ok, _ := loadShiftHandoff("rr-1")
	if !ok || h.Workdir != first.Cwd || h.Branch == "" || h.HeadSHA == "" {
		t.Fatalf("handoff = %+v", h)
	}
	if rec, _ := loadWorkerSession("rr-1"); rec.RotatedFrom != "sess-long" || rec.SessionID != "" {
		t.Fatalf("record = %+v", rec)
	}
}

func TestRotateHeadlessWorkerKeepsOldSessionWhenLaunchFails(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	prev := startHeadlessProcess
	t.Cleanup(func() { startHeadlessProcess = prev })
	startHeadlessProcess = func(headlessLaunch) (int, error) { return 0, os.ErrPermission }
	rec := workerSession{Task: "rf-1", Name: "rf-1", Mode: herdrWorkersHeadless, Kind: "claude", Cwd: t.TempDir(), SessionID: "sess-old", LastKind: store.ActivityStop}
	writeWorkerSession(t, rec)
	if _, err := rotateHeadlessWorker(rec, "true", "brief"); err == nil {
		t.Fatal("a failed launch reported success")
	}
	if got, _ := loadWorkerSession("rf-1"); got.SessionID != "sess-old" || got.Rotations != 0 || got.running() {
		t.Fatalf("record after a failed rotation = %+v", got)
	}
}
