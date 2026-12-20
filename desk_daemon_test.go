package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestDeskDaemonFakePi is a test helper subprocess re-executed with
// QM_DESK_DAEMON_FAKE_PI=1 to play headless `pi --mode rpc` deterministically
// without a live model or network.
func TestDeskDaemonFakePi(t *testing.T) {
	if os.Getenv("QM_DESK_DAEMON_FAKE_PI") != "1" {
		return
	}
	code := runFakeDeskDaemonPi()
	removeChildTestHome()
	os.Exit(code)
}

func runFakeDeskDaemonPi() int {
	args := os.Args
	if i := slices.Index(args, "--"); i >= 0 {
		args = args[i+1:]
	}
	arg := func(key string) string {
		for i, a := range args {
			if a == key && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	var logMu sync.Mutex
	logRec := func(v any) {
		path := os.Getenv("QM_DESK_FAKE_PI_LOG")
		if path == "" {
			return
		}
		b, _ := json.Marshal(v)
		logMu.Lock()
		defer logMu.Unlock()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		_, _ = f.Write(append(b, '\n'))
		_ = f.Close()
	}
	logRec(map[string]any{
		"event": "start",
		"argv":  args,
		"pid":   os.Getpid(),
		"layer": os.Getenv(layerEnv),
		"lane":  os.Getenv(deskLaneEnv),
		"fixed": fakeDeskFixedPrompt(args),
	})
	if f := os.Getenv("QM_DESK_FAKE_PI_FAIL_FRESH"); f != "" && arg("--session") == "" {
		if _, err := os.Stat(f); err == nil {
			os.Exit(3) // a fresh session fails to start; resuming one works
		}
	}

	session := arg("--session")
	if session == "" {
		session = filepath.Join(arg("--session-dir"), fmt.Sprintf("desk-session-%d-%d.jsonl", os.Getpid(), time.Now().UnixNano()))
	}
	sessionID := fmt.Sprintf("desk-fake-%d-%d", os.Getpid(), time.Now().UnixNano()%100000)
	if b, err := os.ReadFile(session); err == nil {
		var header struct{ ID string }
		if json.Unmarshal([]byte(strings.SplitN(string(b), "\n", 2)[0]), &header) == nil && header.ID != "" {
			sessionID = header.ID
		}
	} else {
		h, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": sessionID})
		_ = os.WriteFile(session, append(h, '\n'), 0o600)
	}
	persist := func(msg string) {
		b, _ := json.Marshal(map[string]any{
			"type": "message",
			"message": map[string]any{
				"role":    "user",
				"content": []map[string]string{{"type": "text", "text": msg}},
			},
		})
		f, err := os.OpenFile(session, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		_, _ = f.Write(append(b, '\n'))
		_ = f.Sync()
		_ = f.Close()
	}

	var outMu sync.Mutex
	emit := func(v any) {
		b, _ := json.Marshal(v)
		outMu.Lock()
		defer outMu.Unlock()
		_, _ = os.Stdout.Write(append(b, '\n'))
	}
	respond := func(id, command string, data any) {
		emit(map[string]any{"type": "response", "id": id, "command": command, "success": true, "data": data})
	}
	respondErr := func(id, command, errMsg string) {
		emit(map[string]any{"type": "response", "id": id, "command": command, "success": false, "error": errMsg})
	}

	var mu sync.Mutex
	streaming, aborted := false, false
	var steering []string
	queueUpdate := func() {
		mu.Lock()
		q := append([]string{}, steering...)
		mu.Unlock()
		emit(map[string]any{"type": "queue_update", "steering": q, "followUp": []string{}})
	}
	dialogCh := make(chan map[string]any, 4)
	var runs sync.WaitGroup

	runTurn := func(msg string) {
		defer runs.Done()
		persist(msg)
		emit(map[string]any{"type": "agent_start"})
		if f := os.Getenv("QM_DESK_FAKE_PI_IN_TURN"); f != "" {
			_ = os.WriteFile(f, []byte("1"), 0o600)
		}
		if strings.Contains(msg, "CRASH-MID-TURN") {
			emit(map[string]any{
				"type":                  "message_update",
				"assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "partial before crash"},
			})
			os.Exit(9)
		}
		if strings.Contains(msg, "SPEND-LIMIT-RETRIES") {
			// The shape of 2026-12-20: pi retried a spend limit three times,
			// starting the agent again per attempt and settling only at the
			// end, with the limit in both the content and the error message.
			limit := "You've hit your individual spend limit · run /usage-credits to raise it"
			for attempt := 0; attempt <= 3; attempt++ {
				if attempt > 0 {
					emit(map[string]any{"type": "agent_start"})
				}
				emit(map[string]any{
					"type":                  "message_update",
					"assistantMessageEvent": map[string]any{"type": "text_delta", "delta": limit},
				})
				emit(map[string]any{
					"type": "message_end",
					"message": map[string]any{
						"role": "assistant", "provider": "fake-provider", "model": "fake-model",
						"stopReason": "error", "errorMessage": "Internal error: " + limit,
						"content": []map[string]string{{"type": "text", "text": limit}},
					},
				})
				emit(map[string]any{"type": "agent_end"})
				if attempt < 3 {
					emit(map[string]any{"type": "auto_retry_start", "attempt": attempt + 1, "maxAttempts": 3, "delayMs": 2000, "errorMessage": "Internal error: " + limit})
				}
			}
			emit(map[string]any{"type": "auto_retry_end", "attempt": 3, "success": false, "finalError": "Internal error: " + limit})
			mu.Lock()
			streaming = false
			mu.Unlock()
			emit(map[string]any{"type": "agent_settled", "aborted": false})
			return
		}
		if strings.Contains(msg, "HOLD") {
			holdFile := os.Getenv("QM_DESK_FAKE_PI_HOLD")
			for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
				mu.Lock()
				stop := aborted
				mu.Unlock()
				if stop {
					break
				}
				if holdFile != "" {
					if _, err := os.Stat(holdFile); err == nil {
						break
					}
				}
			}
		}
		if strings.Contains(msg, "DIALOG") {
			emit(map[string]any{
				"type":   "extension_ui_request",
				"id":     "dlg-ui-1",
				"method": "confirm",
				"title":  "Confirm external action?",
			})
			select {
			case resp := <-dialogCh:
				logRec(map[string]any{"event": "dialog_response", "response": resp})
			case <-time.After(5 * time.Second):
			}
		}
		emit(map[string]any{
			"type":                  "message_update",
			"assistantMessageEvent": map[string]any{"type": "thinking_delta", "delta": "checking state"},
		})
		emit(map[string]any{
			"type":       "tool_execution_start",
			"toolCallId": "call-1",
			"toolName":   "bash",
			"args":       map[string]any{"command": "echo status"},
		})
		emit(map[string]any{
			"type":       "tool_execution_update",
			"toolCallId": "call-1",
			"toolName":   "bash",
			"partialResult": map[string]any{
				"content": []map[string]string{{"type": "text", "text": "working"}},
			},
		})
		toolOut := "ok"
		last := msg
		if i := strings.LastIndex(msg, "\n\n"); i >= 0 {
			last = msg[i+2:] // the operator's message, after any header
		}
		if rest, ok := strings.CutPrefix(last, "DELEGATE "); ok {
			// What `desk ask` prints without --wait (coordinatorAskCmd).
			id, _, _ := strings.Cut(rest, " ")
			toolOut = "delegated " + id + " to quartermaster-exec; follow it with `quartermaster desk status`"
		}
		emit(map[string]any{
			"type":       "tool_execution_end",
			"toolCallId": "call-1",
			"toolName":   "bash",
			"isError":    false,
			"result": map[string]any{
				"content": []map[string]string{{"type": "text", "text": toolOut}},
			},
		})

		// Like pi, deliver queued steers before the next model call, unless
		// the fixture strands them for the daemon to take back.
		for os.Getenv("QM_DESK_FAKE_PI_STRAND_STEER") != "1" {
			mu.Lock()
			if len(steering) == 0 {
				mu.Unlock()
				break
			}
			next := steering[0]
			steering = steering[1:]
			mu.Unlock()
			persist(next)
			queueUpdate()
			msg += "\n+ " + next
		}
		echo := msg
		if strings.HasPrefix(msg, deskDaemonCarryTag) || strings.HasPrefix(msg, deskDaemonLanesTag) {
			if i := strings.LastIndex(msg, "\n\n"); i >= 0 {
				echo = msg[i+2:] // the operator's new message, not the carry
			}
		}
		reply := "reply: " + strings.TrimSpace(echo)
		if strings.Contains(msg, "SECRET") {
			reply = "token Bearer topsecretvalue123456"
		}
		if strings.HasSuffix(msg, "\n\nenable it") {
			// Each fake pi process knows only its own session, so the
			// follow-up resolves only from exchanges carried into it.
			reply = "cannot tell what to enable"
			if i := strings.LastIndex(msg, "\n[operator "); i >= 0 {
				rest := msg[i+1:]
				if _, after, ok := strings.Cut(rest, "]\n"); ok {
					subject, _, _ := strings.Cut(after, "\n")
					reply = "enabling: " + subject
				}
			}
		}
		emit(map[string]any{
			"type":                  "message_update",
			"assistantMessageEvent": map[string]any{"type": "text_delta", "delta": reply},
		})
		emit(map[string]any{
			"type": "message_end",
			"message": map[string]any{
				"role":       "assistant",
				"provider":   "fake-provider",
				"model":      "fake-model",
				"stopReason": "stop",
				"content":    []map[string]string{{"type": "text", "text": reply}},
			},
		})
		emit(map[string]any{"type": "agent_end"})
		mu.Lock()
		streaming = false
		mu.Unlock()
		emit(map[string]any{"type": "agent_settled", "aborted": false})
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	for sc.Scan() {
		var req map[string]any
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		logRec(req)
		typ, _ := req["type"].(string)
		id, _ := req["id"].(string)
		msg, _ := req["message"].(string)
		switch typ {
		case "steer":
			mu.Lock()
			steering = append(steering, msg)
			mu.Unlock()
			queueUpdate()
			respond(id, typ, map[string]any{"disposition": "queued"})
		case "clear_queue":
			mu.Lock()
			cleared := steering
			steering = nil
			mu.Unlock()
			queueUpdate()
			respond(id, typ, map[string]any{"steering": cleared, "followUp": []string{}})
		case "abort":
			mu.Lock()
			aborted = true
			mu.Unlock()
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
				mu.Lock()
				idle := !streaming
				mu.Unlock()
				if idle {
					break
				}
			}
			mu.Lock()
			aborted = false
			mu.Unlock()
			respond(id, typ, nil)
		case "get_session_stats":
			var tokens any
			if v := os.Getenv("QM_DESK_FAKE_PI_TOKENS"); v != "" {
				tokens = json.Number(v)
			}
			respond(id, typ, map[string]any{"sessionId": sessionID, "sessionFile": session, "contextUsage": map[string]any{"tokens": tokens, "contextWindow": 872000}})
		case "compact":
			emit(map[string]any{"type": "compaction_start", "reason": "manual"})
			respond(id, typ, map[string]any{"summary": "fixture summary", "estimatedTokensAfter": 20000})
			emit(map[string]any{"type": "compaction_end", "reason": "manual", "aborted": false, "willRetry": false})
		case "get_state":
			mu.Lock()
			busy := streaming
			mu.Unlock()
			pending := 0
			if p := os.Getenv("QM_DESK_FAKE_PI_PENDING"); p != "" {
				if _, err := os.Stat(p); err == nil {
					pending = 1
				}
			}
			respond(id, typ, map[string]any{
				"sessionId":           sessionID,
				"sessionFile":         session,
				"isStreaming":         busy,
				"isCompacting":        false,
				"pendingMessageCount": pending,
			})
		case "prompt":
			if strings.Contains(msg, "CRASH-BEFORE") {
				os.Exit(9)
			}
			if strings.Contains(msg, "REJECT") {
				respondErr(id, typ, "provider rejected")
				continue
			}
			mu.Lock()
			streaming = true
			mu.Unlock()
			respond(id, typ, map[string]any{"disposition": "started"})
			runs.Add(1)
			go runTurn(msg)
		case "extension_ui_response":
			select {
			case dialogCh <- req:
			default:
			}
		}
	}
	if os.Getenv("QM_DESK_FAKE_PI_EOF_EXIT") == "1" {
		os.Exit(0) // a pi that exits at EOF without finishing its turn
	}
	runs.Wait()
	if d, err := time.ParseDuration(os.Getenv("QM_DESK_FAKE_PI_EXIT_DELAY")); err == nil {
		time.Sleep(d) // a pi slow to exit after EOF keeps a rotation open
	}
	return 0
}

// fakeDeskFixedPrompt is what a real pi builds its system prompt and tool
// definitions from: its arguments other than the session selection, its
// working directory, and the AGENTS.md there.
func fakeDeskFixedPrompt(args []string) string {
	var kept []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--session" || args[i] == "--session-dir" {
			i++
			continue
		}
		kept = append(kept, args[i])
	}
	cwd, _ := os.Getwd()
	guide, _ := os.ReadFile(filepath.Join(cwd, "AGENTS.md"))
	return strings.Join(kept, " ") + "\ncwd=" + cwd + "\n" + string(guide)
}

type fakeDeskDaemonEnv struct {
	stateDir    string
	logPath     string
	holdPath    string
	inTurnPath  string
	pendingPath string
}

func newFakeDeskDaemonEnv(t *testing.T) fakeDeskDaemonEnv {
	t.Helper()
	// Keep temp root short so Unix socket paths stay well within sun_path's 108-byte limit.
	root, err := os.MkdirTemp("", "qd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	state := filepath.Join(root, "s")
	cfgDir := filepath.Join(root, "c")
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	return fakeDeskDaemonEnv{
		stateDir:    state,
		logPath:     filepath.Join(root, "fake-pi.jsonl"),
		holdPath:    filepath.Join(root, "release-hold"),
		inTurnPath:  filepath.Join(root, "in-turn"),
		pendingPath: filepath.Join(root, "pending"),
	}
}

func (e fakeDeskDaemonEnv) options(extraEnv ...string) deskDaemonOptions {
	bin, err := os.Executable()
	if err != nil {
		panic(err)
	}
	env := append(withoutLayerEnv(os.Environ()),
		"QM_DESK_DAEMON_FAKE_PI=1",
		"QM_DESK_FAKE_PI_LOG="+e.logPath,
		"QM_DESK_FAKE_PI_HOLD="+e.holdPath,
		"QM_DESK_FAKE_PI_IN_TURN="+e.inTurnPath,
		"QM_DESK_FAKE_PI_PENDING="+e.pendingPath,
		"QUARTERMASTER_STATE_DIR="+e.stateDir,
		layerEnv+"="+layerDesk,
	)
	env = append(env, extraEnv...)
	return deskDaemonOptions{
		Command:         []string{bin, "-test.run=^TestDeskDaemonFakePi$", "--"},
		Env:             env,
		Dir:             e.stateDir,
		StartTimeout:    10 * time.Second,
		HeartbeatPeriod: 100 * time.Millisecond,
	}
}

func (e fakeDeskDaemonEnv) readLog(t *testing.T) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(e.logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err == nil {
			out = append(out, m)
		}
	}
	return out
}

func (e fakeDeskDaemonEnv) promptMessages(t *testing.T) []string {
	t.Helper()
	var msgs []string
	for _, rec := range e.readLog(t) {
		if rec["type"] == "prompt" {
			if m, ok := rec["message"].(string); ok {
				msgs = append(msgs, m)
			}
		}
	}
	return msgs
}

func startTestDeskDaemon(t *testing.T, opts deskDaemonOptions) (*DeskDaemonClient, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveDeskDaemon(ctx, opts)
	}()

	var client *DeskDaemonClient
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-errCh:
			cancel()
			t.Fatalf("desk daemon exited early: %v", err)
		default:
		}
		if c, ok := DialDeskDaemon(); ok {
			if st, err := c.Status(context.Background()); err == nil && st.Alive && st.Phase == deskDaemonPhaseIdle {
				client = c
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if client == nil {
		cancel()
		t.Fatal("timed out waiting for test desk daemon")
	}
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			if c, ok := DialDeskDaemon(); ok {
				_ = c.Stop(context.Background())
			}
			cancel()
			select {
			case <-errCh:
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for desk daemon shutdown")
			}
		})
	}
	t.Cleanup(stop)
	return client, stop
}

func waitDeskCondition(t *testing.T, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestDeskDaemonLeaseFencingAndLayer2Isolation(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, stop := startTestDeskDaemon(t, env.options())

	st, err := client.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Alive || st.Phase != deskDaemonPhaseIdle || st.StreamID == "" || st.SessionID == "" {
		t.Fatalf("unexpected status: %+v", st)
	}

	// Verify 0600 permissions on private artifacts.
	for _, p := range []string{
		deskDaemonSocket(),
		deskDaemonSocket() + ".token",
		deskDaemonUIEventsPath(),
		deskDaemonLeasePath(),
	} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s mode = %04o, want 0600", p, perm)
		}
	}

	// Exclusive lease blocks a second desk daemon supervisor.
	err = serveDeskDaemon(context.Background(), env.options())
	if !errors.Is(err, errDeskDaemonRunning) {
		t.Fatalf("second supervisor err = %v, want errDeskDaemonRunning", err)
	}

	// Submit one turn and verify zero cross-contamination with Layer 2.
	rec, deduped, err := client.Submit(context.Background(), DeskSubmitInput{
		InputID:  "inp-isolation-1",
		ClientID: "web-1",
		Text:     "hello desk",
	})
	if err != nil || deduped || rec.State != DeskInputAdmitted {
		t.Fatalf("submit = (%+v, %v, %v)", rec, deduped, err)
	}
	waitDeskCondition(t, "input completed", func() bool {
		ins, err := client.Inputs(context.Background(), "inp-isolation-1")
		return err == nil && len(ins) == 1 && ins[0].State == DeskInputCompleted
	})

	// Layer 2 paths must never be created or touched by the desk daemon.
	for _, l2Path := range []string{
		coordinatorExecMetaPath(),
		coordinatorExecDir(),
		coordinatorExecSocket(),
		coordinatorExecSocket() + ".token",
	} {
		if _, err := os.Stat(l2Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("desk daemon touched Layer 2 path %s (err=%v)", l2Path, err)
		}
	}
	// Verify child ran strictly under QUARTERMASTER_LAYER=desk.
	logs := env.readLog(t)
	if len(logs) == 0 || logs[0]["layer"] != layerDesk {
		t.Fatalf("desk child layer = %v, want %q", logs, layerDesk)
	}

	// Verify deskDaemonEnv never passes QUARTERMASTER_LAYER=exec or legacy exec.
	t.Setenv(layerEnv, layerExec)
	t.Setenv(layerEnvLegacy, layerExec)
	dEnv := deskDaemonEnv(defaultConfig())
	for _, kv := range dEnv {
		if kv == layerEnv+"="+layerExec || strings.HasPrefix(kv, layerEnvLegacy+"=") {
			t.Fatalf("deskDaemonEnv leaked Layer 2 identity: %q", kv)
		}
	}
	if !slices.Contains(dEnv, layerEnv+"="+layerDesk) {
		t.Fatalf("deskDaemonEnv missing %s=%s", layerEnv, layerDesk)
	}

	stop()

	// PID/start-time fencing: a metadata record naming an alive child process
	// refuses startup even after the lease is released.
	meta, err := loadDeskDaemonMeta()
	if err != nil {
		t.Fatal(err)
	}
	meta.ChildPID = os.Getpid()
	meta.ChildStart = processStartTime(os.Getpid())
	if err := saveDeskDaemonMeta(meta); err != nil {
		t.Fatal(err)
	}
	err = serveDeskDaemon(context.Background(), env.options())
	if !errors.Is(err, errDeskDaemonRunning) {
		t.Fatalf("PID fencing err = %v, want errDeskDaemonRunning", err)
	}
}

func TestDeskDaemonIdempotentInputAdmissionAndConflict(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())

	in := DeskSubmitInput{InputID: "inp-idem-1", ClientID: "tui-1", Text: "check deployments"}
	rec1, deduped1, err := client.Submit(context.Background(), in)
	if err != nil || deduped1 {
		t.Fatalf("first submit = (%+v, %v, %v)", rec1, deduped1, err)
	}
	if rec1.PayloadSHA256 != deskInputPayloadHash(in.Text) {
		t.Fatalf("hash = %q, want %q", rec1.PayloadSHA256, deskInputPayloadHash(in.Text))
	}
	// Verify durable 0600 file exists immediately on admission.
	fi, err := os.Stat(deskDaemonInputPath(in.InputID))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("input file stat = (%v, %v), want 0600", fi, err)
	}

	waitDeskCondition(t, "input completed", func() bool {
		ins, err := client.Inputs(context.Background(), in.InputID)
		return err == nil && len(ins) == 1 && ins[0].State == DeskInputCompleted
	})

	// Equal (input_id, payload_sha256) retry returns existing durable receipt
	// and NEVER re-submits to Pi.
	rec2, deduped2, err := client.Submit(context.Background(), in)
	if err != nil || !deduped2 || rec2.State != DeskInputCompleted || rec2.PayloadSHA256 != rec1.PayloadSHA256 {
		t.Fatalf("equal retry = (%+v, %v, %v)", rec2, deduped2, err)
	}

	// Conflicting payload on the same input_id is rejected with 409 conflict.
	_, _, err = client.Submit(context.Background(), DeskSubmitInput{
		InputID:  in.InputID,
		ClientID: "tui-1",
		Text:     "different payload",
	})
	var de *DeskDaemonError
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeConflict || de.HTTPStatus() != 409 {
		t.Fatalf("conflict err = %v, want conflict (409)", err)
	}

	// Empty / whitespace drafts are rejected (clients own unsent drafts).
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: "inp-empty", Text: "   "}); err == nil {
		t.Fatal("expected error for empty input text")
	}

	// Fake Pi must have received exactly ONE prompt.
	prompts := env.promptMessages(t)
	if len(prompts) != 1 {
		t.Fatalf("fake pi prompts = %d (%q), want exactly 1", len(prompts), prompts)
	}
}

func TestDeskDaemonMidTurnCrashMarksUncertainAndNeverResends(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveDeskDaemon(ctx, env.options())
	}()

	var client *DeskDaemonClient
	waitDeskCondition(t, "daemon up", func() bool {
		if c, ok := DialDeskDaemon(); ok {
			if st, err := c.Status(context.Background()); err == nil && st.Alive {
				client = c
				return true
			}
		}
		return false
	})

	// Submit an input that triggers a mid-turn Pi crash after prompt acceptance.
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{
		InputID:  "inp-crash-mid",
		ClientID: "web-1",
		Text:     "CRASH-MID-TURN deploy check",
	}); err != nil {
		t.Fatal(err)
	}

	// Supervisor exits with error when Pi dies mid-turn.
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected supervisor error after unexpected Pi exit")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for crashed daemon exit")
	}

	// Offline inspection immediately shows the input held as uncertain.
	offlineSnap, err := LoadDeskDaemonSnapshotOffline(100)
	if err != nil {
		t.Fatal(err)
	}
	if len(offlineSnap.UncertainInputs) != 1 || offlineSnap.UncertainInputs[0].InputID != "inp-crash-mid" {
		t.Fatalf("offline uncertain = %+v", offlineSnap.UncertainInputs)
	}
	if !offlineSnap.UncertainInputs[0].SessionConfirmed {
		t.Fatalf("expected session_confirmed diagnostic evidence on mid-turn crash: %+v", offlineSnap.UncertainInputs[0])
	}

	// Also seed a crash-before-finish inflight input (simulating SIGKILL of supervisor).
	if err := saveDeskInput(DeskInputRecord{
		InputID:       "inp-sigkill-inflight",
		Text:          "never auto replay this",
		PayloadSHA256: deskInputPayloadHash("never auto replay this"),
		State:         DeskInputInFlight,
		AdmittedAt:    time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	promptsBeforeRestart := len(env.promptMessages(t))
	if promptsBeforeRestart != 1 {
		t.Fatalf("prompts before restart = %d, want 1", promptsBeforeRestart)
	}

	// Restart daemon: BOTH crashed inputs must be uncertain and NEVER re-sent.
	client2, _ := startTestDeskDaemon(t, env.options())
	waitDeskCondition(t, "uncertain count 2", func() bool {
		st, err := client2.Status(context.Background())
		return err == nil && st.UncertainInputs == 2
	})

	// Give deliverer a moment and prove zero automatic replays occurred.
	time.Sleep(150 * time.Millisecond)
	if got := len(env.promptMessages(t)); got != promptsBeforeRestart {
		t.Fatalf("daemon auto-resent uncertain input: prompts=%d, want %d", got, promptsBeforeRestart)
	}

	// Retrying the same input_id returns uncertain status without resending.
	rec, deduped, err := client2.Submit(context.Background(), DeskSubmitInput{
		InputID: "inp-crash-mid",
		Text:    "CRASH-MID-TURN deploy check",
	})
	if err != nil || !deduped || rec.State != DeskInputUncertain {
		t.Fatalf("retry uncertain = (%+v, %v, %v)", rec, deduped, err)
	}
	if got := len(env.promptMessages(t)); got != promptsBeforeRestart {
		t.Fatalf("retry of uncertain input sent to Pi: prompts=%d", got)
	}

	// Explicit reconciliation marks uncertain -> reconciled without re-sending.
	reconciled, err := client2.Reconcile(context.Background(), "inp-crash-mid", "verified_not_needed", "checked session")
	if err != nil || reconciled.State != DeskInputReconciled {
		t.Fatalf("reconcile = (%+v, %v)", reconciled, err)
	}
	if got := len(env.promptMessages(t)); got != promptsBeforeRestart {
		t.Fatalf("reconcile sent prompt to Pi: prompts=%d", got)
	}
}

func TestDeskDaemonSettledRotationPreservesUITimelineAndRefusesUnsettled(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())

	st0, err := client.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// Submit a turn that holds mid-turn so we can prove rotation refuses while active.
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{
		InputID: "inp-hold-1",
		Text:    "HOLD work in progress",
	}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "fake pi entered turn", func() bool {
		_, err := os.Stat(env.inTurnPath)
		return err == nil
	})

	// Rotation mid-turn MUST be refused with unsettled (409).
	_, err = client.Rotate(context.Background(), st0.Generation, true, "mid-turn")
	var de *DeskDaemonError
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeUnsettled || de.HTTPStatus() != 409 {
		t.Fatalf("mid-turn rotate err = %v, want unsettled (409)", err)
	}

	// Release hold and wait until turn settles.
	if err := os.WriteFile(env.holdPath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "turn settled", func() bool {
		st, err := client.Status(context.Background())
		return err == nil && !st.Busy && st.Phase == deskDaemonPhaseIdle && st.ActiveInput == "" && st.PendingInputs == 0
	})

	// If Pi reports pendingMessageCount > 0 in get_state, rotation MUST refuse.
	if err := os.WriteFile(env.pendingPath, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = client.Rotate(context.Background(), st0.Generation, true, "pending-pi")
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeUnsettled {
		t.Fatalf("pending get_state rotate err = %v, want unsettled", err)
	}
	_ = os.Remove(env.pendingPath)

	snapBefore, err := client.Snapshot(context.Background(), 200)
	if err != nil {
		t.Fatal(err)
	}

	// Now settled: rotate to a fresh model session while preserving UI stream.
	if _, err := client.Rotate(context.Background(), st0.Generation, true, "context_clear"); err != nil {
		t.Fatalf("settled rotate failed: %v", err)
	}
	var stAfter DeskDaemonStatus
	waitDeskCondition(t, "rotation ready", func() bool {
		st, err := client.Status(context.Background())
		if err != nil {
			return false
		}
		if st.Alive && st.Phase == deskDaemonPhaseIdle && st.Rotation != nil && st.Rotation.Result == "ready" {
			stAfter = st
			return true
		}
		return false
	})

	if stAfter.SessionID == st0.SessionID || stAfter.SessionFile == st0.SessionFile {
		t.Fatalf("session did not rotate: before=(%s,%s) after=(%s,%s)", st0.SessionID, st0.SessionFile, stAfter.SessionID, stAfter.SessionFile)
	}
	if stAfter.StreamID != snapBefore.StreamID {
		t.Fatalf("stream_id changed across rotation: before=%s after=%s", snapBefore.StreamID, stAfter.StreamID)
	}
	if stAfter.LastSeq <= snapBefore.LastSeq {
		t.Fatalf("expected monotonic seq advance after rotation: before=%d after=%d", snapBefore.LastSeq, stAfter.LastSeq)
	}

	// Cursor resume from before rotation sees the session_rotated marker with zero loss.
	page, err := client.Events(context.Background(), snapBefore.StreamID, snapBefore.LastSeq, 50)
	if err != nil {
		t.Fatal(err)
	}
	foundRotated := false
	for _, ev := range page.Events {
		if ev.Kind == DeskUIEventSessionRotated && ev.OldSessionID == st0.SessionID && ev.NewSessionID == stAfter.SessionID {
			foundRotated = true
		}
	}
	if !foundRotated {
		t.Fatalf("missing session_rotated event after rotation: %+v", page.Events)
	}

	// Submitting after rotation works on the new model session and keeps timeline monotonic.
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: "inp-post-rotate", Text: "after rotate"}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "post-rotate input completed", func() bool {
		ins, err := client.Inputs(context.Background(), "inp-post-rotate")
		return err == nil && len(ins) == 1 && ins[0].State == DeskInputCompleted && ins[0].SessionID == stAfter.SessionID
	})
}

func TestDeskDaemonModelFreeWakeupsAndAckFilteredHandoff(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	opts := env.options()
	opts.ListenDeskInbox = true
	client, _ := startTestDeskDaemon(t, opts)

	// Create one completed delegation + one pending decision_needed with private fields
	// (options, tap links, goal/command body) that must NEVER leak into handoff refs.
	doneDlg, err := CreateDelegation(DelegationRequest{Goal: "secret command body do not copy", Task: "task-1"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	doneDlg, err = ReplyDelegation(doneDlg.ID, DelegationReply{State: DelegationDone, By: "coordinator", Summary: "private summary text"}, t0, nil)
	if err != nil {
		t.Fatal(err)
	}
	evDone, _, err := emitDeskDelegationEvent(doneDlg, t0.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	evDec, _, err := storeDeskEvent(DeskEvent{
		Kind:       DeskDecisionNeeded,
		Task:       "task-2",
		Question:   "Apply the production plan? quartermaster answer task-2 1",
		ExpectHash: "deadbeef",
		Options:    []InboxQuestionOption{{N: 1, Label: "Approve"}},
		TapLinks:   []DeskTapLink{{Option: 1, Label: "Approve", URL: "https://tap.example/secret-nonce"}},
		At:         t0.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}

	through := deskStamp(evDec.At.UnixNano())
	// Test model-free wake via opt-in desk-inbox.sock compatibility channel.
	inboxClient, ok := piControlFor(deskSocketName)
	if !ok {
		t.Fatal("expected opt-in desk-inbox.sock listener")
	}
	stNow, err := client.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inboxClient.call(piRequest{Op: "inbox", Session: stNow.SessionFile, Through: through}); err != nil {
		t.Fatalf("desk-inbox wake failed: %v", err)
	}

	waitDeskCondition(t, "wake acked in UI stream", func() bool {
		st, err := client.Status(context.Background())
		return err == nil && st.WakeAck == through && st.WakePending == "" && st.WakeFlight == ""
	})

	// ZERO idle model turns must have been triggered by the wakeup.
	if prompts := env.promptMessages(t); len(prompts) != 0 {
		t.Fatalf("model-free wakeup sent prompts to Pi: %q", prompts)
	}

	snap, err := client.Snapshot(context.Background(), 200)
	if err != nil {
		t.Fatal(err)
	}
	var wakeEv *DeskUIEvent
	for i := range snap.Events {
		if snap.Events[i].Kind == DeskUIEventHandoffRefs {
			wakeEv = &snap.Events[i]
		}
	}
	if wakeEv == nil || len(wakeEv.Refs) != 2 {
		t.Fatalf("expected handoff_refs UI event with 2 refs, got %+v", wakeEv)
	}
	// Verify zero command bodies, options, tap links, choices, or approvals leaked.
	rawEvent, _ := json.Marshal(wakeEv)
	for _, forbidden := range []string{"secret command body", "private summary text", "Apply the production plan", "quartermaster answer", "tap.example/secret-nonce"} {
		if strings.Contains(string(rawEvent), forbidden) {
			t.Fatalf("handoff UI event leaked forbidden content %q: %s", forbidden, rawEvent)
		}
	}

	// Empty delta wake (same or future watermark with no new events) emits ZERO UI events and ZERO model calls.
	seqBeforeEmpty := snap.LastSeq
	futureStamp := deskStamp(evDec.At.Add(10 * time.Second).UnixNano())
	if _, _, err := client.Wake(context.Background(), futureStamp); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "empty wake drained", func() bool {
		st, err := client.Status(context.Background())
		return err == nil && st.WakePending == "" && st.WakeFlight == ""
	})
	stAfterEmpty, err := client.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stAfterEmpty.LastSeq != seqBeforeEmpty {
		t.Fatalf("empty wake emitted UI event: seq %d -> %d", seqBeforeEmpty, stAfterEmpty.LastSeq)
	}
	if stAfterEmpty.WakeAck != through {
		t.Fatalf("empty wake fabricated WakeAck: %s != %s", stAfterEmpty.WakeAck, through)
	}
	if prompts := env.promptMessages(t); len(prompts) != 0 {
		t.Fatalf("empty wake sent prompts to Pi: %q", prompts)
	}

	// Acknowledge the delegation result via daemon `ack`; refusing live decision_needed still applies.
	acks, err := client.Ack(context.Background(), []string{doneDlg.ID})
	if err != nil || len(acks) != 1 || acks[0].ID != doneDlg.ID {
		t.Fatalf("ack doneDlg = (%+v, %v)", acks, err)
	}
	if _, err := client.Ack(context.Background(), []string{deskEventID(deskEventFileName(evDec))}); err == nil {
		t.Fatal("expected ack to refuse live decision_needed")
	}
	// Still zero idle model turns after ack!
	if prompts := env.promptMessages(t); len(prompts) != 0 {
		t.Fatalf("ack sent prompts to Pi: %q", prompts)
	}

	// Submit a real user turn: Pi must see the pending decision ref as data ONLY
	// and must OMIT the acknowledged delegation completion.
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: "inp-handoff-turn", Text: "what is waiting?"}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "handoff turn completed", func() bool {
		ins, err := client.Inputs(context.Background(), "inp-handoff-turn")
		return err == nil && len(ins) == 1 && ins[0].State == DeskInputCompleted
	})
	prompts := env.promptMessages(t)
	if len(prompts) != 1 {
		t.Fatalf("expected 1 prompt, got %d", len(prompts))
	}
	if strings.Contains(prompts[0], doneDlg.ID) || strings.Contains(prompts[0], deskEventID(deskEventFileName(evDone))) {
		t.Fatalf("acknowledged completion leaked into next turn handoff: %s", prompts[0])
	}
	if !strings.Contains(prompts[0], `expect="deadbeef"`) || !strings.Contains(prompts[0], "what is waiting?") {
		t.Fatalf("missing decision reference or user text in prompt: %s", prompts[0])
	}
	for _, forbidden := range []string{"tap.example/secret-nonce", "Apply the production plan", "quartermaster answer"} {
		if strings.Contains(prompts[0], forbidden) {
			t.Fatalf("prompt leaked forbidden action/body %q: %s", forbidden, prompts[0])
		}
	}
}

func TestDeskDaemonDialogDeclineAndSecretRedaction(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())

	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{
		InputID: "inp-dialog-secret",
		Text:    "DIALOG SECRET check",
	}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "dialog+secret turn completed", func() bool {
		ins, err := client.Inputs(context.Background(), "inp-dialog-secret")
		return err == nil && len(ins) == 1 && ins[0].State == DeskInputCompleted
	})

	snap, err := client.Snapshot(context.Background(), 200)
	if err != nil {
		t.Fatal(err)
	}
	foundDialogNotice := false
	foundAssistant := false
	for _, ev := range snap.Events {
		if ev.Kind == DeskUIEventDaemonNotice && ev.Reason == "dialog_declined" {
			foundDialogNotice = true
		}
		if ev.Kind == DeskUIEventAssistantMessage {
			foundAssistant = true
		}
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), "topsecretvalue123456") {
			t.Fatalf("UI event leaked unredacted credential: %s", raw)
		}
	}
	if !foundDialogNotice || !foundAssistant {
		t.Fatalf("missing dialog notice (%v) or assistant message (%v)", foundDialogNotice, foundAssistant)
	}

	// Verify Pi received cancelled:true for the dialog.
	foundCancelled := false
	for _, rec := range env.readLog(t) {
		if rec["event"] == "dialog_response" {
			if resp, ok := rec["response"].(map[string]any); ok && resp["cancelled"] == true {
				foundCancelled = true
			}
		}
	}
	if !foundCancelled {
		t.Fatalf("expected cancelled dialog response in fake Pi log: %+v", env.readLog(t))
	}
}

func TestDeskDaemonCrashBeforeResponseAndReject(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)

	// 1. Rejection marks input rejected cleanly and allows subsequent turns.
	client, stop := startTestDeskDaemon(t, env.options())
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{
		InputID: "inp-reject-1",
		Text:    "REJECT this prompt",
	}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "input rejected", func() bool {
		ins, err := client.Inputs(context.Background(), "inp-reject-1")
		return err == nil && len(ins) == 1 && ins[0].State == DeskInputRejected && strings.Contains(ins[0].Error, "provider rejected")
	})
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{
		InputID: "inp-after-reject",
		Text:    "normal turn after reject",
	}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "after-reject input completed", func() bool {
		ins, err := client.Inputs(context.Background(), "inp-after-reject")
		return err == nil && len(ins) == 1 && ins[0].State == DeskInputCompleted
	})
	stop()

	// 2. Crash before prompt response transitions inflight -> uncertain and never resends.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- serveDeskDaemon(ctx, env.options()) }()
	var c2 *DeskDaemonClient
	waitDeskCondition(t, "daemon restarted", func() bool {
		if c, ok := DialDeskDaemon(); ok {
			if st, err := c.Status(context.Background()); err == nil && st.Alive {
				c2 = c
				return true
			}
		}
		return false
	})
	if _, _, err := c2.Submit(context.Background(), DeskSubmitInput{
		InputID: "inp-crash-before",
		Text:    "CRASH-BEFORE prompt ack",
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected daemon error after CRASH-BEFORE")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for CRASH-BEFORE exit")
	}
	rec, err := loadDeskInput("inp-crash-before")
	if err != nil || rec.State != DeskInputUncertain {
		t.Fatalf("CRASH-BEFORE record = (%+v, %v), want uncertain", rec, err)
	}
	promptsBefore := len(env.promptMessages(t))
	_, stop3 := startTestDeskDaemon(t, env.options())
	time.Sleep(150 * time.Millisecond)
	if got := len(env.promptMessages(t)); got != promptsBefore {
		t.Fatalf("CRASH-BEFORE uncertain input was re-sent on restart: %d != %d", got, promptsBefore)
	}
	stop3()
}

func TestDeskDaemonInboxSocketDoesNotClobberLiveTUI(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	if err := rpcPrivateDir(piControlDir()); err != nil {
		t.Fatal(err)
	}
	// Simulate a live in-process Pi TUI already owning desk-inbox.sock.
	sock := piDeskSocket()
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = l.Close()
		_ = os.Remove(sock)
		_ = os.Remove(sock + ".token")
	}()
	if err := writeAtomicMode(sock+".token", []byte("tui-owned-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := env.options()
	opts.ListenDeskInbox = true
	_, stop := startTestDeskDaemon(t, opts)
	defer stop()

	// Token must still belong to the live TUI, untouched by the daemon.
	tok, err := os.ReadFile(sock + ".token")
	if err != nil || strings.TrimSpace(string(tok)) != "tui-owned-token" {
		t.Fatalf("desk daemon clobbered live desk-inbox.sock token: %q (%v)", string(tok), err)
	}
}

func TestDeskDaemonWakeErrorBackoffDoesNotStarveInputsOrDeadlockRotate(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	origBase := deskDaemonWakeBackoffBase
	deskDaemonWakeBackoffBase = 50 * time.Millisecond
	t.Cleanup(func() { deskDaemonWakeBackoffBase = origBase })

	client, _ := startTestDeskDaemon(t, env.options())

	// Force pendingDeskWake to fail by placing a regular file where deskEventsDir() expects a directory.
	if err := os.WriteFile(deskEventsDir(), []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	wakeStamp := deskStamp(time.Now().UTC().UnixNano())
	if _, _, err := client.Wake(context.Background(), wakeStamp); err != nil {
		t.Fatalf("enqueue wake: %v", err)
	}
	waitDeskCondition(t, "wake error recorded", func() bool {
		st, err := client.Status(context.Background())
		return err == nil && strings.Contains(st.Error, "desk wake read:")
	})

	// 1. Rotate must return promptly (not deadlock on s.admission) with 409 unsettled.
	rotCtx, cancelRot := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelRot()
	_, err := client.Rotate(rotCtx, "", true, "while-wake-failing")
	var de *DeskDaemonError
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeUnsettled {
		t.Fatalf("rotate during backed-off wake err = %v, want unsettled without deadlock", err)
	}

	// 2. Queued user inputs must NOT starve behind the failing wake.
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{
		InputID: "inp-during-wake-err",
		Text:    "deliver despite wake error",
	}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "input completed despite failing wake", func() bool {
		ins, err := client.Inputs(context.Background(), "inp-during-wake-err")
		return err == nil && len(ins) == 1 && ins[0].State == DeskInputCompleted
	})

	// 3. Clearing the filesystem fault allows backoff retry to drain the empty wake cleanly.
	if err := os.Remove(deskEventsDir()); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "wake drained after fault cleared", func() bool {
		st, err := client.Status(context.Background())
		return err == nil && st.WakePending == "" && st.WakeFlight == ""
	})
}

func TestDeskDaemonRotationCrashFencingRefusesFreshBypass(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)

	// Simulate supervisor SIGKILL during rotation after ChildPID was cleared to 0
	// and before the replacement child's PID was persisted.
	if err := saveDeskDaemonMeta(deskDaemonMeta{
		Backend:     rpcBackend,
		PID:         999999,
		ChildPID:    0,
		Generation:  "gen-rot-crash",
		SessionID:   "sess-old",
		SessionFile: filepath.Join(env.stateDir, "old.jsonl"),
		Phase:       deskDaemonPhaseRotating,
		Rotation: &deskDaemonRotation{
			ID:             "rot-1",
			FromGeneration: "gen-rot-crash",
			OldSessionID:   "sess-old",
			OldSessionFile: filepath.Join(env.stateDir, "old.jsonl"),
			Reason:         "manual",
			Fresh:          true,
			Result:         "starting",
			At:             time.Now().UTC(),
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Both default start and --fresh MUST refuse when child ownership cannot be proven.
	for _, fresh := range []bool{false, true} {
		opts := env.options()
		opts.FreshSession = fresh
		err := serveDeskDaemon(context.Background(), opts)
		if err == nil || !strings.Contains(err.Error(), "cannot prove child ownership") {
			t.Fatalf("fresh=%v err = %v, want child ownership fencing error", fresh, err)
		}
	}

	// Once child exit was proven (Phase=failed, Rotation.Result=failed), --fresh IS allowed.
	m := deskDaemonMeta{
		Phase:      deskDaemonPhaseFailed,
		ChildPID:   0,
		Generation: "gen-failed",
		Rotation:   &deskDaemonRotation{Result: "failed", Fresh: true},
	}
	opts := deskDaemonOptions{FreshSession: true}
	if err := prepareDeskDaemonStart(&m, &opts); err != nil {
		t.Fatalf("expected --fresh allowed after proven failed rotation, got: %v", err)
	}
}

// Pi does not create a session file until its first entry, so a fresh
// rotated session that never took a turn leaves a saved session_file that
// does not exist. Restarting must begin fresh instead of refusing to start.
func TestDeskDaemonRestartsFreshWhenSavedSessionNeverUsed(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	rotAt := time.Now().UTC()
	missing := filepath.Join(deskDaemonSessionsDir(), "never-used.jsonl")
	if err := saveDeskDaemonMeta(deskDaemonMeta{
		Backend:     rpcBackend,
		Generation:  "gen-unused",
		SessionID:   "sess-unused",
		SessionFile: missing,
		Phase:       deskDaemonPhaseIdle,
		LastTurnAt:  rotAt.Add(-time.Second),
		Rotation: &deskDaemonRotation{
			ID:             "rot-unused",
			FromGeneration: "gen-old",
			OldSessionID:   "sess-old",
			NewSessionID:   "sess-unused",
			Reason:         "disposable",
			Fresh:          true,
			Result:         "ready",
			At:             rotAt,
		},
	}); err != nil {
		t.Fatal(err)
	}

	client, _ := startTestDeskDaemon(t, env.options())
	st, err := client.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.SessionID == "" || st.SessionID == "sess-unused" {
		t.Fatalf("session = %q, want a fresh session", st.SessionID)
	}
	for _, rec := range env.readLog(t) {
		if rec["event"] != "start" {
			continue
		}
		if argv, ok := rec["argv"].([]any); ok {
			for _, a := range argv {
				if a == "--session" {
					t.Fatalf("fake pi started with --session, want fresh start: %v", argv)
				}
			}
		}
	}
}

// A daemon started with --fresh and stopped before any prompt leaves a
// rotation record that names an older session. The pi session filename's
// own timestamp is then the evidence: the last settled turn predates it.
func TestDeskDaemonRestartsFreshWhenLastTurnPredatesSavedSession(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	created := time.Now().UTC()
	name := fmt.Sprintf("%s%03dZ_sess-fresh-stopped.jsonl", created.Format("2006-01-02T15-04-05-"), created.Nanosecond()/int(time.Millisecond))
	if err := saveDeskDaemonMeta(deskDaemonMeta{
		Backend:     rpcBackend,
		Generation:  "gen-fresh-stopped",
		SessionID:   "sess-fresh-stopped",
		SessionFile: filepath.Join(deskDaemonSessionsDir(), name),
		Phase:       deskDaemonPhaseStopped,
		LastTurnAt:  created.Add(-time.Hour),
		Rotation: &deskDaemonRotation{
			ID:             "rot-older",
			FromGeneration: "gen-old",
			OldSessionID:   "sess-old",
			NewSessionID:   "sess-older",
			Reason:         "disposable",
			Fresh:          true,
			Result:         "ready",
			At:             created.Add(-time.Hour),
		},
	}); err != nil {
		t.Fatal(err)
	}

	client, _ := startTestDeskDaemon(t, env.options())
	st, err := client.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.SessionID == "" || st.SessionID == "sess-fresh-stopped" {
		t.Fatalf("session = %q, want a fresh session", st.SessionID)
	}
}

// The fresh fallback must stay narrow: a saved session that did take a turn
// (or has an input record) still refuses to start without its file.
func TestDeskDaemonRefusesMissingUsedSession(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	rotAt := time.Now().UTC()
	missing := filepath.Join(deskDaemonSessionsDir(), "used-missing.jsonl")
	meta := deskDaemonMeta{
		Backend:     rpcBackend,
		Generation:  "gen-used",
		SessionID:   "sess-used",
		SessionFile: missing,
		Phase:       deskDaemonPhaseIdle,
		LastTurnAt:  rotAt.Add(time.Second),
		Rotation: &deskDaemonRotation{
			ID:             "rot-used",
			FromGeneration: "gen-old",
			OldSessionID:   "sess-old",
			NewSessionID:   "sess-used",
			Reason:         "disposable",
			Fresh:          true,
			Result:         "ready",
			At:             rotAt,
		},
	}
	if err := saveDeskDaemonMeta(meta); err != nil {
		t.Fatal(err)
	}
	err := serveDeskDaemon(context.Background(), env.options())
	if err == nil || !strings.Contains(err.Error(), "start with --fresh") {
		t.Fatalf("err = %v, want missing-session refusal", err)
	}

	// Same refusal when the only evidence of use is an input record.
	meta.LastTurnAt = rotAt.Add(-time.Second)
	if err := saveDeskDaemonMeta(meta); err != nil {
		t.Fatal(err)
	}
	if err := saveDeskInput(DeskInputRecord{
		InputID:   "inp-used-1",
		Text:      "hello",
		State:     DeskInputCompleted,
		SessionID: "sess-used",
	}); err != nil {
		t.Fatal(err)
	}
	err = serveDeskDaemon(context.Background(), env.options())
	if err == nil || !strings.Contains(err.Error(), "start with --fresh") {
		t.Fatalf("err = %v, want missing-session refusal for input-recorded session", err)
	}
}

func TestDeskDaemonAdmitInputDoesNotStrandOnStreamAppendFailure(t *testing.T) {
	_ = newFakeDeskDaemonEnv(t)
	stream, err := openDeskUIStream(deskDaemonUIEventsPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	d := &deskDaemon{
		stream:      stream,
		wake:        make(chan struct{}, 1),
		stop:        make(chan struct{}),
		activeTools: map[string]bool{},
		meta:        deskDaemonMeta{Generation: "gen-1", SessionID: "sess-1", Phase: deskDaemonPhaseIdle},
	}

	// Close stream so Append fails during admission.
	_ = stream.Close()
	if _, _, err := d.admitInput("inp-append-fail", "web-1", "hello"); err == nil {
		t.Fatal("expected admitInput error when UI stream Append fails")
	}
	// Rollback must have removed the uncommitted input file so retries do not strand.
	if _, err := os.Stat(deskDaemonInputPath("inp-append-fail")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected rolled-back input file to be removed, stat err = %v", err)
	}

	// Reopen stream: equal retry now admits cleanly and enqueues into inputQueue.
	stream2, err := openDeskUIStream(deskDaemonUIEventsPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer stream2.Close()
	d.stream = stream2
	rec, deduped, err := d.admitInput("inp-append-fail", "web-1", "hello")
	if err != nil || deduped || rec.State != DeskInputAdmitted {
		t.Fatalf("retry after stream recovery = (%+v, %v, %v)", rec, deduped, err)
	}
	if !slices.Contains(d.inputQueue, "inp-append-fail") {
		t.Fatalf("expected inp-append-fail in inputQueue, got %v", d.inputQueue)
	}

	// Even if a pre-existing admitted file exists unqueued on disk, equal retry self-heals enqueue.
	if err := saveDeskInput(DeskInputRecord{
		InputID:       "inp-stranded",
		Text:          "recover me",
		PayloadSHA256: deskInputPayloadHash("recover me"),
		State:         DeskInputAdmitted,
		AdmittedAt:    time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	rec2, deduped2, err := d.admitInput("inp-stranded", "web-1", "recover me")
	if err != nil || !deduped2 || rec2.State != DeskInputAdmitted {
		t.Fatalf("self-heal retry = (%+v, %v, %v)", rec2, deduped2, err)
	}
	if !slices.Contains(d.inputQueue, "inp-stranded") {
		t.Fatalf("expected inp-stranded self-healed into inputQueue, got %v", d.inputQueue)
	}
}

func TestDeskDaemonSplitTokenDeltaRedaction(t *testing.T) {
	var carry string
	d1, _ := deskDaemonSafeDeltaWithCarry(&carry, "Authorization: Bearer ")
	d2, _ := deskDaemonSafeDeltaWithCarry(&carry, "topsecretvalue123456")
	if strings.Contains(d1+d2, "topsecretvalue123456") || !strings.Contains(d2, "[redacted]") {
		t.Fatalf("split bearer token not redacted: d1=%q d2=%q", d1, d2)
	}

	carry = ""
	s1, _ := deskDaemonSafeDeltaWithCarry(&carry, "key sk-")
	s2, _ := deskDaemonSafeDeltaWithCarry(&carry, "abcdefghijklmnop")
	if strings.Contains(s1+s2, "abcdefghijklmnop") || !strings.Contains(s2, "[redacted]") {
		t.Fatalf("split api key not redacted: s1=%q s2=%q", s1, s2)
	}

	carry = ""
	p1, _ := deskDaemonSafeDeltaWithCarry(&carry, "Hello ")
	p2, _ := deskDaemonSafeDeltaWithCarry(&carry, "world!")
	if p1 != "Hello " || p2 != "world!" {
		t.Fatalf("normal prose altered: p1=%q p2=%q", p1, p2)
	}
}

func TestDeskDaemonCompactsPastBudgetBetweenTurns(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	opts := env.options("QM_DESK_FAKE_PI_TOKENS=60000")
	opts.CompactAt = 50000
	client, _ := startTestDeskDaemon(t, opts)
	compacts := func() int {
		n := 0
		for _, rec := range env.readLog(t) {
			if rec["type"] == "compact" {
				n++
			}
		}
		return n
	}
	submit := func(id string) {
		t.Helper()
		if _, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: id, ClientID: "tui-1", Text: "status " + id}); err != nil {
			t.Fatal(err)
		}
		waitDeskCondition(t, id+" completed", func() bool {
			ins, err := client.Inputs(context.Background(), id)
			return err == nil && len(ins) == 1 && ins[0].State == DeskInputCompleted
		})
	}
	submit("inp-compact-1")
	waitDeskCondition(t, "compaction after the turn", func() bool { return compacts() == 1 })
	for _, rec := range env.readLog(t) {
		if rec["type"] == "compact" && rec["customInstructions"] != deskCompactInstructions {
			t.Fatalf("desk compaction instructions = %v", rec["customInstructions"])
		}
	}
	submit("inp-compact-2")
	// Inside the cooldown: the second settled turn does not compact again.
	time.Sleep(300 * time.Millisecond)
	if n := compacts(); n != 1 {
		t.Fatalf("compactions = %d, want 1", n)
	}
	if prompts := env.promptMessages(t); len(prompts) != 2 {
		t.Fatalf("prompts = %q, want 2", prompts)
	}
	// With disposable sessions off (the zero options), the desk keeps one
	// session and carries nothing, as before.
	ins, err := client.Inputs(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range ins {
		if in.SessionID != ins[0].SessionID {
			t.Fatalf("inputs ran in sessions %s and %s, want one session", ins[0].SessionID, in.SessionID)
		}
	}
	for _, p := range env.promptMessages(t) {
		if strings.HasPrefix(p, deskDaemonCarryTag) {
			t.Fatalf("prompt carried exchanges with disposable sessions off: %q", p)
		}
	}
	if _, err := os.Stat(deskDaemonCarryPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("carry.json exists with disposable sessions off: %v", err)
	}
}

func deskSteerFixture(t *testing.T, extraEnv ...string) (fakeDeskDaemonEnv, *DeskDaemonClient, func(string) int) {
	t.Helper()
	env := newFakeDeskDaemonEnv(t)
	opts := env.options(extraEnv...)
	opts.SteerInput = true
	client, _ := startTestDeskDaemon(t, opts)
	count := func(typ string) int {
		n := 0
		for _, rec := range env.readLog(t) {
			if rec["type"] == typ {
				n++
			}
		}
		return n
	}
	return env, client, count
}

func waitDeskInputState(t *testing.T, client *DeskDaemonClient, id, state string) DeskInputRecord {
	t.Helper()
	var got DeskInputRecord
	waitDeskCondition(t, id+" "+state, func() bool {
		ins, err := client.Inputs(context.Background(), id)
		if err != nil || len(ins) != 1 {
			return false
		}
		got = ins[0]
		return got.State == state
	})
	return got
}

func TestDeskDaemonSteersInputIntoRunningTurn(t *testing.T) {
	env, client, count := deskSteerFixture(t)
	ctx := context.Background()
	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-hold", ClientID: "tui-1", Text: "HOLD long work"}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "turn running", func() bool { _, err := os.Stat(env.inTurnPath); return err == nil })
	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-steer", ClientID: "tui-1", Text: "also check staging"}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "steered", func() bool { return count("steer") == 1 })
	if err := os.WriteFile(env.holdPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	first := waitDeskInputState(t, client, "inp-hold", DeskInputCompleted)
	second := waitDeskInputState(t, client, "inp-steer", DeskInputCompleted)
	if second.TurnID == "" || second.TurnID != first.TurnID {
		t.Fatalf("steered input turn %q, want the running turn %q", second.TurnID, first.TurnID)
	}
	if n := len(env.promptMessages(t)); n != 1 || count("clear_queue") != 0 {
		t.Fatalf("prompts = %d, clear_queue = %d; want 1 prompt and no take-back", n, count("clear_queue"))
	}
}

func TestDeskDaemonQueueModeWaitsForTurn(t *testing.T) {
	env, client, count := deskSteerFixture(t)
	ctx := context.Background()
	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-hold", ClientID: "tui-1", Text: "HOLD long work"}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "turn running", func() bool { _, err := os.Stat(env.inTurnPath); return err == nil })
	rec, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-later", ClientID: "tui-1", Text: "after that, summarize", Mode: deskInputModeQueue})
	if err != nil || rec.Mode != deskInputModeQueue {
		t.Fatalf("queued submit = %+v, %v", rec, err)
	}
	time.Sleep(200 * time.Millisecond)
	if count("steer") != 0 {
		t.Fatal("a queued input was steered")
	}
	if err := os.WriteFile(env.holdPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitDeskInputState(t, client, "inp-later", DeskInputCompleted)
	if n := len(env.promptMessages(t)); n != 2 {
		t.Fatalf("prompts = %d, want 2", n)
	}
	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-bad", Text: "x", Mode: "later"}); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

func TestDeskDaemonStrandedSteerBecomesPrompt(t *testing.T) {
	env, client, count := deskSteerFixture(t, "QM_DESK_FAKE_PI_STRAND_STEER=1")
	ctx := context.Background()
	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-hold", ClientID: "tui-1", Text: "HOLD long work"}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "turn running", func() bool { _, err := os.Stat(env.inTurnPath); return err == nil })
	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-steer", ClientID: "tui-1", Text: "also check staging"}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "steered", func() bool { return count("steer") == 1 })
	if err := os.WriteFile(env.holdPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitDeskInputState(t, client, "inp-steer", DeskInputCompleted)
	prompts := env.promptMessages(t)
	if count("clear_queue") != 1 || len(prompts) != 2 || !strings.Contains(prompts[1], "also check staging") {
		t.Fatalf("clear_queue = %d, prompts = %q; want the stranded steer sent as the second prompt", count("clear_queue"), prompts)
	}
}

func TestDeskDaemonAbortStopsTurn(t *testing.T) {
	env, client, count := deskSteerFixture(t)
	ctx := context.Background()
	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-hold", ClientID: "tui-1", Text: "HOLD long work"}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "turn running", func() bool { _, err := os.Stat(env.inTurnPath); return err == nil })
	if _, err := client.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	waitDeskInputState(t, client, "inp-hold", DeskInputCompleted)
	if count("abort") != 1 {
		t.Fatalf("abort sent %d times", count("abort"))
	}
}
