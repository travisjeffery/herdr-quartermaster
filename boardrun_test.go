package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const exampleChoice = "QUESTION: Keep the sample?\nRecommendation: 2 — wait for inspection.\nOPTIONS:\n1. Keep\n2. Wait\nCLASS: 2 — sample only\nAUTO: handoff"
const exampleRun = "RUN: sample-check\nwhy: inspect sample\n" + exampleChoice

// fakeRunStatusBD implements just the two bd operations used by the Board's
// guarded transition. beforeUpdate models a different writer winning after
// show and before the storage transaction evaluates its guards.
type fakeRunStatusBD struct {
	task         *Bead
	revision     int64
	beforeUpdate func()
}

func (f *fakeRunStatusBD) run(args ...string) ([]byte, error) {
	b := f.task
	if slices.Equal(args, []string{"show", "--json", "--", b.ID}) {
		return json.Marshal([]any{struct {
			Bead
			Revision string `json:"revision"`
		}{*b, strconv.FormatInt(f.revision, 10)}})
	}
	if f.beforeUpdate != nil {
		f.beforeUpdate()
	}
	if b.Status != StatusNeedsMe || !slices.Equal(args, []string{"update", "--if-status", StatusNeedsMe, "--if-revision", strconv.FormatInt(f.revision, 10), "--status", StatusInProgress, "--", b.ID}) {
		return nil, errors.New("bd guarded update refused")
	}
	b.Status = StatusInProgress
	f.revision++
	return nil, nil
}
func (f *fakeRunStatusBD) resume(expected Bead) error { return resumeReportedBoardRun(f.run, expected) }

// Exercise the real result handler with only in-memory task/worker operations.
func sampleRunBoard(notes string) (*fakeBoard, *board, promptEnv) {
	f := &fakeBoard{beads: []Bead{{ID: "sample", Status: StatusNeedsMe, Notes: notes}}}
	env := f.env()
	pe := promptEnv{show: env.show, note: env.note, setStatus: env.setStatus, agent: func(string, string) (*Agent, error) { return &Agent{Name: "sample", Status: "idle"}, nil }, tell: func(string, *Agent, string) error { f.calls = append(f.calls, "wake"); return nil }}
	pe.resumeReportedRun = (&fakeRunStatusBD{task: &f.beads[0], revision: 9007199254740993}).resume
	env.completeRun = func(id string, r boardRunSelection, result string) (string, error) {
		return completeBoardRun(pe, id, r, result)
	}
	return f, newBoard(Config{}, env, boardData{Beads: slices.Clone(f.beads)}, func() time.Time { return t0 }), pe
}

func TestBoardPairedRunForm(t *testing.T) {
	f, m, pe := sampleRunBoard(exampleRun)
	q, ok := parseNeedsMeQuestion(exampleRun)
	if !ok || !hasPendingRun(exampleRun) {
		t.Fatal("fixture must have both waits")
	}
	// The real same-task choice guard remains the floor before reporting.
	if _, _, err := beadQuestion(pe, "sample"); err == nil {
		t.Fatal("question accessible before report")
	}
	selectBead(t, m, "sample")
	press(t, m, "1", "f")
	if m.ask != nil {
		t.Fatal("main row offered a choice")
	}
	press(t, m, "A", "r")
	if m.ans == nil || m.ans.kind != answerKindRun || m.ans.run.command != "sample-check" {
		t.Fatalf("wrong form: %+v", m.ans)
	}
	press(t, m, "q", "Q")
	if it := m.queueSel(); it == nil || it.kind != queueKindRun || it.runCmd != "sample-check" || it.question == nil || it.question.Hash != q.Hash {
		t.Fatalf("wrong queue item: %+v", it)
	}
	press(t, m, "1", "f", "t")
	if m.ask != nil {
		t.Fatal("queue offered a choice")
	}
	renderBoard(m, 140, 28)
	if len(m.hits.optionRows) != 0 {
		t.Fatal("wide preview exposed clickable choices")
	}
	renderBoard(m, 42, 28)
	var row int
	for n, id := range m.hits.rowIDs {
		if id == "sample" {
			row = n
			break
		}
	}
	if row == 0 {
		t.Fatal("missing mobile row target")
	}
	drive(t, m, m.handleMouse(mouseEvent{row: row, col: 2}))
	press(t, m, "r")
	if m.ans == nil || m.ans.run.question == nil || m.ans.run.question.Hash != q.Hash {
		t.Fatalf("missing original question: %+v", m.ans)
	}
	press(t, m, "2", "t", "f")
	if m.ask != nil || m.pendingOpt != 0 {
		t.Fatal("result form accepted a question action")
	}
	renderBoard(m, 42, 30)
	if m.hits.reportRow < 1 || m.hits.reportForm != m.ans {
		t.Fatal("no report hit target")
	}
	drive(t, m, m.handleMouse(mouseEvent{row: m.hits.reportRow, col: 3}))
	if m.ask == nil || !m.ask.text {
		t.Fatal("tap did not open result input")
	}
	typeKeys(t, m, "failed: sample unreadable\r")
	if len(f.calls) != 0 {
		t.Fatalf("wrote before confirm: %v", f.calls)
	}
	renderBoard(m, 42, 30)
	yes, ok := m.hits.confirmKeys["y"]
	if !ok {
		t.Fatal("no confirm target")
	}
	drive(t, m, m.handleMouse(mouseEvent{row: m.hits.confirmRow, col: yes[0]}))
	b := f.beads[0]
	if len(f.calls) != 1 || !strings.HasPrefix(b.Notes, exampleRun+"\nRAN: sample-check → failed: sample unreadable ") || b.Status != StatusNeedsMe || hasPendingRun(b.Notes) {
		t.Fatalf("incorrect effects: %v, %+v", f.calls, b)
	}
	if m.view != viewQueue || m.ans != nil || m.pendingOpt != 0 || m.ask != nil || len(m.queue) != 1 || m.queue[0].kind != queueKindQuestion || m.queue[0].question.Hash != q.Hash {
		t.Fatalf("queue skipped/answered/changed question: %+v", m.queue)
	}
	if _, _, err := beadQuestion(pe, b.ID); err == nil {
		t.Fatal("unrelated tap surface acquired a new question")
	}
	if gate, reason, _ := evaluateNeedsMeGate(Config{}, b, 9); gate != nil || reason != needsMeGateNotStructured {
		t.Fatal("report made the recommendation automatic")
	}
	press(t, m, "\r")
	if m.ans == nil || m.ans.kind != answerKindNeedsMe || m.ans.question.Hash != q.Hash {
		t.Fatal("question did not survive a fresh open")
	}
	if _, q2, err := readBeadQuestion(pe, b.ID, boardQuestionNotes); err != nil || q2.Hash != q.Hash || !slices.Equal(q2.Options, q.Options) {
		t.Fatalf("board submit read: %+v %v", q2, err)
	}
}

func TestBoardRunRejectsChangedSubmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Bead)
	}{
		{"changed task", func(b *Bead) { b.Status = StatusInProgress }},
		{"edited command", func(b *Bead) { b.Notes = strings.Replace(b.Notes, "sample-check", "check-again", 1) }},
		{"edited choice", func(b *Bead) { b.Notes = strings.Replace(b.Notes, "2. Wait", "2. Cancel", 1) }},
		{"already answered", func(b *Bead) { b.Notes += "\nNEEDS_ME ANSWERED: Wait" }},
		{"other command", func(b *Bead) { b.Notes += "\nRUN: another" }},
		{"duplicate", func(b *Bead) { b.Notes += "\nRUN: sample-check" }},
		{"historical occurrence", func(b *Bead) { b.Notes += "\nRAN: sample-check → done\n" + exampleRun }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, m, _ := sampleRunBoard(exampleRun)
			press(t, m, "Q", "\r", "d")
			typeKeys(t, m, "failed\r")
			tc.change(&f.beads[0])
			press(t, m, "y")
			if len(f.calls) != 0 {
				t.Fatalf("stale submit wrote: %v", f.calls)
			}
			press(t, m, "r")
			if m.ans != nil {
				t.Fatalf("refresh silently retargeted: %+v", m.ans)
			}
		})
	}
}

func TestBoardRunAmbiguousReadOnly(t *testing.T) {
	for _, notes := range []string{"RUN:\n" + exampleChoice, "RUN: sample-check\n" + exampleRun, "RUN: another\n" + exampleRun, exampleChoice + "\nRUN: sample-check", exampleRun + "\nQUESTION: A second hold?"} {
		f, m, pe := sampleRunBoard(notes)
		press(t, m, "Q", "1", "f", "t", "\r")
		if m.ask != nil || m.ans != nil || len(f.calls) != 0 || !hasPendingRun(notes) {
			t.Fatalf("ambiguous history actionable: %q", notes)
		}
		if _, _, err := beadQuestion(pe, "sample"); err == nil {
			t.Fatal("lost the real guard")
		}
	}
}

func TestBoardRunCompletionPreconditionsAndReplay(t *testing.T) {
	f, _, pe := sampleRunBoard(exampleRun)
	r := pendingBoardRun(exampleRun).target("sample")
	for _, res := range []string{"", " \t", "one\nsecond line"} {
		if _, err := completeBoardRun(pe, "sample", r, res); err == nil {
			t.Fatalf("accepted %q", res)
		}
	}
	sibling := r
	sibling.id = "other"
	if _, err := completeBoardRun(pe, "sample", sibling, "failed"); err == nil {
		t.Fatal("accepted another task's selection")
	}
	wrong := r
	wrong.command = "other"
	if _, err := completeBoardRun(pe, "sample", wrong, "failed"); err == nil {
		t.Fatal("accepted wrong command")
	}
	for _, status := range []string{"working", "blocked"} {
		busy := pe
		busy.agent = func(string, string) (*Agent, error) { return &Agent{Status: status}, nil }
		if _, err := completeBoardRun(busy, "sample", r, "failed"); err == nil {
			t.Fatal("accepted busy worker")
		}
	}
	bad := pe
	bad.show = func(string) (Bead, error) { return Bead{}, errors.New("unavailable") }
	if _, err := completeBoardRun(bad, "sample", r, "failed"); err == nil {
		t.Fatal("accepted failed lookup")
	}
	if len(f.calls) != 0 {
		t.Fatalf("wrote on rejection: %v", f.calls)
	}
	// Each fake database operation is atomic, not the whole read/append pair.
	var mu sync.Mutex
	show, note := pe.show, pe.note
	pe.show = func(id string) (Bead, error) { mu.Lock(); defer mu.Unlock(); return show(id) }
	pe.note = func(id, text string) error { mu.Lock(); defer mu.Unlock(); return note(id, text) }
	errs := make(chan error, 2)
	for range 2 {
		go func() { _, err := completeBoardRun(pe, "sample", r, "failed"); errs <- err }()
	}
	a, b := <-errs, <-errs
	if (a == nil) == (b == nil) || len(f.calls) != 1 {
		t.Fatalf("concurrent submissions: %v, %v, writes %v", a, b, f.calls)
	}
	if _, err := completeBoardRun(pe, "sample", r, "failed"); err == nil || len(f.calls) != 1 {
		t.Fatal("sequential replay admitted")
	}
}

func TestBoardRunAppendAcknowledgmentLost(t *testing.T) {
	f, _, pe := sampleRunBoard(exampleRun)
	selected := pendingBoardRun(exampleRun).target("sample")
	appendNote := pe.note
	pe.note = func(id, text string) error {
		if err := appendNote(id, text); err != nil {
			return err
		}
		return errors.New("acknowledgment unavailable")
	}
	for range 2 {
		if _, err := completeBoardRun(pe, "sample", selected, "failed"); err == nil {
			t.Fatal("unexpected completion")
		}
	}
	if len(f.calls) != 1 || f.beads[0].Status != StatusNeedsMe {
		t.Fatalf("retry after ambiguous write: %v", f.calls)
	}
}

func TestBoardRunPreservesExistingFreeTextView(t *testing.T) {
	// A substantive trailing note can make the existing parser expose free
	// text rather than numbered options. Don't manufacture actionable options.
	notes := exampleRun + "\nAdditional detail to consider."
	q, ok := parseTappableNeedsMeQuestion(notes)
	if !ok || len(q.Options) != 0 {
		t.Fatal("not a free-text fixture")
	}
	f, _, pe := sampleRunBoard(notes)
	if _, err := completeBoardRun(pe, "sample", pendingBoardRun(notes).target("sample"), "failed"); err != nil {
		t.Fatal(err)
	}
	_, after, err := readBeadQuestion(pe, "sample", boardQuestionNotes)
	if err != nil || after.Hash != q.Hash || len(after.Options) != 0 || len(f.calls) != 1 {
		t.Fatalf("free-text view changed: %v %v", after, err)
	}
}

func TestBoardRunStandaloneInterleavedSibling(t *testing.T) {
	const notes = "RUN: sample-check"
	f, _, pe := sampleRunBoard(notes)
	appendNote := pe.note
	pe.note = func(id, text string) error { f.beads[0].Notes += "\nRUN: another"; return appendNote(id, text) }
	selected := pendingBoardRun(notes).target("sample")
	if _, err := completeBoardRun(pe, "sample", selected, "failed"); err == nil {
		t.Fatal("resumed after an intervening append")
	}
	b := f.beads[0]
	if !hasPendingRun(b.Notes) || !slices.Contains(extractPendingRunCommands(b.Notes), "another") {
		t.Fatalf("intervening command disappeared: %q", b.Notes)
	}
	if _, err := completeBoardRun(pe, b.ID, selected, "failed"); err == nil || len(f.calls) != 1 || b.Status != StatusNeedsMe {
		t.Fatalf("retry duplicated report or resumed worker: %v %v", err, f.calls)
	}
}

func TestBoardRunStandaloneSiblingAtTransition(t *testing.T) {
	const notes = "RUN: sample-check"
	f, _, pe := sampleRunBoard(notes)
	db := fakeRunStatusBD{task: &f.beads[0], revision: 9007199254740993}
	db.beforeUpdate = func() { db.task.Notes += "\nRUN: another"; db.revision++ }
	pe.resumeReportedRun = db.resume
	pe.setStatus = func(string, string) error { t.Fatal("unguarded status fallback"); return nil }
	selected := pendingBoardRun(notes).target("sample")
	_, err := completeBoardRun(pe, "sample", selected, "failed")
	b := f.beads[0]
	if err == nil || b.Status != StatusNeedsMe || !slices.Contains(extractPendingRunCommands(b.Notes), "another") || len(f.calls) != 1 || !strings.Contains(f.calls[0], "RAN: sample-check → failed") {
		t.Fatalf("advanced over sibling: err=%v status=%s calls=%v", err, b.Status, f.calls)
	}
	if _, err := completeBoardRun(pe, "sample", selected, "failed"); err == nil || len(f.calls) != 1 {
		t.Fatal("retried a saved report after a rejected transition")
	}
}

func TestBoardRunResumeVersionMustNameTheValidatedSnapshot(t *testing.T) {
	want := Bead{ID: "sample", Status: StatusNeedsMe, Notes: "RAN: sample-check → failed"}
	for _, change := range []func(*Bead){
		func(b *Bead) { b.ID = "other" }, func(b *Bead) { b.Status = StatusBlocked }, func(b *Bead) { b.Notes += "\nRUN: another" },
	} {
		current := want
		change(&current)
		db := fakeRunStatusBD{task: &current, revision: 2}
		err := resumeReportedBoardRun(func(args ...string) ([]byte, error) {
			if args[0] != "show" {
				t.Fatal("attempted update with a revision from a different snapshot")
			}
			return db.run("show", "--json", "--", current.ID)
		}, want)
		if err == nil {
			t.Fatal("mismatched snapshot accepted")
		}
	}
}

func TestBoardRunGuardUnavailable(t *testing.T) {
	const notes = "RUN: sample-check"
	for _, tc := range []struct {
		name, revision string
		wantUpdates    int
	}{
		{"missing", "", 0}, {"malformed", `,"revision":"invalid"`, 0}, {"unsupported", `,"revision":"0"`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, pe := sampleRunBoard(notes)
			updates := 0
			pe.resumeReportedRun = func(expected Bead) error {
				return resumeReportedBoardRun(func(args ...string) ([]byte, error) {
					if args[0] == "show" {
						return []byte(`[{"id":"sample","status":"needs_me","notes":` + strconv.Quote(expected.Notes) + tc.revision + `}]`), nil
					}
					updates++
					return nil, errors.New("bd does not support conditional updates")
				}, expected)
			}
			_, err := completeBoardRun(pe, "sample", pendingBoardRun(notes).target("sample"), "failed")
			if err == nil || f.beads[0].Status != StatusNeedsMe || len(f.calls) != 1 || updates != tc.wantUpdates {
				t.Fatalf("unguarded transition: %v %v updates=%d", err, f.calls, updates)
			}
		})
	}
}

func TestBoardRunLaterWaitSuppressesWake(t *testing.T) {
	const notes = "RUN: sample-check"
	f, _, pe := sampleRunBoard(notes)
	resume := pe.resumeReportedRun
	pe.resumeReportedRun = func(b Bead) error {
		if err := resume(b); err != nil {
			return err
		}
		f.beads[0].Notes += "\nRUN: another"
		f.beads[0].Status = StatusNeedsMe
		return nil
	}
	msg, err := completeBoardRun(pe, "sample", pendingBoardRun(notes).target("sample"), "failed")
	if err == nil || slices.Contains(f.calls, "wake") || !strings.Contains(err.Error(), "worker not prompted") {
		t.Fatalf("obsolete wake: %q %v %v", msg, err, f.calls)
	}
}

func TestBoardRunStandaloneExplicitReason(t *testing.T) {
	const reason = "Why: list the available options."
	const notes = "RUN: sample-check\n" + reason
	f, _, pe := sampleRunBoard(notes)
	r := pendingBoardRun(notes)
	if r.command != "sample-check" || r.question != nil || r.reason != reason {
		t.Fatalf("wrong selection: %+v", r)
	}
	if _, err := completeBoardRun(pe, "sample", r.target("sample"), "listed"); err != nil {
		t.Fatal(err)
	}
	b := f.beads[0]
	if hasPendingRun(b.Notes) || b.Status != StatusInProgress || !slices.Contains(f.calls, "wake") {
		t.Fatalf("standalone completion: %+v, %v", b, f.calls)
	}
	if next := pendingBoardRun(b.Notes + "\nRUN: another"); next.command != "another" {
		t.Fatalf("next distinct wait incorrectly held: %+v", next)
	}
}

func TestBoardRunRetainedFreeTextOnMainList(t *testing.T) {
	notes := exampleRun + "\nAdditional detail to consider."
	f, m, pe := sampleRunBoard(notes)
	q, ok := parseFreeTextNeedsMeQuestion(notes)
	if !ok {
		t.Fatal("expected free-text fixture")
	}
	if _, err := completeBoardRun(pe, "sample", pendingBoardRun(notes).target("sample"), "failed"); err != nil {
		t.Fatal(err)
	}
	f.agents = []Agent{{Name: "sample", Status: "idle", Kind: "pi"}}
	m = newBoard(Config{}, m.env, boardData{Beads: slices.Clone(f.beads), Agents: slices.Clone(f.agents)}, func() time.Time { return t0 })
	selectBead(t, m, "sample")
	r := m.sel()
	if r.agent == nil {
		t.Fatal("missing idle worker")
	}
	if detail := strings.Join(texts(detailLines(*r, nil, 80)), "\n"); !strings.Contains(detail, "A opens the free-text question") {
		t.Errorf("detail lost the retained action: %q", detail)
	}
	var preview strings.Builder
	for _, l := range m.decisionPreviewLines(*r, 80) {
		preview.WriteString(l.text)
		preview.WriteByte('\n')
	}
	if !strings.Contains(preview.String(), q.Summary()) {
		t.Errorf("wide preview lost the retained question: %q", preview.String())
	}
	press(t, m, "A", "r")
	if m.ask != nil || m.ans == nil || m.ans.kind != answerKindNeedsMe || m.ans.question.Hash != q.Hash {
		t.Fatalf("opened direct reply instead of retained question: %+v %+v", m.ans, m.ask)
	}
	m.env.answerNeedsMe = func(id, choice, text, expect string) (string, error) {
		return answerNeedsMeText(pe, id, choice, text, expect, "board", boardQuestionNotes)
	}
	press(t, m, "t")
	typeKeys(t, m, "inspect later\r")
	f.beads[0].Notes += "\nQUESTION: Different choice?"
	press(t, m, "y")
	if len(f.calls) != 1 || !strings.Contains(m.status, "question changed") {
		t.Fatalf("stale answer was not hash-checked: %q %v", m.status, f.calls)
	}
}

func TestBoardScopedResultCannotClearSibling(t *testing.T) {
	f, _, pe := sampleRunBoard(exampleRun)
	r := pendingBoardRun(exampleRun)
	if _, err := completeBoardRun(pe, "sample", r.target("sample"), "failed"); err != nil {
		t.Fatal(err)
	}
	receipt := strings.TrimPrefix(f.beads[0].Notes, exampleRun+"\n")
	for _, notes := range []string{exampleRun + "\nRUN: another\n" + receipt, exampleRun + "\n" + receipt + "\nRUN: another"} {
		if !hasPendingRun(notes) || !slices.Contains(extractPendingRunCommands(notes), "another") || pendingBoardRun(notes).problem == "" {
			t.Fatalf("sibling not held: %s", notes)
		}
	}
	for _, notes := range []string{exampleRun + "\nRAN: sample-check → done", f.beads[0].Notes + "\nNEEDS_ME ANSWERED: Wait"} {
		if _, ok := parseNeedsMeQuestion(boardQuestionNotes(notes)); ok {
			t.Fatalf("revived old choice: %s", notes)
		}
	}
}
