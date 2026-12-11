package main

import (
	"io"
	"log"
	"testing"
	"time"
)

func reapAgent(name, status string, focused bool) Agent {
	return Agent{Name: name, Status: status, PaneID: "w1:p-" + name, Focused: focused}
}

func TestPlanPaneReapsGraceFocusedAndWorking(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	old := now.Add(-paneReapGrace - time.Minute)
	marks := map[string]paneReapMark{
		"task-done":    {Since: old, Reason: "closed"},
		"task-grace":   {Since: now.Add(-time.Minute), Reason: "closed"},
		"task-focused": {Since: old, Reason: "merged"},
		"task-working": {Since: old, Reason: "role done"},
		"task-blocked": {Since: old, Reason: "closed"},
		"task-gone":    {Since: old, Reason: "closed"},
		"task-unseen":  {Since: now.Add(-time.Minute), Reason: "closed"},
		"task-rpc":     {Since: old, Reason: "closed"},
	}
	rpcAgent := reapAgent("task-rpc", "done", false)
	rpcAgent.Backend = rpcBackend
	agents := map[string]Agent{
		"task-done":    reapAgent("task-done", "done", false),
		"task-grace":   reapAgent("task-grace", "idle", false),
		"task-focused": reapAgent("task-focused", "done", true),
		"task-working": reapAgent("task-working", "working", false),
		"task-blocked": reapAgent("task-blocked", "blocked", false),
		"task-rpc":     rpcAgent,
		"coordinator":  reapAgent("coordinator", "done", false),
	}
	marks["coordinator-bead"] = paneReapMark{Since: old, Reason: "closed"}
	agents["coordinator-bead"] = reapAgent("coordinator-bead", "done", false)

	actions, keep := planPaneReaps(marks, agents, map[string]bool{"coordinator-bead": true}, now, paneReapGrace)

	if len(actions) != 1 || actions[0].Bead != "task-done" || actions[0].Pane != "w1:p-task-done" {
		t.Fatalf("actions = %+v, want only task-done after grace", actions)
	}
	for _, kept := range []string{"task-grace", "task-focused", "task-working", "task-blocked", "task-unseen"} {
		if _, ok := keep[kept]; !ok {
			t.Errorf("keep missing %s (grace, focused and busy panes must survive): %+v", kept, keep)
		}
	}
	for _, dropped := range []string{"task-done", "task-gone", "task-rpc", "coordinator-bead"} {
		if _, ok := keep[dropped]; ok {
			t.Errorf("keep still holds %s: %+v", dropped, keep)
		}
	}
}

func TestClosedReapMarkReasons(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	closedAt := now.Add(-time.Hour)

	rev := Bead{ID: "task-rev", Status: StatusClosed, ClosedAt: closedAt, Labels: []string{"role:reviewer"}}
	if mark, ok := closedReapMark(rev, Snapshot{}, now); !ok || mark.Reason != "role done" || !mark.Since.Equal(now) {
		t.Errorf("reviewer mark = %+v, %v; want role done with grace from first observation, not the old ClosedAt", mark, ok)
	}
	ver := Bead{ID: "task-ver", Status: StatusClosed, Labels: []string{"role:verifier"}}
	if mark, ok := closedReapMark(ver, Snapshot{}, now); !ok || mark.Reason != "role done" || !mark.Since.Equal(now) {
		t.Errorf("verifier mark = %+v, %v; want role done since now (no ClosedAt)", mark, ok)
	}
	impl := Bead{ID: "task-impl", Status: StatusClosed, ClosedAt: closedAt}
	if mark, ok := closedReapMark(impl, Snapshot{PRState: "MERGED"}, now); !ok || mark.Reason != "merged" {
		t.Errorf("merged mark = %+v, %v; want merged", mark, ok)
	}
	if _, ok := closedReapMark(Bead{ID: "task-open", Status: StatusInProgress}, Snapshot{}, now); ok {
		t.Error("open bead got a reap mark")
	}
}

func TestMergedReapMarkFromThread(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	mergedAt := now.Add(-2 * time.Hour)
	th := thread(bead(StatusInProgress), agent("done", 1), nil)
	th.Merged = []PR{{Number: 7, State: "MERGED", MergedAt: mergedAt}}
	if mark, ok := mergedReapMark(th, now); !ok || mark.Reason != "merged" || !mark.Since.Equal(now) {
		t.Errorf("merged mark = %+v, %v; want merged with grace from first observation, not the old MergedAt", mark, ok)
	}
	if _, ok := mergedReapMark(thread(bead(StatusInProgress), agent("working", 1), openPR()), now); ok {
		t.Error("open PR thread got a merged reap mark")
	}
	// An earlier PR merged behind a still-open picked PR: the worker is
	// mid-delivery and its pane must survive idle gaps between turns.
	behind := thread(bead(StatusInProgress), agent("idle", 1), openPR())
	behind.Merged = []PR{{Number: 3, State: "MERGED", MergedAt: mergedAt}}
	if _, ok := mergedReapMark(behind, now); ok {
		t.Error("merged-behind-open-PR thread got a reap mark; its live pane would close between turns")
	}
	// Open children still to deliver likewise keep the pane.
	parent := th
	parent.OpenChildren = 2
	parent.state = nil
	if _, ok := mergedReapMark(parent, now); ok {
		t.Error("thread with open children got a merged reap mark")
	}
	rolling := th
	rolling.Bead.Labels = []string{LabelRollingOut}
	rolling.state = nil // re-derive with the rolling-out facet
	if _, ok := mergedReapMark(rolling, now); ok {
		t.Error("rolling-out thread got a merged reap mark; its idle pane must survive between rollout steps")
	}
}

func TestReapPanesClosesOnlyReleasedPane(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	var closed []string
	tk := Ticker{
		log: log.New(io.Discard, "", 0),
		cfg: Config{CoordinatorName: "coordinator"},
		paneReapClose: func(host, pane string) error {
			closed = append(closed, pane)
			return nil
		},
	}
	st := &TickerState{PaneReaps: map[string]paneReapMark{
		"task-done": {Since: now.Add(-time.Hour), Reason: "closed"},
		"task-live": {Since: now.Add(-time.Hour), Reason: "merged"},
	}}
	agents := map[string]Agent{
		"task-done": reapAgent("task-done", "done", false),
		"task-live": reapAgent("task-live", "working", false),
	}
	// task-live is back in the active threads with an open PR: its stale
	// merged mark must clear so its pane is never reaped.
	live := thread(Bead{ID: "task-live", Title: "Live", Status: StatusInProgress}, agent("working", 1), openPR())
	tk.reapPanes(st, []Thread{live}, agents, now)

	if len(closed) != 1 || closed[0] != "w1:p-task-done" {
		t.Fatalf("closed = %v, want only the finished pane (closing touches no worktree or log files)", closed)
	}
	if len(st.PaneReaps) != 0 {
		t.Errorf("marks left = %+v, want reaped mark dropped and live mark cleared", st.PaneReaps)
	}
}

func TestReapPanesRetriesFailedClose(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	tk := Ticker{
		log: log.New(io.Discard, "", 0),
		cfg: Config{CoordinatorName: "coordinator"},
		paneReapClose: func(host, pane string) error {
			return io.ErrClosedPipe
		},
	}
	st := &TickerState{PaneReaps: map[string]paneReapMark{
		"task-done": {Since: now.Add(-time.Hour), Reason: "role done"},
	}}
	agents := map[string]Agent{"task-done": reapAgent("task-done", "done", false)}
	tk.reapPanes(st, nil, agents, now)
	mark, ok := st.PaneReaps["task-done"]
	if !ok || mark.Reason != "role done" {
		t.Fatalf("failed close lost its mark: %+v", st.PaneReaps)
	}
}
