package main

import (
	"cmp"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Shared read-only visibility helpers for quartermaster board and the /inbox
// Web UI: compact ages, child completion progress, lifecycle stages, Needs You
// priority+freshness ordering, and stale/triage classification.
//
// All helpers are pure and accept now explicitly for hermetic testing.

const (
	// Lifecycle stages for in-progress items without child tasks.
	StageCoding  = "coding"
	StageCI      = "CI"
	StageReview  = "review"
	StageReady   = "ready"
	StageFailing = "failing"
	StageRollout = "rollout"
	StageMerged  = "merged"

	// Stale / Triage recommendation signals.
	TriageSignalClose      = "close?"
	TriageSignalPrioritize = "prioritize"

	// defaultProgressBarWidth is the terminal cell width of the child progress bar.
	defaultProgressBarWidth = 5

	// sectionStaleTriage is the board section group for the Stale / Triage view.
	sectionStaleTriage Group = sectionBacklog + 1
)

// BeadAges summarizes waiting/idle and open ages for a bead.
type BeadAges struct {
	Waiting      string `json:"waiting,omitempty"`
	Open         string `json:"open,omitempty"`
	WaitingDays  int    `json:"waiting_days,omitempty"`
	OpenDays     int    `json:"open_days,omitempty"`
	WaitingHours int    `json:"waiting_hours,omitempty"`
}

// ChildProgress tracks completion across direct child beads of a parent bead.
// WidthBucket is quantized to multiples of 10 (0..100) so the Web UI can render
// progress bars via static CSS classes without inline style attributes.
type ChildProgress struct {
	Done        int    `json:"done"`
	Total       int    `json:"total"`
	Open        int    `json:"open,omitempty"`
	Percent     int    `json:"percent"`
	WidthBucket int    `json:"width_bucket"`
	Label       string `json:"label,omitempty"`
	Bar         string `json:"bar,omitempty"`
}

// StaleTriageItem describes a non-closed bead open or waiting longer than the
// stale threshold (default 7 days) together with an evidence-backed triage signal.
type StaleTriageItem struct {
	Bead      Bead
	Thread    Thread
	Group     Group
	Signal    string
	Reason    string
	Age       string
	OpenAge   string
	AgeDays   int
	StaleDur  time.Duration
	UpdatedAt time.Time
	CreatedAt time.Time
}

// formatVisibilityAge renders a compact human-readable duration such as
// "45s", "15m", "2h", or "8d". Zero timestamps return ""; future timestamps
// clamp cleanly to "0s".
func formatVisibilityAge(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	if d <= 0 {
		return "0s"
	}
	switch {
	case d < time.Minute:
		return strconv.Itoa(int(d/time.Second)) + "s"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	case d < 24*time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	default:
		return strconv.Itoa(int(d/(24*time.Hour))) + "d"
	}
}

// effectiveBeadTime returns the bead's UpdatedAt when set, falling back to CreatedAt.
func effectiveBeadTime(b Bead) time.Time {
	if !b.UpdatedAt.IsZero() {
		return b.UpdatedAt
	}
	return b.CreatedAt
}

// nonNegDuration returns max(0, now.Sub(t)) or 0 when t is zero.
func nonNegDuration(t, now time.Time) time.Duration {
	if t.IsZero() {
		return 0
	}
	d := now.Sub(t)
	if d < 0 {
		return 0
	}
	return d
}

// computeBeadAges computes compact waiting/idle and open ages for b as of now.
func computeBeadAges(b Bead, now time.Time) BeadAges {
	waitTS := effectiveBeadTime(b)
	waitDur := nonNegDuration(waitTS, now)
	openDur := nonNegDuration(b.CreatedAt, now)
	return BeadAges{
		Waiting:      formatVisibilityAge(waitTS, now),
		Open:         formatVisibilityAge(b.CreatedAt, now),
		WaitingDays:  int(waitDur / (24 * time.Hour)),
		OpenDays:     int(openDur / (24 * time.Hour)),
		WaitingHours: int(waitDur / time.Hour),
	}
}

// staleTriageThreshold returns the stale/triage cutoff duration (default 7d,
// matching staleAge). Callers may pass an explicit override to
// collectStaleTriageWithThreshold or classifyStaleTriageItem.
func staleTriageThreshold(override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	return staleAge
}

var defaultProgressBars5 = [6]string{
	"░░░░░",
	"█░░░░",
	"██░░░",
	"███░░",
	"████░",
	"█████",
}

// formatProgressBar renders a compact Unicode bar (width cells) for terminal display.
// Returns "" when total <= 0. Non-zero partial progress always shows at least
// one filled cell and incomplete progress never renders as 100% full.
func formatProgressBar(done, total, width int) string {
	if total <= 0 || width <= 0 {
		return ""
	}
	if done < 0 {
		done = 0
	}
	if done > total {
		done = total
	}
	var filled int
	switch {
	case done == 0:
		filled = 0
	case done == total:
		filled = width
	default:
		filled = (done * width) / total
		if filled < 1 {
			filled = 1
		}
		if filled >= width {
			filled = width - 1
		}
	}
	if width == 5 && filled >= 0 && filled <= 5 {
		return defaultProgressBars5[filled]
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

// progressWidthBucket returns a CSS width bucket in {0,10,20,...,100} so the
// Web UI can style progress bars purely with static classes (zero inline style).
func progressWidthBucket(done, total int) int {
	if total <= 0 || done <= 0 {
		return 0
	}
	if done >= total {
		return 100
	}
	pct := (done * 100) / total
	bucket := ((pct + 5) / 10) * 10
	if bucket < 10 {
		return 10
	}
	if bucket > 90 {
		return 90
	}
	return bucket
}

// mergeBeadSets deduplicates beads across slices by ID, preserving parent/dependency
// links and preferring the freshest or closed status on ties.
func mergeBeadSets(sets ...[]Bead) map[string]Bead {
	merged := make(map[string]Bead)
	for _, list := range sets {
		for _, b := range list {
			if b.ID == "" {
				continue
			}
			prev, exists := merged[b.ID]
			if !exists {
				merged[b.ID] = b
				continue
			}
			merged[b.ID] = mergeBeadEntry(prev, b)
		}
	}
	return merged
}

// dedupeBeads merges one or more bead slices into a deduplicated slice in
// deterministic first-seen ID order so overlapping active/nonClosed inputs
// never double-count open children or stale candidates.
func dedupeBeads(sets ...[]Bead) []Bead {
	if len(sets) == 1 {
		list := sets[0]
		if len(list) == 0 {
			return nil
		}
		seen := make(map[string]struct{}, len(list))
		clean := true
		for i := range list {
			id := list[i].ID
			if id == "" {
				clean = false
				break
			}
			if _, dup := seen[id]; dup {
				clean = false
				break
			}
			seen[id] = struct{}{}
		}
		if clean {
			return list
		}
	}
	merged := mergeBeadSets(sets...)
	if len(merged) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(merged))
	out := make([]Bead, 0, len(merged))
	for _, list := range sets {
		for _, b := range list {
			if b.ID == "" || seen[b.ID] {
				continue
			}
			seen[b.ID] = true
			out = append(out, merged[b.ID])
		}
	}
	return out
}

func mergeBeadEntry(a, b Bead) Bead {
	aAt := beadRecency(a)
	bAt := beadRecency(b)
	pick, other := a, b
	if bAt.After(aAt) || (bAt.Equal(aAt) && b.Status == StatusClosed && a.Status != StatusClosed) {
		pick, other = b, a
	}
	if pick.Parent == "" && other.Parent != "" {
		pick.Parent = other.Parent
	}
	if len(pick.Dependencies) == 0 && len(other.Dependencies) > 0 {
		pick.Dependencies = other.Dependencies
	}
	return pick
}

func beadRecency(b Bead) time.Time {
	best := b.UpdatedAt
	if b.ClosedAt.After(best) {
		best = b.ClosedAt
	}
	if best.IsZero() {
		return b.CreatedAt
	}
	return best
}

// computeChildProgress counts closed and total direct children per parent bead
// across one or more bead slices (deduplicated by child bead ID).
func computeChildProgress(sets ...[]Bead) map[string]ChildProgress {
	return computeChildProgressForParents(nil, sets...)
}

// computeChildProgressForParents counts closed and total direct children per
// parent bead across one or more bead slices without copying full Bead structs.
// When wantParents is non-nil, parents outside wantParents are skipped while
// preserving exact mergeBeadSets semantics when cross-slice metadata diverges.
func computeChildProgressForParents(wantParents map[string]bool, sets ...[]Bead) map[string]ChildProgress {
	type childInfo struct {
		closed     bool
		recency    time.Time
		parent     string
		hasDeps    bool
		depParents []string
	}
	hasWantedParent := func(b *Bead) bool {
		if wantParents == nil {
			if b.Parent != "" && b.Parent != b.ID {
				return true
			}
			for _, d := range b.Dependencies {
				if d.Type == "parent-child" && d.DependsOn != "" && d.DependsOn != b.ID {
					return true
				}
			}
			return false
		}
		if b.Parent != "" && b.Parent != b.ID && wantParents[b.Parent] {
			return true
		}
		for _, d := range b.Dependencies {
			if d.Type == "parent-child" && d.DependsOn != "" && d.DependsOn != b.ID && wantParents[d.DependsOn] {
				return true
			}
		}
		return false
	}
	extractDepParents := func(b *Bead) []string {
		if len(b.Dependencies) == 0 {
			return nil
		}
		var deps []string
		for _, d := range b.Dependencies {
			if d.Type == "parent-child" && d.DependsOn != "" && d.DependsOn != b.ID {
				if !slices.Contains(deps, d.DependsOn) {
					deps = append(deps, d.DependsOn)
				}
			}
		}
		return deps
	}

	// Pass 1: identify every bead ID that references a wanted parent in ANY
	// slice so earlier slices lacking that parent are never dropped before
	// merging across slices (exact mergeBeadSets equivalence).
	var candidates map[string]struct{}
	for _, list := range sets {
		for i := range list {
			b := &list[i]
			if b.ID == "" || !hasWantedParent(b) {
				continue
			}
			if candidates == nil {
				candidates = make(map[string]struct{}, 64)
			}
			candidates[b.ID] = struct{}{}
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	// Pass 2: merge all occurrences of candidate IDs across all slices using
	// the exact same recency, status, Parent, and Dependencies rules as
	// mergeBeadEntry.
	seen := make(map[string]childInfo, len(candidates))
	for _, list := range sets {
		for i := range list {
			b := &list[i]
			if _, ok := candidates[b.ID]; !ok {
				continue
			}
			cur := childInfo{
				closed:     b.Status == StatusClosed,
				recency:    beadRecency(*b),
				parent:     b.Parent,
				hasDeps:    len(b.Dependencies) > 0,
				depParents: extractDepParents(b),
			}
			prev, exists := seen[b.ID]
			if !exists {
				seen[b.ID] = cur
				continue
			}
			pick, other := prev, cur
			if cur.recency.After(prev.recency) || (cur.recency.Equal(prev.recency) && cur.closed && !prev.closed) {
				pick, other = cur, prev
			}
			if pick.parent == "" && other.parent != "" {
				pick.parent = other.parent
			}
			if !pick.hasDeps && other.hasDeps {
				pick.hasDeps = true
				pick.depParents = other.depParents
			}
			seen[b.ID] = pick
		}
	}
	type tally struct {
		done  int
		open  int
		total int
	}
	tallies := make(map[string]*tally, 64)
	addTally := func(parentID, childID string, closed bool) {
		if parentID == "" || parentID == childID {
			return
		}
		if wantParents != nil && !wantParents[parentID] {
			return
		}
		t := tallies[parentID]
		if t == nil {
			t = &tally{}
			tallies[parentID] = t
		}
		t.total++
		if closed {
			t.done++
		} else {
			t.open++
		}
	}
	for id, info := range seen {
		addTally(info.parent, id, info.closed)
		for _, ep := range info.depParents {
			if ep != info.parent {
				addTally(ep, id, info.closed)
			}
		}
	}
	if len(tallies) == 0 {
		return nil
	}
	out := make(map[string]ChildProgress, len(tallies))
	for parentID, t := range tallies {
		if t.total <= 0 {
			continue
		}
		pct := (t.done * 100) / t.total
		out[parentID] = ChildProgress{
			Done:        t.done,
			Total:       t.total,
			Open:        t.open,
			Percent:     pct,
			WidthBucket: progressWidthBucket(t.done, t.total),
			Label:       strconv.Itoa(t.done) + "/" + strconv.Itoa(t.total),
			Bar:         formatProgressBar(t.done, t.total, defaultProgressBarWidth),
		}
	}
	return out
}

func visibilityHasActiveRun(runs []Run) bool {
	for _, r := range runs {
		if r.Status != "" && r.Status != "completed" {
			return true
		}
	}
	return false
}

// lifecycleStage returns a crisp lifecycle stage badge for an in-progress thread
// when it has no child tasks: coding, CI, review, ready, failing, rollout, or merged.
func lifecycleStage(th Thread) string {
	if th.Bead.Status != StatusInProgress {
		return ""
	}
	ds := th.derived()
	switch {
	case ds.group() == GroupRollingOut:
		return StageRollout
	case ds.Gate == GateFailing || (th.PR != nil && th.PR.State == "OPEN" && len(th.Checks.Failing) > 0):
		return StageFailing
	case ds.Gate == GateReady:
		return StageReady
	case ds.RollingOut || visibilityHasActiveRun(th.Runs):
		return StageRollout
	case th.PR != nil && th.PR.State == "OPEN" && th.Checks.Pending > 0:
		return StageCI
	case ds.Gate == GateReview:
		return StageReview
	case th.PR != nil && th.PR.State == "OPEN" && !th.PR.IsDraft && (th.Agent == nil || th.Agent.Status != "working"):
		return StageReview
	case ds.Kind == ThreadMerged:
		return StageMerged
	default:
		return StageCoding
	}
}

// stageBadgeTone maps a lifecycle stage to a Web UI CSS tone class.
func stageBadgeTone(stage string) string {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case "coding", "ci":
		return "med"
	case "review":
		return "warn"
	case "rollout":
		return "high"
	case "ready", "merged":
		return "ok"
	case "failing":
		return "crit"
	default:
		return ""
	}
}

// triageSignalTone maps a stale/triage signal to a Web UI CSS tone class.
func triageSignalTone(signal string) string {
	switch strings.TrimSpace(signal) {
	case TriageSignalClose:
		return "warn"
	case TriageSignalPrioritize:
		return "high"
	default:
		return ""
	}
}

// needsYouSortKey orders Needs You items by criticality, priority (P0..P4),
// freshness (newest active timestamp first), impact class (descending), and ID.
type needsYouSortKey struct {
	Critical bool
	Priority int
	At       time.Time
	Class    int // -1 when unset
	ID       string
}

func normalizePriority(p int) int {
	if p < 0 {
		return 99
	}
	return p
}

func compareNeedsYouKeys(a, b needsYouSortKey) int {
	if a.Critical != b.Critical {
		if a.Critical {
			return -1
		}
		return 1
	}
	pa, pb := normalizePriority(a.Priority), normalizePriority(b.Priority)
	if pa != pb {
		return cmp.Compare(pa, pb)
	}
	if !a.At.Equal(b.At) {
		if a.At.IsZero() {
			return 1
		}
		if b.At.IsZero() {
			return -1
		}
		if a.At.After(b.At) {
			return -1
		}
		return 1
	}
	if a.Class != b.Class {
		return cmp.Compare(b.Class, a.Class)
	}
	return cmp.Compare(a.ID, b.ID)
}

func needsYouBoardRowKey(r boardRow) needsYouSortKey {
	crit := (r.agent != nil && r.agent.Status == "blocked") || extractNoteCritical(r.bead.Notes)
	_, cn := extractNoteClass(r.bead.Notes)
	return needsYouSortKey{
		Critical: crit,
		Priority: r.bead.Priority,
		At:       effectiveBeadTime(r.bead),
		Class:    cn,
		ID:       r.bead.ID,
	}
}

// sortNeedsYouBoardRows sorts Needs You rows by priority + freshness with
// deterministic tie-breakers.
func sortNeedsYouBoardRows(rows []boardRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		return compareNeedsYouKeys(needsYouBoardRowKey(rows[i]), needsYouBoardRowKey(rows[j])) < 0
	})
}

// formatBoardInProgressLine enriches an in-progress board row's status line
// with either child progress ("2/4 ██░░░") or a crisp lifecycle stage badge
// ("[coding]", "[CI]", "[review]", "[rollout]", "[ready]", "[failing]").
func formatBoardInProgressLine(baseLine string, prog *ChildProgress, stage string) string {
	base := strings.TrimSpace(baseLine)
	if prog != nil && prog.Total > 0 {
		prefix := prog.Label + " " + prog.Bar
		if base == "" {
			return prefix
		}
		return prefix + " · " + base
	}
	if stage == "" {
		return base
	}
	badge := "[" + stage + "]"
	switch stage {
	case StageReview:
		if rest, ok := strings.CutPrefix(base, "review"); ok {
			return badge + rest
		}
	case StageRollout:
		if rest, ok := strings.CutPrefix(base, "rolling out"); ok {
			return badge + rest
		}
	case StageReady:
		if rest, ok := strings.CutPrefix(base, "ready to merge"); ok {
			return badge + rest
		}
	case StageFailing:
		if rest, ok := strings.CutPrefix(base, "checks failing"); ok {
			return badge + rest
		}
	case StageMerged:
		if rest, ok := strings.CutPrefix(base, "merged"); ok {
			return badge + rest
		}
	}
	if base == "" {
		return badge
	}
	return badge + " " + base
}

func verifyLineIsStaleVerdict(beadID, raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if rest, ok := strings.CutPrefix(s, "- "); ok {
		s = strings.TrimSpace(rest)
		if beadID != "" {
			if afterID, ok := strings.CutPrefix(s, beadID); ok && len(afterID) > 0 && afterID[0] == ' ' {
				s = strings.TrimSpace(afterID)
			}
		}
	}
	low := strings.ToLower(s)
	return strings.HasPrefix(low, "close:") || strings.HasPrefix(low, "flag:")
}

func hasLikelyStaleEvidence(b Bead, st TickerState, inbox []InboxItem) bool {
	return hasLikelyStaleEvidenceSet(b, st, inbox, nil)
}

func hasLikelyStaleEvidenceSet(b Bead, st TickerState, inbox []InboxItem, likelyStaleSet map[string]bool) bool {
	if b.HasLabel(LabelStaleRejected) {
		return false
	}
	rejCount := rejections(b)
	mark, hasMark := st.Verified[b.ID]
	if hasMark {
		// A newer rejection note since the last verify pass suppresses the prior verdict.
		if rejCount > mark.RejectedN {
			return false
		}
		if verifyLineIsStaleVerdict(b.ID, mark.Acted) || verifyLineIsStaleVerdict(b.ID, mark.Line) {
			return true
		}
	} else if rejCount > 0 {
		// Rejection note present with no subsequent verify pass recording unrejected evidence.
		return false
	}
	if likelyStaleSet != nil {
		return likelyStaleSet[b.ID]
	}
	for _, it := range inbox {
		if it.Bead == b.ID && it.Kind == EventLikelyStale {
			return true
		}
	}
	return false
}

func hasFinishedNoteEvidence(notes string) (string, bool) {
	if strings.TrimSpace(notes) == "" {
		return "", false
	}
	var lines []string
	for _, raw := range strings.Split(notes, "\n") {
		l := strings.TrimSpace(raw)
		if l == "" || isClassLine(l) {
			continue
		}
		lines = append(lines, l)
	}
	if len(lines) == 0 {
		return "", false
	}
	start := max(0, len(lines)-3)
	tail := lines[start:]
	joined := strings.ToLower(strings.Join(tail, "\n"))
	for _, guard := range []string{
		"keep open",
		"not done",
		"remaining",
		"follow-up",
		"follow up",
		"likely_stale rejected",
		"likely_stale flag rejected",
		"still waiting",
		"still needed",
	} {
		if strings.Contains(joined, guard) {
			return "", false
		}
	}
	for _, sig := range []struct {
		needle string
		reason string
	}{
		{"superseded", "superseded"},
		{"duplicate of", "duplicate"},
		{"already closed", "already closed"},
		{"already merged", "merged in notes"},
		{"merged and verified", "merged in notes"},
		{"already done", "finished in notes"},
		{"no longer needed", "no longer needed"},
		{"work complete", "finished in notes"},
	} {
		if strings.Contains(joined, sig.needle) {
			return sig.reason, true
		}
	}
	return "", false
}

func beadStaleDuration(b Bead, now time.Time) (staleDur time.Duration, displayTS time.Time) {
	waitTS := effectiveBeadTime(b)
	staleDur = nonNegDuration(waitTS, now)
	displayTS = waitTS
	if b.Status == StatusOpen {
		openDur := nonNegDuration(b.CreatedAt, now)
		if openDur > staleDur {
			staleDur = openDur
			displayTS = b.CreatedAt
		}
	}
	return staleDur, displayTS
}

// classifyStaleTriageItem evaluates whether a single non-closed thread is open
// or waiting longer than threshold, emitting either "close?" or "prioritize"
// with a concise evidence-backed reason.
func classifyStaleTriageItem(th Thread, st TickerState, inbox []InboxItem, prog *ChildProgress, now time.Time, threshold time.Duration) (StaleTriageItem, bool) {
	return classifyStaleTriageItemFast(th, st, inbox, nil, prog, now, threshold)
}

func classifyStaleTriageItemFast(th Thread, st TickerState, inbox []InboxItem, likelyStaleSet map[string]bool, prog *ChildProgress, now time.Time, threshold time.Duration) (StaleTriageItem, bool) {
	b := th.Bead
	if b.ID == "" || b.ID == layer2Target || b.Status == StatusClosed {
		return StaleTriageItem{}, false
	}
	if threshold <= 0 {
		threshold = staleAge
	}

	staleDur, displayTS := beadStaleDuration(b, now)
	if staleDur <= threshold {
		return StaleTriageItem{}, false
	}

	ds := th.derived()
	grp := ds.group()
	hasOpenPR := th.PR != nil && th.PR.State == "OPEN"
	hasMergedPR := (th.PR != nil && th.PR.State == "MERGED") || len(th.Merged) > 0
	mergedPRNum := 0
	if th.PR != nil && th.PR.State == "MERGED" {
		mergedPRNum = th.PR.Number
	} else if len(th.Merged) > 0 {
		mergedPRNum = th.Merged[0].Number
	}

	signal := TriageSignalPrioritize
	reason := ""

	switch {
	case b.HasLabel(LabelStaleRejected):
		signal = TriageSignalPrioritize
		reason = "kept open (stale-rejected)"
	case ds.RollingOut:
		signal = TriageSignalPrioritize
		reason = "rollout waiting"
	case ds.Command != "":
		signal = TriageSignalPrioritize
		reason = "waiting on command"
	case hasMergedPR && !hasOpenPR && th.OpenChildren == 0:
		signal = TriageSignalClose
		if mergedPRNum > 0 {
			reason = fmt.Sprintf("PR #%d merged", mergedPRNum)
		} else {
			reason = "PR merged"
		}
	case hasLikelyStaleEvidenceSet(b, st, inbox, likelyStaleSet):
		signal = TriageSignalClose
		reason = "flagged likely stale"
	case prog != nil && prog.Total > 0 && prog.Done == prog.Total &&
		!hasOpenPR && (th.Agent == nil || th.Agent.Status != "working") &&
		b.Status != StatusNeedsMe && grp != GroupNeedsYou:
		signal = TriageSignalClose
		reason = fmt.Sprintf("all %d/%d children done", prog.Done, prog.Total)
	case th.Agent == nil && !hasOpenPR && th.PR != nil && th.PR.State == "CLOSED":
		signal = TriageSignalClose
		if th.PR.Number > 0 {
			reason = fmt.Sprintf("PR #%d closed, no agent", th.PR.Number)
		} else {
			reason = "PR closed, no agent"
		}
	case th.Agent == nil && !hasOpenPR:
		if why, ok := hasFinishedNoteEvidence(b.Notes); ok {
			signal = TriageSignalClose
			reason = why + ", no agent"
		}
	}

	if reason == "" {
		signal = TriageSignalPrioritize
		switch {
		case grp == GroupNeedsYou || b.Status == StatusNeedsMe:
			reason = "waiting on decision"
		case grp == GroupFailing:
			reason = "PR checks failing"
		case grp == GroupReady:
			reason = "PR ready to merge"
		case grp == GroupReview:
			reason = "PR awaiting review"
		case grp == GroupBlocked || b.Status == StatusBlocked:
			if len(ds.Blockers) > 0 {
				reason = "blocked on " + ds.Blockers[0]
			} else {
				reason = "blocked"
			}
		case b.Status == StatusInProgress && th.Agent == nil:
			reason = "no agent"
		case b.Status == StatusInProgress:
			reason = "stalled in progress"
		case b.HasLabel(LabelNext):
			reason = "queued next"
		case normalizePriority(b.Priority) <= 1:
			reason = "high priority open"
		default:
			reason = "open backlog"
		}
	}

	return StaleTriageItem{
		Bead:      b,
		Thread:    th,
		Group:     grp,
		Signal:    signal,
		Reason:    reason,
		Age:       formatVisibilityAge(displayTS, now),
		OpenAge:   formatVisibilityAge(b.CreatedAt, now),
		AgeDays:   int(staleDur / (24 * time.Hour)),
		StaleDur:  staleDur,
		UpdatedAt: b.UpdatedAt,
		CreatedAt: b.CreatedAt,
	}, true
}

// sortStaleTriageItems sorts triage items deterministically: close? candidates
// first, then prioritize items; within each signal, higher priority first,
// longest stale duration first, then bead ID ascending.
func sortStaleTriageItems(items []StaleTriageItem) {
	signalRank := func(s string) int {
		if s == TriageSignalClose {
			return 0
		}
		return 1
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if ra, rb := signalRank(a.Signal), signalRank(b.Signal); ra != rb {
			return ra < rb
		}
		if pa, pb := normalizePriority(a.Bead.Priority), normalizePriority(b.Bead.Priority); pa != pb {
			return pa < pb
		}
		if a.StaleDur != b.StaleDur {
			return a.StaleDur > b.StaleDur
		}
		return a.Bead.ID < b.Bead.ID
	})
}

// collectStaleTriage classifies every non-closed bead in beads against the
// default 7-day stale threshold and returns the sorted Stale / Triage list.
func collectStaleTriage(
	cfg Config,
	beads []Bead,
	byName map[string]Agent,
	st TickerState,
	inbox []InboxItem,
	progress map[string]ChildProgress,
	now time.Time,
) []StaleTriageItem {
	return collectStaleTriageWithThreshold(cfg, beads, byName, st, inbox, progress, now, staleAge)
}

// collectStaleTriageWithThreshold classifies every non-closed bead in beads
// against an explicit stale threshold (>N days, defaulting to 7d when <= 0).
func collectStaleTriageWithThreshold(
	cfg Config,
	beads []Bead,
	byName map[string]Agent,
	st TickerState,
	inbox []InboxItem,
	progress map[string]ChildProgress,
	now time.Time,
	threshold time.Duration,
) []StaleTriageItem {
	deduped := dedupeBeads(beads)
	live := make(map[string]bool, len(deduped))
	for _, b := range deduped {
		if b.Status != StatusClosed {
			live[b.ID] = true
		}
	}
	openChildren := openChildCounts(deduped)
	auto := loadAutonomySnapshot(now)
	return collectStaleTriagePrepared(cfg, deduped, live, openChildren, auto, byName, st, inbox, progress, now, threshold)
}

func collectStaleTriagePrepared(
	cfg Config,
	deduped []Bead,
	live map[string]bool,
	openChildren map[string]int,
	auto autonomySnapshot,
	byName map[string]Agent,
	st TickerState,
	inbox []InboxItem,
	progress map[string]ChildProgress,
	now time.Time,
	threshold time.Duration,
) []StaleTriageItem {
	threshold = staleTriageThreshold(threshold)
	likelyStaleSet := make(map[string]bool, len(inbox))
	for _, it := range inbox {
		if it.Kind == EventLikelyStale && it.Bead != "" {
			likelyStaleSet[it.Bead] = true
		}
	}
	if len(deduped) >= 64 {
		workers := min(4, runtime.GOMAXPROCS(0))
		if workers < 2 {
			workers = 2
		}
		var (
			mu  sync.Mutex
			out []StaleTriageItem
			wg  sync.WaitGroup
		)
		chunk := (len(deduped) + workers - 1) / workers
		for w := 0; w < workers; w++ {
			lo := w * chunk
			if lo >= len(deduped) {
				break
			}
			hi := min(len(deduped), lo+chunk)
			wg.Add(1)
			go func(start, end int) {
				defer wg.Done()
				var local []StaleTriageItem
				for i := start; i < end; i++ {
					b := deduped[i]
					if b.ID == "" || b.ID == layer2Target || b.Status == StatusClosed {
						continue
					}
					if staleDur, _ := beadStaleDuration(b, now); staleDur <= threshold {
						continue
					}
					th := threadForAtRaw(cfg, st, b, byName, now, auto)
					th.Blockers = waitsOn(b, live)
					th.OpenChildren = openChildren[b.ID]
					th = th.derive()
					var prog *ChildProgress
					if p, ok := progress[b.ID]; ok {
						cp := p
						prog = &cp
					}
					if item, ok := classifyStaleTriageItemFast(th, st, inbox, likelyStaleSet, prog, now, threshold); ok {
						local = append(local, item)
					}
				}
				if len(local) > 0 {
					mu.Lock()
					out = append(out, local...)
					mu.Unlock()
				}
			}(lo, hi)
		}
		wg.Wait()
		sortStaleTriageItems(out)
		return out
	}
	var out []StaleTriageItem
	for _, b := range deduped {
		if b.ID == "" || b.ID == layer2Target || b.Status == StatusClosed {
			continue
		}
		if staleDur, _ := beadStaleDuration(b, now); staleDur <= threshold {
			continue
		}
		th := threadForAtRaw(cfg, st, b, byName, now, auto)
		th.Blockers = waitsOn(b, live)
		th.OpenChildren = openChildren[b.ID]
		th = th.derive()
		var prog *ChildProgress
		if p, ok := progress[b.ID]; ok {
			cp := p
			prog = &cp
		}
		if item, ok := classifyStaleTriageItemFast(th, st, inbox, likelyStaleSet, prog, now, threshold); ok {
			out = append(out, item)
		}
	}
	sortStaleTriageItems(out)
	return out
}

// applyBoardVisibility enriches the canonical board rows (sorting Needs You by
// priority + freshness, adding child progress or lifecycle stage to In Progress
// rows, and showing open age when UpdatedAt is unset) and builds the separate
// Stale / Triage section rows for display without double-counting m.all.
func applyBoardVisibility(
	cfg Config,
	data boardData,
	closed []Bead,
	canonical []boardRow,
	mode sortMode,
	now time.Time,
) ([]boardRow, []boardRow) {
	progress := computeChildProgress(data.Beads, closed)
	byName := make(map[string]Agent, len(data.Agents))
	for _, a := range data.Agents {
		if a.Name != "" {
			byName[a.Name] = a
		}
	}
	live := make(map[string]bool, len(data.Beads))
	for _, b := range data.Beads {
		if b.Status != StatusClosed {
			live[b.ID] = true
		}
	}
	openChildren := openChildCounts(data.Beads)
	auto := loadAutonomySnapshot(now)

	out := slices.Clone(canonical)
	rowByID := make(map[string]boardRow, len(out))

	// 1. Sort Needs You section by priority + freshness when in default priority sort.
	if mode == sortPriority {
		for i := 0; i < len(out); i++ {
			if out[i].header != "" && out[i].group == GroupNeedsYou {
				end := i + 1
				for end < len(out) && out[end].header == "" {
					end++
				}
				if end > i+2 {
					sortNeedsYouBoardRows(out[i+1 : end])
				}
				break
			}
		}
	}

	// 2. Enrich Needs You age fallback and In Progress child progress / lifecycle stage.
	for i := range out {
		r := &out[i]
		if r.header != "" {
			continue
		}
		if r.bead.ID != "" {
			rowByID[r.bead.ID] = *r
		}
		if r.pending != nil {
			continue
		}
		if r.group == GroupNeedsYou && r.bead.UpdatedAt.IsZero() && !r.bead.CreatedAt.IsZero() {
			if openAge := formatVisibilityAge(r.bead.CreatedAt, now); openAge != "" {
				r.line = openAge + " · " + r.line
				r.search += " " + searchText(openAge)
			}
		}
		if r.bead.Status == StatusInProgress {
			var prog *ChildProgress
			if p, ok := progress[r.bead.ID]; ok && p.Total > 0 {
				cp := p
				prog = &cp
			}
			stage := ""
			if prog == nil {
				th := threadForAtRaw(cfg, data.State, r.bead, byName, now, auto)
				th.Blockers = waitsOn(r.bead, live)
				th.OpenChildren = openChildren[r.bead.ID]
				th = th.derive()
				stage = lifecycleStage(th)
			}
			r.line = formatBoardInProgressLine(r.line, prog, stage)
			if prog != nil {
				r.visPrefix = prog.Label + " " + prog.Bar
				r.search += " " + searchText(prog.Label, "progress")
			} else if stage != "" {
				r.visPrefix = "[" + stage + "]"
				r.search += " " + searchText(stage)
			}
			if r.group != GroupNeedsYou && r.bead.UpdatedAt.IsZero() && !r.bead.CreatedAt.IsZero() {
				if openAge := formatVisibilityAge(r.bead.CreatedAt, now); openAge != "" {
					r.line += " · " + openAge
				}
			}
		}
		if r.bead.ID != "" {
			rowByID[r.bead.ID] = *r
		}
	}

	// 3. Build Stale / Triage section rows for items open or waiting >N days.
	staleItems := collectStaleTriage(cfg, data.Beads, byName, data.State, data.Inbox, progress, now)
	if len(staleItems) == 0 {
		return out, nil
	}
	staleRows := make([]boardRow, 0, len(staleItems)+1)
	staleRows = append(staleRows, boardRow{
		header: "stale / triage",
		group:  sectionStaleTriage,
		count:  len(staleItems),
	})
	for _, it := range staleItems {
		base, ok := rowByID[it.Bead.ID]
		if !ok {
			continue
		}
		color := ansiYellow
		if it.Signal == TriageSignalPrioritize && (normalizePriority(it.Bead.Priority) <= 1 || it.Group == GroupNeedsYou || it.Group == GroupBlocked) {
			color = ansiRed
		} else if it.Signal == TriageSignalPrioritize {
			color = ansiCyan
		}
		line := it.Signal + " · " + it.Age
		if it.Reason != "" {
			line += " · " + it.Reason
		}
		sr := base
		sr.header = ""
		sr.count = 0
		sr.group = sectionStaleTriage
		sr.native = nil
		sr.pending = nil
		sr.visPrefix = ""
		sr.line = line
		sr.color = color
		sr.search = searchText("stale / triage", "stale", "triage", it.Signal, it.Age, it.Reason, base.search)
		staleRows = append(staleRows, sr)
	}
	if len(staleRows) == 1 {
		return out, nil
	}
	staleRows[0].count = len(staleRows) - 1
	return out, staleRows
}
