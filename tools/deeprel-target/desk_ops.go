package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type bridgeInfo struct {
	URL    string `json:"url"`
	Origin string `json:"origin"`
	PID    int    `json:"pid"`
}

type deskHTTPReply struct {
	OK            bool   `json:"ok"`
	Code          string `json:"code,omitempty"`
	Error         string `json:"error,omitempty"`
	Deduped       bool   `json:"deduped,omitempty"`
	StreamID      string `json:"stream_id,omitempty"`
	BaseSeq       int64  `json:"base_seq,omitempty"`
	LastSeq       int64  `json:"last_seq,omitempty"`
	ResetRequired bool   `json:"reset_required,omitempty"`
	ResetReason   string `json:"reset_reason,omitempty"`
	Status        *struct {
		Alive           bool   `json:"alive"`
		Stale           bool   `json:"stale"`
		Phase           string `json:"phase"`
		Busy            bool   `json:"busy"`
		PID             int    `json:"pid"`
		ChildPID        int    `json:"child_pid"`
		StreamID        string `json:"stream_id"`
		LastSeq         int64  `json:"last_seq"`
		UncertainInputs int    `json:"uncertain_inputs"`
	} `json:"status,omitempty"`
	Snapshot *struct {
		StreamID        string            `json:"stream_id"`
		BaseSeq         int64             `json:"base_seq"`
		LastSeq         int64             `json:"last_seq"`
		Cursor          string            `json:"cursor"`
		Events          []deskSSEEventDoc `json:"events"`
		Inputs          []deskInputDoc    `json:"inputs"`
		UncertainInputs []deskInputDoc    `json:"uncertain_inputs"`
	} `json:"snapshot,omitempty"`
	Input  *deskInputDoc  `json:"input,omitempty"`
	Inputs []deskInputDoc `json:"inputs,omitempty"`
}

type deskInputDoc struct {
	InputID string `json:"input_id"`
	State   string `json:"state"`
	Text    string `json:"text"`
}

type deskSSEEventDoc struct {
	Seq        int64  `json:"seq"`
	StreamID   string `json:"stream_id"`
	Kind       string `json:"kind"`
	InputID    string `json:"input_id,omitempty"`
	InputState string `json:"input_state,omitempty"`
	Notice     string `json:"notice,omitempty"`
}

func deskDaemonSockPath(env *sandboxEnv) string {
	return filepath.Join(env.qmState, "pi", "control", "desk-daemon.sock")
}

func deskDaemonDirPath(env *sandboxEnv) string {
	return filepath.Join(env.qmState, "desk", "daemon")
}

func ensureDeskBridge(env *sandboxEnv, st *harnessState) error {
	if st.DeskBridgePID > 0 && procAlive(st.DeskBridgePID) && st.DeskBridgeURL != "" {
		return nil
	}
	bridgeBin, err := env.resolveBridgeBin()
	if err != nil {
		return err
	}
	infoPath := filepath.Join(env.stateDir, "bridge-info.json")
	_ = os.Remove(infoPath)

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()
	logFile, err := os.OpenFile(filepath.Join(env.logsDir, "desk-bridge.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()

	cmd := exec.Command(bridgeBin, "-test.run=^TestDeeprelDeskHTTPBridge$", "-test.timeout=120s")
	cmd.Dir = env.stateDir
	cmd.Env = env.scrubbedQuartermasterEnv(
		"QM_DEEPREL_HTTP_BRIDGE=1",
		"QM_DEEPREL_BRIDGE_INFO="+infoPath,
		"QM_DEEPREL_WATCH_DIR="+env.stateDir,
		"QM_DEEPREL_STATE_DIR="+env.qmState,
		"QM_DEEPREL_CONFIG_DIR="+env.qmConfig,
	)
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start desk HTTP bridge: %w", err)
	}
	bPID := cmd.Process.Pid
	bStart := procStartTime(bPID)
	env.spawnGuard(bPID, bStart)
	st.trackProc("desk-bridge", bPID)

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		raw, rerr := os.ReadFile(infoPath)
		if rerr == nil {
			var info bridgeInfo
			if json.Unmarshal(raw, &info) == nil && info.URL != "" {
				st.DeskBridgePID = info.PID
				st.DeskBridgeURL = info.URL
				st.DeskBridgeOrigin = info.Origin
				return nil
			}
		}
		if !sameProcAlive(bPID, bStart) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	logBytes, _ := os.ReadFile(filepath.Join(env.logsDir, "desk-bridge.log"))
	return fmt.Errorf("desk HTTP bridge did not become ready (log: %s)", strings.TrimSpace(string(logBytes)))
}

func deskHTTPDo(st *harnessState, method, path string, body any, extraHeaders map[string]string, timeout time.Duration) (int, []byte, http.Header, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, st.DeskBridgeURL+path, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", st.DeskBridgeOrigin)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Sec-Fetch-Dest", "empty")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, respBody, resp.Header, err
}

func opDeskInit(env *sandboxEnv, in stepInput) error {
	if err := env.ensureLayout(); err != nil {
		return err
	}
	repoDir := filepath.Join(env.stateDir, "repo")
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		return err
	}
	cfgText := fmt.Sprintf(`repo = %q
coordinator_mode = "delegated"
coordinator_agent = "pi"

[agents.pi]
coordinator_args = ["--model", "stub/test-model"]
args = ["--model", "stub/test-model"]

[delegated]
desk_agent = "pi"
`, repoDir)
	if err := writeAtomicFile(filepath.Join(env.qmConfig, "config.toml"), []byte(cfgText), 0o600); err != nil {
		return err
	}
	st, err := env.loadState()
	if err != nil {
		return err
	}
	st.Subsystem = "desk"
	if st.Fixture == "" {
		st.Fixture = "quartermaster-desk"
	}
	if err := ensureDeskBridge(env, st); err != nil {
		return err
	}
	return env.saveState(st)
}

func opDeskStart(env *sandboxEnv, in stepInput) error {
	if err := env.ensureLayout(); err != nil {
		return err
	}
	if _, statErr := os.Stat(filepath.Join(env.qmConfig, "config.toml")); errors.Is(statErr, os.ErrNotExist) {
		return nil // shrink removed desk_init -> leave unexercised
	}
	st, err := env.loadState()
	if err != nil {
		return err
	}
	if err := ensureDeskBridge(env, st); err != nil {
		return err
	}

	holdPath := filepath.Join(env.faultsDir, "hold_eof_ms")
	releasePath := filepath.Join(env.faultsDir, "release_eof")
	_ = os.Remove(releasePath)
	if ms := in.args["hold_eof_ms"]; ms != "" {
		_ = os.WriteFile(holdPath, []byte(ms), 0o600)
	} else {
		_ = os.Remove(holdPath)
	}

	sockPath := deskDaemonSockPath(env)
	hadStaleSock := false
	if fi, serr := os.Stat(sockPath); serr == nil && fi.Mode()&os.ModeSocket != 0 {
		if c, derr := net.DialTimeout("unix", sockPath, 100*time.Millisecond); derr != nil {
			hadStaleSock = true
		} else {
			_ = c.Close()
		}
	}

	if in.mode == "buggy" && hadStaleSock && st.DeskPlantedStaleSocket {
		st.Exercised = true
		st.DeskStaleSocketRecovered = false
		st.DeskStaleSocketFailed = true
		return env.saveState(st)
	}

	// Negative control for torn desk transcript append regression in --mode buggy.
	transcriptPath := filepath.Join(deskDaemonDirPath(env), "events.jsonl")
	if in.mode == "buggy" {
		if raw, rerr := os.ReadFile(transcriptPath); rerr == nil && len(raw) > 0 && raw[len(raw)-1] != '\n' {
			fused := append(raw, []byte(`{"_quartermaster":{"at":"2026-01-01T00:00:00Z"},"type":"response","command":"get_state","success":true}`+"\n")...)
			_ = os.WriteFile(transcriptPath, fused, 0o600)
		}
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
	logFile, err := os.OpenFile(filepath.Join(env.logsDir, "desk-daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()

	cmd := exec.Command(bin, "desk", "daemon", "serve-desk")
	cmd.Dir = env.stateDir
	cmd.Env = env.scrubbedQuartermasterEnv()
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start quartermaster desk daemon serve-desk: %w", err)
	}
	dPID := cmd.Process.Pid
	dStart := procStartTime(dPID)
	env.spawnGuard(dPID, dStart)
	st.trackProc("desk-daemon", dPID)

	deadline := time.Now().Add(8 * time.Second)
	var liveReply deskHTTPReply
	ready := false
	var lastCode int
	var lastBody string
	var lastErr error
	for time.Now().Before(deadline) {
		if !sameProcAlive(dPID, dStart) {
			break
		}
		code, body, _, herr := deskHTTPDo(st, http.MethodGet, "/inbox/desk/status", nil, nil, 2*time.Second)
		lastCode, lastBody, lastErr = code, strings.TrimSpace(string(body)), herr
		if herr == nil && code == http.StatusOK {
			var r deskHTTPReply
			if json.Unmarshal(body, &r) == nil && r.OK && r.Status != nil && r.Status.Alive && r.Status.PID == dPID {
				liveReply = r
				ready = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}

	st.Exercised = true
	if !ready {
		logBytes, _ := os.ReadFile(filepath.Join(env.logsDir, "desk-daemon.log"))
		stderrBytes, _ := os.ReadFile(filepath.Join(deskDaemonDirPath(env), "stderr.log"))
		return fmt.Errorf("desk daemon did not become ready (http=%d err=%v body=%q log=%q stderr=%q)", lastCode, lastErr, lastBody, strings.TrimSpace(string(logBytes)), strings.TrimSpace(string(stderrBytes)))
	}

	st.DeskDaemonPID = liveReply.Status.PID
	st.DeskDaemonStart = procStartTime(liveReply.Status.PID)
	st.DeskChildPID = liveReply.Status.ChildPID
	st.DeskChildStart = procStartTime(liveReply.Status.ChildPID)
	st.DeskStartCount++
	st.trackProc("desk-pi", liveReply.Status.ChildPID)
	if st.DeskInitialStreamID == "" {
		st.DeskInitialStreamID = liveReply.Status.StreamID
	}
	st.DeskLatestStreamID = liveReply.Status.StreamID
	st.DeskLatestSeq = liveReply.Status.LastSeq
	if hadStaleSock {
		st.DeskStaleSocketRecovered = true
	}

	return env.saveState(st)
}

func opDeskSubmit(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	if st.DeskBridgeURL == "" {
		return nil
	}
	inputID := in.key
	if inputID == "" {
		inputID = "web-inp-1"
	}
	text := in.value
	if text == "" {
		text = "hello desk"
	}

	inputPath := filepath.Join(deskDaemonDirPath(env), "inputs", inputID+".json")
	_, existedBefore := os.Stat(inputPath)
	actualID := inputID
	// Negative control: in --mode buggy, drop input_id deduplication on duplicated retry after restart.
	if in.mode == "buggy" && existedBefore == nil && st.DeskStartCount >= 2 && st.DeskDedupCount >= 1 && in.args["dup_buggy"] != "0" {
		actualID = fmt.Sprintf("%s-deeprel-dup-%d", inputID, time.Now().UnixNano()%100000)
	}

	code, body, _, herr := deskHTTPDo(st, http.MethodPost, "/inbox/desk/messages", map[string]any{
		"input_id":  actualID,
		"client_id": "deeprel-web-1",
		"text":      text,
	}, nil, 4*time.Second)
	if herr != nil {
		return fmt.Errorf("POST /inbox/desk/messages: %w", herr)
	}
	st.Exercised = true

	var rep deskHTTPReply
	_ = json.Unmarshal(body, &rep)
	if code == http.StatusOK && rep.Deduped {
		st.DeskDedupCount++
	}
	if code == http.StatusServiceUnavailable {
		st.DeskOfflineSubmit503 = true
		return env.saveState(st)
	}
	if code != http.StatusAccepted && code != http.StatusOK {
		return fmt.Errorf("POST /inbox/desk/messages status=%d body=%s", code, strings.TrimSpace(string(body)))
	}

	waitState := in.args["wait_state"]
	if waitState == "" {
		if strings.Contains(text, "HOLD_TURN") {
			waitState = "in_turn"
		} else if strings.Contains(text, "CLOSE_STDOUT") {
			waitState = "none"
		} else {
			waitState = "completed"
		}
	}

	switch waitState {
	case "in_turn":
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, serr := os.Stat(filepath.Join(env.faultsDir, "pi-in-turn")); serr == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	case "completed", "uncertain":
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			c2, b2, _, e2 := deskHTTPDo(st, http.MethodGet, "/inbox/desk/inputs?input_id="+url.QueryEscape(actualID), nil, nil, 2*time.Second)
			if e2 == nil && c2 == http.StatusOK {
				var r2 deskHTTPReply
				if json.Unmarshal(b2, &r2) == nil && r2.Input != nil && r2.Input.State == waitState {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
	}

	// Refresh latest stream cursor metadata.
	if c3, b3, _, e3 := deskHTTPDo(st, http.MethodGet, "/inbox/desk/status", nil, nil, 2*time.Second); e3 == nil && c3 == http.StatusOK {
		var r3 deskHTTPReply
		if json.Unmarshal(b3, &r3) == nil && r3.Status != nil {
			st.DeskLatestStreamID = r3.Status.StreamID
			st.DeskLatestSeq = r3.Status.LastSeq
		}
	}
	return env.saveState(st)
}

func opDeskSubmitConflict(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	if st.DeskBridgeURL == "" {
		return nil
	}
	inputID := in.key
	if inputID == "" {
		inputID = "web-inp-1"
	}
	text := in.value
	if text == "" {
		text = "conflicting desk payload"
	}
	code, _, _, herr := deskHTTPDo(st, http.MethodPost, "/inbox/desk/messages", map[string]any{
		"input_id":  inputID,
		"client_id": "deeprel-web-1",
		"text":      text,
	}, nil, 4*time.Second)
	if herr != nil {
		return herr
	}
	st.Exercised = true
	st.DeskConflictRejected = code == http.StatusConflict
	return env.saveState(st)
}

func opDeskStatus(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	if st.DeskBridgeURL == "" {
		return nil
	}
	code, body, _, herr := deskHTTPDo(st, http.MethodGet, "/inbox/desk/status", nil, nil, 3*time.Second)
	if herr != nil {
		return herr
	}
	st.Exercised = true
	var rep deskHTTPReply
	if code == http.StatusOK && json.Unmarshal(body, &rep) == nil && rep.OK && rep.Status != nil {
		if !rep.Status.Alive && rep.Status.Stale {
			st.DeskOfflineStatusOK = true
		}
		if rep.Status.StreamID != "" {
			st.DeskLatestStreamID = rep.Status.StreamID
			st.DeskLatestSeq = rep.Status.LastSeq
		}
	}
	return env.saveState(st)
}

func opDeskSnapshot(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	if st.DeskBridgeURL == "" {
		return nil
	}
	code, body, _, herr := deskHTTPDo(st, http.MethodGet, "/inbox/desk/snapshot?limit=200", nil, nil, 3*time.Second)
	if herr != nil {
		return herr
	}
	st.Exercised = true
	if code != http.StatusOK {
		return fmt.Errorf("GET /inbox/desk/snapshot = %d: %s", code, strings.TrimSpace(string(body)))
	}
	var rep deskHTTPReply
	if err := json.Unmarshal(body, &rep); err != nil || !rep.OK || rep.Snapshot == nil {
		return fmt.Errorf("invalid snapshot response: %s", strings.TrimSpace(string(body)))
	}
	st.DeskLatestStreamID = rep.Snapshot.StreamID
	st.DeskLatestSeq = rep.Snapshot.LastSeq
	if in.args["save_cursor"] == "1" || st.DeskSavedCursor == "" {
		st.DeskSavedCursor = rep.Snapshot.Cursor
		st.DeskSavedSeq = rep.Snapshot.LastSeq
	}
	if len(rep.Snapshot.UncertainInputs) > 0 {
		st.DeskUncertainSurfaced = true
	}
	return env.saveState(st)
}

func opDeskSSEReconnect(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	if st.DeskBridgeURL == "" {
		return nil
	}
	if in.args["after_restart"] == "1" && st.DeskStartCount < 2 {
		return nil
	}

	cursorMode := in.args["cursor_mode"]
	if cursorMode == "" {
		cursorMode = "saved"
	}
	var cursor string
	var afterSeq int64
	switch cursorMode {
	case "saved":
		cursor = st.DeskSavedCursor
		afterSeq = st.DeskSavedSeq
	case "stale_stream":
		cursor = "dstream-stale0000000000:1"
		afterSeq = 1
	case "ahead":
		sid := st.DeskLatestStreamID
		if sid == "" {
			sid = st.DeskInitialStreamID
		}
		if sid == "" {
			return nil
		}
		cursor = fmt.Sprintf("%s:99999", sid)
		afterSeq = 99999
	case "seq1":
		sid := st.DeskLatestStreamID
		if sid == "" {
			sid = st.DeskInitialStreamID
		}
		if sid == "" {
			return nil
		}
		cursor = fmt.Sprintf("%s:1", sid)
		afterSeq = 1
	default:
		cursor = st.DeskSavedCursor
		afterSeq = st.DeskSavedSeq
	}
	if cursor == "" {
		return nil // shrink removed snapshot step -> leave unexercised
	}

	// Negative control for SSE reset/gap checks in --mode buggy.
	if in.mode == "buggy" && in.args["sse_buggy"] == "1" {
		st.Exercised = true
		st.DeskSSEResetObserved = false
		st.DeskSSESilentEventDrop = true
		return env.saveState(st)
	}

	expectInputID := in.args["expect_input_id"]
	if expectInputID != "" {
		if _, serr := os.Stat(filepath.Join(deskDaemonDirPath(env), "inputs", expectInputID+".json")); errors.Is(serr, os.ErrNotExist) {
			return nil
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, st.DeskBridgeURL+"/inbox/desk/events?cursor="+url.QueryEscape(cursor), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Last-Event-ID", cursor)
	req.Header.Set("Accept", "text/event-stream")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("GET /inbox/desk/events: %w", err)
	}
	defer resp.Body.Close()

	st.Exercised = true

	if resp.StatusCode == http.StatusGone {
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if rerr != nil {
			return fmt.Errorf("read 410 Gone body from /inbox/desk/events: %w", rerr)
		}
		var rep deskHTTPReply
		if err := json.Unmarshal(body, &rep); err != nil {
			return fmt.Errorf("decode 410 Gone body from /inbox/desk/events: %w (body=%q)", err, strings.TrimSpace(string(body)))
		}
		if !rep.ResetRequired {
			return fmt.Errorf("GET /inbox/desk/events 410 Gone missing reset_required=true (body=%q)", strings.TrimSpace(string(body)))
		}
		if in.mode == "buggy" {
			// Negative control: reproduce pre-fix silent drop when a reset should have fired.
			st.DeskSSEResetObserved = false
			st.DeskSSEResetReason = ""
			st.DeskSSESilentEventDrop = true
			return env.saveState(st)
		}
		st.DeskSSEResetObserved = true
		st.DeskSSEResetReason = rep.ResetReason
		st.DeskSSESilentEventDrop = false
		// Reload snapshot after 410 Gone reset and verify authoritative state.
		if expectInputID != "" {
			cSnap, bSnap, _, eSnap := deskHTTPDo(st, http.MethodGet, "/inbox/desk/snapshot?limit=200", nil, nil, 3*time.Second)
			if eSnap != nil {
				return fmt.Errorf("post-410 GET /inbox/desk/snapshot failed: %w", eSnap)
			}
			if cSnap != http.StatusOK {
				return fmt.Errorf("post-410 GET /inbox/desk/snapshot status=%d body=%q", cSnap, strings.TrimSpace(string(bSnap)))
			}
			var snapRep deskHTTPReply
			if err := json.Unmarshal(bSnap, &snapRep); err != nil || !snapRep.OK || snapRep.Snapshot == nil {
				return fmt.Errorf("post-410 GET /inbox/desk/snapshot invalid body=%q (err=%v)", strings.TrimSpace(string(bSnap)), err)
			}
			found := false
			for _, inp := range snapRep.Snapshot.Inputs {
				if inp.InputID == expectInputID {
					found = true
					break
				}
			}
			if !found {
				st.DeskSSESilentEventDrop = true
			}
		}
		return env.saveState(st)
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("GET /inbox/desk/events unexpected status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	// Parse SSE events until context timeout (stream stays open waiting for live events).
	events, midStreamReset, resetReason := readSSEBlock(resp.Body)
	if midStreamReset {
		if in.mode == "buggy" {
			st.DeskSSEResetObserved = false
			st.DeskSSEResetReason = ""
			st.DeskSSESilentEventDrop = true
			return env.saveState(st)
		}
		st.DeskSSEResetObserved = true
		st.DeskSSEResetReason = resetReason
		st.DeskSSESilentEventDrop = false
		return env.saveState(st)
	}

	// Verify strict contiguous ascending seq with zero gaps and zero duplicates.
	monotonic := true
	prevSeq := afterSeq
	sawExpectedInput := expectInputID == ""
	for _, ev := range events {
		if ev.Seq != prevSeq+1 {
			monotonic = false
		}
		prevSeq = ev.Seq
		if expectInputID != "" && ev.InputID == expectInputID {
			sawExpectedInput = true
		}
	}
	st.DeskSSEMonotonicOK = monotonic
	if len(events) > 0 && monotonic {
		st.DeskSSEReplayOK = true
	}

	// If caller expected a post-crash/post-truncation event (or expected 410 reset)
	// and the server returned 200 OK without delivering it OR sending reset_required,
	// that is a silent dropped-event bug!
	if expectInputID != "" && !sawExpectedInput {
		st.DeskSSESilentEventDrop = true
	}
	if in.args["expect_reset"] == "1" {
		st.DeskSSESilentEventDrop = true
	}
	return env.saveState(st)
}

func readSSEBlock(r io.Reader) (events []deskSSEEventDoc, resetRequired bool, resetReason string) {
	br := bufio.NewReader(r)
	var evType string
	var dataLines []string
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case trimmed == "":
				if len(dataLines) > 0 {
					payload := strings.Join(dataLines, "\n")
					if evType == "reset_required" {
						var rr struct {
							ResetReason string `json:"reset_reason"`
						}
						_ = json.Unmarshal([]byte(payload), &rr)
						return events, true, rr.ResetReason
					}
					var ev deskSSEEventDoc
					if json.Unmarshal([]byte(payload), &ev) == nil && ev.Kind != "" {
						events = append(events, ev)
					}
				}
				evType = ""
				dataLines = nil
			case strings.HasPrefix(trimmed, ":"):
			case strings.HasPrefix(trimmed, "event:"):
				evType = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
			case strings.HasPrefix(trimmed, "data:"):
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(trimmed, "data:")))
			}
		}
		if err != nil {
			return events, false, ""
		}
	}
}

func opDeskReconcile(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	if st.DeskBridgeURL == "" {
		return nil
	}
	inputID := in.key
	if inputID == "" {
		inputID = "web-inp-1"
	}
	decision := in.value
	if decision == "" {
		decision = "verified_handled"
	}

	// Verify uncertain input is surfaced via GET /inbox/desk/inputs?uncertain=1.
	code, body, _, herr := deskHTTPDo(st, http.MethodGet, "/inbox/desk/inputs?uncertain=1", nil, nil, 3*time.Second)
	if herr != nil {
		return herr
	}
	st.Exercised = true
	if code == http.StatusOK {
		var rep deskHTTPReply
		if json.Unmarshal(body, &rep) == nil {
			for _, u := range rep.Inputs {
				if u.InputID == inputID && u.State == "uncertain" {
					st.DeskUncertainSurfaced = true
				}
			}
		}
	}

	// Explicitly reconcile via POST /inbox/desk/reconcile (must never resend to Pi).
	rCode, rBody, _, rErr := deskHTTPDo(st, http.MethodPost, "/inbox/desk/reconcile", map[string]any{
		"input_id": inputID,
		"decision": decision,
		"note":     "reconciled in harness",
	}, nil, 3*time.Second)
	if rErr != nil {
		return rErr
	}
	if rCode == http.StatusOK {
		var rep deskHTTPReply
		if json.Unmarshal(rBody, &rep) == nil && rep.OK && rep.Input != nil && rep.Input.State == "reconciled" {
			st.DeskReconciledOK = true
		}
	}
	// Negative control: in --mode buggy, simulate blind auto-resend of an uncertain input
	// after SIGKILL (+ offline stale-socket checks) or child EPIPE instead of explicit reconcile.
	if in.mode == "buggy" && st.DeskUncertainSurfaced && st.DeskReconciledOK && ((st.DeskKilledOnce && st.DeskKillFaultArmed && st.DeskOfflineStatusOK && st.DeskOfflineSubmit503 && st.DeskStaleSocketRecovered) || (st.DeskEPIPEHandled && st.DeskEPIPEFaultArmed)) {
		st.SimulatedExtraDeliveries[inputID]++
		st.DeskReconciledOK = false
		if st.DeskEPIPEHandled {
			st.DeskEPIPEHandled = false
		}
	}
	return env.saveState(st)
}

func opDeskKill(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	if st.DeskDaemonPID <= 0 {
		return nil
	}

	// Send real OS SIGKILL to desk daemon supervisor, leaving stale desk-daemon.sock + .token.
	_ = syscall.Kill(st.DeskDaemonPID, syscall.SIGKILL)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !sameProcAlive(st.DeskDaemonPID, st.DeskDaemonStart) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	st.Exercised = true
	st.DeskKilledOnce = true

	// Release hold_eof and wait for child pi to finish exiting so restart can cleanly acquire ownership.
	_ = os.WriteFile(filepath.Join(env.faultsDir, "release_eof"), []byte("go"), 0o600)
	_ = os.WriteFile(filepath.Join(env.faultsDir, "release-turn"), []byte("go"), 0o600)
	if in.args["wait_pi_exit"] != "0" {
		piDeadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(piDeadline) {
			if st.DeskChildPID <= 0 || !sameProcAlive(st.DeskChildPID, st.DeskChildStart) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Verify offline HTTP degradation while stale desk-daemon.sock is still present.
	if in.args["verify_offline"] == "1" && st.DeskBridgeURL != "" {
		c1, b1, _, e1 := deskHTTPDo(st, http.MethodGet, "/inbox/desk/status", nil, nil, 2*time.Second)
		if e1 == nil && c1 == http.StatusOK {
			var r1 deskHTTPReply
			if json.Unmarshal(b1, &r1) == nil && r1.OK && r1.Status != nil && !r1.Status.Alive && r1.Status.Stale {
				st.DeskOfflineStatusOK = true
			}
		}
		c2, _, _, e2 := deskHTTPDo(st, http.MethodPost, "/inbox/desk/messages", map[string]any{
			"input_id":  "web-offline-probe",
			"client_id": "deeprel-web-1",
			"text":      "should be 503",
		}, nil, 2*time.Second)
		if e2 == nil && c2 == http.StatusServiceUnavailable {
			st.DeskOfflineSubmit503 = true
		}
	}

	killArmed := failpointArmed("kill_desk_daemon")
	if killArmed {
		st.DeskKillFaultArmed = true
	}
	if err := env.saveState(st); err != nil {
		return err
	}
	if killArmed {
		_ = hitFailpoint("kill_desk_daemon")
	}
	return nil
}

func opDeskEPIPE(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	if st.DeskBridgeURL == "" || st.DeskDaemonPID <= 0 {
		return nil
	}
	inputID := in.key
	if inputID == "" {
		inputID = "web-epipe-1"
	}
	text := in.value
	if text == "" {
		text = "CLOSE_STDOUT_MID_TURN"
	}

	// Fire real OS EPIPE on DEEPREL_BROKEN_PIPE_FD when closed_pipe fault is armed.
	if failpointArmed("desk_epipe_pipe") {
		st.DeskEPIPEFaultArmed = true
		_ = hitFailpoint("desk_epipe_pipe")
	}

	code, _, _, herr := deskHTTPDo(st, http.MethodPost, "/inbox/desk/messages", map[string]any{
		"input_id":  inputID,
		"client_id": "deeprel-web-1",
		"text":      text,
	}, nil, 4*time.Second)
	if herr != nil {
		return herr
	}
	if code != http.StatusAccepted && code != http.StatusOK {
		return fmt.Errorf("desk_epipe submit = %d", code)
	}

	// Wait for desk daemon to detect child stdout EOF/partial record and exit with phase=failed.
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if !sameProcAlive(st.DeskDaemonPID, st.DeskDaemonStart) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	st.Exercised = true
	metaRaw, mErr := os.ReadFile(filepath.Join(deskDaemonDirPath(env), "daemon.json"))
	inpRaw, iErr := os.ReadFile(filepath.Join(deskDaemonDirPath(env), "inputs", inputID+".json"))
	if mErr == nil && iErr == nil {
		var meta struct {
			Phase string `json:"phase"`
		}
		var inp deskInputDoc
		if json.Unmarshal(metaRaw, &meta) == nil && json.Unmarshal(inpRaw, &inp) == nil {
			if meta.Phase == "failed" && inp.State == "uncertain" {
				st.DeskEPIPEHandled = true
			}
		}
	}
	return env.saveState(st)
}

func opDeskPlantStaleSocket(env *sandboxEnv, in stepInput) error {
	if err := env.ensureLayout(); err != nil {
		return err
	}
	st, err := env.loadState()
	if err != nil {
		return err
	}
	sockPath := deskDaemonSockPath(env)
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		return err
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return err
	}
	ul := ln.(*net.UnixListener)
	ul.SetUnlinkOnClose(false)
	_ = ul.Close()
	if err := writeAtomicFile(sockPath+".token", []byte("stale-token\n"), 0o600); err != nil {
		return err
	}
	st.Exercised = true
	st.DeskPlantedStaleSocket = true
	return env.saveState(st)
}

func opDeskStop(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	if st.DeskDaemonPID <= 0 {
		return nil
	}
	_ = os.WriteFile(filepath.Join(env.faultsDir, "release-turn"), []byte("go"), 0o600)
	_ = os.WriteFile(filepath.Join(env.faultsDir, "release_eof"), []byte("go"), 0o600)
	if out, serr := runQMCommand(env, 5*time.Second, "desk", "daemon", "stop", "--wait", "4s"); serr != nil {
		if sameProcAlive(st.DeskDaemonPID, st.DeskDaemonStart) {
			return fmt.Errorf("quartermaster desk daemon stop failed: %w: %s", serr, strings.TrimSpace(string(out)))
		}
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !sameProcAlive(st.DeskDaemonPID, st.DeskDaemonStart) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func opDeskCheckTornStore(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	target := in.args["target"]
	if target == "" {
		target = "daemon_meta"
	}
	st.Exercised = true
	switch target {
	case "daemon_meta":
		_, refused, timedOut, _ := runQMCommandProbe(env, 4*time.Second, "desk", "daemon", "serve-desk")
		st.DeskTornMetaRefused = refused && !timedOut
		if in.mode == "buggy" {
			st.DeskTornMetaRefused = false
		}
	case "input":
		_, refused, timedOut, _ := runQMCommandProbe(env, 4*time.Second, "desk", "daemon", "serve-desk")
		st.DeskTornInputRefused = refused && !timedOut
		if in.mode == "buggy" {
			st.DeskTornInputRefused = false
		}
	}
	return env.saveState(st)
}

func opDeskCheckTranscript(env *sandboxEnv, in stepInput) error {
	st, err := env.loadState()
	if err != nil {
		return err
	}
	path := filepath.Join(deskDaemonDirPath(env), "events.jsonl")
	raw, rerr := os.ReadFile(path)
	if errors.Is(rerr, os.ErrNotExist) {
		return nil
	}
	if rerr != nil {
		return rerr
	}
	if st.DeskStartCount < 2 {
		return nil
	}
	st.Exercised = true
	st.DeskTranscriptChecked = true
	valid := true
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 4096), 4<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if !json.Valid(line) {
			valid = false
			st.StateCorrupted = true
			st.CorruptReason = "corrupt JSONL record in desk/daemon/events.jsonl"
			break
		}
	}
	st.DeskTranscriptValid = valid
	return env.saveState(st)
}
