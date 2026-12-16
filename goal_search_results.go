package main

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

type findResult struct {
	ID, Title, State, Goals, Path, Match, Decision string
	Cards                                          []findCard
	Closed                                         bool
	rank                                           int
	key                                            string
	at                                             time.Time
}

type findPage struct {
	Request                                          goalRequest
	Results                                          []findResult
	Goals, States                                    []findOption
	Orders                                           []goalOrder
	Total, Page, Pages, Suffixes                     int
	Hidden, HiddenState, HiddenGoal, HiddenAttention int
	Prev, Next, Clear                                string
	Warnings                                         []string
	MissingReference, hasCards                       bool
}

const (
	findExact = iota
	findSuffix
	findTitle
	findDecision
)

// URLs name exactly one task. Text can be both an ID and a suffix of other
// IDs: rank rather than discarding the other candidates.
func (d *findDoc) match(q, needle string) (findResult, bool) {
	var h findResult
	id, link := strings.CutPrefix(q, "/desk/tasks/")
	switch {
	case link:
		if id != d.id {
			return h, false
		}
		h.rank, h.Match = findExact, "Exact task URL"
	case q == "":
		h.rank = findTitle
	case d.id == q:
		h.rank, h.Match = findExact, "Exact task ID"
	case d.id != "" && strings.HasSuffix(strings.ToLower(d.id), needle):
		h.rank, h.Match = findSuffix, "ID suffix"
	case strings.Contains(d.titleWords, needle):
		h.rank, h.Match = findTitle, "Title"
	default:
		h.rank, h.Match = findDecision, "Decision label"
	}
	for _, c := range d.cards {
		if h.rank != findDecision || strings.Contains(c.words, needle) {
			h.Cards = append(h.Cards, c)
		}
	}
	if h.rank == findDecision && len(h.Cards) == 0 {
		for _, label := range d.decisions {
			if strings.Contains(findWords(label), needle) {
				h.Decision = label
				break
			}
		}
		if h.Decision == "" {
			return h, false
		}
	}
	return h, true
}

// Counts refer exclusively to matches in this snapshot; overlapping reasons
// count once in Hidden. A parked label isn't active because its task also has
// an unrelated pending prompt. Never mutate the shared card list.
func (p *findPage) hidden(d *findDoc, h *findResult) bool {
	f := p.Request.Find
	hide := false
	if f.State != "" && f.State != d.state {
		p.HiddenState++
		hide = true
	}
	if f.Goal != "" && !slices.Contains(d.goals, f.Goal) {
		p.HiddenGoal++
		hide = true
	}
	if f.Attention {
		h.Cards = slices.DeleteFunc(h.Cards, func(c findCard) bool { return !c.active })
		if !d.attention || (h.rank == findDecision && h.Decision == "" && len(h.Cards) == 0) {
			p.HiddenAttention++
			hide = true
		}
	}
	if hide {
		p.Hidden++
	}
	return hide
}

func (e *cachedInboxBase) findPage(r goalRequest) findPage {
	p := findPage{
		Request: r, Warnings: slices.Clone(e.snap.Warnings), Clear: r.clearFilters(),
		Orders: []goalOrder{
			{"updated-desc", "Updated ↓", false}, {"updated-asc", "Updated ↑", false},
			{"created-desc", "Created ↓", false}, {"created-asc", "Created ↑", false},
		},
	}
	for i := range p.Orders {
		p.Orders[i].Selected = p.Orders[i].Value == r.Order
	}
	for _, v := range findStates {
		p.States = append(p.States, findOption{v, strings.ReplaceAll(v, "_", " ")})
	}
	if r.Find.Problem != "" {
		return p
	}
	docs, goals := e.findDocs()
	p.Goals = goals
	if strings.HasPrefix(r.Find.Goal, "id:") && !slices.ContainsFunc(goals, func(o findOption) bool { return o.Value == r.Find.Goal }) {
		p.Goals = append(slices.Clone(goals), findOption{r.Find.Goal, "Selected goal (unavailable in this snapshot)"})
	}
	p.Warnings = append(p.Warnings, e.activity.warnings...)
	needle := findWords(r.Find.Query)
	var hits []findResult
	for i := range docs {
		d := &docs[i]
		h, ok := d.match(r.Find.Query, needle)
		if !ok || p.hidden(d, &h) {
			continue
		}
		if h.rank == findSuffix {
			p.Suffixes++
		}
		h.ID, h.Title, h.Goals = d.id, d.title, d.goalText
		h.State = strings.ReplaceAll(d.state, "_", " ")
		h.Closed = d.state == StatusClosed
		h.key, h.at = d.key, d.updated
		if strings.HasPrefix(r.Order, "created-") {
			h.at = d.created
		}
		hits = append(hits, h)
	}
	p.paginate(hits)
	return p
}

func (p *findPage) paginate(hits []findResult) {
	r := &p.Request
	oldest := strings.HasSuffix(r.Order, "-asc")
	slices.SortStableFunc(hits, func(a, b findResult) int {
		if c := cmp.Compare(a.rank, b.rank); c != 0 {
			return c
		}
		return goalCompare(a.at, b.at, a.key, b.key, oldest)
	})
	p.Total = len(hits)
	q := r.Find.Query
	p.MissingReference = p.Total == 0 && p.Hidden == 0 && (strings.HasPrefix(q, "/desk/tasks/") || isValidDeskTaskID(q) && strings.Contains(q, "-"))
	p.Pages = max(1, (len(hits)+goalPageSize-1)/goalPageSize)
	p.Page = min(max(1, r.Page), p.Pages)
	r.Page = p.Page
	start := (p.Page - 1) * goalPageSize
	p.Results = hits[start:min(start+goalPageSize, len(hits))]
	for i := range p.Results {
		hit := &p.Results[i]
		if strings.HasPrefix(hit.key, "task:") {
			hit.Path = r.findDetail(hit.ID)
		}
		p.hasCards = p.hasCards || len(hit.Cards) > 0
	}
	if p.Page > 1 {
		p.Prev = r.findURL(p.Page - 1)
	}
	if p.Page < p.Pages {
		p.Next = r.findURL(p.Page + 1)
	}
}
