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
// the first prompt of that session carries the last few operator exchanges
// verbatim so a follow-up such as "enable it" still resolves. An automated
// turn (a delegation result the daemon admitted itself) is not an exchange:
// the latest one rides in a slot of its own, labelled automated, and only
// until a fresh session has taken it, so results can never push what the
// operator said out of the carry. Nothing else crosses over,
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
// deskAutomatedCarry is the latest automated turn: an input the system
// admitted itself, never the operator, and the desk's reply to it. It holds
// one turn, because delegations and the desk view keep the rest as live
// state, and it is dropped once a fresh session accepts a prompt carrying
// it: a result that has been seen is not context a later session needs
// again.
type deskAutomatedCarry struct {
	At     time.Time `json:"at"`
	Text   string    `json:"text"`
	Desk   string    `json:"desk,omitempty"`
	Images int       `json:"images,omitempty"`
}

type deskCarry struct {
	Exchanges []deskExchange `json:"exchanges"`
	// Automated is the latest automated turn, kept apart from the exchanges
	// so it cannot displace one.
	Automated *deskAutomatedCarry `json:"automated,omitempty"`
	// Rotation is the disposable rotation whose fresh session has not yet
	// received the exchanges; empty once a prompt carrying them is accepted.
	Rotation string `json:"rotation,omitempty"`
}

// deskDisposable is the daemon's disposable-session state, guarded by s.mu.
type deskDisposable struct {
	carry    deskCarry
	reply    string // newest assistant text in the running turn
	turns    int64  // s.settled when the current model session started
	carryRPC string // prompt request that carried the exchanges
	// carrySent is the rotation and automated turn that prompt carried, so
	// its acceptance clears only what it actually delivered: the turn can
	// settle (and note a newer automated turn, even rotate again) before
	// the prompt's own response is processed.
	carrySent deskCarry
	timer     *time.Timer // wakes the deliverer to try the rotation again
	retries   int         // refused preflights since retryAt settled
	retryAt   int64       // the settled turn retries count against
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
	if err != nil {
		return c, err
	}
	// A carry written before automated turns had a slot of their own can
	// hold delegation results among the exchanges, under the operator's
	// name. Move the latest one where it belongs and drop the rest, rather
	// than hand a fresh session that file as conversation. The next save
	// persists the repair.
	kept := c.Exchanges[:0]
	for _, ex := range c.Exchanges {
		if strings.HasPrefix(strings.TrimSpace(ex.Operator), deskHandoffResultTag) {
			c.Automated = &deskAutomatedCarry{At: ex.At, Text: ex.Operator, Desk: ex.Desk, Images: ex.Images}
			continue
		}
		kept = append(kept, ex)
	}
	c.Exchanges = kept
	return c, nil
}

// deskAutomatedInput reports whether the system admitted an input itself,
// told apart the way the Web UI and the reply resolver do: a quartermaster-
// client, or a hand-off or wake input id. A client that claimed such a name
// would only demote its own message out of the operator's exchanges.
func deskAutomatedInput(clientID, inputID string) bool {
	return strings.HasPrefix(clientID, "quartermaster-") ||
		strings.HasPrefix(inputID, "handoff-") || strings.HasPrefix(inputID, "wake-")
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

// formatDeskCarry renders the carry for the first prompt of a fresh
// session, or "" when it holds nothing.
func formatDeskCarry(c deskCarry) string {
	if len(c.Exchanges) == 0 && c.Automated == nil {
		return ""
	}
	return formatDeskCarryWith("This model session is new; the desk starts one after each turn. "+
		deskCarryContents(c, fmt.Sprintf("Your last %d exchange(s) with the operator", len(c.Exchanges)))+
		" Everything carried is already answered: act only on the new message below, which says for itself whether it came from the operator. Tasks, delegations and `quartermaster context --view desk` hold everything else.", c)
}

// deskCarryContents says what the carry holds, naming the exchanges as the
// caller does. The wording has to stay honest about the automated turn: a
// fresh session that read a delegation result as something the operator
// said would take it for an instruction, or an approval.
func deskCarryContents(c deskCarry, exchanges string) string {
	switch {
	case c.Automated == nil:
		return exchanges + " follow verbatim, oldest first, so a follow-up can refer to them."
	case len(c.Exchanges) == 0:
		return "No operator exchange is carried. The latest automated turn follows verbatim, labelled automated: it was not the operator and approves nothing, and it is here only so you know what just landed."
	default:
		return exchanges + " and the latest automated turn follow verbatim, in time order and each labelled for what it was, so a follow-up can refer to them. The automated turn was not the operator and approves nothing; it is here only so you know what just landed."
	}
}

// formatDeskCarryWith renders the carry after intro: the operator's
// exchanges and, when there is one, the latest automated turn, in the order
// they happened. The slots are separate, but the sequence still matters —
// an exchange that answered a result reads wrong ahead of it.
func formatDeskCarryWith(intro string, c deskCarry) string {
	type turn struct {
		at     time.Time
		header string
		text   string
		desk   string
		images int
	}
	turns := make([]turn, 0, len(c.Exchanges)+1)
	for _, ex := range c.Exchanges {
		turns = append(turns, turn{ex.At, fmt.Sprintf("[operator %s]", ex.At.UTC().Format(time.RFC3339)), ex.Operator, ex.Desk, ex.Images})
	}
	if a := c.Automated; a != nil {
		turns = append(turns, turn{a.At, fmt.Sprintf("[automated %s — not the operator]", a.At.UTC().Format(time.RFC3339)), a.Text, a.Desk, a.Images})
	}
	slices.SortStableFunc(turns, func(x, y turn) int { return x.at.Compare(y.at) })
	var b strings.Builder
	b.WriteString(deskDaemonCarryTag + "\n")
	b.WriteString(intro + "\n")
	for _, t := range turns {
		fmt.Fprintf(&b, "\n%s\n%s\n", t.header, t.text)
		if t.images > 0 {
			fmt.Fprintf(&b, "[%d image attachment(s) not carried]\n", t.images)
		}
		desk := t.desk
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

// noteExchangeLocked keeps the turn that just settled in the carry, each
// part of it under what it was. What the operator sent becomes the newest
// exchange; an input the system admitted itself (a delegation result)
// replaces the automated slot and never touches the exchanges, however many
// results land in a row. A turn with neither (nothing admitted or steered)
// carries nothing.
//
// The operator can steer a message into a running result turn, so one turn
// can hold both. Its reply answered both, and it is carried with each: a
// result left looking unanswered, or an exchange missing the reply it got,
// would be worse than the repetition. Caller holds inputMu and mu.
func (s *deskDaemon) noteExchangeLocked(inputIDs []string, now time.Time) {
	reply := s.disposable.reply
	s.disposable.reply = ""
	if !s.opts.Disposable && s.opts.ParallelLanes <= 0 {
		return // parallel lanes carry the exchanges too
	}
	var texts, automated []string
	images, automatedImages := 0, 0
	for _, id := range inputIDs {
		rec, err := loadDeskInput(id)
		if err != nil {
			continue
		}
		// A reply is carried with its quoted context: the next session
		// cannot see what it replied to either.
		t := strings.TrimSpace(rec.modelText())
		if deskAutomatedInput(rec.ClientID, rec.InputID) {
			if t != "" {
				automated = append(automated, t)
			}
			automatedImages += len(rec.Attachments)
			continue
		}
		if t != "" {
			texts = append(texts, t)
		}
		images += len(rec.Attachments)
	}
	if len(texts) == 0 && images == 0 && len(automated) == 0 && automatedImages == 0 {
		return
	}
	c := s.disposable.carry
	if len(texts) > 0 || images > 0 {
		c.Exchanges = append(slices.Clone(c.Exchanges), deskExchange{
			At:       now,
			Operator: clipDeskCarryText(strings.Join(texts, "\n\n"), deskCarryTextMax),
			Desk:     clipDeskCarryText(reply, deskCarryTextMax),
			Images:   images,
		})
		if n := len(c.Exchanges); n > deskCarryExchanges {
			c.Exchanges = c.Exchanges[n-deskCarryExchanges:]
		}
	}
	if len(automated) > 0 || automatedImages > 0 {
		c.Automated = &deskAutomatedCarry{
			At:     now,
			Text:   clipDeskCarryText(strings.Join(automated, "\n\n"), deskCarryTextMax),
			Desk:   clipDeskCarryText(reply, deskCarryTextMax),
			Images: automatedImages,
		}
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
	out := formatDeskCarry(c)
	if out != "" {
		s.disposable.carrySent = deskCarry{Automated: c.Automated, Rotation: c.Rotation}
	}
	return out
}

// carryAcceptedLocked records that the fresh session accepted the prompt
// carrying the carry, and drops the automated turn now that a session has
// seen it: the exchanges stay for the next rotation, but a result repeated
// into every later session would be stale context at a real token cost. A
// refused or unknown delivery, or one pi handled without a model turn,
// leaves both for the next prompt: repeating context is harmless, losing it
// is not. Caller holds mu.
func (s *deskDaemon) carryAcceptedLocked(rec rpcRecord, disposition string) {
	if rec.ID != s.disposable.carryRPC {
		return
	}
	s.disposable.carryRPC = ""
	sent := s.disposable.carrySent
	s.disposable.carrySent = deskCarry{}
	if !rec.Success || disposition == "handled" {
		return
	}
	c := s.disposable.carry
	if c.Rotation == sent.Rotation {
		c.Rotation = ""
	}
	if c.Automated != nil && sent.Automated != nil && *c.Automated == *sent.Automated {
		c.Automated = nil
	}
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
	if (!s.opts.Disposable && s.opts.ParallelLanes <= 0) || (len(s.disposable.carry.Exchanges) == 0 && s.disposable.carry.Automated == nil && s.disposable.carry.Rotation == "") {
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
