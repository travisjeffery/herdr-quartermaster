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

	actions, keep := planPaneReaps(marks, agents, map[string]bool{"coordinator-bead": true}, true, now, paneReapGrace)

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

func observeAgents(agents map[string]Agent) func() ([]Agent, bool, error) {
	return func() ([]Agent, bool, error) {
		var out []Agent
		for _, a := range agents {
			out = append(out, a)
		}
		return out, true, nil
	}
}

func TestReapPanesClosesOnlyReleasedPane(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	var closed []string
	agents := map[string]Agent{
		"task-done": reapAgent("task-done", "done", false),
		"task-live": reapAgent("task-live", "working", false),
	}
	tk := Ticker{
		log: log.New(io.Discard, "", 0),
		cfg: Config{CoordinatorName: "coordinator"},
		paneReapClose: func(host, pane string) error {
			closed = append(closed, pane)
			return nil
		},
		paneReapObserve: observeAgents(agents),
	}
	st := &TickerState{PaneReaps: map[string]paneReapMark{
		"task-done": {Since: now.Add(-time.Hour), Reason: "closed"},
		"task-live": {Since: now.Add(-time.Hour), Reason: "merged"},
	}}
	// task-live is back in the active threads with an open PR: its stale
	// merged mark must clear so its pane is never reaped.
	live := thread(Bead{ID: "task-live", Title: "Live", Status: StatusInProgress}, agent("working", 1), openPR())
	tk.reapPanes(st, []Thread{live}, agents, true, nil, now)

	if len(closed) != 1 || closed[0] != "w1:p-task-done" {
		t.Fatalf("closed = %v, want only the finished pane (closing touches no worktree or log files)", closed)
	}
	if len(st.PaneReaps) != 0 {
		t.Errorf("marks left = %+v, want reaped mark dropped and live mark cleared", st.PaneReaps)
	}
}

func TestReapPanesRetriesFailedClose(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	agents := map[string]Agent{"task-done": reapAgent("task-done", "done", false)}
	tk := Ticker{
		log: log.New(io.Discard, "", 0),
		cfg: Config{CoordinatorName: "coordinator"},
		paneReapClose: func(host, pane string) error {
			return io.ErrClosedPipe
		},
		paneReapObserve: observeAgents(agents),
	}
	st := &TickerState{PaneReaps: map[string]paneReapMark{
		"task-done": {Since: now.Add(-time.Hour), Reason: "role done"},
	}}
	tk.reapPanes(st, nil, agents, true, nil, now)
	mark, ok := st.PaneReaps["task-done"]
	if !ok || mark.Reason != "role done" {
		t.Fatalf("failed close lost its mark: %+v", st.PaneReaps)
	}
}

func TestPlanPaneReapsUnknownStatusAndReplacement(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	old := now.Add(-paneReapGrace - time.Minute)
	replacement := reapAgent("task-replaced", "done", false)
	replacement.PaneID = "w2:p-new"
	marks := map[string]paneReapMark{
		"task-unknown":  {Since: old, Reason: "closed"},
		"task-empty":    {Since: old, Reason: "closed"},
		"task-waiting":  {Since: old, Reason: "merged"},
		"task-replaced": {Since: old, Reason: "closed", Pane: "w1:p-old", Host: ""},
		"task-unseen":   {Since: old, Reason: "closed"},
	}
	agents := map[string]Agent{
		"task-unknown":  reapAgent("task-unknown", "unknown", false),
		"task-empty":    reapAgent("task-empty", "", false),
		"task-waiting":  reapAgent("task-waiting", "waiting", false),
		"task-replaced": replacement,
	}

	actions, keep := planPaneReaps(marks, agents, nil, false, now, paneReapGrace)
	if len(actions) != 0 {
		t.Fatalf("actions = %+v, want none: unknown status is not finished and a replacement pane has not earned the grace", actions)
	}
	for _, id := range []string{"task-unknown", "task-empty", "task-waiting", "task-replaced", "task-unseen"} {
		if _, ok := keep[id]; !ok {
			t.Errorf("keep missing %s: %+v", id, keep)
		}
	}
	if m := keep["task-replaced"]; m.Pane != "w2:p-new" || !m.Since.Equal(now) {
		t.Errorf("replacement mark = %+v, want grace restarted now on the new pane", m)
	}
	// The same unseen pane on a complete listing past the grace is gone.
	if _, keep := planPaneReaps(marks, agents, nil, true, now, paneReapGrace); keep["task-unseen"].Since != (time.Time{}) {
		t.Errorf("complete listing past grace kept the unseen mark: %+v", keep["task-unseen"])
	}
}

func TestMergedReapMarkSkipsHumanWait(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	th := thread(bead(StatusNeedsMe), agent("idle", 1), nil)
	th.Merged = []PR{{Number: 7, State: "MERGED", MergedAt: now.Add(-time.Hour)}}
	if _, ok := mergedReapMark(th, now); ok {
		t.Error("needs_me thread with a merged PR got a reap mark; it is waiting on a human, not finished")
	}
}

func TestReapGuardUsesFreshState(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	snapshot := map[string]Agent{"task-done": reapAgent("task-done", "done", false)}
	cases := map[string]func() ([]Agent, bool, error){
		"focused since snapshot": func() ([]Agent, bool, error) {
			return []Agent{reapAgent("task-done", "done", true)}, true, nil
		},
		"working since snapshot": func() ([]Agent, bool, error) {
			return []Agent{reapAgent("task-done", "working", false)}, true, nil
		},
		"unknown since snapshot": func() ([]Agent, bool, error) {
			return []Agent{reapAgent("task-done", "unknown", false)}, true, nil
		},
		"different pane": func() ([]Agent, bool, error) {
			a := reapAgent("task-done", "done", false)
			a.PaneID = "w9:p-other"
			return []Agent{a}, true, nil
		},
		"incomplete listing": func() ([]Agent, bool, error) {
			return []Agent{reapAgent("task-done", "done", false)}, false, nil
		},
		"listing error": func() ([]Agent, bool, error) {
			return nil, false, io.ErrClosedPipe
		},
		"agent missing": func() ([]Agent, bool, error) { return nil, true, nil },
	}
	for name, observe := range cases {
		t.Run(name, func(t *testing.T) {
			var closed []string
			tk := Ticker{
				log:             log.New(io.Discard, "", 0),
				cfg:             Config{CoordinatorName: "coordinator"},
				paneReapClose:   func(host, pane string) error { closed = append(closed, pane); return nil },
				paneReapObserve: observe,
			}
			st := &TickerState{PaneReaps: map[string]paneReapMark{
				"task-done": {Since: now.Add(-time.Hour), Reason: "closed"},
			}}
			tk.reapPanes(st, nil, snapshot, true, nil, now)
			if len(closed) != 0 {
				t.Fatalf("closed = %v, want no close when fresh state does not prove the same pane finished", closed)
			}
			if _, ok := st.PaneReaps["task-done"]; !ok {
				t.Fatalf("mark dropped after a refused close: %+v", st.PaneReaps)
			}
		})
	}
}

func TestReapPanesPromptedThreadKeepsPane(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	agents := map[string]Agent{"task-done": reapAgent("task-done", "done", false)}
	var closed []string
	tk := Ticker{
		log:             log.New(io.Discard, "", 0),
		cfg:             Config{CoordinatorName: "coordinator"},
		paneReapClose:   func(host, pane string) error { closed = append(closed, pane); return nil },
		paneReapObserve: observeAgents(agents),
	}
	st := &TickerState{PaneReaps: map[string]paneReapMark{}}
	th := thread(Bead{ID: "task-done", Title: "Done", Status: StatusInProgress}, agent("done", 1), nil)
	th.Merged = []PR{{Number: 7, State: "MERGED", MergedAt: now.Add(-2 * time.Hour)}}
	// The ticker prompted this thread earlier in the same pass: a new
	// turn is starting in its pane, so no mark may form at all.
	tk.reapPanes(st, []Thread{th}, agents, true, map[string]bool{"task-done": true}, now)
	if len(closed) != 0 || len(st.PaneReaps) != 0 {
		t.Fatalf("closed = %v marks = %+v, want a prompted thread left fully alone", closed, st.PaneReaps)
	}
}
