package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// This projection has no clock or transport. In particular, UpdatedAt (which
// also moves on housekeeping) is not an input to any ordering decision.
type goalMark struct {
	Kind, ID, Label, Context string
	At                       time.Time
	Review                   *goalDecisionReview // non-secret, only for an explicitly matched review instance
}

type goalDecisionReview struct{ Kind, Revision string }

type goalTask struct {
	ID, Title, State, Blocker string
	Closed                    bool
	Created, Updated          time.Time
	Marks                     []goalMark
	Milestone                 goalMark
	Worker                    *inboxFleetThread
}

type goalGroup struct {
	ID, Title, State string
	Created, Updated time.Time
	Milestone        goalMark
	Tasks            []*goalTask
}

func goalSnippet(s string) string { return sanitizeDeskSnippet(rpcViewSafe(s), 180) }

func goalEarlier(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

// Unknown times always sort last. Neither descending order nor map iteration
// reverses the ID tie break.
func goalCompare(a, b time.Time, aid, bid string, oldest bool) int {
	if a.IsZero() != b.IsZero() {
		if a.IsZero() {
			return 1
		}
		return -1
	}
	if n := a.Compare(b); n != 0 {
		if oldest {
			return n
		}
		return -n
	}
	return cmp.Compare(aid, bid)
}

func projectGoalTask(b Bead, history []goalMark, dependencyBlocker string, worker *inboxFleetThread) *goalTask {
	id := b.ID
	t := &goalTask{ID: id, Title: goalSnippet(b.Title), State: strings.ReplaceAll(b.Status, "_", " "), Created: b.CreatedAt, Worker: worker, Closed: b.Status == StatusClosed}
	if t.Title == "" {
		t.Title = id
	}
	t.Marks = slices.Clone(history)
	if !b.CreatedAt.IsZero() {
		t.Marks = append(t.Marks, goalMark{"created", id, "Created", "Task creation recorded.", b.CreatedAt, nil})
	}
	if b.Status == StatusClosed && !b.ClosedAt.IsZero() {
		msg := goalSnippet(b.CloseReason)
		if msg == "" {
			msg = "Task closure recorded."
		}
		t.Marks = append(t.Marks, goalMark{"closed", id, "Closed", msg, b.ClosedAt, nil})
	}
	slices.SortStableFunc(t.Marks, func(a, b goalMark) int {
		if n := goalCompare(a.At, b.At, "", "", true); n != 0 {
			return n
		}
		if a.Kind != b.Kind {
			if a.Kind == "created" {
				return -1
			}
			if b.Kind == "created" {
				return 1
			}
			return cmp.Compare(a.Kind, b.Kind)
		}
		return cmp.Compare(a.ID, b.ID)
	})
	prompts := 0
	for i, m := range t.Marks {
		if m.At.After(t.Updated) {
			t.Updated = m.At
		}
		switch m.Kind {
		case "prompt":
			prompts++
			t.Marks[i].Label = fmt.Sprintf("Prompt %d", prompts)
		case "milestone":
			if t.Milestone.At.IsZero() || !m.At.IsZero() {
				t.Milestone = m
			}
		case "decision":
			if b.Status != StatusClosed {
				t.Blocker = m.Context
			}
		}
	}
	if dependencyBlocker != "" {
		if t.Blocker != "" {
			t.Blocker += " · "
		}
		t.Blocker += dependencyBlocker
	}
	if t.Blocker == "" && b.Status != StatusClosed {
		t.Blocker = goalWorkerBlocker(worker)
		if t.Blocker == "" && b.Status == StatusBlocked {
			t.Blocker = "Blocker not recorded"
		}
	}
	return t
}

// Prefer a specific observed wait over a generic worker/status fallback.
func goalWorkerBlocker(w *inboxFleetThread) string {
	if w == nil {
		return ""
	}
	if q := w.QuotaWait; q != nil {
		if label := goalSnippet(q.Label); label != "" {
			return label
		}
		if reason := goalSnippet(q.Reason); reason != "" {
			return reason
		}
		return "Waiting on quota"
	}
	if w.Group == sectionName(GroupBlocked) || w.AgentStatus == "blocked" {
		if waiting := goalSnippet(w.Waiting); waiting != "" {
			return waiting
		}
		if w.AgentStatus == "blocked" {
			return "Worker blocked"
		}
		return "Blocker not recorded"
	}
	return ""
}

// Use the board's explicit "blocks" join. Dependency state is independent of
// the task's recorded status; it supplies context, not a new timeline event.
func goalDependencyBlockers(beads []Bead) map[string]string {
	live := make(map[string]bool, len(beads))
	for _, b := range beads {
		if b.ID != "" && b.Status != StatusClosed {
			live[b.ID] = true
		}
	}
	blockers := map[string]string{}
	for _, b := range beads {
		if !live[b.ID] {
			continue
		}
		deps := waitsOn(b, live)
		if len(deps) > 0 {
			slices.Sort(deps)
			blockers[b.ID] = "Blocked by " + strings.Join(slices.Compact(deps), ", ")
		}
	}
	return blockers
}

func goalGroupTasks(beads []Bead, history map[string][]goalMark, order string) []goalGroup {
	return filteredGoalGroups(beads, history, order, goalDependencyBlockers(beads), nil, nil)
}

// Shared by the grouped timeline and the flat, deduplicated lookup results.
func goalGroupIDs(b Bead, isParent bool) []string {
	if keys := b.parentIDs(); len(keys) > 0 {
		return keys
	}
	if isParent {
		return []string{b.ID}
	}
	return []string{""}
}

func filteredGoalGroups(beads []Bead, history map[string][]goalMark, order string, blockers map[string]string, workers map[string]*inboxFleetThread, keep func(*goalTask) bool) []goalGroup {
	byID := map[string]Bead{}
	parents := map[string]bool{}
	// Membership comes from the visible task snapshot, not the set of IDs
	// that happen to be addressable as /desk/tasks/<id> URLs.
	for _, b := range beads {
		if b.ID == "" {
			continue
		}
		byID[b.ID] = b
		for _, p := range b.parentIDs() {
			parents[p] = true
		}
	}
	groups := map[string]*goalGroup{}
	for id, b := range byID {
		t := projectGoalTask(b, history[id], blockers[id], workers[id])
		if keep != nil && !keep(t) {
			continue
		}
		for _, key := range goalGroupIDs(b, parents[id]) {
			g := groups[key]
			if g == nil {
				title := goalSnippet(byID[key].Title)
				if key == "" {
					title = "Ungrouped"
				} else if title == "" {
					title = key
				}
				g = &goalGroup{ID: key, Title: title, State: strings.ReplaceAll(byID[key].Status, "_", " ")}
				groups[key] = g
			}
			g.Tasks = append(g.Tasks, t)
			g.Created = goalEarlier(g.Created, t.Created)
			if t.Updated.After(g.Updated) {
				g.Updated = t.Updated
			}
			if m := t.Milestone; m.Kind != "" && (g.Milestone.Kind == "" || goalCompare(m.At, g.Milestone.At, m.ID, g.Milestone.ID, false) < 0) {
				g.Milestone = m
			}
		}
	}
	created := order == "created-asc" || order == "created-desc"
	oldest := order == "created-asc" || order == "updated-asc"
	out := make([]goalGroup, 0, len(groups))
	for _, g := range groups {
		slices.SortFunc(g.Tasks, func(a, b *goalTask) int {
			if created {
				return goalCompare(a.Created, b.Created, a.ID, b.ID, oldest)
			}
			return goalCompare(a.Updated, b.Updated, a.ID, b.ID, oldest)
		})
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b goalGroup) int {
		if created {
			return goalCompare(a.Created, b.Created, a.ID, b.ID, oldest)
		}
		return goalCompare(a.Updated, b.Updated, a.ID, b.ID, oldest)
	})
	return out
}

// A message.delivered record is about transport delivery, not completion of a
// turn. Its subject is the only task join. Never project event payload/text.
func goalPromptMarks(events []qmpEvent, visible map[string]bool, history map[string][]goalMark) {
	// Read paths may deliver storage records and event observations out of order.
	events = slices.Clone(events)
	slices.SortStableFunc(events, func(a, b qmpEvent) int { return goalCompare(a.At, b.At, a.Subject.Message, b.Subject.Message, true) })
	seen := map[[2]string]bool{}
	for _, e := range events {
		key := [2]string{e.Subject.Bead, e.Subject.Message}
		if e.Kind != qmpEventMessageDelivered || !visible[key[0]] || !qmpValidID(qmpIDMessage, key[1]) || !slices.Contains(e.Audience, qmpKindOperator) || seen[key] {
			continue
		}
		seen[key] = true
		history[key[0]] = append(history[key[0]], goalMark{"prompt", key[1], "Prompt", "Operator message delivered to this task’s worker · " + key[1], e.At, nil})
	}
}
