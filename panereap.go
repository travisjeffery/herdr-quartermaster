package main

import (
	"sort"
	"time"
)

// panereap.go is the ticker's single pane reaper: it closes finished
// Herdr worker panes so the sidebar only carries live work. Panes become
// eligible when their bead closes, when its PR merges, or when a
// reviewer/verifier role bead completes (its bead closes with the
// verdict). Idle-TTL reaping of long-idle open beads is a later
// extension of this same planner; do not add a second reaper.
//
// Closing a pane only ends the terminal: worktrees, branches and agent
// session transcripts stay on disk untouched, so the work can be resumed
// or inspected afterwards. The operator's focused pane, the coordinator
// and desk panes, and any pane whose agent is still working are never
// closed, and every eligible pane gets a grace period first so a
// just-finished worker's last output stays readable.

// paneReapGrace is how long a finished pane stays open after its bead
// closed or its PR merged before the reaper closes it.
const paneReapGrace = 10 * time.Minute

// paneReapMark records when a bead's pane became reap-eligible and why.
// Marks persist in the ticker state so the grace period survives a
// ticker restart.
type paneReapMark struct {
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"` // "closed", "merged" or "role done"
}

type paneReapAction struct {
	Bead   string
	Pane   string
	Host   string
	Reason string
}

// planPaneReaps decides which marked panes to close now. It returns the
// close actions plus the marks to keep: a mark is dropped when its agent
// is gone or has no closable pane, and kept while the grace period runs,
// the pane is focused, or the agent is still finishing a turn.
func planPaneReaps(marks map[string]paneReapMark, agents map[string]Agent, protected map[string]bool, now time.Time, grace time.Duration) ([]paneReapAction, map[string]paneReapMark) {
	keep := map[string]paneReapMark{}
	var actions []paneReapAction
	for id, mark := range marks {
		name := agentName(id)
		if protected[name] {
			continue
		}
		a, ok := agents[name]
		if !ok || a.PaneID == "" || a.Backend == rpcBackend {
			continue // pane already gone, or no terminal pane to close
		}
		switch {
		case a.Focused:
			keep[id] = mark // never close the pane the operator is looking at
		case a.Status == "working" || a.Status == "blocked":
			keep[id] = mark // still finishing; re-check next pass
		case now.Sub(mark.Since) < grace:
			keep[id] = mark
		default:
			actions = append(actions, paneReapAction{Bead: id, Pane: a.PaneID, Host: a.Host, Reason: mark.Reason})
		}
	}
	sort.Slice(actions, func(i, j int) bool { return actions[i].Bead < actions[j].Bead })
	return actions, keep
}

// closedReapMark is the mark for a bead the ticker saw leave the active
// set closed: reviewer and verifier role beads close when their work
// completes, implementer beads when their PR merged or the work ended.
func closedReapMark(b Bead, prev Snapshot, now time.Time) (paneReapMark, bool) {
	if b.Status != StatusClosed {
		return paneReapMark{}, false
	}
	since := b.ClosedAt
	if since.IsZero() {
		since = now
	}
	reason := "closed"
	if role, err := beadRole(b); err == nil && (role == "reviewer" || role == "verifier") {
		reason = "role done"
	} else if prev.PRState == "MERGED" {
		reason = "merged"
	}
	return paneReapMark{Since: since, Reason: reason}, true
}

// mergedReapMark is the mark for a still-open thread whose PR has
// merged: the work is delivered even though the bead has not been
// closed yet. ok is false while no PR of the thread's has merged, and
// while the thread is rolling out — a rollout worker idles between
// steps and must keep its pane until the bead closes.
func mergedReapMark(t Thread, now time.Time) (paneReapMark, bool) {
	if t.derived().RollingOut {
		return paneReapMark{}, false
	}
	for _, pr := range t.Merged {
		since := pr.MergedAt
		if since.IsZero() {
			since = now
		}
		return paneReapMark{Since: since, Reason: "merged"}, true
	}
	if t.PR != nil && t.PR.State == "MERGED" {
		since := t.PR.MergedAt
		if since.IsZero() {
			since = now
		}
		return paneReapMark{Since: since, Reason: "merged"}, true
	}
	return paneReapMark{}, false
}

// reapPanes refreshes reap marks from this pass's threads, then closes
// every pane the planner releases. A live thread whose PR has not
// merged clears its mark, so a bead that resumes work is never reaped
// from stale eligibility.
func (t Ticker) reapPanes(st *TickerState, threads []Thread, agents map[string]Agent, now time.Time) {
	if st.PaneReaps == nil {
		st.PaneReaps = map[string]paneReapMark{}
	}
	for _, th := range threads {
		id := th.Bead.ID
		mark, ok := mergedReapMark(th, now)
		if !ok {
			delete(st.PaneReaps, id)
			continue
		}
		if prev, seen := st.PaneReaps[id]; seen && prev.Since.Before(mark.Since) {
			mark.Since = prev.Since
		}
		st.PaneReaps[id] = mark
	}
	protected := map[string]bool{t.cfg.CoordinatorName: true, t.cfg.deskName(): true}
	actions, keep := planPaneReaps(st.PaneReaps, agents, protected, now, paneReapGrace)
	st.PaneReaps = keep
	for _, act := range actions {
		if err := t.closeReapedPane(act); err != nil {
			t.log.Printf("reap pane %s (%s): %v", act.Bead, act.Reason, err)
			st.PaneReaps[act.Bead] = paneReapMark{Since: now.Add(-paneReapGrace), Reason: act.Reason}
			continue
		}
		t.log.Printf("reaped finished pane for %s (%s); worktree and session logs kept", act.Bead, act.Reason)
	}
}

func (t Ticker) closeReapedPane(act paneReapAction) error {
	if t.paneReapClose != nil {
		return t.paneReapClose(act.Host, act.Pane)
	}
	return t.cfg.herdrOn(t.herdr, act.Host).PaneClose(act.Pane)
}
