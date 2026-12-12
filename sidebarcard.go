package main

import (
	"fmt"
	"strings"
)

// sidebarcard.go builds the two human-facing tokens of a Herdr agent card:
// sh_title (what the work is) and sh_state (where it stands, in plain
// words). They deliberately read only coarse thread facts — group, PR
// number and review decision, check counts — and never policy reasons,
// merge-blocker lists, verifier output or turn errors, so raw machinery
// text cannot leak onto a card. The detailed stateLine stays on the
// board, context and reports, where the full text belongs.

const (
	sidebarTitleMax = 44
	sidebarStateMax = 64
)

// sidebarTitle is the card's first row: a concise bead title plus the PR
// and repo when known, e.g. "Fix login redirect · web#128".
func sidebarTitle(t Thread) string {
	title := shortTitle(t.Bead.Title, sidebarTitleMax)
	if title == "" {
		title = t.Bead.ID
	}
	if suffix := prRepoSuffix(t); suffix != "" {
		// Reserve the suffix's room before truncating the combined
		// line, so a long repo name never pushes the PR number off
		// the end of the card.
		room := sidebarTitleMax + 24 - len([]rune(" · "+suffix)) - 1 // -1 for cardLine's ellipsis
		title = cardLine(title, max(room, 8)) + " · " + suffix
	}
	return cardLine(title, sidebarTitleMax+24)
}

// prRepoSuffix names the delivering PR as repo#number when the repo is
// known from the PR URL or the bead's repo label, else plain PR #number.
func prRepoSuffix(t Thread) string {
	repo := repoFromPRURL(cardPRURL(t))
	if repo == "" {
		repo = repoShortName(beadRepoLabel(t.Bead))
	}
	if pr := displayPR(t); pr != nil && pr.Number > 0 {
		if repo != "" {
			return fmt.Sprintf("%s#%d", repo, pr.Number)
		}
		return fmt.Sprintf("PR #%d", pr.Number)
	}
	return repo
}

// displayPR is the PR a card should name: the picked PR, or the first
// merged one once the pick is gone.
func displayPR(t Thread) *PR {
	if t.PR != nil {
		return t.PR
	}
	if len(t.Merged) > 0 {
		return &t.Merged[0]
	}
	return nil
}

func cardPRURL(t Thread) string {
	if pr := displayPR(t); pr != nil {
		return pr.URL
	}
	return ""
}

// repoFromPRURL extracts the repo segment of a forge PR URL
// (…/owner/repo/pull/123), "" when the shape is not recognised.
func repoFromPRURL(raw string) string {
	parts := strings.Split(strings.Trim(raw, "/ "), "/")
	for i, p := range parts {
		if (p == "pull" || p == "pulls" || p == "merge_requests") && i >= 1 {
			return repoShortName(parts[i-1])
		}
	}
	return ""
}

func beadRepoLabel(b Bead) string {
	for _, l := range b.Labels {
		if name, ok := strings.CutPrefix(l, repoLabel); ok {
			return strings.TrimSpace(name)
		}
	}
	return ""
}

// repoShortName drops any owner or path prefix, leaving the repo's own name.
func repoShortName(s string) string {
	s = strings.TrimSpace(strings.TrimSuffix(s, ".git"))
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// sidebarState is the card's second row: the thread's standing in plain
// English. Phrases stay within a small fixed vocabulary so card colour
// rules can key on the opening words.
func sidebarState(t Thread) string {
	state := t.derived()
	s := plainGroup(state.group())
	switch {
	case state.Command != "":
		s += " · run command"
	case state.ActiveTurn:
		s += " · asking"
	}
	if pr := t.PR; pr != nil && pr.State == "OPEN" && len(t.Checks.Failing) == 0 {
		switch {
		case pr.ReviewDecision == "CHANGES_REQUESTED":
			s += " · changes requested"
		case pr.ReviewDecision == "APPROVED":
			s += " · approved"
		case t.Checks.Pending > 0:
			s += " · checks running"
		}
	}
	return cardLine(s, sidebarStateMax)
}

func plainGroup(g Group) string {
	switch g {
	case GroupNeedsYou:
		return "needs you"
	case GroupMerged:
		return "merged"
	case GroupReady:
		return "ready to merge"
	case GroupReview:
		return "in review"
	case GroupRollingOut:
		return "rolling out"
	case GroupFailing:
		return "checks failing"
	case GroupIdle:
		return "idle"
	case GroupWorking:
		return "working"
	case GroupBlocked:
		return "blocked"
	default:
		return "no agent"
	}
}

// cardLine collapses whitespace and caps a card token at n runes, so a
// stray newline or over-long title can never break the sidebar layout.
func cardLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = strings.TrimRight(string(r[:n]), " ,:;·-") + "…"
	}
	return s
}
