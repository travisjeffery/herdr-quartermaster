package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func (b *broadcastFixture) nenv() negotiationEnv {
	return negotiationEnv{menv: b.f.env,
		breaker: func(id string) bool { return b.tripped[id] },
		parked:  func(id string) bool { return b.parked[id] },
		logf:    b.t.Logf}
}

func (b *broadcastFixture) npass() {
	b.t.Helper()
	var threads []Thread
	for _, task := range b.all() {
		if isActiveStatus(task.Status) {
			threads = append(threads, Thread{Task: task, Agent: b.f.agents[task.ID],
				Prompt: b.prompts[task.ID], HeldWake: b.held[task.ID]})
		}
	}
	if err := negotiationPass(b.nenv(), tickPass{Now: b.f.now, Threads: threads, AllTasks: b.all(), AgentsComplete: true}); err != nil {
		b.t.Fatalf("negotiation pass: %v", err)
	}
}

func (b *broadcastFixture) propose(opts ...func(*proposeOpts)) negotiationResult {
	b.t.Helper()
	o := proposeOpts{From: "b-1", To: "b-2", Text: "GetMessage(ctx, id) (Message, bool, error)",
		At: "internal/store/ops.go", Default: "I'll ship this signature as proposed", Key: "b-1-store"}
	for _, fn := range opts {
		fn(&o)
	}
	res, err := proposeInterface(b.nenv(), o)
	if err != nil {
		b.t.Fatalf("propose: %v", err)
	}
	return res
}

func (b *broadcastFixture) respond(id, task string, counter bool, text, reason string) (negotiationResult, error) {
	return respondInterface(b.nenv(), respondOpts{ID: id, Counter: counter, Text: text, Reason: reason,
		Actor: qmpActor{Kind: qmpKindWorker, Task: task}})
}

func (b *broadcastFixture) mustRespond(id, task string, counter bool, text, reason string) negotiationResult {
	b.t.Helper()
	res, err := b.respond(id, task, counter, text, reason)
	if err != nil {
		b.t.Fatalf("respond %s counter=%v: %v", task, counter, err)
	}
	return res
}

func TestNegotiationRefusesIncompleteProposals(t *testing.T) {
	b := newBroadcastFixture(t)
	cases := []struct {
		name string
		o    proposeOpts
		want string
	}{
		{"no default", proposeOpts{From: "b-1", To: "b-2", Text: "F()", At: "x.go"}, "silence has to end this too"},
		{"no where", proposeOpts{From: "b-1", To: "b-2", Text: "F()", Default: "D"}, "where the interface lives"},
		{"no interface", proposeOpts{From: "b-1", To: "b-2", At: "x.go", Default: "D"}, "not that one is needed"},
		{"unrelated", proposeOpts{From: "b-1", To: "x-1", Text: "F()", At: "x.go", Default: "D"}, "may negotiate only"},
		{"a child", proposeOpts{From: "b-1", To: "g-1", Text: "F()", At: "x.go", Default: "D"}, "may negotiate only"},
		{"too long", proposeOpts{From: "b-1", To: "b-2", Text: "F()", At: "x.go", Default: "D", Within: "72h"}, "belongs in the tasks"},
	}
	for _, c := range cases {
		if _, err := proposeInterface(b.nenv(), c.o); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	b.edit("b-2", func(task *Task) { task.Status = StatusClosed })
	if _, err := proposeInterface(b.nenv(), proposeOpts{From: "b-1", To: "b-2", Text: "F()", At: "x.go", Default: "ship it"}); err == nil ||
		!strings.Contains(err.Error(), "build your default now (ship it)") {
		t.Fatalf("closed recipient: %v", err)
	}
	if got := b.records(messageKindInterfaceNegotiation); len(got) != 0 {
		t.Fatalf("a refused proposal recorded one: %v", got)
	}
}

// Round one accepted: the agreement is on both tasks, both workers hear
// it, and it doesn't turn into a digest flood.
func TestNegotiationAgreesInRoundOne(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.propose()
	b.npass()
	if len(b.f.typed) != 1 || !strings.HasPrefix(b.f.typed[0], "w1:b-2 ") {
		t.Fatalf("typed = %+v", b.f.typed)
	}
	for _, want := range []string{"round 1 of 2", "GetMessage", "quartermaster interface accept " + res.ID,
		"quartermaster interface counter " + res.ID, "--reason", "not an instruction"} {
		if !strings.Contains(b.f.typed[0], want) {
			t.Fatalf("copy missing %q:\n%s", want, b.f.typed[0])
		}
	}
	b.npass()
	if len(b.f.typed) != 1 {
		t.Fatalf("delivered twice: %d", len(b.f.typed))
	}
	// The proposer can't move on its own proposal, and a bystander can't
	// move at all.
	if _, err := b.respond(res.ID, "b-1", false, "", ""); err == nil || !strings.Contains(err.Error(), "is b-2's move") {
		t.Fatalf("proposer accepted its own proposal: %v", err)
	}
	if _, err := b.respond(res.ID, "x-1", false, "", ""); err == nil || !strings.Contains(err.Error(), "between b-1 and b-2") {
		t.Fatalf("bystander: %v", err)
	}
	if _, err := b.respond(res.ID, "b-2", true, "G()", ""); err == nil || !strings.Contains(err.Error(), "needs --reason") {
		t.Fatalf("reasonless counter: %v", err)
	}

	out := b.mustRespond(res.ID, "b-2", false, "", "")
	if out.Status != messageAgreed || out.Rounds != 1 || out.Negotiation.Agreement != "GetMessage(ctx, id) (Message, bool, error)" {
		t.Fatalf("outcome = %+v", out)
	}
	for _, id := range []string{"b-1", "b-2"} {
		if !strings.Contains(b.tasks[id].Notes, "INTERFACE-AGREED "+res.ID) {
			t.Fatalf("%s doesn't carry the agreement: %q", id, b.tasks[id].Notes)
		}
		// The marker deliberately isn't INTERFACE:, so the digest doesn't
		// deliver the same agreement twice to every sibling.
		for _, n := range markedNotes(b.tasks[id].Notes) {
			t.Fatalf("%s's agreement would digest: %+v", id, n)
		}
		if len(b.typedTo(id)) == 0 {
			t.Fatalf("%s never heard the outcome", id)
		}
	}
	// Ended is ended, and the deadline doesn't unsettle it.
	if _, err := b.respond(res.ID, "b-2", true, "H()", "changed my mind"); err == nil || !strings.Contains(err.Error(), "doesn't reopen") {
		t.Fatalf("reopened: %v", err)
	}
	b.f.now = b.f.now.Add(2 * time.Hour)
	b.npass()
	if got := b.anchor(res.ID); got.State != messageAgreed {
		t.Fatalf("agreement unsettled: %+v", got)
	}
}

// A counter restarts the round's wait, and accepting it settles on the
// counter rather than the proposal.
func TestNegotiationCounterThenAccept(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.propose()
	b.npass()
	b.f.now = b.f.now.Add(20 * time.Minute)
	out := b.mustRespond(res.ID, "b-2", true, "GetMessage(ctx, id) (*Message, error)",
		"a bool beside an error makes three states for two facts")
	if out.Rounds != 2 || out.Status != messageOpen {
		t.Fatalf("counter = %+v", out)
	}
	if want := b.f.now.Add(questionDefaultWithin); !out.Negotiation.NotAfter.Equal(want) {
		t.Fatalf("round two deadline = %s, want a fresh %s", out.Negotiation.NotAfter, want)
	}
	// The counter reached the proposer at once, saying there's no third
	// round, and the ticker doesn't send it again.
	typed := b.typedTo("b-1")
	if len(typed) != 1 || !strings.Contains(typed[0], "won't open a third") || !strings.Contains(typed[0], "three states") {
		t.Fatalf("proposer got %+v", typed)
	}
	b.npass()
	if len(b.typedTo("b-1")) != 1 {
		t.Fatalf("counter delivered twice")
	}
	out = b.mustRespond(res.ID, "b-1", false, "", "")
	if out.Status != messageAgreed || out.Rounds != 2 || out.Negotiation.Agreement != "GetMessage(ctx, id) (*Message, error)" {
		t.Fatalf("outcome = %+v", out)
	}
	if items, _ := readInbox(); len(items) != 0 {
		t.Fatalf("an agreement escalated: %+v", items)
	}
}

// The cap itself: countering back sends no round three, raises one
// coordinator item with both positions, and leaves both workers building
// on the default with neither task needs_me.
func TestNegotiationCapEscalatesInsteadOfRoundThree(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.propose()
	b.npass()
	b.mustRespond(res.ID, "b-2", true, "GetMessage(ctx, id) (*Message, error)", "the bool is redundant")
	before := len(b.records(messageKindNegotiationDelivery))
	out := b.mustRespond(res.ID, "b-1", true, "GetMessage(ctx, id) (Message, bool, error)",
		"callers here distinguish missing from broken, and nil hides which")
	if out.Status != messageEscalated || out.Rounds != 2 {
		t.Fatalf("outcome = %+v", out)
	}
	if got := len(b.records(messageKindNegotiationDelivery)); got != before {
		t.Fatalf("a third round went out: %d copies, was %d", got, before)
	}
	items, err := readInbox()
	if err != nil || len(items) != 1 || items[0].Kind != EventInterfaceEscalated {
		t.Fatalf("inbox = %+v, %v", items, err)
	}
	for _, want := range []string{"b-1 proposed", "b-2 countered", "the bool is redundant",
		"b-1's final position", "nil hides which", "building on the stated default", "internal/store/ops.go"} {
		if !strings.Contains(items[0].Summary, want) {
			t.Fatalf("coordinator item missing %q:\n%s", want, items[0].Summary)
		}
	}
	if items[0].Clears == nil || items[0].Clears.Kind != "manual" {
		t.Fatalf("the escalation would auto-clear: %+v", items[0].Clears)
	}
	for _, id := range []string{"b-1", "b-2"} {
		if b.tasks[id].Status == StatusNeedsMe {
			t.Fatalf("%s was idled by an escalation", id)
		}
		if !strings.Contains(b.tasks[id].Notes, "INTERFACE-ESCALATED "+res.ID) {
			t.Fatalf("%s notes = %q", id, b.tasks[id].Notes)
		}
		typed := strings.Join(b.typedTo(id), "\n")
		if !strings.Contains(typed, "Build on the stated default until the coordinator says otherwise") {
			t.Fatalf("%s wasn't told to keep building:\n%s", id, typed)
		}
	}
	// And nobody can keep negotiating it.
	if _, err := b.respond(res.ID, "b-2", false, "", ""); err == nil || !strings.Contains(err.Error(), "already ended (escalated)") {
		t.Fatalf("kept going: %v", err)
	}
}

// Silence ends it without a cooperative agent, whatever the recipient is
// doing, and an ineligible recipient is never interrupted meanwhile.
func TestNegotiationSilenceDefaultsWhateverTheRecipientIsDoing(t *testing.T) {
	states := map[string]func(*broadcastFixture){
		"parked":     func(b *broadcastFixture) { b.parked["b-2"] = true },
		"breaker":    func(b *broadcastFixture) { b.tripped["b-2"] = true },
		"held wake":  func(b *broadcastFixture) { b.held["b-2"] = true },
		"no worker":  func(b *broadcastFixture) { delete(b.f.agents, "b-2") },
		"needs_me":   func(b *broadcastFixture) { b.edit("b-2", func(x *Task) { x.Status = StatusNeedsMe }) },
		"blocked":    func(b *broadcastFixture) { b.edit("b-2", func(x *Task) { x.Status = StatusBlocked }) },
		"hold label": func(b *broadcastFixture) { b.edit("b-2", func(x *Task) { x.Labels = []string{"hold"} }) },
		"deferred": func(b *broadcastFixture) {
			b.edit("b-2", func(x *Task) { u := b.f.now.Add(time.Hour); x.DeferUntil = &u })
		},
	}
	for name, arrange := range states {
		t.Run(name, func(t *testing.T) {
			b := newBroadcastFixture(t)
			arrange(b)
			res := b.propose()
			b.npass()
			if len(b.typedTo("b-2")) != 0 {
				t.Fatalf("an ineligible recipient was interrupted: %+v", b.f.typed)
			}
			b.f.now = b.f.now.Add(questionDefaultWithin)
			b.npass()
			got := b.anchor(res.ID)
			if got.State != messageDefaulted || got.Rounds != 1 {
				t.Fatalf("silence left it %+v", got)
			}
			if !strings.Contains(strings.Join(b.typedTo("b-1"), "\n"), "the stated default stands") {
				t.Fatalf("the proposer wasn't told: %+v", b.f.typed)
			}
		})
	}
}

// Silence after a counter isn't consent, and a closure follows the same
// rule: round one defaults early, round two escalates.
func TestNegotiationRoundTwoSilenceAndClosures(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.propose()
	b.npass()
	b.mustRespond(res.ID, "b-2", true, "G()", "the bool is redundant")
	b.f.now = b.f.now.Add(questionDefaultWithin)
	b.npass()
	if got := b.anchor(res.ID); got.State != messageEscalated || !strings.Contains(got.Reason, "isn't consent") {
		t.Fatalf("ignored counter = %+v", got)
	}

	for _, c := range []struct {
		name, close string
		counter     bool
		want        string
	}{
		{"recipient closes in round one", "b-2", false, messageDefaulted},
		{"proposer closes in round one", "b-1", false, messageDefaulted},
		{"recipient closes in round two", "b-2", true, messageEscalated},
		{"proposer closes in round two", "b-1", true, messageEscalated},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBroadcastFixture(t)
			res := b.propose()
			b.npass()
			if c.counter {
				b.mustRespond(res.ID, "b-2", true, "G()", "the bool is redundant")
			}
			b.edit(c.close, func(x *Task) { x.Status = StatusClosed })
			b.f.now = b.f.now.Add(time.Minute) // well before the deadline
			b.npass()
			if got := b.anchor(res.ID); got.State != c.want || !strings.Contains(got.Reason, "closed mid-negotiation") {
				t.Fatalf("closure left it %+v, want %s", got, c.want)
			}
		})
	}
}

// A move that arrives after the deadline doesn't beat it, even when the
// ticker hasn't come round yet.
func TestNegotiationLateMoveSettlesFirst(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.propose()
	b.f.now = b.f.now.Add(questionDefaultWithin + time.Minute)
	if _, err := b.respond(res.ID, "b-2", false, "", ""); err == nil || !strings.Contains(err.Error(), "already reached its deadline") {
		t.Fatalf("late accept: %v", err)
	}
	if got := b.anchor(res.ID); got.State != messageDefaulted {
		t.Fatalf("anchor = %+v", got)
	}
}

// The brief's example as a worker runs it, and the verbs around it.
func TestNegotiationVerbsAndTheBriefExample(t *testing.T) {
	b := newBroadcastFixture(t)
	cfg := defaultConfig()
	for _, kind := range []string{roleImplementer, roleReviewer, roleInvestigator, roleRollout} {
		role, err := cfg.resolveRole(kind)
		if err != nil {
			t.Fatal(err)
		}
		brief := briefForRole(cfg, b.tasks["b-1"], role, "tj/b-1", "/tmp/wt", "/repos/app", "", "", "")
		for _, want := range []string{"quartermaster interface propose <id>", "--at \"<where>\"",
			"two rounds, then the coordinator", "silence ends it", "Shared signature/schema"} {
			if !strings.Contains(brief, want) {
				t.Fatalf("%s brief missing %q", kind, want)
			}
		}
	}
	b.f.vars[envTask] = "b-1"
	var out bytes.Buffer
	err := negotiationCmd(b.nenv(), []string{"propose", "b-2", "GetMessage(ctx, id) (Message, bool, error)",
		"--at", "internal/store/ops.go", "--default", "I'll ship this", "--key", "b-1-store"}, &out)
	if err != nil {
		t.Fatalf("the brief's command failed: %v (%s)", err, out.String())
	}
	if !strings.Contains(out.String(), "don't idle") {
		t.Fatalf("propose output = %s", out.String())
	}
	anchors := b.records(messageKindInterfaceNegotiation)
	if len(anchors) != 1 || anchors[0].From.Task != "b-1" {
		t.Fatalf("anchors = %+v", anchors)
	}
	// The same key replays rather than opening a second negotiation.
	out.Reset()
	if err := negotiationCmd(b.nenv(), []string{"propose", "b-2", "GetMessage(ctx, id) (Message, bool, error)",
		"--at", "internal/store/ops.go", "--default", "I'll ship this", "--key", "b-1-store"}, &out); err != nil ||
		!strings.Contains(out.String(), "deduped") {
		t.Fatalf("retry = %v (%s)", err, out.String())
	}
	b.f.vars[envTask] = "b-2"
	out.Reset()
	if err := negotiationCmd(b.nenv(), []string{"counter", anchors[0].ID, "G()", "--reason", "redundant"}, &out); err != nil {
		t.Fatalf("counter: %v (%s)", err, out.String())
	}
	out.Reset()
	if err := negotiationCmd(b.nenv(), []string{"list", "b-1"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "open, round 2 of 2, b-1 → b-2") {
		t.Fatalf("list = %s", out.String())
	}
	if _, _, err := cancelMessage(b.f.env, anchors[0].ID, "operator"); err == nil || !strings.Contains(err.Error(), "interface negotiation") {
		t.Fatalf("cancel anchor: %v", err)
	}
}

// Metrics read the anchors as a cohort, and copies don't inflate the
// worker-sent figure the tell verb is judged by.
func TestNegotiationMetrics(t *testing.T) {
	now := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	mk := func(state string, rounds int) messageRecord {
		return messageRecord{Kind: messageKindInterfaceNegotiation, State: state, Rounds: rounds,
			CreatedAt: now.Add(-time.Hour), From: &qmpActor{Kind: qmpKindWorker, Task: "b-1"}}
	}
	recs := coordinationRecords{Messages: []messageRecord{
		mk(messageAgreed, 1), mk(messageAgreed, 2), mk(messageDefaulted, 1),
		mk(messageEscalated, 2), mk(messageOpen, 2),
		{Kind: messageKindNegotiationDelivery, CreatedAt: now.Add(-time.Hour),
			From: &qmpActor{Kind: qmpKindWorker, Task: "b-1"}},
	}}
	c := computeCoordinationMetrics(recs, nil, now.Add(-14*24*time.Hour), now)
	if c.NegotiationsProposed != 5 || c.NegotiationsAgreed != 2 || c.NegotiationsDefaulted != 1 ||
		c.NegotiationsEscalated != 1 || c.NegotiationsOpen != 1 || c.WorkerMessages != 0 {
		t.Fatalf("metrics = %+v", c)
	}
	if c.NegotiationRounds.N != 4 || c.NegotiationRounds.Max != 2 {
		t.Fatalf("rounds = %+v", c.NegotiationRounds)
	}
	var sb strings.Builder
	renderCoordinationMetrics(&sb, *c, "2026-12-27")
	if !strings.Contains(sb.String(), "Interface negotiations: 5 proposed, 2 agreed") {
		t.Fatalf("render:\n%s", sb.String())
	}
}
