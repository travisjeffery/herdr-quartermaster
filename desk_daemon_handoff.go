package main

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Ending the desk turn at a delegation hand-off ([desk] end_turn_at_handoff,
// on by default with the daemon).
//
// A delegated prompt used to hold its desk turn open in `desk ask --wait`
// while Layer 2 worked, and the operator's next prompts queued behind it.
// With this on, the desk guide has the desk run `desk ask` without --wait,
// tell the operator the work is delegated, and end its turn. The daemon
// notes each delegation a turn handed off, from the line `desk ask` prints,
// with the operator's request. When the delegation parks or finishes, the
// daemon admits an automated input carrying that request and the result as
// `desk wait` prints it, so the new turn answers what was asked. Nothing
// waits inside a turn, so prompts sent meanwhile run at once.
//
// A finished delegation reaches the daemon as a desk wake, which looks at
// the pending hand-offs at once. A parked one has no desk event, so they
// are also looked at every HandoffPoll. Hand-offs live in
// <state>/desk/daemon/handoffs.json (0600), so a restart keeps them. A result
// input's id comes from the delegation and the state it reached, so a
// restart between admitting it and recording that never admits it twice.

const (
	deskHandoffResultTag = "[quartermaster.delegation-result]"
	deskHandoffClientID  = "quartermaster-handoff"
	deskHandoffPoll      = 15 * time.Second
	// deskHandoffPendingMax bounds the hand-offs followed at once, dropping
	// the oldest; deskHandoffMaxAge drops one whose delegation never parks
	// or finishes.
	deskHandoffPendingMax = 32
	deskHandoffMaxAge     = 7 * 24 * time.Hour
	// deskHandoffAnsweredMax is how many result inputs remember the request
	// they carry, so a result turn that hands off again carries the
	// operator's request, not the automated prompt.
	deskHandoffAnsweredMax = 16
	// deskHandoffResultMax bounds the rendered result in the prompt.
	deskHandoffResultMax = 16 << 10
)

// deskHandoffLineRE matches the line `desk ask` prints without --wait
// (coordinatorAskCmd). The --wait form prints "waiting up to" instead, and
// its own turn answers with the result.
var deskHandoffLineRE = regexp.MustCompile("(?m)^delegated ([A-Za-z0-9][A-Za-z0-9._-]*) to [^\n]*; follow it with `quartermaster [a-z]+ status`")

// deskHandoff is one delegation a desk turn handed off, with the operator's
// request it serves.
type deskHandoff struct {
	Delegation string    `json:"delegation"`
	Request    string    `json:"request,omitempty"`
	Images     int       `json:"images,omitempty"`
	At         time.Time `json:"at,omitzero"` // when the operator asked
	HandedAt   time.Time `json:"handed_at"`
	// Parked is the parked transition whose result input was admitted, so
	// a delegation that parks again after resuming brings another.
	Parked time.Time `json:"parked,omitzero"`
}

// deskHandoffAnswer remembers the request a result input carries.
type deskHandoffAnswer struct {
	Input   string    `json:"input"`
	Request string    `json:"request,omitempty"`
	Images  int       `json:"images,omitempty"`
	At      time.Time `json:"at,omitzero"`
}

type deskHandoffFile struct {
	Pending  []deskHandoff       `json:"pending"`
	Answered []deskHandoffAnswer `json:"answered,omitempty"`
}

// deskHandoffs is the daemon's hand-off state, guarded by s.mu but for
// kick, which never changes.
type deskHandoffs struct {
	file deskHandoffFile
	turn []string      // delegations handed off in the running turn
	kick chan struct{} // wakes watchHandoffs
}

func deskDaemonHandoffsPath() string { return filepath.Join(deskDaemonDir(), "handoffs.json") }

// loadHandoffs reads the pending hand-offs at start. Losing them costs their
// result turns, not the desk: the results still reach the desk view.
func (s *deskDaemon) loadHandoffs() {
	var f deskHandoffFile
	err := rpcLoad(deskDaemonHandoffsPath(), &f)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.meta.Error = "read desk hand-offs: " + err.Error()
		}
		return
	}
	s.handoff.file = f
}

// saveHandoffsLocked persists the hand-offs. Caller holds mu.
func (s *deskDaemon) saveHandoffsLocked() {
	if err := rpcSave(deskDaemonHandoffsPath(), s.handoff.file); err != nil {
		s.meta.Error = "save desk hand-offs: " + err.Error()
	}
}

func (s *deskDaemon) kickHandoffs() {
	select {
	case s.handoff.kick <- struct{}{}:
	default:
	}
}

// deskHandoffIDs returns the delegations a tool's output says were handed
// off without a wait.
func deskHandoffIDs(output string) []string {
	var ids []string
	for _, m := range deskHandoffLineRE.FindAllStringSubmatch(output, -1) {
		ids = append(ids, m[1])
	}
	return ids
}

// noteHandoffOutputLocked notes the delegations a tool call in the running
// turn handed off. Caller holds mu.
func (s *deskDaemon) noteHandoffOutputLocked(output string) {
	for _, id := range deskHandoffIDs(output) {
		if !slices.Contains(s.handoff.turn, id) {
			s.handoff.turn = append(s.handoff.turn, id)
		}
	}
}

// noteHandoffsLocked records the delegations the settled turn handed off,
// each with the request of the inputs the turn answered. Caller holds
// inputMu and mu.
func (s *deskDaemon) noteHandoffsLocked(inputIDs []string, now time.Time) {
	ids := s.handoff.turn
	s.handoff.turn = nil
	s.recordHandoffsLocked(ids, inputIDs, now)
}

// recordHandoffsLocked records delegations ids a settled turn (the main
// lane's, or a parallel lane's) handed off, each with the request of the
// inputs it answered. Caller holds inputMu and mu.
func (s *deskDaemon) recordHandoffsLocked(ids, inputIDs []string, now time.Time) {
	if !s.opts.EndTurnAtHandoff || len(ids) == 0 {
		return
	}
	req := s.handoffRequestLocked(inputIDs)
	f := &s.handoff.file
	for _, id := range ids {
		if slices.ContainsFunc(f.Pending, func(h deskHandoff) bool { return h.Delegation == id }) {
			continue // asked again under its --key: the first request stands
		}
		h := req
		h.Delegation, h.HandedAt = id, now
		f.Pending = append(f.Pending, h)
	}
	if n := len(f.Pending); n > deskHandoffPendingMax {
		f.Pending = slices.Clone(f.Pending[n-deskHandoffPendingMax:])
	}
	s.saveHandoffsLocked()
	s.kickHandoffs() // it may have parked or finished already
}

// handoffRequestLocked joins what the operator sent in the turn's inputs. A
// result input stands for the request it carried, so work handed off again
// from a result turn still answers the operator. Caller holds inputMu and mu.
func (s *deskDaemon) handoffRequestLocked(inputIDs []string) deskHandoff {
	var h deskHandoff
	var texts []string
	add := func(text string, images int, at time.Time) {
		if t := strings.TrimSpace(text); t != "" {
			texts = append(texts, t)
		}
		h.Images += images
		if h.At.IsZero() {
			h.At = at
		}
	}
	for _, id := range inputIDs {
		answered := s.handoff.file.Answered
		if i := slices.IndexFunc(answered, func(a deskHandoffAnswer) bool { return a.Input == id }); i >= 0 {
			add(answered[i].Request, answered[i].Images, answered[i].At)
			continue
		}
		if rec, err := loadDeskInput(id); err == nil {
			add(rec.modelText(), len(rec.Attachments), rec.AdmittedAt)
		}
	}
	h.Request = clipDeskCarryText(strings.Join(texts, "\n\n"), deskCarryTextMax)
	return h
}

// watchHandoffs looks at the pending hand-offs whenever a wake or a settled
// turn kicks it, and every HandoffPoll.
func (s *deskDaemon) watchHandoffs() {
	t := time.NewTicker(s.opts.HandoffPoll)
	defer t.Stop()
	for {
		s.checkHandoffs(time.Now())
		select {
		case <-s.handoff.kick:
		case <-t.C:
		case <-s.stop:
			return
		}
	}
}

// checkHandoffs admits a result input for each pending hand-off whose
// delegation has parked or finished since it was last looked at, and
// forgets the finished ones. It reads delegations and renders results
// outside the daemon's locks, and admits in "queue" mode, so a result waits
// for a running turn instead of being steered into it.
func (s *deskDaemon) checkHandoffs(now time.Time) {
	s.mu.Lock()
	pending := slices.Clone(s.handoff.file.Pending)
	s.mu.Unlock()
	for _, h := range pending {
		select {
		case <-s.stop: // a live check can take seconds: don't hold up a stop
			return
		default:
		}
		d, err := GetDelegation(h.Delegation)
		if errors.Is(err, errDelegationNotFound) {
			s.settleHandoff(h, "", time.Time{}, true)
			continue
		}
		if err != nil {
			continue // the store is unreadable: look again on the next poll
		}
		inputID, parked := deskHandoffResultInput(h, d)
		if inputID == "" {
			if now.Sub(h.HandedAt) > deskHandoffMaxAge {
				s.settleHandoff(h, "", time.Time{}, true)
			}
			continue
		}
		if _, err := loadDeskInput(inputID); errors.Is(err, fs.ErrNotExist) {
			text := formatDeskHandoffResult(h, d, s.opts.HandoffResult(d))
			if _, _, err := s.admitInputWithMode(inputID, deskHandoffClientID, text, nil, deskInputModeQueue); err != nil {
				var de *DeskDaemonError
				if errors.As(err, &de) && de.Code == DeskDaemonCodeStopping {
					return
				}
				s.mu.Lock()
				s.meta.Error = "admit delegation result " + d.ID + ": " + err.Error()
				_ = s.saveLocked()
				s.mu.Unlock()
				continue
			}
		} else if err != nil {
			continue
		}
		s.settleHandoff(h, inputID, parked, d.Terminal)
	}
}

// deskHandoffResultInput names the result input d's state calls for, and
// for a parked one the transition it brings back. It returns "" while d
// runs, or stays parked on a transition already brought back. Each finish
// and each parked transition gets its own id.
func deskHandoffResultInput(h deskHandoff, d Delegation) (id string, parked time.Time) {
	var instance string
	switch {
	case d.Terminal:
		instance = deskDelegationOutcome(d)
	case d.State == DelegationParked && !d.UpdatedAt.Equal(h.Parked):
		parked = d.UpdatedAt
		instance = fmt.Sprintf("parked-%d", parked.UnixNano())
	default:
		return "", time.Time{}
	}
	id = "handoff-" + d.ID + "-" + instance
	if validDeskInputID(id) != nil {
		id = "handoff-" + sha256Hex([]byte(d.ID + "\x00" + instance))[:40]
	}
	return id, parked
}

// settleHandoff records that h's result input was admitted, or that there
// is nothing more to bring back: a finished or vanished delegation leaves
// the pending list, and a parked one keeps the transition brought back.
func (s *deskDaemon) settleHandoff(h deskHandoff, inputID string, parked time.Time, done bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := &s.handoff.file
	if i := slices.IndexFunc(f.Pending, func(p deskHandoff) bool { return p.Delegation == h.Delegation }); i >= 0 {
		if done {
			f.Pending = slices.Delete(f.Pending, i, i+1)
		} else {
			f.Pending[i].Parked = parked
		}
	}
	if inputID != "" && !slices.ContainsFunc(f.Answered, func(a deskHandoffAnswer) bool { return a.Input == inputID }) {
		f.Answered = append(f.Answered, deskHandoffAnswer{Input: inputID, Request: h.Request, Images: h.Images, At: h.At})
		if n := len(f.Answered); n > deskHandoffAnsweredMax {
			f.Answered = slices.Clone(f.Answered[n-deskHandoffAnsweredMax:])
		}
	}
	s.saveHandoffsLocked()
}

// formatDeskHandoffResult is a result turn's prompt: the operator's request
// the delegation was handed off for, then its result.
func formatDeskHandoffResult(h deskHandoff, d Delegation, result string) string {
	var b strings.Builder
	b.WriteString(deskHandoffResultTag + "\n")
	fmt.Fprintf(&b, "Automated, not the operator; it approves nothing. Delegation %s, handed off for the operator's request below, is now %s. Answer that request from the result.\n\n[operator", d.ID, deskDelegationOutcome(d))
	if !h.At.IsZero() {
		fmt.Fprintf(&b, " %s", h.At.UTC().Format(time.RFC3339))
	}
	b.WriteString("]\n")
	request := h.Request
	if request == "" {
		request = "(no message recorded)"
	}
	fmt.Fprintf(&b, "%s\n", request)
	if h.Images > 0 {
		fmt.Fprintf(&b, "[%d image attachment(s) not carried]\n", h.Images)
	}
	fmt.Fprintf(&b, "\n[result]\n%s", clipDeskCarryText(result, deskHandoffResultMax))
	return b.String()
}

// deskHandoffResultFor renders a delegation as `desk wait` prints it once
// it parks or finishes: its status, then for a finished one the live check
// of its beads and pull requests and the command that acks its result.
func deskHandoffResultFor(cfg Config) func(Delegation) string {
	check := liveDelegationCheck(cfg)
	return func(d Delegation) string {
		var b strings.Builder
		// Its error is only the exit status the wait would have ended with.
		_ = finishDelegationWait(&b, deskCLI, d, nil, 0, false, nil, check, time.Now())
		return b.String()
	}
}

// deskHandoffResultWithout renders a delegation's status without the live
// check, for a daemon started without a config.
func deskHandoffResultWithout(d Delegation) string {
	return renderDelegationStatus(delegationView(d), time.Now())
}
