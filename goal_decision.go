package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// Read-only presentation variants of existing authenticated routes. The
// answer still posts the original signed form and has no alternate handler.
const (
	goalFormMedia   = "application/vnd.quartermaster.marked-form+json"
	goalResultMedia = "application/vnd.quartermaster.tap-result+json"
	goalRowMedia    = "application/vnd.quartermaster.activity-row+json"
)

func writeGoalJSON(w http.ResponseWriter, media string, v any) {
	w.Header().Set("Content-Type", media)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	w.Header().Add("Vary", "Accept")
	_ = json.NewEncoder(w).Encode(v)
}

// The ordinary canonical page still shows the full canonical string. Options
// are separate fields in the panel; omit only the issuance metadata line from
// its human-facing copy. This text never determines the target or choice.
func goalMarkedQuestionText(q NeedsMeQuestion) string {
	if !q.requiresPasskey() {
		return ""
	}
	meta := 1
	if len(q.Lines) > 1 && !tapPasskeyRevisionRE.MatchString(q.Lines[1]) && strings.HasPrefix(q.Lines[0], "CRITICAL:") {
		meta++
	}
	var lines []string
	for i, line := range q.Lines {
		if i == meta && tapPasskeyRevisionRE.MatchString(line) {
			continue
		}
		lines = append(lines, line)
	}
	if q.Class != "" {
		lines = append(lines, "Class: "+q.Class)
	}
	return strings.Join(lines, "\n")
}
func writeGoalForm(w http.ResponseWriter, task string, q NeedsMeQuestion) {
	type option struct {
		Number int    `json:"number"`
		Label  string `json:"label"`
	}
	var options []option
	for _, o := range q.Options {
		options = append(options, option{o.Number, o.Label})
	}
	writeGoalJSON(w, goalFormMedia, struct {
		Task     string   `json:"task"`
		Revision string   `json:"revision"`
		Text     string   `json:"text"`
		Options  []option `json:"options"`
		Max      int      `json:"max_chars"`
	}{task, q.Hash, goalMarkedQuestionText(q), options, tapMaxFreeTextRunes})
}
func goalStamp(t time.Time) string {
	if t.IsZero() {
		return "Time not recorded"
	}
	return t.UTC().Format("02 Jan 2006 · 15:04:05 UTC")
}

type goalRowMark struct {
	Kind       string `json:"kind"`
	Label      string `json:"label"`
	Time       string `json:"time"`
	Context    string `json:"context"`
	ReviewKind string `json:"review_kind,omitempty"`
	Revision   string `json:"revision,omitempty"`
}
type goalRowUpdate struct {
	Title     string        `json:"title"`
	State     string        `json:"state"`
	Blocker   string        `json:"blocker"`
	Milestone string        `json:"milestone"`
	Marks     []goalRowMark `json:"marks"`
}

func (e *cachedInboxBase) writeGoalRow(w http.ResponseWriter, r goalRequest, id string) {
	var row *goalRowUpdate
	var groups []string
	var closed bool
	switch r.Scope {
	case "all", "goals", "attention", "in-progress", "fleet":
		// A task can leave the current filter/page without closing. Report
		// closure independently so a retained Close draft can't outlive it.
		for _, b := range e.activity.beads {
			if b.ID == id {
				closed = b.Status == StatusClosed
				break
			}
		}
		page := makeGoalPage(r, e.activity.groupsFor(e.snap, r))
		for _, g := range page.Groups {
			for _, t := range g.Tasks {
				if id != t.ID {
					continue
				}
				groups = append(groups, g.ID)
				if row != nil {
					continue
				}
				row = &goalRowUpdate{Title: t.Title, State: t.State, Blocker: t.Blocker, Milestone: t.Milestone.Context, Marks: []goalRowMark{}}
				for _, m := range t.Marks {
					v := goalRowMark{Kind: m.Kind, Label: m.Label, Time: goalStamp(m.At), Context: m.Context}
					if m.Review != nil {
						v.ReviewKind = m.Review.Kind
						v.Revision = m.Review.Revision
					}
					row.Marks = append(row.Marks, v)
				}
			}
		}
	}
	writeGoalJSON(w, goalRowMedia, struct {
		Task            string         `json:"task"`
		Groups          []string       `json:"groups"`
		Row             *goalRowUpdate `json:"row"`
		Closed          bool           `json:"closed,omitempty"`
		ActiveQuestions int            `json:"active_questions"`
		AttentionTotal  int            `json:"attention_total"`
	}{id, groups, row, closed, e.snap.Counts.Questions, e.snap.Counts.Total()})
}
