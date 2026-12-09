package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPiCoordinatorPolicy(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	cmd := exec.Command("node", "--test", "testdata/pi-coordinator.test.mjs")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestPiCoordinatorNeverPastes(t *testing.T) {
	dir := fakeTools(t)
	cfg := defaultConfig()
	cfg.CoordinatorAgent = "pi"
	cfg.Nudge = true
	ticker := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	if err := writeEvent(Event{At: now, Kind: "changed", Bead: "task-1"}); err != nil {
		t.Fatal(err)
	}
	a := Agent{Name: cfg.CoordinatorName, PaneID: "fixture:p1", Status: "idle"}
	a.Session.Agent = "pi"
	a.Session.Kind = "path"
	a.Session.Value = "/fixture/session.jsonl"
	agents := map[string]Agent{a.Name: a}
	st := &TickerState{CoordReady: now.Add(-time.Hour)}
	ticker.nudgeCoordinator(st, agents, now) // absent socket
	if !st.LastNudge.IsZero() {
		t.Fatal("absent socket acknowledged")
	}
	if err := os.MkdirAll(piControlDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", piCoordinatorSocket())
	if err != nil {
		t.Fatal(err)
	}
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	listener.Close() // stale socket/token
	os.WriteFile(piCoordinatorSocket()+".token", []byte("fixture"), 0o600)
	ticker.nudgeCoordinator(st, agents, now)
	if !st.LastNudge.IsZero() {
		t.Fatal("stale socket acknowledged")
	}
	// Unknown/mismatched identity and remote pi must fail closed too.
	for _, kind := range []string{"", "id"} {
		a.Session.Kind = kind
		agents[a.Name] = a
		ticker.nudgeCoordinator(st, agents, now)
	}
	a.Session.Agent = ""
	agents[a.Name] = a
	ticker.nudgeCoordinator(st, agents, now)
	if lines := logLines(t, dir, "herdr"); strings.TrimSpace(strings.Join(lines, "")) != "" {
		t.Fatalf("terminal fallback: %v", lines)
	}
}

func TestPiCoordinatorDurableAcceptanceAndRetry(t *testing.T) {
	fakeTools(t)
	short, err := os.MkdirTemp("", "qm-inbox-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	t.Setenv("QUARTERMASTER_STATE_DIR", short)
	os.MkdirAll(piControlDir(), 0o700)
	os.WriteFile(piCoordinatorSocket()+".token", []byte("fixture"), 0o600)
	ln, err := net.Listen("unix", piCoordinatorSocket())
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	calls := make(chan piRequest, 8)
	go func() {
		for i := 0; i < 3; i++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadBytes('\n')
			var req piRequest
			json.Unmarshal(line, &req)
			calls <- req
			// First reply lost after acceptance, then stale-session response, then success.
			if i == 1 {
				json.NewEncoder(conn).Encode(piResponse{OK: true, Session: "/wrong"})
			}
			if i == 2 {
				json.NewEncoder(conn).Encode(piResponse{OK: true, Session: req.Session, Ack: req.Through})
			}
			conn.Close()
		}
	}()
	cfg := defaultConfig()
	cfg.CoordinatorAgent = "pi"
	cfg.Nudge = true
	ticker := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	writeEvent(Event{At: now, Bead: "task-1", Kind: "changed"})
	a := Agent{Name: cfg.CoordinatorName, Status: "working"}
	a.Session.Agent = "pi"
	a.Session.Kind = "path"
	a.Session.Value = filepath.Join(short, "session.jsonl")
	writeCoordinatorReceipt(t, a.Session.Value, fmt.Sprintf("%019d", now.UnixNano()))
	st := &TickerState{}
	for i := 0; i < 3; i++ {
		ticker.nudgeCoordinator(st, map[string]Agent{a.Name: a}, now)
		if i < 2 && !st.LastNudge.IsZero() {
			t.Fatal("unconfirmed delivery acknowledged")
		}
	}
	first, second, third := <-calls, <-calls, <-calls
	if first != second || second != third || first.Op != "inbox" || first.Text != "" {
		t.Fatalf("unstable retry: %#v %#v %#v", first, second, third)
	}
	if !st.LastNudge.Equal(now) {
		t.Fatalf("not acknowledged: %v", st.LastNudge)
	}
}

func TestPiCoordinatorCompanionEmbedded(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	file, err := piExtensionFile()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(file), "coordinator.ts"))
	if err != nil || string(data) != string(piCoordinatorExtension) {
		t.Fatalf("missing companion: %v", err)
	}
	// Keep the coordinator transport free of editor mutations and user prompts.
	for _, s := range []string{".sendUserMessage(", ".setEditorText(", ".pasteToEditor(", ".setEditorComponent("} {
		if strings.Contains(string(data), s) {
			t.Fatalf("unsafe coordinator API: %s", s)
		}
	}
}

func TestPiCoordinatorStatusAndWakeState(t *testing.T) {
	idleMs := int64(42000)
	ticker, coord, _ := coordinatorFixture(t, func(req piRequest) piResponse {
		return piResponse{
			OK:        true,
			Session:   req.Session,
			Queued:    true,
			WakeState: "ready",
			IdleMs:    &idleMs,
		}
	})
	now := time.Now()
	if err := writeEvent(Event{At: now.Add(-time.Minute), Bead: "task-1", Kind: EventMerged}); err != nil {
		t.Fatal(err)
	}
	st := TickerState{}
	got := ticker.nudgePiCoordinator(&st, coord, now)
	if got == nil || got.WakeState != "ready" || !got.Queued || got.IdleMs == nil || *got.IdleMs != idleMs {
		t.Fatalf("nudgePiCoordinator status = %+v, want ready/queued/42000ms", got)
	}
	probed, ok := probePiCoordinatorStatus(coord)
	if !ok || probed == nil || probed.WakeState != "ready" || !probed.Queued || probed.IdleMs == nil || *probed.IdleMs != idleMs {
		t.Fatalf("probePiCoordinatorStatus = %+v (%v), want ready/queued/42000ms", probed, ok)
	}
}

// The delegated desk session loads the same extension as every pi: it gets
// the desk wakeup channel beside the coordinator's, and, like the
// coordinator, never the worker card tools.
func TestPiExtensionRegistersDeskChannel(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	ext, err := filepath.Abs("pi/quartermaster.ts")
	if err != nil {
		t.Fatal(err)
	}
	driver := filepath.Join(t.TempDir(), "driver.mjs")
	src := `
const [extPath] = process.argv.slice(2);
const { default: factory } = await import(extPath);
const flags = [], commands = [], tools = [];
factory({
  registerFlag(name) { flags.push(name); },
  registerCommand(name) { commands.push(name); },
  getFlag() { return ""; },
  on() {},
  appendEntry() {},
  registerTool(def) { tools.push(def.name); },
  events: { emit() {} },
});
console.log(JSON.stringify({ flags, commands, tools }));
`
	if err := os.WriteFile(driver, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--quartermaster-coordinator", "--quartermaster-desk"} {
		cmd := exec.Command("node", driver, ext, flag, "/tmp/qm-test.sock")
		cmd.Env = append(os.Environ(), "QUARTERMASTER_BEAD=b-42")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v\n%s", flag, err, out)
		}
		var res struct{ Flags, Commands, Tools []string }
		if err := json.Unmarshal(out, &res); err != nil {
			t.Fatalf("%s: %v\n%s", flag, err, out)
		}
		for _, want := range []string{"quartermaster-coordinator", "quartermaster-desk"} {
			if !slices.Contains(res.Flags, want) {
				t.Errorf("%s: flag %s not registered: %v", flag, want, res.Flags)
			}
		}
		for _, want := range []string{"quartermaster-inbox-connect", "quartermaster-desk-connect"} {
			if !slices.Contains(res.Commands, want) {
				t.Errorf("%s: command %s not registered: %v", flag, want, res.Commands)
			}
		}
		for _, worker := range []string{"ask_user", "report_milestone"} {
			if slices.Contains(res.Tools, worker) {
				t.Errorf("%s: registered worker tool %s", flag, worker)
			}
		}
	}
}

// The pi extension's desk channel, as node loads it, wakes the desk session
// with the ticker's own notice, which names the cursor read; the
// coordinator's channel keeps its own notice.
func TestPiDeskChannelNoticeNamesCursorRead(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	ext, err := filepath.Abs("pi/coordinator.ts")
	if err != nil {
		t.Fatal(err)
	}
	src := `const m = await import(process.argv[1]); console.log(JSON.stringify({ desk: m.deskChannel.notice, coordinator: m.coordinatorChannel.notice }));`
	out, err := exec.Command("node", "--input-type=module", "-e", src, ext).Output()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var got struct{ Desk, Coordinator string }
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got.Desk != deskNotice || !strings.Contains(got.Desk, "`quartermaster desk events --since ") {
		t.Fatalf("desk channel notice = %q, want the ticker's %q", got.Desk, deskNotice)
	}
	if strings.Contains(got.Coordinator, "desk events") || !strings.Contains(got.Coordinator, "`quartermaster context`") {
		t.Fatalf("coordinator channel notice = %q", got.Coordinator)
	}
}

func TestPiCoordinatorWakeupHeaderClocks(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	var seenReq piRequest
	ticker, coord, _ := coordinatorFixture(t, func(req piRequest) piResponse {
		seenReq = req
		return piResponse{
			OK:        true,
			Session:   req.Session,
			Queued:    req.Op == "inbox",
			WakeState: "ready",
		}
	})
	ticker.cfg.Autonomy.Budget = BudgetConfig{Steps: 30, Applies: 3, Dispatches: 5}
	ticker.cfg.Verifier.Minutes = 18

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
	dlg, err := CreateDelegation(DelegationRequest{Goal: "triage queue", Bead: "task-1", Deadline: &dl}, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeEvent(Event{At: now.Add(-30 * time.Second), Bead: "task-1", Kind: EventMerged}); err != nil {
		t.Fatal(err)
	}

	st := TickerState{}
	loadsBefore := autonomyLoadCount.Load()
	got := ticker.nudgePiCoordinator(&st, coord, now)
	if got == nil {
		t.Fatal("nudgePiCoordinator returned nil")
	}
	// Preserve the no-arbitrary-text security invariant on the inbox socket and
	// avoid wasted per-tick clock/autonomy disk scans during inbox nudges/polls.
	if seenReq.Op != "inbox" || seenReq.Text != "" {
		t.Fatalf("inbox socket request violated watermark-only invariant: %+v", seenReq)
	}
	if delta := autonomyLoadCount.Load() - loadsBefore; delta != 0 {
		t.Fatalf("nudgePiCoordinator triggered %d loadAutonomy calls, want 0", delta)
	}

	clocksLine := coordinatorWakeupClocksHeader(ticker.cfg, now)
	for _, want := range []string{
		clocksHeaderTag + " ",
		"lease L8 task-1 expires in 1h42m",
		"delegation " + dlg.ID + " (task-1) deadline 9m",
		"dispatches 4/5 left/hr (next in 50m)",
		"verifier 18m/run",
	} {
		if !strings.Contains(clocksLine, want) {
			t.Errorf("coordinatorWakeupClocksHeader missing %q: %q", want, clocksLine)
		}
	}

	// formatCoordinatorWakeupHeader preserves machine-parsed line-1 prefixes verbatim.
	for _, raw := range []string{
		coordinatorExecInboxPrompt("0000000000000000001"),
		coordinatorExecDelegationPrompt(dlg),
		coordinatorExecRecoveryPrompt([]Delegation{dlg}),
	} {
		wrapped := formatCoordinatorWakeupHeader(raw, ticker.cfg, now)
		rawFirst := strings.SplitN(raw, "\n", 2)[0]
		lines := strings.Split(wrapped, "\n")
		if len(lines) < 2 || lines[0] != rawFirst || lines[1] != clocksLine {
			t.Fatalf("formatCoordinatorWakeupHeader broke prefix:\nline0=%q (want %q)\nline1=%q (want %q)",
				lines[0], rawFirst, lines[1], clocksLine)
		}
	}
}
