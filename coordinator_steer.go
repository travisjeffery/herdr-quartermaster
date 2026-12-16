package main

import (
	"encoding/json"
	"strings"
	"time"
)

// An inbox update that arrives while the background coordinator is in a
// turn (often a long delegation) used to wait for the whole turn to settle.
// The supervisor now steers it into the running turn: pi delivers a steer
// after the current tool calls, before its next model call, so the update
// costs no model call of its own and reaches the coordinator in seconds.
//
// pi only queues a steer; it never starts a run. So a steer is confirmed
// delivered when pi's queue_update shows it has left the steering queue (pi
// removes it as it becomes the turn's next user message). If the turn
// settles first, the supervisor takes it back with clear_queue and the
// cursor is delivered as an ordinary inbox wake instead. One steer is in
// flight at a time; updates arriving meanwhile go in the next one.

// execSteer is the inbox update steered into the running turn.
type execSteer struct {
	through string // inbox cursor the steer covers; "" when none
	key     string // the steer's first line, how it is found in pi's queue
	seen    bool   // pi's steering queue has listed it
	// reconciling: clear_queue is taking it back, so the queue emptying is
	// not a delivery.
	reconciling bool
	skipped     string // cursor with nothing to list, left for the settled wake
}

// steerReadyLocked reports whether an inbox update can be steered now: a
// turn is running with its prompt accepted, nothing is blocking pi's next
// model call on the operator, and no steer is already in flight.
func (s *coordinatorExec) steerReadyLocked(now time.Time) bool {
	return s.opts.SteerInbox && s.proc != nil && s.busy && !s.stopping && !s.compacting &&
		s.dialogs == 0 && s.inflight == "" && s.meta.RotationHold == "" &&
		s.steer.through == "" && s.inboxPending > s.meta.InboxThrough &&
		s.inboxPending != s.steer.skipped && !now.Before(s.inboxHold)
}

// steerInbox steers the pending inbox update into the running turn.
func (s *coordinatorExec) steerInbox() {
	s.mu.Lock()
	if !s.steerReadyLocked(time.Now()) {
		s.mu.Unlock()
		return
	}
	through, from, prefs, p := s.inboxPending, s.meta.InboxThrough, s.lastPrefs, s.proc
	s.mu.Unlock()

	text, routedOnly := s.inboxWake(from, through, prefs)
	s.mu.Lock()
	if routedOnly {
		// Every new item went to a task coordinator: nothing to steer.
		if s.steerReadyLocked(time.Now()) && s.proc == p {
			s.inboxAnswerLocked(through, true, time.Now())
			_ = s.saveLocked()
		}
		s.mu.Unlock()
		return
	}
	if text == coordinatorExecInboxPrompt(through) {
		// Nothing to list: a bare "the inbox changed" is not worth
		// interrupting a turn for. The settled wake carries it.
		s.steer.skipped = through
		s.mu.Unlock()
		return
	}
	if !s.steerReadyLocked(time.Now()) || s.proc != p {
		s.mu.Unlock()
		return
	}
	key, _, _ := strings.Cut(text, "\n")
	s.steer = execSteer{through: through, key: key}
	s.mu.Unlock()

	_, err := p.call("steer-inbox-"+through, "steer", map[string]any{"message": text}, rpcCommandTimeout)
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steer.through == through && !s.steer.seen {
		// Refused or lost before pi queued it: the settled wake delivers it.
		s.steer = execSteer{}
		s.inboxRefusals++
		s.inboxHold = time.Now().Add(coordinatorExecBackoff(s.inboxRefusals))
	}
}

// observeSteerQueueLocked follows pi's steering queue for the steer in
// flight: listed means queued, gone after being listed means delivered.
func (s *coordinatorExec) observeSteerQueueLocked(raw []byte, now time.Time) {
	if s.steer.through == "" || s.steer.reconciling {
		return
	}
	var q struct {
		Steering []string `json:"steering"`
	}
	if json.Unmarshal(raw, &q) != nil {
		return
	}
	if steerListed(q.Steering, s.steer.key) {
		s.steer.seen = true
		return
	}
	if s.steer.seen {
		s.inboxAnswerLocked(s.steer.through, true, now)
		s.steer = execSteer{}
		_ = s.saveLocked()
		s.signal()
	}
}

// reconcileSteer settles a steer still unconfirmed when the turn ended. pi
// is idle, so its queue holds the steer only if no turn used it: take it
// back with clear_queue and leave the cursor pending for the ordinary inbox
// wake. Gone from the queue means it was delivered.
func (s *coordinatorExec) reconcileSteer() {
	s.mu.Lock()
	p, key := s.proc, s.steer.key
	s.steer.reconciling = true
	s.mu.Unlock()
	var cleared struct {
		Steering []string `json:"steering"`
	}
	rec, err := p.call("steer-clear-"+rpcID(), "clear_queue", nil, rpcCommandTimeout)
	if err == nil {
		err = json.Unmarshal(rec.Data, &cleared)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steer.key != key || s.steer.through == "" {
		return
	}
	if err == nil && !steerListed(cleared.Steering, key) {
		s.inboxAnswerLocked(s.steer.through, true, time.Now())
	}
	// Otherwise the cursor stays pending; at worst a steer delivered after
	// all repeats its items in the next wake, which is harmless.
	s.steer = execSteer{}
	_ = s.saveLocked()
}

func steerListed(queue []string, key string) bool {
	for _, m := range queue {
		if strings.HasPrefix(m, key) {
			return true
		}
	}
	return false
}
