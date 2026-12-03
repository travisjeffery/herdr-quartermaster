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

// frontFixture serves front-inbox.sock over a real authenticated Unix
// transport with controllable replies. No live socket, journal, transcript,
// task database or terminal is touched.
func frontFixture(t *testing.T, reply func(piRequest) piResponse) (Ticker, Agent, func() []piRequest) {
	t.Helper()
	fakeTools(t)
	dir, err := os.MkdirTemp("", "qm-front-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	if err := os.MkdirAll(piControlDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piFrontSocket()+".token", []byte("fixture-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", piFrontSocket())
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
	a := Agent{Name: cfg.frontName(), PaneID: "front:p1", Status: "idle"}
	a.Session.Agent, a.Session.Kind, a.Session.Value = "pi", "path", filepath.Join(dir, "front.jsonl")
	got := func() []piRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
	return Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}, a, got
}

func writeFrontFixtureEvent(t *testing.T, at time.Time) string {
	t.Helper()
	file, err := writeFrontEvent(FrontEvent{Kind: FrontDelegationDone, DelegationID: "d-1", Summary: "done", At: at})
	if err != nil {
		t.Fatal(err)
	}
	return file
}

func TestPiFrontAcknowledgesOnlyVerifiedFrontReceipts(t *testing.T) {
	for _, kind := range []string{"verified", "no-receipt", "coordinator-receipt", "other-session", "unknown-event", "future", "stale-session"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Now()
			at := now.Add(-time.Minute)
			cursor := fmt.Sprintf("%019d", at.UnixNano())
			ticker, front, calls := frontFixture(t, func(req piRequest) piResponse {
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
			writeFrontFixtureEvent(t, at)
			switch kind {
			case "verified", "unknown-event", "future", "stale-session":
				writeReceipt(t, front.Session.Value, frontMessageType, cursor)
			case "coordinator-receipt":
				// A coordinator-channel receipt never certifies a front wakeup.
				writeReceipt(t, front.Session.Value, "quartermaster.inbox", cursor)
			case "other-session":
				writeReceipt(t, front.Session.Value, frontMessageType, cursor)
				front.Session.Value = filepath.Join(filepath.Dir(front.Session.Value), "other.jsonl")
				writeReceipt(t, front.Session.Value, frontMessageType, "0")
			}
			st := &TickerState{}
			status := ticker.nudgeFront(st, map[string]Agent{front.Name: front}, now)
			reqs := calls()
			if len(reqs) != 1 || reqs[0].Op != "inbox" || reqs[0].Through != cursor || reqs[0].Session != front.Session.Value || reqs[0].Text != "" {
				t.Fatalf("requests = %+v", reqs)
			}
			if st.Front == nil {
				t.Fatal("no front wake state")
			}
			if kind == "verified" {
				if !st.Front.LastNudge.Equal(at) || status == nil || status.WakeState != "ready" {
					t.Fatalf("verified receipt not acknowledged: %+v %+v", st.Front, status)
				}
				// Nothing newer: the next pass only asks for status.
				ticker.nudgeFront(st, map[string]Agent{front.Name: front}, now)
				if reqs := calls(); len(reqs) != 2 || reqs[1].Op != "inbox_status" || reqs[1].Through != "" {
					t.Fatalf("follow-up requests = %+v", reqs)
				}
				return
			}
			if !st.Front.LastNudge.IsZero() {
				t.Fatalf("%s acknowledged: %+v", kind, st.Front)
			}
		})
	}
}

func TestPiFrontIgnoresCoordinatorInbox(t *testing.T) {
	ticker, front, calls := frontFixture(t, func(req piRequest) piResponse {
		return piResponse{OK: true, Session: req.Session}
	})
	now := time.Now()
	// Raw inbox churn is the background coordinator's, not the front's.
	if err := writeEvent(Event{At: now.Add(-time.Minute), Bead: "task-1", Kind: EventMerged}); err != nil {
		t.Fatal(err)
	}
	st := &TickerState{}
	ticker.nudgeFront(st, map[string]Agent{front.Name: front}, now)
	if reqs := calls(); len(reqs) != 1 || reqs[0].Op != "inbox_status" {
		t.Fatalf("raw inbox item woke the front session: %+v", reqs)
	}
}

func TestPiFrontNeverTypes(t *testing.T) {
	dir := fakeTools(t)
	cfg := delegatedConfig()
	cfg.CoordinatorAgent = "pi"
	cfg.Nudge = true
	ticker := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	writeFrontFixtureEvent(t, now.Add(-time.Minute))
	a := Agent{Name: cfg.frontName(), PaneID: "front:p1", Status: "idle"}
	a.Session.Agent, a.Session.Kind, a.Session.Value = "pi", "path", "/fixture/front.jsonl"
	agents := map[string]Agent{a.Name: a}
	st := &TickerState{}
	ticker.nudgeFront(st, agents, now) // absent socket
	if err := os.MkdirAll(piControlDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", piFrontSocket())
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close() // stale socket/token
	if err := os.WriteFile(piFrontSocket()+".token", []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	ticker.nudgeFront(st, agents, now)
	// Unknown identity and a remote pi fail closed too.
	for _, kind := range []string{"", "id"} {
		a.Session.Kind = kind
		agents[a.Name] = a
		ticker.nudgeFront(st, agents, now)
	}
	a.Session.Kind, a.Host = "path", "server"
	agents[a.Name] = a
	ticker.nudgeFront(st, agents, now)
	if st.Front == nil || !st.Front.LastNudge.IsZero() {
		t.Fatalf("unverified front wake acknowledged: %+v", st.Front)
	}
	if lines := logLines(t, dir, "herdr"); strings.TrimSpace(strings.Join(lines, "")) != "" {
		t.Fatalf("terminal fallback for a pi front session: %v", lines)
	}
}

func TestNudgeFrontDirectModeIsInert(t *testing.T) {
	dir := fakeTools(t)
	cfg := defaultConfig()
	cfg.Nudge = true
	ticker := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	writeFrontFixtureEvent(t, now.Add(-time.Minute))
	a := Agent{Name: cfg.frontName(), PaneID: "front:p1", Status: "idle"}
	st := &TickerState{}
	for range 3 {
		if ticker.nudgeFront(st, map[string]Agent{a.Name: a}, now.Add(time.Hour)) != nil {
			t.Fatal("direct mode returned a front status")
		}
	}
	if st.Front != nil {
		t.Fatalf("direct mode recorded %+v", st.Front)
	}
	if lines := logLines(t, dir, "herdr"); strings.TrimSpace(strings.Join(lines, "")) != "" {
		t.Fatalf("direct mode typed into a pane: %v", lines)
	}
}

func TestNudgeFrontTypesNonPiOnlyWhenIdle(t *testing.T) {
	dir := fakeTools(t)
	cfg := delegatedConfig() // coordinator_agent claude: the front session is claude
	cfg.Nudge = true
	ticker := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	a := Agent{Name: cfg.frontName(), PaneID: "front:p1", Status: "idle", Seq: 1}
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
	ticker.nudgeFront(st, agents, now)
	ticker.nudgeFront(st, agents, now.Add(cfg.idle()))
	if got := prompts(); len(got) != 0 {
		t.Fatalf("typed with an empty front inbox: %v", got)
	}
	writeFrontFixtureEvent(t, now.Add(cfg.idle()))
	// Working: never typed into.
	busy := a
	busy.Status, busy.Seq = "working", 2
	ticker.nudgeFront(st, map[string]Agent{a.Name: busy}, now.Add(2*cfg.idle()))
	if got := prompts(); len(got) != 0 {
		t.Fatalf("typed into a working front session: %v", got)
	}
	// Idle again, but not for idle_seconds yet.
	a.Seq = 3
	agents[a.Name] = a
	ticker.nudgeFront(st, agents, now.Add(2*cfg.idle()))
	ticker.nudgeFront(st, agents, now.Add(2*cfg.idle()+cfg.idle()/2))
	if got := prompts(); len(got) != 0 {
		t.Fatalf("typed before the idle window: %v", got)
	}
	ticker.nudgeFront(st, agents, now.Add(3*cfg.idle()))
	if got := prompts(); len(got) != 1 || got[0] != "agent prompt front:p1 "+frontNotice {
		t.Fatalf("prompts = %v", got)
	}
	// Once per new item.
	ticker.nudgeFront(st, agents, now.Add(5*cfg.idle()))
	if got := prompts(); len(got) != 1 {
		t.Fatalf("typed the same item twice: %v", got)
	}
}

func TestPiFrontPolicy(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	cmd := exec.Command("node", "--test", "testdata/pi-front.test.mjs")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
