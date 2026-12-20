package main

import (
	"fmt"
	"strings"
	"time"
)

// sidebarcard.go builds the two human-facing tokens of a Herdr agent card:
// sh_title (what the work is) and sh_state (where it stands, in plain
// words). They deliberately read only coarse thread facts — group, PR
// number and review decision, check counts, child progress, age, and a
// conservative stale hint — and never policy reasons, merge-blocker lists,
// verifier output or turn errors, so raw machinery text cannot leak onto a
// card. The detailed stateLine stays on the board, context and reports,
// where the full text belongs.

const (
	sidebarTitleMax = 44
	sidebarStateMax = 64

	// sidebarStaleReview is how long an open PR waiting in review may sit
	// without task updates or recent PR review/check activity before the
	// sidebar adds the conservative "stale?" triage hint.
	sidebarStaleReview = staleBlocked
)

// sidebarTitle is the card's first row: a concise task title plus the PR
// and repo when known, e.g. "Fix login redirect · web#128".
func sidebarTitle(t Thread) string {
	title := shortTitle(t.Task.Title, sidebarTitleMax)
	if title == "" {
		title = t.Task.ID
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
// known from the PR URL or the task's repo label, else plain PR #number.
func prRepoSuffix(t Thread) string {
	repo := repoFromPRURL(cardPRURL(t))
	if repo == "" {
		repo = repoShortName(taskRepoLabel(t.Task))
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

func taskRepoLabel(b Task) string {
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
// English, enriched with concise child progress, age, and a conservative
// stale hint. Phrases stay within a small fixed vocabulary so card colour
// rules can key on the opening words.
func sidebarState(t Thread) string {
	return sidebarStateAt(t, time.Now())
}

// sidebarStateAt formats the card's second row relative to now, so callers
// and tests can evaluate age and staleness deterministically.
func sidebarStateAt(t Thread, now time.Time) string {
	state := t.derived()
	if t.quotaLine != "" {
		return shortTitle(t.quotaLine, sidebarStateMax)
	}
	parts := []sidebarPart{
		{text: plainGroup(state.group()), priority: 100},
	}
	switch {
	case state.Command != "":
		parts = append(parts, sidebarPart{text: "run command", priority: 90})
	case state.ActiveTurn:
		parts = append(parts, sidebarPart{text: "asking", priority: 90})
	}
	if pr := t.PR; pr != nil && pr.State == "OPEN" && len(t.Checks.Failing) == 0 {
		switch {
		case pr.ReviewDecision == "CHANGES_REQUESTED":
			parts = append(parts, sidebarPart{text: "changes requested", priority: 70})
		case pr.ReviewDecision == "APPROVED":
			parts = append(parts, sidebarPart{text: "approved", priority: 70})
		case t.Checks.Pending > 0:
			parts = append(parts, sidebarPart{text: "checks running", priority: 70})
		}
	}
	if progress := sidebarChildProgress(t); progress != "" {
		parts = append(parts, sidebarPart{text: progress, priority: 60})
	}
	if ageStr := sidebarAge(state.UpdatedAt, now); ageStr != "" {
		parts = append(parts, sidebarPart{text: ageStr, priority: 50})
	}
	if sidebarStale(t, state, now) {
		parts = append(parts, sidebarPart{text: "stale?", priority: 80})
	}
	return joinSidebarParts(parts, sidebarStateMax)
}

type sidebarPart struct {
	text     string
	priority int
}

// joinSidebarParts joins non-empty parts with " · " and fits within maxRunes
// by dropping the lowest-priority optional parts (never the opening phrase)
// instead of slicing a token mid-word.
func joinSidebarParts(parts []sidebarPart, maxRunes int) string {
	kept := make([]sidebarPart, 0, len(parts))
	for _, p := range parts {
		if p.text != "" {
			kept = append(kept, p)
		}
	}
	join := func(ps []sidebarPart) string {
		texts := make([]string, len(ps))
		for i, p := range ps {
			texts[i] = p.text
		}
		return strings.Join(texts, " · ")
	}
	s := join(kept)
	for len([]rune(s)) > maxRunes && len(kept) > 1 {
		drop := -1
		for i := 1; i < len(kept); i++ {
			if drop < 0 || kept[i].priority < kept[drop].priority {
				drop = i
			}
		}
		if drop < 0 {
			break
		}
		kept = append(kept[:drop], kept[drop+1:]...)
		s = join(kept)
	}
	return cardLine(s, maxRunes)
}

// sidebarChildProgress returns concise child-task progress ("done/total" when
// closed or total counts are populated, or "N task(s)" when only open child
// counts are known), and "" when no children are present.
func sidebarChildProgress(t Thread) string {
	open := max(0, t.OpenChildren)
	closed := max(0, t.ClosedChildren)
	total := max(0, t.TotalChildren)
	if closed == 0 && total == 0 {
		if open == 0 {
			return ""
		}
		if open == 1 {
			return "1 task"
		}
		return fmt.Sprintf("%d tasks", open)
	}
	if total < open+closed {
		total = open + closed
	}
	done := closed
	if closed == 0 {
		done = max(0, total-open)
	}
	if done > total {
		done = total
	}
	return fmt.Sprintf("%d/%d", done, total)
}

// sidebarAge returns a compact age ("15m", "2h", "8d") relative to now,
// omitting zero timestamps, negative skew, and sub-minute updates.
func sidebarAge(updatedAt, now time.Time) string {
	if updatedAt.IsZero() || now.IsZero() {
		return ""
	}
	if now.Sub(updatedAt) < time.Minute {
		return ""
	}
	return age(updatedAt, now)
}

func sidebarStaleEligible(t Thread, state ThreadState) bool {
	if t.Task.HasLabel(LabelStaleRejected) {
		return false
	}
	switch state.Kind {
	case ThreadWorking, ThreadQueued, ThreadMerged:
		return false
	}
	return !hasActiveDeliveryWork(t)
}

// sidebarStale reports whether a thread warrants the conservative "stale?"
// triage hint on its sidebar card. Active working threads, freshly updated
// PRs, running checks/workflows, merged/rolling-out threads, queued tasks,
// and tasks marked stale-rejected are never flagged.
func sidebarStale(t Thread, state ThreadState, now time.Time) bool {
	if !sidebarStaleEligible(t, state) {
		return false
	}
	if t.LikelyStale {
		return true
	}
	if state.UpdatedAt.IsZero() || now.IsZero() {
		return false
	}
	elapsed := now.Sub(state.UpdatedAt)
	if elapsed <= 0 {
		return false
	}
	switch state.Kind {
	case ThreadIdle, ThreadNoAgent, ThreadWaiting:
		return elapsed > staleInProgress
	case ThreadBlocked:
		return elapsed > staleBlocked
	case ThreadDelivering:
		return state.Gate == GateReview && elapsed > sidebarStaleReview && !prRecentActivity(t.PR, now, sidebarStaleReview)
	default:
		return false
	}
}

func hasActiveDeliveryWork(t Thread) bool {
	if t.PR != nil && t.PR.State == "OPEN" && (t.Checks.Pending > 0 || t.Checks.IgnoredPending > 0) {
		return true
	}
	for _, r := range t.Runs {
		if r.Status != "" && r.Status != "completed" {
			return true
		}
	}
	return false
}

func prRecentActivity(pr *PR, now time.Time, window time.Duration) bool {
	if pr == nil || now.IsZero() {
		return false
	}
	if hasRecentReview(pr.Reviews, now, window) {
		return true
	}
	if pr.Gate != nil && hasRecentReview(pr.Gate.Reviews, now, window) {
		return true
	}
	return hasRecentCheck(pr.Checks, now, window)
}

func hasRecentReview(reviews []Review, now time.Time, window time.Duration) bool {
	for _, r := range reviews {
		if !r.SubmittedAt.IsZero() && now.Sub(r.SubmittedAt) <= window {
			return true
		}
	}
	return false
}

func hasRecentCheck(checks []Check, now time.Time, window time.Duration) bool {
	for _, c := range checks {
		for _, raw := range []string{c.CompletedAt, c.StartedAt} {
			if ts, ok := parseCheckTimestamp(raw); ok && now.Sub(ts) <= window {
				return true
			}
		}
	}
	return false
}

func parseCheckTimestamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, raw)
	return ts, err == nil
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
