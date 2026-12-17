package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPiCompactBudget(t *testing.T) {
	for in, want := range map[int]int{0: defaultPiCompactAtTokens, -1: 0, 90000: 90000} {
		if got := piCompactBudget(in); got != want {
			t.Errorf("piCompactBudget(%d) = %d, want %d", in, got, want)
		}
	}
	for v, ok := range map[int]bool{0: true, -5: true, minPiCompactAtTokens: true, minPiCompactAtTokens - 1: false, 1<<24 + 1: false} {
		if err := validateCompactAt("[desk]", v); (err == nil) != ok {
			t.Errorf("validateCompactAt(%d) = %v", v, err)
		}
	}
}

func TestPiCompactorDue(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var off *piCompactor
	if off.due(1<<20, now) || (&piCompactor{}).due(1<<20, now) {
		t.Fatal("disabled compactor fired")
	}
	c := &piCompactor{budget: 100000}
	if c.due(99999, now) || !c.due(100000, now) {
		t.Fatal("budget threshold wrong")
	}
	c.lastAt, c.lastAfter = now, 70000
	if c.due(500000, now.Add(piCompactCooldown-time.Second)) {
		t.Fatal("fired inside the cooldown")
	}
	// A floor of 70k raises the threshold to 140k.
	later := now.Add(piCompactCooldown)
	if c.due(139999, later) || !c.due(140000, later) {
		t.Fatal("floor-adjusted threshold wrong")
	}
}

// compactWorkerFixture is a pi-rpc worker supervisor over the fixture pi,
// whose session reports tokens of context, with the [workers] budget.
func compactWorkerFixture(t *testing.T, tokens, budget int, status string) (s *rpcSupervisor, compactLog string, notes func() []string) {
	t.Helper()
	s = rpcTestSupervisorState(t)
	compactLog = filepath.Join(t.TempDir(), "compact.log")
	t.Setenv("QM_RPC_CONTEXT_TOKENS", fmt.Sprint(tokens))
	t.Setenv("QM_RPC_COMPACT_LOG", compactLog)
	var mu sync.Mutex
	var noted []string
	s.compactor.budget = budget
	s.taskStatus = func(string) (string, error) { return status, nil }
	s.noteTask = func(_, text string) error { mu.Lock(); defer mu.Unlock(); noted = append(noted, text); return nil }
	p := fixtureProcess(t, s.event)
	s.mu.Lock()
	s.proc = p
	s.mu.Unlock()
	if _, err := p.call("state-"+rpcID(), "get_state", nil, time.Second); err != nil {
		t.Fatal(err)
	}
	return s, compactLog, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(noted) }
}

func compactRequests(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestRPCWorkerCompactsPastBudgetWhenSettled(t *testing.T) {
	release := filepath.Join(t.TempDir(), "release")
	t.Setenv("QM_RPC_COMPACT_RELEASE", release)
	s, compactLog, notes := compactWorkerFixture(t, 250000, 200000, StatusInProgress)
	status := func() rpcStatus { s.mu.Lock(); defer s.mu.Unlock(); return s.status }

	// A turn settles past the budget: the supervisor compacts on its own.
	if r := s.handle(rpcRequest{Op: "prompt", ID: "p-1", Text: "work"}); !r.OK {
		t.Fatal(r.Error)
	}
	waitRPC(t, func() bool { st := status(); return st.Compacting && st.Phase == "working" })
	if r := s.handle(rpcRequest{Op: "status"}); !r.Status.Compacting {
		t.Fatalf("status during compaction = %+v", r.Status)
	}
	// pi refuses prompts mid-compaction, so the supervisor refuses first and
	// records nothing: the sender may send the same request again.
	if r := s.handle(rpcRequest{Op: "prompt", ID: "p-2", Text: "more"}); r.OK || !strings.Contains(r.Error, "compacting") {
		t.Fatalf("prompt during compaction = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(rpcDir("b-1"), "requests", "p-2.json")); !os.IsNotExist(err) {
		t.Fatal("a refused prompt left a receipt")
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitRPC(t, func() bool { st := status(); return !st.Compacting && st.Phase == "idle" })
	reqs := compactRequests(t, compactLog)
	if len(reqs) != 1 || !strings.Contains(reqs[0], "progress note") {
		t.Fatalf("compact requests = %q", reqs)
	}
	waitRPC(t, func() bool { return len(notes()) == 1 })
	if n := notes()[0]; !strings.Contains(n, "CONTEXT: compacted the pi-rpc worker session at 250000 tokens (budget 200000) to about 30000") {
		t.Fatalf("note = %q", n)
	}
	// Same session: the retried request goes through.
	if r := s.handle(rpcRequest{Op: "prompt", ID: "p-2", Text: "more"}); !r.OK || r.Receipt == nil || r.Receipt.State != "accepted" {
		t.Fatalf("retry after compaction = %+v", r)
	}
	if st := status(); st.SessionID != "actual-pi-id" {
		t.Fatalf("session changed: %+v", st)
	}
}

func TestRPCWorkerCompactsOnlyAtSafePoint(t *testing.T) {
	event := func(t *testing.T, s *rpcSupervisor, raw string) {
		t.Helper()
		var rec rpcRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			t.Fatal(err)
		}
		if err := s.event([]byte(raw), rec); err != nil {
			t.Fatal(err)
		}
	}
	locked := func(s *rpcSupervisor, fn func()) { s.mu.Lock(); defer s.mu.Unlock(); fn() }
	for name, c := range map[string]struct {
		tokens, budget int
		status         string
		setup          func(t *testing.T, s *rpcSupervisor)
		epoch          int64 // added to the settled Seq
	}{
		"flag off":      {tokens: 250000, budget: 0, status: StatusInProgress},
		"under budget":  {tokens: 150000, budget: 200000, status: StatusInProgress},
		"needs_me task": {tokens: 250000, budget: 200000, status: StatusNeedsMe},
		"turn running, mid tool call": {tokens: 250000, budget: 200000, status: StatusInProgress, setup: func(t *testing.T, s *rpcSupervisor) {
			event(t, s, `{"type":"agent_start"}`)
			event(t, s, `{"type":"tool_execution_start","toolCallId":"t1","toolName":"bash"}`)
		}},
		"question open": {tokens: 250000, budget: 200000, status: StatusInProgress, setup: func(t *testing.T, s *rpcSupervisor) {
			event(t, s, `{"type":"extension_ui_request","method":"setStatus","statusKey":"quartermaster.ask","statusText":"waiting on the operator"}`)
		}},
		"steer queued": {tokens: 250000, budget: 200000, status: StatusInProgress, setup: func(t *testing.T, s *rpcSupervisor) {
			locked(s, func() { s.steeringQueued = true })
		}},
		"prompt admitted since": {tokens: 250000, budget: 200000, status: StatusInProgress, epoch: -1, setup: func(t *testing.T, s *rpcSupervisor) {
			locked(s, func() { s.status.Seq++ })
		}},
		"stopping": {tokens: 250000, budget: 200000, status: StatusInProgress, setup: func(t *testing.T, s *rpcSupervisor) {
			locked(s, func() { s.stopping = true })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, compactLog, notes := compactWorkerFixture(t, c.tokens, c.budget, c.status)
			if c.setup != nil {
				c.setup(t, s)
			}
			var epoch int64
			locked(s, func() { epoch = s.status.Seq + c.epoch })
			s.compactWorkerIfDue(epoch)
			var compacting bool
			locked(s, func() { compacting = s.status.Compacting || s.compacting })
			if reqs := compactRequests(t, compactLog); len(reqs) != 0 || len(notes()) != 0 || compacting {
				t.Fatalf("compacted at an unsafe point: %q %q", reqs, notes())
			}
		})
	}
	// The same supervisor, settled with nothing pending, compacts.
	s, compactLog, notes := compactWorkerFixture(t, 250000, 200000, StatusInProgress)
	var st rpcStatus
	locked(s, func() { st = s.status })
	s.compactWorkerIfDue(st.Seq)
	locked(s, func() { st = s.status })
	if reqs := compactRequests(t, compactLog); len(reqs) != 1 || len(notes()) != 1 || st.Phase != "idle" || st.Compacting {
		t.Fatalf("settled compaction: %q %q %+v", reqs, notes(), st)
	}
	// Its cooldown keeps the next settled turn from compacting again.
	s.compactWorkerIfDue(st.Seq)
	if reqs := compactRequests(t, compactLog); len(reqs) != 1 {
		t.Fatalf("compacted again inside the cooldown: %q", reqs)
	}
}
