package main

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"
)

// Events for the operator audience (task.* changes, decisions) never reach a
// worker's event stream: it carries what it carried before they existed.
func TestWorkerEventStreamExcludesOperatorEvents(t *testing.T) {
	for _, tc := range []struct {
		ev   qmpEvent
		safe bool
	}{
		{qmpEvent{Kind: qmpEventSignalSet, Audience: []string{"coordinator", "worker"}}, true},
		{qmpEvent{Kind: qmpEventRunUpdated}, true},
		{qmpEvent{Kind: qmpEventTaskNoteAdded, Audience: []string{qmpKindOperator}}, false},
		{qmpEvent{Kind: qmpEventTaskCreated}, false},
		{qmpEvent{Kind: qmpEventDecisionOpened, Audience: []string{qmpKindOperator}}, false},
		{qmpEvent{Kind: qmpEventRunUpdated, Audience: []string{"worker", qmpKindOperator}}, false},
		{qmpEvent{Kind: "notify.needs_me", Audience: []string{"device"}}, false},
	} {
		if got := isWorkerSafeEvent(tc.ev); got != tc.safe {
			t.Errorf("isWorkerSafeEvent(%s, %v) = %v, want %v", tc.ev.Kind, tc.ev.Audience, got, tc.safe)
		}
	}

	setupEventLogTestEnv(t)
	now := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	for _, ev := range []qmpEvent{
		{V: qmpVersion, Kind: qmpEventSignalSet, At: now, Audience: []string{"coordinator", "worker"}, Subject: qmpSubject{Task: "work-0142"}},
		{V: qmpVersion, Kind: qmpEventTaskNoteAdded, At: now, Audience: []string{qmpKindOperator}, Subject: qmpSubject{Task: "work-0142"}, Data: json.RawMessage(`{"seq":3,"actor":"worker-a"}`)},
		{V: qmpVersion, Kind: qmpEventTaskStatusChanged, At: now, Audience: []string{qmpKindOperator}, Subject: qmpSubject{Task: "work-0142"}},
		{V: qmpVersion, Kind: qmpEventDecisionOpened, At: now, Audience: []string{qmpKindOperator}, Subject: qmpSubject{Task: "work-0142"}},
		{V: qmpVersion, Kind: qmpEventRunUpdated, At: now, Subject: qmpSubject{Task: "work-0142"}},
	} {
		if _, err := eventLogAppend(ev); err != nil {
			t.Fatal(err)
		}
	}
	scope := CursorScope{PrincipalID: "worker:work-0142", Task: "work-0142"}
	page, err := pollWorkerEventLogScoped(ScopedEventPollRequest{Scope: scope, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, ev := range page.Events {
		kinds = append(kinds, ev.Kind)
	}
	if !slices.Equal(kinds, []string{qmpEventSignalSet, qmpEventRunUpdated}) {
		t.Fatalf("worker stream kinds = %v, want only the signal and the run event", kinds)
	}
	// Asking for them by name gets nothing either.
	for _, f := range []EventFilter{{Kinds: []string{"task.*"}}, {Kinds: []string{qmpEventDecisionOpened}}, {Audiences: []string{qmpKindOperator}}} {
		page, err := pollWorkerEventLogScoped(ScopedEventPollRequest{Scope: scope, Filter: f, Now: now})
		if err != nil || len(page.Events) != 0 {
			t.Fatalf("worker poll with filter %+v = %d event(s), %v; want none", f, len(page.Events), err)
		}
	}
}

// The readers that used to fetch the whole log now ask the Postgres store
// for the events they keep. Each must return exactly what the whole-log
// read followed by the same filter returns, with task.* events in the log.
func TestFilteredEventReadsMatchWholeLogOnPostgres(t *testing.T) {
	env := newStorePGTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	first := env.create(t, "First task")
	second := env.create(t, "Second task")
	for _, id := range []string{first, second, first} {
		if err := (Tasks{}).Note(id, "progress"); err != nil {
			t.Fatal(err)
		}
	}
	if err := appendNotifyFeedEvents([]NotifyEnvelope{
		{Event: "pr_green", At: now.Format(time.RFC3339Nano), Title: "Checks passed", Items: []NotifyItem{{Task: first, Reason: "pr_green"}}},
		{Event: "needs_me", At: now.Format(time.RFC3339Nano), Title: "Needs you", Items: []NotifyItem{{Task: second, Reason: "needs_me"}}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, ev := range []qmpEvent{
		{Kind: qmpEventDecisionAnswered, Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Task: first}, Data: json.RawMessage(`{"wait_question_hash":"abc"}`)},
		{Kind: qmpEventDecisionAnswered, Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Task: second}},
		{Kind: qmpEventDecisionOpened, Subject: qmpSubject{Task: first}},
		{Kind: qmpEventRunUpdated, Audience: []string{qmpKindDesk}, Subject: qmpSubject{Task: first}},
		{Kind: qmpEventSignalSet, Audience: []string{"coordinator", "worker"}, Subject: qmpSubject{Task: first}},
		{Kind: qmpEventRunFinished, Subject: qmpSubject{Task: second}},
	} {
		if _, err := qmpEmit(ev); err != nil {
			t.Fatal(err)
		}
	}

	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok {
		t.Fatalf("openRuntimePG = %v, %v", ok, err)
	}
	whole, err := rt.readEventSnapshot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tasks := 0
	for _, ev := range whole.Events {
		if isTaskEventKind(ev.Kind) {
			tasks++
		}
	}
	if tasks < 5 {
		t.Fatalf("the log holds %d task.* events; the fixture should have raised at least 5", tasks)
	}
	ids := func(events []qmpEvent) []string {
		out := make([]string, 0, len(events))
		for _, ev := range events {
			out = append(out, ev.ID)
		}
		return out
	}

	// The notification feed.
	feed, err := loadNotifyFeed()
	if err != nil {
		t.Fatal(err)
	}
	if want := notifyFeedFromSnapshot(whole); !reflect.DeepEqual(feed, want) || len(feed.Events) != 2 {
		t.Fatalf("notify feed from the filtered read = %+v\nfrom the whole log = %+v", feed, want)
	}

	// decision.answered events about one task.
	for _, id := range []string{first, second, "no-such-task", ""} {
		got, err := readDecisionAnsweredEvents(id)
		if err != nil {
			t.Fatal(err)
		}
		var want []qmpEvent
		for _, ev := range whole.Events {
			if ev.Kind == qmpEventDecisionAnswered && ev.Subject.Task == id {
				want = append(want, ev)
			}
		}
		if !slices.Equal(ids(got), ids(want)) {
			t.Fatalf("decision events for %q = %v, want %v", id, ids(got), ids(want))
		}
	}
	if got, _ := readDecisionAnsweredEvents(first); len(got) != 1 {
		t.Fatalf("decision events for the first task = %d, want 1", len(got))
	}

	// A worker's stream: its own task, nothing for the operator.
	page, err := pollWorkerEventLogScoped(ScopedEventPollRequest{Scope: CursorScope{PrincipalID: "worker:" + first, Task: first}, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	var workerWant []string
	for _, ev := range whole.Events {
		if ev.Subject.Task == first && isWorkerSafeEvent(ev) {
			workerWant = append(workerWant, ev.ID)
		}
	}
	var workerGot []string
	for _, ev := range page.Events {
		workerGot = append(workerGot, ev.ID)
		if isTaskEventKind(ev.Kind) {
			t.Fatalf("a worker's stream carried %s", ev.Kind)
		}
	}
	if !slices.Equal(workerGot, workerWant) || len(workerGot) != 4 {
		t.Fatalf("worker stream = %v, want %v (4 events)", workerGot, workerWant)
	}

	// A device's or the coordinator's paged poll reads one page, not the log.
	for _, tc := range []struct {
		filter EventFilter
		limit  int
	}{{EventFilter{}, 3}, {EventFilter{}, 100}, {EventFilter{Kinds: []string{"task.*"}}, 2}, {EventFilter{Task: first, Kinds: []string{"run.*", "signal.*"}}, 1}, {EventFilter{Task: "no-such-task"}, 5}} {
		page, err := pollEventLogScoped(ScopedEventPollRequest{Scope: CursorScope{PrincipalID: "device:phone"}, Filter: tc.filter, Limit: tc.limit, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		for _, ev := range whole.Events {
			if tc.filter.matches(ev) {
				want = append(want, ev.ID)
			}
		}
		more := len(want) > tc.limit
		if more {
			want = want[:tc.limit]
		}
		var got []string
		for _, ev := range page.Events {
			got = append(got, ev.ID)
		}
		if !slices.Equal(got, want) || page.HasMore != more {
			t.Fatalf("paged poll %+v limit %d = %v (more %v), want %v (more %v)", tc.filter, tc.limit, got, page.HasMore, want, more)
		}
		// The next page continues where this one stopped.
		if more {
			next, err := pollEventLogScoped(ScopedEventPollRequest{Scope: CursorScope{PrincipalID: "device:phone"}, Filter: tc.filter, Limit: 100, Cursor: page.NextCursor, Now: now})
			if err != nil || len(next.Events) == 0 || slices.Contains(want, next.Events[0].ID) {
				t.Fatalf("second page of %+v = %d event(s), %v", tc.filter, len(next.Events), err)
			}
		}
	}

	// The general form: any filter, with and without the worker rule.
	for _, f := range []EventFilter{
		{},
		{Kinds: []string{"task.*"}},
		{Kinds: []string{"task.note_added", "run.*"}},
		{Kinds: []string{"notify.*"}, Audiences: []string{"device"}},
		{Audiences: []string{qmpKindOperator}},
		{Audiences: []string{qmpKindDesk, qmpKindCoordinator}},
		{Task: first},
		{Task: second, Kinds: []string{"decision.*", "task.created"}},
		{Task: "no-such-task"},
	} {
		for _, workerSafe := range []bool{false, true} {
			for _, minSeq := range []int64{0, whole.Events[len(whole.Events)/2].Seq} {
				got, err := readEventLogSnapshotMatching(minSeq, f, workerSafe, 0)
				if err != nil {
					t.Fatal(err)
				}
				if capped, err := readEventLogSnapshotMatching(minSeq, f, workerSafe, 2); err != nil || !slices.Equal(ids(capped.Events), ids(got.Events[:min(2, len(got.Events))])) {
					t.Fatalf("filter %+v with a limit of 2 = %v, %v", f, ids(capped.Events), err)
				}
				var want []qmpEvent
				for _, ev := range whole.Events {
					if ev.Seq > minSeq && f.matches(ev) && (!workerSafe || isWorkerSafeEvent(ev)) {
						want = append(want, ev)
					}
				}
				if !slices.Equal(ids(got.Events), ids(want)) {
					t.Fatalf("filter %+v workerSafe=%v after %d: %d event(s), want %d", f, workerSafe, minSeq, len(got.Events), len(want))
				}
				if got.LatestSeq != whole.LatestSeq || got.FloorSeq != whole.FloorSeq || got.Meta.Lineage != whole.Meta.Lineage {
					t.Fatalf("filter %+v: bounds %d/%d differ from the whole log's %d/%d", f, got.FloorSeq, got.LatestSeq, whole.FloorSeq, whole.LatestSeq)
				}
			}
		}
	}
}

func isTaskEventKind(kind string) bool {
	return len(kind) > len(qmpTaskEventPrefix) && kind[:len(qmpTaskEventPrefix)] == qmpTaskEventPrefix
}

// On the file store the same narrowing happens in Go.
func TestFilteredEventReadsOnFileStore(t *testing.T) {
	setupEventLogTestEnv(t)
	now := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	for _, ev := range []qmpEvent{
		{V: qmpVersion, Kind: qmpEventDecisionAnswered, At: now, Subject: qmpSubject{Task: "work-1"}},
		{V: qmpVersion, Kind: qmpEventDecisionAnswered, At: now, Subject: qmpSubject{Task: "work-2"}},
		{V: qmpVersion, Kind: qmpEventDecisionOpened, At: now, Subject: qmpSubject{Task: "work-1"}},
		{V: qmpVersion, Kind: qmpEventRunUpdated, At: now, Subject: qmpSubject{Task: "work-1"}},
	} {
		if _, err := eventLogAppend(ev); err != nil {
			t.Fatal(err)
		}
	}
	got, err := readDecisionAnsweredEvents("work-1")
	if err != nil || len(got) != 1 || got[0].Kind != qmpEventDecisionAnswered || got[0].Subject.Task != "work-1" {
		t.Fatalf("decision events for work-1 = %+v, %v", got, err)
	}
	snap, err := readEventLogSnapshotMatching(0, EventFilter{Kinds: []string{"run.*"}}, false, 0)
	if err != nil || len(snap.Events) != 1 || snap.LatestSeq != 4 {
		t.Fatalf("run.* on the file store = %d event(s), latest %d, %v", len(snap.Events), snap.LatestSeq, err)
	}
}
