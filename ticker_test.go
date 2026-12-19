package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	dlg, err := CreateDelegation(DelegationRequest{Goal: "check clocks", Task: "task-1", Deadline: &dl}, now.Add(-time.Minute))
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
	if err := writeEvent(Event{Task: "task-1", Kind: EventMerged, Summary: "PR merged", At: now}); err != nil {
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

func TestTickerHotReloadWorkerBackend(t *testing.T) {
	cfgDir := t.TempDir()
	state := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", state)

	writeCfg := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeCfg(`repo = "/startup/repo"
tick_seconds = 42
coordinator_mode = "delegated"
worker_backend = "herdr"

[tap]
enabled = true
devices = ["phone"]
`)
	startupCfg, err := loadConfig()
	if err != nil {
		t.Fatalf("initial loadConfig: %v", err)
	}
	ticker := Ticker{cfg: startupCfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	routerCfg := startupCfg

	var logs bytes.Buffer
	logf := func(format string, args ...any) {
		fmt.Fprintf(&logs, format+"\n", args...)
	}
	now := time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)

	// 1. Hot-reload worker_backend -> pi-rpc without mutating startup-bound fields.
	writeCfg(`repo = "/other/repo"
tick_seconds = 99
coordinator_mode = "direct"
worker_backend = "pi-rpc"

[tap]
enabled = false
`)
	refreshTickerConfig(&ticker, &routerCfg, loadConfig, now, logf)
	if ticker.cfg.WorkerBackend != rpcBackend {
		t.Fatalf("WorkerBackend = %q, want %q", ticker.cfg.WorkerBackend, rpcBackend)
	}
	if !strings.Contains(logs.String(), "ticker config reload: worker_backend herdr -> pi-rpc") {
		t.Errorf("missing transition log: %q", logs.String())
	}
	if ticker.cfg.Repo != "/startup/repo" || ticker.cfg.TickSeconds != 42 || ticker.cfg.CoordinatorMode != coordinatorModeDelegated || !ticker.cfg.Tap.Enabled {
		t.Fatalf("startup-bound fields mutated on hot reload: repo=%q tick=%d mode=%q tap=%v",
			ticker.cfg.Repo, ticker.cfg.TickSeconds, ticker.cfg.CoordinatorMode, ticker.cfg.Tap.Enabled)
	}

	// 2. Unchanged reload does not spam transition logs.
	logs.Reset()
	refreshTickerConfig(&ticker, &routerCfg, loadConfig, now.Add(time.Minute), logf)
	if strings.Contains(logs.String(), "worker_backend") {
		t.Errorf("unexpected transition log on unchanged config: %q", logs.String())
	}

	// 3. Syntax error preserves last known-good WorkerBackend.
	logs.Reset()
	writeCfg(`repo = "/startup/repo"
worker_backend = [unclosed
`)
	refreshTickerConfig(&ticker, &routerCfg, loadConfig, now.Add(2*time.Minute), logf)
	if ticker.cfg.WorkerBackend != rpcBackend {
		t.Fatalf("syntax error clobbered WorkerBackend: got %q, want %q", ticker.cfg.WorkerBackend, rpcBackend)
	}
	if !strings.Contains(logs.String(), "pi router config reload:") {
		t.Errorf("expected reload error log, got: %q", logs.String())
	}

	// 4. Invalid worker_backend value preserves last known-good WorkerBackend.
	logs.Reset()
	writeCfg(`repo = "/startup/repo"
worker_backend = "bogus"
`)
	refreshTickerConfig(&ticker, &routerCfg, loadConfig, now.Add(3*time.Minute), logf)
	if ticker.cfg.WorkerBackend != rpcBackend {
		t.Fatalf("validation error clobbered WorkerBackend: got %q, want %q", ticker.cfg.WorkerBackend, rpcBackend)
	}
	logs.Reset()
	ticker.applyHotReload(Config{WorkerBackend: "bogus"}, logf)
	if ticker.cfg.WorkerBackend != rpcBackend || !strings.Contains(logs.String(), "ignoring unknown worker_backend") {
		t.Fatalf("direct applyHotReload(bogus): backend=%q logs=%q", ticker.cfg.WorkerBackend, logs.String())
	}

	// 5. Reverting worker_backend back to omitted/herdr reloads cleanly and
	// concurrent value-receiver snapshots (mirroring background goroutines spawned
	// inside t.once) are race-free.
	logs.Reset()
	writeCfg(`repo = "/startup/repo"
`)
	var wg sync.WaitGroup
	for range 4 {
		snap := ticker
		wg.Add(1)
		go func(tCopy Ticker) {
			defer wg.Done()
			_ = tCopy.cfg.WorkerBackend
		}(snap)
	}
	refreshTickerConfig(&ticker, &routerCfg, loadConfig, now.Add(4*time.Minute), logf)
	wg.Wait()
	if ticker.cfg.WorkerBackend != "" {
		t.Fatalf("reverted WorkerBackend = %q, want empty", ticker.cfg.WorkerBackend)
	}
	if !strings.Contains(logs.String(), "ticker config reload: worker_backend pi-rpc -> herdr") {
		t.Errorf("missing revert transition log: %q", logs.String())
	}
}

func TestTickerLaunchMismatchSkipsNativeRPC(t *testing.T) {
	cfg := defaultConfig()
	cfg.WorkerBackend = rpcBackend
	cfg.Agents = map[string]AgentConfig{
		"pi": {BypassArgs: []string{"--dangerously-bypass"}},
	}
	var logs bytes.Buffer
	tk := Ticker{
		cfg:   cfg,
		herdr: Herdr{bin: "/must-not-be-called"},
		log:   log.New(&logs, "", 0),
	}
	native := Agent{Name: "b-1", Kind: "pi", Backend: rpcBackend, Status: "idle", PaneID: "rpc:b-1"}
	th := Thread{Task: Task{ID: "b-1", Status: StatusInProgress}, Agent: &native}
	if got := tk.launchMismatch([]Thread{th}); len(got) != 0 {
		t.Fatalf("launchMismatch touched native pi-rpc worker: %v", got)
	}
	if logs.Len() != 0 {
		t.Fatalf("unexpected herdr call/log for native pi-rpc worker: %s", logs.String())
	}
}

func TestTickerRelaunchStaysOnHerdrUnderPiRPCDefault(t *testing.T) {
	dir := fakeRoleTools(t)
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	repo, _ := initRPCTestGitRepo(t, "main")

	cfg := hostsConfig()
	cfg.Repo = repo
	cfg.Repos = nil
	cfg.WorkerBackend = rpcBackend
	cfg.WorkerAgent = "pi"
	cfg.Agents = map[string]AgentConfig{
		"pi":     {Args: []string{}, BypassArgs: []string{"--dangerously-bypass"}},
		"claude": {Args: []string{}, BypassArgs: []string{"--dangerously-skip-permissions"}},
	}

	for _, tc := range []struct {
		name     string
		id       string
		assignee string
	}{
		{"legacy pi worker with bypass args", "rel-pi", "pi"},
		{"human-assigned legacy worker", "rel-hum", "tj"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(filepath.Join(dir, "herdr.log"))
			b := Task{ID: tc.id, Title: "Relaunch " + tc.id, Status: StatusInProgress, Assignee: tc.assignee}
			br := branchFor(cfg.BranchPrefix, b)
			wt := filepath.Join(t.TempDir(), "wt-"+tc.id)
			runRPCGit(t, repo, "worktree", "add", "-b", br, wt, "main")
			cwd, err := filepath.EvalSymlinks(wt)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
			t.Setenv("FAKE_TASKS_LIST", `[{"id":"`+tc.id+`","title":"Relaunch `+tc.id+`","status":"in_progress","assignee":"`+tc.assignee+`"}]`)
			t.Setenv("FAKE_WORKTREES", `[{"branch":"`+br+`","path":"`+cwd+`","is_linked_worktree":true,"open_workspace_id":""}]`)

			var logs bytes.Buffer
			tk := Ticker{
				cfg:   cfg,
				herdr: newHerdr(),
				tasks: Tasks{},
				log:   log.New(&logs, "", 0),
			}
			snap := Snapshot{Relaunch: true}
			tk.relaunch(Thread{Task: b, Agent: nil}, &snap, false, time.Now())

			if snap.Relaunch {
				t.Fatalf("snap.Relaunch not cleared; logs=%s", logs.String())
			}
			if rpcExists(tc.id) {
				t.Fatalf("Ticker.relaunch migrated %s onto pi-rpc instead of staying on Herdr", tc.id)
			}
			herdrLog := logLines(t, dir, "herdr")
			if !hasLine(herdrLog, "agent start "+tc.id) {
				t.Fatalf("Ticker.relaunch did not restart %s on Herdr:\n%s\nlogs=%s", tc.id, strings.Join(herdrLog, "\n"), logs.String())
			}
		})
	}
}
