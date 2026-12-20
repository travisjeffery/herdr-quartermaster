package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The Claude Code background coordinator (coordinator_harness = "claude").
//
// Layer 2 runs as an interactive Claude Code session, the herdr agent named
// coordinator_name, in a tab labelled "coordinator" in the workers
// workspace ([herdr] workspace). It is the herdr Layer 2 path
// (startHerdrLayer2) with these additions:
//
//   - its hooks report to the activity feed, and the session ID they carry
//     is kept in <coordinator home>/claude-session.json;
//   - a start resumes that session (`claude --resume <id>`), and starts a
//     fresh one only when the resume fails;
//   - every start runs under one lock and re-lists herdr's agents first, so
//     the ticker, the desk and a restart never open two coordinator tabs;
//   - a pi-rpc supervisor left over from coordinator_harness = "pi" is
//     stopped, and gone, before Claude Code starts, so two coordinators never
//     work one inbox;
//   - the ticker revives Layer 2 when its pane is gone (reviveClaudeLayer2);
//   - its inbox wakes list the new items (claudeLayer2Wake), as the pi-rpc
//     supervisor's do, coalesced into one prompt while it works.
//
// Claude Code compacts its own context, so nothing here rotates sessions.
// coordinator_harness = "pi" keeps the pi-rpc supervisor (coordinator_exec.go)
// exactly as it was.

const (
	coordinatorHarnessClaude = "claude"
	coordinatorHarnessPi     = "pi"
	// coordinatorSessionEnv names the file a Claude Layer 2's hooks record
	// its session ID in; only the Layer 2 pane sets it.
	coordinatorSessionEnv = "QUARTERMASTER_COORDINATOR_SESSION_FILE"
	// layer2TabTitle labels the Layer 2 tab in the workers workspace.
	layer2TabTitle = "coordinator"
	// layer2ReviveBackoff spaces the ticker's attempts to revive a missing
	// Claude Layer 2; each failure in a row doubles it, up to
	// layer2ReviveMaxBackoff.
	layer2ReviveBackoff    = 2 * time.Minute
	layer2ReviveMaxBackoff = 30 * time.Minute
)

// layer2ResumePrompt is what a resumed Layer 2 hears first: the session
// already holds its instructions, so it only needs to catch up.
const layer2ResumePrompt = "[quartermaster: automated, not the user, approves nothing] Layer 2 restarted and resumed this session. Run `quartermaster context` and `quartermaster coordinator status`, then carry on with the inbox and queued delegations."

// claudeLayer2 reports that Layer 2 is a Claude Code session in a herdr pane.
func (c Config) claudeLayer2() bool {
	return c.Delegated() && c.CoordinatorHarness == coordinatorHarnessClaude
}

// layer2Kind is the agent kind Layer 2 runs as: claude under the Claude
// harness, which wins over coordinator_agent for Layer 2 only, else
// coordinator_agent (also the desk's default and the direct coordinator's).
func (c Config) layer2Kind() string {
	if c.claudeLayer2() {
		return "claude"
	}
	return c.CoordinatorAgent
}

// defaultCoordinatorHarness is the harness a loaded config gets when it
// names none: claude when coordinator_agent is claude (or unset, which is
// claude) and no pi-rpc exec_backend is set, else none, which resolves Layer
// 2 from coordinator_agent and exec_backend exactly as before the switch.
func defaultCoordinatorHarness(c Config) string {
	if c.CoordinatorAgent == "claude" && c.DelegatedConfig.ExecBackend != rpcBackend {
		return coordinatorHarnessClaude
	}
	return ""
}

// layer2Session is claude-session.json. Forgotten is the session a
// `restart --fresh` dropped: a late hook from it never records it again.
type layer2Session struct {
	SessionID string    `json:"session_id"`
	Forgotten string    `json:"forgotten,omitempty"`
	Updated   time.Time `json:"updated"`
}

func layer2SessionPath() string { return filepath.Join(coordinatorHome(), "claude-session.json") }

func loadLayer2Session() layer2Session {
	var s layer2Session
	_ = rpcLoad(layer2SessionPath(), &s)
	return s
}

// withFileLock runs fn holding an exclusive flock on path, waiting for it.
func withFileLock(path string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// noteLayer2SessionEvent records a Claude Layer 2's session ID from one of
// its hook events. It runs inside a 5s hook, so it writes only on a change,
// and under the session file's lock, so it never undoes a `restart --fresh`.
func noteLayer2SessionEvent(getenv func(string) string, sessionID string, now time.Time) {
	path := strings.TrimSpace(getenv(coordinatorSessionEnv))
	if path == "" || !realSessionID(sessionID) {
		return
	}
	err := withFileLock(path+".lock", func() error {
		var cur layer2Session
		_ = rpcLoad(path, &cur)
		if cur.SessionID == sessionID || cur.Forgotten == sessionID {
			return nil
		}
		return rpcSave(path, layer2Session{SessionID: sessionID, Updated: now.UTC()})
	})
	if err != nil {
		activityEmitLog("", "record coordinator session: "+err.Error())
	}
}

// forgetLayer2Session drops the recorded session for `restart --fresh`,
// keeping its ID as Forgotten so a late hook from it cannot bring it back.
func forgetLayer2Session(now time.Time) error {
	path := layer2SessionPath()
	return withFileLock(path+".lock", func() error {
		var cur layer2Session
		_ = rpcLoad(path, &cur)
		forgotten := cur.SessionID
		if forgotten == "" {
			forgotten = cur.Forgotten
		}
		return rpcSave(path, layer2Session{Forgotten: forgotten, Updated: now.UTC()})
	})
}

// realSessionID reports whether id is a harness session ID, not a
// stand-in parseActivityPayload's caller made up.
func realSessionID(id string) bool {
	return id != "" && id != "unknown" && !strings.HasPrefix(id, "pane:")
}

// claudeTranscriptExists reports whether Claude Code still has the
// session's transcript, so `--resume` can find it. Tests replace it.
var claudeTranscriptExists = func(id string) bool {
	home, err := os.UserHomeDir()
	if err != nil || strings.ContainsAny(id, `/\*?[`) {
		return false
	}
	m, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", id+".jsonl"))
	return len(m) > 0
}

// layer2ResumeID is the recorded session a restart resumes, "" for none.
func layer2ResumeID() string {
	s := loadLayer2Session()
	if s.SessionID == "" || !claudeTranscriptExists(s.SessionID) {
		return ""
	}
	return s.SessionID
}

// layer2PiSupervisor is how the Claude harness sees and stops a pi-rpc
// supervisor (quartermaster-exec) left over from coordinator_harness = "pi".
// Tests replace it.
var layer2PiSupervisor = struct {
	live func() bool
	stop func() error
	// wait is how long a start waits for a stopped supervisor to exit, and
	// poll how often it looks.
	wait, poll time.Duration
}{
	live: func() bool {
		st, err := coordinatorExecStatusNow()
		return err == nil && st.Alive
	},
	stop: func() error {
		r, err := coordinatorExecCall(coordinatorExecRequest{Op: "stop"})
		if err == nil && !r.OK {
			err = errors.New(r.Error)
		}
		return err
	},
	wait: 30 * time.Second,
	poll: 500 * time.Millisecond,
}

var errPiSupervisorStopping = errors.New("the pi-rpc supervisor is still finishing its turn; Layer 2 starts once it has stopped")

// retirePiSupervisor asks a live pi-rpc supervisor to stop. With wait it
// returns only once the supervisor is gone, or errPiSupervisorStopping
// when it outlives layer2PiSupervisor.wait (it finishes its running turn
// first); without, it only asks.
func retirePiSupervisor(wait bool) error {
	sup := layer2PiSupervisor
	if !sup.live() {
		return nil
	}
	if err := sup.stop(); err != nil && !errors.Is(err, errCoordinatorExecDown) {
		return fmt.Errorf("stop the pi-rpc supervisor: %w", err)
	}
	if !wait {
		return nil
	}
	deadline := time.Now().Add(sup.wait)
	for sup.live() {
		if time.Now().After(deadline) {
			return errPiSupervisorStopping
		}
		time.Sleep(sup.poll)
	}
	return nil
}

func layer2StartLockPath() string { return filepath.Join(coordinatorHome(), "layer2-start.lock") }

// startClaudeLayer2 starts Layer 2 as a Claude Code session in a
// "coordinator" tab of the workers workspace, resuming the recorded session
// when there is one. Every caller (the desk, a delegation, the ticker's
// revive, a restart) goes through the start lock and re-lists herdr's
// agents under it: a Layer 2 another caller started meanwhile is returned,
// not started twice. A pi-rpc supervisor still running is stopped and gone
// before anything starts. A failed start closes the tab it opened.
func startClaudeLayer2(cfg Config, h Herdr, focus bool) (pane string, err error) {
	err = withFileLock(layer2StartLockPath(), func() error {
		agents, lerr := h.Agents()
		if lerr != nil {
			return fmt.Errorf("list herdr agents before starting Layer 2: %w", lerr)
		}
		byName := firstByName(agents)
		if a, ok := byName[cfg.CoordinatorName]; ok {
			pane = a.PaneID
			return nil
		}
		if err := checkLayer2Identity(cfg, byName); err != nil {
			return err
		}
		if err := retirePiSupervisor(true); err != nil {
			return err
		}
		pane, lerr = startClaudeLayer2Locked(cfg, h, focus)
		return lerr
	})
	return pane, err
}

func startClaudeLayer2Locked(cfg Config, h Herdr, focus bool) (pane string, err error) {
	home := coordinatorHome()
	installWorkerActivityHooks(home)
	pane, _, err = newWorkerTab(cfg, h, home, layer2TabTitle, focus)
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			// Never leave the failed start's tab behind.
			if cerr := h.PaneClose(pane); cerr != nil {
				err = errors.Join(err, fmt.Errorf("close %s: %w", pane, cerr))
			}
			pane = ""
		}
	}()
	env := layerEnvCommand(cfg, "claude", layerExec) + " " + coordinatorSessionEnv + "=" + shellQuote(layer2SessionPath())
	if err := h.Run(pane, env); err != nil {
		return pane, fmt.Errorf("set Layer 2's environment in %s: %w", pane, err)
	}
	args := cfg.coordinatorArgs("claude")
	notReady := func(first string) (string, error) {
		if err := queueBrief(cfg.CoordinatorName, first); err != nil {
			return pane, err
		}
		h.Notify("quartermaster: Layer 2 is waiting for you", "Answer the background coordinator's startup prompt (folder trust?); its first prompt follows.")
		return pane, nil
	}
	if id := layer2ResumeID(); id != "" {
		err := h.AgentStart(cfg.CoordinatorName, "claude", pane, append(slices.Clone(args), "--resume", id)...)
		switch {
		case err == nil:
			return pane, h.Prompt(cfg.CoordinatorName, layer2ResumePrompt)
		case strings.Contains(err.Error(), "agent_not_ready"):
			return notReady(layer2ResumePrompt)
		}
		// The resume failed and claude exited back to the pane's shell:
		// start a fresh session there.
		activityEmitLog("", fmt.Sprintf("resume coordinator session %s failed (%v); starting a fresh one", id, err))
	}
	first := withCoordinatorHandoff(cfg, layer2FirstPrompt)
	if err := h.AgentStart(cfg.CoordinatorName, "claude", pane, args...); err != nil {
		if !strings.Contains(err.Error(), "agent_not_ready") {
			return pane, err
		}
		return notReady(first)
	}
	return pane, h.Prompt(cfg.CoordinatorName, first)
}

// claudeLayer2ReviveEnv is what reviveClaudeLayer2 acts through; tests
// replace its parts.
type claudeLayer2ReviveEnv struct {
	start  func() (string, error)
	retire func() error // asks a live pi-rpc supervisor to stop, without waiting
	logf   func(string, ...any)
}

// layer2ReviveWait is how long the ticker waits after failures failed
// revives in a row: layer2ReviveBackoff, doubled per failure, capped.
func layer2ReviveWait(failures int) time.Duration {
	d := layer2ReviveBackoff
	for range failures {
		d *= 2
		if d >= layer2ReviveMaxBackoff {
			return layer2ReviveMaxBackoff
		}
	}
	return d
}

// reviveClaudeLayer2 starts a Claude Layer 2 whose agent herdr no longer
// lists, backing off after each failed attempt. A complete listing is
// required: a partial one cannot tell a gone pane from a missing row. With
// Layer 2 listed, it only makes sure no pi-rpc supervisor runs beside it.
func reviveClaudeLayer2(cfg Config, st *TickerState, agents map[string]Agent, complete bool, now time.Time, env claudeLayer2ReviveEnv) {
	if !cfg.claudeLayer2() || !complete {
		return
	}
	if _, ok := agents[cfg.CoordinatorName]; ok {
		st.Layer2Revive, st.Layer2ReviveFailures = time.Time{}, 0
		if err := env.retire(); err != nil {
			env.logf("layer 2: %v", err)
		}
		return
	}
	if !st.Layer2Revive.IsZero() && now.Sub(st.Layer2Revive) < layer2ReviveWait(st.Layer2ReviveFailures) {
		return
	}
	st.Layer2Revive = now
	pane, err := env.start()
	if err != nil {
		if errors.Is(err, errPiSupervisorStopping) {
			// Not a failure: the next tick finds it gone.
			st.Layer2Revive = time.Time{}
			env.logf("layer 2: %v", err)
			return
		}
		st.Layer2ReviveFailures++
		env.logf("layer 2: start Claude Code coordinator (attempt %d; next in %s): %v", st.Layer2ReviveFailures, layer2ReviveWait(st.Layer2ReviveFailures), err)
		return
	}
	st.Layer2ReviveFailures = 0
	env.logf("layer 2: Claude Code coordinator in %s", pane)
}

// reviveLayer2 is reviveClaudeLayer2 with the ticker's live parts.
func (t Ticker) reviveLayer2(st *TickerState, agents map[string]Agent, complete bool, now time.Time) {
	logf := func(string, ...any) {}
	if t.log != nil {
		logf = t.log.Printf
	}
	reviveClaudeLayer2(t.cfg, st, agents, complete, now, claudeLayer2ReviveEnv{
		start: func() (string, error) {
			if err := ensureCoordinatorDir(t.cfg, coordinatorHome()); err != nil {
				return "", err
			}
			return startHerdrLayer2(t.cfg, t.herdr, "", false)
		},
		retire: func() error { return retirePiSupervisor(false) },
		logf:   logf,
	})
}

// claudeLayer2Wake is the inbox wake a Claude Layer 2 gets: the items since
// the last wake, listed as the pi-rpc supervisor lists them, all in one
// prompt however many arrived while it worked. "" when none is new.
func claudeLayer2Wake(events []InboxItem, since, now time.Time) string {
	from := strings.Repeat("0", 19)
	if !since.IsZero() {
		from = fmt.Sprintf("%019d", since.UnixNano())
	}
	through := fmt.Sprintf("%019d", now.UnixNano())
	items, omitted := coordinatorExecInboxDelta(events, from, through)
	if len(items) == 0 {
		return ""
	}
	return coordinatorExecInboxDeltaPrompt(through, items, omitted)
}

// layer2GoneWait bounds how long a restart waits for herdr to stop listing
// the Layer 2 it closed, polling every layer2GonePoll.
var layer2GoneWait, layer2GonePoll = 15 * time.Second, 250 * time.Millisecond

// restartClaudeLayer2Cmd is `quartermaster coordinator restart [--fresh]`
// under the Claude harness: close Layer 2's pane (a running turn ends with
// it), wait until herdr no longer lists it, and start it again, resuming
// its session, or a new one with --fresh. After installing a new build it
// is what moves Layer 2 onto it.
func restartClaudeLayer2Cmd(cfg Config, env coordinatorCLIEnv, args []string, out io.Writer) error {
	fresh := len(args) == 1 && args[0] == "--fresh"
	if len(args) > 0 && !fresh {
		return errors.New("usage: quartermaster coordinator restart [--fresh]")
	}
	getenv := env.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if getenv(layerEnv) == layerExec {
		return errors.New("restart is an operator control, not a Layer 2 command")
	}
	byName, err := layer2Agents(cfg, env)
	if err != nil {
		return err
	}
	if a, ok := byName[cfg.CoordinatorName]; ok && a.PaneID != "" {
		if env.closePane == nil {
			return errors.New("no way to close Layer 2's pane")
		}
		if err := env.closePane(a.PaneID); err != nil {
			return fmt.Errorf("close Layer 2 (%s) in %s: %w", a.Name, a.PaneID, err)
		}
		deadline := time.Now().Add(layer2GoneWait)
		for {
			agents, err := env.agents()
			if err != nil {
				return fmt.Errorf("list herdr agents after closing Layer 2: %w", err)
			}
			if _, still := firstByName(agents)[cfg.CoordinatorName]; !still {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("herdr still lists Layer 2 (%s) %s after closing %s; nothing was started", a.Name, layer2GoneWait, a.PaneID)
			}
			time.Sleep(layer2GonePoll)
		}
	}
	if fresh {
		if err := forgetLayer2Session(time.Now()); err != nil {
			return err
		}
	}
	resumed := layer2ResumeID()
	if err := ensureCoordinatorDir(cfg, coordinatorHome()); err != nil {
		return err
	}
	pane, err := env.startLayer2("", false)
	if err != nil {
		return fmt.Errorf("Layer 2 (%s) did not start: %w", cfg.CoordinatorName, err)
	}
	how := "a fresh session"
	if resumed != "" {
		how = "resuming session " + resumed
	}
	_, err = fmt.Fprintf(out, "restarted Layer 2 (%s) in %s, %s\n", cfg.CoordinatorName, pane, how)
	return err
}

// claudeLayer2StatusLine is `coordinator status`'s Layer 2 line under the
// Claude harness, stable for scripts:
//
//	claude <pane>, idle|working|blocked|<herdr status>, session <id>|none
//	claude down, session <id>|none
func claudeLayer2StatusLine(s coordinatorLayerStatus) string {
	// Whether a session exists to resume is the point; its id is in --json.
	if !s.Alive {
		if s.SessionID == "" {
			return "claude down, no session to resume"
		}
		return "claude down, session saved"
	}
	state := s.Status
	switch state {
	case "done", "idle":
		state = "idle"
	case "":
		state = "unknown"
	}
	if s.Pane != "" {
		return fmt.Sprintf("claude %s, pane %s", state, s.Pane)
	}
	return "claude " + state
}
