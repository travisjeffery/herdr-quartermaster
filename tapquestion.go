package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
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

// The requirement is mirrored into the live question, not inferred from an
// optional card file or browser field. Its distinct hash namespace prevents
// any legacy, device-only token from matching this revision on final reread.
const tapPasskeyRevisionLine = "Tap passkey revision:"
const tapPasskeyHashPrefix = "pk1-"

var errCardPasskeyRequired = errors.New("this card requires a fresh passkey for this answer; confirm the choice on its HTTPS tap page")

// Apply at the live answer boundary, regardless of transport or actor. The
// proof is process-local and comes only from a verified single-use challenge.
func (q NeedsMeQuestion) checkAnswerProof(id, choice, text string, proof *verifiedTapApproval) error {
	if !strings.HasPrefix(q.Hash, tapPasskeyHashPrefix) {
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

func (q NeedsMeQuestion) tapHash() string {
	for _, line := range q.Lines {
		if strings.HasPrefix(line, tapPasskeyRevisionLine) {
			return tapPasskeyHashPrefix + sha256HexString(q.String())
		}
	}
	hashLines := q.Lines
	if q.Class != "" {
		hashLines = append(append([]string{}, q.Lines...), "CLASS: "+q.Class)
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
	q.Hash = q.tapHash()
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
	q.Hash = q.tapHash()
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
	if t.Bead.Status != StatusNeedsMe || answered(t) || hasPendingRun(t.Bead.Notes) {
		return NeedsMeQuestion{}, false
	}
	return parseNeedsMeQuestion(t.Bead.Notes)
}

// liveTapQuestion is any tappable question of a thread (with or without an
// OPTIONS block), excluding RUN: commands and workers already working again.
func liveTapQuestion(t Thread) (NeedsMeQuestion, bool) {
	if t.Bead.Status != StatusNeedsMe || answered(t) || hasPendingRun(t.Bead.Notes) {
		return NeedsMeQuestion{}, false
	}
	return parseTappableNeedsMeQuestion(t.Bead.Notes)
}

// beadQuestion re-reads a bead and its live question, the tap handler's
// view: the bead must still be needs_me and still end in the same question
// a link was minted for (with or without OPTIONS; never RUN:).
func beadQuestion(env promptEnv, id string) (Bead, NeedsMeQuestion, error) {
	return readBeadQuestion(env, id, nil)
}

func readBeadQuestion(env promptEnv, id string, project func(string) string) (Bead, NeedsMeQuestion, error) {
	b, err := env.show(id)
	if err != nil {
		return Bead{}, NeedsMeQuestion{}, err
	}
	if b.Status != StatusNeedsMe {
		return b, NeedsMeQuestion{}, fmt.Errorf("the question is gone: %s is %s, not needs_me", id, b.Status)
	}
	if hasPendingRun(b.Notes) {
		return b, NeedsMeQuestion{}, qmpErr(qmpPendingObligation, map[string]any{
			"bead":              id,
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

// answerNeedsMeVia records the operator's tap answer to a bead's question, mirroring
// what the coordinator does when the operator answers in the coordinator session: the
// answer goes on the bead as NEEDS_ME ANSWERED (by the operator, via naming how it
// arrived), the bead returns to in_progress, and the worker is prompted
// with the answer. The question is re-read first and must still hash to
// expect, and a worker that is working again refuses the tap — it may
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
	return answerNeedsMeText(env, id, choice, text, expect, via, nil)
}

func answerNeedsMeText(env promptEnv, id, choice, text, expect, via string, project func(string) string) (string, error) {
	return recordNeedsMeAnswer(env, id, choice, text, expect, via, project, nil)
}

func recordNeedsMeAnswer(env promptEnv, id, choice, text, expect, via string, project func(string) string, proof *verifiedTapApproval) (string, error) {
	if env.cfg.isAuthoritativeV2() {
		return "", authorityUnprovisionedErr(waitauthority.ScopeHumanChoice)
	}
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
	b, q, err := readBeadQuestion(env, id, project)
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
		msg = fmt.Sprintf("answered %s: free text (%s); the bead is in_progress", id, shortTitle(text, 80))
		prompt = fmt.Sprintf("%s answered your needs_me question (via %s) with free text:\n%s\nThe question was: %s\nThe bead is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED. Carry on with that answer.", op, via, text, q.Summary())
	case text != "":
		note = fmt.Sprintf("NEEDS_ME ANSWERED: %d %s to %s [%s] by %s via %s: %s", o.Number, shortTitle(o.Label, 60), shortTitle(q.Summary(), 80), q.Hash, op, via, text)
		msg = fmt.Sprintf("answered %s: %d %s (%s); the bead is in_progress", id, o.Number, o.Label, shortTitle(text, 80))
		prompt = fmt.Sprintf("%s answered your needs_me question (via %s): %d. %s\nNote from %s:\n%s\nThe question was: %s\nThe bead is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED. Carry on with that answer.", op, via, o.Number, o.Label, op, text, q.Summary())
	default:
		note = fmt.Sprintf("NEEDS_ME ANSWERED: %d %s to %s [%s] by %s via %s", o.Number, shortTitle(o.Label, 60), shortTitle(q.Summary(), 80), q.Hash, op, via)
		msg = fmt.Sprintf("answered %s: %d %s; the bead is in_progress", id, o.Number, o.Label)
		prompt = fmt.Sprintf("%s answered your needs_me question (via %s): %d. %s\nThe question was: %s\nThe bead is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED. Carry on with that choice.", op, via, o.Number, o.Label, q.Summary())
	}
	if err := env.note(id, note); err != nil {
		return "", fmt.Errorf("noting the answer on %s failed: %w", id, err)
	}
	if env.setStatus == nil {
		return "", errors.New("the answer is noted but this process cannot set bead status")
	}
	if err := env.setStatus(id, StatusInProgress); err != nil {
		return "", fmt.Errorf("the answer is noted on %s but returning it to in_progress failed: %w", id, err)
	}
	if err := appendJournal(journalRecord{At: time.Now(), Kind: journalNeedsMe, Bead: id, Class: -1, Text: note}); err != nil {
		return "", fmt.Errorf("answered, but journaling it failed: %w", err)
	}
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

// answerNeedsMeBy records an answer to a bead's structured needs_me question.
// When by is "" or identifies the operator, it preserves the human tap/board/CLI path verbatim.
// When by is another actor (such as "coordinator" or "inbox-runner"), it fails
// closed on non-structured questions, free-text-only answers, RUN: commands,
// CRITICAL: lines, missing CLASS or --class, classes above maxStanding (7), or
// classes above the bead's effective autonomy level (never lowering below the
// worker's stated CLASS), records both NEEDS_ME ANSWERED and AUTO notes,
// returns the bead to in_progress, journals the decision, and prompts the idle
// worker.
func answerNeedsMeBy(env promptEnv, id, choice, text, expect, by, via, reason string, class int) (string, error) {
	if env.cfg.isAuthoritativeV2() {
		return "", authorityUnprovisionedErr(waitauthority.ScopeHumanChoice)
	}
	if by == "" || env.cfg.isOperator(by) {
		return answerNeedsMeTextVia(env, id, choice, text, expect, cmp.Or(via, "cli"))
	}
	if expect == "" {
		return "", fmt.Errorf("--expect <hash> is required: inspect the live question on %s first", id)
	}
	if choice == "" || choice == tapChoiceFreeText {
		return "", errors.New("autonomous answers require an enumerated option number, not free text")
	}
	if class < 0 || class > 9 {
		return "", errors.New("--class 0-9 is required when answering a needs_me question autonomously")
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
	if q.ClassN < 0 {
		return "", fmt.Errorf("refusing to auto-answer %s: question carries no CLASS line", id)
	}
	o, err := q.choose(choice)
	if err != nil {
		return "", err
	}
	effectiveClass := max(class, q.ClassN)
	if effectiveClass > maxStanding {
		return "", fmt.Errorf("%w: answering %s (class %d) exceeds standing autonomy max %d; only the user may answer it", errNotAutonomous, id, effectiveClass, maxStanding)
	}
	if env.level == nil {
		return "", errors.New("cannot check autonomy level for needs_me answer")
	}
	lvl, why := env.level(id)
	prefix, err := env.cfg.allow(id, by, fmt.Sprintf("answering %d %s", o.Number, shortTitle(o.Label, 40)), effectiveClass, lvl, why)
	if err != nil {
		return "", err
	}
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
	if err := env.note(id, note); err != nil {
		return "", fmt.Errorf("noting the answer on %s failed: %w", id, err)
	}
	if env.setStatus == nil {
		return "", errors.New("the answer is noted but this process cannot set bead status")
	}
	if err := env.setStatus(id, StatusInProgress); err != nil {
		return "", fmt.Errorf("the answer is noted on %s but returning it to in_progress failed: %w", id, err)
	}
	if err := appendJournal(journalRecord{At: time.Now(), Kind: journalNeedsMe, Bead: id, Class: effectiveClass, Text: noteLine1}); err != nil {
		return "", fmt.Errorf("answered, but journaling it failed: %w", err)
	}
	msg := fmt.Sprintf("answered %s autonomously (%s L%d C%d): %d %s; the bead is in_progress", id, by, lvl, effectiveClass, o.Number, o.Label)
	prompt := fmt.Sprintf("%s answered your needs_me question within autonomy level %d (class %d, via %s): %d. %s\nReason: %s\nThe question was: %s\nThe bead is back to in_progress and the answer is noted on it as NEEDS_ME ANSWERED / AUTO. Carry on with that choice.", by, lvl, effectiveClass, via, o.Number, o.Label, reasonText, q.Summary())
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
	return "; its worker was not prompted (" + why + ") — the answer is on the bead"
}

// ---------------------------------------------------------------------------
// Single-authority operation-specific ingress wiring (CLI, board, relay, tap)

// AuthoritativeIngress binds interactive ingresses (CLI, TUI board, tap/relay)
// to a single-authority waitauthority.ApplyWait owner.
type AuthoritativeIngress struct {
	Engine    waitauthority.ApplyWait
	FenceTerm uint64
	Via       string
}

// LocalB1SocketPeer captures server-verified kernel SO_PEERCRED metadata from
// a direct 0600 separate-UID human-only Unix socket connection.
type LocalB1SocketPeer struct {
	Scope             waitauthority.CapabilityScope
	Mode              fs.FileMode
	HasKernelPeerCred bool
	PeerUID           uint32
}

// LocalIngressContextFromEnv derives a fail-closed waitauthority.IngressContext
// from the process environment and authenticated transport. A same-UID local
// caller (including a non-exec local worker with QUARTERMASTER_LAYER unset and
// QUARTERMASTER_BEAD unset) claiming --by human NEVER obtains operator
// provenance without a verified Mechanism A proof or Mechanism B1 separate-UID
// SO_PEERCRED socket.
func LocalIngressContextFromEnv(
	cfg Config,
	getenv func(string) string,
	by string,
	mech waitauthority.ChannelMechanism,
	channelID string,
	relayed bool,
	sockPeer *LocalB1SocketPeer,
) waitauthority.IngressContext {
	get := func(k string) string {
		if getenv == nil {
			return ""
		}
		return strings.TrimSpace(getenv(k))
	}
	layer := get(layerEnv)
	if layer == "" {
		layer = get(layerEnvLegacy)
	}
	bead := get("QUARTERMASTER_BEAD")

	switch mech {
	case waitauthority.MechOperatorSocket:
		if relayed || sockPeer == nil {
			return waitauthority.IngressContext{
				Authenticated:    true,
				PrincipalID:      "local:unverified",
				TransportRelayed: relayed,
				IngressMechanism: waitauthority.MechOperatorSocket,
			}
		}
		return waitauthority.IngressContext{
			Authenticated:              true,
			PrincipalID:                fmt.Sprintf("uid:%d", sockPeer.PeerUID),
			LookupEntitled:             true,
			OperatorDiagnosticEntitled: true,
			TransportRelayed:           false,
			IngressMechanism:           waitauthority.MechOperatorSocket,
			OperatorChannelID:          channelID,
			SocketScope:                sockPeer.Scope,
			SocketMode:                 sockPeer.Mode,
			HasKernelPeerCred:          sockPeer.HasKernelPeerCred,
			KernelPeerUID:              sockPeer.PeerUID,
		}
	case waitauthority.MechOperatorSigner:
		principal := "operator:" + channelID
		if relayed {
			principal = "relay:" + cmp.Or(layer, "local")
		}
		// On a single-UID host, claiming Mechanism A without kernel separate-UID
		// B1 auth NEVER grants Tier (c) diagnostic entitlement: callers are
		// strictly Tier (b) signed-only carriers (generic sanitized 403 on
		// failure, closed minimal carrier ack on verified signature).
		return waitauthority.IngressContext{
			Authenticated:              true,
			PrincipalID:                principal,
			LookupEntitled:             true,
			OperatorDiagnosticEntitled: false,
			TransportRelayed:           relayed,
			IngressMechanism:           waitauthority.MechOperatorSigner,
			OperatorChannelID:          channelID,
		}
	default:
		// Plain same-UID local CLI/board caller (including non-exec local worker
		// with QUARTERMASTER_LAYER unset and QUARTERMASTER_BEAD unset): never
		// trusted as separate-custody operator provenance.
		principal := "local:same-uid"
		if bead != "" {
			principal = "worker:" + bead
		} else if layer != "" {
			principal = "local:" + layer
		} else if by != "" && !cfg.isOperator(by) {
			principal = "local:" + by
		}
		return waitauthority.IngressContext{
			Authenticated:              true,
			PrincipalID:                principal,
			LookupEntitled:             false,
			OperatorDiagnosticEntitled: false,
			TransportRelayed:           relayed,
			LocalWorkerClaim:           true,
		}
	}
}

func authorityUnprovisionedErr(scope waitauthority.CapabilityScope) *qmpError {
	return qmpErr(qmpUnsupportedAuthority, map[string]any{
		"operation_scope": string(scope),
		"reason":          "operator_provenance_unverified",
	}, "human-only %s requires single-authority ApplyWait and separate-custody operator provenance", scope)
}

// AuthoritativeChoiceRequest carries one typed human_choice answer submission
// from CLI, board, or relay. CommentText preserves exact form-normalized UTF-8
// without trimming or paraphrasing.
type AuthoritativeChoiceRequest struct {
	Ingress               waitauthority.IngressContext
	BeadID                string
	DecisionID            string
	Rev                   int
	ChallengeID           string
	ConfirmNonce          string
	Disposition           string // "answer" (default) | "workflow_approve"
	ChoiceTag             string // "option" | "option_with_comment" | "free_text"
	OptionID              *string
	FreeText              *string
	CommentPresent        bool
	CommentText           *string
	OperatorProof         *waitauthority.OperatorProof
	AdditionalUseCeilings []time.Time
	ReceiptIDHint         string
}

// enforceMechanismAProofBeforeLookup ensures a non-Tier-(c) Mechanism A commit
// request carrying no OperatorProof is downgraded to Tier (a) pre-lookup so
// ApplyWait still checks unprovisioned-host 503 first and otherwise refuses
// with byte-identical sanitized 403 and protected_lookups == 0, while
// preserving Tier (c) operator_capability_missing diagnostics for entitled
// operator callers.
func enforceMechanismAProofBeforeLookup(in waitauthority.IngressContext, proof *waitauthority.OperatorProof) waitauthority.IngressContext {
	if in.IngressMechanism == waitauthority.MechOperatorSigner && proof == nil && !in.OperatorDiagnosticEntitled {
		in.LocalWorkerClaim = true
	}
	return in
}

// answerNeedsMeAuthoritative commits a human_choice answer through ApplyWait
// with full field and comment binding. It fails closed before touching any
// local note, bead status, or worker pane whenever provenance is unverified,
// cross-scoped, payload/comment-mismatched, expired, or blocked by pending RUN:.
func answerNeedsMeAuthoritative(
	ctx context.Context,
	auth *AuthoritativeIngress,
	mirrorEnv *promptEnv,
	req AuthoritativeChoiceRequest,
) (*waitauthority.CommitHumanChoiceResponse, error) {
	if auth == nil || auth.Engine == nil {
		return nil, authorityUnprovisionedErr(waitauthority.ScopeHumanChoice)
	}
	ingress := enforceMechanismAProofBeforeLookup(req.Ingress, req.OperatorProof)
	tier := ingress.ClassifyCallerTier()

	disp := strings.TrimSpace(req.Disposition)
	if disp == "" {
		disp = "answer"
	}

	// Run Phase 3a auth/unprovisioned checks via ApplyWait BEFORE local 400
	// validation so Tier (a) callers with invalid disposition or overlong text
	// still receive uniform sanitized 403 (or unprovisioned 503) with 0 lookups.
	if tier == waitauthority.TierAUnentitled {
		_, perr := auth.Engine.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm:      auth.FenceTerm,
			Ingress:        ingress,
			DecisionID:     req.DecisionID,
			Rev:            req.Rev,
			ChallengeID:    req.ChallengeID,
			ConfirmNonce:   req.ConfirmNonce,
			Disposition:    "answer",
			ChoiceTag:      req.ChoiceTag,
			OptionID:       req.OptionID,
			FreeText:       req.FreeText,
			CommentPresent: req.CommentPresent,
			CommentText:    req.CommentText,
			OperatorProof:  req.OperatorProof,
		})
		return nil, qmpErrFromAuthority(perr)
	}

	if disp != "answer" && disp != "workflow_approve" {
		if tier != waitauthority.TierCEntitledOperator {
			return nil, qmpErrFromAuthority(waitauthority.GenericNotAuthorizedError("invalid_disposition"))
		}
		return nil, qmpErr(qmpInvalidRequest, map[string]any{
			"field": "disposition",
		}, "answerNeedsMeAuthoritative requires disposition answer or workflow_approve, got %q", disp)
	}

	var normFree *string
	if req.FreeText != nil {
		s := waitauthority.FormNormalizeCRLF(*req.FreeText)
		if utf8.RuneCountInString(s) > tapMaxFreeTextRunes {
			if tier != waitauthority.TierCEntitledOperator {
				return nil, qmpErrFromAuthority(waitauthority.GenericNotAuthorizedError("free_text_too_long"))
			}
			return nil, qmpErr(qmpInvalidRequest, map[string]any{
				"field": "free_text",
				"max":   tapMaxFreeTextRunes,
			}, "free-text answer exceeds %d characters", tapMaxFreeTextRunes)
		}
		normFree = &s
	}
	var normComment *string
	if req.CommentText != nil {
		// Preserve exact form-normalized UTF-8 comment bytes verbatim without trimming.
		s := waitauthority.FormNormalizeCRLF(*req.CommentText)
		if utf8.RuneCountInString(s) > tapMaxFreeTextRunes {
			if tier != waitauthority.TierCEntitledOperator {
				return nil, qmpErrFromAuthority(waitauthority.GenericNotAuthorizedError("comment_too_long"))
			}
			return nil, qmpErr(qmpInvalidRequest, map[string]any{
				"field": "comment",
				"max":   tapMaxFreeTextRunes,
			}, "comment exceeds %d characters", tapMaxFreeTextRunes)
		}
		normComment = &s
	}

	resp, perr := auth.Engine.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
		FenceTerm:             auth.FenceTerm,
		Ingress:               ingress,
		DecisionID:            req.DecisionID,
		Rev:                   req.Rev,
		ChallengeID:           req.ChallengeID,
		ConfirmNonce:          req.ConfirmNonce,
		Disposition:           disp,
		ChoiceTag:             req.ChoiceTag,
		OptionID:              req.OptionID,
		FreeText:              normFree,
		CommentPresent:        req.CommentPresent,
		CommentText:           normComment,
		OperatorProof:         req.OperatorProof,
		ReceiptIDHint:         req.ReceiptIDHint,
		AdditionalUseCeilings: req.AdditionalUseCeilings,
	})
	if perr != nil {
		return nil, qmpErrFromAuthority(perr)
	}

	// Mirror committed receipt to local presentation callbacks ONLY after
	// ApplyWait committed R.
	if mirrorEnv != nil && req.BeadID != "" && resp.Receipt != nil {
		via := cmp.Or(auth.Via, "cli")
		op := mirrorEnv.cfg.operatorName()
		var choiceDesc string
		switch req.ChoiceTag {
		case "free_text":
			choiceDesc = "free text: " + *normFree
		case "option_with_comment":
			choiceDesc = fmt.Sprintf("%s: %s", *req.OptionID, *normComment)
		default:
			if req.OptionID != nil {
				choiceDesc = *req.OptionID
			}
		}
		note := fmt.Sprintf("NEEDS_ME ANSWERED: %s [%s/%s] by %s via %s", choiceDesc, req.DecisionID, resp.Receipt.ReceiptID, op, via)
		if mirrorEnv.note != nil {
			_ = mirrorEnv.note(req.BeadID, note)
		}
		if mirrorEnv.setStatus != nil {
			_ = mirrorEnv.setStatus(req.BeadID, StatusInProgress)
		}
	}
	return resp, nil
}

// AuthoritativeSupersedeRequest carries an operator-authorized supersede
// disposition preserving exact raw successor_terms_manifest octets.
type AuthoritativeSupersedeRequest struct {
	Ingress                   waitauthority.IngressContext
	RawOuterJSON              []byte
	DecisionID                string
	Rev                       int
	ChallengeID               string
	ConfirmNonce              string
	SuccessorTermsManifestRaw json.RawMessage
	ReasonText                string
	OperatorProof             *waitauthority.OperatorProof
	ReceiptIDHint             string
}

// issueSupersedeChallengeAuthoritative mints a <= 5m human_choice supersede
// challenge freezing canonical decision_terms_v1 bytes and reason digest.
func issueSupersedeChallengeAuthoritative(
	ctx context.Context,
	auth *AuthoritativeIngress,
	ingress waitauthority.IngressContext,
	decisionID string,
	rev int,
	proposedManifest json.RawMessage,
	reasonText string,
) (*waitauthority.ChallengeRecord, error) {
	if auth == nil || auth.Engine == nil {
		return nil, authorityUnprovisionedErr(waitauthority.ScopeHumanChoice)
	}
	chg, perr := auth.Engine.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
		FenceTerm:                      auth.FenceTerm,
		Ingress:                        ingress,
		Scope:                          waitauthority.ScopeHumanChoice,
		DecisionID:                     decisionID,
		Rev:                            rev,
		Disposition:                    "supersede",
		ProposedSuccessorTermsManifest: proposedManifest,
		ReasonText:                     reasonText,
	})
	if perr != nil {
		return nil, qmpErrFromAuthority(perr)
	}
	return chg, nil
}

// supersedeDecisionAuthoritative commits an atomic human_choice supersede
// through ApplyWait, preserving raw manifest octets without re-encoding.
func supersedeDecisionAuthoritative(
	ctx context.Context,
	auth *AuthoritativeIngress,
	req AuthoritativeSupersedeRequest,
) (*waitauthority.CommitHumanChoiceResponse, error) {
	if auth == nil || auth.Engine == nil {
		return nil, authorityUnprovisionedErr(waitauthority.ScopeHumanChoice)
	}
	resp, perr := auth.Engine.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
		FenceTerm:                 auth.FenceTerm,
		Ingress:                   enforceMechanismAProofBeforeLookup(req.Ingress, req.OperatorProof),
		RawOuterJSON:              req.RawOuterJSON,
		DecisionID:                req.DecisionID,
		Rev:                       req.Rev,
		ChallengeID:               req.ChallengeID,
		ConfirmNonce:              req.ConfirmNonce,
		Disposition:               "supersede",
		ChoiceTag:                 "none",
		SuccessorTermsManifestRaw: req.SuccessorTermsManifestRaw,
		ReasonText:                req.ReasonText,
		OperatorProof:             req.OperatorProof,
		ReceiptIDHint:             req.ReceiptIDHint,
	})
	if perr != nil {
		return nil, qmpErrFromAuthority(perr)
	}
	return resp, nil
}

// AuthoritativeWithdrawRequest carries an operator-authorized withdraw
// disposition binding reason_digest.
type AuthoritativeWithdrawRequest struct {
	Ingress       waitauthority.IngressContext
	DecisionID    string
	Rev           int
	ChallengeID   string
	ConfirmNonce  string
	ReasonText    string
	OperatorProof *waitauthority.OperatorProof
	ReceiptIDHint string
}

// withdrawDecisionAuthoritative commits an operator human_choice withdrawal
// through ApplyWait.
func withdrawDecisionAuthoritative(
	ctx context.Context,
	auth *AuthoritativeIngress,
	req AuthoritativeWithdrawRequest,
) (*waitauthority.CommitHumanChoiceResponse, error) {
	if auth == nil || auth.Engine == nil {
		return nil, authorityUnprovisionedErr(waitauthority.ScopeHumanChoice)
	}
	resp, perr := auth.Engine.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
		FenceTerm:     auth.FenceTerm,
		Ingress:       enforceMechanismAProofBeforeLookup(req.Ingress, req.OperatorProof),
		DecisionID:    req.DecisionID,
		Rev:           req.Rev,
		ChallengeID:   req.ChallengeID,
		ConfirmNonce:  req.ConfirmNonce,
		Disposition:   "withdraw",
		ChoiceTag:     "none",
		ReasonText:    req.ReasonText,
		OperatorProof: req.OperatorProof,
		ReceiptIDHint: req.ReceiptIDHint,
	})
	if perr != nil {
		return nil, qmpErrFromAuthority(perr)
	}
	return resp, nil
}

// AuthoritativeCommandReportRequest carries a human_command_report (RAN:)
// submission resolving or abandoning a single versioned obl-* obligation.
type AuthoritativeCommandReportRequest struct {
	Ingress               waitauthority.IngressContext
	BeadID                string
	Command               string
	ObligationID          string
	ObligationVersion     int
	ChallengeID           string
	ConfirmNonce          string
	Disposition           string // "resolved" | "abandoned"
	ReportedOutcomeText   string
	ReportedOutcomeDigest string
	HumanReportedAt       time.Time
	OperatorProof         *waitauthority.OperatorProof
}

// reportCommandAuthoritative commits a human_command_report (RAN:) through
// ApplyWait. Phase 3a auth/custody runs strictly before blank-outcome/schema
// validation inside ApplyWait so Tier (a) callers receive uniform sanitized 403
// (G8b Block 1), and blank reported outcomes are always refused (never "ok").
func reportCommandAuthoritative(
	ctx context.Context,
	auth *AuthoritativeIngress,
	mirrorEnv *promptEnv,
	req AuthoritativeCommandReportRequest,
) (*waitauthority.CommitCommandReportResponse, error) {
	if auth == nil || auth.Engine == nil {
		return nil, authorityUnprovisionedErr(waitauthority.ScopeHumanCommandReport)
	}
	disp := strings.TrimSpace(req.Disposition)
	if disp == "" {
		disp = "resolved"
	}
	resp, perr := auth.Engine.CommitCommandReport(ctx, waitauthority.CommitCommandReportRequest{
		FenceTerm:             auth.FenceTerm,
		Ingress:               enforceMechanismAProofBeforeLookup(req.Ingress, req.OperatorProof),
		ObligationID:          req.ObligationID,
		ObligationVersion:     req.ObligationVersion,
		ChallengeID:           req.ChallengeID,
		ConfirmNonce:          req.ConfirmNonce,
		Disposition:           disp,
		ReportedOutcomeText:   req.ReportedOutcomeText,
		ReportedOutcomeDigest: req.ReportedOutcomeDigest,
		HumanReportedAt:       req.HumanReportedAt.UTC(),
		OperatorProof:         req.OperatorProof,
	})
	if perr != nil {
		return nil, qmpErrFromAuthority(perr)
	}
	if mirrorEnv != nil && req.BeadID != "" && req.Command != "" && req.ReportedOutcomeText != "" {
		note := fmt.Sprintf("RAN: %s → %s [%s@%d]", req.Command, req.ReportedOutcomeText, req.ObligationID, req.ObligationVersion)
		if mirrorEnv.note != nil {
			_ = mirrorEnv.note(req.BeadID, note)
		}
		if mirrorEnv.setStatus != nil {
			_ = mirrorEnv.setStatus(req.BeadID, StatusInProgress)
		}
	}
	return resp, nil
}

// AuthoritativeCloseRequest carries one non-delegated close request for CLI
// or TUI board single/bulk/GC close.
type AuthoritativeCloseRequest struct {
	Ingress                       waitauthority.IngressContext
	Mode                          waitauthority.CloseMode
	WriterKind                    string
	Executor                      *waitauthority.Actor
	BeadID                        string
	Reason                        string
	EvalChallengeID               string
	EvalNonce                     string
	PriorFailuresAcknowledged     []string
	EvaluatedDeliverableDigest    string
	EvaluatedEvidenceBundleDigest string
	OperatorProof                 *waitauthority.OperatorProof
	AttestationIDHint             string
	AutonomyLevel                 int
	CandidateVerdict              *waitauthority.CandidateVerdictInput
	ReusePriorVerdict             bool
}

// closeBeadViaAuthority executes a guarded non-delegated close through
// ApplyWait (Path 1 human_evaluated with distinct per-bead human_eval
// challenge/nonce & separate-custody capability, or Path 2 standalone verifier).
// Delegated CLOSE is unconditionally refused fail-closed (503).
func closeBeadViaAuthority(
	ctx context.Context,
	auth *AuthoritativeIngress,
	req AuthoritativeCloseRequest,
) (*waitauthority.CloseBeadResponse, error) {
	if auth == nil || auth.Engine == nil {
		if req.Mode == waitauthority.CloseModeDelegated {
			return nil, qmpErrFromAuthority(waitauthority.NewDelegatedCloseDisabledError(waitauthority.BeadStatusOpen))
		}
		return nil, authorityUnprovisionedErr(waitauthority.ScopeHumanEval)
	}
	resp, perr := auth.Engine.CloseBead(ctx, waitauthority.CloseBeadRequest{
		FenceTerm:                     auth.FenceTerm,
		Ingress:                       enforceMechanismAProofBeforeLookup(req.Ingress, req.OperatorProof),
		Mode:                          req.Mode,
		WriterKind:                    req.WriterKind,
		Executor:                      req.Executor,
		BeadID:                        req.BeadID,
		Reason:                        req.Reason,
		EvalChallengeID:               req.EvalChallengeID,
		EvalNonce:                     req.EvalNonce,
		PriorFailuresAcknowledged:     req.PriorFailuresAcknowledged,
		EvaluatedDeliverableDigest:    req.EvaluatedDeliverableDigest,
		EvaluatedEvidenceBundleDigest: req.EvaluatedEvidenceBundleDigest,
		OperatorProof:                 req.OperatorProof,
		AttestationIDHint:             req.AttestationIDHint,
		AutonomyLevel:                 req.AutonomyLevel,
		CandidateVerdict:              req.CandidateVerdict,
		ReusePriorVerdict:             req.ReusePriorVerdict,
	})
	if perr != nil {
		return nil, qmpErrFromAuthority(perr)
	}
	return resp, nil
}
