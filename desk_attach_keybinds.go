package main

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Composer keybind modes (`default`, `emacs`, `vim`) for `quartermaster desk attach`.
//
// All cursor and text arithmetic operates strictly on UTF-8 runes so multi-byte
// characters are never split, and every mutation preserves `deskAttachDraft`'s
// idempotent `input_id` invariants (`syncIDAfterEdit`) and `Sending` guard.

type deskAttachKeybindMode string

const (
	deskAttachKeybindDefault deskAttachKeybindMode = deskKeybindsDefault
	deskAttachKeybindEmacs   deskAttachKeybindMode = deskKeybindsEmacs
	deskAttachKeybindVim     deskAttachKeybindMode = deskKeybindsVim
)

type deskAttachVimSubmode string

const (
	deskAttachVimInsert deskAttachVimSubmode = "INSERT"
	deskAttachVimNormal deskAttachVimSubmode = "NORMAL"
)

const (
	deskAttachMaxKillRing   = 32
	deskAttachMaxUndoStack  = 200
	deskAttachMaxVimCount   = 10000
	deskAttachMaxPasteBytes = 1 << 20 // 1 MiB defensive cap for counted Vim paste
)

func parseDeskKeybindsMode(raw string) (deskAttachKeybindMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case deskKeybindsDefault:
		return deskAttachKeybindDefault, nil
	case deskKeybindsEmacs:
		return deskAttachKeybindEmacs, nil
	case deskKeybindsVim:
		return deskAttachKeybindVim, nil
	default:
		return "", fmt.Errorf("unknown keybinds mode %q (want default, emacs, or vim)", raw)
	}
}

type deskAttachUndoEntry struct {
	Text   string
	Cursor int
}

type deskAttachEditorState struct {
	mode deskAttachKeybindMode

	// Emacs kill-ring state.
	killRing      []string
	lastOpWasKill bool
	lastYankLen   int
	yankIndex     int

	// Vim modal state.
	vimSubmode    deskAttachVimSubmode
	vimCount      int
	vimOp         byte // 0, 'd', 'c', 'y'
	vimOpCount    int
	vimPendingG   bool
	vimReg        string
	vimRegLine    bool
	vimUndoStack  []deskAttachUndoEntry
	vimInsertSnap *deskAttachUndoEntry
}

func newDeskAttachEditorState(mode deskAttachKeybindMode) deskAttachEditorState {
	if mode == "" {
		mode = deskAttachKeybindEmacs
	}
	return deskAttachEditorState{
		mode:       mode,
		vimSubmode: deskAttachVimInsert,
	}
}

func (e *deskAttachEditorState) setMode(mode deskAttachKeybindMode) {
	if mode == "" {
		mode = deskAttachKeybindEmacs
	}
	e.mode = mode
	e.clearVimPending()
	e.vimInsertSnap = nil
	e.lastOpWasKill = false
	e.lastYankLen = 0
	if mode == deskAttachKeybindVim {
		e.vimSubmode = deskAttachVimInsert
	}
}

func (e *deskAttachEditorState) clearVimPending() {
	e.vimCount = 0
	e.vimOp = 0
	e.vimOpCount = 0
	e.vimPendingG = false
}

func (e *deskAttachEditorState) vimPendingDisplay() string {
	var b strings.Builder
	if e.vimCount > 0 {
		b.WriteString(strconv.Itoa(e.vimCount))
	}
	if e.vimOp != 0 {
		b.WriteByte(e.vimOp)
	}
	if e.vimOpCount > 0 {
		b.WriteString(strconv.Itoa(e.vimOpCount))
	}
	if e.vimPendingG {
		b.WriteByte('g')
	}
	return b.String()
}

func (e *deskAttachEditorState) resetAfterDraftClear() {
	e.clearVimPending()
	e.vimUndoStack = nil
	e.vimInsertSnap = nil
	e.lastOpWasKill = false
	e.lastYankLen = 0
	if e.mode == deskAttachKeybindVim {
		e.vimSubmode = deskAttachVimInsert
	}
}

func (e *deskAttachEditorState) resetEmacsTransient() {
	e.lastOpWasKill = false
	e.lastYankLen = 0
}

func (e *deskAttachEditorState) pushKill(text string, prepend bool) {
	if text == "" {
		return
	}
	if e.lastOpWasKill && len(e.killRing) > 0 {
		last := len(e.killRing) - 1
		if prepend {
			e.killRing[last] = text + e.killRing[last]
		} else {
			e.killRing[last] += text
		}
	} else {
		e.killRing = append(e.killRing, text)
		if len(e.killRing) > deskAttachMaxKillRing {
			e.killRing = e.killRing[len(e.killRing)-deskAttachMaxKillRing:]
		}
	}
	e.lastOpWasKill = true
	e.lastYankLen = 0
}

func (e *deskAttachEditorState) pushUndo(snap deskAttachUndoEntry) {
	if n := len(e.vimUndoStack); n > 0 {
		top := e.vimUndoStack[n-1]
		if top.Text == snap.Text && top.Cursor == snap.Cursor {
			return
		}
	}
	e.vimUndoStack = append(e.vimUndoStack, snap)
	if len(e.vimUndoStack) > deskAttachMaxUndoStack {
		e.vimUndoStack = e.vimUndoStack[len(e.vimUndoStack)-deskAttachMaxUndoStack:]
	}
}

func (e *deskAttachEditorState) effectiveVimCount() (count int, explicit bool) {
	c1, c2 := e.vimCount, e.vimOpCount
	if c1 == 0 && c2 == 0 {
		return 1, false
	}
	if c1 == 0 {
		c1 = 1
	}
	if c2 == 0 {
		c2 = 1
	}
	prod := c1 * c2
	if prod > deskAttachMaxVimCount {
		prod = deskAttachMaxVimCount
	}
	return prod, true
}

func (e *deskAttachEditorState) appendVimDigit(d int) {
	if e.vimOp != 0 {
		next := e.vimOpCount*10 + d
		if next > deskAttachMaxVimCount {
			next = deskAttachMaxVimCount
		}
		e.vimOpCount = next
		return
	}
	next := e.vimCount*10 + d
	if next > deskAttachMaxVimCount {
		next = deskAttachMaxVimCount
	}
	e.vimCount = next
}

// --- Line and word rune helpers ---

type vimLineSpan struct {
	start int // inclusive rune index
	end   int // exclusive rune index (position of '\n' or len(r))
}

func vimLines(r []rune) []vimLineSpan {
	var out []vimLineSpan
	start := 0
	for i, ch := range r {
		if ch == '\n' {
			out = append(out, vimLineSpan{start: start, end: i})
			start = i + 1
		}
	}
	out = append(out, vimLineSpan{start: start, end: len(r)})
	return out
}

func vimLineBounds(r []rune, pos int) (start, end int) {
	if pos < 0 {
		pos = 0
	}
	if pos > len(r) {
		pos = len(r)
	}
	start = pos
	for start > 0 && r[start-1] != '\n' {
		start--
	}
	end = pos
	for end < len(r) && r[end] != '\n' {
		end++
	}
	return start, end
}

func vimPosToLineCol(r []rune, pos int) (lines []vimLineSpan, lineIdx, col int) {
	lines = vimLines(r)
	if pos < 0 {
		pos = 0
	}
	if pos > len(r) {
		pos = len(r)
	}
	for i, sp := range lines {
		if pos >= sp.start && pos <= sp.end {
			return lines, i, pos - sp.start
		}
	}
	last := len(lines) - 1
	return lines, last, lines[last].end - lines[last].start
}

func vimFirstNonBlank(r []rune, sp vimLineSpan) int {
	if sp.start == sp.end {
		return sp.start
	}
	for i := sp.start; i < sp.end; i++ {
		if r[i] != ' ' && r[i] != '\t' {
			return i
		}
	}
	return sp.end - 1
}

func vimClampNormalPos(r []rune, pos int) int {
	if len(r) == 0 {
		return 0
	}
	if pos < 0 {
		pos = 0
	}
	if pos > len(r) {
		pos = len(r)
	}
	start, end := vimLineBounds(r, pos)
	if start == end {
		return start
	}
	if pos >= end {
		return end - 1
	}
	return pos
}

func isEmacsWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func vimCharClass(r rune) int {
	switch {
	case unicode.IsSpace(r):
		return 0
	case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
		return 1
	default:
		return 2
	}
}

func vimNextWordStart(r []rune, pos int, count int) int {
	n := len(r)
	if n == 0 {
		return 0
	}
	if pos < 0 {
		pos = 0
	}
	if pos >= n {
		return n - 1
	}
	for step := 0; step < count; step++ {
		if pos >= n {
			break
		}
		c := vimCharClass(r[pos])
		if c != 0 {
			for pos < n && vimCharClass(r[pos]) == c {
				pos++
			}
		}
		crossedNL := false
		for pos < n && vimCharClass(r[pos]) == 0 {
			if r[pos] == '\n' {
				if crossedNL {
					break
				}
				crossedNL = true
				pos++
				if pos < n && r[pos] == '\n' {
					break
				}
				continue
			}
			pos++
		}
		if pos >= n {
			return n - 1
		}
	}
	return pos
}

// vimDeleteWordEnd computes the exclusive end rune index for `dw` / `yw`
// (forChange=false) and `cw` (forChange=true).
func vimDeleteWordEnd(r []rune, pos int, count int, forChange bool) int {
	n := len(r)
	if n == 0 || pos >= n {
		return n
	}
	if pos < 0 {
		pos = 0
	}
	i := pos
	for step := 0; step < count; step++ {
		if i >= n {
			break
		}
		if r[i] == '\n' {
			break
		}
		lastStep := step == count-1
		c := vimCharClass(r[i])
		if c != 0 {
			for i < n && vimCharClass(r[i]) == c {
				i++
			}
			if forChange && lastStep {
				break
			}
			for i < n && (r[i] == ' ' || r[i] == '\t') {
				i++
			}
		} else {
			for i < n && (r[i] == ' ' || r[i] == '\t') {
				i++
			}
		}
		if !lastStep && i < n && r[i] == '\n' {
			i++
			for i < n && (r[i] == ' ' || r[i] == '\t') {
				i++
			}
		}
	}
	return i
}

func vimPrevWordStart(r []rune, pos int, count int) int {
	n := len(r)
	if n == 0 || pos <= 0 {
		return 0
	}
	if pos > n {
		pos = n
	}
	for step := 0; step < count; step++ {
		if pos == 0 {
			break
		}
		i := pos - 1
		crossedNL := false
		for i > 0 && vimCharClass(r[i]) == 0 {
			if r[i] == '\n' {
				if crossedNL {
					i++
					break
				}
				crossedNL = true
				if r[i-1] == '\n' {
					break
				}
			}
			i--
		}
		if vimCharClass(r[i]) == 0 {
			pos = i
			continue
		}
		c := vimCharClass(r[i])
		for i > 0 && vimCharClass(r[i-1]) == c {
			i--
		}
		pos = i
	}
	return pos
}

func vimWordEnd(r []rune, pos int, count int) int {
	n := len(r)
	if n == 0 {
		return 0
	}
	if pos < 0 {
		pos = 0
	}
	if pos >= n-1 {
		return n - 1
	}
	for step := 0; step < count; step++ {
		if pos >= n-1 {
			pos = n - 1
			break
		}
		i := pos + 1
		for i < n && vimCharClass(r[i]) == 0 {
			i++
		}
		if i >= n {
			pos = n - 1
			break
		}
		c := vimCharClass(r[i])
		for i+1 < n && vimCharClass(r[i+1]) == c {
			i++
		}
		pos = i
	}
	return pos
}

// --- Additional line/word draft primitives ---

func (d *deskAttachDraft) MoveLineStart() {
	d.clampCursor()
	r := d.runes()
	start, _ := vimLineBounds(r, d.Cursor)
	d.Cursor = start
}

func (d *deskAttachDraft) MoveLineEnd() {
	d.clampCursor()
	r := d.runes()
	_, end := vimLineBounds(r, d.Cursor)
	d.Cursor = end
}

// MoveUp moves cursor up one line in a multiline buffer, returning true if it
// moved to an earlier line (false if already on the first line).
func (d *deskAttachDraft) MoveUp(normalClamp bool) bool {
	d.clampCursor()
	r := d.runes()
	lines, lineIdx, col := vimPosToLineCol(r, d.Cursor)
	if lineIdx == 0 {
		return false
	}
	target := lines[lineIdx-1]
	lineLen := target.end - target.start
	if normalClamp {
		if lineLen == 0 {
			d.Cursor = target.start
		} else {
			d.Cursor = target.start + min(col, lineLen-1)
		}
	} else {
		d.Cursor = target.start + min(col, lineLen)
	}
	return true
}

// MoveDown moves cursor down one line in a multiline buffer, returning true if
// it moved to a later line (false if already on the last line).
func (d *deskAttachDraft) MoveDown(normalClamp bool) bool {
	d.clampCursor()
	r := d.runes()
	lines, lineIdx, col := vimPosToLineCol(r, d.Cursor)
	if lineIdx >= len(lines)-1 {
		return false
	}
	target := lines[lineIdx+1]
	lineLen := target.end - target.start
	if normalClamp {
		if lineLen == 0 {
			d.Cursor = target.start
		} else {
			d.Cursor = target.start + min(col, lineLen-1)
		}
	} else {
		d.Cursor = target.start + min(col, lineLen)
	}
	return true
}

func (d *deskAttachDraft) MoveWordBackward() {
	d.clampCursor()
	r := d.runes()
	i := d.Cursor
	for i > 0 && !isEmacsWordRune(r[i-1]) {
		i--
	}
	for i > 0 && isEmacsWordRune(r[i-1]) {
		i--
	}
	d.Cursor = i
}

func (d *deskAttachDraft) MoveWordForward() {
	d.clampCursor()
	r := d.runes()
	n := len(r)
	i := d.Cursor
	for i < n && !isEmacsWordRune(r[i]) {
		i++
	}
	for i < n && isEmacsWordRune(r[i]) {
		i++
	}
	d.Cursor = i
}

func (d *deskAttachDraft) KillToLineStart(newID func() string) string {
	if d.Sending {
		return ""
	}
	d.clampCursor()
	if d.Cursor == 0 {
		return ""
	}
	r := d.runes()
	start, _ := vimLineBounds(r, d.Cursor)
	killFrom := start
	if killFrom == d.Cursor {
		// At col 0 of a subsequent line: kill the preceding newline.
		killFrom = d.Cursor - 1
	}
	killed := string(r[killFrom:d.Cursor])
	next := append(r[:killFrom:killFrom], r[d.Cursor:]...)
	d.Text = string(next)
	d.Cursor = killFrom
	d.syncIDAfterEdit(newID)
	return killed
}

func (d *deskAttachDraft) KillToLineEnd(newID func() string) string {
	if d.Sending {
		return ""
	}
	d.clampCursor()
	r := d.runes()
	if d.Cursor >= len(r) {
		return ""
	}
	_, end := vimLineBounds(r, d.Cursor)
	killTo := end
	if killTo == d.Cursor && d.Cursor < len(r) && r[d.Cursor] == '\n' {
		killTo = d.Cursor + 1
	}
	if killTo <= d.Cursor {
		return ""
	}
	killed := string(r[d.Cursor:killTo])
	next := append(r[:d.Cursor:d.Cursor], r[killTo:]...)
	d.Text = string(next)
	d.syncIDAfterEdit(newID)
	return killed
}

func (d *deskAttachDraft) KillWordBackward(newID func() string) string {
	if d.Sending {
		return ""
	}
	d.clampCursor()
	if d.Cursor == 0 {
		return ""
	}
	r := d.runes()
	i := d.Cursor
	for i > 0 && (r[i-1] == ' ' || r[i-1] == '\t' || r[i-1] == '\n') {
		i--
	}
	for i > 0 && r[i-1] != ' ' && r[i-1] != '\t' && r[i-1] != '\n' {
		i--
	}
	killed := string(r[i:d.Cursor])
	next := append(r[:i:i], r[d.Cursor:]...)
	d.Text = string(next)
	d.Cursor = i
	d.syncIDAfterEdit(newID)
	return killed
}

func (d *deskAttachDraft) KillEmacsWordBackward(newID func() string) string {
	if d.Sending {
		return ""
	}
	d.clampCursor()
	if d.Cursor == 0 {
		return ""
	}
	r := d.runes()
	i := d.Cursor
	for i > 0 && !isEmacsWordRune(r[i-1]) {
		i--
	}
	for i > 0 && isEmacsWordRune(r[i-1]) {
		i--
	}
	killed := string(r[i:d.Cursor])
	next := append(r[:i:i], r[d.Cursor:]...)
	d.Text = string(next)
	d.Cursor = i
	d.syncIDAfterEdit(newID)
	return killed
}

func (d *deskAttachDraft) KillWordForward(newID func() string) string {
	if d.Sending {
		return ""
	}
	d.clampCursor()
	r := d.runes()
	n := len(r)
	if d.Cursor >= n {
		return ""
	}
	i := d.Cursor
	for i < n && !isEmacsWordRune(r[i]) {
		i++
	}
	for i < n && isEmacsWordRune(r[i]) {
		i++
	}
	if i == d.Cursor {
		return ""
	}
	killed := string(r[d.Cursor:i])
	next := append(r[:d.Cursor:d.Cursor], r[i:]...)
	d.Text = string(next)
	d.syncIDAfterEdit(newID)
	return killed
}

// --- Model accessors & mode handlers ---

func (m *deskAttachModel) KeybindMode() deskAttachKeybindMode {
	if m.editor.mode == "" {
		return deskAttachKeybindEmacs
	}
	return m.editor.mode
}

func (m *deskAttachModel) VimSubmode() deskAttachVimSubmode {
	if m.editor.vimSubmode == "" {
		return deskAttachVimInsert
	}
	return m.editor.vimSubmode
}

func (m *deskAttachModel) SetKeybindMode(mode deskAttachKeybindMode) {
	m.editor.setMode(mode)
	m.draft.clampCursor()
}

func (m *deskAttachModel) clearDraft() {
	m.draft.Clear()
	m.editor.resetAfterDraftClear()
}

func (m *deskAttachModel) handleEscDetach() deskAttachAction {
	if m.isIdleForEsc() {
		m.quit = true
		m.setStatus("Detaching (background desk daemon stays running).", "")
		return deskAttachAction{}
	}
	if m.draft.Text != "" {
		if m.KeybindMode() == deskAttachKeybindEmacs {
			m.setStatus("Unsent draft preserved — use /detach or Ctrl-C twice to detach, or Ctrl-U to clear.", "warn")
		} else {
			m.setStatus("Unsent draft preserved — use /detach or Ctrl-C twice to detach.", "warn")
		}
	} else if m.busy || m.rotating {
		m.setStatus("Turn active in background — use /detach or Ctrl-C to detach (daemon stays running).", "warn")
	}
	return deskAttachAction{}
}

func (m *deskAttachModel) handleArrowUpDown(up bool) {
	if !strings.Contains(m.draft.Text, "\n") {
		if up {
			m.scrollUp(3)
		} else {
			m.scrollDown(3)
		}
		return
	}
	if up {
		if !m.draft.MoveUp(false) {
			m.draft.MoveLineStart()
		}
	} else {
		if !m.draft.MoveDown(false) {
			m.draft.MoveLineEnd()
		}
	}
}

// handleKeyDefault implements clean standard line editing without Emacs/Vim chords.
func (m *deskAttachModel) handleKeyDefault(k string) deskAttachAction {
	switch k {
	case "\x1b": // Esc
		return m.handleEscDetach()

	case "\x04": // Ctrl-D: detach only when empty and not sending
		if !m.draft.HasContent() && !m.draft.Sending {
			m.quit = true
			m.setStatus("Detaching (background desk daemon stays running).", "")
		}
		return deskAttachAction{}

	case "\r":
		return m.SubmitComposer()

	case "\n", "\x1b\r", "\x1b[13;2u", "\x1b[27;2;13~":
		m.draft.Insert("\n", m.newID)
		return deskAttachAction{}

	case "\x1b[A": // Up arrow
		m.handleArrowUpDown(true)
		return deskAttachAction{}

	case "\x1b[B": // Down arrow
		m.handleArrowUpDown(false)
		return deskAttachAction{}

	case "\x7f", "\b":
		if m.draft.Text == "" && len(m.draft.Attachments) > 0 && !m.draft.Sending {
			m.RemoveLastAttachment()
			return deskAttachAction{}
		}
		m.draft.Backspace(m.newID)
		return deskAttachAction{}

	case "\x1b[3~":
		m.draft.Delete(m.newID)
		return deskAttachAction{}

	case "\x1b[D": // Left
		m.draft.MoveLeft()
		return deskAttachAction{}

	case "\x1b[C": // Right
		m.draft.MoveRight()
		return deskAttachAction{}

	case "\x1b[1;3D", "\x1b[1;5D": // Alt-Left / Ctrl-Left
		m.draft.MoveWordBackward()
		return deskAttachAction{}

	case "\x1b[1;3C", "\x1b[1;5C": // Alt-Right / Ctrl-Right
		m.draft.MoveWordForward()
		return deskAttachAction{}

	case "\x1b[H", "\x1b[1~", "\x1bOH": // Home
		m.draft.MoveLineStart()
		return deskAttachAction{}

	case "\x1b[F", "\x1b[4~", "\x1bOF": // End
		m.draft.MoveLineEnd()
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

// handleKeyEmacs implements complete Emacs/readline line editing with a kill-ring.
func (m *deskAttachModel) handleKeyEmacs(k string) deskAttachAction {
	switch k {
	case "\x1b": // Esc
		m.editor.resetEmacsTransient()
		return m.handleEscDetach()

	case "\x04": // Ctrl-D: detach when empty, forward-delete when non-empty
		m.editor.resetEmacsTransient()
		if !m.draft.HasContent() && !m.draft.Sending {
			m.quit = true
			m.setStatus("Detaching (background desk daemon stays running).", "")
			return deskAttachAction{}
		}
		m.draft.Delete(m.newID)
		return deskAttachAction{}

	case "\r":
		m.editor.resetEmacsTransient()
		return m.SubmitComposer()

	case "\n", "\x1b\r", "\x1b[13;2u", "\x1b[27;2;13~":
		m.editor.resetEmacsTransient()
		m.draft.Insert("\n", m.newID)
		return deskAttachAction{}

	case "\x10": // Ctrl-P: previous line in multiline draft, else scroll timeline up
		m.editor.resetEmacsTransient()
		if !strings.Contains(m.draft.Text, "\n") || !m.draft.MoveUp(false) {
			m.scrollUp(3)
		}
		return deskAttachAction{}

	case "\x0e": // Ctrl-N: next line in multiline draft, else scroll timeline down
		m.editor.resetEmacsTransient()
		if !strings.Contains(m.draft.Text, "\n") || !m.draft.MoveDown(false) {
			m.scrollDown(3)
		}
		return deskAttachAction{}

	case "\x1b[A": // Up arrow
		m.editor.resetEmacsTransient()
		m.handleArrowUpDown(true)
		return deskAttachAction{}

	case "\x1b[B": // Down arrow
		m.editor.resetEmacsTransient()
		m.handleArrowUpDown(false)
		return deskAttachAction{}

	case "\x7f", "\b":
		m.editor.resetEmacsTransient()
		if m.draft.Text == "" && len(m.draft.Attachments) > 0 && !m.draft.Sending {
			m.RemoveLastAttachment()
			return deskAttachAction{}
		}
		m.draft.Backspace(m.newID)
		return deskAttachAction{}

	case "\x1b[3~":
		m.editor.resetEmacsTransient()
		m.draft.Delete(m.newID)
		return deskAttachAction{}

	case "\x15": // Ctrl-U: kill to start of line -> kill-ring
		if killed := m.draft.KillToLineStart(m.newID); killed != "" {
			m.editor.pushKill(killed, true)
		}
		return deskAttachAction{}

	case "\x0b": // Ctrl-K: kill to end of line -> kill-ring
		if killed := m.draft.KillToLineEnd(m.newID); killed != "" {
			m.editor.pushKill(killed, false)
		}
		return deskAttachAction{}

	case "\x17": // Ctrl-W: kill previous whitespace-delimited word -> kill-ring
		if killed := m.draft.KillWordBackward(m.newID); killed != "" {
			m.editor.pushKill(killed, true)
		}
		return deskAttachAction{}

	case "\x1b\x7f", "\x1b\b": // Alt-Backspace: kill previous word -> kill-ring
		if killed := m.draft.KillEmacsWordBackward(m.newID); killed != "" {
			m.editor.pushKill(killed, true)
		}
		return deskAttachAction{}

	case "\x1bd", "\x1bD": // Alt-D: kill next word -> kill-ring
		if killed := m.draft.KillWordForward(m.newID); killed != "" {
			m.editor.pushKill(killed, false)
		}
		return deskAttachAction{}

	case "\x19": // Ctrl-Y: yank from kill-ring
		if len(m.editor.killRing) == 0 || m.draft.Sending {
			m.editor.resetEmacsTransient()
			return deskAttachAction{}
		}
		m.editor.lastOpWasKill = false
		m.editor.yankIndex = len(m.editor.killRing) - 1
		yanked := m.editor.killRing[m.editor.yankIndex]
		m.draft.Insert(yanked, m.newID)
		m.editor.lastYankLen = len([]rune(yanked))
		return deskAttachAction{}

	case "\x1by", "\x1bY": // Alt-Y: cycle kill-ring immediately after Ctrl-Y
		if m.editor.lastYankLen <= 0 || len(m.editor.killRing) <= 1 || m.draft.Sending {
			m.editor.resetEmacsTransient()
			return deskAttachAction{}
		}
		m.draft.clampCursor()
		r := m.draft.runes()
		if m.editor.lastYankLen > m.draft.Cursor {
			m.editor.resetEmacsTransient()
			return deskAttachAction{}
		}
		prevIdx := (m.editor.yankIndex - 1 + len(m.editor.killRing)) % len(m.editor.killRing)
		replacement := []rune(m.editor.killRing[prevIdx])
		start := m.draft.Cursor - m.editor.lastYankLen
		next := make([]rune, 0, len(r)-m.editor.lastYankLen+len(replacement))
		next = append(next, r[:start]...)
		next = append(next, replacement...)
		next = append(next, r[m.draft.Cursor:]...)
		m.draft.Text = string(next)
		m.draft.Cursor = start + len(replacement)
		m.draft.syncIDAfterEdit(m.newID)
		m.editor.yankIndex = prevIdx
		m.editor.lastYankLen = len(replacement)
		return deskAttachAction{}

	case "\x1b[D", "\x02": // Left / Ctrl-B
		m.editor.resetEmacsTransient()
		m.draft.MoveLeft()
		return deskAttachAction{}

	case "\x1b[C", "\x06": // Right / Ctrl-F
		m.editor.resetEmacsTransient()
		m.draft.MoveRight()
		return deskAttachAction{}

	case "\x1bb", "\x1bB", "\x1b[1;3D", "\x1b[1;5D": // Alt-B / Alt-Left / Ctrl-Left
		m.editor.resetEmacsTransient()
		m.draft.MoveWordBackward()
		return deskAttachAction{}

	case "\x1bf", "\x1bF", "\x1b[1;3C", "\x1b[1;5C": // Alt-F / Alt-Right / Ctrl-Right
		m.editor.resetEmacsTransient()
		m.draft.MoveWordForward()
		return deskAttachAction{}

	case "\x1b[H", "\x1b[1~", "\x1bOH", "\x01": // Home / Ctrl-A
		m.editor.resetEmacsTransient()
		m.draft.MoveLineStart()
		return deskAttachAction{}

	case "\x1b[F", "\x1b[4~", "\x1bOF", "\x05": // End / Ctrl-E
		m.editor.resetEmacsTransient()
		m.draft.MoveLineEnd()
		return deskAttachAction{}

	case "\t":
		m.editor.resetEmacsTransient()
		m.draft.Insert("    ", m.newID)
		return deskAttachAction{}
	}

	m.editor.resetEmacsTransient()
	if r, _ := utf8.DecodeRuneInString(k); unicode.IsPrint(r) && utf8.RuneCountInString(k) == 1 {
		m.draft.Insert(k, m.newID)
	}
	return deskAttachAction{}
}

// --- Vim modal implementation ---

func (m *deskAttachModel) vimEnsureInsertUndoSnap() {
	if m.editor.vimInsertSnap == nil {
		snap := deskAttachUndoEntry{Text: m.draft.Text, Cursor: m.draft.Cursor}
		m.editor.vimInsertSnap = &snap
	}
}

func (m *deskAttachModel) vimFlushInsertUndoSnap() {
	if m.editor.vimInsertSnap == nil {
		return
	}
	snap := *m.editor.vimInsertSnap
	m.editor.vimInsertSnap = nil
	if snap.Text != m.draft.Text {
		m.editor.pushUndo(snap)
	}
}

func (m *deskAttachModel) vimEnterNormal() {
	m.vimFlushInsertUndoSnap()
	m.editor.clearVimPending()
	if m.VimSubmode() == deskAttachVimInsert {
		m.draft.clampCursor()
		r := m.draft.runes()
		start, _ := vimLineBounds(r, m.draft.Cursor)
		if m.draft.Cursor > start {
			m.draft.Cursor--
		}
		m.draft.Cursor = vimClampNormalPos(r, m.draft.Cursor)
	}
	m.editor.vimSubmode = deskAttachVimNormal
}

func (m *deskAttachModel) vimEnterInsert(preSnap *deskAttachUndoEntry) {
	if m.draft.Sending {
		return
	}
	m.editor.clearVimPending()
	if preSnap != nil {
		cp := *preSnap
		m.editor.vimInsertSnap = &cp
	} else {
		snap := deskAttachUndoEntry{Text: m.draft.Text, Cursor: m.draft.Cursor}
		m.editor.vimInsertSnap = &snap
	}
	m.editor.vimSubmode = deskAttachVimInsert
}

func (m *deskAttachModel) handleKeyVim(k string) deskAttachAction {
	// Fast ESC+<key> coalesced into one Alt-token by deskAttachSplitKeys (e.g.
	// rapid Esc+dd or Esc+h within a single read): treat as Esc followed by the
	// key in NORMAL mode, while preserving Alt+Enter and Alt+Backspace.
	if len(k) >= 2 && k[0] == 0x1b {
		switch k[1] {
		case '[', 'O', '\r', '\n', 0x1b, 0x7f, '\b':
		default:
			m.vimEnterNormal()
			return m.handleKeyVimNormal(k[1:])
		}
	}
	if m.VimSubmode() == deskAttachVimNormal {
		return m.handleKeyVimNormal(k)
	}
	return m.handleKeyVimInsert(k)
}

func (m *deskAttachModel) handleKeyVimInsert(k string) deskAttachAction {
	switch k {
	case "\x1b": // Esc enters NORMAL (never detaches in vim mode)
		m.vimEnterNormal()
		return deskAttachAction{}

	case "\r":
		m.vimFlushInsertUndoSnap()
		return m.SubmitComposer()

	case "\n", "\x1b\r", "\x1b[13;2u", "\x1b[27;2;13~":
		m.vimEnsureInsertUndoSnap()
		m.draft.Insert("\n", m.newID)
		return deskAttachAction{}

	case "\x1b[A":
		m.handleArrowUpDown(true)
		return deskAttachAction{}

	case "\x1b[B":
		m.handleArrowUpDown(false)
		return deskAttachAction{}

	case "\x1b[D":
		m.draft.MoveLeft()
		return deskAttachAction{}

	case "\x1b[C":
		m.draft.MoveRight()
		return deskAttachAction{}

	case "\x1b[1;3D", "\x1b[1;5D":
		m.draft.MoveWordBackward()
		return deskAttachAction{}

	case "\x1b[1;3C", "\x1b[1;5C":
		m.draft.MoveWordForward()
		return deskAttachAction{}

	case "\x1b[H", "\x1b[1~", "\x1bOH":
		m.draft.MoveLineStart()
		return deskAttachAction{}

	case "\x1b[F", "\x1b[4~", "\x1bOF":
		m.draft.MoveLineEnd()
		return deskAttachAction{}

	case "\x7f", "\b":
		if m.draft.Text == "" && len(m.draft.Attachments) > 0 && !m.draft.Sending {
			m.RemoveLastAttachment()
			return deskAttachAction{}
		}
		m.vimEnsureInsertUndoSnap()
		m.draft.Backspace(m.newID)
		return deskAttachAction{}

	case "\x1b[3~":
		m.vimEnsureInsertUndoSnap()
		m.draft.Delete(m.newID)
		return deskAttachAction{}

	case "\x17", "\x1b\x7f", "\x1b\b": // Vim insert Ctrl-W / Alt-Backspace
		m.vimEnsureInsertUndoSnap()
		m.draft.DeleteWordBackward(m.newID)
		return deskAttachAction{}

	case "\x15": // Vim insert Ctrl-U: kill to start of current line
		m.vimEnsureInsertUndoSnap()
		_ = m.draft.KillToLineStart(m.newID)
		return deskAttachAction{}

	case "\t":
		m.vimEnsureInsertUndoSnap()
		m.draft.Insert("    ", m.newID)
		return deskAttachAction{}
	}

	if r, _ := utf8.DecodeRuneInString(k); unicode.IsPrint(r) && utf8.RuneCountInString(k) == 1 {
		m.vimEnsureInsertUndoSnap()
		m.draft.Insert(k, m.newID)
	}
	return deskAttachAction{}
}

func (m *deskAttachModel) vimApplyLinewiseOp(op byte, startLine, endLine int) {
	r := m.draft.runes()
	lines := vimLines(r)
	startLine = max(0, min(startLine, len(lines)-1))
	endLine = max(startLine, min(endLine, len(lines)-1))

	m.editor.vimReg = string(r[lines[startLine].start:lines[endLine].end])
	m.editor.vimRegLine = true

	if op == 'y' {
		m.draft.Cursor = vimFirstNonBlank(r, lines[startLine])
		return
	}
	if m.draft.Sending {
		return
	}

	snap := deskAttachUndoEntry{Text: m.draft.Text, Cursor: m.draft.Cursor}
	if op == 'c' {
		if len(r) == 0 {
			m.vimEnterInsert(nil)
			return
		}
		next := make([]rune, 0, len(r)-(lines[endLine].end-lines[startLine].start))
		next = append(next, r[:lines[startLine].start]...)
		next = append(next, r[lines[endLine].end:]...)
		m.draft.Text = string(next)
		m.draft.Cursor = lines[startLine].start
		m.draft.syncIDAfterEdit(m.newID)
		m.vimEnterInsert(&snap)
		return
	}

	// op == 'd'
	if len(r) == 0 {
		return
	}
	m.editor.pushUndo(snap)
	if startLine == 0 && endLine == len(lines)-1 {
		m.draft.Text = ""
		m.draft.Cursor = 0
		m.draft.syncIDAfterEdit(m.newID)
		return
	}
	var next []rune
	var targetLine int
	if endLine < len(lines)-1 {
		next = append(r[:lines[startLine].start:lines[startLine].start], r[lines[endLine].end+1:]...)
		targetLine = startLine
	} else {
		next = append(r[:lines[startLine].start-1:lines[startLine].start-1], r[lines[endLine].end:]...)
		targetLine = startLine - 1
	}
	m.draft.Text = string(next)
	newLines := vimLines(next)
	targetLine = max(0, min(targetLine, len(newLines)-1))
	m.draft.Cursor = vimFirstNonBlank(next, newLines[targetLine])
	m.draft.syncIDAfterEdit(m.newID)
}

func (m *deskAttachModel) vimApplyCharwiseOp(op byte, from, to int) {
	r := m.draft.runes()
	n := len(r)
	from = max(0, min(from, n))
	to = max(from, min(to, n))

	if from == to {
		if op == 'c' {
			m.vimEnterInsert(nil)
		}
		return
	}

	m.editor.vimReg = string(r[from:to])
	m.editor.vimRegLine = false

	if op == 'y' {
		m.draft.Cursor = vimClampNormalPos(r, from)
		return
	}
	if m.draft.Sending {
		return
	}

	snap := deskAttachUndoEntry{Text: m.draft.Text, Cursor: m.draft.Cursor}
	next := append(r[:from:from], r[to:]...)
	if op == 'c' {
		m.draft.Text = string(next)
		m.draft.Cursor = from
		m.draft.syncIDAfterEdit(m.newID)
		m.vimEnterInsert(&snap)
		return
	}

	// op == 'd'
	m.editor.pushUndo(snap)
	m.draft.Text = string(next)
	m.draft.Cursor = vimClampNormalPos(next, from)
	m.draft.syncIDAfterEdit(m.newID)
}

func (m *deskAttachModel) vimPaste(after bool, count int) {
	if m.editor.vimReg == "" || m.draft.Sending || count <= 0 {
		return
	}
	if regLen := len(m.editor.vimReg); regLen > 0 && count > deskAttachMaxPasteBytes/regLen {
		count = max(1, deskAttachMaxPasteBytes/regLen)
	}
	m.editor.pushUndo(deskAttachUndoEntry{Text: m.draft.Text, Cursor: m.draft.Cursor})
	r := m.draft.runes()
	if m.editor.vimRegLine {
		var parts []string
		for range count {
			parts = append(parts, m.editor.vimReg)
		}
		pasted := []rune(strings.Join(parts, "\n"))
		if len(r) == 0 {
			m.draft.Text = string(pasted)
			newLines := vimLines(pasted)
			m.draft.Cursor = vimFirstNonBlank(pasted, newLines[0])
			m.draft.syncIDAfterEdit(m.newID)
			return
		}
		start, end := vimLineBounds(r, m.draft.Cursor)
		if after {
			next := make([]rune, 0, len(r)+1+len(pasted))
			next = append(next, r[:end]...)
			next = append(next, '\n')
			next = append(next, pasted...)
			next = append(next, r[end:]...)
			m.draft.Text = string(next)
			_, targetLine, _ := vimPosToLineCol(next, end+1)
			newLines := vimLines(next)
			m.draft.Cursor = vimFirstNonBlank(next, newLines[targetLine])
		} else {
			next := make([]rune, 0, len(r)+1+len(pasted))
			next = append(next, r[:start]...)
			next = append(next, pasted...)
			next = append(next, '\n')
			next = append(next, r[start:]...)
			m.draft.Text = string(next)
			_, targetLine, _ := vimPosToLineCol(next, start)
			newLines := vimLines(next)
			m.draft.Cursor = vimFirstNonBlank(next, newLines[targetLine])
		}
		m.draft.syncIDAfterEdit(m.newID)
		return
	}

	// Characterwise paste.
	pasted := []rune(strings.Repeat(m.editor.vimReg, count))
	start, end := vimLineBounds(r, m.draft.Cursor)
	insPos := m.draft.Cursor
	if after {
		if start < end {
			insPos = min(end, m.draft.Cursor+1)
		} else {
			insPos = start
		}
	}
	next := make([]rune, 0, len(r)+len(pasted))
	next = append(next, r[:insPos]...)
	next = append(next, pasted...)
	next = append(next, r[insPos:]...)
	m.draft.Text = string(next)
	if len(pasted) > 0 {
		m.draft.Cursor = vimClampNormalPos(next, insPos+len(pasted)-1)
	} else {
		m.draft.Cursor = vimClampNormalPos(next, insPos)
	}
	m.draft.syncIDAfterEdit(m.newID)
}

func (m *deskAttachModel) vimUndo(count int) {
	if m.draft.Sending || count <= 0 {
		return
	}
	if len(m.editor.vimUndoStack) == 0 {
		m.setStatus("Already at oldest change.", "")
		return
	}
	var entry deskAttachUndoEntry
	steps := min(count, len(m.editor.vimUndoStack))
	for range steps {
		n := len(m.editor.vimUndoStack)
		entry = m.editor.vimUndoStack[n-1]
		m.editor.vimUndoStack = m.editor.vimUndoStack[:n-1]
	}
	m.draft.Text = entry.Text
	m.draft.Cursor = vimClampNormalPos([]rune(entry.Text), entry.Cursor)
	m.draft.syncIDAfterEdit(m.newID)
}

func (m *deskAttachModel) vimHandleNormalScroll(k string) bool {
	switch k {
	case "\x15": // Ctrl-U: half-page up
		count, explicit := m.editor.effectiveVimCount()
		m.editor.clearVimPending()
		delta := max(3, m.lastViewRows/2)
		if explicit {
			delta = count
		}
		m.scrollUp(delta)
		return true
	case "\x04": // Ctrl-D: half-page down (never detaches in vim NORMAL)
		count, explicit := m.editor.effectiveVimCount()
		m.editor.clearVimPending()
		delta := max(3, m.lastViewRows/2)
		if explicit {
			delta = count
		}
		m.scrollDown(delta)
		return true
	case "\x02": // Ctrl-B: full-page up
		count, _ := m.editor.effectiveVimCount()
		m.editor.clearVimPending()
		m.scrollUp(max(3, m.lastViewRows) * count)
		return true
	case "\x06": // Ctrl-F: full-page down
		count, _ := m.editor.effectiveVimCount()
		m.editor.clearVimPending()
		m.scrollDown(max(3, m.lastViewRows) * count)
		return true
	case "\x19": // Ctrl-Y: scroll timeline up N lines
		count, _ := m.editor.effectiveVimCount()
		m.editor.clearVimPending()
		m.scrollUp(count)
		return true
	case "\x05": // Ctrl-E: scroll timeline down N lines
		count, _ := m.editor.effectiveVimCount()
		m.editor.clearVimPending()
		m.scrollDown(count)
		return true
	default:
		return false
	}
}

func (m *deskAttachModel) vimHandleNormalPendingG(r []rune, k string) {
	op := m.editor.vimOp
	count, explicit := m.editor.effectiveVimCount()
	m.editor.clearVimPending()
	if k != "g" {
		return
	}
	multiline := strings.Contains(m.draft.Text, "\n")
	if op == 0 && !multiline && !explicit {
		m.scrollFromTop = 0
		m.stickToBottom = false
		return
	}
	lines, curLine, _ := vimPosToLineCol(r, m.draft.Cursor)
	targetLine := 0
	if explicit {
		targetLine = max(0, min(count-1, len(lines)-1))
	}
	if op != 0 {
		lo, hi := min(curLine, targetLine), max(curLine, targetLine)
		m.vimApplyLinewiseOp(op, lo, hi)
		return
	}
	m.draft.Cursor = vimFirstNonBlank(r, lines[targetLine])
}

func (m *deskAttachModel) vimHandleNormalMotion(r []rune, k string, count int, explicit bool) bool {
	switch k {
	case "h", "\x1b[D", "\x7f", "\b":
		start, _ := vimLineBounds(r, m.draft.Cursor)
		m.draft.Cursor = max(start, m.draft.Cursor-count)
	case "l", "\x1b[C", " ":
		start, end := vimLineBounds(r, m.draft.Cursor)
		if start < end {
			m.draft.Cursor = min(end-1, m.draft.Cursor+count)
		}
	case "j", "\x1b[B", "\n":
		if !strings.Contains(m.draft.Text, "\n") {
			m.scrollDown(count)
			return true
		}
		for range count {
			if !m.draft.MoveDown(true) {
				break
			}
		}
	case "k", "\x1b[A":
		if !strings.Contains(m.draft.Text, "\n") {
			m.scrollUp(count)
			return true
		}
		for range count {
			if !m.draft.MoveUp(true) {
				break
			}
		}
	case "0", "\x1b[H", "\x1b[1~", "\x1bOH":
		start, _ := vimLineBounds(r, m.draft.Cursor)
		m.draft.Cursor = start
	case "^":
		start, end := vimLineBounds(r, m.draft.Cursor)
		m.draft.Cursor = vimFirstNonBlank(r, vimLineSpan{start: start, end: end})
	case "$", "\x1b[F", "\x1b[4~", "\x1bOF":
		lines, curLine, _ := vimPosToLineCol(r, m.draft.Cursor)
		targetLine := min(len(lines)-1, curLine+count-1)
		sp := lines[targetLine]
		if sp.start < sp.end {
			m.draft.Cursor = sp.end - 1
		} else {
			m.draft.Cursor = sp.start
		}
	case "w":
		m.draft.Cursor = vimClampNormalPos(r, vimNextWordStart(r, m.draft.Cursor, count))
	case "b":
		m.draft.Cursor = vimClampNormalPos(r, vimPrevWordStart(r, m.draft.Cursor, count))
	case "e":
		m.draft.Cursor = vimClampNormalPos(r, vimWordEnd(r, m.draft.Cursor, count))
	case "G":
		if !strings.Contains(m.draft.Text, "\n") && !explicit {
			m.stickToBottom = true
			return true
		}
		lines := vimLines(r)
		targetLine := len(lines) - 1
		if explicit {
			targetLine = max(0, min(count-1, len(lines)-1))
		}
		m.draft.Cursor = vimFirstNonBlank(r, lines[targetLine])
	default:
		return false
	}
	return true
}

func (m *deskAttachModel) vimHandleNormalInsertEntry(r []rune, k string) bool {
	switch k {
	case "i", "a", "I", "A", "o", "O":
	default:
		return false
	}
	if m.draft.Sending {
		m.editor.clearVimPending()
		return true
	}
	switch k {
	case "i":
		m.vimEnterInsert(nil)
	case "a":
		start, end := vimLineBounds(r, m.draft.Cursor)
		if start < end {
			m.draft.Cursor = min(end, m.draft.Cursor+1)
		}
		m.vimEnterInsert(nil)
	case "I":
		start, end := vimLineBounds(r, m.draft.Cursor)
		if start < end {
			m.draft.Cursor = vimFirstNonBlank(r, vimLineSpan{start: start, end: end})
		} else {
			m.draft.Cursor = start
		}
		m.vimEnterInsert(nil)
	case "A":
		_, end := vimLineBounds(r, m.draft.Cursor)
		m.draft.Cursor = end
		m.vimEnterInsert(nil)
	case "o":
		snap := deskAttachUndoEntry{Text: m.draft.Text, Cursor: m.draft.Cursor}
		_, end := vimLineBounds(r, m.draft.Cursor)
		next := make([]rune, 0, len(r)+1)
		next = append(next, r[:end]...)
		next = append(next, '\n')
		next = append(next, r[end:]...)
		m.draft.Text = string(next)
		m.draft.Cursor = end + 1
		m.draft.syncIDAfterEdit(m.newID)
		m.vimEnterInsert(&snap)
	case "O":
		snap := deskAttachUndoEntry{Text: m.draft.Text, Cursor: m.draft.Cursor}
		start, _ := vimLineBounds(r, m.draft.Cursor)
		next := make([]rune, 0, len(r)+1)
		next = append(next, r[:start]...)
		next = append(next, '\n')
		next = append(next, r[start:]...)
		m.draft.Text = string(next)
		m.draft.Cursor = start
		m.draft.syncIDAfterEdit(m.newID)
		m.vimEnterInsert(&snap)
	}
	return true
}

func (m *deskAttachModel) vimHandleNormalEdit(r []rune, k string, count int) {
	switch k {
	case "x", "\x1b[3~":
		_, end := vimLineBounds(r, m.draft.Cursor)
		to := min(end, m.draft.Cursor+count)
		m.vimApplyCharwiseOp('d', m.draft.Cursor, to)
	case "X":
		start, _ := vimLineBounds(r, m.draft.Cursor)
		from := max(start, m.draft.Cursor-count)
		m.vimApplyCharwiseOp('d', from, m.draft.Cursor)
	case "D":
		lines, curLine, _ := vimPosToLineCol(r, m.draft.Cursor)
		targetLine := min(len(lines)-1, curLine+count-1)
		m.vimApplyCharwiseOp('d', m.draft.Cursor, lines[targetLine].end)
	case "C":
		lines, curLine, _ := vimPosToLineCol(r, m.draft.Cursor)
		targetLine := min(len(lines)-1, curLine+count-1)
		m.vimApplyCharwiseOp('c', m.draft.Cursor, lines[targetLine].end)
	case "S":
		lines, curLine, _ := vimPosToLineCol(r, m.draft.Cursor)
		endLine := min(len(lines)-1, curLine+count-1)
		m.vimApplyLinewiseOp('c', curLine, endLine)
	case "Y":
		lines, curLine, _ := vimPosToLineCol(r, m.draft.Cursor)
		endLine := min(len(lines)-1, curLine+count-1)
		m.vimApplyLinewiseOp('y', curLine, endLine)
	case "p":
		m.vimPaste(true, count)
	case "P":
		m.vimPaste(false, count)
	case "u":
		m.vimUndo(count)
	}
}

func (m *deskAttachModel) handleKeyVimNormal(k string) deskAttachAction {
	r := m.draft.runes()
	m.draft.Cursor = vimClampNormalPos(r, m.draft.Cursor)

	// Esc in NORMAL cancels any pending count/operator/g; NEVER detaches.
	if k == "\x1b" {
		m.editor.clearVimPending()
		return deskAttachAction{}
	}
	if k == "\r" {
		m.editor.clearVimPending()
		return m.SubmitComposer()
	}
	if m.vimHandleNormalScroll(k) {
		return deskAttachAction{}
	}
	if m.editor.vimPendingG {
		m.vimHandleNormalPendingG(r, k)
		return deskAttachAction{}
	}

	// Count prefix digits: 1-9 always extend count; 0 extends count if active,
	// else acts as start-of-line motion.
	if len(k) == 1 && k[0] >= '1' && k[0] <= '9' {
		m.editor.appendVimDigit(int(k[0] - '0'))
		return deskAttachAction{}
	}
	if k == "0" {
		hasActiveCount := (m.editor.vimOp == 0 && m.editor.vimCount > 0) || (m.editor.vimOp != 0 && m.editor.vimOpCount > 0)
		if hasActiveCount {
			m.editor.appendVimDigit(0)
			return deskAttachAction{}
		}
	}

	// Pending operator dispatch (`d`, `c`, `y`).
	if op := m.editor.vimOp; op != 0 {
		count, explicit := m.editor.effectiveVimCount()
		if len(k) == 1 && k[0] == op {
			m.editor.clearVimPending()
			lines, curLine, _ := vimPosToLineCol(r, m.draft.Cursor)
			endLine := min(len(lines)-1, curLine+count-1)
			m.vimApplyLinewiseOp(op, curLine, endLine)
			return deskAttachAction{}
		}
		if k == "g" {
			m.editor.vimPendingG = true
			return deskAttachAction{}
		}
		m.editor.clearVimPending()
		return m.vimExecOperatorMotion(op, k, count, explicit)
	}

	if k == "d" || k == "c" || k == "y" {
		m.editor.vimOp = k[0]
		return deskAttachAction{}
	}
	if k == "g" {
		m.editor.vimPendingG = true
		return deskAttachAction{}
	}

	count, explicit := m.editor.effectiveVimCount()
	m.editor.clearVimPending()
	if m.vimHandleNormalMotion(r, k, count, explicit) {
		return deskAttachAction{}
	}
	if m.vimHandleNormalInsertEntry(r, k) {
		return deskAttachAction{}
	}
	m.vimHandleNormalEdit(r, k, count)
	return deskAttachAction{}
}

func (m *deskAttachModel) vimExecOperatorMotion(op byte, k string, count int, explicit bool) deskAttachAction {
	r := m.draft.runes()
	pos := vimClampNormalPos(r, m.draft.Cursor)

	switch k {
	case "w":
		end := vimDeleteWordEnd(r, pos, count, op == 'c')
		m.vimApplyCharwiseOp(op, pos, end)
	case "b":
		target := vimPrevWordStart(r, pos, count)
		m.vimApplyCharwiseOp(op, target, pos)
	case "e":
		if len(r) == 0 {
			m.vimApplyCharwiseOp(op, 0, 0)
			return deskAttachAction{}
		}
		target := vimWordEnd(r, pos, count)
		m.vimApplyCharwiseOp(op, pos, min(len(r), target+1))
	case "h", "\x1b[D":
		start, _ := vimLineBounds(r, pos)
		target := max(start, pos-count)
		m.vimApplyCharwiseOp(op, target, pos)
	case "l", "\x1b[C":
		_, end := vimLineBounds(r, pos)
		target := min(end, pos+count)
		m.vimApplyCharwiseOp(op, pos, target)
	case "0", "\x1b[H", "\x1b[1~", "\x1bOH":
		start, _ := vimLineBounds(r, pos)
		m.vimApplyCharwiseOp(op, start, pos)
	case "^":
		start, end := vimLineBounds(r, pos)
		target := vimFirstNonBlank(r, vimLineSpan{start: start, end: end})
		if target < pos {
			m.vimApplyCharwiseOp(op, target, pos)
		} else {
			m.vimApplyCharwiseOp(op, pos, target)
		}
	case "$", "\x1b[F", "\x1b[4~", "\x1bOF":
		lines, curLine, _ := vimPosToLineCol(r, pos)
		targetLine := min(len(lines)-1, curLine+count-1)
		m.vimApplyCharwiseOp(op, pos, lines[targetLine].end)
	case "j", "\x1b[B":
		lines, curLine, _ := vimPosToLineCol(r, pos)
		endLine := min(len(lines)-1, curLine+count)
		m.vimApplyLinewiseOp(op, curLine, endLine)
	case "k", "\x1b[A":
		_, curLine, _ := vimPosToLineCol(r, pos)
		startLine := max(0, curLine-count)
		m.vimApplyLinewiseOp(op, startLine, curLine)
	case "G":
		lines, curLine, _ := vimPosToLineCol(r, pos)
		targetLine := len(lines) - 1
		if explicit {
			targetLine = max(0, min(count-1, len(lines)-1))
		}
		lo, hi := min(curLine, targetLine), max(curLine, targetLine)
		m.vimApplyLinewiseOp(op, lo, hi)
	}
	return deskAttachAction{}
}
