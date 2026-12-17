package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	execDisposableReason       = "disposable"
	disposableMainMaxRetries   = 3
	disposableMainRetryBackoff = 10 * time.Second
)

func (s *coordinatorExec) disposableMainOn() bool {
	return s.opts.DisposableMain && s.opts.TaskCoordinators > 0
}

type disposableMainState struct {
	SessionID   string `json:"sessionId"`
	SessionFile string `json:"sessionFile"`
	Streaming   *bool  `json:"isStreaming"`
	Compacting  *bool  `json:"isCompacting"`
	Pending     *int   `json:"pendingMessageCount"`
}

func disposableGetState(p *rpcProcess) (disposableMainState, error) {
	rec, err := p.call("disposable-state-"+rpcID(), "get_state", nil, 2*time.Second)
	if err != nil {
		return disposableMainState{}, err
	}
	var st disposableMainState
	if err := json.Unmarshal(rec.Data, &st); err != nil {
		return disposableMainState{}, err
	}
	if st.SessionID == "" || st.SessionFile == "" || st.Streaming == nil || st.Compacting == nil || st.Pending == nil || *st.Pending < 0 {
		return disposableMainState{}, errors.New("pi did not confirm its session state")
	}
	return st, nil
}

// disposableMainHandoff returns main-owned delegations that the ending turn
// accepted but did not park or finish. A fresh session gets them again only
// as the ordinary by-reference recovery notice; their original prompt is
// never reissued.
func disposableMainHandoff(oldFile string) ([]Delegation, error) {
	entries, err := os.ReadDir(coordinatorExecRequestsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Delegation
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if filepath.Base(id) != id {
			continue
		}
		r, err := loadCoordinatorExecReceipt(id)
		if err != nil || r.Lane != "" || r.SessionFile != oldFile || (r.State != execReceiptIntent && r.State != execReceiptAccepted) {
			continue
		}
		d, err := GetDelegation(id)
		if errors.Is(err, errDelegationNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if d.Terminal || d.State == DelegationParked {
			continue
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b Delegation) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (s *coordinatorExec) disposableFail(epoch int64, oldID, oldFile string, prevRotation *execRotation, prevAuto time.Time, cause error, suppress bool) {
	s.mu.Lock()
	s.disposableRotating = false
	if s.meta.SessionID == oldID && s.meta.SessionFile == oldFile {
		s.meta.Rotation, s.meta.AutoSince = prevRotation, prevAuto
	}
	s.meta.Error = "disposable main session: " + cause.Error()
	if suppress {
		s.disposableTurns = epoch
		s.disposableRetries = 0
		s.disposableRetryAt = time.Time{}
	} else {
		s.disposableRetries++
		if s.disposableRetries >= disposableMainMaxRetries {
			s.disposableTurns = epoch
			s.disposableRetries = 0
			s.disposableRetryAt = time.Time{}
		} else {
			s.disposableRetryAt = time.Now().Add(disposableMainRetryBackoff)
			s.wakeAtLocked(s.disposableRetryAt)
		}
	}
	_ = s.saveLocked()
	s.mu.Unlock()
	s.signal()
}

func (s *coordinatorExec) disposableHold(oldID, oldFile string, cause error) {
	s.mu.Lock()
	s.disposableRotating = false
	s.meta.RotationHold = "disposable main session outcome is unknown; restart the coordinator: " + cause.Error()
	s.meta.Error = s.meta.RotationHold
	_ = s.auditRotationLocked()
	_ = s.saveLocked()
	s.mu.Unlock()
	s.signal()
}

// maybeRotateDisposableMain switches Pi to a fresh session in the same child
// after a settled main turn. The caller holds admission, so no other main
// prompt can interleave; separate lane children keep running. It reports
// whether the prospective prompt must be held for a later delivery pass.
func (s *coordinatorExec) maybeRotateDisposableMain() bool {
	s.mu.Lock()
	if !s.disposableMainOn() || s.stopping || s.disposableRotating || s.meta.RotationHold != "" || !s.settledLocked() || s.settled <= s.disposableTurns {
		s.mu.Unlock()
		return false
	}
	if !s.disposableRetryAt.IsZero() && time.Now().Before(s.disposableRetryAt) {
		s.wakeAtLocked(s.disposableRetryAt)
		s.mu.Unlock()
		return true
	}
	epoch, activity, p := s.settled, s.activity, s.proc
	oldID, oldFile, generation := s.meta.SessionID, s.meta.SessionFile, s.meta.Generation
	prevRotation, prevAuto := s.meta.Rotation, s.meta.AutoSince
	if p == nil || oldID == "" || oldFile == "" {
		s.mu.Unlock()
		return false
	}
	s.disposableRotating = true
	s.mu.Unlock()

	handoff, err := disposableMainHandoff(oldFile)
	if err != nil {
		s.disposableFail(epoch, oldID, oldFile, prevRotation, prevAuto, fmt.Errorf("collect open main delegations: %w", err), false)
		return true
	}
	state, err := disposableGetState(p)
	if err != nil {
		s.disposableFail(epoch, oldID, oldFile, prevRotation, prevAuto, err, false)
		return true
	}
	s.mu.Lock()
	settled := s.proc == p && s.settled == epoch && s.activity == activity && s.settledLocked() &&
		s.meta.SessionID == oldID && s.meta.SessionFile == oldFile && s.meta.Generation == generation
	s.mu.Unlock()
	if !settled || state.SessionID != oldID || state.SessionFile != oldFile || *state.Streaming || *state.Compacting || *state.Pending != 0 {
		s.disposableFail(epoch, oldID, oldFile, prevRotation, prevAuto, errExecUnsettled, false)
		return true
	}

	usage, _ := piContextTokens(p, oldID, oldFile)
	s.mu.Lock()
	if s.proc != p || s.settled != epoch || s.activity != activity || !s.settledLocked() {
		s.mu.Unlock()
		s.disposableFail(epoch, oldID, oldFile, prevRotation, prevAuto, errExecUnsettled, false)
		return true
	}
	prev := s.meta
	s.meta.Rotation = rotationIntent(prev, true, execDisposableReason, usage)
	s.meta.AutoSince = s.meta.Rotation.At
	s.meta.RotationHold = ""
	// auditRotationLocked only appends the audit record; the save below is
	// the durable intent a replacement generation can resume if this
	// process dies while Pi is switching sessions.
	if err := s.auditRotationLocked(); err == nil {
		err = s.saveLocked()
	}
	intentID := ""
	if s.meta.Rotation != nil {
		intentID = s.meta.Rotation.ID
	}
	if err != nil {
		s.meta = prev
		s.mu.Unlock()
		s.disposableFail(epoch, oldID, oldFile, prevRotation, prevAuto, fmt.Errorf("record rotation: %w", err), false)
		return true
	}
	s.mu.Unlock()

	rec, switchErr := p.call("disposable-new-"+rpcID(), "new_session", nil, s.opts.StartTimeout)
	if switchErr == nil {
		var out struct {
			Cancelled bool `json:"cancelled"`
		}
		if err := json.Unmarshal(rec.Data, &out); err != nil {
			switchErr = err
		} else if out.Cancelled {
			s.disposableFail(epoch, oldID, oldFile, prevRotation, prevAuto, errors.New("pi cancelled the new session"), true)
			return true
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
		if switchErr != nil {
			s.disposableHold(oldID, oldFile, fmt.Errorf("%v; confirm new session: %v", switchErr, stateErr))
			return true
		}
		s.disposableHold(oldID, oldFile, fmt.Errorf("confirm new session: %v", stateErr))
		return true
	}
	if next.SessionID == oldID && next.SessionFile == oldFile {
		if switchErr == nil {
			switchErr = errors.New("pi kept the old session after new_session")
		}
		s.disposableFail(epoch, oldID, oldFile, prevRotation, prevAuto, switchErr, false)
		return true
	}
	if next.SessionID == oldID || next.SessionFile == oldFile {
		s.disposableHold(oldID, oldFile, errors.New("pi reported a partially changed session identity"))
		return true
	}
	// Pi writes a session file at its first entry, so the new session's
	// file normally does not exist yet; get_state's changed identity is
	// the proof. Only a different stat failure is unknown.
	if _, err := os.Stat(next.SessionFile); err != nil && !os.IsNotExist(err) {
		s.disposableHold(oldID, oldFile, fmt.Errorf("new session file unavailable: %w", err))
		return true
	}
	if *next.Streaming || *next.Compacting || *next.Pending != 0 {
		s.disposableHold(oldID, oldFile, errors.New("new session is not settled"))
		return true
	}

	s.mu.Lock()
	if s.proc != p || s.settled != epoch || !s.settledLocked() || s.meta.Rotation == nil || s.meta.Rotation.ID != intentID {
		s.mu.Unlock()
		s.disposableHold(oldID, oldFile, errors.New("coordinator changed while the new session started"))
		return true
	}
	rot := *s.meta.Rotation
	rot.NewID, rot.Result, rot.At = next.SessionID, "ready", time.Now().UTC()
	s.meta.Rotation = &rot
	s.meta.SessionID, s.meta.SessionFile = next.SessionID, next.SessionFile
	s.meta.AutoSince = rot.At
	if strings.HasPrefix(s.meta.Error, "disposable main session:") {
		s.meta.Error = ""
	}
	seen := make(map[string]bool, len(s.recovery))
	for _, d := range s.recovery {
		seen[d.ID] = true
	}
	for _, d := range handoff {
		if !seen[d.ID] {
			s.recovery = append(s.recovery, d)
			seen[d.ID] = true
		}
	}
	s.prefsInContext = ""
	s.compactor = piCompactor{budget: s.opts.CompactAt}
	s.lastSample = -1
	s.healthyTurn, s.overflow = false, false
	s.deferredReason, s.deferredUsage = "", execUsage{}
	s.disposableTurns = epoch
	s.disposableRetries = 0
	s.disposableRetryAt = time.Time{}
	s.disposableRotating = false
	if err := s.auditRotationLocked(); err == nil {
		err = s.saveLocked()
	}
	s.mu.Unlock()
	if err != nil {
		s.disposableHold(oldID, oldFile, fmt.Errorf("record new session: %w", err))
		return true
	}
	s.signal()
	return true
}
