package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Disposable desk sessions ([desk] disposable_sessions, on by default).
//
// The desk needs almost no conversation: tasks, delegations, memories and
// `quartermaster context --view desk` hold its state. So once a turn
// settles, with nothing queued or in flight, the daemon rotates to a fresh
// model session through the ordinary settled rotation (beginRotation), and
// the first prompt of that session carries the last few exchanges verbatim so
// a follow-up such as "enable it" still resolves. Nothing else crosses over,
// and no session lives long enough to need compaction.
//
// Every fresh session starts pi with the same arguments, environment,
// working directory and AGENTS.md, so the system prompt and tool definitions
// stay byte-identical across sessions; the carried exchanges sit after them,
// in the first user message.

const (
	deskDaemonRotateDisposable = "disposable"
	deskDaemonCarryTag         = "[quartermaster.desk-recent]"

	// deskCarryExchanges is how many recent exchanges the next session gets.
	deskCarryExchanges = 3
	// deskCarryTextMax bounds each carried message, in bytes. A longer one
	// keeps its start and its end, where a reply's question usually is.
	deskCarryTextMax = 4000

	// pi can refuse a rotation preflight the daemon thought settled (a
	// late follow-up, a moment of streaming); retry a few times per turn.
	deskDisposableRetries   = 3
	deskDisposableRetryWait = 2 * time.Second
)

// deskExchange is one settled operator turn: what the operator sent
// (including messages steered into the turn) and the desk's final reply.
type deskExchange struct {
	At       time.Time `json:"at"`
	Operator string    `json:"operator"`
	Desk     string    `json:"desk,omitempty"`
	Images   int       `json:"images,omitempty"`
}

// deskCarry is persisted at <state>/desk/daemon/carry.json (0600) so the
// exchanges survive a daemon restart between a rotation and its first
// prompt.
type deskCarry struct {
	Exchanges []deskExchange `json:"exchanges"`
	// Rotation is the disposable rotation whose fresh session has not yet
	// received the exchanges; empty once a prompt carrying them is accepted.
	Rotation string `json:"rotation,omitempty"`
}

// deskDisposable is the daemon's disposable-session state, guarded by s.mu.
type deskDisposable struct {
	carry    deskCarry
	reply    string      // newest assistant text in the running turn
	turns    int64       // s.settled when the current model session started
	carryRPC string      // prompt request that carried the exchanges
	timer    *time.Timer // wakes the deliverer to try the rotation again
	retries  int         // refused preflights since retryAt settled
	retryAt  int64       // the settled turn retries count against
}

// withDisposable applies [desk] disposable_sessions and rotate_idle_seconds.
// A disposable desk has no session long enough to compact.
func (o deskDaemonOptions) withDisposable(d DeskConfig) deskDaemonOptions {
	if d.disposableSessions() {
		o.Disposable = true
		o.RotateIdle = time.Duration(d.RotateIdleSeconds) * time.Second
		o.CompactAt = 0
	}
	return o
}

func deskDaemonCarryPath() string { return filepath.Join(deskDaemonDir(), "carry.json") }

func loadDeskCarry() (deskCarry, error) {
	var c deskCarry
	err := rpcLoad(deskDaemonCarryPath(), &c)
	if errors.Is(err, fs.ErrNotExist) {
		return deskCarry{}, nil
	}
	return c, err
}

func saveDeskCarry(c deskCarry) error { return rpcSave(deskDaemonCarryPath(), c) }

// clipDeskCarryText bounds one carried message, keeping its first third and
// the rest from its end, on UTF-8 boundaries.
func clipDeskCarryText(s string, limit int) string {
	s = strings.TrimSpace(s)
	if len(s) <= limit {
		return s
	}
	head := limit / 3
	tail := limit - head
	h := strings.ToValidUTF8(s[:head], "")
	t := strings.ToValidUTF8(s[len(s)-tail:], "")
	return fmt.Sprintf("%s\n[... %d bytes omitted ...]\n%s", h, len(s)-len(h)-len(t), t)
}

// formatDeskCarry renders the exchanges for the first prompt of a fresh
// session, or "" when there are none.
func formatDeskCarry(exchanges []deskExchange) string {
	if len(exchanges) == 0 {
		return ""
	}
	return formatDeskCarryWith(fmt.Sprintf("This model session is new; the desk starts one after each turn. Your last %d exchange(s) with the operator follow verbatim, oldest first, so a follow-up can refer to them. They are already answered: act only on the operator's new message below. Tasks, delegations and `quartermaster context --view desk` hold everything else.", len(exchanges)), exchanges)
}

// formatDeskCarryWith renders the exchanges after intro.
func formatDeskCarryWith(intro string, exchanges []deskExchange) string {
	var b strings.Builder
	b.WriteString(deskDaemonCarryTag + "\n")
	b.WriteString(intro + "\n")
	for _, ex := range exchanges {
		fmt.Fprintf(&b, "\n[operator %s]\n%s\n", ex.At.UTC().Format(time.RFC3339), ex.Operator)
		if ex.Images > 0 {
			fmt.Fprintf(&b, "[%d image attachment(s) not carried]\n", ex.Images)
		}
		desk := ex.Desk
		if desk == "" {
			desk = "(no reply text)"
		}
		fmt.Fprintf(&b, "[desk]\n%s\n", desk)
	}
	return b.String()
}

// withDeskCarry puts carried exchanges ahead of a prompt. The blank line
// keeps deskSessionHasInput able to find the operator's text at the end.
func withDeskCarry(carry, prompt string) string {
	if carry == "" {
		return prompt
	}
	return carry + "\n\n" + prompt
}

// noteExchangeLocked keeps the turn that just settled as the newest carried
// exchange. A turn with no operator input (none admitted or steered) is not
// an exchange. Caller holds inputMu and mu.
func (s *deskDaemon) noteExchangeLocked(inputIDs []string, now time.Time) {
	reply := s.disposable.reply
	s.disposable.reply = ""
	if !s.opts.Disposable && s.opts.ParallelLanes <= 0 {
		return // parallel lanes carry the exchanges too
	}
	var texts []string
	images := 0
	for _, id := range inputIDs {
		rec, err := loadDeskInput(id)
		if err != nil {
			continue
		}
		// A reply is carried with its quoted context: the next session
		// cannot see what it replied to either.
		if t := strings.TrimSpace(rec.modelText()); t != "" {
			texts = append(texts, t)
		}
		images += len(rec.Attachments)
	}
	if len(texts) == 0 && images == 0 {
		return
	}
	c := s.disposable.carry
	c.Exchanges = append(slices.Clone(c.Exchanges), deskExchange{
		At:       now,
		Operator: clipDeskCarryText(strings.Join(texts, "\n\n"), deskCarryTextMax),
		Desk:     clipDeskCarryText(reply, deskCarryTextMax),
		Images:   images,
	})
	if n := len(c.Exchanges); n > deskCarryExchanges {
		c.Exchanges = c.Exchanges[n-deskCarryExchanges:]
	}
	if err := saveDeskCarry(c); err != nil {
		s.meta.Error = "save desk carry: " + err.Error()
		return
	}
	s.disposable.carry = c
}

// carryForPromptLocked returns the carried exchanges for a prompt of text
// when the current session is the fresh one a disposable rotation started
// and it has not yet accepted a prompt carrying them; otherwise "". A
// message starting with "/" is one pi expands itself (a command, skill or
// template) and only at the start, so it goes bare and the exchanges wait for
// the next prompt. Caller holds mu.
func (s *deskDaemon) carryForPromptLocked(text string) string {
	c, r := s.disposable.carry, s.meta.Rotation
	if !s.opts.Disposable || c.Rotation == "" || r == nil || r.ID != c.Rotation || r.Result != "ready" ||
		r.NewSessionID == "" || r.NewSessionID == r.OldSessionID || r.NewSessionID != s.meta.SessionID ||
		strings.HasPrefix(strings.TrimSpace(text), "/") {
		return ""
	}
	return formatDeskCarry(c.Exchanges)
}

// carryAcceptedLocked records that the fresh session accepted the prompt
// carrying the exchanges. A refused or unknown delivery, or one pi handled
// without a model turn, leaves them for the next prompt: repeating context is
// harmless, losing it is not. Caller holds mu.
func (s *deskDaemon) carryAcceptedLocked(rec rpcRecord, disposition string) {
	if rec.ID != s.disposable.carryRPC {
		return
	}
	s.disposable.carryRPC = ""
	if !rec.Success || disposition == "handled" {
		return
	}
	c := s.disposable.carry
	c.Rotation = ""
	if err := saveDeskCarry(c); err != nil {
		s.meta.Error = "save desk carry: " + err.Error()
		return
	}
	s.disposable.carry = c
}

// forgetCarryLocked drops the carried exchanges when the operator asks for a
// clean context (a manual fresh rotation or `start --fresh`), so they do not
// resurface a turn later. Caller holds mu.
func (s *deskDaemon) forgetCarryLocked() {
	if (!s.opts.Disposable && s.opts.ParallelLanes <= 0) || (len(s.disposable.carry.Exchanges) == 0 && s.disposable.carry.Rotation == "") {
		return
	}
	if err := saveDeskCarry(deskCarry{}); err != nil {
		s.meta.Error = "save desk carry: " + err.Error()
		return
	}
	s.disposable.carry = deskCarry{}
}

// leaveDisposablePendingLocked records a disposable rotation the daemon is
// stopping in the middle of, after its old child has exited, as pending, so
// the next start finishes it (fresh, or resuming the old session) instead of
// refusing an interrupted one. Caller holds mu.
func (s *deskDaemon) leaveDisposablePendingLocked(rot deskDaemonRotation, fresh bool) {
	rot.Result = "pending"
	rot.Fresh = fresh
	s.meta.Rotation = &rot
	s.meta.SessionID, s.meta.SessionFile = rot.OldSessionID, rot.OldSessionFile
	s.meta.ChildPID, s.meta.ChildStart = 0, ""
}

// maybeRotateDisposable starts a fresh model session once a turn has settled
// in the current one and the idle window has passed, provided nothing is
// queued, in flight, steering, compacting or waiting on a dialog.
// beginRotation re-checks all of that under the admission lock against pi's
// own state; a refusal is retried a few times, then waits for the next turn.
func (s *deskDaemon) maybeRotateDisposable() {
	if !s.opts.Disposable {
		return
	}
	s.mu.Lock()
	if s.settled <= s.disposable.turns || s.steer.inputID != "" || !s.settledForRotationLocked() {
		s.mu.Unlock()
		return
	}
	if wait := time.Until(s.meta.LastTurnAt.Add(s.opts.RotateIdle)); wait > 0 {
		s.retryDisposableLocked(wait)
		s.mu.Unlock()
		return
	}
	gen := s.meta.Generation
	s.mu.Unlock()

	st, err := s.beginRotation(gen, true, deskDaemonRotateDisposable)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if s.disposable.retryAt != s.settled {
			s.disposable.retryAt, s.disposable.retries = s.settled, 0
		}
		var de *DeskDaemonError
		switch {
		case !errors.As(err, &de):
			s.meta.Error = "disposable rotation: " + err.Error()
			_ = s.saveLocked()
		case de.Code == DeskDaemonCodeUnsettled && s.disposable.retries < deskDisposableRetries:
			s.disposable.retries++
			s.retryDisposableLocked(deskDisposableRetryWait)
		}
		return
	}
	// The rotation's first prompt goes through this goroutine (the
	// deliverer), so it cannot be sent before the carry names the rotation.
	if st.Rotation == nil {
		return
	}
	c := s.disposable.carry
	c.Rotation = st.Rotation.ID
	if err := saveDeskCarry(c); err != nil {
		s.meta.Error = "save desk carry: " + err.Error()
		_ = s.saveLocked()
		return
	}
	s.disposable.carry = c
}

// retryDisposableLocked signals the deliverer to try the rotation again
// after wait. Caller holds mu.
func (s *deskDaemon) retryDisposableLocked(wait time.Duration) {
	if s.disposable.timer == nil {
		s.disposable.timer = time.AfterFunc(wait, s.signal)
		return
	}
	s.disposable.timer.Reset(wait)
}

// resumeAfterFailedDisposable restarts pi on the session a disposable
// rotation was leaving when the fresh session failed to start, so one failed
// start costs that rotation, not the desk. It returns nil when the desk is
// running again, or when it is stopping (the next start resumes the old
// session); an error fails the rotation as before.
func (s *deskDaemon) resumeAfterFailedDisposable(ctx context.Context, rot deskDaemonRotation, cause error) error {
	s.mu.Lock()
	p := s.proc
	s.mu.Unlock()
	if p != nil { // the failed fresh child, or the old one, already stopped
		p.stop()
		<-p.exited
		<-p.drained
	}

	s.mu.Lock()
	if s.stopping || ctx.Err() != nil {
		s.rotating = false
		s.leaveDisposablePendingLocked(rot, false)
		_ = s.saveLocked()
		s.mu.Unlock()
		return nil
	}
	if strings.HasPrefix(s.meta.Error, "start desk pi: ") {
		s.meta.Error = "" // the notice below reports it; the desk recovered
	}
	next := rot
	next.Fresh = false
	next.Result = "starting"
	s.meta.Rotation = &next
	s.meta.SessionID, s.meta.SessionFile = rot.OldSessionID, rot.OldSessionFile
	s.meta.ChildPID, s.meta.ChildStart = 0, ""
	s.meta.Generation = rpcID()
	s.meta.Phase = deskDaemonPhaseStarting
	s.busy = false
	s.activeTools = map[string]bool{}
	s.textCarry, s.thinkingCarry = "", ""
	err := s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := s.startChild(false, rot.OldSessionID, rot.OldSessionFile); err != nil {
		return fmt.Errorf("%w; resuming the previous session also failed: %v", cause, err)
	}
	if err := s.readyGeneration(true); err != nil {
		return err
	}
	s.mu.Lock()
	gen, sid := s.meta.Generation, s.meta.SessionID
	s.mu.Unlock()
	_, _ = s.stream.Append(DeskUIEvent{
		Kind:       DeskUIEventDaemonNotice,
		Generation: gen,
		SessionID:  sid,
		Reason:     "rotation_failed",
		Error:      true,
		Notice:     rpcViewRedact("desk could not start a fresh model session (" + cause.Error() + "); resumed the previous one"),
	})
	return nil
}
