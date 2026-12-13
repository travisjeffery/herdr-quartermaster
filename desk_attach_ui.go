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
		m.inPaste = false
		if m.draft.Text == "" || m.confirmDetach {
			m.quit = true
			m.setStatus("Detaching (background desk daemon stays running).", "")
			return deskAttachAction{}
		}
		m.confirmDetach = true
		m.setStatus("Unsent draft in composer — press Ctrl-C again to detach (daemon stays running), or Ctrl-U to clear.", "warn")
		return deskAttachAction{}
	}

	if k == "\x1b[200~" {
		m.inPaste = true
		m.confirmDetach = false
		return deskAttachAction{}
	}
	if k == "\x1b[201~" {
		m.inPaste = false
		return deskAttachAction{}
	}
	if m.inPaste {
		switch k {
		case "\r", "\n":
			m.draft.Insert("\n", m.newID)
		case "\t":
			m.draft.Insert("    ", m.newID)
		default:
			if r, _ := utf8.DecodeRuneInString(k); unicode.IsPrint(r) && utf8.RuneCountInString(k) == 1 {
				m.draft.Insert(k, m.newID)
			}
		}
		return deskAttachAction{}
	}

	m.confirmDetach = false

	switch k {
	case "\x1b": // Esc
		if m.isIdleForEsc() {
			m.quit = true
			m.setStatus("Detaching (background desk daemon stays running).", "")
			return deskAttachAction{}
		}
		if m.draft.Text != "" {
			m.setStatus("Unsent draft preserved — use /detach or Ctrl-C twice to detach, or Ctrl-U to clear.", "warn")
		} else if m.busy || m.rotating {
			m.setStatus("Turn active in background — use /detach or Ctrl-C to detach (daemon stays running).", "warn")
		}
		return deskAttachAction{}

	case "\x04": // Ctrl-D
		if m.draft.Text == "" && !m.draft.Sending {
			m.quit = true
			m.setStatus("Detaching (background desk daemon stays running).", "")
			return deskAttachAction{}
		}
		m.draft.Delete(m.newID)
		return deskAttachAction{}

	case "\r":
		return m.SubmitComposer()

	case "\n", "\x1b\r", "\x1b[13;2u", "\x1b[27;2;13~":
		m.draft.Insert("\n", m.newID)
		return deskAttachAction{}

	case "\x14": // Ctrl-T: toggle muted/collapsed thinking deltas
		m.showThinking = !m.showThinking
		if m.showThinking {
			m.setStatus("Thinking deltas expanded.", "")
		} else {
			m.setStatus("Thinking deltas collapsed (muted).", "")
		}
		return deskAttachAction{}

	case "\x12": // Ctrl-R: manual snapshot resync (preserves draft)
		m.setStatus("Resyncing snapshot and live stream…", "warn")
		return deskAttachAction{Kind: deskAttachActionResync}

	case "\x07": // Ctrl-G: jump to bottom live follow
		m.stickToBottom = true
		m.setStatus("Following live stream.", "")
		return deskAttachAction{}

	case "\x1b[5~": // PgUp
		m.scrollUp(max(3, m.lastViewRows/2))
		return deskAttachAction{}

	case "\x1b[6~": // PgDn
		m.scrollDown(max(3, m.lastViewRows/2))
		return deskAttachAction{}

	case "\x1b[1;3A", "\x10": // Alt-Up / Ctrl-P
		m.scrollUp(3)
		return deskAttachAction{}

	case "\x1b[1;3B", "\x0e": // Alt-Down / Ctrl-N
		m.scrollDown(3)
		return deskAttachAction{}

	case "\x1b[A": // Up arrow
		if !strings.Contains(m.draft.Text, "\n") {
			m.scrollUp(3)
		} else {
			m.draft.MoveHome()
		}
		return deskAttachAction{}

	case "\x1b[B": // Down arrow
		if !strings.Contains(m.draft.Text, "\n") {
			m.scrollDown(3)
		} else {
			m.draft.MoveEnd()
		}
		return deskAttachAction{}

	case "\x7f", "\b":
		m.draft.Backspace(m.newID)
		return deskAttachAction{}

	case "\x1b[3~":
		m.draft.Delete(m.newID)
		return deskAttachAction{}

	case "\x15": // Ctrl-U
		m.draft.KillToStart(m.newID)
		return deskAttachAction{}

	case "\x0b": // Ctrl-K
		m.draft.KillToEnd(m.newID)
		return deskAttachAction{}

	case "\x17", "\x1b\x7f", "\x1b\b": // Ctrl-W / Alt-Backspace
		m.draft.DeleteWordBackward(m.newID)
		return deskAttachAction{}

	case "\x1b[D", "\x02": // Left / Ctrl-B
		m.draft.MoveLeft()
		return deskAttachAction{}

	case "\x1b[C", "\x06": // Right / Ctrl-F
		m.draft.MoveRight()
		return deskAttachAction{}

	case "\x1b[H", "\x1b[1~", "\x1bOH", "\x01": // Home / Ctrl-A
		m.draft.MoveHome()
		return deskAttachAction{}

	case "\x1b[F", "\x1b[4~", "\x1bOF", "\x05": // End / Ctrl-E
		m.draft.MoveEnd()
		return deskAttachAction{}

	case "\t":
		m.draft.Insert("    ", m.newID)
		return deskAttachAction{}
	}

	if r, _ := utf8.DecodeRuneInString(k); unicode.IsPrint(r) && utf8.RuneCountInString(k) == 1 {
		m.draft.Insert(k, m.newID)
	}
	return deskAttachAction{}
}

func deskAttachFormatTime(at time.Time) string {
	if at.IsZero() {
		return "--:--:--"
	}
	return at.Local().Format("15:04:05")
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
			if it.Text != "" {
				addWrapped("", "    ", it.Text)
			}
			if it.ErrorMsg != "" {
				addWrapped(ansiRed, "    ! ", it.ErrorMsg)
			}
			if it.ReconcileNote != "" {
				addWrapped(ansiGreen+ansiDim, "    ✓ ", it.ReconcileNote)
			}
			rows = append(rows, deskAttachStyleLine("", "", w))

		case deskAttachItemAssistant:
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
				switch seg.Kind {
				case deskAttachSegThinking:
					renderedAny = true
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

				case deskAttachSegTool:
					renderedAny = true
					if seg.Tool == nil {
						continue
					}
					t := seg.Tool
					icon, stateStr, tStyle := "●", "running…", ansiYellow
					if t.Done {
						if t.Error {
							icon, stateStr, tStyle = "✗", "error", ansiRed
						} else {
							icon, stateStr, tStyle = "✓", "done", ansiGreen
						}
					}
					line := fmt.Sprintf("%s tool %s (%s)", icon, firstNonEmpty(t.Name, "tool"), stateStr)
					if t.Summary != "" {
						line += "  " + rpcViewOneLine(t.Summary)
					}
					addRow(tStyle, "  "+rpcViewOneLine(line))

				case deskAttachSegText:
					if seg.Text == "" {
						continue
					}
					renderedAny = true
					txt := seg.Text
					if seg.Streaming {
						txt += "▍"
					}
					tStyle := ""
					if seg.Error {
						tStyle = ansiRed
					}
					addWrapped(tStyle, "    ", txt)
				}
			}
			if !renderedAny && it.Streaming {
				addRow(ansiDim, "    …")
			}
			rows = append(rows, deskAttachStyleLine("", "", w))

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
			rows = append(rows, deskAttachStyleLine("", "", w))

		case deskAttachItemAck:
			addRow(ansiGreen+ansiDim, rpcViewOneLine(fmt.Sprintf("%s  ack  %s", ts, firstNonEmpty(it.Notice, "acknowledged"))))
			rows = append(rows, deskAttachStyleLine("", "", w))

		case deskAttachItemRotated:
			label := "context rotated"
			if it.OldSessionID != "" || it.NewSessionID != "" {
				label += fmt.Sprintf(": %s → %s", shortDisplayID(firstNonEmpty(it.OldSessionID, "prev")), shortDisplayID(firstNonEmpty(it.NewSessionID, "new")))
			}
			if it.Reason != "" {
				label += " (" + it.Reason + ")"
			}
			addRow(ansiCyan+ansiBold, rpcViewOneLine("─── "+label+" ───"))
			rows = append(rows, deskAttachStyleLine("", "", w))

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
			rows = append(rows, deskAttachStyleLine("", "", w))
		}
	}
	return rows
}

func (m *deskAttachModel) renderComposerRows(w, maxRows int) []string {
	w = max(12, w)
	maxRows = max(1, maxRows)
	prefix := "> "
	contPrefix := "  "
	if m.draft.Sending {
		prefix = "… "
	}

	prefixWidth := deskAttachCellWidth(prefix)
	if m.draft.Text == "" {
		placeholder := "Type a message or /new /reconcile /ack /status /detach…"
		if !m.alive {
			placeholder = "Daemon offline — draft here is preserved until reconnect…"
		}
		return []string{ansiBold + prefix + ansiReset + ansiDim + rpcViewFit("▏"+placeholder, max(1, w-prefixWidth)) + ansiReset}
	}

	m.draft.clampCursor()
	r := m.draft.runes()
	withCursor := rpcViewSafe(string(r[:m.draft.Cursor])) + "▏" + rpcViewSafe(string(r[m.draft.Cursor:]))
	avail := max(4, w-prefixWidth)
	wrapped := rpcViewLines(withCursor, avail)
	if len(wrapped) == 0 {
		wrapped = []string{"▏"}
	}

	// Keep the line containing the cursor visible inside the bounded composer box.
	cursorLine := len(wrapped) - 1
	for i, l := range wrapped {
		if strings.ContainsRune(l, '▏') {
			cursorLine = i
			break
		}
	}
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
		out = append(out, ansiBold+p+ansiReset+rpcViewFit(l, avail))
	}
	return out
}

func (m *deskAttachModel) renderStatusLine(w int) string {
	var parts []string
	if m.statusMsg != "" {
		parts = append(parts, m.statusMsg)
	}
	if m.draft.RetryReady() {
		parts = append(parts, fmt.Sprintf("retry ready (%s)", shortDisplayID(m.draft.InputID)))
	} else if m.draft.Text != "" && m.draft.InputID != "" {
		parts = append(parts, fmt.Sprintf("draft (%s)", shortDisplayID(m.draft.InputID)))
	}
	if !m.stickToBottom && m.lastTotalRows > m.lastViewRows {
		parts = append(parts, fmt.Sprintf("scrolled %d/%d (Ctrl-G live)", m.scrollFromTop+m.lastViewRows, m.lastTotalRows))
	}
	text := strings.Join(parts, " · ")
	if text == "" {
		text = "Chat client only — decisions stay in quartermaster board / answer."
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
	return deskAttachStyleLine(style, rpcViewOneLine(text), w)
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
	if m.showThinking {
		header += " · thinking:on"
	} else {
		header += " · thinking:muted"
	}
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
	// Bottom block: divider + status + composerRows + hint.
	bottomCount := 1 + 1 + len(composerRows) + 1
	// Ensure at least one timeline row survives on compact terminals by
	// trimming composer rows first, then optional banners if needed.
	for len(top)+bottomCount+1 > h && len(composerRows) > 1 {
		composerRows = composerRows[:len(composerRows)-1]
		bottomCount = 1 + 1 + len(composerRows) + 1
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

	hint := "Enter send · Alt+Enter newline · Ctrl-T thinking · PgUp/PgDn scroll · /new /reconcile /ack /status /detach"
	var screen []string
	screen = append(screen, top...)
	screen = append(screen, visible...)
	screen = append(screen, deskAttachStyleLine(ansiDim, strings.Repeat("─", w), w))
	screen = append(screen, m.renderStatusLine(w))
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
