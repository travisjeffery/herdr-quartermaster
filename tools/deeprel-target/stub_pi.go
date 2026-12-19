package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type stubPromptRecord struct {
	ID        string `json:"id"`
	Message   string `json:"message"`
	PID       int    `json:"pid"`
	SessionID string `json:"session_id"`
	At        string `json:"at"`
}

// runStubPi implements a deterministic offline `pi --mode rpc` executable with
// zero network or LLM calls, real session JSONL persistence, durable ground-truth
// prompt delivery logging, and file-triggered fault hooks.
func runStubPi(args []string) int {
	for _, a := range args {
		if a == "--list-models" {
			fmt.Println("provider model")
			fmt.Println("stub test-model")
			fmt.Println("quartermaster coordinator-auto")
			fmt.Println("quartermaster worker-auto")
			return 0
		}
		if a == "--version" {
			fmt.Println("1.10.0-stub")
			return 0
		}
	}

	argVal := func(flag string) string {
		for i := 0; i < len(args); i++ {
			if args[i] == flag && i+1 < len(args) {
				return args[i+1]
			}
			if v, ok := strings.CutPrefix(args[i], flag+"="); ok {
				return v
			}
		}
		return ""
	}

	sessionFile := argVal("--session")
	sessionDir := argVal("--session-dir")
	sessionID := argVal("--session-id")
	if sessionFile == "" {
		if sessionDir == "" {
			sessionDir = filepath.Join(os.Getenv("QUARTERMASTER_STATE_DIR"), "stub-sessions")
		}
		_ = os.MkdirAll(sessionDir, 0o700)
		if sessionID == "" {
			sessionID = fmt.Sprintf("stub-sess-%d", os.Getpid())
		}
		sessionFile = filepath.Join(sessionDir, sessionID+".jsonl")
	}
	if _, err := os.Stat(sessionFile); os.IsNotExist(err) {
		if sessionID == "" {
			sessionID = fmt.Sprintf("stub-sess-%d", os.Getpid())
		}
		_ = os.MkdirAll(filepath.Dir(sessionFile), 0o700)
		cwd, _ := os.Getwd()
		hdr, _ := json.Marshal(map[string]any{
			"type":    "session",
			"version": 3,
			"id":      sessionID,
			"cwd":     cwd,
		})
		_ = os.WriteFile(sessionFile, append(hdr, '\n'), 0o600)
	} else if data, err := os.ReadFile(sessionFile); err == nil {
		firstLine := bytes.SplitN(data, []byte{'\n'}, 2)[0]
		var hdr struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(firstLine, &hdr) == nil && hdr.ID != "" {
			sessionID = hdr.ID
		}
	}
	if sessionID == "" {
		sessionID = "stub-session-default"
	}

	faultsDir := os.Getenv("QM_DEEPREL_FAULTS_DIR")
	promptLogPath := os.Getenv("QM_DEEPREL_PROMPT_LOG")

	var outMu sync.Mutex
	emit := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		outMu.Lock()
		defer outMu.Unlock()
		_, _ = os.Stdout.Write(append(b, '\n'))
	}
	respond := func(id, command string, success bool, data any, errMsg string) {
		rec := map[string]any{
			"type":    "response",
			"id":      id,
			"command": command,
			"success": success,
		}
		if data != nil {
			rec["data"] = data
		}
		if errMsg != "" {
			rec["error"] = errMsg
		}
		emit(rec)
	}
	appendSessionUserMessage := func(msg string) {
		entry, _ := json.Marshal(map[string]any{
			"type": "message",
			"message": map[string]any{
				"role":    "user",
				"content": []map[string]string{{"type": "text", "text": msg}},
			},
		})
		f, err := os.OpenFile(sessionFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			_, _ = f.Write(append(entry, '\n'))
			_ = f.Sync()
			_ = f.Close()
		}
	}
	recordPrompt := func(id, msg string) {
		if promptLogPath == "" {
			return
		}
		rec := stubPromptRecord{
			ID:        id,
			Message:   msg,
			PID:       os.Getpid(),
			SessionID: sessionID,
			At:        time.Now().UTC().Format(time.RFC3339Nano),
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return
		}
		f, err := os.OpenFile(promptLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			_, _ = f.Write(append(b, '\n'))
			_ = f.Sync()
			_ = f.Close()
		}
	}

	readFault := func(name string) (string, bool) {
		if faultsDir == "" {
			return "", false
		}
		b, err := os.ReadFile(filepath.Join(faultsDir, name))
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(string(b)), true
	}

	var streamingMu sync.Mutex
	isStreaming := false
	setStreaming := func(v bool) {
		streamingMu.Lock()
		isStreaming = v
		streamingMu.Unlock()
	}
	getStreaming := func() bool {
		streamingMu.Lock()
		defer streamingMu.Unlock()
		return isStreaming
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 4<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req map[string]any
		if json.Unmarshal(line, &req) != nil {
			continue
		}
		typ, _ := req["type"].(string)
		id, _ := req["id"].(string)
		msg, _ := req["message"].(string)

		switch typ {
		case "get_state":
			if _, ok := readFault("crash_get_state"); ok {
				return 17
			}
			respond(id, typ, true, map[string]any{
				"sessionId":           sessionID,
				"sessionFile":         sessionFile,
				"isStreaming":         getStreaming(),
				"isCompacting":        false,
				"pendingMessageCount": 0,
			}, "")
			if _, ok := readFault("close_stdin_after_ready"); ok {
				// Close stdin while keeping stdout briefly open so the next
				// supervisor write triggers real syscall.EPIPE on p.stdin.Write.
				_ = os.Stdin.Close()
				time.Sleep(1500 * time.Millisecond)
				return 0
			}

		case "prompt":
			recordPrompt(id, msg)
			appendSessionUserMessage(msg)

			if strings.Contains(msg, "CLOSE_STDOUT_BEFORE_RESPONSE") {
				_ = os.Stdout.Close()
				time.Sleep(150 * time.Millisecond)
				return 1
			}
			if strings.Contains(msg, "CLOSE_STDOUT_MID_TURN") {
				setStreaming(true)
				emit(map[string]any{"type": "agent_start"})
				respond(id, typ, true, map[string]any{"disposition": "started"}, "")
				emit(map[string]any{
					"type": "message_update",
					"assistantMessageEvent": map[string]any{
						"type":  "text_delta",
						"delta": "partial-before-close",
					},
				})
				// Write an unterminated partial line and close stdout without agent_settled.
				outMu.Lock()
				_, _ = os.Stdout.Write([]byte(`{"type":"message_update","partial`))
				_ = os.Stdout.Close()
				outMu.Unlock()
				time.Sleep(100 * time.Millisecond)
				return 1
			}
			if strings.Contains(msg, "HOLD_TURN") {
				setStreaming(true)
				emit(map[string]any{"type": "agent_start"})
				respond(id, typ, true, map[string]any{"disposition": "started"}, "")
				emit(map[string]any{
					"type": "message_update",
					"assistantMessageEvent": map[string]any{
						"type":  "text_delta",
						"delta": "working...",
					},
				})
				if faultsDir != "" {
					_ = os.WriteFile(filepath.Join(faultsDir, "pi-in-turn"), []byte(strconv.Itoa(os.Getpid())), 0o600)
				}
				// Stay mid-turn until either release file appears or stdin closes.
				go func(reqMsg string) {
					deadline := time.Now().Add(20 * time.Second)
					for time.Now().Before(deadline) {
						if _, ok := readFault("release-turn"); ok {
							emit(map[string]any{
								"type": "message_end",
								"message": map[string]any{
									"role":     "assistant",
									"provider": "stub",
									"model":    "test-model",
									"content":  []map[string]string{{"type": "text", "text": "reply:" + reqMsg}},
								},
							})
							emit(map[string]any{"type": "agent_end"})
							setStreaming(false)
							emit(map[string]any{"type": "agent_settled", "aborted": false})
							return
						}
						time.Sleep(15 * time.Millisecond)
					}
				}(msg)
				continue
			}

			setStreaming(true)
			emit(map[string]any{"type": "agent_start"})
			respond(id, typ, true, map[string]any{"disposition": "started"}, "")
			emit(map[string]any{
				"type": "message_update",
				"assistantMessageEvent": map[string]any{
					"type":  "text_delta",
					"delta": "reply:" + msg,
				},
			})
			emit(map[string]any{
				"type": "message_end",
				"message": map[string]any{
					"role":     "assistant",
					"provider": "stub",
					"model":    "test-model",
					"content":  []map[string]string{{"type": "text", "text": "reply:" + msg}},
				},
			})
			emit(map[string]any{"type": "agent_end"})
			setStreaming(false)
			emit(map[string]any{"type": "agent_settled", "aborted": false})

		case "clear_queue":
			respond(id, typ, true, map[string]any{"steering": []string{}, "followUp": []string{}}, "")

		case "abort":
			setStreaming(false)
			emit(map[string]any{"type": "agent_settled", "aborted": true})
			respond(id, typ, true, nil, "")

		case "steer":
			respond(id, typ, true, map[string]any{"disposition": "queued"}, "")
		}
	}

	// Deterministic hold on stdin EOF (used to prove inherited lease / child PID
	// fencing after supervisor SIGKILL while the old pi child is still exiting).
	if rawMS, ok := readFault("hold_eof_ms"); ok {
		ms, _ := strconv.Atoi(rawMS)
		if ms <= 0 {
			ms = 300
		}
		if ms > 10000 {
			ms = 10000
		}
		deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
		for time.Now().Before(deadline) {
			if _, rel := readFault("release_eof"); rel {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	return 0
}

// runStubTasks provides an isolated local tasks command inside the sandbox so
// quartermaster commands never touch host Tasks storage.
func runStubTasks(args []string) int {
	stateDir := os.Getenv("DEEPREL_STATE_DIR")
	if stateDir != "" {
		f, err := os.OpenFile(filepath.Join(stateDir, "stub-tasks.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			_, _ = fmt.Fprintln(f, strings.Join(args, " "))
			_ = f.Close()
		}
	}
	if len(args) >= 2 && args[0] == "show" {
		id := ""
		for _, a := range args[1:] {
			if a == "--" || strings.HasPrefix(a, "-") {
				continue
			}
			id = a
			break
		}
		if id == "" {
			id = "b-1"
		}
		payload, _ := json.Marshal([]map[string]any{{
			"id":     id,
			"title":  "Stub task " + id,
			"status": "in_progress",
		}})
		fmt.Println(string(payload))
	}
	return 0
}
