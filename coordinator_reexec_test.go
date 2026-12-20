package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// reexecRecorder replaces the supervisor's exec for a test. Returning nil
// stands for an exec that worked: the next generation then runs in-process,
// as the new image would; returning err stands for one that failed.
type reexecRecorder struct {
	mu    sync.Mutex
	calls [][]string
	err   error
}

func recordReexec(t *testing.T, err error) *reexecRecorder {
	t.Helper()
	r := &reexecRecorder{err: err}
	old := replaceCoordinatorExecImage
	replaceCoordinatorExecImage = func(bin string, argv, env []string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.calls = append(r.calls, append([]string{bin}, argv...))
		return r.err
	}
	t.Cleanup(func() { replaceCoordinatorExecImage = old })
	return r
}

func (r *reexecRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func selfBinary(t *testing.T) string {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

// A reexec waits for pi's running turn, then the new build resumes the same
// session and delivers what was queued behind the turn, once.
func TestCoordinatorExecReexecResumesSessionAndKeepsQueue(t *testing.T) {
	rec := recordReexec(t, nil)
	h := newExecHarness(t)
	h.start()
	before := execStatus(t)
	if before.Build == nil || before.Build.Path == "" || before.Build.GoVersion == "" {
		t.Fatalf("status build = %+v, want the supervisor's own build recorded", before.Build)
	}

	first := mustCreateDelegation(t, DelegationRequest{Goal: "Land the release HOLD"})
	mustEnqueue(t, first)
	execEventually(t, "the first delegation runs in a held turn", func() bool {
		return h.deliveries(first.ID) == 1 && execStatus(t).Busy
	})
	second := mustCreateDelegation(t, DelegationRequest{Goal: "Then tidy the backlog"})
	if r := mustEnqueue(t, second); !r.Queued {
		t.Fatalf("second enqueue = %+v, want queued behind the turn", r)
	}

	bin := selfBinary(t)
	r, err := coordinatorExecCall(coordinatorExecRequest{Op: "reexec", Binary: bin, Generation: before.Generation})
	if err != nil || r.Status == nil || r.Status.Pending != 1 {
		t.Fatalf("reexec = %+v, %v", r, err)
	}
	// Stopping, it takes nothing new (its socket is closed) and execs
	// nothing until pi's turn ends.
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "reexec", Binary: bin}); err == nil {
		t.Fatal("a second reexec while stopping was taken")
	}
	if m, err := loadCoordinatorExecMeta(); err != nil || m.Phase != execPhaseStopping {
		t.Fatalf("exec.json while pi finishes its turn = %+v, %v", m, err)
	}
	time.Sleep(100 * time.Millisecond)
	if rec.count() != 0 {
		t.Fatal("the supervisor exec'd before pi finished its running turn")
	}

	h.release()
	execEventually(t, "a new generation answers and delivers the queued delegation", func() bool {
		st, err := coordinatorExecStatusNow()
		return err == nil && st.Alive && st.Generation != before.Generation && h.deliveries(second.ID) == 1
	})
	if rec.count() != 1 {
		t.Fatalf("exec'd %d times, want once", rec.count())
	}
	call := rec.calls[0]
	if call[0] != bin || !slices.Equal(call[1:], append([]string{bin}, coordinatorExecServeArgv()...)) {
		t.Fatalf("exec = %q, want %s coordinator serve-exec", call, bin)
	}
	after := execStatus(t)
	if after.SessionID != before.SessionID || after.SessionFile != before.SessionFile || after.ReexecError != "" || after.Build == nil {
		t.Fatalf("after reexec = %+v, want the same session resumed", after)
	}
	if n := h.deliveries(first.ID); n != 1 {
		t.Fatalf("the delegation running at the reexec was delivered %d times", n)
	}
	launches := h.launches()
	if len(launches) != 2 || !slices.Contains(launches[1], "--session") || !slices.Contains(launches[1], before.SessionFile) {
		t.Fatalf("pi launches = %q, want the second to resume %s", launches, before.SessionFile)
	}
	tail, err := tailCoordinatorExecFile(coordinatorExecTranscriptPath(), 200)
	if err != nil || !slices.ContainsFunc(tail, func(l string) bool { return strings.Contains(l, `"type":"quartermaster_reexec"`) }) {
		t.Fatalf("the transcript does not record the reexec: %v", err)
	}
}

// An exec that fails leaves the supervisor serving on its old build, saying
// why.
func TestCoordinatorExecReexecFailureServesOn(t *testing.T) {
	recordReexec(t, errors.New("exec format error"))
	h := newExecHarness(t)
	h.start()
	before := execStatus(t)
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "reexec", Binary: selfBinary(t)}); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "the supervisor serves on", func() bool {
		st, err := coordinatorExecStatusNow()
		return err == nil && st.Alive && st.Generation != before.Generation
	})
	st := execStatus(t)
	if !strings.Contains(st.ReexecError, "exec format error") || !strings.Contains(st.ReexecError, "serves on with build") || st.SessionID != before.SessionID {
		t.Fatalf("after a failed exec = %+v", st)
	}
	m, err := loadCoordinatorExecMeta()
	if err != nil || m.ReexecError != st.ReexecError {
		t.Fatalf("exec.json reexec_error = %q, %v", m.ReexecError, err)
	}
}

func TestCoordinatorExecReexecRefusesBadRequests(t *testing.T) {
	rec := recordReexec(t, nil)
	h := newExecHarness(t)
	h.start()
	st := execStatus(t)
	plain := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(plain, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, bin, gen, want string }{
		{"relative", "bin/quartermaster", "", "absolute path"},
		{"missing", filepath.Join(t.TempDir(), "gone"), "", "no such file"},
		{"not executable", plain, "", "not an executable file"},
		{"stale generation", selfBinary(t), "gen-from-before", "no longer running"},
	} {
		_, err := coordinatorExecCall(coordinatorExecRequest{Op: "reexec", Binary: c.bin, Generation: c.gen})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: reexec = %v, want %q", c.name, err, c.want)
		}
	}
	if now := execStatus(t); !now.Alive || now.Generation != st.Generation || rec.count() != 0 {
		t.Fatalf("a refused reexec disturbed the supervisor: %+v, %d execs", now, rec.count())
	}
}

// restart --supervisor's work: in place, the same session resumed, and the
// supervisor that answers runs the installed binary.
func TestRestartCoordinatorSupervisorInPlace(t *testing.T) {
	recordReexec(t, nil)
	bin := selfBinary(t)
	old := installedQuartermasterPath
	installedQuartermasterPath = func() (string, error) { return bin, nil }
	t.Cleanup(func() { installedQuartermasterPath = old })
	h := newExecHarness(t)
	h.start()
	before := execStatus(t)
	var said []string
	res, err := restartCoordinatorSupervisor(20*time.Second, func(s string) { said = append(said, s) })
	if err != nil {
		t.Fatalf("restart: %v (said %q)", err, said)
	}
	if res.Method != supervisorRestartReexec || !res.Resumed || res.SessionID != before.SessionID || res.FromGeneration != before.Generation ||
		res.Generation == before.Generation || res.PID != os.Getpid() || res.Build.State != unitBuildCurrent || res.Binary != bin {
		t.Fatalf("restart = %+v", res)
	}
	if s := res.String(); !strings.Contains(s, "restarted onto build") || !strings.Contains(s, "in place") || !strings.Contains(s, "session "+before.SessionID+" resumed") {
		t.Fatalf("restart text = %q", s)
	}
}

// A new image that exits before it answers is reported at once, not
// waited on as a restart still under way.
func TestRestartCoordinatorSupervisorReportsAnImageThatDied(t *testing.T) {
	newExecHarness(t)
	if err := rpcPrivateDir(coordinatorExecDir()); err != nil {
		t.Fatal(err)
	}
	pid := deadPID(t)
	if err := saveCoordinatorExecMeta(coordinatorExecMeta{Backend: rpcBackend, PID: pid, PIDStart: "proc:1", Phase: execPhaseStopped, Generation: "g-old"}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res := supervisorRestart{Method: supervisorRestartReexec}
	_, err := awaitSupervisorRestart(res, coordinatorExecStatus{Generation: "g-old", PID: pid}, time.Now().Add(time.Minute))
	if err == nil || !strings.Contains(err.Error(), "exited during its restart") || time.Since(start) > 10*time.Second {
		t.Fatalf("await after the new image died = %v (after %s)", err, time.Since(start))
	}
}

func TestRestartCoordinatorSupervisorCmdRefuses(t *testing.T) {
	env := coordinatorCLIEnv{getenv: func(string) string { return "" }}
	direct := Config{}
	if err := coordinatorSubCmd(direct, env, []string{"restart", "--supervisor"}, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "requires delegated pi-rpc") {
		t.Fatalf("direct mode = %v", err)
	}
	delegated := Config{CoordinatorMode: coordinatorModeDelegated, CoordinatorAgent: "pi"}
	delegated.DelegatedConfig.ExecBackend = rpcBackend
	if !delegated.Delegated() || delegated.execBackend() != rpcBackend || delegated.claudeLayer2() {
		t.Fatalf("test config is not delegated pi-rpc: %+v", delegated)
	}
	layer2 := coordinatorCLIEnv{getenv: func(k string) string {
		if k == layerEnv {
			return layerExec
		}
		return ""
	}}
	if err := coordinatorSubCmd(delegated, layer2, []string{"restart", "--supervisor"}, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "operator control") {
		t.Fatalf("from Layer 2 = %v", err)
	}
	if err := coordinatorSubCmd(delegated, env, []string{"restart", "--supervisor", "--fresh"}, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("--supervisor --fresh = %v", err)
	}
}
