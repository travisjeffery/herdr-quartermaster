package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// taskDetail is what the board's detail pane shows beyond its row: the
// slower lookups, loaded once the pane opens on a task.
type taskDetail struct {
	// full is the task from Tasks.Show, which alone carries the description and
	// parent; nil until it loads.
	full    *Task
	fullErr string
	// tail is the end of the agent's screen; tailDone once the read returned.
	tail     []string
	tailErr  string
	tailDone bool
	inbox    []InboxItem
}

// detailResult is one lazy lookup finishing, applied to the task's detail.
type detailResult struct {
	id    string
	apply func(*taskDetail)
}

const (
	detailDescLines           = 10
	detailHistoryLines        = 12
	detailHistoryNoteMaxLines = 2
	detailDoneMax             = 5
	detailDoneNoteMaxLines    = 2
	detailTailLines           = 10
	detailTimeout             = 5 * time.Second
)

// linkedPRs is every PR the ticker's last pass knows a task by: the one it is
// delivered through, its merged ones, and those its notes link. A linked PR
// the ticker never looked up still comes back, by URL alone, so it can be
// opened. Nothing here asks GitHub.
func linkedPRs(st TickerState, b Task) []PR {
	var out []PR
	seen := map[string]bool{}
	add := func(pr PR) {
		if pr.URL == "" || !seen[pr.URL] {
			seen[pr.URL] = true
			out = append(out, pr)
		}
	}
	if pr, ok := st.PRs[b.ID]; ok {
		add(pr)
	}
	for _, pr := range st.MergedPRs[b.ID] {
		add(pr)
	}
	for _, u := range NotedPRs(b.Notes) {
		if pr, ok := st.Noted[u]; ok {
			add(pr)
		} else if !seen[u] {
			add(PR{URL: u, Number: prNumber(u)})
		}
	}
	return out
}

func prNumber(url string) int {
	var n int
	if m := prURL.FindStringSubmatch(url); m != nil {
		fmt.Sscan(m[2], &n)
	}
	return n
}

// prName is owner/repo#n, or the bare #n when the URL isn't a PR's.
func prName(pr PR) string {
	if m := prURL.FindStringSubmatch(pr.URL); m != nil {
		return m[1] + "#" + m[2]
	}
	return fmt.Sprintf("#%d", pr.Number)
}

// prSummary is one PR's state in a line: what the ticker last saw of it.
func prSummary(pr PR) string {
	return prSummaryWithChecks(pr, summarizeChecks(pr.Checks))
}

func prSummaryWithChecks(pr PR, checks Checks) string {
	parts := []string{prName(pr)}
	if pr.State == "" {
		return prName(pr) + " · not looked up yet"
	}
	parts = append(parts, strings.ToLower(pr.State))
	if pr.IsDraft {
		parts = append(parts, "draft")
	}
	if pr.State == "OPEN" {
		if pr.MergeState != "" {
			parts = append(parts, strings.ToLower(pr.MergeState))
		}
		if pr.ReviewDecision != "" {
			parts = append(parts, strings.ToLower(strings.ReplaceAll(pr.ReviewDecision, "_", " ")))
		}
		if c := checkSummary(checks); c != "" {
			parts = append(parts, c)
		}
	}
	return strings.Join(parts, " · ")
}

func checkSummary(c Checks) string {
	var s []string
	if n := len(c.Failing); n > 0 {
		s = append(s, fmt.Sprintf("%d failing (%s)", n, strings.Join(c.Failing, ", ")))
	}
	if c.Pending > 0 {
		s = append(s, fmt.Sprintf("%d running", c.Pending))
	}
	if c.Passing > 0 {
		s = append(s, fmt.Sprintf("%d passed", c.Passing))
	}
	if n := len(c.IgnoredFailing); n > 0 {
		s = append(s, fmt.Sprintf("%d advisory failing (%s)", n, strings.Join(c.IgnoredFailing, ", ")))
	}
	if c.IgnoredPending > 0 {
		s = append(s, fmt.Sprintf("%d advisory running", c.IgnoredPending))
	}
	if c.IgnoredPassing > 0 {
		s = append(s, fmt.Sprintf("%d advisory passed", c.IgnoredPassing))
	}
	if len(s) == 0 {
		return ""
	}
	return "checks " + strings.Join(s, ", ")
}

// noteLines is a task's notes, oldest first (one note per line).
func noteLines(notes string) []string {
	var lines []string
	for _, l := range strings.Split(notes, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// waitingNotes is how many of a needs_me task's last notes say what it
// waits on: a full structured QUESTION:/Details:/Evidence:/OPTIONS:/CLASS:
// block (never chopping it across Waiting and History), a RUN: and its why,
// or the last two notes reaching back up to four for the latest note that
// asks something.
func waitingNotes(notes []string) int {
	if len(notes) == 0 {
		return 0
	}
	// Skip trailing markers and non-answer housekeeping lines (e.g. AUTO
	// handoff notes) when checking for a live structured
	// QUESTION:/OPTIONS: block at the tail.
	end := len(notes) - 1
	for end >= 0 && (isMarkerLine(notes[end]) || isNonAnswerHousekeepingNote(notes[end])) {
		end--
	}
	if end >= 0 && questionOptionRe.MatchString(notes[end]) {
		optStart := end
		for optStart > 0 && questionOptionRe.MatchString(notes[optStart-1]) {
			optStart--
		}
		if optStart > 0 && notes[optStart-1] == "OPTIONS:" {
			for j := optStart - 2; j >= 0; j-- {
				if isAnswerBoundaryLine(notes[j]) {
					break
				}
				if strings.HasPrefix(notes[j], "QUESTION:") {
					start := j
					if start > 0 && strings.HasPrefix(notes[start-1], "CRITICAL:") {
						start--
					}
					return len(notes) - start
				}
			}
		}
	}
	// Structured free-text QUESTION: (with Details:/Evidence:/CLASS:) without
	// OPTIONS: also stays intact up to 10 lines back unless an answer intervened.
	for j := end; j >= 0 && j >= len(notes)-10; j-- {
		if isAnswerBoundaryLine(notes[j]) {
			break
		}
		if strings.HasPrefix(notes[j], "QUESTION:") {
			start := j
			if start > 0 && strings.HasPrefix(notes[start-1], "CRITICAL:") {
				start--
			}
			return len(notes) - start
		}
	}

	n := min(2, len(notes))
	for i := len(notes) - 1; i >= 0 && i >= len(notes)-4; i-- {
		if asks(notes[i]) {
			return max(n, len(notes)-i)
		}
	}
	return n
}

var questionRecSplitRe = regexp.MustCompile(`(?i)\bRecommendation:\s*`)

// questionParts separates a structured NeedsMeQuestion into scannable pieces so
// the board can show the crisp question, highlighted recommendation, and
// numbered options before longer Details/Evidence prose.
type questionParts struct {
	critical       string
	question       string
	recommendation string
	details        []string
	evidence       []string
}

func splitQuestionParts(q NeedsMeQuestion) questionParts {
	var p questionParts
	for _, raw := range q.Lines {
		l := strings.TrimSpace(raw)
		if l == "" {
			continue
		}
		switch {
		case strings.HasPrefix(l, "CRITICAL:"):
			if p.critical == "" {
				p.critical = l
			} else {
				p.details = append(p.details, l)
			}
		case len(l) >= len("Details:") && strings.EqualFold(l[:len("Details:")], "Details:"):
			if body := strings.TrimSpace(l[len("Details:"):]); body != "" {
				p.details = append(p.details, body)
			}
		case len(l) >= len("Evidence:") && strings.EqualFold(l[:len("Evidence:")], "Evidence:"):
			if body := strings.TrimSpace(l[len("Evidence:"):]); body != "" {
				p.evidence = append(p.evidence, body)
			}
		case p.question == "":
			if loc := questionRecSplitRe.FindStringIndex(l); loc != nil {
				qText := strings.TrimSpace(l[:loc[0]])
				recText := strings.TrimSpace(l[loc[1]:])
				if qText != "" {
					p.question = qText
				} else {
					p.question = l
				}
				if recText != "" {
					p.recommendation = recText
				}
			} else {
				p.question = l
			}
		default:
			if loc := questionRecSplitRe.FindStringIndex(l); loc != nil && p.recommendation == "" && loc[0] == 0 {
				p.recommendation = strings.TrimSpace(l[loc[1]:])
			} else {
				p.details = append(p.details, l)
			}
		}
	}
	return p
}

// extractDoneHighlights picks high-signal completed milestones from earlier
// task notes and merged PRs so you can scan what has already been accomplished
// without reading raw agent logs.
func extractDoneHighlights(r boardRow, entries []plainNote) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] || len(out) >= detailDoneMax {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for i := len(entries) - 1; i >= 0 && len(out) < detailDoneMax; i-- {
		e := entries[i]
		switch e.Kind {
		case "milestone", "done", "answered":
			add(e.Text)
		case "verify":
			if strings.HasPrefix(e.Text, "Verification passed") {
				add(e.Text)
			}
		case "review":
			if strings.Contains(e.Text, ": can merge") {
				add(e.Text)
			}
		}
	}
	for _, pr := range r.prs {
		if len(out) >= detailDoneMax {
			break
		}
		if pr.State != "MERGED" {
			continue
		}
		tag := fmt.Sprintf("#%d", pr.Number)
		covered := false
		for _, item := range out {
			if pr.Number > 0 && strings.Contains(item, tag) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		label := "Merged " + prName(pr)
		if pr.Title != "" {
			label += " — " + pr.Title
		}
		add(label)
	}
	return out
}

func plainNoteStyle(e plainNote) string {
	switch e.Kind {
	case "milestone", "done", "pr":
		return ansiGreen
	case "answered", "operator":
		return ansiYellow
	case "question", "command":
		return ansiCyan
	case "routine":
		return ansiDim
	case "verify":
		if strings.HasPrefix(e.Text, "Verification failed") {
			return ansiRed
		}
		return ansiGreen
	default:
		return ""
	}
}

func appendWrappedCapped(out *[]styledLine, firstStyle, contStyle, firstIndent, contIndent, text string, w, maxLines int) {
	firstW := max(1, w-utf8.RuneCountInString(firstIndent))
	lines := wrap(text, firstW)
	if len(lines) == 0 {
		return
	}
	limit := len(lines)
	truncated := false
	if maxLines > 0 && limit > maxLines {
		limit = maxLines
		truncated = true
	}
	for i := 0; i < limit; i++ {
		indent := firstIndent
		style := firstStyle
		if i > 0 {
			indent = contIndent
			style = contStyle
		}
		line := lines[i]
		avail := max(1, w-utf8.RuneCountInString(indent))
		if truncated && i == limit-1 {
			r := []rune(line)
			if len(r) >= avail {
				if avail > 1 {
					line = string(r[:avail-1]) + "…"
				} else {
					line = "…"
				}
			} else {
				line += "…"
			}
		} else if utf8.RuneCountInString(line) > avail {
			line = string([]rune(line)[:avail])
		}
		*out = append(*out, styledLine{text: indent + line, style: style})
	}
}

var asksRE = regexp.MustCompile(`\?|(?i)\bquestion\b|\boptions?\b|\(a\)|^RUN:`)

func asks(note string) bool { return asksRE.MatchString(note) }

// notesSplit is a task's latest note and how many came before it.
func notesSplit(notes string) (latest string, earlier int) {
	lines := noteLines(notes)
	if len(lines) == 0 {
		return "", 0
	}
	return lines[len(lines)-1], len(lines) - 1
}

// tailLines is the last n lines of an agent's screen worth reading: trailing
// blanks and the TUI's box-drawing rules dropped.
func tailLines(screen string, n int) []string {
	var out []string
	for _, l := range strings.Split(screen, "\n") {
		l = strings.TrimRight(l, " \t\r")
		if strings.TrimSpace(strings.Map(func(r rune) rune {
			if r >= 0x2500 && r <= 0x257f {
				return -1
			}
			return r
		}, l)) == "" {
			continue
		}
		out = append(out, l)
	}
	return out[max(0, len(out)-n):]
}

var linearURLs = regexp.MustCompile(`https://linear\.app/[\w-]+/issue/([A-Z][A-Z0-9]*-\d+)`)

// linearURL is where a task's Linear issue lives: a link its notes already
// carry, else one built from the configured workspace; "" when neither.
func linearURL(key, notes, workspace string) string {
	if key == "" {
		return ""
	}
	for _, m := range linearURLs.FindAllStringSubmatch(notes, -1) {
		if m[1] == key {
			return m[0]
		}
	}
	if workspace == "" {
		return ""
	}
	return "https://linear.app/" + workspace + "/issue/" + key
}

// styledLine is one line of the detail pane and the ANSI style it is drawn in.
type styledLine struct {
	text  string
	style string
}

type detailOpts struct {
	now           time.Time
	omitWaiting   bool
	decisionFirst bool
	compactDesc   int
}

func (o detailOpts) clock() time.Time {
	if o.now.IsZero() {
		return time.Now()
	}
	return o.now
}

// detailLines renders the pane for row r in width w. d holds whatever of the
// slow lookups has finished.
func detailLines(r boardRow, d *taskDetail, w int) []styledLine {
	return detailLinesWithOpts(r, d, w, detailOpts{})
}

func detailLinesWithOpts(r boardRow, d *taskDetail, w int, opts detailOpts) []styledLine {
	if d == nil {
		d = &taskDetail{}
	}
	b := r.task
	if d.full != nil {
		b = *d.full
	}
	var out []styledLine
	add := func(style, text string) { out = append(out, styledLine{text, style}) }
	para := func(style, indent, text string) {
		for _, l := range wrap(text, max(1, w-utf8.RuneCountInString(indent))) {
			add(style, indent+l)
		}
	}
	section := func(name string) {
		add("", "")
		para(ansiBold, "", name)
	}

	// The full id lives here, where there's room for it and a copy key
	// beside it. Rows only carry enough of it to tell them apart.
	head := []string{b.ID, statusWords(b.Status), fmt.Sprintf("P%d", b.Priority)}
	if b.Type != "" && b.Type != "task" {
		head = append(head, b.Type)
	}
	head = append(head, labelWords(b.Labels)...)
	if b.Parent != "" {
		head = append(head, "part of "+b.Parent)
	}
	para(ansiCyan, "", strings.Join(head, " · "))
	para(ansiBold, "", b.Title)
	if r.line != "" {
		para(r.color, "", r.line)
	}
	var when []string
	for _, t := range []struct {
		name string
		at   time.Time
	}{{"opened", b.CreatedAt}, {"updated", b.UpdatedAt}} {
		if !t.at.IsZero() {
			when = append(when, t.name+" "+humanTime(t.at, opts.clock()))
		}
	}
	if len(when) > 0 {
		para(ansiDim, "", strings.Join(when, " · "))
	}
	if r.aging != "" {
		para(ansiDim, "", r.aging)
	}

	notes := noteLines(b.Notes)
	shown := 1
	state := r.state
	if state == nil {
		derived := deriveThreadState(Thread{Task: r.task, Agent: r.agent})
		state = &derived
	}
	if state.Kind == ThreadWaiting {
		shown = waitingNotes(notes)
	}
	// Parse the whole history once and partition the entries. Re-parsing a
	// prefix loses the answer that settled a question, so the board would
	// show the answer under Latest and the same question still needing you.
	history := plainHistoryTextClosed(b.Notes, b.Status == StatusClosed)
	var earlierEntries []plainNote
	if state.Kind == ThreadWaiting {
		for _, e := range history {
			if !strings.HasPrefix(e.Text, "Needs you") {
				earlierEntries = append(earlierEntries, e)
			}
		}
	} else if len(history) > 0 {
		earlierEntries = history[:len(history)-1]
	}
	done := extractDoneHighlights(r, earlierEntries)

	descLimit := detailDescLines
	if opts.compactDesc > 0 {
		descLimit = opts.compactDesc
	}
	renderDesc := func() {
		section("Description")
		switch {
		case d.full != nil && strings.TrimSpace(b.Description) == "":
			add(ansiDim, "  (none)")
		case d.full != nil:
			lines := wrap(strings.TrimSpace(b.Description), max(1, w-2))
			for _, l := range lines[:min(len(lines), descLimit)] {
				add("", "  "+l)
			}
			if more := len(lines) - descLimit; more > 0 {
				para(ansiDim, "  ", fmt.Sprintf("… %d more lines (b shows all)", more))
			}
		case d.fullErr != "":
			para(ansiRed, "  ", d.fullErr)
		default:
			add(ansiDim, "  loading…")
		}
	}

	renderWaiting := func() {
		if opts.omitWaiting {
			return
		}
		if state.Kind == ThreadWaiting {
			section("Waiting on you")
			if r.pending != nil {
				para(ansiGreen+ansiBold, "  ", r.pending.bannerLine())
			}
			if run := pendingBoardRun(r.task.Notes); run.pending() && state.Waiting != WaitPrompt {
				if run.problem != "" {
					para(ansiYellow, "  ", run.problem)
					return
				}
				para(ansiBold, "  ", "Run: "+run.command+" (p copies · A reports outcome)")
				if q := run.question; q != nil {
					para(ansiYellow, "  ", "Still pending: "+q.Summary())
				}
				return
			}
			questionNotes := boardQuestionNotes(r.task.Notes)
			if q, ok := parseNeedsMeQuestion(questionNotes); ok && r.run == "" {
				parts := splitQuestionParts(q)
				if parts.critical != "" {
					para(ansiRed+ansiBold, "  ", parts.critical)
				}
				if parts.question != "" {
					para(ansiBold, "  ", parts.question)
				}
				if parts.recommendation != "" {
					para(ansiGreen+ansiBold, "  ", "★ Recommendation: "+parts.recommendation)
				}
				rec := q.recommendation()
				for _, o := range q.Options {
					prefix, st, suf := "", "", ""
					if rec != nil && *rec == o.Number {
						st, suf = ansiGreen+ansiBold, " ★"
					}
					if r.pending != nil && r.pending.option == o.Number {
						prefix = "✓ "
						st = ansiGreen + ansiBold
						suf += " (" + r.pending.optionTag() + ")"
					}
					para(st, "  ", fmt.Sprintf("%s%d. %s%s", prefix, o.Number, o.Label, suf))
				}
				for _, det := range parts.details {
					appendWrappedCapped(&out, ansiDim, ansiDim, "  Details: ", "    ", det, w, 3)
				}
				for _, ev := range parts.evidence {
					appendWrappedCapped(&out, ansiDim, ansiDim, "  Evidence: ", "    ", ev, w, 2)
				}
				if why := q.stopReason(); why != "" {
					para(ansiDim, "  ", "Stop line: "+why)
				}
				para(ansiDim, "  ", fmt.Sprintf("1-%d pick · f ★rec · t text · A opens the structured question", len(q.Options)))
				return
			}
			if questionNotes != r.task.Notes && state.Waiting != WaitPrompt {
				if q, ok := parseFreeTextNeedsMeQuestion(questionNotes); ok {
					para(ansiBold, "  ", questionSummaryWords(q))
					para(ansiDim, "  ", "A opens the free-text question")
					return
				}
			}
			if len(notes) == 0 {
				add(ansiDim, "  (no note says what for)")
			} else {
				tail := notes[len(notes)-shown:]
				var clean []string
				for _, n := range tail {
					if !isNonAnswerHousekeepingNote(n) {
						clean = append(clean, n)
					}
				}
				if len(clean) == 0 {
					clean = tail
				}
				for _, e := range plainHistoryText(strings.Join(clean, "\n")) {
					appendWrappedCapped(&out, "", ansiDim, "  ", "    ", e.Text, w, 4)
					if e.Detail != "" {
						appendWrappedCapped(&out, ansiDim, ansiDim, "    ", "    ", oneLine(e.Detail), w, 3)
					}
				}
			}
			if cmd := r.run; cmd != "" {
				para(ansiRed, "  ", "run: "+cmd+" (p copies)")
			}
			if r.agent != nil && r.agent.Status == "blocked" {
				para(ansiDim, "  ", "A opens the approval prompt (enter focuses pane)")
			} else if why := unanswerable(r.agent); why != "" {
				para(ansiDim, "  ", why)
			} else {
				para(ansiDim, "  ", "A answers "+r.agent.Name)
			}
			return
		}
		if r.pending != nil {
			add("", "")
			para(ansiGreen+ansiBold, "  ", r.pending.bannerLine())
		}
		section("Latest")
		if len(history) == 0 {
			add(ansiDim, "  (nothing yet)")
		} else {
			e := history[len(history)-1]
			para(plainNoteStyle(e), "  ", e.Text)
			if e.Detail != "" {
				appendWrappedCapped(&out, ansiDim, ansiDim, "  ", "  ", oneLine(e.Detail), w, 3)
			}
		}
		if cmd := r.run; cmd != "" {
			para(ansiRed, "  ", "run: "+cmd+" (p copies)")
		}
	}

	renderDone := func() {
		if len(done) == 0 {
			return
		}
		add("", "")
		para(ansiGreen+ansiBold, "", "Done")
		for _, item := range done {
			appendWrappedCapped(&out, ansiGreen, ansiDim, "  ✓ ", "    ", item, w, detailDoneNoteMaxLines)
		}
	}

	renderHistory := func() {
		if len(earlierEntries) == 0 {
			return
		}
		entries := foldRoutine(earlierEntries)
		section("History")
		for i := len(entries) - 1; i >= 0 && i >= len(entries)-detailHistoryLines; i-- {
			e := entries[i]
			text := e.Text
			if e.Kind == "routine" {
				text = "· " + text
			}
			appendWrappedCapped(&out, plainNoteStyle(e), ansiDim, "  ", "    ", text, w, detailHistoryNoteMaxLines)
		}
		if older := len(entries) - detailHistoryLines; older > 0 {
			para(ansiDim, "  ", fmt.Sprintf("… %d older (b shows the whole task)", older))
		}
	}

	renderPRs := func() {
		section("PRs")
		if len(r.prs) == 0 {
			add(ansiDim, "  (none known)")
		}
		for _, pr := range r.prs {
			line := prSummary(pr)
			if r.state != nil && r.state.PR != nil && pr.URL == r.state.PR.URL && pr.Number == r.state.PR.Number && r.state.Checks.hasAny() {
				line = prSummaryWithChecks(pr, r.state.Checks)
			}
			para("", "  ", line)
			if pr.Title != "" {
				para(ansiDim, "    ", pr.Title)
			}
		}
	}

	renderLinear := func() {
		if r.linear == "" {
			return
		}
		section("Linear")
		para("", "  ", r.linear)
		for _, m := range r.moves {
			para(ansiDim, "  ", "expected: "+m)
		}
	}

	renderRuns := func() {
		if len(r.runs) == 0 {
			return
		}
		section("Runs")
		for _, run := range r.runs {
			state := run.Status
			if run.Conclusion != "" {
				state = run.Conclusion
			}
			para("", "  ", run.Workflow+" · "+strings.ToLower(state))
			if run.URL != "" {
				para(ansiDim, "    ", run.URL)
			}
		}
	}

	renderAgent := func() {
		if r.agent == nil {
			return
		}
		a := r.agent
		section(fmt.Sprintf("Agent %s · %s %s", a.Name, a.Kind, a.Status))
		switch {
		case len(d.tail) > 0:
			for _, l := range d.tail {
				add(ansiDim, "  "+l)
			}
		case d.tailErr != "":
			para(ansiRed, "  ", d.tailErr)
		case !d.tailDone:
			add(ansiDim, "  reading…")
		}
	}

	renderInbox := func() {
		if len(d.inbox) == 0 {
			return
		}
		section(fmt.Sprintf("Inbox (%d)", len(d.inbox)))
		for _, it := range d.inbox {
			para("", "  ", fmt.Sprintf("%s · %s", humanTime(it.At, opts.clock()), it.Summary))
		}
	}

	if opts.decisionFirst {
		renderWaiting()
		renderDone()
		renderPRs()
		renderLinear()
		renderRuns()
		renderDesc()
		renderHistory()
		renderAgent()
		renderInbox()
		return out
	}

	renderDesc()
	renderWaiting()
	renderDone()
	renderHistory()
	renderPRs()
	renderLinear()
	renderRuns()
	renderAgent()
	renderInbox()
	return out
}

// wrap breaks s into lines of at most w runes at spaces, keeping its own
// line breaks; a word longer than w (a URL) is cut.
func wrap(s string, w int) []string {
	w = max(w, 1)
	var out []string
	for _, p := range strings.Split(s, "\n") {
		line := ""
		for _, word := range strings.Fields(p) {
			for utf8.RuneCountInString(word) > w {
				if line != "" {
					out = append(out, line)
					line = ""
				}
				r := []rune(word)
				out = append(out, string(r[:w]))
				word = string(r[w:])
			}
			switch {
			case line == "":
				line = word
			case utf8.RuneCountInString(line)+1+utf8.RuneCountInString(word) <= w:
				line += " " + word
			default:
				out = append(out, line)
				line = word
			}
		}
		out = append(out, line)
	}
	return out
}

// openURL hands u to the desktop's opener without waiting on it.
func openURL(u string) string {
	if err := defaultPlatform.openURL(u); err != nil {
		return err.Error()
	}
	return "opened " + u
}

// pageTask shows `quartermaster show` for id in $PAGER (less by default). The
// caller has left raw mode and the alternate screen.
func pageTask(id string) error {
	cfg, err := loadConfig()
	if err != nil && !errors.Is(err, errNoRepo) {
		return err
	}
	var buf bytes.Buffer
	if err := showCmdView(cfg.readTasks().Show, cfg.readTasks().noteSources, []string{id}, false, viewPlain, &buf); err != nil {
		return err
	}
	var pager []string
	if raw := strings.TrimSpace(os.Getenv("PAGER")); raw != "" {
		if words, serr := splitCommand(raw); serr == nil && len(words) > 0 {
			pager = words
		} else {
			pager = strings.Fields(raw)
		}
	}
	if len(pager) == 0 {
		pager = []string{"less", "-R"}
	}
	cmd := exec.Command(pager[0], pager[1:]...)
	cmd.Stdin = &buf
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// splitCommand splits a command line (the pager) into words the way a POSIX shell would
// for quoting alone: single quotes, double quotes and backslashes. Nothing is
// expanded, so characters a shell would act on are refused unquoted (and $
// and ` inside double quotes) rather than passed on with a different meaning.
func splitCommand(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("unterminated single quote")
			}
			cur.WriteString(s[i+1 : i+1+end])
			i += end + 1
			inWord = true
		case c == '"':
			inWord = true
			for i++; ; i++ {
				if i >= len(s) {
					return nil, errors.New("unterminated double quote")
				}
				d := s[i]
				if d == '"' {
					break
				}
				if d == '$' || d == '`' {
					return nil, fmt.Errorf("%c is not allowed in double quotes", d)
				}
				if d == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`\n", s[i+1]) >= 0 {
					i++
					if s[i] == '\n' {
						continue
					}
					d = s[i]
				}
				cur.WriteByte(d)
			}
		case c == '\\':
			if i+1 >= len(s) {
				return nil, errors.New("trailing backslash")
			}
			i++
			if s[i] != '\n' {
				cur.WriteByte(s[i])
				inWord = true
			}
		case strings.IndexByte("$`;|&<>(){}*?[]~#!", c) >= 0:
			return nil, fmt.Errorf("unquoted %c is not allowed", c)
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}
