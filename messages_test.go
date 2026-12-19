package main

import (
	"bufio"
	"bytes"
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

// The incident's timing: an administrator grant approved at 17:24:05Z and
// expiring an hour later, relayed to a worker busy in a long turn that came
// to rest at 18:29Z, five minutes after the grant had lapsed.
var (
	msgGrantApproved = time.Date(2027, 1, 5, 17, 24, 5, 0, time.UTC)
	msgGrantExpiry   = msgGrantApproved.Add(time.Hour)
	msgRelayText     = "The administrator grant is active until 18:24Z. Use it first for the role trust policy update."
)

// msgFixture is a short private state directory, one in_progress task b-1,
// a clock, and stand-ins for herdr, tasks and the autonomy dial.
type msgFixture struct {
	t          *testing.T
	env        messageEnv
	now        time.Time
	task       Task
	agents     map[string]*Agent
	typed      []string
	notes      []string
	checks     []string
	enforceErr error
	vars       map[string]string
	events     []qmpEvent
}

type msgRecordingSink struct{ f *msgFixture }

func (s msgRecordingSink) Emit(e qmpEvent) error {
	s.f.events = append(s.f.events, e)
	return nil
}

func newMsgFixture(t *testing.T) *msgFixture {
	t.Helper()
	// Unix socket paths are short: keep the state directory near the root.
	dir, err := os.MkdirTemp("", "qm-msg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	f := &msgFixture{t: t, now: msgGrantApproved.Add(25 * time.Second), task: Task{ID: "b-1", Status: StatusInProgress},
		agents: map[string]*Agent{}, vars: map[string]string{}}
	t.Cleanup(qmpSetSink(msgRecordingSink{f}))
	f.env = messageEnv{
		cfg:    defaultConfig(),
		now:    func() time.Time { return f.now },
		getenv: func(k string) string { return f.vars[k] },
		show: func(id string) (Task, error) {
			if id == f.task.ID {
				return f.task, nil
			}
			return Task{}, fmt.Errorf("%w: %s", errTaskNotFound, id)
		},
		agentFor: func(host, name string) (*Agent, error) {
			if a := f.agents[name]; a != nil {
				c := *a
				c.Host = localHost
				return &c, nil
			}
			return nil, nil
		},
		typeInto: func(host, pane, text string) error {
			f.typed = append(f.typed, pane+" "+text)
			return nil
		},
		enforce: func(b Task, action, by string) (string, error) {
			f.checks = append(f.checks, b.ID+" "+action+" "+by)
			if f.enforceErr != nil {
				return "", f.enforceErr
			}
			return "AUTO: [" + by + " L3 C3]", nil
		},
		note: func(id, text string) error {
			f.notes = append(f.notes, id+" "+text)
			return nil
		},
		logf: t.Logf,
	}
	return f
}

// piWorker puts a local pi worker called name on herdr's list.
func (f *msgFixture) piWorker(status string) {
	f.agents["b-1"] = &Agent{Name: "b-1", PaneID: "w1:p1", Status: status, Session: AgentSession{Agent: "pi"}}
}

func (f *msgFixture) tell(o messageSendOpts) (string, error) {
	f.t.Helper()
	if o.Task == "" {
		o.Task = "b-1"
	}
	if o.Text == "" {
		o.Text = msgRelayText
	}
	var out bytes.Buffer
	err := tellMessageCmd(f.env, o, false, &out)
	return out.String(), err
}

func (f *msgFixture) tick() {
	f.t.Helper()
	if err := deliverQueuedMessages(f.env, []Task{f.task}); err != nil {
		f.t.Fatalf("tick at %s: %v", f.now.Format(time.RFC3339), err)
	}
}

// only is the one message in the store.
func (f *msgFixture) only() messageRecord {
	f.t.Helper()
	entries, _ := os.ReadDir(messagesDir())
	var ids []string
	for _, e := range entries {
		ids = append(ids, e.Name())
	}
	if len(ids) != 1 {
		f.t.Fatalf("messages = %q, want one", ids)
	}
	m, err := getMessage(ids[0])
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *msgFixture) getJSON(id string) map[string]any {
	f.t.Helper()
	var out bytes.Buffer
	if err := messageCmd(f.env, []string{"get", id, "--json"}, &out); err != nil {
		f.t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		f.t.Fatalf("message get --json: %v: %s", err, out.String())
	}
	return m
}

func (f *msgFixture) eventKinds() []string {
	var out []string
	for _, e := range f.events {
		out = append(out, e.Kind)
	}
	return out
}

func messageLog(t *testing.T, id string) []string {
	t.Helper()
	b, err := os.ReadFile(messageEventsPath(id))
	if err != nil {
		t.Fatal(err)
	}
	var states []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var e messageEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("events.jsonl: %v: %q", err, line)
		}
		states = append(states, e.State)
	}
	return states
}

func exitCode(err error) int {
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	if err != nil {
		return 1
	}
	return 0
}

// fakePiWorker is a local pi worker's control socket: it answers ping with
// its idle state and records every prompt.
type fakePiWorker struct {
	mu      sync.Mutex
	idle    bool
	queueIt bool // answer prompts queued even when idle (it turned busy)
	pings   int
	prompts []string
}

func startFakePiWorker(t *testing.T, name string, idle bool) *fakePiWorker {
	t.Helper()
	if err := os.MkdirAll(piControlDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", piControlSocket(name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	if err := os.WriteFile(piControlSocket(name)+".token", []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := &fakePiWorker{idle: idle}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go w.serve(conn)
		}
	}()
	return w
}

func (w *fakePiWorker) serve(conn net.Conn) {
	defer conn.Close()
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return
	}
	var req piRequest
	_ = json.Unmarshal(line, &req)
	w.mu.Lock()
	var res map[string]any
	switch {
	case req.Token != "tok":
		res = map[string]any{"ok": false, "error": "bad token"}
	case req.Op == "ping":
		w.pings++
		res = map[string]any{"ok": true, "idle": w.idle}
	case req.Op == "prompt":
		w.prompts = append(w.prompts, req.Text)
		res = map[string]any{"ok": true, "queued": !w.idle || w.queueIt}
	default:
		res = map[string]any{"ok": false, "error": "unknown op " + req.Op}
	}
	w.mu.Unlock()
	b, _ := json.Marshal(res)
	_, _ = conn.Write(append(b, '\n'))
}

func (w *fakePiWorker) setIdle(idle bool) {
	w.mu.Lock()
	w.idle = idle
	w.mu.Unlock()
}

func (w *fakePiWorker) got() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.prompts)
}

// fakeRPCWorker is a native pi RPC supervisor's socket: status, and prompt
// and steer with receipts that reconcile and never replay, as the real one
// does.
type fakeRPCWorker struct {
	mu       sync.Mutex
	task     string
	status   rpcStatus
	requests []rpcRequest
}

func startFakeRPCWorker(t *testing.T, task string, st rpcStatus) *fakeRPCWorker {
	t.Helper()
	if err := writeTestJSON(filepath.Join(rpcDir(task), "worker.json"), rpcWorker{Task: task}); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", rpcSocket(task))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	w := &fakeRPCWorker{task: task, status: st}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go w.serve(conn)
		}
	}()
	return w
}

func (w *fakeRPCWorker) serve(conn net.Conn) {
	defer conn.Close()
	var req rpcRequest
	if json.NewDecoder(conn).Decode(&req) != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	reply := rpcReply{OK: true}
	switch req.Op {
	case "status":
		st := w.status
		reply.Status = &st
	case "prompt", "steer":
		path := filepath.Join(rpcDir(w.task), "requests", req.ID+".json")
		var old rpcReceipt
		if rpcLoad(path, &old) == nil {
			if old.operation() != req.Op || old.Hash != rpcMessageHash(req.Op, req.Text) {
				reply = rpcReply{Error: "request id reused with different text or operation"}
				break
			}
			reply.Receipt = &old // reconcile, never replay
			break
		}
		if req.Op == "steer" && w.status.Phase != "working" {
			reply = rpcReply{Error: "steering requires a capable running worker; use tell for idle work"}
			break
		}
		w.requests = append(w.requests, req)
		r := rpcReceipt{ID: req.ID, Operation: req.Op, Hash: rpcMessageHash(req.Op, req.Text), State: "accepted", PreviousPhase: w.status.Phase}
		if err := writeTestJSON(path, r); err != nil {
			reply = rpcReply{Error: err.Error()}
			break
		}
		reply.Receipt = &r
		w.status.Phase = "working"
	default:
		reply = rpcReply{Error: "unknown op"}
	}
	_ = json.NewEncoder(conn).Encode(reply)
}

func (w *fakeRPCWorker) set(fn func(*rpcStatus)) {
	w.mu.Lock()
	fn(&w.status)
	w.mu.Unlock()
}

func (w *fakeRPCWorker) got() []rpcRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.requests)
}

// The incident, replayed: the relay names the grant's expiry as its
// not_after; the worker is busy past it. tell says held at once, the
// message expires at the deadline, and the worker coming to rest five
// minutes later gets nothing.
func TestMessageDeadlineIncidentExpiresWhileBusy(t *testing.T) {
	f := newMsgFixture(t)
	f.piWorker("working")
	w := startFakePiWorker(t, "b-1", false)

	start := time.Now()
	out, err := f.tell(messageSendOpts{NotAfter: msgGrantExpiry.Format(time.RFC3339), FactsValidUntil: msgGrantExpiry.Format(time.RFC3339), Key: "grant-active-0105"})
	if err != nil {
		t.Fatalf("tell: %v (%s)", err, out)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("tell took %s; it must report the hold at once", elapsed)
	}
	if !strings.HasPrefix(out, "held: b-1 is working; msg-") || !strings.Contains(out, "or expires at 18:24:05Z") {
		t.Fatalf("tell printed %q", out)
	}
	m := f.only()
	if m.State != messageQueued || m.From == nil || m.From.Kind != qmpKindCoordinator || m.Key != "grant-active-0105" {
		t.Fatalf("record = %+v", m)
	}

	for _, at := range []time.Time{msgGrantApproved.Add(16 * time.Minute), msgGrantApproved.Add(45 * time.Minute), msgGrantExpiry.Add(-time.Second)} {
		f.now = at
		f.tick()
		if m, _ := getMessage(m.ID); m.State != messageQueued {
			t.Fatalf("at %s the message is %s, want still held", at.Format(time.TimeOnly), m.State)
		}
	}
	f.now = msgGrantExpiry
	f.tick()
	if got := f.getJSON(m.ID); got["state"] != messageExpired {
		t.Fatalf("at the deadline: %v", got)
	}
	// The worker comes to rest at 18:29Z.
	w.setIdle(true)
	f.piWorker("idle")
	f.now = msgGrantExpiry.Add(5 * time.Minute)
	f.tick()
	got := f.getJSON(m.ID)
	if got["state"] != messageExpired || got["delivered_at"] != nil || !strings.Contains(got["reason"].(string), "never delivered") {
		t.Fatalf("after rest: %v", got)
	}
	if p := w.got(); len(p) != 0 {
		t.Fatalf("the busy worker received %q", p)
	}
	if log := messageLog(t, m.ID); !slices.Equal(log, []string{"queued", "held", "expired"}) {
		t.Fatalf("events.jsonl = %q", log)
	}
	if k := f.eventKinds(); !slices.Equal(k, []string{qmpEventMessageHeld, qmpEventMessageExpired}) {
		t.Fatalf("protocol events = %q", k)
	}
}

// The same relay to a worker that comes to rest before the deadline is
// delivered once, with its typed header, and marked delivered.
func TestMessageDeadlineDeliveredOnceAtRest(t *testing.T) {
	f := newMsgFixture(t)
	f.piWorker("working")
	w := startFakePiWorker(t, "b-1", false)
	out, err := f.tell(messageSendOpts{NotAfter: msgGrantExpiry.Format(time.RFC3339), FactsValidUntil: msgGrantExpiry.Format(time.RFC3339)})
	if err != nil || !strings.HasPrefix(out, "held: ") {
		t.Fatalf("tell: %q, %v", out, err)
	}
	id := f.only().ID
	f.now = msgGrantApproved.Add(20 * time.Minute)
	f.tick()
	if len(w.got()) != 0 {
		t.Fatal("delivered into a busy worker")
	}
	w.setIdle(true)
	f.piWorker("idle")
	for _, at := range []time.Time{msgGrantApproved.Add(30 * time.Minute), msgGrantApproved.Add(31 * time.Minute), msgGrantExpiry.Add(time.Minute)} {
		f.now = at
		f.tick()
	}
	prompts := w.got()
	if len(prompts) != 1 {
		t.Fatalf("prompts = %q, want exactly one", prompts)
	}
	p := prompts[0]
	header, body, _ := strings.Cut(p, "\n")
	want := "[quartermaster " + id + " from coordinator; sent 17:24Z; not after 18:24Z; facts valid until 18:24Z; automated relay, approves nothing]"
	if !strings.HasPrefix(p, "[quartermaster msg-") || !strings.Contains(p, "approves nothing") || header != want || body != msgRelayText {
		t.Fatalf("prompt = %q", p)
	}
	got := f.getJSON(id)
	if got["state"] != messageDelivered || got["transport"] != messageViaSocket || got["queued_in_agent"] != nil || got["delivered_at"] == nil {
		t.Fatalf("record = %v", got)
	}
	if log := messageLog(t, id); !slices.Equal(log, []string{"queued", "held", "delivered"}) {
		t.Fatalf("events.jsonl = %q", log)
	}
}

// A worker already at rest gets a deadlined message at once; one that turns
// busy as it goes in queues it, and the record and tell say so.
func TestMessageDeadlineFastPath(t *testing.T) {
	t.Run("at rest", func(t *testing.T) {
		f := newMsgFixture(t)
		f.piWorker("idle")
		w := startFakePiWorker(t, "b-1", true)
		out, err := f.tell(messageSendOpts{NotAfter: msgGrantExpiry.Format(time.RFC3339)})
		if err != nil || !strings.HasPrefix(out, "delivered msg-") || !strings.HasSuffix(out, " to b-1 over its control socket\n") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		f.now = msgGrantApproved.Add(10 * time.Minute)
		f.tick()
		if len(w.got()) != 1 || f.only().State != messageDelivered {
			t.Fatalf("prompts %q, state %s", w.got(), f.only().State)
		}
	})
	t.Run("turned busy", func(t *testing.T) {
		f := newMsgFixture(t)
		f.piWorker("idle")
		w := startFakePiWorker(t, "b-1", true)
		w.queueIt = true
		out, err := f.tell(messageSendOpts{NotAfter: msgGrantExpiry.Format(time.RFC3339)})
		if err != nil || !strings.Contains(out, "queued behind its running turn (it turned busy as the message went in); its header carries the deadline") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		if m := f.only(); m.State != messageDelivered || !m.QueuedInAgent || len(w.got()) != 1 {
			t.Fatalf("record %+v, prompts %q", m, w.got())
		}
	})
}

// A key makes a retry safe: the same message is sent once; the key with
// other text exits 12 and sends nothing. Requests that cannot be right exit
// 10, and a deadline already past exits 13; none sends anything.
func TestMessageDeadlineKeyAndRefusals(t *testing.T) {
	f := newMsgFixture(t)
	f.piWorker("idle")
	w := startFakePiWorker(t, "b-1", true)
	notAfter := msgGrantExpiry.Format(time.RFC3339)
	if out, err := f.tell(messageSendOpts{NotAfter: notAfter, Key: "grant-0105"}); err != nil || !strings.HasPrefix(out, "delivered ") {
		t.Fatalf("first: %q, %v", out, err)
	}
	out, err := f.tell(messageSendOpts{NotAfter: notAfter, Key: "grant-0105", By: "worker"})
	if err != nil || !strings.HasPrefix(out, "deduped: key grant-0105 already sent msg-") || !strings.Contains(out, "\ndelivered msg-") {
		t.Fatalf("retry: %q, %v", out, err)
	}
	out, err = f.tell(messageSendOpts{Text: "Different text.", NotAfter: notAfter, Key: "grant-0105"})
	if exitCode(err) != 12 || !strings.Contains(err.Error(), "key_conflict") {
		t.Fatalf("key reused with other text: %q, %v", out, err)
	}
	var js bytes.Buffer
	err = tellMessageCmd(f.env, messageSendOpts{Task: "b-1", Text: "Different text.", NotAfter: notAfter, Key: "grant-0105"}, true, &js)
	if exitCode(err) != 12 || !strings.Contains(js.String(), `"code":"key_conflict"`) {
		t.Fatalf("--json conflict: %q, %v", js.String(), err)
	}
	for name, tc := range map[string]struct {
		o    messageSendOpts
		code int
	}{
		"past deadline": {messageSendOpts{NotAfter: msgGrantApproved.Format(time.RFC3339)}, 13},
		"bad time":      {messageSendOpts{NotAfter: "in an hour"}, 10},
		"bad facts":     {messageSendOpts{FactsValidUntil: "18:24"}, 10},
		"bad urgency":   {messageSendOpts{Urgency: "now"}, 10},
		"bad key":       {messageSendOpts{Key: "has space"}, 10},
		"empty text":    {messageSendOpts{Text: "  ", Key: "k"}, 10},
	} {
		if _, err := f.tell(tc.o); exitCode(err) != tc.code {
			t.Errorf("%s: exit %d (%v), want %d", name, exitCode(err), err, tc.code)
		}
	}
	if p := w.got(); len(p) != 1 {
		t.Fatalf("prompts = %d, want the one", len(p))
	}
}

// interrupt steers a native-RPC worker's running turn only when the
// sender passes the steer autonomy check; otherwise the message goes
// next_turn and tell says why. So does one to a control-socket worker whose
// extension predates steering (picontrol_test.go has the rest).
func TestMessageDeadlineInterrupt(t *testing.T) {
	busy := func(f *msgFixture) *fakeRPCWorker {
		return startFakeRPCWorker(t, "b-1", rpcStatus{Task: "b-1", Phase: "working", Steering: true, RunStarted: f.now.Add(-41 * time.Minute)})
	}
	notAfter := msgGrantExpiry.Format(time.RFC3339)

	t.Run("check fails, held", func(t *testing.T) {
		f := newMsgFixture(t)
		w := busy(f)
		f.enforceErr = fmt.Errorf("%w: steer (class 3) is above b-1's level 2", errNotAutonomous)
		out, err := f.tell(messageSendOpts{NotAfter: notAfter, Urgency: messageInterrupt})
		if err != nil {
			t.Fatal(err)
		}
		first, second, _ := strings.Cut(out, "\n")
		if !strings.HasPrefix(first, "not interrupting: the steer autonomy check (quartermaster autonomy check b-1 --action steer) did not pass for coordinator: not autonomous") ||
			!strings.HasSuffix(first, "; it goes next_turn instead") || !strings.HasPrefix(second, "held: b-1 has been working for 41m; msg-") {
			t.Fatalf("tell printed %q", out)
		}
		if len(w.got()) != 0 || !slices.Equal(f.checks, []string{"b-1 steer coordinator"}) || len(f.notes) != 0 {
			t.Fatalf("requests %+v, checks %q, notes %q", w.got(), f.checks, f.notes)
		}
		if m := f.only(); m.Degraded == "" || m.State != messageQueued {
			t.Fatalf("record = %+v", m)
		}
		// At rest it goes in as a prompt, and the ticker never steers.
		w.set(func(s *rpcStatus) { s.Phase = "idle" })
		f.now = f.now.Add(10 * time.Minute)
		f.tick()
		reqs := w.got()
		if len(reqs) != 1 || reqs[0].Op != "prompt" || reqs[0].ID != f.only().ID || len(f.checks) != 1 {
			t.Fatalf("requests %+v, checks %q", reqs, f.checks)
		}
		if m := f.only(); m.State != messageDelivered || m.Transport != messageViaRPC || m.Receipt != m.ID {
			t.Fatalf("record = %+v", m)
		}
	})

	t.Run("check passes, steered", func(t *testing.T) {
		f := newMsgFixture(t)
		w := busy(f)
		out, err := f.tell(messageSendOpts{NotAfter: notAfter, Urgency: messageInterrupt})
		if err != nil || !strings.HasPrefix(out, "steered b-1's running turn with msg-") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		m := f.only()
		reqs := w.got()
		if len(reqs) != 1 || reqs[0].Op != "steer" || reqs[0].ID != m.ID || !strings.HasPrefix(reqs[0].Text, "[quartermaster "+m.ID+" from coordinator;") {
			t.Fatalf("requests = %+v", reqs)
		}
		if m.State != messageDelivered || m.Transport != messageViaSteer || m.Degraded != "" {
			t.Fatalf("record = %+v", m)
		}
		if len(f.notes) != 1 || !strings.Contains(f.notes[0], "AUTO: [coordinator L3 C3] pi-rpc steer attempt "+m.ID+" by coordinator") {
			t.Fatalf("notes = %q", f.notes)
		}
	})

	t.Run("check fails, no deadline", func(t *testing.T) {
		f := newMsgFixture(t)
		w := busy(f)
		f.enforceErr = errNotAutonomous
		out, err := f.tell(messageSendOpts{Urgency: messageInterrupt})
		if err != nil || !strings.HasPrefix(out, "not interrupting: ") || !strings.Contains(out, "\ndelivered msg-") || !strings.Contains(out, "over native pi RPC; request msg-") || !strings.HasSuffix(out, ", queued behind its running turn\n") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		if reqs := w.got(); len(reqs) != 1 || reqs[0].Op != "prompt" {
			t.Fatalf("requests = %+v", reqs)
		}
		if m := f.only(); m.State != messageDelivered || !m.QueuedInAgent {
			t.Fatalf("record = %+v", m)
		}
	})

	t.Run("control socket", func(t *testing.T) {
		f := newMsgFixture(t)
		f.piWorker("working")
		w := startFakePiWorker(t, "b-1", false)
		out, err := f.tell(messageSendOpts{NotAfter: notAfter, Urgency: messageInterrupt})
		if err != nil || !strings.HasPrefix(out, "not interrupting: b-1's pi session runs an older quartermaster extension, which cannot be steered over its control socket until the session reloads it; it goes next_turn instead\nheld: ") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		if len(f.checks) != 0 || len(w.got()) != 0 {
			t.Fatalf("checks %q, prompts %q", f.checks, w.got())
		}
	})
}

// A native-RPC worker's held message goes in under its own id, so its
// receipt is the message's; a pane worker's is typed in only at rest.
func TestMessageDeadlineOtherTransports(t *testing.T) {
	t.Run("native RPC", func(t *testing.T) {
		f := newMsgFixture(t)
		w := startFakeRPCWorker(t, "b-1", rpcStatus{Task: "b-1", Phase: "working"})
		if out, err := f.tell(messageSendOpts{NotAfter: msgGrantExpiry.Format(time.RFC3339)}); err != nil || !strings.HasPrefix(out, "held: b-1 is working; ") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		f.now = f.now.Add(5 * time.Minute)
		f.tick()
		w.set(func(s *rpcStatus) { s.Phase = "idle" })
		f.now = f.now.Add(5 * time.Minute)
		f.tick()
		f.tick()
		m := f.only()
		if reqs := w.got(); len(reqs) != 1 || reqs[0].ID != m.ID || m.State != messageDelivered || m.QueuedInAgent {
			t.Fatalf("requests %+v, record %+v", reqs, m)
		}
		if _, err := os.Stat(filepath.Join(rpcDir("b-1"), "requests", m.ID+".json")); err != nil {
			t.Fatalf("receipt: %v", err)
		}
	})
	t.Run("pane", func(t *testing.T) {
		f := newMsgFixture(t)
		f.agents["b-1"] = &Agent{Name: "b-1", PaneID: "w1:p1", Status: "working", Session: AgentSession{Agent: "claude"}}
		if out, err := f.tell(messageSendOpts{NotAfter: msgGrantExpiry.Format(time.RFC3339)}); err != nil || !strings.HasPrefix(out, "held: b-1 is working; ") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		f.agents["b-1"].Status = "blocked"
		f.tick()
		if len(f.typed) != 0 {
			t.Fatalf("typed into a blocked pane: %q", f.typed)
		}
		f.agents["b-1"].Status = "idle"
		f.tick()
		f.tick()
		if len(f.typed) != 1 || !strings.HasPrefix(f.typed[0], "w1:p1 [quartermaster msg-") || f.only().Transport != messageViaPane {
			t.Fatalf("typed %q, record %+v", f.typed, f.only())
		}
	})
	t.Run("no deadline, busy pane", func(t *testing.T) {
		f := newMsgFixture(t)
		f.agents["b-1"] = &Agent{Name: "b-1", PaneID: "w1:p1", Status: "working", Session: AgentSession{Agent: "claude"}}
		_, err := f.tell(messageSendOpts{Key: "k1"})
		if err == nil || err.Error() != "b-1 is working; tell it once it is idle" {
			t.Fatalf("err = %v", err)
		}
		if entries, _ := os.ReadDir(messagesDir()); len(entries) != 0 {
			t.Fatalf("a refused message left %d entries", len(entries))
		}
		if bound, _ := filepath.Glob(filepath.Join(qmpKeysDir(), qmpFamilyMessage, "*.json")); len(bound) != 0 {
			t.Fatalf("a refused message bound its key: %q", bound)
		}
	})
	t.Run("closed task", func(t *testing.T) {
		f := newMsgFixture(t)
		f.piWorker("working")
		startFakePiWorker(t, "b-1", false)
		if _, err := f.tell(messageSendOpts{NotAfter: msgGrantExpiry.Format(time.RFC3339)}); err != nil {
			t.Fatal(err)
		}
		// Missing from the pass's open tasks, but not closed: still held.
		f.task.Status = StatusBlocked
		if err := deliverQueuedMessages(f.env, nil); err != nil || f.only().State != messageQueued {
			t.Fatalf("blocked task: %v, %+v", err, f.only())
		}
		f.task.Status = StatusClosed
		if err := deliverQueuedMessages(f.env, nil); err != nil {
			t.Fatal(err)
		}
		if m := f.only(); m.State != messageFailed || m.Reason != "b-1 is closed" {
			t.Fatalf("record = %+v", m)
		}
	})
}

// A queued message can be withdrawn by its sender or the operator, never
// by anyone else, and never once it is delivered or expired.
func TestMessageDeadlineGetAndCancel(t *testing.T) {
	f := newMsgFixture(t)
	f.piWorker("working")
	w := startFakePiWorker(t, "b-1", false)
	if _, err := f.tell(messageSendOpts{NotAfter: msgGrantExpiry.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	id := f.only().ID
	var out bytes.Buffer
	if err := messageCmd(f.env, []string{"get", id}, &out); err != nil || !strings.HasPrefix(out.String(), id+" to b-1 from coordinator: queued\n  urgency next_turn; sent 2027-01-05T17:24:30Z; not after 2027-01-05T18:24:05Z") {
		t.Fatalf("get: %q, %v", out.String(), err)
	}
	f.vars["QUARTERMASTER_BEAD"] = "b-1" // the recipient itself
	if err := messageCmd(f.env, []string{"cancel", id, "--by", "worker"}, &out); exitCode(err) != 14 {
		t.Fatalf("recipient canceled: %v", err)
	}
	delete(f.vars, "QUARTERMASTER_BEAD")
	out.Reset()
	if err := messageCmd(f.env, []string{"cancel", id}, &out); err != nil || out.String() != "canceled "+id+" to b-1; it was never delivered\n" {
		t.Fatalf("cancel: %q, %v", out.String(), err)
	}
	out.Reset()
	if err := messageCmd(f.env, []string{"cancel", id}, &out); err != nil || out.String() != id+" was already canceled\n" {
		t.Fatalf("cancel again: %q, %v", out.String(), err)
	}
	w.setIdle(true)
	f.piWorker("idle")
	f.tick()
	if len(w.got()) != 0 || f.only().State != messageCanceled {
		t.Fatalf("prompts %q, record %+v", w.got(), f.only())
	}
	if err := messageCmd(f.env, []string{"get", "msg-000000000000", "--json"}, &out); exitCode(err) != 11 {
		t.Fatalf("unknown id: %v", err)
	}
	if err := messageCmd(f.env, []string{"get", "../etc"}, &out); exitCode(err) != 10 {
		t.Fatalf("bad id: %v", err)
	}
	if err := messageCmd(f.env, []string{"show", id}, &out); err == nil || !strings.HasPrefix(err.Error(), "usage: ") {
		t.Fatalf("bad verb: %v", err)
	}

	// Expired: cancel is message_expired; the operator can't withdraw a delivered one either.
	g := newMsgFixture(t)
	g.piWorker("working")
	startFakePiWorker(t, "b-1", false)
	if _, err := g.tell(messageSendOpts{NotAfter: msgGrantExpiry.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	g.now = msgGrantExpiry
	g.tick()
	if err := messageCmd(g.env, []string{"cancel", g.only().ID, "--by", "human"}, &out); exitCode(err) != 13 {
		t.Fatalf("cancel expired: %v", err)
	}
}

// A send cut off by a crash is never repeated blind: native RPC's receipt
// says whether it went; any other transport is of unknown delivery.
func TestMessageDeadlineReconcilesCutOffSend(t *testing.T) {
	seed := func(t *testing.T, f *msgFixture, transport string) messageRecord {
		t.Helper()
		if _, err := f.tell(messageSendOpts{NotAfter: msgGrantExpiry.Format(time.RFC3339)}); err != nil {
			t.Fatal(err)
		}
		m := f.only()
		m.Attempt = &messageAttempt{At: f.now, Transport: transport}
		if err := writeMessage(m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	t.Run("socket", func(t *testing.T) {
		f := newMsgFixture(t)
		f.piWorker("working")
		w := startFakePiWorker(t, "b-1", false)
		seed(t, f, messageViaSocket)
		w.setIdle(true)
		f.piWorker("idle")
		f.tick()
		if m := f.only(); m.State != messageDeliveryUnknown || m.Attempt != nil || len(w.got()) != 0 {
			t.Fatalf("record %+v, prompts %q", m, w.got())
		}
	})
	t.Run("rpc never sent", func(t *testing.T) {
		f := newMsgFixture(t)
		w := startFakeRPCWorker(t, "b-1", rpcStatus{Task: "b-1", Phase: "working"})
		seed(t, f, messageViaRPC)
		w.set(func(s *rpcStatus) { s.Phase = "idle" })
		f.tick()
		if m := f.only(); m.State != messageDelivered || len(w.got()) != 1 {
			t.Fatalf("record %+v, requests %+v", m, w.got())
		}
	})
	t.Run("rpc sent", func(t *testing.T) {
		f := newMsgFixture(t)
		w := startFakeRPCWorker(t, "b-1", rpcStatus{Task: "b-1", Phase: "working"})
		m := seed(t, f, messageViaRPC)
		r := rpcReceipt{ID: m.ID, Operation: "prompt", Hash: rpcMessageHash("prompt", messageBody(m)), State: "accepted", PreviousPhase: "idle"}
		if err := writeTestJSON(filepath.Join(rpcDir("b-1"), "requests", m.ID+".json"), r); err != nil {
			t.Fatal(err)
		}
		f.tick()
		if m := f.only(); m.State != messageDelivered || m.Receipt != m.ID || len(w.got()) != 0 {
			t.Fatalf("record %+v, requests %+v", m, w.got())
		}
	})
}

// The ticker runs the hook once a pass: over the protocol fixture, whose
// message's not_after has passed, one pass expires it, and changes nothing
// else but the message's own files and the journal.
func TestMessageDeadlineTickHook(t *testing.T) {
	if !slices.ContainsFunc(registeredTickHooks(), func(h tickHook) bool { return h.Name == "messages" }) {
		t.Fatal("the messages hook is not registered")
	}
	withNoTickHooks(t)
	registerTickHook(messagesTickHook)
	state := tickNoopPass(t)
	got, want := readStateTree(t, state), readStateTree(t, tickNoopGolden)
	const msg = "messages/msg-41c0d2a9b7e3/"
	var m messageRecord
	if err := json.Unmarshal(got[msg+"message.json"], &m); err != nil || m.State != messageExpired {
		t.Fatalf("fixture message: %+v, %v", m, err)
	}
	if !bytes.Contains(got["journal.jsonl"], []byte(`"action":"message.expired"`)) {
		t.Fatalf("journal: %s", got["journal.jsonl"])
	}
	if !bytes.Contains(got["events/log.jsonl"], []byte(`"kind":"message.expired"`)) {
		t.Fatalf("event log missing message.expired: %s", got["events/log.jsonl"])
	}
	for name, w := range want {
		if strings.HasPrefix(name, msg) || name == "journal.jsonl" {
			continue
		}
		if !compatOldEqual(got[name], w) {
			t.Errorf("%s changed", name)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok && !strings.HasPrefix(name, msg) && !strings.HasPrefix(name, "events/") {
			t.Errorf("%s created", name)
		}
	}
}

// tell without the message flags is the tell it was, through main.go: the
// same line, the raw text, and no message record. With one of them it
// is a message, and message get reads it back.
func TestMessageDeadlineTellCLI(t *testing.T) {
	dir := fakeTools(t)
	state, err := os.MkdirTemp("", "qm-msg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgDir := os.Getenv("QUARTERMASTER_CONFIG_DIR")
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("repo = "+jsonString(repo)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"QUARTERMASTER_BEAD", "QUARTERMASTER_ROLE", layerEnv, layerEnvLegacy, "BEADS_DOLT_SERVER_MODE", "HERDR_SOCKET_PATH", "HERDR_ENV"} {
		t.Setenv(k, "")
	}
	t.Setenv("BEADS_DIR", filepath.Join(dir, "beads"))
	t.Setenv("FAKE_BEAD", `[{"id":"b-1","title":"Apply the stack","status":"in_progress"}]`)
	t.Setenv("FAKE_LOCAL_AGENTS", `[{"name":"b-1","pane_id":"w1:p1","agent":"pi","agent_status":"working","agent_session":{"agent":"pi"}}]`)
	w := startFakePiWorker(t, "b-1", false)

	capture := func(args ...string) (string, error) {
		t.Helper()
		orig := os.Stdout
		r, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		done := make(chan struct{})
		go func() { _, _ = buf.ReadFrom(r); close(done) }()
		os.Stdout = pw
		runErr := run(args)
		_ = pw.Close()
		os.Stdout = orig
		<-done
		_ = r.Close()
		return buf.String(), runErr
	}

	out, err := capture("tell", "b-1", "Read your task and continue.")
	if err != nil || out != "sent to b-1 over its control socket, queued behind its running turn\n" {
		t.Fatalf("plain tell: %q, %v", out, err)
	}
	if p := w.got(); len(p) != 1 || p[0] != "Read your task and continue." {
		t.Fatalf("plain tell sent %q", p)
	}
	if _, err := os.Stat(messagesDir()); !os.IsNotExist(err) {
		t.Fatalf("plain tell recorded a message: %v", err)
	}

	notAfter := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	out, err = capture("tell", "b-1", msgRelayText, "--not-after", notAfter, "--key", "grant-0105")
	if err != nil || !strings.HasPrefix(out, "held: b-1 is working; msg-") {
		t.Fatalf("tell --not-after: %q, %v", out, err)
	}
	id := strings.Fields(strings.TrimPrefix(out, "held: b-1 is working; "))[0]
	out, err = capture("message", "get", id, "--json")
	var m messageRecord
	if err != nil || json.Unmarshal([]byte(out), &m) != nil || m.State != messageQueued || m.NotAfter == nil || m.NotAfter.Format(time.RFC3339) != notAfter {
		t.Fatalf("message get: %q, %v", out, err)
	}
	if _, err := capture("tell", "b-1", "Other text.", "--not-after", notAfter, "--key", "grant-0105"); exitCode(err) != 12 {
		t.Fatalf("key conflict through the CLI: %v", err)
	}
	if len(w.got()) != 1 {
		t.Fatalf("held message reached the busy worker: %q", w.got())
	}

	// A native-RPC worker: the plain tell's own request id and receipt.
	rw := startFakeRPCWorker(t, "b-1", rpcStatus{Task: "b-1", Phase: "working"})
	out, err = capture("tell", "b-1", "Continue.")
	reqs := rw.got()
	if err != nil || len(reqs) != 1 || reqs[0].Text != "Continue." || !strings.HasPrefix(reqs[0].ID, "tell-") || out != "sent to b-1 over native pi RPC; request "+reqs[0].ID+"\n" {
		t.Fatalf("plain tell over RPC: %q, %v, %+v", out, err, reqs)
	}
	if _, err := os.Stat(filepath.Join(rpcDir("b-1"), "requests", reqs[0].ID+".json")); err != nil {
		t.Fatalf("receipt: %v", err)
	}
	if entries, _ := os.ReadDir(messagesDir()); len(entries) != 1 {
		t.Fatalf("plain tell over RPC recorded a message: %d entries", len(entries))
	}
}
