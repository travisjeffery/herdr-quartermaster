package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func requestFixtureRestart(t *testing.T, gen string, fresh bool) {
	t.Helper()
	execEventually(t, "settled restart admitted", func() bool {
		_, err := coordinatorExecCall(coordinatorExecRequest{Op: "restart", Generation: gen, Fresh: fresh})
		if err == nil {
			return true
		}
		if !strings.Contains(err.Error(), "preflight in progress") && !strings.Contains(err.Error(), "is not settled") {
			t.Fatal(err)
		}
		return false
	})
}

func TestExecRotationManual(t *testing.T) {
	h := newExecHarness(t)
	h.start()
	before := execStatus(t)
	requestFixtureRestart(t, before.Generation, false)
	execEventually(t, "same persistent session, new child ready", func() bool {
		st := execStatus(t)
		return st.Alive && st.Generation != before.Generation && st.SessionID == before.SessionID && st.ChildPID != before.ChildPID && st.Rotation != nil && st.Rotation.Result == "ready"
	})
	current := execStatus(t)
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "restart", Fresh: true, Generation: before.Generation}); err == nil {
		t.Fatal("stale request rotated the replacement")
	}
	// Repeat via the public CLI and verify its readiness receipt, not just a PID.
	var out strings.Builder
	execEventually(t, "CLI fresh restart", func() bool {
		err := restartCoordinatorCmd(delegatedTestConfig("pi"), []string{"--fresh"}, &out)
		if err != nil && strings.Contains(err.Error(), "preflight in progress") {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		return true
	})
	st := execStatus(t)
	if st.SessionID == current.SessionID || st.Rotation.OldID != current.SessionID || !strings.Contains(out.String(), current.SessionID+" -> "+st.SessionID) || !st.Alive || st.PID != before.PID || len(h.launches()) != 3 {
		t.Fatalf("unexpected fresh successor %+v; CLI %q", st, out.String())
	}
	if _, err := os.Stat(before.SessionFile); err != nil {
		t.Fatal(err)
	}
}

func TestExecRotationAtDeliveryBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage")
	h := newExecHarness(t, "QM_FAKE_PI_USAGE="+path)
	h.start()
	before := execStatus(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "waiting for a tool HOLD"})
	mustEnqueue(t, d)
	execEventually(t, "active", func() bool { return execStatus(t).Busy })
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "restart", Fresh: true, Generation: before.Generation}); err == nil {
		t.Fatal("busy restart admitted")
	}
	queued := mustCreateDelegation(t, DelegationRequest{Goal: "next job"})
	mustEnqueue(t, queued)
	b, _ := json.Marshal(map[string]any{"tokens": 8050, "contextWindow": 10000, "forSession": before.SessionID})
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	h.release()
	execEventually(t, "fresh handoff and pending delivery", func() bool {
		st := execStatus(t)
		return st.Alive && st.SessionID != before.SessionID && !st.Busy && delegationState(t, queued.ID) == DelegationRunning
	})
	st := execStatus(t)
	if st.Rotation.Reason != "high_water" || st.Rotation.Usage.Window != 10000 || st.Rotation.Usage.Tokens == nil || *st.Rotation.Usage.Tokens != 8050 || st.RotationHold != "" {
		t.Fatalf("rotation = %+v", st)
	}
	if r, err := loadCoordinatorExecReceipt(queued.ID); err != nil || r.SessionFile != st.SessionFile {
		t.Fatalf("pending delivery reached wrong generation: %+v %v", r, err)
	}
	for _, d := range []Delegation{d, queued} {
		if n := h.deliveries(d.ID); n != 1 {
			t.Fatalf("%s sent %d times", d.ID, n)
		}
	}
	if err := serveCoordinatorExec(context.Background(), h.opts); !errors.Is(err, errCoordinatorExecRunning) {
		t.Fatalf("second writer: %v", err)
	}
}

func TestExecRotationTelemetryEvidence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage")
	h := newExecHarness(t, "QM_FAKE_PI_USAGE="+path)
	h.start()
	st := execStatus(t)
	for i, stats := range []string{`{"tokens":500,"contextWindow":10000}`, `{"tokens":null,"contextWindow":10000}`, `{"tokens":9000,"contextWindow":10000,"forSession":"stale"}`} {
		if err := os.WriteFile(path, []byte(stats), 0600); err != nil {
			t.Fatal(err)
		}
		d := mustCreateDelegation(t, DelegationRequest{Goal: fmt.Sprintf("sample %d", i)})
		mustEnqueue(t, d)
		execEventually(t, "delivery without rotation", func() bool { return delegationState(t, d.ID) == DelegationRunning && !execStatus(t).Busy })
	}
	if after := execStatus(t); after.Generation != st.Generation || after.RotationHold != "" {
		t.Fatalf("spurious rotation: %+v", after)
	}
}

func TestExecRotationFailedCompactionBudget(t *testing.T) {
	h := newExecHarness(t)
	h.start()
	before := execStatus(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "FIXTURE-OVERFLOW"})
	mustEnqueue(t, d)
	// The successor also reports failed overflow compaction on its handoff. The
	// error is surfaced once; no model call for telemetry and no third launch.
	execEventually(t, "second overflow held", func() bool {
		st := execStatus(t)
		return st.Alive && st.SessionID != before.SessionID && strings.Contains(st.RotationHold, "already used")
	})
	st := execStatus(t)
	if st.Rotation.Reason != "overflow" || len(h.launches()) != 2 || h.deliveries(d.ID) != 1 {
		t.Fatalf("unsafe retry: %+v", st)
	}
	if h := probeCoordinatorExec(); h.Up || h.restartable() {
		t.Fatalf("ticker would loop: %+v", h)
	}
}

func TestExecRotationFailedStartAndExplicitRetry(t *testing.T) {
	fail := filepath.Join(t.TempDir(), "fail")
	h := newExecHarness(t, "QM_FAKE_PI_START_FAIL="+fail)
	run := h.start()
	before := execStatus(t)
	if err := os.WriteFile(fail, nil, 0600); err != nil {
		t.Fatal(err)
	}
	requestFixtureRestart(t, before.Generation, true)
	if err := run.wait(t); err == nil {
		t.Fatal("bad startup reported ready")
	}
	failed := execStatus(t)
	if failed.Alive || failed.Phase != execPhaseFailed || failed.SessionID != before.SessionID || failed.Rotation.Result != "failed" {
		t.Fatalf("lost source after failure: %+v", failed)
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	if err := serveCoordinatorExec(context.Background(), h.opts); err == nil || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("blind startup retry: %v", err)
	}
	h.opts.ExpectedGeneration = failed.Generation
	h.opts.FreshSession = true
	h.start()
	st := execStatus(t)
	if !st.Alive || st.SessionID == before.SessionID || st.Rotation.Result != "ready" {
		t.Fatalf("failed retry %+v", st)
	}
}

func TestExecRotationCrashDuringDrain(t *testing.T) {
	h := newExecHarness(t)
	gate := filepath.Join(h.state, "eof")
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QM_COORD_EXEC_SUPERVISOR", "1")
	t.Setenv("QM_COORD_EXEC_STATE", h.state)
	t.Setenv("QM_TEST_KEEP_TMPDIR", "1")
	t.Setenv("QM_FAKE_PI_LOG", h.log)
	t.Setenv("QM_FAKE_PI_EOF_GATE", gate)
	argv := []string{"-test.run=^TestCoordinatorExecSupervisorProcess$", "--"}
	before, err := startCoordinatorExec(argv, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(gate); _ = stopCoordinatorExec(10 * time.Second) })
	d := mustCreateDelegation(t, DelegationRequest{Goal: "finish once"})
	mustEnqueue(t, d)
	execEventually(t, "accepted", func() bool { return delegationState(t, d.ID) == DelegationRunning && !execStatus(t).Busy })
	requestFixtureRestart(t, before.Generation, true)
	late := mustCreateDelegation(t, DelegationRequest{Goal: "created during rotation"})
	_, _ = enqueueCoordinatorExecDelegation(late) // ask may see stopping or socket loss; durable either way
	if err := serveFixtureUnderLease(h.opts); !errors.Is(err, errCoordinatorExecRunning) {
		t.Fatalf("lease lost during drain: %v", err)
	}
	if err := syscall.Kill(before.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "fixture supervisor exit", func() bool { return !processAlive(before.PID) })
	if err := serveFixtureUnderLease(h.opts); !errors.Is(err, errCoordinatorExecRunning) {
		t.Fatalf("previous child not fenced: %v", err)
	}
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "recover committed rotation", func() bool { _, err := startCoordinatorExec(argv, 10*time.Second); return err == nil })
	execEventually(t, "racing ask adopted once", func() bool { return delegationState(t, late.ID) == DelegationRunning && !execStatus(t).Busy })
	st := execStatus(t)
	if st.Rotation.Result != "ready" || st.Rotation.OldID != before.SessionID || st.SessionID == before.SessionID || h.deliveries(d.ID) != 1 || h.deliveries(late.ID) != 1 {
		t.Fatalf("unsafe crash recovery: %+v", st)
	}
}

func serveFixtureUnderLease(opts coordinatorExecOptions) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return serveCoordinatorExec(ctx, opts)
}

func TestExecRotationDrainsPiQueue(t *testing.T) {
	dir := t.TempDir()
	stats, gate := filepath.Join(dir, "stats"), filepath.Join(dir, "pending")
	h := newExecHarness(t, "QM_FAKE_PI_USAGE="+stats, "QM_FAKE_PI_PENDING="+gate)
	h.start()
	before := execStatus(t)
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"tokens": 8100, "contextWindow": 10000, "forSession": before.SessionID})
	if err := os.WriteFile(stats, data, 0600); err != nil {
		t.Fatal(err)
	}
	d := mustCreateDelegation(t, DelegationRequest{Goal: "do not interrupt a queued tool"})
	mustEnqueue(t, d)
	execEventually(t, "Pi preflight sees a queue", func() bool {
		for _, r := range h.records() {
			id, _ := r["id"].(string)
			if strings.HasPrefix(id, "rotate-state-") {
				return true
			}
		}
		return false
	})
	if h.deliveries(d.ID) != 0 || len(h.launches()) != 1 {
		t.Fatal("delivered or rotated before quiescence")
	}
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "queue drains without a decision", func() bool {
		st := execStatus(t)
		return st.Alive && st.SessionID != before.SessionID && st.RotationHold == "" && h.deliveries(d.ID) == 1
	})
}

func TestExecRotationWaitsForToolIdentity(t *testing.T) {
	s := &coordinatorExec{meta: coordinatorExecMeta{Phase: execPhaseIdle}, wake: make(chan struct{}, 1)}
	for _, step := range []struct {
		event, id string
		settled   bool
	}{{"tool_execution_start", "a", false}, {"tool_execution_start", "b", false}, {"tool_execution_end", "a", false}, {"tool_execution_end", "unknown", false}, {"tool_execution_end", "b", true}, {"compaction_start", "", false}, {"compaction_end", "", true}} {
		raw, _ := json.Marshal(map[string]string{"toolCallId": step.id})
		s.observeRotationLocked(raw, rpcRecord{Type: step.event})
		if s.settledLocked() != step.settled {
			t.Fatalf("%s %s: settled %v", step.event, step.id, s.settledLocked())
		}
	}
}

func TestExecRotationPressureAndErrors(t *testing.T) {
	tokens := 6000
	u := execUsage{Tokens: &tokens, Window: 20000}
	if high, _ := u.pressure(500, 1000); high {
		t.Fatal("spurious pressure")
	}
	u.Window = 8000
	if high, _ := u.pressure(1100, 1000); !high {
		t.Fatal("ignored smaller route/next prompt")
	}
	if high, _ := u.pressure(9000, 1000); high {
		t.Fatal("oversized request induced rotation")
	}
	for _, ex := range []struct {
		msg      string
		overflow bool
	}{{"HTTP 429: retry later", false}, {"401 unauthorized", false}, {"provider unavailable", false}, {"context_length_exceeded", true}} {
		s := &coordinatorExec{}
		m, _ := json.Marshal(map[string]string{"role": "assistant", "stopReason": "error", "errorMessage": ex.msg})
		s.observeRotationLocked(nil, rpcRecord{Type: "message_end", Message: m})
		if s.overflow != ex.overflow {
			t.Errorf("%q overflow=%v", ex.msg, s.overflow)
		}
	}
}

func TestExecRotationHandoffBound(t *testing.T) {
	var ds []Delegation
	for i := range 40 {
		ds = append(ds, Delegation{ID: fmt.Sprintf("dlg-%012x", i), Goal: strings.Repeat("long goal ", 2000), Summary: strings.Repeat("checkpoint ", 500), Task: "b-1", State: DelegationRunning})
	}
	msg := coordinatorExecRecoveryPrompt(ds)
	if len(msg) > 8192 || !strings.Contains(msg, "Showing 16 of 40") || !strings.Contains(msg, "checkpoint") || strings.Contains(msg, ds[17].ID) {
		t.Fatalf("unbounded or unreferenced handoff (%d bytes)", len(msg))
	}
}

func TestExecCompactsPastBudgetBeforeDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage")
	if err := os.WriteFile(path, []byte(`{"tokens":60000,"contextWindow":872000}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newExecHarness(t, "QM_FAKE_PI_USAGE="+path)
	h.opts.CompactAt = 50000
	h.start()
	before := execStatus(t)
	compacts := func() int {
		b, _ := os.ReadFile(h.log)
		return strings.Count(string(b), `"type":"compact"`)
	}
	first := mustCreateDelegation(t, DelegationRequest{Goal: "first job"})
	mustEnqueue(t, first)
	execEventually(t, "delivery after compaction", func() bool {
		return delegationState(t, first.ID) == DelegationRunning && !execStatus(t).Busy
	})
	if n := compacts(); n != 1 {
		t.Fatalf("compactions = %d, want 1", n)
	}
	if b, _ := os.ReadFile(h.log); !strings.Contains(string(b), `"customInstructions":"Keep the summary short`) {
		t.Fatal("compaction did not ask for a short summary")
	}
	// Still past the budget, but inside the cooldown: no second compaction.
	second := mustCreateDelegation(t, DelegationRequest{Goal: "second job"})
	mustEnqueue(t, second)
	execEventually(t, "second delivery", func() bool {
		return delegationState(t, second.ID) == DelegationRunning && !execStatus(t).Busy
	})
	if n := compacts(); n != 1 {
		t.Fatalf("compactions = %d after cooldown, want 1", n)
	}
	after := execStatus(t)
	if after.Generation != before.Generation || after.SessionID != before.SessionID || after.RotationHold != "" {
		t.Fatalf("compaction rotated the session: %+v", after)
	}
	for _, d := range []Delegation{first, second} {
		if n := h.deliveries(d.ID); n != 1 {
			t.Fatalf("%s sent %d times", d.ID, n)
		}
	}
}
