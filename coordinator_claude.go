package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The Claude Code background coordinator (coordinator_harness = "claude").
//
// Layer 2 runs as an interactive Claude Code session, the herdr agent named
// coordinator_name, in a tab labelled "coordinator" in the workers
// workspace ([herdr] workspace). It is the herdr Layer 2 path
// (startHerdrLayer2) with four additions:
//
//   - its hooks report to the activity feed, and the session ID they carry
//     is kept in <coordinator home>/claude-session.json;
//   - a restart resumes that session (`claude --resume <id>`), and starts a
//     fresh one only when the resume fails;
//   - the ticker revives it when its pane is gone (reviveClaudeLayer2),
//     stopping a pi-rpc supervisor left over from coordinator_harness = "pi"
//     first, so two coordinators never work one inbox;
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
	// Claude Layer 2.
	layer2ReviveBackoff = 2 * time.Minute
)

// layer2ResumePrompt is what a resumed Layer 2 hears first: the session
// already holds its instructions, so it only needs to catch up.
const layer2ResumePrompt = "[quartermaster: automated, not the user, approves nothing] Layer 2 restarted and resumed this session. Run `quartermaster context` and `quartermaster coordinator status`, then carry on with the inbox and queued delegations."

// claudeLayer2 reports that Layer 2 is a Claude Code session in a herdr pane.
func (c Config) claudeLayer2() bool {
	return c.Delegated() && c.CoordinatorHarness == coordinatorHarnessClaude
}

// layer2Kind is the agent kind Layer 2 runs as: claude under the Claude
// harness, else coordinator_agent (also the direct-mode coordinator's kind).
func (c Config) layer2Kind() string {
	if c.claudeLayer2() {
		return "claude"
	}
	return c.CoordinatorAgent
}

// layer2Session is claude-session.json.
type layer2Session struct {
	SessionID string    `json:"session_id"`
	Updated   time.Time `json:"updated"`
}

func layer2SessionPath() string { return filepath.Join(coordinatorHome(), "claude-session.json") }

func loadLayer2Session() layer2Session {
	var s layer2Session
	_ = rpcLoad(layer2SessionPath(), &s)
	return s
}

// noteLayer2SessionEvent records a Claude Layer 2's session ID from one of
// its hook events. It runs inside a 5s hook, so it writes only on a change.
func noteLayer2SessionEvent(getenv func(string) string, sessionID string, now time.Time) {
	path := strings.TrimSpace(getenv(coordinatorSessionEnv))
	if path == "" || !realSessionID(sessionID) {
		return
	}
	var cur layer2Session
	_ = rpcLoad(path, &cur)
	if cur.SessionID == sessionID {
		return
	}
	if err := rpcSave(path, layer2Session{SessionID: sessionID, Updated: now.UTC()}); err != nil {
		activityEmitLog("", "record coordinator session: "+err.Error())
	}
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

// startClaudeLayer2 starts Layer 2 as a Claude Code session in a
// "coordinator" tab of the workers workspace, resuming the recorded session
// when there is one. It reuses the agent's pane when herdr still lists it
// (ensureLayer2 only calls it when it does not).
func startClaudeLayer2(cfg Config, h Herdr, focus bool) (string, error) {
	home := coordinatorHome()
	installWorkerActivityHooks(home)
	pane, _, err := newWorkerTab(cfg, h, home, layer2TabTitle, focus)
	if err != nil {
		return "", err
	}
	env := layerEnvCommand(cfg, "claude", layerExec) + " " + coordinatorSessionEnv + "=" + shellQuote(layer2SessionPath())
	_ = h.Run(pane, env)
	args := cfg.coordinatorArgs("claude")
	notReady := func(first string) (string, error) {
		if err := queueBrief(cfg.CoordinatorName, first); err != nil {
			return "", err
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
			return "", err
		}
		return notReady(first)
	}
	return pane, h.Prompt(cfg.CoordinatorName, first)
}

// claudeLayer2ReviveEnv is what reviveClaudeLayer2 acts through; tests
// replace its parts.
type claudeLayer2ReviveEnv struct {
	start    func() (string, error)
	execLive func() bool
	execStop func() error
	logf     func(string, ...any)
}

// reviveClaudeLayer2 starts a Claude Layer 2 whose agent herdr no longer
// lists, at most once per layer2ReviveBackoff. A complete listing is
// required: a partial one cannot tell a gone pane from a missing row. A
// pi-rpc supervisor still running from coordinator_harness = "pi" is
// stopped first (it finishes its turn), since two coordinators would work
// one inbox.
func reviveClaudeLayer2(cfg Config, st *TickerState, agents map[string]Agent, complete bool, now time.Time, env claudeLayer2ReviveEnv) {
	if !cfg.claudeLayer2() || !complete {
		return
	}
	if _, ok := agents[cfg.CoordinatorName]; ok {
		st.Layer2Revive = time.Time{}
		return
	}
	if !st.Layer2Revive.IsZero() && now.Sub(st.Layer2Revive) < layer2ReviveBackoff {
		return
	}
	st.Layer2Revive = now
	if err := checkLayer2Identity(cfg, agents); err != nil {
		env.logf("layer 2: not reviving: %v", err)
		return
	}
	if env.execLive != nil && env.execLive() {
		env.logf("layer 2: coordinator_harness is %s; stopping the pi-rpc supervisor before starting Claude Code", coordinatorHarnessClaude)
		if err := env.execStop(); err != nil {
			env.logf("layer 2: stop pi-rpc supervisor: %v", err)
		}
		// It finishes its turn first; the next attempt starts Claude Code.
		return
	}
	pane, err := env.start()
	if err != nil {
		env.logf("layer 2: start Claude Code coordinator: %v", err)
		return
	}
	env.logf("layer 2: started Claude Code coordinator in %s", pane)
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
		execLive: func() bool {
			st, err := coordinatorExecStatusNow()
			return err == nil && st.Alive
		},
		execStop: func() error {
			r, err := coordinatorExecCall(coordinatorExecRequest{Op: "stop"})
			if err == nil && !r.OK {
				err = errors.New(r.Error)
			}
			return err
		},
		logf: logf,
	})
}

// claudeLayer2Wake is the inbox wake a Claude Layer 2 gets: the items since
// the last wake, listed as the pi-rpc supervisor lists them, all in one
// prompt however many arrived while it worked. "" when none is new.
func claudeLayer2Wake(events []InboxItem, since, now time.Time, cfg Config) string {
	from := strings.Repeat("0", 19)
	if !since.IsZero() {
		from = fmt.Sprintf("%019d", since.UnixNano())
	}
	through := fmt.Sprintf("%019d", now.UnixNano())
	items, omitted := coordinatorExecInboxDelta(events, from, through, cfg)
	if len(items) == 0 {
		return ""
	}
	return coordinatorExecInboxDeltaPrompt(through, items, omitted)
}

// restartClaudeLayer2Cmd is `quartermaster coordinator restart [--fresh]`
// under the Claude harness: close Layer 2's pane (a running turn ends with
// it) and start it again, resuming its session, or a new one with --fresh.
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
	}
	if fresh {
		if err := os.Remove(layer2SessionPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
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
