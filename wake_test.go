package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// transcript lines as Claude Code writes them, trimmed to the fields read.
const (
	tHuman   = `{"type":"user","origin":{"kind":"human"},"message":{"role":"user","content":"go with option B"},"timestamp":"%s"}`
	tTask    = `{"type":"user","origin":{"kind":"task-notification","producer":"session-task"},"message":{"role":"user","content":"<task-notification>done</task-notification>"},"timestamp":"%s"}`
	tCompact = `{"type":"user","isCompactSummary":true,"message":{"role":"user","content":"This session is being continued from a previous conversation; the human asked for X"},"timestamp":"%s"}`
	tBound   = `{"type":"system","subtype":"compact_boundary","compactMetadata":{"trigger":"auto"},"timestamp":"%s"}`
	tMeta    = `{"type":"user","isMeta":true,"origin":{"kind":"human"},"message":{"role":"user","content":"<local-command-caveat>"},"timestamp":"%s"}`
)

func at(line string, ts time.Time) string {
	return strings.Replace(line, "%s", ts.UTC().Format(time.RFC3339Nano), 1)
}

func TestHumanPromptAfter(t *testing.T) {
	asked := t0
	cases := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"the question's own prompt is before", []string{at(tHuman, asked.Add(-time.Minute))}, false},
		{"idle compaction", []string{at(tHuman, asked.Add(-time.Minute)), at(tBound, asked.Add(time.Minute)), at(tCompact, asked.Add(time.Minute))}, false},
		{"a background task finished", []string{at(tTask, asked.Add(time.Minute))}, false},
		{"a slash command's caveat", []string{at(tMeta, asked.Add(time.Minute))}, false},
		{"an answer", []string{at(tCompact, asked.Add(time.Minute)), at(tHuman, asked.Add(2*time.Minute))}, true},
	}
	for _, c := range cases {
		// Joined without a trailing newline: the last line is read too.
		if got := humanPromptAfter(strings.NewReader(strings.Join(c.lines, "\n")), asked); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestPromptedSinceFindsTheTranscript(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	dir := filepath.Join(home, "projects", "-wt-backend-ab12")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "s-1.jsonl"), []byte(at(tCompact, t0.Add(time.Minute))+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := agent("working", 6)
	a.Session = AgentSession{Agent: "claude", Kind: "id", Value: "s-1"}
	if prompted, known := promptedSince(a, t0); prompted || !known {
		t.Fatalf("compaction only: prompted=%v known=%v", prompted, known)
	}
	a.Session.Value = "s-2"
	if _, known := promptedSince(a, t0); known {
		t.Fatal("no transcript should be unknown")
	}
	a.Session = AgentSession{Agent: "codex", Kind: "id", Value: "s-1"}
	if _, known := promptedSince(a, t0); known {
		t.Fatal("another kind of agent should be unknown")
	}
}

func TestAgentListCarriesTheSession(t *testing.T) {
	var out struct{ Agents []Agent }
	raw := `{"agents":[{"name":"backend-ab12","agent":"claude","agent_status":"idle","agent_session":{"agent":"claude","kind":"id","source":"herdr:claude","value":"s-1"}}]}`
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out.Agents[0].Session.Value != "s-1" || out.Agents[0].Session.Agent != "claude" {
		t.Fatalf("got %+v, %v", out.Agents, err)
	}
}

// A needs_me worker that compacts while idle, or wakes for a finished
// background task, is not answered: the task stays needs_me and nothing new
// reaches the inbox, there and back.
func TestWakingOnItsOwnAtNeedsMeIsNotAResume(t *testing.T) {
	b := task(StatusNeedsMe)
	b.Notes = "Question: roll to all regions or one first?"
	settled := thread(b, agent("idle", 5), nil)
	prev := snapshot(settled, Snapshot{Group: GroupWorking, AgentStatus: "working", AgentSeq: 4}, t0)

	woke := thread(b, agent("working", 6), nil)
	woke.HeldWake = true
	o := transition(woke, prev, false, t0.Add(time.Minute))
	if o.Notify || len(o.Events) != 0 || len(o.Prompts) != 0 {
		t.Fatalf("waking on its own: %+v", o)
	}
	prev = snapshot(woke, prev, t0.Add(time.Minute))

	back := thread(b, agent("idle", 7), nil)
	if o := transition(back, prev, false, t0.Add(2*time.Minute)); o.Notify || len(o.Events) != 0 {
		t.Fatalf("settling again with the same question: %+v", o)
	}
	prev = snapshot(back, prev, t0.Add(2*time.Minute))

	// A new question, asked without leaving needs_me, is announced.
	b.Notes += "\nQuestion: and the canary first?"
	woke = thread(b, agent("working", 8), nil)
	woke.HeldWake = true
	prev = snapshot(woke, prev, t0.Add(3*time.Minute))
	o = transition(thread(b, agent("idle", 9), nil), prev, false, t0.Add(4*time.Minute))
	if !o.Notify || len(o.Events) != 1 || o.Events[0].Kind != EventNeedsYou {
		t.Fatalf("a new question: %+v", o)
	}
}

// tReply is a tool-free assistant reply, as a readiness check gets.
const tReply = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"READY"}]},"timestamp":"%s"}`

// heldWakeWorker is a claude worker whose transcript shows a prompt typed
// into its pane after t0 and a reply without tool calls.
func heldWakeWorker(t *testing.T, status string, seq int64) *Agent {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	dir := filepath.Join(home, "projects", "-wt-backend-ab12")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := at(tHuman, t0.Add(30*time.Second)) + "\n" + at(tReply, t0.Add(40*time.Second)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "s-1.jsonl"), []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	a := agent(status, seq)
	a.Session = AgentSession{Agent: "claude", Kind: "id", Value: "s-1"}
	return a
}

// A readiness or diagnostic prompt typed into a needs_me worker's pane looks
// like an answer to the pane and the transcript alike. The ticker holds it:
// the task stays needs_me, the question stays live and unannounced again,
// there and back, and nothing tells the task to resume.
func TestReadinessPromptAtNeedsMeKeepsTheHold(t *testing.T) {
	var logged bytes.Buffer
	tk := Ticker{log: log.New(&logged, "", 0)}
	b := task(StatusNeedsMe)
	b.Notes = questionNotes
	settled := thread(b, agent("idle", 5), nil).derive()
	prev := snapshot(settled, Snapshot{Group: GroupWorking, AgentStatus: "working", AgentSeq: 4, NeedsMe: true}, t0)
	if prev.Asked == "" || prev.Group != GroupNeedsYou {
		t.Fatalf("the settled question was not asked: %+v", prev)
	}

	// The readiness prompt lands: the worker is working again, prompted.
	now := t0.Add(45 * time.Second)
	woke := tk.holdWake(thread(b, heldWakeWorker(t, "working", 6), nil), prev).derive()
	if !woke.HeldWake {
		t.Fatal("a prompted wake at needs_me was not held")
	}
	if !strings.Contains(logged.String(), "was prompted at needs_me") || !strings.Contains(logged.String(), "holding needs_me") {
		t.Fatalf("log = %q", logged.String())
	}
	if g := classify(woke); g != GroupNeedsYou {
		t.Fatalf("a held wake should still need you, got %s", g)
	}
	if _, ok := liveQuestion(woke); !ok {
		t.Fatal("the pending question is no longer live during a held wake")
	}
	o := transition(woke, prev, false, now)
	if o.Notify || len(o.Events) != 0 || len(o.Prompts) != 0 {
		t.Fatalf("the readiness wake produced %+v", o)
	}
	snap := snapshot(woke, prev, now)
	if !snap.NeedsMe || !snap.HeldWake || snap.Asked != prev.Asked {
		t.Fatalf("held snapshot = %+v", snap)
	}

	// The next pass, still mid-reply: the hold carries over (restoreThreadEvidence).
	still := restoreThreadEvidence(thread(b, heldWakeWorker(t, "working", 6), nil), snap)
	still = tk.holdWake(still, snap).derive()
	if !still.HeldWake || classify(still) != GroupNeedsYou {
		t.Fatalf("the hold did not carry over: held=%v group=%s", still.HeldWake, classify(still))
	}
	snap = snapshot(still, snap, now.Add(time.Minute))

	// The reply ends without tools: back at rest, same question, still needs_me.
	back := tk.holdWake(thread(b, agent("idle", 7), nil), snap).derive()
	if o := transition(back, snap, false, now.Add(2*time.Minute)); o.Notify || len(o.Events) != 0 {
		t.Fatalf("settling after the readiness reply re-announced: %+v", o)
	}
	if back.Task.Status != StatusNeedsMe {
		t.Fatalf("status = %s", back.Task.Status)
	}
	if _, ok := liveQuestion(back); !ok {
		t.Fatal("the pending question was lost after the readiness reply")
	}
}

// An explicit answer still resumes the intended task after a held wake: a
// recorded answer (tap, board, `quartermaster answer`) moves the task to
// in_progress and prompts the worker, and a worker answered in its pane does
// the same itself. Either way the ticker then sees it working, not waiting.
func TestExplicitAnswerAfterAHeldWakeResumes(t *testing.T) {
	tk := Ticker{log: log.New(io.Discard, "", 0)}
	b := task(StatusNeedsMe)
	b.Notes = questionNotes
	prev := snapshot(thread(b, agent("idle", 5), nil).derive(), Snapshot{Group: GroupWorking, AgentStatus: "working", AgentSeq: 4, NeedsMe: true}, t0)
	woke := tk.holdWake(thread(b, heldWakeWorker(t, "working", 6), nil), prev).derive()
	prev = snapshot(woke, prev, t0.Add(time.Minute))
	back := tk.holdWake(thread(b, agent("idle", 7), nil), prev).derive()
	prev = snapshot(back, prev, t0.Add(2*time.Minute))

	t.Run("recorded answer", func(t *testing.T) {
		q, ok := parseNeedsMeQuestion(questionNotes)
		if !ok {
			t.Fatal("no question")
		}
		f := newFakeQuestion("idle")
		msg, err := answerNeedsMeVia(f.env(), f.task.ID, "2", q.Hash, "board")
		if err != nil {
			t.Fatal(err)
		}
		if f.task.Status != StatusInProgress || len(f.told) != 1 || !strings.Contains(msg, "worker has been prompted") {
			t.Fatalf("status %s, told %q, msg %q", f.task.Status, f.told, msg)
		}
		answered := thread(f.task, agent("working", 8), nil)
		answered = restoreThreadEvidence(answered, prev)
		answered = tk.holdWake(answered, prev).derive()
		if answered.HeldWake || classify(answered) != GroupWorking {
			t.Fatalf("an answered task is still held: held=%v group=%s", answered.HeldWake, classify(answered))
		}
		if _, ok := liveQuestion(answered); ok {
			t.Fatal("the answered question is still live")
		}
	})

	t.Run("worker set in_progress after a pane answer", func(t *testing.T) {
		resumed := b
		resumed.Status = StatusInProgress
		th := restoreThreadEvidence(thread(resumed, agent("working", 8), nil), prev)
		th = tk.holdWake(th, prev).derive()
		if th.HeldWake || classify(th) != GroupWorking {
			t.Fatalf("a worker that resumed itself is still held: held=%v group=%s", th.HeldWake, classify(th))
		}
		snap := snapshot(th, prev, t0.Add(3*time.Minute))
		if snap.NeedsMe || snap.HeldWake || snap.Group != GroupWorking {
			t.Fatalf("snapshot = %+v", snap)
		}
	})
}
