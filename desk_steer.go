package main

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// A message the operator sends while the desk is in a turn is steered into
// that turn rather than held until it settles: pi delivers a steer after the
// current tool calls, before its next model call, so a correction or a
// related follow-up reaches the model in seconds and costs no turn of its
// own. A message sent with mode "queue" (`/queue` in attach) waits for the
// turn to end as before, and so does one starting with "/", which pi would
// expand into different text.
//
// pi only queues a steer; it never starts a run. A steer counts as delivered
// once pi's queue_update shows it has left the steering queue, which pi does
// as the steer becomes the turn's next user message; the input then
// completes with that turn. If the turn settles first, the daemon takes the
// steer back with clear_queue and sends it as an ordinary prompt.

// deskInputModeQueue holds a message until the running turn settles.
const deskInputModeQueue = "queue"

// deskSteer is the input steered into the running turn and not yet seen
// delivered. One is in flight at a time.
type deskSteer struct {
	inputID     string
	text        string
	seen        bool // pi's steering queue has listed it
	reconciling bool // clear_queue is taking it back
}

// steerCandidateLocked returns the first queued input that can be steered
// into the running turn now, or "".
func (s *deskDaemon) steerCandidateLocked() string {
	if !s.opts.SteerInput || s.proc == nil || s.stopping || s.rotating || s.compacting ||
		s.dialogs != 0 || s.inflightInputID != "" || s.activeInputID == "" || s.steer.inputID != "" {
		return ""
	}
	for _, id := range s.inputQueue {
		if s.inputModes[id] != deskInputModeQueue {
			return id
		}
	}
	return ""
}

// steerInput steers the queued input id into the running turn. It reports
// whether the pump should keep going.
func (s *deskDaemon) steerInput(id string) bool {
	s.inputMu.Lock()
	rec, err := loadDeskInput(id)
	if err != nil || rec.State != DeskInputAdmitted {
		s.mu.Lock()
		s.inputQueue = slices.DeleteFunc(s.inputQueue, func(q string) bool { return q == id })
		s.mu.Unlock()
		s.inputMu.Unlock()
		return true
	}
	message := rec.modelText()
	if strings.HasPrefix(strings.TrimSpace(message), "/") {
		s.mu.Lock()
		s.inputModes[id] = deskInputModeQueue
		s.mu.Unlock()
		s.inputMu.Unlock()
		return true
	}
	var images []deskRPCImageContent
	if len(rec.Attachments) > 0 {
		if images, err = loadDeskAttachmentsForRPC(rec.Attachments); err != nil {
			// Leave it for the ordinary dispatch, which reports the failure.
			s.mu.Lock()
			s.inputModes[id] = deskInputModeQueue
			s.mu.Unlock()
			s.inputMu.Unlock()
			return true
		}
	}

	s.mu.Lock()
	if s.steerCandidateLocked() == "" || !slices.Contains(s.inputQueue, id) {
		s.mu.Unlock()
		s.inputMu.Unlock()
		return false
	}
	now := time.Now().UTC()
	reqID := "desk-steer-" + id
	rec.State = DeskInputInFlight
	rec.Generation, rec.SessionID, rec.SessionFile = s.meta.Generation, s.meta.SessionID, s.meta.SessionFile
	rec.RPCRequestID = reqID
	rec.SentAt, rec.UpdatedAt = now, now
	if err := saveDeskInput(rec); err != nil {
		s.meta.Error = "save steered input " + id + ": " + err.Error()
		_ = s.saveLocked()
		s.mu.Unlock()
		s.inputMu.Unlock()
		return false
	}
	s.inputQueue = slices.DeleteFunc(s.inputQueue, func(q string) bool { return q == id })
	s.steer = deskSteer{inputID: id, text: message}
	p, turnID := s.proc, s.activeTurnID
	s.mu.Unlock()
	_, _ = s.stream.Append(DeskUIEvent{
		Kind:        DeskUIEventInputState,
		Generation:  rec.Generation,
		SessionID:   rec.SessionID,
		TurnID:      turnID,
		InputID:     rec.InputID,
		ClientID:    rec.ClientID,
		InputState:  DeskInputInFlight,
		PayloadHash: rec.PayloadSHA256,
		Notice:      "added to the current turn",
	})
	s.inputMu.Unlock()

	fields := map[string]any{"message": message}
	if len(images) > 0 {
		fields["images"] = images
	}
	resp, err := p.call(reqID, "steer", fields, rpcCommandTimeout)
	var disp struct {
		Disposition string `json:"disposition"`
	}
	if err == nil {
		_ = json.Unmarshal(resp.Data, &disp)
	}

	s.inputMu.Lock()
	defer s.inputMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steer.inputID != id {
		return false
	}
	switch {
	case err == nil && disp.Disposition == "handled":
		// An input handler consumed it; there is nothing left to deliver.
		s.steer = deskSteer{}
		s.completeInputLocked(id, turnID, time.Now().UTC())
	case err != nil && !s.steer.seen:
		// Refused or lost before pi queued it: send it as a prompt once
		// the turn settles.
		s.steer = deskSteer{}
		s.requeueInputLocked(id, true)
	}
	s.signal()
	return false
}

// requeueInputLocked returns a steered input to the head of the queue as an
// admitted input; queue keeps it from being steered again.
func (s *deskDaemon) requeueInputLocked(id string, queue bool) {
	rec, err := loadDeskInput(id)
	if err != nil {
		return
	}
	rec.State = DeskInputAdmitted
	rec.RPCRequestID = ""
	rec.UpdatedAt = time.Now().UTC()
	if saveDeskInput(rec) != nil {
		return
	}
	if queue {
		s.inputModes[id] = deskInputModeQueue
	}
	if !slices.Contains(s.inputQueue, id) {
		s.inputQueue = append([]string{id}, s.inputQueue...)
	}
	_, _ = s.stream.Append(DeskUIEvent{
		Kind:        DeskUIEventInputState,
		Generation:  s.meta.Generation,
		SessionID:   s.meta.SessionID,
		InputID:     rec.InputID,
		ClientID:    rec.ClientID,
		InputState:  DeskInputAdmitted,
		PayloadHash: rec.PayloadSHA256,
		Notice:      "the turn ended first; sending it as a new turn",
	})
}

// observeSteerQueueLocked follows pi's steering queue for the steer in
// flight. Gone after being listed means pi made it the turn's next user
// message: it is accepted into the running turn and completes with it.
func (s *deskDaemon) observeSteerQueueLocked(raw []byte, now time.Time) {
	if s.steer.inputID == "" || s.steer.reconciling {
		return
	}
	var q struct {
		Steering []string `json:"steering"`
	}
	if json.Unmarshal(raw, &q) != nil {
		return
	}
	if slices.Contains(q.Steering, s.steer.text) {
		s.steer.seen = true
		return
	}
	if !s.steer.seen {
		return
	}
	id := s.steer.inputID
	s.steer = deskSteer{}
	if rec, err := loadDeskInput(id); err == nil && rec.State == DeskInputInFlight {
		rec.State, rec.AcceptedAt, rec.UpdatedAt = DeskInputAccepted, now, now
		rec.TurnID = s.activeTurnID
		if saveDeskInput(rec) == nil {
			_, _ = s.stream.Append(DeskUIEvent{
				Kind:        DeskUIEventInputState,
				Generation:  s.meta.Generation,
				SessionID:   s.meta.SessionID,
				TurnID:      s.activeTurnID,
				InputID:     rec.InputID,
				ClientID:    rec.ClientID,
				InputState:  DeskInputAccepted,
				PayloadHash: rec.PayloadSHA256,
			})
		}
	}
	s.steered = append(s.steered, id)
	s.signal()
}

// reconcileSteer settles a steer still unconfirmed when the turn ended. pi
// is idle, so its queue holds the steer only if no turn used it: take it
// back and send it as a prompt. Gone means it was delivered.
func (s *deskDaemon) reconcileSteer() {
	s.mu.Lock()
	p, id, text := s.proc, s.steer.inputID, s.steer.text
	s.steer.reconciling = true
	s.mu.Unlock()
	var cleared struct {
		Steering []string `json:"steering"`
	}
	rec, err := p.call("desk-steer-clear-"+rpcID(), "clear_queue", nil, rpcCommandTimeout)
	if err == nil {
		err = json.Unmarshal(rec.Data, &cleared)
	}
	s.inputMu.Lock()
	defer s.inputMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steer.inputID != id {
		return
	}
	s.steer = deskSteer{}
	now := time.Now().UTC()
	switch {
	case err == nil && slices.Contains(cleared.Steering, text):
		s.requeueInputLocked(id, true)
	case err == nil:
		s.completeInputLocked(id, "", now)
	default:
		// Unknown: never resend automatically.
		if r, lerr := loadDeskInput(id); lerr == nil && r.State == DeskInputInFlight {
			r.State, r.UncertainAt, r.UpdatedAt = DeskInputUncertain, now, now
			r.Error = "steer delivery unknown: " + err.Error()
			r.SessionConfirmed = deskSessionHasInput(r.SessionFile, r.modelText())
			_ = saveDeskInput(r)
		}
	}
	s.signal()
}

// abortTurn stops the running turn. pi waits for the session to go idle
// before answering.
func (s *deskDaemon) abortTurn() error {
	s.mu.Lock()
	p := s.proc
	s.mu.Unlock()
	if p == nil {
		return &DeskDaemonError{Code: DeskDaemonCodeUnavailable, Message: "desk pi is not running"}
	}
	_, err := p.call("desk-abort-"+rpcID(), "abort", nil, time.Minute)
	return err
}
