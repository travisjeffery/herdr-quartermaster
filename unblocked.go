package main

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Automatic blocker-cleared wakeup for waiting tasks and workers.
//
// Across ticks, the ticker tracks two blocker sources for every non-closed task:
//   - "blocks" task dependencies (`bd dep`) that were last seen non-closed;
//   - upstream/waiting PR URLs explicitly referenced in a task's notes or
//     attached `gh-pr` watches that were last seen non-MERGED.
//
// When a tracked blocking task transitions to closed or a referenced PR
// transitions to MERGED, the ticker emits a deduplicated `unblocked` event.
// If the unblocked task has a live idle worker (at rest, not `needs_me`, not
// held/headless/parked/relaunching) and its autonomy level reaches Class 3,
// the ticker wakes the worker once with the exact cleared blocker evidence and
// records an `AUTO: [ticker ...]` note; otherwise it surfaces `unblocked` to
// the coordinator inbox. Deduplication state rides in TickerState (state.json)
// so ticker restarts never repeat nudges.

const (
	blockerActionWoken          = "woken"
	blockerActionDispatched     = "dispatched"
	blockerActionDispatchFailed = "dispatch_failed"
	blockerActionNotified       = "notified"
	blockerActionWakeFailed     = "wake_failed"
	blockerActionLocked         = "locked"

	blockerWakeHeaderPrefix = "[" + toolName + ": automated, not the user, approves nothing]"
)

// BlockerState persists observed blockers and deduplicated wakeup/notification
// marks across ticks and ticker restarts inside TickerState (state.json).
type BlockerState struct {
	// Initialized distinguishes a fresh or pre-upgrade state (baseline only,
	// no transitions emitted) from a steady-state ticker.
	Initialized bool `json:"initialized,omitempty"`
	// LiveTasks are non-closed task IDs seen on the previous pass, allowing
	// transitions to be detected even when a dependent task was added right
	// before its blocker closed between ticks.
	LiveTasks []string `json:"live_beads,omitempty"` // compat: phase B (#434)
	// OpenPRs are non-MERGED PR URLs seen on the previous pass across tracked
	// PR listings and references.
	OpenPRs []string `json:"open_prs,omitempty"`
	// Tasks maps each non-closed task ID to its tracked blockers and cleared
	// dedupe marks.
	Tasks map[string]TaskBlockerState `json:"beads,omitempty"` // compat: phase B (#434)
}

// TaskBlockerState holds one task's currently tracked blockers and already
// handled cleared blockers.
type TaskBlockerState struct {
	LiveDeps        []string               `json:"live_deps,omitempty"`
	OpenPRs         []string               `json:"open_prs,omitempty"`
	Cleared         map[string]BlockerMark `json:"cleared,omitempty"`
	HeldLocks       map[string]string      `json:"held_locks,omitempty"`
	DeferredCleared []DeferredBlocker      `json:"deferred_cleared,omitempty"`
}

// DeferredBlocker persists a cleared dependency or PR blocker that was held
// back while the task waited on a shared lock:<name> label.
type DeferredBlocker struct {
	Kind        clearedBlockerKind `json:"kind"`
	Key         string             `json:"key"`
	TaskID      string             `json:"bead_id,omitempty"`    // compat: phase B (#434)
	TaskTitle   string             `json:"bead_title,omitempty"` // compat: phase B (#434)
	UpstreamPRs []string           `json:"upstream_prs,omitempty"`
	PR          *PR                `json:"pr,omitempty"`
}

// BlockerMark records the deduplicated action taken for one cleared blocker.
type BlockerMark struct {
	Action string    `json:"action"` // "woken", "notified", "wake_failed"
	At     time.Time `json:"at"`
	Detail string    `json:"detail,omitempty"`
}

type clearedBlockerKind string

const (
	clearedBlockerDep  clearedBlockerKind = "dep"
	clearedBlockerPR   clearedBlockerKind = "pr"
	clearedBlockerLock clearedBlockerKind = "lock"
)

type clearedBlocker struct {
	Kind        clearedBlockerKind
	Key         string // "dep:<id>", "pr:<url>", or "lock:<name>"
	TaskID      string
	TaskTitle   string
	LockName    string
	UpstreamPRs []string
	PR          PR
}

func depBlockerKey(id string) string    { return "dep:" + id }
func prBlockerKey(u string) string      { return "pr:" + u }
func lockBlockerKey(name string) string { return resourceLockLabel + strings.ToLower(name) }

func ghPRURL(repo string, num int) string {
	if repo == "" || num <= 0 {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", repo, num)
}

var (
	// ownPRLineRE matches a line declaring a task's own delivery PR ("PR: <url>").
	ownPRLineRE = regexp.MustCompile(`(?i)^(?:[-*]\s+)?PR:\s*(https://github\.com/[\w.-]+/[\w.-]+/pull/\d+)`)
	// blockerBeforePRRE matches blocker/upstream phrasing before a PR URL on a note line.
	blockerBeforePRRE = regexp.MustCompile(`(?i)(?:\b(?:block(?:ed|er|ing|s)?\s+(?:on|by)|wait(?:ing|s)?\s+(?:on|for)|upstream(?:\s+pr)?|depends?\s+on|dependency|stacked\s+on|base\s+pr|parent\s+pr|waiting\s+pr|referenced\s+pr|prereq(?:uisite)?(?:\s+pr)?|unblocked\s+(?:by|when|after)|blocker)\b|\b(?:after|until|once|requires?)(?:\s+pr)?(?:\s*[:(\[])?$)`)
	// blockerAfterPRRE matches merge-wait phrasing right after a PR URL on a note line.
	blockerAfterPRRE = regexp.MustCompile(`(?i)^(?:\s*[,;)\]]\s*)?(?:(?:to|must|should|needs?\s+to)\s+)?(?:merge[sd]?|land[sd]?|is\s+merged)\b`)
)

func isBlockerPRLine(line string, urlStart, urlEnd int) bool {
	if ownPRLineRE.MatchString(line) {
		return false
	}
	before := strings.TrimSpace(line[:urlStart])
	after := strings.TrimSpace(line[urlEnd:])
	return blockerBeforePRRE.MatchString(before) || blockerAfterPRRE.MatchString(after)
}

func isBlockerWakeAutoLine(line string) bool {
	return strings.HasPrefix(line, "AUTO:") && strings.Contains(line, "after blocker cleared:")
}

// ownDeclaredPRURLs returns PR URLs explicitly declared as the task's own PR
// via a leading "PR: <url>" line.
func ownDeclaredPRURLs(notes string) map[string]bool {
	out := map[string]bool{}
	for _, raw := range strings.Split(notes, "\n") {
		line := strings.TrimSpace(raw)
		if m := ownPRLineRE.FindStringSubmatch(line); m != nil {
			out[m[1]] = true
		}
	}
	return out
}

// deliveryNotedPRs returns noted PR URLs that may represent the task's own
// delivery PR, excluding URLs that appear only on explicit blocker/upstream
// lines or blocker-wakeup AUTO notes.
func deliveryNotedPRs(notes string) []string {
	nonBlocker := map[string]bool{}
	var ordered []string
	seen := map[string]bool{}
	for _, raw := range strings.Split(notes, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || isBlockerWakeAutoLine(line) {
			continue
		}
		locs := prURL.FindAllStringIndex(line, -1)
		for _, loc := range locs {
			u := line[loc[0]:loc[1]]
			if !seen[u] {
				seen[u] = true
				ordered = append(ordered, u)
			}
			if !isBlockerPRLine(line, loc[0], loc[1]) {
				nonBlocker[u] = true
			}
		}
	}
	var out []string
	for _, u := range ordered {
		if nonBlocker[u] {
			out = append(out, u)
		}
	}
	return out
}

// referencedPRURLs collects upstream/waiting PR URLs explicitly referenced in
// b's notes or attached gh-pr watches, excluding b's own delivery PRs.
func referencedPRURLs(b Task, watches []Watch, branchPrefix string, otherOwned map[string]bool, prevOpen []string, prs map[string]PR) []string {
	own := ownDeclaredPRURLs(b.Notes)
	isOwn := func(u string) bool {
		if own[u] {
			return true
		}
		if pr, ok := prs[u]; ok && pr.Head != "" && onTaskBranch(branchPrefix, pr.Head, b) {
			return true
		}
		return false
	}

	var out []string
	seen := map[string]bool{}
	add := func(u string) {
		if u == "" || seen[u] || isOwn(u) {
			return
		}
		seen[u] = true
		out = append(out, u)
	}

	// 1. Attached gh-pr watches (active or already triggered).
	for _, w := range watches {
		if w.Task != b.ID || w.Kind != WatchKindGHPR || w.Params.GHPR == nil {
			continue
		}
		if w.Status != WatchStatusActive && w.Status != WatchStatusTriggered {
			continue
		}
		add(ghPRURL(w.Params.GHPR.Repo, w.Params.GHPR.PR))
	}

	// 2. Non-bookkeeping note lines referencing upstream/waiting/other-task PRs.
	prevOpenSet := make(map[string]bool, len(prevOpen))
	for _, u := range prevOpen {
		prevOpenSet[u] = true
	}
	for _, raw := range strings.Split(b.Notes, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || isBookkeepingNote(line) || ownPRLineRE.MatchString(line) {
			continue
		}
		for _, loc := range prURL.FindAllStringIndex(line, -1) {
			u := line[loc[0]:loc[1]]
			if isBlockerPRLine(line, loc[0], loc[1]) || otherOwned[u] || prevOpenSet[u] || b.Status == StatusBlocked {
				add(u)
			}
		}
	}

	return out
}

// otherOwnedPRs builds, for each PR URL, the set of task IDs that own it via a
// leading "PR:" note or a matching task branch.
func prOwnersByURL(all []Task, branchPrefix string, prs map[string]PR) map[string]map[string]bool {
	owners := map[string]map[string]bool{}
	mark := func(u, id string) {
		if u == "" || id == "" {
			return
		}
		if owners[u] == nil {
			owners[u] = map[string]bool{}
		}
		owners[u][id] = true
	}
	for _, b := range all {
		for u := range ownDeclaredPRURLs(b.Notes) {
			mark(u, b.ID)
		}
	}
	for u, pr := range prs {
		if pr.Head == "" {
			continue
		}
		if ob, ok := taskForBranch(branchPrefix, pr.Head, all); ok {
			mark(u, ob.ID)
		}
	}
	return owners
}

func ownedByAnotherTask(owners map[string]map[string]bool, selfID string) map[string]bool {
	out := map[string]bool{}
	for u, ids := range owners {
		for id := range ids {
			if id != selfID {
				out[u] = true
				break
			}
		}
	}
	return out
}

// mergePRMap merges src into dst, preferring MERGED over other states and
// preserving richer commit SHA metadata when both entries share a state.
func mergePRMap(dst, src map[string]PR) {
	for u, p := range src {
		if u == "" {
			u = p.URL
		}
		if u == "" {
			continue
		}
		if p.URL == "" {
			p.URL = u
		}
		cur, ok := dst[u]
		if !ok {
			dst[u] = p
			continue
		}
		if cur.State != "MERGED" && p.State == "MERGED" {
			dst[u] = p
			continue
		}
		if cur.State == "MERGED" && p.State != "MERGED" {
			continue
		}
		// Same status bucket: fill in missing metadata.
		if p.mergedSHA() != "" && cur.mergedSHA() == "" {
			dst[u] = p
			continue
		}
		if p.MergeCommit != nil && p.MergeCommit.OID != "" && (cur.MergeCommit == nil || cur.MergeCommit.OID == "") {
			dst[u] = p
			continue
		}
		if p.Number != 0 && cur.Number == 0 {
			dst[u] = p
		}
	}
}

func formatClearedBlocker(c clearedBlocker) string {
	switch c.Kind {
	case clearedBlockerDep:
		if c.TaskTitle != "" {
			return fmt.Sprintf("blocking task %s (%s) closed", c.TaskID, shortTitle(c.TaskTitle, 60))
		}
		return fmt.Sprintf("blocking task %s closed", c.TaskID)
	case clearedBlockerPR:
		sha := c.PR.mergedSHA()
		var meta []string
		if c.PR.URL != "" {
			meta = append(meta, c.PR.URL)
		}
		if sha != "" {
			meta = append(meta, "sha "+sha)
		}
		if c.PR.Number > 0 {
			if len(meta) > 0 {
				return fmt.Sprintf("referenced PR #%d (%s) merged", c.PR.Number, strings.Join(meta, ", "))
			}
			return fmt.Sprintf("referenced PR #%d merged", c.PR.Number)
		}
		if len(meta) > 0 {
			return fmt.Sprintf("referenced PR (%s) merged", strings.Join(meta, ", "))
		}
		return "referenced PR merged"
	case clearedBlockerLock:
		if c.TaskID != "" {
			return fmt.Sprintf("resource lock %s%s released by %s", resourceLockLabel, c.LockName, c.TaskID)
		}
		return fmt.Sprintf("resource lock %s%s released", resourceLockLabel, c.LockName)
	default:
		return c.Key
	}
}

func formatClearedBlockers(cs []clearedBlocker) string {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = formatClearedBlocker(c)
	}
	return strings.Join(parts, "; ")
}

func blockerWakePrompt(b Task, cleared []clearedBlocker, remainingDeps []string) string {
	desc := formatClearedBlockers(cleared)
	msg := fmt.Sprintf("%s Blocker cleared for %s: %s.", blockerWakeHeaderPrefix, b.ID, desc)
	if len(remainingDeps) > 0 {
		msg += fmt.Sprintf(" Remaining blocking dependencies: %s.", strings.Join(remainingDeps, ", "))
	}
	if b.Status == StatusBlocked {
		msg += fmt.Sprintf(" Inspect the task (`quartermaster task show %s`), update its status if ready, and continue your work.", b.ID)
	} else {
		msg += fmt.Sprintf(" Inspect the task (`quartermaster task show %s`) and continue your work.", b.ID)
	}
	return msg
}

func blockerInboxSummary(b Task, cleared []clearedBlocker, remainingDeps []string, action, skipReason string) string {
	desc := formatClearedBlockers(cleared)
	s := fmt.Sprintf("%s unblocked (%s)", b.ID, desc)
	if len(remainingDeps) > 0 {
		s += fmt.Sprintf("; remaining blockers: %s", strings.Join(remainingDeps, ", "))
	}
	switch action {
	case blockerActionWoken:
		if skipReason != "" {
			s += "; " + skipReason
		} else {
			s += "; woke idle worker"
		}
	case blockerActionDispatched:
		if skipReason != "" {
			s += "; auto-dispatched chained rollout worker (" + skipReason + ")"
		} else {
			s += "; auto-dispatched chained rollout worker"
		}
	case blockerActionDispatchFailed:
		s += fmt.Sprintf("; chained rollout auto-dispatch failed (%s); run `quartermaster dispatch %s --role rollout`", skipReason, b.ID)
	case blockerActionWakeFailed:
		s += fmt.Sprintf("; worker wake failed (%s)", skipReason)
	default:
		if skipReason != "" {
			s += fmt.Sprintf("; worker not woken (%s)", skipReason)
		}
		switch {
		case b.Status == StatusOpen && len(remainingDeps) == 0:
			if target, err := rolloutTarget(b); err == nil && target != "" && b.HasLabel(roleLabel+roleRollout) {
				s += fmt.Sprintf("; run `quartermaster dispatch %s --role rollout`", b.ID)
			} else {
				s += fmt.Sprintf("; run `quartermaster dispatch %s`", b.ID)
			}
		case (b.Status == StatusInProgress || b.Status == StatusBlocked) && skipReason == "no worker running":
			s += fmt.Sprintf("; run `quartermaster resume %s`", b.ID)
		}
	}
	return s
}

func blockerDedupeKey(cs []clearedBlocker) string {
	keys := make([]string, len(cs))
	for i, c := range cs {
		keys[i] = c.Key
	}
	slices.Sort(keys)
	return strings.Join(keys, ",")
}

// blockerWakeEnv injects external dependencies for blocker-cleared wakeup so
// unit tests run deterministically without live bd, gh, or herdr calls.
type blockerWakeEnv struct {
	show            func(id string) (Task, error)
	note            func(id, text string) error
	lookupPRs       func(urls []string) (map[string]PR, error)
	watches         func() ([]Watch, error)
	agentFor        func(b Task) (*Agent, error)
	wake            func(b Task, a Agent, text string) error
	enforce         func(b Task, action, by string) (string, error)
	enforceRollout  func(b Task, target, by string) (string, int, error)
	dispatchRollout func(b Task, target string) (string, error)
	event           func(Event) error
	journal         func(journalRecord) error
	liveAsk         func(a *Agent) bool
	held            func(id string) bool
	headless        func(id string) bool
	parked          func(id string) bool
	logf            func(format string, args ...any)
}

func (t Ticker) liveBlockerWakeEnv() blockerWakeEnv {
	return blockerWakeEnv{
		show:      t.tasks.Show,
		note:      t.tasks.Note,
		lookupPRs: t.gh.Lookup,
		watches:   loadWatches,
		agentFor: func(b Task) (*Agent, error) {
			host := taskHost(b)
			if host == "" {
				host = localHost
			}
			return agentOn(t.cfg, t.herdr)(host, agentName(b.ID))
		},
		wake: func(b Task, a Agent, text string) error {
			host := taskHost(b)
			if host == "" || host == localHost {
				_, err := promptPiAgent(t.herdr, a, text)
				return err
			}
			_, err := tellCmd(t.cfg, t.herdr, func(id string) (Task, error) {
				if id == b.ID {
					return b, nil
				}
				return t.tasks.Show(id)
			}, b.ID, text)
			return err
		},
		enforce: func(b Task, action, by string) (string, error) {
			return t.cfg.enforce(b, action, by)
		},
		enforceRollout: func(b Task, target, by string) (string, int, error) {
			return t.cfg.enforceRolloutDispatch(b, target, by)
		},
		dispatchRollout: func(b Task, _ string) (string, error) {
			// Autonomy dial and budget were already enforced at the target's
			// rollout class immediately prior via enforceRollout.
			return dispatch(t.cfg, t.herdr, b.ID, DispatchOpts{Role: roleRollout, By: t.cfg.operatorName()})
		},
		event:   writeEvent,
		journal: appendJournal,
		liveAsk: func(a *Agent) bool {
			ask, ok, err := piAskOf(t.herdr.hostName(), a)
			return ok && err == nil && ask != nil
		},
		held: func(id string) bool {
			_, ok := isJobHeld(id)
			return ok
		},
		headless: headlessOwned,
		parked:   rpcParked,
		logf:     t.log.Printf,
	}
}

func (t Ticker) checkBlockers(
	st *TickerState,
	all []Task,
	threads []Thread,
	agents map[string]Agent,
	agentsComplete bool,
	freshPRs, knownPRs map[string]PR,
	ghRefreshed bool,
	promptedThisTick, relaunch map[string]bool,
	watchOutcomes []watchCheckOutcome,
	now time.Time,
) {
	var env blockerWakeEnv
	if t.blockerEnv != nil {
		env = *t.blockerEnv
	} else {
		env = t.liveBlockerWakeEnv()
	}
	if env.logf == nil {
		env.logf = t.log.Printf
	}
	watchWokenPRs := map[string]map[string]bool{}
	watchMergedPRs := map[string]bool{}
	for _, o := range watchOutcomes {
		if o.Action != "triggered" || o.Watch.Kind != WatchKindGHPR || o.Watch.Params.GHPR == nil {
			continue
		}
		u := ghPRURL(o.Watch.Params.GHPR.Repo, o.Watch.Params.GHPR.PR)
		if u == "" {
			continue
		}
		if strings.EqualFold(o.Watch.Params.GHPR.Expect, "merged") {
			watchMergedPRs[u] = true
		}
		if o.WakeResult == "woken" {
			if watchWokenPRs[o.Watch.Task] == nil {
				watchWokenPRs[o.Watch.Task] = map[string]bool{}
			}
			watchWokenPRs[o.Watch.Task][u] = true
		}
	}
	for _, line := range blockerWakeupPass(
		t.cfg, env, st, all, threads, agents, agentsComplete,
		freshPRs, knownPRs, ghRefreshed, promptedThisTick, relaunch,
		watchWokenPRs, watchMergedPRs, now,
	) {
		env.logf("blocker wakeup: %s", line)
	}
}

// blockerWakeupPass tracks dependency and referenced-PR blocker transitions
// across ticks, wakes eligible idle non-needs_me workers at autonomy L3+, and
// surfaces unblocked events to the coordinator inbox.
func blockerWakeupPass(
	cfg Config,
	env blockerWakeEnv,
	st *TickerState,
	all []Task,
	threads []Thread,
	agents map[string]Agent,
	agentsComplete bool,
	freshPRs, knownPRs map[string]PR,
	ghRefreshed bool,
	promptedThisTick, relaunch map[string]bool,
	watchWokenPRs map[string]map[string]bool,
	watchMergedPRs map[string]bool,
	now time.Time,
) []string {
	logf := env.logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if st.Blockers.Tasks == nil {
		st.Blockers.Tasks = map[string]TaskBlockerState{}
	}

	nonClosed := make(map[string]Task, len(all))
	liveIDs := make([]string, 0, len(all))
	var activeHolders []Task
	for _, b := range all {
		if b.Status == StatusClosed {
			continue
		}
		nonClosed[b.ID] = b
		liveIDs = append(liveIDs, b.ID)
		if b.Status == StatusInProgress {
			activeHolders = append(activeHolders, b)
		}
	}
	slices.Sort(liveIDs)

	threadByID := make(map[string]Thread, len(threads))
	for _, th := range threads {
		threadByID[th.Task.ID] = th
	}

	// Build merged view of all PRs already known on this pass.
	prs := map[string]PR{}
	mergePRMap(prs, st.Noted)
	for _, list := range st.MergedPRs {
		for _, p := range list {
			if p.URL != "" {
				mergePRMap(prs, map[string]PR{p.URL: p})
			}
		}
	}
	for _, p := range st.PRs {
		if p.URL != "" {
			mergePRMap(prs, map[string]PR{p.URL: p})
		}
	}
	mergePRMap(prs, knownPRs)
	mergePRMap(prs, freshPRs)

	// Load declarative watches if available.
	var allWatches []Watch
	if env.watches != nil {
		ws, err := env.watches()
		if err != nil {
			logf("blocker wakeup: load watches: %v", err)
		} else {
			allWatches = ws
		}
	}
	watchesByTask := map[string][]Watch{}
	for _, w := range allWatches {
		if w.Kind == WatchKindGHPR && (w.Status == WatchStatusActive || w.Status == WatchStatusTriggered) {
			watchesByTask[w.Task] = append(watchesByTask[w.Task], w)
		}
	}

	owners := prOwnersByURL(all, cfg.BranchPrefix, prs)

	// Collect referenced PR URLs per non-closed task and batch-lookup any URLs
	// that are missing or need refresh on a GH tick (or just triggered a watch).
	refsByTask := make(map[string][]string, len(nonClosed))
	var wantLookup []string
	wantSeen := map[string]bool{}
	for _, id := range liveIDs {
		b := nonClosed[id]
		prev := st.Blockers.Tasks[id]
		otherOwned := ownedByAnotherTask(owners, id)
		refs := referencedPRURLs(b, watchesByTask[id], cfg.BranchPrefix, otherOwned, prev.OpenPRs, prs)
		refsByTask[id] = refs
		for _, u := range refs {
			if wantSeen[u] {
				continue
			}
			cur, hasCur := prs[u]
			if hasCur && cur.State == "MERGED" {
				continue
			}
			if _, isFresh := freshPRs[u]; isFresh {
				continue
			}
			if ghRefreshed || watchMergedPRs[u] {
				wantSeen[u] = true
				wantLookup = append(wantLookup, u)
			}
		}
	}
	if len(wantLookup) > 0 && env.lookupPRs != nil {
		slices.Sort(wantLookup)
		got, err := env.lookupPRs(wantLookup)
		if err != nil {
			logf("blocker wakeup: lookup PRs: %v", err)
		}
		if len(got) > 0 {
			mergePRMap(prs, got)
			for u, p := range got {
				if p.State == "MERGED" {
					if st.Noted == nil {
						st.Noted = map[string]PR{}
					}
					st.Noted[u] = p
				}
			}
			// Recompute owners and refs if newly discovered PR head branches
			// clarify task ownership.
			owners = prOwnersByURL(all, cfg.BranchPrefix, prs)
			for _, id := range liveIDs {
				b := nonClosed[id]
				prev := st.Blockers.Tasks[id]
				otherOwned := ownedByAnotherTask(owners, id)
				refsByTask[id] = referencedPRURLs(b, watchesByTask[id], cfg.BranchPrefix, otherOwned, prev.OpenPRs, prs)
			}
		}
	}

	// Build global sets from previous tick for between-tick race detection.
	prevGlobalLive := make(map[string]bool, len(st.Blockers.LiveTasks))
	for _, id := range st.Blockers.LiveTasks {
		prevGlobalLive[id] = true
	}
	prevGlobalOpenPRs := make(map[string]bool, len(st.Blockers.OpenPRs))
	for _, u := range st.Blockers.OpenPRs {
		prevGlobalOpenPRs[u] = true
	}

	// First pass / pre-upgrade state: baseline only, never emit events.
	if !st.Blockers.Initialized {
		nextTasks := make(map[string]TaskBlockerState, len(nonClosed))
		globalOpenSet := map[string]bool{}
		for u, pr := range prs {
			if pr.State != "" && pr.State != "MERGED" {
				globalOpenSet[u] = true
			}
		}
		for _, id := range liveIDs {
			b := nonClosed[id]
			var liveDeps []string
			for _, d := range b.Dependencies {
				if d.Type == "blocks" && d.DependsOn != "" {
					if _, ok := nonClosed[d.DependsOn]; ok && !slices.Contains(liveDeps, d.DependsOn) {
						liveDeps = append(liveDeps, d.DependsOn)
					}
				}
			}
			slices.Sort(liveDeps)
			var openPRs []string
			for _, u := range refsByTask[id] {
				if pr, ok := prs[u]; ok && pr.State != "" && pr.State != "MERGED" {
					openPRs = append(openPRs, u)
					globalOpenSet[u] = true
				}
			}
			slices.Sort(openPRs)
			heldLocks, _, lockErr := heldResourceLocksFor(b, activeHolders)
			if lockErr != nil {
				heldLocks = nil
			}
			if len(liveDeps) > 0 || len(openPRs) > 0 || len(heldLocks) > 0 {
				nextTasks[id] = TaskBlockerState{LiveDeps: liveDeps, OpenPRs: openPRs, HeldLocks: heldLocks}
			}
		}
		st.Blockers = BlockerState{
			Initialized: true,
			LiveTasks:   liveIDs,
			OpenPRs:     sortedKeys(globalOpenSet),
			Tasks:       nextTasks,
		}
		return nil
	}

	// Cache bd show calls for disappearing dependency tasks across this pass.
	depShowCache := map[string]Task{}
	depShowErr := map[string]error{}
	showDep := func(id string) (Task, error) {
		if b, ok := depShowCache[id]; ok {
			return b, nil
		}
		if err, ok := depShowErr[id]; ok {
			return Task{}, err
		}
		if env.show == nil {
			err := fmt.Errorf("show unavailable for %s", id)
			depShowErr[id] = err
			return Task{}, err
		}
		b, err := env.show(id)
		if err != nil {
			depShowErr[id] = err
			return Task{}, err
		}
		depShowCache[id] = b
		return b, nil
	}

	globalOpenSet := map[string]bool{}
	for u, pr := range prs {
		if pr.State != "" && pr.State != "MERGED" {
			globalOpenSet[u] = true
		}
	}

	nextTasks := make(map[string]TaskBlockerState, len(nonClosed))
	var lines []string

	for _, id := range liveIDs {
		b := nonClosed[id]
		prev := st.Blockers.Tasks[id]
		clearedMarks := map[string]BlockerMark{}
		for k, m := range prev.Cleared {
			clearedMarks[k] = m
		}
		prevLiveDeps := make(map[string]bool, len(prev.LiveDeps))
		for _, dep := range prev.LiveDeps {
			prevLiveDeps[dep] = true
		}
		prevOpenPRs := make(map[string]bool, len(prev.OpenPRs))
		for _, u := range prev.OpenPRs {
			prevOpenPRs[u] = true
		}

		var nextLiveDeps []string
		var remainingDeps []string
		var newlyCleared []clearedBlocker
		seenDeps := map[string]bool{}
		for _, d := range b.Dependencies {
			if d.Type != "blocks" || d.DependsOn == "" || seenDeps[d.DependsOn] {
				continue
			}
			seenDeps[d.DependsOn] = true
			depID := d.DependsOn
			if _, isLive := nonClosed[depID]; isLive {
				nextLiveDeps = append(nextLiveDeps, depID)
				remainingDeps = append(remainingDeps, depID)
				// If a previously closed dependency was reopened, allow a future
				// close transition to notify again.
				delete(clearedMarks, depBlockerKey(depID))
				continue
			}
			// Dependency is not in nonClosed. Check if it transitioned from live.
			key := depBlockerKey(depID)
			if _, alreadyCleared := clearedMarks[key]; alreadyCleared {
				continue
			}
			if !prevLiveDeps[depID] && !prevGlobalLive[depID] {
				continue
			}
			depTask, err := showDep(depID)
			if err != nil {
				// Transient bd error: keep tracking so the next tick retries.
				logf("blocker wakeup: show dependency %s for %s: %v", depID, id, err)
				nextLiveDeps = append(nextLiveDeps, depID)
				continue
			}
			if depTask.Status == StatusClosed {
				newlyCleared = append(newlyCleared, clearedBlocker{
					Kind:        clearedBlockerDep,
					Key:         key,
					TaskID:      depID,
					TaskTitle:   depTask.Title,
					UpstreamPRs: deliveryNotedPRs(depTask.Notes),
				})
			} else if depTask.Status != "" && depTask.Status != "deferred" {
				// Still active/open despite list skew: retain for retry.
				nextLiveDeps = append(nextLiveDeps, depID)
			}
		}
		slices.Sort(nextLiveDeps)
		slices.Sort(remainingDeps)

		var nextOpenPRs []string
		for _, u := range refsByTask[id] {
			key := prBlockerKey(u)
			if _, alreadyCleared := clearedMarks[key]; alreadyCleared {
				continue
			}
			pr, hasPR := prs[u]
			if !hasPR {
				// Preserve previously tracked open PR across transient GH failures.
				if prevOpenPRs[u] {
					nextOpenPRs = append(nextOpenPRs, u)
					globalOpenSet[u] = true
				}
				continue
			}
			if pr.State == "MERGED" {
				if prevOpenPRs[u] || prevGlobalOpenPRs[u] {
					if pr.URL == "" {
						pr.URL = u
					}
					newlyCleared = append(newlyCleared, clearedBlocker{
						Kind: clearedBlockerPR,
						Key:  key,
						PR:   pr,
					})
				}
				continue
			}
			if pr.State != "" {
				nextOpenPRs = append(nextOpenPRs, u)
				globalOpenSet[u] = true
			}
		}
		slices.Sort(nextOpenPRs)

		// Shared-resource mutex labels (lock:<name>): skip locked open/blocked
		// tasks cleanly without erroring or emitting duplicate spam, deferring
		// any cleared blockers until the holding task closes or removes the
		// lock:<name> label.
		curHeldLocks, lockConflicts, lockErr := heldResourceLocksFor(b, activeHolders)
		if lockErr != nil {
			// Malformed lock:* label on b itself: fail closed cleanly.
			nextDeferred := mergeDeferredBlockers(prev.DeferredCleared, newlyCleared)
			if len(nextLiveDeps) > 0 || len(nextOpenPRs) > 0 || len(clearedMarks) > 0 || len(nextDeferred) > 0 {
				nextTasks[id] = TaskBlockerState{
					LiveDeps:        nextLiveDeps,
					OpenPRs:         nextOpenPRs,
					Cleared:         clearedMarks,
					DeferredCleared: nextDeferred,
				}
			}
			continue
		}
		if len(lockConflicts) > 0 {
			for lockName := range curHeldLocks {
				delete(clearedMarks, lockBlockerKey(lockName))
			}
			nextDeferred := mergeDeferredBlockers(prev.DeferredCleared, newlyCleared)
			if len(newlyCleared) > 0 || !maps.Equal(prev.HeldLocks, curHeldLocks) {
				lines = append(lines, fmt.Sprintf("%s skipped while locked (%s)", id, formatResourceLockConflicts(lockConflicts)))
			}
			nextTasks[id] = TaskBlockerState{
				LiveDeps:        nextLiveDeps,
				OpenPRs:         nextOpenPRs,
				Cleared:         clearedMarks,
				HeldLocks:       curHeldLocks,
				DeferredCleared: nextDeferred,
			}
			continue
		}

		// No resource lock conflicts remain: restore any blockers deferred
		// while locked, and surface released lock:<name> transitions once no
		// dependency or PR blockers remain.
		if len(prev.DeferredCleared) > 0 {
			newlyCleared = append(newlyCleared, deferredToCleared(prev.DeferredCleared, clearedMarks, newlyCleared)...)
		}
		if len(prev.HeldLocks) > 0 && len(remainingDeps) == 0 && len(nextOpenPRs) == 0 {
			for _, lockName := range sortedKeys(prev.HeldLocks) {
				key := lockBlockerKey(lockName)
				if _, alreadyCleared := clearedMarks[key]; alreadyCleared {
					continue
				}
				newlyCleared = append(newlyCleared, clearedBlocker{
					Kind:     clearedBlockerLock,
					Key:      key,
					LockName: lockName,
					TaskID:   prev.HeldLocks[lockName],
				})
			}
		}

		var nextHeldLocks map[string]string
		var nextDeferred []DeferredBlocker
		if len(newlyCleared) > 0 {
			sort.SliceStable(newlyCleared, func(i, j int) bool {
				return newlyCleared[i].Key < newlyCleared[j].Key
			})
			action, detail, line := handleClearedBlockers(
				cfg, env, st, b, threadByID[id], agents, agentsComplete,
				promptedThisTick, relaunch, watchWokenPRs[id],
				newlyCleared, remainingDeps, len(nextOpenPRs) > 0, activeHolders, now,
			)
			if line != "" {
				lines = append(lines, line)
			}
			switch action {
			case blockerActionLocked:
				// Live re-read discovered a newly added lock conflict right
				// before auto-dispatch: defer cleanly without spam.
				if env.show != nil {
					if cur, serr := env.show(id); serr == nil {
						if hl, _, herr := heldResourceLocksFor(cur, activeHolders); herr == nil && len(hl) > 0 {
							nextHeldLocks = hl
						}
					}
				}
				nextDeferred = mergeDeferredBlockers(nil, newlyCleared)
			case "":
				// Event write failed before any wake occurred; keep blockers
				// pending so the next tick retries cleanly.
				for _, c := range newlyCleared {
					switch c.Kind {
					case clearedBlockerDep:
						if !slices.Contains(nextLiveDeps, c.TaskID) {
							nextLiveDeps = append(nextLiveDeps, c.TaskID)
						}
					case clearedBlockerPR:
						if !slices.Contains(nextOpenPRs, c.PR.URL) {
							nextOpenPRs = append(nextOpenPRs, c.PR.URL)
							globalOpenSet[c.PR.URL] = true
						}
					case clearedBlockerLock:
						if nextHeldLocks == nil {
							nextHeldLocks = map[string]string{}
						}
						nextHeldLocks[c.LockName] = c.TaskID
					}
				}
				slices.Sort(nextLiveDeps)
				slices.Sort(nextOpenPRs)
			default:
				for _, c := range newlyCleared {
					clearedMarks[c.Key] = BlockerMark{Action: action, At: now, Detail: detail}
				}
				if action == blockerActionDispatched {
					dispatched := b
					dispatched.Status = StatusInProgress
					activeHolders = append(activeHolders, dispatched)
				}
			}
		}

		if len(nextLiveDeps) > 0 || len(nextOpenPRs) > 0 || len(clearedMarks) > 0 || len(nextHeldLocks) > 0 || len(nextDeferred) > 0 {
			nextTasks[id] = TaskBlockerState{
				LiveDeps:        nextLiveDeps,
				OpenPRs:         nextOpenPRs,
				Cleared:         clearedMarks,
				HeldLocks:       nextHeldLocks,
				DeferredCleared: nextDeferred,
			}
		}
	}

	st.Blockers = BlockerState{
		Initialized: true,
		LiveTasks:   liveIDs,
		OpenPRs:     sortedKeys(globalOpenSet),
		Tasks:       nextTasks,
	}
	return lines
}

// handleClearedBlockers evaluates wakeup eligibility for task b's newly cleared
// blockers, wakes an eligible idle non-needs_me worker at L3+, and records the
// deduplicated unblocked event, note, and journal entry. Returns action="" only
// when no wake occurred and the inbox event write failed (allowing retry).
func handleClearedBlockers(
	cfg Config,
	env blockerWakeEnv,
	st *TickerState,
	b Task,
	th Thread,
	agents map[string]Agent,
	agentsComplete bool,
	promptedThisTick, relaunch map[string]bool,
	watchWoken map[string]bool,
	cleared []clearedBlocker,
	remainingDeps []string,
	hasRemainingOpenPRs bool,
	activeHolders []Task,
	now time.Time,
) (action, detail, line string) {
	id := b.ID
	desc := formatClearedBlockers(cleared)
	dedupeKey := blockerDedupeKey(cleared)

	// If every cleared blocker in this batch was a gh-pr watch that already
	// woke this worker on the exact same tick, emit unblocked without sending
	// a second prompt.
	if len(watchWoken) > 0 && allClearedWokenByWatch(cleared, watchWoken) {
		summary := blockerInboxSummary(b, cleared, remainingDeps, blockerActionWoken, "worker already woken by gh-pr watch")
		if env.event != nil {
			if err := env.event(Event{
				Task:    id,
				Kind:    EventUnblocked,
				Summary: summary,
				At:      now,
				Clears:  &InboxCondition{Kind: compatEventTaskClosed, Task: id, Key: dedupeKey},
			}); err != nil {
				return "", "", fmt.Sprintf("%s: write unblocked event: %v", id, err)
			}
		}
		if env.journal != nil {
			_ = env.journal(journalRecord{At: now, Kind: journalUnblocked, Task: id, Class: classHousekeeping, Action: blockerActionWoken, Pass: true, Text: summary})
		}
		return blockerActionWoken, "woken by gh-pr watch", summary
	}

	// First-class chained rollout auto-dispatch: when an open role:rollout task
	// with rollout-target:<target> clears its final blocker, auto-dispatch it
	// if within the target's autonomy dial class (e.g. C5 configured dev at L5).
	if b.Status == StatusOpen && len(remainingDeps) == 0 && !hasRemainingOpenPRs {
		if target, ok, err := isChainedRolloutTask(cfg, b); err == nil && ok {
			return handleUnblockedChainedRollout(
				cfg, env, b, target, agents, agentsComplete, relaunch,
				activeHolders, cleared, desc, dedupeKey, now,
			)
		}
	}

	agent, skipReason := checkBlockerWakeEligibility(env, st, b, th, agents, agentsComplete, promptedThisTick, relaunch)
	if skipReason == "" && env.show != nil {
		// Re-read live task state right before enforcing and waking so a
		// concurrent flip to needs_me or closed is never woken.
		cur, err := env.show(id)
		if err != nil {
			skipReason = "re-read task failed: " + err.Error()
		} else {
			switch cur.Status {
			case StatusNeedsMe:
				skipReason = "task is needs_me"
			case StatusClosed:
				skipReason = "task is closed"
			case StatusOpen:
				skipReason = "task is open"
			default:
				b = cur
			}
		}
	}

	var autoPrefix string
	if skipReason == "" && env.enforce != nil {
		prefix, err := env.enforce(b, "wake", "ticker")
		if err != nil {
			skipReason = err.Error()
		} else {
			autoPrefix = prefix
		}
	}

	if skipReason != "" {
		summary := blockerInboxSummary(b, cleared, remainingDeps, blockerActionNotified, skipReason)
		clearsKind := compatEventTaskClosed
		if b.Status == StatusOpen && len(remainingDeps) == 0 {
			clearsKind = "unblocked_dispatch"
		}
		if env.event != nil {
			if err := env.event(Event{
				Task:    id,
				Kind:    EventUnblocked,
				Summary: summary,
				At:      now,
				Clears:  &InboxCondition{Kind: clearsKind, Task: id, Key: dedupeKey},
			}); err != nil {
				return "", "", fmt.Sprintf("%s: write unblocked event: %v", id, err)
			}
		}
		if env.journal != nil {
			_ = env.journal(journalRecord{At: now, Kind: journalUnblocked, Task: id, Class: classHousekeeping, Action: blockerActionNotified, Pass: false, Text: summary})
		}
		return blockerActionNotified, skipReason, summary
	}

	// Eligible idle non-needs_me worker at L3+: wake once with exact cleared blocker(s).
	prompt := blockerWakePrompt(b, cleared, remainingDeps)
	if err := env.wake(b, *agent, prompt); err != nil {
		summary := blockerInboxSummary(b, cleared, remainingDeps, blockerActionWakeFailed, err.Error())
		if env.event != nil {
			_ = env.event(Event{
				Task:    id,
				Kind:    EventUnblocked,
				Summary: summary,
				At:      now,
				Clears:  &InboxCondition{Kind: compatEventTaskClosed, Task: id, Key: dedupeKey},
			})
		}
		if env.journal != nil {
			_ = env.journal(journalRecord{At: now, Kind: journalUnblocked, Task: id, Class: classHousekeeping, Action: blockerActionWakeFailed, Pass: false, Text: summary})
		}
		return blockerActionWakeFailed, err.Error(), summary
	}

	if autoPrefix == "" {
		autoPrefix = fmt.Sprintf("AUTO: [ticker L%d C%d]", classHousekeeping, classHousekeeping)
	}
	autoNote := fmt.Sprintf("%s woke idle worker after blocker cleared: %s", autoPrefix, desc)
	noteOK := false
	if env.note != nil {
		if err := env.note(id, autoNote); err != nil {
			if env.logf != nil {
				env.logf("blocker wakeup: note %s: %v", id, err)
			}
		} else {
			noteOK = true
		}
	}
	if snap, ok := st.Threads[id]; ok {
		snap.ReadySince = time.Time{}
		if noteOK {
			snap.Auto++
		}
		st.Threads[id] = snap
	}
	if env.journal != nil {
		_ = env.journal(journalRecord{At: now, Kind: journalAuto, Task: id, Class: classHousekeeping, Action: "blocker_wake", Pass: true, Text: autoNote})
		_ = env.journal(journalRecord{At: now, Kind: journalUnblocked, Task: id, Class: classHousekeeping, Action: blockerActionWoken, Pass: true, Text: desc})
	}
	summary := blockerInboxSummary(b, cleared, remainingDeps, blockerActionWoken, "")
	if env.event != nil {
		if err := env.event(Event{
			Task:    id,
			Kind:    EventUnblocked,
			Summary: summary,
			At:      now,
			Clears:  &InboxCondition{Kind: compatEventTaskClosed, Task: id, Key: dedupeKey},
		}); err != nil && env.logf != nil {
			env.logf("blocker wakeup: write unblocked event %s: %v", id, err)
		}
	}
	return blockerActionWoken, desc, summary
}

func allClearedWokenByWatch(cleared []clearedBlocker, watchWoken map[string]bool) bool {
	if len(cleared) == 0 {
		return false
	}
	for _, c := range cleared {
		if c.Kind != clearedBlockerPR || !watchWoken[c.PR.URL] {
			return false
		}
	}
	return true
}

func checkBlockerWakeEligibility(
	env blockerWakeEnv,
	st *TickerState,
	b Task,
	th Thread,
	agents map[string]Agent,
	agentsComplete bool,
	promptedThisTick, relaunch map[string]bool,
) (*Agent, string) {
	id := b.ID
	switch b.Status {
	case StatusNeedsMe:
		return nil, "task is needs_me"
	case StatusClosed:
		return nil, "task is closed"
	case StatusOpen:
		return nil, "task is open"
	}
	if env.held != nil && env.held(id) {
		return nil, "task is on hold"
	}
	if env.headless != nil && env.headless(id) {
		return nil, "headless-owned task"
	}
	if relaunch[agentName(id)] || st.Threads[id].Relaunch {
		return nil, "worker is scheduled for relaunch"
	}
	if promptedThisTick[id] {
		return nil, "worker already prompted this tick"
	}

	var a *Agent
	host := taskHost(b)
	if agents != nil && (host == "" || host == localHost) {
		if found, ok := agents[agentName(id)]; ok {
			cp := found
			a = &cp
		}
	}
	if a == nil && host != "" && host != localHost && env.agentFor != nil {
		found, err := env.agentFor(b)
		if err != nil {
			return nil, "worker lookup failed: " + err.Error()
		}
		a = found
	}
	if a == nil {
		if !agentsComplete && (host == "" || host == localHost) {
			return nil, "worker discovery incomplete"
		}
		return nil, "no worker running"
	}
	if a.Backend == rpcBackend && env.parked != nil && env.parked(id) {
		return nil, "worker is parked"
	}
	if a.Status == "blocked" || th.Prompt != nil || (th.Task.ID == id && classify(th) == GroupNeedsYou) {
		return nil, "worker is at an approval prompt or needs_you"
	}
	if !agentReady(a) {
		return nil, "worker is " + a.Status
	}
	if env.liveAsk != nil && env.liveAsk(a) {
		return nil, "worker is at an approval prompt"
	}
	if env.wake == nil {
		return nil, "worker wake unavailable"
	}
	return a, ""
}

// handleUnblockedChainedRollout evaluates and performs autonomy-dial-gated
// auto-dispatch for an open role:rollout task carrying rollout-target:<target>
// once all of its blockers have cleared.
func handleUnblockedChainedRollout(
	cfg Config,
	env blockerWakeEnv,
	b Task,
	target string,
	agents map[string]Agent,
	agentsComplete bool,
	relaunch map[string]bool,
	activeHolders []Task,
	cleared []clearedBlocker,
	desc, dedupeKey string,
	now time.Time,
) (action, detail, line string) {
	id := b.ID
	targetCls := max(dispatchClass(b), cfg.Autonomy.targetClass(target))
	skipReason := ""

	switch {
	case env.held != nil && env.held(id):
		skipReason = "task is on hold"
	case env.headless != nil && env.headless(id):
		skipReason = "headless-owned task"
	case relaunch[agentName(id)]:
		skipReason = "worker is scheduled for relaunch"
	case !agentsComplete:
		skipReason = "worker discovery incomplete"
	case agents != nil && agents[agentName(id)].Name != "":
		skipReason = "worker already running"
	case env.dispatchRollout == nil:
		skipReason = "auto-dispatch unavailable"
	}

	if skipReason == "" && env.show != nil {
		cur, err := env.show(id)
		if err != nil {
			skipReason = "re-read task failed: " + err.Error()
		} else if cur.Status != StatusOpen {
			skipReason = "task is " + cur.Status
		} else if t2, ok, rerr := isChainedRolloutTask(cfg, cur); rerr != nil || !ok || t2 != target {
			skipReason = "rollout target or role changed"
		} else {
			if _, conflicts, lerr := heldResourceLocksFor(cur, activeHolders); lerr != nil || len(conflicts) > 0 {
				if lerr != nil {
					return blockerActionLocked, lerr.Error(), fmt.Sprintf("%s skipped (%v)", id, lerr)
				}
				return blockerActionLocked, formatResourceLockConflicts(conflicts), fmt.Sprintf("%s skipped while locked (%s)", id, formatResourceLockConflicts(conflicts))
			}
			b = cur
		}
	}

	var autoPrefix string
	cls := targetCls
	if skipReason == "" {
		if env.enforceRollout != nil {
			prefix, c, err := env.enforceRollout(b, target, "ticker")
			if err != nil {
				skipReason = err.Error()
			} else {
				autoPrefix = prefix
				if c > 0 {
					cls = c
				}
			}
		} else {
			lvl, why := cfg.taskLevel(b, autonomyStopped())
			prefix, err := cfg.allow(b.ID, "ticker", fmt.Sprintf("chained rollout dispatch (%s)", target), targetCls, lvl, why)
			if err != nil {
				skipReason = err.Error()
			} else {
				autoPrefix = prefix
			}
		}
	}

	if skipReason != "" {
		summary := blockerInboxSummary(b, cleared, nil, blockerActionNotified, skipReason)
		if env.event != nil {
			if err := env.event(Event{
				Task:    id,
				Kind:    EventUnblocked,
				Summary: summary,
				At:      now,
				Clears:  &InboxCondition{Kind: "unblocked_dispatch", Task: id, Key: dedupeKey},
			}); err != nil {
				return "", "", fmt.Sprintf("%s: write unblocked event: %v", id, err)
			}
		}
		if env.journal != nil {
			_ = env.journal(journalRecord{At: now, Kind: journalUnblocked, Task: id, Class: cls, Action: blockerActionNotified, Pass: false, Text: summary})
		}
		return blockerActionNotified, skipReason, summary
	}

	if env.note != nil {
		upstreamNote := fmt.Sprintf("Upstream blocker cleared: %s (target=%s)", desc, target)
		var prs []string
		for _, c := range cleared {
			for _, u := range c.UpstreamPRs {
				if !slices.Contains(prs, u) {
					prs = append(prs, u)
				}
			}
		}
		if len(prs) > 0 {
			upstreamNote += "; upstream PR(s): " + strings.Join(prs, ", ")
		}
		_ = env.note(id, upstreamNote)
	}
	dispatchMsg, err := env.dispatchRollout(b, target)
	if err != nil {
		summary := blockerInboxSummary(b, cleared, nil, blockerActionDispatchFailed, err.Error())
		if env.event != nil {
			_ = env.event(Event{
				Task:    id,
				Kind:    EventUnblocked,
				Summary: summary,
				At:      now,
				Clears:  &InboxCondition{Kind: "unblocked_dispatch", Task: id, Key: dedupeKey},
			})
		}
		if env.journal != nil {
			_ = env.journal(journalRecord{At: now, Kind: journalUnblocked, Task: id, Class: cls, Action: blockerActionDispatchFailed, Pass: false, Text: summary})
		}
		return blockerActionDispatchFailed, err.Error(), summary
	}

	if autoPrefix == "" {
		autoPrefix = fmt.Sprintf("AUTO: [ticker L%d C%d]", cls, cls)
	}
	autoNote := fmt.Sprintf("%s auto-dispatched chained rollout task %s for target %s after blocker cleared: %s", autoPrefix, id, target, desc)
	if dispatchMsg != "" {
		autoNote += " — " + shortTitle(dispatchMsg, 100)
	}
	if env.note != nil {
		if nerr := env.note(id, autoNote); nerr != nil && env.logf != nil {
			env.logf("blocker wakeup: note %s: %v", id, nerr)
		}
	}
	if env.journal != nil {
		_ = env.journal(journalRecord{At: now, Kind: journalAuto, Task: id, Class: cls, Action: "rollout_dispatch", Pass: true, Text: autoNote})
		_ = env.journal(journalRecord{At: now, Kind: journalUnblocked, Task: id, Class: cls, Action: blockerActionDispatched, Pass: true, Text: desc})
	}
	summary := blockerInboxSummary(b, cleared, nil, blockerActionDispatched, "target "+target)
	if env.event != nil {
		if err := env.event(Event{
			Task:    id,
			Kind:    EventUnblocked,
			Summary: summary,
			At:      now,
			Clears:  &InboxCondition{Kind: compatEventTaskClosed, Task: id, Key: dedupeKey},
		}); err != nil && env.logf != nil {
			env.logf("blocker wakeup: write unblocked event %s: %v", id, err)
		}
	}
	return blockerActionDispatched, "target " + target, summary
}

// heldResourceLocksFor returns any lock:<name> conflicts blocking an open or
// blocked task from being dispatched or woken while another in_progress task
// holds the same lock. Tasks already in_progress already own their locks.
func heldResourceLocksFor(b Task, holders []Task) (map[string]string, []ResourceLockConflict, error) {
	if b.Status != StatusOpen && b.Status != StatusBlocked {
		return nil, nil, nil
	}
	conflicts, err := findResourceLockConflicts(b, holders)
	if err != nil || len(conflicts) == 0 {
		return nil, conflicts, err
	}
	held := make(map[string]string, len(conflicts))
	for _, c := range conflicts {
		if _, exists := held[c.Lock]; !exists {
			held[c.Lock] = c.HolderTask
		}
	}
	return held, conflicts, nil
}

// mergeDeferredBlockers combines previously deferred cleared blockers with any
// newly cleared non-lock blockers, deduplicating by blocker Key.
func mergeDeferredBlockers(prev []DeferredBlocker, newly []clearedBlocker) []DeferredBlocker {
	if len(prev) == 0 && len(newly) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(prev)+len(newly))
	var out []DeferredBlocker
	for _, d := range prev {
		if d.Key == "" || d.Kind == clearedBlockerLock || seen[d.Key] {
			continue
		}
		seen[d.Key] = true
		out = append(out, d)
	}
	for _, c := range newly {
		if c.Key == "" || c.Kind == clearedBlockerLock || seen[c.Key] {
			continue
		}
		seen[c.Key] = true
		db := DeferredBlocker{
			Kind:        c.Kind,
			Key:         c.Key,
			TaskID:      c.TaskID,
			TaskTitle:   c.TaskTitle,
			UpstreamPRs: slices.Clone(c.UpstreamPRs),
		}
		if c.Kind == clearedBlockerPR {
			cp := c.PR
			db.PR = &cp
		}
		out = append(out, db)
	}
	return out
}

// deferredToCleared restores deferred blockers not already marked cleared or
// present in existing.
func deferredToCleared(defs []DeferredBlocker, clearedMarks map[string]BlockerMark, existing []clearedBlocker) []clearedBlocker {
	if len(defs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(existing))
	for _, c := range existing {
		seen[c.Key] = true
	}
	var out []clearedBlocker
	for _, d := range defs {
		if d.Key == "" || seen[d.Key] {
			continue
		}
		if _, already := clearedMarks[d.Key]; already {
			continue
		}
		seen[d.Key] = true
		c := clearedBlocker{
			Kind:        d.Kind,
			Key:         d.Key,
			TaskID:      d.TaskID,
			TaskTitle:   d.TaskTitle,
			UpstreamPRs: slices.Clone(d.UpstreamPRs),
		}
		if d.PR != nil {
			c.PR = *d.PR
		}
		out = append(out, c)
	}
	return out
}
