package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// A needs_me question with enumerated options, written by a worker as one
// note at the tail of its bead:
//
//	QUESTION: Ship to all regions or one first? Recommendation: 2 — one
//	region first, because the new alerts are unproven.
//	OPTIONS:
//	1. All regions at once
//	2. One region first, then the rest
//	CLASS: 7 — production rollout
//
// The CLASS line may sit in the question lines instead of after the options,
// and a CRITICAL: line right before QUESTION: is part of the question.
// Anything else — a free-text question, a RUN: command, a block the thread
// has since written past — parses to nothing, and the bead behaves exactly
// as a needs_me bead always has. A parsed question is what approval taps
// mint one link per option from (tap.go): its hash binds each link to this
// question instance, as a prompt's hash binds a prompt tap.

type NeedsMeQuestion struct {
	// Lines are the question as written: the QUESTION line (its prefix
	// stripped) and any lines between it and OPTIONS, a CRITICAL line
	// first when the worker marked it so.
	Lines   []string
	Options []PromptOption
	// Class is the CLASS line's text after "CLASS:", "" when there is none;
	// ClassN its number, -1 when it carries none.
	Class  string
	ClassN int
	Hash   string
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

// isQuestionCloseLine is a note a decision record wrote when it closed
// without an answer (decisions.go): the question above it is history and is
// never read as live again. It is deliberately not an answer boundary: it
// settles a question, never a RUN: command, so hasPendingRun and every
// other reader of answer boundaries see exactly what they always did.
func isQuestionCloseLine(l string) bool {
	return strings.HasPrefix(l, "DECISION EXPIRED:") || strings.HasPrefix(l, "DECISION WITHDRAWN:")
}

// parseFreeTextNeedsMeQuestion reads a needs_me bead's live free-text question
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
		if isAnswerBoundaryLine(l) || isQuestionCloseLine(l) {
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
		start := qIdx
		if start > 0 && strings.HasPrefix(after[start-1], "CRITICAL:") {
			start--
		}
		for _, l := range after[start:] {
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
	hashLines := q.Lines
	if q.Class != "" {
		hashLines = append(append([]string{}, q.Lines...), "CLASS: "+q.Class)
	}
	q.Hash = promptHash(ApprovalPrompt{Lines: hashLines, Options: q.Options})
	return q, true
}

// parseTappableNeedsMeQuestion parses a needs_me bead's live question for
// approval taps: an OPTIONS block when present, otherwise a free-text question.
// RUN: beads never parse as tappable questions.
func parseTappableNeedsMeQuestion(notes string) (NeedsMeQuestion, bool) {
	if pendingCommand(notes) != "" {
		return NeedsMeQuestion{}, false
	}
	if q, ok := parseNeedsMeQuestion(notes); ok {
		return q, true
	}
	return parseFreeTextNeedsMeQuestion(notes)
}

// parseNeedsMeQuestion reads the question a needs_me bead's notes end with.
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
	if start > 0 && strings.HasPrefix(lines[start-1], "CRITICAL:") {
		q.Lines = append(q.Lines, lines[start-1])
	}
	for _, l := range lines[start:at] {
		if l == "" {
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
	hashLines := q.Lines
	if q.Class != "" {
		hashLines = append(append([]string{}, q.Lines...), "CLASS: "+q.Class)
	}
	q.Hash = promptHash(ApprovalPrompt{Lines: hashLines, Options: q.Options})
	return q, true
}

// parseClassLine reads "CLASS: 7 — production rollout": its text after the
// prefix and its number (-1 when it has none in range).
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

// isCritical reports whether q carries a CRITICAL: line, meaning only the user
// may answer it regardless of the autonomy dial.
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
	lines := noteLines(notes)
	base := 0
	for i, l := range lines {
		if isAnswerBoundaryLine(l) {
			base = i + 1
		}
	}
	for _, l := range lines[base:] {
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

// liveQuestion is the enumerated OPTIONS question of a thread: a needs_me bead
// whose notes end in the OPTIONS convention, not a RUN: command and not a
// worker already working again.
func liveQuestion(t Thread) (NeedsMeQuestion, bool) {
	if t.Bead.Status != StatusNeedsMe || answered(t) || runCommand(t) != "" {
		return NeedsMeQuestion{}, false
	}
	return parseNeedsMeQuestion(t.Bead.Notes)
}

// liveTapQuestion is any tappable question of a thread (with or without an
// OPTIONS block), excluding RUN: commands and workers already working again.
func liveTapQuestion(t Thread) (NeedsMeQuestion, bool) {
	if t.Bead.Status != StatusNeedsMe || answered(t) || runCommand(t) != "" {
		return NeedsMeQuestion{}, false
	}
	return parseTappableNeedsMeQuestion(t.Bead.Notes)
}

// beadQuestion re-reads a bead and its live question, the tap handler's
// view, record-first: the bead must still be needs_me and not waiting on a
// RUN: command, and its question is its open decision record (the question
// its notes ask is adopted when it has none), so notes written after a
// question neither take it away nor change its hash. The bead is read under
// the decision lock, so what is adopted is what it says now. A question
// past its deadline, or whose hash also named an earlier question on the
// bead, is not offered: a link minted from that hash could not say which
// one the operator read.
func beadQuestion(env promptEnv, id string) (Bead, NeedsMeQuestion, error) {
	if decisionStoreRemote() {
		return Bead{}, NeedsMeQuestion{}, errDecisionsElsewhere(id)
	}
	b, rec, err := liveQuestionRecord(env.show, id)
	if err != nil && b.ID == "" {
		return Bead{}, NeedsMeQuestion{}, err // the bead could not be read
	}
	if b.Status != StatusNeedsMe {
		return b, NeedsMeQuestion{}, fmt.Errorf("the question is gone: %s is %s, not needs_me", id, b.Status)
	}
	gone := fmt.Errorf("the question is gone: %s no longer has a live question", id)
	if pendingCommand(b.Notes) != "" {
		return b, NeedsMeQuestion{}, gone
	}
	if err != nil {
		// Reading must not depend on the store: without it the notes
		// still say what is asked. An answer claims the record, so
		// answering still fails closed.
		q, ok := parseTappableNeedsMeQuestion(b.Notes)
		if !ok {
			return b, NeedsMeQuestion{}, gone
		}
		return b, q, nil
	}
	if rec == nil || rec.State != decisionStateOpen {
		return b, NeedsMeQuestion{}, gone
	}
	if rec.expired(decisionNow()) {
		// Past its deadline it is not offered (no confirm page, no
		// links) even before the ticker expires it.
		return b, NeedsMeQuestion{}, decisionExpiredErr(*rec)
	}
	if recs, err := listDecisions(id); err != nil {
		return b, NeedsMeQuestion{}, err
	} else if legacyAmbiguous(recs, *rec) {
		return b, NeedsMeQuestion{}, ambiguousLegacyErr(*rec)
	}
	return b, rec.question(), nil
}

// questionWorker is a question bead's worker, nil when it has none running.
// A lookup failure reads as none: the answer is still the operator's to record, and
// the caller says the worker was not prompted.
func questionWorker(env promptEnv, b Bead) (string, *Agent) {
	host := beadHost(b)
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

func workerWorkingErr(r decisionRecord) error {
	return decisionErr(qmpErr(qmpWorkerWorking, map[string]any{"decision": r.ID, "bead": r.Bead}, "%s", errWorkerWorking.Error()))
}

// stdinTerminal reports whether stdin is a terminal, recorded (never
// enforced) on a CLI answer's attestation.
func stdinTerminal() *bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return nil
	}
	v := fi.Mode()&os.ModeCharDevice != 0
	return &v
}

// operatorAnswerActor stamps the operator's answer from the channel it
// arrived by: a tap from an allowed device is attested by that device; the
// board and the CLI are a local process saying it acts for the operator.
// It records evidence and decides nothing.
func operatorAnswerActor(cfg Config, via, by string) qmpActor {
	op := cfg.operatorName()
	if dev, ok := strings.CutPrefix(via, "tap (device "); ok {
		return qmpActor{Kind: qmpKindOperator, Name: op, Attestation: qmpAttestation{
			Level: qmpAttestDevice, Via: qmpViaTap, Device: strings.TrimSuffix(dev, ")"),
		}}
	}
	if via == "board" {
		return qmpLocalActor(cfg, decisionGetenv, cmp.Or(by, op), qmpViaBoard, nil)
	}
	return qmpLocalActor(cfg, decisionGetenv, cmp.Or(by, op), qmpViaCLI, stdinTerminal())
}

// answerOutcome is what an answer leaves for after the bead's lock: whom
// to prompt, with what, and what to say.
type answerOutcome struct {
	host   string
	agent  *Agent
	msg    string
	prompt string
}

// projectAnswer puts a just-claimed answer on the bead (projectAnswerSteps).
func projectAnswer(env promptEnv, r *decisionRecord, now time.Time) error {
	return projectAnswerSteps(decisionBeadEnv{show: env.show, note: env.note, setStatus: env.setStatus}, r, now)
}

// promptAnswered prompts the answered question's worker, or says why not.
func promptAnswered(env promptEnv, id string, out answerOutcome) (string, error) {
	switch a := out.agent; {
	case a == nil:
		return out.msg + notPrompted(env, id, "no worker is running"), nil
	case !agentReady(a):
		return out.msg + notPrompted(env, id, fmt.Sprintf("its worker is %s", a.Status)), nil
	case env.tell == nil:
		return out.msg + notPrompted(env, id, "this process cannot prompt it"), nil
	}
	if err := env.tell(out.host, out.agent, out.prompt); err != nil {
		return out.msg + notPrompted(env, id, "prompting it failed: "+err.Error()), nil
	}
	return out.msg + "; its worker has been prompted with the answer", nil
}

// answerNeedsMeVia records the operator's tap answer to a bead's question, mirroring
// what the coordinator does when the operator answers in the coordinator session: the
// answer goes on the bead as NEEDS_ME ANSWERED (by the operator, via naming how it
// arrived), the bead returns to in_progress, and the worker is prompted
// with the answer. The question is re-read first and must still be what
// expect names, and a worker that is working again refuses the tap — it may
// already have its answer another way, and typing into it either way would
// land mid-turn. A worker that is at rest is prompted; one that is blocked
// at a prompt, or gone, is not typed into — the answer stands on the bead
// and a follow-up note says it was not prompted.
func answerNeedsMeVia(env promptEnv, id, choice, expect, via string) (string, error) {
	return answerNeedsMeTextVia(env, id, choice, "", expect, via)
}

// answerNeedsMeTextVia records the operator's tap answer to a bead's needs_me question:
// an option alone, free text alone (choice == "" or tapChoiceFreeText), or an
// option with verbatim free text. Text is assumed already form-normalized and
// is recorded verbatim without trimming or paraphrasing.
func answerNeedsMeTextVia(env promptEnv, id, choice, text, expect, via string) (string, error) {
	return answerQuestionAsOperator(env, id, choice, text, expect, via, "")
}

// answerQuestionAsOperator is the operator's answer, on the record: under
// the bead's decision lock it re-reads the bead, resolves the decision
// expect names (dec-<id>@<rev>, or the current rev's 8-hex hash) and checks
// it in order (it exists and is open, at that rev, before its deadline),
// resolves the choice (an option id or its ordinal), refuses a working
// worker, claims the decision, and projects the answer exactly as today's
// note. choice is an option id or ordinal, or "" / tapChoiceFreeText for
// free text alone; by is the CLI's --by claim, "" for the tap and board.
func answerQuestionAsOperator(env promptEnv, id, choice, text, expect, via, by string) (string, error) {
	if expect == "" {
		return "", fmt.Errorf("--expect <dec-id@rev|hash> is required: read the question with `quartermaster decision show %s` or `quartermaster tap links %s` first", id, id)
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
	if decisionStoreRemote() {
		return "", errDecisionsElsewhere(id)
	}
	op := env.cfg.operatorName()
	actor := operatorAnswerActor(env.cfg, via, by)
	var out answerOutcome
	err := withDecisionLock(id, func() error {
		b, err := env.show(id)
		if err != nil {
			return err
		}
		now := decisionNow().UTC()
		r, err := resolveAnswerLocked(b, expect, now)
		if err != nil {
			return err
		}
		q := r.question()
		var o decisionOption
		if !freeTextOnly {
			if o, err = r.option(choice); err != nil {
				return err
			}
		}
		host, a := questionWorker(env, b)
		if a != nil && a.Status == "working" {
			return workerWorkingErr(*r)
		}
		var note string
		switch {
		case freeTextOnly:
			note = fmt.Sprintf("NEEDS_ME ANSWERED: free text to %s [%s] by %s via %s: %s", shortTitle(q.Summary(), 80), q.Hash, op, via, text)
			out.msg = fmt.Sprintf("answered %s: free text (%s); the bead is in_progress", id, shortTitle(text, 80))
			out.prompt = fmt.Sprintf("%s answered your needs_me question (via %s) with free text:\n%s\nThe question was: %s\nThe bead is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED. Carry on with that answer.", op, via, text, q.Summary())
		case text != "":
			note = fmt.Sprintf("NEEDS_ME ANSWERED: %d %s to %s [%s] by %s via %s: %s", o.N, shortTitle(o.Label, 60), shortTitle(q.Summary(), 80), q.Hash, op, via, text)
			out.msg = fmt.Sprintf("answered %s: %d %s (%s); the bead is in_progress", id, o.N, o.Label, shortTitle(text, 80))
			out.prompt = fmt.Sprintf("%s answered your needs_me question (via %s): %d. %s\nNote from %s:\n%s\nThe question was: %s\nThe bead is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED. Carry on with that answer.", op, via, o.N, o.Label, op, text, q.Summary())
		default:
			note = fmt.Sprintf("NEEDS_ME ANSWERED: %d %s to %s [%s] by %s via %s", o.N, shortTitle(o.Label, 60), shortTitle(q.Summary(), 80), q.Hash, op, via)
			out.msg = fmt.Sprintf("answered %s: %d %s; the bead is in_progress", id, o.N, o.Label)
			out.prompt = fmt.Sprintf("%s answered your needs_me question (via %s): %d. %s\nThe question was: %s\nThe bead is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED. Carry on with that choice.", op, via, o.N, o.Label, q.Summary())
		}
		ans := decisionAnswer{
			Rev: r.Rev, Option: o.ID, N: o.N, Label: o.Label, Text: text, By: actor, Via: via, At: now,
			LegacyHash: r.LegacyHash, Note: note, JournalText: note, JournalClass: -1, Prompt: out.prompt,
		}
		if _, _, err := claimDecisionLocked(r, ans); err != nil {
			return err
		}
		out.host, out.agent = host, a
		if err := projectAnswer(env, r, now); err != nil {
			return err
		}
		// Delivery, and the note saying it failed, happen under the
		// lock: no newer question can open between the answer and the
		// word about it.
		out.msg, _ = promptAnswered(env, id, out)
		return nil
	})
	if err != nil {
		return "", err
	}
	return out.msg, nil
}

// answerNeedsMeBy records an answer to a bead's structured needs_me question.
// When by is "" or identifies the operator, it preserves the human tap/board/CLI path verbatim.
// When by is another actor (such as "coordinator" or "inbox-runner"), it fails
// closed on non-structured questions, free-text-only answers, RUN: commands,
// CRITICAL: lines, missing CLASS or --class, classes above maxStanding (7), or
// classes above the bead's effective autonomy level (never lowering below the
// worker's stated CLASS), records both NEEDS_ME ANSWERED and AUTO notes,
// returns the bead to in_progress, journals the decision, and prompts the idle
// worker. Either way the question is its decision record: expect names it
// (dec-<id>@<rev>, or the current rev's hash), choice names an option by id
// or ordinal, and the answer claims the decision once.
func answerNeedsMeBy(env promptEnv, id, choice, text, expect, by, via, reason string, class int) (string, error) {
	if by == "" || env.cfg.isOperator(by) {
		return answerQuestionAsOperator(env, id, choice, text, expect, cmp.Or(via, "cli"), by)
	}
	if expect == "" {
		return "", fmt.Errorf("--expect <dec-id@rev|hash> is required: inspect the live question on %s first", id)
	}
	if choice == "" || choice == tapChoiceFreeText {
		return "", errors.New("autonomous answers require an enumerated option number, not free text")
	}
	if class < 0 || class > 9 {
		return "", errors.New("--class 0-9 is required when answering a needs_me question autonomously")
	}
	if decisionStoreRemote() {
		return "", errDecisionsElsewhere(id)
	}
	var out answerOutcome
	err := withDecisionLock(id, func() error {
		b, err := env.show(id)
		if err != nil {
			return err
		}
		if b.Status == StatusNeedsMe && hasPendingRun(b.Notes) {
			return fmt.Errorf("refusing to auto-answer %s: pending RUN: command requires the user", id)
		}
		now := decisionNow().UTC()
		r, err := resolveAnswerLocked(b, expect, now)
		if err != nil {
			return err
		}
		// The agent gate is today's, on the live notes: they must still
		// end in this question's structured block (a later note, an
		// escalation or anything ambiguous hides it from agents and
		// leaves it to the operator), and the record must agree.
		q, ok := parseNeedsMeQuestion(b.Notes)
		if !ok || len(r.Options) == 0 {
			return fmt.Errorf("refusing to auto-answer %s: no structured QUESTION/OPTIONS block", id)
		}
		if q.Hash != r.LegacyHash {
			return fmt.Errorf("the question changed: %s now asks [%s] %s (%s), not [%s]", id, q.Hash, q.Summary(), q.Choices(), r.LegacyHash)
		}
		if r.Critical || q.isCritical() {
			return fmt.Errorf("refusing to auto-answer %s: CRITICAL question requires the user", id)
		}
		if q.ClassN < 0 {
			return fmt.Errorf("refusing to auto-answer %s: question carries no CLASS line", id)
		}
		o, err := r.option(choice)
		if err != nil {
			return err
		}
		effectiveClass := max(class, q.ClassN)
		if effectiveClass > maxStanding {
			return fmt.Errorf("%w: answering %s (class %d) exceeds standing autonomy max %d; only the user may answer it", errNotAutonomous, id, effectiveClass, maxStanding)
		}
		if env.level == nil {
			return errors.New("cannot check autonomy level for needs_me answer")
		}
		lvl, why := env.level(id)
		prefix, err := env.cfg.allow(id, by, fmt.Sprintf("answering %d %s", o.N, shortTitle(o.Label, 40)), effectiveClass, lvl, why)
		if err != nil {
			return err
		}
		host, a := questionWorker(env, b)
		if a != nil && a.Status == "working" {
			return workerWorkingErr(*r)
		}
		via = cmp.Or(via, "cli")
		reasonText := strings.TrimSpace(reason)
		if reasonText == "" {
			reasonText = "verified against live evidence"
		}
		noteLine1 := fmt.Sprintf("NEEDS_ME ANSWERED: %d %s to %s [%s] by %s via %s", o.N, shortTitle(o.Label, 60), shortTitle(q.Summary(), 80), q.Hash, by, via)
		noteLine2 := fmt.Sprintf("%s answered %q: %d. %s — %s", prefix, shortTitle(q.Summary(), 80), o.N, shortTitle(o.Label, 60), reasonText)
		out.msg = fmt.Sprintf("answered %s autonomously (%s L%d C%d): %d %s; the bead is in_progress", id, by, lvl, effectiveClass, o.N, o.Label)
		out.prompt = fmt.Sprintf("%s answered your needs_me question within autonomy level %d (class %d, via %s): %d. %s\nReason: %s\nThe question was: %s\nThe bead is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED / AUTO. Carry on with that choice.", by, lvl, effectiveClass, via, o.N, o.Label, reasonText, q.Summary())
		actor := qmpLocalActor(env.cfg, decisionGetenv, by, qmpViaCLI, stdinTerminal())
		actor.Attestation.LevelChecked, actor.Attestation.ClassChecked, actor.Attestation.AutoNote = &lvl, &effectiveClass, prefix
		ans := decisionAnswer{
			Rev: r.Rev, Option: o.ID, N: o.N, Label: o.Label, By: actor, Via: via, At: now, LegacyHash: r.LegacyHash,
			Note: noteLine1 + "\n" + noteLine2, JournalText: noteLine1, JournalClass: effectiveClass, Prompt: out.prompt,
		}
		if _, _, err := claimDecisionLocked(r, ans); err != nil {
			return err
		}
		out.host, out.agent = host, a
		if err := projectAnswer(env, r, now); err != nil {
			return err
		}
		// Delivery, and the note saying it failed, happen under the
		// lock: no newer question can open between the answer and the
		// word about it.
		out.msg, _ = promptAnswered(env, id, out)
		return nil
	})
	if err != nil {
		return "", err
	}
	return out.msg, nil
}

// notPrompted leaves the follow-up note for an answer whose worker could
// not be prompted, and is the tail of the tap's result saying so.
func notPrompted(env promptEnv, id, why string) string {
	_ = env.note(id, "the tap answer above was recorded but the worker was not prompted ("+why+"); prompt it with the answer")
	return "; its worker was not prompted (" + why + ") — the answer is on the bead"
}
