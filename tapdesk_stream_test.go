package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// deskStreamRecorder is the response a stream test reads: it records what the
// stream wrote and, for each write, the snapshot cache generation at that
// moment.
type deskStreamRecorder struct {
	mu     sync.Mutex
	header http.Header
	code   int
	w      io.Writer
	gen    func() uint64
	writes []deskStreamWrite
}

type deskStreamWrite struct {
	text string
	gen  uint64
}

func (r *deskStreamRecorder) Header() http.Header { return r.header }
func (r *deskStreamRecorder) WriteHeader(code int) {
	r.mu.Lock()
	r.code = code
	r.mu.Unlock()
}
func (r *deskStreamRecorder) Flush() {}
func (r *deskStreamRecorder) Write(b []byte) (int, error) {
	r.mu.Lock()
	r.writes = append(r.writes, deskStreamWrite{text: string(b), gen: r.gen()})
	r.mu.Unlock()
	return r.w.Write(b)
}
func (r *deskStreamRecorder) written() []deskStreamWrite {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.writes)
}
func (r *deskStreamRecorder) status() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.code
}

type deskStreamConn struct {
	rec    *deskStreamRecorder
	frames <-chan string
	cancel context.CancelFunc
	done   <-chan struct{}
}

// openDeskStream connects to GET /desk/stream as the allowed phone and waits
// until the stream has written its preamble, so events emitted afterwards are
// after its high-water mark.
func openDeskStream(t *testing.T, s *tapServer) *deskStreamConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	pr, pw := io.Pipe()
	rec := &deskStreamRecorder{header: http.Header{}, w: pw, gen: func() uint64 {
		s.inboxCache.mu.Lock()
		defer s.inboxCache.mu.Unlock()
		return s.inboxCache.gen
	}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handler().ServeHTTP(rec, httptestRequest(ctx, tapGuardName+"/desk/stream"))
		_ = pw.Close()
	}()
	// readSSEFrames only yields "event:" frames; the preamble is seen in the
	// recorder.
	frames := readSSEFrames(pr)
	deadline := time.Now().Add(5 * time.Second)
	for len(rec.written()) == 0 {
		select {
		case <-done:
			t.Fatalf("the stream ended before it started (status %d)", rec.status())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the stream wrote no preamble")
		}
		time.Sleep(5 * time.Millisecond)
	}
	c := &deskStreamConn{rec: rec, frames: frames, cancel: cancel, done: done}
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return c
}

const deskStreamPing = "event: ping\ndata: {}\n\n"

// nextChange returns the next change frame, passing over pings.
func (c *deskStreamConn) nextChange(t *testing.T) deskChangeFrame {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case raw, ok := <-c.frames:
			if !ok {
				t.Fatal("the stream ended with no change frame")
			}
			if strings.HasPrefix(raw, "event: ping") {
				continue
			}
			if !strings.HasPrefix(raw, "event: change\ndata: ") {
				t.Fatalf("frame = %q, want a change frame", raw)
			}
			var f deskChangeFrame
			if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(raw, "event: change\ndata: "))), &f); err != nil {
				t.Fatalf("change frame %q: %v", raw, err)
			}
			return f
		case <-timeout:
			t.Fatal("no change frame")
		}
	}
}

// expectNoFrame fails if a change frame arrives within d. Pings do not count.
func (c *deskStreamConn) expectNoFrame(t *testing.T, d time.Duration) {
	t.Helper()
	timeout := time.After(d)
	for {
		select {
		case raw, ok := <-c.frames:
			if ok && !strings.HasPrefix(raw, "event: ping") {
				t.Fatalf("unexpected frame %q", raw)
			}
			if !ok {
				return
			}
		case <-timeout:
			return
		}
	}
}

func deskStreamTimings(t *testing.T, keep, coalesce time.Duration) {
	t.Helper()
	oldKeep, oldCoalesce := deskStreamKeep, deskStreamCoalesce
	deskStreamKeep, deskStreamCoalesce = keep, coalesce
	t.Cleanup(func() { deskStreamKeep, deskStreamCoalesce = oldKeep, oldCoalesce })
}

func newDeskStreamServer(t *testing.T) *tapServer {
	t.Helper()
	testTapOwnIP(t)
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) { return nil, false })
	s.base = tapGuardName
	return s
}

// emitDeskStreamEvent appends one event to the log and returns it with the
// seq the log gave it.
func emitDeskStreamEvent(t *testing.T, kind, task string) qmpEvent {
	t.Helper()
	ev, err := qmpEmit(qmpEvent{Kind: kind, Subject: qmpSubject{Task: task}})
	if err != nil {
		t.Fatalf("emit %s: %v", kind, err)
	}
	bounds, err := readEventLogBounds()
	if err != nil {
		t.Fatal(err)
	}
	ev.Seq = bounds.LatestSeq
	return ev
}

func TestDeskStreamRefusals(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newDeskStreamServer(t)
	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/stream", nil, nil, "127.0.0.1:4000")
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "event:") {
		t.Fatalf("GET from a non-tailnet address = %d %q, want 403", rec.Code, rec.Body.String())
	}
	assertDeskSecurityHeaders(t, "GET /desk/stream", rec.Header())
	s.whois = func(string) (tapIdentity, error) { return tapIdentity{Device: "someone-elses-phone"}, nil }
	if rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/stream", nil, nil, tapPhoneAddr); rec.Code != http.StatusForbidden {
		t.Fatalf("GET from a device that is not allowed = %d, want 403", rec.Code)
	}
	s = newDeskStreamServer(t)
	rec = doDeskReq(s, http.MethodPost, tapGuardName+"/desk/stream", nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("POST = %d (Allow %q), want 405", rec.Code, rec.Header().Get("Allow"))
	}
	// There is no /inbox alias for it, as for the activity stream.
	if rec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox/desk/stream", nil, nil, tapPhoneAddr); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /inbox/desk/stream = %d, want 404", rec.Code)
	}
}

// A change frame names what changed by identifier only, covers one burst,
// and starts from the log's position when the stream connected.
func TestDeskStreamChangeFrames(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	deskStreamTimings(t, 10*time.Second, 80*time.Millisecond)
	s := newDeskStreamServer(t)
	emitDeskStreamEvent(t, "run.created", "task-old") // before the stream: not replayed

	// Opening the stream drops the snapshot cache: the page refetches when
	// the stream opens, and what it gets must not predate the position the
	// stream starts from.
	s.inboxCache.mu.Lock()
	genAtConnect := s.inboxCache.gen
	s.inboxCache.mu.Unlock()
	c := openDeskStream(t, s)
	if c.rec.written()[0].gen <= genAtConnect {
		t.Fatalf("the snapshot cache was not dropped before the stream's first byte (generation %d, was %d)", c.rec.written()[0].gen, genAtConnect)
	}
	if ct := c.rec.header.Get("Content-Type"); c.rec.status() != http.StatusOK || !strings.HasPrefix(ct, "text/event-stream") || c.rec.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("stream response = %d %q", c.rec.status(), ct)
	}
	assertDeskSecurityHeaders(t, "GET /desk/stream", c.rec.header)
	if first := c.rec.written()[0].text; first != "retry: 5000\n\n" {
		t.Fatalf("preamble = %q", first)
	}
	c.expectNoFrame(t, 150*time.Millisecond)

	// One burst, one frame.
	genBefore := c.rec.gen()
	emitDeskStreamEvent(t, "run.updated", "task-1")
	emitDeskStreamEvent(t, "run.updated", "task-2")
	last := emitDeskStreamEvent(t, "notify.needs_me", "task-1")
	f := c.nextChange(t)
	if f.Seq != last.Seq || !slices.Equal(f.Kinds, []string{"run.updated", "notify.needs_me"}) || !slices.Equal(f.Tasks, []string{"task-1", "task-2"}) || f.More {
		t.Fatalf("frame = %+v, want seq %d for the whole burst", f, last.Seq)
	}
	// The snapshot cache was dropped before the frame was written: a page
	// that refetches on the frame cannot be served what was cached before
	// the change.
	writes := c.rec.written()
	frameWrite := writes[len(writes)-1]
	if !strings.HasPrefix(frameWrite.text, "event: change") || frameWrite.gen <= genBefore {
		t.Fatalf("cache generation at the frame = %d, before the events = %d (%q)", frameWrite.gen, genBefore, frameWrite.text)
	}

	// Kinds the desk does not show raise no frame, and are not replayed by
	// the next one.
	emitDeskStreamEvent(t, "lease.acquired", "task-3")
	emitDeskStreamEvent(t, "message.delivered", "task-3")
	c.expectNoFrame(t, 250*time.Millisecond)
	next := emitDeskStreamEvent(t, "decision.opened", "task-4")
	if f := c.nextChange(t); f.Seq != next.Seq || !slices.Equal(f.Kinds, []string{"decision.opened"}) || !slices.Equal(f.Tasks, []string{"task-4"}) {
		t.Fatalf("frame after ignored kinds = %+v", f)
	}
	// A frame carries nothing but identifiers.
	for _, w := range c.rec.written() {
		if strings.Contains(w.text, "evt-") || strings.Contains(w.text, "\"at\"") || strings.Contains(w.text, "text") {
			t.Fatalf("the stream wrote event content: %q", w.text)
		}
	}
}

// A quiet stream pings, as an event the page can see (it cannot see an SSE
// comment), so the page can tell a quiet stream from a dead connection.
func TestDeskStreamPingsWhenQuiet(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	deskStreamTimings(t, 40*time.Millisecond, 10*time.Millisecond)
	c := openDeskStream(t, newDeskStreamServer(t))
	deadline := time.Now().Add(5 * time.Second)
	for {
		pings := 0
		for _, w := range c.rec.written() {
			if w.text == deskStreamPing {
				pings++
			}
		}
		if pings >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a quiet stream sent %d ping(s): %+v", pings, c.rec.written())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// On the file store the stream's wait wakes on an append in this process and
// otherwise re-reads the log about once a second, not continuously.
func TestDeskStreamWaitOnFileStore(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	req := EventPollRequest{Filter: EventFilter{Kinds: deskStreamKinds}, Limit: deskStreamPage}
	start := time.Now()
	resp, err := deskStreamWait(context.Background(), req, 120*time.Millisecond)
	if err != nil || len(resp.Events) != 0 || time.Since(start) < 100*time.Millisecond {
		t.Fatalf("a wait with no events = %d event(s), %v, after %s", len(resp.Events), err, time.Since(start))
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		_, _ = qmpEmit(qmpEvent{Kind: "run.updated", Subject: qmpSubject{Task: "task-1"}})
	}()
	start = time.Now()
	resp, err = deskStreamWait(context.Background(), req, 10*time.Second)
	if err != nil || len(resp.Events) != 1 || resp.Events[0].Subject.Task != "task-1" {
		t.Fatalf("a wait woken by an append = %+v, %v", resp.Events, err)
	}
	if took := time.Since(start); took > deskStreamFilePoll {
		t.Fatalf("an append in this process took %s to wake the wait; it should not need the %s re-read", took, deskStreamFilePoll)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if resp, err := deskStreamWait(ctx, EventPollRequest{Since: resp.NextSince, Filter: req.Filter, Limit: req.Limit}, 10*time.Second); err != nil || len(resp.Events) != 0 {
		t.Fatalf("a cancelled wait = %+v, %v", resp, err)
	}
}

// A frame's lists are bounded; More says when one was cut.
func TestDeskChangeFrameBounds(t *testing.T) {
	f := deskChangeFrame{}
	var events []qmpEvent
	for i := range deskStreamMaxTasks + 5 {
		events = append(events, qmpEvent{Kind: "task.note_added", Subject: qmpSubject{Task: fmt.Sprintf("task-%d", i)}})
	}
	f.add(events)
	if len(f.Tasks) != deskStreamMaxTasks || !f.More || !slices.Equal(f.Kinds, []string{"task.note_added"}) {
		t.Fatalf("tasks = %d, more = %v, kinds = %v", len(f.Tasks), f.More, f.Kinds)
	}
	g := deskChangeFrame{}
	events = nil
	for i := range deskStreamMaxKinds + 1 {
		events = append(events, qmpEvent{Kind: fmt.Sprintf("run.k%d", i), Subject: qmpSubject{Task: "task-1"}})
	}
	// A subject that is not a task ID, and an empty one, are left out.
	events = append(events, qmpEvent{Kind: "run.k0", Subject: qmpSubject{Task: "../etc/passwd"}}, qmpEvent{Kind: "run.k0"})
	g.add(events)
	if len(g.Kinds) != deskStreamMaxKinds || !g.More || !slices.Equal(g.Tasks, []string{"task-1"}) {
		t.Fatalf("kinds = %d, more = %v, tasks = %v", len(g.Kinds), g.More, g.Tasks)
	}
}

// A device removed from [tap] devices, or a locked session, ends the stream
// with nothing more written: not the pending change, not a keepalive.
func TestDeskStreamRevocationEndsItSilently(t *testing.T) {
	for name, trigger := range map[string]func(t *testing.T){
		"on a change":   func(t *testing.T) { emitDeskStreamEvent(t, "run.updated", "task-1") },
		"on keepalive":  func(t *testing.T) {},
		"on both, late": func(t *testing.T) { time.Sleep(60 * time.Millisecond); emitDeskStreamEvent(t, "run.updated", "task-2") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
			deskStreamTimings(t, 120*time.Millisecond, 20*time.Millisecond)
			s := newDeskStreamServer(t)
			var mu sync.Mutex
			devices := []string{"iphone181"}
			s.tapPolicy = func() (TapConfig, error) {
				mu.Lock()
				defer mu.Unlock()
				return TapConfig{Enabled: true, Devices: slices.Clone(devices)}, nil
			}
			c := openDeskStream(t, s)
			// A ping goes out while the device is still allowed.
			deadline := time.Now().Add(5 * time.Second)
			for !slices.ContainsFunc(c.rec.written(), func(w deskStreamWrite) bool { return w.text == deskStreamPing }) {
				if time.Now().After(deadline) {
					t.Fatal("no ping from an allowed stream")
				}
				time.Sleep(10 * time.Millisecond)
			}
			mu.Lock()
			devices = []string{"another-phone"}
			mu.Unlock()
			before := len(c.rec.written())
			trigger(t)
			select {
			case <-c.done:
			case <-time.After(5 * time.Second):
				t.Fatal("the stream outlived the device's removal")
			}
			if after := c.rec.written(); len(after) != before {
				t.Fatalf("the stream wrote %+v after the device was removed", after[before:])
			}
		})
	}
}

// The stream lives a bounded time and then ends, so the page reconnects and
// re-authenticates from scratch.
func TestDeskStreamLifetime(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	deskStreamTimings(t, 30*time.Millisecond, 10*time.Millisecond)
	old := deskStreamLifetime
	deskStreamLifetime = 150 * time.Millisecond
	t.Cleanup(func() { deskStreamLifetime = old })
	c := openDeskStream(t, newDeskStreamServer(t))
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream outlived its lifetime")
	}
}

// On the Postgres store a task write raises its own event (migration 0012),
// and the stream turns it into a frame naming the task.
func TestDeskStreamTaskChangesOnPostgres(t *testing.T) {
	env := newStorePGTestEnv(t)
	deskStreamTimings(t, 10*time.Second, 80*time.Millisecond)
	existing := env.create(t, "Already there")
	s := newDeskStreamServer(t)
	c := openDeskStream(t, s)
	c.expectNoFrame(t, 200*time.Millisecond)

	created := env.create(t, "Brand new")
	f := c.nextChange(t)
	if !slices.Contains(f.Kinds, qmpEventTaskCreated) || !slices.Contains(f.Tasks, created) || slices.Contains(f.Tasks, existing) || f.Seq == 0 {
		t.Fatalf("frame for a created task = %+v (created %s)", f, created)
	}
	if err := (Tasks{}).Note(existing, "a note the frame must not carry"); err != nil {
		t.Fatal(err)
	}
	f = c.nextChange(t)
	if !slices.Equal(f.Kinds, []string{qmpEventTaskNoteAdded}) || !slices.Equal(f.Tasks, []string{existing}) {
		t.Fatalf("frame for a note = %+v", f)
	}
	for _, w := range c.rec.written() {
		if strings.Contains(w.text, "Brand new") || strings.Contains(w.text, "a note the frame") {
			t.Fatalf("the stream wrote task text: %q", w.text)
		}
	}
	// Retention: nothing is old enough to go, and the prune runs as qm_app.
	if n, err := pruneTaskEvents(context.Background(), time.Now().Add(-taskEventRetention)); err != nil || n != 0 {
		t.Fatalf("pruneTaskEvents = %d, %v", n, err)
	}
	env.sql(t, "UPDATE qm_core.events SET created_at = now() - interval '31 days' WHERE kind = 'task.note_added';")
	// The newest row of the log is kept whatever its age, so the log's
	// position never moves back.
	if n, err := pruneTaskEvents(context.Background(), time.Now().Add(-taskEventRetention)); err != nil || n != 0 {
		t.Fatalf("pruneTaskEvents with the aged event newest = %d, %v; want 0", n, err)
	}
	env.create(t, "Newer still")
	if n, err := pruneTaskEvents(context.Background(), time.Now().Add(-taskEventRetention)); err != nil || n != 1 {
		t.Fatalf("pruneTaskEvents after ageing a note event = %d, %v; want 1", n, err)
	}
	if got := env.sql(t, "SELECT count(*) FROM qm_core.events WHERE kind = 'task.created';"); got != "3" {
		t.Fatalf("%s task.created events left, want 3", got)
	}
}

// The tick hook prunes at most once an hour and is a no-op on the file store.
func TestTaskEventPruneTickHook(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv(storeBackendEnv, "")
	if n, err := pruneTaskEvents(context.Background(), time.Now()); n != 0 || err != nil {
		t.Fatalf("pruneTaskEvents on the file store = %d, %v", n, err)
	}
	taskEventLastPrune.Store(0)
	t.Cleanup(func() { taskEventLastPrune.Store(0) })
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	if err := taskEventPruneTickHook(Ticker{}, tickPass{Now: now}); err != nil || taskEventLastPrune.Load() != now.UnixNano() {
		t.Fatalf("first pass: %v (last %d)", err, taskEventLastPrune.Load())
	}
	if err := taskEventPruneTickHook(Ticker{}, tickPass{Now: now.Add(59 * time.Minute)}); err != nil || taskEventLastPrune.Load() != now.UnixNano() {
		t.Fatalf("a pass within the hour pruned again: %v", err)
	}
	later := now.Add(61 * time.Minute)
	if err := taskEventPruneTickHook(Ticker{}, tickPass{Now: later}); err != nil || taskEventLastPrune.Load() != later.UnixNano() {
		t.Fatalf("a pass after the hour did not prune: %v", err)
	}
	if !slices.ContainsFunc(registeredTickHooks(), func(h tickHook) bool { return h.Name == "events.prune-task" }) {
		t.Fatal("the prune hook is not registered")
	}
}
