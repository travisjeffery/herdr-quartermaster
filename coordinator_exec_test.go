package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestCoordinatorExecFakePi is not a test. Re-run by a test with
// QM_COORD_EXEC_FAKE_PI=1 and pi's arguments after "--", it plays
// `pi --mode rpc` without a model: it answers get_state, runs each prompt as
// a turn (agent_start, message_end, agent_end, agent_settled), queues
// followUp prompts behind a running turn, writes user messages to its
// session file and logs every command it reads to QM_FAKE_PI_LOG. Markers in
// a prompt drive the failure paths: HOLD keeps the turn running until
// QM_FAKE_PI_HOLD_FILE exists, and HOLD-<token> until that file with
// ".<token>" appended does; REJECT refuses the prompt every time and
// FLAKY the first two times; CRASH-BEFORE dies before the prompt reaches
// the session and CRASH-AFTER right after, each once per
// QM_FAKE_PI_CRASH_FILE. QM_FAKE_PI_DIALOG=1 opens an extension dialog on
// the first prompt, and DIALOG in a prompt opens the guard's ask about
// fakeGuardAskCommand each time; QM_FAKE_PI_REFUSE_INBOX=1 refuses every inbox notice,
// and QM_FAKE_PI_REFUSE_RECOVERY=1 the first two recovery notices.
func TestCoordinatorExecFakePi(t *testing.T) {
	if os.Getenv("QM_COORD_EXEC_FAKE_PI") != "1" {
		return
	}
	code := runFakeCoordinatorPi()
	removeChildTestHome()
	os.Exit(code)
}

// TestCoordinatorExecSupervisorProcess is not a test either: re-run with
// QM_COORD_EXEC_SUPERVISOR=1 it is a supervisor process driving the fake pi,
// for tests that need to kill one.
func TestCoordinatorExecSupervisorProcess(t *testing.T) {
	if os.Getenv("QM_COORD_EXEC_SUPERVISOR") != "1" {
		return
	}
	// TestMain cleared the state dir; the parent passes its own separately.
	os.Setenv("QUARTERMASTER_STATE_DIR", os.Getenv("QM_COORD_EXEC_STATE"))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	err := serveCoordinatorExec(ctx, fakeCoordinatorExecOptions(nil))
	stop()
	removeChildTestHome()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// removeChildTestHome removes the scratch HOME a re-run test binary's
// TestMain made, which its os.Exit skips.
func removeChildTestHome() {
	if h := os.Getenv("HOME"); strings.HasPrefix(filepath.Base(h), "quartermaster-test-home") {
		_ = os.RemoveAll(h)
	}
}

func runFakeCoordinatorPi() int {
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
		b, _ := json.Marshal(v)
		logMu.Lock()
		defer logMu.Unlock()
		f, err := os.OpenFile(os.Getenv("QM_FAKE_PI_LOG"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		_, _ = f.Write(append(b, '\n'))
		_ = f.Close()
	}
	logRec(map[string]any{"argv": args, "pid": os.Getpid()})

	session := arg("--session")
	if session == "" {
		session = filepath.Join(arg("--session-dir"), fmt.Sprintf("session-%d.jsonl", os.Getpid()))
	}
	sessionID := fmt.Sprintf("fake-%d", os.Getpid())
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
		b, _ := json.Marshal(map[string]any{"type": "message", "message": map[string]any{"role": "user", "content": []map[string]string{{"type": "text", "text": msg}}}})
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
	crashNow := func(marker string) bool {
		f := os.Getenv("QM_FAKE_PI_CRASH_FILE") + "." + marker
		if _, err := os.Stat(f); err == nil {
			return false
		}
		_ = os.WriteFile(f, nil, 0o600)
		return true
	}
	hold := func(msg string) {
		file := os.Getenv("QM_FAKE_PI_HOLD_FILE")
		if m := fakePiHoldTokenRE.FindStringSubmatch(msg); m != nil {
			file += "." + m[1]
		} else if !strings.Contains(msg, "HOLD") {
			return
		}
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(file); err == nil {
				return
			}
		}
	}

	var mu sync.Mutex
	streaming := false
	var followUps, steering []string
	queueUpdate := func() {
		mu.Lock()
		q := append([]string{}, steering...)
		mu.Unlock()
		emit(map[string]any{"type": "queue_update", "steering": q, "followUp": []string{}})
	}
	var runs sync.WaitGroup
	var turn func(string)
	turn = func(msg string) {
		persist(msg)
		hold(msg)
		first, _, _ := strings.Cut(msg, "\n")
		emit(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "content": []map[string]string{{"type": "text", "text": "ack " + first}}}})
		// Like pi, deliver queued steers before the next model call, unless
		// the fixture leaves them stranded for the supervisor to take back.
		for os.Getenv("QM_FAKE_PI_STRAND_STEER") != "1" {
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
			head, _, _ := strings.Cut(next, "\n")
			emit(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "content": []map[string]string{{"type": "text", "text": "ack steer " + head}}}})
		}
		if strings.Contains(msg, "FIXTURE-OVERFLOW") {
			emit(map[string]any{"type": "compaction_end", "reason": "overflow", "errorMessage": "compaction provider unavailable", "willRetry": false, "aborted": false})
		}
		emit(map[string]any{"type": "agent_end"})
		mu.Lock()
		if len(followUps) > 0 {
			next := followUps[0]
			followUps = followUps[1:]
			mu.Unlock()
			turn(next)
			return
		}
		streaming = false
		mu.Unlock()
		emit(map[string]any{"type": "agent_settled", "aborted": false})
	}
	dialogSent := false
	flakes, recoveryRefusals, guardAsks := 0, 0, 0
	sessionSeq := 0
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	for sc.Scan() {
		var req map[string]any
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		req["pid"] = os.Getpid()
		logRec(req)
		typ, _ := req["type"].(string)
		id, _ := req["id"].(string)
		msg, _ := req["message"].(string)
		behavior, _ := req["streamingBehavior"].(string)
		switch typ {
		case "get_session_stats":
			var usage map[string]any
			if file := os.Getenv("QM_FAKE_PI_USAGE"); file != "" {
				b, _ := os.ReadFile(file)
				_ = json.Unmarshal(b, &usage)
			}
			sampleID := sessionID
			if id, ok := usage["forSession"].(string); ok {
				sampleID = id
			}
			respond(id, typ, map[string]any{"sessionId": sampleID, "sessionFile": session, "contextUsage": usage})
		case "steer":
			// pi queues a steer whether or not a run is going; it never
			// starts one.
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
		case "compact":
			emit(map[string]any{"type": "compaction_start", "reason": "manual"})
			respond(id, typ, map[string]any{"summary": "fixture summary", "tokensBefore": 60000, "estimatedTokensAfter": 20000})
			emit(map[string]any{"type": "compaction_end", "reason": "manual", "aborted": false, "willRetry": false})
		case "new_session":
			if os.Getenv("QM_FAKE_PI_NEW_SESSION_CANCEL") == "1" {
				respond(id, typ, map[string]any{"cancelled": true})
				continue
			}
			if os.Getenv("QM_FAKE_PI_NEW_SESSION_FAIL") == "1" {
				emit(map[string]any{"type": "response", "id": id, "command": typ, "success": false, "error": "fixture new_session failed"})
				continue
			}
			mu.Lock()
			busy := streaming
			mu.Unlock()
			if busy {
				emit(map[string]any{"type": "response", "id": id, "command": typ, "success": false, "error": "agent is streaming"})
				continue
			}
			sessionSeq++
			dir := arg("--session-dir")
			if dir == "" {
				dir = filepath.Dir(session)
			}
			sessionID = fmt.Sprintf("fake-%d-%d", os.Getpid(), sessionSeq)
			session = filepath.Join(dir, fmt.Sprintf("session-%d-%d.jsonl", os.Getpid(), sessionSeq))
			// Real pi writes the session file at its first entry, not at
			// new_session; QM_FAKE_PI_LAZY_SESSION_FILE reproduces that.
			if os.Getenv("QM_FAKE_PI_LAZY_SESSION_FILE") != "1" {
				h, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": sessionID})
				_ = os.WriteFile(session, append(h, '\n'), 0o600)
			}
			emit(map[string]any{"type": "session_start", "reason": "new", "sessionId": sessionID, "sessionFile": session})
			respond(id, typ, map[string]any{"cancelled": false})
		case "get_state":
			if strings.HasPrefix(id, "exec-state-") {
				if _, err := os.Stat(os.Getenv("QM_FAKE_PI_START_FAIL")); err == nil {
					return 7
				}
			}
			// A task coordinator's start can be held while the file
			// QM_FAKE_PI_LANE_GATE exists.
			if path := os.Getenv("QM_FAKE_PI_LANE_GATE"); path != "" && strings.HasPrefix(id, "lane-state-") {
				for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
					if _, err := os.Stat(path); err != nil {
						break
					}
				}
			}
			mu.Lock()
			busy := streaming
			mu.Unlock()
			pending := 0
			if path := os.Getenv("QM_FAKE_PI_PENDING"); path != "" {
				if _, err := os.Stat(path); err == nil {
					pending = 1
				}
			}
			respond(id, typ, map[string]any{"sessionId": sessionID, "sessionFile": session, "isStreaming": busy, "isCompacting": false, "pendingMessageCount": pending})
		case "prompt":
			if strings.Contains(msg, "CRASH-BEFORE") && crashNow("before") {
				return 3
			}
			if strings.Contains(msg, "CRASH-AFTER") && crashNow("after") {
				persist(msg)
				return 4
			}
			flaky := strings.Contains(msg, "FLAKY") && flakes < 2
			if flaky {
				flakes++
			}
			refuseInbox := os.Getenv("QM_FAKE_PI_REFUSE_INBOX") == "1" && strings.HasPrefix(msg, coordinatorExecInboxTag)
			refuseRecovery := os.Getenv("QM_FAKE_PI_REFUSE_RECOVERY") == "1" && strings.HasPrefix(msg, coordinatorExecRecoveryTag) && recoveryRefusals < 2
			if refuseRecovery {
				recoveryRefusals++
			}
			if strings.Contains(msg, "REJECT") || flaky || refuseInbox || refuseRecovery {
				emit(map[string]any{"type": "response", "id": id, "command": typ, "success": false, "error": "fixture refusal"})
				continue
			}
			if os.Getenv("QM_FAKE_PI_DIALOG") == "1" && !dialogSent {
				dialogSent = true
				emit(map[string]any{"type": "extension_ui_request", "id": "ui-1", "method": "confirm", "title": "Allow it?"})
			}
			if strings.Contains(msg, "DIALOG") {
				guardAsks++
				emit(map[string]any{"type": "extension_ui_request", "id": fmt.Sprintf("ui-guard-%d", guardAsks), "method": "select",
					"title": fakeGuardAskTitle, "options": []string{"Yes, run it", "No, block it"}})
			}
			mu.Lock()
			if streaming {
				if behavior != "followUp" {
					mu.Unlock()
					emit(map[string]any{"type": "response", "id": id, "command": typ, "success": false, "error": "agent is streaming"})
					continue
				}
				followUps = append(followUps, msg)
				mu.Unlock()
				respond(id, typ, map[string]any{"disposition": "queued"})
				continue
			}
			streaming = true
			mu.Unlock()
			emit(map[string]any{"type": "agent_start"})
			respond(id, typ, map[string]any{"disposition": "started"})
			runs.Add(1)
			go func() {
				defer runs.Done()
				turn(msg)
			}()
		}
	}
	// An isolated crash test can pause the old child after restart committed.
	if path := os.Getenv("QM_FAKE_PI_EOF_GATE"); path != "" {
		for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(path); err != nil {
				break
			}
		}
	}
	// stdin EOF: like pi, finish the running turn before exiting.
	runs.Wait()
	return 0
}

// fakePiHoldTokenRE is the HOLD-<token> marker: a hold released on its own.
var fakePiHoldTokenRE = regexp.MustCompile(`HOLD-([a-z0-9]+)`)

// fakeGuardAskTitle is the guard's ask the fake pi raises for DIALOG, as
// pi/quartermaster.ts words it.
const fakeGuardAskTitle = layer2GuardAskTitle + "\nkubectl delete ns scratch\nthis needs a human"

// fakeCoordinatorExecOptions starts this test binary as the fake pi.
func fakeCoordinatorExecOptions(env []string) coordinatorExecOptions {
	var base []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "QM_COORD_EXEC_") {
			base = append(base, kv)
		}
	}
	base = append(base, "QM_COORD_EXEC_FAKE_PI=1", "QM_TEST_KEEP_TMPDIR=1")
	return coordinatorExecOptions{
		Command:      []string{os.Args[0], "-test.run=^TestCoordinatorExecFakePi$", "--"},
		Args:         []string{"--model", "fake/model"},
		Env:          append(base, env...),
		StartTimeout: 20 * time.Second,
		// Tasks here are not beads; read none, rather than run bd.
		TaskResources: func(string) ([]string, error) { return nil, nil },
	}
}

type execHarness struct {
	t     *testing.T
	state string
	log   string
	hold  string
	opts  coordinatorExecOptions

	mu       sync.Mutex
	terminal []Delegation
}

// newExecHarness points the state dir at a short scratch path (the control
// socket must fit in a sun_path) and prepares a fake pi.
func newExecHarness(t *testing.T, env ...string) *execHarness {
	t.Helper()
	state, err := os.MkdirTemp("", "qx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	h := &execHarness{t: t, state: state, log: filepath.Join(state, "fake-pi.log"), hold: filepath.Join(state, "release")}
	h.opts = fakeCoordinatorExecOptions(append([]string{
		"QM_FAKE_PI_LOG=" + h.log,
		"QM_FAKE_PI_HOLD_FILE=" + h.hold,
		"QM_FAKE_PI_CRASH_FILE=" + filepath.Join(state, "crash"),
	}, env...))
	h.opts.OnTerminal = func(d Delegation) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.terminal = append(h.terminal, d)
		return nil
	}
	return h
}

type execRun struct {
	done chan struct{}
	err  error
}

func (r *execRun) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-r.done:
		return r.err
	case <-time.After(30 * time.Second):
		t.Fatal("supervisor did not exit")
		return nil
	}
}

// start runs a supervisor in this process until the test ends, once its
// socket answers.
func (h *execHarness) start() *execRun {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	run := &execRun{done: make(chan struct{})}
	go func() {
		run.err = serveCoordinatorExec(ctx, h.opts)
		close(run.done)
	}()
	h.t.Cleanup(func() {
		cancel()
		select {
		case <-run.done:
		case <-time.After(30 * time.Second):
		}
	})
	execEventually(h.t, "the supervisor answers status", func() bool {
		select {
		case <-run.done:
			h.t.Fatalf("supervisor exited during start: %v", run.err)
		default:
		}
		_, err := coordinatorExecCall(coordinatorExecRequest{Op: "status"})
		return err == nil
	})
	return run
}

func (h *execHarness) release() {
	h.t.Helper()
	if err := os.WriteFile(h.hold, nil, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// records is every line the fake pis logged: their argv and each command.
func (h *execHarness) records() []map[string]any {
	b, _ := os.ReadFile(h.log)
	var out []map[string]any
	for _, line := range strings.Split(string(b), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func (h *execHarness) prompts() []string {
	var out []string
	for _, r := range h.records() {
		if r["type"] == "prompt" {
			msg, _ := r["message"].(string)
			out = append(out, msg)
		}
	}
	return out
}

// deliveries counts delegation prompts for id, leaving out recovery
// notices that only mention it.
func (h *execHarness) deliveries(id string) int {
	n := 0
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecDelegationTag) && strings.Contains(p, `"delegation_id":"`+id+`"`) {
			n++
		}
	}
	return n
}

func (h *execHarness) launches() [][]string {
	var out [][]string
	for _, r := range h.records() {
		raw, ok := r["argv"].([]any)
		if !ok {
			continue
		}
		var argv []string
		for _, a := range raw {
			s, _ := a.(string)
			argv = append(argv, s)
		}
		out = append(out, argv)
	}
	return out
}

func (h *execHarness) terminalHooks() []Delegation {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.terminal)
}

func execEventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func execStatus(t *testing.T) coordinatorExecStatus {
	t.Helper()
	st, err := coordinatorExecStatusNow()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func delegationState(t *testing.T, id string) string {
	t.Helper()
	d, err := GetDelegation(id)
	if err != nil {
		t.Fatal(err)
	}
	return d.State
}

func mustEnqueue(t *testing.T, d Delegation) coordinatorExecReply {
	t.Helper()
	r, err := enqueueCoordinatorExecDelegation(d)
	if err != nil {
		t.Fatalf("enqueue %s: %v", d.ID, err)
	}
	return r
}

func TestCoordinatorExecDeliversDelegationsAcrossTurns(t *testing.T) {
	h := newExecHarness(t)
	run := h.start()

	st := execStatus(t)
	if !st.Alive || st.Phase != execPhaseIdle || st.Busy || st.Backend != rpcBackend || st.PID != os.Getpid() || st.ChildPID <= 0 ||
		st.SessionFile == "" || st.SessionID == "" || st.Socket != coordinatorExecSocket() || st.TranscriptPath != coordinatorExecTranscriptPath() {
		t.Fatalf("status after start = %+v", st)
	}
	if fi, err := os.Stat(coordinatorExecSocket() + ".token"); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("token: %v %v", fi, err)
	}
	if fi, err := os.Stat(coordinatorExecSocket()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket: %v %v", fi, err)
	}

	first := mustCreateDelegation(t, DelegationRequest{Goal: "Merge the green release PRs HOLD", Bead: "b-1"})
	if r := mustEnqueue(t, first); r.Queued || r.Deduped || r.Receipt == nil || r.Receipt.State != execReceiptPending {
		t.Fatalf("first enqueue = %+v", r)
	}
	execEventually(t, "the first delegation is running in a held turn", func() bool {
		return h.deliveries(first.ID) == 1 && delegationState(t, first.ID) == DelegationRunning && execStatus(t).Busy
	})
	if p := h.prompts()[0]; !strings.Contains(p, "Goal:\nMerge the green release PRs HOLD") || !strings.Contains(p, "Focus bead: b-1") ||
		!strings.Contains(p, "quartermaster coordinator reply "+first.ID+" --status done") {
		t.Fatalf("delegation prompt = %q", p)
	}

	// Mid-turn, the next delegation waits in the supervisor, not in pi.
	second := mustCreateDelegation(t, DelegationRequest{Goal: "Then close the stale beads"})
	if r := mustEnqueue(t, second); !r.Queued {
		t.Fatalf("second enqueue during a turn = %+v, want queued", r)
	}
	time.Sleep(50 * time.Millisecond)
	if st := execStatus(t); st.Pending != 1 || !st.Busy || st.Phase != execPhaseBusy || st.ActiveDelegations != 2 {
		t.Fatalf("status mid-turn = %+v", st)
	}
	if h.deliveries(second.ID) != 0 {
		t.Fatal("second delegation was sent while pi was mid-turn")
	}

	h.release()
	execEventually(t, "the second delegation is delivered and both turns settle", func() bool {
		st := execStatus(t)
		return h.deliveries(second.ID) == 1 && delegationState(t, second.ID) == DelegationRunning && !st.Busy && st.Pending == 0 && st.InFlight == ""
	})
	if again := mustEnqueue(t, first); !again.Deduped || again.Receipt.State != execReceiptAccepted || !again.Receipt.Applied {
		t.Fatalf("re-enqueue = %+v, want the accepted receipt", again)
	}
	if n := h.deliveries(first.ID); n != 1 {
		t.Fatalf("first delegation delivered %d times", n)
	}

	// One persistent pi session carried both turns.
	launches := h.launches()
	if len(launches) != 1 {
		t.Fatalf("pi started %d times, want once", len(launches))
	}
	argv := strings.Join(launches[0], " ")
	if !strings.Contains(argv, "--model fake/model --mode rpc --session-dir "+filepath.Join(coordinatorExecDir(), "sessions")) {
		t.Fatalf("pi argv = %q", argv)
	}
	st = execStatus(t)
	if !sessionHasDelegation(st.SessionFile, first.ID) || !sessionHasDelegation(st.SessionFile, second.ID) {
		t.Fatal("the session does not hold both delegation prompts")
	}
	if sessionHasDelegation(st.SessionFile, "dlg-000000000000") {
		t.Fatal("sessionHasDelegation matched an unknown id")
	}

	m, err := loadCoordinatorExecMeta()
	if err != nil {
		t.Fatal(err)
	}
	if m.Backend != rpcBackend || m.PID != os.Getpid() || m.ChildPID <= 0 || m.Socket == "" || m.SessionFile != st.SessionFile ||
		m.TranscriptPath == "" || m.StartedAt.IsZero() || m.LastTurnAt.IsZero() || m.Phase != execPhaseIdle {
		t.Fatalf("exec.json = %+v", m)
	}

	lines, err := tailCoordinatorExec(3)
	if err != nil || len(lines) != 3 || !strings.Contains(lines[2], `"type":"agent_settled"`) {
		t.Fatalf("tail = %q, %v", lines, err)
	}
	for _, l := range lines {
		var rec struct {
			Q struct {
				At time.Time `json:"at"`
			} `json:"_quartermaster"`
		}
		if json.Unmarshal([]byte(l), &rec) != nil || rec.Q.At.IsZero() {
			t.Fatalf("transcript line not stamped: %q", l)
		}
	}

	if err := stopCoordinatorExec(20 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := run.wait(t); err != nil {
		t.Fatalf("serve after stop = %v", err)
	}
	m, _ = loadCoordinatorExecMeta()
	if m.Phase != execPhaseStopped || m.ChildPID != 0 {
		t.Fatalf("exec.json after stop = %+v", m)
	}
	for _, p := range []string{coordinatorExecSocket(), coordinatorExecSocket() + ".token"} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind after stop", filepath.Base(p))
		}
	}
	if st := execStatus(t); st.Alive || st.Stale || st.Phase != execPhaseStopped || st.ActiveDelegations != 2 {
		t.Fatalf("status after stop = %+v", st)
	}
	if lines, err := tailCoordinatorExec(1); err != nil || len(lines) != 1 {
		t.Fatalf("tail with the supervisor down = %q, %v", lines, err)
	}
	if err := stopCoordinatorExec(time.Second); err != nil {
		t.Fatalf("stopping a stopped supervisor = %v", err)
	}
}

func TestCoordinatorExecConcurrentKeyDeliversOnce(t *testing.T) {
	h := newExecHarness(t)
	h.start()
	const n = 16
	type result struct {
		created  Delegation
		enqueued coordinatorExecReply
		err      error
	}
	results := make(chan result, n)
	start := make(chan struct{})
	for range n {
		go func() {
			<-start
			d, err := CreateDelegation(DelegationRequest{Key: "ask-1", Goal: "Triage the review queue"}, time.Time{})
			if err != nil {
				results <- result{err: err}
				return
			}
			r, err := enqueueCoordinatorExecDelegation(d)
			results <- result{d, r, err}
		}()
	}
	close(start)
	var id string
	created, enqueued := 0, 0
	for range n {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		if id == "" {
			id = r.created.ID
		}
		if r.created.ID != id {
			t.Fatalf("callers got %s and %s", r.created.ID, id)
		}
		if !r.created.Deduped {
			created++
		}
		if !r.enqueued.Deduped {
			enqueued++
		}
	}
	if created != 1 || enqueued != 1 {
		t.Fatalf("%d creations and %d enqueues took effect, want 1 each", created, enqueued)
	}
	execEventually(t, "the delegation runs", func() bool {
		return delegationState(t, id) == DelegationRunning && !execStatus(t).Busy
	})
	if got := h.deliveries(id); got != 1 {
		t.Fatalf("pi got the delegation %d times, want once", got)
	}
}

func TestCoordinatorExecRefusesBadRequests(t *testing.T) {
	h := newExecHarness(t)
	h.start()
	c, ok := coordinatorExecDial()
	if !ok {
		t.Fatal("no live socket")
	}
	c.token = "not-the-token"
	if _, err := c.call(coordinatorExecRequest{Op: "status"}); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("wrong token: %v", err)
	}
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "launch-missiles"}); err == nil || !strings.Contains(err.Error(), "unknown operation") {
		t.Fatalf("unknown op: %v", err)
	}
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "enqueue_delegation", DelegationID: "dlg-000000000000"}); err == nil {
		t.Fatal("enqueued a delegation that does not exist")
	}
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "enqueue_delegation", DelegationID: "../../x"}); err == nil {
		t.Fatal("enqueued an invalid id")
	}
	d := mustCreateDelegation(t, DelegationRequest{Goal: "the real goal", Bead: "b-1"})
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "enqueue_delegation", DelegationID: d.ID, Goal: "a different goal"}); err == nil {
		t.Fatal("enqueued with a goal that does not match the store")
	}
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "enqueue_delegation", DelegationID: d.ID, Bead: "b-2"}); err == nil {
		t.Fatal("enqueued with a bead that does not match the store")
	}
	canceled := mustCreateDelegation(t, DelegationRequest{Goal: "never mind"})
	if _, err := CancelDelegation(canceled.ID, "", "desk", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := enqueueCoordinatorExecDelegation(canceled); err == nil || !strings.Contains(err.Error(), "already finished") {
		t.Fatalf("enqueue canceled: %v", err)
	}
	elsewhere := mustCreateDelegation(t, DelegationRequest{Goal: "handled elsewhere"})
	if _, err := TransitionDelegation(elsewhere.ID, DelegationRunning, "", "herdr", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := enqueueCoordinatorExecDelegation(elsewhere); err == nil || !strings.Contains(err.Error(), "not queued") {
		t.Fatalf("enqueue running: %v", err)
	}
	if _, _, err := notifyCoordinatorExecInbox("12"); err == nil {
		t.Fatal("accepted a malformed inbox cursor")
	}
	if err := serveCoordinatorExec(context.Background(), h.opts); !errors.Is(err, errCoordinatorExecRunning) {
		t.Fatalf("second supervisor: %v, want errCoordinatorExecRunning", err)
	}
	if h.deliveries(d.ID)+h.deliveries(canceled.ID)+h.deliveries(elsewhere.ID) != 0 {
		t.Fatal("a refused request reached pi")
	}
}

// fastExecBackoff shortens the pause after a refusal for one test.
func fastExecBackoff(t *testing.T, d time.Duration) {
	t.Helper()
	old := coordinatorExecBackoffBase
	coordinatorExecBackoffBase = d
	t.Cleanup(func() { coordinatorExecBackoffBase = old })
}

func TestCoordinatorExecBackoff(t *testing.T) {
	fastExecBackoff(t, time.Second)
	for n, want := range map[int]time.Duration{0: time.Second, 1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 7: time.Minute, 100: time.Minute} {
		if got := coordinatorExecBackoff(n); got != want {
			t.Errorf("backoff after %d refusals = %s, want %s", n, got, want)
		}
	}
}

func TestCoordinatorExecRefusedDeliveryRetriesThenBlocks(t *testing.T) {
	fastExecBackoff(t, 5*time.Millisecond)
	h := newExecHarness(t)
	h.start()
	d := mustCreateDelegation(t, DelegationRequest{Goal: "pi will REJECT this"})
	mustEnqueue(t, d)
	// Notified is its own event, appended once the terminal hook has told
	// the desk, after the delegation turns blocked: wait for both.
	execEventually(t, "the refused delegation ends blocked and notified", func() bool {
		got, err := GetDelegation(d.ID)
		return err == nil && got.State == DelegationBlocked && got.Notified
	})
	got, _ := GetDelegation(d.ID)
	if got.Error != "fixture refusal" || !got.Notified || got.Canceled || got.Summary != fmt.Sprintf("pi refused the delegation %d times", coordinatorExecMaxRefusals) {
		t.Fatalf("blocked delegation = %+v", got)
	}
	if n := h.deliveries(d.ID); n != coordinatorExecMaxRefusals {
		t.Fatalf("pi was offered it %d times, want %d", n, coordinatorExecMaxRefusals)
	}
	execEventually(t, "the hook ran", func() bool { return len(h.terminalHooks()) == 1 })
	if hooks := h.terminalHooks(); hooks[0].ID != d.ID || hooks[0].State != DelegationBlocked {
		t.Fatalf("terminal hook got %+v", hooks)
	}
	// The queue keeps moving after a refusal.
	next := mustCreateDelegation(t, DelegationRequest{Goal: "an ordinary request"})
	mustEnqueue(t, next)
	execEventually(t, "the next delegation runs", func() bool { return delegationState(t, next.ID) == DelegationRunning })
}

func TestCoordinatorExecTransientRefusalRecovers(t *testing.T) {
	fastExecBackoff(t, 5*time.Millisecond)
	h := newExecHarness(t)
	h.start()
	d := mustCreateDelegation(t, DelegationRequest{Goal: "pi is FLAKY at first (compacting)"})
	mustEnqueue(t, d)
	execEventually(t, "the third offer is accepted", func() bool {
		if delegationState(t, d.ID) != DelegationRunning {
			return false
		}
		r, err := loadCoordinatorExecReceipt(d.ID)
		return err == nil && r.Applied
	})
	if r, _ := loadCoordinatorExecReceipt(d.ID); r.Refusals != 2 || r.State != execReceiptAccepted || !r.Applied {
		t.Fatalf("receipt = %+v", r)
	}
	if n := h.deliveries(d.ID); n != 3 {
		t.Fatalf("offered %d times, want 3", n)
	}
	execEventually(t, "the refusal error clears", func() bool { return execStatus(t).Error == "" })
	if len(h.terminalHooks()) != 0 {
		t.Fatal("a delegation pi took in the end ran the terminal hook")
	}
}

func TestCoordinatorExecRefusedInboxBacksOff(t *testing.T) {
	fastExecBackoff(t, 100*time.Millisecond)
	h := newExecHarness(t, "QM_FAKE_PI_REFUSE_INBOX=1")
	h.start()
	inbox := func() int {
		n := 0
		for _, p := range h.prompts() {
			if strings.HasPrefix(p, coordinatorExecInboxTag) {
				n++
			}
		}
		return n
	}
	if _, _, err := notifyCoordinatorExecInbox("1764775445000000005"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	// Offers at 0, 100ms, 300ms and 700ms: three in this window, never a spin.
	if n := inbox(); n < 2 || n > 5 {
		t.Fatalf("%d inbox notices in 600ms after one refusal, want a few with backoff", n)
	}
	st := execStatus(t)
	if !strings.HasPrefix(st.Error, "pi refused inbox-1764775445000000005") || st.InboxThrough != "" {
		t.Fatalf("status = %+v", st)
	}
	// Delegations keep moving while inbox notices wait out their pause.
	d := mustCreateDelegation(t, DelegationRequest{Goal: "unaffected"})
	mustEnqueue(t, d)
	execEventually(t, "the delegation runs", func() bool { return delegationState(t, d.ID) == DelegationRunning })
}

func TestCoordinatorExecRefusedRecoveryNoticeIsRetried(t *testing.T) {
	fastExecBackoff(t, 10*time.Millisecond)
	h := newExecHarness(t)
	h.start()
	d := mustCreateDelegation(t, DelegationRequest{Goal: "open across a restart"})
	mustEnqueue(t, d)
	execEventually(t, "the delegation runs", func() bool {
		return delegationState(t, d.ID) == DelegationRunning && !execStatus(t).Busy
	})
	if err := stopCoordinatorExec(20 * time.Second); err != nil {
		t.Fatal(err)
	}
	h.opts.Env = append(h.opts.Env, "QM_FAKE_PI_REFUSE_RECOVERY=1")
	h.start()
	notices := func() int {
		n := 0
		for _, p := range h.prompts() {
			if strings.HasPrefix(p, coordinatorExecRecoveryTag) && strings.Contains(p, d.ID) {
				n++
			}
		}
		return n
	}
	execEventually(t, "the notice is offered until pi takes it", func() bool {
		st := execStatus(t)
		return notices() == 3 && st.Error == "" && !st.Busy
	})
	time.Sleep(100 * time.Millisecond)
	if n := notices(); n != 3 {
		t.Fatalf("recovery notice offered %d times, want 3 (two refusals, then accepted)", n)
	}
}

// A delegation that finishes while the recovery notice waits out a refusal
// is not announced as open when the notice finally goes.
func TestCoordinatorExecRecoveryNoticeRebuiltAtSend(t *testing.T) {
	fastExecBackoff(t, 300*time.Millisecond)
	h := newExecHarness(t)
	h.start()
	finishes := mustCreateDelegation(t, DelegationRequest{Goal: "finishes while the notice waits"})
	open := mustCreateDelegation(t, DelegationRequest{Goal: "still open", Bead: "b-4"})
	mustEnqueue(t, finishes)
	mustEnqueue(t, open)
	execEventually(t, "both delegations run", func() bool {
		return delegationState(t, finishes.ID) == DelegationRunning && delegationState(t, open.ID) == DelegationRunning && !execStatus(t).Busy
	})
	if err := stopCoordinatorExec(20 * time.Second); err != nil {
		t.Fatal(err)
	}
	h.opts.Env = append(h.opts.Env, "QM_FAKE_PI_REFUSE_RECOVERY=1")
	h.start()
	notices := func() []string {
		var out []string
		for _, p := range h.prompts() {
			if strings.HasPrefix(p, coordinatorExecRecoveryTag) {
				out = append(out, p)
			}
		}
		return out
	}
	execEventually(t, "the first notice is offered", func() bool { return len(notices()) >= 1 })
	if _, err := ReplyDelegation(finishes.ID, DelegationReply{State: DelegationDone, Summary: "done meanwhile", By: "pi"}, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "pi takes the notice", func() bool {
		st := execStatus(t)
		return len(notices()) == 3 && st.Error == "" && !st.Busy
	})
	got := notices()
	if !strings.Contains(got[0], finishes.ID) || !strings.Contains(got[0], open.ID) {
		t.Fatalf("first notice = %q, want both delegations", got[0])
	}
	for _, n := range got[1:] {
		if strings.Contains(n, finishes.ID) || !strings.Contains(n, open.ID+" (bead b-4)") {
			t.Fatalf("notice after the delegation finished = %q, want only %s", n, open.ID)
		}
	}
}

func TestCoordinatorExecRecoveryNoticeNamesOnlyOpenDelegations(t *testing.T) {
	delegationStateDir(t)
	start := func(goal, bead string) Delegation {
		t.Helper()
		d := mustCreateDelegation(t, DelegationRequest{Goal: goal, Bead: bead})
		d, err := TransitionDelegation(d.ID, DelegationRunning, "delivered", coordinatorExecActor, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	running := start("still going", "b-1")
	done := start("finished meanwhile", "")
	parked := start("waits on the operator", "")
	gone := Delegation{ID: "dlg-000000000000", Goal: "no longer stored"}
	recorded := []Delegation{running, done, parked, gone}
	if _, err := ReplyDelegation(done.ID, DelegationReply{State: DelegationDone, Summary: "shipped", By: "pi"}, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := TransitionDelegation(parked.ID, DelegationParked, "asked on the bead", "pi", time.Time{}); err != nil {
		t.Fatal(err)
	}
	notice := coordinatorExecRecoveryNotice(recorded)
	if !strings.HasPrefix(notice, coordinatorExecRecoveryTag+` {"delegation_ids":["`+running.ID+`"]}`) || !strings.Contains(notice, running.ID+" (bead b-1)") {
		t.Fatalf("notice = %q, want only %s", notice, running.ID)
	}
	for _, id := range []string{done.ID, parked.ID, gone.ID} {
		if strings.Contains(notice, id) {
			t.Fatalf("notice names %s, which is no longer open: %q", id, notice)
		}
	}

	// Due with something to say: build the notice before pressure preflight.
	s := &coordinatorExec{recovery: recorded}
	s.mu.Lock()
	reqID, text, held := s.takeRecoveryLocked(time.Now())
	s.mu.Unlock()
	if reqID == "" || held || text != notice || s.inflight != "" {
		t.Fatalf("take = %q %v, inflight %q", reqID, held, s.inflight)
	}
	// Due with nothing left open: dropped, not sent.
	if _, err := ReplyDelegation(running.ID, DelegationReply{State: DelegationDone, Summary: "shipped too", By: "pi"}, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	s = &coordinatorExec{recovery: recorded, recoveryRefusal: 2}
	s.mu.Lock()
	reqID, _, held = s.takeRecoveryLocked(time.Now())
	s.mu.Unlock()
	if reqID != "" || held || s.recovery != nil || s.recoveryRefusal != 0 || s.inflight != "" {
		t.Fatalf("take with nothing open = %q %v, recovery %v", reqID, held, s.recovery)
	}
	// Paused: not yet.
	s = &coordinatorExec{recovery: recorded, recoveryHold: time.Now().Add(time.Hour)}
	s.mu.Lock()
	reqID, _, held = s.takeRecoveryLocked(time.Now())
	s.mu.Unlock()
	if reqID != "" || held || len(s.recovery) != len(recorded) {
		t.Fatalf("take while paused = %q %v, recovery %v", reqID, held, s.recovery)
	}
}

func TestCoordinatorExecRecycledPIDDoesNotBlockStart(t *testing.T) {
	h := newExecHarness(t)
	start := processStartTime(os.Getpid())
	if start == "" {
		t.Skip("no process start times here")
	}
	if err := saveCoordinatorExecMeta(coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseBusy, ChildPID: os.Getpid(), ChildStart: start}); err != nil {
		t.Fatal(err)
	}
	if err := serveCoordinatorExec(context.Background(), h.opts); !errors.Is(err, errCoordinatorExecRunning) {
		t.Fatalf("serve while the previous pi lives = %v, want errCoordinatorExecRunning", err)
	}
	// The same PID, now another process (a reboot or crash recycled it).
	if err := saveCoordinatorExecMeta(coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseBusy, ChildPID: os.Getpid(), ChildStart: start + "0"}); err != nil {
		t.Fatal(err)
	}
	h.start()
	if !sameProcess(os.Getpid(), start) || sameProcess(os.Getpid(), start+"0") || !sameProcess(os.Getpid(), "") || sameProcess(deadPID(t), "") {
		t.Fatal("sameProcess misjudges a process")
	}
	// Where /proc is missing (macOS), ps supplies the start time.
	if ps := psStartTime(os.Getpid()); ps != "" {
		if !sameProcess(os.Getpid(), "ps:"+ps) || sameProcess(os.Getpid(), "ps:Thu Jan  1 00:00:00 1970") {
			t.Fatal("sameProcess misjudges a ps start time")
		}
	}
	// A start time read one way is never compared with one read the other.
	if got := processStartTimeLike(os.Getpid(), "unknown:1"); got != "" {
		t.Fatalf("processStartTimeLike with an unknown source = %q", got)
	}
}

func TestCoordinatorExecReplyRunsTerminalCallback(t *testing.T) {
	h := newExecHarness(t)
	h.start()
	d := mustCreateDelegation(t, DelegationRequest{Goal: "ship the fix", Bead: "b-7"})
	mustEnqueue(t, d)
	execEventually(t, "the delegation runs", func() bool { return delegationState(t, d.ID) == DelegationRunning })
	if st := execStatus(t); st.ActiveDelegations != 1 {
		t.Fatalf("active before reply = %d", st.ActiveDelegations)
	}
	// Layer 2 reports back; the hook is how the Desk Session hears of it.
	var woke []Delegation
	hook := func(got Delegation) error { woke = append(woke, got); return nil }
	reply := DelegationReply{State: DelegationDone, Summary: "merged PR 12", Beads: []string{"b-7"}, By: "pi"}
	if _, err := ReplyDelegation(d.ID, reply, time.Time{}, hook); err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(d.ID, reply, time.Time{}, hook); err != nil {
		t.Fatal(err)
	}
	if len(woke) != 1 || woke[0].State != DelegationDone || woke[0].Summary != "merged PR 12" || strings.Join(woke[0].Beads, ",") != "b-7" {
		t.Fatalf("terminal hook calls = %+v, want one", woke)
	}
	if st := execStatus(t); st.ActiveDelegations != 0 {
		t.Fatalf("active after reply = %d", st.ActiveDelegations)
	}
	if len(h.terminalHooks()) != 0 {
		t.Fatal("the supervisor's own hook ran for a delegation it did not finish")
	}
}

func TestCoordinatorExecRestartAfterPiCrash(t *testing.T) {
	h := newExecHarness(t)
	run := h.start()
	routine := mustCreateDelegation(t, DelegationRequest{Goal: "a routine request"})
	mustEnqueue(t, routine)
	execEventually(t, "the routine delegation runs", func() bool {
		return delegationState(t, routine.ID) == DelegationRunning && !execStatus(t).Busy
	})
	session := execStatus(t).SessionFile

	// pi dies after its session took the prompt but before it answered.
	persisted := mustCreateDelegation(t, DelegationRequest{Goal: "CRASH-AFTER the prompt is saved", Bead: "b-2"})
	mustEnqueue(t, persisted)
	if err := run.wait(t); err == nil || !strings.Contains(err.Error(), "pi exited") {
		t.Fatalf("serve after pi crashed = %v", err)
	}
	m, _ := loadCoordinatorExecMeta()
	if m.Phase != execPhaseFailed || m.ChildPID != 0 || !strings.Contains(m.Error, "pi exited") {
		t.Fatalf("exec.json after crash = %+v", m)
	}
	if r, _ := loadCoordinatorExecReceipt(persisted.ID); r.State != execReceiptIntent {
		t.Fatalf("receipt after crash = %+v, want intent", r)
	}
	// A killed supervisor would also leave its socket and token behind.
	if err := os.WriteFile(coordinatorExecSocket(), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(coordinatorExecSocket()+".token", []byte("stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := execStatus(t); st.Alive || st.Phase != execPhaseFailed {
		t.Fatalf("status between runs = %+v", st)
	}

	run = h.start()
	st := execStatus(t)
	if !st.Recovered || st.SessionFile != session {
		t.Fatalf("status after restart = %+v, want recovered on session %s", st, session)
	}
	if tok, _ := os.ReadFile(coordinatorExecSocket() + ".token"); strings.TrimSpace(string(tok)) == "stale" {
		t.Fatal("restart kept the stale token")
	}
	if argv := strings.Join(h.launches()[1], " "); !strings.Contains(argv, "--mode rpc --session "+session) {
		t.Fatalf("restart argv = %q, want the saved session", argv)
	}
	execEventually(t, "the saved prompt counts as delivered and the model hears about open work", func() bool {
		r, _ := loadCoordinatorExecReceipt(persisted.ID)
		return r.State == execReceiptAccepted && r.Disposition == "recovered" && r.Applied &&
			delegationState(t, persisted.ID) == DelegationRunning && !execStatus(t).Busy &&
			slices.ContainsFunc(h.prompts(), func(p string) bool { return strings.HasPrefix(p, coordinatorExecRecoveryTag) })
	})
	if n := h.deliveries(persisted.ID); n != 1 {
		t.Fatalf("saved prompt sent %d times, want never again", n)
	}
	var notices []string
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecRecoveryTag) {
			notices = append(notices, p)
		}
	}
	if len(notices) != 1 || !strings.Contains(notices[0], routine.ID) || !strings.Contains(notices[0], persisted.ID+" (bead b-2)") {
		t.Fatalf("recovery notices = %q", notices)
	}

	// pi dies before the next prompt reaches its session.
	lost := mustCreateDelegation(t, DelegationRequest{Goal: "CRASH-BEFORE it is saved"})
	mustEnqueue(t, lost)
	if err := run.wait(t); err == nil {
		t.Fatal("serve survived pi crashing")
	}
	h.start()
	execEventually(t, "ambiguous delivery is referenced without replay", func() bool {
		r, _ := loadCoordinatorExecReceipt(lost.ID)
		return h.deliveries(lost.ID) == 1 && r.Requeued == 0 && r.State == execReceiptIntent &&
			slices.ContainsFunc(h.prompts(), func(p string) bool {
				return strings.HasPrefix(p, coordinatorExecRecoveryTag) && strings.Contains(p, lost.ID)
			}) && !execStatus(t).Busy
	})
	if len(h.launches()) != 3 {
		t.Fatalf("pi launched %d times, want 3", len(h.launches()))
	}
}

func TestCoordinatorExecReconcilesLeftoverReceipts(t *testing.T) {
	h := newExecHarness(t)
	// A previous run whose supervisor died: exec.json still says busy, and
	// its session holds none of what is below.
	sessions := filepath.Join(coordinatorExecDir(), "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	session := filepath.Join(sessions, "previous.jsonl")
	if err := os.WriteFile(session, []byte(`{"type":"session","version":3,"id":"previous"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveCoordinatorExecMeta(coordinatorExecMeta{Backend: rpcBackend, PID: deadPID(t), Phase: execPhaseBusy, SessionID: "previous", SessionFile: session, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if st := execStatus(t); !st.Stale || st.Alive {
		t.Fatalf("status of a dead supervisor = %+v, want stale", st)
	}
	// Accepted into pi's follow-up queue, then lost with pi.
	queued := mustCreateDelegation(t, DelegationRequest{Goal: "was queued in pi"})
	if _, err := TransitionDelegation(queued.ID, DelegationRunning, "", coordinatorExecActor, time.Time{}); err != nil {
		t.Fatal(err)
	}
	writeExecReceipt(t, coordinatorExecReceipt{DelegationID: queued.ID, State: execReceiptAccepted, Disposition: "queued", Applied: true})
	// Started, by pi's answer, but pi died before its session took it.
	started := mustCreateDelegation(t, DelegationRequest{Goal: "pi said started"})
	writeExecReceipt(t, coordinatorExecReceipt{DelegationID: started.ID, State: execReceiptAccepted, Disposition: "started"})
	// Created but never enqueued (the asker died between the two steps).
	orphan := mustCreateDelegation(t, DelegationRequest{Goal: "created, never enqueued"})
	// Pending when the supervisor died.
	pending := mustCreateDelegation(t, DelegationRequest{Goal: "pending in the old queue"})
	writeExecReceipt(t, coordinatorExecReceipt{DelegationID: pending.ID, State: execReceiptPending})
	// Finished: retain its receipt but omit it from handoff.
	finished := mustCreateDelegation(t, DelegationRequest{Goal: "already done"})
	writeExecReceipt(t, coordinatorExecReceipt{DelegationID: finished.ID, State: execReceiptAccepted, Applied: true})
	if _, err := ReplyDelegation(finished.ID, DelegationReply{State: DelegationDone, Summary: "done"}, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}

	h.start()
	execEventually(t, "every leftover is delivered once", func() bool {
		return h.deliveries(queued.ID) == 0 && h.deliveries(orphan.ID) == 1 && h.deliveries(pending.ID) == 1 && h.deliveries(started.ID) == 0 &&
			delegationState(t, started.ID) == DelegationRunning &&
			delegationState(t, orphan.ID) == DelegationRunning && delegationState(t, pending.ID) == DelegationRunning && !execStatus(t).Busy
	})
	if r, _ := loadCoordinatorExecReceipt(queued.ID); r.Requeued != 0 || r.State != execReceiptAccepted || !r.Applied {
		t.Fatalf("requeued receipt = %+v", r)
	}
	if _, err := loadCoordinatorExecReceipt(finished.ID); err != nil {
		t.Fatalf("finished delegation's receipt = %v, want retained", err)
	}
	if h.deliveries(finished.ID) != 0 {
		t.Fatal("a finished delegation was delivered")
	}
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecRecoveryTag) && (strings.Contains(p, pending.ID) || strings.Contains(p, finished.ID)) {
			t.Fatalf("unexpected pending or completed delegation in %q", p)
		}
	}
}

func TestCoordinatorExecFreshSessionSettlesAgainstThePreviousOne(t *testing.T) {
	h := newExecHarness(t)
	run := h.start()
	d := mustCreateDelegation(t, DelegationRequest{Goal: "CRASH-AFTER saved in the old session\nwith a second line", Bead: "b-4"})
	mustEnqueue(t, d)
	if err := run.wait(t); err == nil {
		t.Fatal("serve survived pi crashing")
	}
	old := execStatus(t).SessionFile
	h.opts.FreshSession = true
	h.start()
	st := execStatus(t)
	if st.SessionFile == old || st.SessionFile == "" {
		t.Fatalf("fresh session = %q, old %q", st.SessionFile, old)
	}
	execEventually(t, "the delegation is recovered, not resent", func() bool {
		r, _ := loadCoordinatorExecReceipt(d.ID)
		return r.Disposition == "recovered" && r.Applied && !execStatus(t).Busy
	})
	if n := h.deliveries(d.ID); n != 1 {
		t.Fatalf("delivered %d times; the old session already held it", n)
	}
	var notice string
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecRecoveryTag) {
			notice = p
		}
	}
	if !strings.Contains(notice, "CRASH-AFTER saved in the old session with a second line") {
		t.Fatalf("the fresh session's recovery notice lacks the whole goal: %q", notice)
	}
}

func TestCoordinatorExecRetriesTransientDeliveryFailures(t *testing.T) {
	h := newExecHarness(t)
	h.start()
	busy := mustCreateDelegation(t, DelegationRequest{Goal: "keep pi busy HOLD"})
	mustEnqueue(t, busy)
	execEventually(t, "pi is mid-turn", func() bool { return execStatus(t).Busy })
	d := mustCreateDelegation(t, DelegationRequest{Goal: "delivered once the store reads again"})
	mustEnqueue(t, d)
	spec, err := os.ReadFile(delegationSpecPath(d.ID))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(delegationSpecPath(d.ID), []byte("{torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.release()
	execEventually(t, "the failed read is reported and the delegation kept", func() bool {
		st := execStatus(t)
		return strings.Contains(st.Error, "read delegation") && st.Pending == 1 && !st.Busy
	})
	if r, _ := loadCoordinatorExecReceipt(d.ID); r.State != execReceiptPending {
		t.Fatalf("receipt after a transient failure = %+v, want still pending", r)
	}
	if err := os.WriteFile(delegationSpecPath(d.ID), spec, 0o600); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "the retry delivers it", func() bool {
		return h.deliveries(d.ID) == 1 && delegationState(t, d.ID) == DelegationRunning
	})
}

func TestCoordinatorExecRefusesMissingSessionAndOwnedArgs(t *testing.T) {
	h := newExecHarness(t)
	if err := saveCoordinatorExecMeta(coordinatorExecMeta{Backend: rpcBackend, Phase: execPhaseStopped, SessionFile: filepath.Join(h.state, "gone.jsonl")}); err != nil {
		t.Fatal(err)
	}
	if err := serveCoordinatorExec(context.Background(), h.opts); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("serve with a missing saved session = %v", err)
	}
	bad := h.opts
	bad.Args = []string{"--session", "/tmp/x.jsonl"}
	if err := serveCoordinatorExec(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "--session") {
		t.Fatalf("serve with an owned arg = %v", err)
	}
	h.opts.FreshSession = true
	h.start()
	if st := execStatus(t); !strings.HasPrefix(st.SessionFile, filepath.Join(coordinatorExecDir(), "sessions")) {
		t.Fatalf("fresh session = %s", st.SessionFile)
	}
}

// Pi writes a session file at its first entry, so a fresh rotated main
// session that never took a turn has no file to resume. Restarting then
// begins fresh; a session that did take a turn still refuses.
func TestCoordinatorExecRestartsFreshWhenSavedSessionNeverUsed(t *testing.T) {
	h := newExecHarness(t)
	rotAt := time.Now().UTC()
	meta := coordinatorExecMeta{
		Backend:     rpcBackend,
		Phase:       execPhaseStopped,
		Generation:  "gen-unused",
		SessionID:   "sess-unused",
		SessionFile: filepath.Join(coordinatorExecDir(), "sessions", "never-used.jsonl"),
		LastTurnAt:  rotAt.Add(time.Second),
		Rotation: &execRotation{
			ID: "rot-unused", FromGeneration: "gen-old", OldID: "sess-old",
			NewID: "sess-unused", Reason: "disposable", Fresh: true,
			Result: "ready", At: rotAt,
		},
	}
	if err := saveCoordinatorExecMeta(meta); err != nil {
		t.Fatal(err)
	}
	if err := serveCoordinatorExec(context.Background(), h.opts); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("serve with a used missing session = %v, want unavailable refusal", err)
	}

	meta.LastTurnAt = rotAt.Add(-time.Second)
	if err := saveCoordinatorExecMeta(meta); err != nil {
		t.Fatal(err)
	}
	h.start()
	if st := execStatus(t); st.SessionID == "" || st.SessionID == "sess-unused" {
		t.Fatalf("session = %q, want a fresh session", st.SessionID)
	}
}

// The rotation record can name an older session (a fresh start that was
// stopped before any turn); the session filename's timestamp then proves
// the last settled turn predates this session.
func TestCoordinatorExecRestartsFreshWhenLastTurnPredatesSavedSession(t *testing.T) {
	h := newExecHarness(t)
	created := time.Now().UTC()
	name := fmt.Sprintf("%s%03dZ_sess-fresh-stopped.jsonl", created.Format("2006-01-02T15-04-05-"), created.Nanosecond()/int(time.Millisecond))
	if err := saveCoordinatorExecMeta(coordinatorExecMeta{
		Backend:     rpcBackend,
		Phase:       execPhaseStopped,
		Generation:  "gen-fresh-stopped",
		SessionID:   "sess-fresh-stopped",
		SessionFile: filepath.Join(coordinatorExecDir(), "sessions", name),
		LastTurnAt:  created.Add(-time.Hour),
		Rotation: &execRotation{
			ID: "rot-older", FromGeneration: "gen-old", OldID: "sess-old",
			NewID: "sess-older", Reason: "disposable", Fresh: true,
			Result: "ready", At: created.Add(-time.Hour),
		},
	}); err != nil {
		t.Fatal(err)
	}
	h.start()
	if st := execStatus(t); st.SessionID == "" || st.SessionID == "sess-fresh-stopped" {
		t.Fatalf("session = %q, want a fresh session", st.SessionID)
	}
}

func TestCoordinatorExecInboxNotices(t *testing.T) {
	h := newExecHarness(t)
	h.start()
	inbox := func() []string {
		var out []string
		for _, p := range h.prompts() {
			if strings.HasPrefix(p, coordinatorExecInboxTag) {
				out = append(out, p)
			}
		}
		return out
	}
	const first, older, newer = "1764775445000000005", "1764775445000000004", "1764775445000000009"
	if _, _, err := notifyCoordinatorExecInbox(first); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "the notice is accepted", func() bool {
		ack, _, err := notifyCoordinatorExecInbox(first)
		return err == nil && ack == first && !execStatus(t).Busy
	})
	if got := inbox(); len(got) != 1 || !strings.Contains(got[0], `"through":"`+first+`"`) || !strings.Contains(got[0], "Run `quartermaster context`") {
		t.Fatalf("inbox notices = %q", got)
	}
	if ack, queued, err := notifyCoordinatorExecInbox(older); err != nil || ack != first || queued {
		t.Fatalf("older cursor = %s %v %v", ack, queued, err)
	}
	if _, _, err := notifyCoordinatorExecInbox(newer); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "the newer notice is accepted", func() bool {
		st := execStatus(t)
		return st.InboxThrough == newer && !st.Busy
	})
	if got := inbox(); len(got) != 2 {
		t.Fatalf("inbox notices = %q, want 2", got)
	}
	if m, _ := loadCoordinatorExecMeta(); m.InboxThrough != newer {
		t.Fatalf("exec.json inbox_through = %q", m.InboxThrough)
	}
}

func TestCoordinatorExecDeclinesExtensionDialogs(t *testing.T) {
	h := newExecHarness(t, "QM_FAKE_PI_DIALOG=1")
	h.start()
	d := mustCreateDelegation(t, DelegationRequest{Goal: "something that asks"})
	mustEnqueue(t, d)
	execEventually(t, "the dialog is declined", func() bool {
		for _, r := range h.records() {
			if r["type"] == "extension_ui_response" && r["id"] == "ui-1" && r["cancelled"] == true {
				return true
			}
		}
		return false
	})
	execEventually(t, "the delegation still runs", func() bool { return delegationState(t, d.ID) == DelegationRunning })
}

func TestCoordinatorExecSupervisorKilledAndRestarted(t *testing.T) {
	h := newExecHarness(t)
	t.Setenv("QM_COORD_EXEC_SUPERVISOR", "1")
	t.Setenv("QM_COORD_EXEC_STATE", h.state)
	t.Setenv("QM_TEST_KEEP_TMPDIR", "1")
	t.Setenv("QM_FAKE_PI_LOG", h.log)
	t.Setenv("QM_FAKE_PI_HOLD_FILE", h.hold)
	argv := []string{"-test.run=^TestCoordinatorExecSupervisorProcess$", "--"}

	st, err := startCoordinatorExec(argv, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Alive || st.PID == os.Getpid() || st.PID <= 0 {
		t.Fatalf("started = %+v", st)
	}
	t.Cleanup(func() {
		_ = stopCoordinatorExec(10 * time.Second)
	})
	if again, err := startCoordinatorExec(argv, time.Second); err != nil || again.PID != st.PID {
		t.Fatalf("second start = %+v, %v; want the running supervisor", again, err)
	}
	d := mustCreateDelegation(t, DelegationRequest{Goal: "long work HOLD", Bead: "b-3"})
	mustEnqueue(t, d)
	execEventually(t, "the delegation runs", func() bool { return delegationState(t, d.ID) == DelegationRunning })

	if err := syscall.Kill(st.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "the dead supervisor reads as stale", func() bool {
		st := execStatus(t)
		return !st.Alive && st.Stale
	})
	// pi saw stdin close and exits once its turn ends; until then exec.json's
	// pi PID refuses a new supervisor.
	h.release()
	var st2 coordinatorExecStatus
	execEventually(t, "a new supervisor takes over", func() bool {
		st2, err = startCoordinatorExec(argv, 10*time.Second)
		return err == nil
	})
	if !st2.Alive || st2.PID == st.PID || !st2.Recovered || st2.SessionFile != st.SessionFile {
		t.Fatalf("after restart = %+v (before %+v)", st2, st)
	}
	execEventually(t, "the model hears about the open delegation", func() bool {
		for _, p := range h.prompts() {
			if strings.HasPrefix(p, coordinatorExecRecoveryTag) && strings.Contains(p, d.ID+" (bead b-3)") {
				return true
			}
		}
		return false
	})
	if n := h.deliveries(d.ID); n != 1 {
		t.Fatalf("delegation delivered %d times across the restart", n)
	}
	if err := stopCoordinatorExec(20 * time.Second); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "the supervisor process exits", func() bool { return !processAlive(st2.PID) })
	if m, _ := loadCoordinatorExecMeta(); m.Phase != execPhaseStopped {
		t.Fatalf("exec.json after stop = %+v", m)
	}
}

func TestCoordinatorExecStatusWithoutSupervisor(t *testing.T) {
	delegationStateDir(t)
	if st := execStatus(t); st.Alive || st.Phase != execPhaseNone {
		t.Fatalf("status with nothing = %+v", st)
	}
	mustCreateDelegation(t, DelegationRequest{Goal: "waiting"})
	if err := saveCoordinatorExecMeta(coordinatorExecMeta{Backend: coordinatorExecBackendHerdr, PID: deadPID(t), Phase: execPhaseIdle}); err != nil {
		t.Fatal(err)
	}
	if st := execStatus(t); st.Stale || st.Backend != coordinatorExecBackendHerdr || st.ActiveDelegations != 1 {
		t.Fatalf("herdr-backed status = %+v; liveness is herdr's to judge", st)
	}
	if err := saveCoordinatorExecMeta(coordinatorExecMeta{Backend: rpcBackend, PID: os.Getpid(), Phase: execPhaseIdle}); err != nil {
		t.Fatal(err)
	}
	if st := execStatus(t); st.Stale || st.Alive {
		t.Fatalf("live pid without a socket = %+v; want neither alive nor stale", st)
	}
	if _, err := enqueueCoordinatorExecDelegation(Delegation{ID: "dlg-000000000000"}); !errors.Is(err, errCoordinatorExecDown) {
		t.Fatalf("enqueue with no supervisor = %v", err)
	}
}

func TestTailCoordinatorExecFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if lines, err := tailCoordinatorExecFile(path, 5); err != nil || lines != nil {
		t.Fatalf("missing transcript = %q, %v", lines, err)
	}
	var b strings.Builder
	for i := range 300 {
		fmt.Fprintf(&b, `{"n":%d}`+"\n", i)
	}
	b.WriteString(`{"partial":`)
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if lines, _ := tailCoordinatorExecFile(path, 2); strings.Join(lines, "|") != `{"n":298}|{"n":299}` {
		t.Fatalf("tail 2 = %q", lines)
	}
	if lines, _ := tailCoordinatorExecFile(path, 0); len(lines) != coordinatorExecTailDefault {
		t.Fatalf("default tail = %d lines", len(lines))
	}
	if lines, _ := tailCoordinatorExecFile(path, 10_000); len(lines) != coordinatorExecTailMax {
		t.Fatalf("capped tail = %d lines", len(lines))
	}
	long := strings.Repeat("é", coordinatorExecLineMax) + "\n"
	if err := os.WriteFile(path, []byte(strings.Repeat("x", coordinatorExecTailBytes)+"\n"+long), 0o600); err != nil {
		t.Fatal(err)
	}
	lines, _ := tailCoordinatorExecFile(path, 5)
	if len(lines) != 1 || len(lines[0]) > coordinatorExecLineMax+len("…") || !strings.HasSuffix(lines[0], "…") {
		t.Fatalf("long line tail = %d lines, %d bytes", len(lines), len(lines[0]))
	}
	// A last record longer than the whole window still shows its end.
	if err := os.WriteFile(path, []byte("{\"a\":1}\n"+strings.Repeat("y", coordinatorExecTailBytes+100)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if lines, _ := tailCoordinatorExecFile(path, 5); len(lines) != 1 || !strings.HasPrefix(lines[0], "…y") {
		t.Fatalf("oversized last record tail = %d lines", len(lines))
	}
}

func TestCoordinatorExecTranscriptRotates(t *testing.T) {
	delegationStateDir(t)
	defer func(old int64) { coordinatorExecTranscriptMax = old }(coordinatorExecTranscriptMax)
	coordinatorExecTranscriptMax = 64
	if err := rpcPrivateDir(coordinatorExecDir()); err != nil {
		t.Fatal(err)
	}
	path := coordinatorExecTranscriptPath()
	if err := os.WriteFile(path, []byte(strings.Repeat("o", 100)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openCoordinatorExecTranscript()
	if err != nil {
		t.Fatal(err)
	}
	if old, _ := os.ReadFile(path + ".1"); len(old) != 101 {
		t.Fatalf("an oversized transcript was not rotated at open: %d bytes in .1", len(old))
	}
	s := &coordinatorExec{transcript: f}
	defer func() { _ = s.transcript.Close() }()
	for i := range 10 {
		if _, err := fmt.Fprintf(s.transcript, `{"n":%d}`+"\n", i); err != nil {
			t.Fatal(err)
		}
		s.rotateTranscriptLocked()
	}
	cur, _ := os.ReadFile(path)
	prev, _ := os.ReadFile(path + ".1")
	if int64(len(cur)) > coordinatorExecTranscriptMax || len(prev) == 0 || !strings.HasSuffix(string(cur), `{"n":9}`+"\n") {
		t.Fatalf("after rotation: current %q, previous %q", cur, prev)
	}
}

func TestCoordinatorExecOptionsFor(t *testing.T) {
	dir := fakeTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	cfg := hostsConfig()
	cfg.BeadsDir = "/home/u/.beads"
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("QUARTERMASTER_BEAD", "b-9")
	opts, err := coordinatorExecOptionsFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(opts.Args, " ")
	if !strings.Contains(args, "--model "+piCoordinatorVirtualModel) || !strings.Contains(args, "-e "+filepath.Join(stateDir(), "pi", "quartermaster.ts")) ||
		strings.Contains(args, "--quartermaster-coordinator") || coordinatorExecConflictingArg(opts.Args) != "" {
		t.Fatalf("exec args = %q", args)
	}
	if opts.Dir != coordinatorHome() {
		t.Fatalf("exec dir = %s", opts.Dir)
	}
	env := strings.Join(opts.Env, "\n")
	for _, want := range []string{"BEADS_ACTOR=pi", "BEADS_DIR=/home/u/.beads", "QUARTERMASTER_COORDINATOR_LAYER=exec", "QUARTERMASTER_STATE_DIR=" + stateDir()} {
		if !slices.Contains(opts.Env, want) {
			t.Errorf("exec env lacks %s", want)
		}
	}
	if strings.Contains(env, "HERDR_PANE_ID=") || strings.Contains(env, "QUARTERMASTER_BEAD=") {
		t.Errorf("exec env inherited a pane or bead identity")
	}
	cfg.Agents = map[string]AgentConfig{"pi": {CoordinatorArgs: []string{"--model", piCoordinatorVirtualModel, "--no-session"}}}
	if _, err := coordinatorExecOptionsFor(cfg); err == nil || !strings.Contains(err.Error(), "--no-session") {
		t.Fatalf("conflicting coordinator_args: %v", err)
	}
	if got := withoutPiArg([]string{"a", "--quartermaster-coordinator", "/s", "b", "--quartermaster-coordinator=/t", "c"}, "--quartermaster-coordinator"); strings.Join(got, " ") != "a b c" {
		t.Fatalf("withoutPiArg = %q", got)
	}
}

func TestCoordinatorExecPrompts(t *testing.T) {
	d := Delegation{ID: "dlg-0123456789ab", Goal: "Land it\nthen report", Bead: "b-1", CreatedBy: "desk", CreatedAt: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)}
	p := coordinatorExecDelegationPrompt(d)
	head, _, _ := strings.Cut(p, "\n")
	var meta struct {
		ID   string `json:"delegation_id"`
		Bead string `json:"bead"`
	}
	if !strings.HasPrefix(head, coordinatorExecDelegationTag+" ") || json.Unmarshal([]byte(strings.TrimPrefix(head, coordinatorExecDelegationTag+" ")), &meta) != nil ||
		meta.ID != d.ID || meta.Bead != "b-1" {
		t.Fatalf("delegation header = %q", head)
	}
	for _, want := range []string{"Goal:\nLand it\nthen report\n", "--status done", "--status blocked", "--status needs_tj", "needs_me"} {
		if !strings.Contains(p, want) {
			t.Errorf("delegation prompt lacks %q", want)
		}
	}
	r := coordinatorExecRecoveryPrompt([]Delegation{d, {ID: "dlg-ba9876543210", Goal: "second"}})
	if !strings.Contains(r, `"delegation_ids":["dlg-0123456789ab","dlg-ba9876543210"]`) || !strings.Contains(r, "- dlg-0123456789ab (bead b-1) [] goal: Land it then report;") ||
		!strings.Contains(r, "- dlg-ba9876543210 [] goal: second;") || !strings.Contains(r, "approves nothing") {
		t.Fatalf("recovery prompt = %q", r)
	}
	if delegationPromptID(p) != d.ID || delegationPromptID(r) != "" || delegationPromptID("Goal: "+p) != "" {
		t.Fatal("delegationPromptID must read only a delegation prompt's own header")
	}
}

func TestSessionHasDelegation(t *testing.T) {
	dir := t.TempDir()
	session := filepath.Join(dir, "s.jsonl")
	delivered := Delegation{ID: "dlg-aaaaaaaaaaaa", Goal: "follow up on dlg-bbbbbbbbbbbb when it lands"}
	user := func(content any) string {
		b, _ := json.Marshal(map[string]any{"type": "message", "message": map[string]any{"role": "user", "content": content}})
		return string(b)
	}
	lines := []string{
		`{"type":"session","version":3,"id":"s"}`,
		// Longer than the scan limit: skipped, not the end of the scan.
		`{"type":"custom","data":"` + strings.Repeat("z", rpcMaxRecord) + `"}`,
		user([]map[string]string{{"type": "text", "text": coordinatorExecDelegationPrompt(delivered)}}),
		user("plain string content mentioning dlg-cccccccccccc"),
		user(coordinatorExecDelegationPrompt(Delegation{ID: "dlg-dddddddddddd", Goal: "string-form content"})),
	}
	if err := os.WriteFile(session, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{
		"dlg-aaaaaaaaaaaa": true,
		"dlg-bbbbbbbbbbbb": false, // only mentioned in another delegation's goal
		"dlg-cccccccccccc": false, // mentioned in plain text
		"dlg-dddddddddddd": true,  // the unterminated last line still counts
	} {
		if got := sessionHasDelegation(session, id); got != want {
			t.Errorf("sessionHasDelegation(%s) = %v, want %v", id, got, want)
		}
	}
	if sessionHasDelegation("", "dlg-aaaaaaaaaaaa") || sessionHasDelegation(filepath.Join(dir, "none"), "dlg-aaaaaaaaaaaa") {
		t.Fatal("a missing session holds nothing")
	}
}

func writeExecReceipt(t *testing.T, r coordinatorExecReceipt) {
	t.Helper()
	if r.QueuedAt.IsZero() {
		r.QueuedAt = time.Now().UTC()
	}
	if err := saveCoordinatorExecReceipt(r); err != nil {
		t.Fatal(err)
	}
}

// deadPID is the pid of a process that has exited and been reaped.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestCoordinatorExecLateApplyKeepsParked(t *testing.T) {
	delegationStateDir(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "needs a decision"})
	if _, err := TransitionDelegation(d.ID, DelegationParked, "asked on the bead", "pi", time.Time{}); err != nil {
		t.Fatal(err)
	}
	writeExecReceipt(t, coordinatorExecReceipt{DelegationID: d.ID, State: execReceiptAccepted, Disposition: "started"})
	s := &coordinatorExec{}
	if err := s.applyReceipt(d.ID); err != nil {
		t.Fatal(err)
	}
	if got := delegationState(t, d.ID); got != DelegationParked {
		t.Fatalf("late apply moved the delegation to %s", got)
	}
	if r, _ := loadCoordinatorExecReceipt(d.ID); !r.Applied {
		t.Fatal("the receipt should still count as applied")
	}
}

func TestCoordinatorExecOperatorPrefsFreshReloadPerTurn(t *testing.T) {
	cfgDir := t.TempDir()
	repoDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	cfgPath := filepath.Join(cfgDir, "config.toml")
	instrPath := filepath.Join(cfgDir, "instructions.md")

	writeFile := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(cfgPath, fmt.Sprintf("repo = %q\ncoordinator_rules = [\"Rule Alpha.\"]\n", repoDir))
	writeFile(instrPath, "Instruction One.\n")

	h := newExecHarness(t)
	h.opts.RequireOperatorPrefs = true
	h.start()

	st0 := execStatus(t)
	if st0.OperatorPrefsHash == "" {
		t.Fatal("expected initial status to carry operator_prefs_hash")
	}

	// Turn 1: delegation receives Rule Alpha and Instruction One.
	d1 := mustCreateDelegation(t, DelegationRequest{Goal: "first turn goal"})
	mustEnqueue(t, d1)
	execEventually(t, "first delegation delivered", func() bool { return delegationState(t, d1.ID) == DelegationRunning })
	execEventually(t, "first turn settled", func() bool { return !execStatus(t).Busy })

	var prompt1 string
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecDelegationTag) && strings.Contains(p, d1.ID) {
			prompt1 = p
		}
	}
	if !strings.Contains(prompt1, coordinatorExecOperatorPrefsTag) || !strings.Contains(prompt1, "Rule Alpha.") || !strings.Contains(prompt1, "Instruction One.") {
		t.Fatalf("turn 1 prompt missing fresh operator prefs:\n%s", prompt1)
	}

	// Operator updates preferences on disk between turns — Turn 2 must reload fresh.
	writeFile(cfgPath, fmt.Sprintf("repo = %q\ncoordinator_rules = [\"Rule Beta.\"]\n", repoDir))
	writeFile(instrPath, "Instruction Two.\n")

	d2 := mustCreateDelegation(t, DelegationRequest{Goal: "second turn goal"})
	mustEnqueue(t, d2)
	execEventually(t, "second delegation delivered", func() bool { return delegationState(t, d2.ID) == DelegationRunning })
	execEventually(t, "second turn settled", func() bool { return !execStatus(t).Busy })

	var prompt2 string
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecDelegationTag) && strings.Contains(p, d2.ID) {
			prompt2 = p
		}
	}
	if !strings.Contains(prompt2, "Rule Beta.") || strings.Contains(prompt2, "Rule Alpha.") || !strings.Contains(prompt2, "Instruction Two.") {
		t.Fatalf("turn 2 prompt used stale cached preferences:\n%s", prompt2)
	}
	st2 := execStatus(t)
	if st2.OperatorPrefsHash == "" || st2.OperatorPrefsHash == st0.OperatorPrefsHash {
		t.Fatalf("operator_prefs_hash did not update across turns: before=%s after=%s", st0.OperatorPrefsHash, st2.OperatorPrefsHash)
	}
	agentsBytes, err := os.ReadFile(filepath.Join(coordinatorHome(), "AGENTS.md"))
	if err != nil || !strings.Contains(string(agentsBytes), "Rule Beta.") || strings.Contains(string(agentsBytes), "Rule Alpha.") {
		t.Fatalf("AGENTS.md was not refreshed for turn 2: err=%v", err)
	}

	// Clearing coordinator_rules and removing instructions.md explicitly tells
	// the next turn both are (none), superseding earlier turn copies.
	writeFile(cfgPath, fmt.Sprintf("repo = %q\ncoordinator_rules = []\n", repoDir))
	if err := os.Remove(instrPath); err != nil {
		t.Fatal(err)
	}
	cursor := fmt.Sprintf("%019d", time.Now().UnixNano())
	if _, _, err := notifyCoordinatorExecInbox(cursor); err != nil {
		t.Fatalf("notifyCoordinatorExecInbox: %v", err)
	}
	execEventually(t, "inbox cursor acked", func() bool { return execStatus(t).InboxThrough == cursor })
	var inboxPrompt string
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecInboxTag) && strings.Contains(p, cursor) {
			inboxPrompt = p
		}
	}
	if !strings.Contains(inboxPrompt, "Coordinator rules: (none)") || !strings.Contains(inboxPrompt, "Operator instructions: (none)") {
		t.Fatalf("inbox prompt after clearing rules/instructions should supersede earlier copies:\n%s", inboxPrompt)
	}
}

func TestCoordinatorExecOperatorPrefsFailClosedAndRecovery(t *testing.T) {
	fastExecBackoff(t, 15*time.Millisecond)
	cfgDir := t.TempDir()
	repoDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	cfgPath := filepath.Join(cfgDir, "config.toml")

	// 1. Startup with corrupt config.toml fails closed and reports degraded_sources.
	if err := os.WriteFile(cfgPath, []byte("repo = \"/r\"\ncoordinator_rules = [\"broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hBad := newExecHarness(t)
	hBad.opts.RequireOperatorPrefs = true
	if err := serveCoordinatorExec(context.Background(), hBad.opts); !errors.Is(err, errOperatorPrefsMalformed) {
		t.Fatalf("serveCoordinatorExec with corrupt config = %v, want errOperatorPrefsMalformed", err)
	}
	if len(hBad.launches()) != 0 {
		t.Fatalf("pi was launched despite corrupt operator preferences: %v", hBad.launches())
	}
	if h, ok, err := operatorPrefsDegradedStatus(); err != nil || !ok || h.State != SourceStateDegraded || !h.BookmarkFrozen {
		t.Fatalf("source-health after startup refusal = (%+v, %v, %v), want degraded+frozen", h, ok, err)
	}

	// 2. Start cleanly with valid config.toml, then corrupt between turns.
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("repo = %q\ncoordinator_rules = [\"Rule One.\"]\n", repoDir)), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newExecHarness(t)
	h.opts.RequireOperatorPrefs = true
	h.start()

	d1 := mustCreateDelegation(t, DelegationRequest{Goal: "healthy first goal"})
	mustEnqueue(t, d1)
	execEventually(t, "d1 running", func() bool { return delegationState(t, d1.ID) == DelegationRunning })
	execEventually(t, "d1 settled", func() bool { return !execStatus(t).Busy })

	// Corrupt config.toml, then enqueue d2 and send an inbox cursor.
	if err := os.WriteFile(cfgPath, []byte("repo = \"/r\"\ncoordinator_rules = [\"unterminated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d2 := mustCreateDelegation(t, DelegationRequest{Goal: "blocked while prefs corrupt"})
	mustEnqueue(t, d2)
	cursor := fmt.Sprintf("%019d", time.Now().UnixNano())
	if _, _, err := notifyCoordinatorExecInbox(cursor); err != nil {
		t.Fatalf("notifyCoordinatorExecInbox: %v", err)
	}

	execEventually(t, "supervisor reports operator preferences error", func() bool {
		return strings.HasPrefix(execStatus(t).Error, operatorPrefsErrorPrefix)
	})
	if h.deliveries(d2.ID) != 0 {
		t.Fatalf("d2 was delivered despite corrupt operator preferences")
	}
	if got := delegationState(t, d2.ID); got != DelegationQueued {
		t.Fatalf("d2 state = %s, want queued while operator preferences corrupt", got)
	}
	if got := execStatus(t).InboxThrough; got != "" {
		t.Fatalf("InboxThrough advanced to %q while operator preferences corrupt", got)
	}

	// Verify degraded_sources in quartermaster context --json.
	ctxCfg := defaultConfig()
	ctxCfg.Forge = forgeNone
	ctxCfg.Tracker = trackerNone
	rawJSON, err := renderContextWith(ctxCfg, nil, nil, nil, nil, TickerState{}, nil, time.Now().UTC(), ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("renderContextWith JSON: %v", err)
	}
	entry, ok := findDegradedSource(parseContextDegradedJSON(t, rawJSON), SourceOperatorPrefs)
	if !ok || entry.State != SourceStateDegraded || !entry.BookmarkFrozen {
		t.Fatalf("expected degraded frozen %s in context JSON, got ok=%v entry=%+v", SourceOperatorPrefs, ok, entry)
	}

	// Truncating config.toml to 0 bytes or dropping required repo mid-run also
	// stays fail-closed and never overwrites AGENTS.md with defaults.
	agentsBefore, err := os.ReadFile(filepath.Join(coordinatorHome(), "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "supervisor observes empty config.toml", func() bool {
		return strings.Contains(execStatus(t).Error, "empty")
	})
	if h.deliveries(d2.ID) != 0 || execStatus(t).InboxThrough != "" {
		t.Fatal("0-byte config.toml fell back to defaults instead of failing closed")
	}
	if err := os.WriteFile(cfgPath, []byte("coordinator_rules = [\"Missing repo.\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "supervisor observes missing repo in config.toml", func() bool {
		return strings.Contains(execStatus(t).Error, "missing required repo")
	})
	if h.deliveries(d2.ID) != 0 || execStatus(t).InboxThrough != "" {
		t.Fatal("config.toml missing repo fell back to defaults instead of failing closed")
	}
	if agentsNow, err := os.ReadFile(filepath.Join(coordinatorHome(), "AGENTS.md")); err != nil || string(agentsNow) != string(agentsBefore) {
		t.Fatalf("AGENTS.md was overwritten while config.toml was malformed: err=%v", err)
	}

	// Deleting config.toml after it was previously observed also stays fail-closed.
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "supervisor observes missing config.toml", func() bool {
		return strings.Contains(execStatus(t).Error, "missing")
	})
	if h.deliveries(d2.ID) != 0 || execStatus(t).InboxThrough != "" {
		t.Fatal("deleting config.toml fell back to defaults instead of failing closed")
	}

	// Restore valid config.toml with Rule Two: backoff wakes, clears degraded_sources,
	// clears status error, and delivers both d2 and the held inbox cursor with Rule Two.
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("repo = %q\ncoordinator_rules = [\"Rule Two.\"]\n", repoDir)), 0o600); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "d2 delivered after prefs fixed", func() bool { return delegationState(t, d2.ID) == DelegationRunning })
	execEventually(t, "inbox cursor acked after prefs fixed", func() bool { return execStatus(t).InboxThrough == cursor })
	execEventually(t, "status error cleared after prefs fixed", func() bool { return execStatus(t).Error == "" })

	var d2Prompt string
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecDelegationTag) && strings.Contains(p, d2.ID) {
			d2Prompt = p
		}
	}
	if !strings.Contains(d2Prompt, "Rule Two.") || strings.Contains(d2Prompt, "Rule One.") {
		t.Fatalf("recovered d2 prompt missing Rule Two:\n%s", d2Prompt)
	}
	rawAfter, err := renderContextWith(ctxCfg, nil, nil, nil, nil, TickerState{}, nil, time.Now().UTC(), ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("renderContextWith JSON after recovery: %v", err)
	}
	if items := parseContextDegradedJSON(t, rawAfter); len(items) != 0 {
		t.Fatalf("expected degraded_sources empty after recovery, got %+v", items)
	}
}

func TestCoordinatorExecWakeupHeaderClocks(t *testing.T) {
	cfgDir := t.TempDir()
	repoDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	cfgPath := filepath.Join(cfgDir, "config.toml")
	cfgBody := fmt.Sprintf("repo = %q\n[autonomy.budget]\ndispatches = 5\n[verifier]\nminutes = 23\n", repoDir)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	h := newExecHarness(t)
	h.opts.RequireOperatorPrefs = true

	now := time.Now().UTC()
	if err := saveAutonomy(autonomyState{
		Leases: map[string]autonomyLease{
			"task-1": {Level: 8, Until: now.Add(90 * time.Minute)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := appendJournal(journalRecord{At: now.Add(-10 * time.Minute), Kind: journalCheck, Action: "dispatch", Pass: true}); err != nil {
		t.Fatal(err)
	}
	dl := now.Add(15 * time.Minute)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "verify wakeup clocks", Bead: "task-1", Deadline: &dl})

	h.start()

	// 1. Live delegation wakeup emits [quartermaster.clocks] on line 2 while preserving line 1.
	mustEnqueue(t, d)
	execEventually(t, "delegation delivered", func() bool { return delegationState(t, d.ID) == DelegationRunning })
	execEventually(t, "delegation turn settled", func() bool { return !execStatus(t).Busy })

	var dlgPrompt string
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecDelegationTag) && strings.Contains(p, d.ID) {
			dlgPrompt = p
		}
	}
	if dlgPrompt == "" {
		t.Fatalf("missing delegation prompt in %v", h.prompts())
	}
	if delegationPromptID(dlgPrompt) != d.ID {
		t.Fatalf("delegationPromptID failed after attaching clocks header:\n%s", dlgPrompt)
	}
	dlgLines := strings.Split(dlgPrompt, "\n")
	if len(dlgLines) < 2 || !strings.HasPrefix(dlgLines[1], clocksHeaderTag+" ") {
		t.Fatalf("delegation wakeup missing clocks line 2:\n%s", dlgPrompt)
	}
	for _, want := range []string{
		"lease L8 task-1 expires in ",
		"delegation " + d.ID + " (task-1) deadline ",
		"dispatches 4/5 left/hr",
		"verifier 23m/run",
	} {
		if !strings.Contains(dlgLines[1], want) {
			t.Errorf("delegation wakeup clocks line missing %q: %q", want, dlgLines[1])
		}
	}

	// 2. Live inbox wakeup emits [quartermaster.clocks] on line 2 while preserving line 1.
	cursor := fmt.Sprintf("%019d", time.Now().UnixNano())
	if _, _, err := notifyCoordinatorExecInbox(cursor); err != nil {
		t.Fatalf("notifyCoordinatorExecInbox: %v", err)
	}
	execEventually(t, "inbox cursor acked", func() bool { return execStatus(t).InboxThrough == cursor })

	var inboxPrompt string
	for _, p := range h.prompts() {
		if strings.HasPrefix(p, coordinatorExecInboxTag) && strings.Contains(p, cursor) {
			inboxPrompt = p
		}
	}
	if inboxPrompt == "" {
		t.Fatalf("missing inbox prompt in %v", h.prompts())
	}
	inboxLines := strings.Split(inboxPrompt, "\n")
	wantInboxLine1 := fmt.Sprintf("%s {\"through\":%q}", coordinatorExecInboxTag, cursor)
	if len(inboxLines) < 2 || inboxLines[0] != wantInboxLine1 || !strings.HasPrefix(inboxLines[1], clocksHeaderTag+" ") {
		t.Fatalf("inbox wakeup header malformed:\nline0=%q (want %q)\nline1=%q", inboxLines[0], wantInboxLine1, inboxLines[1])
	}
	for _, want := range []string{"lease L8 task-1 expires in ", "dispatches 4/5 left/hr", "verifier 23m/run"} {
		if !strings.Contains(inboxLines[1], want) {
			t.Errorf("inbox wakeup clocks line missing %q: %q", want, inboxLines[1])
		}
	}

	// 3. Recovery and dialog-answer prompts preserve line-1 structured tags and operator prefs.
	fixedNow := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	if err := saveAutonomy(autonomyState{
		Leases: map[string]autonomyLease{
			"task-1": {Level: 8, Until: fixedNow.Add(1*time.Hour + 42*time.Minute)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	prefs := OperatorPrefs{
		HasConfig:        true,
		Config:           defaultConfig(),
		CoordinatorRules: []string{"Keep headers intact."},
	}
	prefs.Config.Verifier.Minutes = 23
	prefs.Hash = "abcdef1234567890"
	for _, raw := range []string{
		coordinatorExecRecoveryPrompt([]Delegation{d}),
		coordinatorExecAnswerPrompt([]layer2Decision{{Hash: "deadbeef", Answer: &layer2Answer{Choice: 1, Label: "allow", Expires: fixedNow.Add(time.Hour)}}}),
	} {
		out := coordinatorExecWakeupPrompt(raw, prefs, fixedNow)
		lines := strings.Split(out, "\n")
		rawLine1 := strings.SplitN(raw, "\n", 2)[0]
		if len(lines) < 2 || lines[0] != rawLine1 || !strings.HasPrefix(lines[1], clocksHeaderTag+" ") {
			t.Fatalf("coordinatorExecWakeupPrompt broke line 1/2:\n%s", out)
		}
		if !strings.Contains(lines[1], "lease L8 task-1 expires in 1h42m") || !strings.Contains(lines[1], "verifier 23m/run") {
			t.Errorf("clocks line missing expected clocks: %q", lines[1])
		}
		if !strings.Contains(out, coordinatorExecOperatorPrefsTag) || !strings.Contains(out, "Keep headers intact.") {
			t.Errorf("operator prefs block lost:\n%s", out)
		}
	}
}

// TestCoordinatorExecWakeSendsUnchangedPrefsOnce: the full operator
// preferences block goes to pi once; later wakes carry a one-line marker
// until the preferences change, pi compacts, or a new child starts.
func TestCoordinatorExecWakeSendsUnchangedPrefsOnce(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	prefs := OperatorPrefs{HasConfig: true, Config: defaultConfig(), CoordinatorRules: []string{"Keep headers intact."}, Hash: "abcdef1234567890aa"}
	s := &coordinatorExec{}
	wake := func(p OperatorPrefs) string {
		t.Helper()
		text := s.wakeupPrompt(coordinatorExecInboxPrompt("1"), p, now)
		if !strings.HasPrefix(text, coordinatorExecInboxTag+" ") {
			t.Fatalf("wake lost its tag line:\n%s", text)
		}
		s.mu.Lock()
		s.notePromptSentLocked(text)
		s.mu.Unlock()
		return text
	}
	full := func(text string) bool { return strings.Contains(text, "Keep headers intact.") }

	if text := wake(prefs); !full(text) {
		t.Fatalf("first wake lacks the full block:\n%s", text)
	}
	text := wake(prefs)
	if full(text) || !strings.Contains(text, `"unchanged":true`) || fullOperatorPrefsHash(text) != "" {
		t.Fatalf("repeat wake re-sent the block or lost the marker:\n%s", text)
	}
	if len(text) > 600 {
		t.Fatalf("repeat wake = %d chars", len(text))
	}

	changed := prefs
	changed.Hash, changed.CoordinatorRules = "1234567890abcdefbb", []string{"New rule."}
	if text := wake(changed); !strings.Contains(text, "New rule.") {
		t.Fatalf("changed prefs not sent in full:\n%s", text)
	}
	if text := wake(changed); strings.Contains(text, "New rule.") {
		t.Fatalf("changed prefs re-sent:\n%s", text)
	}

	s.mu.Lock()
	s.observeRotationLocked([]byte(`{"type":"compaction_end","reason":"threshold"}`), rpcRecord{Type: "compaction_end"})
	s.mu.Unlock()
	if text := wake(changed); !strings.Contains(text, "New rule.") {
		t.Fatalf("prefs not re-sent after compaction:\n%s", text)
	}

	// A wake built but never sent (held for rotation, unsettled) must not
	// count as delivered.
	s.prefsInContext = ""
	if text := s.wakeupPrompt(coordinatorExecInboxPrompt("2"), changed, now); !strings.Contains(text, "New rule.") {
		t.Fatalf("unsent wake: %s", text)
	}
	if text := s.wakeupPrompt(coordinatorExecInboxPrompt("3"), changed, now); !strings.Contains(text, "New rule.") {
		t.Fatalf("block marked delivered without a send:\n%s", text)
	}

	// No preference files: no block and no marker.
	if text := wake(OperatorPrefs{}); strings.Contains(text, coordinatorExecOperatorPrefsTag) {
		t.Fatalf("empty prefs produced a block:\n%s", text)
	}
}

func TestCoordinatorExecInboxWakeListsDelta(t *testing.T) {
	at := func(m int) time.Time { return time.Date(2026, 12, 16, 14, m, 0, 0, time.UTC) }
	cur := func(m int) string { return fmt.Sprintf("%019d", at(m).UnixNano()) }
	items := []InboxItem{
		{Event: Event{Bead: "b-old", Kind: EventNeedsYou, Summary: "already woken for", At: at(1)}, File: "f1.json"},
		{Event: Event{Bead: "b-2", Kind: EventReady, Summary: "PR #12 ready\nto merge", At: at(3)}, File: "f3.json"},
		{Event: Event{Kind: EventCoordinatorExecDown, Summary: "exec down", At: at(4)}, File: "f4.json"},
		{Event: Event{Bead: "b-1", Kind: EventNeedsYou, Summary: "which option?", At: at(2)}, File: "f2.json"},
		{Event: Event{Bead: "b-late", Kind: EventNeedsYou, Summary: "after the cursor", At: at(9)}, File: "f9.json"},
	}
	got, omitted := coordinatorExecInboxDelta(items, cur(1), cur(5), defaultConfig())
	if omitted != 0 || len(got) != 2 || got[0].File != "f2.json" || got[1].File != "f3.json" {
		t.Fatalf("delta = %+v (+%d)", got, omitted)
	}
	text := coordinatorExecInboxDeltaPrompt(cur(5), got, omitted)
	for _, want := range []string{coordinatorExecInboxTag + ` {"through":"` + cur(5) + `"}`, "approves nothing", "b-1 [needs_you] which option?", "file: f2.json", "PR #12 ready to merge", "file: f3.json"} {
		if !strings.Contains(text, want) {
			t.Fatalf("wake lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "b-old") || strings.Contains(text, "exec down") || strings.Contains(text, "b-late") {
		t.Fatalf("wake lists items outside the delta:\n%s", text)
	}

	var many []InboxItem
	for i := range coordinatorExecInboxLimit + 3 {
		many = append(many, InboxItem{Event: Event{Bead: fmt.Sprintf("b-%02d", i), Kind: EventNeedsYou, At: at(10).Add(time.Duration(i) * time.Second)}, File: fmt.Sprintf("m%02d.json", i)})
	}
	got, omitted = coordinatorExecInboxDelta(many, "", cur(30), defaultConfig())
	if omitted != 3 || len(got) != coordinatorExecInboxLimit || got[0].Bead != "b-03" {
		t.Fatalf("capped delta = %d items, first %s, +%d", len(got), got[0].Bead, omitted)
	}
	if text := coordinatorExecInboxDeltaPrompt(cur(30), got, omitted); !strings.Contains(text, "3 older new items are not listed") {
		t.Fatalf("capped wake:\n%s", text)
	}

	// No readable items: the wake falls back to pointing at context.
	s := &coordinatorExec{opts: coordinatorExecOptions{ReadInbox: func() ([]InboxItem, error) { return nil, errors.New("store down") }}}
	if text := s.inboxWakePrompt(cur(1), cur(5), OperatorPrefs{}); text != coordinatorExecInboxPrompt(cur(5)) {
		t.Fatalf("fallback wake = %q", text)
	}
	s.opts.ReadInbox = func() ([]InboxItem, error) { return items, nil }
	if text := s.inboxWakePrompt(cur(1), cur(5), OperatorPrefs{}); !strings.Contains(text, "file: f2.json") {
		t.Fatalf("live wake = %q", text)
	}
}

func steerHarness(t *testing.T, env ...string) (*execHarness, func() (steers, clears, inboxPrompts int)) {
	t.Helper()
	h := newExecHarness(t, env...)
	h.opts.SteerInbox = true
	at := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	h.opts.ReadInbox = func() ([]InboxItem, error) {
		return []InboxItem{{Event: Event{Bead: "b-9", Kind: EventNeedsYou, Summary: "which option?", At: at}, File: "f9.json"}}, nil
	}
	counts := func() (steers, clears, inboxPrompts int) {
		for _, r := range h.records() {
			switch r["type"] {
			case "steer":
				steers++
			case "clear_queue":
				clears++
			case "prompt":
				if m, _ := r["message"].(string); strings.HasPrefix(m, coordinatorExecInboxTag) {
					inboxPrompts++
				}
			}
		}
		return
	}
	return h, counts
}

func TestExecSteersInboxIntoRunningTurn(t *testing.T) {
	h, counts := steerHarness(t)
	h.start()
	d := mustCreateDelegation(t, DelegationRequest{Goal: "long work HOLD"})
	mustEnqueue(t, d)
	execEventually(t, "turn running", func() bool { return execStatus(t).Busy })
	cursor := fmt.Sprintf("%019d", time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC).UnixNano())
	if _, _, err := notifyCoordinatorExecInbox(cursor); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "steered", func() bool { s, _, _ := counts(); return s == 1 })
	h.release()
	execEventually(t, "delivered in the turn", func() bool {
		st := execStatus(t)
		return st.InboxThrough == cursor && !st.Busy
	})
	steers, clears, prompts := counts()
	if steers != 1 || clears != 0 || prompts != 0 {
		t.Fatalf("steers=%d clears=%d inbox prompts=%d, want 1 0 0", steers, clears, prompts)
	}
	for _, r := range h.records() {
		if m, _ := r["message"].(string); r["type"] == "steer" && !strings.Contains(m, "file: f9.json") {
			t.Fatalf("steer lacks the inbox item:\n%s", m)
		}
	}
}

func TestExecStrandedSteerBecomesInboxWake(t *testing.T) {
	h, counts := steerHarness(t, "QM_FAKE_PI_STRAND_STEER=1")
	h.start()
	d := mustCreateDelegation(t, DelegationRequest{Goal: "long work HOLD"})
	mustEnqueue(t, d)
	execEventually(t, "turn running", func() bool { return execStatus(t).Busy })
	cursor := fmt.Sprintf("%019d", time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC).UnixNano())
	if _, _, err := notifyCoordinatorExecInbox(cursor); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "steered", func() bool { s, _, _ := counts(); return s == 1 })
	h.release()
	execEventually(t, "delivered as a wake", func() bool {
		st := execStatus(t)
		_, _, prompts := counts()
		return st.InboxThrough == cursor && !st.Busy && prompts == 1
	})
	if steers, clears, prompts := counts(); steers != 1 || clears != 1 || prompts != 1 {
		t.Fatalf("steers=%d clears=%d inbox prompts=%d, want 1 1 1", steers, clears, prompts)
	}
}
