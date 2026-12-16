package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestGoalCloseExistingLists(t *testing.T) {
	base := cachedInboxBase{snap: inboxSnapshot{
		Questions: []inboxQuestion{{Bead: "sample-open"}, {Bead: "resolve"}, {Bead: layer2Target}},
		StaleTriage: []inboxStaleTriageItem{
			{Bead: "sample-open", Status: StatusOpen}, {Bead: "sample-done", Status: StatusClosed},
			{Bead: "resolve", Status: StatusBlocked}, {Bead: layer2Target, Status: StatusBlocked},
		},
	}}
	for _, scope := range []string{"questions", "stale-triage"} {
		body, err := base.renderActivity(goalRequestFromScope(scope))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Count(body, []byte(`data-close-bead="`)) != 1 || !bytes.Contains(body, []byte(`data-close-bead="sample-open"`)) {
			t.Errorf("%s: expected Close only for the open task", scope)
		}
	}
}

func TestGoalCloseFilteredRowStatus(t *testing.T) {
	for _, status := range []string{StatusInProgress, StatusClosed} {
		base := cachedInboxBase{activity: goalSources{beads: []Bead{
			{ID: "sample", Status: status}, {ID: "other", Status: StatusClosed},
		}}}
		base.activity.once.Do(func() {})
		rec := httptest.NewRecorder()
		base.writeGoalRow(rec, goalRequestFromScope("attention"), "sample")
		var fresh struct {
			Row    *goalRowUpdate
			Closed bool
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &fresh); err != nil {
			t.Fatal(err)
		}
		if fresh.Row != nil || fresh.Closed != (status == StatusClosed) {
			t.Errorf("filtered %s: %+v", status, fresh)
		}
	}
}

// Exercise the embedded templates and scripts with a snapshot that never
// reads a store. The optional browser receives only these pages over stdin.
func TestGoalCloseCards(t *testing.T) {
	beads := []Bead{
		{ID: "sample-block", Title: "Waiting on illustrations", Status: StatusBlocked},
		{ID: "sample-work", Title: "Edit the captions", Status: StatusInProgress},
		{ID: "sample-choice", Status: StatusNeedsMe, CreatedAt: time.Unix(100, 0), Parent: "book", Dependencies: []Dependency{{Type: "parent-child", DependsOn: "poster"}}},
		{ID: "sample-other", Status: StatusNeedsMe},
		{ID: "sample-done", Status: StatusClosed},
		{ID: "bad/id", Status: StatusBlocked}, {ID: "resolve", Status: StatusBlocked},
		{ID: layer2Target, Status: StatusBlocked},
	}
	for i := range 32 { // keep a real Next link on Attention
		beads = append(beads, Bead{ID: fmt.Sprintf("zzz-%02d", i), Status: StatusBlocked})
	}
	q := inboxQuestion{Bead: "sample-choice", Question: "Pick the cover", Tappable: true,
		Options:  []inboxQuestionOption{{Number: 1, Label: "First", Path: "/tap/sample-first"}},
		FreeText: &inboxFreeTextLink{Path: "/tap/sample-text"}}
	other := inboxQuestion{Bead: "sample-other", Question: "Choose a font", Tappable: true, Kind: "free_text",
		ReviewRevision: "pk1-" + strings.Repeat("a", 64),
		FreeText:       &inboxFreeTextLink{Path: "/tap/sample-other"}}
	p := inboxPrompt{Bead: q.Bead, Options: []inboxPromptOption{{Number: 1, Label: "Inspect", Path: "/tap/sample-prompt"}}}
	plans := []inboxPlan{{Bead: q.Bead, ApprovePath: "/desk/plan/sample"}}
	base := cachedInboxBase{activity: goalSources{beads: beads}, snap: inboxSnapshot{
		DefaultTab: "inbox", Desk: &inboxDeskSummary{}, Counts: inboxCounts{Questions: 2, Plans: 1, Prompts: 1, ReadyToMerge: 1},
		Questions: []inboxQuestion{q, other}, Prompts: []inboxPrompt{p}, Plans: plans,
		ReadyToMerge: []inboxReadyPR{{Bead: q.Bead}}, Fleet: []inboxFleetThread{{Bead: "sample-block"}, {Bead: q.Bead}},
	}}
	base.activity.once.Do(func() {
		base.activity.history = map[string][]goalMark{
			q.Bead: {{Kind: "decision", Label: "Decision", Context: q.Question}},
			other.Bead: {{Kind: "decision", Label: "Decision", Context: other.Question,
				Review: &goalDecisionReview{Kind: "marked-question", Revision: other.ReviewRevision}}},
		}
	})
	ensureTapStaticAssets()
	const nonce = "synthetic-fixture"
	pages := map[string]string{}
	for _, scope := range []string{"all", "attention", "fleet", "in-progress"} {
		r := goalRequestFromScope(scope)
		r.Order = "created-asc"
		body, err := base.renderActivity(r)
		if err != nil {
			t.Fatal(err)
		}
		id := "sample-block"
		if scope == "in-progress" {
			id = "sample-work"
		}
		if bytes.Count(body, []byte(`data-close-bead="`+id+`"`)) != 1 {
			t.Errorf("%s: expected one Close for %s", scope, id)
		}
		if scope == "all" {
			for _, id := range []string{"sample-done", "bad/id", "resolve", layer2Target} {
				if !bytes.Contains(body, []byte(`data-goal-row="`+id+`"`)) || bytes.Contains(body, []byte(`data-close-bead="`+id+`"`)) {
					t.Errorf("expected a visible row without Close for %s", id)
				}
			}
		}
		header, err := base.getOrBuildHTMLHeader(false)
		if err != nil {
			t.Fatal(err)
		}
		pages[scope] = string(bytes.Join([][]byte{buildDeskHeadPrefix(&base, nonce, tapInboxMetaCSP(nonce)), tapInboxCSSRaw,
			header, body, buildDeskFooterAndScriptOpen(&base, tapIdentity{}, nonce), tapInboxJSTailRaw}, nil))
	}
	if os.Getenv("GOAL_CLOSE_BROWSER") != "1" {
		return
	}
	for _, b := range []Bead{beads[0], beads[2]} {
		snap := deskTaskDetailSnapshot{Task: deskTaskDetail{ID: b.ID, Status: b.Status, Title: b.Title}, CanClose: true,
			CSPNonce: nonce, MetaCSP: tapInboxMetaCSP(nonce), InlineCSS: tapInboxInlineCSS(), InlineJS: tapTaskDetailInlineJS()}
		if b.ID == q.Bead {
			snap.Question, snap.Prompt, snap.PendingPlans, snap.Execution.HasWorker = &q, &p, plans, true
		}
		var buf bytes.Buffer
		if err := tapTaskDetailTmpl.Execute(&buf, snap); err != nil {
			t.Fatal(err)
		}
		pages["/desk/tasks/"+b.ID] = buf.String()
	}
	data, err := json.Marshal(pages)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "web/inbox/goal_close_browser.cjs")
	cmd.Stdin = bytes.NewReader(data)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("synthetic browser: %v: %s", err, strings.TrimSpace(string(out)))
	}
}
