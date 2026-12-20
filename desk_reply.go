package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Replies in the desk chat.
//
// A reply names the message it answers by the id the UI event stream already
// keys that message on: a desk message's turn_id, or an operator or automated
// input's input_id. Both are written into every event of the message, so they
// hold across daemon restarts and model-session rotations, and still hold
// when a damaged ui-events.jsonl is rewritten under a new stream_id, which a
// (stream_id, seq) pair would not. A turn is also one message in the
// timeline but several events in the stream.
//
// Desk model sessions are disposable and a fresh one carries only the last
// few exchanges, so an id alone would point at something the model cannot
// see. The daemon therefore resolves the reference against its own timeline
// when it admits the input, keeps a bounded quote of the message on the input
// record, and puts a header and that quote ahead of the operator's text in
// everything the model is sent for the input: the prompt, a steer, the
// carried exchanges and a delegation hand-off's request. The text stored and
// shown in the timeline is what the operator typed.
//
// A reply is chat input like any other. It is never routed as a command
// (desk_route.go) and answers nothing but the conversation.

const (
	// deskSubmitReplyOp admits an input that carries a reply reference. It
	// is its own operation for the reason submit_with_attachments is: a
	// daemon built before it ignores unknown fields on "submit" but refuses
	// an unknown operation, so it turns a reply away instead of admitting
	// the text without what it replies to.
	deskSubmitReplyOp = "submit_reply"

	// The quote's bounds, as the Web UI set them when it wrote the quote
	// into the message text.
	deskReplyQuoteMaxChars = 600
	deskReplyQuoteMaxLines = 8
	// deskReplySelectionMaxBytes bounds the selection a client may send.
	deskReplySelectionMaxBytes = 16 << 10

	deskReplyWhoDesk   = "desk"
	deskReplyWhoYou    = "you"
	deskReplyWhoSystem = "system"
)

// DeskReplyTo is a submission's reference to the timeline message it replies
// to: exactly one of TurnID and InputID, and optionally the part of that
// message the operator selected.
type DeskReplyTo struct {
	TurnID  string `json:"turn_id,omitempty"`
	InputID string `json:"input_id,omitempty"`
	Quote   string `json:"quote,omitempty"`
}

// DeskReplyRef is a reply reference the daemon resolved at admission, kept on
// the input record and carried on its input_admitted event. Quote is the
// bounded quote the model is shown.
type DeskReplyRef struct {
	TurnID  string    `json:"turn_id,omitempty"`
	InputID string    `json:"input_id,omitempty"`
	Who     string    `json:"who"`
	At      time.Time `json:"at,omitzero"`
	Quote   string    `json:"quote"`
}

func (r DeskReplyTo) id() string { return firstNonEmpty(r.TurnID, r.InputID) }

func (r DeskReplyTo) String() string {
	if r.TurnID != "" {
		return fmt.Sprintf("turn_id %q", r.TurnID)
	}
	return fmt.Sprintf("input_id %q", r.InputID)
}

// validDeskReplyTo checks the shape of a submitted reference; nil is no
// reply.
func validDeskReplyTo(reply *DeskReplyTo) (*DeskReplyTo, error) {
	if reply == nil {
		return nil, nil
	}
	r := DeskReplyTo{TurnID: strings.TrimSpace(reply.TurnID), InputID: strings.TrimSpace(reply.InputID), Quote: reply.Quote}
	if (r.TurnID == "") == (r.InputID == "") {
		return nil, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "reply_to needs exactly one of turn_id or input_id"}
	}
	if !deskInputIDRE.MatchString(r.id()) {
		return nil, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid reply_to id (must match [a-zA-Z0-9][a-zA-Z0-9._-]{0,79})"}
	}
	if len(r.Quote) > deskReplySelectionMaxBytes {
		return nil, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("reply_to quote exceeds %d bytes", deskReplySelectionMaxBytes)}
	}
	return &r, nil
}

// deskInputPayloadHashWithReply folds a reply reference into the payload
// digest. An input with no reference keeps the digest it always had, so a
// retry of one admitted before references existed still dedupes.
func deskInputPayloadHashWithReply(text string, attachments []DeskAttachmentRef, reply *DeskReplyTo) string {
	base := deskInputPayloadHashWithAttachments(text, attachments)
	if reply == nil {
		return base
	}
	var b strings.Builder
	b.WriteString("desk-input-reply-v1\x00")
	b.WriteString(base)
	for _, f := range []string{reply.TurnID, reply.InputID, reply.Quote} {
		b.WriteByte('\x00')
		b.WriteString(strconv.Itoa(len(f)))
		b.WriteByte(':')
		b.WriteString(f)
	}
	return sha256Hex([]byte(b.String()))
}

// deskSubmitOp is the socket operation a submission goes under.
func deskSubmitOp(attachments, reply bool) string {
	switch {
	case reply:
		return deskSubmitReplyOp
	case attachments:
		return deskSubmitWithAttachmentsOp
	}
	return "submit"
}

var (
	deskReplyBlankRunRE = regexp.MustCompile(`\n{3,}`)
	// The header and quote the Web UI wrote into a reply's text before
	// replies had a field of their own.
	deskReplyInTextRE = regexp.MustCompile(`(?s)^\[replying to (?:the desk's message|my message|an automated update)(?: from [0-9]{1,2}:[0-9]{2})? \([A-Za-z0-9][A-Za-z0-9._:-]{0,127}\)\]\n(?:>[^\n]*\n?)+\n?(.*)$`)
)

// deskReplyNormalize is the Web UI's normalisation of text it quotes: one
// kind of line ending, no surrounding space, no runs of blank lines.
func deskReplyNormalize(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	return deskReplyBlankRunRE.ReplaceAllString(strings.TrimSpace(s), "\n\n")
}

// deskReplyExcerpt bounds a quote: enough to stand on its own for a model
// that has never seen the message, short enough to stay a reference.
func deskReplyExcerpt(raw string) string {
	lines := strings.Split(deskReplyNormalize(raw), "\n")
	cut := len(lines) > deskReplyQuoteMaxLines
	if cut {
		lines = lines[:deskReplyQuoteMaxLines]
	}
	out := []rune(strings.Join(lines, "\n"))
	if len(out) > deskReplyQuoteMaxChars {
		out = out[:deskReplyQuoteMaxChars]
		// Drop the word the bound cut into.
		i := len(out) - 1
		for i >= 0 && !unicode.IsSpace(out[i]) {
			i--
		}
		for i > 0 && unicode.IsSpace(out[i-1]) {
			i--
		}
		if i >= 0 {
			out = out[:i]
		}
		cut = true
	}
	if cut {
		return strings.TrimRightFunc(string(out), unicode.IsSpace) + " …"
	}
	return string(out)
}

// deskReplyLetters keeps the letters and digits of s.
func deskReplyLetters(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return r
		}
		return -1
	}, s)
}

func deskReplyWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }

// deskReplySourceSpan finds the part of message whose letters and digits are
// those of sel, and returns it as message has it: the selection's words with
// the source's own markup, punctuation and spacing, widened over the markup
// that touches its first and last word. It is "" when sel has no letters or
// digits or they do not occur in message in that order.
func deskReplySourceSpan(message, sel string) string {
	want := deskReplyLetters(sel)
	if want == "" {
		return ""
	}
	var (
		letters      strings.Builder
		starts, ends []int // byte offsets in message of each kept rune
	)
	for i, r := range message {
		if !deskReplyWordRune(r) {
			continue
		}
		letters.WriteRune(r)
		starts = append(starts, i)
		ends = append(ends, i+utf8.RuneLen(r))
	}
	at := strings.Index(letters.String(), want)
	if at < 0 {
		return ""
	}
	first := utf8.RuneCountInString(letters.String()[:at])
	last := first + utf8.RuneCountInString(want) - 1
	lo, hi := starts[first], ends[last]
	for lo > 0 {
		r, n := utf8.DecodeLastRuneInString(message[:lo])
		if unicode.IsSpace(r) || deskReplyWordRune(r) {
			break
		}
		lo -= n
	}
	for hi < len(message) {
		r, n := utf8.DecodeRuneInString(message[hi:])
		if unicode.IsSpace(r) || deskReplyWordRune(r) {
			break
		}
		hi += n
	}
	return message[lo:hi]
}

// deskReplyQuote picks what a reply quotes from message: the part the
// operator selected when it is part of the message, otherwise an excerpt of
// the message. The operator selects from the rendered message, where the
// Markdown markup is gone and the whitespace has moved, so a selection that
// is not a literal part of the source is located by its letters and digits
// and quoted as the source has it. What is quoted is always the message's
// own text, never the client's.
func deskReplyQuote(message, selected string) string {
	message = deskReplyNormalize(message)
	if sel := deskReplyNormalize(selected); sel != "" {
		if strings.Contains(message, sel) {
			return deskReplyExcerpt(sel)
		}
		if span := deskReplySourceSpan(message, sel); span != "" {
			return deskReplyExcerpt(span)
		}
	}
	return deskReplyExcerpt(message)
}

// deskReplyMessage is a timeline message as the Web UI shows it.
type deskReplyMessage struct {
	who  string
	at   time.Time
	text string
}

// findDeskReplyMessage reads the message reply names out of the UI event
// stream, the timeline every client renders. An input is its input_admitted
// event; a desk message is its turn: the turn's finished messages without
// their "[tool call: ...]" lines, then any text still streaming.
func findDeskReplyMessage(events []DeskUIEvent, reply DeskReplyTo) (deskReplyMessage, bool) {
	if reply.InputID != "" {
		for _, ev := range events {
			if ev.Kind != DeskUIEventInputAdmitted || ev.InputID != reply.InputID {
				continue
			}
			m := deskReplyMessage{who: deskReplyWhoYou, at: ev.At, text: ev.Text}
			// Inputs the system admits itself, told apart as the Web UI does.
			if deskAutomatedInput(ev.ClientID, ev.InputID) {
				m.who = deskReplyWhoSystem
			}
			if ev.ReplyTo == nil {
				if old := deskReplyInTextRE.FindStringSubmatch(m.text); old != nil {
					m.text = strings.TrimSpace(old[1])
				}
			}
			return m, true
		}
		return deskReplyMessage{}, false
	}
	m := deskReplyMessage{who: deskReplyWhoDesk}
	found := false
	var parts []string
	live, failed := "", ""
	retrying := false
	for _, ev := range events {
		if ev.TurnID != reply.TurnID {
			continue
		}
		switch ev.Kind {
		case DeskUIEventTurnStart, DeskUIEventAssistantTextDelta, DeskUIEventAssistantMessage:
			if !found {
				found, m.at = true, ev.At
			}
		}
		switch ev.Kind {
		case DeskUIEventAssistantTextDelta:
			if retrying {
				retrying, failed = false, "" // the next attempt is running
			}
			live += ev.Delta
		case DeskUIEventAssistantMessage:
			// A failure is held apart from the parts, as the web model holds
			// it: pi may retry it away, and a quote says it once either way.
			retrying = false
			body := strings.TrimSpace(deskAttachStripToolCallLines(ev.Text))
			if ev.Error {
				if body != "" {
					failed = body
				}
			} else {
				failed = ""
				if body != "" {
					parts = append(parts, body)
				}
			}
			live = ""
		case DeskUIEventTurnRetry:
			retrying, live = true, ""
			if failed == "" {
				failed = strings.TrimSpace(ev.Notice)
			}
		case DeskUIEventTurnEnd:
			retrying = false
			// A settled turn keeps unfinished text only when it has no
			// finished message.
			if len(parts) > 0 || failed != "" {
				live = ""
			}
		}
	}
	if tail := strings.TrimSpace(deskAttachStripToolCallLines(live)); tail != "" {
		parts = append(parts, tail)
	}
	if failed != "" {
		parts = append(parts, failed)
	}
	m.text = strings.Join(parts, "\n\n")
	return m, found
}

// resolveDeskReply turns a submitted reference into the one the daemon keeps,
// or refuses it when the timeline holds no such message or nothing of it to
// quote: a reply the model cannot be shown the subject of is not sent.
func resolveDeskReply(events []DeskUIEvent, reply DeskReplyTo) (*DeskReplyRef, error) {
	msg, ok := findDeskReplyMessage(events, reply)
	if !ok {
		return nil, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("reply_to names a message the desk timeline does not hold (%s)", reply)}
	}
	if strings.TrimSpace(msg.text) == "" {
		return nil, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("reply_to names a message with no text to quote (%s)", reply)}
	}
	return &DeskReplyRef{
		TurnID:  reply.TurnID,
		InputID: reply.InputID,
		Who:     msg.who,
		At:      msg.at,
		// The timeline's text is already redacted; a selection is the
		// client's.
		Quote: rpcViewRedact(deskReplyQuote(msg.text, reply.Quote)),
	}, nil
}

// context is what the model reads ahead of a reply's text: a header naming
// the message and a Markdown quote of it, the lines the Web UI used to write
// into the text itself.
func (r DeskReplyRef) context() string {
	who := "the desk's message"
	switch r.Who {
	case deskReplyWhoYou:
		who = "my message"
	case deskReplyWhoSystem:
		who = "an automated update"
	}
	var b strings.Builder
	b.WriteString("[replying to " + who)
	if !r.At.IsZero() {
		at := r.At.Local()
		fmt.Fprintf(&b, " from %d:%02d", at.Hour(), at.Minute())
	}
	fmt.Fprintf(&b, " (%s)]", firstNonEmpty(r.TurnID, r.InputID))
	for _, line := range strings.Split(strings.TrimSpace(r.Quote), "\n") {
		b.WriteString("\n>")
		if line != "" {
			b.WriteString(" " + line)
		}
	}
	return b.String()
}

// modelText is the input as the model reads it: a reply's context, then the
// operator's text. Without a reply it is the text.
func (r DeskInputRecord) modelText() string {
	if r.ReplyTo == nil {
		return r.Text
	}
	if strings.TrimSpace(r.Text) == "" {
		return r.ReplyTo.context()
	}
	return r.ReplyTo.context() + "\n\n" + r.Text
}
