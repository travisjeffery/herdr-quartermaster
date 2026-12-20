package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var healthNow = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

func healthQuotaProv(pct float64, fresh bool, at time.Time) *quotaSnapshotProvider {
	return &quotaSnapshotProvider{HeadroomPct: &pct, Fresh: fresh, At: at}
}

func healthQuotaOK(now time.Time) *quotaSnapshot {
	return &quotaSnapshot{
		GeneratedAt: now.Add(-time.Minute),
		Antigravity: healthQuotaProv(90, true, now.Add(-time.Minute)),
		Claude:      healthQuotaProv(80, true, now.Add(-time.Minute)),
		OpenAI:      healthQuotaProv(70, true, now.Add(-time.Minute)),
	}
}

func healthInputs(now time.Time) boardHealthInputs {
	return boardHealthInputs{
		exec:          execHealth{Up: true, PID: 42, Active: 0},
		status:        coordinatorExecStatus{Alive: true, Phase: execPhaseIdle, PID: 42},
		model:         "provider/model-x",
		quota:         healthQuotaOK(now),
		router:        rpcDelegatedConfig().routerConfig(),
		routerApplies: true,
	}
}

func TestBoardHealthLayer2States(t *testing.T) {
	cfg := rpcDelegatedConfig()
	now := healthNow

	t.Run("up is quiet", func(t *testing.T) {
		h := buildBoardHealth(cfg, healthInputs(now), now)
		if !h.Applicable || h.Layer2.State != layer2Up || h.Layer2.Bad || h.badge() != "" {
			t.Fatalf("health = %+v badge %q", h.Layer2, h.badge())
		}
		main, detail := h.stripLines()
		if !strings.Contains(main, "Layer 2 up · provider/model-x") || !strings.Contains(main, "router ok") || detail != "" {
			t.Fatalf("strip = %q / %q", main, detail)
		}
	})

	t.Run("crashed is down and badged", func(t *testing.T) {
		in := healthInputs(now)
		in.exec = execHealth{Cause: execCauseCrashed, PID: 42, Active: -1}
		in.status = coordinatorExecStatus{Phase: execPhaseBusy, PID: 42}
		h := buildBoardHealth(cfg, in, now)
		if h.Layer2.State != layer2Down || !h.Layer2.Bad || !strings.Contains(h.badge(), "L2 down") {
			t.Fatalf("health = %+v badge %q", h.Layer2, h.badge())
		}
	})

	t.Run("failed is errored with model and last error", func(t *testing.T) {
		in := healthInputs(now)
		in.exec = execHealth{Cause: execCauseFailed, Detail: "pi exited on its own: exit status 4", Active: -1}
		in.status = coordinatorExecStatus{Phase: execPhaseFailed, Error: "pi exited on its own: exit status 4"}
		h := buildBoardHealth(cfg, in, now)
		if h.Layer2.State != layer2Errored || !h.Layer2.Bad || h.Layer2.LastError == "" {
			t.Fatalf("health = %+v", h.Layer2)
		}
		main, detail := h.stripLines()
		if !strings.Contains(main, "Layer 2 errored · provider/model-x") || !strings.Contains(detail, "last error: pi exited") {
			t.Fatalf("strip = %q / %q", main, detail)
		}
		if got := h.inspectLine(); !strings.Contains(got, "model provider/model-x") || !strings.Contains(got, "exec.json:") {
			t.Fatalf("inspect = %q", got)
		}
	})

	t.Run("busy with no turn is stalled", func(t *testing.T) {
		in := healthInputs(now)
		in.status.Busy = true
		in.status.Phase = execPhaseBusy
		in.status.LastTurnAt = now.Add(-10 * time.Minute)
		h := buildBoardHealth(cfg, in, now)
		if h.Layer2.State != layer2Stalled || !h.Layer2.Bad {
			t.Fatalf("health = %+v", h.Layer2)
		}
	})

	t.Run("a stalled running delegation stalls Layer 2", func(t *testing.T) {
		in := healthInputs(now)
		in.delegations = []Delegation{{ID: "dlg-example", State: DelegationRunning, UpdatedAt: now.Add(-10 * time.Minute)}}
		h := buildBoardHealth(cfg, in, now)
		if len(h.Stalled) != 1 || h.Layer2.State != layer2Stalled || !h.Layer2.Bad {
			t.Fatalf("health = %+v stalled %+v", h.Layer2, h.Stalled)
		}
	})

	t.Run("starting is not badged", func(t *testing.T) {
		in := healthInputs(now)
		in.exec = execHealth{Cause: execCauseStarting, Active: -1}
		in.status = coordinatorExecStatus{Phase: execPhaseStarting}
		h := buildBoardHealth(cfg, in, now)
		if h.Layer2.State != layer2Starting || h.Layer2.Bad || h.badge() != "" {
			t.Fatalf("health = %+v badge %q", h.Layer2, h.badge())
		}
	})

	t.Run("direct mode does not apply", func(t *testing.T) {
		h := buildBoardHealth(Config{}, healthInputs(now), now)
		if h.Applicable || h.badge() != "" {
			t.Fatalf("health = %+v", h)
		}
		if main, _ := h.stripLines(); main != "" {
			t.Fatalf("strip in direct mode = %q", main)
		}
	})
}

func TestBoardHealthRouter(t *testing.T) {
	cfg := rpcDelegatedConfig()
	now := healthNow

	t.Run("no snapshot is stale and badged", func(t *testing.T) {
		in := healthInputs(now)
		in.quota = nil
		h := buildBoardHealth(cfg, in, now)
		if !h.Router.Stale || !strings.Contains(h.badge(), "router stale") {
			t.Fatalf("router = %+v badge %q", h.Router, h.badge())
		}
	})

	t.Run("every fresh reading low is exhausted", func(t *testing.T) {
		in := healthInputs(now)
		in.quota.Antigravity = healthQuotaProv(10, true, now)
		in.quota.Claude = healthQuotaProv(15, true, now)
		in.quota.OpenAI = healthQuotaProv(5, true, now)
		h := buildBoardHealth(cfg, in, now)
		if !h.Router.Exhausted || len(h.Router.Warnings) != 3 || !strings.Contains(h.badge(), "router exhausted") {
			t.Fatalf("router = %+v badge %q", h.Router, h.badge())
		}
	})

	t.Run("one healthy provider is a warning not exhaustion", func(t *testing.T) {
		in := healthInputs(now)
		in.quota.Claude = healthQuotaProv(10, true, now)
		in.quota.OpenAI = healthQuotaProv(10, true, now)
		h := buildBoardHealth(cfg, in, now)
		if h.Router.Exhausted || h.Router.Stale || h.badge() != "" {
			t.Fatalf("router = %+v badge %q", h.Router, h.badge())
		}
		if main, detail := h.stripLines(); !strings.Contains(main, "router low") || !strings.Contains(detail, "claude quota low") {
			t.Fatalf("strip = %q / %q", main, detail)
		}
	})

	t.Run("a stale chain reading is stale", func(t *testing.T) {
		in := healthInputs(now)
		in.quota.Claude = healthQuotaProv(80, false, now.Add(-7*time.Hour))
		h := buildBoardHealth(cfg, in, now)
		if !h.Router.Stale {
			t.Fatalf("router = %+v", h.Router)
		}
	})

	t.Run("a stale provider off the chain is ignored", func(t *testing.T) {
		in := healthInputs(now)
		in.router = piRouterConfig{CoordinatorModels: []string{"anthropic/claude-opus-5-5"}, ThresholdPct: 20}
		in.quota.Antigravity = healthQuotaProv(90, false, now.Add(-7*time.Hour))
		h := buildBoardHealth(cfg, in, now)
		if h.Router.Stale || len(h.Router.Warnings) != 0 {
			t.Fatalf("router = %+v", h.Router)
		}
	})

	t.Run("an old snapshot is stale", func(t *testing.T) {
		in := healthInputs(now)
		in.quota.GeneratedAt = now.Add(-quotaMaxAge - time.Hour)
		h := buildBoardHealth(cfg, in, now)
		if !h.Router.Stale {
			t.Fatalf("router = %+v", h.Router)
		}
	})

	t.Run("acp/claude-sub maps to claude and other acp models map to no reading", func(t *testing.T) {
		got := routerChainQuotaNames(piRouterConfig{
			CoordinatorModels: []string{"acp/claude-sub/opus", "acp/muse", "acp/other", "acp/claude-other/opus"},
		})
		if !got["claude"] || len(got) != 1 {
			t.Fatalf("routerChainQuotaNames = %+v, want only claude", got)
		}

		if other := routerChainQuotaNames(piRouterConfig{
			CoordinatorModels: []string{"acp/muse", "acp/other", "acp/claude-other/opus"},
		}); len(other) != 0 {
			t.Fatalf("routerChainQuotaNames(other acp) = %+v, want empty", other)
		}

		in := healthInputs(now)
		in.router = piRouterConfig{
			CoordinatorModels: []string{"acp/claude-sub/opus"},
			ThresholdPct:      20,
			Providers:         map[string]piRouterProviderConfig{"claude": {ThresholdPct: 35, RecoverPct: 50}},
		}
		in.quota.Antigravity = healthQuotaProv(90, false, now.Add(-7*time.Hour))
		in.quota.Claude = healthQuotaProv(30, true, now)
		h := buildBoardHealth(cfg, in, now)
		if h.Router.Stale || !h.Router.Low || !h.Router.Exhausted {
			t.Fatalf("router = %+v, want low & exhausted at claude-specific threshold 35%% (30%% left) without stale antigravity", h.Router)
		}
	})
}

func TestBoardHealthBreakers(t *testing.T) {
	now := healthNow
	in := healthInputs(now)
	in.breakers = []string{"b-1"}
	h := buildBoardHealth(rpcDelegatedConfig(), in, now)
	if main, _ := h.stripLines(); !strings.Contains(main, "paused by a circuit breaker: b-1") {
		t.Fatalf("strip = %q", main)
	}
	if h.badge() != "" {
		t.Fatalf("badge = %q", h.badge())
	}
}

func TestFindStalledDelegations(t *testing.T) {
	now := healthNow
	ds := []Delegation{
		{ID: "dlg-fresh0000001", State: DelegationRunning, UpdatedAt: now.Add(-time.Minute)},
		{ID: "dlg-stalled00001", State: DelegationRunning, UpdatedAt: now.Add(-10 * time.Minute)},
		{ID: "dlg-errored00001", State: DelegationRunning, UpdatedAt: now.Add(-time.Minute)},
		{ID: "dlg-queued000001", State: DelegationQueued, UpdatedAt: now.Add(-time.Hour)},
		{ID: "dlg-parked000001", State: DelegationParked, Summary: "waiting on the operator", UpdatedAt: now.Add(-time.Hour)},
		{ID: "dlg-flipped00001", State: DelegationParked, Summary: "stalled: no progress for 9m", UpdatedAt: now.Add(-9 * time.Minute)},
		{ID: "dlg-done00000001", State: DelegationBlocked, Terminal: true, UpdatedAt: now.Add(-time.Hour)},
	}
	got := findStalledDelegations(ds, map[string]string{"dlg-errored00001": "no credentials"}, nil, now)
	want := []string{"dlg-queued000001", "dlg-stalled00001", "dlg-flipped00001", "dlg-errored00001"}
	if len(got) != len(want) {
		t.Fatalf("stalled = %+v", got)
	}
	for i, id := range want {
		if got[i].Delegation.ID != id {
			t.Fatalf("stalled[%d] = %s, want %s (all %+v)", i, got[i].Delegation.ID, id, got)
		}
	}
	byID := map[string]stalledDelegation{}
	for _, sd := range got {
		byID[sd.Delegation.ID] = sd
	}
	if !byID["dlg-errored00001"].Errored || byID["dlg-errored00001"].Reason != "errored: no credentials" {
		t.Errorf("errored = %+v", byID["dlg-errored00001"])
	}
	if !byID["dlg-flipped00001"].Flipped || byID["dlg-stalled00001"].Flipped {
		t.Errorf("flipped flags wrong: %+v", byID)
	}
	if r := byID["dlg-stalled00001"].Reason; r != "stalled: no progress for 10m" {
		t.Errorf("stalled reason = %q", r)
	}
}

func runningDelegation(t *testing.T, goal string, at time.Time) Delegation {
	t.Helper()
	d, err := CreateDelegation(DelegationRequest{Goal: goal, Task: "b-1", CreatedBy: "desk"}, at)
	if err != nil {
		t.Fatal(err)
	}
	d, err = TransitionDelegation(d.ID, DelegationRunning, "delivered to the background coordinator", "coordinator", at)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A running delegation that stalls (or whose delivery errored) leaves
// "running" for "parked" with the reason on it, and earns exactly one
// desktop toast however many passes see it afterwards.
func TestFlipStalledDelegationsParksAndToastsOnce(t *testing.T) {
	delegationStateDir(t)
	start := healthNow.Add(-time.Hour)
	stalled := runningDelegation(t, "ship the release", start)
	errored := runningDelegation(t, "close the old tasks", start)
	if err := saveCoordinatorExecReceipt(coordinatorExecReceipt{
		DelegationID: errored.ID, State: execReceiptPending,
		Error: "no credentials for anthropic", Refusals: 1, QueuedAt: start,
	}); err != nil {
		t.Fatal(err)
	}
	fresh := runningDelegation(t, "just started", healthNow)

	ds, err := ActiveDelegations()
	if err != nil {
		t.Fatal(err)
	}
	found := findStalledDelegations(ds, delegationReceiptErrors(ds), nil, healthNow)
	if len(found) != 2 {
		t.Fatalf("stalled = %+v", found)
	}
	milestones := flipStalledDelegations(found, healthNow, nil)
	if len(milestones) != 2 {
		t.Fatalf("milestones = %+v", milestones)
	}
	for _, want := range []struct{ id, prefix string }{
		{stalled.ID, "stalled: no progress for "},
		{errored.ID, "errored: no credentials"},
	} {
		d, err := GetDelegation(want.id)
		if err != nil || d.State != DelegationParked || d.Terminal {
			t.Fatalf("%s after flip = %+v, %v", want.id, d, err)
		}
		if !strings.HasPrefix(d.Summary, want.prefix) {
			t.Errorf("%s summary = %q, want prefix %q", want.id, d.Summary, want.prefix)
		}
	}
	if d, _ := GetDelegation(fresh.ID); d.State != DelegationRunning {
		t.Fatalf("fresh delegation flipped too: %+v", d)
	}

	// A second pass sees them parked by the flip and flips nothing again.
	ds, _ = ActiveDelegations()
	again := findStalledDelegations(ds, delegationReceiptErrors(ds), nil, healthNow.Add(time.Minute))
	if len(again) != 2 {
		t.Fatalf("parked flips should stay listed for a re-nudge: %+v", again)
	}
	if ms := flipStalledDelegations(again, healthNow.Add(time.Minute), nil); len(ms) != 0 {
		t.Fatalf("second pass flipped again: %+v", ms)
	}

	// Each milestone toasts exactly once through the desktop journal,
	// however often it is reconciled again.
	calls := 0
	var gotTitle, gotBody string
	submit := func(n desktopNotification) desktopResult {
		title, body := n.Title, n.Body
		calls++
		gotTitle, gotBody = title, body
		return desktopResult{"submitted", "notifier-exited-zero"}
	}
	if err := reconcileDesktopWith(nil, milestones[:1], DesktopConfig{}, healthNow, submit); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || gotTitle != "Quartermaster: work stopped" || !strings.Contains(gotBody, milestones[0].Summary) {
		t.Fatalf("toast = %d %q %q", calls, gotTitle, gotBody)
	}
	if err := reconcileDesktopWith(nil, milestones[:1], DesktopConfig{}, healthNow.Add(2*time.Minute), submit); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("the same flip toasted twice: calls=%d", calls)
	}
	if err := reconcileDesktopWith(nil, milestones[1:], DesktopConfig{}, healthNow.Add(3*time.Minute), submit); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("the second flip never toasted: calls=%d", calls)
	}
}

func TestRenudgeDelegations(t *testing.T) {
	delegationStateDir(t)
	start := healthNow.Add(-time.Hour)
	d := runningDelegation(t, "ship the release", start)
	flipped, changed, err := TransitionDelegationIf(d.ID, DelegationRunning, DelegationParked, "stalled: no progress for 1h", stallFlipBy, healthNow)
	if err != nil || !changed || flipped.State != DelegationParked {
		t.Fatalf("flip = %+v changed=%v err=%v", flipped, changed, err)
	}

	// Over pi-rpc with no supervisor running, a re-nudge fails loudly and
	// leaves the delegation parked rather than claiming it runs again.
	if _, err := renudgeDelegations(rpcDelegatedConfig(), []string{d.ID}, healthNow); err == nil || !strings.Contains(err.Error(), "Layer 2 is down") {
		t.Fatalf("renudge with Layer 2 down = %v", err)
	}
	if got, _ := GetDelegation(d.ID); got.State != DelegationParked {
		t.Fatalf("failed re-nudge un-parked the delegation: %+v", got)
	}

	// A herdr Layer 2 is woken with its queued notice and the delegation
	// goes back to running.
	herdrCfg := Config{CoordinatorName: "quartermaster", CoordinatorAgent: "claude", CoordinatorMode: coordinatorModeDelegated}
	text, err := renudgeDelegations(herdrCfg, []string{d.ID}, healthNow)
	if err != nil || !strings.Contains(text, d.ID) {
		t.Fatalf("renudge = %q, %v", text, err)
	}
	if got, _ := GetDelegation(d.ID); got.State != DelegationRunning {
		t.Fatalf("re-nudged delegation = %+v", got)
	}
	if b, err := os.ReadFile(filepath.Join(outboxDir(), "quartermaster.md")); err != nil || len(b) == 0 {
		t.Fatalf("herdr Layer 2 was not woken: %v", err)
	}
}

func TestDeskHealthRowOnlyWhenBad(t *testing.T) {
	cfg := rpcDelegatedConfig()
	agents := map[string]Agent{cfg.deskName(): {Name: cfg.deskName(), PaneID: "w2:p1"}}
	healthy := boardHealth{Applicable: true, Layer2: layer2Health{Applicable: true, State: layer2Up}}
	if row, ok := deskHealthRow(cfg, healthy, agents); ok {
		t.Fatalf("healthy desk row badged: %+v", row)
	}

	down := healthy
	down.Layer2 = layer2Health{Applicable: true, State: layer2Down, Bad: true}
	row, ok := deskHealthRow(cfg, down, agents)
	if !ok || row.Name != cfg.deskName() || row.Pane != "w2:p1" ||
		!strings.Contains(row.Tokens["sh_state"], "L2 down") || row.Tokens["sh_rank"] != "!desk" {
		t.Fatalf("down desk row = %+v ok=%v", row, ok)
	}

	routerOnly := healthy
	routerOnly.Router = routerHealth{Applicable: true, Exhausted: true}
	if _, ok := deskHealthRow(cfg, routerOnly, agents); !ok {
		t.Fatal("router exhaustion alone should badge the desk row")
	}
	routerOnly.Router = routerHealth{Applicable: true, Stale: true}
	if _, ok := deskHealthRow(cfg, routerOnly, agents); !ok {
		t.Fatal("router staleness alone should badge the desk row")
	}

	if _, ok := deskHealthRow(cfg, down, map[string]Agent{}); ok {
		t.Fatal("no desk agent, no row")
	}
	if _, ok := deskHealthRow(cfg, boardHealth{}, agents); ok {
		t.Fatal("direct-mode health badged a desk row")
	}
}

func TestBoardHealthStripAndActions(t *testing.T) {
	f := &fakeBoard{tasks: []Task{{ID: "bk-1", Title: "A task", Status: StatusInProgress, Priority: 2, UpdatedAt: t0}}}
	env := f.env()
	restarts := 0
	env.restartLayer2 = func() (string, error) {
		restarts++
		return "Layer 2 restarted: idle, pid 9", nil
	}
	var renudged []string
	env.renudgeStalled = func(ids []string) (string, error) {
		renudged = append(renudged, ids...)
		return "re-nudged 1 delegation(s)", nil
	}
	health := boardHealth{
		Applicable: true,
		Layer2: layer2Health{
			Applicable: true, State: layer2Errored, Backend: rpcBackend,
			Model: "provider/model-x", LastError: "pi exited on its own", Bad: true,
		},
		Stalled: []stalledDelegation{{
			Delegation: Delegation{ID: "dlg-example", Task: "bk-1", State: DelegationParked},
			Reason:     "stalled: no progress for 9m", Flipped: true,
		}},
		Router:   routerHealth{Applicable: true, Stale: true, Warnings: []string{"claude quota stale"}},
		Breakers: []string{"bk-1"},
	}
	m := newBoard(Config{}, env, boardData{Tasks: f.tasks, TasksAt: t0, Health: health}, func() time.Time { return t0 })

	lines := screenLines(renderBoard(m, 150, 30))
	screen := strings.Join(lines, "\n")
	for _, want := range []string{
		"Layer 2 errored · provider/model-x", "1 stalled", "router stale",
		"paused by a circuit breaker: bk-1", "last error: pi exited on its own",
		"dlg-example (bk-1) stalled: no progress for 9m", "claude quota stale",
	} {
		if !strings.Contains(screen, want) {
			t.Errorf("strip missing %q:\n%s", want, screen)
		}
	}
	if len(lines) < 3 || !strings.Contains(lines[1], "Layer 2 errored") {
		t.Fatalf("strip is not pinned under the title: %q", lines[:min(3, len(lines))])
	}
	// The strip still renders on the smallest terminal the board allows.
	if tiny := screenLines(renderBoard(m, 40, 6)); len(tiny) != 6 || !strings.Contains(tiny[1], "Layer 2 errored") {
		t.Fatalf("tiny render = %q", tiny)
	}

	// H inspects, then n re-nudges the stalled delegation.
	if cmds := m.key("H"); len(cmds) != 0 || m.ask == nil {
		t.Fatalf("H = cmds %d ask %+v", len(cmds), m.ask)
	}
	for _, want := range []string{"model provider/model-x", "last error: pi exited on its own", "R restart Layer 2", "n re-nudge 1 stalled"} {
		if !strings.Contains(m.ask.prompt, want) {
			t.Errorf("inspect prompt missing %q: %q", want, m.ask.prompt)
		}
	}
	cmds := m.key("n")
	if len(cmds) != 1 {
		t.Fatalf("n started %d cmds", len(cmds))
	}
	if dm, ok := cmds[0]().(doneMsg); !ok || dm.err != nil || len(renudged) != 1 || renudged[0] != "dlg-example" {
		t.Fatalf("re-nudge = %+v renudged %v", dm, renudged)
	}

	// H then R asks before restarting; y runs it.
	m.key("H")
	if cmds := m.key("R"); len(cmds) != 0 || m.ask == nil || restarts != 0 {
		t.Fatalf("R restarted without confirming: cmds %d ask %+v restarts %d", len(cmds), m.ask, restarts)
	}
	cmds = m.key("y")
	if len(cmds) != 1 {
		t.Fatalf("y started %d cmds", len(cmds))
	}
	if dm, ok := cmds[0]().(doneMsg); !ok || dm.err != nil || restarts != 1 {
		t.Fatalf("restart = %+v restarts %d", dm, restarts)
	}

	// Direct mode: no strip, and H says why instead of opening an ask.
	direct := newBoard(Config{}, f.env(), boardData{Tasks: f.tasks, TasksAt: t0}, func() time.Time { return t0 })
	if screen := strings.Join(screenLines(renderBoard(direct, 150, 30)), "\n"); strings.Contains(screen, "Layer 2") {
		t.Fatalf("direct-mode board rendered a strip:\n%s", screen)
	}
	direct.key("H")
	if direct.ask != nil || !strings.Contains(direct.status, "direct mode has no Layer 2") {
		t.Fatalf("direct H = ask %+v status %q", direct.ask, direct.status)
	}
}
