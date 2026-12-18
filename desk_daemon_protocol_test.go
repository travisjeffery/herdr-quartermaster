package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeskSubmitLegacySocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "desk.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	client := NewDeskDaemonClient(sock, "test")
	var admitted atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// The old decoder ignores unknown fields, and only understands "submit".
			var req struct{ Op, Text string }
			reply := DeskDaemonReply{Code: DeskDaemonCodeBadRequest, Error: "unknown desk daemon op"}
			if err := json.NewDecoder(conn).Decode(&req); err == nil && req.Op == "submit" {
				admitted.Add(1)
				reply = DeskDaemonReply{OK: true, Input: &DeskInputRecord{Text: req.Text}}
			}
			_ = json.NewEncoder(conn).Encode(reply)
			_ = conn.Close()
		}
	}()
	_, _, err = client.Submit(t.Context(), DeskSubmitInput{InputID: "with-image", Text: "caption", AttachmentIDs: []string{"att_0123456789abcdef"}})
	var de *DeskDaemonError
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeBadRequest || admitted.Load() != 0 {
		t.Fatalf("legacy daemon must refuse without admitting caption: err=%v admissions=%d", err, admitted.Load())
	}
	// A reply is refused the same way: its text is never admitted without
	// the message it replies to.
	_, _, err = client.Submit(t.Context(), DeskSubmitInput{InputID: "with-reply", Text: "do the rollout first", ReplyTo: &DeskReplyTo{TurnID: "turn-0123456789ab"}})
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeBadRequest || !strings.Contains(de.Message, "older build") || admitted.Load() != 0 {
		t.Fatalf("legacy daemon must refuse a reply without admitting its text: err=%v admissions=%d", err, admitted.Load())
	}
	in, _, err := client.Submit(t.Context(), DeskSubmitInput{InputID: "plain", Text: "plain text"})
	if err != nil || in.Text != "plain text" || admitted.Load() != 1 {
		t.Fatalf("legacy text submission: input=%+v err=%v admissions=%d", in, err, admitted.Load())
	}
}

func TestDeskDaemonSocketAuthAndCursorReplay(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())

	// Wrong token is rejected with unauthorized (401).
	badClient := NewDeskDaemonClient(deskDaemonSocket(), "wrong-token")
	_, err := badClient.Status(context.Background())
	var de *DeskDaemonError
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeUnauthorized || de.HTTPStatus() != 401 {
		t.Fatalf("bad token err = %v, want unauthorized (401)", err)
	}

	// Open a live NDJSON stream from cursor 0 before submitting input.
	streamCtx, cancelStream := context.WithCancel(context.Background())
	defer cancelStream()
	framesCh := make(chan DeskDaemonStreamFrame, 64)
	streamDone := make(chan error, 1)
	go func() {
		streamDone <- client.StreamEvents(streamCtx, "", 0, func(f DeskDaemonStreamFrame) error {
			framesCh <- f
			return nil
		})
	}()

	// Receive initial ready frame.
	var ready DeskDaemonStreamFrame
	select {
	case ready = <-framesCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ready frame")
	}
	if ready.Type != "ready" || ready.StreamID == "" {
		t.Fatalf("unexpected first frame: %+v", ready)
	}

	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{
		InputID:  "inp-stream-1",
		ClientID: "web-2",
		Text:     "stream test",
	}); err != nil {
		t.Fatal(err)
	}

	// Collect live stream events through turn_end, verifying strict monotonic seq
	// and streaming deltas (thinking, text, tool start/update/end, message, turn_end).
	seenKinds := map[string]bool{}
	var lastSeq int64
	deadline := time.After(10 * time.Second)
	for !seenKinds[DeskUIEventTurnEnd] {
		select {
		case f := <-framesCh:
			if f.Type == "event" && f.Event != nil {
				if f.Event.Seq <= lastSeq {
					t.Fatalf("non-monotonic seq %d <= %d", f.Event.Seq, lastSeq)
				}
				if f.Event.StreamID != ready.StreamID {
					t.Fatalf("stream_id mismatch %q != %q", f.Event.StreamID, ready.StreamID)
				}
				lastSeq = f.Event.Seq
				seenKinds[f.Event.Kind] = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn_end; seen=%v", seenKinds)
		}
	}
	cancelStream()
	<-streamDone

	for _, wantKind := range []string{
		DeskUIEventInputAdmitted,
		DeskUIEventInputState,
		DeskUIEventTurnStart,
		DeskUIEventAssistantThinkingDelta,
		DeskUIEventToolStart,
		DeskUIEventToolUpdate,
		DeskUIEventToolEnd,
		DeskUIEventAssistantTextDelta,
		DeskUIEventAssistantMessage,
		DeskUIEventTurnEnd,
	} {
		if !seenKinds[wantKind] {
			t.Errorf("missing UI event kind %q in stream (seen=%v)", wantKind, seenKinds)
		}
	}

	// Reconnect replay from mid-stream cursor returns strictly events > cursor
	// and NEVER replays any prompt to Pi.
	promptsBefore := len(env.promptMessages(t))
	midSeq := lastSeq / 2
	page, err := client.Events(context.Background(), ready.StreamID, midSeq, 200)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) == 0 || page.Events[0].Seq != midSeq+1 || page.Events[len(page.Events)-1].Seq != lastSeq {
		t.Fatalf("unexpected replay window from %d..%d: got %d events", midSeq, lastSeq, len(page.Events))
	}
	if got := len(env.promptMessages(t)); got != promptsBefore {
		t.Fatalf("replaying events triggered Pi prompt: %d != %d", got, promptsBefore)
	}

	// Stale/mismatched stream_id returns explicit reset_required (410).
	resetPage, err := client.Events(context.Background(), "dstream-stale0000000000", 1, 50)
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeResetRequired || !de.ResetRequired || de.ResetReason != "stream_id_mismatch" || de.HTTPStatus() != 410 {
		t.Fatalf("stale stream_id err = %v (page=%+v), want reset_required (410)", err, resetPage)
	}

	// Cursor ahead of stream returns explicit reset_required.
	_, err = client.Events(context.Background(), ready.StreamID, lastSeq+99, 50)
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeResetRequired || de.ResetReason != "cursor_ahead_of_stream" {
		t.Fatalf("ahead cursor err = %v, want cursor_ahead_of_stream", err)
	}
}

func TestDeskDaemonHTTPAndSSEProjection(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())

	var authOK atomic.Bool
	authOK.Store(true)
	proj := &DeskDaemonHTTPProjection{
		AuthorizeTick: func(*http.Request) bool { return authOK.Load() },
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/status", proj.ServeStatus)
	mux.HandleFunc("/snapshot", proj.ServeSnapshot)
	mux.HandleFunc("/events", proj.ServeEventsSSE)
	mux.HandleFunc("/submit", proj.ServeSubmit)
	mux.HandleFunc("/inputs", proj.ServeInputs)
	mux.HandleFunc("/reconcile", proj.ServeReconcile)
	mux.HandleFunc("/rotate", proj.ServeRotate)
	mux.HandleFunc("/ack", proj.ServeAck)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. GET /status + GET /snapshot.
	resp, err := http.Get(srv.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	var stReply DeskDaemonReply
	if err := json.NewDecoder(resp.Body).Decode(&stReply); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !stReply.OK || stReply.Status == nil || !stReply.Status.Alive {
		t.Fatalf("GET /status = %d %+v", resp.StatusCode, stReply)
	}

	resp, err = http.Get(srv.URL + "/snapshot?limit=50")
	if err != nil {
		t.Fatal(err)
	}
	var snapReply DeskDaemonReply
	if err := json.NewDecoder(resp.Body).Decode(&snapReply); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || snapReply.Snapshot == nil || snapReply.Snapshot.Cursor == "" {
		t.Fatalf("GET /snapshot = %d %+v", resp.StatusCode, snapReply)
	}
	startCursor := snapReply.Snapshot.Cursor

	// 2. Stale Last-Event-ID on GET /events returns 410 Gone with reset_required.
	staleReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/events", nil)
	staleReq.Header.Set("Last-Event-ID", "dstream-old000000000000:1")
	staleResp, err := http.DefaultClient.Do(staleReq)
	if err != nil {
		t.Fatal(err)
	}
	var staleBody DeskDaemonReply
	_ = json.NewDecoder(staleResp.Body).Decode(&staleBody)
	staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusGone || !staleBody.ResetRequired || staleBody.ResetReason != "stream_id_mismatch" {
		t.Fatalf("stale SSE = %d %+v, want 410 reset_required", staleResp.StatusCode, staleBody)
	}

	// 3. Open live SSE stream from startCursor using Last-Event-ID.
	sseCtx, cancelSSE := context.WithCancel(context.Background())
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/events", nil)
	sseReq.Header.Set("Last-Event-ID", startCursor)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE response = %d CT=%q", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}

	// 4. POST /submit -> 202 Accepted; equal retry -> 200 OK; conflict -> 409 Conflict.
	postJSON := func(path string, payload any) (*http.Response, DeskDaemonReply) {
		t.Helper()
		b, _ := json.Marshal(payload)
		r, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		var out DeskDaemonReply
		_ = json.NewDecoder(r.Body).Decode(&out)
		r.Body.Close()
		return r, out
	}
	r1, rep1 := postJSON("/submit", DeskSubmitInput{InputID: "http-inp-1", ClientID: "iphone", Text: "status check"})
	if r1.StatusCode != http.StatusAccepted || !rep1.OK || rep1.Deduped {
		t.Fatalf("first POST /submit = %d %+v", r1.StatusCode, rep1)
	}
	r2, rep2 := postJSON("/submit", DeskSubmitInput{InputID: "http-inp-1", ClientID: "iphone", Text: "status check"})
	if r2.StatusCode != http.StatusOK || !rep2.OK || !rep2.Deduped {
		t.Fatalf("retry POST /submit = %d %+v", r2.StatusCode, rep2)
	}
	r3, rep3 := postJSON("/submit", DeskSubmitInput{InputID: "http-inp-1", ClientID: "iphone", Text: "mutated payload"})
	if r3.StatusCode != http.StatusConflict || rep3.Code != DeskDaemonCodeConflict {
		t.Fatalf("conflict POST /submit = %d %+v", r3.StatusCode, rep3)
	}

	// 5. Read SSE frames until turn_end and verify SSE id/event/data framing.
	type sseEvent struct {
		id, event, data string
	}
	eventsCh := make(chan sseEvent, 64)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		var cur sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if cur.event != "" || cur.data != "" {
					eventsCh <- cur
					cur = sseEvent{}
				}
			case strings.HasPrefix(line, "id: "):
				cur.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				cur.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.data = strings.TrimPrefix(line, "data: ")
			}
		}
		close(eventsCh)
	}()

	gotTurnEnd := false
	gotAssistantDelta := false
	deadline := time.After(10 * time.Second)
	for !gotTurnEnd {
		select {
		case ev, ok := <-eventsCh:
			if !ok {
				t.Fatal("SSE stream closed before turn_end")
			}
			if _, _, err := ParseDeskUICursor(ev.id); err != nil {
				t.Fatalf("bad SSE id %q: %v", ev.id, err)
			}
			var decoded DeskUIEvent
			if err := json.Unmarshal([]byte(ev.data), &decoded); err != nil {
				t.Fatalf("bad SSE JSON data %q: %v", ev.data, err)
			}
			if decoded.Kind != ev.event {
				t.Fatalf("SSE event %q != decoded kind %q", ev.event, decoded.Kind)
			}
			if ev.event == DeskUIEventAssistantTextDelta {
				gotAssistantDelta = true
			}
			if ev.event == DeskUIEventTurnEnd {
				gotTurnEnd = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for SSE turn_end")
		}
	}
	if !gotAssistantDelta {
		t.Fatal("expected assistant_text_delta over SSE")
	}

	// 6. Revocation via AuthorizeTick terminates the SSE stream promptly.
	authOK.Store(false)
	select {
	case _, ok := <-eventsCh:
		for ok {
			_, ok = <-eventsCh
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SSE stream did not close on AuthorizeTick revocation")
	}
	cancelSSE()

	// 7. GET /inputs and POST /rotate over HTTP projection.
	inResp, err := http.Get(srv.URL + "/inputs?input_id=http-inp-1")
	if err != nil {
		t.Fatal(err)
	}
	var inRep DeskDaemonReply
	_ = json.NewDecoder(inResp.Body).Decode(&inRep)
	inResp.Body.Close()
	if inResp.StatusCode != http.StatusOK || inRep.Input == nil || inRep.Input.State != DeskInputCompleted {
		t.Fatalf("GET /inputs = %d %+v", inResp.StatusCode, inRep)
	}

	rotResp, rotRep := postJSON("/rotate", map[string]any{"fresh": true, "reason": "http_test"})
	if rotResp.StatusCode != http.StatusOK || !rotRep.OK {
		t.Fatalf("POST /rotate = %d %+v", rotResp.StatusCode, rotRep)
	}
	waitDeskCondition(t, "http rotate ready", func() bool {
		st, err := client.Status(context.Background())
		return err == nil && st.Phase == deskDaemonPhaseIdle && st.Rotation != nil && st.Rotation.Result == "ready"
	})
}

func TestDeskDaemonCLIRegistrationLayer2FenceAndConfig(t *testing.T) {
	cmdRegistryConfig(t)
	if !slices.ContainsFunc(registeredCommands(), func(s string) bool {
		return strings.HasPrefix(s, "quartermaster desk daemon ")
	}) {
		t.Fatalf("desk daemon not listed in registeredCommands: %v", registeredCommands())
	}

	// Layer 2 caller is strictly refused `quartermaster desk daemon ...`.
	t.Setenv(layerEnv, layerExec)
	if err := run([]string{"desk", "daemon", "status"}); !errors.Is(err, errLayer2Operator) {
		t.Fatalf("Layer 2 desk daemon status err = %v, want errLayer2Operator", err)
	}
	t.Setenv(layerEnv, "")

	// Offline `desk daemon status --json` works cleanly with phase=none.
	var buf bytes.Buffer
	if err := deskDaemonCmd(commandEnv{Cfg: defaultConfig(), Stdout: &buf}, []string{"status", "--json"}); err != nil {
		t.Fatalf("offline status: %v", err)
	}
	var st DeskDaemonStatus
	if err := json.Unmarshal(buf.Bytes(), &st); err != nil || st.Phase != deskDaemonPhaseNone {
		t.Fatalf("offline status JSON = %q (%v)", buf.String(), err)
	}

	// Opt-in [desk] config: default off, unknown key fails closed, invalid headroom fails closed.
	cfgDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	writeCfg := func(body string) error {
		return os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("repo = \"/tmp/r\"\n"+body), 0o600)
	}
	if err := writeCfg(""); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("default config load: %v", err)
	}
	if cfg.Desk.Daemon || cfg.Desk.InboxSocket || cfg.Desk.ContextHeadroom != 0 {
		t.Fatalf("expected [desk] defaults off, got %+v", cfg.Desk)
	}
	if err := writeCfg("[desk]\ndaemon = true\ncontext_headroom_tokens = 4096\ninbox_socket = true\n"); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadConfig()
	if err != nil || !cfg.Desk.Daemon || !cfg.Desk.InboxSocket || cfg.Desk.ContextHeadroom != 4096 {
		t.Fatalf("opt-in [desk] load = (%+v, %v)", cfg.Desk, err)
	}
	if err := writeCfg("[desk]\nunknown_key = true\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "unknown setting") {
		t.Fatalf("expected unknown [desk] setting error, got %v", err)
	}
	if err := writeCfg("[desk]\ncontext_headroom_tokens = -1\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "context_headroom_tokens") {
		t.Fatalf("expected invalid context_headroom_tokens error, got %v", err)
	}
}

func TestDeskDaemonCursorExpiredWhenBaseSeqAdvances(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ui-events.jsonl")
	// Simulate a retained log starting at seq 5 (base_seq=5, last_seq=6).
	lines := []DeskUIEvent{
		{Seq: 5, StreamID: "dstream-abc1234567890123", At: time.Now().UTC(), Kind: DeskUIEventDaemonNotice, Notice: "five"},
		{Seq: 6, StreamID: "dstream-abc1234567890123", At: time.Now().UTC(), Kind: DeskUIEventDaemonNotice, Notice: "six"},
	}
	var buf bytes.Buffer
	for _, ev := range lines {
		b, _ := json.Marshal(ev)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	stream, err := openDeskUIStream(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	// after_seq=2 < base_seq-1 (4) must trigger cursor_expired reset_required.
	_, sid, bseq, lseq, reason, err := stream.ReadAfter("dstream-abc1234567890123", 2, 10)
	if err != nil || reason != "cursor_expired" || bseq != 5 || lseq != 6 || sid != "dstream-abc1234567890123" {
		t.Fatalf("expired read = (sid=%s b=%d l=%d reason=%q err=%v)", sid, bseq, lseq, reason, err)
	}
	// after_seq=4 (base_seq-1) is valid and yields seq 5 and 6.
	evs, _, _, _, reason, err := stream.ReadAfter("dstream-abc1234567890123", 4, 10)
	if err != nil || reason != "" || len(evs) != 2 || evs[0].Seq != 5 || evs[1].Seq != 6 {
		t.Fatalf("valid boundary read = (%+v, reason=%q, err=%v)", evs, reason, err)
	}
}

func TestDeskDaemonHTTPProjectionOfflineAndErrorPaths(t *testing.T) {
	_ = newFakeDeskDaemonEnv(t)

	// Seed an offline uncertain input so offline GET /snapshot and GET /inputs project it.
	if err := saveDeskInput(DeskInputRecord{
		InputID:       "offline-uncertain-1",
		Text:          "pending inspection",
		PayloadSHA256: deskInputPayloadHash("pending inspection"),
		State:         DeskInputUncertain,
		AdmittedAt:    time.Now().UTC(),
		UncertainAt:   time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	proj := &DeskDaemonHTTPProjection{}
	mux := http.NewServeMux()
	mux.HandleFunc("/status", proj.ServeStatus)
	mux.HandleFunc("/snapshot", proj.ServeSnapshot)
	mux.HandleFunc("/submit", proj.ServeSubmit)
	mux.HandleFunc("/inputs", proj.ServeInputs)
	mux.HandleFunc("/reconcile", proj.ServeReconcile)
	mux.HandleFunc("/rotate", proj.ServeRotate)
	mux.HandleFunc("/ack", proj.ServeAck)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Offline GET /status returns 200 with alive=false, phase=none, uncertain_inputs=1.
	resp, err := http.Get(srv.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	var stRep DeskDaemonReply
	_ = json.NewDecoder(resp.Body).Decode(&stRep)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || stRep.Status == nil || stRep.Status.Alive || stRep.Status.UncertainInputs != 1 {
		t.Fatalf("offline /status = %d %+v", resp.StatusCode, stRep)
	}

	// Offline GET /inputs?uncertain=1 returns the uncertain input.
	resp, err = http.Get(srv.URL + "/inputs?uncertain=1")
	if err != nil {
		t.Fatal(err)
	}
	var inRep DeskDaemonReply
	_ = json.NewDecoder(resp.Body).Decode(&inRep)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(inRep.Inputs) != 1 || inRep.Inputs[0].InputID != "offline-uncertain-1" {
		t.Fatalf("offline /inputs?uncertain=1 = %d %+v", resp.StatusCode, inRep)
	}

	// POST /submit with unknown JSON field returns 400 Bad Request.
	rBad, err := http.Post(srv.URL+"/submit", "application/json", strings.NewReader(`{"input_id":"x","text":"hi","unknown_field":1}`))
	if err != nil {
		t.Fatal(err)
	}
	rBad.Body.Close()
	if rBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown field /submit = %d, want 400", rBad.StatusCode)
	}

	// POST /submit when daemon is down returns 503 Service Unavailable.
	rDown, err := http.Post(srv.URL+"/submit", "application/json", strings.NewReader(`{"input_id":"x","text":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	rDown.Body.Close()
	if rDown.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("offline /submit = %d, want 503", rDown.StatusCode)
	}

	// GET on POST-only /rotate returns 400 Bad Request.
	rMethod, err := http.Get(srv.URL + "/rotate")
	if err != nil {
		t.Fatal(err)
	}
	rMethod.Body.Close()
	if rMethod.StatusCode != http.StatusBadRequest {
		t.Fatalf("GET /rotate = %d, want 400", rMethod.StatusCode)
	}

	// Pre-dial AuthorizeTick denial returns 401 Unauthorized on SSE.
	denied := &DeskDaemonHTTPProjection{
		AuthorizeTick: func(*http.Request) bool { return false },
	}
	rec := httptest.NewRecorder()
	denied.ServeEventsSSE(rec, httptest.NewRequest(http.MethodGet, "/events", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("denied SSE = %d, want 401", rec.Code)
	}
}

func TestDeskDaemonUnsettledRotationGuardsAndPartialLogRecovery(t *testing.T) {
	// Verify every unsettled guard refuses rotation before contacting Pi.
	base := func() *deskDaemon {
		return &deskDaemon{
			meta:        deskDaemonMeta{Generation: "gen-1", Phase: deskDaemonPhaseIdle},
			activeTools: map[string]bool{},
		}
	}
	cases := []struct {
		name   string
		mutate func(*deskDaemon)
		want   string
	}{
		{"busy", func(d *deskDaemon) { d.busy = true }, "turn is active"},
		{"queued_input", func(d *deskDaemon) { d.inputQueue = []string{"in-1"} }, "admitted input"},
		{"inflight_input", func(d *deskDaemon) { d.inflightInputID = "in-1" }, "in flight"},
		{"active_input", func(d *deskDaemon) { d.activeInputID = "in-1" }, "admitted input turn is active"},
		{"pending_wake", func(d *deskDaemon) { d.wakePending = "0000000000000000001" }, "pending wake"},
		{"inflight_wake", func(d *deskDaemon) { d.wakeFlight = "0000000000000000001" }, "pending wake"},
		{"active_tool", func(d *deskDaemon) { d.activeTools["t1"] = true }, "tool execution"},
		{"compacting", func(d *deskDaemon) { d.compacting = true }, "compaction"},
		{"dialog", func(d *deskDaemon) { d.dialogs = 1 }, "dialog"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := base()
			tc.mutate(d)
			_, err := d.beginRotation("gen-1", true, "test")
			var de *DeskDaemonError
			if !errors.As(err, &de) || de.Code != DeskDaemonCodeUnsettled || !strings.Contains(de.Message, tc.want) {
				t.Fatalf("%s: err = %v, want unsettled containing %q", tc.name, err, tc.want)
			}
		})
	}

	// Verify openDeskUIStream truncates a partial non-newline trailing line cleanly.
	dir := t.TempDir()
	path := filepath.Join(dir, "ui-events.jsonl")
	valid, _ := json.Marshal(DeskUIEvent{Seq: 1, StreamID: "dstream-part123456789012", At: time.Now().UTC(), Kind: DeskUIEventDaemonNotice, Notice: "ok"})
	corruptTail := append(append(valid, '\n'), []byte(`{"seq":2,"stream_id":"dstream-part123456789012","kind":"truncated`)...)
	if err := os.WriteFile(path, corruptTail, 0o600); err != nil {
		t.Fatal(err)
	}
	stream, err := openDeskUIStream(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	ev2, err := stream.Append(DeskUIEvent{Kind: DeskUIEventDaemonNotice, Notice: "recovered"})
	if err != nil || ev2.Seq != 2 || ev2.StreamID != "dstream-part123456789012" {
		t.Fatalf("post-recovery append = (%+v, %v)", ev2, err)
	}
	evs, _, _, _, reason, err := stream.ReadAfter("dstream-part123456789012", 0, 10)
	if err != nil || reason != "" || len(evs) != 2 || evs[1].Notice != "recovered" {
		t.Fatalf("post-recovery read = (%+v, reason=%q, err=%v)", evs, reason, err)
	}
}

func TestDeskDaemonStreamEventsErrorsPrematureEOFAndIdleClosedSeq(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, stop := startTestDeskDaemon(t, env.options())

	// 1. Bad token on StreamEvents returns unauthorized (401), never nil.
	badClient := NewDeskDaemonClient(deskDaemonSocket(), "wrong-token")
	err := badClient.StreamEvents(context.Background(), "", 0, func(DeskDaemonStreamFrame) error { return nil })
	var de *DeskDaemonError
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeUnauthorized || de.HTTPStatus() != 401 {
		t.Fatalf("bad token StreamEvents err = %v, want unauthorized (401)", err)
	}

	// 2. Bad token via ServeEventsSSE returns HTTP 401 (never empty 200 OK).
	badProj := &DeskDaemonHTTPProjection{
		Dial: func() (*DeskDaemonClient, bool) { return badClient, true },
	}
	rec := httptest.NewRecorder()
	badProj.ServeEventsSSE(rec, httptest.NewRequest(http.MethodGet, "/events", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token ServeEventsSSE = %d body=%q, want 401", rec.Code, rec.Body.String())
	}

	// 3. Invalid after_seq=-1 preserves DeskDaemonCodeBadRequest (400).
	err = client.StreamEvents(context.Background(), "", -1, func(DeskDaemonStreamFrame) error { return nil })
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeBadRequest || de.HTTPStatus() != 400 {
		t.Fatalf("negative after_seq StreamEvents err = %v, want bad_request (400)", err)
	}

	// 4. Live bad token on ServeStatus/ServeSnapshot/ServeInputs propagates 401
	// instead of silently masking it with offline fallback.
	for _, tc := range []struct {
		name string
		fn   http.HandlerFunc
		path string
	}{
		{"status", badProj.ServeStatus, "/status"},
		{"snapshot", badProj.ServeSnapshot, "/snapshot"},
		{"inputs", badProj.ServeInputs, "/inputs"},
	} {
		r := httptest.NewRecorder()
		tc.fn(r, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if r.Code != http.StatusUnauthorized {
			t.Fatalf("bad token %s = %d, want 401", tc.name, r.Code)
		}
	}

	// 5. `desk daemon start --fresh` while daemon is running points caller to rotate.
	cfg := defaultConfig()
	cfg.CoordinatorMode = coordinatorModeDelegated
	cfg.CoordinatorAgent = "pi"
	var out bytes.Buffer
	err = deskDaemonCmd(commandEnv{Cfg: cfg, Stdout: &out}, []string{"start", "--fresh"})
	if err == nil || !strings.Contains(err.Error(), "rotate") {
		t.Fatalf("start --fresh while running err = %v, want guidance to rotate", err)
	}

	// 6. Premature EOF (both immediate close simulating connection-cap drop AND
	// close after reading request line) returns 503 Unavailable in StreamEvents
	// and ServeEventsSSE, never empty 200 OK.
	for _, readFirst := range []bool{false, true} {
		dropDir, err := os.MkdirTemp("", "qdrop")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dropDir) })
		dropSock := filepath.Join(dropDir, "drop.sock")
		dropL, err := net.Listen("unix", dropSock)
		if err != nil {
			t.Fatal(err)
		}
		go func(rf bool) {
			for {
				c, aerr := dropL.Accept()
				if aerr != nil {
					return
				}
				if rf {
					_, _ = bufio.NewReader(c).ReadBytes('\n')
				}
				_ = c.Close()
			}
		}(readFirst)
		t.Cleanup(func() { _ = dropL.Close() })
		dropClient := NewDeskDaemonClient(dropSock, "tok")
		err = dropClient.StreamEvents(context.Background(), "", 0, func(DeskDaemonStreamFrame) error { return nil })
		if !errors.As(err, &de) || de.Code != DeskDaemonCodeUnavailable || de.HTTPStatus() != 503 {
			t.Fatalf("premature EOF (readFirst=%v) StreamEvents err = %v, want unavailable (503)", readFirst, err)
		}
		dropProj := &DeskDaemonHTTPProjection{
			Dial: func() (*DeskDaemonClient, bool) { return dropClient, true },
		}
		recDrop := httptest.NewRecorder()
		dropProj.ServeEventsSSE(recDrop, httptest.NewRequest(http.MethodGet, "/events", nil))
		if recDrop.Code != http.StatusServiceUnavailable {
			t.Fatalf("premature EOF (readFirst=%v) ServeEventsSSE = %d, want 503", readFirst, recDrop.Code)
		}
	}

	// 7. Idle stream tail from afterSeq=lastSeq receives closed frame with LastSeq==lastSeq (not 0).
	st, err := client.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	readyCh := make(chan struct{})
	closedCh := make(chan DeskDaemonStreamFrame, 1)
	go func() {
		_ = client.StreamEvents(context.Background(), st.StreamID, st.LastSeq, func(f DeskDaemonStreamFrame) error {
			if f.Type == "ready" {
				close(readyCh)
			}
			if f.Type == "closed" {
				closedCh <- f
			}
			return nil
		})
	}()
	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for idle stream ready")
	}
	stop()
	select {
	case cf := <-closedCh:
		if cf.LastSeq != st.LastSeq {
			t.Fatalf("idle closed LastSeq = %d, want %d", cf.LastSeq, st.LastSeq)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for closed frame")
	}
}

func TestDeskDaemonStaleSocketFallsBackOffline(t *testing.T) {
	_ = newFakeDeskDaemonEnv(t)

	// Seed offline daemon metadata, UI event, and an uncertain input.
	if err := saveDeskDaemonMeta(deskDaemonMeta{
		Backend:    rpcBackend,
		PID:        999999,
		PIDStart:   "proc:1",
		Phase:      deskDaemonPhaseIdle,
		Generation: "gen-crashed",
		StreamID:   "dstream-stale1234567890",
	}); err != nil {
		t.Fatal(err)
	}
	if err := saveDeskInput(DeskInputRecord{
		InputID:       "stale-uncertain-1",
		Text:          "inspect after sigkill",
		PayloadSHA256: deskInputPayloadHash("inspect after sigkill"),
		State:         DeskInputUncertain,
		AdmittedAt:    time.Now().UTC(),
		UncertainAt:   time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// Leave behind a stale desk-daemon.sock + .token (simulating SIGKILL/OOM).
	if err := rpcPrivateDir(piControlDir()); err != nil {
		t.Fatal(err)
	}
	sock := deskDaemonSocket()
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	// Close the underlying fd without unlinking the socket file so Dial returns ECONNREFUSED.
	ul := l.(*net.UnixListener)
	ul.SetUnlinkOnClose(false)
	_ = ul.Close()
	if err := writeAtomicMode(sock+".token", []byte("stale-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// HTTP projection handlers must fall back cleanly to offline disk state.
	proj := &DeskDaemonHTTPProjection{}
	for _, tc := range []struct {
		name string
		fn   http.HandlerFunc
		path string
	}{
		{"status", proj.ServeStatus, "/status"},
		{"snapshot", proj.ServeSnapshot, "/snapshot"},
		{"inputs", proj.ServeInputs, "/inputs?uncertain=1"},
		{"input_by_id", proj.ServeInputs, "/inputs?input_id=stale-uncertain-1"},
	} {
		rec := httptest.NewRecorder()
		tc.fn(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("stale socket %s = %d body=%q, want 200 offline fallback", tc.name, rec.Code, rec.Body.String())
		}
		var rep DeskDaemonReply
		if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil || !rep.OK {
			t.Fatalf("stale socket %s bad body: %q (%v)", tc.name, rec.Body.String(), err)
		}
		switch tc.name {
		case "status":
			if rep.Status == nil || rep.Status.Alive || !rep.Status.Stale || rep.Status.UncertainInputs != 1 {
				t.Fatalf("stale socket status = %+v", rep.Status)
			}
		case "snapshot":
			if rep.Snapshot == nil || len(rep.Snapshot.UncertainInputs) != 1 {
				t.Fatalf("stale socket snapshot = %+v", rep.Snapshot)
			}
		case "inputs":
			if len(rep.Inputs) != 1 || rep.Inputs[0].InputID != "stale-uncertain-1" {
				t.Fatalf("stale socket inputs = %+v", rep.Inputs)
			}
		case "input_by_id":
			if rep.Input == nil || rep.Input.InputID != "stale-uncertain-1" {
				t.Fatalf("stale socket input_by_id = %+v", rep.Input)
			}
		}
	}

	// CLI snapshot and inputs commands must also fall back cleanly on stale socket.
	var snapBuf bytes.Buffer
	if err := deskDaemonCmd(commandEnv{Cfg: defaultConfig(), Stdout: &snapBuf}, []string{"snapshot", "--json"}); err != nil {
		t.Fatalf("CLI stale-socket snapshot err = %v", err)
	}
	var snap DeskDaemonSnapshot
	if err := json.Unmarshal(snapBuf.Bytes(), &snap); err != nil || len(snap.UncertainInputs) != 1 {
		t.Fatalf("CLI stale-socket snapshot = %q (%v)", snapBuf.String(), err)
	}

	var inBuf bytes.Buffer
	if err := deskDaemonCmd(commandEnv{Cfg: defaultConfig(), Stdout: &inBuf}, []string{"inputs", "--uncertain", "--json"}); err != nil {
		t.Fatalf("CLI stale-socket inputs err = %v", err)
	}
	var inDoc struct {
		Inputs []DeskInputRecord `json:"inputs"`
	}
	if err := json.Unmarshal(inBuf.Bytes(), &inDoc); err != nil || len(inDoc.Inputs) != 1 || inDoc.Inputs[0].InputID != "stale-uncertain-1" {
		t.Fatalf("CLI stale-socket inputs = %q (%v)", inBuf.String(), err)
	}
}
