package main

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// broadcastFixture is a plan with running workers and a fake transport:
// a plan task, two children, a grandchild, a task that depends on the
// plan without being on it, and an unrelated task. Delivery goes through
// the ordinary message queue, so an idle pane worker is typed into and a
// working one holds its copy exactly as it would live.
type broadcastFixture struct {
	t       *testing.T
	f       *msgFixture
	tasks   map[string]Task
	prompts map[string]*ApprovalPrompt
	held    map[string]bool
	tripped map[string]bool
	parked  map[string]bool
}

func newBroadcastFixture(t *testing.T) *broadcastFixture {
	t.Helper()
	f := newMsgFixture(t)
	b := &broadcastFixture{t: t, f: f, prompts: map[string]*ApprovalPrompt{},
		held: map[string]bool{}, tripped: map[string]bool{}, parked: map[string]bool{},
		tasks: map[string]Task{
			"p-1": {ID: "p-1", Title: "The plan", Status: StatusInProgress, CreatedAt: f.now.Add(-24 * time.Hour)},
			"b-1": {ID: "b-1", Title: "Build the client", Status: StatusInProgress, Parent: "p-1", CreatedAt: f.now.Add(-24 * time.Hour)},
			"b-2": {ID: "b-2", Title: "Build the server", Status: StatusInProgress, Parent: "p-1", CreatedAt: f.now.Add(-24 * time.Hour)},
			"g-1": {ID: "g-1", Title: "Wire the client cache", Status: StatusInProgress, Parent: "b-1", CreatedAt: f.now.Add(-24 * time.Hour)},
			"d-1": {ID: "d-1", Title: "Depends on the plan", Status: StatusInProgress, CreatedAt: f.now.Add(-24 * time.Hour),
				Dependencies: []Dependency{{DependsOn: "p-1", Type: "blocks"}}},
			"x-1": {ID: "x-1", Title: "Unrelated", Status: StatusInProgress, CreatedAt: f.now.Add(-24 * time.Hour)},
		}}
	for _, id := range []string{"b-1", "b-2", "g-1", "d-1", "x-1"} {
		f.agents[id] = &Agent{Name: id, Kind: "claude", Status: "idle", PaneID: "w1:" + id}
	}
	f.env.show = func(id string) (Task, error) {
		if task, ok := b.tasks[id]; ok {
			return task, nil
		}
		return Task{}, fmt.Errorf("%w: %s", errTaskNotFound, id)
	}
	f.env.note = func(id, text string) error {
		task, ok := b.tasks[id]
		if !ok {
			return fmt.Errorf("%w: %s", errTaskNotFound, id)
		}
		task.Notes += text + "\n"
		b.tasks[id] = task
		f.notes = append(f.notes, id+" "+text)
		return nil
	}
	return b
}

func (b *broadcastFixture) env() broadcastEnv {
	return broadcastEnv{menv: b.f.env, list: func() ([]Task, error) { return b.all(), nil },
		breaker: func(id string) bool { return b.tripped[id] },
		parked:  func(id string) bool { return b.parked[id] },
		logf:    b.t.Logf}
}

func (b *broadcastFixture) all() []Task {
	var out []Task
	for _, id := range slices.Sorted(maps.Keys(b.tasks)) {
		if task := b.tasks[id]; task.Status != StatusClosed {
			out = append(out, task)
		}
	}
	return out
}

func (b *broadcastFixture) pass() {
	b.t.Helper()
	var threads []Thread
	for _, task := range b.all() {
		if isActiveStatus(task.Status) {
			threads = append(threads, Thread{Task: task, Agent: b.f.agents[task.ID],
				Prompt: b.prompts[task.ID], HeldWake: b.held[task.ID]})
		}
	}
	if err := broadcastPass(b.env(), tickPass{Now: b.f.now, Threads: threads, AllTasks: b.all(), AgentsComplete: true}); err != nil {
		b.t.Fatalf("broadcast pass at %s: %v", b.f.now.Format(time.RFC3339), err)
	}
}

// deliver is the ordinary delivery pass, which is what lands a held copy
// at a worker's next rest and cancels one whose broadcast went stale.
func (b *broadcastFixture) deliver() {
	b.t.Helper()
	if err := deliverQueuedMessages(b.f.env, b.all()); err != nil {
		b.t.Fatalf("delivery pass: %v", err)
	}
}

func (b *broadcastFixture) broadcast(text string, opts ...func(*broadcastOpts)) broadcastResult {
	b.t.Helper()
	o := broadcastOpts{Plan: "p-1", Text: text}
	for _, fn := range opts {
		fn(&o)
	}
	res, err := sendBroadcast(b.env(), o)
	if err != nil {
		b.t.Fatalf("broadcast %q: %v", text, err)
	}
	return res
}

func (b *broadcastFixture) edit(id string, fn func(*Task)) {
	task := b.tasks[id]
	fn(&task)
	b.tasks[id] = task
}

func (b *broadcastFixture) records(kind string) []messageRecord {
	b.t.Helper()
	messages, err := listMessages()
	if err != nil {
		b.t.Fatal(err)
	}
	var out []messageRecord
	for _, m := range messages {
		if m.Kind == kind {
			out = append(out, m)
		}
	}
	return out
}

func (b *broadcastFixture) copies(task string) []messageRecord {
	var out []messageRecord
	for _, m := range b.records(messageKindBroadcastDelivery) {
		if m.To.Task == task {
			out = append(out, m)
		}
	}
	return out
}

func (b *broadcastFixture) typedTo(task string) []string {
	var out []string
	for _, s := range b.f.typed {
		if strings.HasPrefix(s, "w1:"+task+" ") {
			out = append(out, s)
		}
	}
	return out
}

// One broadcast reaches the whole plan and nobody else, labelled as a
// correction rather than sibling information, and it lands on the plan
// task where a reviewer can read it.
func TestBroadcastReachesThePlan(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.broadcast("The store keys on (task_id, seq), not task_id alone, so a client that dedupes on task_id drops real events.\nFINDING: quoted, not the plan's own finding")
	if res.Broadcast.State != messageCurrent || res.Broadcast.NotAfter == nil ||
		!res.Broadcast.NotAfter.Equal(b.f.now.Add(broadcastDefaultLife)) {
		t.Fatalf("anchor = %+v", res.Broadcast)
	}
	note := b.tasks["p-1"].Notes
	if !strings.Contains(note, "BROADCAST "+res.ID) || !strings.Contains(note, "| The store keys on") {
		t.Fatalf("the plan's notes don't carry the broadcast:\n%s", note)
	}
	if marked := markedNotes(note); len(marked) != 0 {
		t.Fatalf("a broadcast quoting a FINDING: line would be digested as one: %v", marked)
	}
	b.pass()
	for _, id := range []string{"b-1", "b-2", "g-1"} {
		got := b.typedTo(id)
		if len(got) != 1 {
			t.Fatalf("%s got %d copies: %q", id, len(got), got)
		}
		for _, want := range []string{
			"broadcast_delivery",
			"a coordinator or operator correction to your plan, not sibling information",
			"if it conflicts with your task text, the task wins",
			"act on them rather than weighing them the way you'd weigh a sibling's finding",
			"no acknowledgement is wanted",
			"The store keys on (task_id, seq)",
			res.ID,
		} {
			if !strings.Contains(got[0], want) {
				t.Fatalf("%s's copy is missing %q:\n%s", id, want, got[0])
			}
		}
	}
	for _, id := range []string{"d-1", "x-1"} {
		if got := b.copies(id); len(got) != 0 {
			t.Fatalf("%s isn't on the plan but got %v", id, got)
		}
	}
	b.f.now = b.f.now.Add(24 * time.Hour)
	b.pass()
	if got := b.records(messageKindBroadcastDelivery); len(got) != 3 {
		t.Fatalf("a later pass sent more copies: %v", got)
	}
	b.broadcast("The client cache is write-through now.", func(o *broadcastOpts) { o.Plan = "b-1" })
	b.pass()
	if len(b.copies("b-1")) != 2 || len(b.copies("g-1")) != 2 || len(b.copies("b-2")) != 1 {
		t.Fatalf("nested broadcast went to b-1 %d, g-1 %d, b-2 %d copies",
			len(b.copies("b-1")), len(b.copies("g-1")), len(b.copies("b-2")))
	}
}

// The late joiner is the point: a task created and dispatched after the
// correction finds it in its brief, a task added to the plan while it's
// already running picks it up on the next pass, and neither is
// interrupted with it a second time.
func TestBroadcastLateJoiners(t *testing.T) {
	b := newBroadcastFixture(t)
	res := b.broadcast("Use /v2/digest; /v1/digest is gone and anything built against it is wrong.")
	b.pass()
	b.f.now = b.f.now.Add(48 * time.Hour)
	late := Task{ID: "b-9", Title: "A task written before the correction", Status: StatusInProgress,
		Parent: "p-1", CreatedAt: b.f.now}
	b.tasks["b-9"] = late
	preview := broadcastBriefSection(b.env(), late, true)
	if !strings.Contains(preview, "Corrections to your plan, sent before you started:") ||
		!strings.Contains(preview, "/v2/digest") || !strings.Contains(preview, "the task wins") {
		t.Fatalf("the previewed brief doesn't carry the correction:\n%s", preview)
	}
	if got := b.copies("b-9"); len(got) != 0 {
		t.Fatalf("a brief preview recorded a delivery: %v", got)
	}
	section := broadcastBriefSection(b.env(), late, false)
	if section != preview {
		t.Fatalf("the dispatched brief differs from the preview:\n%q\n%q", section, preview)
	}
	copies := b.copies("b-9")
	if len(copies) != 1 || copies[0].Transport != messageViaBrief || copies[0].State != messageDelivered ||
		!slices.Equal(copies[0].Broadcasts, []string{res.ID}) || !slices.Equal(copies[0].LateBroadcasts, []string{res.ID}) {
		t.Fatalf("the brief's delivery record = %+v", copies)
	}
	// The worker starts, and the ticker leaves it alone.
	b.f.agents["b-9"] = &Agent{Name: "b-9", Kind: "claude", Status: "idle", PaneID: "w1:b-9"}
	b.pass()
	if got := b.typedTo("b-9"); len(got) != 0 {
		t.Fatalf("the ticker interrupted a worker whose brief had the correction: %q", got)
	}
	// A brief rendered again — a dispatch that failed after rendering —
	// still prints it in full, and doesn't record a second copy.
	if again := broadcastBriefSection(b.env(), late, false); !strings.Contains(again, "/v2/digest") {
		t.Fatalf("a second brief dropped the correction:\n%s", again)
	}
	if got := b.copies("b-9"); len(got) != 1 {
		t.Fatalf("a second brief recorded %d copies", len(got))
	}

	// Added to the plan while already running: the next pass finds it.
	b.edit("x-1", func(task *Task) { task.Parent = "p-1" })
	b.pass()
	if got := b.typedTo("x-1"); len(got) != 1 || !strings.Contains(got[0], "/v2/digest") {
		t.Fatalf("a task added to the plan later didn't pick the correction up: %q", got)
	}

	// A task created after the broadcast and reached by the ticker
	// rather than its brief still counts as a late joiner.
	b.tasks["b-8"] = Task{ID: "b-8", Title: "Resumed, not dispatched", Status: StatusInProgress,
		Parent: "p-1", CreatedAt: b.f.now}
	b.f.agents["b-8"] = &Agent{Name: "b-8", Kind: "claude", Status: "idle", PaneID: "w1:b-8"}
	b.pass()
	if got := b.copies("b-8"); len(got) != 1 || len(got[0].LateBroadcasts) != 1 {
		t.Fatalf("b-8's copy = %+v", got)
	}
}

// A superseded or withdrawn broadcast doesn't reach anyone else, and a
// copy already waiting in the queue is canceled rather than delivered.
func TestBroadcastSupersededAndWithdrawn(t *testing.T) {
	b := newBroadcastFixture(t)
	b.f.agents["b-1"].Status = "working" // a pane worker mid-turn holds its copy
	old := b.broadcast("Use /v2/digest.")
	b.pass()
	if got := b.copies("b-1"); len(got) != 1 || got[0].State != messageQueued {
		t.Fatalf("a busy pane worker didn't hold its copy: %+v", got)
	}
	fresh := b.broadcast("Stay on /v1/digest after all; /v2 isn't deployed.", func(o *broadcastOpts) {
		o.Supersedes = []string{old.ID}
	})
	anchor, _ := readMessage(old.ID)
	if anchor.State != messageSuperseded || anchor.SupersededBy != fresh.ID {
		t.Fatalf("the old anchor = %+v", anchor)
	}
	b.f.agents["b-1"].Status = "idle"
	b.deliver()
	if got := b.typedTo("b-1"); len(got) != 0 {
		t.Fatalf("a superseded correction was delivered anyway: %q", got)
	}
	if got := b.copies("b-1"); got[0].State != messageCanceled || !strings.Contains(got[0].Reason, "superseded by "+fresh.ID) {
		t.Fatalf("the waiting copy = %+v", got[0])
	}
	b.pass()
	got := b.typedTo("b-1")
	if len(got) != 1 || !strings.Contains(got[0], "Stay on /v1/digest") ||
		!strings.Contains(got[0], "This replaces "+old.ID) {
		t.Fatalf("the replacement didn't arrive cleanly: %q", got)
	}
	if strings.Contains(got[0], "\n  Use /v2/digest.\n") {
		t.Fatalf("the replacement also carried what it replaced: %q", got[0])
	}
	// A worker dispatched now sees only what the plan stands behind.
	late := Task{ID: "b-9", Status: StatusInProgress, Parent: "p-1", CreatedAt: b.f.now}
	b.tasks["b-9"] = late
	if section := broadcastBriefSection(b.env(), late, true); strings.Contains(section, "\n  Use /v2/digest.\n") ||
		!strings.Contains(section, "Stay on /v1/digest") {
		t.Fatalf("a late brief carries a superseded correction:\n%s", section)
	}
	// Superseding what's already superseded, or another plan's, refuses.
	if _, err := sendBroadcast(b.env(), broadcastOpts{Plan: "p-1", Text: "again", Supersedes: []string{old.ID}}); err == nil ||
		!strings.Contains(err.Error(), "already superseded") {
		t.Fatalf("superseding twice = %v", err)
	}
	if _, err := sendBroadcast(b.env(), broadcastOpts{Plan: "x-1", Text: "again", Supersedes: []string{fresh.ID}}); err == nil ||
		!strings.Contains(err.Error(), "only its own plan's") {
		t.Fatalf("superseding another plan's = %v", err)
	}

	// Withdrawal stops everyone who hasn't had it.
	wrong := b.broadcast("The cache is write-through.")
	b.edit("b-2", func(task *Task) { task.Status = StatusNeedsMe })
	b.pass()
	if _, _, err := withdrawBroadcast(b.env(), wrong.ID, "coordinator", "the cache is write-back; I misread the config"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.tasks["p-1"].Notes, "BROADCAST WITHDRAWN "+wrong.ID) {
		t.Fatalf("the plan's notes don't carry the withdrawal:\n%s", b.tasks["p-1"].Notes)
	}
	b.edit("b-2", func(task *Task) { task.Status = StatusInProgress })
	b.pass()
	for _, s := range b.typedTo("b-2") {
		if strings.Contains(s, "write-through") {
			t.Fatalf("a withdrawn correction reached a returning worker: %q", s)
		}
	}
	if _, already, err := withdrawBroadcast(b.env(), wrong.ID, "coordinator", ""); err != nil || !already {
		t.Fatalf("withdrawing twice = %v, already %v", err, already)
	}
}

// Expiry is a question asked at delivery time, and a copy that expires
// while it waits doesn't take the broadcasts beside it down with it.
func TestBroadcastExpiry(t *testing.T) {
	b := newBroadcastFixture(t)
	b.f.agents["b-1"].Status = "working"
	short := b.broadcast("The staging grant is up for an hour.", func(o *broadcastOpts) {
		o.NotAfter = b.f.now.Add(time.Hour).Format(time.RFC3339)
	})
	long := b.broadcast("Use /v2/digest from here on.")
	b.pass()
	copies := b.copies("b-1")
	if len(copies) != 1 || copies[0].State != messageQueued || len(copies[0].Broadcasts) != 2 ||
		!copies[0].NotAfter.Equal(*short.Broadcast.NotAfter) {
		t.Fatalf("the waiting copy = %+v", copies)
	}
	b.f.now = b.f.now.Add(2 * time.Hour)
	b.f.agents["b-1"].Status = "idle"
	b.deliver()
	if got := b.copies("b-1"); got[0].State != messageExpired {
		t.Fatalf("a copy past its earliest deadline = %+v", got[0])
	}
	b.pass()
	got := b.typedTo("b-1")
	if len(got) != 1 || !strings.Contains(got[0], "/v2/digest") || strings.Contains(got[0], "staging grant") {
		t.Fatalf("what survived the expiry = %q", got)
	}
	// Past its life a broadcast greets nobody, brief included.
	b.f.now = long.Broadcast.NotAfter.Add(time.Hour)
	late := Task{ID: "b-9", Status: StatusInProgress, Parent: "p-1", CreatedAt: b.f.now}
	b.tasks["b-9"] = late
	b.f.agents["b-9"] = &Agent{Name: "b-9", Kind: "claude", Status: "idle", PaneID: "w1:b-9"}
	if section := broadcastBriefSection(b.env(), late, false); section != "" {
		t.Fatalf("an expired broadcast rode in a brief:\n%s", section)
	}
	b.pass()
	if got := b.copies("b-9"); len(got) != 0 {
		t.Fatalf("an expired broadcast was delivered: %v", got)
	}
	if r := broadcastResultOf(long.Broadcast, b.f.now); r.Status != messageExpired {
		t.Fatalf("an expired anchor reads as %q", r.Status)
	}
}

// A worker returning to a plan that was corrected twelve times gets one
// message, not twelve interrupts, and the older remainder is a count with
// a pointer rather than a wall.
func TestBroadcastCoalescing(t *testing.T) {
	b := newBroadcastFixture(t)
	delete(b.f.agents, "b-1")
	for i := 1; i <= 12; i++ {
		b.broadcast(fmt.Sprintf("Correction number %d to the shared interface.", i))
		b.f.now = b.f.now.Add(time.Hour)
	}
	b.f.agents["b-1"] = &Agent{Name: "b-1", Kind: "claude", Status: "idle", PaneID: "w1:b-1"}
	b.pass()
	got := b.typedTo("b-1")
	if len(got) != 1 {
		t.Fatalf("twelve broadcasts became %d messages", len(got))
	}
	for _, want := range []string{
		"12 corrections you haven't seen, collected into this one message rather than 12 interrupts",
		"4 older broadcasts still current and aren't printed here",
		"BROADCAST notes on p-1",
		"Correction number 12",
		"Correction number 5",
	} {
		if !strings.Contains(got[0], want) {
			t.Fatalf("the coalesced copy is missing %q:\n%s", want, got[0])
		}
	}
	if strings.Contains(got[0], "Correction number 1 to") {
		t.Fatalf("the coalesced copy printed everything anyway:\n%s", got[0])
	}
	if copies := b.copies("b-1"); len(copies) != 1 || len(copies[0].Broadcasts) != 12 {
		t.Fatalf("the copy's record = %+v", copies)
	}
	// The omitted four count as covered: the worker was told they exist
	// and where they are, so they don't drip out afterwards.
	b.f.now = b.f.now.Add(24 * time.Hour)
	b.pass()
	if got := b.typedTo("b-1"); len(got) != 1 {
		t.Fatalf("the older remainder dripped out later: %d messages", len(got))
	}
}

// Nothing is queued for a task that isn't working, and every one of those
// states picks the correction up when it returns, if it's still current.
func TestBroadcastGuardrails(t *testing.T) {
	guards := map[string]func(b *broadcastFixture, on bool){
		"paused": func(b *broadcastFixture, on bool) {
			b.edit("b-1", func(task *Task) { task.Status = map[bool]string{true: "paused", false: StatusInProgress}[on] })
		},
		"blocked": func(b *broadcastFixture, on bool) {
			b.edit("b-1", func(task *Task) { task.Status = map[bool]string{true: StatusBlocked, false: StatusInProgress}[on] })
		},
		"needs_me": func(b *broadcastFixture, on bool) {
			b.edit("b-1", func(task *Task) { task.Status = map[bool]string{true: StatusNeedsMe, false: StatusInProgress}[on] })
		},
		"open and undispatched": func(b *broadcastFixture, on bool) {
			b.edit("b-1", func(task *Task) { task.Status = map[bool]string{true: StatusOpen, false: StatusInProgress}[on] })
		},
		"deferred": func(b *broadcastFixture, on bool) {
			b.edit("b-1", func(task *Task) {
				task.DeferUntil = nil
				if on {
					until := b.f.now.Add(24 * time.Hour)
					task.DeferUntil = &until
				}
			})
		},
		"held": func(b *broadcastFixture, on bool) {
			b.edit("b-1", func(task *Task) {
				task.Labels = nil
				if on {
					task.Labels = []string{"hold"}
				}
			})
		},
		"waiting on an approval": func(b *broadcastFixture, on bool) {
			b.prompts["b-1"] = nil
			if on {
				b.prompts["b-1"] = &ApprovalPrompt{}
			}
		},
		"agent blocked": func(b *broadcastFixture, on bool) {
			b.f.agents["b-1"].Status = map[bool]string{true: "blocked", false: "idle"}[on]
		},
		"held wake":       func(b *broadcastFixture, on bool) { b.held["b-1"] = on },
		"breaker tripped": func(b *broadcastFixture, on bool) { b.tripped["b-1"] = on },
		"parked":          func(b *broadcastFixture, on bool) { b.parked["b-1"] = on },
		"workerless": func(b *broadcastFixture, on bool) {
			if on {
				delete(b.f.agents, "b-1")
			} else {
				b.f.agents["b-1"] = &Agent{Name: "b-1", Kind: "claude", Status: "idle", PaneID: "w1:b-1"}
			}
		},
	}
	for name, guard := range guards {
		t.Run(name, func(t *testing.T) {
			b := newBroadcastFixture(t)
			guard(b, true)
			b.broadcast("Use /v2/digest.")
			b.pass()
			b.deliver()
			if got := b.copies("b-1"); len(got) != 0 {
				t.Fatalf("a %s task got a copy queued for it: %+v", name, got)
			}
			guard(b, false)
			b.pass()
			if got := b.typedTo("b-1"); len(got) != 1 || !strings.Contains(got[0], "/v2/digest") {
				t.Fatalf("a task back from %s didn't pick the correction up: %q", name, got)
			}
		})
	}
	// A closed task is simply not on the plan any more.
	b := newBroadcastFixture(t)
	b.edit("b-1", func(task *Task) { task.Status = StatusClosed })
	b.broadcast("Use /v2/digest.")
	b.pass()
	if got := b.copies("b-1"); len(got) != 0 {
		t.Fatalf("a closed task got a broadcast: %v", got)
	}
	// A copy queued while the task worked doesn't wake it once it parks.
	b = newBroadcastFixture(t)
	b.f.agents["b-1"].Status = "working"
	b.broadcast("Use /v2/digest.")
	b.pass()
	b.f.agents["b-1"].Status = "idle"
	b.edit("b-1", func(task *Task) { task.Status = StatusNeedsMe })
	b.deliver()
	if got := b.copies("b-1"); got[0].State != messageQueued || len(b.typedTo("b-1")) != 0 {
		t.Fatalf("a needs_me task was woken by its broadcast: %+v", got)
	}
	b.edit("b-1", func(task *Task) { task.Status = StatusInProgress })
	b.deliver()
	if got := b.typedTo("b-1"); len(got) != 1 {
		t.Fatalf("the copy didn't land once the task worked again: %q", got)
	}
}

// A plan where nobody ever returns is a complete outcome: the broadcast
// expires, nothing is queued, and nothing is waiting on an
// acknowledgement.
func TestBroadcastNobodyAnswers(t *testing.T) {
	b := newBroadcastFixture(t)
	b.f.agents = map[string]*Agent{}
	res := b.broadcast("Use /v2/digest.")
	for range 5 {
		b.pass()
		b.f.now = b.f.now.Add(24 * time.Hour)
	}
	b.f.now = res.Broadcast.NotAfter.Add(time.Hour)
	b.pass()
	b.deliver()
	if got := b.records(messageKindBroadcastDelivery); len(got) != 0 {
		t.Fatalf("a plan with no workers produced copies: %v", got)
	}
	var out bytes.Buffer
	if err := broadcastCmd(b.env(), []string{"list", "p-1"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), res.ID+" expired") || !strings.Contains(out.String(), "delivered to 0") {
		t.Fatalf("the list doesn't say where it ended:\n%s", out.String())
	}
}

// Workers can't borrow the coordinator's grade, the bounds refuse
// plainly, and a retry under the same key is one broadcast.
func TestBroadcastVerb(t *testing.T) {
	b := newBroadcastFixture(t)
	b.f.vars[envTask] = "b-1"
	if _, err := sendBroadcast(b.env(), broadcastOpts{Plan: "p-1", Text: "everyone use my interface", By: "worker"}); err == nil ||
		!strings.Contains(err.Error(), "a worker can't broadcast") || !strings.Contains(err.Error(), "FINDING:") {
		t.Fatalf("a worker broadcasting = %v", err)
	}
	delete(b.f.vars, envTask)
	if _, err := sendBroadcast(b.env(), broadcastOpts{Plan: "p-1", Text: "x", By: "inbox-runner"}); err == nil {
		t.Fatal("the inbox runner broadcast to a plan")
	}
	for _, o := range []broadcastOpts{
		{Plan: "p-1", Text: "  "},
		{Plan: "p-1", Text: strings.Repeat("x", broadcastMaxTextRunes+1)},
		{Plan: "p-1", Text: "x", NotAfter: b.f.now.Add(-time.Hour).Format(time.RFC3339)},
		{Plan: "p-1", Text: "x", NotAfter: b.f.now.Add(60 * 24 * time.Hour).Format(time.RFC3339)},
		{Plan: "nope", Text: "x"},
	} {
		if _, err := sendBroadcast(b.env(), o); err == nil {
			t.Fatalf("sendBroadcast(%+v) was accepted", o)
		}
	}
	b.edit("x-1", func(task *Task) { task.Status = StatusClosed })
	if _, err := sendBroadcast(b.env(), broadcastOpts{Plan: "x-1", Text: "x"}); err == nil ||
		!strings.Contains(err.Error(), "closed") {
		t.Fatalf("broadcasting to a closed plan = %v", err)
	}

	// The same key and the same command is one broadcast and one note,
	// even though the default deadline would compute differently now.
	first := b.broadcast("Use /v2/digest.", func(o *broadcastOpts) { o.Key = "p-1-digest-v2" })
	b.f.now = b.f.now.Add(time.Hour)
	again, err := sendBroadcast(b.env(), broadcastOpts{Plan: "p-1", Text: "Use /v2/digest.", Key: "p-1-digest-v2"})
	if err != nil {
		t.Fatalf("a retry conflicted with itself: %v", err)
	}
	if !again.Deduped || again.ID != first.ID || len(b.records(messageKindPlanBroadcast)) != 1 {
		t.Fatalf("a retry = %+v", again)
	}
	if n := strings.Count(b.tasks["p-1"].Notes, "BROADCAST "+first.ID); n != 1 {
		t.Fatalf("the plan carries the note %d times", n)
	}
	if _, err := sendBroadcast(b.env(), broadcastOpts{Plan: "p-1", Text: "something else", Key: "p-1-digest-v2"}); err == nil {
		t.Fatal("the same key carried a different correction")
	}
	// A broadcast isn't a queued message, and cancelling it says so.
	if _, _, err := cancelMessage(b.f.env, first.ID, "coordinator"); err == nil ||
		!strings.Contains(err.Error(), "broadcast withdraw") {
		t.Fatalf("canceling an anchor = %v", err)
	}

	// The CLI itself: send, list, withdraw, and usage.
	var out bytes.Buffer
	if err := broadcastCmd(b.env(), []string{"p-1", "The cache is write-back.", "--key", "p-1-cache"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "finds it in its brief") || !strings.Contains(out.String(), "nobody has to acknowledge it") {
		t.Fatalf("the verb's line = %q", out.String())
	}
	out.Reset()
	if err := broadcastCmd(b.env(), []string{"list", "p-1"}, &out); err != nil || !strings.Contains(out.String(), "write-back") {
		t.Fatalf("list = %v: %s", err, out.String())
	}
	if err := broadcastCmd(b.env(), []string{"p-1"}, &out); err == nil {
		t.Fatal("a broadcast with no correction was accepted")
	}
}

// End to end through the ordinary queue with a fake transport: the ticker
// steers a running pi turn with the correction, breaker check included,
// rather than queueing it behind a turn whose p90 is twenty-one minutes.
func TestBroadcastSteersRunningPiWorker(t *testing.T) {
	b := newBroadcastFixture(t)
	b.f.piWorker("working")
	h := startHarness(t, "b-1")
	h.send("idle false")
	h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && !v })
	b.f.agents["b-1"] = &Agent{Name: "b-1", Kind: "pi", Status: "working", PaneID: "w1:p1", Host: localHost,
		Session: AgentSession{Agent: "pi"}}
	b.broadcast("Use /v2/digest; /v1 is gone.")
	b.pass()
	got, _ := h.next(func(m map[string]any) bool { return m["user"] != nil })
	if got["deliverAs"] != "steer" {
		t.Fatalf("pi got it as %v, not a steer", got["deliverAs"])
	}
	text := got["user"].(string)
	for _, want := range []string{"broadcast_delivery", "/v2/digest", "correction to your plan"} {
		if !strings.Contains(text, want) {
			t.Fatalf("pi got %q, missing %q", text, want)
		}
	}
	if copies := b.copies("b-1"); len(copies) != 1 || copies[0].State != messageDelivered ||
		copies[0].Transport != messageViaSocketSteer {
		t.Fatalf("the copy's record = %+v", copies)
	}
	if len(b.f.checks) == 0 || !slices.Contains(b.f.checks, "b-1 steer ticker") {
		t.Fatalf("the steer didn't take its breaker check: %q", b.f.checks)
	}
}

// The coordination section counts pairs rather than copies, and keeps
// late joiners as their own figure.
func TestBroadcastMetrics(t *testing.T) {
	b := newBroadcastFixture(t)
	b.broadcast("Use /v2/digest.")
	b.broadcast("The cache is write-back.")
	b.pass() // three running workers, one copy each, two broadcasts in it
	late := Task{ID: "b-9", Status: StatusInProgress, Parent: "p-1", CreatedAt: b.f.now}
	b.tasks["b-9"] = late
	broadcastBriefSection(b.env(), late, false)
	messages, err := listMessages()
	if err != nil {
		t.Fatal(err)
	}
	c := computeCoordinationMetrics(coordinationRecords{Messages: messages}, nil, b.f.now.Add(-time.Hour), b.f.now.Add(time.Hour))
	if c.BroadcastsSent != 2 || c.BroadcastDeliveries != 8 || c.BroadcastLateJoinerDeliveries != 2 || c.BroadcastsCurrent != 2 {
		t.Fatalf("broadcast metrics = %+v", c)
	}
	var out strings.Builder
	renderCoordinationMetrics(&out, *c, "14d")
	if !strings.Contains(out.String(), "Plan broadcasts: 2 sent, delivered to workers 8 times, of which 2 reached a late joiner") {
		t.Fatalf("the readout:\n%s", out.String())
	}
}
