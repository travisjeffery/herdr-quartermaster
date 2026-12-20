package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A pi that buffers its session the way the real one does: get_state names
// a session file, but nothing reaches disk until the first prompt gets an
// assistant response. The shared fixture writes the header up front, which
// is exactly the behaviour that hid this bug. Knobs: QM_BUFFERING_DELAY_MS
// holds the first get_state answer, QM_BUFFERING_CRASH=1 dies on it, and
// QM_BUFFERING_PROMPT_LOG records every prompt's text.
func TestRPCBufferingChildProcess(t *testing.T) {
	if os.Getenv("QM_RPC_BUFFERING_CHILD") != "1" {
		return
	}
	arg := func(key string) string {
		for i, a := range os.Args {
			if a == key && i+1 < len(os.Args) {
				return os.Args[i+1]
			}
		}
		return ""
	}
	session, sessionID := arg("--session"), arg("--session-id")
	if session == "" {
		// pi names a fresh file per start, timestamped; the pid stands in.
		session = filepath.Join(arg("--session-dir"), fmt.Sprintf("session-%d_%s.jsonl", os.Getpid(), sessionID))
	} else if data, err := os.ReadFile(session); err == nil {
		var header struct{ ID string }
		if json.Unmarshal([]byte(strings.SplitN(string(data), "\n", 2)[0]), &header) == nil {
			sessionID = header.ID
		}
	}
	emit := func(v any) {
		b, _ := json.Marshal(v)
		os.Stdout.Write(append(b, '\n'))
	}
	response := func(id, typ string, data any) {
		emit(map[string]any{"type": "response", "id": id, "command": typ, "success": true, "data": data})
	}
	scan := bufio.NewScanner(os.Stdin)
	scan.Buffer(make([]byte, 1024), 2<<20)
	for scan.Scan() {
		var req map[string]any
		if json.Unmarshal(scan.Bytes(), &req) != nil {
			continue
		}
		typ, _ := req["type"].(string)
		id, _ := req["id"].(string)
		switch typ {
		case "get_state":
			if os.Getenv("QM_BUFFERING_CRASH") == "1" {
				os.Exit(17)
			}
			if ms, _ := strconv.Atoi(os.Getenv("QM_BUFFERING_DELAY_MS")); ms > 0 {
				time.Sleep(time.Duration(ms) * time.Millisecond)
			}
			response(id, typ, map[string]any{"sessionId": sessionID, "sessionFile": session, "isStreaming": false, "isCompacting": false, "pendingMessageCount": 0})
		case "prompt":
			msg, _ := req["message"].(string)
			if f := os.Getenv("QM_BUFFERING_PROMPT_LOG"); f != "" {
				lf, _ := os.OpenFile(f, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
				fmt.Fprintln(lf, msg)
				lf.Close()
			}
			// The first assistant response flushes the buffered session.
			if _, err := os.Stat(session); os.IsNotExist(err) {
				_ = os.WriteFile(session, []byte(fmt.Sprintf("{\"type\":\"session\",\"id\":%q}\n", sessionID)), 0600)
			}
			emit(map[string]any{"type": "agent_start"})
			response(id, typ, map[string]any{"disposition": "started"})
			emit(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "content": []map[string]string{{"type": "text", "text": "done"}}}})
			emit(map[string]any{"type": "agent_end"})
			emit(map[string]any{"type": "agent_settled", "aborted": false})
		case "clear_queue":
			response(id, typ, map[string]any{"steering": []string{}, "followUp": []string{}})
		case "abort":
			emit(map[string]any{"type": "agent_settled", "aborted": true})
			response(id, typ, nil)
		}
	}
	os.Exit(0)
}

func bufferingWorker(t *testing.T) string {
	t.Helper()
	dir := rpcTestDir(t)
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	exe, _ := filepath.Abs(os.Args[0])
	script := "#!/bin/sh\nexport QM_RPC_BUFFERING_CHILD=1\nexec " + shellQuote(exe) + " -test.run=^TestRPCBufferingChildProcess$ -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "pi"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := writeTestJSON(filepath.Join(rpcDir("b-1"), "worker.json"), rpcWorker{Task: "b-1", Cwd: dir, Branch: "tj/b-1", Args: []string{"--mode", "rpc"}}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func shrinkStartupTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := rpcStartupStateTimeout
	rpcStartupStateTimeout = d
	t.Cleanup(func() { rpcStartupStateTimeout = old })
}

// serveBuffering runs the supervisor in process and waits for its socket.
func serveBuffering(t *testing.T) chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- rpcServe(Config{}, "b-1") }()
	waitRPC(t, func() bool {
		select {
		case err := <-done:
			t.Fatalf("supervisor exited before its socket answered: %v", err)
		default:
		}
		_, err := rpcClient("b-1", rpcRequest{Op: "status"})
		return err == nil
	})
	return done
}

func stopBuffering(t *testing.T, done chan error) {
	t.Helper()
	if _, err := rpcClient("b-1", rpcRequest{Op: "stop"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor didn't stop")
	}
}

func savedRPCStatus(t *testing.T) rpcStatus {
	t.Helper()
	var st rpcStatus
	if err := rpcLoad(filepath.Join(rpcDir("b-1"), "status.json"), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// The budgets themselves: a first get_state that answers anywhere in the
// observed slow range must fit, and dispatch's wait for the socket must
// clear the get_state budget, since the socket only opens after it.
func TestRPCStartupBudgetCoversSlowPi(t *testing.T) {
	if rpcStartupStateTimeout <= 45*time.Second {
		t.Fatalf("first get_state budget %s still fails starts that answer in 30-45s", rpcStartupStateTimeout)
	}
	if rpcStartupWait() <= rpcStartupStateTimeout {
		t.Fatalf("startup wait %s doesn't clear the get_state budget %s", rpcStartupWait(), rpcStartupStateTimeout)
	}
	// And the mechanism: a pi slower than the old budget's spirit but well
	// inside the new one comes up normally, unprompted mark and all absent.
	bufferingWorker(t)
	shrinkStartupTimeout(t, 3*time.Second)
	t.Setenv("QM_BUFFERING_DELAY_MS", "500")
	done := serveBuffering(t)
	r, err := rpcClient("b-1", rpcRequest{Op: "status"})
	if err != nil || r.Status.Phase != "idle" || r.Status.Unprompted {
		t.Fatalf("slow first start: %+v %v", r.Status, err)
	}
	stopBuffering(t, done)
}

// The bug end to end: the first start times out, pi's late get_state answer
// still lands in status.json during the shutdown drain, the session file
// was never written, and the next start recovers fresh under the same
// session id instead of refusing forever.
func TestRPCFirstStartTimeoutThenFreshStart(t *testing.T) {
	bufferingWorker(t)
	shrinkStartupTimeout(t, 100*time.Millisecond)
	t.Setenv("QM_BUFFERING_DELAY_MS", "700")
	err := rpcServe(Config{}, "b-1")
	if err == nil || !strings.Contains(err.Error(), "get_state timed out") {
		t.Fatalf("first start: %v", err)
	}
	wedged := savedRPCStatus(t)
	if wedged.Phase != "starting" || wedged.SessionID != "b-1" || wedged.SessionFile == "" {
		t.Fatalf("late get_state didn't record the phantom identity: %+v", wedged)
	}
	if _, err := os.Stat(wedged.SessionFile); !os.IsNotExist(err) {
		t.Fatalf("buffered session reached disk: %v", err)
	}

	t.Setenv("QM_BUFFERING_DELAY_MS", "")
	rpcStartupStateTimeout = 3 * time.Second
	done := serveBuffering(t)
	r, err := rpcClient("b-1", rpcRequest{Op: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Status.Phase != "idle" || !r.Status.Unprompted || r.Status.SessionID != "b-1" {
		t.Fatalf("recovered start: %+v", r.Status)
	}
	if filepath.Dir(r.Status.SessionFile) != filepath.Join(rpcDir("b-1"), "sessions") {
		t.Fatalf("fresh session outside the worker's sessions dir: %s", r.Status.SessionFile)
	}
	// The first prompt clears the mark and flushes a real session, so the
	// start after that is an ordinary saved-session resume.
	if _, err := rpcClient("b-1", rpcRequest{Op: "prompt", ID: "brief-1", Text: "do the task"}); err != nil {
		t.Fatal(err)
	}
	waitRPC(t, func() bool {
		r, err := rpcClient("b-1", rpcRequest{Op: "status"})
		return err == nil && r.Status.Phase == "idle"
	})
	r, _ = rpcClient("b-1", rpcRequest{Op: "status"})
	if r.Status.Unprompted {
		t.Fatal("prompted worker still marked unprompted")
	}
	if _, err := os.Stat(r.Status.SessionFile); err != nil {
		t.Fatalf("session file after first prompt: %v", err)
	}
	session := r.Status.SessionFile
	stopBuffering(t, done)
	done = serveBuffering(t)
	r, _ = rpcClient("b-1", rpcRequest{Op: "status"})
	if r.Status.SessionFile != session || r.Status.Unprompted {
		t.Fatalf("ordinary resume after recovery: %+v", r.Status)
	}
	stopBuffering(t, done)
}

// The other dead-first-start shape: pi dies before answering get_state at
// all, so status.json has no identity. With the same proof no prompt
// reached it, the next start is fresh under the task's session id.
func TestRPCFirstStartCrashBeforeIdentityRecovers(t *testing.T) {
	bufferingWorker(t)
	shrinkStartupTimeout(t, 3*time.Second)
	t.Setenv("QM_BUFFERING_CRASH", "1")
	if err := rpcServe(Config{}, "b-1"); err == nil {
		t.Fatal("crashed first start succeeded")
	}
	if st := savedRPCStatus(t); st.SessionID != "" || st.SessionFile != "" || st.Phase != "starting" {
		t.Fatalf("status after crash: %+v", st)
	}
	t.Setenv("QM_BUFFERING_CRASH", "")
	done := serveBuffering(t)
	r, err := rpcClient("b-1", rpcRequest{Op: "status"})
	if err != nil || r.Status.SessionID != "b-1" || !r.Status.Unprompted || r.Status.Phase != "idle" {
		t.Fatalf("recovered start: %+v %v", r.Status, err)
	}
	stopBuffering(t, done)
}

// A worker that did run and then lost its session file keeps refusing:
// receipts and an agent_start say a conversation existed, whatever the
// file's absence might suggest. An empty file in its place changes nothing.
func TestRPCMissingSessionWithTranscriptStillRefuses(t *testing.T) {
	bufferingWorker(t)
	shrinkStartupTimeout(t, 3*time.Second)
	done := serveBuffering(t)
	if _, err := rpcClient("b-1", rpcRequest{Op: "prompt", ID: "brief-1", Text: "do the task"}); err != nil {
		t.Fatal(err)
	}
	waitRPC(t, func() bool {
		r, err := rpcClient("b-1", rpcRequest{Op: "status"})
		return err == nil && r.Status.Phase == "idle"
	})
	session := savedRPCStatus(t).SessionFile
	stopBuffering(t, done)
	if err := os.Remove(session); err != nil {
		t.Fatal(err)
	}
	if err := rpcServe(Config{}, "b-1"); err == nil || !strings.Contains(err.Error(), "saved pi session unavailable") {
		t.Fatalf("missing transcript resumed: %v", err)
	}
	if err := os.WriteFile(session, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := rpcServe(Config{}, "b-1"); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Fatalf("empty transcript resumed: %v", err)
	}
	// Receipts pruned by hand don't help either: the event log still shows
	// the turn.
	entries, _ := os.ReadDir(filepath.Join(rpcDir("b-1"), "requests"))
	for _, e := range entries {
		_ = os.Remove(filepath.Join(rpcDir("b-1"), "requests", e.Name()))
	}
	if err := os.Remove(session); err != nil {
		t.Fatal(err)
	}
	if err := rpcServe(Config{}, "b-1"); err == nil || !strings.Contains(err.Error(), "saved pi session unavailable") {
		t.Fatalf("turn in events resumed fresh: %v", err)
	}
}

// Resume finishes the interrupted dispatch: the recovered worker reads its
// brief, not a "continue" for a conversation it never had. A task that
// isn't in_progress keeps its idle worker, with the reason said out loud.
func TestRPCResumeBriefsRecoveredFirstStart(t *testing.T) {
	dir := bufferingWorker(t)
	shrinkStartupTimeout(t, 100*time.Millisecond)
	t.Setenv("QM_BUFFERING_DELAY_MS", "700")
	if err := rpcServe(Config{}, "b-1"); err == nil {
		t.Fatal("first start didn't time out")
	}
	t.Setenv("QM_BUFFERING_DELAY_MS", "")
	rpcStartupStateTimeout = 3 * time.Second
	promptLog := filepath.Join(dir, "prompts.log")
	t.Setenv("QM_BUFFERING_PROMPT_LOG", promptLog)

	var done chan error
	old := startRPCSupervisor
	startRPCSupervisor = func(string) error { done = serveBuffering(t); return nil }
	t.Cleanup(func() { startRPCSupervisor = old })
	task := `[{"id":"b-1","title":"Fix the widget","status":"in_progress","issue_type":"bug","description":"The widget is broken.\n\n## Acceptance\n- The widget works."}]`
	if err := os.WriteFile(filepath.Join(dir, "bin", "tasks-stub"), []byte("#!/bin/sh\nprintf '%s\\n' "+shellQuote(task)+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	msg, err := rpcResume(Config{Operator: "alice"}, "b-1", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "fresh") || !strings.Contains(msg, "brief") {
		t.Fatalf("resume message: %s", msg)
	}
	brief, err := os.ReadFile(promptLog)
	if err != nil || !strings.Contains(string(brief), "Fix the widget") {
		t.Fatalf("brief the worker read: %q %v", brief, err)
	}
	waitRPC(t, func() bool {
		r, err := rpcClient("b-1", rpcRequest{Op: "status"})
		return err == nil && r.Status.Phase == "idle" && !r.Status.Unprompted
	})
	// A second resume is an ordinary reconnection: no second brief.
	msg, err = rpcResume(Config{Operator: "alice"}, "b-1", "alice")
	if err != nil || !strings.Contains(msg, "reconnected") {
		t.Fatalf("second resume: %s %v", msg, err)
	}
	again, _ := os.ReadFile(promptLog)
	if string(again) != string(brief) {
		t.Fatal("second resume briefed the worker again")
	}
	stopBuffering(t, done)
}

func TestRPCResumeRecoveredButNotInProgressSendsNoBrief(t *testing.T) {
	dir := bufferingWorker(t)
	shrinkStartupTimeout(t, 3*time.Second)
	t.Setenv("QM_BUFFERING_CRASH", "1")
	if err := rpcServe(Config{}, "b-1"); err == nil {
		t.Fatal("first start didn't crash")
	}
	t.Setenv("QM_BUFFERING_CRASH", "")
	promptLog := filepath.Join(dir, "prompts.log")
	t.Setenv("QM_BUFFERING_PROMPT_LOG", promptLog)
	var done chan error
	old := startRPCSupervisor
	startRPCSupervisor = func(string) error { done = serveBuffering(t); return nil }
	t.Cleanup(func() { startRPCSupervisor = old })
	task := `[{"id":"b-1","title":"Fix the widget","status":"blocked"}]`
	if err := os.WriteFile(filepath.Join(dir, "bin", "tasks-stub"), []byte("#!/bin/sh\nprintf '%s\\n' "+shellQuote(task)+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	msg, err := rpcResume(Config{Operator: "alice"}, "b-1", "alice")
	if err != nil || !strings.Contains(msg, "blocked") || !strings.Contains(msg, "no brief was sent") {
		t.Fatalf("resume message: %s %v", msg, err)
	}
	if _, err := os.Stat(promptLog); !os.IsNotExist(err) {
		t.Fatal("blocked task's worker got a brief")
	}
	stopBuffering(t, done)
}

// The proof's fences, one broken at a time. The base state is the wedged
// first start exactly as the fleet left it: a phantom session in
// status.json, extension chatter and the late get_state answer in the
// events, nothing else.
func TestRPCUnpromptedFirstStartFences(t *testing.T) {
	events := "{\"type\":\"extension_ui_request\",\"method\":\"setStatus\"}\n" +
		"{\"type\":\"response\",\"id\":\"x\",\"command\":\"get_state\",\"success\":true}\n"
	cases := []struct {
		name   string
		mutate func(t *testing.T, w *rpcWorker, prev *rpcStatus)
		want   bool
	}{
		{"wedged first start", func(t *testing.T, w *rpcWorker, p *rpcStatus) {}, true},
		{"empty session file", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			if err := os.WriteFile(p.SessionFile, nil, 0600); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"no identity", func(t *testing.T, w *rpcWorker, p *rpcStatus) { p.SessionID, p.SessionFile = "", "" }, true},
		{"stopped before any prompt", func(t *testing.T, w *rpcWorker, p *rpcStatus) { p.Phase = "stopped" }, true},
		{"pi crashed before any prompt", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			p.Phase, p.Error = "failed", rpcInterruptedError
		}, true},
		{"recovery died again", func(t *testing.T, w *rpcWorker, p *rpcStatus) { p.SessionFile, p.Unprompted = "", true }, true},
		{"receipt", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			if err := os.WriteFile(filepath.Join(rpcDir("b-1"), "requests", "brief-1.json"), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"turn in events", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			appendRPCEvents(t, "{\"type\":\"agent_start\"}\n")
		}, false},
		{"prompt response in events", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			appendRPCEvents(t, "{\"type\":\"response\",\"id\":\"y\",\"command\":\"prompt\",\"success\":true}\n")
		}, false},
		{"retention gap", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			appendRPCEvents(t, "{\"type\":\""+rpcRetentionGap+"\",\"bytes\":10,\"records\":1}\n")
		}, false},
		{"torn events", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			appendRPCEvents(t, "{\"type\":\"agent_sta")
		}, false},
		{"missing events", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			_ = os.Remove(filepath.Join(rpcDir("b-1"), "events.jsonl"))
		}, false},
		{"unaccounted session file", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			if err := os.WriteFile(filepath.Join(rpcDir("b-1"), "sessions", "other.jsonl"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"session file with content", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			if err := os.WriteFile(p.SessionFile, []byte("{\"type\":\"session\"}\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"rotated", func(t *testing.T, w *rpcWorker, p *rpcStatus) { p.Rotations = 1 }, false},
		{"run started", func(t *testing.T, w *rpcWorker, p *rpcStatus) { p.RunStarted = time.Now() }, false},
		{"dialog error", func(t *testing.T, w *rpcWorker, p *rpcStatus) { p.Error = "unsupported dialog" }, false},
		{"adopted", func(t *testing.T, w *rpcWorker, p *rpcStatus) { w.Adoption = &rpcAdoption{} }, false},
		{"handed off", func(t *testing.T, w *rpcWorker, p *rpcStatus) { w.Handoff = &rpcHandoff{} }, false},
		{"forked", func(t *testing.T, w *rpcWorker, p *rpcStatus) { w.Fork = &rpcFork{} }, false},
		{"suspend record", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			if err := os.WriteFile(rpcSuspendPath("b-1"), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"another session id", func(t *testing.T, w *rpcWorker, p *rpcStatus) { p.SessionID = "someone-else" }, false},
		{"session outside the worker dir", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			p.SessionFile = filepath.Join(stateDir(), "elsewhere", "x_b-1.jsonl")
		}, false},
		{"no identity without a launch intent", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			p.SessionID, p.SessionFile, p.Generation = "", "", ""
		}, false},
		{"no identity but idle", func(t *testing.T, w *rpcWorker, p *rpcStatus) {
			p.SessionID, p.SessionFile, p.Phase = "", "", "idle"
		}, false},
		{"another task's status", func(t *testing.T, w *rpcWorker, p *rpcStatus) { p.Task = "b-2" }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := rpcTestDir(t)
			t.Setenv("QUARTERMASTER_STATE_DIR", dir)
			for _, sub := range []string{"requests", "sessions"} {
				if err := rpcPrivateDir(filepath.Join(rpcDir("b-1"), sub)); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(rpcDir("b-1"), "events.jsonl"), []byte(events), 0600); err != nil {
				t.Fatal(err)
			}
			w := rpcWorker{Task: "b-1", Cwd: dir}
			prev := rpcStatus{Task: "b-1", Phase: "starting", SessionID: "b-1", Seq: 1, Generation: "gen",
				SessionFile: filepath.Join(rpcDir("b-1"), "sessions", "2026-12-19T22-20-20-047Z_b-1.jsonl")}
			tc.mutate(t, &w, &prev)
			if got := rpcUnpromptedFirstStart("b-1", w, prev); got != tc.want {
				t.Fatalf("rpcUnpromptedFirstStart = %v, want %v", got, tc.want)
			}
		})
	}
}

func appendRPCEvents(t *testing.T, line string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(rpcDir("b-1"), "events.jsonl"), os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(line); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

// Recovery itself can die: the attempt clears the phantom session file
// from status.json before starting pi, so a crash before get_state leaves
// a session id with no file on record. That has to stay retryable, or the
// fix just moves the wedge one attempt later.
func TestRPCRecoveryThatDiesAgainStaysRetryable(t *testing.T) {
	bufferingWorker(t)
	shrinkStartupTimeout(t, 100*time.Millisecond)
	t.Setenv("QM_BUFFERING_DELAY_MS", "700")
	if err := rpcServe(Config{}, "b-1"); err == nil {
		t.Fatal("first start didn't time out")
	}
	t.Setenv("QM_BUFFERING_DELAY_MS", "")
	rpcStartupStateTimeout = 3 * time.Second
	t.Setenv("QM_BUFFERING_CRASH", "1")
	if err := rpcServe(Config{}, "b-1"); err == nil {
		t.Fatal("recovery attempt didn't crash")
	}
	if st := savedRPCStatus(t); st.SessionID != "b-1" || st.SessionFile != "" || st.Phase != "starting" {
		t.Fatalf("status after the recovery died: %+v", st)
	}
	t.Setenv("QM_BUFFERING_CRASH", "")
	done := serveBuffering(t)
	r, err := rpcClient("b-1", rpcRequest{Op: "status"})
	if err != nil || r.Status.SessionID != "b-1" || !r.Status.Unprompted || r.Status.Phase != "idle" {
		t.Fatalf("second recovery: %+v %v", r.Status, err)
	}
	stopBuffering(t, done)
}
