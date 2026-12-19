package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func testBoard() []boardRow {
	th := thread(task(StatusInProgress), agent("working", 1), openPR())
	th.PR.URL = "https://github.com/acme/widgets/pull/7"
	th.Linear = "INF-42"
	r := boardRow{task: th.Task, agent: th.Agent, line: stateLine(th)}
	r.search = searchText("threads", th.Task.ID, th.Task.Title, th.Agent.Name, r.line, "#7 "+th.PR.URL, th.Linear)
	next := Task{ID: "backend-cd34", Title: "Rotate the keys", Priority: 1, Type: "task"}
	ready := Task{ID: "backend-ef56", Title: "Tidy the docs", Priority: 3, Type: "chore"}
	return []boardRow{
		{header: "threads"},
		r,
		{header: "next"},
		{task: next, search: searchText("next", next.ID, next.Title, "P1 task")},
		{header: "ready"},
		{task: ready, search: searchText("ready", ready.ID, ready.Title, "P3 chore")},
	}
}

func shown(rows []boardRow) []string {
	var out []string
	for _, r := range rows {
		if r.header != "" {
			out = append(out, "["+r.header+"]")
		} else {
			out = append(out, r.task.ID)
		}
	}
	return out
}

func TestFilterRows(t *testing.T) {
	cases := []struct {
		query string
		want  []string
	}{
		{"", []string{"[threads]", "backend-ab12", "[next]", "backend-cd34", "[ready]", "backend-ef56"}},
		{"ROTATE", []string{"[next]", "backend-cd34"}},     // title, any case
		{"ef56", []string{"[ready]", "backend-ef56"}},      // id
		{"inf-42", []string{"[threads]", "backend-ab12"}},  // Linear key
		{"#7", []string{"[threads]", "backend-ab12"}},      // PR number
		{"widgets", []string{"[threads]", "backend-ab12"}}, // PR repo
		{"working", []string{"[threads]", "backend-ab12"}}, // group
		{"ready", []string{"[ready]", "backend-ef56"}},     // section
		{"the next", []string{"[next]", "backend-cd34"}},   // every word, anywhere
		{"nomatch", nil},
	}
	for _, c := range cases {
		if got := shown(filterRows(testBoard(), c.query)); !slices.Equal(got, c.want) {
			t.Errorf("filter %q = %v, want %v", c.query, got, c.want)
		}
	}
}

func TestFilteredSelectionSkipsHeaders(t *testing.T) {
	rows := filterRows(testBoard(), "tidy")
	if cur := nextSelectable(rows, 0, 1); cur != 1 || rows[cur].task.ID != "backend-ef56" {
		t.Fatalf("selection = %d, want the only match", cur)
	}
	if cur := nextSelectable(filterRows(testBoard(), "nomatch"), 0, 1); cur != -1 {
		t.Fatalf("selection on an empty board = %d, want -1", cur)
	}
}

func TestBoardFilterKeys(t *testing.T) {
	f := boardFilter{typing: true}
	for _, k := range []string{"a", "b", "É", "\x1b[A", "\x7f"} {
		f.key(k)
	}
	if f.query != "ab" || !f.typing {
		t.Fatalf("after typing = %+v, want query ab still typing", f)
	}
	f.key("\r")
	if f.query != "ab" || f.typing {
		t.Fatalf("enter = %+v, want query kept and typing off", f)
	}
	f = boardFilter{query: "ab", typing: true}
	if !f.key("\x1b") || f.query != "" || f.typing {
		t.Fatalf("esc = %+v, want cleared", f)
	}
	f = boardFilter{query: "a", typing: true}
	if f.key("\x7f"); f.key("\x7f") {
		t.Fatal("backspace on an empty query reported a change")
	}
}

func TestSplitKeys(t *testing.T) {
	keys, rest := splitKeys([]byte("/wid\x1b[Aé\r\x1b\x7f"))
	want := []string{"/", "w", "i", "d", "\x1b[A", "é", "\r", "\x1b", "\x7f"}
	if !slices.Equal(keys, want) || rest != nil {
		t.Fatalf("splitKeys = %q rest %q, want %q", keys, rest, want)
	}
	// A rune split across reads waits for its tail.
	e := []byte("é")
	keys, rest = splitKeys(append([]byte("a"), e[0]))
	if !slices.Equal(keys, []string{"a"}) || string(rest) != string(e[:1]) {
		t.Fatalf("split rune: keys %q rest %q", keys, rest)
	}
	if keys, _ = splitKeys(append(rest, e[1])); !slices.Equal(keys, []string{"é"}) {
		t.Fatalf("rejoined rune: %q", keys)
	}
}

func TestPastedFilterIsTypedAndKept(t *testing.T) {
	f := boardFilter{typing: true}
	keys, _ := splitKeys([]byte("widgets\r"))
	for _, k := range keys {
		f.key(k)
	}
	if f.query != "widgets" || f.typing {
		t.Fatalf("pasted filter = %+v, want widgets kept", f)
	}
}

// testDetailRow is the first thread of testBoard as loadBoard builds it from a
// ticker state: a picked PR with checks, a merged one, and a noted PR the
// ticker never looked up.
func testDetailRow() (boardRow, *taskDetail) {
	r := testBoard()[1]
	r.task.Notes = "started\nPR: https://github.com/acme/widgets/pull/7\nRUN: make deploy\nwhy: needs prod creds\nPR: https://github.com/acme/other/pull/3"
	r.run = "make deploy"
	r.linear = "INF-42"
	st := TickerState{
		PRs: map[string]PR{r.task.ID: {Number: 7, Title: "INF-42: Fix the thing", URL: "https://github.com/acme/widgets/pull/7", State: "OPEN", IsDraft: true,
			MergeState: "BLOCKED", ReviewDecision: "REVIEW_REQUIRED",
			Checks: []Check{{Name: "lint", Status: "COMPLETED", Conclusion: "FAILURE"}, {Name: "test", Status: "IN_PROGRESS"}, {Name: "build", Status: "COMPLETED", Conclusion: "SUCCESS"}}}},
		MergedPRs: map[string][]PR{r.task.ID: {{Number: 5, URL: "https://github.com/acme/widgets/pull/5", State: "MERGED", Title: "First half"}}},
	}
	r.prs = linkedPRs(st, r.task)
	r.moves = []string{"INF-42 → In Review (PR #7 open)"}
	full := r.task
	full.Description = strings.Repeat("A long description line that wraps. ", 40)
	full.Parent = "backend-ab"
	full.Labels = []string{"repo:widgets"}
	d := &taskDetail{
		full:     &full,
		tail:     tailLines("output one\n─────\n> prompt\n\n\n", detailTailLines),
		tailDone: true,
		inbox:    []InboxItem{{Event: Event{Task: r.task.ID, Kind: EventFailing, Summary: "PR #7 checks failing: lint", At: t0}}},
	}
	return r, d
}

func texts(lines []styledLine) []string {
	var out []string
	for _, l := range lines {
		out = append(out, l.text)
	}
	return out
}

func TestLinkedPRs(t *testing.T) {
	r, _ := testDetailRow()
	var got []string
	for _, pr := range r.prs {
		got = append(got, prSummary(pr))
	}
	want := []string{
		"acme/widgets#7 · open · draft · blocked · review required · checks 1 failing (lint), 1 running, 1 passed",
		"acme/widgets#5 · merged",
		"acme/other#3 · not looked up yet", // noted, never looked up: still openable
	}
	if !slices.Equal(got, want) {
		t.Fatalf("linked PRs =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// A noted PR the ticker did look up comes from noted_prs.
	st := TickerState{Noted: map[string]PR{"https://github.com/acme/other/pull/3": {Number: 3, URL: "https://github.com/acme/other/pull/3", State: "CLOSED"}}}
	if prs := linkedPRs(st, r.task); len(prs) != 2 || prs[1].State != "CLOSED" {
		t.Fatalf("noted lookup = %+v", prs)
	}
}

func TestDetailLines(t *testing.T) {
	r, d := testDetailRow()
	got := strings.Join(texts(detailLines(r, d, 80)), "\n")
	for _, want := range []string{
		"backend-ab12 · in_progress · P0 · labels repo:widgets · parent backend-ab",
		"Fix the thing",
		"Description\n  A long description",
		"  … 10 more lines (b shows all)",
		"Latest note\n  PR: https://github.com/acme/other/pull/3",
		"History (4 earlier notes, newest first)\n  why: needs prod creds\n  RUN: make deploy\n",
		"  run: make deploy (p copies)",
		"PRs\n  acme/widgets#7 · open · draft",
		"    INF-42: Fix the thing",
		"Linear\n  INF-42\n  expected: INF-42 → In Review (PR #7 open)",
		"Agent backend-ab12 · claude working\n  output one\n  > prompt\n",
		"Inbox (1)\n  " + t0.Local().Format("15:04") + " [checks_failing] PR #7 checks failing: lint",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("detail lacks %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "A long description line"); n == 0 {
		t.Fatal("no description")
	}
}

func TestDetailLinesLoading(t *testing.T) {
	r, _ := testDetailRow()
	got := strings.Join(texts(detailLines(r, nil, 80)), "\n")
	for _, want := range []string{"Description\n  loading…", "claude working\n  reading…"} {
		if !strings.Contains(got, want) {
			t.Errorf("loading detail lacks %q:\n%s", want, got)
		}
	}
	// A working agent whose read failed shows nothing rather than an error.
	got = strings.Join(texts(detailLines(r, &taskDetail{tailDone: true}, 80)), "\n")
	if !strings.HasSuffix(got, "claude working") {
		t.Errorf("failed read of a working agent:\n%s", got)
	}
}

func TestDetailLinesNarrow(t *testing.T) {
	r, d := testDetailRow()
	for _, w := range []int{20, 33} {
		for _, l := range detailLines(r, d, w) {
			// The agent's screen is cut at draw time, not wrapped.
			if n := utf8.RuneCountInString(l.text); n > w && !strings.HasPrefix(l.text, "  output") {
				t.Errorf("width %d: %d-rune line %q", w, n, l.text)
			}
		}
	}
}

var ansiSeq = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

func TestRenderBoardWithDetail(t *testing.T) {
	r, d := testDetailRow()
	m := testModel(t, nil)
	m.rows = testBoard()
	m.rows[1] = r
	m.cur = 1
	m.view = viewDetail
	m.details[r.task.ID] = d
	const w, hgt = 60, 18
	lines := screenLines(renderBoard(m, w, hgt))
	if len(lines) != hgt {
		t.Fatalf("%d lines, want %d", len(lines), hgt)
	}
	// Title, then the list (a third of the body), then the rule and the pane.
	if !strings.HasPrefix(lines[1], "threads") || !strings.Contains(lines[2], "backend-ab12") || !strings.HasPrefix(lines[5], "───") {
		t.Fatalf("list then rule, got:\n%s", strings.Join(lines[:6], "\n"))
	}
	screen := strings.Join(lines, "\n")
	if !strings.Contains(screen, "… more below (J scrolls, b shows the task in full)") {
		t.Error("an overflowing pane doesn't say it was cut")
	}
	if !strings.Contains(screen, "J/K scroll") {
		t.Error("no detail key hint")
	}
	for _, l := range lines {
		if n := utf8.RuneCountInString(l); n > w {
			t.Errorf("%d-rune line %q", n, l)
		}
	}
	// Without a pane, the list keeps the whole body.
	m.view = viewList
	if plain := renderBoard(m, w, hgt); strings.Contains(plain, "───") {
		t.Error("rule drawn without a pane")
	}
}

// screenLines is a rendered screen as plain lines.
func screenLines(screen string) []string {
	return strings.Split(ansiSeq.ReplaceAllString(screen, ""), "\r\n")
}

func TestWaitingNotes(t *testing.T) {
	cases := []struct {
		notes []string
		want  int
	}{
		{nil, 0},
		{[]string{"one"}, 1},
		{[]string{"a", "b", "c"}, 2},
		{[]string{"Question: per key or per IP? (a) key (b) IP", "progress", "more progress", "pending your a/b"}, 4},
		{[]string{"old?", "x", "y", "z", "w"}, 2}, // past four notes back: just the last two
		{[]string{"RUN: make deploy", "why: prod creds"}, 2},
	}
	for _, c := range cases {
		if got := waitingNotes(c.notes); got != c.want {
			t.Errorf("waitingNotes(%q) = %d, want %d", c.notes, got, c.want)
		}
	}
}

func TestTailLines(t *testing.T) {
	screen := "one\ntwo  \n╭────╮\n│    │\nthree\n  ⏵⏵ auto mode on\n\n\n"
	if got := tailLines(screen, 3); !slices.Equal(got, []string{"two", "three", "  ⏵⏵ auto mode on"}) {
		t.Fatalf("tailLines = %q", got)
	}
	if got := tailLines("", 3); len(got) != 0 {
		t.Fatalf("empty screen = %q", got)
	}
}

func TestLinearURL(t *testing.T) {
	notes := "Linear: https://linear.app/acme/issue/INF-9/other\nLinear: https://linear.app/acme/issue/INF-42/fix-the-thing"
	if got := linearURL("INF-42", notes, "fallback"); got != "https://linear.app/acme/issue/INF-42" {
		t.Errorf("noted link = %q", got)
	}
	if got := linearURL("INF-7", notes, "acme"); got != "https://linear.app/acme/issue/INF-7" {
		t.Errorf("built link = %q", got)
	}
	if got := linearURL("INF-7", "", ""); got != "" {
		t.Errorf("no workspace = %q", got)
	}
}

func TestWrap(t *testing.T) {
	got := wrap("the quick brown fox\n\nhttps://example.com/long", 10)
	want := []string{"the quick", "brown fox", "", "https://ex", "ample.com/", "long"}
	if !slices.Equal(got, want) {
		t.Fatalf("wrap = %q, want %q", got, want)
	}
}

func TestRebuildKeepsCursorInSectionWhenTaskMovesOrLeaves(t *testing.T) {
	question := func(label string) string {
		return "QUESTION: " + label + "? Recommendation: 1 — proceed.\nOPTIONS:\n1. Proceed\n2. Hold\nCLASS: 3 — routine"
	}
	makeFleet := func() *fakeBoard {
		return &fakeBoard{
			tasks: []Task{
				{ID: "bk-n1", Title: "Need 1", Status: StatusNeedsMe, Priority: 1, Notes: question("First"), UpdatedAt: t0},
				{ID: "bk-n2", Title: "Need 2", Status: StatusNeedsMe, Priority: 2, Notes: question("Second"), UpdatedAt: t0},
				{ID: "bk-n3", Title: "Need 3", Status: StatusNeedsMe, Priority: 3, Notes: question("Third"), UpdatedAt: t0},
				boardTask("bk-w1", StatusInProgress, 1),
				boardTask("bk-w2", StatusInProgress, 2),
				boardTask("bk-b1", StatusOpen, 1),
				boardTask("bk-b2", StatusOpen, 2),
			},
			agents: []Agent{
				{Name: "bk-n1", Kind: "pi", Status: "idle", PaneID: "w:p1"},
				{Name: "bk-n2", Kind: "pi", Status: "idle", PaneID: "w:p2"},
				{Name: "bk-n3", Kind: "pi", Status: "idle", PaneID: "w:p3"},
				{Name: "bk-w1", Kind: "pi", Status: "working", PaneID: "w:p4"},
				{Name: "bk-w2", Kind: "pi", Status: "working", PaneID: "w:p5"},
			},
		}
	}

	// 1. Answering the middle needs_me item moves it to idle; cursor stays in
	// needs you on the next item (bk-n3), never following bk-n2 down to idle.
	f := makeFleet()
	m := testModel(t, f)
	selectTask(t, m, "bk-n2")
	press(t, m, "1", "y")
	if r := m.sel(); r == nil || r.task.ID != "bk-n3" || r.group != GroupNeedsYou {
		t.Fatalf("after answering middle needs_me item, selected %+v, want bk-n3 in needs you", r)
	}

	// 2. Answering the last remaining item in needs you (bk-n3) moves cursor to
	// the previous item in needs you (bk-n1), never following bk-n3 or resetting.
	press(t, m, "1", "y")
	if r := m.sel(); r == nil || r.task.ID != "bk-n1" || r.group != GroupNeedsYou {
		t.Fatalf("after answering last needs_me item, selected %+v, want bk-n1 in needs you", r)
	}

	// 3. Closing the last item at the bottom of the board (bk-b2 in backlog)
	// keeps cursor in backlog on bk-b1 instead of jumping back to index 0.
	f = makeFleet()
	env := f.env()
	env.close = func(id, reason string) error {
		f.tasks = slices.DeleteFunc(f.tasks, func(b Task) bool { return b.ID == id })
		return nil
	}
	m = newBoard(Config{}, env, boardData{Tasks: slices.Clone(f.tasks), Agents: slices.Clone(f.agents), TasksAt: t0}, func() time.Time { return t0 })
	m.agentsAt, m.localAt, m.tasksTried = t0, t0, t0
	selectTask(t, m, "bk-b2")
	press(t, m, "C")
	typeText(t, m, "done\r")
	press(t, m, "y")
	if r := m.sel(); r == nil || r.task.ID != "bk-b1" || r.group != sectionBacklog {
		t.Fatalf("after closing last backlog item, selected %+v, want bk-b1 in backlog", r)
	}

	// 4. Closing the sole remaining item in backlog empties that section; cursor
	// stays on the nearest selectable row (bk-w2) instead of jumping to index 0.
	press(t, m, "C")
	typeText(t, m, "done\r")
	press(t, m, "y")
	if r := m.sel(); r == nil || r.task.ID != "bk-w2" {
		t.Fatalf("after emptying bottom section, selected %+v, want nearest row bk-w2 (not top)", r)
	}

	// 5. Filtered view: when the selected item disappears from the filtered list,
	// cursor stays at the next item in that section instead of resetting to 0.
	f = makeFleet()
	m = testModel(t, f)
	press(t, m, "/")
	typeText(t, m, "needs_me\r")
	selectTask(t, m, "bk-n2")
	press(t, m, "1", "y")
	if r := m.sel(); r == nil || r.task.ID != "bk-n3" {
		t.Fatalf("filtered needs_me after answering bk-n2: selected %+v, want bk-n3", r)
	}
	press(t, m, "1", "y")
	if r := m.sel(); r == nil || r.task.ID != "bk-n1" {
		t.Fatalf("filtered needs_me after answering last bk-n3: selected %+v, want bk-n1", r)
	}

	// 6. Normal background refresh where the selected task stays in its section
	// keeps tracking that exact task ID even when another item appears above it.
	f = makeFleet()
	m = testModel(t, f)
	selectTask(t, m, "bk-n2")
	f.tasks = append([]Task{{ID: "bk-n0", Title: "Urgent", Status: StatusNeedsMe, Priority: 0, Notes: question("Zero"), UpdatedAt: t0}}, f.tasks...)
	drive(t, m, []cmd{m.loadTasks()})
	if r := m.sel(); r == nil || r.task.ID != "bk-n2" {
		t.Fatalf("background refresh lost tracked task bk-n2: got %+v", r)
	}
}

func TestRebuildDoesNotYankCursorIfUserMovedBeforeAsyncReload(t *testing.T) {
	qNote := "QUESTION: Ship it? Recommendation: 1 — ready.\nOPTIONS:\n1. Ship\n2. Wait\nCLASS: 3 — routine"
	f := &fakeBoard{
		tasks: []Task{
			{ID: "bk-n1", Title: "Need 1", Status: StatusNeedsMe, Priority: 1, Notes: qNote, UpdatedAt: t0},
			{ID: "bk-n2", Title: "Need 2", Status: StatusNeedsMe, Priority: 2, Notes: qNote, UpdatedAt: t0},
			{ID: "bk-n3", Title: "Need 3", Status: StatusNeedsMe, Priority: 3, Notes: qNote, UpdatedAt: t0},
			boardTask("bk-w1", StatusInProgress, 1),
		},
		agents: []Agent{
			{Name: "bk-n1", Kind: "pi", Status: "idle", PaneID: "w:p1"},
			{Name: "bk-w1", Kind: "pi", Status: "working", PaneID: "w:p2"},
		},
	}
	m := testModel(t, f)
	selectTask(t, m, "bk-n1")

	// Start answering bk-n1 without running its async command yet.
	press(t, m, "1")
	inFlight := m.key("y")
	if len(inFlight) == 0 {
		t.Fatal("expected async answer command")
	}

	// User navigates away to bk-n3 while bk-n1's answer is still in flight.
	press(t, m, "j", "j")
	if r := m.sel(); r == nil || r.task.ID != "bk-n3" {
		t.Fatalf("expected cursor on bk-n3 before async completion, got %+v", r)
	}

	// Async doneMsg + tasksMsg reload now complete (moving bk-n1 out of needs you).
	drive(t, m, inFlight)
	if r := m.sel(); r == nil || r.task.ID != "bk-n3" {
		t.Fatalf("async answer completion yanked cursor from bk-n3 to %+v", r)
	}

	// Also test moving across sections (onto bk-w1) while bk-n2's answer is in flight.
	selectTask(t, m, "bk-n2")
	press(t, m, "1")
	inFlight = m.key("y")
	selectTask(t, m, "bk-w1")
	drive(t, m, inFlight)
	if r := m.sel(); r == nil || r.task.ID != "bk-w1" {
		t.Fatalf("async answer completion yanked cursor from bk-w1 to %+v", r)
	}
}

func TestRebuildPreservesScrollOffsetSmoothly(t *testing.T) {
	qNote := "QUESTION: Approve? Recommendation: 1 — yes.\nOPTIONS:\n1. Yes\n2. No\nCLASS: 3 — routine"
	var tasks []Task
	tasks = append(tasks,
		Task{ID: "bk-a1", Title: "Need 1", Status: StatusNeedsMe, Priority: 1, Notes: qNote, UpdatedAt: t0},
		Task{ID: "bk-a2", Title: "Need 2", Status: StatusNeedsMe, Priority: 2, Notes: qNote, UpdatedAt: t0},
	)
	for i := range 20 {
		tasks = append(tasks, boardTask(fmt.Sprintf("bk-z%02d", i), StatusOpen, 2))
	}
	f := &fakeBoard{tasks: tasks}
	m := testModel(t, f)

	// Render a compact viewport (height 12 -> body 8) and scroll deep into backlog.
	selectTask(t, m, "bk-z10")
	_ = renderBoard(m, 90, 12)
	if m.listScroll == 0 {
		t.Fatalf("expected non-zero listScroll when viewing bk-z10, got %d", m.listScroll)
	}
	// Step up two rows so bk-z08 sits cleanly inside the middle of the viewport.
	press(t, m, "k", "k")
	_ = renderBoard(m, 90, 12)
	beforeScroll := m.listScroll
	beforeRel := m.cur - m.listScroll

	// Background refresh removes bk-a1 above the viewport (moves it out of needs you).
	f.tasks[0].Status = StatusClosed
	drive(t, m, []cmd{m.loadTasks()})
	if r := m.sel(); r == nil || r.task.ID != "bk-z08" {
		t.Fatalf("selected task changed across refresh: %+v", r)
	}
	if gotRel := m.cur - m.listScroll; gotRel != beforeRel {
		t.Fatalf("viewport jumped: relative cursor row changed from %d to %d (scroll %d -> %d)", beforeRel, gotRel, beforeScroll, m.listScroll)
	}

	// Closing the selected item in the scrolled backlog keeps both cursor and
	// scroll offset anchored cleanly at the user's place.
	scrollBeforeClose := m.listScroll
	f.tasks = slices.DeleteFunc(f.tasks, func(b Task) bool { return b.ID == "bk-z08" })
	drive(t, m, []cmd{m.loadTasks()})
	if r := m.sel(); r == nil || r.task.ID != "bk-z09" {
		t.Fatalf("after bk-z08 left backlog, selected %+v, want bk-z09", r)
	}
	if m.listScroll != scrollBeforeClose {
		t.Fatalf("scroll offset jumped on in-viewport removal: got %d, want %d", m.listScroll, scrollBeforeClose)
	}
}

func TestQueuePreservesCursorPositionOnAnswerAndSnooze(t *testing.T) {
	qNote := "QUESTION: Decide? Recommendation: 1 — ok.\nOPTIONS:\n1. Ok\n2. Skip\nCLASS: 3 — routine"
	f := &fakeBoard{
		tasks: []Task{
			{ID: "bk-q1", Title: "Q1", Status: StatusNeedsMe, Priority: 1, Notes: qNote, UpdatedAt: t0.Add(-40 * time.Minute)},
			{ID: "bk-q2", Title: "Q2", Status: StatusNeedsMe, Priority: 1, Notes: qNote, UpdatedAt: t0.Add(-30 * time.Minute)},
			{ID: "bk-q3", Title: "Q3", Status: StatusNeedsMe, Priority: 1, Notes: qNote, UpdatedAt: t0.Add(-20 * time.Minute)},
			{ID: "bk-q4", Title: "Q4", Status: StatusNeedsMe, Priority: 1, Notes: qNote, UpdatedAt: t0.Add(-10 * time.Minute)},
		},
	}
	sn := &SnoozeState{Version: 1, Tasks: map[string]SnoozeEntry{}}
	env := wireExtendedFakeEnv(f, f.env(), sn)
	m := newBoard(Config{Repo: "/r"}, env, boardData{Tasks: slices.Clone(f.tasks), TasksAt: t0}, func() time.Time { return t0 })
	m.agentsAt, m.localAt, m.tasksTried = t0, t0, t0

	press(t, m, "Q", "j", "j") // select bk-q3 (index 2)
	if it := m.queueSel(); it == nil || it.row.task.ID != "bk-q3" {
		t.Fatalf("expected bk-q3 selected, got %+v", it)
	}

	// Answering bk-q3 keeps cursor at index 2 (bk-q4), not jumping back to index 0 (bk-q1).
	press(t, m, "1", "y")
	if it := m.queueSel(); it == nil || it.row.task.ID != "bk-q4" {
		t.Fatalf("after answering bk-q3 in queue, selected %+v, want bk-q4", it)
	}

	// Snoozing the last item (bk-q4) keeps cursor on the previous item (bk-q2), not index 0.
	press(t, m, "z", "1")
	if it := m.queueSel(); it == nil || it.row.task.ID != "bk-q2" {
		t.Fatalf("after snoozing last queue item bk-q4, selected %+v, want bk-q2", it)
	}

	// Moving away while an answer is in flight does not yank queueCur when doneMsg arrives.
	press(t, m, "g") // bk-q1
	press(t, m, "1")
	inFlight := m.key("y")
	press(t, m, "j") // move to bk-q2 while bk-q1 is in flight
	drive(t, m, inFlight)
	if it := m.queueSel(); it == nil || it.row.task.ID != "bk-q2" {
		t.Fatalf("async queue completion yanked cursor from bk-q2 to %+v", it)
	}
}

func TestV2AuthB_BoardCompleteRunNoBlankOkAndBulkGCPerTaskCapabilities(t *testing.T) {
	// completeBoardRun rejects a blank result rather than defaulting to ok.
	if _, err := completeBoardRun(promptEnv{cfg: Config{}}, "work-0142", boardRunSelection{}, ""); err == nil {
		t.Fatalf("completeBoardRun accepted blank result")
	}
}

func TestBoardDispatchUnderPiRPCDefault(t *testing.T) {
	cfg := defaultConfig()
	cfg.WorkerBackend = rpcBackend
	cfg.Roles = map[string]RoleConfig{
		"browser": {Agent: "claude"},
	}

	makeBoard := func(f *fakeBoard, nativeWorkers map[string]rpcVisibility, nativeLoads *int) *board {
		env := f.env()
		env.dispatch = func(id, kind, role string, focus bool) (string, error) {
			f.calls = append(f.calls, fmt.Sprintf("dispatch %s kind=%s role=%s focus=%t", id, kind, role, focus))
			if !focus {
				nativeWorkers[id] = rpcVisibility{
					State:     "running",
					Connected: true,
					Observed:  t0,
				}
				return fmt.Sprintf("started pi-rpc on %s (branch test/%s, worktree /tmp/%s); request brief-1", id, id, id), nil
			}
			return "started herdr on " + id, nil
		}
		env.native = func() map[string]rpcVisibility {
			*nativeLoads++
			out := make(map[string]rpcVisibility, len(nativeWorkers))
			for k, v := range nativeWorkers {
				out[k] = v
			}
			return out
		}
		env.isNative = func(id string) bool {
			_, ok := nativeWorkers[id]
			return ok
		}
		env.viewNative = func(id, title string, links []string) error {
			f.calls = append(f.calls, "view-native "+id)
			return nil
		}
		m := newBoard(cfg, env, boardData{Tasks: slices.Clone(f.tasks), Agents: slices.Clone(f.agents), TasksAt: t0}, func() time.Time { return t0 })
		m.agentsAt, m.localAt, m.nativeAt, m.tasksTried = t0, t0, t0, t0
		return m
	}

	t.Run("Enter single-task dispatch uses focus=false, stays in board, refreshes native view, and Enter opens viewer", func(t *testing.T) {
		f := testFleet()
		nativeWorkers := map[string]rpcVisibility{}
		nativeLoads := 0
		m := makeBoard(f, nativeWorkers, &nativeLoads)

		selectTask(t, m, "bk-nx1")
		press(t, m, "\r", "y")

		if !slices.Equal(f.calls, []string{"dispatch bk-nx1 kind= role= focus=false"}) {
			t.Fatalf("calls = %v", f.calls)
		}
		if m.quit {
			t.Fatal("board quit on single-task pi-rpc dispatch; want board to stay open")
		}
		if !strings.Contains(m.status, "started pi-rpc on bk-nx1") {
			t.Fatalf("status = %q, want started pi-rpc on bk-nx1", m.status)
		}
		if nativeLoads == 0 {
			t.Fatal("expected native visibility refresh after pi-rpc dispatch")
		}

		// Pressing Enter on the now-native row opens the read-only conversation viewer.
		selectTask(t, m, "bk-nx1")
		press(t, m, "\r")
		if m.handoff == nil {
			t.Fatal("expected Enter on native row to set handoff to native viewer")
		}
		if err := m.handoff(); err != nil {
			t.Fatalf("handoff: %v", err)
		}
		if f.calls[len(f.calls)-1] != "view-native bk-nx1" {
			t.Fatalf("calls = %v, want trailing view-native bk-nx1", f.calls)
		}
	})

	t.Run("explicit pi key stays on pi-rpc while claude key and browser role focus herdr and quit", func(t *testing.T) {
		f := testFleet()
		f.tasks = append(f.tasks, boardTask("bk-br", StatusOpen, 1, "next", "role:browser"))
		nativeWorkers := map[string]rpcVisibility{}
		nativeLoads := 0

		// Pressing 'i' (pi) dispatches pi-rpc without focus and keeps board open.
		m := makeBoard(f, nativeWorkers, &nativeLoads)
		selectTask(t, m, "bk-nx1")
		press(t, m, "i", "y")
		if !slices.Equal(f.calls, []string{"dispatch bk-nx1 kind=pi role= focus=false"}) || m.quit {
			t.Fatalf("pi key: calls=%v quit=%v", f.calls, m.quit)
		}

		// Pressing 'c' (claude) routes to herdr with focus=true and quits board.
		f.calls = nil
		m = makeBoard(f, nativeWorkers, &nativeLoads)
		selectTask(t, m, "bk-nx2")
		press(t, m, "c", "y")
		if !slices.Equal(f.calls, []string{"dispatch bk-nx2 kind=claude role= focus=true"}) || !m.quit {
			t.Fatalf("claude key: calls=%v quit=%v", f.calls, m.quit)
		}

		// Task labelled role:browser (agent = claude) dispatches via herdr with focus=true and quits.
		f.calls = nil
		m = makeBoard(f, nativeWorkers, &nativeLoads)
		selectTask(t, m, "bk-br")
		press(t, m, "\r", "y")
		if !slices.Equal(f.calls, []string{"dispatch bk-br kind= role=browser focus=true"}) || !m.quit {
			t.Fatalf("browser role: calls=%v quit=%v", f.calls, m.quit)
		}
	})

	t.Run("create+dispatch (N -> d) uses focus=false for implementer and focus=true for non-pi role", func(t *testing.T) {
		f := testFleet()
		nativeWorkers := map[string]rpcVisibility{}
		nativeLoads := 0
		m := makeBoard(f, nativeWorkers, &nativeLoads)

		// Default implementer role -> pi-rpc (focus=false, quit=false).
		press(t, m, "N")
		typeText(t, m, "New native task\r")
		press(t, m, "\r") // default role (implementer)
		press(t, m, "d")  // create+dispatch
		want := []string{
			`create "New native task" repo= role=`,
			"dispatch bk-new1 kind= role= focus=false",
		}
		if !slices.Equal(f.calls, want) || m.quit {
			t.Fatalf("create+dispatch implementer: calls=%v quit=%v", f.calls, m.quit)
		}
		if !strings.Contains(m.status, "created bk-new1; started pi-rpc on bk-new1") {
			t.Fatalf("status = %q", m.status)
		}
		if nativeLoads == 0 {
			t.Fatal("expected native visibility refresh after create+dispatch")
		}

		// Non-pi role (browser) -> herdr (focus=true, quit=true).
		f.calls = nil
		m = makeBoard(f, nativeWorkers, &nativeLoads)
		press(t, m, "N")
		typeText(t, m, "New browser task\r")
		// Built-in order is 1..5 (implementer, reviewer, investigator, rollout, autoresearch); 6 is browser.
		press(t, m, "6")
		press(t, m, "d")
		wantBrowser := []string{
			`create "New browser task" repo= role=browser`,
			"dispatch bk-new1 kind= role=browser focus=true",
		}
		if !slices.Equal(f.calls, wantBrowser) || !m.quit {
			t.Fatalf("create+dispatch browser: calls=%v quit=%v", f.calls, m.quit)
		}
	})
}

func TestBoardVisibilityNeedsYouSortAndAge(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := t0
	f := &fakeBoard{
		tasks: []Task{
			{ID: "bk-p2", Title: "Lower priority fresh", Status: StatusNeedsMe, Priority: 2, UpdatedAt: now.Add(-5 * time.Minute), Notes: "QUESTION: Defer?\nOPTIONS:\n1. Yes\n2. No"},
			{ID: "bk-p1-old", Title: "P1 older", Status: StatusNeedsMe, Priority: 1, UpdatedAt: now.Add(-2 * time.Hour), Notes: "QUESTION: Old P1?\nOPTIONS:\n1. Yes\n2. No"},
			{ID: "bk-p1-new", Title: "P1 fresher", Status: StatusNeedsMe, Priority: 1, UpdatedAt: now.Add(-15 * time.Minute), Notes: "QUESTION: Fresh P1?\nOPTIONS:\n1. Yes\n2. No"},
			{ID: "bk-crit", Title: "Critical safety choice", Status: StatusNeedsMe, Priority: 3, UpdatedAt: now.Add(-3 * time.Hour), Notes: "CRITICAL: confirm delete\nQUESTION: Delete?\nOPTIONS:\n1. Yes\n2. No"},
		},
	}
	m := testModel(t, f)
	var order []string
	for _, r := range m.all {
		if r.header == "" && r.group == GroupNeedsYou {
			order = append(order, r.task.ID)
		}
	}
	wantOrder := []string{"bk-crit", "bk-p1-new", "bk-p1-old", "bk-p2"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("needs you order = %v, want %v", order, wantOrder)
	}

	screen := strings.Join(screenLines(renderBoard(m, 110, 20)), "\n")
	for _, want := range []string{"15m", "2h", "3h", "5m", "bk-crit", "bk-p1-new"} {
		if !strings.Contains(screen, want) {
			t.Errorf("board screen missing %q:\n%s", want, screen)
		}
	}
}

func TestBoardVisibilityInProgressChildProgressAndStages(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := t0
	f := &fakeBoard{
		tasks: []Task{
			{ID: "bk-parent", Title: "Parent feature", Status: StatusInProgress, Priority: 1, UpdatedAt: now.Add(-30 * time.Minute)},
			{ID: "bk-c1", Title: "Open child 1", Status: StatusOpen, Priority: 1, Parent: "bk-parent", UpdatedAt: now.Add(-20 * time.Minute)},
			{ID: "bk-c2", Title: "Active child 2", Status: StatusInProgress, Priority: 1, Parent: "bk-parent", UpdatedAt: now.Add(-10 * time.Minute)},
			{ID: "bk-code", Title: "Pure coding", Status: StatusInProgress, Priority: 2, UpdatedAt: now.Add(-45 * time.Minute)},
			{ID: "bk-ci", Title: "Checks running", Status: StatusInProgress, Priority: 2, UpdatedAt: now.Add(-20 * time.Minute)},
			{ID: "bk-rev", Title: "Awaiting review", Status: StatusInProgress, Priority: 2, UpdatedAt: now.Add(-2 * time.Hour)},
			{ID: "bk-roll", Title: "Rolling out", Status: StatusInProgress, Priority: 2, Labels: []string{LabelRollingOut}, UpdatedAt: now.Add(-1 * time.Hour)},
		},
		agents: []Agent{
			{Name: "bk-parent", Kind: "pi", Status: "working", PaneID: "w:p1"},
			{Name: "bk-code", Kind: "pi", Status: "working", PaneID: "w:p2"},
			{Name: "bk-ci", Kind: "pi", Status: "idle", PaneID: "w:p3"},
			{Name: "bk-rev", Kind: "pi", Status: "idle", PaneID: "w:p4"},
		},
	}
	env := f.env()
	env.closed = func() ([]Task, error) {
		return []Task{
			{ID: "bk-c3", Title: "Done child 3", Status: StatusClosed, Parent: "bk-parent", ClosedAt: now.Add(-time.Hour)},
			{ID: "bk-c4", Title: "Done child 4", Status: StatusClosed, Parent: "bk-parent", ClosedAt: now.Add(-2 * time.Hour)},
		}, nil
	}
	st := TickerState{
		PRs: map[string]PR{
			"bk-ci":   {Number: 11, State: "OPEN", Checks: []Check{{Name: "test", Status: "IN_PROGRESS"}}},
			"bk-rev":  {Number: 12, State: "OPEN", ReviewDecision: "REVIEW_REQUIRED", Checks: []Check{{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"}}},
			"bk-roll": {Number: 13, State: "MERGED"},
		},
	}
	m := newBoard(Config{}, env, boardData{Tasks: slices.Clone(f.tasks), Agents: slices.Clone(f.agents), State: st, TasksAt: now}, func() time.Time { return now })
	m.agentsAt, m.localAt, m.tasksTried = now, now, now
	// Trigger async closed-task fetch via tick.
	drive(t, m, m.tick())

	screen := strings.Join(screenLines(renderBoard(m, 120, 26)), "\n")
	for _, want := range []string{
		"2/4 ██░░░",
		"[coding]",
		"[CI]",
		"[review]",
		"[rollout]",
		"30m",
		"45m",
	} {
		if !strings.Contains(screen, want) {
			t.Errorf("board screen missing %q:\n%s", want, screen)
		}
	}
}

func TestBoardVisibilityStaleTriageSectionAndTidyIntact(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := t0
	f := &fakeBoard{
		tasks: []Task{
			{ID: "bk-fresh", Title: "Active fresh task", Status: StatusInProgress, Priority: 2, UpdatedAt: now.Add(-20 * time.Minute)},
			{ID: "bk-merged", Title: "Old merged work", Status: StatusInProgress, Priority: 2, UpdatedAt: now.Add(-10 * 24 * time.Hour)},
			{ID: "bk-needs-old", Title: "Waiting decision", Status: StatusNeedsMe, Priority: 1, UpdatedAt: now.Add(-9 * 24 * time.Hour), Notes: "QUESTION: Ship?\nOPTIONS:\n1. Yes\n2. No"},
			{ID: "bk-open-old", Title: "Stale backlog item", Status: StatusOpen, Priority: 1, CreatedAt: now.Add(-11 * 24 * time.Hour), UpdatedAt: now.Add(-11 * 24 * time.Hour)},
		},
		agents: []Agent{
			{Name: "bk-fresh", Kind: "pi", Status: "working", PaneID: "w:p1"},
		},
		gc: []gcItem{{
			task:     Task{ID: "bk-merged", Title: "Old merged work", Status: StatusInProgress},
			kinds:    []string{"likely stale"},
			evidence: []string{"PR #42 merged"},
			canClose: true,
		}},
	}
	st := TickerState{
		PRs: map[string]PR{
			"bk-merged": {Number: 42, State: "MERGED"},
		},
	}
	m := newBoard(Config{}, f.env(), boardData{Tasks: slices.Clone(f.tasks), Agents: slices.Clone(f.agents), State: st, TasksAt: now}, func() time.Time { return now })
	m.agentsAt, m.localAt, m.tasksTried = now, now, now

	// Title counts reflect canonical open tasks (4 open, 1 need you) without double-counting stale rows.
	if title := m.titleLine(); !strings.Contains(title, "4 open") || !strings.Contains(title, "1 need you") {
		t.Fatalf("titleLine = %q, want 4 open and 1 need you", title)
	}

	screen := strings.Join(screenLines(renderBoard(m, 120, 26)), "\n")
	for _, want := range []string{
		"stale / triage (3)",
		"close? · 10d · PR #42 merged",
		"prioritize · 9d · waiting on decision",
		"prioritize · 11d · high priority open",
	} {
		if !strings.Contains(screen, want) {
			t.Errorf("board screen missing %q:\n%s", want, screen)
		}
	}

	// Filtering by triage signal works cleanly.
	press(t, m, "/")
	typeText(t, m, "close?\r")
	if got := sections(m.rows); !slices.Equal(got, []string{"stale / triage bk-merged"}) {
		t.Fatalf("filtered stale close? rows = %v", got)
	}
	press(t, m, "\x1b")

	// Bulk mark deduplicates a task appearing in both primary and stale / triage sections.
	m.marked["bk-merged"] = true
	targets, ok := m.boardTargets()
	if !ok || len(targets) != 1 || targets[0].task.ID != "bk-merged" {
		t.Fatalf("boardTargets = %+v (ok=%v), want 1 deduplicated target", targets, ok)
	}

	// Existing T tidy view and Esc back stay completely intact.
	press(t, m, "T")
	if m.view != viewGC {
		t.Fatalf("view after T = %v, want viewGC", m.view)
	}
	gcScreen := strings.Join(screenLines(renderBoard(m, 100, 20)), "\n")
	if !strings.Contains(gcScreen, "quartermaster tidy") || !strings.Contains(gcScreen, "bk-merged") {
		t.Fatalf("tidy screen = %s", gcScreen)
	}
	press(t, m, "\x1b")
	if m.view != viewList {
		t.Fatalf("view after Esc from tidy = %v, want viewList", m.view)
	}
}

func TestBoardVisibilityNativePiRPCRowsPreserveProgressAndStage(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := t0
	f := &fakeBoard{
		tasks: []Task{
			{ID: "bk-parent", Title: "Native parent feature", Status: StatusInProgress, Priority: 1, UpdatedAt: now.Add(-20 * time.Minute)},
			{ID: "bk-c1", Title: "Open child 1", Status: StatusOpen, Priority: 1, Parent: "bk-parent", UpdatedAt: now.Add(-15 * time.Minute)},
			{ID: "bk-c2", Title: "Active child 2", Status: StatusInProgress, Priority: 1, Parent: "bk-parent", UpdatedAt: now.Add(-10 * time.Minute)},
			{ID: "bk-code", Title: "Native coding worker", Status: StatusInProgress, Priority: 2, UpdatedAt: now.Add(-35 * time.Minute)},
			{ID: "bk-ci", Title: "Native CI worker", Status: StatusInProgress, Priority: 2, UpdatedAt: now.Add(-25 * time.Minute)},
		},
		agents: []Agent{
			{Name: "bk-parent", Kind: "pi", Status: "working", PaneID: "w:p1"},
			{Name: "bk-code", Kind: "pi", Status: "working", PaneID: "w:p2"},
			{Name: "bk-ci", Kind: "pi", Status: "idle", PaneID: "w:p3"},
		},
	}
	closedList := []Task{
		{ID: "bk-c3", Title: "Done child 3", Status: StatusClosed, Parent: "bk-parent", ClosedAt: now.Add(-time.Hour)},
		{ID: "bk-c4", Title: "Done child 4", Status: StatusClosed, Parent: "bk-parent", ClosedAt: now.Add(-2 * time.Hour)},
	}
	env := f.env()
	env.closed = func() ([]Task, error) { return slices.Clone(closedList), nil }
	st := TickerState{
		PRs: map[string]PR{
			"bk-ci": {Number: 88, State: "OPEN", Checks: []Check{{Name: "test", Status: "IN_PROGRESS"}}},
		},
	}
	native := map[string]rpcVisibility{
		"bk-parent": {State: "running", Activity: "running tests", Observed: now, Connected: true},
		"bk-code":   {State: "running", Activity: "editing parser.go", Observed: now, Connected: true},
		"bk-ci":     {State: "idle", Activity: "waiting on checks", Observed: now, Connected: true},
	}
	m := newBoard(Config{}, env, boardData{
		Tasks:   slices.Clone(f.tasks),
		Agents:  slices.Clone(f.agents),
		State:   st,
		Native:  native,
		TasksAt: now,
	}, func() time.Time { return now })
	m.agentsAt, m.localAt, m.tasksTried, m.nativeAt = now, now, now, now
	drive(t, m, m.tick())

	for _, layout := range []struct {
		name string
		w, h int
	}{
		{"standard", 120, 24},
		{"wide-split", 150, 30},
	} {
		screen := strings.Join(screenLines(renderBoard(m, layout.w, layout.h)), "\n")
		for _, want := range []string{"2/4 ██░░░", "[coding]", "[CI]"} {
			if !strings.Contains(screen, want) {
				t.Errorf("%s layout lost visibility prefix %q on native pi-rpc row:\n%s", layout.name, want, screen)
			}
		}
	}

	// Closing a child (doneMsg{reload: true}) immediately reloads closedTasks without waiting 30s.
	f.tasks = slices.DeleteFunc(f.tasks, func(b Task) bool { return b.ID == "bk-c1" })
	closedList = append(closedList, Task{ID: "bk-c1", Title: "Open child 1", Status: StatusClosed, Parent: "bk-parent", ClosedAt: now})
	drive(t, m, m.apply(doneMsg{text: "closed bk-c1", reload: true}))

	updatedScreen := strings.Join(screenLines(renderBoard(m, 120, 24)), "\n")
	if !strings.Contains(updatedScreen, "3/4 ███░░") {
		t.Fatalf("expected parent progress to refresh immediately to 3/4 ███░░ after doneMsg reload:\n%s", updatedScreen)
	}
}

func TestBoardResumeUnderPiRPCDefaultRefreshesNative(t *testing.T) {
	cfg := defaultConfig()
	cfg.WorkerBackend = rpcBackend
	f := testFleet()
	nativeWorkers := map[string]rpcVisibility{}
	nativeLoads := 0
	env := f.env()
	env.resume = func(id, kind string) (string, error) {
		f.calls = append(f.calls, fmt.Sprintf("resume %s kind=%s", id, kind))
		nativeWorkers[id] = rpcVisibility{State: "running", Connected: true, Observed: t0}
		return fmt.Sprintf("resumed pi-rpc on %s (branch test/%s, worktree /tmp/%s, fresh session); request resume-1", id, id, id), nil
	}
	env.native = func() map[string]rpcVisibility {
		nativeLoads++
		out := make(map[string]rpcVisibility, len(nativeWorkers))
		for k, v := range nativeWorkers {
			out[k] = v
		}
		return out
	}
	env.isNative = func(id string) bool {
		_, ok := nativeWorkers[id]
		return ok
	}
	env.viewNative = func(id, title string, links []string) error {
		f.calls = append(f.calls, "view-native "+id)
		return nil
	}
	m := newBoard(cfg, env, boardData{Tasks: slices.Clone(f.tasks), Agents: slices.Clone(f.agents), TasksAt: t0}, func() time.Time { return t0 })
	m.agentsAt, m.localAt, m.nativeAt, m.tasksTried = t0, t0, t0, t0

	selectTask(t, m, "bk-gone")
	press(t, m, "R", "y")

	if !slices.Equal(f.calls, []string{"resume bk-gone kind="}) {
		t.Fatalf("calls = %v", f.calls)
	}
	if m.quit {
		t.Fatal("board quit on pi-rpc resume")
	}
	if !strings.Contains(m.status, "resumed pi-rpc on bk-gone") {
		t.Fatalf("status = %q", m.status)
	}
	if nativeLoads == 0 {
		t.Fatal("expected native visibility refresh after pi-rpc resume")
	}
	selectTask(t, m, "bk-gone")
	press(t, m, "V")
	if m.handoff == nil {
		t.Fatal("expected V on resumed native row to set handoff to native viewer")
	}
	if err := m.handoff(); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if !slices.Contains(f.calls, "view-native bk-gone") {
		t.Fatalf("expected V to open native conversation view after pi-rpc resume: %v", f.calls)
	}
}
