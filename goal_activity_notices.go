package main

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type goalNotice struct {
	Label, Text, Task, Detail string
	At                        time.Time
	Count                     int
	Links                     []goalReviewLink
}
type goalReviewLink struct{ Label, Path string }

// Do not mint, retarget, refresh, or execute a capability. An extant link may
// only open its original same-origin confirmation path for this exact dialog.
func goalConfirmLinks(n DeskEventItem, secret []byte, now time.Time) []goalReviewLink {
	var links []goalReviewLink
	for _, l := range n.TapLinks {
		u, err := url.Parse(l.URL)
		if err != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || !strings.HasPrefix(u.Path, "/tap/") {
			continue
		}
		c, err := parseTapToken(secret, strings.TrimPrefix(u.Path, "/tap/"), now)
		if err != nil || c.Bead != n.Target || c.Hash != n.ExpectHash || c.Kind != tapKindPrompt || c.Choice != strconv.Itoa(l.Option) {
			continue
		}
		links = append(links, goalReviewLink{goalSnippet(l.Label), u.Path})
	}
	return links
}

func goalOperatorNotices(notices []DeskEventItem, inbox []InboxItem, secret []byte, now time.Time) []goalNotice {
	var out []goalNotice
	seen := map[string]bool{}
	// A Desk decision and its inbox source are two views of one notice. Prefer
	// the decision: its question can contain recovery instructions not present
	// in the inbox summary. Never deduplicate by prose or an empty source ID.
	add := func(v goalNotice, source string) {
		if source != "" {
			if seen[source] {
				return
			}
			seen[source] = true
		}
		out = append(out, v)
	}
	for _, n := range notices {
		if n.Kind != DeskDecisionNeeded {
			continue
		}
		v := goalNotice{Text: goalSnippet(n.Question), Task: n.Bead, At: n.At}
		var source string
		if n.Source != nil {
			source = n.Source.File
			if !n.Source.At.IsZero() {
				v.At = n.Source.At
			}
		}
		switch {
		case n.Source != nil && slices.Contains(deskAlertKinds, n.Source.Kind):
			v.Label = "Safety alert"
		case n.Target == layer2Target && n.Bead == "":
			v.Label = "Coordinator decision"
			if layer2HashRE.MatchString(n.ExpectHash) {
				v.Detail = "Decision " + n.ExpectHash + " · inspect current options with quartermaster tap links " + layer2Target
				v.Links = goalConfirmLinks(n, secret, now)
			}
		case n.Bead == "":
			v.Label = "Operator notice"
			if n.Source != nil {
				if n.Source.Kind == EventCoordinatorExecDown {
					v.Label = "Coordinator outage"
				}
				if summary := goalSnippet(n.Summary); summary != "" {
					v.Text = summary
				}
				question := redactDeskFullText(rpcViewSafe(n.Question))
				if question != v.Text {
					v.Detail = question
				}
			}
		default:
			continue
		}
		add(v, source)
	}
	for _, n := range inbox {
		var label string
		switch {
		case slices.Contains(deskAlertKinds, n.Kind):
			label = "Safety alert"
		case n.Kind == EventCoordinatorExecDown && n.Bead == "":
			label = "Coordinator outage"
		default:
			continue
		}
		add(goalNotice{Label: label, Text: goalSnippet(n.Summary), Task: n.Bead, At: n.At}, n.File)
	}
	return dedupeGoalNotices(out)
}

// dedupeGoalNotices collapses repeats of the same safety alert (same task
// and text — for example a lease-expiry alert re-raised every tick) to the
// latest occurrence, counting how many it replaced. Decisions and outages
// keep their source identity: identical prose from distinct sources stays
// distinct. First-seen order stays.
func dedupeGoalNotices(in []goalNotice) []goalNotice {
	var out []goalNotice
	byKey := map[string]int{}
	for _, n := range in {
		n.Count = 1
		if n.Label != "Safety alert" {
			out = append(out, n)
			continue
		}
		key := n.Label + "\x00" + n.Task + "\x00" + n.Text
		if i, ok := byKey[key]; ok {
			out[i].Count++
			if n.At.After(out[i].At) {
				count := out[i].Count
				out[i] = n
				out[i].Count = count
			}
			continue
		}
		byKey[key] = len(out)
		out = append(out, n)
	}
	return out
}
