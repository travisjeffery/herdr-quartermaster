package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Pure client state machine for `quartermaster desk attach`.
//
// This layer is intentionally independent of terminal I/O and socket loops so
// snapshot replay, live event folding, cursor validation, draft durability,
// idempotent retry, slash-command parsing, and authority-wall refusals can be
// tested deterministically.

type deskAttachConnState string

const (
	deskAttachConnConnecting   deskAttachConnState = "connecting"
	deskAttachConnLive         deskAttachConnState = "live"
	deskAttachConnReconnecting deskAttachConnState = "reconnecting"
	deskAttachConnOffline      deskAttachConnState = "offline"
)

const deskAttachMaxTimelineItems = 2000

type deskAttachItemKind string

const (
	deskAttachItemUser      deskAttachItemKind = "user"
	deskAttachItemAssistant deskAttachItemKind = "assistant"
	deskAttachItemHandoff   deskAttachItemKind = "handoff"
	deskAttachItemAck       deskAttachItemKind = "ack"
	deskAttachItemRotated   deskAttachItemKind = "rotated"
	deskAttachItemNotice    deskAttachItemKind = "notice"
)

type deskAttachSegmentKind string

const (
	deskAttachSegThinking deskAttachSegmentKind = "thinking"
	deskAttachSegText     deskAttachSegmentKind = "text"
	deskAttachSegTool     deskAttachSegmentKind = "tool"
)

type deskAttachTool struct {
	CallID    string
	Name      string
	Summary   string
	Done      bool
	Error     bool
	Truncated bool
}

type deskAttachSegment struct {
	Kind      deskAttachSegmentKind
	Text      string
	Streaming bool
	Error     bool
	Truncated bool
	Tool      *deskAttachTool
}

type deskAttachItem struct {
	Kind deskAttachItemKind
	At   time.Time

	// User input fields.
	InputID       string
	ClientID      string
	Text          string
	Attachments   []DeskAttachmentRef
	ReplyTo       *DeskReplyRef
	InputState    string
	ErrorMsg      string
	ReconcileNote string
	Truncated     bool

	// Assistant turn fields.
	TurnID    string
	Provider  string
	Model     string
	Streaming bool
	Segments  []deskAttachSegment
	toolsByID map[string]int
	// A turn pi is retrying: the failed attempt's error, held out of the
	// segments until the turn settles or the next attempt replaces it.
	Retrying     bool
	RetryAttempt int
	RetryMax     int
	RetryError   string

	// Handoff card fields (strictly render-only).
	Refs        []DeskHandoffRef
	Overflow    int
	WakeThrough string

	// Ack fields.
	AckIDs []string

	// Session rotation divider fields.
	OldSessionID string
	NewSessionID string

	// Notice / reason fields.
	Reason string
	Notice string
	Error  bool
	Local  bool
}

type deskAttachActionKind string

const (
	deskAttachActionNone          deskAttachActionKind = ""
	deskAttachActionSubmit        deskAttachActionKind = "submit"
	deskAttachActionRotate        deskAttachActionKind = "rotate"
	deskAttachActionReconcile     deskAttachActionKind = "reconcile"
	deskAttachActionListUncertain deskAttachActionKind = "list_uncertain"
	deskAttachActionAck           deskAttachActionKind = "ack"
	deskAttachActionStatus        deskAttachActionKind = "status"
	deskAttachActionAbort         deskAttachActionKind = "abort"
	deskAttachActionResync        deskAttachActionKind = "resync"
	deskAttachActionPasteImage    deskAttachActionKind = "paste_image"
	deskAttachActionAttachPaths   deskAttachActionKind = "attach_paths"
)

// deskAttachAction is an asynchronous RPC requested by the model in response
// to user input. None of these actions can ever stop the daemon or answer an
// operator prompt/approval decision card.
type deskAttachAction struct {
	Kind         deskAttachActionKind
	Mode         string // submit: "queue" waits for the running turn
	InputID      string
	Text         string
	Attachments  []deskStagedAttachment
	Paths        []string
	FallbackText string
	Explicit     bool
	Generation   string
	Fresh        bool
	Reason       string
	Decision     string
	Note         string
	IDs          []string
}

// deskAttachDraft holds the client-owned composer buffer and its stable
// per-draft input_id. Incoming stream events, reconnects, snapshot resets, and
// context rotations never mutate or clear this struct.
type deskAttachDraft struct {
	Text                   string
	Cursor                 int // rune index in Text
	Attachments            []deskStagedAttachment
	InputID                string
	AttemptedRaw           string // exact composer text of an in-flight or failed submit attempt
	AttemptedText          string // exact submitted payload of an in-flight or failed submit attempt
	AttemptedAttachmentSig string // exact attachment signature of an in-flight or failed submit attempt
	Sending                bool
	pendingImageReads      int // requested by the UI, not yet applied to this draft
}

func newDeskAttachID(prefix string) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%s", prefix, strconv.FormatInt(time.Now().UnixNano(), 36))
	}
	return fmt.Sprintf("%s-%s-%s", prefix, strconv.FormatInt(time.Now().UnixMilli(), 36), hex.EncodeToString(b[:]))
}

func (d *deskAttachDraft) runes() []rune {
	return []rune(d.Text)
}

func (d *deskAttachDraft) clampCursor() {
	n := len(d.runes())
	if d.Cursor < 0 {
		d.Cursor = 0
	}
	if d.Cursor > n {
		d.Cursor = n
	}
}

func (d *deskAttachDraft) HasContent() bool {
	return d.Text != "" || len(d.Attachments) > 0 || d.pendingImageReads > 0
}

func (d *deskAttachDraft) AttachmentSignature() string {
	if len(d.Attachments) == 0 {
		return ""
	}
	parts := make([]string, len(d.Attachments))
	for i, a := range d.Attachments {
		parts[i] = fmt.Sprintf("%s:%d:%s", a.Ref.SHA256, a.Ref.Bytes, a.Ref.Name)
	}
	return strings.Join(parts, "|")
}

func (d *deskAttachDraft) syncIDAfterEdit(newID func() string) {
	if !d.HasContent() {
		if !d.Sending {
			d.InputID = ""
			d.AttemptedRaw = ""
			d.AttemptedText = ""
			d.AttemptedAttachmentSig = ""
		}
		d.Cursor = 0
		return
	}
	// Editing text or attachments after an attempted submit produces a distinct
	// payload, so rotate input_id to avoid a 409 conflict if the previous
	// attempt reached the daemon before a transport error.
	if (d.AttemptedRaw != "" || d.AttemptedAttachmentSig != "") &&
		(d.Text != d.AttemptedRaw || d.AttachmentSignature() != d.AttemptedAttachmentSig) {
		d.AttemptedRaw = ""
		d.AttemptedText = ""
		d.AttemptedAttachmentSig = ""
		d.InputID = newID()
		return
	}
	if d.InputID == "" {
		d.InputID = newID()
	}
}

// RetryReady reports whether the current composer text and attachments match a
// prior failed/unconfirmed submit attempt and will reuse the same input_id.
func (d *deskAttachDraft) RetryReady() bool {
	return d.pendingImageReads == 0 && d.InputID != "" &&
		(d.AttemptedRaw != "" || d.AttemptedAttachmentSig != "") &&
		d.Text == d.AttemptedRaw &&
		d.AttachmentSignature() == d.AttemptedAttachmentSig
}

func (d *deskAttachDraft) AddAttachment(att deskStagedAttachment, newID func() string) error {
	if d.Sending {
		return errors.New("submission in flight")
	}
	if len(d.Attachments) >= deskAttachmentMaxPerMessage {
		return fmt.Errorf("maximum %d images per message", deskAttachmentMaxPerMessage)
	}
	d.Attachments = append(d.Attachments, att)
	d.syncIDAfterEdit(newID)
	return nil
}

func (d *deskAttachDraft) RemoveAttachment(idx int, newID func() string) (deskStagedAttachment, bool) {
	if d.Sending || idx < 0 || idx >= len(d.Attachments) {
		return deskStagedAttachment{}, false
	}
	removed := d.Attachments[idx]
	d.Attachments = append(d.Attachments[:idx], d.Attachments[idx+1:]...)
	d.syncIDAfterEdit(newID)
	return removed, true
}

func (d *deskAttachDraft) ClearAttachments(newID func() string) int {
	if d.Sending || len(d.Attachments) == 0 {
		return 0
	}
	n := len(d.Attachments)
	d.Attachments = nil
	d.syncIDAfterEdit(newID)
	return n
}

func (d *deskAttachDraft) ClearTextOnly(newID func() string) {
	d.Text = ""
	d.Cursor = 0
	d.syncIDAfterEdit(newID)
}

func (d *deskAttachDraft) Insert(s string, newID func() string) {
	if s == "" || d.Sending {
		return
	}
	d.clampCursor()
	r := d.runes()
	ins := []rune(s)
	next := make([]rune, 0, len(r)+len(ins))
	next = append(next, r[:d.Cursor]...)
	next = append(next, ins...)
	next = append(next, r[d.Cursor:]...)
	d.Text = string(next)
	d.Cursor += len(ins)
	d.syncIDAfterEdit(newID)
}

func (d *deskAttachDraft) Backspace(newID func() string) {
	if d.Sending {
		return
	}
	d.clampCursor()
	if d.Cursor == 0 {
		return
	}
	r := d.runes()
	next := append(r[:d.Cursor-1:d.Cursor-1], r[d.Cursor:]...)
	d.Text = string(next)
	d.Cursor--
	d.syncIDAfterEdit(newID)
}

func (d *deskAttachDraft) Delete(newID func() string) {
	if d.Sending {
		return
	}
	d.clampCursor()
	r := d.runes()
	if d.Cursor >= len(r) {
		return
	}
	next := append(r[:d.Cursor:d.Cursor], r[d.Cursor+1:]...)
	d.Text = string(next)
	d.syncIDAfterEdit(newID)
}

func (d *deskAttachDraft) KillToStart(newID func() string) {
	if d.Sending {
		return
	}
	d.clampCursor()
	if d.Cursor == 0 {
		return
	}
	r := d.runes()
	d.Text = string(r[d.Cursor:])
	d.Cursor = 0
	d.syncIDAfterEdit(newID)
}

func (d *deskAttachDraft) KillToEnd(newID func() string) {
	if d.Sending {
		return
	}
	d.clampCursor()
	r := d.runes()
	if d.Cursor >= len(r) {
		return
	}
	d.Text = string(r[:d.Cursor])
	d.syncIDAfterEdit(newID)
}

func (d *deskAttachDraft) DeleteWordBackward(newID func() string) {
	if d.Sending {
		return
	}
	d.clampCursor()
	if d.Cursor == 0 {
		return
	}
	r := d.runes()
	i := d.Cursor
	for i > 0 && (r[i-1] == ' ' || r[i-1] == '\t' || r[i-1] == '\n') {
		i--
	}
	for i > 0 && r[i-1] != ' ' && r[i-1] != '\t' && r[i-1] != '\n' {
		i--
	}
	next := append(r[:i:i], r[d.Cursor:]...)
	d.Text = string(next)
	d.Cursor = i
	d.syncIDAfterEdit(newID)
}

func (d *deskAttachDraft) MoveLeft() {
	d.clampCursor()
	if d.Cursor > 0 {
		d.Cursor--
	}
}

func (d *deskAttachDraft) MoveRight() {
	d.clampCursor()
	if d.Cursor < len(d.runes()) {
		d.Cursor++
	}
}

func (d *deskAttachDraft) MoveHome() {
	d.Cursor = 0
}

func (d *deskAttachDraft) MoveEnd() {
	d.Cursor = len(d.runes())
}

// SetFresh replaces the draft text with a fresh input_id (for example,
// `/reconcile copy <id>` so an uncertain prompt is never auto-resent under its
// old input_id).
func (d *deskAttachDraft) SetFresh(text string, newID func() string) {
	d.Text = text
	d.Cursor = len([]rune(text))
	d.Attachments = nil
	d.AttemptedRaw = ""
	d.AttemptedText = ""
	d.AttemptedAttachmentSig = ""
	if text == "" {
		d.InputID = ""
	} else {
		d.InputID = newID()
	}
}

func (d *deskAttachDraft) Clear() {
	d.Text = ""
	d.Cursor = 0
	d.Attachments = nil
	d.InputID = ""
	d.AttemptedRaw = ""
	d.AttemptedText = ""
	d.AttemptedAttachmentSig = ""
}

// deskAttachModel owns the complete UI and stream projection state of one
// `quartermaster desk attach` client.
type deskAttachModel struct {
	clientID string
	newID    func() string
	now      func() time.Time

	conn            deskAttachConnState
	alive           bool
	phase           string
	busy            bool
	rotating        bool
	rotateRequested bool
	pid             int
	childPID        int
	daemonErr       string

	streamID      string
	baseSeq       int64
	lastSeq       int64
	cursor        string
	sessionID     string
	generation    string
	activeInputID string
	pendingInputs int
	hasMoreBefore bool
	resyncCount   int

	items      []*deskAttachItem
	inputsByID map[string]*deskAttachItem
	turnsByID  map[string]*deskAttachItem
	ackedIDs   map[string]bool

	uncertain       []DeskInputRecord
	handoffRefs     []DeskHandoffRef
	handoffOverflow int

	draft  deskAttachDraft
	editor deskAttachEditorState

	showThinking  bool
	responsesOnly bool
	stickToBottom bool
	scrollFromTop int // line offset when !stickToBottom
	lastTotalRows int
	lastViewRows  int
	inPaste       bool
	lastPasteCR   bool
	pasteBuf      strings.Builder
	confirmDetach bool
	quit          bool

	statusMsg   string
	statusTone  string // "", "ok", "warn", "err"
	statusConn  bool   // statusMsg describes the connection, so going live retires it
	lastNotice  string
	lastEventAt time.Time
}

func newDeskAttachModel(clientID string, showThinking bool) *deskAttachModel {
	return newDeskAttachModelWithKeybinds(clientID, showThinking, deskAttachKeybindEmacs)
}

func newDeskAttachModelWithKeybinds(clientID string, showThinking bool, mode deskAttachKeybindMode) *deskAttachModel {
	if strings.TrimSpace(clientID) == "" {
		clientID = newDeskAttachID("tty")
	}
	return &deskAttachModel{
		clientID:      clientID,
		newID:         func() string { return newDeskAttachID("tty") },
		now:           time.Now,
		conn:          deskAttachConnConnecting,
		phase:         deskDaemonPhaseNone,
		inputsByID:    map[string]*deskAttachItem{},
		turnsByID:     map[string]*deskAttachItem{},
		ackedIDs:      map[string]bool{},
		editor:        newDeskAttachEditorState(mode),
		showThinking:  showThinking,
		responsesOnly: !showThinking,
		stickToBottom: true,
	}
}

func deskAttachInputStateRank(raw string) int {
	switch raw {
	case DeskInputAdmitted:
		return 1
	case DeskInputInFlight:
		return 2
	case DeskInputAccepted:
		return 3
	case DeskInputUncertain:
		return 4
	case DeskInputCompleted, DeskInputRejected, DeskInputReconciled:
		return 5
	default:
		return 0
	}
}

func deskAttachInputBadge(raw string) (label, style string) {
	switch raw {
	case DeskInputAdmitted:
		return "admitted", ansiCyan
	case DeskInputInFlight, DeskInputAccepted:
		return "running", ansiYellow
	case DeskInputCompleted:
		return "done", ansiGreen
	case DeskInputRejected:
		return "failed", ansiRed
	case DeskInputUncertain:
		return "uncertain", ansiYellow + ansiBold
	case DeskInputReconciled:
		return "reconciled", ansiGreen + ansiDim
	default:
		if raw == "" {
			return "pending", ansiDim
		}
		return raw, ansiDim
	}
}

func (m *deskAttachModel) ResponsesOnly() bool {
	return m.responsesOnly
}

func (m *deskAttachModel) setResponsesOnly(on bool) {
	m.responsesOnly = on
	if on {
		m.setStatus("Responses-only mode ON (thinking and tool activity hidden; Ctrl-O or /activity to show all).", "ok")
	} else {
		m.setStatus("Full activity shown (thinking and tools visible; Ctrl-O or /responses on to hide).", "ok")
	}
}

func (m *deskAttachModel) toggleThinking() {
	if m.responsesOnly {
		m.responsesOnly = false
		m.showThinking = true
		m.setStatus("Thinking deltas expanded (full activity shown; Ctrl-O or /responses on to hide).", "ok")
		return
	}
	m.showThinking = !m.showThinking
	if m.showThinking {
		m.setStatus("Thinking deltas expanded.", "")
	} else {
		m.setStatus("Thinking deltas collapsed (muted).", "")
	}
}

func (m *deskAttachModel) setStatus(msg, tone string) {
	m.statusMsg = msg
	m.statusTone = tone
	m.statusConn = false
}

// setConnStatus reports the connection itself. Only the stream loop knows
// whether the desk is connected, and it says so in both directions: a
// message set here stays until the stream goes live again, which clears it.
// Without that, "offline — waiting to reconnect" outlived the restart it
// described, sitting under a live timeline until the operator reopened the
// desk.
func (m *deskAttachModel) setConnStatus(msg, tone string) {
	m.setStatus(msg, tone)
	m.statusConn = true
}

func (m *deskAttachModel) clearConnStatus() {
	if m.statusConn {
		m.setStatus("", "")
	}
}

func (m *deskAttachModel) appendItem(it *deskAttachItem) {
	m.items = append(m.items, it)
	if len(m.items) > deskAttachMaxTimelineItems {
		drop := len(m.items) - deskAttachMaxTimelineItems
		for _, old := range m.items[:drop] {
			if old.Kind == deskAttachItemUser && old.InputID != "" && m.inputsByID[old.InputID] == old {
				delete(m.inputsByID, old.InputID)
			}
			if old.Kind == deskAttachItemAssistant && old.TurnID != "" && m.turnsByID[old.TurnID] == old {
				delete(m.turnsByID, old.TurnID)
			}
		}
		m.items = m.items[drop:]
	}
}

func deskAttachTruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

func (m *deskAttachModel) ensureUserItem(inputID, clientID, text string, at time.Time, stateStr, errMsg string, truncated, forceState bool) *deskAttachItem {
	if inputID != "" {
		if existing, ok := m.inputsByID[inputID]; ok {
			if text != "" && existing.Text == "" {
				existing.Text = text
			}
			if clientID != "" && existing.ClientID == "" {
				existing.ClientID = clientID
			}
			if stateStr != "" && (forceState || deskAttachInputStateRank(stateStr) >= deskAttachInputStateRank(existing.InputState)) {
				existing.InputState = stateStr
			}
			if errMsg != "" {
				existing.ErrorMsg = errMsg
			}
			if truncated {
				existing.Truncated = true
			}
			if !at.IsZero() && existing.At.IsZero() {
				existing.At = at
			}
			return existing
		}
	}
	if stateStr == "" {
		stateStr = DeskInputAdmitted
	}
	it := &deskAttachItem{
		Kind:       deskAttachItemUser,
		At:         at,
		InputID:    inputID,
		ClientID:   clientID,
		Text:       text,
		InputState: stateStr,
		ErrorMsg:   errMsg,
		Truncated:  truncated,
	}
	if inputID != "" {
		m.inputsByID[inputID] = it
	}
	m.appendItem(it)
	return it
}

func (m *deskAttachModel) ensureTurnItem(turnID string, ev DeskUIEvent) *deskAttachItem {
	key := turnID
	if key == "" {
		key = fmt.Sprintf("turn-seq-%d", ev.Seq)
	}
	if existing, ok := m.turnsByID[key]; ok {
		if ev.Provider != "" {
			existing.Provider = ev.Provider
		}
		if ev.Model != "" {
			existing.Model = ev.Model
		}
		if ev.InputID != "" && existing.InputID == "" {
			existing.InputID = ev.InputID
		}
		return existing
	}
	it := &deskAttachItem{
		Kind:      deskAttachItemAssistant,
		At:        ev.At,
		TurnID:    key,
		InputID:   ev.InputID,
		Provider:  ev.Provider,
		Model:     ev.Model,
		Streaming: true,
		toolsByID: map[string]int{},
	}
	m.turnsByID[key] = it
	m.appendItem(it)
	return it
}

func closeTurnOpenSegments(turn *deskAttachItem, markToolsStopped bool) {
	turn.Streaming = false
	if turn.Retrying {
		// Settled while a retry was pending: the error is the outcome.
		turn.Retrying = false
		if turn.RetryError != "" {
			turn.Segments = append(turn.Segments, deskAttachSegment{Kind: deskAttachSegText, Text: turn.RetryError, Error: true})
			turn.RetryError = ""
		}
	}
	for i := range turn.Segments {
		seg := &turn.Segments[i]
		switch seg.Kind {
		case deskAttachSegThinking, deskAttachSegText:
			seg.Streaming = false
		case deskAttachSegTool:
			if markToolsStopped && seg.Tool != nil && !seg.Tool.Done {
				seg.Tool.Done = true
				seg.Tool.Error = true
			}
		}
	}
}

func closeStreamingNonToolSegments(turn *deskAttachItem) {
	for i := range turn.Segments {
		seg := &turn.Segments[i]
		if seg.Kind == deskAttachSegThinking || seg.Kind == deskAttachSegText {
			seg.Streaming = false
		}
	}
}

func appendTurnThinkingDelta(turn *deskAttachItem, delta string, truncated bool) {
	if delta == "" {
		return
	}
	if n := len(turn.Segments); n > 0 {
		last := &turn.Segments[n-1]
		if last.Kind == deskAttachSegThinking && last.Streaming {
			last.Text += delta
			if truncated {
				last.Truncated = true
			}
			return
		}
	}
	turn.Segments = append(turn.Segments, deskAttachSegment{
		Kind:      deskAttachSegThinking,
		Text:      delta,
		Streaming: true,
		Truncated: truncated,
	})
}

func appendTurnTextDelta(turn *deskAttachItem, delta string, truncated bool) {
	if delta == "" {
		return
	}
	// Close any active streaming thinking block once assistant text starts.
	if n := len(turn.Segments); n > 0 {
		last := &turn.Segments[n-1]
		if last.Kind == deskAttachSegThinking && last.Streaming {
			last.Streaming = false
		} else if last.Kind == deskAttachSegText && last.Streaming {
			last.Text += delta
			if truncated {
				last.Truncated = true
			}
			return
		}
	}
	turn.Segments = append(turn.Segments, deskAttachSegment{
		Kind:      deskAttachSegText,
		Text:      delta,
		Streaming: true,
		Truncated: truncated,
	})
}

func finalizeTurnAssistantMessage(turn *deskAttachItem, ev DeskUIEvent) {
	var openText *deskAttachSegment
	for i := len(turn.Segments) - 1; i >= 0; i-- {
		seg := &turn.Segments[i]
		if seg.Kind == deskAttachSegThinking && seg.Streaming {
			seg.Streaming = false
		} else if seg.Kind == deskAttachSegText && seg.Streaming && openText == nil {
			openText = seg
		}
	}
	if openText != nil {
		if ev.Text != "" {
			openText.Text = ev.Text
		}
		openText.Streaming = false
		openText.Error = ev.Error
		if ev.Truncated {
			openText.Truncated = true
		}
	} else if ev.Text != "" {
		turn.Segments = append(turn.Segments, deskAttachSegment{
			Kind:      deskAttachSegText,
			Text:      ev.Text,
			Streaming: false,
			Error:     ev.Error,
			Truncated: ev.Truncated,
		})
	}
	if ev.Provider != "" {
		turn.Provider = ev.Provider
	}
	if ev.Model != "" {
		turn.Model = ev.Model
	}
	if !ev.At.IsZero() {
		turn.At = ev.At
	}
}

func applyTurnToolEvent(turn *deskAttachItem, ev DeskUIEvent) {
	if turn.toolsByID == nil {
		turn.toolsByID = map[string]int{}
	}
	callID := ev.ToolCallID
	if callID == "" {
		callID = fmt.Sprintf("tool-%d", ev.Seq)
	}
	idx, exists := turn.toolsByID[callID]
	if !exists {
		closeStreamingNonToolSegments(turn)
		tool := &deskAttachTool{
			CallID: callID,
			Name:   firstNonEmpty(ev.ToolName, "tool"),
		}
		turn.Segments = append(turn.Segments, deskAttachSegment{
			Kind: deskAttachSegTool,
			Tool: tool,
		})
		idx = len(turn.Segments) - 1
		turn.toolsByID[callID] = idx
	}
	tool := turn.Segments[idx].Tool
	if ev.ToolName != "" {
		tool.Name = ev.ToolName
	}
	if ev.ToolSummary != "" {
		tool.Summary = ev.ToolSummary
	}
	if ev.Truncated {
		tool.Truncated = true
	}
	if ev.Kind == DeskUIEventToolEnd {
		tool.Done = true
		tool.Error = ev.Error
	}
}

func (m *deskAttachModel) settleTurnsForInput(inputID string, settleAll bool) {
	for _, it := range m.items {
		if it.Kind != deskAttachItemAssistant || !it.Streaming {
			continue
		}
		if settleAll || inputID == "" || it.InputID == inputID {
			closeTurnOpenSegments(it, settleAll)
		}
	}
}

func (m *deskAttachModel) applyInputStateEvent(ev DeskUIEvent, fromSnapshot bool) {
	errMsg := ""
	if ev.Error || ev.InputState == DeskInputRejected || ev.InputState == DeskInputUncertain {
		errMsg = firstNonEmpty(ev.Notice, ev.Reason)
	}
	entry := m.ensureUserItem(ev.InputID, ev.ClientID, ev.Text, ev.At, ev.InputState, errMsg, ev.Truncated, false)
	if ev.InputState == DeskInputReconciled {
		entry.ReconcileNote = formatReconcileSummary(ev.Reason, ev.Notice)
	}
	if fromSnapshot {
		return
	}
	switch ev.InputState {
	case DeskInputInFlight, DeskInputAccepted:
		if ev.InputID != "" {
			m.activeInputID = ev.InputID
		}
		m.busy = true
		m.phase = deskDaemonPhaseBusy
	case DeskInputCompleted, DeskInputRejected, DeskInputUncertain:
		if m.activeInputID == "" || m.activeInputID == ev.InputID {
			m.activeInputID = ""
			m.busy = false
			if m.alive && m.phase == deskDaemonPhaseBusy {
				m.phase = deskDaemonPhaseIdle
			}
		}
		if ev.InputState == DeskInputUncertain {
			m.settleTurnsForInput(ev.InputID, true)
		} else if ev.InputState == DeskInputRejected {
			m.settleTurnsForInput(ev.InputID, false)
		}
	}

	if ev.InputState == DeskInputUncertain && ev.InputID != "" {
		found := false
		for i := range m.uncertain {
			if m.uncertain[i].InputID == ev.InputID {
				found = true
				if ev.Notice != "" {
					m.uncertain[i].Error = ev.Notice
				}
				break
			}
		}
		if !found {
			m.uncertain = append(m.uncertain, DeskInputRecord{
				InputID:     ev.InputID,
				Text:        entry.Text,
				Attachments: slices.Clone(entry.Attachments),
				State:       DeskInputUncertain,
				Error:       ev.Notice,
			})
		}
	} else if ev.InputState == DeskInputReconciled && ev.InputID != "" {
		m.uncertain = slices.DeleteFunc(m.uncertain, func(r DeskInputRecord) bool {
			return r.InputID == ev.InputID
		})
	}
}

func (m *deskAttachModel) mergeLiveHandoffRefs(refs []DeskHandoffRef, overflow int) {
	if len(refs) == 0 {
		return
	}
	seen := make(map[string]bool, len(m.handoffRefs))
	for _, r := range m.handoffRefs {
		seen[r.Kind+"\x00"+r.ID] = true
	}
	for _, r := range refs {
		if m.ackedIDs[r.ID] {
			continue
		}
		key := r.Kind + "\x00" + r.ID
		if !seen[key] {
			seen[key] = true
			m.handoffRefs = append(m.handoffRefs, r)
		}
	}
	if overflow > m.handoffOverflow {
		m.handoffOverflow = overflow
	}
}

func (m *deskAttachModel) applyEvent(ev DeskUIEvent, fromSnapshot bool) {
	if !fromSnapshot {
		if !ev.At.IsZero() {
			m.lastEventAt = ev.At
		}
		if ev.SessionID != "" {
			m.sessionID = ev.SessionID
		}
		if ev.Generation != "" {
			m.generation = ev.Generation
		}
	}

	switch ev.Kind {
	case DeskUIEventInputAdmitted:
		it := m.ensureUserItem(ev.InputID, ev.ClientID, ev.Text, ev.At, firstNonEmpty(ev.InputState, DeskInputAdmitted), "", ev.Truncated, false)
		if len(ev.Attachments) > 0 {
			it.Attachments = slices.Clone(ev.Attachments)
		}
		if ev.ReplyTo != nil {
			it.ReplyTo = ev.ReplyTo
		}

	case DeskUIEventInputState:
		m.applyInputStateEvent(ev, fromSnapshot)

	case DeskUIEventTurnStart:
		if !fromSnapshot && ev.Lane == "" { // a parallel lane runs beside the main turn
			m.busy = true
			m.phase = deskDaemonPhaseBusy
			if ev.InputID != "" {
				m.activeInputID = ev.InputID
			}
		}
		turn := m.ensureTurnItem(ev.TurnID, ev)
		turn.Streaming = true

	case DeskUIEventAssistantThinkingDelta:
		turn := m.ensureTurnItem(ev.TurnID, ev)
		turn.Retrying, turn.RetryError = false, ""
		appendTurnThinkingDelta(turn, ev.Delta, ev.Truncated)

	case DeskUIEventAssistantTextDelta:
		turn := m.ensureTurnItem(ev.TurnID, ev)
		turn.Retrying, turn.RetryError = false, ""
		appendTurnTextDelta(turn, ev.Delta, ev.Truncated)

	case DeskUIEventAssistantMessage:
		turn := m.ensureTurnItem(ev.TurnID, ev)
		turn.Retrying, turn.RetryError = false, ""
		finalizeTurnAssistantMessage(turn, ev)

	case DeskUIEventToolStart, DeskUIEventToolUpdate, DeskUIEventToolEnd:
		turn := m.ensureTurnItem(ev.TurnID, ev)
		turn.Retrying, turn.RetryError = false, ""
		applyTurnToolEvent(turn, ev)

	case DeskUIEventTurnRetry:
		turn := m.ensureTurnItem(ev.TurnID, ev)
		turn.Streaming = true
		turn.Retrying, turn.RetryAttempt, turn.RetryMax = true, ev.Attempt, ev.MaxAttempts
		turn.RetryError = ev.Notice
		// The failed attempt's error leaves the segments, so four attempts
		// at one limit don't stack up as four errors in the turn.
		if n := len(turn.Segments); n > 0 && turn.Segments[n-1].Kind == deskAttachSegText && turn.Segments[n-1].Error {
			turn.RetryError = turn.Segments[n-1].Text
			turn.Segments = turn.Segments[:n-1]
		}
		closeStreamingNonToolSegments(turn)
		if !fromSnapshot && ev.Lane == "" {
			m.busy = true
			m.phase = deskDaemonPhaseBusy
		}

	case DeskUIEventTurnEnd:
		if !fromSnapshot && ev.Lane == "" {
			m.busy = false
			if m.alive && m.phase == deskDaemonPhaseBusy {
				m.phase = deskDaemonPhaseIdle
			}
			if ev.InputID != "" && ev.InputID == m.activeInputID {
				m.activeInputID = ""
			}
		}
		if turn, ok := m.turnsByID[ev.TurnID]; ok {
			closeTurnOpenSegments(turn, false)
		}

	case DeskUIEventHandoffRefs:
		m.appendItem(&deskAttachItem{
			Kind:        deskAttachItemHandoff,
			At:          ev.At,
			Refs:        slices.Clone(ev.Refs),
			Overflow:    ev.RefsOverflow,
			WakeThrough: ev.WakeThrough,
		})
		if !fromSnapshot {
			m.mergeLiveHandoffRefs(ev.Refs, ev.RefsOverflow)
		}

	case DeskUIEventDeskAck:
		for _, id := range ev.AckIDs {
			m.ackedIDs[id] = true
		}
		if !fromSnapshot && len(ev.AckIDs) > 0 {
			m.handoffRefs = slices.DeleteFunc(m.handoffRefs, func(r DeskHandoffRef) bool {
				return m.ackedIDs[r.ID]
			})
		}
		notice := ev.Notice
		if notice == "" && len(ev.AckIDs) > 0 {
			notice = "acknowledged " + strings.Join(ev.AckIDs, ", ")
		}
		m.appendItem(&deskAttachItem{
			Kind:   deskAttachItemAck,
			At:     ev.At,
			AckIDs: slices.Clone(ev.AckIDs),
			Notice: notice,
		})

	case DeskUIEventSessionRotated:
		if !fromSnapshot {
			wasRotating := m.rotating || m.rotateRequested || m.phase == deskDaemonPhaseRotating
			m.rotating = false
			m.rotateRequested = false
			if ev.NewSessionID != "" {
				m.sessionID = ev.NewSessionID
			}
			if m.alive && m.phase == deskDaemonPhaseRotating {
				m.phase = deskDaemonPhaseIdle
			}
			if wasRotating {
				m.setStatus("Model context rotated; earlier timeline preserved.", "ok")
			}
		}
		m.appendItem(&deskAttachItem{
			Kind:         deskAttachItemRotated,
			At:           ev.At,
			OldSessionID: ev.OldSessionID,
			NewSessionID: ev.NewSessionID,
			Reason:       ev.Reason,
			Notice:       ev.Notice,
		})

	case DeskUIEventDaemonNotice:
		if !fromSnapshot && ev.Error && (m.rotating || m.rotateRequested || m.phase == deskDaemonPhaseRotating) {
			m.rotating = false
			m.rotateRequested = false
			if m.alive && m.phase == deskDaemonPhaseRotating {
				m.phase = deskDaemonPhaseIdle
			}
		}
		m.appendItem(&deskAttachItem{
			Kind:   deskAttachItemNotice,
			At:     ev.At,
			Reason: ev.Reason,
			Notice: firstNonEmpty(ev.Notice, "daemon notice"),
			Error:  ev.Error,
		})
	}
}

// ApplyLiveEvent validates (stream_id, seq) monotonicity, deduplicates already
// applied sequence numbers, and folds one live event into the model. Returns
// needReset=true if the event belongs to a different stream_id.
func (m *deskAttachModel) ApplyLiveEvent(ev DeskUIEvent) (needReset bool) {
	if ev.StreamID != "" && m.streamID != "" && ev.StreamID != m.streamID {
		return true
	}
	if ev.Seq > 0 && ev.Seq <= m.lastSeq {
		return false
	}
	if ev.StreamID != "" {
		m.streamID = ev.StreamID
	}
	if ev.Seq > m.lastSeq {
		m.lastSeq = ev.Seq
		if m.streamID != "" {
			m.cursor = FormatDeskUICursor(m.streamID, m.lastSeq)
		}
	}
	m.applyEvent(ev, false)
	return false
}

func (m *deskAttachModel) reconcileReplayedTurns(st DeskDaemonStatus) {
	activeInput := firstNonEmpty(st.ActiveInput, st.InFlightInput)
	var keep *deskAttachItem
	if st.Alive && st.Busy {
		for i := len(m.items) - 1; i >= 0; i-- {
			it := m.items[i]
			if it.Kind != deskAttachItemAssistant || !it.Streaming {
				continue
			}
			if activeInput == "" || it.InputID == activeInput {
				keep = it
				break
			}
		}
	}
	for _, it := range m.items {
		if it.Kind == deskAttachItemAssistant && it.Streaming && it != keep {
			closeTurnOpenSegments(it, true)
		}
	}
}

// ApplySnapshot rebuilds the render-only timeline and live daemon metadata from
// an authoritative snapshot while strictly preserving client-owned composer
// draft text and its stable input_id.
func (m *deskAttachModel) ApplySnapshot(snap DeskDaemonSnapshot) {
	m.items = nil
	m.inputsByID = map[string]*deskAttachItem{}
	m.turnsByID = map[string]*deskAttachItem{}
	m.ackedIDs = map[string]bool{}

	for _, ev := range snap.Events {
		m.applyEvent(ev, true)
	}
	for _, rec := range snap.Inputs {
		if rec.InputID == "" {
			continue
		}
		_, inTimeline := m.inputsByID[rec.InputID]
		isActive := rec.State == DeskInputAdmitted || rec.State == DeskInputInFlight ||
			rec.State == DeskInputAccepted || rec.State == DeskInputUncertain
		if inTimeline || isActive {
			it := m.ensureUserItem(rec.InputID, rec.ClientID, rec.Text, rec.AdmittedAt, rec.State, rec.Error, false, true)
			if len(rec.Attachments) > 0 {
				it.Attachments = slices.Clone(rec.Attachments)
			}
			if rec.ReplyTo != nil {
				it.ReplyTo = rec.ReplyTo
			}
			if rec.State == DeskInputReconciled {
				it.ReconcileNote = formatReconcileSummary(rec.ReconcileDecision, rec.ReconcileNote)
			}
		}
	}

	st := snap.Status
	m.alive = st.Alive
	m.phase = firstNonEmpty(st.Phase, deskDaemonPhaseNone)
	m.busy = st.Busy
	m.rotating = m.phase == deskDaemonPhaseRotating
	if !m.rotating {
		m.rotateRequested = false
	}
	m.pid = st.PID
	m.childPID = st.ChildPID
	m.daemonErr = st.Error
	m.sessionID = st.SessionID
	m.generation = st.Generation
	m.activeInputID = firstNonEmpty(st.ActiveInput, st.InFlightInput)
	m.pendingInputs = st.PendingInputs
	m.streamID = firstNonEmpty(snap.StreamID, st.StreamID)
	m.baseSeq = snap.BaseSeq
	m.lastSeq = snap.LastSeq
	m.cursor = firstNonEmpty(snap.Cursor, FormatDeskUICursor(m.streamID, m.lastSeq))
	m.hasMoreBefore = snap.HasMoreBefore
	m.uncertain = slices.Clone(snap.UncertainInputs)
	m.handoffRefs = slices.Clone(snap.HandoffRefs)
	m.handoffOverflow = snap.HandoffOverflow
	m.resyncCount++

	m.reconcileReplayedTurns(st)
	if m.alive {
		if m.conn == deskAttachConnOffline {
			m.conn = deskAttachConnConnecting
		}
		if m.statusConn && m.conn != deskAttachConnLive {
			// The daemon answered, so it isn't offline any more; the stream
			// still has to come up before the desk can call itself live.
			m.setConnStatus("Reconnecting to desk daemon — draft preserved", "warn")
		}
	} else {
		m.conn = deskAttachConnOffline
	}
}

func (m *deskAttachModel) ApplyConnState(state deskAttachConnState, detail string) {
	m.conn = state
	switch state {
	case deskAttachConnLive:
		m.alive = true
		if m.phase == deskDaemonPhaseNone {
			m.phase = deskDaemonPhaseIdle
		}
		if detail != "" {
			m.setStatus(detail, "ok")
		} else {
			m.clearConnStatus()
		}
	case deskAttachConnReconnecting:
		if detail != "" {
			m.setConnStatus("Reconnecting ("+detail+") — draft preserved", "warn")
		} else {
			m.setConnStatus("Reconnecting to desk daemon — draft preserved", "warn")
		}
	case deskAttachConnOffline:
		m.alive = false
		m.busy = false
		m.rotating = false
		m.rotateRequested = false
		if detail != "" {
			m.setConnStatus("Desk daemon offline ("+detail+") — draft preserved", "warn")
		} else {
			m.setConnStatus("Desk daemon offline — waiting to reconnect (draft preserved)", "warn")
		}
	}
}

func (m *deskAttachModel) ApplyResetRequired(reason string) {
	msg := "Stream cursor reset required — resyncing snapshot (draft preserved)"
	if reason != "" {
		msg = fmt.Sprintf("Stream reset (%s) — resyncing snapshot (draft preserved)", reason)
	}
	m.setConnStatus(msg, "warn")
}

func (m *deskAttachModel) appendLocalNotice(text string, isErr bool) {
	m.appendItem(&deskAttachItem{
		Kind:   deskAttachItemNotice,
		At:     m.now().UTC(),
		Notice: text,
		Error:  isErr,
		Local:  true,
	})
}

func (m *deskAttachModel) ApplySubmitResult(inputID, text string, rec DeskInputRecord, deduped bool, err error) {
	m.ApplySubmitResultWithRefs(inputID, text, nil, rec, deduped, err)
}

func (m *deskAttachModel) ApplySubmitResultWithRefs(inputID, text string, storedRefs []DeskAttachmentRef, rec DeskInputRecord, deduped bool, err error) {
	m.draft.Sending = false
	if len(storedRefs) > 0 {
		for i := 0; i < len(storedRefs) && i < len(m.draft.Attachments); i++ {
			if storedRefs[i].ID != "" && m.draft.Attachments[i].Ref.SHA256 == storedRefs[i].SHA256 {
				m.draft.Attachments[i].Ref = storedRefs[i]
			}
		}
	}
	if err != nil {
		var de *DeskDaemonError
		if errors.As(err, &de) && de.Code == DeskDaemonCodeConflict {
			// Conflicting payload for an old ID: keep the user's draft text and
			// assign a fresh input_id so they can explicitly re-submit.
			m.draft.AttemptedRaw = ""
			m.draft.AttemptedText = ""
			m.draft.AttemptedAttachmentSig = ""
			if m.draft.HasContent() {
				m.draft.InputID = m.newID()
			}
			m.setStatus("Input ID conflict: "+de.Error()+" — draft preserved with fresh ID", "err")
			return
		}
		if errors.As(err, &de) && de.Code == DeskDaemonCodeBadRequest {
			m.setStatus("Submit rejected: "+de.Error(), "err")
			return
		}
		// A failed submit doesn't move the connection state: the stream loop
		// owns it, and it'll report the drop — and the reconnect — itself.
		// Preserve exact draft text, attachments, AND stable input_id for idempotent retry.
		m.setStatus(fmt.Sprintf("Submit failed (%v) — draft preserved; press Enter to retry (%s)", err, shortDisplayID(inputID)), "warn")
		return
	}

	it := m.ensureUserItem(rec.InputID, rec.ClientID, rec.Text, rec.AdmittedAt, rec.State, rec.Error, false, false)
	if len(rec.Attachments) > 0 {
		it.Attachments = slices.Clone(rec.Attachments)
	}
	if rec.ReplyTo != nil {
		it.ReplyTo = rec.ReplyTo
	}
	if m.draft.InputID == inputID &&
		m.draft.Text == m.draft.AttemptedRaw &&
		m.draft.AttemptedText == text &&
		m.draft.AttachmentSignature() == m.draft.AttemptedAttachmentSig {
		m.clearDraft()
	}
	if deduped {
		m.setStatus("Already admitted (idempotent retry deduped: "+shortDisplayID(rec.InputID)+")", "ok")
	} else {
		m.setStatus("Admitted "+shortDisplayID(rec.InputID), "ok")
	}
	m.stickToBottom = true
}

// Register the read on the UI thread before returning the asynchronous action.
// Enter cannot send or replace this draft until every result has been applied.
func (m *deskAttachModel) beginImageRead(act deskAttachAction) deskAttachAction {
	if m.draft.Sending {
		m.setStatus("Submission already in flight…", "warn")
		return deskAttachAction{}
	}
	if m.draft.pendingImageReads >= deskAttachmentMaxPerMessage {
		m.setStatus("Wait for the pending image reads to finish.", "warn")
		return deskAttachAction{}
	}
	if act.Kind == deskAttachActionPasteImage {
		if len(m.draft.Attachments) >= deskAttachmentMaxPerMessage {
			m.setStatus(fmt.Sprintf("Maximum %d images per message.", deskAttachmentMaxPerMessage), "warn")
			return deskAttachAction{}
		}
		m.setStatus("Reading image from clipboard…", "")
	} else {
		m.setStatus("Loading image attachment…", "")
	}
	m.draft.pendingImageReads++
	return act
}

func (m *deskAttachModel) ApplyStagedAttachments(atts []deskStagedAttachment, fallbackText string, explicit bool, err error) {
	m.draft.pendingImageReads--
	if err != nil {
		m.setStatus("Image attach failed: "+err.Error(), "err")
		return
	}
	if len(atts) == 0 {
		if fallbackText != "" && !explicit {
			if m.KeybindMode() == deskAttachKeybindVim && !m.draft.Sending {
				m.vimEnsureInsertUndoSnap()
			}
			m.draft.Insert(fallbackText, m.newID)
			m.setStatus("Inserted pasted path as text.", "")
			if m.KeybindMode() == deskAttachKeybindVim && m.VimSubmode() == deskAttachVimNormal {
				m.vimFlushInsertUndoSnap()
				m.draft.Cursor = vimClampNormalPos(m.draft.runes(), m.draft.Cursor)
			}
		}
		return
	}
	added := 0
	var lastRef DeskAttachmentRef
	var addErr error
	for _, att := range atts {
		if aerr := m.draft.AddAttachment(att, m.newID); aerr != nil {
			addErr = aerr
			break
		}
		lastRef = att.Ref
		added++
	}
	if addErr != nil && added == 0 {
		m.setStatus("Image attach refused: "+addErr.Error(), "err")
		return
	}
	if added == 1 && addErr == nil {
		m.setStatus(fmt.Sprintf("Attached %s (%d/%d · Ctrl-X to remove)", formatDeskAttachmentSummary(lastRef), len(m.draft.Attachments), deskAttachmentMaxPerMessage), "ok")
		return
	}
	if addErr != nil {
		m.setStatus(fmt.Sprintf("Attached %d image(s) (%d/%d); %v", added, len(m.draft.Attachments), deskAttachmentMaxPerMessage, addErr), "warn")
		return
	}
	m.setStatus(fmt.Sprintf("Attached %d images (%d/%d · Ctrl-X to remove)", added, len(m.draft.Attachments), deskAttachmentMaxPerMessage), "ok")
}

func (m *deskAttachModel) RemoveLastAttachment() bool {
	if m.draft.Sending {
		m.setStatus("Submission already in flight…", "warn")
		return false
	}
	if len(m.draft.Attachments) == 0 {
		m.setStatus("No pending image attachments.", "")
		return false
	}
	removed, ok := m.draft.RemoveAttachment(len(m.draft.Attachments)-1, m.newID)
	if !ok {
		return false
	}
	m.setStatus(fmt.Sprintf("Removed %s (%d/%d attached)", sanitizeDeskAttachmentName(removed.Ref.Name, removed.Ref.MIMEType), len(m.draft.Attachments), deskAttachmentMaxPerMessage), "")
	return true
}

func formatReconcileSummary(decision, note string) string {
	decision = strings.TrimSpace(decision)
	note = strings.TrimSpace(note)
	switch {
	case decision != "" && note != "":
		return decision + ": " + note
	case note != "":
		return note
	default:
		return decision
	}
}

func (m *deskAttachModel) ApplyRotateResult(reqGen string, st DeskDaemonStatus, err error) {
	// Ignore stale replies belonging to an earlier generation once a newer
	// generation has already been observed via stream or snapshot.
	if reqGen != "" && m.generation != "" && reqGen != m.generation {
		return
	}
	if err != nil {
		m.rotating = false
		m.rotateRequested = false
		m.setStatus("Rotate refused: "+err.Error(), "err")
		return
	}
	// Ignore stale pre-rotation replies from c.Rotate that land after a live
	// session_rotated event, failure notice, or snapshot resync already settled
	// the rotation or advanced to a newer generation/session.
	if st.Phase != deskDaemonPhaseRotating {
		m.rotating = false
		m.rotateRequested = false
		return
	}
	if !m.rotateRequested {
		return
	}
	if m.generation != "" && st.Generation != "" && m.generation != st.Generation {
		return
	}
	if st.Rotation != nil && st.Rotation.OldSessionID != "" && m.sessionID != "" && m.sessionID != st.Rotation.OldSessionID {
		return
	}
	m.rotating = true
	m.phase = deskDaemonPhaseRotating
	if m.generation == "" && st.Generation != "" {
		m.generation = st.Generation
	}
	m.setStatus("Rotating model context (timeline preserved)…", "warn")
}

func (m *deskAttachModel) ApplyReconcileResult(rec DeskInputRecord, err error) {
	if err != nil {
		m.setStatus("Reconcile failed: "+err.Error(), "err")
		return
	}
	m.uncertain = slices.DeleteFunc(m.uncertain, func(r DeskInputRecord) bool {
		return r.InputID == rec.InputID
	})
	it := m.ensureUserItem(rec.InputID, rec.ClientID, rec.Text, rec.AdmittedAt, rec.State, rec.Error, false, true)
	it.ReconcileNote = formatReconcileSummary(rec.ReconcileDecision, rec.ReconcileNote)
	m.setStatus(fmt.Sprintf("Reconciled %s (%s)", shortDisplayID(rec.InputID), firstNonEmpty(rec.ReconcileDecision, "acknowledged")), "ok")
}

func (m *deskAttachModel) ApplyInputsResult(inputs []DeskInputRecord, err error) {
	if err != nil {
		m.setStatus("Inputs check failed: "+err.Error(), "err")
		return
	}
	var unc []DeskInputRecord
	for _, rec := range inputs {
		if rec.State == DeskInputUncertain {
			unc = append(unc, rec)
		}
	}
	m.uncertain = unc
	if len(unc) == 0 {
		m.appendLocalNotice("No uncertain inputs awaiting reconciliation.", false)
		m.setStatus("No uncertain inputs.", "ok")
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Uncertain inputs (%d) — never auto-resent:\n", len(unc))
	for _, r := range unc {
		seen := "not confirmed in session log"
		if r.SessionConfirmed {
			seen = "seen in session log"
		}
		preview := deskAttachTruncateRunes(strings.Join(strings.Fields(rpcViewRedact(r.Text)), " "), 80)
		fmt.Fprintf(&b, "  • %s (%s): %s\n", r.InputID, seen, preview)
	}
	b.WriteString("Use `/reconcile <input_id> [decision] [note]` or `/reconcile copy-text <input_id>` (text only; reattach images separately).")
	m.appendLocalNotice(b.String(), false)
	m.setStatus(fmt.Sprintf("%d uncertain input(s) awaiting /reconcile", len(unc)), "warn")
}

func (m *deskAttachModel) ApplyAckResult(acks []deskAck, err error) {
	if err != nil {
		m.setStatus("Ack failed: "+err.Error(), "err")
		return
	}
	parts := make([]string, 0, len(acks))
	for _, a := range acks {
		m.ackedIDs[a.ID] = true
		if a.Already {
			parts = append(parts, a.ID+" (already)")
		} else {
			parts = append(parts, a.ID)
		}
	}
	m.handoffRefs = slices.DeleteFunc(m.handoffRefs, func(r DeskHandoffRef) bool {
		return m.ackedIDs[r.ID]
	})
	if len(parts) == 0 {
		m.setStatus("Nothing acknowledged.", "")
		return
	}
	m.setStatus("Acknowledged: "+strings.Join(parts, ", "), "ok")
}

func (m *deskAttachModel) ApplyStatusResult(st DeskDaemonStatus, err error) {
	if err != nil {
		m.setStatus("Status check failed: "+err.Error(), "err")
		m.appendLocalNotice(fmt.Sprintf("Daemon status unavailable: %v (conn=%s cursor=%s)", err, m.conn, firstNonEmpty(m.cursor, "none")), true)
		return
	}
	m.alive = st.Alive
	m.phase = firstNonEmpty(st.Phase, deskDaemonPhaseNone)
	m.busy = st.Busy
	m.rotating = m.phase == deskDaemonPhaseRotating
	if !m.rotating {
		m.rotateRequested = false
	}
	m.pid = st.PID
	m.childPID = st.ChildPID
	m.sessionID = firstNonEmpty(st.SessionID, m.sessionID)
	m.generation = firstNonEmpty(st.Generation, m.generation)
	m.pendingInputs = st.PendingInputs
	summary := fmt.Sprintf("status: phase=%s alive=%v busy=%v pid=%d child=%d session=%s stream=%s last_seq=%d pending=%d uncertain=%d conn=%s resyncs=%d",
		st.Phase, st.Alive, st.Busy, st.PID, st.ChildPID,
		firstNonEmpty(st.SessionID, "-"),
		firstNonEmpty(st.StreamID, m.streamID, "-"),
		max(st.LastSeq, m.lastSeq),
		st.PendingInputs, st.UncertainInputs, m.conn, m.resyncCount)
	m.appendLocalNotice(summary, false)
	m.setStatus(fmt.Sprintf("Daemon %s (session %s · seq %d)", st.Phase, shortDisplayID(st.SessionID), max(st.LastSeq, m.lastSeq)), "ok")
}

// SubmitComposer executes a slash command or submits the current draft (text
// and/or staged image attachments) with its stable per-draft input_id.
func (m *deskAttachModel) SubmitComposer() deskAttachAction {
	if m.draft.Sending {
		m.setStatus("Submission already in flight…", "warn")
		return deskAttachAction{}
	}
	if m.draft.pendingImageReads > 0 {
		m.setStatus("Image read in progress — press Enter again when it finishes.", "warn")
		return deskAttachAction{}
	}
	m.confirmDetach = false
	raw := m.draft.Text
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" && len(m.draft.Attachments) == 0 {
		m.setStatus("Message cannot be empty.", "warn")
		return deskAttachAction{}
	}

	// Literal slash escape: "//foo" submits "/foo" as normal user text.
	if strings.HasPrefix(trimmed, "//") && !strings.Contains(raw, "\n") {
		text := strings.TrimPrefix(raw, "/")
		if strings.HasPrefix(raw, " ") {
			text = "/" + strings.TrimPrefix(trimmed, "//")
		}
		return m.beginPromptSubmit(text)
	}

	if strings.HasPrefix(trimmed, "/") && !strings.Contains(trimmed, "\n") {
		return m.execSlashCommand(trimmed)
	}
	return m.beginPromptSubmit(raw)
}

func (m *deskAttachModel) beginPromptSubmit(text string) deskAttachAction {
	raw := m.draft.Text
	attSig := m.draft.AttachmentSignature()
	if m.draft.InputID == "" {
		m.draft.InputID = m.newID()
	} else if (m.draft.AttemptedText != "" || m.draft.AttemptedAttachmentSig != "") &&
		(m.draft.AttemptedText != text || m.draft.AttemptedAttachmentSig != attSig) {
		m.draft.InputID = m.newID()
	}
	inputID := m.draft.InputID
	m.draft.AttemptedRaw = raw
	m.draft.AttemptedText = text
	m.draft.AttemptedAttachmentSig = attSig
	m.draft.Sending = true
	m.stickToBottom = true
	if len(m.draft.Attachments) > 0 {
		m.setStatus(fmt.Sprintf("Submitting %s (%d image(s))…", shortDisplayID(inputID), len(m.draft.Attachments)), "")
	} else {
		m.setStatus("Submitting "+shortDisplayID(inputID)+"…", "")
	}
	return deskAttachAction{
		Kind:        deskAttachActionSubmit,
		InputID:     inputID,
		Text:        text,
		Attachments: slices.Clone(m.draft.Attachments),
	}
}

func (m *deskAttachModel) execSlashCommand(line string) deskAttachAction {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return deskAttachAction{}
	}
	cmd := strings.ToLower(fields[0])
	args := fields[1:]
	if cmd == "/reconcile" && len(args) > 0 && (args[0] == "copy" || args[0] == "copy-text") {
		return m.copyUncertainText(args)
	}
	if cmd == "/parallel" {
		// Run the rest of the line at once in a parallel lane of its own,
		// beside the main conversation.
		text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.draft.Text), fields[0]))
		if text == "" && len(m.draft.Attachments) == 0 {
			m.setStatus("Usage: /parallel <message> runs it now in a lane of its own, beside the main conversation.", "warn")
			return deskAttachAction{}
		}
		act := m.beginPromptSubmit(text)
		act.Mode = deskInputModeParallel
		return act
	}
	if cmd == "/queue" {
		// Send the rest of the line after the running turn settles, rather
		// than steering it into that turn.
		text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.draft.Text), fields[0]))
		if text == "" && len(m.draft.Attachments) == 0 {
			m.setStatus("Usage: /queue <message> sends it after the current turn ends.", "warn")
			return deskAttachAction{}
		}
		act := m.beginPromptSubmit(text)
		act.Mode = deskInputModeQueue
		return act
	}
	// Consume the command, not the draft's images. Only explicit removal,
	// successful submission, or detaching should discard them.
	m.draft.ClearTextOnly(m.newID)
	m.editor.resetAfterDraftClear()

	switch cmd {
	case "/detach", "/quit", "/exit":
		m.clearDraft()
		m.quit = true
		m.setStatus("Detaching (background desk daemon stays running).", "")
		return deskAttachAction{}

	case "/new", "/rotate":
		fresh := true
		var reasonParts []string
		for _, a := range args {
			if a == "--resume" {
				fresh = false
				continue
			}
			if a == "--fresh" {
				fresh = true
				continue
			}
			reasonParts = append(reasonParts, a)
		}
		reason := strings.TrimSpace(strings.Join(reasonParts, " "))
		if reason == "" {
			reason = "manual"
		}
		m.rotateRequested = true
		m.setStatus("Requesting settled context rotation…", "warn")
		return deskAttachAction{
			Kind:       deskAttachActionRotate,
			Generation: m.generation,
			Fresh:      fresh,
			Reason:     reason,
		}

	case "/reconcile":
		if len(args) == 0 {
			m.setStatus("Checking uncertain inputs…", "")
			return deskAttachAction{Kind: deskAttachActionListUncertain}
		}
		inputID, decision, note, err := parseReconcileSlashArgs(args)
		if err != nil {
			m.setStatus(err.Error(), "warn")
			return deskAttachAction{}
		}
		m.setStatus("Reconciling "+shortDisplayID(inputID)+"…", "")
		return deskAttachAction{
			Kind:     deskAttachActionReconcile,
			InputID:  inputID,
			Decision: decision,
			Note:     note,
		}

	case "/ack":
		if len(args) == 0 {
			if len(m.handoffRefs) == 0 {
				m.appendLocalNotice("No pending handoff references to acknowledge. Usage: /ack <id>...", false)
				m.setStatus("No pending handoff references.", "")
			} else {
				ids := make([]string, 0, len(m.handoffRefs))
				for _, r := range m.handoffRefs {
					ids = append(ids, fmt.Sprintf("%s (%s)", r.ID, r.Kind))
				}
				m.appendLocalNotice("Pending handoff refs: "+strings.Join(ids, ", ")+"\nUsage: /ack <id>...", false)
				m.setStatus("Usage: /ack <id>...", "")
			}
			return deskAttachAction{}
		}
		m.setStatus("Acknowledging "+strings.Join(args, ", ")+"…", "")
		return deskAttachAction{Kind: deskAttachActionAck, IDs: args}

	case "/attach":
		return m.execAttachSlash(strings.TrimSpace(strings.TrimPrefix(line, fields[0])))

	case "/unattach":
		return m.execUnattachSlash(args)

	case "/status":
		m.setStatus("Checking desk daemon status…", "")
		return deskAttachAction{Kind: deskAttachActionStatus}

	case "/responses":
		return m.execResponsesSlash(args)

	case "/activity":
		return m.execActivitySlash(args)

	case "/thinking":
		m.toggleThinking()
		return deskAttachAction{}

	case "/keybinds":
		return m.execKeybindsSlash(args)

	case "/resync", "/reconnect":
		m.setConnStatus("Resyncing snapshot and live stream…", "warn")
		return deskAttachAction{Kind: deskAttachActionResync}

	case "/latest", "/bottom":
		m.stickToBottom = true
		m.setStatus("Following live stream.", "")
		return deskAttachAction{}

	case "/help", "/?":
		m.appendLocalNotice(deskAttachHelpText, false)
		m.stickToBottom = true
		m.setStatus("Showing client commands.", "")
		return deskAttachAction{}

	// Hard authority wall: this thin terminal client is strictly a chat client.
	// It never answers operator prompts/approvals, bypasses decision cards, or
	// stops the background desk daemon.
	case "/answer", "/approve", "/grant", "/confirm", "/deny", "/reject":
		msg := "Chat client only: decisions and approvals cannot be answered here; use `quartermaster board` or `quartermaster answer`."
		m.appendLocalNotice(msg, true)
		m.setStatus(msg, "err")
		return deskAttachAction{}

	case "/stop":
		// Stops the desk's current turn, never the daemon.
		m.setStatus("Stopping the current turn…", "")
		return deskAttachAction{Kind: deskAttachActionAbort}

	default:
		m.setStatus(fmt.Sprintf("Unknown command %q. Type /help for commands (prefix with '//' to send literal '/').", cmd), "warn")
		return deskAttachAction{}
	}
}

func (m *deskAttachModel) copyUncertainText(args []string) deskAttachAction {
	if len(args) != 2 {
		m.setStatus("Usage: /reconcile copy-text <input_id>", "warn")
		return deskAttachAction{}
	}
	if len(m.draft.Attachments) != 0 {
		m.setStatus("Remove the staged images before copying text to this draft.", "warn")
		return deskAttachAction{}
	}
	for _, rec := range m.uncertain {
		if rec.InputID != args[1] {
			continue
		}
		if rec.Text == "" {
			m.setStatus("This input has no text to copy. Reattach its images to compose a new message.", "warn")
			return deskAttachAction{}
		}
		if args[0] == "copy" && len(rec.Attachments) > 0 {
			m.setStatus("This input includes images. Use /reconcile copy-text <input_id> for the caption only.", "warn")
			return deskAttachAction{}
		}
		m.draft.SetFresh(rec.Text, m.newID)
		m.editor.resetAfterDraftClear()
		m.setStatus("Copied text only; reattach any original images before sending.", "ok")
		return deskAttachAction{}
	}
	m.setStatus(fmt.Sprintf("Unknown uncertain input_id %q (run /reconcile to list).", args[1]), "err")
	return deskAttachAction{}
}

func (m *deskAttachModel) execResponsesSlash(args []string) deskAttachAction {
	if len(args) == 0 {
		m.setResponsesOnly(!m.responsesOnly)
		return deskAttachAction{}
	}
	if len(args) != 1 {
		m.setStatus("Usage: /responses [on|off|all]", "warn")
		return deskAttachAction{}
	}
	switch strings.ToLower(args[0]) {
	case "on":
		m.setResponsesOnly(true)
	case "off", "all":
		m.setResponsesOnly(false)
	default:
		m.setStatus(fmt.Sprintf("Unknown /responses option %q (usage: /responses [on|off|all]).", args[0]), "err")
	}
	return deskAttachAction{}
}

func (m *deskAttachModel) execActivitySlash(args []string) deskAttachAction {
	if len(args) == 0 {
		m.setResponsesOnly(!m.responsesOnly)
		return deskAttachAction{}
	}
	if len(args) != 1 {
		m.setStatus("Usage: /activity [on|off]", "warn")
		return deskAttachAction{}
	}
	switch strings.ToLower(args[0]) {
	case "on", "all":
		m.setResponsesOnly(false)
	case "off":
		m.setResponsesOnly(true)
	default:
		m.setStatus(fmt.Sprintf("Unknown /activity option %q (usage: /activity [on|off]).", args[0]), "err")
	}
	return deskAttachAction{}
}

func (m *deskAttachModel) execKeybindsSlash(args []string) deskAttachAction {
	if len(args) == 0 {
		cur := string(m.KeybindMode())
		detail := fmt.Sprintf("Active keybinds: %s (available: default, emacs, vim). Use `/keybinds <default|emacs|vim>` to switch.", cur)
		m.appendLocalNotice(detail, false)
		m.setStatus(fmt.Sprintf("Keybinds: %s (usage: /keybinds default|emacs|vim)", cur), "")
		return deskAttachAction{}
	}
	if len(args) != 1 {
		m.setStatus("Usage: /keybinds [default|emacs|vim]", "warn")
		return deskAttachAction{}
	}
	mode, err := parseDeskKeybindsMode(args[0])
	if err != nil {
		m.setStatus(err.Error(), "err")
		return deskAttachAction{}
	}
	m.SetKeybindMode(mode)
	switch mode {
	case deskAttachKeybindVim:
		m.setStatus("Keybinds set to vim (INSERT — Esc for NORMAL; /detach or Ctrl-C when idle to detach).", "ok")
	case deskAttachKeybindDefault:
		m.setStatus("Keybinds set to default (standard line editing).", "ok")
	default:
		m.setStatus("Keybinds set to emacs.", "ok")
	}
	return deskAttachAction{}
}

func (m *deskAttachModel) execAttachSlash(rawArgs string) deskAttachAction {
	if rawArgs == "" {
		if len(m.draft.Attachments) == 0 {
			m.setStatus("No pending images. Press Alt+V / Ctrl-V to paste clipboard image, or /attach <path>.", "")
			return deskAttachAction{}
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Pending image attachments (%d/%d):\n", len(m.draft.Attachments), deskAttachmentMaxPerMessage)
		for i, a := range m.draft.Attachments {
			fmt.Fprintf(&b, "  %d. %s\n", i+1, formatDeskAttachmentSummary(a.Ref))
		}
		b.WriteString("Use Ctrl-X, Backspace (on empty input), `/attach rm <N>`, or `/attach clear` to remove.")
		m.appendLocalNotice(b.String(), false)
		m.setStatus(fmt.Sprintf("%d/%d image(s) staged", len(m.draft.Attachments), deskAttachmentMaxPerMessage), "")
		return deskAttachAction{}
	}
	fields := strings.Fields(rawArgs)
	switch strings.ToLower(fields[0]) {
	case "paste":
		return m.beginImageRead(deskAttachAction{Kind: deskAttachActionPasteImage})
	case "clear":
		n := m.draft.ClearAttachments(m.newID)
		if n == 0 {
			m.setStatus("No pending image attachments.", "")
		} else {
			m.setStatus(fmt.Sprintf("Cleared %d pending image(s).", n), "")
		}
		return deskAttachAction{}
	case "rm", "remove":
		return m.execUnattachSlash(fields[1:])
	}
	tokens := splitDeskPastedTokens(rawArgs)
	if len(tokens) == 0 {
		m.setStatus("Usage: /attach <path> | /attach paste | /attach rm <N> | /attach clear", "warn")
		return deskAttachAction{}
	}
	return m.beginImageRead(deskAttachAction{
		Kind:     deskAttachActionAttachPaths,
		Paths:    tokens,
		Explicit: true,
	})
}

func (m *deskAttachModel) execUnattachSlash(args []string) deskAttachAction {
	if len(args) == 0 {
		m.RemoveLastAttachment()
		return deskAttachAction{}
	}
	if strings.EqualFold(args[0], "all") {
		n := m.draft.ClearAttachments(m.newID)
		if n == 0 {
			m.setStatus("No pending image attachments.", "")
		} else {
			m.setStatus(fmt.Sprintf("Cleared %d pending image(s).", n), "")
		}
		return deskAttachAction{}
	}
	n, err := strconv.Atoi(args[0])
	if err != nil || n < 1 || n > len(m.draft.Attachments) {
		m.setStatus(fmt.Sprintf("Invalid attachment index %q (have %d attached).", args[0], len(m.draft.Attachments)), "warn")
		return deskAttachAction{}
	}
	removed, ok := m.draft.RemoveAttachment(n-1, m.newID)
	if ok {
		m.setStatus(fmt.Sprintf("Removed %s (%d/%d attached)", sanitizeDeskAttachmentName(removed.Ref.Name, removed.Ref.MIMEType), len(m.draft.Attachments), deskAttachmentMaxPerMessage), "")
	}
	return deskAttachAction{}
}

const deskAttachHelpText = `Client commands (chat client only — decisions stay in quartermaster board / answer):
  /new [--resume] [reason]          rotate settled model context (keeps timeline visible)
  /reconcile [<id> [decision] [n]]  list or reconcile uncertain inputs (or: /reconcile copy-text <id> for text only)
  /ack [<id>...]                    acknowledge relayed delegation results or manual desk notices
  /attach [<path>|paste|rm N|clear] attach local/clipboard image or manage pending images (max 4, 5 MiB)
  /unattach [N|all]                 remove last, Nth, or all pending image attachments (Ctrl-X)
  /status                           fetch live daemon status
  /queue <text>                     send after the current turn ends (Enter adds a message to a running turn)
  /parallel <text>                  run it now in a parallel lane of its own, beside the main conversation
  /stop                             stop the current turn (the daemon keeps running)
  /responses [on|off|all]           toggle or set responses-only mode (default on; hides thinking & tools, Ctrl-O)
  /activity [on|off]                toggle or set full thinking & tool activity visibility (Ctrl-O)
  /thinking                         expand thinking deltas (reveals activity if hidden) or collapse to muted (Ctrl-T)
  /keybinds [default|emacs|vim]     show or switch composer keybind mode (default, emacs, vim)
  /resync                           reload snapshot and reconnect live stream (Ctrl-R)
  /detach                           detach cleanly while leaving the background desk daemon running
  //<text>                          send literal text starting with '/'
Shortcuts: Enter send · Alt+Enter/Ctrl-J newline · Alt+V/Ctrl-V paste image · Ctrl-X remove image · PgUp/PgDn scroll · Ctrl-G live tail · Ctrl-O responses/activity · Ctrl-T thinking · Ctrl-C detach (Esc also detaches when idle outside vim)`

func parseReconcileSlashArgs(args []string) (inputID, decision, note string, err error) {
	if len(args) == 0 {
		return "", "", "", errors.New("usage: /reconcile <input_id> [decision] [note]")
	}
	inputID = args[0]
	decision = "acknowledged"
	decisionSet := false
	noteSet := false
	var pos []string
	for i := 1; i < len(args); i++ {
		switch {
		case args[i] == "--decision" && i+1 < len(args):
			i++
			decision = args[i]
			decisionSet = true
		case strings.HasPrefix(args[i], "--decision="):
			decision = strings.TrimPrefix(args[i], "--decision=")
			decisionSet = true
		case args[i] == "--note" && i+1 < len(args):
			i++
			note = args[i]
			noteSet = true
		case strings.HasPrefix(args[i], "--note="):
			note = strings.TrimPrefix(args[i], "--note=")
			noteSet = true
		default:
			pos = append(pos, args[i])
		}
	}
	if len(pos) > 0 {
		if !decisionSet && !noteSet && !strings.HasPrefix(pos[0], "-") {
			decision = pos[0]
			pos = pos[1:]
		}
		if len(pos) > 0 {
			extra := strings.Join(pos, " ")
			if note != "" {
				note += " " + extra
			} else {
				note = extra
			}
		}
	}
	if err := validDeskInputID(inputID); err != nil {
		return "", "", "", err
	}
	return inputID, decision, strings.TrimSpace(note), nil
}

// isIdleForEsc reports whether the attach client is idle enough for a bare Esc
// keypress to detach cleanly without disrupting an active turn or unsent draft.
func (m *deskAttachModel) isIdleForEsc() bool {
	return !m.draft.HasContent() && !m.draft.Sending && !m.busy && !m.rotating
}

// ApplyAbortResult reports a /stop.
func (m *deskAttachModel) ApplyAbortResult(st DeskDaemonStatus, err error) {
	if err != nil {
		m.setStatus("Stop failed: "+err.Error(), "err")
		return
	}
	m.busy = st.Busy
	m.setStatus("Stopped the current turn.", "ok")
}
