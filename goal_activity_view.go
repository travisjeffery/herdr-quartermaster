package main

import (
	"bytes"
	_ "embed"
	"html/template"
	"net/url"
	"slices"
	"strconv"
)

//go:embed web/inbox/goal_activity.html
var goalHTML string

//go:embed web/inbox/goal_activity.css
var goalCSS string

//go:embed web/inbox/goal_activity.js
var goalJS string

//go:embed web/inbox/goal_decision.js
var goalDecisionJS string

//go:embed web/inbox/backlog_decision.js
var backlogDecisionJS string

var goalTemplate = template.Must(template.Must(tapInboxBodyTmpl.Clone()).Funcs(template.FuncMap{"taskPath": deskTaskPath, "stamp": goalStamp}).Parse(goalHTML))

type goalRequest struct {
	Scope, Order string
	Page         int
	Find         goalFind
}

var goalScopes = map[string]string{"all": "", "attention": "Attention needed", "goals": "All tasks", "prompts": "Approval prompts", "questions": "Questions and commands", "parked": "Parked decisions", "plans": "Checked plans", "proposals": "Proposals", "ready": "Ready to merge", "delegations": "Delegations", "in-progress": "In progress", "stale-triage": "Stale or waiting", "fleet": "Active tasks"}

func goalRequestFrom(q url.Values, origins ...string) goalRequest {
	scope := q.Get("scope")
	if scope == "" {
		legacy := q.Get("view")
		if legacy == "" {
			legacy = q.Get("tab")
		}
		switch legacy {
		case "fleet":
			scope = "fleet"
		case "inbox", "needs-you":
			scope = "attention"
		}
	}
	if _, ok := goalScopes[scope]; !ok {
		scope = "all"
	}
	order := q.Get("order")
	switch order {
	case "created-desc", "created-asc", "updated-asc":
	default:
		order = "updated-desc"
	}
	page, _ := strconv.Atoi(q.Get("page"))
	find := parseGoalFind(q, origins)
	if find.Enabled {
		if scope == "attention" {
			find.Attention = true
		}
		scope = "all"
	}
	return goalRequest{Scope: scope, Order: order, Page: max(1, page), Find: find}
}

func (r goalRequest) isDefault() bool {
	return r == (goalRequest{Scope: "all", Order: "updated-desc", Page: 1})
}

type goalOrder struct {
	Value, Label string
	Selected     bool
}

const goalPageSize = 32

type goalPage struct {
	goalRequest
	FilterLabel       string
	Warnings          []string
	HasAttention      bool
	Groups            []goalGroup
	Orders            []goalOrder
	Pages, Next, Prev int
}

func makeGoalPage(r goalRequest, groups []goalGroup) goalPage {
	p := goalPage{goalRequest: r, FilterLabel: goalScopes[r.Scope], Orders: []goalOrder{{"updated-desc", "Last updated · newest first", false}, {"updated-asc", "Last updated · oldest first", false}, {"created-desc", "Created · newest first", false}, {"created-asc", "Created · oldest first", false}}}
	for i := range p.Orders {
		p.Orders[i].Selected = p.Orders[i].Value == r.Order
	}
	const size = goalPageSize
	n := 0
	for _, g := range groups {
		n += len(g.Tasks)
	}
	p.Pages = max(1, (n+size-1)/size)
	p.Page = min(p.Page, p.Pages)
	start, end := (p.Page-1)*size, p.Page*size
	offset := 0
	for _, g := range groups {
		next := offset + len(g.Tasks)
		if next > start && offset < end {
			g.Tasks = g.Tasks[max(0, start-offset):min(len(g.Tasks), end-offset)]
			p.Groups = append(p.Groups, g)
		}
		offset = next
		if offset >= end {
			break
		}
	}
	p.Prev = p.Page - 1
	if p.Page < p.Pages {
		p.Next = p.Page + 1
	}
	return p
}

func (src *goalSources) groupsFor(s inboxSnapshot, r goalRequest) []goalGroup {
	src.prepare(s)
	workers := map[string]*inboxFleetThread{}
	for i := range s.Fleet {
		workers[s.Fleet[i].Bead] = &s.Fleet[i]
	}
	// Attention leads with the Catch-up queue, so its task list carries only
	// the blocked tasks the queue does not already ask about.
	queued := map[string]bool{}
	if s.Catchup != nil {
		for _, a := range s.Catchup.Actions {
			queued[a.Task] = true
		}
	}
	return filteredGoalGroups(src.beads, src.history, r.Order, src.dependencyBlockers(), workers, func(t *goalTask) bool {
		switch r.Scope {
		case "attention":
			return t.Blocker != "" && !queued[t.ID]
		case "in-progress":
			return t.State == "in progress"
		case "fleet":
			return t.Worker != nil
		default:
			return true
		}
	})
}

func (e *cachedInboxBase) renderActivity(r goalRequest) ([]byte, error) {
	s := e.snap
	src := &e.activity
	var buf bytes.Buffer
	render := func(name string, snap inboxSnapshot) error { return tapInboxBodyTmpl.ExecuteTemplate(&buf, name, snap) }
	if err := render("body_chat", s); err != nil {
		return nil, err
	}
	if r.Find.Enabled {
		if err := e.renderFind(&buf, r); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	// The home scope is the Catch-up queue alone; the goal list lives under
	// its own scopes so home never repeats queue items as rows.
	tasks := r.Scope == "goals" || r.Scope == "attention" || r.Scope == "in-progress" || r.Scope == "fleet"
	var groups []goalGroup
	if tasks {
		groups = src.groupsFor(s, r)
	}
	p := makeGoalPage(r, groups)
	p.HasAttention = s.Counts.Total() > 0 || len(src.operator) > 0 || len(s.HandoffResults) > 0 || s.FleetCounts.Blocked > 0 || len(src.dependencyBlockers()) > 0
	p.Warnings = s.Warnings
	if tasks {
		p.Warnings = slices.Concat(p.Warnings, src.warnings)
	}
	if err := goalTemplate.ExecuteTemplate(&buf, "head", p); err != nil {
		return nil, err
	}
	if err := goalSearchTemplate.ExecuteTemplate(&buf, "quick", r); err != nil {
		return nil, err
	}
	attention := r.Scope == "attention"
	if attention {
		if err := goalTemplate.ExecuteTemplate(&buf, "notices", src.operator); err != nil {
			return nil, err
		}
	}
	// Catch-up leads the re-entry scopes, above the per-source panels, so
	// the calls waiting on the operator are decidable before anything else.
	if r.Scope == "all" || attention {
		if err := render("body_catchup", s); err != nil {
			return nil, err
		}
	}
	// Use the existing source cards, signed URLs, confirmation pages and live
	// event handlers verbatim. A timeline marker never performs a decision.
	if r.Scope == "parked" {
		s.Questions = nil
		s.Counts.Questions = 0
	}
	if attention {
		s.ParkedQuestions = nil
		s.Counts.ParkedQuestions = 0
	}
	scope := r.Scope
	if scope == "parked" {
		scope = "questions"
	}
	for _, panel := range []struct {
		scope, name string
	}{
		{"prompts", "activity_prompts"}, {"questions", "body_questions"}, {"plans", "activity_plans"}, {"proposals", "activity_proposals"}, {"ready", "activity_ready"}, {"delegations", "body_delegations"}, {"stale-triage", "body_stale_triage"},
	} {
		// Attention no longer repeats these panels: their items, ready PRs
		// and unacknowledged delegation results are all Catch-up queue items.
		if scope == panel.scope {
			if err := render(panel.name, s); err != nil {
				return nil, err
			}
		}
	}
	if tasks {
		if attention {
			buf.WriteString(`<h3 class="ga-also">Also waiting</h3>`)
		}
		if err := goalTemplate.ExecuteTemplate(&buf, "tasks", p); err != nil {
			return nil, err
		}
	}
	if err := goalTemplate.ExecuteTemplate(&buf, "sessions", p); err != nil {
		return nil, err
	}
	buf.WriteString("</div></main>")
	return buf.Bytes(), nil
}
