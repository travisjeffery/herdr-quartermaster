package main

import (
	"io"
	"log"
	"testing"
	"time"
)

func TestLaunchedWith(t *testing.T) {
	argv := [][]string{{"/bin/claude", "--model", "x", "--dangerously-skip-permissions"}, {"mcp-proxy"}}
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"--dangerously-skip-permissions"}, true},
		{[]string{"--model", "x"}, true},
		{[]string{"x", "--model"}, false},
		{[]string{"--dangerously-bypass-approvals-and-sandbox"}, false},
		{nil, false},
	} {
		if got := launchedWith(argv, tc.args); got != tc.want {
			t.Errorf("launchedWith(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// A worker still running with pre-change bypass args is asked to exit once
// idle and resumed without them; nothing launches with bypass any more.
func TestRelaunchBypassWorker(t *testing.T) {
	dir := fakeTools(t)
	tk := Ticker{cfg: defaultConfig(), herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	idle := Agent{Name: "b-1", Kind: "claude", PaneID: "w1:p1", Status: "idle"}
	th := Thread{Task: Task{ID: "b-1", Status: StatusInProgress, Labels: []string{"autonomy:4"}}, Agent: &idle}

	t.Setenv("FAKE_PROCS", `[{"argv":["claude","--dangerously-skip-permissions"]}]`)
	due := tk.launchMismatch([]Thread{th})
	if !due["b-1"] {
		t.Fatal("a bypass worker is not due a relaunch")
	}
	// Not idle long enough yet: nothing happens.
	snap := Snapshot{ReadySince: now}
	tk.relaunch(th, &snap, true, now)
	if snap.Relaunch || hasLine(logLines(t, dir, "herdr"), "agent prompt") {
		t.Fatal("asked a just-idle worker to exit")
	}
	snap.ReadySince = now.Add(-time.Hour)
	tk.relaunch(th, &snap, true, now)
	if !snap.Relaunch || !hasLine(logLines(t, dir, "herdr"), "agent prompt w1:p1 /exit") {
		t.Fatalf("not asked to exit: %+v", snap)
	}
	// Its exit is not news to the coordinator.
	gone := func(prev Snapshot) bool {
		for _, e := range transition(Thread{Task: th.Task}, prev, false, now).Events {
			if e.Kind == EventAgentGone {
				return true
			}
		}
		return false
	}
	if gone(Snapshot{AgentStatus: "idle", Relaunch: true}) || !gone(Snapshot{AgentStatus: "idle"}) {
		t.Fatal("agent_gone events wrong around a relaunch")
	}
	// Its agent gone, it is resumed; resume finds nothing in the fake tasks command,
	// which the task's notes record.
	th.Agent = nil
	tk.relaunch(th, &snap, false, now)
	if snap.Relaunch || !hasLine(logLines(t, dir, "tasks"), "note b-1 quartermaster could not relaunch the worker without") {
		t.Fatalf("not resumed: %+v %q", snap, logLines(t, dir, "tasks"))
	}

	// Without bypass args nothing is due, whatever labels the task carries.
	t.Setenv("FAKE_PROCS", `[{"argv":["claude"]}]`)
	if due := tk.launchMismatch([]Thread{th, {Task: th.Task, Agent: &idle}}); len(due) != 0 {
		t.Fatalf("due %v", due)
	}
	// A needs_me worker waits on the operator and is left alone.
	t.Setenv("FAKE_PROCS", `[{"argv":["claude","--dangerously-skip-permissions"]}]`)
	waiting := Thread{Task: Task{ID: "b-1", Status: StatusNeedsMe}, Agent: &idle}
	if due := tk.launchMismatch([]Thread{waiting}); len(due) != 0 {
		t.Fatalf("needs_me due %v", due)
	}

}
