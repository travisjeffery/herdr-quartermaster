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
// close actions plus the marks to keep: a mark is kept while the grace
// period runs, the pane is focused, or the agent is still finishing a
// turn, and dropped when its agent has no closable pane. An agent
// missing from one pass's listing keeps its mark through the grace
// window, so a discovery gap on the departure pass cannot leak the
// pane; only a pane still unseen after the grace counts as gone.
func planPaneReaps(marks map[string]paneReapMark, agents map[string]Agent, protected map[string]bool, now time.Time, grace time.Duration) ([]paneReapAction, map[string]paneReapMark) {
	keep := map[string]paneReapMark{}
	var actions []paneReapAction
	for id, mark := range marks {
		name := agentName(id)
		if protected[name] {
			continue
		}
		a, ok := agents[name]
		if !ok {
			if now.Sub(mark.Since) < grace {
				keep[id] = mark
			}
			continue
		}
		if a.PaneID == "" || a.Backend == rpcBackend {
			continue // no terminal pane to close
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
// set closed: reviewer and verifier role beads close when their work
// completes, implementer beads when their PR merged or the work ended.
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
	return paneReapMark{Since: since, Reason: reason}, true
}

// mergedReapMark is the mark for a still-open thread whose delivery
// has merged: the work is delivered even though the bead has not been
// closed yet. It mirrors the thread derivation's merged case — an
// earlier PR merged behind a still-open picked PR, or open children
// still to deliver, means the worker is mid-flight and its pane must
// survive idle gaps between turns. Rolling-out threads likewise keep
// their pane until the bead closes.
func mergedReapMark(t Thread, now time.Time) (paneReapMark, bool) {
	if t.derived().RollingOut || t.OpenChildren > 0 {
		return paneReapMark{}, false
	}
	if t.PR != nil && t.PR.State == "OPEN" {
		return paneReapMark{}, false
	}
	for _, pr := range t.Merged {
		return paneReapMark{Since: graceStart(pr.MergedAt, now), Reason: "merged"}, true
	}
	if t.PR != nil && t.PR.State == "MERGED" {
		return paneReapMark{Since: graceStart(t.PR.MergedAt, now), Reason: "merged"}, true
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
