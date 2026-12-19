package main

import (
	"fmt"
	"strconv"
	"strings"
)

type answerKind int

const (
	answerKindPrompt answerKind = iota
	answerKindNeedsMe
	answerKindRun
	answerKindDirect
)

type pendingAnswerPhase int

const (
	pendingAnswerSending pendingAnswerPhase = iota
	pendingAnswerSent
)

// pendingAnswer tracks an optimistic in-flight or just-recorded answer so the
// board row, detail pane, and answer view immediately confirm registration and
// prevent accidental duplicate submissions until the reload catches up.
type pendingAnswer struct {
	taskID        string
	kind          answerKind
	option        int // 1-9 for numbered choices; 0 for free text / RUN / direct reply
	label         string
	phase         pendingAnswerPhase
	clearAfterSeq int
}

func (p pendingAnswer) rowLine() string {
	if p.phase == pendingAnswerSent {
		return "✓ answered: " + p.label
	}
	return "✓ sending: " + p.label
}

func (p pendingAnswer) rowColor() string {
	return ansiGreen + ansiBold
}

func (p pendingAnswer) compactBadge() string {
	if p.phase == pendingAnswerSent {
		return " [✓ SENT]"
	}
	return " [SENDING]"
}

func (p pendingAnswer) queueBadge() string {
	if p.phase == pendingAnswerSent {
		return "SENT"
	}
	return "SENDING"
}

func (p pendingAnswer) bannerLine() string {
	if p.phase == pendingAnswerSent {
		return "✓ Answered: " + p.label + " (updating board…)"
	}
	return "✓ Submitting: " + p.label + " (saving…)"
}

func (p pendingAnswer) optionTag() string {
	if p.phase == pendingAnswerSent {
		return "answered"
	}
	return "sending…"
}

func (p pendingAnswer) inFlightStatus(id string) string {
	if p.phase == pendingAnswerSent {
		return fmt.Sprintf("%s: already answered (%s); refreshing…", id, p.label)
	}
	return fmt.Sprintf("%s: answer already in flight (%s)", id, p.label)
}

func (m *board) pendingAnswerFor(id string) *pendingAnswer {
	if id == "" || m.pendingAnswers == nil {
		return nil
	}
	return m.pendingAnswers[id]
}

func (m *board) guardAnswerInFlight(id string) bool {
	if pa := m.pendingAnswerFor(id); pa != nil {
		m.status = pa.inFlightStatus(id)
		return true
	}
	return false
}

func (m *board) startPendingAnswer(id string, pa pendingAnswer) {
	if id == "" {
		return
	}
	if m.pendingAnswers == nil {
		m.pendingAnswers = map[string]*pendingAnswer{}
	}
	pa.taskID = id
	pa.phase = pendingAnswerSending
	cp := pa
	m.pendingAnswers[id] = &cp
	m.rebuild()
}

// answerState holds the live approval prompt, structured needs_me question, or
// pending RUN: command shown in viewAnswer so the user can inspect the full
// text, hash, and options before confirming an answer.
type answerState struct {
	taskID     string
	taskTitle  string
	kind       answerKind
	back       boardView
	fromQueue  bool
	queueIdx   int
	queueTotal int
	loading    bool
	loadErr    string
	prompt     *ApprovalPrompt
	question   *NeedsMeQuestion
	run        boardRun
	scroll     int
}

type answerLoadMsg struct {
	form     *answerState // ignore late reloads for a closed/reopened form
	id       string
	kind     answerKind
	prompt   *ApprovalPrompt
	question *NeedsMeQuestion
	err      error
}

// openAnswer handles pressing A on row r:
//   - A worker blocked at an approval prompt (!) loads the live prompt and
//     opens viewAnswer with its command, hash, and numbered options.
//   - A needs_me task with a structured QUESTION:/OPTIONS: block (or a free-text
//     needs_me question with no running worker) opens viewAnswer and routes
//     confirmed answers through the NEEDS_ME ANSWERED --by <operator> via board path.
//   - Any other idle worker keeps the direct free-text reply prompt.
func (m *board) openAnswer(r boardRow) []cmd {
	return m.openAnswerFrom(r, false, 0, 0)
}

func (m *board) openAnswerFrom(r boardRow, fromQueue bool, qIdx, qTotal int) []cmd {
	id := r.task.ID
	backView := m.view
	if fromQueue {
		backView = viewQueue
	}
	if r.agent != nil && r.agent.Status == "blocked" {
		if m.env.readPrompt == nil {
			m.status = id + ": " + unanswerable(r.agent)
			return nil
		}
		m.ans = &answerState{
			taskID:     id,
			taskTitle:  r.task.Title,
			kind:       answerKindPrompt,
			back:       backView,
			fromQueue:  fromQueue,
			queueIdx:   qIdx,
			queueTotal: qTotal,
			loading:    true,
		}
		m.view = viewAnswer
		return []cmd{m.loadPromptCmd(id)}
	}

	notes := r.task.Notes
	if r.task.Status == StatusNeedsMe && (r.agent == nil || r.agent.Status != "working") {
		if run := pendingBoardRun(notes); run.pending() {
			if run.problem != "" {
				m.ans = nil
				m.view = backView
				m.status = run.problem
				return nil
			}
			m.ans = &answerState{
				taskID:     id,
				taskTitle:  r.task.Title,
				kind:       answerKindRun,
				back:       backView,
				fromQueue:  fromQueue,
				queueIdx:   qIdx,
				queueTotal: qTotal,
				run:        run,
			}
			m.view = viewAnswer
			return m.refreshBoardWait()
		}
		notes = boardQuestionNotes(notes)
		if q, ok := parseNeedsMeQuestion(notes); ok {
			qCopy := q
			m.ans = &answerState{
				taskID:     id,
				taskTitle:  r.task.Title,
				kind:       answerKindNeedsMe,
				back:       backView,
				fromQueue:  fromQueue,
				queueIdx:   qIdx,
				queueTotal: qTotal,
				question:   &qCopy,
			}
			m.view = viewAnswer
			return m.refreshBoardWait()
		}
		// The ordinary idle-worker shortcut is a direct reply. A retained
		// question must instead use the same hash-checked form as the queue.
		if r.agent == nil || fromQueue || notes != r.task.Notes {
			if q, ok := parseFreeTextNeedsMeQuestion(notes); ok {
				qCopy := q
				m.ans = &answerState{
					taskID:     id,
					taskTitle:  r.task.Title,
					kind:       answerKindNeedsMe,
					back:       backView,
					fromQueue:  fromQueue,
					queueIdx:   qIdx,
					queueTotal: qTotal,
					question:   &qCopy,
				}
				m.view = viewAnswer
				return m.refreshBoardWait()
			}
		}
	}

	m.answer(r)
	return nil
}

func (m *board) loadPromptCmd(id string) cmd {
	return func() msg {
		p, err := m.env.readPrompt(id)
		if err != nil {
			return answerLoadMsg{id: id, kind: answerKindPrompt, err: err}
		}
		pCopy := p
		return answerLoadMsg{id: id, kind: answerKindPrompt, prompt: &pCopy}
	}
}

func (m *board) refreshBoardWait() []cmd {
	a := m.ans
	if m.env.show == nil {
		return nil
	}
	a.loading = true
	id, kind, selected := a.taskID, a.kind, a.run.boardRunSelection
	return []cmd{func() msg {
		x := answerLoadMsg{id: id, kind: kind, form: a}
		b, err := m.env.show(id)
		switch {
		case err != nil:
			x.err = err
		case b.ID != id || b.Status != StatusNeedsMe:
			x.err = fmt.Errorf("no longer waiting; reopen the row")
		case kind == answerKindRun:
			if current := pendingBoardRun(b.Notes); current.boardRunSelection != selected {
				x.err = fmt.Errorf("RUN changed; reopen the row")
			}
		case hasPendingRun(b.Notes):
			x.err = fmt.Errorf("question held by a RUN; reopen the row")
		default:
			q, ok := parseTappableNeedsMeQuestion(boardQuestionNotes(b.Notes))
			if !ok {
				x.err = fmt.Errorf("no longer has a live question; reopen the row")
			} else {
				x.question = &q
			}
		}
		return x
	}}
}

func (m *board) applyAnswerLoad(x answerLoadMsg) {
	if m.ans == nil || m.ans.taskID != x.id || m.ans.kind != x.kind || (x.form != nil && m.ans != x.form) {
		return
	}
	m.ans.loading = false
	if x.err != nil {
		m.view = m.ans.back
		m.ans = nil
		if x.kind == answerKindPrompt {
			m.status = fmt.Sprintf("%s: approval prompt not readable (%v); answer it in its pane (enter focuses)", x.id, x.err)
		} else {
			m.status = x.id + ": " + x.err.Error()
		}
		return
	}
	m.ans.loadErr = ""
	if x.prompt != nil {
		m.ans.prompt = x.prompt
	}
	if x.question != nil {
		m.ans.question = x.question
	}
}

func (m *board) answerKey(k string) []cmd {
	a := m.ans
	if a == nil {
		m.view = viewList
		return nil
	}
	switch k {
	case "q", "\x1b":
		m.view = a.back
		m.ans = nil
		return nil
	case "?":
		m.back, m.view = viewAnswer, viewHelp
		return nil
	case "j", "\x1b[B":
		a.scroll++
		return nil
	case "k", "\x1b[A":
		a.scroll = max(0, a.scroll-1)
		return nil
	case "J", "\x04", "\x1b[6~":
		a.scroll += 5
		return nil
	case "K", "\x15", "\x1b[5~":
		a.scroll = max(0, a.scroll-5)
		return nil
	case "r":
		a.loading = true
		m.status = "reloading…"
		if a.kind == answerKindPrompt {
			return []cmd{m.loadPromptCmd(a.taskID)}
		}
		return m.refreshBoardWait()
	case "]":
		if len(m.queue) > 0 {
			next := (m.queueCur + 1) % len(m.queue)
			return m.openQueueStep(next)
		}
		return nil
	case "[":
		if len(m.queue) > 0 {
			prev := (m.queueCur - 1 + len(m.queue)) % len(m.queue)
			return m.openQueueStep(prev)
		}
		return nil
	case "z":
		if a.kind == answerKindNeedsMe || a.kind == answerKindRun {
			m.snoozeAsk(a.taskID, a.fromQueue)
			return nil
		}
	}

	if a.loading {
		if (len(k) == 1 && k[0] >= '1' && k[0] <= '9') || k == "f" || k == "t" || k == "\r" {
			m.status = "still loading live prompt…"
		}
		return nil
	}

	// A result is not a question choice, even when the two share a row.
	if a.kind == answerKindRun {
		switch k {
		case "c", "p":
			m.status = m.copied(a.run.command, "copied RUN command")
			return nil
		case "d", "\r":
			if m.guardAnswerInFlight(a.taskID) {
				return nil
			}
			id, run, fromQueue := a.taskID, a.run, a.fromQueue
			m.ask = &ask{prompt: "RAN result for " + id + ": ", text: true, then: func(res string) []cmd {
				res = strings.TrimSpace(res)
				if res == "" {
					m.status = "RAN result is required (blank does not default to ok)"
					return nil
				}
				m.ask = confirm(fmt.Sprintf("record outcome for %s (%s): %q?", id, shortTitle(run.command, 30), shortTitle(res, 36)), func() []cmd {
					if m.guardAnswerInFlight(id) {
						return nil
					}
					m.startPendingAnswer(id, pendingAnswer{
						kind:  answerKindRun,
						label: "RAN: " + shortTitle(res, 34),
					})
					m.status = "recording RAN on " + id + "…"
					return []cmd{func() msg {
						if m.env.completeRun == nil {
							return doneMsg{err: fmt.Errorf("RUN completion is unavailable"), answeredID: id}
						}
						text, err := m.env.completeRun(id, run.target(id), res)
						return doneMsg{
							text:         text,
							err:          err,
							reload:       true,
							reloadAgents: true,
							closeAnswer:  err == nil && (!fromQueue || run.question != nil),
							advanceQueue: err == nil && fromQueue && run.question == nil,
							answeredID:   id,
						}
					}}
				})
				return nil
			}}
			return nil
		}
		return nil
	}

	// One-key accept stated recommendation: f or Enter inside viewAnswer.
	if (k == "f" || k == "\r") && a.kind == answerKindNeedsMe && a.question != nil {
		if m.guardAnswerInFlight(a.taskID) {
			return nil
		}
		rec := a.question.recommendation()
		if rec == nil || *rec < 1 || *rec > len(a.question.Options) {
			m.status = "no stated recommendation; pick 1-" + strconv.Itoa(len(a.question.Options)) + " or t"
			return nil
		}
		m.confirmNeedsMeOption(a.taskID, *a.question, a.question.Options[*rec-1], true, a.fromQueue)
		return nil
	}

	// Numbered option pick: 1-9.
	if len(k) == 1 && k[0] >= '1' && k[0] <= '9' {
		if m.guardAnswerInFlight(a.taskID) {
			return nil
		}
		n := int(k[0] - '0')
		switch a.kind {
		case answerKindPrompt:
			if a.prompt == nil || n > len(a.prompt.Options) {
				m.status = fmt.Sprintf("no option %d", n)
				return nil
			}
			m.confirmPromptOption(a.taskID, *a.prompt, a.prompt.Options[n-1], a.fromQueue)
			return nil
		case answerKindNeedsMe:
			if a.question == nil || n > len(a.question.Options) {
				m.status = fmt.Sprintf("no option %d", n)
				return nil
			}
			return m.pickNeedsMeOption(a.taskID, *a.question, n, a.fromQueue)
		}
	}

	// Custom free-text answer (needs_me questions only; never approval prompts).
	if k == "t" && a.kind == answerKindNeedsMe && a.question != nil {
		if m.guardAnswerInFlight(a.taskID) {
			return nil
		}
		m.askCustomNeedsMe(a.taskID, *a.question, a.fromQueue)
		return nil
	}

	return nil
}

// activeStructuredQuestion returns r's live structured QUESTION/OPTIONS block
// when r is a needs_me task (not RUN: and not currently working) so 1-9 can
// answer it directly from the board or queue without an extra view switch.
func (m *board) activeStructuredQuestion(r boardRow) (NeedsMeQuestion, bool) {
	if r.task.Status != StatusNeedsMe || (r.agent != nil && r.agent.Status == "working") {
		return NeedsMeQuestion{}, false
	}
	notes := r.task.Notes
	if hasPendingRun(notes) {
		return NeedsMeQuestion{}, false
	}
	return parseNeedsMeQuestion(boardQuestionNotes(notes))
}

func (m *board) pickNeedsMeOption(id string, q NeedsMeQuestion, n int, fromQueue bool) []cmd {
	if m.guardAnswerInFlight(id) {
		return nil
	}
	if n < 1 || n > len(q.Options) {
		m.status = fmt.Sprintf("no option %d (1-%d)", n, len(q.Options))
		return nil
	}
	o := q.Options[n-1]
	rec := q.recommendation()
	isRec := rec != nil && *rec == o.Number
	m.confirmNeedsMeOption(id, q, o, isRec, fromQueue)
	return nil
}

func (m *board) askFreeTextNeedsMe(r boardRow, fromQueue bool) {
	if m.guardAnswerInFlight(r.task.ID) {
		return
	}
	notes := r.task.Notes
	q, ok := parseTappableNeedsMeQuestion(boardQuestionNotes(notes))
	if !ok || hasPendingRun(notes) {
		m.status = r.task.ID + ": no live needs_me question to answer"
		return
	}
	m.askCustomNeedsMe(r.task.ID, q, fromQueue)
}

func (m *board) askCustomNeedsMe(id string, q NeedsMeQuestion, fromQueue bool) {
	if m.guardAnswerInFlight(id) {
		return
	}
	m.ask = &ask{prompt: "custom answer for " + id + ": ", text: true, then: func(text string) []cmd {
		m.ask = confirm(fmt.Sprintf("answer %s with custom text: %q?", id, shortTitle(text, 45)), func() []cmd {
			if m.guardAnswerInFlight(id) {
				return nil
			}
			m.startPendingAnswer(id, pendingAnswer{
				kind:  answerKindNeedsMe,
				label: "custom: " + shortTitle(text, 34),
			})
			m.status = fmt.Sprintf("recording custom answer on %s…", id)
			return []cmd{func() msg {
				if m.env.answerNeedsMe == nil {
					return doneMsg{err: fmt.Errorf("needs_me answering is unavailable"), answeredID: id}
				}
				res, err := m.env.answerNeedsMe(id, tapChoiceFreeText, text, q.Hash)
				return doneMsg{
					text:         res,
					err:          err,
					reload:       true,
					reloadAgents: true,
					closeAnswer:  err == nil && !fromQueue,
					advanceQueue: err == nil && fromQueue,
					answeredID:   id,
				}
			}}
		})
		return nil
	}}
}

func (m *board) confirmPromptOption(id string, p ApprovalPrompt, o PromptOption, fromQueue bool) {
	if m.guardAnswerInFlight(id) {
		return
	}
	m.pendingOpt = o.Number
	m.pendingOptTask = id
	warn := ""
	if why := promptStopReason(p, o); why != "" {
		warn = " [" + why + "]"
	}
	var keys strings.Builder
	keys.WriteString("y\r")
	for _, opt := range p.Options {
		if opt.Number >= 1 && opt.Number <= 9 {
			keys.WriteByte(byte('0' + opt.Number))
		}
	}
	prompt := fmt.Sprintf("answer %s prompt [%s]: %d. %s%s?  y/n · ↵ send", id, p.Hash, o.Number, shortTitle(o.Label, 42), warn)
	m.ask = &ask{prompt: prompt, keys: keys.String(), then: func(k string) []cmd {
		if len(k) == 1 && k[0] >= '1' && k[0] <= '9' {
			n := int(k[0] - '0')
			if n >= 1 && n <= len(p.Options) {
				m.confirmPromptOption(id, p, p.Options[n-1], fromQueue)
				if n == o.Number {
					m.status = fmt.Sprintf("option %d selected — press y or ↵ to send (esc cancels)", n)
				}
			}
			return nil
		}
		if m.guardAnswerInFlight(id) {
			return nil
		}
		m.startPendingAnswer(id, pendingAnswer{
			kind:   answerKindPrompt,
			option: o.Number,
			label:  fmt.Sprintf("%d. %s", o.Number, shortTitle(o.Label, 34)),
		})
		m.status = fmt.Sprintf("answering %s [%s]…", id, p.Hash)
		return []cmd{func() msg {
			if m.env.answerPrompt == nil {
				return doneMsg{err: fmt.Errorf("prompt answering is unavailable"), answeredID: id}
			}
			text, err := m.env.answerPrompt(id, strconv.Itoa(o.Number), p.Hash)
			return doneMsg{
				text:         text,
				err:          err,
				reload:       true,
				reloadAgents: true,
				closeAnswer:  err == nil && !fromQueue,
				advanceQueue: err == nil && fromQueue,
				answeredID:   id,
			}
		}}
	}}
}

// confirmNeedsMeOption confirms a numbered needs_me choice with y/↵, an
// optional e (+note) shortcut, and 1-9 option switching so extra context can
// ride along and pressing another digit updates the choice instead of cancelling.
func (m *board) confirmNeedsMeOption(id string, q NeedsMeQuestion, o PromptOption, isRec, fromQueue bool) {
	if m.guardAnswerInFlight(id) {
		return
	}
	m.pendingOpt = o.Number
	m.pendingOptTask = id
	tag := ""
	if isRec {
		tag = "★ "
	}
	send := func(extra string) []cmd {
		if m.guardAnswerInFlight(id) {
			return nil
		}
		lbl := fmt.Sprintf("%d. %s", o.Number, shortTitle(o.Label, 34))
		if extra != "" {
			lbl = fmt.Sprintf("%d. %s (+note)", o.Number, shortTitle(o.Label, 26))
		}
		m.startPendingAnswer(id, pendingAnswer{
			kind:   answerKindNeedsMe,
			option: o.Number,
			label:  lbl,
		})
		m.status = fmt.Sprintf("recording answer on %s…", id)
		return []cmd{func() msg {
			if m.env.answerNeedsMe == nil {
				return doneMsg{err: fmt.Errorf("needs_me answering is unavailable"), answeredID: id}
			}
			text, err := m.env.answerNeedsMe(id, strconv.Itoa(o.Number), extra, q.Hash)
			return doneMsg{
				text:         text,
				err:          err,
				reload:       true,
				reloadAgents: true,
				closeAnswer:  err == nil && !fromQueue,
				advanceQueue: err == nil && fromQueue,
				answeredID:   id,
			}
		}}
	}
	var keys strings.Builder
	keys.WriteString("y\re")
	for _, opt := range q.Options {
		if opt.Number >= 1 && opt.Number <= 9 {
			keys.WriteByte(byte('0' + opt.Number))
		}
	}
	prompt := fmt.Sprintf("answer %s: %s%d. %s?  y/n · ↵ send · e +note", id, tag, o.Number, shortTitle(o.Label, 40))
	m.ask = &ask{prompt: prompt, keys: keys.String(), then: func(k string) []cmd {
		if k == "e" {
			m.ask = &ask{prompt: fmt.Sprintf("note with option %d for %s: ", o.Number, id), text: true, then: func(extra string) []cmd {
				return send(extra)
			}}
			return nil
		}
		if len(k) == 1 && k[0] >= '1' && k[0] <= '9' {
			n := int(k[0] - '0')
			m.pickNeedsMeOption(id, q, n, fromQueue)
			if n == o.Number {
				m.status = fmt.Sprintf("option %d selected — press y or ↵ to send (e +note, esc cancels)", n)
			}
			return nil
		}
		return send("")
	}}
}

func (m *board) answerLines(w, body, rowOffset int) []string {
	a := m.ans
	if a == nil {
		return nil
	}
	if a.loading {
		return []string{ansiDim + fit("  reading live prompt…", w) + ansiReset}
	}

	type answerLine struct {
		report bool
		text   string
		style  string
		optNum int // 1-9 when tapping this line selects that option
	}
	var raw []answerLine
	add := func(style, text string) { raw = append(raw, answerLine{text: text, style: style}) }
	para := func(style, indent, text string) {
		for _, l := range wrap(text, max(1, w-len([]rune(indent)))) {
			add(style, indent+l)
		}
	}
	paraOpt := func(optNum int, style, indent, text string) {
		for _, l := range wrap(text, max(1, w-len([]rune(indent)))) {
			raw = append(raw, answerLine{text: indent + l, style: style, optNum: optNum})
		}
	}

	pa := m.pendingAnswerFor(a.taskID)

	switch a.kind {
	case answerKindRun:
		meta := fmt.Sprintf("%s · RUN command · manual step", a.taskID)
		para(ansiCyan+ansiBold, "", meta)
		if a.taskTitle != "" {
			para(ansiBold, "", a.taskTitle)
		}
		if pa != nil {
			add("", "")
			para(ansiGreen+ansiBold, "  ", pa.bannerLine())
		}
		add("", "")
		add(ansiBold, "Requested command (press c to copy via clipboard/OSC 52)")
		para(ansiYellow+ansiBold, "  $ ", a.run.command)
		if a.run.reason != "" {
			add("", "")
			add(ansiBold, "Why")
			para("", "  ", a.run.reason)
		}
		add("", "")
		add(ansiGreen+ansiBold, "Actions")
		para("", "  ", "c / p   copy command to clipboard (works over SSH via OSC 52)")
		action := len(raw)
		para(ansiBold, "  ", "d / ↵   Report outcome (tap)")
		raw[action].report = true
		if q := a.run.question; q != nil {
			para(ansiYellow, "  ", "Still pending: "+q.Summary()+" ["+q.Hash+"] — reporting does not answer this question or resume the worker.")
		}
		para("", "  ", "z       snooze this task for later")

	case answerKindPrompt:
		if a.prompt == nil {
			add(ansiDim, "  (no approval prompt loaded)")
			break
		}
		p := a.prompt
		meta := fmt.Sprintf("%s · approval prompt · hash %s · --by %s", a.taskID, p.Hash, m.cfg.operatorName())
		para(ansiCyan+ansiBold, "", meta)
		if a.taskTitle != "" {
			para(ansiBold, "", a.taskTitle)
		}
		if pa != nil {
			add("", "")
			para(ansiGreen+ansiBold, "  ", pa.bannerLine())
		}
		if p.Countdown != "" {
			para(ansiRed+ansiBold, "", "auto-deny in "+p.Countdown+" — a classifier denial, so only you answer it")
		}
		add("", "")
		add(ansiBold, "Prompt")
		if len(p.Lines) == 0 {
			add(ansiDim, "  (no prompt text)")
		}
		for _, l := range p.Lines {
			para("", "  ", l)
		}
		add("", "")
		add(ansiBold, "Options (press or tap 1-"+strconv.Itoa(len(p.Options))+")")
		pending := 0
		if pa == nil && m.pendingOptTask == a.taskID && m.pendingOpt > 0 {
			pending = m.pendingOpt
		}
		for _, o := range p.Options {
			cur := "  "
			style := ""
			if o.Selected {
				cur = "❯ "
				style = ansiBold
			}
			tag := ""
			if why := promptStopReason(*p, o); why != "" {
				tag = " [" + why + "]"
				style = ansiYellow + ansiBold
			}
			if pa != nil && pa.option == o.Number {
				cur = "✓ "
				style = ansiGreen + ansiBold
				tag += "  (" + pa.optionTag() + ")"
			} else if pending == o.Number {
				cur = "❯ "
				style = ansiInvert + ansiBold
			}
			optTarget := o.Number
			if pa != nil {
				optTarget = 0
			}
			paraOpt(optTarget, style, "  ", fmt.Sprintf("%s%d. %s%s", cur, o.Number, o.Label, tag))
		}
		if pending > 0 {
			add("", "")
			para(ansiYellow+ansiBold, "  ", fmt.Sprintf("▸ Option %d selected — y / ↵ confirm · 1-%d switch · esc cancel", pending, len(p.Options)))
		}

	case answerKindNeedsMe:
		if a.question == nil {
			add(ansiDim, "  (no question loaded)")
			break
		}
		q := a.question
		meta := []string{a.taskID, "needs_me", "hash " + q.Hash, "by " + m.cfg.operatorName() + " via board"}
		if why := q.stopReason(); why != "" {
			meta = append(meta, "stop line: "+why)
		}
		para(ansiCyan+ansiBold, "", strings.Join(meta, " · "))
		if a.taskTitle != "" {
			para(ansiBold, "", a.taskTitle)
		}
		if pa != nil {
			add("", "")
			para(ansiGreen+ansiBold, "  ", pa.bannerLine())
		}
		parts := splitQuestionParts(*q)
		add("", "")
		if parts.critical != "" {
			para(ansiRed+ansiBold, "  ", parts.critical)
		}
		add(ansiBold, "Question")
		if parts.question != "" {
			para(ansiBold, "  ", parts.question)
		} else {
			for _, l := range q.Lines {
				para("", "  ", l)
			}
		}
		if parts.recommendation != "" {
			para(ansiGreen+ansiBold, "  ", "★ Recommendation: "+parts.recommendation)
		}
		add("", "")
		rec := q.recommendation()
		pending := 0
		if pa == nil && m.pendingOptTask == a.taskID && m.pendingOpt > 0 {
			pending = m.pendingOpt
		}
		if len(q.Options) > 0 {
			hdr := "Options (press or tap 1-" + strconv.Itoa(len(q.Options)) + ", t custom"
			if rec != nil {
				hdr += ", f/↵ follow ★" + strconv.Itoa(*rec)
			}
			hdr += ")"
			add(ansiBold, hdr)
			for _, o := range q.Options {
				style := ""
				prefix := "  "
				suffix := ""
				if rec != nil && *rec == o.Number {
					style = ansiGreen + ansiBold
					suffix = "  ★ recommended"
				}
				if pa != nil && pa.option == o.Number {
					prefix = "✓ "
					style = ansiGreen + ansiBold
					suffix += "  (" + pa.optionTag() + ")"
				} else if pending == o.Number {
					prefix = "❯ "
					style = ansiInvert + ansiBold
				}
				optTarget := o.Number
				if pa != nil {
					optTarget = 0
				}
				paraOpt(optTarget, style, "  ", fmt.Sprintf("%s%d. %s%s", prefix, o.Number, o.Label, suffix))
			}
			if pending > 0 {
				add("", "")
				para(ansiYellow+ansiBold, "  ", fmt.Sprintf("▸ Option %d selected — y / ↵ confirm · e +note · 1-%d switch · esc cancel", pending, len(q.Options)))
			}
		} else {
			add(ansiBold, "Free-text question (press t to enter your answer)")
		}
		if len(parts.details) > 0 {
			add("", "")
			add(ansiBold, "Details")
			for _, det := range parts.details {
				para(ansiDim, "  ", det)
			}
		}
		if len(parts.evidence) > 0 {
			add("", "")
			add(ansiBold, "Evidence")
			for _, ev := range parts.evidence {
				para(ansiDim, "  ", ev)
			}
		}
	}

	if body <= 0 {
		return nil
	}
	a.scroll = min(a.scroll, max(0, len(raw)-1))
	visible := raw[a.scroll:]
	if len(visible) > body && body > 1 {
		visible = append(visible[:body-1:body-1], answerLine{text: "… more below (j/k or J/K scrolls)", style: ansiDim})
	}
	out := make([]string, 0, min(len(visible), body))
	for i := 0; i < len(visible) && i < body; i++ {
		if visible[i].report && pa == nil {
			m.hits.reportForm = a
			m.hits.reportRow = rowOffset + i
		}
		if visible[i].optNum > 0 {
			m.hits.recordOption(rowOffset+i, visible[i].optNum)
		}
		out = append(out, visible[i].style+rpcViewFit(visible[i].text, w)+ansiReset)
	}
	return out
}
