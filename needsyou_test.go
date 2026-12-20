package main

import (
	"strings"
	"testing"
)

func TestPendingCommand(t *testing.T) {
	cases := []struct {
		name, notes, want string
	}{
		{"none", "looked at the logs\nPR: https://x/pull/1", ""},
		{"latest RUN wins", "RUN: aws sso login\nwhy: expired\nRUN:  aws iam create-policy-version --policy-arn a  \nwhy: classifier blocked it", "aws iam create-policy-version --policy-arn a"},
		{"RAN answers it", "RUN: aws sso login\nRAN: logged in", ""},
		{"DONE answers it", "RUN: aws sso login\nDONE: ok", ""},
		{"a RUN after RAN is pending again", "RUN: a\nRAN: a\nRUN: b", "b"},
		{"only a prefix at line start counts", "I will RUN: x later", ""},
	}
	for _, c := range cases {
		if got := pendingCommand(c.notes); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestStateLineRunCommand(t *testing.T) {
	b := task(StatusNeedsMe)
	b.Notes = "RUN: aws sso login --profile admin"
	if got := stateLine(thread(b, agent("idle", 1), nil)); got != "needs you · run command" {
		t.Errorf("got %q", got)
	}
	b.Status = StatusInProgress
	if got := stateLine(thread(b, agent("idle", 1), nil)); got != "idle" {
		t.Errorf("a RUN note on a task that is not needs_me is history, got %q", got)
	}
}

func TestContextShowsTheCommandToRun(t *testing.T) {
	b := task(StatusNeedsMe)
	b.Notes = "RUN: aws sso login --profile admin"
	out := renderContext(Config{Repo: "/r"}, []Thread{thread(b, agent("idle", 1), nil)}, nil, nil, nil, TickerState{}, nil, t0)
	if !strings.Contains(out, "\n  run: aws sso login --profile admin\n") || strings.Contains(out, "question:") {
		t.Fatalf("want the run line alone when the RUN note is the latest:\n%s", out)
	}
	b.Notes += "\nwhy: the token expired"
	out = renderContext(Config{Repo: "/r"}, []Thread{thread(b, agent("idle", 1), nil)}, nil, nil, nil, TickerState{}, nil, t0)
	if !strings.Contains(out, "  run: aws sso login --profile admin\n  question: why: the token expired\n") {
		t.Fatalf("want the run line then the latest note:\n%s", out)
	}
}

func TestBoardStatusShowsTheSelectedCommand(t *testing.T) {
	rows := []boardRow{{header: "threads"}, {task: task(StatusNeedsMe), run: "aws sso login"}, {task: task(StatusInProgress)}}
	if got := statusFor(rows, 1, ""); got != "run: aws sso login  (p copies)" {
		t.Errorf("got %q", got)
	}
	if got := statusFor(rows, 1, "copied the command"); got != "copied the command" {
		t.Errorf("an action's message wins, got %q", got)
	}
	if got := statusFor(rows, 2, ""); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestBriefAsksForRunNotes(t *testing.T) {
	s := brief(defaultConfig(), task(StatusInProgress), "tj/x", "/w/x", "", "")
	if !strings.Contains(s, `quartermaster task note backend-ab12 "RUN: <exact command>"`) || !strings.Contains(s, "quartermaster task update backend-ab12 --status in_progress") {
		t.Fatalf("brief lacks the RUN rule:\n%s", s)
	}
}

func TestAnsweredRunCommandIsNotOfferedAgain(t *testing.T) {
	notes := "RUN: terraform apply -auto-approve\nneeds the SSO-only production role\nprovision applied, verified alerts load\nQuestion: roll to all regions or one first?"
	if got := pendingCommand(notes); got != "" {
		t.Fatalf("an old RUN: resurfaced after the thread moved on: %q", got)
	}
	if got := pendingCommand("earlier note\nRUN: gh auth login\nneeds an interactive browser login"); got != "gh auth login" {
		t.Fatalf("RUN: plus its why should be pending, got %q", got)
	}
}

func TestNeedsMeWhileWorkingIsWorking(t *testing.T) {
	th := thread(task(StatusNeedsMe), agent("working", 2), nil)
	if g := classify(th); g != GroupWorking {
		t.Fatalf("an answered needs_me should be working, got %s", g)
	}
	th.Task.Notes = "RUN: aws sso login"
	if got := stateLine(th); got != "working · needs you" {
		t.Errorf("got %q", got)
	}
	if got := runCommand(th); got != "" {
		t.Errorf("a working agent is not waiting on a command, got %q", got)
	}
	if g := classify(thread(task(StatusNeedsMe), agent("blocked", 2), nil)); g != GroupNeedsYou {
		t.Errorf("needs_me at an approval prompt still needs you, got %s", g)
	}
	if g := classify(thread(task(StatusInProgress), agent("blocked", 2), nil)); g != GroupNeedsYou {
		t.Errorf("an approval prompt needs you, got %s", g)
	}
}

// A worker that goes back to work after its needs_me question settled, from
// rest or from an approval prompt, is held: the wake is no answer by itself.
func TestWorkingAgainAfterNeedsMeIsHeld(t *testing.T) {
	for _, from := range []string{"idle", "done", "blocked"} {
		prev := Snapshot{Group: GroupNeedsYou, AgentStatus: from, AgentSeq: 5, NeedsMe: true}
		th := holdNeedsMeWake(thread(task(StatusNeedsMe), agent("working", 6), nil), prev)
		if !th.HeldWake {
			t.Errorf("from %s: the wake was not held", from)
		}
		if g := classify(th); g != GroupNeedsYou {
			t.Errorf("from %s: a held wake should still need you, got %s", from, g)
		}
		if o := transition(th, prev, false, t0); o.Notify || len(o.Events) != 0 {
			t.Errorf("from %s: a held wake notified: %+v", from, o)
		}
	}
}

func TestTheTurnThatAsksIsNotHeld(t *testing.T) {
	// The worker sets needs_me mid-turn: the ticker first sees it working.
	prev := Snapshot{Group: GroupWorking, AgentStatus: "working", AgentSeq: 5}
	th := holdNeedsMeWake(thread(task(StatusNeedsMe), agent("working", 5), nil), prev)
	if th.HeldWake {
		t.Fatal("the asking turn was held as a wake")
	}
	if o := transition(th, prev, false, t0); o.Notify {
		t.Fatalf("the asking turn notified: %+v", o)
	}
	// It stops: now it needs the user.
	prev = snapshot(th, prev, t0)
	idle := thread(task(StatusNeedsMe), agent("idle", 6), nil)
	if o := transition(idle, prev, false, t0); !o.Notify {
		t.Fatalf("want a needs-you notify on stopping, got %+v", o)
	}
	// An approval prompt then needs_me in the same turn is not a wake either.
	prev = Snapshot{Group: GroupNeedsYou, AgentStatus: "blocked", AgentSeq: 5}
	if holdNeedsMeWake(th, prev).HeldWake {
		t.Fatal("needs_me set after the last look was held as a wake")
	}
}

func TestResumeLeavesSnapshotInProgress(t *testing.T) {
	th := thread(task(StatusInProgress), agent("working", 6), nil)
	s := snapshot(th, Snapshot{NeedsMe: true}, t0)
	if s.NeedsMe || s.Group != GroupWorking {
		t.Fatalf("got %+v", s)
	}
}

func TestBriefAsksToResumeWhenAnswered(t *testing.T) {
	s := brief(defaultConfig(), task(StatusInProgress), "tj/x", "/w/x", "", "")
	if !strings.Contains(s, "When the user answers you, directly in this pane or otherwise, run `quartermaster task update backend-ab12 --status in_progress` first.") {
		t.Fatalf("brief lacks the resume rule:\n%s", s)
	}
}
