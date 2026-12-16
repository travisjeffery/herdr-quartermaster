package main

import (
	"strings"
	"testing"
	"time"
)

func TestGoalActivityCoordinatorOutageCoverage(t *testing.T) {
	at := time.Unix(123, 0).UTC()
	item := InboxItem{File: "outage-inbox-item", Event: Event{
		Kind: EventCoordinatorExecDown, At: at,
		Summary: coordinatorExecOutageText(&ExecOutage{Since: at}, execHealth{Cause: execCauseUnresponsive, PID: 1000}, 3, 2),
	}}
	const instruction = "start it with `quartermaster coordinator`."
	event := DeskEventItem{File: "outage-decision", DeskEvent: DeskEvent{
		Kind: DeskDecisionNeeded, Reason: string(item.Kind), At: at.Add(time.Minute),
		Summary:  "Coordinator is not responding",
		Question: item.Summary + " Nothing works the inbox or the delegations until it runs again: " + instruction,
		Source:   &DeskEventSource{File: item.File, Kind: item.Kind, At: at},
	}}
	replay := event
	replay.File = "redelivered-decision"
	for _, tc := range []struct {
		name    string
		notices []DeskEventItem
		inbox   []InboxItem
		want    string
	}{
		{"inbox only", nil, []InboxItem{item}, "background coordinator"},
		{"decision only", []DeskEventItem{event}, nil, instruction},
		{"both and redelivered", []DeskEventItem{event, replay}, []InboxItem{item}, instruction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := cachedInboxBase{}
			base.activity.operator = goalOperatorNotices(tc.notices, tc.inbox, nil, at)
			body, err := base.renderActivity(goalRequestFromScope("attention"))
			if err != nil {
				t.Fatal(err)
			}
			html := string(body)
			if len(base.activity.operator) != 1 || strings.Count(html, "Standalone operator item") != 1 || !strings.Contains(html, tc.want) {
				t.Fatalf("missing, truncated or duplicated outage: notices=%+v", base.activity.operator)
			}
			n := base.activity.operator[0]
			if !n.At.Equal(at) || n.Task != "" || len(n.Links) != 0 {
				t.Fatalf("outage gained a task/action or wrong time: %+v", n)
			}
		})
	}
	// Identical text from distinct source files is distinct; an unrelated raw
	// inbox event alone must not create an operator decision.
	second := event
	second.Source = &DeskEventSource{File: "separate-outage", Kind: item.Kind, At: at}
	noise := InboxItem{File: "noise", Event: Event{Kind: EventKind("other")}}
	if got := goalOperatorNotices([]DeskEventItem{event, second}, []InboxItem{item, noise}, nil, at); len(got) != 2 {
		t.Fatalf("unexpected source deduplication: %+v", got)
	}
}

func goalRequestFromScope(scope string) goalRequest {
	r := goalRequestFrom(nil)
	r.Scope = scope
	return r
}

func TestGoalActivityOpenDependencyInBothViews(t *testing.T) {
	at := time.Unix(123, 0).UTC()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	deps := []Dependency{
		{Type: "blocks", DependsOn: "prereq-b"}, {Type: "blocks", DependsOn: "prereq-a"},
		{Type: "blocks", DependsOn: "completed"}, {Type: "related", DependsOn: "other"},
		{Type: "blocks", DependsOn: "missing"}, {Type: "blocks", DependsOn: "prereq-a"},
	}
	base := cachedInboxBase{activity: goalSources{beads: []Bead{
		{ID: "waiting", Status: StatusOpen, Title: "Waiting on samples", CreatedAt: at, Dependencies: deps},
		{ID: "prereq-a", Status: StatusOpen}, {ID: "prereq-b", Status: StatusInProgress},
		{ID: "completed", Status: StatusClosed}, {ID: "other", Status: StatusOpen},
		{ID: "finished", Status: StatusClosed, Dependencies: deps},
		{ID: "unblocked", Status: StatusOpen, Dependencies: []Dependency{{Type: "blocks", DependsOn: "completed"}}},
	}}}
	for _, scope := range []string{"all", "attention"} {
		t.Run(scope, func(t *testing.T) {
			r := goalRequestFromScope(scope)
			groups := base.activity.groupsFor(base.snap, r)
			rows := map[string]*goalTask{}
			for _, g := range groups {
				for _, row := range g.Tasks {
					rows[row.ID] = row
				}
			}
			row := rows["waiting"]
			if row == nil || row.State != StatusOpen || row.Blocker != "Blocked by prereq-a, prereq-b" || !row.Updated.Equal(at) || len(row.Marks) != 1 {
				t.Fatalf("wrong open task projection: %+v", row)
			}
			for _, id := range []string{"finished", "unblocked"} {
				if got := rows[id]; got != nil && (scope == "attention" || got.Blocker != "") {
					t.Errorf("%s should not be blocked: %+v", id, got)
				}
			}
			body, err := base.renderActivity(r)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(body), "Blocked by prereq-a, prereq-b") || !strings.Contains(string(body), "attention-pending") {
				t.Error("render omitted the dependency blocker or the Attention indicator")
			}
		})
	}
}
