package main

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// A needs_me question with enumerated options, written by a worker as one
// note at the tail of its task:
//
//	QUESTION: Ship to all regions or one first? Recommendation: 2 — one
//	region first, because the new alerts are unproven.
//	OPTIONS:
//	1. All regions at once
//	2. One region first, then the rest
//	STOP: production delete
//
// The STOP line is there only when the step crosses a stop line
// (docs/design/task-authority.md), and it may sit in the question lines
// instead of after the options. A legacy CLASS line from the dial era
// parses the same way, and a class of 8 or 9 reads as a stop line, so a
// question parked under the dial does not become routine.
// and a CRITICAL: line right before QUESTION: is part of the question.
// Anything else — a free-text question, a RUN: command, a block the thread
// has since written past — parses to nothing, and the task behaves exactly
// as a needs_me task always has. A parsed question is what approval taps
// mint one link per option from (tap.go): its hash binds each link to this
// question instance, as a prompt's hash binds a prompt tap.

type NeedsMeQuestion struct {
	// Lines are the question as written: the QUESTION line (its prefix
	// stripped) and any lines between it and OPTIONS, a CRITICAL line
	// first when the worker marked it so.
	Lines   []string
	Options []PromptOption
	// Stop is the STOP line's text: which stop line the step crosses, ""
	// for a routine question.
	Stop string
	// Class is a legacy CLASS line's text after "CLASS:", "" when there is
	// none; ClassN its number, -1 when it carries none. New questions
	// carry no class.
	Class  string
	ClassN int
	Hash   string
}

// The requirement is mirrored into the live question, not inferred from an
// optional card file or browser field. Its distinct hash namespace prevents
// any legacy, device-only token from matching this revision on final reread.
const tapPasskeyRevisionLine = "Tap passkey revision:"
const tapPasskeyHashPrefix = "pk1-"

var errCardPasskeyRequired = errors.New("this card requires a fresh passkey for this answer; confirm the choice on its HTTPS tap page")

// Apply at the live answer boundary, regardless of transport or actor. The
// proof is process-local and comes only from a verified single-use challenge.
func (q NeedsMeQuestion) checkAnswerProof(id, choice, text string, proof *verifiedTapApproval) error {
	if !q.requiresPasskey() {
		return nil
	}
	if proof == nil || proof.signer.ID == "" {
		return errCardPasskeyRequired
	}
	t := proof.target
	if !t.passkeyCard() || t.Task != id || t.Ref != q.Hash || t.Action != choice || t.TextHash != sha256HexIfNonEmpty(text) {
		return errCardPasskeyRequired
	}
	return nil
}

// Only the dedicated line immediately AFTER QUESTION: can mark a card.
var tapPasskeyRevisionRE = regexp.MustCompile("^" + regexp.QuoteMeta(tapPasskeyRevisionLine) + " [0-9a-f]{32}$")

func (q NeedsMeQuestion) requiresPasskey() bool {
	return strings.HasPrefix(q.Hash, tapPasskeyHashPrefix)
}

func (q NeedsMeQuestion) tapHash(rawLines []string, questionIndex int) string {
	if questionIndex >= 0 && questionIndex+1 < len(rawLines) && tapPasskeyRevisionRE.MatchString(rawLines[questionIndex+1]) {
		return tapPasskeyHashPrefix + sha256HexString(q.String())
	}
	hashLines := q.Lines
	if q.Stop != "" || q.Class != "" {
		hashLines = append([]string{}, q.Lines...)
		if q.Stop != "" {
			hashLines = append(hashLines, "STOP: "+q.Stop)
		}
		if q.Class != "" {
			hashLines = append(hashLines, "CLASS: "+q.Class)
		}
	}
	return promptHash(ApprovalPrompt{Lines: hashLines, Options: q.Options})
}

var (
	questionOptionRe         = regexp.MustCompile(`^(\d+)\.\s+(.*)$`)
	questionClassRe          = regexp.MustCompile(`^CLASS:\s*(\d)\b`)
	questionRecommendationRe = regexp.MustCompile(`(?i)\bRecommendation:\s*(?:option\s+|#|[*` + "`" + `]+)*(\d+)\b`)
)

// maxQuestionOptions bounds a tappable question: more reads as a numbered
// list in prose, not a decision.
const maxQuestionOptions = 9

// tapChoiceFreeText is the Choice claim on a free-text question tap token,
// and the form choice value that submits free text without picking an option.
const tapChoiceFreeText = "text"

// tapMaxFreeTextRunes caps free-text tap answers (counted in runes), enforced
// before the nonce is spent.
const tapMaxFreeTextRunes = 2000

// normalizeTapFreeText canonicalizes browser form CRLF line endings and strips
// at most one trailing newline added by form submission, preserving everything
// else verbatim.
func normalizeTapFreeText(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	return strings.TrimSuffix(s, "\n")
}

func isAnswerBoundaryLine(l string) bool {
	for _, prefix := range []string{
		"NEEDS_ME ANSWERED:",
		"PROMPT ANSWERED:",
		"the tap answer above was recorded",
		"RAN:",
		"DONE:",
		"JOB CANCELED",
		"WORKFLOW CANCELED",
		"WORKFLOW APPROVED",
	} {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	if l == resumeNote {
		return true
	}
	if strings.HasPrefix(l, "AUTO:") && strings.Contains(l, "] answered ") {
		return true
	}
	return false
}

// parseFreeTextNeedsMeQuestion reads a needs_me task's live free-text question
// when it has no valid OPTIONS block. RUN: commands, empty notes, and notes
// already answered return false. The hash is taken over the question lines
// (and CLASS when present) with an empty option set.
func parseFreeTextNeedsMeQuestion(notes string) (NeedsMeQuestion, bool) {
	if pendingCommand(notes) != "" {
		return NeedsMeQuestion{}, false
	}
	lines := noteLines(notes)
	if len(lines) == 0 {
		return NeedsMeQuestion{}, false
	}
	base := 0
	for i, l := range lines {
		if isAnswerBoundaryLine(l) {
			base = i + 1
		}
	}
	after := lines[base:]
	if len(after) == 0 {
		return NeedsMeQuestion{}, false
	}

	var q NeedsMeQuestion
	q.ClassN = -1

	qIdx := -1
	for j := len(after) - 1; j >= 0; j-- {
		if strings.HasPrefix(after[j], "QUESTION:") {
			qIdx = j
			break
		}
	}
	if qIdx >= 0 {
		q.questionPrelude(after, qIdx) // markers above the question count too
		start := qIdx
		for _, l := range after[start:] {
			if stop, ok := parseStopLine(l); ok {
				if q.Stop == "" {
					q.Stop = stop
				}
				continue
			}
			if class, n, ok := parseClassLine(l); ok {
				if q.Class == "" {
					q.Class, q.ClassN = class, n
				}
				continue
			}
			if isBookkeepingNote(l) {
				continue
			}
			if text := strings.TrimSpace(strings.TrimPrefix(l, "QUESTION:")); text != "" {
				q.Lines = append(q.Lines, text)
			}
		}
	} else {
		var meaningful []string
		for _, l := range after {
			if !isBookkeepingNote(l) {
				meaningful = append(meaningful, l)
			}
		}
		if len(meaningful) == 0 {
			return NeedsMeQuestion{}, false
		}
		n := waitingNotes(meaningful)
		start := len(meaningful) - n
		if start > 0 && strings.HasPrefix(meaningful[start-1], "CRITICAL:") {
			start--
		}
		for _, l := range meaningful[start:] {
			if stop, ok := parseStopLine(l); ok {
				if q.Stop == "" {
					q.Stop = stop
				}
				continue
			}
			if class, cn, ok := parseClassLine(l); ok {
				if q.Class == "" {
					q.Class, q.ClassN = class, cn
				}
				continue
			}
			q.Lines = append(q.Lines, l)
		}
	}
	if len(q.Lines) == 0 {
		return NeedsMeQuestion{}, false
	}
	q.Hash = q.tapHash(after, qIdx)
	return q, true
}

// parseTappableNeedsMeQuestion parses a needs_me task's live question for
// approval taps: an OPTIONS block when present, otherwise a free-text question.
// RUN: tasks never parse as tappable questions.
func parseTappableNeedsMeQuestion(notes string) (NeedsMeQuestion, bool) {
	if pendingCommand(notes) != "" {
		return NeedsMeQuestion{}, false
	}
	if q, ok := parseNeedsMeQuestion(notes); ok {
		return q, true
	}
	return parseFreeTextNeedsMeQuestion(notes)
}

// questionPrelude absorbs marker lines written right above a question —
// "STOP: money" or a dial-era "CLASS: 9 — settings" — so a question parked
// that way doesn't read as routine. Only the unbroken run of markers (and a
// CRITICAL: among them, which the caller keeps as a line) counts; anything
// earlier is an older note.
func (q *NeedsMeQuestion) questionPrelude(lines []string, start int) int {
	for start > 0 {
		l := lines[start-1]
		if stop, ok := parseStopLine(l); ok {
			if q.Stop == "" {
				q.Stop = stop
			}
		} else if class, n, ok := parseClassLine(l); ok {
			if q.Class == "" {
				q.Class, q.ClassN = class, n
			}
		} else if strings.HasPrefix(l, "CRITICAL:") && !slices.Contains(q.Lines, l) {
			q.Lines = append([]string{l}, q.Lines...)
		} else {
			break
		}
		start--
	}
	return start
}

// parseNeedsMeQuestion reads the question a needs_me task's notes end with.
// Only the last OPTIONS block can be live, and only while nothing but an
// optional CLASS line follows it: a later note — an answer included — is
// the thread moving on, and the block is history.
func parseNeedsMeQuestion(notes string) (NeedsMeQuestion, bool) {
	var lines []string
	for _, l := range strings.Split(notes, "\n") {
		lines = append(lines, strings.TrimSpace(l))
	}
	at := -1
	for i, l := range lines {
		if l == "OPTIONS:" {
			at = i
		}
	}
	if at < 0 {
		return NeedsMeQuestion{}, false
	}
	var q NeedsMeQuestion
	q.ClassN = -1
	i := at + 1
	for i < len(lines) {
		if lines[i] == "" {
			i++
			continue
		}
		m := questionOptionRe.FindStringSubmatch(lines[i])
		if m == nil {
			break
		}
		n, err := strconv.Atoi(m[1])
		if err != nil || n != len(q.Options)+1 || strings.TrimSpace(m[2]) == "" {
			return NeedsMeQuestion{}, false
		}
		q.Options = append(q.Options, PromptOption{Number: n, Label: strings.TrimSpace(m[2])})
		i++
	}
	if len(q.Options) < 2 || len(q.Options) > maxQuestionOptions {
		return NeedsMeQuestion{}, false
	}
	// After the options: at most a CLASS line, plus trailing non-answer
	// housekeeping notes (e.g. AUTO: handoff, likely_stale rejected).
	for ; i < len(lines); i++ {
		l := lines[i]
		if l == "" {
			continue
		}
		if stop, ok := parseStopLine(l); ok && q.Stop == "" {
			q.Stop = stop
			continue
		}
		if class, n, ok := parseClassLine(l); ok && q.Class == "" {
			q.Class, q.ClassN = class, n
			continue
		}
		if isNonAnswerHousekeepingNote(l) {
			continue
		}
		return NeedsMeQuestion{}, false
	}
	// The question: the last QUESTION: line above the block, everything
	// between it and OPTIONS, and a CRITICAL: line right before it.
	start := -1
	for j := at - 1; j >= 0; j-- {
		if strings.HasPrefix(lines[j], "QUESTION:") {
			start = j
			break
		}
	}
	if start < 0 {
		return NeedsMeQuestion{}, false
	}
	q.questionPrelude(lines, start)
	for _, l := range lines[start:at] {
		if l == "" {
			continue
		}
		if stop, ok := parseStopLine(l); ok {
			if q.Stop == "" {
				q.Stop = stop
			}
			continue
		}
		if class, n, ok := parseClassLine(l); ok {
			if q.Class == "" {
				q.Class, q.ClassN = class, n
			}
			continue
		}
		if text := strings.TrimSpace(strings.TrimPrefix(l, "QUESTION:")); text != "" {
			q.Lines = append(q.Lines, text)
		}
	}
	if len(q.Lines) == 0 {
		return NeedsMeQuestion{}, false
	}
	q.Hash = q.tapHash(lines[:at], start)
	return q, true
}

// parseStopLine reads "STOP: production delete".
func parseStopLine(l string) (string, bool) {
	text, ok := strings.CutPrefix(l, "STOP:")
	if !ok {
		return "", false
	}
	if text = strings.TrimSpace(text); text == "" {
		text = "something only the operator decides"
	}
	return text, true
}

// declaredStop is the stop line the worker marked, or the one a legacy
// class of 8 or 9 stands for. "" is a routine question as written.
func (q NeedsMeQuestion) declaredStop() string {
	if q.Stop != "" {
		return q.Stop
	}
	if q.ClassN >= 8 {
		if q.Class != "" {
			return q.Class
		}
		return "something only the operator decides"
	}
	return ""
}

// stopReason is why only the operator answers q: its declared stop line, or
// the one its text trips on the conservative screen (stopLineIn). The
// screen covers the question and its options, because the chosen option is
// what would run.
func (q NeedsMeQuestion) stopReason() string {
	if stop := q.declaredStop(); stop != "" {
		return stop
	}
	parts := append([]string{}, q.Lines...)
	for _, o := range q.Options {
		parts = append(parts, o.Label)
	}
	return stopLineIn(strings.Join(parts, "\n"))
}

// parseClassLine reads a legacy "CLASS: 7 — production rollout": its text
// after the prefix and its number (-1 when it has none in range).
func parseClassLine(l string) (string, int, bool) {
	text, ok := strings.CutPrefix(l, "CLASS:")
	if !ok {
		return "", -1, false
	}
	text = strings.TrimSpace(text)
	n := -1
	if m := questionClassRe.FindStringSubmatch(l); m != nil {
		n, _ = strconv.Atoi(m[1])
	}
	return text, n, true
}

// recommendation extracts the recommended option number from q.Lines when
// one is stated ("Recommendation: 2 — ...") and names one of q.Options.
func (q NeedsMeQuestion) recommendation() *int {
	for _, l := range q.Lines {
		m := questionRecommendationRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err == nil && n >= 1 && n <= len(q.Options) {
			return &n
		}
	}
	return nil
}

// isCritical reports whether q carries a CRITICAL: line, meaning only the
// operator may answer it.
func (q NeedsMeQuestion) isCritical() bool {
	for _, l := range q.Lines {
		if strings.HasPrefix(strings.TrimSpace(l), "CRITICAL:") {
			return true
		}
	}
	return false
}

// hasPendingRun reports whether notes contain an unanswered RUN: command,
// either as a trailing RUN: note (pendingCommand) or anywhere after the last
// answer boundary (e.g. a RUN: line paired with a QUESTION:/OPTIONS: block).
func hasPendingRun(notes string) bool {
	if pendingCommand(notes) != "" {
		return true
	}
	lines, _ := legacyRunWindow(notes)
	for _, l := range lines {
		if strings.HasPrefix(l, "RUN:") {
			return true
		}
	}
	return false
}

// Summary is the question in one line: its first line, critical or not.
func (q NeedsMeQuestion) Summary() string {
	if len(q.Lines) == 0 {
		return "a question"
	}
	return shortTitle(q.Lines[0], 100)
}

// Choices lists the options in one line: 1 All at once · 2 One first.
func (q NeedsMeQuestion) Choices() string {
	return ApprovalPrompt{Options: q.Options}.Choices()
}

// String is the question as the tap links command prints it.
func (q NeedsMeQuestion) String() string {
	var s strings.Builder
	for _, l := range q.Lines {
		s.WriteString(l + "\n")
	}
	if len(q.Options) > 0 {
		s.WriteString("OPTIONS:\n")
		for _, o := range q.Options {
			fmt.Fprintf(&s, "%d. %s\n", o.Number, o.Label)
		}
	}
	if q.Stop != "" {
		fmt.Fprintf(&s, "STOP: %s\n", q.Stop)
	}
	if q.Class != "" {
		fmt.Fprintf(&s, "CLASS: %s\n", q.Class)
	}
	return s.String()
}

// choose resolves a tap's choice — always an option number — to its option.
func (q NeedsMeQuestion) choose(choice string) (PromptOption, error) {
	n, err := strconv.Atoi(choice)
	if err != nil || n < 1 || n > len(q.Options) {
		if len(q.Options) == 0 {
			return PromptOption{}, fmt.Errorf("no option %s; this question has no options (use free text)", choice)
		}
		return PromptOption{}, fmt.Errorf("no option %s; the question has %d (%s)", choice, len(q.Options), q.Choices())
	}
	return q.Options[n-1], nil
}

// liveQuestion is the enumerated OPTIONS question of a thread: a needs_me task
// whose notes end in the OPTIONS convention, not a RUN: command and not a
// worker already working again.
func liveQuestion(t Thread) (NeedsMeQuestion, bool) {
	if t.Task.Status != StatusNeedsMe || answered(t) || hasPendingRun(t.Task.Notes) {
		return NeedsMeQuestion{}, false
	}
	return parseNeedsMeQuestion(t.Task.Notes)
}

// liveTapQuestion is any tappable question of a thread (with or without an
// OPTIONS block), excluding RUN: commands and workers already working again.
func liveTapQuestion(t Thread) (NeedsMeQuestion, bool) {
	if t.Task.Status != StatusNeedsMe || answered(t) || hasPendingRun(t.Task.Notes) {
		return NeedsMeQuestion{}, false
	}
	return parseTappableNeedsMeQuestion(t.Task.Notes)
}

// taskQuestion re-reads a task and its live question, the tap handler's
// view: the task must still be needs_me and still end in the same question
// a link was minted for (with or without OPTIONS; never RUN:).
func taskQuestion(env promptEnv, id string) (Task, NeedsMeQuestion, error) {
	return readTaskQuestion(env, id, nil)
}

func readTaskQuestion(env promptEnv, id string, project func(string) string) (Task, NeedsMeQuestion, error) {
	b, err := env.show(id)
	if err != nil {
		return Task{}, NeedsMeQuestion{}, err
	}
	if b.Status != StatusNeedsMe {
		return b, NeedsMeQuestion{}, fmt.Errorf("the question is gone: %s is %s, not needs_me", id, b.Status)
	}
	if hasPendingRun(b.Notes) {
		return b, NeedsMeQuestion{}, qmpErr(qmpPendingObligation, map[string]any{
			taskKey:             id,
			"receipt_count":     0,
			"effect_admissions": 0,
		}, "cannot confirm question on %s while a same-task RUN: obligation is pending; zero receipts committed", id)
	}
	notes := b.Notes
	if project != nil {
		notes = project(notes)
	}
	q, ok := parseTappableNeedsMeQuestion(notes)
	if !ok {
		return b, NeedsMeQuestion{}, fmt.Errorf("the question is gone: %s no longer has a live question", id)
	}
	return b, q, nil
}

// questionWorker is a question task's worker, nil when it has none running.
// A lookup failure reads as none: the answer is still the operator's to record, and
// the caller says the worker was not prompted.
func questionWorker(env promptEnv, b Task) (string, *Agent) {
	host := taskHost(b)
	if host == "" {
		host = localHost
	}
	a, err := env.agent(host, agentName(b.ID))
	if err != nil {
		return host, nil
	}
	return host, a
}

var errWorkerWorking = errors.New("the worker is working again; it may already have its answer")

// answerNeedsMeVia records the operator's tap answer to a task's question, mirroring
// what the coordinator does when the operator answers in the coordinator session: the
// answer goes on the task as NEEDS_ME ANSWERED (by the operator, via naming how it
// arrived), the task returns to in_progress, and the worker is prompted
// with the answer. The question is re-read first and must still hash to
// expect, and a worker that is working again refuses the tap — it may
// already have its answer another way, and typing into it either way would
// land mid-turn. A worker that is at rest is prompted; one that is blocked
// at a prompt, or gone, is not typed into — the answer stands on the task
// and a follow-up note says it was not prompted.
func answerNeedsMeVia(env promptEnv, id, choice, expect, via string) (string, error) {
	return answerNeedsMeTextVia(env, id, choice, "", expect, via)
}

// answerNeedsMeTextVia records the operator's tap answer to a task's needs_me question:
// an option alone, free text alone (choice == "" or tapChoiceFreeText), or an
// option with verbatim free text. Text is assumed already form-normalized and
// is recorded verbatim without trimming or paraphrasing.
func answerNeedsMeTextVia(env promptEnv, id, choice, text, expect, via string) (string, error) {
	return answerNeedsMeText(env, id, choice, text, expect, via, nil)
}

func answerNeedsMeText(env promptEnv, id, choice, text, expect, via string, project func(string) string) (string, error) {
	return recordNeedsMeAnswer(env, id, choice, text, expect, via, project, nil)
}

func recordNeedsMeAnswer(env promptEnv, id, choice, text, expect, via string, project func(string) string, proof *verifiedTapApproval) (string, error) {
	if expect == "" {
		return "", fmt.Errorf("--expect <hash> is required: read the question with `quartermaster tap links %s` first", id)
	}
	if n := utf8.RuneCountInString(text); n > tapMaxFreeTextRunes {
		return "", fmt.Errorf("free-text answer is %d characters, over the %d-character limit", n, tapMaxFreeTextRunes)
	}
	freeTextOnly := choice == "" || choice == tapChoiceFreeText
	if freeTextOnly {
		if strings.TrimSpace(text) == "" {
			return "", errors.New("free-text answer cannot be empty")
		}
	} else if strings.TrimSpace(text) == "" {
		text = ""
	}
	b, q, err := readTaskQuestion(env, id, project)
	if err != nil {
		return "", err
	}
	if q.Hash != expect {
		if len(q.Options) > 0 {
			return "", fmt.Errorf("the question changed: %s now asks [%s] %s (%s), not [%s]", id, q.Hash, q.Summary(), q.Choices(), expect)
		}
		return "", fmt.Errorf("the question changed: %s now asks [%s] %s, not [%s]", id, q.Hash, q.Summary(), expect)
	}
	if err := q.checkAnswerProof(id, choice, text, proof); err != nil {
		return "", err
	}
	var o PromptOption
	if !freeTextOnly {
		o, err = q.choose(choice)
		if err != nil {
			return "", err
		}
	}
	host, a := questionWorker(env, b)
	if a != nil && a.Status == "working" {
		return "", errWorkerWorking
	}
	op := env.cfg.operatorName()
	var note, msg, prompt string
	switch {
	case freeTextOnly:
		note = fmt.Sprintf("NEEDS_ME ANSWERED: free text to %s [%s] by %s via %s: %s", shortTitle(q.Summary(), 80), q.Hash, op, via, text)
		msg = fmt.Sprintf("answered %s: free text (%s)", id, shortTitle(text, 80))
		prompt = fmt.Sprintf("%s answered your needs_me question (via %s) with free text:\n%s\nThe question was: %s\nThe task is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED. Carry on with that answer.", op, via, text, q.Summary())
	case text != "":
		note = fmt.Sprintf("NEEDS_ME ANSWERED: %d %s to %s [%s] by %s via %s: %s", o.Number, shortTitle(o.Label, 60), shortTitle(q.Summary(), 80), q.Hash, op, via, text)
		msg = fmt.Sprintf("answered %s: %d %s (%s)", id, o.Number, o.Label, shortTitle(text, 80))
		prompt = fmt.Sprintf("%s answered your needs_me question (via %s): %d. %s\nNote from %s:\n%s\nThe question was: %s\nThe task is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED. Carry on with that answer.", op, via, o.Number, o.Label, op, text, q.Summary())
	default:
		note = fmt.Sprintf("NEEDS_ME ANSWERED: %d %s to %s [%s] by %s via %s", o.Number, shortTitle(o.Label, 60), shortTitle(q.Summary(), 80), q.Hash, op, via)
		msg = fmt.Sprintf("answered %s: %d %s", id, o.Number, o.Label)
		prompt = fmt.Sprintf("%s answered your needs_me question (via %s): %d. %s\nThe question was: %s\nThe task is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED. Carry on with that choice.", op, via, o.Number, o.Label, q.Summary())
	}
	warning, err := env.recordQuestion(b, note, journalRecord{At: time.Now(), Class: -1, Text: note})
	if err != nil {
		return "", err
	}
	answer := "free text"
	if !freeTextOnly {
		answer = fmt.Sprintf("%d %s", o.Number, o.Label)
	}
	noteDecisionAnswered(decisionOutcome{Kind: questionDecisionKind(q), Task: id, Subject: q.Hash, Question: strings.Join(q.Lines, " "), Answer: answer, Reason: text, By: op, Via: via})
	if warning != "" {
		return msg + " [" + q.Hash + "]; " + warning, nil
	}
	msg += "; the task is in_progress"
	switch {
	case a == nil:
		return msg + notPrompted(env, id, "no worker is running"), nil
	case !agentReady(a):
		return msg + notPrompted(env, id, fmt.Sprintf("its worker is %s", a.Status)), nil
	case env.tell == nil:
		return msg + notPrompted(env, id, "this process cannot prompt it"), nil
	}
	if err := env.tell(host, a, prompt); err != nil {
		return msg + notPrompted(env, id, "prompting it failed: "+err.Error()), nil
	}
	return msg + "; its worker has been prompted with the answer", nil
}

// answerNeedsMeBy records an answer to a task's structured needs_me question.
// When by is "" or identifies the operator, it preserves the human tap/board/CLI path verbatim.
// Anyone else answers a routine question only: it refuses an unstructured
// question, a free-text answer, a pending RUN: command, a CRITICAL: line, a
// declared stop line, a passkey card, and a tripped circuit breaker. The
// coordinator answering here has read the evidence, so the conservative text
// screen is not applied on top of its judgment; the unattended paths
// (evaluateNeedsMeGate) do apply it.
func answerNeedsMeBy(env promptEnv, id, choice, text, expect, by, via, reason string) (string, error) {
	if by == "" || env.cfg.isOperator(by) {
		return answerNeedsMeTextVia(env, id, choice, text, expect, cmp.Or(via, "cli"))
	}
	if expect == "" {
		return "", fmt.Errorf("--expect <hash> is required: inspect the live question on %s first", id)
	}
	if choice == "" || choice == tapChoiceFreeText {
		return "", errors.New("autonomous answers require an enumerated option number, not free text")
	}
	b, err := env.show(id)
	if err != nil {
		return "", err
	}
	if b.Status != StatusNeedsMe {
		return "", fmt.Errorf("the question is gone: %s is %s, not needs_me", id, b.Status)
	}
	if hasPendingRun(b.Notes) {
		return "", fmt.Errorf("refusing to auto-answer %s: pending RUN: command requires the user", id)
	}
	q, ok := parseNeedsMeQuestion(b.Notes)
	if !ok {
		return "", fmt.Errorf("refusing to auto-answer %s: no structured QUESTION/OPTIONS block", id)
	}
	if q.Hash != expect {
		return "", fmt.Errorf("the question changed: %s now asks [%s] %s (%s), not [%s]", id, q.Hash, q.Summary(), q.Choices(), expect)
	}
	if err := q.checkAnswerProof(id, choice, text, nil); err != nil {
		return "", err
	}
	if q.isCritical() {
		return "", fmt.Errorf("refusing to auto-answer %s: CRITICAL question requires the user", id)
	}
	if stop := q.declaredStop(); stop != "" {
		return "", fmt.Errorf("refusing to auto-answer %s: %s needs %s", id, stop, env.cfg.operatorName())
	}
	if br, tripped := breakerFor(id); tripped {
		return "", fmt.Errorf("%w: automated steps on %s are paused (%s)", errBreaker, id, br.Reason)
	}
	o, err := q.choose(choice)
	if err != nil {
		return "", err
	}
	prefix := autoPrefix(by)
	host, a := questionWorker(env, b)
	if a != nil && a.Status == "working" {
		return "", errWorkerWorking
	}
	via = cmp.Or(via, "cli")
	reasonText := strings.TrimSpace(reason)
	if reasonText == "" {
		reasonText = "verified against live evidence"
	}
	noteLine1 := fmt.Sprintf("NEEDS_ME ANSWERED: %d %s to %s [%s] by %s via %s", o.Number, shortTitle(o.Label, 60), shortTitle(q.Summary(), 80), q.Hash, by, via)
	noteLine2 := fmt.Sprintf("%s answered %q: %d. %s — %s", prefix, shortTitle(q.Summary(), 80), o.Number, shortTitle(o.Label, 60), reasonText)
	note := noteLine1 + "\n" + noteLine2
	warning, err := env.recordQuestion(b, note, journalRecord{At: time.Now(), Class: -1, Text: noteLine1})
	if err != nil {
		return "", err
	}
	noteDecisionAnswered(decisionOutcome{Kind: questionDecisionKind(q), Task: id, Subject: q.Hash, Question: strings.Join(q.Lines, " "), Answer: fmt.Sprintf("%d %s", o.Number, o.Label), Reason: reasonText, By: by, Via: via})
	msg := fmt.Sprintf("answered %s for %s: %d %s", id, env.cfg.operatorName(), o.Number, o.Label)
	if warning != "" {
		return msg + " [" + q.Hash + "]; " + warning, nil
	}
	msg += "; the task is in_progress"
	prompt := fmt.Sprintf("%s answered your needs_me question (via %s): %d. %s\nReason: %s\nThe question was: %s\nThe task is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED / AUTO. Carry on with that choice.", by, via, o.Number, o.Label, reasonText, q.Summary())
	switch {
	case a == nil:
		return msg + notPrompted(env, id, "no worker is running"), nil
	case !agentReady(a):
		return msg + notPrompted(env, id, fmt.Sprintf("its worker is %s", a.Status)), nil
	case env.tell == nil:
		return msg + notPrompted(env, id, "this process cannot prompt it"), nil
	}
	if err := env.tell(host, a, prompt); err != nil {
		return msg + notPrompted(env, id, "prompting it failed: "+err.Error()), nil
	}
	return msg + "; its worker has been prompted with the answer", nil
}

// notPrompted leaves the follow-up note for an answer whose worker could
// not be prompted, and is the tail of the tap's result saying so.
func notPrompted(env promptEnv, id, why string) string {
	_ = env.note(id, "the tap answer above was recorded but the worker was not prompted ("+why+"); prompt it with the answer")
	return "; its worker was not prompted (" + why + ") — the answer is on the task"
}
