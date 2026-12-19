package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestDeskHandoffProjectsPendingWorkNotDeliveryHistory(t *testing.T) {
	answers := captureDecisionAnswers(t)
	cmdRegistryConfig(t)
	cursor, _, through, done, blocked := deskReadFixture(t)
	open, err := CreateDelegation(DelegationRequest{Goal: "do not reissue this ask"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	preHook, err := CreateDelegation(DelegationRequest{Goal: "completed just before rotation"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ReplyDelegation(preHook.ID, DelegationReply{State: DelegationDone, By: "coordinator", Summary: "finished"}, t0, nil); err != nil {
		t.Fatal(err)
	}
	read := func(args ...string) string {
		t.Helper()
		before := deskReadSnapshot(t, stateDir())
		var buf bytes.Buffer
		if err := deskHandoffCmd(commandEnv{Stdout: &buf}, args); err != nil {
			t.Fatal(err)
		}
		deskReadSameState(t, stateDir(), before, "read-only handoff")
		return buf.String()
	}
	full := read()
	for _, want := range []string{done.ID, blocked.ID, open.ID, `result_awaiting_notification "` + preHook.ID + `"`, `expect="aaaa1111"`, "decision_needed"} {
		if !strings.Contains(full, want) {
			t.Fatalf("missing %q: %s", want, full)
		}
	}
	for _, private := range []string{"Apply the plan", "quartermaster answer", open.Goal, done.Summary} {
		if strings.Contains(full, private) {
			t.Errorf("copied action or payload %q: %s", private, full)
		}
	}
	if wake := read("--since", cursor, "--through", through); strings.Contains(wake, open.ID) || strings.Contains(wake, "aaaa1111") || !strings.Contains(wake, done.ID) {
		t.Fatalf("wake outside its interval: %s", wake)
	}
	if _, err := ackDeskEvents([]string{done.ID}); err != nil {
		t.Fatal(err)
	}
	wantDecisionAnswer(t, *answers, decisionOutcome{Kind: decisionKindResult, Subject: done.ID, Answer: "acknowledged", By: "desk", Via: "desk ack"})
	afterAck := read()
	if strings.Contains(afterAck, done.ID) || !strings.Contains(afterAck, blocked.ID) || !strings.Contains(afterAck, open.ID) || !strings.Contains(afterAck, "aaaa1111") {
		t.Fatalf("bad projection after reconnect: %s", afterAck)
	}
	if history, err := GetDelegation(done.ID); err != nil || history.Result == nil || history.Summary != done.Summary {
		t.Fatalf("result no longer queryable: %+v, %v", history, err)
	}
	if empty := read("--since", through, "--through", through); empty != "" {
		t.Fatalf("empty delta not silent: %q", empty)
	}
}

func TestDeskHandoffStalePromptIdentityCannotAnswerReplacement(t *testing.T) {
	old, ok := parsePrompt(screen(t, "claude-bash-4.txt"))
	if !ok {
		t.Fatal("missing fixture prompt")
	}
	ref := DeskEventItem{File: "gate.json", DeskEvent: DeskEvent{Kind: DeskDecisionNeeded, Task: "task-test", ExpectHash: old.Hash}}
	if got := renderDeskHandoff([]DeskEventItem{ref}, nil); !strings.Contains(got, fmt.Sprintf("expect=%q", old.Hash)) {
		t.Fatal(got)
	}
	replacement := &fakePane{screens: []string{screen(t, "claude-write-3.txt")}}
	if _, err := answerPrompt(replacement.env(), ref.Task, "1", ref.ExpectHash, "operator", -1); err == nil || !strings.Contains(err.Error(), "prompt changed") {
		t.Fatalf("stale identity was not rejected: %v", err)
	}
	if len(replacement.sent)+len(replacement.notes) != 0 {
		t.Fatalf("replayed approval: %+v", replacement)
	}
}

func TestDeskHandoffBoundsAndRejectsInvalidIntervals(t *testing.T) {
	var open []Delegation
	for i := range 20 {
		open = append(open, Delegation{ID: fmt.Sprint(i), State: DelegationParked})
	}
	if s := renderDeskHandoff(nil, open); strings.Count(s, "parked") != 16 || !strings.Contains(s, "and 4 more") {
		t.Fatal(s)
	}
	for _, args := range [][]string{{"--since", "1"}, {"--through", "1"}, {"--since", "no", "--through", "2"}, {"--since", "2", "--through", "1"}, {"ack"}} {
		var buf bytes.Buffer
		if err := deskHandoffCmd(commandEnv{Stdout: &buf}, args); err == nil || buf.Len() != 0 {
			t.Fatalf("%q: %q, %v", args, buf.String(), err)
		}
	}
}
