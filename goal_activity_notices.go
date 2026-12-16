package main

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type goalNotice struct {
	Label, Text, Task, Target string
	At                        time.Time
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
	for _, n := range notices {
		if n.Kind != DeskDecisionNeeded {
			continue
		}
		switch {
		case n.Source != nil && slices.Contains(deskAlertKinds, n.Source.Kind):
			seen[n.Source.File] = true
			out = append(out, goalNotice{Label: "Safety alert", Text: goalSnippet(n.Question), Task: n.Bead, At: n.Source.At})
		case n.Target == layer2Target && n.Bead == "":
			v := goalNotice{Label: "Coordinator decision", Text: goalSnippet(n.Question), At: n.At}
			if layer2HashRE.MatchString(n.ExpectHash) {
				v.Target = "Decision " + n.ExpectHash + " · inspect current options with quartermaster tap links " + layer2Target
				v.Links = goalConfirmLinks(n, secret, now)
			}
			out = append(out, v)
		case n.Bead == "" && n.Source == nil:
			out = append(out, goalNotice{Label: "Operator notice", Text: goalSnippet(n.Question), At: n.At})
		}
	}
	for _, n := range inbox {
		if !seen[n.File] && slices.Contains(deskAlertKinds, n.Kind) {
			out = append(out, goalNotice{Label: "Safety alert", Text: goalSnippet(n.Summary), Task: n.Bead, At: n.At})
		}
	}
	return out
}
