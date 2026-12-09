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
	"sync"
	"testing"
	"time"
)

func writeReceipt(t *testing.T, session, customType, through string) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"type": "custom_message", "customType": customType, "details": map[string]string{"session": session, "through": through}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(session, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// deskFixture serves desk-inbox.sock over a real authenticated Unix
// transport with controllable replies. No live socket, journal, transcript,
// task database or terminal is touched.
func deskFixture(t *testing.T, reply func(piRequest) piResponse) (Ticker, Agent, func() []piRequest) {
	t.Helper()
	fakeTools(t)
	dir, err := os.MkdirTemp("", "qm-desk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	if err := os.MkdirAll(piControlDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piDeskSocket()+".token", []byte("fixture-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", piDeskSocket())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls []piRequest
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadBytes('\n')
			var req piRequest
			json.Unmarshal(line, &req)
			mu.Lock()
			calls = append(calls, req)
			mu.Unlock()
			res := piResponse{OK: false, Error: "bad token"}
			if req.Token == "fixture-token" {
				res = reply(req)
			}
			json.NewEncoder(conn).Encode(res)
			conn.Close()
		}
	}()
	t.Cleanup(func() { ln.Close(); <-done })
	cfg := delegatedConfig()
	cfg.CoordinatorAgent = "pi"
	cfg.Nudge = true
	a := Agent{Name: cfg.deskName(), PaneID: "desk:p1", Status: "idle"}
	a.Session.Agent, a.Session.Kind, a.Session.Value = "pi", "path", filepath.Join(dir, "desk.jsonl")
	got := func() []piRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
	return Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}, a, got
}

func writeDeskFixtureEvent(t *testing.T, at time.Time) string {
	t.Helper()
	file, err := writeDeskEvent(DeskEvent{Kind: DeskDelegationDone, DelegationID: "d-1", Summary: "done", At: at})
	if err != nil {
		t.Fatal(err)
	}
	return file
}

func TestPiDeskAcknowledgesOnlyVerifiedDeskReceipts(t *testing.T) {
	for _, kind := range []string{"verified", "no-receipt", "coordinator-receipt", "other-session", "unknown-event", "future", "stale-session"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Now()
			at := now.Add(-time.Minute)
			cursor := fmt.Sprintf("%019d", at.UnixNano())
			ticker, desk, calls := deskFixture(t, func(req piRequest) piResponse {
				res := piResponse{OK: true, Session: req.Session, Ack: req.Through, WakeState: "ready", Queued: false}
				switch kind {
				case "unknown-event":
					res.Ack = fmt.Sprintf("%019d", at.UnixNano()-1)
				case "future":
					res.Ack = fmt.Sprintf("%019d", now.Add(time.Hour).UnixNano())
				case "stale-session":
					res.Session = "/elsewhere.jsonl"
				}
				return res
			})
			writeDeskFixtureEvent(t, at)
			switch kind {
			case "verified", "unknown-event", "future", "stale-session":
				writeReceipt(t, desk.Session.Value, deskMessageType, cursor)
			case "coordinator-receipt":
				// A coordinator-channel receipt never certifies a desk wakeup.
				writeReceipt(t, desk.Session.Value, "quartermaster.inbox", cursor)
			case "other-session":
				writeReceipt(t, desk.Session.Value, deskMessageType, cursor)
				desk.Session.Value = filepath.Join(filepath.Dir(desk.Session.Value), "other.jsonl")
				writeReceipt(t, desk.Session.Value, deskMessageType, "0")
			}
			st := &TickerState{}
			status := ticker.nudgeDesk(st, map[string]Agent{desk.Name: desk}, now)
			reqs := calls()
			if len(reqs) != 1 || reqs[0].Op != "inbox" || reqs[0].Through != cursor || reqs[0].Session != desk.Session.Value || reqs[0].Text != "" {
				t.Fatalf("requests = %+v", reqs)
			}
			if st.Desk == nil {
				t.Fatal("no desk wake state")
			}
			if kind == "verified" {
				if !st.Desk.LastNudge.Equal(at) || status == nil || status.WakeState != "ready" {
					t.Fatalf("verified receipt not acknowledged: %+v %+v", st.Desk, status)
				}
				// Nothing newer: the next pass only asks for status.
				ticker.nudgeDesk(st, map[string]Agent{desk.Name: desk}, now)
				if reqs := calls(); len(reqs) != 2 || reqs[1].Op != "inbox_status" || reqs[1].Through != "" {
					t.Fatalf("follow-up requests = %+v", reqs)
				}
				return
			}
			if !st.Desk.LastNudge.IsZero() {
				t.Fatalf("%s acknowledged: %+v", kind, st.Desk)
			}
		})
	}
}

func TestPiDeskIgnoresCoordinatorInbox(t *testing.T) {
	ticker, desk, calls := deskFixture(t, func(req piRequest) piResponse {
		return piResponse{OK: true, Session: req.Session}
	})
	now := time.Now()
	// Raw inbox churn is the background coordinator's, not the desk's.
	if err := writeEvent(Event{At: now.Add(-time.Minute), Bead: "task-1", Kind: EventMerged}); err != nil {
		t.Fatal(err)
	}
	st := &TickerState{}
	ticker.nudgeDesk(st, map[string]Agent{desk.Name: desk}, now)
	if reqs := calls(); len(reqs) != 1 || reqs[0].Op != "inbox_status" {
		t.Fatalf("raw inbox item woke the desk session: %+v", reqs)
	}
}

func TestPiDeskNeverTypes(t *testing.T) {
	dir := fakeTools(t)
	cfg := delegatedConfig()
	cfg.CoordinatorAgent = "pi"
	cfg.Nudge = true
	ticker := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	writeDeskFixtureEvent(t, now.Add(-time.Minute))
	a := Agent{Name: cfg.deskName(), PaneID: "desk:p1", Status: "idle"}
	a.Session.Agent, a.Session.Kind, a.Session.Value = "pi", "path", "/fixture/desk.jsonl"
	agents := map[string]Agent{a.Name: a}
	st := &TickerState{}
	ticker.nudgeDesk(st, agents, now) // absent socket
	if err := os.MkdirAll(piControlDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", piDeskSocket())
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close() // stale socket/token
	if err := os.WriteFile(piDeskSocket()+".token", []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	ticker.nudgeDesk(st, agents, now)
	// Unknown identity and a remote pi fail closed too.
	for _, kind := range []string{"", "id"} {
		a.Session.Kind = kind
		agents[a.Name] = a
		ticker.nudgeDesk(st, agents, now)
	}
	a.Session.Kind, a.Host = "path", "server"
	agents[a.Name] = a
	ticker.nudgeDesk(st, agents, now)
	if st.Desk == nil || !st.Desk.LastNudge.IsZero() {
		t.Fatalf("unverified desk wake acknowledged: %+v", st.Desk)
	}
	if lines := logLines(t, dir, "herdr"); strings.TrimSpace(strings.Join(lines, "")) != "" {
		t.Fatalf("terminal fallback for a pi desk session: %v", lines)
	}
}

func TestNudgeDeskDirectModeIsInert(t *testing.T) {
	dir := fakeTools(t)
	cfg := defaultConfig()
	cfg.Nudge = true
	ticker := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	writeDeskFixtureEvent(t, now.Add(-time.Minute))
	a := Agent{Name: cfg.deskName(), PaneID: "desk:p1", Status: "idle"}
	st := &TickerState{}
	for range 3 {
		if ticker.nudgeDesk(st, map[string]Agent{a.Name: a}, now.Add(time.Hour)) != nil {
			t.Fatal("direct mode returned a desk status")
		}
	}
	if st.Desk != nil {
		t.Fatalf("direct mode recorded %+v", st.Desk)
	}
	if lines := logLines(t, dir, "herdr"); strings.TrimSpace(strings.Join(lines, "")) != "" {
		t.Fatalf("direct mode typed into a pane: %v", lines)
	}
}

func TestNudgeDeskTypesNonPiOnlyWhenIdle(t *testing.T) {
	dir := fakeTools(t)
	cfg := delegatedConfig() // coordinator_agent claude: the desk session is claude
	cfg.Nudge = true
	ticker := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	a := Agent{Name: cfg.deskName(), PaneID: "desk:p1", Status: "idle", Seq: 1}
	agents := map[string]Agent{a.Name: a}
	st := &TickerState{}
	prompts := func() []string {
		var out []string
		for _, l := range logLines(t, dir, "herdr") {
			if strings.HasPrefix(l, "agent prompt ") {
				out = append(out, l)
			}
		}
		return out
	}
	// Nothing pending: no notice, however idle.
	ticker.nudgeDesk(st, agents, now)
	ticker.nudgeDesk(st, agents, now.Add(cfg.idle()))
	if got := prompts(); len(got) != 0 {
		t.Fatalf("typed with an empty desk inbox: %v", got)
	}
	writeDeskFixtureEvent(t, now.Add(cfg.idle()))
	// Working: never typed into.
	busy := a
	busy.Status, busy.Seq = "working", 2
	ticker.nudgeDesk(st, map[string]Agent{a.Name: busy}, now.Add(2*cfg.idle()))
	if got := prompts(); len(got) != 0 {
		t.Fatalf("typed into a working desk session: %v", got)
	}
	// Idle again, but not for idle_seconds yet.
	a.Seq = 3
	agents[a.Name] = a
	ticker.nudgeDesk(st, agents, now.Add(2*cfg.idle()))
	ticker.nudgeDesk(st, agents, now.Add(2*cfg.idle()+cfg.idle()/2))
	if got := prompts(); len(got) != 0 {
		t.Fatalf("typed before the idle window: %v", got)
	}
	ticker.nudgeDesk(st, agents, now.Add(3*cfg.idle()))
	if got := prompts(); len(got) != 1 || got[0] != "agent prompt desk:p1 "+deskNotice {
		t.Fatalf("prompts = %v", got)
	}
	// Once per new item.
	ticker.nudgeDesk(st, agents, now.Add(5*cfg.idle()))
	if got := prompts(); len(got) != 1 {
		t.Fatalf("typed the same item twice: %v", got)
	}
}

func TestPiDeskPolicy(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	cmd := exec.Command("node", "--test", "testdata/pi-desk.test.mjs")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// The ticker's typed notice (non-pi desk sessions) and the extension's
// wakeup notice (pi desk sessions) are one string, marker included.
func TestDeskNoticeMatchesExtension(t *testing.T) {
	src, err := os.ReadFile("pi/coordinator.ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `messageType: "`+deskMessageType+`",`) || !strings.Contains(string(src), `notice: "`+deskNotice+`",`) {
		t.Fatalf("pi/coordinator.ts deskChannel differs from pidesk.go (%q, %q)", deskMessageType, deskNotice)
	}
	if !strings.HasPrefix(deskNotice, "[quartermaster: automated, not the user, approves nothing") {
		t.Fatalf("desk notice lacks the automated marker: %q", deskNotice)
	}
	assertNoUncalibratedProseBoosters(t, "deskNotice", deskNotice)
}

// The desk notice names the cursor read, a registered desk command, so a
// woken desk session reads what changed rather than the whole desk view.
func TestDeskNoticeNamesCursorRead(t *testing.T) {
	if !strings.Contains(deskNotice, "`quartermaster desk events --since ") || !strings.Contains(deskNotice, "next_since") {
		t.Fatalf("desk notice does not name the cursor read: %q", deskNotice)
	}
	if _, ok := lookupSubcommand(cmdParentDesk, []string{"events"}); !ok {
		t.Fatal("the desk notice names desk events, which is not registered")
	}
}

// The desk session's wakeup state and Layer 2's are separate watermarks on
// separate identities: typing the desk its notice moves only st.Desk, and
// nudging the herdr Layer 2 (coordinator_name) moves only the coordinator's
// LastNudge, CoordReady and CoordSeq.
func TestDeskAndLayer2WakeStateIsolated(t *testing.T) {
	dir := fakeTools(t)
	cfg := delegatedConfig() // claude: the desk session and a herdr Layer 2
	cfg.Nudge = true
	tk := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	desk := Agent{Name: cfg.deskName(), PaneID: "desk:p1", Status: "idle", Seq: 1}
	layer2 := Agent{Name: cfg.CoordinatorName, PaneID: "coord:p1", Status: "idle", Seq: 7}
	agents := map[string]Agent{desk.Name: desk, layer2.Name: layer2}
	writeDeskFixtureEvent(t, now)
	st := &TickerState{}
	tk.nudgeDesk(st, agents, now)
	tk.nudgeDesk(st, agents, now.Add(2*cfg.idle()))
	if st.Desk == nil || st.Desk.LastNudge.IsZero() {
		t.Fatalf("desk wake state = %+v", st.Desk)
	}
	if !st.LastNudge.IsZero() || !st.CoordReady.IsZero() || st.CoordSeq != 0 {
		t.Fatalf("the desk nudge moved Layer 2's state: last %v ready %v seq %d", st.LastNudge, st.CoordReady, st.CoordSeq)
	}
	desk0 := *st.Desk
	inboxFixture(t, Event{Bead: "task-one", Kind: EventMerged, At: now.Add(3 * cfg.idle())})
	tk.nudgeCoordinator(st, agents, now.Add(3*cfg.idle()))
	tk.nudgeCoordinator(st, agents, now.Add(5*cfg.idle()))
	if st.CoordSeq != layer2.Seq || st.LastNudge.IsZero() {
		t.Fatalf("Layer 2 was not nudged on its own state: last %v seq %d", st.LastNudge, st.CoordSeq)
	}
	if *st.Desk != desk0 {
		t.Fatalf("the Layer 2 nudge moved the desk's state: %+v, was %+v", *st.Desk, desk0)
	}
	var deskPrompts, layer2Prompts int
	for _, l := range logLines(t, dir, "herdr") {
		switch {
		case strings.HasPrefix(l, "agent prompt desk:p1 "+deskNotice):
			deskPrompts++
		case strings.HasPrefix(l, "agent prompt coord:p1 "):
			layer2Prompts++
		}
	}
	if deskPrompts != 1 || layer2Prompts != 1 {
		t.Fatalf("desk prompts %d, Layer 2 prompts %d; want one each", deskPrompts, layer2Prompts)
	}
}
