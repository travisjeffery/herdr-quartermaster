package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// A legacy RUN line has no occurrence ID. Pin the form to the exact notes it
// displayed; equal command text in a later wait is not the same request.
type boardRunSelection struct{ id, command, snapshot string }

type boardRun struct {
	boardRunSelection
	reason   string
	question *NeedsMeQuestion
	problem  string // the guard sees a RUN, but no result may be recorded
}

func (r boardRun) target(id string) boardRunSelection {
	selection := r.boardRunSelection
	selection.id = id
	return selection
}

func (r boardRun) pending() bool { return r.command != "" || r.problem != "" }

const (
	boardQuestionTag = " [pending question; notes "
	boardRunTag      = " [reported command; notes "
)

func hasBoardReportTag(s string) bool {
	return strings.Contains(s, boardQuestionTag) || strings.Contains(s, boardRunTag)
}

const unclearRun = "RUN identity or sibling wait unclear; result reporting unavailable"

func pendingBoardRun(notes string) boardRun {
	if !strings.Contains(notes, "RUN:") {
		return boardRun{}
	}
	lines, carried := legacyRunWindow(notes)
	for _, l := range lines {
		if strings.HasPrefix(l, "RUN:") {
			if carried {
				return boardRun{problem: unclearRun}
			}
			return parseBoardRun(notes, lines)
		}
	}
	return boardRun{}
}

func parseBoardRun(notes string, lines []string) boardRun {
	unclear := boardRun{problem: unclearRun}
	run, question, critical, options := -1, -1, -1, -1
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "RUN:"):
			if run >= 0 {
				return unclear
			}
			run = i
		case strings.HasPrefix(l, "QUESTION:"):
			if question >= 0 {
				return unclear
			}
			question = i
		case strings.HasPrefix(l, "CRITICAL:"):
			if critical >= 0 {
				return unclear
			}
			critical = i
		case l == "OPTIONS:":
			if options >= 0 {
				return unclear
			}
			options = i
		}
	}
	if run < 0 {
		return unclear
	}
	command := strings.TrimSpace(strings.TrimPrefix(lines[run], "RUN:"))
	if command == "" || strings.IndexFunc(command, unicode.IsControl) >= 0 {
		return unclear
	}
	r := boardRun{boardRunSelection: boardRunSelection{command: command, snapshot: sha256Hex([]byte(strings.TrimSpace(notes)))}}
	if critical >= 0 && critical+1 != question || options >= 0 && (question < 0 || options <= question) {
		return unclear
	}
	start := question
	if critical >= 0 {
		start = critical
	}
	end := len(lines)
	if question >= 0 {
		if start <= run {
			return unclear
		}
		end = start
	}
	for i, l := range lines[:end] {
		if i == run || isClassLine(l) || isNonAnswerHousekeepingNote(l) {
			continue
		}
		// A labelled explanation may discuss options or questions without
		// opening another wait. Only give the adjacent reason this exception.
		labelledReason := i == run+1 && strings.HasPrefix(strings.ToLower(l), "why:")
		if (!labelledReason && asks(l)) || isExplicitQuestionDirective(l) {
			return unclear
		}
		if i == run+1 {
			r.reason = l
		} else if i > run {
			return unclear
		}
	}
	if question < 0 {
		if pendingCommand(notes) != command {
			return unclear
		}
		return r
	}
	q, ok := parseNeedsMeQuestion(notes)
	if !ok {
		q, ok = parseFreeTextNeedsMeQuestion(notes)
		if !ok {
			return unclear
		}
	}
	r.question = &q
	return r
}

// Bind every Board receipt to the notes shown. A report that was standalone
// at selection time must not clear a sibling appended before the receipt.
func (r boardRun) reportSuffix() string {
	tag := boardRunTag
	if r.question != nil {
		tag = boardQuestionTag
	}
	return tag + r.snapshot + "]"
}

// For obligations, a scoped RAN can only end the exact command window it
// names. If another writer appended a sibling before the RAN, keep both
// commands held. Ordinary legacy answer boundaries keep their old meaning.
func legacyRunWindow(notes string) ([]string, bool) {
	if !hasBoardReportTag(notes) {
		return linesAfterAnswer(noteLines(notes)), false
	}
	lines := strings.Split(notes, "\n")
	uncertain := false
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if !isAnswerBoundaryLine(l) {
			continue
		}
		if strings.HasPrefix(l, "RAN:") && hasBoardReportTag(l) {
			run, ok := matchBoardReport(strings.Join(lines[:i], "\n"), l)
			if !ok {
				uncertain = true
				continue
			}
			// A valid standalone report carries no hold into a later request.
			return noteLines(strings.Join(lines[i+1:], "\n")), uncertain || run.question != nil
		}
		return noteLines(strings.Join(lines[i+1:], "\n")), uncertain
	}
	return noteLines(notes), uncertain
}

func matchBoardReport(before, line string) (boardRun, bool) {
	r := parseBoardRun(before, linesAfterAnswer(noteLines(before)))
	if r.command == "" {
		return boardRun{}, false
	}
	result, ok := strings.CutPrefix(line, "RAN: "+r.command+" → ")
	if !ok {
		return boardRun{}, false
	}
	result, ok = strings.CutSuffix(result, r.reportSuffix())
	return r, ok && strings.TrimSpace(result) != ""
}

func boardQuestionNotes(notes string) string {
	if !strings.Contains(notes, boardQuestionTag) {
		return notes
	}
	lines := strings.Split(notes, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if !isAnswerBoundaryLine(l) {
			continue
		}
		if !strings.HasPrefix(l, "RAN:") || !strings.HasSuffix(l, "]") {
			break
		}
		before := strings.Join(lines[:i], "\n")
		if r, ok := matchBoardReport(before, l); !ok || r.question == nil {
			break
		}
		// Only the question is projected. Never feed this view to the RUN guard.
		return before + "\n" + strings.Join(lines[i+1:], "\n")
	}
	return notes
}

// Both mutations use the revision from the same read that validated their
// preconditions. A Board-local lock cannot serialize other bd writers.
type boardRunBD func(...string) ([]byte, error)
type boardRunSnapshot struct {
	Bead
	Revision string `json:"revision"`
}

func (bd boardRunBD) snapshot(id string) (boardRunSnapshot, error) {
	if bd == nil {
		return boardRunSnapshot{}, fmt.Errorf("revision-guarded Board reporting unavailable")
	}
	raw, err := bd("show", "--json", "--", id)
	if err != nil {
		return boardRunSnapshot{}, err
	}
	var rows []boardRunSnapshot
	if err := json.Unmarshal(raw, &rows); err != nil {
		return boardRunSnapshot{}, fmt.Errorf("read task revision: %w", err)
	}
	if len(rows) != 1 || rows[0].ID != id {
		return boardRunSnapshot{}, fmt.Errorf("expected one matching task")
	}
	rev := rows[0].Revision
	if n, err := strconv.ParseInt(rev, 10, 64); err != nil || strconv.FormatInt(n, 10) != rev {
		return boardRunSnapshot{}, fmt.Errorf("no valid bd revision; guarded write unavailable")
	}
	return rows[0], nil
}

func (bd boardRunBD) update(expected boardRunSnapshot, field, value string) error {
	_, err := bd("update", "--if-status", StatusNeedsMe, "--if-revision", expected.Revision, field, value, "--", expected.ID)
	return err
}

func completeBoardRun(env promptEnv, id string, selected boardRunSelection, result string) (string, error) {
	if env.cfg.isAuthoritativeV2() {
		return "", authorityUnprovisionedErr(waitauthority.ScopeHumanCommandReport)
	}
	result = strings.TrimSpace(result)
	if result == "" {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": "result", "reason": "empty_ran_result"}, "RAN result is required (blank result does not default to ok)")
	}
	if hasBoardReportTag(result) {
		return "", fmt.Errorf("result contains a reserved Board receipt marker")
	}
	if strings.IndexFunc(result, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("a nonempty, single-line RAN result is required")
	}
	if id == "" || selected.id != id || selected.command == "" || selected.snapshot == "" {
		return "", fmt.Errorf("missing selected RUN")
	}
	backend, err := env.cfg.resolvedStoreBackend(os.Getenv)
	if err != nil || backend == storeBackendPG {
		return "", fmt.Errorf("Board RUN reporting is not supported on the PostgreSQL store")
	}
	b, err := env.runBD.snapshot(id)
	if err != nil {
		return "", err
	}
	r := pendingBoardRun(b.Notes)
	if b.ID != id || b.Status != StatusNeedsMe || selected != r.target(id) {
		return "", fmt.Errorf("RUN changed or already reported; reopen the row")
	}
	host := beadHost(b.Bead)
	if host == "" {
		host = localHost
	}
	a, err := env.agent(host, agentName(id))
	if err != nil {
		return "", err
	}
	if a != nil && !agentReady(a) {
		return "", fmt.Errorf("worker is %s; reopen the row", a.Status)
	}
	note := "RAN: " + r.command + " → " + result + r.reportSuffix()
	if err := env.runBD.update(b, "--append-notes", note); err != nil {
		return "", fmt.Errorf("RAN append not confirmed; worker not prompted: %w", err)
	}
	msg := "recorded RAN on " + id
	// The legacy note and status operations are separate. Don't advance if an
	// intervening change is visible, even though the report itself was saved.
	live, err := env.runBD.snapshot(id)
	if err != nil {
		return msg, fmt.Errorf("RAN noted; rechecking task: %w", err)
	}
	prefix, ok := strings.CutSuffix(strings.TrimSpace(live.Notes), note)
	if !ok || strings.TrimSpace(prefix) != strings.TrimSpace(b.Notes) || live.Status != StatusNeedsMe || hasPendingRun(live.Notes) {
		return msg, fmt.Errorf("RAN noted; task changed, not resuming")
	}
	if r.question != nil {
		msg += "; question still pending (worker not prompted)"
		return msg, nil
	}
	if err := env.runBD.update(live, "--status", StatusInProgress); err != nil {
		return msg, fmt.Errorf("RAN noted; guarded resume not confirmed, worker not prompted: %w", err)
	}
	msg += "; bead is in_progress"
	host, a = questionWorker(env, live.Bead)
	if a != nil && agentReady(a) && env.tell != nil {
		// Status and worker delivery are separate systems. Do not deliver a
		// now-obsolete nudge if a later wait became visible after the commit.
		after, err := env.show(id)
		if err != nil || after.ID != id || after.Status != StatusInProgress || after.Notes != live.Notes || beadHost(after) != beadHost(live.Bead) {
			msg = "recorded RAN on " + id + "; guarded transition committed"
			return msg, fmt.Errorf("task changed or unavailable after resume, worker not prompted")
		}
		prompt := fmt.Sprintf("User ran the requested RUN command:\n%s\nResult: %s\nRecorded as `RAN:` on the bead and returned to in_progress. Check the current task and continue only if it still has no pending waits.", r.command, result)
		if err := env.tell(host, a, prompt); err != nil {
			msg += " (prompting worker failed: " + err.Error() + ")"
		} else {
			msg += "; prompted worker"
		}
	}
	return msg, nil
}
