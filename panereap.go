package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// panereap.go is the ticker's single pane and sidecar reaper: it closes
// finished, superseded, and long-idle Herdr worker panes so the sidebar and
// multiplexer only carry live work, and cleans up leaked idle/orphaned
// `agy acp --gemini-dir` sidecars and stale `antigravity-keyring-unavailable`
// cache sentinels.
//
// Panes become eligible under two configurable windows ([reaper]):
//   - finished_grace (default 10m): closed beads, merged PRs (with no open or
//     unmerged replacement PR, open children, rolling-out label, or human
//     wait), completed reviewer/verifier roles, and superseded review/council
//     helper beads.
//   - idle_ttl (default 30m): open worker panes sitting affirmatively at rest
//     (idle/done) on needs_me, blocked, or idle in_progress/open beads, with
//     per-category toggles in [reaper].
//
// Closing a pane only ends the terminal: worktrees, branches, bead state, and
// on-disk agent session transcripts (Pi, Claude, Codex, Muse, agy) stay on
// disk untouched so on-demand `quartermaster resume` continues seamlessly.
// Actively working panes, blocked terminal prompts, live pi control-socket
// approval asks, focused panes, native pi-rpc workers, and protected
// coordinator/desk/exec panes are NEVER closed.

// paneReapGrace is the default grace period a finished pane stays open before
// the reaper closes it.
const paneReapGrace = defaultReaperFinishedGrace

const (
	paneReapClassFinished = "finished"
	paneReapClassIdle     = "idle"

	antigravityKeyringSentinelName = "antigravity-keyring-unavailable"
	// minKeyringSentinelStaleAge floors non-forced sentinel cleanup so
	// finished_grace="0s" cannot delete a brand-new sentinel during a live
	// keyring outage.
	minKeyringSentinelStaleAge = defaultReaperSidecarInterval
)

// paneReapMark records when a bead's pane became reap-eligible and why.
// Marks persist in the ticker state so grace and idle-TTL windows survive a
// ticker restart. Pane and Host bind eligibility to the exact pane that earned
// it (and Seq binds idle marks to one at-rest state_change_seq): a replacement
// pane or new worker turn starts a fresh window instead of inheriting the old
// mark's age.
type paneReapMark struct {
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"`          // "closed", "merged", "role done", "superseded review", "superseded helper", "idle needs_me", "idle blocked", "idle done", "idle"
	Class  string    `json:"class,omitempty"` // "" / "finished" -> finished_grace; "idle" -> idle_ttl
	Pane   string    `json:"pane,omitempty"`
	Host   string    `json:"host,omitempty"`
	Seq    int64     `json:"seq,omitempty"`
}

func (m paneReapMark) isIdle() bool { return m.Class == paneReapClassIdle }

type paneReapAction struct {
	Bead   string
	Pane   string
	Host   string
	Reason string
	Class  string
	Seq    int64
}

// paneReapGate throttles periodic closed-bead and sidecar sweeps in memory
// without mutating TickerState on steady-state ticks.
type paneReapGate struct {
	mu               sync.Mutex
	lastClosedSweep  time.Time
	lastSidecarSweep time.Time
	checkedNonClosed map[string]bool
}

func (g *paneReapGate) closedSweepNeeded(unmatched []string, now time.Time, interval time.Duration) bool {
	if g == nil {
		return len(unmatched) > 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(unmatched) == 0 {
		return false
	}
	if g.lastClosedSweep.IsZero() || (interval > 0 && now.Sub(g.lastClosedSweep) >= interval) {
		g.checkedNonClosed = map[string]bool{}
		return true
	}
	for _, name := range unmatched {
		if !g.checkedNonClosed[name] {
			return true
		}
	}
	return false
}

func (g *paneReapGate) recordClosedSweep(checked []string, now time.Time) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastClosedSweep = now
	if g.checkedNonClosed == nil {
		g.checkedNonClosed = map[string]bool{}
	}
	for _, name := range checked {
		g.checkedNonClosed[name] = true
	}
}

func (g *paneReapGate) sidecarSweepDue(now time.Time, interval time.Duration) bool {
	if interval <= 0 {
		return false
	}
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lastSidecarSweep.IsZero() || now.Sub(g.lastSidecarSweep) >= interval
}

func (g *paneReapGate) recordSidecarSweep(now time.Time) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastSidecarSweep = now
}

// paneReapEnv injects external dependencies for pane and sidecar reaping tests.
type paneReapEnv struct {
	observe         func() ([]Agent, bool, error)
	closePane       func(host, pane string) error
	hasLiveAsk      func(a *Agent) bool
	listClosed      func() ([]Bead, error)
	listReviewLoops func() ([]ReviewLoopState, error)
	listCouncils    func() ([]CouncilState, error)
	loadReviewLoop  func(id string) (ReviewLoopState, bool, error)
	loadCouncil     func(id string) (CouncilState, bool, error)
	selfPaneID      func() string
	sidecar         *sidecarReapEnv
}

// reaperProtectedAgents returns the normalized agent names that the reaper
// must NEVER close: the coordinator, the desk session, and quartermaster-exec
// (both configured and canonical names).
func reaperProtectedAgents(cfg Config) map[string]bool {
	protected := map[string]bool{
		agentName(coordinatorExecActor): true,
		agentName(toolName + "-desk"):   true,
		agentName(toolName + "-exec"):   true,
	}
	for _, name := range []string{cfg.CoordinatorName, cfg.deskName(), layer2Name(cfg)} {
		if n := strings.TrimSpace(name); n != "" {
			protected[agentName(n)] = true
		}
	}
	return protected
}

// planPaneReaps decides which marked finished panes to close now using grace.
// Idle marks are ignored unless planPaneReapsWithTTL is given a positive
// idleTTL.
func planPaneReaps(marks map[string]paneReapMark, agents map[string]Agent, protected map[string]bool, complete bool, now time.Time, grace time.Duration) ([]paneReapAction, map[string]paneReapMark) {
	return planPaneReapsWithTTL(marks, agents, protected, complete, now, grace, 0)
}

// planPaneReapsWithTTL decides which marked panes to close now. It returns the
// close actions plus the marks to keep:
//   - Protected agents are always dropped and never closed.
//   - Finished marks use finishedGrace; idle marks use idleTTL (and are
//     dropped without closing when idleTTL <= 0).
//   - Only an affirmatively at-rest agent (idle or done) is closable: working,
//     blocked, waiting, unknown and empty statuses all refuse closure.
//   - Focused panes are never closed. For finished marks the mark is retained;
//     for idle marks focus clears the mark so a full fresh idleTTL starts once
//     the operator leaves the pane.
//   - A replacement pane (Pane or Host changed) or new turn activity on an
//     idle mark (Seq changed) restarts a fresh window from now.
//   - An agent missing from the listing keeps its mark while !complete (and
//     for finished marks until finishedGrace elapses) so one incomplete
//     discovery cannot drop a mark prematurely.
func planPaneReapsWithTTL(marks map[string]paneReapMark, agents map[string]Agent, protected map[string]bool, complete bool, now time.Time, finishedGrace, idleTTL time.Duration) ([]paneReapAction, map[string]paneReapMark) {
	keep := map[string]paneReapMark{}
	var actions []paneReapAction
	for id, mark := range marks {
		name := agentName(id)
		if protected[name] {
			continue
		}
		wait := finishedGrace
		if mark.isIdle() {
			if idleTTL <= 0 {
				continue
			}
			wait = idleTTL
		}
		a, ok := agents[name]
		if !ok {
			if mark.isIdle() {
				if !complete {
					keep[id] = mark
				}
				continue
			}
			if !complete || now.Sub(mark.Since) < wait {
				keep[id] = mark
			}
			continue
		}
		if a.PaneID == "" || a.Backend == rpcBackend {
			continue // no terminal pane to close
		}
		switch {
		case mark.Pane != "" && (mark.Pane != a.PaneID || mark.Host != a.Host):
			// A replacement pane under the same name has not earned
			// the old pane's grace/TTL; start its own from now.
			keep[id] = paneReapMark{Since: now, Reason: mark.Reason, Class: mark.Class, Pane: a.PaneID, Host: a.Host, Seq: a.Seq}
		case mark.isIdle() && mark.Seq != 0 && a.Seq != 0 && mark.Seq != a.Seq:
			// New turn/state activity on the same pane restarts its idle TTL.
			keep[id] = paneReapMark{Since: now, Reason: mark.Reason, Class: mark.Class, Pane: a.PaneID, Host: a.Host, Seq: a.Seq}
		case a.Focused:
			// Never close the pane the operator is looking at. Idle marks
			// clear so a full idle TTL restarts after unfocus without churning
			// TickerState every tick.
			if !mark.isIdle() {
				keep[id] = bindMark(mark, a)
			}
		case !agentReady(&a):
			// Not affirmatively at rest. Working/blocked/unknown resets an
			// idle mark; finished marks keep waiting until the agent settles.
			if !mark.isIdle() {
				keep[id] = bindMark(mark, a)
			}
		case now.Sub(mark.Since) < wait:
			keep[id] = bindMarkWithSeq(mark, a)
		default:
			actions = append(actions, paneReapAction{
				Bead:   id,
				Pane:   a.PaneID,
				Host:   a.Host,
				Reason: mark.Reason,
				Class:  mark.Class,
				Seq:    a.Seq,
			})
		}
	}
	sort.Slice(actions, func(i, j int) bool { return actions[i].Bead < actions[j].Bead })
	return actions, keep
}

// bindMark records the pane identity a mark's grace belongs to, once
// the planner has seen the pane.
func bindMark(mark paneReapMark, a Agent) paneReapMark {
	mark.Pane = a.PaneID
	mark.Host = a.Host
	return mark
}

func bindMarkWithSeq(mark paneReapMark, a Agent) paneReapMark {
	mark = bindMark(mark, a)
	if mark.isIdle() && mark.Seq == 0 {
		mark.Seq = a.Seq
	}
	return mark
}

// graceStart anchors the grace period at first observation: the later
// of the finishing event and now. A bead that finished while the
// ticker was down therefore still gets its full readable window, and a
// future-stamped event (clock skew) cannot shorten it below zero.
func graceStart(event, now time.Time) time.Time {
	if event.After(now) {
		return event
	}
	return now
}

// closedReapMark is the mark for a bead the ticker saw leave the active
// set closed (or discovered closed during a sweep): reviewer and verifier
// role beads close when their work completes, implementer beads when their
// PR merged or the work ended.
func closedReapMark(b Bead, prev Snapshot, now time.Time) (paneReapMark, bool) {
	if b.Status != StatusClosed {
		return paneReapMark{}, false
	}
	since := graceStart(b.ClosedAt, now)
	reason := "closed"
	if role, err := beadRole(b); err == nil && (role == "reviewer" || role == "verifier") {
		reason = "role done"
	} else if prev.PRState == "MERGED" {
		reason = "merged"
	}
	return paneReapMark{Since: since, Reason: reason, Class: paneReapClassFinished}, true
}

// mergedReapMark is the mark for a still-open thread whose delivery
// has merged: the work is delivered even though the bead has not been
// closed yet. It mirrors the thread derivation's merged case — an
// earlier PR merged behind a still-open or closed-unmerged picked PR, or
// open children still to deliver, means the worker is mid-flight and its
// pane must survive idle gaps between turns. Rolling-out threads likewise
// keep their pane until the bead closes.
func mergedReapMark(t Thread, now time.Time) (paneReapMark, bool) {
	// A thread waiting on a human is not finished, even with a merged
	// PR: the answer may send the worker back to work in this pane.
	if t.Bead.Status == StatusNeedsMe || t.derived().group() == GroupNeedsYou {
		return paneReapMark{}, false
	}
	if t.derived().RollingOut || t.OpenChildren > 0 {
		return paneReapMark{}, false
	}
	// Picked PR must be nil or MERGED (not OPEN or CLOSED-unmerged).
	if t.PR != nil && t.PR.State != "MERGED" {
		return paneReapMark{}, false
	}
	var mark paneReapMark
	switch {
	case len(t.Merged) > 0:
		mark = paneReapMark{Since: graceStart(t.Merged[0].MergedAt, now), Reason: "merged", Class: paneReapClassFinished}
	case t.PR != nil && t.PR.State == "MERGED":
		mark = paneReapMark{Since: graceStart(t.PR.MergedAt, now), Reason: "merged", Class: paneReapClassFinished}
	default:
		return paneReapMark{}, false
	}
	if t.Agent != nil && t.Agent.PaneID != "" {
		mark = bindMark(mark, *t.Agent)
	}
	return mark, true
}

// idleReapMark returns an idle-TTL reap mark for a still-open worker pane that
// is affirmatively at rest (idle/done), unfocused, has no live terminal prompt
// or pi control-socket approval ask, and has no immediate queued ticker work.
func idleReapMark(cfg ReaperConfig, th Thread, snap Snapshot, hasLiveAsk bool, now time.Time) (paneReapMark, bool) {
	if !cfg.enabled() || cfg.idleTTL() <= 0 {
		return paneReapMark{}, false
	}
	if th.Agent == nil || th.Agent.PaneID == "" || th.Agent.Backend == rpcBackend {
		return paneReapMark{}, false
	}
	if th.Agent.Focused || !agentReady(th.Agent) {
		return paneReapMark{}, false
	}
	if th.Prompt != nil || hasLiveAsk {
		return paneReapMark{}, false
	}
	if len(snap.Pending) > 0 || !snap.StallNextAt.IsZero() || snap.Relaunch {
		return paneReapMark{}, false
	}
	var reason string
	switch {
	case th.Bead.Status == StatusNeedsMe:
		if !cfg.reapNeedsMe() {
			return paneReapMark{}, false
		}
		reason = "idle needs_me"
	case th.Bead.Status == StatusBlocked || th.derived().Kind == ThreadBlocked:
		if !cfg.reapBlocked() {
			return paneReapMark{}, false
		}
		reason = "idle blocked"
	case th.Bead.Status == StatusInProgress || th.Bead.Status == StatusOpen:
		if !cfg.reapIdle() {
			return paneReapMark{}, false
		}
		if th.derived().RollingOut && hasActiveWorkflowRun(th.Runs) {
			return paneReapMark{}, false
		}
		if th.Agent.Status == "done" {
			reason = "idle done"
		} else {
			reason = "idle"
		}
	default:
		return paneReapMark{}, false
	}
	return paneReapMark{
		Since:  now,
		Reason: reason,
		Class:  paneReapClassIdle,
		Pane:   th.Agent.PaneID,
		Host:   th.Agent.Host,
		Seq:    th.Agent.Seq,
	}, true
}

func hasActiveWorkflowRun(runs []Run) bool {
	for _, r := range runs {
		if r.Status != "completed" {
			return true
		}
	}
	return false
}

// reviewLoopKeepsActiveReviewer reports whether rl's current ReviewerBead is
// still needed for an active or reusable review round (pending review, or
// changes_requested below the round cap where round N+1 reuses ReviewerBead
// via tell). Unknown states fail closed and keep the reviewer.
func reviewLoopKeepsActiveReviewer(rl ReviewLoopState) bool {
	switch rl.State {
	case reviewStateApproved, reviewStateEscalated:
		return false
	case reviewStateChanges:
		return !reviewRoundCapReached(rl.CurrentRound, rl.MaxRounds)
	default:
		return true
	}
}

// supersededReviewBeads returns reviewer helper bead IDs from a review loop
// that are no longer the active or reusable reviewer (prior rounds, completed
// or capped reviews, or pending-resolve helpers).
func supersededReviewBeads(rl ReviewLoopState) []string {
	keepActive := reviewLoopKeepsActiveReviewer(rl)
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || id == rl.Bead || seen[id] {
			return
		}
		if keepActive && id == rl.ReviewerBead {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, rb := range rl.SpawnedReviewers {
		add(rb)
	}
	for _, rb := range rl.PendingResolveBeads {
		add(rb)
	}
	if !keepActive && rl.ReviewerSpawned && rl.ReviewerBead != "" {
		add(rl.ReviewerBead)
	}
	sort.Strings(out)
	return out
}

// allReviewHelperBeads returns every reviewer helper bead ID spawned for a
// review loop (used when the parent target bead itself is closed/resolved).
// Externally attached non-spawned --reviewer beads are excluded.
func allReviewHelperBeads(rl ReviewLoopState) []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || id == rl.Bead || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	if rl.ReviewerSpawned {
		add(rl.ReviewerBead)
	}
	for _, rb := range rl.SpawnedReviewers {
		add(rb)
	}
	for _, rb := range rl.PendingResolveBeads {
		add(rb)
	}
	sort.Strings(out)
	return out
}

func councilRunTerminal(status string) bool {
	return status == councilRunSubmitted || status == councilRunFailed || status == councilRunTimedOut || status == councilRunCanceled
}

// supersededCouncilBeads returns council member/chair helper bead IDs whose
// work is terminal, pending deferred resolve, or whose council is no longer
// active.
func supersededCouncilBeads(cs CouncilState) []string {
	active := cs.isActive()
	activeHelpers := map[string]bool{}
	if active {
		for _, m := range cs.Members {
			if !councilRunTerminal(m.Status) {
				if id := strings.TrimSpace(m.HelperBead); id != "" {
					activeHelpers[id] = true
				}
			}
		}
		if id := strings.TrimSpace(cs.Chair.HelperBead); id != "" {
			activeHelpers[id] = true
		}
	}
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || id == cs.Bead || seen[id] || activeHelpers[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, m := range cs.Members {
		if !active || councilRunTerminal(m.Status) {
			add(m.HelperBead)
		}
	}
	if !active {
		add(cs.Chair.HelperBead)
	}
	for _, rb := range cs.PendingResolveBeads {
		add(rb)
	}
	sort.Strings(out)
	return out
}

// allCouncilHelperBeads returns every member, chair, and pending-resolve helper
// bead ID created for a council (used when the target bead itself is
// closed/resolved).
func allCouncilHelperBeads(cs CouncilState) []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || id == cs.Bead || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, m := range cs.Members {
		add(m.HelperBead)
	}
	add(cs.Chair.HelperBead)
	for _, rb := range cs.PendingResolveBeads {
		add(rb)
	}
	sort.Strings(out)
	return out
}

func preserveMarkSince(prev paneReapMark, prevSeen bool, next paneReapMark) paneReapMark {
	if !prevSeen || !prev.Since.Before(next.Since) {
		return next
	}
	if prev.isIdle() != next.isIdle() {
		return next
	}
	samePane := prev.Pane == "" || next.Pane == "" || (prev.Pane == next.Pane && prev.Host == next.Host)
	if !samePane {
		return next
	}
	if next.isIdle() && prev.Seq != 0 && next.Seq != 0 && prev.Seq != next.Seq {
		return next
	}
	next.Since = prev.Since
	if next.Pane == "" {
		next.Pane, next.Host = prev.Pane, prev.Host
	}
	return next
}

// reapPanes refreshes reap marks from this pass's threads and closes every
// pane the planner releases. Callers that also hold all non-closed beads
// (such as Ticker.once) call reapPanesWithAll so untracked closed beads and
// idle open-bead panes are swept in the same pass.
func (t Ticker) reapPanes(st *TickerState, threads []Thread, agents map[string]Agent, complete bool, prompted map[string]bool, now time.Time) {
	t.reapPanesWithAll(st, threads, nil, false, agents, complete, prompted, now)
}

func (t Ticker) reapPanesWithAll(st *TickerState, threads []Thread, allBeads []Bead, hasAllBeads bool, agents map[string]Agent, complete bool, prompted map[string]bool, now time.Time) {
	if !t.cfg.Reaper.enabled() {
		return
	}
	if st.PaneReaps == nil {
		st.PaneReaps = map[string]paneReapMark{}
	}
	protected := reaperProtectedAgents(t.cfg)

	activeIDs := map[string]bool{}
	nonClosedByAgent := map[string]bool{}
	for _, th := range threads {
		activeIDs[th.Bead.ID] = true
		nonClosedByAgent[agentName(th.Bead.ID)] = true
	}
	for _, b := range allBeads {
		nonClosedByAgent[agentName(b.ID)] = true
	}

	hasClosableAgent := false
	for _, a := range agents {
		if a.Name != "" && !protected[a.Name] && a.PaneID != "" && a.Backend != rpcBackend {
			hasClosableAgent = true
			break
		}
	}

	// Collect superseded review/council helper beads up front so a superseded
	// helper still present in active threads keeps its finished mark cleanly
	// across ticks instead of oscillating with idleReapMark.
	var supersededHelpers map[string]string
	if hasClosableAgent {
		supersededHelpers = t.collectSupersededHelpers(threads, agents, protected, prompted)
	}

	// 1. Refresh marks for active threads (merged / superseded beats idle).
	for _, th := range threads {
		id := th.Bead.ID
		if prompted[id] {
			delete(st.PaneReaps, id)
			continue
		}
		if reason, ok := supersededHelpers[id]; ok {
			mark := paneReapMark{Since: now, Reason: reason, Class: paneReapClassFinished}
			if th.Agent != nil && th.Agent.PaneID != "" {
				mark = bindMark(mark, *th.Agent)
			}
			prev, seen := st.PaneReaps[id]
			st.PaneReaps[id] = preserveMarkSince(prev, seen, mark)
			continue
		}
		if mark, ok := mergedReapMark(th, now); ok {
			prev, seen := st.PaneReaps[id]
			st.PaneReaps[id] = preserveMarkSince(prev, seen, mark)
			continue
		}
		hasAsk := false
		if th.Agent != nil && agentReady(th.Agent) && !th.Agent.Focused && th.Agent.Backend != rpcBackend && th.Agent.PaneID != "" {
			hasAsk = t.paneHasLiveAsk(th.Agent)
		}
		if mark, ok := idleReapMark(t.cfg.Reaper, th, st.Threads[id], hasAsk, now); ok {
			prev, seen := st.PaneReaps[id]
			st.PaneReaps[id] = preserveMarkSince(prev, seen, mark)
			continue
		}
		delete(st.PaneReaps, id)
	}

	// 2. Refresh idle marks for non-active open beads that still hold a Herdr pane.
	for _, b := range allBeads {
		if activeIDs[b.ID] || b.Status != StatusOpen {
			continue
		}
		if _, isSuperseded := supersededHelpers[b.ID]; isSuperseded {
			continue
		}
		a, ok := agents[agentName(b.ID)]
		if !ok || protected[a.Name] || a.PaneID == "" || a.Backend == rpcBackend {
			continue
		}
		if prompted[b.ID] {
			delete(st.PaneReaps, b.ID)
			continue
		}
		hasAsk := agentReady(&a) && !a.Focused && t.paneHasLiveAsk(&a)
		th := Thread{Bead: b, Agent: &a}.derive()
		if mark, ok := idleReapMark(t.cfg.Reaper, th, st.Threads[b.ID], hasAsk, now); ok {
			prev, seen := st.PaneReaps[b.ID]
			st.PaneReaps[b.ID] = preserveMarkSince(prev, seen, mark)
		} else if prev, seen := st.PaneReaps[b.ID]; seen && prev.isIdle() {
			delete(st.PaneReaps, b.ID)
		}
	}

	// 3. Apply superseded reviewer/council helper marks for helpers outside active threads.
	for hid, reason := range supersededHelpers {
		if activeIDs[hid] {
			continue
		}
		a, ok := agents[agentName(hid)]
		if !ok || a.PaneID == "" || a.Backend == rpcBackend {
			continue
		}
		mark := bindMark(paneReapMark{Since: now, Reason: reason, Class: paneReapClassFinished}, a)
		prev, seen := st.PaneReaps[hid]
		st.PaneReaps[hid] = preserveMarkSince(prev, seen, mark)
	}

	// 4. Periodically sweep lingering Herdr panes belonging to closed beads
	// that were never seen in st.Threads (e.g. closed while ticker was down).
	finishedGrace := t.cfg.Reaper.finishedGrace()
	closedBeads := map[string]bool{}
	if hasAllBeads && hasClosableAgent {
		for id := range t.markUntrackedClosedPanes(st, agents, nonClosedByAgent, protected, now) {
			if m, hasMark := st.PaneReaps[id]; !hasMark || now.Sub(m.Since) >= finishedGrace {
				closedBeads[id] = true
			}
		}
	}
	for id, m := range st.PaneReaps {
		if !m.isIdle() && now.Sub(m.Since) >= finishedGrace &&
			(m.Reason == "closed" || m.Reason == "role done" || m.Reason == "superseded review" || m.Reason == "superseded helper") {
			closedBeads[id] = true
		}
	}

	// 5. Plan and execute guarded closes.
	actions, keep := planPaneReapsWithTTL(st.PaneReaps, agents, protected, complete, now, finishedGrace, t.cfg.Reaper.idleTTL())
	marks := st.PaneReaps
	st.PaneReaps = keep
	justReaped := map[string]bool{}
	refused := map[string]bool{}
	for _, act := range actions {
		if !t.reapGuardWithProtected(act, protected) {
			// Fresh state does not prove this exact pane is still eligible;
			// keep the mark and refuse sidecar reaping for this bead too.
			st.PaneReaps[act.Bead] = marks[act.Bead]
			refused[act.Bead] = true
			delete(closedBeads, act.Bead)
			continue
		}
		if err := t.closeReapedPane(act); err != nil {
			t.logf("reap pane %s (%s): %v", act.Bead, act.Reason, err)
			st.PaneReaps[act.Bead] = marks[act.Bead]
			refused[act.Bead] = true
			delete(closedBeads, act.Bead)
			continue
		}
		justReaped[act.Bead] = true
		kind := "finished"
		if act.Class == paneReapClassIdle {
			kind = "idle"
		}
		t.logf("reaped %s pane for %s (%s); worktree and session logs kept", kind, act.Bead, act.Reason)
	}
	// Any finished mark still retained in st.PaneReaps (grace not elapsed,
	// focused, working, replacement pane, incomplete listing, or refused)
	// stays alive on this tick and must not lose its sidecar via closedBeads.
	for id, m := range st.PaneReaps {
		if !m.isIdle() {
			delete(closedBeads, id)
		}
	}

	// 6. Sweep stale/orphaned agy ACP sidecars and stale keyring sentinels.
	t.sweepAgySidecars(st, threads, protected, prompted, closedBeads, justReaped, refused, now)
}

func (t Ticker) logf(format string, args ...any) {
	if t.log != nil {
		t.log.Printf(format, args...)
	}
}

func (t Ticker) paneHasLiveAsk(a *Agent) bool {
	if a == nil {
		return false
	}
	if t.paneReapEnv != nil && t.paneReapEnv.hasLiveAsk != nil {
		return t.paneReapEnv.hasLiveAsk(a)
	}
	ask, ok, err := piAskOf(t.herdr.hostName(), a)
	return ok && (err != nil || ask != nil)
}

func (t Ticker) selfPaneID() string {
	if t.paneReapEnv != nil && t.paneReapEnv.selfPaneID != nil {
		return strings.TrimSpace(t.paneReapEnv.selfPaneID())
	}
	return strings.TrimSpace(os.Getenv("HERDR_PANE_ID"))
}

func (t Ticker) loadReviewLoopForReap(id string) (ReviewLoopState, bool, error) {
	if t.paneReapEnv != nil && t.paneReapEnv.loadReviewLoop != nil {
		return t.paneReapEnv.loadReviewLoop(id)
	}
	return loadReviewLoop(id)
}

func (t Ticker) loadCouncilForReap(id string) (CouncilState, bool, error) {
	if t.paneReapEnv != nil && t.paneReapEnv.loadCouncil != nil {
		return t.paneReapEnv.loadCouncil(id)
	}
	return loadCouncil(id)
}

func (t Ticker) listClosedForReap() ([]Bead, error) {
	if t.paneReapEnv != nil && t.paneReapEnv.listClosed != nil {
		return t.paneReapEnv.listClosed()
	}
	return t.beads.list("--status", StatusClosed, "--brief")
}

func (t Ticker) listReviewLoopsForReap(threads []Thread) []ReviewLoopState {
	if t.paneReapEnv != nil && t.paneReapEnv.listReviewLoops != nil {
		list, err := t.paneReapEnv.listReviewLoops()
		if err != nil {
			t.logf("reap list review loops: %v", err)
			return nil
		}
		return list
	}
	if t.paneReapEnv != nil && t.paneReapEnv.loadReviewLoop != nil {
		var list []ReviewLoopState
		for _, th := range threads {
			if rl, ok, err := t.paneReapEnv.loadReviewLoop(th.Bead.ID); err == nil && ok {
				list = append(list, rl)
			}
		}
		return list
	}
	list, err := listReviewLoops()
	if err != nil {
		t.logf("reap list review loops: %v", err)
		return nil
	}
	return list
}

func (t Ticker) listCouncilsForReap(threads []Thread) []CouncilState {
	if t.paneReapEnv != nil && t.paneReapEnv.listCouncils != nil {
		list, err := t.paneReapEnv.listCouncils()
		if err != nil {
			t.logf("reap list councils: %v", err)
			return nil
		}
		return list
	}
	if t.paneReapEnv != nil && t.paneReapEnv.loadCouncil != nil {
		var list []CouncilState
		for _, th := range threads {
			if cs, ok, err := t.paneReapEnv.loadCouncil(th.Bead.ID); err == nil && ok {
				list = append(list, cs)
			}
		}
		return list
	}
	list, err := listCouncils()
	if err != nil {
		t.logf("reap list councils: %v", err)
		return nil
	}
	return list
}

func (t Ticker) collectSupersededHelpers(threads []Thread, agents map[string]Agent, protected, prompted map[string]bool) map[string]string {
	loops := t.listReviewLoopsForReap(threads)
	councils := t.listCouncilsForReap(threads)

	activeHelpers := map[string]bool{}
	for _, rl := range loops {
		if reviewLoopKeepsActiveReviewer(rl) {
			if id := strings.TrimSpace(rl.ReviewerBead); id != "" {
				activeHelpers[id] = true
			}
		}
	}
	for _, cs := range councils {
		if !cs.isActive() {
			continue
		}
		for _, m := range cs.Members {
			if !councilRunTerminal(m.Status) {
				if id := strings.TrimSpace(m.HelperBead); id != "" {
					activeHelpers[id] = true
				}
			}
		}
		if id := strings.TrimSpace(cs.Chair.HelperBead); id != "" {
			activeHelpers[id] = true
		}
	}

	out := map[string]string{}
	record := func(hid, reason string) {
		if prompted[hid] || activeHelpers[hid] {
			return
		}
		name := agentName(hid)
		if protected[name] {
			return
		}
		a, ok := agents[name]
		if !ok || a.PaneID == "" || a.Backend == rpcBackend {
			return
		}
		if _, exists := out[hid]; !exists {
			out[hid] = reason
		}
	}
	for _, rl := range loops {
		for _, hid := range supersededReviewBeads(rl) {
			record(hid, "superseded review")
		}
	}
	for _, cs := range councils {
		for _, hid := range supersededCouncilBeads(cs) {
			record(hid, "superseded helper")
		}
	}
	return out
}

func (t Ticker) markUntrackedClosedPanes(st *TickerState, agents map[string]Agent, nonClosedByAgent, protected map[string]bool, now time.Time) map[string]bool {
	markedByAgent := map[string]bool{}
	for id := range st.PaneReaps {
		markedByAgent[agentName(id)] = true
	}
	var unmatched []string
	for name, a := range agents {
		if name == "" || protected[name] || a.PaneID == "" || a.Backend == rpcBackend {
			continue
		}
		if nonClosedByAgent[name] || markedByAgent[name] {
			continue
		}
		unmatched = append(unmatched, name)
	}
	if len(unmatched) == 0 {
		return map[string]bool{}
	}
	sort.Strings(unmatched)
	if !t.reapGate.closedSweepNeeded(unmatched, now, t.cfg.Reaper.sidecarInterval()) {
		return map[string]bool{}
	}
	closed, err := t.listClosedForReap()
	if err != nil {
		t.logf("reap closed sweep: %v", err)
		return map[string]bool{}
	}
	closedByAgent := map[string]Bead{}
	closedIDs := map[string]bool{}
	for _, b := range closed {
		if b.Status != StatusClosed {
			continue
		}
		closedByAgent[agentName(b.ID)] = b
		closedIDs[b.ID] = true
	}
	var nonBeadNames []string
	for _, name := range unmatched {
		b, ok := closedByAgent[name]
		if !ok {
			nonBeadNames = append(nonBeadNames, name)
			continue
		}
		if mark, ok := closedReapMark(b, Snapshot{}, now); ok {
			a := agents[name]
			mark = bindMark(mark, a)
			prev, seen := st.PaneReaps[b.ID]
			st.PaneReaps[b.ID] = preserveMarkSince(prev, seen, mark)
		}
	}
	t.reapGate.recordClosedSweep(nonBeadNames, now)
	return closedIDs
}

// reapGuard re-reads the agent listing immediately before a close and
// reports whether it still shows the action's exact pane, on the same
// host, unfocused and affirmatively at rest, with no live pi ask prompt and
// (for idle marks) unchanged state_change_seq. Any doubt fails closed.
func (t Ticker) reapGuard(act paneReapAction) bool {
	return t.reapGuardWithProtected(act, reaperProtectedAgents(t.cfg))
}

func (t Ticker) observeForReap() ([]Agent, bool, error) {
	observe := t.paneReapObserve
	if observe == nil && t.paneReapEnv != nil && t.paneReapEnv.observe != nil {
		observe = t.paneReapEnv.observe
	}
	if observe == nil {
		observe = t.herdr.observedAgents
	}
	return observe()
}

func localAgentsByName(list []Agent) map[string]Agent {
	byName := make(map[string]Agent, len(list))
	for _, a := range list {
		if a.Name == "" {
			continue
		}
		if a.Host != "" && a.Host != localHost {
			continue
		}
		byName[a.Name] = a
	}
	return byName
}

func (t Ticker) reapGuardWithProtected(act paneReapAction, protected map[string]bool) bool {
	targetName := agentName(act.Bead)
	if protected[targetName] {
		return false
	}
	if selfPane := t.selfPaneID(); selfPane != "" && act.Pane == selfPane {
		return false
	}
	fresh, complete, err := t.observeForReap()
	if err != nil || !complete {
		return false
	}
	for _, a := range fresh {
		if a.Name != targetName || a.PaneID != act.Pane || a.Host != act.Host {
			continue
		}
		if a.Backend == rpcBackend || a.Focused || !agentReady(&a) {
			return false
		}
		if act.Class == paneReapClassIdle && a.Seq != act.Seq {
			return false
		}
		if t.paneHasLiveAsk(&a) {
			return false
		}
		return true
	}
	return false
}

func (t Ticker) closeReapedPane(act paneReapAction) error {
	if t.paneReapClose != nil {
		return t.paneReapClose(act.Host, act.Pane)
	}
	if t.paneReapEnv != nil && t.paneReapEnv.closePane != nil {
		return t.paneReapEnv.closePane(act.Host, act.Pane)
	}
	return t.cfg.herdrOn(t.herdr, act.Host).PaneClose(act.Pane)
}

// reapClosedBeadPanes immediately closes eligible unfocused idle/done Herdr
// panes belonging to beadID and any review/council helper beads spawned for
// it, plus any leaked agy ACP sidecars for those beads. Called best-effort
// after `quartermaster close` and `quartermaster resolve` when
// [reaper] reap_on_close is enabled. Never closes the caller's own pane,
// protected panes, working/focused/live-ask panes, or native pi-rpc workers,
// and never deletes worktrees, branches, or session transcripts.
func reapClosedBeadPanes(cfg Config, h Herdr, beadID string, w io.Writer) {
	if !cfg.Reaper.reapOnClose() {
		return
	}
	reapClosedBeadPanesWithEnv(cfg, h, nil, beadID, time.Now(), w)
}

func reapClosedBeadPanesWithEnv(cfg Config, h Herdr, env *paneReapEnv, beadID string, now time.Time, w io.Writer) int {
	if !cfg.Reaper.reapOnClose() || strings.TrimSpace(beadID) == "" {
		return 0
	}
	tk := Ticker{cfg: cfg, herdr: h, paneReapEnv: env}
	protected := reaperProtectedAgents(cfg)

	type candidate struct {
		bead   string
		reason string
	}
	seen := map[string]bool{}
	var cands []candidate
	add := func(id, reason string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] || protected[agentName(id)] {
			return
		}
		seen[id] = true
		cands = append(cands, candidate{bead: id, reason: reason})
	}
	add(beadID, "closed")
	if rl, ok, err := tk.loadReviewLoopForReap(beadID); err == nil && ok {
		for _, hid := range allReviewHelperBeads(rl) {
			add(hid, "superseded review")
		}
	}
	if cs, ok, err := tk.loadCouncilForReap(beadID); err == nil && ok {
		for _, hid := range allCouncilHelperBeads(cs) {
			add(hid, "superseded helper")
		}
	}

	fresh, complete, err := tk.observeForReap()
	if err != nil || !complete {
		return 0
	}
	byName := localAgentsByName(fresh)

	reapedCount := 0
	closedSet := map[string]bool{}
	justReaped := map[string]bool{}
	refused := map[string]bool{}
	selfPane := tk.selfPaneID()
	for _, c := range cands {
		a, ok := byName[agentName(c.bead)]
		if ok {
			if a.Backend == rpcBackend || a.Focused || !agentReady(&a) || (selfPane != "" && a.PaneID == selfPane) || tk.paneHasLiveAsk(&a) {
				refused[c.bead] = true
				continue
			}
			if a.PaneID != "" {
				act := paneReapAction{
					Bead:   c.bead,
					Pane:   a.PaneID,
					Host:   a.Host,
					Reason: c.reason,
					Class:  paneReapClassFinished,
				}
				if !tk.reapGuardWithProtected(act, protected) {
					refused[c.bead] = true
					continue
				}
				if err := tk.closeReapedPane(act); err != nil {
					refused[c.bead] = true
					continue
				}
				reapedCount++
				justReaped[c.bead] = true
				closedSet[c.bead] = true
				if w != nil {
					fmt.Fprintf(w, "reaped pane %s for %s (%s); worktree and session logs kept\n", act.Pane, act.Bead, act.Reason)
				}
				continue
			}
		}
		closedSet[c.bead] = true
	}

	// Targeted sidecar cleanup strictly scoped to this bead and its helpers.
	if senv, ok := tk.effectiveSidecarEnv(); ok && cfg.Reaper.sidecarTTL() > 0 {
		reapedSidecars := 0
		if senv.listSidecars != nil && senv.verifySidecar != nil && senv.terminate != nil {
			if procs, perr := senv.listSidecars(now); perr == nil {
				var scoped []agySidecarProc
				for _, p := range procs {
					if closedSet[p.Bead] || justReaped[p.Bead] {
						scoped = append(scoped, p)
					}
				}
				if len(scoped) > 0 {
					freshAgents := map[string]Agent{}
					freshComplete := false
					if freshList, okComplete, oerr := tk.observeForReap(); oerr == nil {
						freshAgents = localAgentsByName(freshList)
						freshComplete = okComplete
					}
					acts := planSidecarReaps(sidecarPlanInput{
						Procs:          scoped,
						Agents:         freshAgents,
						AgentsComplete: freshComplete,
						Protected:      protected,
						ClosedBeads:    closedSet,
						JustReaped:     justReaped,
						Refused:        refused,
						HasLiveAsk:     tk.paneHasLiveAsk,
						IsRPCBead:      senv.isRPCBead,
						PIDAlive:       senv.pidAlive,
						SelfPID:        senv.selfPID,
						SelfPaneID:     senv.selfPaneID,
						ProtectedDirs:  senv.protectedDirs,
						FinishedGrace:  cfg.Reaper.finishedGrace(),
						SidecarTTL:     cfg.Reaper.sidecarTTL(),
						Now:            now,
					})
					for _, act := range acts {
						if senv.verifySidecar == nil || !senv.verifySidecar(act) {
							continue
						}
						if err := senv.terminate(act.PID); err != nil {
							continue
						}
						reapedSidecars++
						if w != nil {
							fmt.Fprintf(w, "reaped stale agy sidecar pid %d for %s (%s)\n", act.PID, act.Bead, act.Reason)
						}
					}
				}
			}
		}
		if reapedCount > 0 || reapedSidecars > 0 {
			_, _ = cleanStaleKeyringSentinel(senv.sentinelPath, true, cfg.Reaper.finishedGrace(), now)
		}
	}

	return reapedCount
}

// ---------------------------------------------------------------------------
// Stale agy ACP sidecar cleanup & antigravity-keyring-unavailable mitigation
// ---------------------------------------------------------------------------

// agySidecarProc describes one running `agy acp --gemini-dir <dir>` process.
type agySidecarProc struct {
	PID              int
	PPID             int
	OwnerPID         int // owning pi PID parsed from acp-home-<pid>-* / agy-home-<pid>-*
	StartTicks       uint64
	Age              time.Duration
	GeminiDir        string
	Bead             string // QUARTERMASTER_BEAD from process environ
	Role             string // QUARTERMASTER_ROLE from process environ
	CoordinatorLayer string // QUARTERMASTER_LAYER or legacy QUARTERMASTER_COORDINATOR_LAYER
	RPCWorker        bool   // QUARTERMASTER_RPC / QUARTERMASTER_RPC_PARK_FILE / QUARTERMASTER_RPC_HANDOFF_FILE
	InboxRunner      bool   // QUARTERMASTER_INBOX_RUNNER
	Verifier         bool   // QUARTERMASTER_VERIFIER
	PaneID           string // HERDR_PANE_ID from process environ
	Cwd              string
}

type sidecarReapAction struct {
	PID        int
	Bead       string
	GeminiDir  string
	Reason     string
	StartTicks uint64
}

type sidecarReapEnv struct {
	listSidecars  func(now time.Time) ([]agySidecarProc, error)
	verifySidecar func(act sidecarReapAction) bool
	terminate     func(pid int) error
	pidAlive      func(pid int) bool
	isRPCBead     func(id string) bool
	sentinelPath  string
	selfPID       int
	selfPaneID    string
	protectedDirs []string
}

func defaultAntigravityKeyringSentinelPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli", "cache", antigravityKeyringSentinelName)
}

func sidecarTempDirs() []string {
	var dirs []string
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		clean := filepath.Clean(d)
		dirs = append(dirs, clean)
		if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
			rClean := filepath.Clean(resolved)
			if rClean != clean {
				dirs = append(dirs, rClean)
			}
		}
	}
	add(os.TempDir())
	add("/tmp")
	return dirs
}

func evalOrCleanPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(p)
}

func pathWithinTempDirs(p string, tempDirs []string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return pathWithinAnyDir(p, tempDirs) || pathWithinAnyDir(evalOrCleanPath(p), tempDirs)
}

func liveSidecarAllowed(h Herdr, statePath, beadsDir string, tempDirs []string) bool {
	return liveSidecarAllowedWith(h, statePath, beadsDir, tempDirs, exec.LookPath)
}

// liveSidecarAllowedWith permits live host /proc sidecar scanning and keyring
// sentinel cleanup for real local Herdr sessions (including real installed
// HERDR_BIN_PATH such as /usr/bin/herdr) while rejecting remote hosts,
// zero-value Herdr clients, and synthetic/temp-dir test stubs.
func liveSidecarAllowedWith(h Herdr, statePath, beadsDir string, tempDirs []string, lookPath func(string) (string, error)) bool {
	if h.machine != "" || h.hostName() != localHost {
		return false
	}
	bin := strings.TrimSpace(h.bin)
	if bin == "" {
		return false
	}
	binPath := bin
	if !filepath.IsAbs(binPath) {
		if lookPath == nil {
			return false
		}
		resolved, err := lookPath(binPath)
		if err != nil || strings.TrimSpace(resolved) == "" {
			return false
		}
		binPath = resolved
	}
	if pathWithinTempDirs(binPath, tempDirs) {
		return false
	}
	if sock := strings.TrimSpace(h.socket); sock != "" && pathWithinTempDirs(sock, tempDirs) {
		return false
	}
	if strings.TrimSpace(statePath) == "" || pathWithinTempDirs(statePath, tempDirs) {
		return false
	}
	if strings.TrimSpace(beadsDir) != "" && pathWithinTempDirs(beadsDir, tempDirs) {
		return false
	}
	return true
}

func (t Ticker) effectiveSidecarEnv() (sidecarReapEnv, bool) {
	if t.paneReapEnv != nil && t.paneReapEnv.sidecar != nil {
		env := *t.paneReapEnv.sidecar
		if env.pidAlive == nil {
			env.pidAlive = sidecarPIDAlive
		}
		if env.selfPaneID == "" {
			env.selfPaneID = t.selfPaneID()
		}
		return env, true
	}
	// Never scan live host /proc or touch ~/.gemini when Herdr is stubbed,
	// remote, or driven by synthetic test hooks.
	if t.paneReapObserve != nil || t.paneReapClose != nil || t.paneReapEnv != nil {
		return sidecarReapEnv{}, false
	}
	if !liveSidecarAllowed(t.herdr, stateDir(), t.beads.dir, sidecarTempDirs()) {
		return sidecarReapEnv{}, false
	}
	ownUID := os.Getuid()
	protectedDirs := []string{coordinatorHome()}
	if d := t.cfg.deskDir(); d != "" {
		protectedDirs = append(protectedDirs, d)
	}
	return sidecarReapEnv{
		listSidecars: func(time.Time) ([]agySidecarProc, error) {
			return readProcAgySidecars("/proc", ownUID)
		},
		verifySidecar: func(act sidecarReapAction) bool {
			return verifyProcAgySidecar("/proc", ownUID, act)
		},
		terminate: func(pid int) error {
			err := syscall.Kill(pid, syscall.SIGTERM)
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			return err
		},
		pidAlive:      sidecarPIDAlive,
		isRPCBead:     rpcExists,
		sentinelPath:  defaultAntigravityKeyringSentinelPath(),
		selfPID:       os.Getpid(),
		selfPaneID:    t.selfPaneID(),
		protectedDirs: protectedDirs,
	}, true
}

func sidecarPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (t Ticker) sweepAgySidecars(st *TickerState, threads []Thread, protected, prompted, closedBeads, justReaped, refused map[string]bool, now time.Time) {
	if t.cfg.Reaper.sidecarTTL() <= 0 {
		return
	}
	senv, ok := t.effectiveSidecarEnv()
	if !ok {
		return
	}
	if senv.listSidecars == nil || senv.verifySidecar == nil || senv.terminate == nil {
		return
	}
	due := len(justReaped) > 0 || t.reapGate.sidecarSweepDue(now, t.cfg.Reaper.sidecarInterval())
	if !due {
		return
	}
	t.reapGate.recordSidecarSweep(now)

	procs, err := senv.listSidecars(now)
	if err != nil {
		t.logf("reap agy sidecars: %v", err)
		return
	}
	var actions []sidecarReapAction
	if len(procs) > 0 {
		freshAgents := map[string]Agent{}
		freshComplete := false
		if freshList, okComplete, oerr := t.observeForReap(); oerr == nil {
			freshAgents = localAgentsByName(freshList)
			freshComplete = okComplete
		}
		actions = planSidecarReaps(sidecarPlanInput{
			Procs:          procs,
			Threads:        threads,
			Snapshots:      st.Threads,
			Marks:          st.PaneReaps,
			Agents:         freshAgents,
			AgentsComplete: freshComplete,
			Protected:      protected,
			Prompted:       prompted,
			ClosedBeads:    closedBeads,
			JustReaped:     justReaped,
			Refused:        refused,
			HasLiveAsk:     t.paneHasLiveAsk,
			IsRPCBead:      senv.isRPCBead,
			PIDAlive:       senv.pidAlive,
			SelfPID:        senv.selfPID,
			SelfPaneID:     senv.selfPaneID,
			ProtectedDirs:  senv.protectedDirs,
			FinishedGrace:  t.cfg.Reaper.finishedGrace(),
			SidecarTTL:     t.cfg.Reaper.sidecarTTL(),
			Now:            now,
		})
	}
	reaped := 0
	for _, act := range actions {
		if senv.verifySidecar == nil || !senv.verifySidecar(act) {
			continue
		}
		if err := senv.terminate(act.PID); err != nil {
			t.logf("reap agy sidecar pid %d (%s, %s): %v", act.PID, act.Bead, act.Reason, err)
			continue
		}
		reaped++
		t.logf("reaped stale agy sidecar pid %d for %s (%s)", act.PID, act.Bead, act.Reason)
	}
	cleared, serr := cleanStaleKeyringSentinel(senv.sentinelPath, reaped > 0 || len(justReaped) > 0, t.cfg.Reaper.finishedGrace(), now)
	if serr != nil {
		t.logf("reap keyring sentinel: %v", serr)
	} else if cleared {
		t.logf("removed stale %s sentinel", antigravityKeyringSentinelName)
	}
}

type sidecarPlanInput struct {
	Procs          []agySidecarProc
	Threads        []Thread
	Snapshots      map[string]Snapshot
	Marks          map[string]paneReapMark
	Agents         map[string]Agent
	AgentsComplete bool
	Protected      map[string]bool
	Prompted       map[string]bool
	ClosedBeads    map[string]bool
	JustReaped     map[string]bool
	Refused        map[string]bool
	HasLiveAsk     func(*Agent) bool
	IsRPCBead      func(string) bool
	PIDAlive       func(int) bool
	SelfPID        int
	SelfPaneID     string
	ProtectedDirs  []string
	FinishedGrace  time.Duration
	SidecarTTL     time.Duration
	Now            time.Time
}

// planSidecarReaps selects stale or orphaned `agy acp --gemini-dir` worker
// sidecar PIDs to terminate with SIGTERM. It strictly preserves coordinator,
// desk, quartermaster-exec, interactive agy/pi sessions (no QUARTERMASTER_BEAD),
// the caller's own process/pane, native pi-rpc workers, headless inbox runners,
// read-only verifiers, focused panes, refused panes, and any active working,
// blocked-at-prompt, in-review, ready-to-merge, checks-failing, or rolling-out
// worker.
func planSidecarReaps(in sidecarPlanInput) []sidecarReapAction {
	if in.SidecarTTL <= 0 || len(in.Procs) == 0 {
		return nil
	}
	threadByID := make(map[string]Thread, len(in.Threads))
	for _, th := range in.Threads {
		threadByID[th.Bead.ID] = th
	}
	protectedPanes := map[string]bool{}
	for name, a := range in.Agents {
		if in.Protected[name] && a.PaneID != "" {
			protectedPanes[a.PaneID] = true
		}
	}
	hasAsk := func(a *Agent) bool {
		if in.HasLiveAsk == nil || a == nil {
			return false
		}
		return in.HasLiveAsk(a)
	}
	pidAlive := in.PIDAlive
	if pidAlive == nil {
		pidAlive = func(int) bool { return true }
	}

	var actions []sidecarReapAction
	for _, p := range in.Procs {
		if p.PID <= 1 || p.GeminiDir == "" {
			continue
		}
		if in.SelfPID > 0 && (p.PID == in.SelfPID || p.PPID == in.SelfPID) {
			continue
		}
		if p.CoordinatorLayer != "" || p.RPCWorker || p.InboxRunner || p.Verifier {
			continue
		}
		// Never touch interactive agy or non-Quartermaster pi sessions.
		if p.Bead == "" {
			continue
		}
		name := agentName(p.Bead)
		if in.Protected[name] {
			continue
		}
		if in.SelfPaneID != "" && p.PaneID == in.SelfPaneID {
			continue
		}
		if p.PaneID != "" && protectedPanes[p.PaneID] {
			continue
		}
		if pathWithinAnyDir(p.Cwd, in.ProtectedDirs) {
			continue
		}

		// 1. Orphaned sidecar whose owning pi process already died.
		if p.PPID == 1 || (p.OwnerPID > 0 && !pidAlive(p.OwnerPID)) {
			actions = append(actions, sidecarReapAction{
				PID:        p.PID,
				Bead:       p.Bead,
				GeminiDir:  p.GeminiDir,
				Reason:     "orphaned agy sidecar",
				StartTicks: p.StartTicks,
			})
			continue
		}

		if in.Refused[p.Bead] {
			continue
		}
		if in.IsRPCBead != nil && in.IsRPCBead(p.Bead) {
			continue
		}

		a, hasAgent := in.Agents[name]

		// 2. Just-reaped pane or confirmed closed bead.
		if in.JustReaped[p.Bead] || in.ClosedBeads[p.Bead] {
			if hasAgent && (a.Focused || !agentReady(&a) || hasAsk(&a) || a.Backend == rpcBackend) {
				continue
			}
			if !in.JustReaped[p.Bead] && (!in.AgentsComplete || (hasAgent && p.Age < in.FinishedGrace)) {
				continue
			}
			reason := "closed bead agy sidecar"
			if in.JustReaped[p.Bead] {
				reason = "reaped pane agy sidecar"
			}
			actions = append(actions, sidecarReapAction{
				PID:        p.PID,
				Bead:       p.Bead,
				GeminiDir:  p.GeminiDir,
				Reason:     reason,
				StartTicks: p.StartTicks,
			})
			continue
		}

		if !in.AgentsComplete {
			continue
		}

		// 3. Detached sidecar: no live agent in a complete listing past finishedGrace.
		if !hasAgent {
			if p.Age >= in.FinishedGrace {
				actions = append(actions, sidecarReapAction{
					PID:        p.PID,
					Bead:       p.Bead,
					GeminiDir:  p.GeminiDir,
					Reason:     "detached agy sidecar",
					StartTicks: p.StartTicks,
				})
			}
			continue
		}

		// 4. Long-idle done/waiting worker sidecar past sidecar_ttl.
		if a.Backend == rpcBackend || a.Focused || !agentReady(&a) || in.Prompted[p.Bead] || hasAsk(&a) {
			continue
		}
		if th, ok := threadByID[p.Bead]; ok {
			if th.Prompt != nil || th.derived().RollingOut {
				continue
			}
			switch classify(th) {
			case GroupWorking, GroupReview, GroupReady, GroupFailing, GroupRollingOut:
				continue
			}
		}
		idleSince := sidecarIdleSince(p.Bead, a, in.Marks, in.Snapshots)
		if idleSince.IsZero() || in.Now.Sub(idleSince) < in.SidecarTTL || p.Age < in.SidecarTTL {
			continue
		}
		actions = append(actions, sidecarReapAction{
			PID:        p.PID,
			Bead:       p.Bead,
			GeminiDir:  p.GeminiDir,
			Reason:     "stale idle agy sidecar",
			StartTicks: p.StartTicks,
		})
	}
	sort.Slice(actions, func(i, j int) bool { return actions[i].PID < actions[j].PID })
	return actions
}

func sidecarIdleSince(id string, a Agent, marks map[string]paneReapMark, snaps map[string]Snapshot) time.Time {
	if m, ok := marks[id]; ok && !m.Since.IsZero() {
		samePane := m.Pane == "" || (m.Pane == a.PaneID && m.Host == a.Host)
		sameSeq := !m.isIdle() || m.Seq == 0 || a.Seq == 0 || m.Seq == a.Seq
		if samePane && sameSeq {
			return m.Since
		}
	}
	if snap, ok := snaps[id]; ok && !snap.ReadySince.IsZero() && agentReady(&Agent{Status: snap.AgentStatus}) && (snap.AgentSeq == 0 || a.Seq == 0 || snap.AgentSeq == a.Seq) {
		return snap.ReadySince
	}
	return time.Time{}
}

func pathWithinAnyDir(p string, dirs []string) bool {
	if p == "" {
		return false
	}
	clean := filepath.Clean(p)
	for _, d := range dirs {
		if d == "" {
			continue
		}
		base := filepath.Clean(d)
		if clean == base || strings.HasPrefix(clean, base+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// cleanStaleKeyringSentinel removes ~/.gemini/antigravity-cli/cache/antigravity-keyring-unavailable
// when it is a regular file and either force is set (after reaping stale
// sidecars/panes) or the sentinel is at least staleAfter old. Symlinks and
// non-regular files are refused fail-closed.
func cleanStaleKeyringSentinel(path string, force bool, staleAfter time.Duration, now time.Time) (bool, error) {
	if strings.TrimSpace(path) == "" {
		return false, nil
	}
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, fmt.Errorf("refusing to remove non-regular sentinel %s (%s)", path, fi.Mode())
	}
	if !force {
		if staleAfter < minKeyringSentinelStaleAge {
			staleAfter = minKeyringSentinelStaleAge
		}
		if now.Sub(fi.ModTime()) < staleAfter {
			return false, nil
		}
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// parseAgySidecarCmdline returns the --gemini-dir value when argv launches an
// `agy acp --gemini-dir <dir>` sidecar process.
func parseAgySidecarCmdline(argv []string) (string, bool) {
	if len(argv) < 3 {
		return "", false
	}
	if filepath.Base(argv[0]) != "agy" || argv[1] != "acp" {
		return "", false
	}
	for i := 2; i < len(argv); i++ {
		if argv[i] == "--gemini-dir" && i+1 < len(argv) && strings.TrimSpace(argv[i+1]) != "" {
			return argv[i+1], true
		}
		if v, ok := strings.CutPrefix(argv[i], "--gemini-dir="); ok && strings.TrimSpace(v) != "" {
			return v, true
		}
	}
	return "", false
}

// parseAgyHomeOwnerPID extracts the owning pi PID from an isolated bridge
// home path such as .../acp-home-985323-lVqaYC or .../agy-home-985323-abc.
func parseAgyHomeOwnerPID(geminiDir string) int {
	base := filepath.Base(strings.TrimRight(geminiDir, string(filepath.Separator)))
	var rest string
	switch {
	case strings.HasPrefix(base, "acp-home-"):
		rest = strings.TrimPrefix(base, "acp-home-")
	case strings.HasPrefix(base, "agy-home-"):
		rest = strings.TrimPrefix(base, "agy-home-")
	default:
		return 0
	}
	pidStr, _, ok := strings.Cut(rest, "-")
	if !ok || pidStr == "" {
		return 0
	}
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func parseProcCmdline(raw []byte) []string {
	parts := bytes.Split(raw, []byte{0})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out
}

func parseProcStat(raw []byte) (state string, ppid int, startTicks uint64, ok bool) {
	s := strings.TrimSpace(string(raw))
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+1 >= len(s) {
		return "", 0, 0, false
	}
	fields := strings.Fields(s[idx+1:])
	if len(fields) < 20 {
		return "", 0, 0, false
	}
	state = fields[0]
	p, err1 := strconv.Atoi(fields[1])
	st, err2 := strconv.ParseUint(fields[19], 10, 64)
	if err1 != nil || err2 != nil {
		return "", 0, 0, false
	}
	return state, p, st, true
}

func parseProcEnviron(raw []byte) map[string]string {
	out := map[string]string{}
	for _, entry := range bytes.Split(raw, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		k, v, ok := strings.Cut(string(entry), "=")
		if ok && k != "" {
			out[k] = v
		}
	}
	return out
}

func readProcUptimeSeconds(procRoot string) (float64, bool) {
	b, err := os.ReadFile(filepath.Join(procRoot, "uptime"))
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0, false
	}
	sec, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || sec < 0 {
		return 0, false
	}
	return sec, true
}

const linuxUserHZ = 100.0

func readProcOneAgySidecar(procRoot string, pid int, ownUID int, uptimeSec float64, hasUptime bool) (agySidecarProc, bool) {
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return agySidecarProc{}, false
	}
	if ownUID >= 0 {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != ownUID {
			return agySidecarProc{}, false
		}
	}
	cmdRaw, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if err != nil {
		return agySidecarProc{}, false
	}
	geminiDir, ok := parseAgySidecarCmdline(parseProcCmdline(cmdRaw))
	if !ok {
		return agySidecarProc{}, false
	}
	statRaw, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return agySidecarProc{}, false
	}
	state, ppid, startTicks, ok := parseProcStat(statRaw)
	if !ok || state == "Z" || state == "X" || state == "x" {
		return agySidecarProc{}, false
	}
	var envMap map[string]string
	if envRaw, err := os.ReadFile(filepath.Join(dir, "environ")); err == nil {
		envMap = parseProcEnviron(envRaw)
	}
	cwd, _ := os.Readlink(filepath.Join(dir, "cwd"))
	var age time.Duration
	if hasUptime {
		if elapsed := uptimeSec - float64(startTicks)/linuxUserHZ; elapsed > 0 {
			age = time.Duration(elapsed * float64(time.Second))
		}
	}
	coordLayer := strings.TrimSpace(envMap[layerEnv])
	if coordLayer == "" {
		coordLayer = strings.TrimSpace(envMap[layerEnvLegacy])
	}
	rpcWorker := strings.TrimSpace(envMap["QUARTERMASTER_RPC"]) != "" ||
		strings.TrimSpace(envMap["QUARTERMASTER_RPC_PARK_FILE"]) != "" ||
		strings.TrimSpace(envMap["QUARTERMASTER_RPC_HANDOFF_FILE"]) != ""
	return agySidecarProc{
		PID:              pid,
		PPID:             ppid,
		OwnerPID:         parseAgyHomeOwnerPID(geminiDir),
		StartTicks:       startTicks,
		Age:              age,
		GeminiDir:        geminiDir,
		Bead:             strings.TrimSpace(envMap["QUARTERMASTER_BEAD"]),
		Role:             strings.TrimSpace(envMap["QUARTERMASTER_ROLE"]),
		CoordinatorLayer: coordLayer,
		RPCWorker:        rpcWorker,
		InboxRunner:      strings.TrimSpace(envMap[mcpEnvInboxRunner]) != "",
		Verifier:         strings.TrimSpace(envMap[mcpEnvVerifier]) != "",
		PaneID:           strings.TrimSpace(envMap["HERDR_PANE_ID"]),
		Cwd:              cwd,
	}, true
}

func readProcAgySidecars(procRoot string, ownUID int) ([]agySidecarProc, error) {
	if procRoot == "/proc" && runtime.GOOS != "linux" {
		return nil, nil
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	uptimeSec, hasUptime := readProcUptimeSeconds(procRoot)
	var out []agySidecarProc
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		if p, ok := readProcOneAgySidecar(procRoot, pid, ownUID, uptimeSec, hasUptime); ok {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, nil
}

// verifyProcAgySidecar re-checks /proc/<pid> immediately before SIGTERM so
// PID reuse or process replacement can never signal an unrelated process.
func verifyProcAgySidecar(procRoot string, ownUID int, act sidecarReapAction) bool {
	if act.PID <= 1 {
		return false
	}
	uptimeSec, hasUptime := readProcUptimeSeconds(procRoot)
	p, ok := readProcOneAgySidecar(procRoot, act.PID, ownUID, uptimeSec, hasUptime)
	if !ok {
		return false
	}
	if p.GeminiDir != act.GeminiDir || p.Bead != act.Bead {
		return false
	}
	if p.CoordinatorLayer != "" || p.RPCWorker || p.InboxRunner || p.Verifier {
		return false
	}
	if act.StartTicks != 0 && p.StartTicks != act.StartTicks {
		return false
	}
	return true
}
