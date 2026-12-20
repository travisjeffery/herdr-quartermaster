package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type rpcWorkerFile struct {
	Task string   `json:"bead"` // compat: phase B (#434)
	Cwd  string   `json:"cwd"`
	Args []string `json:"args"`
}

type rpcStatusReply struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Status *struct {
		Task        string `json:"bead"` // compat: phase B (#434)
		Phase       string `json:"phase"`
		PID         int    `json:"supervisor_pid"`
		ChildPID    int    `json:"pi_pid"`
		SessionID   string `json:"session_id"`
		SessionFile string `json:"session_file"`
		Error       string `json:"error,omitempty"`
	} `json:"status,omitempty"`
}

func rpcTaskDir(env *sandboxEnv, task string) string {
	return filepath.Join(env.qmState, "rpc", task)
}

func runQMCommand(env *sandboxEnv, timeout time.Duration, args ...string) ([]byte, error) {
	bin, err := env.resolveQuartermasterBin()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = env.stateDir
	cmd.Env = env.scrubbedQuartermasterEnv()
	return cmd.CombinedOutput()
}

// runQMCommandProbe executes a foreground quartermaster command expected to
// fail fast with a non-zero exit code (such as lease contention or torn-store
// refusal). A timeout means the process actually started and stayed running,
// so timedOut is true and refused is false, and the process group is reaped.
func runQMCommandProbe(env *sandboxEnv, timeout time.Duration, args ...string) (out []byte, refused bool, timedOut bool, err error) {
	bin, err := env.resolveQuartermasterBin()
	if err != nil {
		return nil, false, false, err
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = env.stateDir
	cmd.Env = env.scrubbedQuartermasterEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Start(); err != nil {
		return nil, false, false, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case waitErr := <-done:
		if waitErr == nil {
			return buf.Bytes(), false, false, nil
		}
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() > 0 {
			return buf.Bytes(), true, false, waitErr
		}
		return buf.Bytes(), false, false, waitErr
	case <-timer.C:
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return buf.Bytes(), false, true, context.DeadlineExceeded
	}
}

func isLeaseRefusalOutput(out []byte) bool {
	s := strings.ToLower(string(out))
	return strings.Contains(s, "lease") || strings.Contains(s, "may still own")
}

func opRPCInit(env *sandboxEnv, in stepInput) error {
	if err := env.ensureLayout(); err != nil {
		return err
	}
	task := in.key
	if task == "" {
		task = "b-1"
	}
	dir := rpcTaskDir(env, task)
	repoDir := filepath.Join(env.stateDir, "repo")
	for _, sub := range []string{dir, filepath.Join(env.stateDir, "work-"+task), repoDir} {
		if err := os.MkdirAll(sub, 0o700); err != nil {
			return err
		}
	}
	cfgText := fmt.Sprintf("repo = %q\n", repoDir)
	if err := writeAtomicFile(filepath.Join(env.qmConfig, "config.toml"), []byte(cfgText), 0o600); err != nil {
		return err
	}
	w := rpcWorkerFile{
		Task: task,
		Cwd:  filepath.Join(env.stateDir, "work-"+task),
		Args: []string{"--mode", "rpc"},
	}
	raw, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomicFile(filepath.Join(dir, "worker.json"), append(raw, '\n'), 0o600); err != nil {
		return err
	}
	st, err := env.loadState()
	if err != nil {
		return err
	}
	st.Subsystem = "rpc"
	if st.Fixture == "" {
		st.Fixture = "quartermaster-rpc"
	}
	st.RPCTask = task
	return env.saveState(st)
}

func opRPCStart(env *sandboxEnv, in stepInput) error {
	if err := env.ensureLayout(); err != nil {
		return err
	}
	st, err := env.loadState()
	if err != nil {
		return err
	}
	task := in.key
	if task == "" {
		task = st.RPCTask
	}
	if task == "" {
		task = "b-1"
	}
	// Auto-initialize worker.json if a shrink pass removed rpc_init.
	workerPath := filepath.Join(rpcTaskDir(env, task), "worker.json")
	if _, statErr := os.Stat(workerPath); errors.Is(statErr, os.ErrNotExist) {
		return nil // leave unexercised so deeprel shrink classifies cleanly as inconclusive
	}

	// Configure stub-pi fault files for this launch.
	holdPath := filepath.Join(env.faultsDir, "hold_eof_ms")
	releasePath := filepath.Join(env.faultsDir, "release_eof")
	closeStdinPath := filepath.Join(env.faultsDir, "close_stdin_after_ready")
	_ = os.Remove(releasePath)
	if ms := in.args["hold_eof_ms"]; ms != "" {
		_ = os.WriteFile(holdPath, []byte(ms), 0o600)
	} else {
		_ = os.Remove(holdPath)
	}
	if in.args["close_stdin"] == "1" {
		_ = os.WriteFile(closeStdinPath, []byte("1"), 0o600)
	} else {
		_ = os.Remove(closeStdinPath)
	}

	sockPath := filepath.Join(rpcTaskDir(env, task), "control.sock")
	hadStaleSock := false
	if fi, serr := os.Stat(sockPath); serr == nil && fi.Mode()&os.ModeSocket != 0 {
		if c, derr := net.DialTimeout("unix", sockPath, 100*time.Millisecond); derr != nil {
			hadStaleSock = true
		} else {
			_ = c.Close()
		}
	}

	// Negative control for stale-socket handling in --mode buggy.
	if in.mode == "buggy" && hadStaleSock && st.RPCPlantedStaleSocket && st.RPCStaleFaultArmed && st.RPCStaleStatusDegraded {
		st.Exercised = true
		st.RPCStaleSocketRecovered = false
		st.RPCStaleSocketFailed = true
		return env.saveState(st)
	}

	// Negative control for torn events.jsonl append regression in --mode buggy
	// (reproduces the pre-fix behavior where O_APPEND fused onto an unterminated
	// trailing JSON fragment).
	eventsPath := filepath.Join(rpcTaskDir(env, task), "events.jsonl")
	if in.mode == "buggy" {
		if raw, rerr := os.ReadFile(eventsPath); rerr == nil && len(raw) > 0 && raw[len(raw)-1] != '\n' {
			fused := append(raw, []byte(`{"_quartermaster":{"at":"2026-01-01T00:00:00Z"},"type":"response","command":"get_state","success":true}`+"\n")...)
			_ = os.WriteFile(eventsPath, fused, 0o600)
		}
	}

	if in.args["expect_fail"] == "1" {
		out, refused, timedOut, _ := runQMCommandProbe(env, 4*time.Second, "rpc", "serve", task)
		st.Exercised = true
		if refused && !timedOut && isLeaseRefusalOutput(out) {
			st.RPCLeaseBlockedCount++
		} else {
			st.RPCLeaseBreachCount++
		}
		return env.saveState(st)
	}

	bin, err := env.resolveQuartermasterBin()
	if err != nil {
		return err
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()
	logFile, err := os.OpenFile(filepath.Join(env.logsDir, "rpc-serve-"+task+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()

	cmd := exec.Command(bin, "rpc", "serve", task)
	cmd.Dir = env.stateDir
	cmd.Env = env.scrubbedQuartermasterEnv()
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start quartermaster rpc serve: %w", err)
	}
	supPID := cmd.Process.Pid
	supStart := procStartTime(supPID)
	env.spawnGuard(supPID, supStart)

	// Wait for supervisor control socket to become live.
	deadline := time.Now().Add(7 * time.Second)
	var liveReply rpcStatusReply
	ready := false
	for time.Now().Before(deadline) {
		if !sameProcAlive(supPID, supStart) {
			break
		}
		out, serr := runQMCommand(env, 2*time.Second, "rpc", "status", "--json", task)
		if serr == nil {
			var r rpcStatusReply
			if json.Unmarshal(bytes.TrimSpace(out), &r) == nil && r.OK && r.Status != nil && r.Status.PID == supPID && r.Status.Phase != "disconnected" && r.Status.Phase != "starting" {
				liveReply = r
				ready = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}

	st.Exercised = true
	st.trackProc("rpc-serve-"+task, supPID)
	if !ready {
		logBytes, _ := os.ReadFile(filepath.Join(env.logsDir, "rpc-serve-"+task+".log"))
		return fmt.Errorf("quartermaster rpc serve %s did not become ready (log: %s)", task, strings.TrimSpace(string(logBytes)))
	}

	st.RPCSupervisorPID = liveReply.Status.PID
	st.RPCSupervisorStart = procStartTime(liveReply.Status.PID)
	st.RPCChildPID = liveReply.Status.ChildPID
	st.RPCChildStart = procStartTime(liveReply.Status.ChildPID)
	st.RPCStartCount++
	st.trackProc("rpc-pi-"+task, liveReply.Status.ChildPID)
	if st.RPCInitialSessionID == "" {
		st.RPCInitialSessionID = liveReply.Status.SessionID
		st.RPCInitialSessionFile = liveReply.Status.SessionFile
	}
	st.RPCLatestSessionID = liveReply.Status.SessionID
	st.RPCLatestSessionFile = liveReply.Status.SessionFile
	if hadStaleSock {
		st.RPCStaleSocketRecovered = true
	}
	// Negative control for post-SIGKILL lease/session recovery in --mode buggy.
	if in.mode == "buggy" && st.RPCKilledOnce && st.RPCKillFaultArmed && st.RPCStartCount >= 2 && st.RPCLeaseBlockedCount > 0 {
		st.RPCLeaseBreachCount++
		st.RPCLatestSessionID = "ses-buggy-session-lost"
	}
	return env.saveState(st)
}

func opRPCTell(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	task := in.args[compatTaskKey]
	if task == "" {
		task = st.RPCTask
	}
	if task == "" {
		task = "b-1"
	}
	reqID := in.key
	if reqID == "" {
		reqID = "req-1"
	}
	text := in.value
	if text == "" {
		text = "hello"
	}
	if st.RPCSupervisorPID == 0 {
		return nil // shrink removed start step -> leave unexercised
	}

	receiptPath := filepath.Join(rpcTaskDir(env, task), "requests", reqID+".json")
	_, existedBefore := os.Stat(receiptPath)
	actualReqID := reqID
	// Negative control for duplicate request_id retry / post-EPIPE replay: in
	// --mode buggy, resend with a fresh request ID on the duplicated retry (or
	// post-EPIPE retry) instead of reconciling the durable receipt.
	if in.mode == "buggy" && existedBefore == nil && ((st.RPCStartCount >= 2 && st.RPCReceiptReconciled) || (st.RPCEPIPEHandled && st.RPCEPIPEFaultArmed)) && in.args["dup_buggy"] != "0" {
		actualReqID = fmt.Sprintf("%s-deeprel-dup-%d", reqID, time.Now().UnixNano()%100000)
	}

	out, runErr := runQMCommand(env, 6*time.Second, "rpc", "tell", task, actualReqID, text)
	st.Exercised = true
	if existedBefore == nil && actualReqID == reqID {
		st.RPCReceiptReconciled = true
	}
	if in.args["expect_err"] == "1" {
		if runErr == nil {
			st.StateCorrupted = true
			st.CorruptReason = fmt.Sprintf("expected error on rpc tell %s but succeeded: %s", reqID, string(out))
		}
		return env.saveState(st)
	}
	if runErr != nil {
		// Reconciling an intent receipt returns a non-zero exit intentionally ("not replayed"),
		// and a buggy blind resend of CLOSE_STDOUT triggers an intentional disconnect after delivery.
		if strings.Contains(string(out), "not replayed") ||
			strings.Contains(string(out), "unresolved") ||
			strings.Contains(string(out), "reconcile with quartermaster rpc receipt") {
			if actualReqID == reqID {
				st.RPCReceiptReconciled = true
			}
			return env.saveState(st)
		}
		return fmt.Errorf("quartermaster rpc tell %s %s failed: %w: %s", task, actualReqID, runErr, strings.TrimSpace(string(out)))
	}

	// Wait briefly for stub pi to settle the turn unless caller holds or closes it.
	if !strings.Contains(text, "HOLD_TURN") && !strings.Contains(text, "CLOSE_STDOUT") {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			sout, serr := runQMCommand(env, 2*time.Second, "rpc", "status", "--json", task)
			if serr == nil {
				var r rpcStatusReply
				if json.Unmarshal(bytes.TrimSpace(sout), &r) == nil && r.Status != nil && r.Status.Phase == "idle" {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	return env.saveState(st)
}

func opRPCTellConflict(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	task := in.args[compatTaskKey]
	if task == "" {
		task = st.RPCTask
	}
	reqID := in.key
	if reqID == "" {
		reqID = "req-1"
	}
	text := in.value
	if text == "" {
		text = "conflicting-payload"
	}
	if st.RPCSupervisorPID == 0 {
		return nil
	}
	_, runErr := runQMCommand(env, 5*time.Second, "rpc", "tell", task, reqID, text)
	st.Exercised = true
	if runErr != nil {
		st.RPCConflictRejected = true
	} else {
		st.RPCConflictRejected = false
	}
	return env.saveState(st)
}

func opRPCStatus(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	task := in.key
	if task == "" {
		task = st.RPCTask
	}
	out, runErr := runQMCommand(env, 3*time.Second, "rpc", "status", "--json", task)
	st.Exercised = true
	if runErr != nil {
		return nil
	}
	var r rpcStatusReply
	if json.Unmarshal(bytes.TrimSpace(out), &r) == nil && r.Status != nil {
		if r.Status.Phase == "disconnected" {
			st.RPCStaleStatusDegraded = true
		}
		if r.Status.SessionID != "" {
			st.RPCLatestSessionID = r.Status.SessionID
			st.RPCLatestSessionFile = r.Status.SessionFile
		}
	}
	return env.saveState(st)
}

func opRPCOutput(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	task := in.key
	if task == "" {
		task = st.RPCTask
	}
	if _, statErr := os.Stat(filepath.Join(rpcTaskDir(env, task), "events.jsonl")); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	if st.RPCStartCount < 2 {
		return nil
	}
	out, runErr := runQMCommand(env, 4*time.Second, "rpc", "output", task)
	st.Exercised = true
	st.RPCOutputChecked = true
	if runErr != nil {
		st.RPCOutputOK = false
		st.RPCOutputError = strings.TrimSpace(string(out))
		st.StateCorrupted = true
		st.CorruptReason = "quartermaster rpc output failed: " + st.RPCOutputError
		return env.saveState(st)
	}
	st.RPCOutputOK = true
	if want := in.args["expect_contains"]; want != "" {
		st.RPCOutputContainsExpected = strings.Contains(string(out), want)
		if !st.RPCOutputContainsExpected {
			st.StateCorrupted = true
			st.CorruptReason = fmt.Sprintf("quartermaster rpc output missing %q (got %q)", want, strings.TrimSpace(string(out)))
		}
	} else {
		st.RPCOutputContainsExpected = true
	}
	return env.saveState(st)
}

func opRPCKill(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	task := in.key
	if task == "" {
		task = st.RPCTask
	}
	if st.RPCSupervisorPID <= 0 {
		return nil
	}

	// Send real OS SIGKILL directly to the real quartermaster rpc serve supervisor
	// (NOT its child pi process group), preserving pi's inherited lease fd and
	// leaving stale control.sock on disk.
	_ = syscall.Kill(st.RPCSupervisorPID, syscall.SIGKILL)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !sameProcAlive(st.RPCSupervisorPID, st.RPCSupervisorStart) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	st.Exercised = true
	st.RPCKilledOnce = true

	// If requested, prove that while orphaned pi still holds the inherited lease,
	// a concurrent `quartermaster rpc serve` is genuinely refused fast (never
	// misclassifying a context timeout as a refusal).
	if in.args["probe_lease"] == "1" {
		// Allow an unheld child (without hold_eof_ms) to finish exiting so we
		// only assert contention when the orphaned pi genuinely holds the lease.
		time.Sleep(100 * time.Millisecond)
		if st.RPCChildPID <= 0 || !sameProcAlive(st.RPCChildPID, st.RPCChildStart) {
			if in.mode != "buggy" {
				return fmt.Errorf("probe_lease requires orphaned pi (pid %d) to still hold the inherited lease; set hold_eof_ms on rpc_start", st.RPCChildPID)
			}
		} else {
			out, refused, timedOut, _ := runQMCommandProbe(env, 2*time.Second, "rpc", "serve", task)
			if refused && !timedOut && isLeaseRefusalOutput(out) {
				st.RPCLeaseBlockedCount++
			} else {
				st.RPCLeaseBreachCount++
			}
		}
	}

	// Release hold_eof if requested and wait for old pi child to finish shutdown.
	if in.args["wait_pi_exit"] == "1" {
		_ = os.WriteFile(filepath.Join(env.faultsDir, "release_eof"), []byte("go"), 0o600)
		piDeadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(piDeadline) {
			if st.RPCChildPID <= 0 || !procAlive(st.RPCChildPID) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	killArmed := failpointArmed("kill_rpc_supervisor")
	if killArmed {
		st.RPCKillFaultArmed = true
	}
	if err := env.saveState(st); err != nil {
		return err
	}
	if killArmed {
		_ = hitFailpoint("kill_rpc_supervisor")
	}
	return nil
}

func opRPCReleaseEOF(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	_ = os.WriteFile(filepath.Join(env.faultsDir, "release_eof"), []byte("go"), 0o600)
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if st.RPCChildPID <= 0 || !procAlive(st.RPCChildPID) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func opRPCStop(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	task := in.key
	if task == "" {
		task = st.RPCTask
	}
	if st.RPCSupervisorPID <= 0 {
		return nil
	}
	// Release any held turns/eof before clean stop.
	_ = os.WriteFile(filepath.Join(env.faultsDir, "release-turn"), []byte("go"), 0o600)
	_ = os.WriteFile(filepath.Join(env.faultsDir, "release_eof"), []byte("go"), 0o600)
	if out, serr := runQMCommand(env, 4*time.Second, "rpc", "stop", task); serr != nil {
		if sameProcAlive(st.RPCSupervisorPID, st.RPCSupervisorStart) {
			return fmt.Errorf("quartermaster rpc stop %s failed: %w: %s", task, serr, strings.TrimSpace(string(out)))
		}
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !sameProcAlive(st.RPCSupervisorPID, st.RPCSupervisorStart) && (st.RPCChildPID <= 0 || !procAlive(st.RPCChildPID)) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func opRPCEPIPE(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	task := in.args[compatTaskKey]
	if task == "" {
		task = st.RPCTask
	}
	reqID := in.key
	if reqID == "" {
		reqID = "req-epipe-1"
	}
	text := in.value
	if text == "" {
		text = "CLOSE_STDOUT_BEFORE_RESPONSE"
	}
	if st.RPCSupervisorPID <= 0 {
		return nil
	}

	// Trigger real OS EPIPE on DEEPREL_BROKEN_PIPE_FD when closed_pipe fault is armed.
	if failpointArmed("rpc_epipe_pipe") {
		st.RPCEPIPEFaultArmed = true
		_ = hitFailpoint("rpc_epipe_pipe")
	}

	_, _ = runQMCommand(env, 5*time.Second, "rpc", "tell", task, reqID, text)

	// Wait for supervisor to detect child stdout/stdin closure and exit cleanly.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !sameProcAlive(st.RPCSupervisorPID, st.RPCSupervisorStart) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Verify status.json recorded phase=failed and receipt remained intent (not replayed).
	statusRaw, sErr := os.ReadFile(filepath.Join(rpcTaskDir(env, task), "status.json"))
	receiptRaw, rErr := os.ReadFile(filepath.Join(rpcTaskDir(env, task), "requests", reqID+".json"))
	st.Exercised = true
	if sErr == nil && rErr == nil {
		var savedStatus struct {
			Phase string `json:"phase"`
		}
		var savedReceipt struct {
			State string `json:"state"`
		}
		if json.Unmarshal(statusRaw, &savedStatus) == nil && json.Unmarshal(receiptRaw, &savedReceipt) == nil {
			if savedStatus.Phase == "failed" && (savedReceipt.State == "intent" || savedReceipt.State == "accepted") {
				st.RPCEPIPEHandled = true
			}
		}
	}
	return env.saveState(st)
}

func opRPCPlantStaleSocket(env *sandboxEnv, in stepInput) error {
	if err := env.ensureLayout(); err != nil {
		return err
	}
	st, err := env.loadState()
	if err != nil {
		return err
	}
	task := in.key
	if task == "" {
		task = st.RPCTask
	}
	if st.RPCSupervisorPID > 0 && sameProcAlive(st.RPCSupervisorPID, st.RPCSupervisorStart) {
		return errors.New("cannot plant stale socket while rpc supervisor is still running")
	}
	dir := rpcTaskDir(env, task)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	sockPath := filepath.Join(dir, "control.sock")
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return err
	}
	ul := ln.(*net.UnixListener)
	ul.SetUnlinkOnClose(false)
	_ = ul.Close()
	if failpointArmed("plant_stale_rpc_socket") {
		st.RPCStaleFaultArmed = true
		_ = hitFailpoint("plant_stale_rpc_socket")
	}
	st.Exercised = true
	st.RPCPlantedStaleSocket = true
	return env.saveState(st)
}

func opRPCCheckTornMetadata(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	task := in.key
	if task == "" {
		task = st.RPCTask
	}
	target := in.args["target"]
	if target == "" {
		target = "status"
	}
	st.Exercised = true
	switch target {
	case "status":
		_, refused, timedOut, _ := runQMCommandProbe(env, 4*time.Second, "rpc", "serve", task)
		st.RPCTornStatusRefused = refused && !timedOut
		if in.mode == "buggy" {
			st.RPCTornStatusRefused = false
		}
	case "receipt":
		reqID := in.args["req_id"]
		if reqID == "" {
			reqID = "req-1"
		}
		_, refused, timedOut, _ := runQMCommandProbe(env, 4*time.Second, "rpc", "tell", task, reqID, "hello")
		st.RPCTornReceiptRefused = refused && !timedOut
		if in.mode == "buggy" {
			st.RPCTornReceiptRefused = false
		}
	}
	return env.saveState(st)
}
