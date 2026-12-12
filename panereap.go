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
// ticker restart. Pane and Host bind the grace to the pane that earned
// it: a replacement pane appearing under the same agent name starts a
// fresh grace instead of inheriting the old pane's eligibility. They
// are empty until the planner first sees the pane.
type paneReapMark struct {
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"` // "closed", "merged" or "role done"
	Pane   string    `json:"pane,omitempty"`
	Host   string    `json:"host,omitempty"`
}

type paneReapAction struct {
	Bead   string
	Pane   string
	Host   string
	Reason string
}

// planPaneReaps decides which marked panes to close now. It returns the
// close actions plus the marks to keep: a mark is kept while the grace
// period runs, the pane is focused, or the agent is not affirmatively
// at rest, and dropped when its agent has no closable pane. Only an
// idle or done agent is at rest: working, blocked, waiting, unknown and
// empty statuses all keep the pane, because none of them prove the
// work finished. An agent missing from the listing keeps its mark
// unless the listing is complete and the grace has passed, so one
// incomplete discovery cannot drop a mark for a pane that may still
// exist; only a complete listing past the grace proves it gone.
func planPaneReaps(marks map[string]paneReapMark, agents map[string]Agent, protected map[string]bool, complete bool, now time.Time, grace time.Duration) ([]paneReapAction, map[string]paneReapMark) {
	keep := map[string]paneReapMark{}
	var actions []paneReapAction
	for id, mark := range marks {
		name := agentName(id)
		if protected[name] {
			continue
		}
		a, ok := agents[name]
		if !ok {
			if !complete || now.Sub(mark.Since) < grace {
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
			// the old pane's grace; start its own from now.
			keep[id] = paneReapMark{Since: now, Reason: mark.Reason, Pane: a.PaneID, Host: a.Host}
		case a.Focused:
			keep[id] = bindMark(mark, a) // never close the pane the operator is looking at
		case !agentReady(&a):
			keep[id] = bindMark(mark, a) // not proven finished; re-check next pass
		case now.Sub(mark.Since) < grace:
			keep[id] = bindMark(mark, a)
		default:
			actions = append(actions, paneReapAction{Bead: id, Pane: a.PaneID, Host: a.Host, Reason: mark.Reason})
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
	// A thread waiting on a human is not finished, even with a merged
	// PR: the answer may send the worker back to work in this pane.
	if t.Bead.Status == StatusNeedsMe || t.derived().group() == GroupNeedsYou {
		return paneReapMark{}, false
	}
	if t.derived().RollingOut || t.OpenChildren > 0 {
		return paneReapMark{}, false
	}
	if t.PR != nil && t.PR.State == "OPEN" {
		return paneReapMark{}, false
	}
	var mark paneReapMark
	switch {
	case len(t.Merged) > 0:
		mark = paneReapMark{Since: graceStart(t.Merged[0].MergedAt, now), Reason: "merged"}
	case t.PR != nil && t.PR.State == "MERGED":
		mark = paneReapMark{Since: graceStart(t.PR.MergedAt, now), Reason: "merged"}
	default:
		return paneReapMark{}, false
	}
	if t.Agent != nil && t.Agent.PaneID != "" {
		mark = bindMark(mark, *t.Agent)
	}
	return mark, true
}

// reapPanes refreshes reap marks from this pass's threads, then closes
// every pane the planner releases. A live thread whose PR has not
// merged clears its mark, so a bead that resumes work is never reaped
// from stale eligibility; a thread this same pass just prompted clears
// its mark too, because the prompt starts a new turn in its pane.
//
// The planner works from the pass's agent listing, which is taken
// before prompts and other slow work, so it can be stale by close time:
// the operator may have focused the pane, or the worker may have
// started a turn. Herdr's pane close has no conditional form, so every
// released pane is re-checked against a fresh listing immediately
// before closing (reapGuard) and kept whenever the fresh state does
// not prove the same pane, unfocused and at rest.
func (t Ticker) reapPanes(st *TickerState, threads []Thread, agents map[string]Agent, complete bool, prompted map[string]bool, now time.Time) {
	if st.PaneReaps == nil {
		st.PaneReaps = map[string]paneReapMark{}
	}
	for _, th := range threads {
		id := th.Bead.ID
		mark, ok := mergedReapMark(th, now)
		if !ok || prompted[id] {
			delete(st.PaneReaps, id)
			continue
		}
		// Keep the earlier grace start only for the same pane: a mark
		// bound to a different pane belongs to a pane that is gone,
		// and its replacement earns a full grace of its own.
		if prev, seen := st.PaneReaps[id]; seen && prev.Since.Before(mark.Since) &&
			(prev.Pane == "" || mark.Pane == "" || (prev.Pane == mark.Pane && prev.Host == mark.Host)) {
			mark.Since = prev.Since
			if mark.Pane == "" {
				mark.Pane, mark.Host = prev.Pane, prev.Host
			}
		}
		st.PaneReaps[id] = mark
	}
	protected := map[string]bool{t.cfg.CoordinatorName: true, t.cfg.deskName(): true}
	actions, keep := planPaneReaps(st.PaneReaps, agents, protected, complete, now, paneReapGrace)
	marks := st.PaneReaps
	st.PaneReaps = keep
	for _, act := range actions {
		if !t.reapGuard(act) {
			// Fresh state does not prove this exact pane is still
			// finished; keep the mark and let a later pass decide.
			st.PaneReaps[act.Bead] = marks[act.Bead]
			continue
		}
		if err := t.closeReapedPane(act); err != nil {
			t.log.Printf("reap pane %s (%s): %v", act.Bead, act.Reason, err)
			st.PaneReaps[act.Bead] = marks[act.Bead]
			continue
		}
		t.log.Printf("reaped finished pane for %s (%s); worktree and session logs kept", act.Bead, act.Reason)
	}
}

// reapGuard re-reads the agent listing immediately before a close and
// reports whether it still shows the action's exact pane, on the same
// host, unfocused and affirmatively at rest. Any doubt — a listing
// error, an incomplete listing, a missing or different pane, focus, or
// a status short of idle/done — fails closed and the pane survives.
func (t Ticker) reapGuard(act paneReapAction) bool {
	observe := t.paneReapObserve
	if observe == nil {
		observe = t.herdr.observedAgents
	}
	fresh, complete, err := observe()
	if err != nil || !complete {
		return false
	}
	for _, a := range fresh {
		if a.Name != agentName(act.Bead) || a.PaneID != act.Pane || a.Host != act.Host {
			continue
		}
		return a.Backend != rpcBackend && !a.Focused && agentReady(&a)
	}
	return false
}

func (t Ticker) closeReapedPane(act paneReapAction) error {
	if t.paneReapClose != nil {
		return t.paneReapClose(act.Host, act.Pane)
	}
	return t.cfg.herdrOn(t.herdr, act.Host).PaneClose(act.Pane)
}
