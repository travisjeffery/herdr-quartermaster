package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	t.Setenv("FAKE_BEAD", `[{"id":"hw-1","title":"Headless work","status":"open","labels":["next"]}]`)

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
	if !strings.Contains(l.Env, "QUARTERMASTER_BEAD='hw-1'") || !strings.Contains(l.Prompt, "hw-1") {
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
	t.Setenv("FAKE_BEAD", `[{"id":"hw-2","title":"Watched work","status":"open","labels":["next"]}]`)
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
	t.Setenv("FAKE_BEAD", `[{"id":"pm-1","title":"Pane work","status":"open","labels":["next"]}]`)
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
		msg, err := focusBead(cfg, newHerdr(), "fw-run", "", "")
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
		msg, err := focusBead(cfg, newHerdr(), "fw-stop", "", "")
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
		if _, err := focusBead(cfg, newHerdr(), "fw-tab", "", ""); err != nil {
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
	t0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	panes := []workerPane{
		{Agent: Agent{Name: "new", Status: "idle"}, LastUsed: t0.Add(3 * time.Hour)},
		{Agent: Agent{Name: "busy", Status: "working"}, LastUsed: t0},
		{Agent: Agent{Name: "old", Status: "done"}, LastUsed: t0.Add(time.Hour)},
		{Agent: Agent{Name: "watched", Status: "idle", Focused: true}, LastUsed: t0},
		{Agent: Agent{Name: "mid", Status: "idle"}, LastUsed: t0.Add(2 * time.Hour)},
	}
	var names []string
	for _, p := range pickEvictions(panes, 2) {
		names = append(names, p.Agent.Name)
	}
	if !slices.Equal(names, []string{"old", "mid"}) {
		t.Fatalf("evict = %v", names)
	}
	if got := pickEvictions(panes, 10); len(got) != 3 {
		t.Fatalf("only idle unfocused panes can go, got %d", len(got))
	}
	if pickEvictions(panes, 0) != nil {
		t.Fatal("evicted with no need")
	}
}

func TestWorkerPanesPass(t *testing.T) {
	dir := fakeWorkersHerdr(t)
	wt := t.TempDir()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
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
	writeWorkerSession(t, workerSession{Task: "wp-idle", Name: "wp-idle", Mode: herdrWorkersPane, Kind: "claude", Cwd: wt, SessionID: "s1", LastKind: store.ActivityStop, LastEventAt: old})
	// Same, but the task needs the operator: stays open.
	writeWorkerSession(t, workerSession{Task: "wp-needs", Name: "wp-needs", Mode: herdrWorkersPane, Kind: "claude", Cwd: wt, SessionID: "s2", LastKind: store.ActivityStop, LastEventAt: old})
	// Stopped a minute ago: stays open.
	writeWorkerSession(t, workerSession{Task: "wp-fresh", Name: "wp-fresh", Mode: herdrWorkersPane, Kind: "claude", Cwd: wt, SessionID: "s3", LastKind: store.ActivityStop, LastEventAt: now.Add(-time.Minute)})
	// Its pane is gone: back to a stopped session.
	writeWorkerSession(t, workerSession{Task: "wp-gone", Name: "wp-gone", Mode: herdrWorkersPane, Kind: "claude", Cwd: wt, SessionID: "s4"})
	// A stopped headless session whose task needs the operator: opened once.
	writeWorkerSession(t, workerSession{Task: "wp-ask", Name: "wp-ask", Mode: herdrWorkersHeadless, Kind: "claude", Cwd: wt, SessionID: "s5", LastKind: store.ActivityStop, LastStop: old})
	status["wp-idle"], status["wp-needs"], status["wp-fresh"], status["wp-gone"], status["wp-ask"] = StatusInProgress, StatusNeedsMe, StatusInProgress, StatusInProgress, StatusNeedsMe

	agents := []Agent{
		{Name: "wp-idle", Status: "idle", PaneID: "w5:p1"},
		{Name: "wp-needs", Status: "idle", PaneID: "w5:p2"},
		{Name: "wp-fresh", Status: "done", PaneID: "w5:p3"},
	}
	t.Setenv("FAKE_LOCAL_AGENTS", `[{"name":"wp-idle","agent_status":"idle","pane_id":"w5:p1"},{"name":"wp-needs","agent_status":"idle","pane_id":"w5:p2"},{"name":"wp-fresh","agent_status":"done","pane_id":"w5:p3"}]`)
	workerPanesPass(env, agents, true, now)

	lines := logLines(t, dir, "herdr")
	if !hasLine(lines, "pane close w5:p1") {
		t.Fatalf("idle pane not closed:\n%s\nlogs %v", strings.Join(lines, "\n"), logs)
	}
	if hasLine(lines, "pane close w5:p2") || hasLine(lines, "pane close w5:p3") {
		t.Fatalf("closed a needs_me or fresh pane:\n%s", strings.Join(lines, "\n"))
	}
	if rec, _ := loadWorkerSession("wp-idle"); rec.Mode != herdrWorkersHeadless || rec.SessionID != "s1" {
		t.Fatalf("closed record = %+v", rec)
	}
	if rec, _ := loadWorkerSession("wp-gone"); rec.Mode != herdrWorkersHeadless {
		t.Fatalf("gone record = %+v", rec)
	}
	if !hasLine(lines, "agent start wp-ask --kind claude --pane w5:p1 --timeout 30000 -- --resume s5") {
		t.Fatalf("needs_me session not reopened:\n%s", strings.Join(lines, "\n"))
	}
	if rec, _ := loadWorkerSession("wp-ask"); rec.Mode != herdrWorkersPane || rec.AutoOpenedAt.IsZero() {
		t.Fatalf("reopened record = %+v", rec)
	}

	// Once shown, a session closed by hand isn't reopened until it stops
	// again.
	_ = os.Remove(filepath.Join(dir, "herdr.log"))
	_, _ = updateWorkerSession("wp-ask", false, func(w *workerSession) { w.Mode = herdrWorkersHeadless })
	workerPanesPass(env, nil, true, now.Add(time.Minute))
	if hasLine(logLines(t, dir, "herdr"), "agent start wp-ask") {
		t.Fatal("reopened a session it already showed")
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
	writeWorkerSession(t, workerSession{Task: "cap-a", Name: "cap-a", Mode: herdrWorkersPane, Kind: "claude", LastEventAt: time.Now().Add(-2 * time.Hour)})
	writeWorkerSession(t, workerSession{Task: "cap-b", Name: "cap-b", Mode: herdrWorkersPane, Kind: "claude", LastEventAt: time.Now().Add(time.Hour)})
	t.Setenv("FAKE_LOCAL_AGENTS", `[{"name":"cap-a","agent_status":"idle","pane_id":"w5:p1"},{"name":"cap-b","agent_status":"idle","pane_id":"w5:p2"}]`)
	agents, err := newHerdr().Agents()
	if err != nil {
		t.Fatal(err)
	}
	workerPanesPass(workerPaneEnv{cfg: cfg, h: newHerdr(), status: func(string) string { return StatusInProgress }, logf: func(string, ...any) {}}, agents, true, time.Now())
	lines := logLines(t, dir, "herdr")
	if !hasLine(lines, "pane close w5:p1") || hasLine(lines, "pane close w5:p2") {
		t.Fatalf("cap closed the wrong pane:\n%s", strings.Join(lines, "\n"))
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
	if l.Prompt != "carry on" || !slices.Equal(l.Args[:5], []string{"-p", "--model", "opus", "--resume", "sess-7"}) || !strings.Contains(l.Env, "QUARTERMASTER_BEAD='ph-stop'") {
		t.Fatalf("launch = %+v", l)
	}
	if rec, _ := loadWorkerSession("ph-stop"); !rec.running() || rec.SessionID != "sess-7" {
		t.Fatalf("record = %+v", rec)
	}
}

func TestResolveRefusesRunningHeadlessWorker(t *testing.T) {
	fakeWorkersHerdr(t)
	cfg := hostsConfig()
	t.Setenv("FAKE_BEAD", `[{"id":"rs-1","title":"Done","status":"closed","labels":[]}]`)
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
