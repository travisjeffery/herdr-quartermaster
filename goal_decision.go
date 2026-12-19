package main

import (
	"encoding/json"
	"net/http"
	"strings"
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
	if why := q.stopReason(); why != "" {
		lines = append(lines, "Stop line: "+why)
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
