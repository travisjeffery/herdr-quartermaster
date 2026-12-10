package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// filterDecisionFleet is four structured decisions in a fixed queue order:
// alpha (P0), beta1 (P1, older), beta2 (P1), gamma (P2). Only the betas match
// "beta"; every title contains "fixture".
func filterDecisionFleet() *fakeBoard {
	q := func(id, title string, p int, age time.Duration, rec int) Bead {
		return Bead{
			ID: id, Title: title, Status: StatusNeedsMe, Priority: p, UpdatedAt: t0.Add(-age),
			Notes: fmt.Sprintf("QUESTION: Proceed with %s? Recommendation: %d — routine.\nOPTIONS:\n1. Proceed\n2. Hold\nCLASS: 3 — routine", id, rec),
		}
	}
	return &fakeBoard{beads: []Bead{
		q("bk-alpha", "Alpha rotate fixture key", 0, 50*time.Minute, 1),
		q("bk-beta1", "Beta tidy fixture docs", 1, 40*time.Minute, 2),
		q("bk-beta2", "Beta rename fixture flag", 1, 30*time.Minute, 1),
		q("bk-gamma", "Gamma archive fixture logs", 2, 20*time.Minute, 1),
	}}
}

// queueFilterModel is a board over f with inert recording callbacks and no
// refresh due, so only the keys a test presses change anything.
func queueFilterModel(t *testing.T, f *fakeBoard, sn *SnoozeState) *board {
	t.Helper()
	if sn == nil {
		sn = &SnoozeState{Version: 1, Beads: map[string]SnoozeEntry{}}
	}
	env := wireExtendedFakeEnv(f, f.env(), sn)
	m := newBoard(Config{Repo: "/r"}, env, boardData{Beads: slices.Clone(f.beads), Agents: slices.Clone(f.agents), BeadsAt: t0, Snooze: *sn}, func() time.Time { return t0 })
	m.agentsAt, m.localAt, m.beadsTried = t0, t0, t0
	return m
}

func queueIDs(m *board) []string {
	var ids []string
	for _, it := range m.queue {
		ids = append(ids, it.row.bead.ID)
	}
	return ids
}

func queueSelID(m *board) string {
	if it := m.queueSel(); it != nil {
		return it.row.bead.ID
	}
	return ""
}

func needsMeHash(t *testing.T, f *fakeBoard, id string) string {
	t.Helper()
	for _, b := range f.beads {
		if b.ID == id {
			q, ok := parseNeedsMeQuestion(b.Notes)
			if !ok {
				t.Fatalf("%s has no structured question", id)
			}
			return q.Hash
		}
	}
	t.Fatalf("no bead %s", id)
	return ""
}

// tap is a primary-button SGR press at 0-based screen col, row.
func tap(col, row int) string {
	return fmt.Sprintf("\x1b[<0;%d;%dM", col+1, row+1)
}

func drawnRow(t *testing.T, m *board, id string) int {
	t.Helper()
	for row, got := range m.hits.rowIDs {
		if got == id {
			return row
		}
	}
	t.Fatalf("%s not drawn in the queue (rows %v)", id, m.hits.rowIDs)
	return -1
}

func optionRow(t *testing.T, m *board, opt int) int {
	t.Helper()
	for row, n := range m.hits.optionRows {
		if n == opt {
			return row
		}
	}
	t.Fatalf("option %d not drawn (rows %v)", opt, m.hits.optionRows)
	return -1
}

func TestQueueFilterTypingEditsWithoutSideEffects(t *testing.T) {
	f := queueFixtureFleet()
	m := queueFilterModel(t, f, nil)
	press(t, m, "Q", "/")
	if !m.queueFilter.typing {
		t.Fatal("/ in the queue should start typing a filter")
	}
	listed := f.listed
	// Digits, answer/recommend/confirm/RUN keys, navigation and view keys all
	// type: none may pick, confirm, copy, snooze, open, refresh or leave.
	typed := "1f tzyAcpdolbHQqr?jkgGETN@LaCUSP9]["
	typeKeys(t, m, typed)
	if m.queueFilter.query != typed {
		t.Fatalf("query = %q, want %q", m.queueFilter.query, typed)
	}
	if len(f.calls) != 0 || m.ask != nil || m.ans != nil || m.pendingOpt != 0 || m.handoff != nil || m.quit {
		t.Fatalf("typing had side effects: calls=%v ask=%+v ans=%+v pendingOpt=%d quit=%v", f.calls, m.ask, m.ans, m.pendingOpt, m.quit)
	}
	if m.view != viewQueue || m.layout != layoutAuto || m.queueShowSnoozed || f.listed != listed || len(m.pendingAnswers) != 0 {
		t.Fatalf("typing changed board state: view=%v layout=%v snoozed=%v listed=%d->%d", m.view, m.layout, m.queueShowSnoozed, listed, f.listed)
	}
	// Arrows and other escape sequences neither type nor move.
	press(t, m, "\x1b[B", "\x1b[A", "\x1b[6~", "\t")
	if m.queueFilter.query != typed || !m.queueFilter.typing {
		t.Fatalf("escape sequences edited the query: %q typing=%v", m.queueFilter.query, m.queueFilter.typing)
	}
	// ^w, ⌫ and ^u edit like the board's filter.
	press(t, m, "\x7f")
	if m.queueFilter.query != typed[:len(typed)-1] {
		t.Fatalf("backspace: %q", m.queueFilter.query)
	}
	press(t, m, "\x15")
	if m.queueFilter.query != "" || len(m.queue) != 6 {
		t.Fatalf("^u should clear the query and show all 6, got %q %v", m.queueFilter.query, queueIDs(m))
	}
	if len(f.calls) != 0 {
		t.Fatalf("editing made calls: %v", f.calls)
	}
}

func TestQueueFilterMatchesIDAndTitleInQueueOrder(t *testing.T) {
	cases := []struct {
		query string
		want  []string
	}{
		{"deploy", []string{"bk-prompt"}},                                           // title word
		{"bk-run", []string{"bk-run"}},                                              // bead id
		{"PROD cleanup", []string{"bk-crit"}},                                       // every word, any case
		{"cleanup", []string{"bk-crit"}},                                            // snoozed bk-snoozed stays hidden
		{"bk-", []string{"bk-prompt", "bk-crit", "bk-decide", "bk-run", "bk-free"}}, // queue order kept
		{"aws", nil},   // only in the RUN note, not the id or title
		{"needs", nil}, // the section name is not searched
		{"   ", []string{"bk-prompt", "bk-crit", "bk-decide", "bk-run", "bk-free"}},
	}
	for _, c := range cases {
		f := queueFixtureFleet()
		sn := &SnoozeState{Version: 1, Beads: map[string]SnoozeEntry{"bk-snoozed": {Until: t0.Add(4 * time.Hour), CreatedAt: t0}}}
		m := queueFilterModel(t, f, sn)
		press(t, m, "Q", "/")
		typeKeys(t, m, c.query)
		press(t, m, "\r")
		if got := queueIDs(m); !slices.Equal(got, c.want) {
			t.Errorf("/%s: queue = %v, want %v", c.query, got, c.want)
		}
		if m.queueUnfiltered != 5 || m.queueSnoozed != 1 {
			t.Errorf("/%s: unfiltered=%d snoozed=%d, want 5 and 1", c.query, m.queueUnfiltered, m.queueSnoozed)
		}
	}
}

func TestQueueFilterEnterKeepsEscClearsAndStaysIndependent(t *testing.T) {
	f := queueFixtureFleet()
	m := queueFilterModel(t, f, nil)

	// The board's own filter narrows the list but never the queue.
	press(t, m, "/")
	typeKeys(t, m, "work")
	press(t, m, "\r", "Q")
	if len(m.queue) != 6 || m.queueFilter.query != "" || m.queueFilterActive() {
		t.Fatalf("board filter leaked into the queue: %v query=%q", queueIDs(m), m.queueFilter.query)
	}

	press(t, m, "/")
	typeKeys(t, m, "bk-d")
	press(t, m, "\r")
	if m.queueFilter.typing || m.queueFilter.query != "bk-d" || m.view != viewQueue || m.ans != nil || len(f.calls) != 0 {
		t.Fatalf("Enter should keep the filter without acting: typing=%v query=%q view=%v ans=%+v calls=%v", m.queueFilter.typing, m.queueFilter.query, m.view, m.ans, f.calls)
	}
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-decide"}) {
		t.Fatalf("queue = %v", got)
	}
	screen := strings.Join(screenLines(renderBoard(m, 100, 24)), "\n")
	if !strings.Contains(screen, "/bk-d  (esc clears)") || !strings.Contains(screen, "1 of 6 waiting") {
		t.Fatalf("kept filter not shown:\n%s", screen)
	}

	// Q leaves both filters as they were.
	press(t, m, "Q")
	if m.view != viewList || m.filter.query != "work" || m.queueFilter.query != "bk-d" {
		t.Fatalf("Q: view=%v board=%q queue=%q", m.view, m.filter.query, m.queueFilter.query)
	}
	if r := m.sel(); r == nil || r.bead.ID != "bk-work" {
		t.Fatalf("board filter selection changed: %+v", r)
	}
	if strings.Contains(strings.Join(screenLines(renderBoard(m, 100, 24)), "\n"), "/bk-d") {
		t.Fatal("the queue's filter drawn on the board")
	}
	// Esc on the board clears only the board's filter.
	press(t, m, "\x1b")
	if m.filter.query != "" || m.queueFilter.query != "bk-d" || m.view != viewList {
		t.Fatalf("board Esc: board=%q queue=%q view=%v", m.filter.query, m.queueFilter.query, m.view)
	}

	press(t, m, "Q")
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-decide"}) {
		t.Fatalf("kept queue filter lost on return: %v", got)
	}
	// Enter now opens the visible item; Esc returns with the filter kept.
	press(t, m, "\r")
	if m.view != viewAnswer || m.ans == nil || m.ans.beadID != "bk-decide" {
		t.Fatalf("open: view=%v ans=%+v", m.view, m.ans)
	}
	if title := m.titleLine(); !strings.Contains(title, "[1/1]") || !strings.Contains(title, "/bk-d") {
		t.Fatalf("answer title lacks the filtered position: %q", title)
	}
	press(t, m, "\x1b")
	if m.view != viewQueue || m.queueFilter.query != "bk-d" {
		t.Fatalf("Esc from answer: view=%v query=%q", m.view, m.queueFilter.query)
	}
	// Esc clears the kept filter before it leaves; the selection stays put.
	press(t, m, "\x1b")
	if m.view != viewQueue || m.queueFilter.query != "" || len(m.queue) != 6 || queueSelID(m) != "bk-decide" {
		t.Fatalf("Esc should clear first: view=%v query=%q queue=%v sel=%s", m.view, m.queueFilter.query, queueIDs(m), queueSelID(m))
	}
	press(t, m, "\x1b")
	if m.view != viewList {
		t.Fatalf("second Esc should leave the queue, view=%v", m.view)
	}

	// Esc while typing clears and stops typing without leaving.
	press(t, m, "Q", "/")
	typeKeys(t, m, "zzz")
	press(t, m, "\x1b")
	if m.view != viewQueue || m.queueFilter.typing || m.queueFilter.query != "" || len(m.queue) != 6 {
		t.Fatalf("typing Esc: view=%v typing=%v query=%q", m.view, m.queueFilter.typing, m.queueFilter.query)
	}
	if len(f.calls) != 0 {
		t.Fatalf("unexpected calls: %v", f.calls)
	}
}

func TestQueueFilterHomeEscClearsThenQQuits(t *testing.T) {
	f := queueFixtureFleet()
	m := queueFilterModel(t, f, nil)
	m.queueHome, m.view = true, viewQueue
	m.rebuildQueue()
	press(t, m, "/")
	typeKeys(t, m, "run")
	press(t, m, "\r", "\x1b")
	if m.quit || m.view != viewQueue || m.queueFilter.query != "" {
		t.Fatalf("--queue Esc should clear the kept filter first: quit=%v view=%v query=%q", m.quit, m.view, m.queueFilter.query)
	}
	press(t, m, "/")
	typeKeys(t, m, "q")
	if m.quit || m.queueFilter.query != "q" {
		t.Fatalf("typing q quit --queue: quit=%v query=%q", m.quit, m.queueFilter.query)
	}
	press(t, m, "\r", "q")
	if !m.quit {
		t.Fatal("q outside typing should still quit --queue")
	}
}

func TestQueueFilterZeroMatchesIsNotAnEmptyQueue(t *testing.T) {
	f := queueFixtureFleet()
	m := queueFilterModel(t, f, nil)
	press(t, m, "Q", "/")
	typeKeys(t, m, "nomatch")
	for _, w := range []int{60, 100, 140} {
		screen := strings.Join(screenLines(renderBoard(m, w, 24)), "\n")
		if !strings.Contains(screen, "/nomatch▏") || !strings.Contains(screen, "type an id or title") {
			t.Fatalf("w=%d: typing prompt not shown:\n%s", w, screen)
		}
		if !strings.Contains(screen, "no waiting item matches /nomatch") || strings.Contains(screen, "all caught up") {
			t.Fatalf("w=%d: zero matches drawn as an empty queue:\n%s", w, screen)
		}
		if !strings.Contains(screen, "0 of 6 waiting") {
			t.Fatalf("w=%d: title lacks the match count:\n%s", w, screen)
		}
	}
	press(t, m, "\r")
	if m.queueSel() != nil || m.queueCur != 0 {
		t.Fatalf("no item may be selected: cur=%d sel=%v", m.queueCur, m.queueSel())
	}
	// With nothing visible, no action key reaches a hidden item.
	press(t, m, "1", "2", "f", "\r", "A", " ", "t", "z", "y", "c", "p", "o", "l", "b", "a", "C", "S", "P", "U", "j", "G")
	if len(f.calls) != 0 || m.ask != nil || m.ans != nil || m.handoff != nil || m.view != viewQueue {
		t.Fatalf("an action reached a hidden item: calls=%v ask=%+v ans=%+v view=%v", f.calls, m.ask, m.ans, m.view)
	}

	// An empty queue says so, filter or not.
	empty := &fakeBoard{beads: []Bead{boardBead("bk-open", StatusInProgress, 2)}}
	m = queueFilterModel(t, empty, nil)
	press(t, m, "Q", "/")
	typeKeys(t, m, "nomatch")
	press(t, m, "\r")
	screen := strings.Join(screenLines(renderBoard(m, 100, 24)), "\n")
	if !strings.Contains(screen, "all caught up") || strings.Contains(screen, "no waiting item matches") {
		t.Fatalf("an empty queue drawn as zero matches:\n%s", screen)
	}
}

func TestQueueFilterRendersWithinWidthAtEveryLayout(t *testing.T) {
	for _, w := range []int{44, 60, 100, 140} {
		f := filterDecisionFleet()
		m := queueFilterModel(t, f, nil)
		press(t, m, "Q", "/")
		typeKeys(t, m, "beta")
		press(t, m, "\r")
		lines := screenLines(renderBoard(m, w, 24))
		screen := strings.Join(lines, "\n")
		for _, l := range lines {
			if n := visibleRuneLen(l); n > w {
				t.Errorf("w=%d: %d-rune line %q", w, n, l)
			}
		}
		if !strings.Contains(screen, "/beta") || !strings.Contains(screen, "2 of 4 waiting") || !strings.Contains(screen, "bk-beta1") || !strings.Contains(screen, "bk-beta2") {
			t.Fatalf("w=%d: filtered queue not drawn:\n%s", w, screen)
		}
		if strings.Contains(screen, "bk-alpha") || strings.Contains(screen, "bk-gamma") {
			t.Fatalf("w=%d: hidden item drawn:\n%s", w, screen)
		}
		for _, id := range m.hits.rowIDs {
			if !strings.HasPrefix(id, "bk-beta") {
				t.Fatalf("w=%d: hit target for hidden %s", w, id)
			}
		}
	}
}

func TestQueueFilterAnswersOnlyVisibleItems(t *testing.T) {
	f := filterDecisionFleet()
	beta1Hash, beta2Hash := needsMeHash(t, f, "bk-beta1"), needsMeHash(t, f, "bk-beta2")
	m := queueFilterModel(t, f, nil)
	press(t, m, "Q", "/")
	typeKeys(t, m, "beta")
	press(t, m, "\r")
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-beta1", "bk-beta2"}) || queueSelID(m) != "bk-beta1" {
		t.Fatalf("queue = %v sel %s", got, queueSelID(m))
	}

	// 1 confirms on the visible selection, never the more urgent hidden alpha,
	// and the answer carries that bead's own question hash.
	press(t, m, "1")
	if m.ask == nil || !strings.Contains(m.ask.prompt, "bk-beta1") || m.pendingOptBead != "bk-beta1" {
		t.Fatalf("1 should confirm on bk-beta1, got %+v", m.ask)
	}
	press(t, m, "y")
	want := fmt.Sprintf("answer-needs-me bk-beta1 choice=1 text=\"\" expect=%s", beta1Hash)
	if len(f.calls) != 1 || f.calls[0] != want {
		t.Fatalf("calls = %v, want [%s]", f.calls, want)
	}
	// Post-answer advancement stays inside the filter.
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-beta2"}) || queueSelID(m) != "bk-beta2" {
		t.Fatalf("after answering: queue = %v sel %s", got, queueSelID(m))
	}

	// f follows the visible item's recommendation; t and z target it too.
	press(t, m, "t")
	if m.ask == nil || !strings.Contains(m.ask.prompt, "custom answer for bk-beta2") {
		t.Fatalf("t should ask about bk-beta2, got %+v", m.ask)
	}
	press(t, m, "\x1b", "z")
	if m.ask == nil || !strings.Contains(m.ask.prompt, "snooze bk-beta2") {
		t.Fatalf("z should snooze bk-beta2, got %+v", m.ask)
	}
	press(t, m, "\x1b", "f")
	if m.ask == nil || !strings.Contains(m.ask.prompt, "bk-beta2: ★ 1.") {
		t.Fatalf("f should confirm bk-beta2's ★1, got %+v", m.ask)
	}
	press(t, m, "y")
	want = fmt.Sprintf("answer-needs-me bk-beta2 choice=1 text=\"\" expect=%s", beta2Hash)
	if len(f.calls) != 2 || f.calls[1] != want {
		t.Fatalf("calls = %v, want %s last", f.calls, want)
	}
	// Nothing matches now, but alpha and gamma still wait.
	if !m.queueNoMatches() || m.queueSel() != nil {
		t.Fatalf("want zero matches, got %v", queueIDs(m))
	}
	press(t, m, "1", "f", "\r")
	if len(f.calls) != 2 || m.ask != nil || m.ans != nil {
		t.Fatalf("an action reached a hidden item: calls=%v ask=%+v", f.calls, m.ask)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "bk-alpha") || strings.Contains(c, "bk-gamma") {
			t.Fatalf("a hidden item was answered: %v", f.calls)
		}
	}
}

func TestQueueFilterAnswerViewStepsAndAdvancesWithinFilter(t *testing.T) {
	f := filterDecisionFleet()
	m := queueFilterModel(t, f, nil)
	press(t, m, "Q", "/")
	typeKeys(t, m, "beta")
	press(t, m, "\r", "\r")
	if m.ans == nil || m.ans.beadID != "bk-beta1" || !strings.Contains(m.titleLine(), "[1/2]") {
		t.Fatalf("open: ans=%+v title=%q", m.ans, m.titleLine())
	}
	steps := []struct{ key, want string }{{"]", "bk-beta2"}, {"]", "bk-beta1"}, {"[", "bk-beta2"}, {"[", "bk-beta1"}}
	for _, s := range steps {
		press(t, m, s.key)
		if m.ans == nil || m.ans.beadID != s.want {
			t.Fatalf("%s: ans=%+v, want %s", s.key, m.ans, s.want)
		}
	}
	// ↵ follows beta1's ★2 and advances to beta2, skipping hidden gamma.
	press(t, m, "\r", "y")
	if m.view != viewAnswer || m.ans == nil || m.ans.beadID != "bk-beta2" {
		t.Fatalf("auto-advance left the filter: view=%v ans=%+v", m.view, m.ans)
	}
	press(t, m, "f", "y")
	if m.view != viewQueue || m.ans != nil || !strings.Contains(m.status, "no more items match /beta") {
		t.Fatalf("finishing the matches should return to the queue: view=%v ans=%+v status=%q", m.view, m.ans, m.status)
	}
	if len(f.calls) != 2 || !strings.Contains(f.calls[0], "bk-beta1 choice=2") || !strings.Contains(f.calls[1], "bk-beta2 choice=1") {
		t.Fatalf("calls = %v", f.calls)
	}
	// Clearing the filter shows the items it hid, untouched.
	press(t, m, "\x1b")
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-alpha", "bk-gamma"}) {
		t.Fatalf("after clearing: %v", got)
	}
}

func TestQueueFilterSelectionSurvivesRefreshReorderAndDeletion(t *testing.T) {
	f := filterDecisionFleet()
	m := queueFilterModel(t, f, nil)
	press(t, m, "Q", "/")
	typeKeys(t, m, "beta")
	press(t, m, "\r", "j")
	if queueSelID(m) != "bk-beta2" {
		t.Fatalf("sel %s", queueSelID(m))
	}
	refresh := func() { t.Helper(); drive(t, m, []cmd{m.loadBeads()}) }

	// A reorder keeps the selected bead, not its index.
	f.beads[2].Priority = 0
	refresh()
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-beta2", "bk-beta1"}) || queueSelID(m) != "bk-beta2" {
		t.Fatalf("reorder: %v sel %s", got, queueSelID(m))
	}
	// A new urgent item outside the filter stays hidden; one inside appears
	// in order without moving the selection.
	f.beads = append(f.beads,
		Bead{ID: "bk-delta", Title: "Delta urgent fixture", Status: StatusNeedsMe, Priority: 0, UpdatedAt: t0.Add(-time.Hour), Notes: "Which region first?"},
		Bead{ID: "bk-beta3", Title: "Beta urgent fixture", Status: StatusNeedsMe, Priority: 0, UpdatedAt: t0.Add(-2 * time.Hour), Notes: "Which flag name?"})
	refresh()
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-beta2", "bk-beta1", "bk-beta3"}) || queueSelID(m) != "bk-beta2" {
		t.Fatalf("new items: %v sel %s", got, queueSelID(m))
	}
	if m.queueUnfiltered != 6 || !strings.Contains(m.titleLine(), "3 of 6 waiting") {
		t.Fatalf("title %q unfiltered %d", m.titleLine(), m.queueUnfiltered)
	}
	// Deleting the selection clamps onto a visible item.
	f.beads = slices.DeleteFunc(f.beads, func(b Bead) bool { return b.ID == "bk-beta2" })
	refresh()
	if sel := queueSelID(m); sel != "bk-beta1" {
		t.Fatalf("after deletion sel %q, queue %v", sel, queueIDs(m))
	}
	press(t, m, "G")
	if queueSelID(m) != "bk-beta3" {
		t.Fatalf("G should reach the last visible item, got %s", queueSelID(m))
	}
	// Losing every match clamps to the no-match state, safely.
	for i := range f.beads {
		if strings.HasPrefix(f.beads[i].ID, "bk-beta") {
			f.beads[i].Status = StatusInProgress
		}
	}
	refresh()
	if !m.queueNoMatches() || m.queueCur != 0 || m.queueScroll != 0 || m.queueSel() != nil {
		t.Fatalf("no matches: queue %v cur %d scroll %d", queueIDs(m), m.queueCur, m.queueScroll)
	}
	_ = renderBoard(m, 140, 24) // the wide split with nothing selected must draw
	// And a matching item returning is selected.
	f.beads[1].Status = StatusNeedsMe
	refresh()
	if queueSelID(m) != "bk-beta1" {
		t.Fatalf("returning match not selected: %v", queueIDs(m))
	}

	// Editing the query keeps a still-matching selection, else picks the top.
	press(t, m, "/", "\x15")
	typeKeys(t, m, "fixture")
	if queueSelID(m) != "bk-beta1" {
		t.Fatalf("still-matching selection lost: %s in %v", queueSelID(m), queueIDs(m))
	}
	press(t, m, "\r", "G", "k")
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-alpha", "bk-beta1", "bk-gamma", "bk-delta"}) || queueSelID(m) != "bk-gamma" {
		t.Fatalf("/fixture: %v sel %s", got, queueSelID(m))
	}
	// "ta" hides gamma but keeps three: the top match is selected, not
	// whatever slid into gamma's old index.
	press(t, m, "/")
	typeKeys(t, m, " ta")
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-alpha", "bk-beta1", "bk-delta"}) || queueSelID(m) != "bk-alpha" || m.queueCur != 0 {
		t.Fatalf("a hidden selection should give way to the top match, got %s at %d in %v", queueSelID(m), m.queueCur, got)
	}
	if len(f.calls) != 0 {
		t.Fatalf("unexpected calls: %v", f.calls)
	}
}

func TestQueueFilterHonorsSnoozesAndPendingAnswers(t *testing.T) {
	f := filterDecisionFleet()
	sn := &SnoozeState{Version: 1, Beads: map[string]SnoozeEntry{"bk-beta1": {Until: t0.Add(4 * time.Hour), CreatedAt: t0}}}
	m := queueFilterModel(t, f, sn)
	press(t, m, "Q", "/")
	typeKeys(t, m, "beta")
	press(t, m, "\r")
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-beta2"}) || m.queueSnoozed != 1 {
		t.Fatalf("snoozed match shown: %v snoozed %d", got, m.queueSnoozed)
	}
	press(t, m, "H")
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-beta2", "bk-beta1"}) || !m.queue[1].snoozed {
		t.Fatalf("H: %v", got)
	}
	press(t, m, "H")

	// An in-flight answer marks the visible row, then the answered item leaves.
	press(t, m, "1")
	inFlight := m.key("y")
	if it := m.queueSel(); it == nil || it.row.bead.ID != "bk-beta2" || it.row.pending == nil {
		t.Fatalf("in-flight answer not shown on bk-beta2: %+v", it)
	}
	if !strings.Contains(strings.Join(screenLines(renderBoard(m, 100, 24)), "\n"), "bk-beta2") {
		t.Fatal("in-flight row hidden")
	}
	press(t, m, "1")
	if m.ask != nil {
		t.Fatalf("a second answer was offered while one is in flight: %+v", m.ask)
	}
	drive(t, m, inFlight)
	if !m.queueNoMatches() {
		t.Fatalf("answered item still visible: %v", queueIDs(m))
	}
	if len(f.calls) != 1 || !strings.Contains(f.calls[0], "bk-beta2") {
		t.Fatalf("calls = %v", f.calls)
	}
}

func TestQueueFilterMouseUsesDrawnIdentity(t *testing.T) {
	f := filterDecisionFleet()
	m := queueFilterModel(t, f, nil)
	press(t, m, "Q")
	_ = renderBoard(m, 100, 24)
	gammaRow, alphaRow, beta2Row := drawnRow(t, m, "bk-gamma"), drawnRow(t, m, "bk-alpha"), drawnRow(t, m, "bk-beta2")

	// While typing, taps and the wheel neither type nor act.
	press(t, m, "/")
	press(t, m, "\x1b[<65;5;5M", "\x1b[<64;5;5M", tap(2, gammaRow))
	if m.queueFilter.query != "" || queueSelID(m) != "bk-alpha" || m.ans != nil {
		t.Fatalf("mouse acted while typing: query=%q sel=%s ans=%+v", m.queueFilter.query, queueSelID(m), m.ans)
	}

	// The query hides alpha and gamma before the next draw: taps on their
	// stale rows are refused, and beta2's stale row finds beta2 by ID.
	typeKeys(t, m, "beta")
	press(t, m, "\r")
	press(t, m, tap(2, alphaRow))
	if queueSelID(m) != "bk-beta1" || !strings.Contains(m.status, "no longer in the queue view") {
		t.Fatalf("tap on hidden alpha: sel=%s status=%q", queueSelID(m), m.status)
	}
	press(t, m, tap(2, gammaRow))
	if queueSelID(m) != "bk-beta1" || m.ans != nil {
		t.Fatalf("tap on hidden gamma's index: sel=%s ans=%+v", queueSelID(m), m.ans)
	}
	press(t, m, tap(2, beta2Row))
	if queueSelID(m) != "bk-beta2" {
		t.Fatalf("tap on beta2's stale row selected %s", queueSelID(m))
	}
	press(t, m, tap(2, beta2Row))
	if m.view != viewAnswer || m.ans == nil || m.ans.beadID != "bk-beta2" {
		t.Fatalf("second tap should open bk-beta2: view=%v ans=%+v", m.view, m.ans)
	}
	press(t, m, "\x1b")

	// A refresh reorders before the next draw: the tap follows the bead.
	_ = renderBoard(m, 100, 24)
	beta1Row := drawnRow(t, m, "bk-beta1")
	f.beads[1].Priority = 3
	drive(t, m, []cmd{m.loadBeads()})
	if got := queueIDs(m); !slices.Equal(got, []string{"bk-beta2", "bk-beta1"}) {
		t.Fatalf("reorder: %v", got)
	}
	press(t, m, tap(2, beta1Row))
	if queueSelID(m) != "bk-beta1" {
		t.Fatalf("tap after reorder selected %s, want bk-beta1", queueSelID(m))
	}
	if len(f.calls) != 0 {
		t.Fatalf("unexpected calls: %v", f.calls)
	}
}

func TestQueueFilterWidePreviewOptionsTargetTheDrawnBead(t *testing.T) {
	f := filterDecisionFleet()
	m := queueFilterModel(t, f, nil)
	press(t, m, "Q", "/")
	typeKeys(t, m, "beta")
	press(t, m, "\r")
	_ = renderBoard(m, 140, 30)
	if m.hits.splitCol == 0 || m.hits.optionBead != "bk-beta1" {
		t.Fatalf("wide preview not drawn for bk-beta1: split=%d bead=%q", m.hits.splitCol, m.hits.optionBead)
	}
	opt1 := optionRow(t, m, 1)
	col := m.hits.splitCol + 4

	// The selection moves before the next draw: the drawn options are beta1's.
	press(t, m, "j")
	press(t, m, tap(col, opt1))
	if m.ask != nil || !strings.Contains(m.status, "queue changed") {
		t.Fatalf("stale option tap acted: ask=%+v status=%q", m.ask, m.status)
	}
	_ = renderBoard(m, 140, 30)
	press(t, m, tap(col, optionRow(t, m, 1)))
	if m.ask == nil || !strings.Contains(m.ask.prompt, "bk-beta2") {
		t.Fatalf("fresh option tap should confirm on bk-beta2, got %+v", m.ask)
	}
	press(t, m, "n")

	// A refresh drops the drawn bead: its options never apply to the next one.
	_ = renderBoard(m, 140, 30)
	opt1 = optionRow(t, m, 1)
	f.beads[2].Status = StatusInProgress
	drive(t, m, []cmd{m.loadBeads()})
	if queueSelID(m) != "bk-beta1" {
		t.Fatalf("sel %s", queueSelID(m))
	}
	press(t, m, tap(col, opt1))
	if m.ask != nil {
		t.Fatalf("option drawn for bk-beta2 applied to %s: %+v", queueSelID(m), m.ask)
	}
	if len(f.calls) != 0 {
		t.Fatalf("unexpected calls: %v", f.calls)
	}
}

func TestQueueFilterWidePreviewLoadsDetailsOnceTypingEnds(t *testing.T) {
	f := filterDecisionFleet()
	m := queueFilterModel(t, f, nil)
	press(t, m, "Q")
	_ = renderBoard(m, 140, 30)
	if effectiveLayout(m.layout, m.hits.width) != layoutWide {
		t.Fatalf("want the wide layout, width %d", m.hits.width)
	}
	press(t, m, "/")
	typeKeys(t, m, "beta")
	// Typing moved the selection but loads nothing per keystroke.
	if queueSelID(m) != "bk-beta1" || m.details["bk-beta1"] != nil {
		t.Fatalf("sel %s, details loaded while typing: %v", queueSelID(m), m.details["bk-beta1"])
	}
	press(t, m, "\r")
	if d := m.details["bk-beta1"]; d == nil || d.full == nil || d.full.ID != "bk-beta1" {
		t.Fatalf("Enter should load the new selection's details for the preview, got %+v", d)
	}
	// Esc clearing while typing loads the (unchanged or new) selection too.
	press(t, m, "/", "\x15")
	typeKeys(t, m, "gamma")
	if queueSelID(m) != "bk-gamma" || m.details["bk-gamma"] != nil {
		t.Fatalf("sel %s, details loaded while typing", queueSelID(m))
	}
	press(t, m, "\x1b")
	if d := m.details["bk-gamma"]; d == nil || d.full == nil {
		t.Fatalf("Esc should load the selection's details, got %+v", d)
	}
	if len(f.calls) != 0 {
		t.Fatalf("unexpected calls: %v", f.calls)
	}
}

func TestQueueFilterTypingNeverTrapsAnotherView(t *testing.T) {
	f := filterDecisionFleet()
	m := queueFilterModel(t, f, nil)
	press(t, m, "Q", "/")
	typeKeys(t, m, "beta")
	// Were the view ever to change mid-edit, the next key drives that view
	// instead of typing invisibly; the query is kept.
	m.view = viewList
	before := m.cur
	press(t, m, "j")
	if m.queueFilter.typing || m.queueFilter.query != "beta" || m.cur == before {
		t.Fatalf("typing trapped the list: typing=%v query=%q cur %d->%d", m.queueFilter.typing, m.queueFilter.query, before, m.cur)
	}
	if h := m.hintFor(100); strings.Contains(h, "type an id or title") {
		t.Fatalf("list shows the queue typing hint: %q", h)
	}
}

func TestQueueFilterConfirmationCancelsBeforeTyping(t *testing.T) {
	f := filterDecisionFleet()
	m := queueFilterModel(t, f, nil)
	press(t, m, "Q", "1")
	if m.ask == nil {
		t.Fatal("1 should confirm")
	}
	// A pending confirmation eats / as a cancel; it never starts a filter or
	// sends the answer.
	press(t, m, "/")
	if m.ask != nil || m.queueFilter.typing || len(f.calls) != 0 || m.pendingOpt != 0 {
		t.Fatalf("/ during a confirmation: ask=%+v typing=%v calls=%v", m.ask, m.queueFilter.typing, f.calls)
	}
	press(t, m, "/", "y", "\r")
	if m.queueFilter.query != "y" || len(f.calls) != 0 {
		t.Fatalf("y while typing answered: query=%q calls=%v", m.queueFilter.query, f.calls)
	}
}

func TestQueueFilterHelpAndHints(t *testing.T) {
	f := queueFixtureFleet()
	m := queueFilterModel(t, f, nil)
	press(t, m, "Q")
	if h := m.hintFor(100); !strings.Contains(h, "/ filter") {
		t.Errorf("queue hint lacks / filter: %q", h)
	}
	if h := m.hintFor(60); !strings.Contains(h, "/ find") || visibleRuneLen(h) > boardCompactMaxW {
		t.Errorf("compact queue hint: %q", h)
	}
	press(t, m, "/")
	if h := m.hintFor(100); !strings.Contains(h, "↵ keep") || !strings.Contains(h, "esc clear") {
		t.Errorf("typing hint: %q", h)
	}
	press(t, m, "\x1b", "?")
	help := strings.Join(helpLinesFor(viewQueue), "\n")
	if m.view != viewHelp || !strings.Contains(help, "filter by bead id or title") || !strings.Contains(help, "esc first clears a kept filter") {
		t.Errorf("queue help lacks the filter: view=%v\n%s", m.view, help)
	}
	press(t, m, "x")
	if m.view != viewQueue {
		t.Errorf("help should return to the queue, got %v", m.view)
	}
}
