package main

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// Precompute only synthetic Activity markers: never read a real history,
// prompt, notification or session to build the fixture.
func searchFixture() *cachedInboxBase {
	at := time.Date(2026, 4, 7, 9, 0, 0, 0, time.UTC)
	beads := []Bead{
		{ID: "guide", Title: "Field guide", Status: StatusOpen},
		{ID: "atlas", Title: "Pocket atlas", Status: StatusOpen},
		{ID: "guide-ash7", Title: "Choose the cover illustration", Status: StatusNeedsMe, Parent: "guide", CreatedAt: at, Notes: "hidden-notes"},
		{ID: "atlas-ash7", Title: "Check the map key", Status: StatusClosed, Parent: "atlas", CreatedAt: at, ClosedAt: at},
		{ID: "proof-ash7", Title: "Review the foldout proof", Status: StatusBlocked, CreatedAt: at},
		{ID: "sample/archived", Title: "Archived layout", Status: StatusClosed},
		{ID: "shared", Title: "Review print colors", Status: StatusOpen, Parent: "atlas", Dependencies: []Dependency{{Type: "parent-child", DependsOn: "guide"}}},
	}
	for i := 1; i <= 40; i++ {
		beads = append(beads, Bead{ID: fmt.Sprintf("guide-%02d", i), Title: fmt.Sprintf("Typeset chapter %02d", i), Parent: "guide", Status: StatusBlocked, CreatedAt: at.Add(time.Duration(i) * time.Hour)})
	}
	base := &cachedInboxBase{
		snap: inboxSnapshot{DefaultTab: "inbox", Viewer: inboxViewer{As: "Operator"}, Desk: &inboxDeskSummary{}, Counts: inboxCounts{Questions: 1, Plans: 1, ParkedQuestions: 1},
			Questions: []inboxQuestion{{Bead: "guide-ash7", Title: "Choose the cover illustration", Question: "Which landscape should appear on the cover?", Kind: "options", Tappable: true, Options: []inboxQuestionOption{
				{Number: 1, Label: "Alpine meadow", Path: "/tap/synthetic-first"}, {Number: 2, Label: "Cedar grove", Path: "/tap/synthetic-second"},
			}}},
			ParkedQuestions: []inboxQuestion{{Bead: "guide-ash7", Question: "Retain folded insert?", Parked: true}},
			Plans:           []inboxPlan{{Bead: "guide-ash7", Title: "Check ink coverage", Why: "Review the print run", ApprovePath: "/desk/plan/synthetic-proof", Steps: []inboxPlanStep{{Text: "hidden-step"}}}},
		},
		activity: goalSources{beads: beads},
	}
	base.activity.once.Do(func() {
		base.activity.history = map[string][]goalMark{
			"guide-ash7": {{Kind: "decision", Label: "Illustration request", Context: "hidden-marker-context", At: at}, {Kind: "reply", Context: "hidden-transcript"}},
			"outside":    {{Kind: "decision", Label: "outside-only"}},
		}
	})
	return base
}

func findRequest(q string) goalRequest {
	return goalRequestFrom(url.Values{"q": {q}}, "https://desk.example.test:443")
}

func searchHTML(t *testing.T, b *cachedInboxBase, r goalRequest) string {
	t.Helper()
	body, err := b.renderActivity(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestGoalSearchAllPages(t *testing.T) {
	b := searchFixture()
	first := searchHTML(t, b, goalRequestFrom(nil))
	if strings.Contains(first, "guide-ash7") || !strings.Contains(first, `data-activity-find`) {
		t.Fatal("expected lookup above a page without the target")
	}
	for _, q := range []string{"guide-ash7", "GUIDE-ASH7", "/desk/tasks/guide-ash7", "https://DESK.example.test:443/desk/tasks/guide-ash7?next=discard#fragment", "cover illustration", "Alpine   meadow", "Illustration request"} {
		p := b.findPage(findRequest(q))
		if p.Total != 1 || p.Results[0].ID != "guide-ash7" || strings.Contains(p.Results[0].Path, "discard") {
			t.Errorf("%q: wrong result %+v", q, p.Results)
		}
	}
	for _, order := range []string{"created-asc", "created-desc", "updated-asc", "updated-desc"} {
		r := findRequest("ash7")
		r.Order = order
		p := b.findPage(r)
		if p.Suffixes != 3 || p.Total != 3 || p.Results[0].ID != "atlas-ash7" || p.Results[1].ID != "guide-ash7" || p.Results[2].ID != "proof-ash7" {
			t.Errorf("%s unstable suffix ties: %+v", order, p.Results)
		}
	}
	// Exact ID beats newer suffix and title matches; don't drop any candidate.
	b = searchFixture()
	b.activity.beads = append(b.activity.beads, Bead{ID: "ash7"}, Bead{ID: "other", Title: "Notes for ash7"})
	p := b.findPage(findRequest("ash7"))
	if p.Total != 5 || p.Results[0].ID != "ash7" || p.Results[4].ID != "other" {
		t.Fatalf("unexpected rank: %+v", p.Results)
	}
	if p = b.findPage(findRequest("/desk/tasks/ash7")); p.Total != 1 || p.Results[0].ID != "ash7" {
		t.Fatal("URL became a fuzzy lookup")
	}
}

func TestGoalSearchFilters(t *testing.T) {
	b := searchFixture()
	r := findRequest("ash7")
	r.Find.State = StatusClosed
	r.Find.Goal = "id:atlas"
	r.Find.Attention = true
	p := b.findPage(r)
	if p.Total != 0 || p.Hidden != 3 || p.HiddenState != 2 || p.HiddenGoal != 2 || p.HiddenAttention != 1 {
		t.Fatalf("filter reasons: %+v", p)
	}
	if !strings.Contains(searchHTML(t, b, r), "3 visible matches hidden by filters") {
		t.Fatal("missing explanation")
	}
	u, err := url.Parse(p.Clear)
	if err != nil {
		t.Fatal(err)
	}
	if p = b.findPage(goalRequestFrom(u.Query())); p.Total != 3 || p.Hidden != 0 {
		t.Fatal("clear did not preserve query")
	}
	r.Find.Attention = false
	if p = b.findPage(r); p.Total != 1 || p.Results[0].ID != "atlas-ash7" {
		t.Fatal("closed miss")
	}
	r.Find.State = StatusBlocked
	r.Find.Goal = "ungrouped"
	r.Find.Attention = true
	if p = b.findPage(r); p.Total != 1 || p.Results[0].ID != "proof-ash7" {
		t.Fatal("ungrouped blocked miss")
	}
	r = findRequest("shared")
	for _, goal := range []string{"", "id:guide", "id:atlas"} {
		r.Find.Goal = goal
		if p = b.findPage(r); p.Total != 1 {
			t.Fatalf("multiple parents: %q", goal)
		}
	}
	r = findRequest("sample/archived")
	if p = b.findPage(r); p.Total != 1 || p.Results[0].Path != "" {
		t.Fatal("unroutable task must remain plain text")
	}
	r = findRequest("folded insert")
	r.Find.Attention = true
	if p = b.findPage(r); p.Total != 0 || p.HiddenAttention != 1 {
		t.Fatal("parked decision inherited another card's attention")
	}
	r.Find.Attention = false
	if p = b.findPage(r); p.Total != 1 || len(p.Results[0].Cards) != 1 {
		t.Fatal("parked decision lost")
	}
}

func TestGoalSearchVisibleLabelsOnly(t *testing.T) {
	b := searchFixture()
	b.snap.Prompts = []inboxPrompt{{Bead: "shared", Summary: "hidden-summary", Options: []inboxPromptOption{{Label: "Release sample", Path: "/tap/synthetic-prompt"}}}}
	b.snap.Proposals = []inboxDistillProposal{{Summary: "Improve contrast", ApprovePath: "/desk/distill/synthetic/accept", SourceBeads: []string{"shared"}}}
	b.snap.ReadyToMerge = []inboxReadyPR{{Bead: "shared", PRTitle: "Finish appendix"}}
	b.activity.operator = []goalNotice{{Label: "Coordinator decision", Text: "Choose page size", Links: []goalReviewLink{{Label: "Use compact format", Path: "/tap/synthetic-format"}}}}
	for _, q := range []string{"hidden-notes", "hidden-transcript", "hidden-marker-context", "hidden-step", "hidden-summary", "outside-only", "synthetic-first", "synthetic-proof", "synthetic-format"} {
		if p := b.findPage(findRequest(q)); p.Total != 0 || p.Hidden != 0 {
			t.Errorf("matched non-label %q", q)
		}
	}
	for q, want := range map[string]string{"Cedar grove": "/tap/synthetic-second", "ink coverage": "/desk/plan/synthetic-proof", "Release sample": "/tap/synthetic-prompt", "Improve contrast": "/desk/distill/synthetic/accept", "Finish appendix": "Finish appendix", "compact format": "/tap/synthetic-format"} {
		body := searchHTML(t, b, findRequest(q))
		if !strings.Contains(body, want) {
			t.Errorf("missing destination for %q", q)
		}
		if q == "Cedar grove" && strings.Contains(body, "synthetic-proof") {
			t.Error("card lookup included a different decision")
		}
	}
	if p := b.findPage(findRequest("Improve contrast")); p.Results[0].ID != "" {
		t.Fatal("proposal inherited a source task")
	}
	if p := b.findPage(findRequest("guide-ash7")); p.Total != 1 || len(p.Results[0].Cards) != 3 {
		t.Fatal("missing simultaneous cards")
	}
}

func TestGoalSearchCardWithoutTask(t *testing.T) {
	b := searchFixture()
	b.snap.Plans = append(b.snap.Plans, inboxPlan{Bead: "sample-orphan", Title: "Review margin notes", ApprovePath: "/desk/plan/synthetic-margin"})
	for _, q := range []string{"margin notes", "orphan", "sample-orphan"} {
		p := b.findPage(findRequest(q))
		if p.Total != 1 || p.Results[0].Path != "" || len(p.Results[0].Cards) != 1 {
			t.Fatalf("visible card missing or invented a task: %q", q)
		}
	}
}

func TestGoalSearchConcurrentRequests(t *testing.T) {
	b := searchFixture()
	for _, q := range []string{"Cedar grove", "ink coverage", "folded insert", "guide-ash7"} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			r := findRequest(q)
			body := html.UnescapeString(searchHTML(t, b, r))
			// Both the hit and the original task badge must lead back to this
			// query, not a concurrent visitor's query.
			if strings.Count(body, `href="`+r.findDetail("guide-ash7")+`"`) < 2 {
				t.Error("missing or mixed detail context")
			}
		})
	}
}

func TestGoalSearchInputBoundary(t *testing.T) {
	b := searchFixture()
	for _, q := range []string{"//other.test/desk/tasks/guide-ash7", "http://desk.example.test/desk/tasks/guide-ash7", "https://other.test/desk/tasks/guide-ash7", "https://desk.example.test:9876/desk/tasks/guide-ash7", "https://user@desk.example.test/desk/tasks/guide-ash7", "/desk/tasks/resolve", "/desk/tasks/../guide-ash7", "/desk/tasks/guide%2Dash7", "/tap/synthetic-private", strings.Repeat("x", 257)} {
		r := findRequest(q)
		if r.Find.Problem == "" || r.Find.Query != "" || b.findPage(r).Total != 0 || strings.Contains(searchHTML(t, b, r), q) {
			t.Errorf("accepted or reflected invalid input %q", q)
		}
	}
	if !strings.Contains(searchHTML(t, b, findRequest("/desk/tasks/absent")), "Task reference unavailable") || !strings.Contains(searchHTML(t, b, findRequest("no such words")), "No matching task") {
		t.Fatal("unavailable and empty states conflated")
	}
	if strings.Contains(searchHTML(t, b, findRequest(`"><img src=x>`)), "<img src=x>") {
		t.Fatal("query was not escaped")
	}
}

func TestGoalSearchPagingAndDetail(t *testing.T) {
	b := searchFixture()
	r := findRequest("typeset chapter")
	r.Order = "created-asc"
	r.Find.State = StatusBlocked
	r.Find.Attention = true
	r.Find.Goal = "id:guide"
	p := b.findPage(r)
	if p.Total != 40 || len(p.Results) != 32 || p.Results[0].ID != "guide-01" {
		t.Fatal("wrong first search page")
	}
	u, err := url.Parse(p.Next)
	if err != nil {
		t.Fatal(err)
	}
	next := goalRequestFrom(u.Query())
	r.Page = 2
	if next != r {
		t.Fatalf("next lost state: %+v", next)
	}
	p = b.findPage(next)
	if len(p.Results) != 8 || p.Results[0].ID != "guide-33" || p.Prev != r.findURL(1) || p.Next != "" {
		t.Fatal("unstable second page")
	}
	hit := p.Results[0]
	i := slices.IndexFunc(b.activity.beads, func(b Bead) bool { return b.ID == hit.ID })
	s, _, _ := newTestDeskTasksServer(t, map[string]tapTaskRecord{hit.ID: {Bead: b.activity.beads[i]}}, nil)
	resp := doDeskReq(s, http.MethodGet, tapGuardName+hit.Path+"&next=https://other.test", nil, nil, tapPhoneAddr)
	body := html.UnescapeString(resp.Body.String())
	if resp.Code != 200 || !strings.Contains(body, `class="btn btn-sm task-back-link" href="`+r.findURL(2)+`"`) || strings.Contains(body, "other.test") {
		t.Fatalf("detail back link: HTTP %d, want %s", resp.Code, r.findURL(2))
	}
}
