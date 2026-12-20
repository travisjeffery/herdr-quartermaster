package main

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"
)

// Task notes are written by agents for agents, so the store keeps their
// structured markers (QUESTION:, STOP:, AUTO:, hashes to answer against)
// exactly as written. This file is the one place the human surfaces — the
// desk, the board and the CLI in a terminal — turn those markers into plain
// words (docs/design/task-authority.md, "Who each surface is for"). Nothing
// here writes or rewrites a note: --json, the journal and piped CLI output
// keep full fidelity, and every surface that shows this rendering also
// offers the raw record.
//
// The rendering is deliberately lossy in the headline and lossless one step
// down. A headline drops hashes, worktree paths and URLs because nobody
// reads them; the detail behind it keeps the note's own words, and the raw
// view keeps the markers too.

// noteSource is one stored note as a surface holds it: the desk has a time
// and an actor per note, the board and CLI only have the joined text.
type noteSource struct {
	Body  string
	At    time.Time
	Actor string
}

// plainNote is one step of a task's history in words. Text is the headline a
// person scans; Detail is what opening it shows (options, evidence, the rest
// of a long paragraph), "" when the headline said everything. Routine steps
// are the bookkeeping a default view folds into a count.
type plainNote struct {
	Kind    string
	Text    string
	Detail  string
	Link    string
	Actor   string
	At      time.Time
	Routine bool
	// Count is set on a folded run of routine steps (foldRoutine), whose
	// Detail lists them.
	Count int
	src   int
}

// plainHistoryText is a task's joined notes as plain history, oldest first.
func plainHistoryText(notes string) []plainNote {
	return plainHistory([]noteSource{{Body: notes}})
}

// plainHistoryTextClosed is plainHistoryText for a task whose status is
// known: a closed task isn't waiting on anybody, whatever its notes say.
func plainHistoryTextClosed(notes string, closed bool) []plainNote {
	return plainHistoryIn([]noteSource{{Body: notes}}, closed)
}

type noteLine struct {
	text  string
	at    time.Time
	actor string
	// src is which stored note the line came from, so a note that happens
	// to start with a list marker isn't filed under the note before it.
	src int
}

// plainHistory renders notes oldest first. A question block becomes one
// entry with its options in the detail, an answer loses the hash it answered
// against, and a numbered list of findings stays attached to the verdict it
// belongs to rather than becoming entries of its own.
func plainHistory(sources []noteSource) []plainNote { return plainHistoryIn(sources, false) }

func plainHistoryIn(sources []noteSource, closed bool) []plainNote {
	var lines []noteLine
	for src, s := range sources {
		for _, l := range strings.Split(s.Body, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				lines = append(lines, noteLine{text: l, at: s.At, actor: s.Actor, src: src})
			}
		}
	}
	open := openAsks(lines, closed)
	var out []plainNote
	var options map[string]string
	for i := 0; i < len(lines); {
		l := lines[i]
		// A list under the entry before it, within the same stored note:
		// review findings, blocked criteria, the steps of a plan.
		if len(out) > 0 && isListLine(l.text) && out[len(out)-1].Kind != "question" && out[len(out)-1].src == l.src {
			e := &out[len(out)-1]
			e.Detail = joinDetail(e.Detail, l.text)
			i++
			continue
		}
		if e, n, ok := plainQuestion(lines, i, open[i]); ok {
			e.src = l.src
			options = plainQuestionOptions(e.Detail)
			out = append(out, e)
			i += n
			continue
		}
		if e, n, ok := plainCommand(lines, i, open[i]); ok {
			e.src = l.src
			out = append(out, e)
			i += n
			continue
		}
		if e, ok := plainLine(l, options); ok {
			e.src = l.src
			out = append(out, e)
		}
		i++
	}
	return out
}

// questionOptions reads the options back out of a question's detail, so an
// answer can name the choice the operator actually picked. The stored answer
// joins the label to the question with a bare " to ", which a label like
// "Deploy to staging" makes ambiguous on its own.
func plainQuestionOptions(detail string) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(detail, "\n") {
		if m := questionOptionRe.FindStringSubmatch(strings.TrimSpace(l)); m != nil {
			out[m[1]] = strings.TrimSpace(m[2])
		}
	}
	return out
}

var (
	roundRe        = regexp.MustCompile(`round\s+(\d+)`)
	blockingRe     = regexp.MustCompile(`\((\d+) blocking`)
	roleEqRe       = regexp.MustCompile(`role=(\S+)`)
	choiceRe       = regexp.MustCompile(`^(\d+)\s+(.*)$`)
	verifyRoundRe  = regexp.MustCompile(`^round\s+(\d+)/(\d+)`)
	shiftRe        = regexp.MustCompile(`shift #(\d+)`)
	classTagRe     = regexp.MustCompile(`\bC(\d)\b`)
	arrowHexRe     = regexp.MustCompile(`\s*(?:→|->)\s*[0-9a-f]{7,64}\b`)
	danglingHeadRe = regexp.MustCompile(`\b(?:at|on) (?:head|commit|base|main)(\s*(?:[—.,;:]|$))`)
)

var listLineRe = regexp.MustCompile(`^(?:\d+[.)]\s|[-*•]\s)`)

func isListLine(l string) bool { return listLineRe.MatchString(l) }

func joinDetail(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n")
}

// openAsks marks the one question and the one command still waiting: the
// last of each with no answer after it. Everything earlier reads as history
// ("Asked:"), so a task with three settled decisions doesn't claim to need
// the operator three times.
func openAsks(lines []noteLine, closed bool) map[int]bool {
	if closed {
		return nil
	}
	// A command report can settle only the command: a board RAN: receipt
	// carrying the pending-question tag deliberately leaves its sibling
	// question waiting (boardQuestionNotes), so the two boundaries are
	// tracked separately.
	lastQuestionAnswer, lastCommandAnswer := -1, -1
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l.text, "RAN:") && strings.Contains(l.text, boardQuestionTag):
			lastCommandAnswer = i
		case isAnswerBoundaryLine(l.text) || answeredRe.MatchString(l.text) ||
			strings.HasPrefix(l.text, "CLOSED [") || strings.HasPrefix(l.text, "Closed: "):
			lastQuestionAnswer, lastCommandAnswer = i, i
		}
	}
	out := map[int]bool{}
	question, command := -1, -1
	for i := 0; i < len(lines); i++ {
		if _, n, ok := plainQuestion(lines, i, false); ok {
			if i > lastQuestionAnswer {
				question = i
			}
			i += n - 1
			continue
		}
		if strings.HasPrefix(lines[i].text, "RUN:") && i > lastCommandAnswer {
			command = i
		}
	}
	if question >= 0 {
		out[question] = true
	}
	if command >= 0 {
		out[command] = true
	}
	return out
}

func questionStart(lines []noteLine, i int) bool {
	l := lines[i].text
	if strings.HasPrefix(l, "QUESTION:") {
		return true
	}
	if !strings.HasPrefix(l, "CRITICAL:") {
		if _, ok := parseStopLine(l); !ok {
			if _, _, ok := parseClassLine(l); !ok {
				return false
			}
		}
	}
	// A marker above a question belongs to it; one standing alone doesn't.
	for j := i + 1; j < len(lines) && j <= i+3; j++ {
		if strings.HasPrefix(lines[j].text, "QUESTION:") {
			return true
		}
		if !strings.HasPrefix(lines[j].text, "CRITICAL:") && !isMarkerLine(lines[j].text) {
			return false
		}
	}
	return false
}

// plainQuestion reads a QUESTION:/OPTIONS:/STOP: block, however its markers
// were ordered, into one entry. Legacy CLASS: lines disappear, except that
// a class of 8 or 9 still reads as the stop line it stood for.
func plainQuestion(lines []noteLine, i int, open bool) (plainNote, int, bool) {
	if !questionStart(lines, i) {
		return plainNote{}, 0, false
	}
	var critical, stop, question, recommendation string
	var details, evidence, options []string
	passkey := false
	j := i
	// Options bound the block when they're there, so prose between the
	// question and them is the question's own. Without them only the known
	// continuation lines belong to it; the next note is the next note.
	hasOptions := false
	for k := i; k < len(lines) && k <= i+10; k++ {
		if lines[k].text == "OPTIONS:" {
			hasOptions = true
			break
		}
		if k > i && (answeredRe.MatchString(lines[k].text) || strings.HasPrefix(lines[k].text, "AUTO:")) {
			break
		}
	}
	for ; j < len(lines); j++ {
		l := lines[j].text
		switch {
		case strings.HasPrefix(l, "CRITICAL:"):
			critical = strings.TrimSpace(strings.TrimPrefix(l, "CRITICAL:"))
		case strings.HasPrefix(l, "QUESTION:"):
			if question != "" {
				goto done
			}
			question = strings.TrimSpace(strings.TrimPrefix(l, "QUESTION:"))
		case tapPasskeyRevisionRE.MatchString(l):
			passkey = true
		case isMarkerLine(l):
			if s, ok := parseStopLine(l); ok {
				stop = s
			} else if text, n, ok := parseClassLine(l); ok && n >= 8 && stop == "" {
				stop = strings.TrimSpace(strings.TrimLeft(text, "0123456789 —-"))
				if stop == "" {
					stop = "something only the operator decides"
				}
			}
			if len(options) > 0 {
				j++
				goto done
			}
		case strings.HasPrefix(l, "Details:"):
			details = append(details, strings.TrimSpace(strings.TrimPrefix(l, "Details:")))
		case strings.HasPrefix(l, "Evidence:"):
			evidence = append(evidence, strings.TrimSpace(strings.TrimPrefix(l, "Evidence:")))
		case strings.HasPrefix(l, "Recommendation:"):
			recommendation = strings.TrimSpace(strings.TrimPrefix(l, "Recommendation:"))
		case l == "OPTIONS:":
			for j++; j < len(lines); j++ {
				m := questionOptionRe.FindStringSubmatch(lines[j].text)
				if m == nil {
					break
				}
				options = append(options, m[1]+". "+strings.TrimSpace(m[2]))
			}
			j-- // the loop steps onto whatever followed the options
		case hasOptions && question != "" && len(options) == 0:
			details = append(details, l)
		default:
			goto done
		}
	}
done:
	if question == "" {
		return plainNote{}, 0, false
	}
	if at := strings.Index(question, " Recommendation:"); at > 0 && recommendation == "" {
		recommendation = strings.TrimSpace(question[at+len(" Recommendation:"):])
		question = strings.TrimSpace(question[:at])
	}
	head, rest := headline(question)
	switch {
	case open && stop != "":
		head = "Needs you: " + trimStop(stop) + " — " + head
	case open && critical != "":
		head = "Needs you, urgently: " + head
	case open:
		head = "Needs you: " + head
	case stop != "":
		head = "Asked — " + trimStop(stop) + ": " + head
	default:
		head = "Asked: " + head
	}
	var detail []string
	if critical != "" && !strings.Contains(question, critical) {
		detail = append(detail, critical)
	}
	detail = append(detail, rest)
	detail = append(detail, details...)
	if len(options) > 0 {
		detail = append(detail, strings.Join(options, "\n"))
	}
	if recommendation != "" {
		detail = append(detail, "Recommendation: "+recommendation)
	}
	for _, e := range evidence {
		detail = append(detail, "Evidence: "+e)
	}
	if passkey {
		detail = append(detail, "Answering needs a fresh passkey.")
	}
	return plainNote{Kind: "question", Text: head, Detail: joinDetail(detail...),
		At: lines[i].at, Actor: lines[i].actor}, max(1, j-i), true
}

// trimStop is a stop line short enough to lead a headline: "production
// delete", not the paragraph of why that sometimes follows it.
func trimStop(s string) string {
	s, _ = headline(s)
	return strings.TrimRight(shortTitle(s, 70), ".")
}

func plainCommand(lines []noteLine, i int, open bool) (plainNote, int, bool) {
	cmd, ok := strings.CutPrefix(lines[i].text, "RUN:")
	if !ok || strings.TrimSpace(cmd) == "" {
		return plainNote{}, 0, false
	}
	// The command stays whole and exact. It's the one headline the operator
	// may need to copy, so hashes and paths in it are the point.
	text := "Asked you to run: " + strings.TrimSpace(cmd)
	if open {
		text = "Needs you to run: " + strings.TrimSpace(cmd)
	}
	n, why := 1, ""
	if i+1 < len(lines) {
		l := lines[i+1].text
		for _, p := range []string{"why:", "Why:", "WHY:"} {
			if rest, ok := strings.CutPrefix(l, p); ok {
				why, n = strings.TrimSpace(rest), 2
			}
		}
	}
	return plainNote{Kind: "command", Text: text, Detail: why,
		At: lines[i].at, Actor: lines[i].actor}, n, true
}

var (
	answeredRe        = regexp.MustCompile(`^(?:AUTO:\s*\[[^\]]*\]\s*)?(NEEDS_ME|PROMPT|LAYER2) ANSWERED:\s*(.*)$`)
	answerByRe        = regexp.MustCompile(`^(.*?)\s*\[[0-9A-Za-z-]{6,}\]\s+by\s+(\S+)(?:\s+via\s+\S+)?\s*(.*)$`)
	autoNoteRe        = regexp.MustCompile(`^(?i:AUTO):\s*(?:\[([^\]]*)\]\s*)?(.*)$`)
	milestoneRe       = regexp.MustCompile(`^MILESTONE(?:\s*\[[^\]]*\])?:\s*(.*)$`)
	reviewVerdictRe   = regexp.MustCompile(`^REVIEW VERDICT:\s*(can merge|cannot merge)(?:\s+round=(\d+)(?:/\d+)?)?(?:\s+head=\S+)?\s*(?:—|-)?\s*(.*)$`)
	reviewRequestRe   = regexp.MustCompile(`^REVIEW REQUEST:\s*round\s+(\d+)\b(.*)$`)
	reviewEscalatedRe = regexp.MustCompile(`^REVIEW ESCALATED:\s*(?:round\s+(\d+)(?:/\d+)?)?(?:\s+head=\S+)?\s*(?:—|-)?\s*(.*)$`)
	verifyRe          = regexp.MustCompile(`^VERIFY:\s*(pass|fail|skipped|unverifiable|attested|reused|refused)\b\s*(?:\[[^\]]*\])?\s*(.*)$`)
	watchRe           = regexp.MustCompile(`^WATCH (TRIGGERED|EXPIRED)(?:\s*\[[^\]]*\])?:\s*(.*)$`)
	humanNoteRe       = regexp.MustCompile(`^(NOTE|CLOSED|REOPENED)\s*\[[^\]]*\](?:\s+via\s+\S+(?:\s*\([^)]*\))?)?\s*(?::|—|-)?\s*(.*)$`)
	shoutyRe          = regexp.MustCompile(`^([A-Z][A-Z _/-]{1,26}[A-Z]):\s+(.*)$`)
	stampPrefixRe     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(?:[T ]\d{2}:\d{2}(?::\d{2})?(?:Z|[+-]\d{2}:?\d{2})?)?\s+`)
	prURLInText       = regexp.MustCompile(`https://github\.com/[\w.-]+/([\w.-]+)/pull/(\d+)\S*`)
)

// plainLine renders one note line that isn't a block. ok is false for a line
// with nothing to say to a person at all, like a bare legacy class.
func plainLine(l noteLine, options map[string]string) (plainNote, bool) {
	s := stampPrefixRe.ReplaceAllString(l.text, "")
	e := plainNote{Kind: "note", At: l.at, Actor: l.actor}
	// say finishes an entry from the note's own prose, with a lead-in in
	// words where the marker carried meaning.
	say := func(kind, lead, body string) (plainNote, bool) {
		head, rest := headline(body)
		if head == "" {
			head = strings.TrimRight(lead, ": ")
			lead = ""
		}
		e.Kind, e.Text, e.Detail = kind, lead+head, rest
		return e, e.Text != ""
	}

	if m := answeredRe.FindStringSubmatch(s); m != nil {
		return plainAnswer(e, m[1], m[2], options), true
	}
	switch {
	case isMarkerLine(s) && !strings.HasPrefix(s, "STOP:"):
		return plainNote{}, false // a legacy class on its own
	case strings.HasPrefix(s, "STOP:"):
		stop, _ := parseStopLine(s)
		return say("question", "Stop line: ", stop)
	case strings.HasPrefix(s, "CRITICAL:"):
		return say("question", "Urgent: ", strings.TrimSpace(s[len("CRITICAL:"):]))
	case s == "OPTIONS:" || tapPasskeyRevisionRE.MatchString(s):
		return plainNote{}, false
	case strings.HasPrefix(s, "PR:") || strings.HasPrefix(s, "REPIN PR:"):
		url := strings.TrimSpace(s[strings.Index(s, ":")+1:])
		if m := prURLInText.FindStringSubmatch(url); m != nil {
			// The link is the URL the regex matched, never whatever token
			// happened to come first in the note.
			e.Kind, e.Text, e.Link = "pr", "Pull request #"+m[2]+" in "+m[1], strings.TrimRight(m[0], ".,;)")
			if rest := strings.TrimSpace(strings.Replace(url, m[0], "", 1)); rest != "" {
				e.Detail = rest
			}
			return e, true
		}
		return say("pr", "Pull request: ", url)
	case strings.HasPrefix(s, "Linear:"):
		e.Routine = true
		return say("note", "Linked ", strings.TrimSpace(s[len("Linear:"):]))
	case strings.HasPrefix(s, "RAN:"):
		return say("done", "Ran: ", strings.TrimSpace(s[len("RAN:"):]))
	case strings.HasPrefix(s, "DONE:"):
		return say("done", "Done: ", strings.TrimSpace(s[len("DONE:"):]))
	case strings.HasPrefix(s, "HANDOFF:"):
		return plainHandoff(e, s), true
	case strings.HasPrefix(s, "REVIEW FEEDBACK:"):
		e.Routine = true
		round := ""
		if m := roundRe.FindStringSubmatch(s); m != nil {
			round = " round " + m[1]
		}
		findings := ""
		if m := blockingRe.FindStringSubmatch(s); m != nil {
			findings = " (" + m[1] + " blocking " + plural(atoiOr(m[1], 0), "finding") + ")"
		}
		e.Kind, e.Text = "review", "Sent review"+round+" feedback back to the worker"+findings
		return e, true
	case strings.HasPrefix(s, "CHAINED ROLLOUT:"):
		e.Routine = true
		return say("note", "Rollout chained: ", strings.TrimSpace(s[len("CHAINED ROLLOUT:"):]))
	case strings.HasPrefix(s, "SNOOZE:") || strings.HasPrefix(s, "SNOOZED:"):
		e.Routine = true
		return say("note", "Snoozed: ", strings.TrimSpace(s[strings.Index(s, ":")+1:]))
	case s == resumeNote:
		e.Routine, e.Text = true, "Worker resumed after the answer"
		return e, true
	}
	if m := milestoneRe.FindStringSubmatch(s); m != nil {
		return say("milestone", "", capitalize(m[1]))
	}
	if m := reviewVerdictRe.FindStringSubmatch(s); m != nil {
		lead := "Review: " + m[1]
		if m[2] != "" {
			lead = "Review round " + m[2] + ": " + m[1]
		}
		body := strings.TrimSpace(m[3])
		if len(body) > len(m[1]) && strings.EqualFold(body[:len(m[1])], m[1]) {
			body = strings.TrimSpace(strings.TrimLeft(body[len(m[1]):], ": "))
		}
		if body == "" {
			e.Kind, e.Text = "review", lead
			return e, true
		}
		return say("review", lead+" — ", body)
	}
	if m := reviewRequestRe.FindStringSubmatch(s); m != nil {
		e.Kind, e.Text = "review", "Requested review round "+m[1]
		if pr := prURLInText.FindStringSubmatch(m[2]); pr != nil {
			e.Text += " of #" + pr[2]
		}
		if role := roleEqRe.FindStringSubmatch(m[2]); role != nil && role[1] != roleReviewer {
			e.Text += " (" + roleWords(role[1]) + ")"
		}
		return e, true
	}
	if m := reviewEscalatedRe.FindStringSubmatch(s); m != nil {
		return say("review", "Review escalated: ", m[2])
	}
	if m := verifyRe.FindStringSubmatch(s); m != nil {
		return plainVerify(e, m[1], m[2]), true
	}
	if m := watchRe.FindStringSubmatch(s); m != nil {
		e.Routine = m[1] == "EXPIRED"
		lead := "Watch triggered: "
		if e.Routine {
			lead = "Watch expired: "
		}
		return say("note", lead, m[2])
	}
	if m := humanNoteRe.FindStringSubmatch(s); m != nil {
		switch m[1] {
		case "CLOSED":
			return say("done", "Closed: ", m[2])
		case "REOPENED":
			return say("note", "Reopened: ", m[2])
		}
		return say("operator", "You noted: ", m[2])
	}
	if m := autoNoteRe.FindStringSubmatch(s); m != nil && strings.HasPrefix(strings.ToUpper(s), "AUTO:") {
		actor, class := autoTagWords(m[1])
		if actor != "" {
			e.Actor = actor
		}
		// The dial made agents note routine steps too, and its low classes
		// already fold into a count in the digest (autoLines). A note with
		// no class was written because the step was worth auditing.
		e.Routine = class >= 0 && class <= 3
		return say("step", "", capitalize(m[2]))
	}
	if isHousekeepingNote(s) {
		e.Routine = true
	}
	if hasOperatorNotePrefix(s) {
		if at := strings.Index(s, "DECISION:"); at >= 0 {
			return say("answered", "You decided: ", strings.TrimSpace(s[at+len("DECISION:"):]))
		}
		return say("operator", "", s)
	}
	if m := shoutyRe.FindStringSubmatch(s); m != nil && !strings.Contains(m[1], "http") {
		kind := "note"
		switch m[1] {
		case "MERGED", "RESULT", "VERIFIED", "APPLIED", "CLOSED", "APPROVED":
			kind = "done"
		case "BLOCKER", "BLOCKED", "BLOCKED ON", "NEEDS_ME", "DECISION NEEDED", "APPROVAL NEEDED":
			kind = "question"
		}
		if strings.Contains(m[1], "NEEDS") {
			kind = "question"
		}
		lead := markerWords(m[1])
		if kind == "question" && strings.Contains(m[1], "NEEDS") {
			lead = "Needs you"
		}
		return say(kind, lead+": ", m[2])
	}
	return say("note", "", s)
}

// plainAnswer is "Answered: option 2, one region first". The hash the answer
// bound to, the channel it came through and the question's truncated echo all
// leave the headline; the question stays in the detail for a task whose
// question note has scrolled far up.
func plainAnswer(e plainNote, kind, rest string, options map[string]string) plainNote {
	e.Kind = "answered"
	by, tail := "", ""
	if m := answerByRe.FindStringSubmatch(rest); m != nil {
		rest, by, tail = m[1], m[2], strings.TrimSpace(strings.TrimLeft(m[3], ":—- "))
	}
	choice, question := rest, ""
	// The question the answer echoes usually keeps its marker, and that's
	// the only unambiguous split when the label itself contains " to ".
	// Without a marker, split only when there's one candidate; the label
	// below comes from the question's own options where they're known.
	split := -1
	for _, sep := range []string{" to QUESTION:", " to CRITICAL:", " to STOP:"} {
		if at := strings.Index(rest, sep); at > 0 {
			split = at
			break
		}
	}
	if split < 0 && strings.Count(rest, " to ") == 1 {
		split = strings.Index(rest, " to ")
	}
	if split > 0 {
		choice, question = rest[:split], strings.TrimSpace(rest[split+4:])
	}
	question = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(question, "CRITICAL:"), "QUESTION:"))
	who := "Answered"
	if by != "" && by != "human" && by != "operator" && !isOperatorName(by) {
		who = capitalize(by) + " answered"
	}
	if kind == "PROMPT" {
		who += " an approval prompt"
	}
	switch {
	case strings.HasPrefix(choice, "free text"):
		head, more := headline(tail)
		e.Text = who + ": " + head
		tail = more
	default:
		if m := choiceRe.FindStringSubmatch(strings.TrimSpace(choice)); m != nil {
			label := m[2]
			if known := options[m[1]]; known != "" {
				label = known
			}
			e.Text = fmt.Sprintf("%s: option %s, %s", who, m[1], strings.TrimRight(cleanHeadline(label), "…"))
		} else {
			e.Text = who + ": " + cleanHeadline(choice)
		}
	}
	var detail []string
	if tail != "" {
		detail = append(detail, tail)
	}
	if question != "" {
		detail = append(detail, "The question was: "+question)
	}
	e.Detail = joinDetail(detail...)
	return e
}

func isOperatorName(by string) bool {
	op := activeOperatorName()
	return op != "" && strings.EqualFold(by, op) || strings.EqualFold(by, legacyOperatorAlias)
}

// plainVerify keeps the outcome and folds the evidence. A verifier summary
// runs to thousands of characters of criteria and command output; whether it
// passed is the headline, and the rest is there when someone doubts it.
func plainVerify(e plainNote, outcome, rest string) plainNote {
	e.Kind = "verify"
	round := ""
	if m := verifyRoundRe.FindStringSubmatch(rest); m != nil {
		round = fmt.Sprintf(", round %s of %s", m[1], m[2])
		rest = strings.TrimSpace(strings.TrimLeft(rest[len(m[0]):], ":, "))
	}
	rest = strings.TrimSpace(strings.TrimPrefix(rest, "(evidence+policy-blocked):"))
	rest = strings.TrimSpace(strings.TrimPrefix(rest, "(evidence+policy-blocked)"))
	switch outcome {
	case "pass":
		e.Text = "Verification passed"
		if n := strings.Count(rest, "✓"); n > 0 {
			e.Text += fmt.Sprintf(" — %d %s checked", n, plural(n, "criterion"))
			e.Text = strings.Replace(e.Text, "criterions", "criteria", 1)
		}
	case "fail":
		e.Text = "Verification failed" + round
	case "unverifiable":
		head, more := headline(rest)
		e.Text, rest = "The verifier couldn't check this: "+head, more
	case "attested":
		e.Text = "Coordinator attested the close"
	case "skipped":
		e.Routine, e.Text = true, "Closed without verification"
	default:
		e.Routine, e.Text = true, "Verification "+outcome
	}
	e.Detail = rest
	return e
}

// plainHandoff is a shift in a sentence. The note itself is a pipe-separated
// record of paths, branches and heads for the next worker; a person wants to
// know a fresh worker took over, and why.
func plainHandoff(e plainNote, s string) plainNote {
	e.Kind = "step"
	e.Text = "Handed off to a fresh worker"
	if m := shiftRe.FindStringSubmatch(s); m != nil && m[1] != "1" {
		e.Text += " (shift " + m[1] + ")"
	}
	var detail []string
	for _, part := range strings.Split(s, " | ") {
		part = strings.TrimSpace(part)
		switch {
		case strings.HasPrefix(part, "reason:"):
			detail = append(detail, "Why: "+strings.TrimSpace(part[len("reason:"):]))
		case strings.HasPrefix(part, "next:"):
			detail = append(detail, "Next: "+strings.TrimSpace(part[len("next:"):]))
		case strings.HasPrefix(part, "PR #"):
			detail = append(detail, part)
		}
	}
	e.Detail = joinDetail(detail...)
	return e
}

// autoTagWords reads an AUTO: tag: "[worker]", "[worker L7 C4]", or the
// messier "[coordinator L5 C5/C3]" workers wrote by hand. The actor is the
// first word and the class the highest one named, so a step that was partly
// consequential doesn't fold away as routine.
func autoTagWords(tag string) (string, int) {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return "", -1
	}
	actor := strings.Fields(tag)[0]
	class := -1
	for _, m := range classTagRe.FindAllStringSubmatch(tag, -1) {
		class = max(class, atoiOr(m[1], -1))
	}
	return actor, class
}

// markerWords turns a shouty note marker into words: "ROOT CAUSE" is "Root
// cause", while a short acronym like CI stays itself.
func markerWords(m string) string {
	if len(m) <= 3 && !strings.ContainsAny(m, " _-") {
		return m
	}
	return capitalize(strings.ToLower(strings.ReplaceAll(m, "_", " ")))
}

func atoiOr(s string, fallback int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return fallback
}

func capitalize(s string) string {
	s = strings.TrimSpace(s)
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		return s
	}
	return string(unicode.ToUpper(r)) + s[size:]
}

// headline is the first sentence or two of a note, cleaned of what nobody
// reads, and the rest of the note as its detail. A headline that had to be
// cut mid-sentence keeps the whole note in the detail instead, so opening it
// never shows a fragment with its middle missing.
func headline(s string) (string, string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	end := sentenceEnd(s)
	for end > 0 && end < 80 {
		next := sentenceEnd(s[end:])
		if next <= 0 || end+next > 240 {
			break
		}
		end += next
	}
	head, rest := s, ""
	if end > 0 && end < len(s) {
		head, rest = strings.TrimSpace(s[:end]), strings.TrimSpace(s[end:])
	}
	head = cleanHeadline(head)
	if utf8.RuneCountInString(head) > 220 {
		return shortTitle(head, 220), s
	}
	return head, rest
}

var sentenceRe = regexp.MustCompile(`[.!?](?:["')\]]*)\s+(?:[A-Z0-9"'(#★✓✗-]|$)`)

func sentenceEnd(s string) int {
	for _, loc := range sentenceRe.FindAllStringIndex(s, -1) {
		// Not a decimal, an initial, a path or "e.g.": the word before the
		// stop has to be long enough to have ended something.
		before := s[:loc[0]]
		word := before
		if at := strings.LastIndexAny(before, " \t("); at >= 0 {
			word = before[at+1:]
		}
		if len(word) < 3 || strings.ContainsAny(word, "/_") {
			continue
		}
		// End at the stop, not at the next sentence's first letter.
		end := loc[0] + 1
		for end < len(s) && strings.ContainsRune(`"')]`, rune(s[end])) {
			end++
		}
		return end
	}
	return 0
}

var (
	actionsURLRe = regexp.MustCompile(`https://github\.com/[\w.-]+/[\w.-]+/actions/runs/\d+\S*`)
	anyURLRe     = regexp.MustCompile(`https?://([\w.-]+)\S*`)
	pathRe       = regexp.MustCompile(`(?:\b(?:in|at|to|from|under|into)\s+)?(?:/home|/data|/Users|/tmp|/var|/etc|~)/[^\s,;:)\]]+`)
	longHexRe    = regexp.MustCompile(`\b[0-9a-f]{12,64}\b`)
	namedHexRe   = regexp.MustCompile(`\b(head|commit|sha|HEAD|at|on|as|main|base)\s*@?\s*` + "`?" + `[0-9a-f]{7,64}` + "`?")
	hexRangeRe   = regexp.MustCompile(`\b[0-9a-f]{7,64}\.\.[0-9a-f]{7,64}\b`)
	internalIDRe = regexp.MustCompile(`\b(?:dlg|dec|pk1)-[0-9a-f]{6,}\b|\[[0-9a-f]{8,}\]|\(job\s+\S+\)`)
	rfc3339Re    = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(?::\d{2})?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	emptyTicksRe = regexp.MustCompile("``|\\(\\s*\\)|\\[\\s*\\]")
)

// cleanHeadline drops what a headline can't use: hashes, worktree paths,
// delegation ids, raw timestamps, and URLs long enough to be the whole line.
// A pull request becomes its number, which is how people refer to it anyway.
func cleanHeadline(s string) string {
	s = prURLInText.ReplaceAllString(s, "#$2")
	s = actionsURLRe.ReplaceAllString(s, "a workflow run")
	s = anyURLRe.ReplaceAllString(s, "$1")
	s = hexRangeRe.ReplaceAllString(s, "")
	s = pathRe.ReplaceAllString(s, "")
	s = internalIDRe.ReplaceAllString(s, "")
	s = namedHexRe.ReplaceAllStringFunc(s, func(m string) string {
		// Keep the noun ("the merge commit"), drop the preposition that
		// only pointed at the hash.
		word := namedHexRe.FindStringSubmatch(m)[1]
		if word == "at" || word == "on" {
			return ""
		}
		return word
	})
	s = longHexRe.ReplaceAllString(s, "")
	s = arrowHexRe.ReplaceAllString(s, "")
	s = danglingHeadRe.ReplaceAllString(s, "$1")
	s = rfc3339Re.ReplaceAllStringFunc(s, func(m string) string {
		for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04"} {
			if t, err := time.Parse(layout, m); err == nil {
				return t.Local().Format("Jan 2 15:04")
			}
		}
		return m[:10]
	})
	s = emptyTicksRe.ReplaceAllString(s, "")
	s = oneLine(s)
	for _, fix := range [][2]string{
		{" .", "."}, {" ,", ","}, {" ;", ";"}, {" :", ":"}, {" )", ")"}, {"( ", "("},
		{"— —", "—"}, {"- —", "—"}, {" —.", "."}, {",,", ","}, {"..", "."}, {" ,", ","}, {"(,", "("}, {",)", ")"},
	} {
		s = strings.ReplaceAll(s, fix[0], fix[1])
	}
	s = strings.Trim(s, " —-;,")
	// A headline left ending on a preposition had its object cleaned away.
	for {
		word := s
		if at := strings.LastIndex(s, " "); at >= 0 {
			word = s[at+1:]
		}
		if !slices.Contains([]string{"in", "at", "to", "from", "on", "of", "with", "by", "the", "a"}, strings.ToLower(strings.Trim(word, ".:,"))) {
			break
		}
		s = strings.TrimRight(s[:len(s)-len(word)], " —-;,:")
		if s == "" {
			break
		}
	}
	return s
}

// foldRoutine collapses each run of routine steps into one entry that says
// how many there were, with the steps themselves in its detail. A single
// routine step folds too: "1 routine step" is still quieter than the step.
func foldRoutine(notes []plainNote) []plainNote {
	var out []plainNote
	for i := 0; i < len(notes); {
		if !notes[i].Routine {
			out = append(out, notes[i])
			i++
			continue
		}
		j := i
		var lines []string
		for j < len(notes) && notes[j].Routine {
			line := notes[j].Text
			if notes[j].Detail != "" {
				line += " " + oneLine(notes[j].Detail)
			}
			lines = append(lines, line)
			j++
		}
		n := j - i
		out = append(out, plainNote{Kind: "routine", Routine: true, Count: n,
			Text:   fmt.Sprintf("%d routine %s", n, plural(n, "step")),
			Detail: strings.Join(lines, "\n"), At: notes[j-1].At})
		i = j
	}
	return out
}

// humanTime is when something happened, the way a person would say it: "2h
// ago" while that's the useful fact, then "Tue 14:30", then a date. Times
// are local, because the operator is.
func humanTime(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	t, now = t.Local(), now.Local()
	d := now.Sub(t)
	switch {
	case d < -time.Minute:
		if d > -24*time.Hour {
			return "in " + coarseDuration(-d)
		}
		return t.Format("Mon Jan 2 15:04")
	case d < time.Minute:
		return "just now"
	case d < 24*time.Hour && t.Day() == now.Day():
		return coarseDuration(d) + " ago"
	case d < 48*time.Hour && t.Day() == now.AddDate(0, 0, -1).Day():
		return "yesterday " + t.Format("15:04")
	case d < 7*24*time.Hour:
		return t.Format("Mon 15:04")
	case t.Year() == now.Year():
		return t.Format("Jan 2")
	default:
		return t.Format("Jan 2 2006")
	}
}

func coarseDuration(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", max(1, int(d/time.Minute)))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	default:
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	}
}

// statusWords is a task status in words. "needs_me" is the store's name for
// it; the person reading is the one it's waiting on.
func statusWords(status string) string {
	switch status {
	case StatusNeedsMe:
		return "needs you"
	case StatusInProgress:
		return "in progress"
	case "":
		return ""
	default:
		return strings.ReplaceAll(status, "_", " ")
	}
}

// roleWords is a worker role in words: a reviewer task is a review.
func roleWords(role string) string {
	switch role {
	case roleReviewer:
		return "review"
	case roleInvestigator:
		return "investigation"
	case roleImplementer, "":
		return ""
	default:
		return strings.ReplaceAll(strings.ReplaceAll(role, "-", " "), "_", " ")
	}
}

// labelWords is what a task's labels mean, in words, and only the ones that
// mean something to the operator. Repository and role are shown by the
// surfaces that have a place for them, the retired dial's labels say nothing
// now, and intake bookkeeping collapses to whether anything started the task
// on its own. Labels nobody here knows are the operator's own words, so they
// stay.
func labelWords(labels []string) []string {
	var out []string
	add := func(s string) {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	started := false
	for _, l := range labels {
		switch {
		case strings.HasPrefix(l, repoLabel), strings.HasPrefix(l, levelLabel),
			l == LabelAutonomous, l == LabelSupervised, l == LabelGateStrict,
			l == LabelStaleRejected, strings.HasPrefix(l, scheduleLabel):
			// Shown elsewhere, retired, or the store talking to itself.
		case strings.HasPrefix(l, roleLabel):
			add(roleWords(strings.TrimPrefix(l, roleLabel)))
		case l == intakeAutoLabel, strings.HasPrefix(l, intakeRuleLabel):
			started = true
		case l == intakeFailedLabel:
			add("automatic start failed")
		case l == reviewRequiredLabel:
			add("review required")
		case l == LabelNext:
			add("up next")
		case l == LabelRollingOut:
			add("rolling out")
		case l == backlogHoldLabel:
			add("held")
		case l == autoresearchRunningLabel:
			add("research running")
		case strings.HasPrefix(l, hostLabel):
			add("on " + strings.TrimPrefix(l, hostLabel))
		case strings.HasPrefix(l, needsLabel):
			add("needs " + strings.TrimPrefix(l, needsLabel))
		case strings.HasPrefix(l, resourceLockLabel):
			add("takes the " + strings.TrimPrefix(l, resourceLockLabel) + " lock")
		case strings.HasPrefix(l, rolloutTargetLabel):
			add("rolling out to " + strings.TrimPrefix(l, rolloutTargetLabel))
		case strings.HasPrefix(l, loginLabel):
			add("login")
		default:
			add(strings.ReplaceAll(l, "-", " "))
		}
	}
	if started {
		add("started automatically")
	}
	return out
}

// rowLabelWords is labelWords for a row, where only the exceptional earns
// space. Most tasks here are personal, need review and were started
// automatically, and saying so on every row is the soup this pass removes;
// a review, a rollout, a hold or a failed start still stands out.
func rowLabelWords(labels []string) []string {
	var out []string
	for _, l := range labels {
		switch {
		case strings.HasPrefix(l, roleLabel):
			if w := roleWords(strings.TrimPrefix(l, roleLabel)); w != "" {
				out = append(out, w)
			}
		case l == intakeFailedLabel:
			out = append(out, "automatic start failed")
		case l == LabelRollingOut:
			out = append(out, "rolling out")
		case l == backlogHoldLabel:
			out = append(out, "held")
		case strings.HasPrefix(l, hostLabel):
			out = append(out, "on "+strings.TrimPrefix(l, hostLabel))
		case strings.HasPrefix(l, rolloutTargetLabel):
			out = append(out, "to "+strings.TrimPrefix(l, rolloutTargetLabel))
		}
	}
	return out
}

// shortTaskID is the part of an id that tells rows apart. Board rows used to
// truncate the whole id to a column, which left a prefix nobody could paste
// anywhere; the full id lives in the detail pane and on the copy key.
func shortTaskID(id string) string {
	if len(id) <= 12 {
		return id
	}
	if at := strings.LastIndex(id, "-"); at > 0 && len(id)-at <= 12 {
		return id[at+1:]
	}
	return id
}

// taskView is how much of a task the CLI prints. A terminal gets the plain
// view and a pipe gets the full record, because that's who reads each: a
// worker starts by running `quartermaster task show` and needs the exact
// heads, options and evidence its notes carry, and trimming that for people
// would cost it information it acts on. --full and --plain force either.
type taskView int

const (
	viewFull taskView = iota
	viewPlain
)

func chooseTaskView(out io.Writer, full, plain bool) taskView {
	switch {
	case full:
		return viewFull
	case plain:
		return viewPlain
	}
	if f, ok := out.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		return viewPlain
	}
	return viewFull
}

// formatTaskPlain is a task for a person: what it is, where it stands, and
// its history as sentences. The description stays whole, because that's the
// task itself rather than bookkeeping about it; routine steps and the detail
// behind each headline are one --full away, and the footer says so instead of
// leaving the operator to guess that anything was left out.
func formatTaskPlain(b Task, notes []noteSource, notices map[string]BacklogNotice, now time.Time, fullCmd string) string {
	var s strings.Builder
	if b.Title != "" {
		fmt.Fprintf(&s, "%s\n", b.Title)
	}
	head := []string{b.ID, statusWords(b.Status), fmt.Sprintf("P%d", b.Priority)}
	if b.Type != "" && b.Type != "task" {
		head = append(head, b.Type)
	}
	head = append(head, labelWords(b.Labels)...)
	fmt.Fprintf(&s, "%s\n", strings.Join(slices.DeleteFunc(head, func(h string) bool { return h == "" }), " · "))
	var when []string
	for _, t := range []struct {
		name string
		at   time.Time
	}{{"opened", b.CreatedAt}, {"updated", b.UpdatedAt}, {"closed", b.ClosedAt}} {
		if !t.at.IsZero() && !(t.name == "updated" && t.at.Equal(b.ClosedAt)) {
			when = append(when, t.name+" "+humanTime(t.at, now))
		}
	}
	if b.Parent != "" {
		when = append(when, "part of "+b.Parent)
	}
	if len(when) > 0 {
		fmt.Fprintf(&s, "%s\n", capitalize(strings.Join(when, " · ")))
	}
	if aging := taskAging(b, notices, now); aging != "" {
		fmt.Fprintf(&s, "%s\n", capitalize(aging))
	}
	if r := strings.TrimSpace(b.CloseReason); r != "" {
		fmt.Fprintf(&s, "\nClosed because: %s\n", r)
	}
	if d := strings.TrimSpace(b.Description); d != "" {
		fmt.Fprintf(&s, "\n%s\n", d)
	}
	if deps := nonEmptyDeps(b.Dependencies); len(deps) > 0 {
		var parts []string
		for _, dep := range deps {
			parts = append(parts, dependencyWords(dep))
		}
		fmt.Fprintf(&s, "\n%s\n", capitalize(strings.Join(parts, " · ")))
	}
	if len(notes) == 0 {
		notes = []noteSource{{Body: b.Notes}}
	}
	history := plainHistoryIn(notes, b.Status == StatusClosed)
	if len(history) == 0 {
		return s.String()
	}
	s.WriteString("\nHistory\n")
	timed := slices.ContainsFunc(history, func(e plainNote) bool { return !e.At.IsZero() })
	routine := 0
	for _, e := range history {
		if e.Routine {
			routine++
			continue
		}
		line := "  "
		if timed {
			line += fmt.Sprintf("%-17s", humanTime(e.At, now))
		}
		line += e.Text
		if e.Link != "" {
			line += " (" + e.Link + ")"
		}
		fmt.Fprintf(&s, "%s\n", line)
		// An open question shows its options where the operator is standing.
		// Everything else keeps its detail behind --full.
		if strings.HasPrefix(e.Text, "Needs you") && e.Detail != "" {
			indent := "      "
			if timed {
				indent = strings.Repeat(" ", 21)
			}
			for _, l := range strings.Split(e.Detail, "\n") {
				fmt.Fprintf(&s, "%s%s\n", indent, l)
			}
		}
	}
	if fullCmd != "" {
		what := "the detail behind each step"
		if routine > 0 {
			what = fmt.Sprintf("%d routine %s and %s", routine, plural(routine, "step"), what)
		}
		fmt.Fprintf(&s, "\n%s: %s\n", capitalize(what), fullCmd)
	}
	return s.String()
}

func dependencyWords(dep Dependency) string {
	switch dep.Type {
	case "blocks":
		return "waits on " + dep.DependsOn
	case "parent-child":
		return "part of " + dep.DependsOn
	case "discovered-from":
		return "found while doing " + dep.DependsOn
	case "":
		return "related to " + dep.DependsOn
	default:
		return strings.ReplaceAll(dep.Type, "-", " ") + " " + dep.DependsOn
	}
}

// questionSummaryWords is a live question's one line without its markers.
// The parsed question keeps a CRITICAL: line as its first line, because the
// hash binds to it; a row shouldn't shout it.
func questionSummaryWords(q NeedsMeQuestion) string {
	for _, l := range q.Lines {
		if strings.HasPrefix(l, "CRITICAL:") || isMarkerLine(l) {
			continue
		}
		head, _ := headline(strings.TrimSpace(strings.TrimPrefix(l, "QUESTION:")))
		if head != "" {
			return head
		}
	}
	return cleanHeadline(strings.TrimSpace(strings.TrimPrefix(q.Summary(), "CRITICAL:")))
}

// eventKindWords is an inbox or notification kind in words.
func eventKindWords(kind string) string {
	switch kind {
	case "AUTO", "auto":
		return "ran itself"
	case "needs_you", "needs_me":
		return "needs you"
	case "checks_failing":
		return "checks failing"
	case "checks_green":
		return "checks green"
	case "ready_for_review":
		return "ready for review"
	case "ready_to_merge":
		return "ready to merge"
	case "breaker_tripped":
		return "paused"
	case "worker_blocked", "prompt":
		return "approval"
	case "pr_merged":
		return "merged"
	default:
		return strings.ReplaceAll(kind, "_", " ")
	}
}
