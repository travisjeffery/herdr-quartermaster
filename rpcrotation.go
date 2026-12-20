package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A pi-rpc worker past its [workers] context budget gets the shift handoff
// a headless Claude worker gets, not a compaction summary written by the
// model that is out of room. The rotation is lazy, exactly as the Claude
// one is: nothing happens when a turn settles past the budget, because a
// fresh session briefed then would have to start a turn nobody asked for.
// Instead the next prompt admitted at rest does not go to the old session.
// The supervisor builds the handoff from durable state with the same
// builder (prepareFreshHandoff, workers.go), asks pi for a new session in
// the same child, and that prompt becomes the fresh session's first: the
// task's brief, the handoff, and then the message itself.
//
// Compaction stays where it belongs: the coordinator and the desk, whose
// durable state really does hold everything they need (pi_compact.go). pi's
// own compaction near the model's window still applies inside a long turn,
// which no supervisor can rotate out from under itself anyway.

// rpcRotationCooldown spaces rotation attempts after a failure, so a
// broken guard socket or an unreadable task does not make every prompt pay
// for a handoff nobody uses.
const rpcRotationCooldown = 10 * time.Minute

// rpcRotationPending is the handoff brief a fresh session still has to
// receive. It is written as soon as pi confirms the new session and
// removed once a prompt carrying it is accepted, so a supervisor that
// dies, or a prompt whose delivery is unknown, cannot leave the fresh
// session working without its handoff: the next prompt carries it again.
type rpcRotationPending struct {
	SessionID   string `json:"session_id"`
	SessionFile string `json:"session_file"`
	Shift       int    `json:"shift"`
	Brief       string `json:"brief"`
}

func rpcRotationPendingPath(id string) string {
	return filepath.Join(rpcDir(id), "rotation-pending.json")
}

// promptWithRotation is the text a prompt admitted now actually sends:
// message alone, or a shift handoff brief with message as the message the
// fresh session starts with. The pending record, when one comes back, is
// the caller's to clear once pi accepts the prompt. The caller holds
// promptMu, so no other prompt, steer, cancel or stop can interleave with
// the session switch.
func (s *rpcSupervisor) promptWithRotation(message string) (string, *rpcRotationPending) {
	if p := s.loadRotationPending(); p != nil {
		return p.Brief + freshHandoffMessage(message), p
	}
	p := s.rotatePastBudget()
	if p == nil {
		return message, nil
	}
	return p.Brief + freshHandoffMessage(message), p
}

// loadRotationPending is the brief the current session still owes itself,
// nil when there is none. A record naming another session is stale — the
// supervisor resumed the old session after all — and goes away, so the
// ordinary budget check decides again from where things really stand.
func (s *rpcSupervisor) loadRotationPending() *rpcRotationPending {
	var p rpcRotationPending
	if err := rpcLoad(rpcRotationPendingPath(s.worker.Task), &p); err != nil || p.Brief == "" {
		return nil
	}
	s.mu.Lock()
	current := p.SessionID == s.status.SessionID && p.SessionFile == s.status.SessionFile
	s.mu.Unlock()
	if !current {
		_ = os.Remove(rpcRotationPendingPath(s.worker.Task))
		return nil
	}
	return &p
}

func (s *rpcSupervisor) clearRotationPending(p *rpcRotationPending) {
	if p == nil {
		return
	}
	// Only the record this prompt carried: a newer one is not ours to drop.
	var cur rpcRotationPending
	if rpcLoad(rpcRotationPendingPath(s.worker.Task), &cur) == nil &&
		cur.SessionID == p.SessionID && cur.Shift == p.Shift {
		_ = os.Remove(rpcRotationPendingPath(s.worker.Task))
	}
}

// rotationReadyLocked reports whether the worker is at a safe point: its
// turn has settled (phase idle, so no tool call is running), nothing is
// queued or in flight, no question or dialog is open (that reads as
// blocked), and it is not stopping or in error. The caller holds s.mu.
func (s *rpcSupervisor) rotationReadyLocked() bool {
	return s.contextBudget > 0 && !s.stopping && s.status.Error == "" &&
		s.status.Phase == "idle" && !s.steeringQueued && !s.steeringInFlight &&
		s.status.SessionID != "" && s.status.SessionFile != ""
}

// rotatePastBudget rotates the worker to a fresh session when the old one
// is past the budget and the worker is at a safe point, and returns the
// pending handoff brief. Anything else — under budget, mid-turn, a
// question waiting, parked, a task waiting on the operator — returns nil
// and the prompt goes to the old session as it always did. So does a
// rotation that fails, with the failure noted and journaled in plain
// words; only a switch whose outcome pi will not confirm blocks the
// worker, because prompting a session nobody can name is worse.
func (s *rpcSupervisor) rotatePastBudget() *rpcRotationPending {
	s.mu.Lock()
	ready := s.rotationReadyLocked() && !time.Now().Before(s.rotationRetryAt)
	p, oldID, oldFile, seq := s.proc, s.status.SessionID, s.status.SessionFile, s.status.Seq
	budget, report := s.contextBudget, s.lastReport
	s.mu.Unlock()
	if !ready || p == nil || rpcParked(s.worker.Task) {
		return nil
	}
	u, ok := piContextTokens(p, oldID, oldFile)
	if !ok || u.Tokens == nil || *u.Tokens < budget {
		return nil
	}
	tokens := *u.Tokens
	// pi itself has to agree the session is settled and empty. The
	// supervisor's phase comes from events, and a follow-up pi queued
	// behind a turn is pi's to know about.
	state, err := disposableGetState(p)
	if err != nil || state.SessionID != oldID || state.SessionFile != oldFile ||
		*state.Streaming || *state.Compacting || *state.Pending != 0 {
		return nil
	}
	b, role, err := s.taskForRotation()
	if err != nil {
		s.rotationFailed(tokens, fmt.Errorf("the task could not be read: %w", err))
		return nil
	}
	if b.Status == StatusNeedsMe || b.Status == StatusClosed {
		return nil // a question is waiting on an answer; the session that asked it keeps it
	}
	if !s.stillSettled(p, seq) {
		return nil
	}
	if report == "" {
		report = readPiLastReport(oldFile)
	}
	prev := workerSession{
		Task: s.worker.Task, Kind: "pi", Role: s.worker.Role,
		Cwd: s.worker.Cwd, Branch: s.worker.Branch, SessionID: oldID,
	}
	tail := claudeSessionTail{Tokens: tokens, Settled: true, Progress: report}
	f, err := prepareFreshHandoff(s.cfg, s.shiftEnvForRotation(), prev, tail, b, role, budget)
	if err != nil {
		s.rotationFailed(tokens, fmt.Errorf("the handoff could not be written: %w", err))
		return nil
	}
	if !s.stillSettled(p, seq) {
		f.discard()
		return nil
	}
	// The guard extension cancels every session switch in a native worker,
	// because the supervisor owns the session and its lease. This is the
	// supervisor asking, so it arms one switch, for this session, briefly,
	// over the token-authenticated control socket.
	if err := s.armSessionSwitch(oldID); err != nil {
		f.discard()
		s.rotationFailed(tokens, err)
		return nil
	}
	next, err := switchToFreshPiSession(p, oldID, oldFile)
	if err != nil {
		var unknown *rpcRotationUnknown
		if errors.As(err, &unknown) {
			s.mu.Lock()
			s.status.Error = "context rotation outcome is unknown: " + unknown.Error() + ". Inspect the worker before continuing; no prompt was sent to a session quartermaster cannot name."
			s.phaseLocked("blocked")
			_ = s.saveLocked()
			s.mu.Unlock()
		} else {
			// Confirmed still on the old session: the shift did not
			// happen, so its artifact must not stand. An unknown
			// outcome keeps it — the new session may be real, and
			// whoever inspects the blocked worker wants the handoff.
			f.discard()
		}
		s.rotationFailed(tokens, err)
		return nil
	}
	pending := &rpcRotationPending{
		SessionID: next.SessionID, SessionFile: next.SessionFile,
		Shift: f.h.ShiftNumber, Brief: f.brief,
	}
	s.mu.Lock()
	s.status.SessionID, s.status.SessionFile = next.SessionID, next.SessionFile
	s.status.Rotations++
	s.status.RotatedFrom = oldID
	s.lastReport = ""
	// The new session is the saved one from here: a resume restores it,
	// and the pending brief below is what orients it.
	saveErr := s.saveLocked()
	s.mu.Unlock()
	if err := rpcSave(rpcRotationPendingPath(s.worker.Task), pending); err != nil {
		// The brief still rides this prompt in memory. Say what a crash
		// before pi accepts it would cost.
		s.noteRotation(fmt.Sprintf("CONTEXT: the pi-rpc worker rotated to a fresh session (shift #%d), but the pending handoff brief could not be saved: %v. The brief goes with this prompt; if its delivery is lost, the handoff artifact is %s.", f.h.ShiftNumber, err, f.path))
	}
	if saveErr != nil {
		s.noteRotation(fmt.Sprintf("CONTEXT: the pi-rpc worker rotated to a fresh session (shift #%d), but its status could not be saved: %v.", f.h.ShiftNumber, saveErr))
	}
	if err := f.record(); err != nil {
		// The rotation happened and the artifact stands; a failed note
		// does not un-rotate anything.
		s.journalRotation(false, fmt.Sprintf("rotated %s to a fresh session (shift #%d), but noting the handoff failed: %v", s.worker.Task, f.h.ShiftNumber, err))
	}
	return pending
}

// stillSettled reports whether nothing has happened to the worker since
// the rotation decision: same child, same sequence, still at rest.
func (s *rpcSupervisor) stillSettled(p *rpcProcess, seq int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proc == p && s.status.Seq == seq && s.rotationReadyLocked()
}

// rpcRotationUnknown is a session switch pi would not confirm either way.
type rpcRotationUnknown struct{ err error }

func (e *rpcRotationUnknown) Error() string { return e.err.Error() }

// switchToFreshPiSession asks pi for a new session and confirms what
// session it is on afterwards, the way the disposable coordinator does
// (coordinator_disposable.go). The old identity is a plain failure — the
// worker keeps working where it was. Anything else unconfirmable is
// unknown, never guessed at.
func switchToFreshPiSession(p *rpcProcess, oldID, oldFile string) (disposableMainState, error) {
	rec, switchErr := p.call("rotate-new-"+rpcID(), "new_session", nil, rpcCommandTimeout)
	if switchErr == nil {
		var out struct {
			Cancelled bool `json:"cancelled"`
		}
		if err := json.Unmarshal(rec.Data, &out); err != nil {
			switchErr = err
		} else if out.Cancelled {
			return disposableMainState{}, errors.New("pi cancelled the new session")
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	var next disposableMainState
	var stateErr error
	for {
		next, stateErr = disposableGetState(p)
		if stateErr == nil && next.SessionID != oldID && next.SessionFile != oldFile {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if stateErr != nil || next.SessionID == "" || next.SessionFile == "" {
		return disposableMainState{}, &rpcRotationUnknown{fmt.Errorf("pi would not confirm its session after new_session: %v", errors.Join(switchErr, stateErr))}
	}
	if next.SessionID == oldID && next.SessionFile == oldFile {
		if switchErr == nil {
			switchErr = errors.New("pi kept the old session after new_session")
		}
		return disposableMainState{}, switchErr
	}
	if next.SessionID == oldID || next.SessionFile == oldFile {
		return disposableMainState{}, &rpcRotationUnknown{errors.New("pi reported a partially changed session identity")}
	}
	// pi writes a session file at its first entry, so the new file normally
	// does not exist yet; the changed identity is the proof.
	if _, err := os.Stat(next.SessionFile); err != nil && !os.IsNotExist(err) {
		return disposableMainState{}, &rpcRotationUnknown{fmt.Errorf("the new session file is unavailable: %w", err)}
	}
	if *next.Streaming || *next.Compacting || *next.Pending != 0 {
		return disposableMainState{}, &rpcRotationUnknown{errors.New("the new session is not settled")}
	}
	return next, nil
}

// armSessionSwitch arms one supervisor-requested session switch in the
// worker's guard extension. A worker launched without the control socket
// has no guard to arm — dispatch always supplies one, and rpcServe refuses
// prompts when it does not answer — so there is nothing to do.
func (s *rpcSupervisor) armSessionSwitch(oldID string) error {
	if s.armRotation != nil {
		return s.armRotation(oldID)
	}
	if !slices.Contains(s.worker.Args, "--quartermaster-control") {
		return nil
	}
	c, ok := piControlFor(agentName(s.worker.Task))
	if !ok {
		return errors.New("the worker's guard control socket is not answering, so its session switch cannot be armed")
	}
	if _, err := c.call(piRequest{Op: "rotate", Session: oldID}); err != nil {
		return fmt.Errorf("the worker's guard would not arm a session switch: %w", err)
	}
	return nil
}

func (s *rpcSupervisor) taskForRotation() (Task, EffectiveRole, error) {
	if s.rotationTask != nil {
		return s.rotationTask(s.worker.Task)
	}
	b, err := (Tasks{}).Show(s.worker.Task)
	if err != nil {
		return Task{}, EffectiveRole{}, err
	}
	role, err := s.cfg.resolveRoleForTask(b, s.worker.Role)
	return b, role, err
}

func (s *rpcSupervisor) shiftEnvForRotation() shiftEnv {
	if s.rotationEnv != nil {
		return s.rotationEnv()
	}
	return freshContextEnv(s.cfg)
}

// rotationFailed notes and journals a failed rotation in plain words and
// holds the next attempt off for the cooldown. The old session is still
// the worker's, and the prompt that triggered this goes to it.
func (s *rpcSupervisor) rotationFailed(tokens int, cause error) {
	s.mu.Lock()
	s.rotationRetryAt = time.Now().Add(rpcRotationCooldown)
	budget := s.contextBudget
	blocked := s.status.Error != ""
	s.mu.Unlock()
	text := fmt.Sprintf("CONTEXT: rotating the pi-rpc worker to a fresh session at %d tokens (budget %d) failed: %v.", tokens, budget, cause)
	if blocked {
		text += " The worker is blocked rather than prompted blind; inspect it before continuing."
	} else {
		text += fmt.Sprintf(" It keeps working on the old session, and quartermaster tries again after %s.", rpcRotationCooldown)
	}
	s.noteRotation(text)
	s.journalRotation(false, text)
}

func (s *rpcSupervisor) noteRotation(text string) {
	if s.noteTask != nil {
		_ = s.noteTask(s.worker.Task, text)
		return
	}
	_ = (Tasks{actor: "quartermaster"}).Note(s.worker.Task, text)
}

func (s *rpcSupervisor) journalRotation(pass bool, text string) {
	journal := appendJournal
	if s.rotationEnv != nil {
		if j := s.rotationEnv().journal; j != nil {
			journal = j
		}
	}
	_ = journal(journalRecord{
		At: time.Now().UTC(), Kind: journalShift, Task: s.worker.Task,
		Class: -1, Action: "fresh-context", Pass: pass, Text: text,
	})
}

// piAssistantReport is the text of a pi assistant message that ended its
// turn, "" for anything else. A message that called tools is mid-turn
// narration, not a report.
func piAssistantReport(message json.RawMessage) string {
	var m struct {
		Role       string `json:"role"`
		StopReason string `json:"stopReason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(message, &m) != nil || m.Role != "assistant" ||
		(m.StopReason != "stop" && m.StopReason != "") {
		return ""
	}
	var text []string
	for _, c := range m.Content {
		if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
			text = append(text, c.Text)
		}
	}
	return clipMiddle(strings.TrimSpace(strings.Join(text, "\n\n")), workerProgressMax)
}

// readPiLastReport is the last report in a pi session file, for a
// supervisor that restarted since the turn that wrote it. The session may
// be large, so it is scanned a line at a time and only assistant messages
// are decoded.
func readPiLastReport(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	report := ""
	forEachLine(f, claudeTranscriptMaxLine, func(line []byte) bool {
		if !bytes.Contains(line, []byte(`"role":"assistant"`)) {
			return true
		}
		var e struct {
			Type    string          `json:"type"`
			Message json.RawMessage `json:"message"`
		}
		if json.Unmarshal(line, &e) == nil && e.Type == "message" {
			if r := piAssistantReport(e.Message); r != "" {
				report = r
			}
		}
		return true
	})
	return report
}

// rpcUnusedRotation reports whether prev is a rotated session no prompt
// ever reached: a rotation happened, and the pending handoff brief still
// names exactly this session. Only then may a resume start it fresh.
func rpcUnusedRotation(id string, prev rpcStatus) bool {
	if prev.Rotations == 0 || prev.SessionID == "" {
		return false
	}
	var p rpcRotationPending
	return rpcLoad(rpcRotationPendingPath(id), &p) == nil &&
		p.SessionID == prev.SessionID && p.SessionFile == prev.SessionFile && p.Brief != ""
}

// rpcRepointRotationPending points the pending brief at the file pi named
// for a rotated session it had to start fresh.
func rpcRepointRotationPending(id, sessionID, sessionFile string) {
	var p rpcRotationPending
	if rpcLoad(rpcRotationPendingPath(id), &p) == nil && p.SessionID == sessionID {
		p.SessionFile = sessionFile
		_ = rpcSave(rpcRotationPendingPath(id), p)
	}
}
