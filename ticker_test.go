package main

import (
	"io"
	"log"
	"strings"
	"testing"
	"time"
)

func TestTickerNudgeCoordinatorWakeupHeaderClocks(t *testing.T) {
	toolDir := fakeTools(t)
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)

	cfg := defaultConfig()
	cfg.CoordinatorAgent = "claude"
	cfg.Nudge = true
	cfg.IdleSeconds = 10
	cfg.Autonomy.Budget = BudgetConfig{Steps: 20, Applies: 3, Dispatches: 5}
	cfg.Verifier.Minutes = 19

	if err := saveAutonomy(autonomyState{
		Leases: map[string]autonomyLease{
			"task-1": {Level: 8, Until: now.Add(1*time.Hour + 42*time.Minute)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := appendJournal(journalRecord{At: now.Add(-10 * time.Minute), Kind: journalCheck, Action: "dispatch", Pass: true}); err != nil {
		t.Fatal(err)
	}
	dl := now.Add(9 * time.Minute)
	dlg, err := CreateDelegation(DelegationRequest{Goal: "check clocks", Bead: "task-1", Deadline: &dl}, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	coord := Agent{Name: cfg.CoordinatorName, Kind: "claude", PaneID: "w:c1", Status: "idle", Seq: 1}
	agents := map[string]Agent{coord.Name: coord}
	ticker := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}

	// No fresh inbox items: must not nudge or trigger extra autonomy/clock disk loads.
	stIdle := &TickerState{CoordReady: now.Add(-time.Minute), CoordSeq: 1}
	loadsBefore := autonomyLoadCount.Load()
	ticker.nudgeCoordinator(stIdle, agents, now)
	if delta := autonomyLoadCount.Load() - loadsBefore; delta != 0 {
		t.Fatalf("no-op nudgeCoordinator triggered %d loadAutonomy calls, want 0", delta)
	}

	// Fresh inbox event: non-pi coordinator nudge preserves line 1 and appends [quartermaster.clocks] on line 2.
	if err := writeEvent(Event{Bead: "task-1", Kind: EventMerged, Summary: "PR merged", At: now}); err != nil {
		t.Fatal(err)
	}
	st := &TickerState{CoordReady: now.Add(-time.Minute), CoordSeq: 1}
	ticker.nudgeCoordinator(st, agents, now)
	if !st.LastNudge.Equal(now) {
		t.Fatalf("LastNudge = %v, want %v", st.LastNudge, now)
	}
	lines := logLines(t, toolDir, "herdr")
	if len(lines) < 2 {
		t.Fatalf("expected 2-line herdr prompt with clocks header, got %q", lines)
	}
	wantLine1 := "agent prompt w:c1 [quartermaster ticker: automated, not the user, approves nothing] 1 new inbox item(s). Run `quartermaster context`."
	if lines[0] != wantLine1 {
		t.Errorf("line 1 = %q, want %q", lines[0], wantLine1)
	}
	for _, want := range []string{
		clocksHeaderTag + " ",
		"lease L8 task-1 expires in 1h42m",
		"delegation " + dlg.ID + " (task-1) deadline 9m",
		"dispatches 4/5 left/hr (next in 50m)",
		"verifier 19m/run",
	} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("nudge clocks line missing %q: %q", want, lines[1])
		}
	}
}
