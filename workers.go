package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Headless workers and on-demand panes ([herdr] in config.toml).
//
// With [herdr] workers = "headless" (the default), a local Claude worker runs
// as a detached `claude -p` session in a plain git worktree: no herdr
// workspace and no pane. Its activity hooks report what it does
// (activity_hooks.go) and record its session ID in a per-task session record,
// <state>/workers/<agent name>.json. A pane opens only when someone wants
// one: `quartermaster focus <task>` or the Web Desk's Open button resumes the
// session with `claude --resume <id>` in a tab of one shared workspace, and the
// ticker opens one when a stopped session's task needs the operator. The
// ticker closes worker panes that sat idle after a Stop and keeps at most
// [herdr] max_panes open, closing the least recently used idle one first.

const headlessBackend = "headless"

// workerSession is a worker's session record.
type workerSession struct {
	Task    string `json:"task"`
	Name    string `json:"name"`
	Harness string `json:"harness"`
	Kind    string `json:"kind"`
	Role    string `json:"role,omitempty"`
	Cwd     string `json:"cwd"`
	Branch  string `json:"branch,omitempty"`
	// Mode is "headless" (PID, when alive, is the claude -p process) or
	// "pane" (Pane hosts the session interactively).
	Mode      string   `json:"mode"`
	PID       int      `json:"pid,omitempty"`
	PIDStart  string   `json:"pid_start,omitempty"`
	Args      []string `json:"args,omitempty"`
	SessionID string   `json:"session_id,omitempty"`
	Pane      string   `json:"pane,omitempty"`
	Workspace string   `json:"workspace,omitempty"`
	// WatchRequested asks the ticker to open a pane once the headless
	// session stops.
	WatchRequested bool      `json:"watch_requested,omitempty"`
	Started        time.Time `json:"started"`
	Updated        time.Time `json:"updated"`
	LastKind       string    `json:"last_kind,omitempty"`
	LastEventAt    time.Time `json:"last_event_at,omitzero"`
	LastStop       time.Time `json:"last_stop,omitzero"`
	// ShownAt is when a pane for this session last opened or closed, by
	// anyone. The ticker reopens a needs_me session on its own only after a
	// Stop newer than that, so a pane someone closed stays closed.
	ShownAt time.Time `json:"shown_at,omitzero"`
	// PaneOpenedAt is when quartermaster last opened a pane for it; a pane
	// that herdr doesn't list yet within paneRegisterGrace is still starting.
	PaneOpenedAt time.Time `json:"pane_opened_at,omitzero"`
	// Rotations counts fresh sessions started in place of resuming one past
	// the context budget; RotatedFrom is the session the last one replaced.
	Rotations   int    `json:"rotations,omitempty"`
	RotatedFrom string `json:"rotated_from,omitempty"`
}

const (
	// paneRegisterGrace is how long a newly opened pane may be missing from
	// herdr's agent list (startup prompts) before it counts as closed.
	paneRegisterGrace = 30 * time.Second
	// paneEvictFloor is how long a stopped pane must sit unused before the
	// cap may close it, so a pane someone just opened or is reading stays.
	paneEvictFloor = 2 * time.Minute
)

// running reports whether the headless claude -p process is alive.
func (w workerSession) running() bool {
	return w.Mode == herdrWorkersHeadless && w.PID > 0 && sameProcess(w.PID, w.PIDStart)
}

// lastUsed is when the session last did something: its last hook event, else
// when the record last changed. It orders least-recently-used eviction and
// times idle closing; Updated alone would move on bookkeeping writes.
func (w workerSession) lastUsed() time.Time {
	if w.LastEventAt.IsZero() && w.PaneOpenedAt.IsZero() {
		return w.Updated
	}
	if w.PaneOpenedAt.After(w.LastEventAt) {
		return w.PaneOpenedAt
	}
	return w.LastEventAt
}

// stopped reports whether the session's last hook event ended a turn.
func (w workerSession) stopped() bool {
	return w.LastKind == store.ActivityStop || w.LastKind == store.ActivitySessionEnd
}

var workerNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,127}$`)

func workersDir() string { return filepath.Join(stateDir(), "workers") }

func workerFile(name, ext string) string { return filepath.Join(workersDir(), name+ext) }

func workerLogPath(name string) string { return workerFile(name, ".log") }

// loadWorkerSession reads name's session record.
func loadWorkerSession(name string) (workerSession, bool) {
	if !workerNameRE.MatchString(name) {
		return workerSession{}, false
	}
	b, err := os.ReadFile(workerFile(name, ".json"))
	if err != nil {
		return workerSession{}, false
	}
	var w workerSession
	if json.Unmarshal(b, &w) != nil || w.Name == "" {
		return workerSession{}, false
	}
	return w, true
}

// listWorkerSessions reads every session record.
func listWorkerSessions() []workerSession {
	entries, _ := os.ReadDir(workersDir())
	var out []workerSession
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() {
			continue
		}
		if w, ok := loadWorkerSession(name); ok {
			out = append(out, w)
		}
	}
	return out
}

// updateWorkerSession changes name's record under its lock. create allows a
// missing record (fn fills it in); otherwise a missing record is left alone.
func updateWorkerSession(name string, create bool, fn func(*workerSession)) (workerSession, error) {
	if !workerNameRE.MatchString(name) {
		return workerSession{}, fmt.Errorf("invalid worker name %q", name)
	}
	if err := os.MkdirAll(workersDir(), 0o700); err != nil {
		return workerSession{}, err
	}
	lock, err := os.OpenFile(workerFile(name, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return workerSession{}, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return workerSession{}, err
	}
	w, ok := loadWorkerSession(name)
	if !ok {
		if !create {
			return workerSession{}, os.ErrNotExist
		}
		w = workerSession{Name: name, Started: time.Now().UTC()}
	}
	fn(&w)
	w.Name = name
	w.Updated = time.Now().UTC()
	return w, rpcSave(workerFile(name, ".json"), w)
}

// removeWorkerSession deletes name's record, brief and lock; the log stays
// with the state dir's other logs until the worktree's next owner.
func removeWorkerSession(name string) {
	if !workerNameRE.MatchString(name) {
		return
	}
	for _, ext := range []string{".json", ".brief", ".lock"} {
		_ = os.Remove(workerFile(name, ext))
	}
}

// headlessWorkerAgents lists running headless workers the way herdr lists
// pane agents, so every "is a worker on this task" check sees them. They have
// no pane: PaneID stays empty, which pane operations already skip.
func headlessWorkerAgents() []Agent {
	var out []Agent
	for _, w := range listWorkerSessions() {
		if !w.running() {
			continue
		}
		out = append(out, Agent{
			Name:    w.Name,
			Kind:    w.Kind,
			Backend: headlessBackend,
			Status:  "working",
			Cwd:     w.Cwd,
			Host:    localHost,
			Session: AgentSession{Agent: w.Kind, Kind: "id", Value: w.SessionID},
		})
	}
	return out
}

// workerEnvLine is the shell line that sets a worker's environment before
// its agent starts, in a pane or headless.
func workerEnvLine(cfg Config, host, kind, id, role string) string {
	env := cfg.agentEnvOn(host, kind) + " " + taskEnvShell(id)
	if role != "" && role != roleImplementer {
		env += " QUARTERMASTER_ROLE=" + shellQuote(role)
	}
	if host == localHost {
		// The task's own socket to the executor and the shims, if one is
		// running (S1: advisory routing).
		if ex := execEnv(id); ex != "" && !strings.Contains(env, ex) {
			env += ex
		}
	}
	return env
}

// claudeAutoCompactEnv is Claude Code's auto-compact window: it summarizes
// the conversation, between model calls, as context approaches it.
const claudeAutoCompactEnv = "CLAUDE_CODE_AUTO_COMPACT_WINDOW"

// claudeCompactWindowEnv sets a headless Claude Code worker's auto-compact
// window to the [workers] context budget, so a long run compacts at the
// budget rather than near the model's window. It goes on the env line of a
// headless launch only: a pane worker is someone's interactive session. An
// [agents.claude] env that sets the window itself wins, and so does
// fresh_context = false.
func claudeCompactWindowEnv(cfg Config) string {
	budget := cfg.Workers.contextBudget()
	if budget <= 0 {
		return ""
	}
	for _, e := range cfg.Agents["claude"].Env {
		if k, _, _ := strings.Cut(e, "="); k == claudeAutoCompactEnv {
			return ""
		}
	}
	return fmt.Sprintf(" %s=%d", claudeAutoCompactEnv, budget)
}

// headlessLaunch is one claude -p process to start.
type headlessLaunch struct {
	Name   string
	Cwd    string
	Env    string // shell line run before exec
	Args   []string
	Prompt string
	Log    string
}

// startHeadlessProcess starts a detached headless session and returns its
// PID. Tests replace it.
var startHeadlessProcess = func(l headlessLaunch) (int, error) {
	brief := workerFile(l.Name, ".brief")
	if err := os.WriteFile(brief, []byte(l.Prompt), 0o600); err != nil {
		return 0, err
	}
	in, err := os.Open(brief)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	logf, err := os.OpenFile(l.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	defer logf.Close()
	fmt.Fprintf(logf, "\n# %s claude %s\n", time.Now().UTC().Format(time.RFC3339), strings.Join(l.Args, " "))
	script := l.Env + ` && exec claude "$@"`
	cmd := exec.Command("sh", append([]string{"-c", script, "claude"}, l.Args...)...)
	cmd.Dir = l.Cwd
	cmd.Env = headlessEnv(os.Environ())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	// A long-lived caller (the ticker) reaps it; a short one exits and init
	// adopts it.
	go func() { _ = cmd.Wait() }()
	return pid, nil
}

// workerModeEnv marks a headless worker's environment, so its hooks never
// claim a pane.
const workerModeEnv = "QUARTERMASTER_WORKER_MODE"

// headlessEnv is the environment a headless worker starts with: the
// dispatcher's, minus what describes the dispatcher's own terminal and
// session. HERDR_* would point the worker's hooks and herdr commands at the
// dispatcher's pane; QUARTERMASTER_* other than the state and config dirs
// belongs to the dispatcher (the env line sets the worker's own), and so do
// the old spellings of the actor and the tasks directory, which that prefix
// doesn't reach; the Claude Code variables mark the dispatcher's session,
// not the worker's.
func headlessEnv(environ []string) []string {
	keep := map[string]bool{"QUARTERMASTER_STATE_DIR": true, "QUARTERMASTER_CONFIG_DIR": true}
	drop := map[string]bool{"CLAUDECODE": true, "CLAUDE_CODE_ENTRYPOINT": true, "CLAUDE_CODE_SSE_PORT": true}
	out := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(k, "HERDR_"), drop[k], isConfigEnvName(k):
			continue
		case strings.HasPrefix(k, "QUARTERMASTER_") && !keep[k]:
			continue
		}
		out = append(out, kv)
	}
	return append(out, workerModeEnv+"=headless")
}

// stopWorkerProcess ends a headless worker's process group: SIGTERM, then
// SIGKILL if it outlives workerStopWait. It signals only while pid is still
// the recorded process, and returns an error if it is still running.
func stopWorkerProcess(pid int, start string) error {
	if !sameProcess(pid, start) {
		return nil
	}
	for _, step := range []struct {
		sig  syscall.Signal
		wait time.Duration
	}{{syscall.SIGTERM, workerStopWait}, {syscall.SIGKILL, workerKillWait}} {
		if !sameProcess(pid, start) {
			return nil
		}
		_ = syscall.Kill(-pid, step.sig)
		for deadline := time.Now().Add(step.wait); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if !sameProcess(pid, start) {
				return nil
			}
		}
	}
	if sameProcess(pid, start) {
		return fmt.Errorf("headless worker pid %d is still running after SIGKILL", pid)
	}
	return nil
}

var (
	workerStopWait = 5 * time.Second
	workerKillWait = 2 * time.Second
)

// headlessArgs are the claude -p arguments for a worker: its configured
// args, any resume, and stream-json output for the log.
func headlessArgs(args []string, resume string) []string {
	out := []string{"-p"}
	out = append(out, args...)
	if resume != "" {
		out = append(out, "--resume", resume)
	}
	return append(out, "--output-format", "stream-json", "--verbose")
}

// launchHeadlessWorker starts (or, with a session ID, resumes) rec's session
// headless with prompt and records the process.
func launchHeadlessWorker(rec workerSession, env, prompt, resume string) (workerSession, error) {
	// The record exists before the process does, so its first hooks
	// (SessionStart) land on it. Only what dispatch decides is written here;
	// what hooks recorded stays.
	if _, err := updateWorkerSession(rec.Name, true, func(w *workerSession) {
		w.Task, w.Harness, w.Kind, w.Role, w.Cwd, w.Branch, w.Args = rec.Task, rec.Harness, rec.Kind, rec.Role, rec.Cwd, rec.Branch, rec.Args
		w.Mode, w.PID, w.PIDStart, w.Pane, w.Workspace = herdrWorkersHeadless, 0, "", "", ""
		if resume != "" {
			w.SessionID = resume
		}
	}); err != nil {
		return rec, err
	}
	pid, err := startHeadlessProcess(headlessLaunch{
		Name:   rec.Name,
		Cwd:    rec.Cwd,
		Env:    env,
		Args:   headlessArgs(rec.Args, resume),
		Prompt: prompt,
		Log:    workerLogPath(rec.Name),
	})
	if err != nil {
		return rec, fmt.Errorf("start claude -p in %s: %w", rec.Cwd, err)
	}
	return updateWorkerSession(rec.Name, false, func(w *workerSession) {
		w.PID, w.PIDStart = pid, processStartTime(pid)
	})
}

// ensureLocalWorktree opens or creates branch's linked worktree in repo
// without a herdr workspace, at the path herdr would use. It returns the
// checkout path.
func ensureLocalWorktree(cfg Config, repo, branch string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cowGitQueryTimeout)
	entries, listErr := listGitWorktrees(ctx, repo)
	cancel()
	if listErr != nil {
		return "", fmt.Errorf("list git worktrees in %s: %w", repo, listErr)
	}
	if existing := openableWorktreesForBranch(entries, repo, branch); len(existing) > 0 {
		return existing[0], nil
	}
	target, err := resolveWorktreeTargetPath(cfg, repo, branch)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", fmt.Errorf("create worktree parent directory: %w", err)
	}
	if real, err := filepath.EvalSymlinks(filepath.Dir(target)); err == nil {
		target = filepath.Join(real, filepath.Base(target))
	}
	mode := cfg.Worktrees.cowMode()
	if mode != worktreeCowOff {
		if _, lerr := lookPathCoworktree(); lerr == nil {
			f := addLocalCoworktree(repo, target, branch, cfg.BaseBranch, entries)
			if f == nil {
				applyWorktreeIncludesBestEffort(cfg, repo, target)
				return target, nil
			}
			if mode == worktreeCowAlways || f.cleanup != nil {
				return "", fmt.Errorf("git coworktree add for %s (%s): %w", branch, target, f)
			}
			cowWarnf("git coworktree add failed for %s (%s): %v; falling back to git worktree add", branch, target, f)
		} else if mode == worktreeCowAlways {
			return "", fmt.Errorf("worktrees.cow = %q: git-coworktree not found on PATH: %w", worktreeCowAlways, lerr)
		}
	}
	qctx, qcancel := context.WithTimeout(context.Background(), cowGitQueryTimeout)
	exists := gitLocalBranchExists(qctx, repo, branch)
	qcancel()
	args := []string{"-C", repo, "worktree", "add"}
	if exists {
		args = append(args, target, branch)
	} else {
		args = append(args, "-b", branch, target, cfg.BaseBranch)
	}
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("git worktree add %s: %v: %s", branch, err, strings.TrimSpace(string(out)))
	}
	applyWorktreeIncludesBestEffort(cfg, repo, target)
	return target, nil
}

// ---------------------------------------------------------------------------
// Panes on demand.

// workerPane is an open worker pane with its session record and task status.
type workerPane struct {
	Agent  Agent
	Rec    workerSession
	Status string
}

// evictable reports whether the cap may close the pane: nobody is looking
// at it, its agent is at rest after a Stop that is older than paneEvictFloor,
// and its task isn't waiting on the operator.
func (p workerPane) evictable(now time.Time) bool {
	return !p.Agent.Focused && (p.Agent.Status == "idle" || p.Agent.Status == "done") &&
		p.Rec.stopped() && now.Sub(p.Rec.lastUsed()) >= paneEvictFloor && p.Status != StatusNeedsMe
}

// managedWorkerPanes are the open panes quartermaster opened: a live agent
// whose session record is in pane mode on that same pane. Anything else in
// herdr, including a pane someone opened by hand in the workers workspace,
// is never counted or closed.
func managedWorkerPanes(agents []Agent, status func(string) string) []workerPane {
	var out []workerPane
	for _, a := range agents {
		if a.PaneID == "" || a.Backend != "" || (a.Host != "" && a.Host != localHost) {
			continue
		}
		rec, ok := loadWorkerSession(a.Name)
		if !ok || rec.Mode != herdrWorkersPane || rec.Pane != a.PaneID {
			continue
		}
		out = append(out, workerPane{Agent: a, Rec: rec, Status: status(rec.Task)})
	}
	return out
}

// pickEvictions chooses up to n evictable panes, least recently used first.
func pickEvictions(panes []workerPane, n int, now time.Time) []workerPane {
	if n <= 0 {
		return nil
	}
	var idle []workerPane
	for _, p := range panes {
		if p.evictable(now) {
			idle = append(idle, p)
		}
	}
	slices.SortStableFunc(idle, func(a, b workerPane) int { return a.Rec.lastUsed().Compare(b.Rec.lastUsed()) })
	return idle[:min(n, len(idle))]
}

// paneClosedRecord marks a record's pane gone. Closing it counts as seeing
// the session, so the ticker doesn't reopen it until it stops again.
func paneClosedRecord(w *workerSession) {
	w.Mode, w.Pane, w.Workspace, w.PID, w.PIDStart = herdrWorkersHeadless, "", "", 0, ""
	w.ShownAt = time.Now().UTC()
}

// closeWorkerPane closes a worker pane and marks its record stopped; the
// session stays resumable.
func closeWorkerPane(h Herdr, a Agent) error {
	if err := h.PaneClose(a.PaneID); err != nil {
		return err
	}
	_, _ = updateWorkerSession(a.Name, false, paneClosedRecord)
	return nil
}

// makeRoomForPane closes least recently used evictable panes until one more
// fits under max_panes. It reports whether there is room.
func makeRoomForPane(cfg Config, h Herdr, agents []Agent, status func(string) string, evict bool, now time.Time) (bool, []string) {
	limit := cfg.HerdrWorkers.maxPanes()
	if limit <= 0 {
		return true, nil
	}
	panes := managedWorkerPanes(agents, status)
	over := len(panes) - limit + 1
	if over <= 0 {
		return true, nil
	}
	if !evict {
		return false, nil
	}
	var closed []string
	for _, p := range pickEvictions(panes, over, now) {
		if closeWorkerPane(h, p.Agent) == nil {
			closed = append(closed, p.Agent.Name)
		}
	}
	return len(closed) >= over, closed
}

// taskStatus is a task's status, "" when it can't be read.
func taskStatus(id string) string {
	b, err := (Tasks{}).Show(id)
	if err != nil {
		return ""
	}
	return b.Status
}

// newWorkerTab opens a tab for a worker in the workers workspace, creating
// the workspace when it is missing, and returns the tab's pane.
func newWorkerTab(cfg Config, h Herdr, cwd, title string, focus bool) (pane, workspace string, err error) {
	label := cfg.HerdrWorkers.workspace()
	if wss, werr := h.Workspaces(); werr == nil {
		for _, ws := range wss {
			if ws.Label == label {
				pane, err := h.TabCreate(ws.ID, cwd, title, focus)
				return pane, ws.ID, err
			}
		}
	}
	opened, err := h.WorkspaceCreate(cwd, label, focus)
	if err != nil {
		return "", "", err
	}
	if i := strings.LastIndex(opened.PaneID, ":"); i > 0 {
		_ = h.TabRename(opened.PaneID[:i]+":t1", title)
	}
	return opened.PaneID, opened.WorkspaceID, nil
}

// errPaneCap is returned when the ticker would have to close a pane nobody
// asked it to close.
var errPaneCap = errors.New("worker pane cap reached")

// openWorkerPane resumes rec's session in a new worker tab. evict lets it
// close idle panes to stay under max_panes; without it, a full cap returns
// errPaneCap. A user-requested open passes evict and still opens when no pane
// is idle, with a warning in the message. status reads a task's status.
func openWorkerPane(cfg Config, h Herdr, rec workerSession, status func(string) string, focus, evict, force bool) (string, error) {
	if rec.SessionID == "" {
		return "", fmt.Errorf("%s has no recorded session to resume", rec.Task)
	}
	if _, err := os.Stat(rec.Cwd); err != nil {
		return "", fmt.Errorf("%s's worktree %s is gone: %w", rec.Task, rec.Cwd, err)
	}
	now := time.Now().UTC()
	agents, _ := h.Agents()
	room, closed := makeRoomForPane(cfg, h, agents, status, evict, now)
	warn := ""
	if !room {
		if !force {
			return "", errPaneCap
		}
		warn = fmt.Sprintf("; %d worker panes are open and none can close, so this one goes over max_panes", cfg.HerdrWorkers.maxPanes())
	}
	// Pane mode before the pane exists: a tick that runs while the tab opens
	// sees a pane starting up (paneRegisterGrace), not a session to reopen.
	if _, err := updateWorkerSession(rec.Name, true, func(w *workerSession) {
		w.Mode, w.Pane, w.Workspace, w.PID, w.PIDStart, w.WatchRequested = herdrWorkersPane, "", "", 0, "", false
		w.PaneOpenedAt, w.ShownAt = now, now
	}); err != nil {
		return "", err
	}
	title := rec.Task
	if b, err := (Tasks{}).Show(rec.Task); err == nil && b.Title != "" {
		title = shortTitle(b.Title, 34)
	}
	pane, ws, err := newWorkerTab(cfg, h, rec.Cwd, title, focus)
	if err != nil {
		return "", fmt.Errorf("open a worker tab for %s: %w", rec.Task, err)
	}
	_, _ = updateWorkerSession(rec.Name, false, func(w *workerSession) { w.Pane, w.Workspace = pane, ws })
	env := "cd " + shellQuote(rec.Cwd) + " && " + workerEnvLine(cfg, localHost, rec.Kind, rec.Task, rec.Role)
	_ = h.Run(pane, env)
	kind := rec.Kind
	if kind == "" {
		kind = "claude"
	}
	args := append(slices.Clone(rec.Args), "--resume", rec.SessionID)
	if err := h.AgentStart(rec.Name, kind, pane, args...); err != nil && !strings.Contains(err.Error(), "agent_not_ready") {
		return "", fmt.Errorf("resume %s in %s: %w", rec.Task, pane, err)
	}
	if focus {
		_ = h.Focus(rec.Name)
	}
	msg := fmt.Sprintf("resumed %s's session %s in %s", rec.Task, rec.SessionID, pane)
	if len(closed) > 0 {
		msg += "; closed idle " + strings.Join(closed, ", ")
	}
	return msg + warn, nil
}

// focusWorkerSession is focus's path for a task with a session record. It
// reports handled=false when the existing focus/dispatch path should run.
func focusWorkerSession(cfg Config, h Herdr, id string) (string, bool, error) {
	name := agentName(id)
	rec, ok := loadWorkerSession(name)
	if !ok {
		return "", false, nil
	}
	if rec.running() {
		_, err := updateWorkerSession(name, false, func(w *workerSession) { w.WatchRequested = true })
		return fmt.Sprintf("%s is running headless (pid %d); a pane opens when it stops. Log: %s", id, rec.PID, workerLogPath(name)), true, err
	}
	if agents, err := h.Agents(); err == nil {
		for _, a := range agents {
			if a.Name == name && a.PaneID != "" {
				return "", false, nil
			}
		}
	}
	if rec.SessionID == "" {
		return "", false, nil
	}
	msg, err := openWorkerPane(cfg, h, rec, taskStatus, true, true, true)
	return msg, true, err
}

// openWorkerFromDesk is the Desk's Open button: focus a live pane, resume a
// stopped session, or watch a running headless one. Unlike focus it never
// dispatches a new worker.
func openWorkerFromDesk(cfg Config, h Herdr, id string) (string, error) {
	if msg, handled, err := focusWorkerSession(cfg, h, id); handled {
		return msg, err
	}
	name := agentName(id)
	agents, _ := h.Agents()
	for _, a := range agents {
		if a.Name == name && a.PaneID != "" && (a.Host == "" || a.Host == localHost) {
			return "focused " + id + "'s pane", h.Focus(name)
		}
	}
	return "", fmt.Errorf("%s has no session to open on this host", id)
}

// promptHeadlessWorker delivers text to a worker without a pane: a stopped
// headless session resumes headless with text as its prompt, and a running
// one refuses, since claude -p takes no input mid-turn. handled is false when
// target isn't a headless worker.
func promptHeadlessWorker(target, text string) (bool, error) {
	rec, ok := loadWorkerSession(target)
	if !ok || rec.Mode != herdrWorkersHeadless {
		return false, nil
	}
	if rec.running() {
		return true, fmt.Errorf("%s is running headless (pid %d) and takes no input until it stops", rec.Task, rec.PID)
	}
	if rec.SessionID == "" {
		return false, nil
	}
	// The env line needs the store and agent settings; a config that fails a
	// later check (no repo, say) still has them.
	cfg, _ := loadConfig()
	env := workerEnvLine(cfg, localHost, rec.Kind, rec.Task, rec.Role) + claudeCompactWindowEnv(cfg)
	brief, fresh := freshHeadlessBrief(cfg, rec, text, func() (Task, EffectiveRole, error) {
		b, err := (Tasks{}).Show(rec.Task)
		if err != nil {
			return Task{}, EffectiveRole{}, err
		}
		role, err := cfg.resolveRoleForTask(b, rec.Role)
		return b, role, err
	})
	if fresh {
		_, err := rotateHeadlessWorker(rec, env, brief)
		return true, err
	}
	_, err := launchHeadlessWorker(rec, env, text, rec.SessionID)
	return true, err
}

// ---------------------------------------------------------------------------
// Fresh context ([workers] fresh_context).
//
// A headless worker is one claude -p run per prompt, and every resume
// re-reads the whole session. While it runs, Claude Code compacts at the
// context budget (claudeCompactWindowEnv). Between runs, continuing a session
// that stopped past the budget starts a fresh session instead, briefed with
// the task, a shift handoff (shift.go) and the old session's last report as
// its progress note, in the same worktree and branch.

// claudeSessionTail is what a stopped Claude Code session's transcript says
// about where it left off.
type claudeSessionTail struct {
	// Tokens is the context the next call would re-read: the last
	// main-thread call's input (fresh, cached and cache-written) and output.
	Tokens int
	// Settled is true when the last main-thread message is an assistant
	// message that ended its turn: no tool call pending and no prompt after it.
	Settled bool
	// Progress is the text of that last assistant message, the session's own
	// report of where it stands, clipped to workerProgressMax.
	Progress string
}

const (
	// claudeTranscriptMaxLine skips a transcript line larger than this
	// whole (a huge tool result) instead of ending the scan.
	claudeTranscriptMaxLine = 32 << 20
	// workerProgressMax bounds the progress note carried into a fresh session.
	workerProgressMax = 6000
)

var claudeSessionIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,127}$`)

// claudeTranscriptPath finds session's transcript: under the project
// directory Claude Code names for cwd, else the one project directory that
// holds the session (Claude Code shortens long directory names). "" when
// none is found.
func claudeTranscriptPath(cwd, session string) string {
	if !claudeSessionIDRE.MatchString(session) {
		return ""
	}
	projects := filepath.Join(claudeHome(), "projects")
	if cwd != "" {
		p := filepath.Join(projects, claudeProjectSlug(cwd), session+".jsonl")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	paths, _ := filepath.Glob(filepath.Join(projects, "*", session+".jsonl"))
	if len(paths) == 1 {
		return paths[0]
	}
	return ""
}

// readClaudeSessionTail reads a Claude Code transcript's main thread.
// Claude Code writes a line per content block, each carrying its message's
// id, stop reason and usage. Subagent (sidechain) lines, meta lines and
// synthetic messages are not the session's own calls.
func readClaudeSessionTail(r io.Reader) claudeSessionTail {
	var (
		tail    claudeSessionTail
		lastID  string
		stop    string
		text    []string
		pending bool // a prompt or tool result came after the last assistant message
		seen    bool
	)
	forEachLine(r, claudeTranscriptMaxLine, func(line []byte) bool {
		if !bytes.Contains(line, []byte(`"type":"assistant"`)) && !bytes.Contains(line, []byte(`"type":"user"`)) {
			return true
		}
		var e struct {
			Type        string `json:"type"`
			IsSidechain bool   `json:"isSidechain"`
			IsMeta      bool   `json:"isMeta"`
			Message     struct {
				ID         string          `json:"id"`
				Model      string          `json:"model"`
				StopReason string          `json:"stop_reason"`
				Content    json.RawMessage `json:"content"`
				Usage      *struct {
					Input      int `json:"input_tokens"`
					CacheWrite int `json:"cache_creation_input_tokens"`
					CacheRead  int `json:"cache_read_input_tokens"`
					Output     int `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.IsSidechain || e.IsMeta {
			return true
		}
		switch e.Type {
		case "user":
			pending = true
		case "assistant":
			if e.Message.Model == "<synthetic>" {
				return true
			}
			if e.Message.ID != lastID || !seen {
				lastID, text, stop = e.Message.ID, nil, ""
			}
			seen, pending = true, false
			if e.Message.StopReason != "" {
				stop = e.Message.StopReason
			}
			if u := e.Message.Usage; u != nil {
				if n := u.Input + u.CacheWrite + u.CacheRead + u.Output; n > 0 {
					tail.Tokens = n
				}
			}
			var blocks []struct{ Type, Text string }
			if json.Unmarshal(e.Message.Content, &blocks) == nil {
				for _, b := range blocks {
					if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
						text = append(text, b.Text)
					}
				}
			}
		}
		return true
	})
	tail.Settled = seen && !pending && stop != "" && stop != "tool_use"
	tail.Progress = clipMiddle(strings.TrimSpace(strings.Join(text, "\n\n")), workerProgressMax)
	return tail
}

// clipMiddle keeps s's first and last halves of limit bytes, on rune
// boundaries, around a marker: a report's summary leads and its next steps
// close it.
func clipMiddle(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	head, tail := limit/2, len(s)-limit/2
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	return s[:head] + "\n\n[… middle of the report omitted …]\n\n" + s[tail:]
}

// headlessRotationDue reports whether continuing rec, a stopped headless
// session, should start a fresh session instead, and returns what its
// transcript says. Only a safe point qualifies: the process has exited, so
// no tool call can be running; the record's last hook event ended a turn;
// and the transcript shows that turn settled with nothing pending. It
// rotates only at or past budget; anything it cannot read keeps the resume.
func headlessRotationDue(rec workerSession, budget int) (claudeSessionTail, bool) {
	if budget <= 0 || rec.Mode != herdrWorkersHeadless || rec.SessionID == "" || rec.running() || !rec.stopped() {
		return claudeSessionTail{}, false
	}
	path := claudeTranscriptPath(rec.Cwd, rec.SessionID)
	if path == "" {
		return claudeSessionTail{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return claudeSessionTail{}, false
	}
	defer f.Close()
	tail := readClaudeSessionTail(f)
	return tail, tail.Settled && tail.Tokens >= budget
}

// freshHeadlessBrief decides whether rec continues in a fresh session and,
// when it does, records the handoff and returns the fresh session's brief.
// message is what would have resumed rec; task looks the task and its role
// up, only once the transcript says the session is past the budget. A task
// waiting on the operator (needs_me) keeps its session: a question is
// waiting on an answer. Any failure keeps the resume.
func freshHeadlessBrief(cfg Config, rec workerSession, message string, task func() (Task, EffectiveRole, error)) (string, bool) {
	budget := cfg.Workers.contextBudget()
	tail, due := headlessRotationDue(rec, budget)
	if !due {
		return "", false
	}
	b, role, err := task()
	if err != nil || b.Status == StatusNeedsMe || b.Status == StatusClosed {
		return "", false
	}
	brief, err := writeFreshHandoff(cfg, freshContextEnv(cfg), rec, tail, b, role, budget, message)
	if err != nil {
		return "", false
	}
	return brief, true
}

// freshContextEnv is the slice of the shift environment a rotation uses:
// the task's records and the worktree's git state, no panes.
func freshContextEnv(cfg Config) shiftEnv {
	bd := Tasks{}
	return shiftEnv{
		note: bd.Note,
		inspectGit: func(host, dir string) (shiftGitInfo, error) {
			return liveInspectShiftGit(cfg, host, dir)
		},
		loadPR: func(id string) (PR, bool) {
			pr, ok := loadState().PRs[id]
			return pr, ok
		},
		loadReview:     loadReviewLoop,
		loadMilestones: readMilestones,
		journal:        appendJournal,
		now:            time.Now,
	}
}

// freshHandoff is a saved shift handoff and the fresh session's brief,
// before the rotation that uses it has happened. record notes and journals
// the rotation once it has, so a rotation that fails leaves no HANDOFF note
// claiming a shift nobody made.
type freshHandoff struct {
	env    shiftEnv
	h      ShiftHandoff
	path   string
	brief  string
	tokens int
	budget int
	// prior is the artifact this one replaced (nil when there was none).
	// The artifact is one file per task, so a rotation that turns out not
	// to have happened has to put it back: left standing, the unmade
	// shift would lose the real previous handoff and join the history
	// the next attempt builds on.
	prior []byte
}

// writeFreshHandoff saves the shift handoff for a fresh session replacing
// prev, notes it on the task (no session text), and returns the brief: the
// task's brief, the handoff with prev's progress note, and message.
func writeFreshHandoff(cfg Config, env shiftEnv, prev workerSession, tail claudeSessionTail, b Task, role EffectiveRole, budget int, message string) (string, error) {
	f, err := prepareFreshHandoff(cfg, env, prev, tail, b, role, budget)
	if err != nil {
		return "", err
	}
	if err := f.record(); err != nil {
		return "", err
	}
	return f.brief + freshHandoffMessage(message), nil
}

// freshHandoffMessage is the message a fresh session starts with, appended
// to its handoff brief.
func freshHandoffMessage(message string) string {
	return "\n## The message this session starts with\n\nIt was sent to the previous session; act on it now.\n\n" + message + "\n"
}

// prepareFreshHandoff builds and saves the shift handoff artifact for a
// fresh session replacing prev, and renders the brief from the same builder
// every shift uses (buildShiftBriefWithForge). It notes nothing: record
// does that once the fresh session exists.
func prepareFreshHandoff(cfg Config, env shiftEnv, prev workerSession, tail claudeSessionTail, b Task, role EffectiveRole, budget int) (freshHandoff, error) {
	unlock, err := lockShift(b.ID)
	if err != nil {
		return freshHandoff{}, err
	}
	defer unlock()
	last, hasLast, err := loadShiftHandoff(b.ID)
	if err != nil {
		return freshHandoff{}, err
	}
	var prior []byte
	if hasLast {
		if p, perr := handoffPath(b.ID); perr == nil {
			prior, _ = os.ReadFile(p)
		}
	}
	num, history := nextShiftNumber(last, hasLast)
	// Git state is context, not a precondition: the fresh session checks
	// the worktree itself.
	var git shiftGitInfo
	if role.Worktree && env.inspectGit != nil {
		git, _ = env.inspectGit(localHost, prev.Cwd)
	}
	branch := prev.Branch
	if git.Branch != "" {
		branch = git.Branch
	}
	repoRef := ""
	if !role.Worktree {
		if rn, ok := cfg.repoName(b); ok {
			repoRef = cfg.Repo
			if rn != "" {
				repoRef = cfg.Repos[rn]
			}
		}
	}
	useGitHub := cfg.repoUsesGitHub(cfg.repoFor(b))
	var pr PR
	hasPR := false
	if useGitHub && env.loadPR != nil {
		pr, hasPR = env.loadPR(b.ID)
	}
	h := ShiftHandoff{
		Version:         shiftSchemaVersion,
		Task:            b.ID,
		Title:           b.Title,
		Role:            role.Name,
		ShiftNumber:     num,
		CreatedAt:       env.clock().UTC(),
		By:              "quartermaster",
		Reason:          fmt.Sprintf("context budget: the previous session reached %d tokens (budget %d)", tail.Tokens, budget),
		Host:            localHost,
		Worktree:        role.Worktree,
		Workdir:         prev.Cwd,
		RepoRef:         repoRef,
		Branch:          branch,
		HeadSHA:         git.HeadSHA,
		Dirty:           git.Dirty,
		DirtyCount:      git.DirtyCount,
		DirtyFiles:      git.DirtyFiles,
		RecentCommits:   git.RecentCommits,
		PreviousAgent:   prev.Kind,
		PreviousSession: prev.SessionID,
		NextAgent:       prev.Kind,
		Acceptance:      acceptanceCriteria(b.Description),
		RecentNotes:     extractRecentShiftNotes(b.Notes, shiftMaxRecentNotes),
		PriorHandoffs:   history,
		Progress:        tail.Progress,
	}
	fillShiftContext(env, &h, b, useGitHub, pr, hasPR)
	path, err := saveShiftHandoff(h)
	if err != nil {
		return freshHandoff{}, err
	}
	f := freshHandoff{env: env, h: h, path: path, tokens: tail.Tokens, budget: budget, prior: prior}
	roleInstr, err := loadRoleInstructions(role)
	if err != nil {
		f.discardLocked()
		return freshHandoff{}, err
	}
	f.brief = buildShiftBriefWithForge(cfg, b, role, h, path, cfg.linearKey(b), readInstructions(), roleInstr, useGitHub)
	return f, nil
}

// discard puts back the artifact a prepared handoff replaced, for a
// rotation confirmed not to have happened. Best effort under the shift
// lock, and only while the file still holds this handoff: a newer shift
// is not ours to roll back.
func (f freshHandoff) discard() {
	unlock, err := lockShift(f.h.Task)
	if err != nil {
		return
	}
	defer unlock()
	f.discardLocked()
}

func (f freshHandoff) discardLocked() {
	cur, has, err := loadShiftHandoff(f.h.Task)
	if err != nil || !has || cur.ShiftNumber != f.h.ShiftNumber || !cur.CreatedAt.Equal(f.h.CreatedAt) {
		return
	}
	if f.prior == nil {
		_ = os.Remove(f.path)
		return
	}
	_ = writeAtomicMode(f.path, f.prior, 0o600)
}

// record notes the handoff on the task (no session text) and journals the
// rotation. A note failure is the caller's to weigh: the artifact and the
// brief already stand.
func (f freshHandoff) record() error {
	if f.env.note != nil {
		if err := f.env.note(f.h.Task, formatHandoffNote(f.h, f.path)); err != nil {
			return err
		}
	}
	if f.env.journal != nil {
		_ = f.env.journal(journalRecord{
			At:     f.h.CreatedAt,
			Kind:   journalShift,
			Task:   f.h.Task,
			Class:  -1,
			Action: "fresh-context",
			Pass:   true,
			Text:   fmt.Sprintf("rotated %s to a fresh session (shift #%d, %d tokens, budget %d)", f.h.Task, f.h.ShiftNumber, f.tokens, f.budget),
		})
	}
	return nil
}

// rotateHeadlessWorker starts a fresh headless session for rec with brief in
// place of resuming rec's session. The record drops the old session ID, so
// nothing resumes it, until the new session's first hook records its own. If
// the process does not start, the old session stays the one to resume.
func rotateHeadlessWorker(rec workerSession, env, brief string) (workerSession, error) {
	if _, err := updateWorkerSession(rec.Name, false, func(w *workerSession) {
		w.Rotations++
		w.RotatedFrom, w.SessionID = w.SessionID, ""
	}); err != nil {
		return rec, err
	}
	out, err := launchHeadlessWorker(rec, env, brief, "")
	if err != nil {
		_, _ = updateWorkerSession(rec.Name, false, func(w *workerSession) {
			if w.SessionID == "" && !w.running() {
				w.SessionID, w.Rotations = rec.SessionID, max(w.Rotations-1, 0)
			}
		})
	}
	return out, err
}

// noteWorkerSessionEvent records a hook event's session on its task's
// session record. It runs inside a hook, so it touches only an existing
// record and only for events that change what the ticker decides.
func noteWorkerSessionEvent(ev store.ActivityEvent) {
	if ev.Task == "" || ev.SessionID == "" || ev.SessionID == "unknown" || strings.HasPrefix(ev.SessionID, "pane:") {
		return
	}
	name := agentName(ev.Task)
	rec, ok := loadWorkerSession(name)
	if !ok {
		return
	}
	switch ev.Kind {
	case store.ActivitySessionStart, store.ActivityPrompt, store.ActivityWaitingOnUser, store.ActivityStop, store.ActivitySessionEnd:
	default:
		if rec.SessionID == ev.SessionID {
			return
		}
	}
	_, _ = updateWorkerSession(name, false, func(w *workerSession) {
		w.SessionID = ev.SessionID
		if ev.Harness != "" {
			w.Harness = ev.Harness
		}
		w.LastKind = ev.Kind
		w.LastEventAt = ev.At.UTC()
		// Only a Stop is a turn ending. SessionEnd also fires when a pane is
		// closed under the session, which must not look like news.
		if ev.Kind == store.ActivityStop {
			w.LastStop = ev.At.UTC()
		}
	})
}

// ---------------------------------------------------------------------------
// The ticker's pass.

// workerPaneEnv is what the pane pass needs, so tests can drive it.
type workerPaneEnv struct {
	cfg    Config
	h      Herdr
	status func(id string) string // "" when unknown
	notify func(title, body string)
	logf   func(format string, args ...any)
}

// workerPanesPass reconciles records with the panes herdr lists, opens panes
// for stopped sessions that need the operator, closes idle panes past
// idle_close, and keeps the cap. agents is this tick's herdr listing.
func workerPanesPass(env workerPaneEnv, agents []Agent, complete bool, now time.Time) {
	if !complete {
		return // a partial listing can't tell a closed pane from a missing one
	}
	live := map[string]Agent{}
	for _, a := range agents {
		if a.PaneID != "" && a.Backend == "" && (a.Host == "" || a.Host == localHost) {
			live[a.Name] = a
		}
	}
	records := listWorkerSessions()
	if len(records) == 0 {
		return // nothing quartermaster opened, so nothing to manage
	}
	idleClose := env.cfg.HerdrWorkers.idleClose()
	for _, rec := range records {
		status := env.status(rec.Task)
		a, hasPane := live[rec.Name]
		switch {
		case rec.Mode == herdrWorkersPane && !hasPane:
			if now.Sub(rec.PaneOpenedAt) < paneRegisterGrace {
				continue // still starting (a folder-trust prompt, say)
			}
			// Closed by the reaper or by hand; the session stays resumable,
			// and the close counts as having seen it.
			_, _ = updateWorkerSession(rec.Name, false, paneClosedRecord)
		case rec.Mode == herdrWorkersPane && hasPane:
			if idleClose > 0 && rec.stopped() && !a.Focused && (a.Status == "idle" || a.Status == "done") &&
				now.Sub(rec.lastUsed()) >= idleClose && status != StatusNeedsMe {
				if err := closeWorkerPane(env.h, a); err != nil {
					env.logf("worker panes: close idle %s: %v", rec.Name, err)
				} else {
					env.logf("worker panes: closed idle %s (session %s)", rec.Name, rec.SessionID)
				}
			}
		case rec.Mode == herdrWorkersHeadless && !rec.running() && rec.SessionID != "" && status != StatusClosed && status != "":
			waiting := status == StatusNeedsMe
			fresh := rec.LastStop.After(rec.ShownAt)
			if !rec.WatchRequested && !(waiting && fresh) {
				continue
			}
			msg, err := openWorkerPane(env.cfg, env.h, rec, env.status, false, rec.WatchRequested, rec.WatchRequested)
			if errors.Is(err, errPaneCap) {
				continue
			}
			if err != nil {
				env.logf("worker panes: open %s: %v", rec.Name, err)
				continue
			}
			env.logf("worker panes: %s", msg)
			if env.notify != nil {
				why := "its session stopped and it needs you"
				if rec.WatchRequested {
					why = "you asked to watch it"
				}
				env.notify("quartermaster: "+rec.Task, "opened a pane: "+why)
			}
		}
	}
	// The cap: close least recently used idle panes until under it.
	if limit := env.cfg.HerdrWorkers.maxPanes(); limit > 0 {
		cur, err := env.h.Agents()
		if err != nil {
			return
		}
		panes := managedWorkerPanes(cur, env.status)
		for _, p := range pickEvictions(panes, len(panes)-limit, now) {
			if err := closeWorkerPane(env.h, p.Agent); err == nil {
				env.logf("worker panes: closed %s to stay under max_panes %d", p.Agent.Name, limit)
			}
		}
	}
}

// workerPanes is the ticker's pass over worker panes.
func (t Ticker) workerPanes(allTasks []Task, agents map[string]Agent, complete bool, now time.Time) {
	status := map[string]string{}
	for _, b := range allTasks {
		status[b.ID] = b.Status
	}
	list := make([]Agent, 0, len(agents))
	for _, a := range agents {
		list = append(list, a)
	}
	logf := func(string, ...any) {}
	if t.log != nil {
		logf = t.log.Printf
	}
	workerPanesPass(workerPaneEnv{
		cfg:    t.cfg,
		h:      t.herdr,
		status: func(id string) string { return status[id] },
		notify: func(title, body string) { _ = t.herdr.Notify(title, body) },
		logf:   logf,
	}, list, complete, now)
}
