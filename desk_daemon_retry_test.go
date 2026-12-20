package main

import (
	"context"
	"strings"
	"testing"
)

// On 2026-12-20 pi retried a Claude spend limit three times. Each attempt
// became its own turn, only the last one ever ended, and the desk showed
// four red cards -- the first three still "Working…" -- under a Working
// header. The retries belong to the turn already open.
func TestDeskDaemonRetryStaysOneTurn(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, laneTestOptions(env, 2))
	ctx := context.Background()

	submitDeskTurn(t, client, "inp-limit", "SPEND-LIMIT-RETRIES please")
	submitParallel(t, client, "par-limit", "SPEND-LIMIT-RETRIES alongside")
	waitDeskInputState(t, client, "par-limit", DeskInputCompleted)

	snap, err := client.Snapshot(ctx, 2000)
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{"inp-limit", "par-limit"} {
		turns := map[string]bool{}
		counts := map[string]int{}
		var attempts []int
		for _, ev := range snap.Events {
			if ev.InputID != input || ev.TurnID == "" {
				continue
			}
			turns[ev.TurnID] = true
			counts[ev.Kind]++
			switch ev.Kind {
			case DeskUIEventAssistantMessage:
				if !ev.Error || strings.Count(ev.Text, "spend limit") != 1 || strings.Contains(ev.Text, "Internal error:") {
					t.Errorf("%s: assistant message = %q (error %v), want the limit once", input, ev.Text, ev.Error)
				}
			case DeskUIEventTurnRetry:
				attempts = append(attempts, ev.Attempt)
				if ev.MaxAttempts != 3 || !strings.Contains(ev.Notice, "spend limit") {
					t.Errorf("%s: turn_retry = %+v", input, ev)
				}
				if (input == "par-limit") != (ev.Lane != "") {
					t.Errorf("%s: turn_retry lane = %q", input, ev.Lane)
				}
			}
		}
		if len(turns) != 1 {
			t.Errorf("%s: %d turns %v, want one turn across the retries", input, len(turns), turns)
		}
		want := map[string]int{
			DeskUIEventTurnStart: 1, DeskUIEventTurnRetry: 3,
			DeskUIEventAssistantMessage: 4, DeskUIEventTurnEnd: 1,
		}
		for kind, n := range want {
			if counts[kind] != n {
				t.Errorf("%s: %s events = %d, want %d (all: %v)", input, kind, counts[kind], n, counts)
			}
		}
		if len(attempts) != 3 || attempts[0] != 1 || attempts[2] != 3 {
			t.Errorf("%s: retry attempts = %v", input, attempts)
		}

		// Replying to the failed turn quotes the limit once, not per attempt.
		for turnID := range turns {
			msg, ok := findDeskReplyMessage(snap.Events, DeskReplyTo{TurnID: turnID})
			if !ok || strings.Count(msg.text, "spend limit") != 1 {
				t.Errorf("%s: reply quote = %q, ok %v", input, msg.text, ok)
			}
		}
	}
	if st, err := client.Status(ctx); err != nil || st.Busy {
		t.Fatalf("status after the failed turns = %+v, %v", st, err)
	}
}

func TestDeskAssistantTextSaysTheErrorOnce(t *testing.T) {
	limit := "You've hit your individual spend limit"
	for _, c := range []struct{ text, errMsg, want string }{
		{limit, "Internal error: " + limit, limit},
		{"[tool call: bash]\n" + limit, "Internal error: " + limit, "[tool call: bash]\n" + limit},
		{"", "Internal error: " + limit, "Internal error: " + limit},
		{"I checked the tasks.", "529 overloaded", "I checked the tasks.\n529 overloaded"},
		{"done", "", "done"},
		{"529 overloaded", "529 overloaded", "529 overloaded"},
	} {
		if got := deskAssistantText(c.text, c.errMsg); got != c.want {
			t.Errorf("deskAssistantText(%q, %q) = %q, want %q", c.text, c.errMsg, got, c.want)
		}
	}
}

// The terminal view reads the same stream, so it gets the same truth: one
// error while pi retries, and one settled error when the retries run out.
func TestDeskAttachRetryDoesNotStackErrors(t *testing.T) {
	m := newDeskAttachModel("tui-1", false)
	limit := "You've hit your individual spend limit"
	seq := int64(0)
	apply := func(kind string, ev DeskUIEvent) {
		seq++
		ev.Seq, ev.StreamID, ev.Kind, ev.TurnID, ev.InputID = seq, "s", kind, "turn-1", "in-1"
		m.ApplyLiveEvent(ev)
	}
	apply(DeskUIEventTurnStart, DeskUIEvent{})
	for attempt := 1; attempt <= 3; attempt++ {
		apply(DeskUIEventAssistantTextDelta, DeskUIEvent{Delta: limit})
		apply(DeskUIEventAssistantMessage, DeskUIEvent{Text: limit, Error: true})
		apply(DeskUIEventTurnRetry, DeskUIEvent{Attempt: attempt, MaxAttempts: 3, Notice: "Internal error: " + limit})
		turn := m.turnsByID["turn-1"]
		if !turn.Streaming || !turn.Retrying || turn.RetryAttempt != attempt || turn.RetryError != limit || len(turn.Segments) != 0 {
			t.Fatalf("attempt %d: turn = %+v", attempt, turn)
		}
	}
	apply(DeskUIEventAssistantTextDelta, DeskUIEvent{Delta: limit})
	apply(DeskUIEventAssistantMessage, DeskUIEvent{Text: limit, Error: true})
	apply(DeskUIEventTurnEnd, DeskUIEvent{})
	turn := m.turnsByID["turn-1"]
	if turn.Streaming || turn.Retrying || m.busy {
		t.Fatalf("settled turn still live: %+v busy %v", turn, m.busy)
	}
	if len(turn.Segments) != 1 || !turn.Segments[0].Error || turn.Segments[0].Text != limit {
		t.Fatalf("segments = %+v, want the limit once", turn.Segments)
	}
}
