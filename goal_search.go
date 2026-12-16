package main

import (
	_ "embed"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

//go:embed web/inbox/goal_search.html
var goalSearchHTML string

//go:embed web/inbox/goal_search.css
var goalSearchCSS string

//go:embed web/inbox/goal_search.js
var goalSearchJS string

type goalFind struct {
	Enabled, Attention          bool
	Query, State, Goal, Problem string
}

var findStates = []string{StatusOpen, StatusInProgress, StatusNeedsMe, StatusBlocked, StatusClosed}

func parseGoalFind(v url.Values, origins []string) goalFind {
	f := goalFind{
		Enabled:   v.Get("find") == "1" || v.Has("q") || v.Has("state") || v.Has("goal") || v.Has("attention"),
		Attention: v.Get("attention") == "1", State: v.Get("state"), Goal: v.Get("goal"),
	}
	if !f.Enabled {
		return f
	}
	f.Query, f.Problem = findQuery(strings.TrimSpace(v.Get("q")), origins)
	if f.State != "" && !slices.Contains(findStates, f.State) {
		f.State = ""
		f.Problem = "Unknown state filter."
	}
	switch f.Goal {
	case "", "ungrouped", "standalone":
	default:
		id, ok := strings.CutPrefix(f.Goal, "id:")
		if !ok || id == "" || utf8.RuneCountInString(id) > 128 || strings.Contains(id, "/tap/") || redactDeskFullText(id) != id {
			f.Goal = ""
			f.Problem = "Unknown goal filter."
		}
	}
	return f
}

func findQuery(q string, origins []string) (string, string) {
	if len(q) > 2048 {
		return "", "Search text is too long."
	}
	if strings.HasPrefix(q, "/") || strings.Contains(q, "://") {
		if path := findLocalPath(q, origins); path != "" {
			return path, ""
		}
		return "", "Not a local Desk task URL. Use a task ID, visible label, or /desk/tasks/ link."
	}
	if utf8.RuneCountInString(q) > 256 {
		return "", "Search text is too long."
	}
	if strings.Contains(q, "/tap/") || redactDeskFullText(q) != q || rpcViewSafe(q) != q {
		return "", "Search accepts task references and visible labels, not action links or credentials."
	}
	return q, ""
}

// Only the configured listener can identify a local origin. Do not trust
// Host, follow a link, or carry its query/fragment into navigation.
func findLocalPath(raw string, origins []string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" || u.RawPath != "" || strings.HasPrefix(raw, "//") {
		return ""
	}
	if u.Host != "" || u.Scheme != "" {
		origin, ok := tapURLOrigin(u)
		if !ok || !slices.Contains(origins, origin) {
			return ""
		}
	}
	id, ok := strings.CutPrefix(u.Path, "/desk/tasks/")
	if !ok || deskTaskPath(id) != u.Path {
		return ""
	}
	return u.Path
}

func (r goalRequest) findParams() url.Values {
	v := url.Values{"find": {"1"}}
	if r.Find.Query != "" {
		v.Set("q", r.Find.Query)
	}
	if r.Find.State != "" {
		v.Set("state", r.Find.State)
	}
	if r.Find.Goal != "" {
		v.Set("goal", r.Find.Goal)
	}
	if r.Find.Attention {
		v.Set("attention", "1")
	}
	if r.Order != "updated-desc" && r.Order != "" {
		v.Set("order", r.Order)
	}
	if r.Page > 1 {
		v.Set("page", strconv.Itoa(r.Page))
	}
	return v
}

func (r goalRequest) findURL(page int) string {
	r.Page = page
	return "/desk?" + r.findParams().Encode() + "#activity"
}

func (r goalRequest) findDetail(id string) string {
	if path := deskTaskPath(id); path != "" {
		return path + "?" + r.findParams().Encode()
	}
	return ""
}

func (r goalRequest) clearFilters() string {
	r.Find.State = ""
	r.Find.Goal = ""
	r.Find.Attention = false
	return r.findURL(1)
}
