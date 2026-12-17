package main

import (
	"strings"
	"testing"
	"time"
)

func TestGoalActivityUnroutableTaskRemainsVisible(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	// Imported IDs are data, not necessarily valid detail routes or filenames.
	const imported = "Legacy / samples & notes"
	base := cachedInboxBase{activity: goalSources{beads: []Bead{
		{ID: "resolve", Title: "Reserved parent", Status: StatusOpen},
		{ID: imported, Parent: "resolve", Title: "Imported child", Status: StatusInProgress},
		{ID: "normal", Dependencies: []Dependency{{Type: "parent-child", DependsOn: imported}, {Type: "blocks", DependsOn: "resolve"}}},
	}}, snap: inboxSnapshot{Fleet: []inboxFleetThread{{Bead: "resolve", Status: StatusOpen}}}}
	base.activity.cards = &inboxCardReader{milestonesFn: func(id string, _ int) []tapMilestoneCard {
		if id == imported {
			t.Fatal("non-filename ID passed to the legacy card loader")
		}
		if id == "resolve" {
			return []tapMilestoneCard{{Phase: "reviewed", Summary: "Reserved parent reviewed"}}
		}
		return nil
	}}
	groups := base.activity.groupsFor(base.snap, goalRequestFromScope("all"))
	members := map[string]string{}
	for _, g := range groups {
		for _, task := range g.Tasks {
			members[task.ID] = g.ID
			if task.ID == "normal" && task.Blocker != "Blocked by resolve" {
				t.Errorf("missing recorded dependency: %q", task.Blocker)
			}
		}
	}
	for id, parent := range map[string]string{"resolve": "resolve", imported: "resolve", "normal": imported} {
		if got, ok := members[id]; !ok || got != parent {
			t.Errorf("task %q: parent %q, present %v; want %q", id, got, ok, parent)
		}
	}
	body, err := base.renderActivity(goalRequestFromScope("goals"))
	if err != nil {
		t.Fatal(err)
	}
	html := string(body)
	for _, want := range []string{"Reserved parent", "Reserved parent reviewed", "Imported child", "Legacy / samples &amp; notes", `href="/desk/tasks/normal"`} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, bad := range []string{`href=""`, `href="/desk/tasks/resolve"`, `data-task-link="resolve"`, `data-nudge-bead="resolve"`, `data-ask-bead="resolve"`, `data-autonomy-bead="resolve"`} {
		if strings.Contains(html, bad) {
			t.Errorf("unexpected route or operation: %s", bad)
		}
	}
}

func TestGoalActivityCheckedPlanDecisionTrails(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	at := time.Unix(1700, 0).UTC()
	plan := inboxPlan{Bead: "resolve", Digest: strings.Repeat("a", 64), UpdatedAt: at, Why: "Review the sample"}
	other := plan
	other.Digest = strings.Repeat("a", 63) + "b"
	other.UpdatedAt = at.Add(-time.Minute)
	standalone := plan
	standalone.Bead = ""
	hidden := plan
	hidden.Bead = "absent"
	closed := plan
	closed.Bead = "finished"
	older := plan
	older.UpdatedAt = other.UpdatedAt
	base := cachedInboxBase{
		activity: goalSources{beads: []Bead{
			{ID: "resolve", Status: StatusOpen, CreatedAt: at.Add(-2 * time.Hour)},
			{ID: "more-recently-created", Status: StatusOpen, CreatedAt: at.Add(-time.Hour)},
			{ID: "finished", Status: StatusClosed},
		}},
		snap: inboxSnapshot{Plans: []inboxPlan{other, standalone, plan, hidden, closed, older}},
	}
	all := base.activity.groupsFor(base.snap, goalRequestFromScope("all"))
	row := all[0].Tasks[0]
	if row.ID != "resolve" || !row.Updated.Equal(at) {
		t.Fatalf("plan did not drive updated ordering: %+v", row)
	}
	if len(row.Marks) != 3 || row.Marks[0].Kind != "created" {
		t.Fatalf("expected creation + two distinct checked plans: %+v", row.Marks)
	}
	for i, p := range []inboxPlan{other, plan} {
		m := row.Marks[i+1]
		if m.Kind != "decision" || !strings.Contains(m.ID, p.Digest) || !m.At.Equal(p.UpdatedAt) || !strings.Contains(m.Context, p.Why) {
			t.Errorf("incorrect plan marker: %+v", m)
		}
	}
	for _, id := range []string{"", "absent", "finished"} {
		if len(base.activity.history[id]) != 0 {
			t.Errorf("improper plan join for %q", id)
		}
	}
	body, err := base.renderActivity(goalRequestFromScope("goals"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(body), `data-kind="decision"`) != 2 || !strings.Contains(string(body), `>Plan decision</button>`) {
		t.Error("missing rendered plan disclosures")
	}
	if strings.Contains(string(body), `href="/desk/plan/`) {
		t.Error("trail introduced a plan action outside the existing card")
	}
}

func TestGoalActivityQuotaWaitBeforeUnknownBlocker(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	base := cachedInboxBase{
		activity: goalSources{beads: []Bead{{ID: "quota", Status: StatusBlocked}, {ID: "unknown", Status: StatusBlocked}}},
		snap: inboxSnapshot{Fleet: []inboxFleetThread{
			{Bead: "quota", QuotaWait: &inboxWorkerQuotaWait{Label: "Quota cooldown until 11:30 UTC"}},
			{Bead: "unknown", Group: sectionName(GroupBlocked)}, // recorded status alone has no worker reason
		}},
	}
	for _, scope := range []string{"all", "attention"} {
		got := map[string]string{}
		for _, g := range base.activity.groupsFor(base.snap, goalRequestFromScope(scope)) {
			for _, r := range g.Tasks {
				got[r.ID] = r.Blocker
			}
		}
		if got["quota"] != "Quota cooldown until 11:30 UTC" || got["unknown"] != "Blocker not recorded" {
			t.Errorf("%s blockers: %+v", scope, got)
		}
	}
}
