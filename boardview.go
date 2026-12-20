package main

import (
	"fmt"
	"strings"
	"time"
)

// renderBoard is the whole screen for a w×hgt terminal. Each line clears to
// its end instead of the screen clearing first, so a redraw doesn't flicker.
func renderBoard(m *board, w, hgt int) string {
	w, hgt = max(w, 20), max(hgt, 6)
	m.hits.reset(w, hgt)
	layout := effectiveLayout(m.layout, w)
	var lines []string
	add := func(style, text string) { lines = append(lines, style+fit(text, w)+ansiReset) }

	add(ansiBold, m.titleLine())
	// The pinned health strip (boardhealth.go): under the title in every
	// view, so a dead Layer 2 or an exhausted router is visible wherever
	// the operator is standing.
	if main, detail := m.data.Health.stripLines(); main != "" {
		style := ansiDim
		switch {
		case m.data.Health.bad():
			style = ansiRed + ansiBold
		case detail != "":
			style = ansiYellow
		}
		add(style, main)
		if detail != "" {
			add(style, detail)
		}
	}
	if m.view == viewList {
		if line := catchupBoardLine(m.all, m.data.Snooze, m.now()); line != "" {
			add(ansiCyan, line)
		}
	}
	if line := filterLine(m.filter); line != "" && m.view != viewGC && m.view != viewEvents && m.view != viewAnswer && m.view != viewQueue {
		add(ansiCyan, line)
	}
	if line := filterLine(m.queueFilter); line != "" && m.view == viewQueue {
		add(ansiCyan, line)
	}
	// The bottom three lines: the selected task's latest note, the status or
	// question being asked, and the key hint.
	rowOffset := len(lines)
	body := max(0, hgt-len(lines)-3)
	switch m.view {
	case viewHelp:
		for i, l := range helpLinesFor(m.back) {
			if i < body {
				add("", l)
			}
		}
	case viewGC:
		lines = append(lines, m.gcLines(w, body, rowOffset)...)
	case viewEvents:
		lines = append(lines, m.eventsLines(w, body, rowOffset)...)
	case viewAnswer:
		lines = append(lines, m.answerLines(w, body, rowOffset)...)
	case viewQueue:
		if layout == layoutWide {
			lines = append(lines, m.wideSplitLines(w, body, rowOffset, true)...)
		} else {
			lines = append(lines, m.queueLines(w, body, rowOffset)...)
		}
	default:
		switch {
		case layout == layoutWide:
			lines = append(lines, m.wideSplitLines(w, body, rowOffset, false)...)
		case m.view == viewList && layout == layoutCompact:
			lines = append(lines, m.compactListLines(w, body, rowOffset)...)
		default:
			var detail []styledLine
			if m.view == viewDetail && m.sel() != nil {
				r := m.sel()
				if r.task.ID != m.scrolledOn {
					m.scroll, m.scrolledOn = 0, r.task.ID
				}
				detail = append(rpcBoardDetail(*r, m.now()), detailLinesWithOpts(*r, m.details[r.task.ID], w, detailOpts{now: m.now()})...)
				m.scroll = min(m.scroll, max(0, len(detail)-1))
				detail = detail[m.scroll:]
			}
			lines = append(lines, m.listLinesWithHits(w, body, rowOffset, detail)...)
		}
	}
	for len(lines) < hgt-3 {
		lines = append(lines, "")
	}

	preview := ""
	if r := m.sel(); r != nil && m.view == viewList {
		if r.pending != nil {
			preview = r.pending.bannerLine()
		} else if r.run != "" {
			preview = "Run: " + r.run
		} else if entries := plainHistoryText(r.task.Notes); len(entries) > 0 {
			preview = entries[len(entries)-1].Text
		}
	} else if it := m.queueSel(); it != nil && m.view == viewQueue {
		if it.row.pending != nil {
			preview = it.row.pending.bannerLine()
		} else if it.rec != nil && it.recLabel != "" {
			preview = fmt.Sprintf("★ rec %d: %s  (f follow · ↵ open · z snooze)", *it.rec, it.recLabel)
		} else if it.runCmd != "" {
			preview = "Run: " + it.runCmd + "  (↵ copy/complete · p copy · z snooze)"
		} else if it.summary != "" {
			preview = it.summary
		}
	} else if r := m.evSel(); r != nil && m.view == viewEvents {
		if r.inboxFile != "" {
			preview = "inbox: " + r.inboxFile + "  (i ack · ↵ jump)"
		} else if r.summary != "" {
			preview = r.summary
		}
	}
	add(ansiDim, preview)
	if a := m.ask; a != nil {
		text := a.prompt
		if a.text {
			text += a.buf + "▏"
		}
		// The end of what's typed stays in view.
		if r := []rune(text); len(r) > w {
			text = "…" + string(r[len(r)-w+1:])
		}
		if !a.text {
			m.recordConfirmHits(len(lines), text, a.keys)
		}
		add(ansiYellow+ansiBold, text)
	} else {
		status := m.status
		if m.view == viewList || m.view == viewDetail {
			status = statusFor(m.rows, m.cur, status)
		}
		add(ansiRed, status)
	}
	add(ansiDim, m.hintFor(w))

	var s strings.Builder
	s.WriteString("\x1b[H")
	for i, l := range lines[:hgt] {
		s.WriteString(l)
		s.WriteString("\x1b[K")
		if i < hgt-1 {
			s.WriteString("\r\n")
		}
	}
	return s.String()
}

// recordConfirmHits records clickable/tappable column spans on a single-key
// confirmation line (such as "…  y/n" or "…  y/n · e +note") for touch screens.
func (m *board) recordConfirmHits(screenRow int, text, keys string) {
	m.hits.confirmRow = screenRow
	runes := []rune(text)
	findToken := func(tok string) (int, int, bool) {
		idx := strings.LastIndex(text, tok)
		if idx < 0 {
			return 0, 0, false
		}
		col := len([]rune(text[:idx]))
		return col, col + len([]rune(tok)), true
	}
	if strings.Contains(keys, "y") {
		if s, e, ok := findToken("y/n"); ok {
			m.hits.confirmKeys["y"] = [2]int{s, s + 2}
			m.hits.confirmKeys["n"] = [2]int{s + 2, min(len(runes), e+1)}
		}
	}
	if strings.Contains(keys, "e") {
		if s, e, ok := findToken("e +note"); ok {
			m.hits.confirmKeys["e"] = [2]int{s, e}
		}
	}
}

// titleLine says how much is open, how much needs the user, and how fresh
// the tasks are: a first paint from the cache says so until bd answers.
func (m *board) titleLine() string {
	total, needs := boardCounts(m.all)
	parts := []string{"quartermaster", fmt.Sprintf("%d open", total)}
	if needs > 0 {
		parts = append(parts, fmt.Sprintf("%d need you", needs))
	}
	switch m.view {
	case viewGC:
		parts[0] = "quartermaster tidy"
		parts = parts[:1]
		switch {
		case m.gcLoading:
			parts = append(parts, "looking for leftovers…")
		case m.gcLoaded:
			parts = append(parts, fmt.Sprintf("%d to look at", len(m.gc)))
			if m.gcTook >= time.Second {
				parts = append(parts, fmt.Sprintf("scanned in %.1fs", m.gcTook.Seconds()))
			}
			if n := len(m.gcMarked); n > 0 {
				parts = append(parts, fmt.Sprintf("%d marked", n))
			}
		}
	case viewEvents:
		parts = []string{
			"quartermaster events",
			fmt.Sprintf("%d unread inbox", len(m.data.Inbox)),
			fmt.Sprintf("%d recent", len(m.feed)+len(m.autoRecs)),
		}
		if m.evLoading {
			parts = append(parts, "refreshing…")
		} else if m.evErr != "" {
			parts = append(parts, "events failed: "+m.evErr)
		}
		return strings.Join(parts, " · ")
	case viewQueue:
		waiting := fmt.Sprintf("%d waiting", len(m.queue))
		if m.queueFilterActive() {
			waiting = fmt.Sprintf("%d of %d waiting", len(m.queue), m.queueUnfiltered)
		}
		parts = []string{"quartermaster queue", waiting}
		if m.queueSnoozed > 0 {
			parts = append(parts, fmt.Sprintf("%d snoozed", m.queueSnoozed))
		}
		if m.layout != layoutAuto {
			parts = append(parts, m.layout.String())
		}
	case viewAnswer:
		parts = []string{"quartermaster answer"}
		if m.ans != nil {
			if m.ans.fromQueue && m.ans.queueTotal > 0 {
				parts = append(parts, queuePositionTag(m.ans.queueIdx, m.ans.queueTotal))
				if m.queueFilterActive() {
					// ]/[ and auto-advance step through the filtered queue.
					parts = append(parts, "/"+m.queueFilter.query)
				}
			}
			parts = append(parts, m.ans.taskID)
			switch m.ans.kind {
			case answerKindPrompt:
				parts = append(parts, "approval prompt")
			case answerKindRun:
				parts = append(parts, "a command to run")
			default:
				parts = append(parts, "needs you")
				if m.ans.question != nil {
					if why := m.ans.question.stopReason(); why != "" {
						parts = append(parts, "stop line: "+why)
					}
				}
			}
			if m.ans.loading {
				parts = append(parts, "loading…")
			} else if pa := m.pendingAnswerFor(m.ans.taskID); pa != nil {
				parts = append(parts, pa.optionTag())
			}
		}
		return strings.Join(parts, " · ")
	default:
		if n := len(m.marked); n > 0 {
			parts = append(parts, fmt.Sprintf("%d marked", n))
		}
		if m.layout != layoutAuto {
			parts = append(parts, m.layout.String())
		}
		parts = append(parts, "by "+m.sort.String())
	}
	switch {
	case m.tasksErr != "":
		parts = append(parts, "tasks failed: "+m.tasksErr)
	case m.data.TasksAt.IsZero() && m.tasksLoading:
		parts = append(parts, "loading tasks…")
	case m.tasksLoading:
		parts = append(parts, "tasks "+strings.TrimSuffix(ago(m.data.TasksAt, m.now()), " ago")+" old, refreshing…")
	case !m.data.TasksAt.IsZero():
		parts = append(parts, "tasks "+ago(m.data.TasksAt, m.now()))
	}
	return strings.Join(parts, " · ")
}

func (m *board) hint() string {
	return m.hintFor(100)
}

func (m *board) hintFor(w int) string {
	compact := w <= boardCompactMaxW
	switch {
	case m.ask != nil && m.ask.text:
		if compact {
			return "↵ send  esc cancel"
		}
		return "↵ send  esc cancel  ⌫ ^w ^u edit"
	case m.ask != nil:
		return "press a key above (or tap y/n), anything else cancels"
	case m.filter.typing:
		return "type to filter  ↵ keep  esc clear  ⌫ edit"
	case m.queueFilter.typing && m.view == viewQueue:
		return "type an id or title  ↵ keep  esc clear  ⌫ edit"
	case m.view == viewHelp:
		return "any key returns"
	case m.view == viewGC:
		if compact {
			return "spc mark  C close  d resolve  esc back"
		}
		return "space mark  * all  C close  u release  d resolve  i dismiss  ↵ focus  r rescan  esc back  ? help"
	case m.view == viewEvents:
		if compact {
			return "j/k move  ↵ jump  i ack  esc back"
		}
		return "j/k move  ↵ jump to task  i ack inbox  r refresh  E/esc back  ? help"
	case m.view == viewQueue:
		if it := m.queueSel(); it != nil && it.kind == queueKindRun {
			return "↵/A inspect RUN  p copy  / find  Q back"
		}
		if compact {
			return "1-9 pick  f ★rec  ↵ full  t text  z snooze  / find  Q"
		}
		return "1-9 pick  f ★rec  t text  ↵/A full  z snooze  / filter  H snoozed  o PR  @ coord  L layout  Q board  ? help"
	case m.view == viewAnswer:
		if m.ans != nil && m.ans.kind == answerKindPrompt {
			if compact {
				return "1-9 pick  y/↵ send  ]/[ next  r reload  esc"
			}
			return "1-9 pick (y/↵ send)  ]/[ queue  j/k scroll  r reload  esc back  ? help"
		}
		if m.ans != nil && m.ans.kind == answerKindRun {
			if compact {
				return "c copy  d report  r reload  z snooze  esc"
			}
			return "c copy cmd  d/↵ report outcome  r reload  z snooze  ]/[ queue  esc back  ? help"
		}
		if compact {
			return "1-9 pick  f ★rec  t text  z snooze  ]/[  esc"
		}
		return "1-9 pick (y/↵ send, e +note)  f/↵ ★rec  t custom  z snooze  ]/[ queue  r reload  esc back  ? help"
	case m.view == viewDetail:
		if compact {
			return "J/K scroll  A answer  f ★rec  z snooze  esc"
		}
		return "J/K scroll  V RPC view  a note  A answer  f ★rec  z snooze  o PR  l Linear  b task in pager  esc back"
	}
	if compact {
		return "Q queue  A act  f ★rec  z snooze  N new  @ coord  ?"
	}
	return "Q queue  ↵ focus/start  space detail  A answer  f ★rec  z snooze  D role  E events  H health  N new  @ coord  L layout  ? help"
}

// agentGlyph is the agent column: working, idle or done, waiting on an
// approval, or none.
func agentGlyph(a *Agent) (string, string) {
	switch {
	case a == nil:
		return " ", ""
	case a.Status == "working":
		return "●", ansiGreen
	case a.Status == "blocked":
		return "!", ansiRed
	default:
		return "○", ansiDim
	}
}

// listLinesWithHits renders the classic 1-line list (and optional stacked
// detail pane) while recording screen-row hit targets for mouse/touch selection.
func (m *board) listLinesWithHits(w, body, rowOffset int, detail ...[]styledLine) []string {
	var det []styledLine
	if len(detail) > 0 {
		det = detail[0]
	}
	listH := body
	if det != nil {
		listH = min(len(m.rows), max(3, body/3))
	}
	m.listHeight = listH
	m.listCompact = false
	m.listScroll = clampListScroll(m.rows, m.cur, m.listScroll, listH)
	lines := listLinesAt(m.rows, m.cur, m.listScroll, m.marked, det, m.now(), w, body)
	for i := m.listScroll; i < len(m.rows) && i-m.listScroll < listH; i++ {
		if m.rows[i].header == "" {
			m.hits.recordRow(rowOffset+(i-m.listScroll), i)
		}
	}
	return lines
}

// listLines is the list, scrolled to keep the selection in view, and below it
// the detail pane when one is open: the list then gets a third of the body.
func listLines(rows []boardRow, cur int, marked map[string]bool, detail []styledLine, now time.Time, w, body int) []string {
	listH := body
	if detail != nil {
		listH = min(len(rows), max(3, body/3))
	}
	start := clampListScroll(rows, cur, 0, listH)
	return listLinesAt(rows, cur, start, marked, detail, now, w, body)
}

func listLinesAt(rows []boardRow, cur, start int, marked map[string]bool, detail []styledLine, now time.Time, w, body int) []string {
	var out []string
	if len(rows) == 0 {
		return []string{ansiDim + fit("  nothing open", w) + ansiReset}
	}
	listH := body
	if detail != nil {
		listH = min(len(rows), max(3, body/3))
	}
	start = clampListScroll(rows, cur, start, listH)
	// Enough of the id to tell rows apart. The column used to truncate the
	// whole thing, which spent eighteen columns on a prefix nobody could
	// paste anywhere; the detail pane and the copy key carry it whole.
	idW := 6
	for _, r := range rows {
		idW = max(idW, len([]rune(shortTaskID(r.task.ID))))
	}
	idW = min(idW, 12)
	// marker, id, priority, agent, age: "  backend-ab12 P1 ● 12m "
	fixed := 2 + idW + 1 + 2 + 1 + 1 + 1 + 3 + 1
	stateW := min(40, max(14, (w-fixed)/2))
	titleW := w - fixed - stateW - 1
	if titleW < 10 {
		stateW, titleW = max(0, w-fixed), 0
	}
	for i := start; i < len(rows) && i-start < listH; i++ {
		r := rows[i]
		if r.header != "" {
			out = append(out, ansiBold+groupColor(r.group)+fit(fmt.Sprintf("%s (%d)", r.header, r.count), w)+ansiReset)
			continue
		}
		glyph, gColor := agentGlyph(r.agent)
		if r.native != nil {
			if r.pending == nil {
				brief := rpcViewOneLine(rpcBoardBrief(*r.native, now))
				switch {
				case r.visPrefix != "" && brief != "":
					r.line = r.visPrefix + " · " + brief
				case r.visPrefix != "":
					r.line = r.visPrefix
				default:
					r.line = brief
				}
			}
			r.task.Title = rpcViewOneLine(r.task.Title)
			if r.linear != "" && !strings.Contains(r.task.Title, r.linear) {
				r.task.Title = r.linear + " " + r.task.Title
			}
			glyph, gColor = "○", ansiDim
			if r.native.State == "running" {
				glyph, gColor = "●", ansiGreen
			}
			if r.native.State == "waiting on approval" {
				glyph, gColor = "!", ansiRed
			}
		}
		when := fmt.Sprintf("%3s", age(r.task.UpdatedAt, now))
		title := ""
		if titleW > 0 {
			title = " " + rpcViewFit(r.task.Title, titleW)
		}
		head := fit(shortTaskID(r.task.ID), idW) + " " + fmt.Sprintf("P%d", r.task.Priority) + " "
		isMarked := marked[r.task.ID]
		if i == cur {
			prefix := "▌ "
			if isMarked {
				prefix = "▌*"
			}
			out = append(out, ansiInvert+rpcViewFit(prefix+head+glyph+" "+when+" "+rpcViewFit(r.line, stateW)+title, w)+ansiReset)
			continue
		}
		prefix := "  "
		if isMarked {
			prefix = ansiYellow + ansiBold + "* " + ansiReset
		}
		out = append(out, prefix+head+gColor+glyph+ansiReset+" "+ansiDim+when+ansiReset+" "+r.color+rpcViewFit(r.line, stateW)+ansiReset+title)
	}
	if detail != nil {
		out = append(out, ansiDim+strings.Repeat("─", w)+ansiReset)
		room := body - len(out)
		if len(detail) > room && room > 0 {
			detail = append(detail[:room-1:room-1], styledLine{"… more below (J scrolls, b shows the task in full)", ansiDim})
		}
		for i, l := range detail {
			if i >= room {
				break
			}
			out = append(out, l.style+rpcViewFit(l.text, w)+ansiReset)
		}
	}
	return out
}

// gcLines is the tidy view: each item's line, then its evidence, so nothing
// is acted on without its reasons in sight.
func (m *board) gcLines(w, body, rowOffset int) []string {
	switch {
	case m.gcErr != "":
		return []string{ansiRed + fit("  "+m.gcErr, w) + ansiReset}
	case !m.gcLoaded:
		return []string{ansiDim + fit("  reading closed tasks, worktrees and the inbox…", w) + ansiReset}
	case len(m.gc) == 0:
		return []string{ansiDim + fit("  nothing to tidy: no stale claims, flagged tasks or leftovers", w) + ansiReset}
	}
	type block struct{ lines []string }
	var blocks []block
	for i, it := range m.gc {
		mark := "[ ]"
		if m.gcMarked[it.task.ID] {
			mark = "[x]"
		}
		var acts []string
		for _, a := range []struct {
			ok   bool
			name string
		}{{it.canClose, "C close"}, {it.canRelease, "u release"}, {it.canResolve, "d resolve"}, {it.canDismiss, "i dismiss"}, {it.agent != "", "↵ focus"}} {
			if a.ok {
				acts = append(acts, a.name)
			}
		}
		head := fmt.Sprintf("%s %s %s · %s", mark, it.task.ID, strings.Join(it.kinds, ", "), it.task.Title)
		var b block
		if i == m.gcCur {
			b.lines = append(b.lines, ansiInvert+fit(head, w)+ansiReset)
		} else {
			b.lines = append(b.lines, ansiBold+fit(head, w)+ansiReset)
		}
		for _, ev := range it.evidence {
			for j, l := range wrap(ev, w-6) {
				if j >= 2 {
					break
				}
				b.lines = append(b.lines, ansiDim+fit("    "+l, w)+ansiReset)
			}
		}
		if len(acts) > 0 {
			b.lines = append(b.lines, ansiCyan+fit("    "+strings.Join(acts, " · "), w)+ansiReset)
		}
		blocks = append(blocks, b)
	}
	// Scroll by whole items so the selected one is shown entire.
	first := 0
	for {
		n := 0
		for i := first; i <= m.gcCur && i < len(blocks); i++ {
			n += len(blocks[i].lines)
		}
		if n <= body || first >= m.gcCur {
			break
		}
		first++
	}
	var out []string
	for idx, b := range blocks[first:] {
		itemIdx := first + idx
		for _, l := range b.lines {
			if len(out) < body {
				m.hits.recordRow(rowOffset+len(out), itemIdx)
				out = append(out, l)
			}
		}
	}
	return out
}

func helpLines(gc bool) []string {
	if gc {
		return helpLinesFor(viewGC)
	}
	return helpLinesFor(viewList)
}

func helpLinesFor(v boardView) []string {
	switch v {
	case viewGC:
		return []string{
			"Tidy: what looks finished, with the evidence for each.",
			"",
			"  j/k ↑/↓      move                 space   mark or unmark",
			"  *            mark all / none      r       look again",
			"  C            close with a reason (asks, then confirms)",
			"  u            release a stale claim: a note, then status open",
			"  d            quartermaster resolve: remove the worktree, never --force",
			"  i            mark the item's inbox entry handled",
			"  ↵            focus a leftover agent",
			"  esc, T       back to the board",
			"",
			"Actions apply to the marked items, or the selected one when none are.",
		}
	case viewEvents:
		return []string{
			"Events: what needs you, and what ran without you.",
			"",
			"  j/k ↑/↓      move                 ^d/^u   page        g/G  top/bottom",
			"  ↵            jump to the event's task on the main board",
			"  i            acknowledge the selected unread inbox file",
			"  r            refresh inbox and recent events now",
			"  esc, q, E    back to the board",
		}
	case viewQueue:
		return []string{
			"Needs You Decision Queue: every item waiting on your input, prioritized.",
			"Launch directly with `quartermaster board --queue` (ideal for mobile/Moshi).",
			"",
			"  j/k ↑/↓      move                 J/K   scroll right preview (wide desktop)",
			"  1-9          pick an option directly (or tap an option in the right preview)",
			"  f            follow the worker's ★ recommendation (y/↵ send, e +note)",
			"  t            enter a custom free-text answer directly",
			"  ↵, A, space  open full prompt / question / RUN card (auto-advances after answer)",
			"  z            snooze (2h, 4h, 1d, 3d, 1w, custom, or clear)",
			"  H            show/hide snoozed items in queue",
			"  /            filter by task id or title (every word); while typing, every",
			"               key edits the query: ↵ keeps it, esc clears it",
			"  c / p / y    copy RUN command / task id (OSC 52 works over SSH)",
			"  o / l        open PR / Linear (or copy URL over SSH via OSC 52)",
			"  L            cycle layout: auto, compact (<80), standard, wide (>=130 split)",
			"  Q, esc       return to full board (esc first clears a kept filter)",
		}
	case viewAnswer:
		return []string{
			"Answer view: full approval prompt, structured needs_me question, or RUN command.",
			"",
			"  f, ↵         follow the stated ★ recommendation (needs_me with recommendation)",
			"  1-9          pick a numbered option (y/↵ confirm, e +note, 1-9 switch)",
			"               approval prompts verify --expect <hash> and refuse on mismatch;",
			"               needs_me records NEEDS_ME ANSWERED, sets in_progress, prompts worker",
			"  t            enter a custom free-text answer (needs_me questions only)",
			"  c / d        on RUN cards: copy command (OSC 52) / record RAN: & resume worker",
			"  z            snooze this task       ]/[   next/prev item in Decision Queue",
			"  j/k, J/K     scroll                 r     reload live prompt / question",
			"  esc, q       back",
		}
	}
	return []string{
		"Every open task, by what it needs. Agents refresh every 2s, tasks every 30s",
		"and after each action; the first paint is the last board's tasks.",
		"",
		"  Q         Needs You Decision Queue (or launch `quartermaster board --queue`)",
		"  j/k ↑/↓   move           ^d/^u  page       g/G   top/bottom",
		"  ]/[ tab   next/prev section                 :     go to a task id",
		"  /         filter (every word, any field)    s     sort: priority, recent, oldest",
		"  space v   detail pane    J/K  scroll it     b     task in a pager",
		"  L         cycle layout (auto / compact 2-line / standard / wide split pane)",
		"  ; M       mark/unmark row                   *     toggle/clear section marks",
		"  esc q     close pane, clear filter/marks, or quit",
		"  r         refresh now    T    tidy view     E     live events / inbox view",
		"  H         health: Layer 2 state, model and last error, stalled delegations,",
		"            router quota and paused circuit breakers (R restart, n re-nudge stalled)",
		"",
		"  ↵         view native RPC history; otherwise focus/start (confirms; r picks role)",
		"  V         read-only native history (including parked/stopped workers)",
		"  c x m i t start claude, codex, muse, pi or agy (confirms; r picks role; bulk)",
		"  D         start with a [roles.<name>] role picker (defaults to role: label)",
		"  R         resume exited agent(s) (confirms; a or c/x/m/i/t overrides agent)",
		"  a         add a note                        A   answer prompt / needs_me / RUN",
		"  f         follow ★ recommendation           z   snooze task (2h/4h/1d/3d/1w)",
		"  n         toggle next (single or marked)    S   set status         P  priority",
		"  N         create top-level task (repo/role) +   create child task  @  ask coord",
		"  1-9       answer the question shown on the selected task",
		"  C         close --by human (single/marked)  d   resolve worktree (never --force)",
		"  o l       open PR / Linear (OSC 52 over SSH) y p copy id / RUN command (OSC 52)",
		"",
		"Mouse/touch (SGR 1006): tap/click rows or answer options, wheel to scroll.",
		"Approval prompts verify --expect <hash> --by <operator>; native RPC viewing is read-only.",
	}
}

// filterLine is the header shown while a filter is being typed or kept.
func filterLine(f boardFilter) string {
	switch {
	case f.typing:
		return "/" + f.query + "▏"
	case f.query != "":
		return "/" + f.query + "  (esc clears)"
	}
	return ""
}
