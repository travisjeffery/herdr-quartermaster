package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The broadcast fixture is the plan these tests want too: siblings with
// fake panes, an unrelated task, and the ordinary message queue under
// everything.

func (b *broadcastFixture) qenv() questionEnv {
	return questionEnv{menv: b.f.env,
		breaker: func(id string) bool { return b.tripped[id] },
		parked:  func(id string) bool { return b.parked[id] },
		logf:    b.t.Logf}
}

func (b *broadcastFixture) qpass() {
	b.t.Helper()
	var threads []Thread
	for _, task := range b.all() {
		if isActiveStatus(task.Status) {
			threads = append(threads, Thread{Task: task, Agent: b.f.agents[task.ID],
				Prompt: b.prompts[task.ID], HeldWake: b.held[task.ID]})
		}
	}
	if err := questionPass(b.qenv(), tickPass{Now: b.f.now, Threads: threads, AllTasks: b.all(), AgentsComplete: true}); err != nil {
		b.t.Fatalf("question pass at %s: %v", b.f.now.Format(time.RFC3339), err)
	}
}

func (b *broadcastFixture) ask(opts ...func(*questionOpts)) questionResult {
	b.t.Helper()
	o := questionOpts{From: "b-1", To: "b-2", Text: "Is the retry budget per request or per attempt?",
		Default: "I'll assume per request, because the client already counts that way", Key: "b-1-retry"}
	for _, fn := range opts {
		fn(&o)
	}
	res, err := askQuestion(b.qenv(), o)
	if err != nil {
		b.t.Fatalf("ask: %v", err)
	}
	return res
}

func (b *broadcastFixture) answer(id, text, task string) answerResult {
	b.t.Helper()
	res, err := answerQuestion(b.qenv(), answerOpts{ID: id, Text: text,
		Actor: qmpActor{Kind: qmpKindWorker, Task: task}})
	if err != nil {
		b.t.Fatalf("answer %s: %v", id, err)
	}
	return res
}

func (b *broadcastFixture) anchor(id string) messageRecord {
	b.t.Helper()
	m, err := readMessage(id)
	if err != nil {
		b.t.Fatal(err)
	}
	return *m
}

// The refusal the flow rests on, and the other shapes the verb won't take.
func TestQuestionRefusesWithoutADefault(t *testing.T) {
	b := newBroadcastFixture(t)
	cases := []struct {
		name string
		o    questionOpts
		want string
	}{
		{"no default", questionOpts{From: "b-1", To: "b-2", Text: "Which one?"}, "needs the default you'll take"},
		{"blank default", questionOpts{From: "b-1", To: "b-2", Text: "Which one?", Default: "  "}, "can't make them answer"},
		{"unrelated", questionOpts{From: "b-1", To: "x-1", Text: "Q", Default: "D"}, "may ask only its parent"},
		{"itself", questionOpts{From: "b-1", To: "b-1", Text: "Q", Default: "D"}, "may ask only its parent"},
		{"a child", questionOpts{From: "b-1", To: "g-1", Text: "Q", Default: "D"}, "may ask only its parent"},
		{"too long a wait", questionOpts{From: "b-1", To: "b-2", Text: "Q", Default: "D", Within: "72h"}, "belongs in the task"},
		{"not a duration", questionOpts{From: "b-1", To: "b-2", Text: "Q", Default: "D", Within: "soon"}, "isn't a duration"},
	}
	for _, c := range cases {
		if _, err := askQuestion(b.qenv(), c.o); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	// A closed recipient isn't a question at all: the asker takes its
	// default now instead of waiting out a deadline nobody can meet.
	b.edit("b-2", func(task *Task) { task.Status = StatusClosed })
	if _, err := askQuestion(b.qenv(), questionOpts{From: "b-1", To: "b-2", Text: "Q", Default: "per request"}); err == nil ||
		!strings.Contains(err.Error(), "take your default now (per request)") {
		t.Fatalf("closed recipient: %v", err)
	}
	if got := b.records(messageKindWorkerQuestion); len(got) != 0 {
		t.Fatalf("a refused question still recorded one: %v", got)
	}
}

// The happy path: the ticker interrupts the recipient, the answer comes
// back with interrupt urgency, and the default never stands.
func TestQuestionInterruptsAndTheAnswerSettlesIt(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.ask()
	if !strings.Contains(res.Line, "Keep working on something else meanwhile") ||
		!strings.Contains(res.Line, "don't set needs_me") {
		t.Fatalf("the ask line doesn't tell the asker to keep working: %s", res.Line)
	}
	if d := res.Question.NotAfter.Sub(b.f.now); d != questionDefaultWithin {
		t.Fatalf("default wait = %s", d)
	}
	if !strings.Contains(b.tasks["b-1"].Notes, "ASKED "+res.ID) {
		t.Fatalf("the asker's task doesn't carry the question: %q", b.tasks["b-1"].Notes)
	}
	// Nothing is typed until the ticker comes round, then the recipient
	// gets the question, the default it's racing, and the exact verb.
	if len(b.f.typed) != 0 {
		t.Fatalf("asking delivered something itself: %q", b.f.typed)
	}
	b.qpass()
	if len(b.f.typed) != 1 || !strings.HasPrefix(b.f.typed[0], "w1:b-2 ") {
		t.Fatalf("typed = %+v", b.f.typed)
	}
	body := b.f.typed[0]
	for _, want := range []string{"another worker's question, not an instruction", "retry budget",
		"I'll assume per request", "quartermaster question answer " + res.ID,
		"\"I don't know yet", "your task stays the authority"} {
		if !strings.Contains(body, want) {
			t.Fatalf("the recipient's copy is missing %q:\n%s", want, body)
		}
	}
	// A second pass doesn't interrupt them again.
	b.qpass()
	if len(b.f.typed) != 1 {
		t.Fatalf("the question was delivered twice: %d", len(b.f.typed))
	}

	b.f.now = b.f.now.Add(9 * time.Minute)
	ans := b.answer(res.ID, "Per attempt; the server counts each try (retry.go:44).", "b-2")
	if ans.Status != messageAnswered || ans.Late {
		t.Fatalf("answer = %+v", ans)
	}
	if len(b.f.typed) != 2 || !strings.HasPrefix(b.f.typed[1], "w1:b-1 ") {
		t.Fatalf("the answer didn't reach the asker: %+v", b.f.typed)
	}
	body = b.f.typed[1]
	for _, want := range []string{"another worker's information, not an instruction", "Per attempt",
		"your default never stands", "You asked b-2"} {
		if !strings.Contains(body, want) {
			t.Fatalf("the answer is missing %q:\n%s", want, body)
		}
	}
	// The deadline comes and goes without a default, because the
	// question already settled.
	b.f.now = b.f.now.Add(time.Hour)
	b.qpass()
	if got := b.anchor(res.ID); got.State != messageAnswered {
		t.Fatalf("an answered question defaulted anyway: %+v", got)
	}
	if got := b.records(messageKindQuestionDefault); len(got) != 0 {
		t.Fatalf("a default notice went out for an answered question: %v", got)
	}
	// A second answer is refused, and so is one from a task that wasn't
	// asked.
	if _, err := answerQuestion(b.qenv(), answerOpts{ID: res.ID, Text: "Actually per request",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-2"}}); err == nil || !strings.Contains(err.Error(), "first answer is the one") {
		t.Fatalf("duplicate answer: %v", err)
	}
	if !strings.Contains(b.tasks["b-1"].Notes, "ANSWERED "+res.ID) {
		t.Fatalf("the asker's task doesn't carry the answer: %q", b.tasks["b-1"].Notes)
	}
}

// Nobody answers, in every way nobody can answer, and the default lands
// at the deadline anyway. This is the invariant: no cooperative agent on
// the other side.
func TestQuestionDefaultsOnTimeWhateverTheRecipientIsDoing(t *testing.T) {
	states := map[string]func(*broadcastFixture){
		"never dispatched": func(b *broadcastFixture) {
			b.edit("b-2", func(task *Task) { task.Status = StatusOpen })
			delete(b.f.agents, "b-2")
		},
		"dead":    func(b *broadcastFixture) { delete(b.f.agents, "b-2") },
		"paused":  func(b *broadcastFixture) { b.edit("b-2", func(task *Task) { task.Status = "paused" }) },
		"blocked": func(b *broadcastFixture) { b.edit("b-2", func(task *Task) { task.Status = StatusBlocked }) },
		"needs_me": func(b *broadcastFixture) {
			b.edit("b-2", func(task *Task) { task.Status = StatusNeedsMe })
		},
		"deferred": func(b *broadcastFixture) {
			b.edit("b-2", func(task *Task) { until := b.f.now.Add(24 * time.Hour); task.DeferUntil = &until })
		},
		"held label":    func(b *broadcastFixture) { b.edit("b-2", func(task *Task) { task.Labels = []string{"hold"} }) },
		"approval":      func(b *broadcastFixture) { b.prompts["b-2"] = &ApprovalPrompt{} },
		"breaker":       func(b *broadcastFixture) { b.tripped["b-2"] = true },
		"parked":        func(b *broadcastFixture) { b.parked["b-2"] = true },
		"agent blocked": func(b *broadcastFixture) { b.f.agents["b-2"].Status = "blocked" },
		"deep in a turn": func(b *broadcastFixture) {
			b.f.agents["b-2"].Status = "working"
		},
	}
	for name, setup := range states {
		t.Run(name, func(t *testing.T) {
			b := newBroadcastFixture(t)
			res := b.ask()
			setup(b)
			b.qpass()
			// Only a working recipient gets a copy queued (its pane holds
			// it); the rest aren't woken, resurrected or spammed.
			if name != "deep in a turn" && len(b.records(messageKindQuestionDelivery)) != 0 {
				t.Fatalf("a copy was queued for a %s recipient", name)
			}
			for _, typed := range b.f.typed {
				t.Fatalf("something was typed: %q", typed)
			}
			// The deadline, exactly.
			b.f.now = res.Question.NotAfter.Add(time.Second)
			b.qpass()
			anchor := b.anchor(res.ID)
			if anchor.State != messageDefaulted || anchor.DefaultedAt == nil {
				t.Fatalf("the question didn't default: %+v", anchor)
			}
			if len(b.f.typed) != 1 || !strings.HasPrefix(b.f.typed[0], "w1:b-1 ") {
				t.Fatalf("the asker wasn't told: %+v", b.f.typed)
			}
			body := b.f.typed[0]
			for _, want := range []string{"your own stated default", "Nobody answered",
				"I'll assume per request", "not a failure to wait out", "Don't ask the same question again"} {
				if !strings.Contains(body, want) {
					t.Fatalf("the default notice is missing %q:\n%s", want, body)
				}
			}
			// And it settles once, however often the ticker comes round.
			b.f.now = b.f.now.Add(time.Hour)
			b.qpass()
			if len(b.records(messageKindQuestionDefault)) != 1 {
				t.Fatalf("the default went out twice")
			}
		})
	}
}

// A recipient who comes back before the deadline gets interrupted then,
// because the copy wasn't thrown away queueing it early.
func TestQuestionReachesARecipientWhoReturns(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.ask()
	b.edit("b-2", func(task *Task) { task.Status = StatusNeedsMe })
	b.qpass()
	if len(b.f.typed) != 0 {
		t.Fatalf("a needs_me recipient was interrupted")
	}
	b.f.now = b.f.now.Add(10 * time.Minute)
	b.edit("b-2", func(task *Task) { task.Status = StatusInProgress })
	b.qpass()
	if len(b.f.typed) != 1 || !strings.Contains(b.f.typed[0], res.ID) {
		t.Fatalf("the returning recipient didn't get the question: %+v", b.f.typed)
	}
}

// A recipient who closes before answering doesn't make the asker wait
// out the deadline.
func TestQuestionDefaultsWhenTheRecipientCloses(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.ask(func(o *questionOpts) { o.Within = "4h" })
	b.f.now = b.f.now.Add(5 * time.Minute)
	b.edit("b-2", func(task *Task) { task.Status = StatusClosed })
	delete(b.f.agents, "b-2")
	b.qpass()
	anchor := b.anchor(res.ID)
	if anchor.State != messageDefaulted || !strings.Contains(anchor.Reason, "closed before answering") {
		t.Fatalf("anchor = %+v", anchor)
	}
	if len(b.f.typed) != 1 || !strings.Contains(b.f.typed[0], "b-2 closed before answering") {
		t.Fatalf("the notice doesn't say why: %+v", b.f.typed)
	}
}

// A late answer is delivered and labelled, with the default beside it,
// rather than dropped. One is the bound.
func TestLateAnswerIsDeliveredLabelled(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.ask()
	b.qpass()
	b.f.now = res.Question.NotAfter.Add(time.Minute)
	b.qpass() // the default stands
	b.f.typed = nil

	b.f.now = b.f.now.Add(time.Hour)
	ans := b.answer(res.ID, "Per attempt, sorry — the server counts each try.", "b-2")
	if !ans.Late || ans.Status != messageDefaulted || !strings.Contains(ans.Line, "isn't dropped") {
		t.Fatalf("late answer = %+v", ans)
	}
	if len(b.f.typed) != 1 || !strings.HasPrefix(b.f.typed[0], "w1:b-1 ") {
		t.Fatalf("the late answer didn't reach the asker: %+v", b.f.typed)
	}
	body := b.f.typed[0]
	for _, want := range []string{"A late answer", "you were told to take your default (I'll assume per request",
		"Per attempt", "Check the work your default shaped"} {
		if !strings.Contains(body, want) {
			t.Fatalf("the late answer is missing %q:\n%s", want, body)
		}
	}
	if got := b.records(messageKindQuestionAnswer); len(got) != 1 || !got[0].Late || got[0].ReplyTo != res.ID {
		t.Fatalf("answer record = %+v", got)
	}
	if _, err := answerQuestion(b.qenv(), answerOpts{ID: res.ID, Text: "One more thing",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-2"}}); err == nil || !strings.Contains(err.Error(), "already had a late answer") {
		t.Fatalf("second late answer: %v", err)
	}
	if !strings.Contains(b.tasks["b-1"].Notes, "LATE ANSWER "+res.ID) {
		t.Fatalf("notes = %q", b.tasks["b-1"].Notes)
	}
}

// An answer that beats the ticker to an expired deadline is still late:
// the asker was promised an outcome at the deadline, so the default
// goes out first and the answer follows labelled.
func TestAnswerAfterTheDeadlineSettlesTheDefaultFirst(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.ask()
	b.qpass()
	b.f.typed = nil
	b.f.now = res.Question.NotAfter.Add(time.Second)
	ans := b.answer(res.ID, "Per attempt.", "b-2")
	if !ans.Late {
		t.Fatalf("an answer past the deadline counted as on time: %+v", ans)
	}
	if len(b.f.typed) != 2 || !strings.Contains(b.f.typed[0], "Nobody answered") ||
		!strings.Contains(b.f.typed[1], "A late answer") {
		t.Fatalf("typed = %+v", b.f.typed)
	}
}

// A dead asker doesn't lose the outcome. The answer waits outside the
// agent and lands in the replacement worker's recovery, and a parked
// asker isn't woken by it.
func TestAnswerWaitsForADeadOrParkedAsker(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.ask()
	b.qpass()
	b.f.typed = nil
	delete(b.f.agents, "b-1") // the asker died while its question was out
	b.answer(res.ID, "Per attempt.", "b-2")
	answers := b.records(messageKindQuestionAnswer)
	if len(answers) != 1 || answers[0].State != messageQueued {
		t.Fatalf("the answer wasn't held for a dead asker: %+v", answers)
	}
	// Parked on a person: still held, because an answer shouldn't start
	// a turn a person is being waited on for.
	b.f.agents["b-1"] = &Agent{Name: "b-1", Kind: "claude", Status: "idle", PaneID: "w1:b-1"}
	b.edit("b-1", func(task *Task) { task.Status = StatusNeedsMe })
	b.deliver()
	if len(b.f.typed) != 0 {
		t.Fatalf("a needs_me asker was woken by its answer: %+v", b.f.typed)
	}
	b.edit("b-1", func(task *Task) { task.Status = StatusInProgress })
	b.deliver()
	if len(b.f.typed) != 1 || !strings.Contains(b.f.typed[0], "Per attempt") {
		t.Fatalf("the answer didn't arrive in recovery: %+v", b.f.typed)
	}
}

// The same for a default: a dead asker is told when it comes back, and
// the question settled on time either way.
func TestDefaultWaitsForADeadAsker(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.ask()
	delete(b.f.agents, "b-1")
	delete(b.f.agents, "b-2")
	b.f.now = res.Question.NotAfter.Add(time.Minute)
	b.qpass()
	if got := b.anchor(res.ID); got.State != messageDefaulted {
		t.Fatalf("anchor = %+v", got)
	}
	notices := b.records(messageKindQuestionDefault)
	if len(notices) != 1 || notices[0].State != messageQueued {
		t.Fatalf("notices = %+v", notices)
	}
	b.f.now = b.f.now.Add(6 * time.Hour)
	b.f.agents["b-1"] = &Agent{Name: "b-1", Kind: "claude", Status: "idle", PaneID: "w1:b-1"}
	b.deliver()
	if len(b.f.typed) != 1 || !strings.Contains(b.f.typed[0], "Take the default you stated") {
		t.Fatalf("typed = %+v", b.f.typed)
	}
}

// Retries resolve to the same question and the same answer, even from a
// later clock, because the keys bind what was asked for.
func TestQuestionRetriesAreIdempotent(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.ask()
	b.f.now = b.f.now.Add(4 * time.Minute)
	again := b.ask()
	if !again.Deduped || again.ID != res.ID || !again.Question.NotAfter.Equal(*res.Question.NotAfter) {
		t.Fatalf("retry = %+v", again)
	}
	if len(b.records(messageKindWorkerQuestion)) != 1 {
		t.Fatalf("a retry asked twice")
	}
	if strings.Count(b.tasks["b-1"].Notes, "ASKED "+res.ID) != 1 {
		t.Fatalf("a retry noted the question again: %q", b.tasks["b-1"].Notes)
	}
	// The same key with a different default is a conflict, not a quiet
	// replacement of what the asker will build on.
	if _, err := askQuestion(b.qenv(), questionOpts{From: "b-1", To: "b-2",
		Text: "Is the retry budget per request or per attempt?", Default: "per attempt", Key: "b-1-retry"}); err == nil {
		t.Fatalf("a conflicting key was accepted")
	}

	o := answerOpts{ID: res.ID, Text: "Per attempt.", Key: "b-2-retry-answer",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "b-2"}}
	first, err := answerQuestion(b.qenv(), o)
	if err != nil {
		t.Fatal(err)
	}
	b.f.now = b.f.now.Add(time.Hour)
	second, err := answerQuestion(b.qenv(), o)
	if err != nil || !second.Deduped || second.Answer != first.Answer {
		t.Fatalf("answer retry = %+v, %v", second, err)
	}
	if len(b.records(messageKindQuestionAnswer)) != 1 {
		t.Fatalf("a retry answered twice")
	}
}

// Who may answer: the recipient's worker, or the coordinator stepping in
// for one who isn't there. Nobody else, and not a message that isn't a
// question.
func TestQuestionAnswerScope(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.ask()
	if _, err := answerQuestion(b.qenv(), answerOpts{ID: res.ID, Text: "I know this one",
		Actor: qmpActor{Kind: qmpKindWorker, Task: "x-1"}}); err == nil || !strings.Contains(err.Error(), "was asked of b-2") {
		t.Fatalf("a bystander answered: %v", err)
	}
	ans, err := answerQuestion(b.qenv(), answerOpts{ID: res.ID, Text: "Per attempt; I read the server code.",
		Actor: qmpActor{Kind: qmpKindCoordinator, Name: "coordinator"}})
	if err != nil || ans.Status != messageAnswered {
		t.Fatalf("the coordinator couldn't step in: %+v, %v", ans, err)
	}
	if !strings.Contains(b.f.typed[len(b.f.typed)-1], "coordinator") {
		t.Fatalf("the answer doesn't say who gave it: %q", b.f.typed[len(b.f.typed)-1])
	}
	// Cancelling the anchor points at the flow instead of stranding it.
	if _, _, err := cancelMessage(b.f.env, res.ID, "operator"); err == nil || !strings.Contains(err.Error(), "settles on an answer") {
		t.Fatalf("cancel anchor: %v", err)
	}
}

// The verbs as a worker runs them, from its own environment, and the
// brief's example in particular.
func TestQuestionVerbsAndTheBriefExample(t *testing.T) {
	b := newBroadcastFixture(t)
	// Every role's brief names the moment and says to keep working.
	cfg := defaultConfig()
	for _, kind := range []string{roleImplementer, roleReviewer, roleInvestigator, roleRollout} {
		role, err := cfg.resolveRole(kind)
		if err != nil {
			t.Fatal(err)
		}
		brief := briefForRole(cfg, b.tasks["b-1"], role, "tj/b-1", "/tmp/wt", "/repos/app", "", "", "")
		for _, want := range []string{"quartermaster question ask <id>", "--default",
			"then keep working", "the answer or default interrupts you"} {
			if !strings.Contains(brief, want) {
				t.Fatalf("%s brief missing %q", kind, want)
			}
		}
	}

	b.f.vars[envTask] = "b-1"
	var out bytes.Buffer
	err := questionCmd(b.qenv(), []string{"ask", "b-2", "Per request or per attempt?",
		"--default", "I'll assume per request", "--key", "b-1-retry"}, &out)
	if err != nil {
		t.Fatalf("the brief's command failed: %v (%s)", err, out.String())
	}
	if !strings.Contains(out.String(), "Keep working on something else") {
		t.Fatalf("ask output = %s", out.String())
	}
	questions := b.records(messageKindWorkerQuestion)
	if len(questions) != 1 || questions[0].From.Task != "b-1" || questions[0].From.Kind != qmpKindWorker {
		t.Fatalf("questions = %+v", questions)
	}
	// A worker can't ask as somebody else, and the missing default is
	// refused at the verb too.
	if err := questionCmd(b.qenv(), []string{"ask", "b-2", "Q", "--default", "D", "--from", "x-1"}, &out); err == nil ||
		!strings.Contains(err.Error(), "you can't ask or answer as x-1") {
		t.Fatalf("spoofed asker: %v", err)
	}
	if err := questionCmd(b.qenv(), []string{"ask", "b-2", "Q"}, &out); err == nil ||
		!strings.Contains(err.Error(), "needs the default") {
		t.Fatalf("no default at the verb: %v", err)
	}

	b.f.vars[envTask] = "b-2"
	out.Reset()
	if err := questionCmd(b.qenv(), []string{"answer", questions[0].ID, "Per attempt."}, &out); err != nil {
		t.Fatalf("answer: %v (%s)", err, out.String())
	}
	out.Reset()
	if err := questionCmd(b.qenv(), []string{"list", "b-1"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "answered, b-1 → b-2") || !strings.Contains(out.String(), "default: I'll assume per request") {
		t.Fatalf("list = %s", out.String())
	}
	out.Reset()
	if err := questionCmd(b.qenv(), []string{"list", "b-1", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var rows []questionResult
	if err := json.Unmarshal(out.Bytes(), &rows); err != nil || len(rows) != 1 || rows[0].Status != messageAnswered {
		t.Fatalf("json list = %s, %v", out.String(), err)
	}
}

// The question really steers a running pi worker, because that's the
// whole reason the copy waits for a live recipient.
func TestQuestionSteersARunningWorker(t *testing.T) {
	b := newBroadcastFixture(t)
	b.f.piWorker("working")
	h := startHarness(t, "b-2")
	h.send("idle false")
	h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && !v })
	b.f.agents["b-2"] = &Agent{Name: "b-2", Kind: "pi", Status: "working", PaneID: "w1:p2", Host: localHost,
		Session: AgentSession{Agent: "pi"}}
	res := b.ask()
	b.qpass()
	got, _ := h.next(func(m map[string]any) bool { return m["user"] != nil })
	if got["deliverAs"] != "steer" {
		t.Fatalf("pi got it as %v, not a steer", got["deliverAs"])
	}
	text := got["user"].(string)
	for _, want := range []string{"question_delivery", res.ID, "quartermaster question answer"} {
		if !strings.Contains(text, want) {
			t.Fatalf("pi got %q, missing %q", text, want)
		}
	}
	if copies := b.records(messageKindQuestionDelivery); len(copies) != 1 ||
		copies[0].State != messageDelivered || copies[0].Transport != messageViaSocketSteer {
		t.Fatalf("the copy's record = %+v", copies)
	}
}

// The readout counts a cohort: what was asked in the window and where
// those questions stand, with time to answer from the records.
func TestQuestionMetricsReadout(t *testing.T) {
	since := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	now := since.Add(24 * time.Hour)
	at := func(h int) time.Time { return since.Add(time.Duration(h) * time.Hour) }
	answered, lateAt := at(2).Add(20*time.Minute), at(6)
	recs := coordinationRecords{Messages: []messageRecord{
		{ID: "q1", Kind: messageKindWorkerQuestion, State: messageAnswered, CreatedAt: at(2), AnsweredAt: &answered,
			From: &qmpActor{Kind: qmpKindWorker, Task: "b-1"}},
		{ID: "q2", Kind: messageKindWorkerQuestion, State: messageDefaulted, CreatedAt: at(3),
			From: &qmpActor{Kind: qmpKindWorker, Task: "b-1"}},
		{ID: "q3", Kind: messageKindWorkerQuestion, State: messageDefaulted, CreatedAt: at(4), LateAnswerID: "a3", LateAt: &lateAt,
			From: &qmpActor{Kind: qmpKindWorker, Task: "b-2"}},
		{ID: "q4", Kind: messageKindWorkerQuestion, State: messageOpen, CreatedAt: at(5)},
		{ID: "q0", Kind: messageKindWorkerQuestion, State: messageAnswered, CreatedAt: since.Add(-time.Hour), AnsweredAt: &answered},
		// The copies and answers are counted through their question, and
		// a worker's answer mustn't inflate the tell figure.
		{ID: "c1", Kind: messageKindQuestionDelivery, State: messageDelivered, CreatedAt: at(2), ReplyTo: "q1"},
		{ID: "a1", Kind: messageKindQuestionAnswer, State: messageDelivered, CreatedAt: at(2), ReplyTo: "q1",
			From: &qmpActor{Kind: qmpKindWorker, Task: "b-2"}},
		{ID: "d1", Kind: messageKindQuestionDefault, State: messageDelivered, CreatedAt: at(3), ReplyTo: "q2"},
	}}
	c := computeCoordinationMetrics(recs, nil, since, now)
	if c.QuestionsAsked != 4 || c.QuestionsAnswered != 1 || c.QuestionsDefaulted != 2 ||
		c.QuestionsLate != 1 || c.QuestionsOpen != 1 {
		t.Fatalf("questions = %+v", c)
	}
	if c.TimeToAnswerMinutes.N != 1 || c.TimeToAnswerMinutes.P50 != 20 {
		t.Fatalf("time to answer = %+v", c.TimeToAnswerMinutes)
	}
	if c.WorkerMessages != 0 {
		t.Fatalf("a question or an answer inflated the worker-sent figure: %+v", c)
	}
	var out strings.Builder
	renderCoordinationMetrics(&out, *c, "2026-12-21 00:00")
	for _, want := range []string{"4 asked, 1 answered, 2 took the asker's stated default",
		"1 of those had a late answer", "time to answer p50 20m"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("render missing %q:\n%s", want, out.String())
		}
	}
}

// Both tools where workers work: a read-only investigator can ask and
// answer, the scope is the tell scope, and the default is required by
// the schema and by the tool.
func TestMCPQuestionToolsScopedToRelatedTasks(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	tasks := map[string]Task{
		"p-1": {ID: "p-1", Title: "Plan", Status: StatusInProgress},
		"b-1": {ID: "b-1", Title: "Client", Status: StatusInProgress, Parent: "p-1"},
		"b-2": {ID: "b-2", Title: "Server", Status: StatusInProgress, Parent: "p-1"},
		"x-1": {ID: "x-1", Title: "Elsewhere", Status: StatusInProgress},
	}
	show := func(id string) (Task, error) {
		task, ok := tasks[id]
		if !ok {
			return Task{}, errTaskNotFound
		}
		return task, nil
	}
	var typed []string
	msgEnv := messageEnv{
		cfg: defaultConfig(), now: func() time.Time { return now }, show: show,
		getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "b-1"),
		agentFor: func(host, name string) (*Agent, error) {
			return &Agent{Name: name, PaneID: "w1:p1", Status: "idle"}, nil
		},
		typeInto: func(host, pane, text string) error { typed = append(typed, text); return nil },
		enforce:  func(Task, string, string) (string, error) { return "", nil },
		note:     func(string, string) error { return nil },
		logf:     func(string, ...any) {},
	}
	var denied []string
	srv := func(task, role string) *mcpServer {
		return mcpNewTestServer(t, role, defaultConfig(),
			mcpTestEnvMap("QUARTERMASTER_BEAD", task, "QUARTERMASTER_ROLE", role),
			func(sc *mcpServerConfig) {
				sc.StateDir = stateDir
				sc.Now = func() time.Time { return now }
				sc.TaskShow = show
				sc.MessageEnv = &msgEnv
				sc.JournalScopeDenied = func(task, tool, detail string) { denied = append(denied, task+":"+tool) }
			})
	}
	asker, recipient := srv("b-1", roleInvestigator), srv("b-2", roleInvestigator)

	call := func(s *mcpServer, id, tool string, args map[string]any) mcpRPCResp {
		args["v"] = 1
		return mcpRoundTrip(t, s, mcpTestCallReq(t, id, mcpProtocolVersion, tool, args))
	}
	// No default: refused, and nothing recorded.
	if e := mcpDecodeDomainError(t, call(asker, "q-0", "qm_question_ask", map[string]any{
		"bead": "b-2", "text": "Per request or per attempt?", "default": "  ",
	})); !strings.Contains(e.Error.Message, "needs the default") {
		t.Fatalf("blank default over MCP: %+v", e.Error)
	}
	res := mcpDecodeToolCallResult(t, call(asker, "q-1", "qm_question_ask", map[string]any{
		"bead": "b-2", "text": "Per request or per attempt?",
		"default": "I'll assume per request", "idempotency_key": "retry",
	}))
	if res.IsError {
		t.Fatalf("qm_question_ask failed: %s", res.Content[0].Text)
	}
	var env mcpQuestionEnvelope
	if err := json.Unmarshal(res.StructuredContent, &env); err != nil {
		t.Fatal(err)
	}
	if env.Status != messageOpen || env.Question.From.Task != "b-1" || env.Question.Key != "retry" ||
		!strings.Contains(env.Line, "Keep working on something else") {
		t.Fatalf("envelope = %+v", env)
	}
	// The retry dedupes, and an unrelated task is refused and journaled.
	if r := mcpDecodeToolCallResult(t, call(asker, "q-1b", "qm_question_ask", map[string]any{
		"bead": "b-2", "text": "Per request or per attempt?",
		"default": "I'll assume per request", "idempotency_key": "retry",
	})); r.IsError || !strings.Contains(r.Content[0].Text, `"deduped":true`) {
		t.Fatalf("retry = %s", r.Content[0].Text)
	}
	if e := mcpDecodeDomainError(t, call(asker, "q-2", "qm_question_ask", map[string]any{
		"bead": "x-1", "text": "Q", "default": "D",
	})); !strings.Contains(e.Error.Message, "may ask only") {
		t.Fatalf("unrelated over MCP: %+v", e.Error)
	}
	// The asker can't answer its own question; the recipient can.
	if e := mcpDecodeDomainError(t, call(asker, "a-0", "qm_question_answer", map[string]any{
		"question": env.Question.ID, "text": "Never mind, per attempt",
	})); !strings.Contains(e.Error.Message, "was asked of b-2") {
		t.Fatalf("self answer: %+v", e.Error)
	}
	ans := mcpDecodeToolCallResult(t, call(recipient, "a-1", "qm_question_answer", map[string]any{
		"question": env.Question.ID, "text": "Per attempt (retry.go:44).", "idempotency_key": "retry-answer",
	}))
	if ans.IsError || !strings.Contains(ans.Content[0].Text, `"status":"answered"`) {
		t.Fatalf("qm_question_answer = %s", ans.Content[0].Text)
	}
	if len(typed) != 1 || !strings.Contains(typed[0], "Per attempt") {
		t.Fatalf("the answer didn't reach the asker: %q", typed)
	}
	if len(denied) != 2 {
		t.Fatalf("denied = %v", denied)
	}
}
