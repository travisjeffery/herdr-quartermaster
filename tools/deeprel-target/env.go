package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	sutBinaryName    = "quartermaster-deeprel-sut"
	bridgeBinaryName = "quartermaster-deeprel-bridge"
)

type trackedProc struct {
	Name  string `json:"name"`
	PID   int    `json:"pid"`
	Start string `json:"start,omitempty"`
}

type harnessState struct {
	Subsystem string `json:"subsystem,omitempty"`
	Fixture   string `json:"fixture,omitempty"`
	Invariant string `json:"invariant,omitempty"`
	Exercised bool   `json:"exercised,omitempty"`

	// pi-rpc tracking
	RPCTask                   string `json:"rpc_bead,omitempty"` // compat: phase B (#434)
	RPCSupervisorPID          int    `json:"rpc_supervisor_pid,omitempty"`
	RPCSupervisorStart        string `json:"rpc_supervisor_start,omitempty"`
	RPCChildPID               int    `json:"rpc_child_pid,omitempty"`
	RPCChildStart             string `json:"rpc_child_start,omitempty"`
	RPCInitialSessionID       string `json:"rpc_initial_session_id,omitempty"`
	RPCInitialSessionFile     string `json:"rpc_initial_session_file,omitempty"`
	RPCLatestSessionID        string `json:"rpc_latest_session_id,omitempty"`
	RPCLatestSessionFile      string `json:"rpc_latest_session_file,omitempty"`
	RPCLeaseBlockedCount      int    `json:"rpc_lease_blocked_count,omitempty"`
	RPCLeaseBreachCount       int    `json:"rpc_lease_breach_count,omitempty"`
	RPCStartCount             int    `json:"rpc_start_count,omitempty"`
	RPCKilledOnce             bool   `json:"rpc_killed_once,omitempty"`
	RPCKillFaultArmed         bool   `json:"rpc_kill_fault_armed,omitempty"`
	RPCEPIPEFaultArmed        bool   `json:"rpc_epipe_fault_armed,omitempty"`
	RPCPlantedStaleSocket     bool   `json:"rpc_planted_stale_socket,omitempty"`
	RPCStaleFaultArmed        bool   `json:"rpc_stale_fault_armed,omitempty"`
	RPCConflictRejected       bool   `json:"rpc_conflict_rejected,omitempty"`
	RPCStaleStatusDegraded    bool   `json:"rpc_stale_status_degraded,omitempty"`
	RPCStaleSocketRecovered   bool   `json:"rpc_stale_socket_recovered,omitempty"`
	RPCStaleSocketFailed      bool   `json:"rpc_stale_socket_failed,omitempty"`
	RPCOutputChecked          bool   `json:"rpc_output_checked,omitempty"`
	RPCOutputOK               bool   `json:"rpc_output_ok,omitempty"`
	RPCOutputError            string `json:"rpc_output_error,omitempty"`
	RPCOutputContainsExpected bool   `json:"rpc_output_contains_expected,omitempty"`
	RPCEPIPEHandled           bool   `json:"rpc_epipe_handled,omitempty"`
	RPCTornStatusRefused      bool   `json:"rpc_torn_status_refused,omitempty"`
	RPCTornReceiptRefused     bool   `json:"rpc_torn_receipt_refused,omitempty"`
	RPCReceiptReconciled      bool   `json:"rpc_receipt_reconciled,omitempty"`

	// desk daemon + /inbox/desk/* tracking
	DeskDaemonPID            int    `json:"desk_daemon_pid,omitempty"`
	DeskDaemonStart          string `json:"desk_daemon_start,omitempty"`
	DeskChildPID             int    `json:"desk_child_pid,omitempty"`
	DeskChildStart           string `json:"desk_child_start,omitempty"`
	DeskBridgePID            int    `json:"desk_bridge_pid,omitempty"`
	DeskBridgeURL            string `json:"desk_bridge_url,omitempty"`
	DeskBridgeOrigin         string `json:"desk_bridge_origin,omitempty"`
	DeskInitialStreamID      string `json:"desk_initial_stream_id,omitempty"`
	DeskSavedCursor          string `json:"desk_saved_cursor,omitempty"`
	DeskSavedSeq             int64  `json:"desk_saved_seq,omitempty"`
	DeskLatestStreamID       string `json:"desk_latest_stream_id,omitempty"`
	DeskLatestSeq            int64  `json:"desk_latest_seq,omitempty"`
	DeskStartCount           int    `json:"desk_start_count,omitempty"`
	DeskKilledOnce           bool   `json:"desk_killed_once,omitempty"`
	DeskKillFaultArmed       bool   `json:"desk_kill_fault_armed,omitempty"`
	DeskEPIPEFaultArmed      bool   `json:"desk_epipe_fault_armed,omitempty"`
	DeskPlantedStaleSocket   bool   `json:"desk_planted_stale_socket,omitempty"`
	DeskConflictRejected     bool   `json:"desk_conflict_rejected,omitempty"`
	DeskDedupCount           int    `json:"desk_dedup_count,omitempty"`
	DeskOfflineStatusOK      bool   `json:"desk_offline_status_ok,omitempty"`
	DeskOfflineSubmit503     bool   `json:"desk_offline_submit_503,omitempty"`
	DeskStaleSocketRecovered bool   `json:"desk_stale_socket_recovered,omitempty"`
	DeskStaleSocketFailed    bool   `json:"desk_stale_socket_failed,omitempty"`
	DeskUncertainSurfaced    bool   `json:"desk_uncertain_surfaced,omitempty"`
	DeskReconciledOK         bool   `json:"desk_reconciled_ok,omitempty"`
	DeskEPIPEHandled         bool   `json:"desk_epipe_handled,omitempty"`
	DeskTornMetaRefused      bool   `json:"desk_torn_meta_refused,omitempty"`
	DeskTornInputRefused     bool   `json:"desk_torn_input_refused,omitempty"`
	DeskSSEResetObserved     bool   `json:"desk_sse_reset_observed,omitempty"`
	DeskSSEResetReason       string `json:"desk_sse_reset_reason,omitempty"`
	DeskSSEReplayOK          bool   `json:"desk_sse_replay_ok,omitempty"`
	DeskSSESilentEventDrop   bool   `json:"desk_sse_silent_event_drop,omitempty"`
	DeskSSEMonotonicOK       bool   `json:"desk_sse_monotonic_ok,omitempty"`
	DeskTranscriptChecked    bool   `json:"desk_transcript_checked,omitempty"`
	DeskTranscriptValid      bool   `json:"desk_transcript_valid,omitempty"`

	// Shared corruption / negative-control tracking
	StateCorrupted           bool           `json:"state_corrupted,omitempty"`
	CorruptReason            string         `json:"corrupt_reason,omitempty"`
	SimulatedExtraDeliveries map[string]int `json:"simulated_extra_deliveries,omitempty"`
	TrackedProcs             []trackedProc  `json:"tracked_procs,omitempty"`
}

type sandboxEnv struct {
	stateDir   string
	controlDir string
	qmState    string
	qmConfig   string
	qmHome     string
	qmTmp      string
	stubBin    string
	logsDir    string
	faultsDir  string
	qmBinFlag  string
	bridgeFlag string
}

func newSandboxEnv(stateDir, controlDir, qmBinFlag, bridgeFlag string) (*sandboxEnv, error) {
	if stateDir == "" {
		var err error
		stateDir, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	absState, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, err
	}
	if controlDir == "" {
		controlDir = filepath.Join(absState, ".control")
	}
	absControl, err := filepath.Abs(controlDir)
	if err != nil {
		return nil, err
	}
	e := &sandboxEnv{
		stateDir:   absState,
		controlDir: absControl,
		qmState:    filepath.Join(absState, "qm-state"),
		qmConfig:   filepath.Join(absState, "qm-config"),
		qmHome:     filepath.Join(absState, "qm-home"),
		qmTmp:      filepath.Join(absState, "qm-tmp"),
		stubBin:    filepath.Join(absState, "stub-bin"),
		logsDir:    filepath.Join(absState, "logs"),
		faultsDir:  filepath.Join(absState, "pi-faults"),
		qmBinFlag:  qmBinFlag,
		bridgeFlag: bridgeFlag,
	}
	return e, nil
}

func (e *sandboxEnv) ensureLayout() error {
	for _, d := range []string{e.qmState, e.qmConfig, e.qmHome, e.qmTmp, e.stubBin, e.logsDir, e.faultsDir, e.controlDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return err
	}
	piWrapper := fmt.Sprintf("#!/bin/sh\nexec %s --internal-stub-pi -- \"$@\"\n", shellQuote(exe))
	if err := writeExecutableIfChanged(filepath.Join(e.stubBin, "pi"), []byte(piWrapper)); err != nil {
		return err
	}
	tasksWrapper := fmt.Sprintf("#!/bin/sh\nexec %s --internal-stub-tasks -- \"$@\"\n", shellQuote(exe))
	if err := writeExecutableIfChanged(filepath.Join(e.stubBin, "tasks-stub"), []byte(tasksWrapper)); err != nil {
		return err
	}
	return nil
}

func writeExecutableIfChanged(path string, content []byte) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, content) {
		return os.Chmod(path, 0o700)
	}
	if err := writeAtomicFile(path, content, 0o700); err != nil {
		return err
	}
	return os.Chmod(path, 0o700)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (e *sandboxEnv) stateFilePath() string {
	return filepath.Join(e.stateDir, "harness-state.json")
}

func (e *sandboxEnv) promptLogPath() string {
	return filepath.Join(e.stateDir, "stub-pi-prompts.ndjson")
}

func (e *sandboxEnv) loadState() (*harnessState, error) {
	raw, err := os.ReadFile(e.stateFilePath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &harnessState{
				RPCTask:                  "b-1",
				SimulatedExtraDeliveries: map[string]int{},
			}, nil
		}
		return nil, err
	}
	var st harnessState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	if st.RPCTask == "" {
		st.RPCTask = "b-1"
	}
	if st.SimulatedExtraDeliveries == nil {
		st.SimulatedExtraDeliveries = map[string]int{}
	}
	return &st, nil
}

func (e *sandboxEnv) saveState(st *harnessState) error {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicFile(e.stateFilePath(), append(raw, '\n'), 0o600)
}

func (st *harnessState) trackProc(name string, pid int) {
	if pid <= 0 {
		return
	}
	start := procStartTime(pid)
	for i := range st.TrackedProcs {
		if st.TrackedProcs[i].PID == pid {
			st.TrackedProcs[i].Start = start
			return
		}
	}
	st.TrackedProcs = append(st.TrackedProcs, trackedProc{Name: name, PID: pid, Start: start})
}

// scrubbedQuartermasterEnv returns an isolated subprocess environment that
// strictly confines all quartermaster state/config/home/tmp inside stateDir and
// scrubs all host QUARTERMASTER_*, BEADS_*, BD_*, HERDR_*, PI_*, and API keys.
func (e *sandboxEnv) scrubbedQuartermasterEnv(extra ...string) []string {
	env := []string{
		"PATH=" + e.stubBin + ":/usr/local/bin:/usr/bin:/bin",
		"HOME=" + e.qmHome,
		"TMPDIR=" + e.qmTmp,
		"XDG_CONFIG_HOME=" + e.qmConfig,
		"XDG_STATE_HOME=" + e.qmState,
		"XDG_DATA_HOME=" + filepath.Join(e.qmHome, ".local", "share"),
		"QUARTERMASTER_STATE_DIR=" + e.qmState,
		"QUARTERMASTER_CONFIG_DIR=" + e.qmConfig,
		// No store in the sandbox, so tasks come from the stub above.
		"QUARTERMASTER_TASKS_COMMAND=tasks-stub",
		"DEEPREL_STATE_DIR=" + e.stateDir,
		"DEEPREL_CONTROL_DIR=" + e.controlDir,
		"QM_DEEPREL_FAULTS_DIR=" + e.faultsDir,
		"QM_DEEPREL_PROMPT_LOG=" + e.promptLogPath(),
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
	}
	env = append(env, extra...)
	return env
}

func repoRootDir() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("cannot resolve tools/deeprel-target source path")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return "", fmt.Errorf("resolved repo root %q missing go.mod: %w", root, err)
	}
	return root, nil
}

func (e *sandboxEnv) resolveQuartermasterBin() (string, error) {
	if e.qmBinFlag != "" {
		return filepath.Abs(e.qmBinFlag)
	}
	if p, err := exec.LookPath(sutBinaryName); err == nil && p != "" {
		return filepath.Abs(p)
	}
	cached := filepath.Join(e.controlDir, "bin", sutBinaryName)
	if fi, err := os.Stat(cached); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
		return cached, nil
	}
	root, err := repoRootDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(cached), 0o700); err != nil {
		return "", err
	}
	if err := e.buildGoBinary(root, cached, false); err != nil {
		return "", fmt.Errorf("build quartermaster binary: %w", err)
	}
	return cached, nil
}

func (e *sandboxEnv) resolveBridgeBin() (string, error) {
	if e.bridgeFlag != "" {
		return filepath.Abs(e.bridgeFlag)
	}
	if p, err := exec.LookPath(bridgeBinaryName); err == nil && p != "" {
		return filepath.Abs(p)
	}
	cached := filepath.Join(e.controlDir, "bin", bridgeBinaryName)
	if fi, err := os.Stat(cached); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
		return cached, nil
	}
	root, err := repoRootDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(cached), 0o700); err != nil {
		return "", err
	}
	if err := e.buildGoBinary(root, cached, true); err != nil {
		return "", fmt.Errorf("build desk HTTP bridge test binary: %w", err)
	}
	return cached, nil
}

func (e *sandboxEnv) buildGoBinary(repoRoot, outPath string, testBinary bool) error {
	args := []string{"build", "-buildvcs=false", "-o", outPath, "."}
	if testBinary {
		args = []string{"test", "-c", "-buildvcs=false", "-o", outPath, "."}
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = repoRoot
	cmd.Env = offlineBuildEnv(e.qmTmp)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func offlineBuildEnv(tmpDir string) []string {
	pathVal := os.Getenv("PATH")
	if pathVal == "" {
		pathVal = "/usr/local/bin:/usr/bin:/bin"
	}
	env := []string{
		"PATH=" + pathVal,
		"TMPDIR=" + tmpDir,
		"GOPROXY=off",
		"GOSUMDB=off",
		"CGO_ENABLED=0",
	}
	for _, k := range []string{"GOCACHE", "GOPATH", "GOMODCACHE", "GOROOT", "GOOS", "GOARCH"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	// When deeprel scrubs HOME to a temp sandbox dir, recover read-only
	// GOMODCACHE and warm GOCACHE from the system user account so offline
	// `go build` succeeds without network access.
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		if os.Getenv("GOMODCACHE") == "" {
			modCache := filepath.Join(u.HomeDir, "go", "pkg", "mod")
			if fi, err := os.Stat(modCache); err == nil && fi.IsDir() {
				env = append(env, "GOMODCACHE="+modCache)
			}
		}
		if os.Getenv("GOCACHE") == "" {
			goCache := filepath.Join(u.HomeDir, ".cache", "go-build")
			if fi, err := os.Stat(goCache); err == nil && fi.IsDir() {
				env = append(env, "GOCACHE="+goCache)
			}
		}
	}
	return env
}

// spawnGuard launches a lightweight detached watchdog that kills targetPID's
// process group if stateDir is deleted by sandbox teardown or after max TTL,
// guaranteeing zero leaked background daemons on any crash/error path.
func (e *sandboxEnv) spawnGuard(targetPID int, targetStart string) {
	if targetPID <= 0 {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer devNull.Close()
	cmd := exec.Command(exe,
		"--internal-guard",
		"--path", e.stateDir,
		"--count", strconv.Itoa(targetPID),
		"--value", targetStart,
	)
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	_ = cmd.Start()
}

func runGuardProcess(watchDir string, pid int, start string) {
	if pid <= 0 || watchDir == "" {
		return
	}
	deadline := time.Now().Add(90 * time.Second)
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		if !sameProcAlive(pid, start) {
			return
		}
		if _, err := os.Stat(watchDir); err != nil || time.Now().After(deadline) {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
			return
		}
		<-tick.C
	}
}

func procAlive(pid int) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		if end := bytes.LastIndex(b, []byte(") ")); end >= 0 && len(b) > end+2 && b[end+2] == 'Z' {
			return false
		}
	}
	return true
}

func procStartTime(pid int) string {
	if pid <= 0 {
		return ""
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	end := bytes.LastIndex(b, []byte(") "))
	if end < 0 {
		return ""
	}
	fields := strings.Fields(string(b[end+2:]))
	if len(fields) < 20 {
		return ""
	}
	return fields[19]
}

func sameProcAlive(pid int, recordedStart string) bool {
	if !procAlive(pid) {
		return false
	}
	if recordedStart == "" {
		return true
	}
	cur := procStartTime(pid)
	return cur == "" || cur == recordedStart
}

func killAndWaitGone(pid int, start string, timeout time.Duration) {
	if !sameProcAlive(pid, start) {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !sameProcAlive(pid, start) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func writeAtomicFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".deeprel-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
