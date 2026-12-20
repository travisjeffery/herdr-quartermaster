package main

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// Terminal input decoding, key dispatch, and flicker-free ANSI rendering for
// `quartermaster desk attach`. All daemon-supplied strings pass through
// rpcViewRedact / rpcViewSafe before rendering so untrusted output can never
// emit raw escape sequences or control characters into the operator terminal.

// deskAttachSplitKeys splits raw terminal bytes into logical key tokens while
// preserving partial UTF-8 runes, trailing lone ESC bytes, and incomplete
// CSI/SS3/Alt escape sequences across read boundaries. Callers must flush a
// deferred trailing 0x1b as a bare Esc key only after a short escape-timeout
// poll confirms no continuation bytes follow.
func deskAttachSplitKeys(b []byte) (keys []string, rest []byte) {
	for len(b) > 0 {
		switch {
		case b[0] == 0x1b:
			if len(b) == 1 {
				// Defer trailing lone ESC in rest so split sequences across
				// read boundaries (such as \x1b + [201~ at a 256-byte chunk
				// boundary, split arrows, or split Alt+Enter) reassemble whole.
				return keys, append([]byte(nil), b...)
			}
			switch b[1] {
			case '[':
				n := 2
				for n < len(b) && (b[n] < 0x40 || b[n] > 0x7e) {
					n++
				}
				if n >= len(b) {
					if len(b) < 32 {
						return keys, append([]byte(nil), b...)
					}
					// Oversized malformed CSI sequence: drop ESC and continue.
					b = b[1:]
					continue
				}
				n++ // include final byte
				keys = append(keys, string(b[:n]))
				b = b[n:]
			case 'O':
				if len(b) < 3 {
					return keys, append([]byte(nil), b...)
				}
				keys = append(keys, string(b[:3]))
				b = b[3:]
			case '\r', '\n':
				keys = append(keys, "\x1b\r")
				b = b[2:]
			case 0x1b:
				keys = append(keys, "\x1b")
				b = b[1:]
			default:
				// Treat ESC + char as a single Alt-chord token so unknown
				// chords (e.g. Alt+b, Alt+f, Alt+Backspace) never emit a bare
				// Esc that detaches an idle client.
				if b[1] >= utf8.RuneSelf {
					if !utf8.FullRune(b[1:]) {
						return keys, append([]byte(nil), b...)
					}
					_, n := utf8.DecodeRune(b[1:])
					keys = append(keys, string(b[:1+n]))
					b = b[1+n:]
				} else {
					keys = append(keys, string(b[:2]))
					b = b[2:]
				}
			}
		case b[0] >= utf8.RuneSelf:
			if !utf8.FullRune(b) {
				return keys, append([]byte(nil), b...)
			}
			_, n := utf8.DecodeRune(b)
			keys = append(keys, string(b[:n]))
			b = b[n:]
		default:
			keys = append(keys, string(b[:1]))
			b = b[1:]
		}
	}
	return keys, nil
}

func (m *deskAttachModel) scrollUp(delta int) {
	if delta <= 0 {
		return
	}
	maxOff := max(0, m.lastTotalRows-m.lastViewRows)
	if m.stickToBottom {
		m.scrollFromTop = maxOff
		m.stickToBottom = false
	}
	m.scrollFromTop = max(0, m.scrollFromTop-delta)
}

func (m *deskAttachModel) scrollDown(delta int) {
	if delta <= 0 || m.stickToBottom {
		return
	}
	maxOff := max(0, m.lastTotalRows-m.lastViewRows)
	m.scrollFromTop += delta
	if m.scrollFromTop >= maxOff {
		m.scrollFromTop = maxOff
		m.stickToBottom = true
	}
}

// HandleKey applies one decoded keypress or bracketed-paste token to the model
// and returns any asynchronous daemon RPC it triggers.
func (m *deskAttachModel) HandleKey(k string) deskAttachAction {
	if k == "" {
		return deskAttachAction{}
	}
	if k == "\x03" { // Ctrl-C: never swallowed by bracketed paste mode
		wasPaste := m.inPaste
		if wasPaste && m.pasteBuf.Len() > 0 {
			m.draft.Insert(m.pasteBuf.String(), m.newID)
		}
		m.pasteBuf.Reset()
		m.inPaste = false
		m.lastPasteCR = false
		if wasPaste && m.KeybindMode() == deskAttachKeybindVim && m.VimSubmode() == deskAttachVimNormal {
			m.vimFlushInsertUndoSnap()
		}
		m.editor.clearVimPending()
		m.editor.resetEmacsTransient()
		if !m.draft.HasContent() || m.confirmDetach {
			m.quit = true
			m.setStatus("Detaching (background desk daemon stays running).", "")
			return deskAttachAction{}
		}
		m.confirmDetach = true
		if m.KeybindMode() == deskAttachKeybindEmacs {
			m.setStatus("Unsent draft in composer — press Ctrl-C again to detach (daemon stays running), or Ctrl-U to clear.", "warn")
		} else {
			m.setStatus("Unsent draft in composer — press Ctrl-C again to detach (daemon stays running).", "warn")
		}
		return deskAttachAction{}
	}

	if k == "\x1b[200~" {
		m.inPaste = true
		m.lastPasteCR = false
		m.pasteBuf.Reset()
		m.confirmDetach = false
		m.editor.resetEmacsTransient()
		if m.KeybindMode() == deskAttachKeybindVim && !m.draft.Sending {
			m.editor.clearVimPending()
			m.vimEnsureInsertUndoSnap()
		}
		return deskAttachAction{}
	}
	if k == "\x1b[201~" {
		m.inPaste = false
		m.lastPasteCR = false
		pasted := m.pasteBuf.String()
		m.pasteBuf.Reset()
		if paths, ok := parseDeskPastedImagePaths(pasted); ok {
			if m.KeybindMode() == deskAttachKeybindVim && m.VimSubmode() == deskAttachVimNormal {
				m.vimFlushInsertUndoSnap()
				m.draft.Cursor = vimClampNormalPos(m.draft.runes(), m.draft.Cursor)
			}
			return m.beginImageRead(deskAttachAction{
				Kind:         deskAttachActionAttachPaths,
				Paths:        paths,
				FallbackText: pasted,
			})
		}
		if pasted != "" {
			m.draft.Insert(pasted, m.newID)
		}
		if m.KeybindMode() == deskAttachKeybindVim && m.VimSubmode() == deskAttachVimNormal {
			m.vimFlushInsertUndoSnap()
			m.draft.Cursor = vimClampNormalPos(m.draft.runes(), m.draft.Cursor)
		}
		return deskAttachAction{}
	}
	if m.inPaste {
		switch k {
		case "\r":
			m.lastPasteCR = true
			m.pasteBuf.WriteByte('\n')
		case "\n":
			if !m.lastPasteCR {
				m.pasteBuf.WriteByte('\n')
			}
			m.lastPasteCR = false
		case "\t":
			m.lastPasteCR = false
			m.pasteBuf.WriteString("    ")
		default:
			m.lastPasteCR = false
			if r, _ := utf8.DecodeRuneInString(k); unicode.IsPrint(r) && utf8.RuneCountInString(k) == 1 {
				m.pasteBuf.WriteString(k)
			}
		}
		return deskAttachAction{}
	}

	m.confirmDetach = false

	// Client-level shortcuts shared across all editor keybind modes.
	switch k {
	case "\x16", "\x1bv", "\x1bV", "\x1b[118;3u", "\x1b[118;5u": // Ctrl-V / Alt-V: paste image from clipboard
		m.editor.resetEmacsTransient()
		m.editor.clearVimPending()
		return m.beginImageRead(deskAttachAction{Kind: deskAttachActionPasteImage})

	case "\x18": // Ctrl-X: remove last pending image attachment
		m.editor.resetEmacsTransient()
		m.editor.clearVimPending()
		m.RemoveLastAttachment()
		return deskAttachAction{}

	case "\x0f": // Ctrl-O: toggle responses-only mode (hide thinking & tools)
		m.editor.resetEmacsTransient()
		m.editor.clearVimPending()
		m.setResponsesOnly(!m.responsesOnly)
		return deskAttachAction{}

	case "\x14": // Ctrl-T: toggle muted/collapsed thinking deltas
		m.editor.resetEmacsTransient()
		m.editor.clearVimPending()
		m.toggleThinking()
		return deskAttachAction{}

	case "\x12": // Ctrl-R: manual snapshot resync (preserves draft)
		m.editor.resetEmacsTransient()
		m.editor.clearVimPending()
		m.setConnStatus("Resyncing snapshot and live stream…", "warn")
		return deskAttachAction{Kind: deskAttachActionResync}

	case "\x07": // Ctrl-G: jump to bottom live follow
		m.editor.resetEmacsTransient()
		m.editor.clearVimPending()
		m.stickToBottom = true
		m.setStatus("Following live stream.", "")
		return deskAttachAction{}

	case "\x1b[5~": // PgUp
		m.editor.resetEmacsTransient()
		m.editor.clearVimPending()
		m.scrollUp(max(3, m.lastViewRows/2))
		return deskAttachAction{}

	case "\x1b[6~": // PgDn
		m.editor.resetEmacsTransient()
		m.editor.clearVimPending()
		m.scrollDown(max(3, m.lastViewRows/2))
		return deskAttachAction{}

	case "\x1b[1;3A": // Alt-Up
		m.editor.resetEmacsTransient()
		m.editor.clearVimPending()
		m.scrollUp(3)
		return deskAttachAction{}

	case "\x1b[1;3B": // Alt-Down
		m.editor.resetEmacsTransient()
		m.editor.clearVimPending()
		m.scrollDown(3)
		return deskAttachAction{}
	}

	switch m.KeybindMode() {
	case deskAttachKeybindDefault:
		return m.handleKeyDefault(k)
	case deskAttachKeybindVim:
		return m.handleKeyVim(k)
	default:
		return m.handleKeyEmacs(k)
	}
}

func deskAttachFormatTime(at time.Time) string {
	if at.IsZero() {
		return "--:--:--"
	}
	return at.Local().Format("15:04:05")
}

// deskAttachReplyLine is the one line a reply sent from another client (the
// Web UI) shows above its text: what it replies to, when that was said, and
// how it starts.
func deskAttachReplyLine(ref DeskReplyRef) string {
	who := "the desk"
	switch ref.Who {
	case deskReplyWhoYou:
		who = "you"
	case deskReplyWhoSystem:
		who = "an update"
	}
	line := "↪ replying to " + who
	if !ref.At.IsZero() {
		line += " " + ref.At.Local().Format("15:04")
	}
	if first, _, _ := strings.Cut(strings.TrimSpace(ref.Quote), "\n"); first != "" {
		line += ": " + first
	}
	return line
}

func deskAttachCellWidth(s string) int {
	w := 0
	g := uniseg.NewGraphemes(s)
	for g.Next() {
		w += g.Width()
	}
	return w
}

func deskAttachStyleLine(style, text string, w int) string {
	fitted := rpcViewFit(text, w)
	if style == "" {
		return fitted
	}
	return style + fitted + ansiReset
}

func deskAttachHeaderState(m *deskAttachModel) (label, style string) {
	switch {
	case m.conn == deskAttachConnOffline || (!m.alive && m.conn != deskAttachConnConnecting):
		return "Offline", ansiRed + ansiBold
	case m.conn == deskAttachConnReconnecting:
		return "Reconnecting…", ansiYellow + ansiBold
	case m.conn == deskAttachConnConnecting:
		return "Connecting…", ansiYellow
	case m.rotating || m.phase == deskDaemonPhaseRotating:
		return "Rotating…", ansiYellow + ansiBold
	case len(m.uncertain) > 0 && m.busy:
		return fmt.Sprintf("Streaming · Uncertain (%d)", len(m.uncertain)), ansiYellow + ansiBold
	case len(m.uncertain) > 0:
		return fmt.Sprintf("Live · Uncertain (%d)", len(m.uncertain)), ansiYellow + ansiBold
	case m.busy || m.phase == deskDaemonPhaseBusy:
		return "Streaming", ansiCyan + ansiBold
	default:
		return "Live", ansiGreen + ansiBold
	}
}

func deskAttachThinkingSummary(seg deskAttachSegment) string {
	safe := rpcViewRedact(seg.Text)
	lines := strings.Split(strings.TrimRight(safe, "\n"), "\n")
	lineCount := len(lines)
	if strings.TrimSpace(safe) == "" {
		lineCount = 0
	}
	prefix := "▸ thinking"
	if seg.Streaming {
		prefix = "▸ thinking…"
	}
	snippet := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			snippet = t
			break
		}
	}
	snippet = deskAttachTruncateRunes(snippet, 64)
	summary := fmt.Sprintf("%s (%d lines, %d chars · Ctrl-T to expand)", prefix, max(1, lineCount), utf8.RuneCountInString(safe))
	if snippet != "" {
		summary += "  " + snippet
	}
	return summary
}

func deskAttachIsToolCallLine(line string) bool {
	trimmed := strings.TrimSpace(rpcViewRedact(line))
	if !strings.HasPrefix(trimmed, "[tool call: ") || !strings.HasSuffix(trimmed, "]") {
		return false
	}
	inner := trimmed[len("[tool call: ") : len(trimmed)-1]
	return !strings.ContainsAny(inner, "[]")
}

func deskAttachTrimBlankLines(lines []string) []string {
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func deskAttachFenceMarker(line string) (ch byte, count int, rest string, ok bool) {
	line = strings.TrimSuffix(line, "\r")
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' && spaces < 3 {
		spaces++
	}
	s := line[spaces:]
	if len(s) < 3 || (s[0] != '`' && s[0] != '~') {
		return 0, 0, "", false
	}
	ch = s[0]
	for count < len(s) && s[count] == ch {
		count++
	}
	if count < 3 {
		return 0, 0, "", false
	}
	return ch, count, s[count:], true
}

func deskAttachIsFenceOpen(line string) (ch byte, count int, ok bool) {
	ch, count, rest, ok := deskAttachFenceMarker(line)
	if !ok || (ch == '`' && strings.ContainsRune(rest, '`')) {
		return 0, 0, false
	}
	return ch, count, true
}

func deskAttachIsFenceClose(line string, fenceChar byte, fenceLen int) bool {
	ch, count, rest, ok := deskAttachFenceMarker(line)
	return ok && ch == fenceChar && count >= fenceLen && strings.Trim(rest, " \t") == ""
}

// deskAttachStripToolCallLines removes standalone daemon-synthesized
// `[tool call: <name>]` lines (outside fenced code blocks) for responses-only
// rendering without mutating stored segment text.
func deskAttachStripToolCallLines(text string) string {
	if !strings.Contains(text, "[tool call: ") {
		return text
	}
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	var fenceChar byte
	fenceLen := 0
	removedAny := false
	prevRemoved := false
	for _, line := range lines {
		if fenceChar != 0 {
			if deskAttachIsFenceClose(line, fenceChar, fenceLen) {
				fenceChar = 0
				fenceLen = 0
			}
			kept = append(kept, line)
			prevRemoved = false
			continue
		}
		if ch, count, ok := deskAttachIsFenceOpen(line); ok {
			fenceChar = ch
			fenceLen = count
			kept = append(kept, line)
			prevRemoved = false
			continue
		}
		if deskAttachIsToolCallLine(line) {
			removedAny = true
			prevRemoved = true
			continue
		}
		if prevRemoved && strings.TrimSpace(line) == "" && len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
			continue
		}
		kept = append(kept, line)
		prevRemoved = false
	}
	if !removedAny {
		return text
	}
	return strings.Join(deskAttachTrimBlankLines(kept), "\n")
}

func deskAttachVisibleResponseText(raw string) (string, bool) {
	filtered := deskAttachStripToolCallLines(raw)
	if strings.TrimSpace(rpcViewRedact(filtered)) == "" {
		return "", false
	}
	return filtered, true
}

func deskAttachTurnHasVisibleText(it *deskAttachItem) bool {
	for _, seg := range it.Segments {
		if seg.Kind == deskAttachSegText {
			if _, ok := deskAttachVisibleResponseText(seg.Text); ok {
				return true
			}
		}
	}
	return false
}

func deskAttachFormatToolRow(t *deskAttachTool) (style, line string) {
	icon, stateStr, tStyle := "●", "running…", ansiYellow
	if t.Done {
		if t.Error {
			icon, stateStr, tStyle = "✗", "error", ansiRed
		} else {
			icon, stateStr, tStyle = "✓", "done", ansiGreen
		}
	}
	line = fmt.Sprintf("%s tool %s (%s)", icon, firstNonEmpty(t.Name, "tool"), stateStr)
	if t.Summary != "" {
		line += "  " + rpcViewOneLine(t.Summary)
	}
	return tStyle, "  " + rpcViewOneLine(line)
}

func (m *deskAttachModel) renderAssistantSegment(seg deskAttachSegment, addRow func(style, text string), addWrapped func(style, indent, text string)) bool {
	switch seg.Kind {
	case deskAttachSegThinking:
		if m.responsesOnly {
			return false
		}
		if m.showThinking {
			label := "  ▾ thinking"
			if seg.Streaming {
				label = "  ▾ thinking…"
			}
			addRow(ansiDim, label)
			addWrapped(ansiDim, "    ", seg.Text)
		} else {
			addRow(ansiDim, "  "+rpcViewOneLine(deskAttachThinkingSummary(seg)))
		}
		return true

	case deskAttachSegTool:
		if m.responsesOnly {
			return false
		}
		if seg.Tool != nil {
			tStyle, line := deskAttachFormatToolRow(seg.Tool)
			addRow(tStyle, line)
		}
		return true

	case deskAttachSegText:
		txt := seg.Text
		if m.responsesOnly {
			var ok bool
			txt, ok = deskAttachVisibleResponseText(txt)
			if !ok {
				return false
			}
		} else if txt == "" {
			return false
		}
		if seg.Streaming {
			txt += "▍"
		}
		tStyle := ""
		if seg.Error {
			tStyle = ansiRed
		}
		addWrapped(tStyle, "    ", txt)
		return true
	}
	return false
}

func (m *deskAttachModel) renderAssistantTurnRows(it *deskAttachItem, ts string, addRow func(style, text string), addWrapped func(style, indent, text string), appendBlank func()) {
	if m.responsesOnly && !it.Streaming && !deskAttachTurnHasVisibleText(it) {
		return
	}
	head := ts + "  desk"
	model := strings.Trim(it.Provider+"/"+it.Model, "/")
	if model != "" {
		head += "  " + model
	}
	if it.Streaming {
		head += "  [streaming]"
	}
	headStyle := ansiCyan + ansiBold
	if it.Streaming {
		headStyle = ansiYellow + ansiBold
	}
	addRow(headStyle, rpcViewOneLine(head))

	renderedAny := false
	for _, seg := range it.Segments {
		if m.renderAssistantSegment(seg, addRow, addWrapped) {
			renderedAny = true
		}
	}
	if it.Retrying {
		if it.RetryError != "" {
			addWrapped(ansiYellow, "    ", it.RetryError)
		}
		label := "    retrying…"
		if it.RetryAttempt > 0 {
			label += fmt.Sprintf(" (retry %d", it.RetryAttempt)
			if it.RetryMax > 0 {
				label += fmt.Sprintf(" of %d", it.RetryMax)
			}
			label += ")"
		}
		addRow(ansiDim, label)
		renderedAny = true
	}
	if !renderedAny && it.Streaming {
		if m.responsesOnly {
			addRow(ansiDim, "    working…")
		} else {
			addRow(ansiDim, "    …")
		}
	}
	appendBlank()
}

func (m *deskAttachModel) renderTimelineRows(w int) []string {
	w = max(12, w)
	var rows []string
	addRow := func(style, text string) {
		rows = append(rows, deskAttachStyleLine(style, text, w))
	}
	addWrapped := func(style, indent, text string) {
		safe := rpcViewRedact(text)
		avail := max(4, w-deskAttachCellWidth(indent))
		for _, line := range rpcViewLines(safe, avail) {
			addRow(style, indent+line)
		}
	}
	appendBlank := func() {
		rows = append(rows, deskAttachStyleLine("", "", w))
	}

	if m.hasMoreBefore {
		addRow(ansiDim, "  ··· earlier history stored in daemon ui-events.jsonl ···")
	}

	if len(m.items) == 0 {
		msg := "Connected to supervised desk daemon. Type a message below or /help for commands."
		if !m.alive {
			msg = "Waiting for supervised desk daemon… Unsent drafts stay preserved locally."
		}
		addRow(ansiDim, "  "+msg)
		return rows
	}

	for _, it := range m.items {
		ts := deskAttachFormatTime(it.At)
		switch it.Kind {
		case deskAttachItemUser:
			badge, badgeStyle := deskAttachInputBadge(it.InputState)
			meta := fmt.Sprintf("%s  you  [%s]", ts, badge)
			if it.InputID != "" {
				meta += "  " + shortDisplayID(it.InputID)
			}
			if it.ClientID != "" && it.ClientID != m.clientID {
				meta += "  via " + shortDisplayID(it.ClientID)
			}
			addRow(ansiBold+badgeStyle, rpcViewOneLine(meta))
			if it.ReplyTo != nil {
				addRow(ansiDim, "    "+rpcViewOneLine(deskAttachReplyLine(*it.ReplyTo)))
			}
			for i, att := range it.Attachments {
				label := fmt.Sprintf("    [image #%d] %s", i+1, formatDeskAttachmentSummary(att))
				addRow(ansiCyan, rpcViewOneLine(label))
			}
			if it.Text != "" {
				addWrapped("", "    ", it.Text)
			}
			if it.ErrorMsg != "" {
				addWrapped(ansiRed, "    ! ", it.ErrorMsg)
			}
			if it.ReconcileNote != "" {
				addWrapped(ansiGreen+ansiDim, "    ✓ ", it.ReconcileNote)
			}
			appendBlank()

		case deskAttachItemAssistant:
			m.renderAssistantTurnRows(it, ts, addRow, addWrapped, appendBlank)

		case deskAttachItemHandoff:
			extra := ""
			if it.Overflow > 0 {
				extra = fmt.Sprintf(" +%d more", it.Overflow)
			}
			addRow(ansiCyan+ansiBold, rpcViewOneLine(fmt.Sprintf("%s  handoff (render-only · %d ref(s)%s)", ts, len(it.Refs), extra)))
			for _, ref := range it.Refs {
				parts := []string{"•", ref.Kind, ref.ID}
				if ref.Subject != "" {
					parts = append(parts, "subject="+ref.Subject)
				}
				if ref.ExpectHash != "" {
					parts = append(parts, "["+ref.ExpectHash+"]")
				}
				rowStyle := ansiCyan
				if m.ackedIDs[ref.ID] {
					parts = append(parts, "[acked]")
					rowStyle = ansiDim
				}
				addRow(rowStyle, "    "+rpcViewOneLine(strings.Join(parts, " ")))
			}
			if it.Overflow > 0 {
				addRow(ansiDim, fmt.Sprintf("    … and %d more; inspect current desk view", it.Overflow))
			}
			appendBlank()

		case deskAttachItemAck:
			addRow(ansiGreen+ansiDim, rpcViewOneLine(fmt.Sprintf("%s  ack  %s", ts, firstNonEmpty(it.Notice, "acknowledged"))))
			appendBlank()

		case deskAttachItemRotated:
			label := "context rotated"
			if it.OldSessionID != "" || it.NewSessionID != "" {
				label += fmt.Sprintf(": %s → %s", shortDisplayID(firstNonEmpty(it.OldSessionID, "prev")), shortDisplayID(firstNonEmpty(it.NewSessionID, "new")))
			}
			if it.Reason != "" {
				label += " (" + it.Reason + ")"
			}
			addRow(ansiCyan+ansiBold, rpcViewOneLine("─── "+label+" ───"))
			appendBlank()

		case deskAttachItemNotice:
			prefix := "notice"
			if it.Local {
				prefix = "client"
			}
			nStyle := ansiDim
			if it.Error {
				nStyle = ansiRed
			}
			head := fmt.Sprintf("%s  %s", ts, prefix)
			if it.Reason != "" {
				head += " (" + it.Reason + ")"
			}
			lines := strings.Split(rpcViewRedact(it.Notice), "\n")
			if len(lines) == 1 {
				addRow(nStyle, rpcViewOneLine(head+"  "+lines[0]))
			} else {
				addRow(nStyle, rpcViewOneLine(head))
				addWrapped(nStyle, "    ", it.Notice)
			}
			appendBlank()
		}
	}
	return rows
}

func (m *deskAttachModel) modeBadge() (label, style string) {
	switch m.KeybindMode() {
	case deskAttachKeybindDefault:
		return "[DEFAULT]", ansiBold
	case deskAttachKeybindVim:
		if m.VimSubmode() == deskAttachVimNormal {
			if pending := m.editor.vimPendingDisplay(); pending != "" {
				return fmt.Sprintf("[VIM NORMAL %s]", pending), ansiCyan + ansiBold
			}
			return "[VIM NORMAL]", ansiCyan + ansiBold
		}
		return "[VIM INSERT]", ansiGreen + ansiBold
	default:
		return "[EMACS]", ansiBold
	}
}

func (m *deskAttachModel) modeHintLine() string {
	if m.responsesOnly {
		switch m.KeybindMode() {
		case deskAttachKeybindDefault:
			return "RESPONSES-ONLY: Ctrl-O /activity · Ctrl-T thinking · Enter send · Alt+Enter newline · Alt+V/Ctrl-V image · PgUp/PgDn scroll · /keybinds /detach"
		case deskAttachKeybindVim:
			if m.VimSubmode() == deskAttachVimNormal {
				return "VIM NORMAL · RESPONSES-ONLY: Ctrl-O /activity · h/j/k/l w/b/e 0/^/$ · i/a/o insert · Alt+V/Ctrl-V image · Ctrl-U/D scroll · /keybinds /detach"
			}
			return "VIM INSERT · RESPONSES-ONLY: Ctrl-O /activity · Ctrl-T thinking · Esc normal · Enter send · Alt+V/Ctrl-V image · Ctrl-C /detach"
		default:
			return "RESPONSES-ONLY: Ctrl-O /activity · Ctrl-T thinking · Enter send · Alt+Enter newline · Alt+V/Ctrl-V image · Ctrl-A/E/B/F/K/U/W/Y/D · /keybinds /detach"
		}
	}
	switch m.KeybindMode() {
	case deskAttachKeybindDefault:
		return "Enter send · Alt+Enter newline · Alt+V/Ctrl-V image · Arrows/Home/End edit · Ctrl-O responses-only · Ctrl-T thinking · PgUp/PgDn scroll · /keybinds /detach"
	case deskAttachKeybindVim:
		if m.VimSubmode() == deskAttachVimNormal {
			return "VIM NORMAL: h/j/k/l w/b/e 0/^/$ · i/a/I/A/o/O insert · x/dd/dw/cc/yy/p/u · Alt+V/Ctrl-V image · Ctrl-U/D scroll · Ctrl-O responses-only · /keybinds /detach"
		}
		return "VIM INSERT: Esc normal · Enter send · Alt+Enter newline · Alt+V/Ctrl-V image · Ctrl-O responses-only · Ctrl-T thinking · Ctrl-C /detach"
	default:
		return "Enter send · Alt+Enter newline · Alt+V/Ctrl-V image · Ctrl-A/E/B/F/K/U/W/Y/D Alt-B/F/D · Ctrl-O responses-only · Ctrl-T thinking · /keybinds /detach"
	}
}

// deskAttachRenderBlockCursorLines wraps composer text for Vim NORMAL mode,
// rendering the rune at cursor with reverse-video while keeping every returned
// line padded to exact display cell width avail.
func deskAttachRenderBlockCursorLines(r []rune, cursor, avail int) (lines []string, cursorLine int) {
	avail = max(1, avail)
	cursor = vimClampNormalPos(r, cursor)
	logical := vimLines(r)
	cursorLine = 0

	emitSegment := func(seg string, curBuf *strings.Builder, cells *int) {
		safe := strings.ReplaceAll(rpcViewSafe(seg), "\t", "    ")
		g := uniseg.NewGraphemes(safe)
		for g.Next() {
			gw := g.Width()
			if *cells > 0 && *cells+gw > avail {
				lines = append(lines, curBuf.String()+strings.Repeat(" ", max(0, avail-*cells)))
				curBuf.Reset()
				*cells = 0
			}
			curBuf.WriteString(g.Str())
			*cells += gw
		}
	}

	for _, sp := range logical {
		var curBuf strings.Builder
		cells := 0
		if cursor >= sp.start && cursor <= sp.end {
			if sp.start == sp.end {
				cursorLine = len(lines)
				curBuf.WriteString(ansiInvert + " " + ansiReset)
				cells = 1
			} else {
				c := min(cursor, sp.end-1)
				emitSegment(string(r[sp.start:c]), &curBuf, &cells)
				at := strings.ReplaceAll(rpcViewSafe(string(r[c:c+1])), "\t", " ")
				if at == "" {
					at = " "
				}
				atW := deskAttachCellWidth(at)
				if cells > 0 && cells+atW > avail {
					lines = append(lines, curBuf.String()+strings.Repeat(" ", max(0, avail-cells)))
					curBuf.Reset()
					cells = 0
				}
				cursorLine = len(lines)
				curBuf.WriteString(ansiInvert + at + ansiReset)
				cells += atW
				emitSegment(string(r[c+1:sp.end]), &curBuf, &cells)
			}
		} else {
			emitSegment(string(r[sp.start:sp.end]), &curBuf, &cells)
		}
		lines = append(lines, curBuf.String()+strings.Repeat(" ", max(0, avail-cells)))
	}
	if len(lines) == 0 {
		return []string{ansiInvert + " " + ansiReset + strings.Repeat(" ", max(0, avail-1))}, 0
	}
	return lines, cursorLine
}

func (m *deskAttachModel) renderPendingAttachmentRow(w int) string {
	if len(m.draft.Attachments) == 0 {
		return ""
	}
	chips := make([]string, 0, len(m.draft.Attachments))
	for i, att := range m.draft.Attachments {
		chips = append(chips, fmt.Sprintf("[%d: %s]", i+1, formatDeskAttachmentSummary(att.Ref)))
	}
	line := "attachments: " + strings.Join(chips, "  ") + "  (Ctrl-X remove)"
	return deskAttachStyleLine(ansiCyan, rpcViewOneLine(line), w)
}

func (m *deskAttachModel) renderComposerRows(w, maxRows int) []string {
	w = max(12, w)
	maxRows = max(1, maxRows)
	isVim := m.KeybindMode() == deskAttachKeybindVim
	isVimNormal := isVim && m.VimSubmode() == deskAttachVimNormal

	prefix := "> "
	if m.draft.Sending {
		prefix = "… "
	} else if isVim {
		if isVimNormal {
			prefix = "N> "
		} else {
			prefix = "I> "
		}
	}

	prefixWidth := deskAttachCellWidth(prefix)
	contPrefix := strings.Repeat(" ", prefixWidth)
	avail := max(4, w-prefixWidth)

	if m.draft.Text == "" {
		placeholder := "Type a message, Alt+V/Ctrl-V image, or /attach /new /activity /keybinds /detach…"
		if len(m.draft.Attachments) > 0 {
			placeholder = "Add a caption or press Enter to send attached image(s) (Ctrl-X remove)…"
		} else if !m.alive {
			placeholder = "Daemon offline — draft here is preserved until reconnect…"
		} else if isVimNormal {
			placeholder = "NORMAL — i/a/o insert · h/j/k/l scroll · Alt+V/Ctrl-V image · /keybinds /detach…"
		} else if isVim {
			placeholder = "Type a message (Esc for NORMAL), Alt+V/Ctrl-V image, or /keybinds /detach…"
		}
		cursorMark := "▏"
		if isVimNormal {
			cursorMark = "█"
		}
		return []string{ansiBold + prefix + ansiReset + ansiDim + rpcViewFit(cursorMark+placeholder, max(1, w-prefixWidth)) + ansiReset}
	}

	m.draft.clampCursor()
	r := m.draft.runes()
	var wrapped []string
	cursorLine := 0
	preFitted := false
	if isVimNormal {
		wrapped, cursorLine = deskAttachRenderBlockCursorLines(r, m.draft.Cursor, avail)
		preFitted = true
	} else {
		withCursor := rpcViewSafe(string(r[:m.draft.Cursor])) + "▏" + rpcViewSafe(string(r[m.draft.Cursor:]))
		wrapped = rpcViewLines(withCursor, avail)
		if len(wrapped) == 0 {
			wrapped = []string{"▏"}
		}
		cursorLine = len(wrapped) - 1
		for i, l := range wrapped {
			if strings.ContainsRune(l, '▏') {
				cursorLine = i
				break
			}
		}
	}

	// Keep the line containing the cursor visible inside the bounded composer box.
	start := 0
	if len(wrapped) > maxRows {
		start = max(0, cursorLine-maxRows+1)
		if start+maxRows > len(wrapped) {
			start = len(wrapped) - maxRows
		}
		wrapped = wrapped[start : start+maxRows]
	}

	out := make([]string, 0, len(wrapped))
	for i, l := range wrapped {
		p := contPrefix
		if i == 0 && start == 0 {
			p = prefix
		}
		body := l
		if !preFitted {
			body = rpcViewFit(l, avail)
		}
		out = append(out, ansiBold+p+ansiReset+body)
	}
	return out
}

func (m *deskAttachModel) renderStatusLine(w int) string {
	badge, badgeStyle := m.modeBadge()
	badgeW := deskAttachCellWidth(badge)

	var parts []string
	if m.statusMsg != "" {
		parts = append(parts, m.statusMsg)
	}
	if n := m.draft.pendingImageReads; n > 0 {
		parts = append(parts, fmt.Sprintf("image reads pending: %d", n))
	} else if m.draft.RetryReady() {
		parts = append(parts, fmt.Sprintf("retry ready (%s)", shortDisplayID(m.draft.InputID)))
	} else if m.draft.HasContent() && m.draft.InputID != "" {
		parts = append(parts, fmt.Sprintf("draft (%s)", shortDisplayID(m.draft.InputID)))
	}
	if len(m.draft.Attachments) > 0 {
		parts = append(parts, fmt.Sprintf("%d/%d image(s)", len(m.draft.Attachments), deskAttachmentMaxPerMessage))
	}
	if !m.stickToBottom && m.lastTotalRows > m.lastViewRows {
		parts = append(parts, fmt.Sprintf("scrolled %d/%d (Ctrl-G live)", m.scrollFromTop+m.lastViewRows, m.lastTotalRows))
	}
	text := strings.Join(parts, " · ")
	if text == "" {
		if m.responsesOnly {
			text = "Responses-only mode (Ctrl-O or /activity for thinking & tools) — decisions stay in quartermaster board / answer."
		} else {
			text = "Chat client only — decisions stay in quartermaster board / answer."
		}
	}
	style := ansiDim
	switch m.statusTone {
	case "ok":
		style = ansiGreen
	case "warn":
		style = ansiYellow
	case "err":
		style = ansiRed
	}
	if badgeW >= w {
		return deskAttachStyleLine(badgeStyle, badge, w)
	}
	rest := rpcViewFit(" "+rpcViewOneLine(text), w-badgeW)
	if style == "" {
		return badgeStyle + badge + ansiReset + rest
	}
	return badgeStyle + badge + ansiReset + style + rest + ansiReset
}

func (m *deskAttachModel) headerActivityLabel() string {
	if m.responsesOnly {
		return "responses-only"
	}
	if m.showThinking {
		return "thinking:on"
	}
	return "thinking:muted"
}

// Render renders the complete w×h terminal frame starting at cursor home with
// clear-to-EOL on every row (no full-screen clear, eliminating redraw flicker).
func (m *deskAttachModel) Render(w, h int, _ time.Time) string {
	w, h = max(1, w), max(1, h)
	if h < 7 || w < 20 {
		lines := make([]string, h)
		lines[0] = deskAttachStyleLine(ansiBold, "DESK ATTACH: enlarge terminal (Ctrl-C or /detach leaves daemon running)", w)
		for i := 1; i < h; i++ {
			lines[i] = strings.Repeat(" ", w)
		}
		return "\x1b[H" + strings.Join(lines, "\x1b[K\r\n") + "\x1b[K"
	}

	var top []string
	stateLabel, stateStyle := deskAttachHeaderState(m)
	header := fmt.Sprintf("DESK ATTACH · %s", stateLabel)
	if m.sessionID != "" {
		header += " · session " + shortDisplayID(m.sessionID)
	}
	if m.streamID != "" {
		header += fmt.Sprintf(" · stream %s #%d", shortDisplayID(m.streamID), m.lastSeq)
	}
	header += " · " + m.headerActivityLabel()
	top = append(top, deskAttachStyleLine(stateStyle, rpcViewOneLine(header), w))

	if len(m.uncertain) > 0 {
		first := m.uncertain[0]
		seen := "unconfirmed"
		if first.SessionConfirmed {
			seen = "seen in log"
		}
		msg := fmt.Sprintf("[!] %d uncertain input(s) awaiting /reconcile: %s (%s) — never auto-resent", len(m.uncertain), first.InputID, seen)
		top = append(top, deskAttachStyleLine(ansiYellow+ansiBold, rpcViewOneLine(msg), w))
	}

	var liveRefs []DeskHandoffRef
	for _, r := range m.handoffRefs {
		if !m.ackedIDs[r.ID] {
			liveRefs = append(liveRefs, r)
		}
	}
	if len(liveRefs) > 0 {
		var summaries []string
		for i, r := range liveRefs {
			if i >= 3 {
				break
			}
			s := r.Kind + " " + r.ID
			if r.Subject != "" {
				s += " (" + r.Subject + ")"
			}
			summaries = append(summaries, s)
		}
		extra := ""
		if m.handoffOverflow > 0 {
			extra = fmt.Sprintf(" +%d more", m.handoffOverflow)
		} else if len(liveRefs) > 3 {
			extra = fmt.Sprintf(" +%d more", len(liveRefs)-3)
		}
		strip := fmt.Sprintf("[handoff] %d pending%s: %s", len(liveRefs), extra, strings.Join(summaries, " · "))
		top = append(top, deskAttachStyleLine(ansiCyan, rpcViewOneLine(strip), w))
	}
	top = append(top, deskAttachStyleLine(ansiDim, strings.Repeat("─", w), w))

	composerMax := min(4, max(1, h/5))
	composerRows := m.renderComposerRows(w, composerMax)
	attachRow := m.renderPendingAttachmentRow(w)
	attachRowCount := 0
	if attachRow != "" {
		attachRowCount = 1
	}
	// Bottom block: divider + status + optional attachment chip row + composerRows + hint.
	bottomCount := 1 + 1 + attachRowCount + len(composerRows) + 1
	// Ensure at least one timeline row survives on compact terminals by
	// trimming composer rows first, then optional banners if needed.
	for len(top)+bottomCount+1 > h && len(composerRows) > 1 {
		composerRows = composerRows[:len(composerRows)-1]
		bottomCount = 1 + 1 + attachRowCount + len(composerRows) + 1
	}
	for len(top)+bottomCount+1 > h && len(top) > 2 {
		// Drop the last optional banner right before the top divider.
		top = append(top[:len(top)-2], top[len(top)-1])
	}
	viewRows := max(1, h-len(top)-bottomCount)

	timelineRows := m.renderTimelineRows(w)
	m.lastTotalRows = len(timelineRows)
	m.lastViewRows = viewRows
	maxOff := max(0, len(timelineRows)-viewRows)
	if m.stickToBottom {
		m.scrollFromTop = maxOff
	} else {
		m.scrollFromTop = min(max(0, m.scrollFromTop), maxOff)
	}

	visible := make([]string, 0, viewRows)
	end := min(len(timelineRows), m.scrollFromTop+viewRows)
	visible = append(visible, timelineRows[m.scrollFromTop:end]...)
	for len(visible) < viewRows {
		visible = append(visible, strings.Repeat(" ", w))
	}

	hint := m.modeHintLine()
	var screen []string
	screen = append(screen, top...)
	screen = append(screen, visible...)
	screen = append(screen, deskAttachStyleLine(ansiDim, strings.Repeat("─", w), w))
	screen = append(screen, m.renderStatusLine(w))
	if attachRow != "" {
		screen = append(screen, attachRow)
	}
	screen = append(screen, composerRows...)
	screen = append(screen, deskAttachStyleLine(ansiDim, rpcViewOneLine(hint), w))

	if len(screen) > h {
		screen = screen[:h]
	}
	for len(screen) < h {
		screen = append(screen, strings.Repeat(" ", w))
	}
	return "\x1b[H" + strings.Join(screen, "\x1b[K\r\n") + "\x1b[K"
}
