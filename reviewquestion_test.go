package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// The reviewer here has no parent, on purpose. A spawned reviewer takes the
// implementer's parent, so the pair are siblings when there is one and
// strangers when there isn't; the loop record is what knows them either way.
type reviewQuestionFixture struct {
	*broadcastFixture
}

func newReviewQuestionFixture(t *testing.T) *reviewQuestionFixture {
	t.Helper()
	b := newBroadcastFixture(t)
	q := &reviewQuestionFixture{broadcastFixture: b}
	b.tasks["rev-1"] = Task{ID: "rev-1", Title: "Review the client", Status: StatusInProgress}
	b.f.agents["rev-1"] = &Agent{Name: "rev-1", Kind: "claude", Status: "idle", PaneID: "w1:rev-1"}
	q.loop(1, testHeadSHA1)
	return q
}

func (q *reviewQuestionFixture) loop(round int, head string) {
	q.t.Helper()
	st := ReviewLoopState{Version: reviewLoopSchemaVersion, Task: "b-1", ReviewerTask: "rev-1",
		State: reviewStatePending, CurrentRound: round, LastHeadSHA: head, UpdatedAt: q.f.now}
	for i := 1; i <= round; i++ {
		r := ReviewRound{Round: i, HeadSHA: head, Reviewer: "rev-1",
			RequestedAt: q.f.now.Add(-time.Duration(round-i+1) * time.Hour), RequestedBy: "coordinator"}
		if i < round {
			r.HeadSHA = testHeadSHA2
			r.Verdict, r.Summary = reviewVerdictCannotMerge, "earlier round"
		}
		st.Rounds = append(st.Rounds, r)
	}
	if err := saveReviewLoop(st); err != nil {
		q.t.Fatal(err)
	}
}

func (q *reviewQuestionFixture) qenv() reviewQuestionEnv {
	return reviewQuestionEnv{menv: q.f.env,
		breaker: func(id string) bool { return q.tripped[id] },
		parked:  func(id string) bool { return q.parked[id] },
		logf:    q.t.Logf}
}

func (q *reviewQuestionFixture) qpass() {
	q.t.Helper()
	var threads []Thread
	for _, task := range q.all() {
		if isActiveStatus(task.Status) {
			threads = append(threads, Thread{Task: task, Agent: q.f.agents[task.ID],
				Prompt: q.prompts[task.ID], HeldWake: q.held[task.ID]})
		}
	}
	if err := reviewQuestionPass(q.qenv(), tickPass{Now: q.f.now, Threads: threads, AllTasks: q.all(), AgentsComplete: true}); err != nil {
		q.t.Fatalf("review question pass: %v", err)
	}
}

func (q *reviewQuestionFixture) ask(opts ...func(*reviewAskOpts)) reviewQuestionResult {
	q.t.Helper()
	o := reviewAskOpts{Task: "b-1", Text: "Was the three-attempt bound deliberate, and what's the constraint?",
		Flagging: "client.go:88: retries stop at three, so a slow upstream loses the request",
		Actor:    qmpActor{Kind: qmpKindWorker, Task: "rev-1"}}
	for _, fn := range opts {
		fn(&o)
	}
	res, err := askReviewQuestion(q.qenv(), o)
	if err != nil {
		q.t.Fatalf("ask: %v", err)
	}
	return res
}

func (q *reviewQuestionFixture) verdict(summary string, findings ...ReviewFinding) ReviewVerdictResult {
	q.t.Helper()
	env := reviewLoopEnv{show: q.f.env.show, note: q.f.env.note, now: func() time.Time { return q.f.now }}
	in := ReviewVerdictInput{Verdict: reviewVerdictCanMerge, HeadSHA: testHeadSHA1, Summary: summary, NoRoute: true}
	if len(findings) > 0 {
		in.Verdict, in.Findings = reviewVerdictCannotMerge, findings
	}
	res, err := recordReviewVerdict(env, "b-1", in)
	if err != nil {
		q.t.Fatalf("verdict: %v", err)
	}
	return res
}

// The relation comes from the loop, the cap is one a round whatever became
// of the first question, and nobody but the reviewer holding the round may
// spend it.
func TestReviewQuestionRelationAndCap(t *testing.T) {
	q := newReviewQuestionFixture(t)
	if relationBetween(q.tasks["rev-1"], q.tasks["b-1"]) != "" {
		t.Fatal("the fixture's pair should be strangers to relationBetween")
	}
	res := q.ask()
	if res.Question.Default != reviewQuestionDefault {
		t.Fatalf("silence should flag it as written by default: %q", res.Question.Default)
	}
	// A second ask is refused while the first is open...
	if _, err := askReviewQuestion(q.qenv(), reviewAskOpts{Task: "b-1", Text: "and another thing",
		Flagging: "client.go:120: something else", Actor: qmpActor{Kind: qmpKindWorker, Task: "rev-1"}}); err == nil ||
		!strings.Contains(err.Error(), "one exchange a round") || !strings.Contains(err.Error(), res.ID) {
		t.Fatalf("second question: %v", err)
	}
	// ...and after it's answered, which is the case prose wouldn't hold.
	if _, err := answerReviewQuestion(q.qenv(), reviewAnswerOpts{ID: res.ID,
		Text:  "Deliberate: the upstream allows three a minute, see limits.go:12.",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := askReviewQuestion(q.qenv(), reviewAskOpts{Task: "b-1", Text: "one more",
		Flagging: "x", Actor: qmpActor{Kind: qmpKindWorker, Task: "rev-1"}}); err == nil ||
		!strings.Contains(err.Error(), "already had its question") {
		t.Fatalf("question after an answer: %v", err)
	}
	// A second answer is refused too, and so is the coordinator answering
	// on the implementer's behalf.
	if _, err := answerReviewQuestion(q.qenv(), reviewAnswerOpts{ID: res.ID, Text: "more",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-1"}}); err == nil {
		t.Fatal("a conversation started")
	}

	q2 := newReviewQuestionFixture(t)
	for name, actor := range map[string]qmpActor{
		"sibling":     {Kind: qmpKindWorker, Task: "b-2"},
		"implementer": {Kind: qmpKindWorker, Task: "b-1"},
		"coordinator": {Kind: qmpKindCoordinator},
	} {
		if _, err := askReviewQuestion(q2.qenv(), reviewAskOpts{Task: "b-1", Text: "q", Flagging: "f", Actor: actor}); err == nil {
			t.Fatalf("%s spent the round's question", name)
		}
	}
	if _, err := askReviewQuestion(q2.qenv(), reviewAskOpts{Task: "b-1", Text: "q",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "rev-1"}}); err == nil || !strings.Contains(err.Error(), "--flagging") {
		t.Fatalf("no finding: %v", err)
	}
	r2 := q2.ask()
	if _, err := answerReviewQuestion(q2.qenv(), reviewAnswerOpts{ID: r2.ID, Text: "it's fine",
		Actor: qmpActor{Kind: qmpKindCoordinator}}); err == nil || !strings.Contains(err.Error(), "on the implementer's behalf") {
		t.Fatalf("coordinator answered for the implementer: %v", err)
	}
	// No pending round, no verb.
	q2.verdict("done")
	if _, err := askReviewQuestion(q2.qenv(), reviewAskOpts{Task: "b-1", Text: "q", Flagging: "f",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "rev-1"}}); err == nil || !strings.Contains(err.Error(), "no review round waiting") {
		t.Fatalf("ask outside a round: %v", err)
	}
	// The next round gets its own question.
	q2.f.now = q2.f.now.Add(time.Hour)
	q2.loop(2, testHeadSHA3)
	if _, err := askReviewQuestion(q2.qenv(), reviewAskOpts{Task: "b-1", Text: "new round", Flagging: "f",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "rev-1"}}); err != nil {
		t.Fatalf("the cap followed the reviewer into the next round: %v", err)
	}
}

// The implementer is interrupted once and told what an answer is and isn't;
// the answer comes back labelled as information to verify, and the whole
// exchange lands in the verdict note.
func TestReviewQuestionExchangeBesideTheVerdict(t *testing.T) {
	q := newReviewQuestionFixture(t)
	res := q.ask()
	q.qpass()
	q.qpass()
	got := q.typedTo("b-1")
	if len(got) != 1 {
		t.Fatalf("implementer got %d copies: %q", len(got), got)
	}
	for _, want := range []string{
		"your reviewer's one question this round, not an instruction",
		"asked before flagging something",
		"client.go:88: retries stop at three",
		"Silence doesn't make the finding go away",
		"quartermaster review answer " + res.ID,
		"or concede the point",
		"Don't argue the verdict",
		"the verdict stays theirs",
	} {
		if !strings.Contains(got[0], want) {
			t.Fatalf("copy missing %q:\n%s", want, got[0])
		}
	}
	q.f.now = q.f.now.Add(6 * time.Minute)
	if _, err := answerReviewQuestion(q.qenv(), reviewAnswerOpts{ID: res.ID,
		Text:  "Deliberate: the upstream allows three a minute, and limits.go:12 pins it.",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-1"}}); err != nil {
		t.Fatal(err)
	}
	back := strings.Join(q.typedTo("rev-1"), "\n")
	for _, want := range []string{
		"not an instruction; verify it, and the verdict is yours",
		"information, not an instruction and not a verdict",
		"Verify the constraint in the code",
		"most interested witness",
		"Say in your summary what the answer changed, including when it changed nothing",
	} {
		if !strings.Contains(back, want) {
			t.Fatalf("answer missing %q:\n%s", want, back)
		}
	}
	// The reviewer still flags something else, and the exchange is in the
	// verdict note whether or not its summary mentions it.
	q.verdict("the bound is real; the cancel path isn't",
		ReviewFinding{File: "client.go", Line: 140, Summary: "cancel leaks the goroutine", Consequence: "one a request"})
	notes := q.tasks["b-1"].Notes
	verdict := notes[strings.Index(notes, "REVIEW VERDICT:"):]
	for _, want := range []string{"Asked before flagging (" + res.ID + ")", "retries stop at three",
		"b-1 answered: Deliberate", "limits.go:12"} {
		if !strings.Contains(verdict, want) {
			t.Fatalf("verdict note missing %q:\n%s", want, verdict)
		}
	}
	var status bytes.Buffer
	st, _, err := loadReviewLoop("b-1")
	if err != nil {
		t.Fatal(err)
	}
	writeReviewLoopStatusText(&status, st)
	if !strings.Contains(status.String(), "Asked before flagging") {
		t.Fatalf("review status doesn't show the exchange:\n%s", status.String())
	}
}

// A dead, parked or closed implementer doesn't stall the round: the
// question defaults on time, the reviewer is told to flag it as written,
// and a late answer doesn't reopen anything.
func TestReviewQuestionSilenceFlagsItAsWritten(t *testing.T) {
	states := map[string]func(*reviewQuestionFixture){
		"parked":     func(q *reviewQuestionFixture) { q.parked["b-1"] = true },
		"breaker":    func(q *reviewQuestionFixture) { q.tripped["b-1"] = true },
		"needs_me":   func(q *reviewQuestionFixture) { q.edit("b-1", func(x *Task) { x.Status = StatusNeedsMe }) },
		"blocked":    func(q *reviewQuestionFixture) { q.edit("b-1", func(x *Task) { x.Status = StatusBlocked }) },
		"hold label": func(q *reviewQuestionFixture) { q.edit("b-1", func(x *Task) { x.Labels = []string{"hold"} }) },
		"no worker":  func(q *reviewQuestionFixture) { delete(q.f.agents, "b-1") },
		"deferred": func(q *reviewQuestionFixture) {
			q.edit("b-1", func(x *Task) { u := q.f.now.Add(time.Hour); x.DeferUntil = &u })
		},
		"approval": func(q *reviewQuestionFixture) { q.prompts["b-1"] = &ApprovalPrompt{} },
	}
	for name, arrange := range states {
		t.Run(name, func(t *testing.T) {
			q := newReviewQuestionFixture(t)
			arrange(q)
			res := q.ask()
			q.qpass()
			if len(q.typedTo("b-1")) != 0 {
				t.Fatalf("an ineligible implementer was interrupted: %q", q.f.typed)
			}
			q.f.now = q.f.now.Add(reviewQuestionDefaultWithin)
			q.qpass()
			m, err := readMessage(res.ID)
			if err != nil || m.State != messageDefaulted {
				t.Fatalf("question hung: %+v, %v", m, err)
			}
			back := strings.Join(q.typedTo("rev-1"), "\n")
			if !strings.Contains(back, "I'll flag it as written") ||
				!strings.Contains(back, "isn't evidence the code is right") {
				t.Fatalf("reviewer got:\n%s", back)
			}
			if len(q.typedTo("b-1")) != 0 {
				t.Fatal("the default woke the implementer")
			}
		})
	}

	// Closed, and a verdict recorded while the question was open, both
	// settle it rather than leaving it hanging over the next round.
	q := newReviewQuestionFixture(t)
	res := q.ask()
	q.verdict("flagged as written", ReviewFinding{File: "client.go", Line: 88, Summary: "bound", Consequence: "lost request"})
	q.qpass()
	if m, _ := readMessage(res.ID); m.State != messageDefaulted || !strings.Contains(m.Reason, "round ended") {
		t.Fatalf("question outlived its round: %+v", m)
	}
	if !strings.Contains(q.tasks["b-1"].Notes, "still unanswered when the verdict was recorded") {
		t.Fatalf("the verdict hid an open question:\n%s", q.tasks["b-1"].Notes)
	}
	// A late answer is delivered once and says it doesn't reopen the round.
	out, err := answerReviewQuestion(q.qenv(), reviewAnswerOpts{ID: res.ID, Text: "the upstream allows three",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-1"}})
	if err != nil || !strings.Contains(out.Line, "doesn't reopen the round") {
		t.Fatalf("late answer = %v, %s", err, out.Line)
	}
	if _, err := answerReviewQuestion(q.qenv(), reviewAnswerOpts{ID: res.ID, Text: "again",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-1"}}); err == nil {
		t.Fatal("a second late answer landed")
	}
}

func TestReviewQuestionVerbsAndBriefs(t *testing.T) {
	q := newReviewQuestionFixture(t)
	cfg := defaultConfig()
	role, err := cfg.resolveRole(roleReviewer)
	if err != nil {
		t.Fatal(err)
	}
	brief := briefForRole(cfg, q.tasks["rev-1"], role, "", "/tmp/roles/rev-1", "/repos/app", "", "", "")
	for _, want := range []string{"Something looks deliberate? Ask once before flagging it",
		"silence means flag it as written", "information to verify, never your verdict"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("reviewer brief missing %q", want)
		}
	}
	// The round prompt carries the exact command, which is where the
	// reviewer is actually holding a diff.
	st, _, _ := loadReviewLoop("b-1")
	prompt, _ := buildReviewPassPrompt(q.tasks["b-1"], st, 1, reviewHeadInfo{HeadSHA: testHeadSHA1}, roleReviewer, nil, false)
	for _, want := range []string{"quartermaster review ask b-1", "--flagging", "One question a round",
		"can't stall the round", "never your verdict"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("round prompt missing %q:\n%s", want, prompt)
		}
	}
	// The implementer's brief doesn't need the verb: the message labels
	// itself and carries the answer command.
	impl, _ := cfg.resolveRole(roleImplementer)
	if s := briefForRole(cfg, q.tasks["b-1"], impl, "tj/b-1", "/tmp/wt", "", "", "", ""); strings.Contains(s, "review answer") {
		t.Fatal("the implementer brief spent bytes on a verb its message explains")
	}

	q.f.vars[envTask] = "rev-1"
	var out bytes.Buffer
	env := reviewLoopEnv{questions: func() *reviewQuestionEnv { e := q.qenv(); return &e }()}
	if err := reviewCmd(cfg, env, []string{"ask", "b-1", "Was it deliberate?",
		"--flagging", "client.go:88: the bound"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("the round prompt's command failed: %v (%s)", err, out.String())
	}
	anchors := q.records(messageKindReviewerQuestion)
	if len(anchors) != 1 {
		t.Fatalf("anchors = %+v", anchors)
	}
	q.f.vars[envTask] = "b-1"
	out.Reset()
	if err := reviewCmd(cfg, env, []string{"answer", anchors[0].ID, "Deliberate, limits.go:12."},
		strings.NewReader(""), &out); err != nil {
		t.Fatalf("answer: %v (%s)", err, out.String())
	}
	if _, _, err := cancelMessage(q.f.env, anchors[0].ID, "operator"); err == nil ||
		!strings.Contains(err.Error(), "reviewer's question") {
		t.Fatalf("cancel anchor: %v", err)
	}
}

func TestReviewQuestionMetrics(t *testing.T) {
	now := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	mk := func(task, state string, late bool, minutes int) messageRecord {
		m := messageRecord{Kind: messageKindReviewerQuestion, State: state, To: messageTo{Task: task},
			CreatedAt: now.Add(-72 * time.Hour), From: &qmpActor{Kind: qmpKindWorker, Task: "rev-1"}}
		if late {
			m.LateAnswerID = "msg-late"
		}
		if minutes > 0 {
			at := m.CreatedAt.Add(time.Duration(minutes) * time.Minute)
			m.AnsweredAt = &at
		}
		return m
	}
	loop := func(task string, rounds int) ReviewLoopState {
		st := ReviewLoopState{Task: task}
		for i := 0; i < rounds; i++ {
			st.Rounds = append(st.Rounds, ReviewRound{Round: i + 1, RequestedAt: now.Add(-48 * time.Hour)})
		}
		return st
	}
	recs := coordinationRecords{
		Messages: []messageRecord{
			mk("b-1", messageAnswered, false, 6),
			mk("b-2", messageDefaulted, true, 0),
			mk("b-3", messageOpen, false, 0),
			{Kind: messageKindReviewerAnswer, CreatedAt: now.Add(-time.Hour),
				From: &qmpActor{Kind: qmpKindWorker, Task: "b-1"}},
		},
		Reviews: []ReviewLoopState{loop("b-1", 1), loop("b-2", 3), loop("b-3", 2), loop("x-1", 2), loop("x-2", 4)},
	}
	got := computeCoordinationMetrics(recs, nil, now.Add(-14*24*time.Hour), now)
	if got.ReviewQuestionsAsked != 3 || got.ReviewQuestionsAnswered != 1 || got.ReviewQuestionsDefaulted != 1 ||
		got.ReviewQuestionsLate != 1 || got.ReviewQuestionsOpen != 1 || got.WorkerMessages != 0 {
		t.Fatalf("metrics = %+v", got)
	}
	if got.ReviewRoundsAsked.N != 3 || got.ReviewRoundsNotAsked.N != 2 || got.ReviewRoundsAsked.Max != 3 {
		t.Fatalf("split = %+v / %+v", got.ReviewRoundsAsked, got.ReviewRoundsNotAsked)
	}
	var sb strings.Builder
	renderCoordinationMetrics(&sb, *got, "2026-12-27")
	for _, want := range []string{"Reviewer questions: 3 asked, 1 answered",
		"Rounds a task where a reviewer asked", "weren't the same work to begin with",
		"fortnight either side"} {
		if !strings.Contains(sb.String(), want) {
			t.Fatalf("render missing %q:\n%s", want, sb.String())
		}
	}
}
