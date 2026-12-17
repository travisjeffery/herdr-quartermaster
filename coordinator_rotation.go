package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// execRotation is the write-ahead record for a child transition. The owner
// commits it before EOF and keeps its lease across exit, start and reconcile.
// No successor sees a prompt until its identity and ready record are durable.
type execRotation struct {
	ID             string    `json:"id"`
	FromGeneration string    `json:"from_generation"`
	OldID          string    `json:"old_session_id"`
	OldFile        string    `json:"old_session_file"`
	NewID          string    `json:"new_session_id,omitempty"`
	Reason         string    `json:"reason"`
	Fresh          bool      `json:"fresh"`
	Result         string    `json:"result"`
	At             time.Time `json:"at"`
	Usage          execUsage `json:"usage"`
}
type execUsage struct {
	Tokens *int `json:"tokens"`
	Window int  `json:"contextWindow"`
}

var errExecRestart = errors.New("coordinator generation replacement requested")

var errExecUnsettled = errors.New("coordinator is not settled")

const execRotationCooldown = 5 * time.Minute

func rotationIntent(m coordinatorExecMeta, fresh bool, reason string, u execUsage) *execRotation {
	return &execRotation{ID: rpcID(), FromGeneration: m.Generation, OldID: m.SessionID, OldFile: m.SessionFile, Fresh: fresh, Reason: reason, Usage: u, At: time.Now().UTC(), Result: "pending"}
}

// coordinatorSavedSessionUnused reports whether the recorded session
// provably never took a turn: no settled turn followed its creation, by
// its ready fresh rotation record or by the timestamp pi encoded in its
// filename (which covers a fresh start stopped before any turn).
func coordinatorSavedSessionUnused(m coordinatorExecMeta) bool {
	if m.SessionID == "" || m.SessionFile == "" {
		return false
	}
	if r := m.Rotation; r != nil && r.NewID == m.SessionID {
		return r.Fresh && r.Result == "ready" && !m.LastTurnAt.After(r.At)
	}
	if m.LastTurnAt.IsZero() {
		return true
	}
	created := piSessionFileCreated(m.SessionFile)
	return !created.IsZero() && !m.LastTurnAt.After(created)
}

// Called only with the lease and after proving the old child no longer owns
// the session. Interrupted transitions reuse their recorded source. A failed
// launch consumes the attempt; only an explicit matching retry may reset it.
func prepareExecGeneration(m *coordinatorExecMeta, opts *coordinatorExecOptions) error {
	if m.Phase == execPhaseStarting && m.ChildPID == 0 && m.Generation != "" {
		return errors.New("previous owner disappeared during child launch; cannot prove child ownership")
	}
	r := m.Rotation
	if opts.ExpectedGeneration != "" {
		if opts.ExpectedGeneration != m.Generation || m.SessionID == "" || m.SessionFile == "" {
			return errors.New("no matching recorded session to restart")
		}
		if r != nil && r.Result != "ready" && r.Result != "failed" && opts.FreshSession != r.Fresh {
			return errors.New("unfinished restart has a different mode; inspect status before retrying")
		}
		r = rotationIntent(*m, opts.FreshSession, "manual", execUsage{})
		m.Rotation = r
		m.RotationHold = ""
		m.AutoSince = r.At
	} else if r != nil && (r.Result == "failed" || r.Result == "starting") {
		return errors.New("previous session startup failed or was interrupted; inspect status and explicitly retry coordinator restart")
	}
	if r != nil && (r.Result == "pending" || r.Result == "starting") {
		next := *r
		next.Result = "starting"
		m.Rotation = &next
		opts.FreshSession = r.Fresh
		m.SessionID, m.SessionFile = r.OldID, r.OldFile
	}
	return nil
}

// The lease is still held. Do not overwrite a successor that already became
// ready and subsequently exited independently of the rotation.
func recordExecStartFailure(r *execRotation, cause error) {
	m, err := loadCoordinatorExecMeta()
	if err != nil || m.Rotation == nil || m.Rotation.ID != r.ID || m.Rotation.Result == "ready" {
		return
	}
	m.SessionID, m.SessionFile = r.OldID, r.OldFile
	m.Rotation.Result = "failed"
	m.Phase, m.Error = execPhaseFailed, cause.Error()
	_ = saveCoordinatorExecMeta(m)
	if f, e := openCoordinatorExecTranscript(); e == nil {
		defer f.Close()
		_ = writeRotationAudit(f, m)
	}
}

func (s *coordinatorExec) readyGeneration() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta.Phase = execPhaseIdle
	s.phaseLocked()
	if r := s.meta.Rotation; r != nil && r.Result == "starting" {
		next := *r
		next.Result = "ready"
		next.NewID = s.meta.SessionID
		s.meta.Rotation = &next
		if err := s.auditRotationLocked(); err != nil {
			return err
		}
	}
	return s.saveLocked()
}
func (s *coordinatorExec) auditRotationLocked() error {
	return writeRotationAudit(s.transcript, s.meta)
}
func writeRotationAudit(w io.Writer, m coordinatorExecMeta) error {
	return json.NewEncoder(w).Encode(map[string]any{"type": "quartermaster_rotation", "rotation": m.Rotation, "hold": m.RotationHold})
}

func (s *coordinatorExec) settledLocked() bool {
	return !s.stopping && !s.busy && s.inflight == "" && s.dialogs == 0 && len(s.activeTools) == 0 && !s.compacting && s.meta.Phase == execPhaseIdle
}

// admission excludes all writers of prompt intents, including the unlocked
// store reads in pump. Enqueue can still durably record work for the winner.
func (s *coordinatorExec) beginRotation(generation string, fresh bool, reason string, usage execUsage, sampledTurn int64) error {
	s.mu.Lock()
	if generation == "" || generation != s.meta.Generation || !s.settledLocked() || (sampledTurn >= 0 && s.settled != sampledTurn) {
		s.mu.Unlock()
		return fmt.Errorf("%w or generation changed", errExecUnsettled)
	}
	activity := s.activity
	s.mu.Unlock()
	rec, err := s.proc.call("rotate-state-"+rpcID(), "get_state", nil, 2*time.Second)
	if err != nil {
		return err
	}
	var state struct {
		SessionID   string `json:"sessionId"`
		SessionFile string `json:"sessionFile"`
		Streaming   *bool  `json:"isStreaming"`
		Compacting  *bool  `json:"isCompacting"`
		Pending     *int   `json:"pendingMessageCount"`
	}
	if err = json.Unmarshal(rec.Data, &state); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.meta.SessionID != state.SessionID || s.meta.SessionFile != state.SessionFile || state.Streaming == nil || state.Compacting == nil || state.Pending == nil || *state.Pending < 0 {
		return errors.New("pi did not confirm a settled matching session with an empty queue")
	}
	if !s.settledLocked() || s.activity != activity || *state.Streaming || *state.Compacting || *state.Pending != 0 {
		return errExecUnsettled
	}
	if !fresh {
		if _, err = os.Stat(state.SessionFile); err != nil {
			return fmt.Errorf("saved session unavailable; old session not stopped: %w", err)
		}
	}
	prev := s.meta
	s.meta.Rotation = rotationIntent(prev, fresh, reason, usage)
	s.meta.Phase = execPhaseStopping
	s.meta.RotationHold = ""
	// A manual resume must not immediately turn into an automatic fresh start.
	s.meta.AutoSince = s.meta.Rotation.At
	if err = s.auditRotationLocked(); err == nil {
		err = s.saveLocked()
	}
	if err != nil {
		s.meta = prev
		return err
	}
	s.stopping, s.restart = true, true
	s.stopOnce.Do(func() { close(s.stop) })
	return nil
}

// Only typed overflow evidence from the current assistant/compaction counts.
// Provider/auth/rate errors do not signal context pressure. A later successful
// retry/compaction supersedes the earlier error before agent_settled.
func (s *coordinatorExec) observeRotationLocked(raw []byte, rec rpcRecord) {
	switch rec.Type {
	case "tool_execution_start", "tool_execution_end":
		var e struct {
			ToolCallID string `json:"toolCallId"`
		}
		_ = json.Unmarshal(raw, &e)
		s.activity++
		if rec.Type == "tool_execution_start" {
			if s.activeTools == nil {
				s.activeTools = make(map[string]bool)
			}
			s.activeTools[e.ToolCallID] = true
		} else if e.ToolCallID != "" {
			delete(s.activeTools, e.ToolCallID)
			s.signal()
		}
	case "compaction_start":
		s.activity++
		s.compacting = true
	case "queue_update", "agent_settled", "extension_ui_request":
		s.activity++
	case "agent_start":
		s.activity++
		s.healthyTurn = false
		s.overflow = false
	case "message_end":
		var m struct{ Role, StopReason, ErrorMessage string }
		if json.Unmarshal(rec.Message, &m) != nil || m.Role != "assistant" {
			return
		}
		msg := strings.ToLower(m.ErrorMessage)
		s.healthyTurn = m.StopReason == "stop"
		s.overflow = m.StopReason == "error" && (strings.Contains(msg, "context_length_exceeded") || strings.Contains(msg, "maximum context length") || strings.Contains(msg, "context window exceeded"))
	case "compaction_end":
		s.activity++
		s.compacting = false
		s.lastSample = -1
		// The summary may not keep the preferences block: send it in full
		// on the next wake.
		s.prefsInContext = ""
		s.signal()
		var e struct {
			Reason, ErrorMessage string
			Aborted, WillRetry   bool
		}
		if json.Unmarshal(raw, &e) == nil && e.Reason == "overflow" {
			s.overflow = !e.WillRetry && !e.Aborted && e.ErrorMessage != ""
		}
	}
}

// Query Pi only at delivery boundaries or a newly settled turn. Never sample
// cumulative usage, reuse another session's sample, or wake the model to poll.
func (s *coordinatorExec) rotationBoundary(prompt string) bool {
	if s.maybeRotateDisposableMain() {
		return true
	}
	s.mu.Lock()
	if !s.settledLocked() || s.meta.RotationHold != "" {
		s.mu.Unlock()
		return true
	}
	if prompt == "" && s.lastSample == s.settled && s.deferredReason == "" {
		s.mu.Unlock()
		return false
	}
	s.lastSample = s.settled
	epoch := s.settled
	gen, sid, file := s.meta.Generation, s.meta.SessionID, s.meta.SessionFile
	overflow, healthy := s.overflow, s.healthyTurn
	s.mu.Unlock()
	u := s.contextUsage(sid, file)
	high, low := u.pressure(len(prompt), s.opts.Headroom)
	reason := ""
	switch {
	case overflow:
		reason = "overflow"
	case high:
		reason = "high_water"
	}
	s.mu.Lock()
	if !s.settledLocked() || s.settled != epoch {
		s.mu.Unlock()
		return true
	}
	if s.deferredReason != "" {
		reason, u = s.deferredReason, s.deferredUsage
	}
	if reason == "" && u.Tokens != nil && s.compactor.due(*u.Tokens, time.Now()) {
		s.startCompactLocked(time.Now())
		s.mu.Unlock()
		return true
	}
	if reason == "" {
		if low && healthy && !s.meta.AutoSince.IsZero() && time.Since(s.meta.AutoSince) >= execRotationCooldown {
			s.meta.AutoSince = time.Time{}
			_ = s.saveLocked()
		}
		s.mu.Unlock()
		return false
	}
	spent := !s.meta.AutoSince.IsZero()
	s.mu.Unlock()
	var err error
	if spent {
		err = errors.New("automatic fresh recovery already used; inspect the request and provider before manual restart")
	} else {
		err = s.beginRotation(gen, true, reason, u, epoch)
	}
	if err != nil {
		s.mu.Lock()
		if errors.Is(err, errExecUnsettled) {
			s.deferredReason, s.deferredUsage = reason, u
			s.retrySoon() // read-only fallback if Pi's queue just drained
		} else if s.settledLocked() {
			s.meta.RotationHold = reason + ": " + err.Error()
			_ = s.auditRotationLocked()
			_ = s.saveLocked()
		}
		s.mu.Unlock()
	}
	return true
}

// get_session_stats.contextUsage uses Pi's effective routed model window. The
// lifetime totals in the same response measure spend, not available context.
func (s *coordinatorExec) contextUsage(id, file string) execUsage {
	u, _ := piContextTokens(s.proc, id, file)
	return u
}

// startCompactLocked asks pi to compact in the background. It marks the
// session compacting first, so nothing is sent until pi finishes; the
// compaction_end event (or the call's return) releases it.
func (s *coordinatorExec) startCompactLocked(now time.Time) {
	s.compacting = true
	s.compactor.lastAt = now
	p := s.proc
	go func() {
		after, err := requestPiCompact(p, piCompactTimeout, coordinatorCompactInstructions)
		s.mu.Lock()
		if err == nil {
			s.compactor.lastAfter = after
		}
		if s.proc == p {
			s.compacting = false
		}
		s.mu.Unlock()
		s.signal()
	}()
}

func (u execUsage) pressure(promptBytes, reserve int) (high, low bool) {
	if u.Window <= 0 || u.Tokens == nil || *u.Tokens < 0 {
		return false, false
	}
	if reserve <= 0 {
		reserve = min(8192, max(1, u.Window/5))
	}
	// Keep meaningful headroom when a route switches to a smaller model. One
	// byte per token conservatively budgets the complete next prompt; do not
	// rotate just because one request cannot fit even in an empty session.
	threshold := u.Window - min(reserve, u.Window/2)
	if promptBytes < threshold {
		threshold -= promptBytes
	}
	return *u.Tokens >= threshold, *u.Tokens < threshold/2
}

func restartCoordinatorCmd(cfg Config, args []string, out io.Writer) error {
	fresh := len(args) == 1 && args[0] == "--fresh"
	if len(args) > 0 && !fresh {
		return errors.New("usage: quartermaster coordinator restart [--fresh]")
	}
	if !cfg.Delegated() || cfg.execBackend() != rpcBackend {
		return errors.New("restart requires delegated pi-rpc")
	}
	if os.Getenv(layerEnv) == layerExec || os.Getenv("QUARTERMASTER_COORDINATOR_LAYER") == layerExec {
		return errors.New("restart is an operator control, not a Layer 2 command")
	}
	st, err := coordinatorExecStatusNow()
	if err != nil {
		return err
	}
	if st.Generation == "" || st.SessionID == "" {
		return errors.New("no restart-capable recorded coordinator session")
	}
	original := st.Generation
	if st.Alive {
		r, err := coordinatorExecCall(coordinatorExecRequest{Op: "restart", Generation: original, Fresh: fresh})
		if err != nil {
			return err
		}
		if r.Status == nil || r.Status.Rotation == nil {
			return errors.New("restart was not acknowledged; inspect status")
		}
	} else {
		mode := "resume"
		if fresh {
			mode = "fresh"
		}
		st, err = startCoordinatorExec(append(coordinatorExecServeArgv(), mode, original), coordinatorExecStartWait)
		if err != nil {
			return err
		}
	}
	for end := time.Now().Add(coordinatorExecStartWait); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		st, err = coordinatorExecStatusNow()
		if err != nil {
			return err
		}
		r := st.Rotation
		if st.Alive && r != nil && r.Result == "ready" && r.FromGeneration == original && r.Fresh == fresh && r.NewID == st.SessionID {
			fmt.Fprintf(out, "ready: %s -> %s (%s)\n", r.OldID, r.NewID, st.Phase)
			return nil
		}
		if st.Phase == execPhaseFailed {
			return fmt.Errorf("coordinator restart failed: %s", st.Error)
		}
	}
	return errors.New("restart readiness not confirmed; inspect coordinator status before retrying")
}
