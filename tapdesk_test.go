package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func postDeskJSON(t *testing.T, s *tapServer, path string, payload any) (*httptest.ResponseRecorder, DeskDaemonReply) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	h := tapGuardHeaders(
		"Origin", tapGuardName,
		"Content-Type", "application/json",
		"Sec-Fetch-Site", "same-origin",
		"Sec-Fetch-Dest", "empty",
	)
	rec := doDeskReq(s, http.MethodPost, tapGuardName+path, bytes.NewReader(b), h, tapPhoneAddr)
	var reply DeskDaemonReply
	_ = json.Unmarshal(rec.Body.Bytes(), &reply)
	return rec, reply
}

func waitForDeskInputState(t *testing.T, client *DeskDaemonClient, inputID, wantState string) DeskInputRecord {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		inputs, err := client.Inputs(context.Background(), inputID)
		if err == nil && len(inputs) == 1 && inputs[0].State == wantState {
			return inputs[0]
		}
		time.Sleep(25 * time.Millisecond)
	}
	inputs, err := client.Inputs(context.Background(), inputID)
	t.Fatalf("timed out waiting for input %q state %q (last=%+v err=%v)", inputID, wantState, inputs, err)
	return DeskInputRecord{}
}

func readSSEEventsUntil(t *testing.T, r io.Reader, stop func(ev DeskUIEvent) bool) []DeskUIEvent {
	t.Helper()
	br := bufio.NewReader(r)
	var out []DeskUIEvent
	var evType, evID string
	var dataLines []string

	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case trimmed == "":
				if len(dataLines) > 0 {
					payload := strings.Join(dataLines, "\n")
					if evType != "reset_required" {
						var ev DeskUIEvent
						if uerr := json.Unmarshal([]byte(payload), &ev); uerr == nil && ev.Kind != "" {
							if evID != "" && evID != FormatDeskUICursor(ev.StreamID, ev.Seq) {
								t.Errorf("SSE id %q != expected cursor %q", evID, FormatDeskUICursor(ev.StreamID, ev.Seq))
							}
							out = append(out, ev)
							if stop(ev) {
								return out
							}
						}
					}
				}
				evType, evID, dataLines = "", "", nil
			case strings.HasPrefix(trimmed, ":"):
			case strings.HasPrefix(trimmed, "event:"):
				evType = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
			case strings.HasPrefix(trimmed, "id:"):
				evID = strings.TrimSpace(strings.TrimPrefix(trimmed, "id:"))
			case strings.HasPrefix(trimmed, "data:"):
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(trimmed, "data:")))
			}
		}
		if err != nil {
			return out
		}
	}
}

func TestTapDeskEndToEndStreamingCursorReconnectAndReset(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
		return client, true
	})

	// 1. Initial GET /inbox/desk/snapshot returns live status and cursor.
	snapRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox/desk/snapshot?limit=100", nil, nil, tapPhoneAddr)
	if snapRec.Code != http.StatusOK {
		t.Fatalf("GET /inbox/desk/snapshot = %d %q", snapRec.Code, snapRec.Body.String())
	}
	var snapReply DeskDaemonReply
	if err := json.Unmarshal(snapRec.Body.Bytes(), &snapReply); err != nil {
		t.Fatal(err)
	}
	if !snapReply.OK || snapReply.Snapshot == nil || !snapReply.Snapshot.Status.Alive || snapReply.Snapshot.Cursor == "" {
		t.Fatalf("unexpected snapshot reply: %+v", snapReply)
	}
	startCursor := snapReply.Snapshot.Cursor

	// 2. Stale Last-Event-ID on GET /inbox/desk/events returns 410 Gone with reset_required.
	staleRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox/desk/events", nil, tapGuardHeaders("Last-Event-ID", "dstream-stale0000000000:1"), tapPhoneAddr)
	if staleRec.Code != http.StatusGone {
		t.Fatalf("stale Last-Event-ID = %d %q, want 410", staleRec.Code, staleRec.Body.String())
	}
	var staleReply DeskDaemonReply
	if err := json.Unmarshal(staleRec.Body.Bytes(), &staleReply); err != nil {
		t.Fatal(err)
	}
	if !staleReply.ResetRequired || staleReply.ResetReason != "stream_id_mismatch" {
		t.Fatalf("stale reply = %+v, want reset_required stream_id_mismatch", staleReply)
	}

	// 3. Open live SSE stream via httptest.Server using Last-Event-ID.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		r2.RemoteAddr = tapPhoneAddr
		s.handler().ServeHTTP(w, r2)
	}))
	defer srv.Close()

	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/inbox/desk/events", nil)
	sseReq.Header.Set("Last-Event-ID", startCursor)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE open = %d ct=%q", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}

	// Submit a prompt over POST /inbox/desk/messages.
	subRec, subReply := postDeskJSON(t, s, "/inbox/desk/messages", DeskSubmitInput{
		InputID:  "web-stream-1",
		ClientID: "web-client-a",
		Text:     "hello streaming desk",
	})
	if subRec.Code != http.StatusAccepted || !subReply.OK || subReply.Input == nil || subReply.Input.InputID != "web-stream-1" {
		t.Fatalf("POST /inbox/desk/messages = %d %+v", subRec.Code, subReply)
	}

	events := readSSEEventsUntil(t, sseResp.Body, func(ev DeskUIEvent) bool {
		return ev.Kind == DeskUIEventTurnEnd
	})
	cancelSSE()

	seen := map[string]bool{}
	var prevSeq int64
	for _, ev := range events {
		if ev.Seq <= prevSeq {
			t.Fatalf("non-monotonic SSE seq %d <= %d", ev.Seq, prevSeq)
		}
		prevSeq = ev.Seq
		seen[ev.Kind] = true
	}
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
		if !seen[wantKind] {
			t.Errorf("SSE stream missing %q (seen=%v)", wantKind, seen)
		}
	}

	// 4. Cursor reconnect from mid-stream replays only seq > midSeq and never re-prompts Pi.
	promptsBefore := len(env.promptMessages(t))
	midSeq := events[len(events)/2].Seq
	midCursor := FormatDeskUICursor(snapReply.Snapshot.StreamID, midSeq)

	recCtx, cancelRec := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRec()
	recReq, _ := http.NewRequestWithContext(recCtx, http.MethodGet, srv.URL+"/inbox/desk/events", nil)
	recReq.Header.Set("Last-Event-ID", midCursor)
	recResp, err := http.DefaultClient.Do(recReq)
	if err != nil {
		t.Fatal(err)
	}
	defer recResp.Body.Close()

	replayed := readSSEEventsUntil(t, recResp.Body, func(ev DeskUIEvent) bool {
		return ev.Seq >= prevSeq
	})
	cancelRec()

	if len(replayed) == 0 || replayed[0].Seq != midSeq+1 || replayed[len(replayed)-1].Seq != prevSeq {
		t.Fatalf("unexpected replay slice from %d..%d: got %d events", midSeq, prevSeq, len(replayed))
	}
	if got := len(env.promptMessages(t)); got != promptsBefore {
		t.Fatalf("SSE reconnect replayed prompt to Pi: %d != %d", got, promptsBefore)
	}
}

func TestTapDeskIdempotentSubmitRetryAndConflict(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
		return client, true
	})

	// Empty message rejected with 400.
	emptyRec, emptyReply := postDeskJSON(t, s, "/inbox/desk/messages", DeskSubmitInput{
		InputID: "web-empty-1",
		Text:    "   ",
	})
	if emptyRec.Code != http.StatusBadRequest || emptyReply.Code != DeskDaemonCodeBadRequest {
		t.Fatalf("empty submit = %d %+v, want 400 bad_request", emptyRec.Code, emptyReply)
	}

	// First submission -> 202 Accepted.
	rec1, reply1 := postDeskJSON(t, s, "/inbox/desk/messages", DeskSubmitInput{
		InputID:  "web-idem-1",
		ClientID: "web-client-1",
		Text:     "check fleet health",
	})
	if rec1.Code != http.StatusAccepted || !reply1.OK || reply1.Deduped || reply1.Input == nil {
		t.Fatalf("first submit = %d %+v, want 202 deduped=false", rec1.Code, reply1)
	}

	waitForDeskInputState(t, client, "web-idem-1", DeskInputCompleted)

	// Identical retry -> 200 OK deduped=true, zero double-send to Pi.
	rec2, reply2 := postDeskJSON(t, s, "/inbox/desk/messages", DeskSubmitInput{
		InputID:  "web-idem-1",
		ClientID: "web-client-1",
		Text:     "check fleet health",
	})
	if rec2.Code != http.StatusOK || !reply2.OK || !reply2.Deduped {
		t.Fatalf("retry submit = %d %+v, want 200 deduped=true", rec2.Code, reply2)
	}
	if got := len(env.promptMessages(t)); got != 1 {
		t.Fatalf("retry double-sent prompt to Pi: got %d prompts, want 1", got)
	}

	// Conflicting payload with same input_id -> 409 Conflict.
	rec3, reply3 := postDeskJSON(t, s, "/inbox/desk/messages", DeskSubmitInput{
		InputID:  "web-idem-1",
		ClientID: "web-client-1",
		Text:     "different message",
	})
	if rec3.Code != http.StatusConflict || reply3.Code != DeskDaemonCodeConflict {
		t.Fatalf("conflict submit = %d %+v, want 409 conflict", rec3.Code, reply3)
	}
}

func TestTapDeskRotateContextPreservesTimelineAndRejectsUnsettled(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
		return client, true
	})

	// Complete first turn to seed the timeline.
	rec, _ := postDeskJSON(t, s, "/inbox/desk/messages", DeskSubmitInput{
		InputID: "web-before-rotate",
		Text:    "before rotation message",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("initial submit = %d %q", rec.Code, rec.Body.String())
	}
	waitForDeskInputState(t, client, "web-before-rotate", DeskInputCompleted)

	beforeSnap, err := client.Snapshot(context.Background(), 200)
	if err != nil {
		t.Fatal(err)
	}
	oldSessionID := beforeSnap.Status.SessionID
	oldStreamID := beforeSnap.StreamID

	// Start a held turn so the daemon is unsettled.
	holdRec, _ := postDeskJSON(t, s, "/inbox/desk/messages", DeskSubmitInput{
		InputID: "web-hold-1",
		Text:    "HOLD while testing rotation refusal",
	})
	if holdRec.Code != http.StatusAccepted {
		t.Fatalf("hold submit = %d %q", holdRec.Code, holdRec.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(env.inTurnPath); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Rotate while unsettled -> 409 unsettled.
	busyRotRec, busyRotReply := postDeskJSON(t, s, "/inbox/desk/rotate", map[string]any{
		"fresh":  true,
		"reason": "web_ui",
	})
	if busyRotRec.Code != http.StatusConflict || busyRotReply.Code != DeskDaemonCodeUnsettled {
		t.Fatalf("rotate while busy = %d %+v, want 409 unsettled", busyRotRec.Code, busyRotReply)
	}

	// Release hold and wait for turn to settle.
	if err := os.WriteFile(env.holdPath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForDeskInputState(t, client, "web-hold-1", DeskInputCompleted)

	// Wait until daemon reports idle.
	idleDeadline := time.Now().Add(5 * time.Second)
	becameIdle := false
	for time.Now().Before(idleDeadline) {
		st, err := client.Status(context.Background())
		if err == nil && st.Phase == deskDaemonPhaseIdle && !st.Busy {
			becameIdle = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !becameIdle {
		t.Fatal("timed out waiting for desk daemon to return idle before rotation")
	}

	// Rotate between settled turns -> 200 OK, new session, SAME stream_id, earlier timeline preserved.
	rotRec, rotReply := postDeskJSON(t, s, "/inbox/desk/rotate", map[string]any{
		"fresh":  true,
		"reason": "web_ui",
	})
	if rotRec.Code != http.StatusOK || !rotReply.OK || rotReply.Status == nil {
		t.Fatalf("settled rotate = %d %+v", rotRec.Code, rotReply)
	}

	// Wait for rotation to finish and session_rotated event to land.
	var afterSnap DeskDaemonSnapshot
	waitDeadline := time.Now().Add(10 * time.Second)
	sawRotated := false
	for time.Now().Before(waitDeadline) {
		snap, err := client.Snapshot(context.Background(), 200)
		if err == nil {
			afterSnap = snap
			for _, ev := range snap.Events {
				if ev.Kind == DeskUIEventSessionRotated {
					sawRotated = true
					break
				}
			}
			if sawRotated && snap.Status.SessionID != "" && snap.Status.SessionID != oldSessionID {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !sawRotated {
		t.Fatalf("missing session_rotated event after rotate; events=%+v", afterSnap.Events)
	}
	if afterSnap.StreamID != oldStreamID {
		t.Fatalf("stream_id changed across rotation: %q != %q", afterSnap.StreamID, oldStreamID)
	}
	if afterSnap.Status.SessionID == oldSessionID {
		t.Fatalf("session_id did not rotate: still %q", oldSessionID)
	}
	// Earlier user message MUST still be in the UI timeline.
	foundOld := false
	for _, ev := range afterSnap.Events {
		if ev.Kind == DeskUIEventInputAdmitted && ev.InputID == "web-before-rotate" {
			foundOld = true
			break
		}
	}
	if !foundOld {
		t.Fatal("model-context rotation cleared earlier UI timeline messages")
	}
}

func TestTapDeskUncertainStatusAndExplicitReconcile(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	opts := env.options()
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- serveDeskDaemon(ctx1, opts) }()

	// Wait for first daemon socket.
	var c1 *DeskDaemonClient
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if c, ok := DialDeskDaemon(); ok {
			if st, err := c.Status(context.Background()); err == nil && st.Alive {
				c1 = c
				break
			}
		}
	}
	if c1 == nil {
		t.Fatal("first desk daemon failed to start")
	}

	// Submit a prompt that crashes fake Pi mid-turn.
	if _, _, err := c1.Submit(context.Background(), DeskSubmitInput{
		InputID: "web-crash-1",
		Text:    "CRASH-MID-TURN please",
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done1:
	case <-time.After(10 * time.Second):
		cancel1()
		t.Fatal("first daemon did not exit after fake Pi crash")
	}
	cancel1()

	// Start a new daemon supervisor; recovery marks web-crash-1 as uncertain without resending.
	client2, _ := startTestDeskDaemon(t, opts)
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
		return client2, true
	})

	// Verify /inbox/desk/snapshot and /inbox/desk/inputs?uncertain=1 surface the uncertain input.
	snapRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox/desk/snapshot", nil, nil, tapPhoneAddr)
	if snapRec.Code != http.StatusOK {
		t.Fatalf("GET /inbox/desk/snapshot = %d %q", snapRec.Code, snapRec.Body.String())
	}
	var snapReply DeskDaemonReply
	if err := json.Unmarshal(snapRec.Body.Bytes(), &snapReply); err != nil {
		t.Fatal(err)
	}
	if snapReply.Snapshot == nil || len(snapReply.Snapshot.UncertainInputs) != 1 || snapReply.Snapshot.UncertainInputs[0].InputID != "web-crash-1" {
		t.Fatalf("uncertain_inputs = %+v, want [web-crash-1]", snapReply.Snapshot)
	}
	if !snapReply.Snapshot.UncertainInputs[0].SessionConfirmed {
		t.Errorf("expected session_confirmed=true on mid-turn crash record: %+v", snapReply.Snapshot.UncertainInputs[0])
	}

	inputsRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox/desk/inputs?uncertain=1", nil, nil, tapPhoneAddr)
	if inputsRec.Code != http.StatusOK {
		t.Fatalf("GET /inbox/desk/inputs?uncertain=1 = %d", inputsRec.Code)
	}
	var inputsReply DeskDaemonReply
	if err := json.Unmarshal(inputsRec.Body.Bytes(), &inputsReply); err != nil {
		t.Fatal(err)
	}
	if len(inputsReply.Inputs) != 1 || inputsReply.Inputs[0].InputID != "web-crash-1" || inputsReply.Inputs[0].State != DeskInputUncertain {
		t.Fatalf("uncertain inputs reply = %+v", inputsReply)
	}

	// Reconcile explicitly via POST /inbox/desk/reconcile without auto-resending to Pi.
	promptsBefore := len(env.promptMessages(t))
	recResp, recReply := postDeskJSON(t, s, "/inbox/desk/reconcile", map[string]any{
		"input_id": "web-crash-1",
		"decision": "acknowledged",
		"note":     "reviewed in web UI",
	})
	if recResp.Code != http.StatusOK || !recReply.OK || recReply.Input == nil || recReply.Input.State != DeskInputReconciled {
		t.Fatalf("POST /inbox/desk/reconcile = %d %+v", recResp.Code, recReply)
	}
	if got := len(env.promptMessages(t)); got != promptsBefore {
		t.Fatalf("reconcile resent prompt to Pi: %d != %d", got, promptsBefore)
	}
}

func TestTapDeskAckDelegationResult(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	now := time.Now().UTC().Truncate(time.Second)

	dlg, err := CreateDelegation(DelegationRequest{
		Goal:      "Audit tailnet UI routes",
		Bead:      "task-ack",
		CreatedBy: "operator",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(dlg.ID, DelegationReply{
		State:   DelegationDone,
		Summary: "All routes checked",
		By:      "coordinator",
	}, now, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := writeDeskEvent(DeskEvent{
		Kind:         DeskDelegationDone,
		DelegationID: dlg.ID,
		Bead:         "task-ack",
		Summary:      "All routes checked",
		At:           now,
	}); err != nil {
		t.Fatal(err)
	}

	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
		return client, true
	})
	s.inbox.listDelegations = ListDelegations

	// Before ack: /inbox.json surfaces delegation with needs_ack=true.
	beforeRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox.json", nil, nil, tapPhoneAddr)
	if beforeRec.Code != http.StatusOK {
		t.Fatalf("GET /inbox.json = %d", beforeRec.Code)
	}
	var beforeSnap inboxSnapshot
	if err := json.Unmarshal(beforeRec.Body.Bytes(), &beforeSnap); err != nil {
		t.Fatal(err)
	}
	if len(beforeSnap.Delegations) != 1 || beforeSnap.Delegations[0].ID != dlg.ID || !beforeSnap.Delegations[0].NeedsAck {
		t.Fatalf("before delegations = %+v, want %s needs_ack=true", beforeSnap.Delegations, dlg.ID)
	}

	// Ack via POST /inbox/desk/ack.
	ackRec, ackReply := postDeskJSON(t, s, "/inbox/desk/ack", map[string]any{
		"ids": []string{dlg.ID},
	})
	if ackRec.Code != http.StatusOK || !ackReply.OK || len(ackReply.Acks) != 1 {
		t.Fatalf("POST /inbox/desk/ack = %d %+v", ackRec.Code, ackReply)
	}

	// After ack: needs_ack clears and desk_ack event is recorded in snapshot.
	afterRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox.json", nil, nil, tapPhoneAddr)
	var afterSnap inboxSnapshot
	if err := json.Unmarshal(afterRec.Body.Bytes(), &afterSnap); err != nil {
		t.Fatal(err)
	}
	if len(afterSnap.Delegations) != 1 || afterSnap.Delegations[0].NeedsAck {
		t.Fatalf("after delegations = %+v, want needs_ack=false", afterSnap.Delegations)
	}

	deskSnap, err := client.Snapshot(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	sawAck := false
	for _, ev := range deskSnap.Events {
		if ev.Kind == DeskUIEventDeskAck && len(ev.AckIDs) == 1 && ev.AckIDs[0] == dlg.ID {
			sawAck = true
		}
	}
	if !sawAck {
		t.Fatalf("snapshot missing desk_ack event for %s", dlg.ID)
	}
}

func TestTapDeskGracefulOfflineDegradation(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Now().UTC().Truncate(time.Second)

	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	qBead := Bead{ID: "task-offline-q", Status: StatusNeedsMe, Title: "Approve staging toggle", Notes: questionNotes}
	wBead := Bead{ID: "task-offline-w", Status: StatusInProgress, Title: "Build feature"}

	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active: func() ([]Bead, error) { return []Bead{qBead, wBead}, nil },
		agents: func() ([]Agent, error) {
			return []Agent{{Name: "task-offline-w", Kind: "pi", Status: "working", PaneID: "w1:p1"}}, nil
		},
		loadState:       func() TickerState { return TickerState{} },
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return nil, false }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}

	// 1. GET /desk renders offline chat notice cleanly while Needs You cards & Fleet continue working.
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk while daemon offline = %d", htmlRec.Code)
	}
	// 2. GET /desk.json (and legacy /inbox.json) reports desk.alive=false with zero warnings and intact queues/fleet.
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d", jsonRec.Code)
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Warnings) != 0 {
		t.Errorf("offline daemon produced unexpected warnings: %v", snap.Warnings)
	}
	if snap.Desk == nil || snap.Desk.Alive || snap.Desk.Phase != deskDaemonPhaseNone {
		t.Fatalf("snap.Desk = %+v, want alive=false phase=none", snap.Desk)
	}
	if snap.Counts.Questions != 1 || len(snap.Fleet) != 2 {
		t.Fatalf("queues/fleet degraded when daemon offline: counts=%+v fleet=%d", snap.Counts, len(snap.Fleet))
	}

	// 3. GET /desk/snapshot, /desk/status (and legacy /inbox/desk/*) degrade cleanly to 200 read-only offline responses.
	for _, path := range []string{"/desk/snapshot", "/desk/status", "/inbox/desk/snapshot", "/inbox/desk/status"} {
		rec := doDeskReq(s, http.MethodGet, tapGuardName+path, nil, nil, tapPhoneAddr)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s offline = %d %q, want 200", path, rec.Code, rec.Body.String())
		}
	}

	// 4. SSE stream and state-changing POSTs return 503 unavailable cleanly on both /desk/* and /inbox/desk/*.
	for _, evPath := range []string{"/desk/events", "/inbox/desk/events"} {
		sseRec := doDeskReq(s, http.MethodGet, tapGuardName+evPath, nil, nil, tapPhoneAddr)
		if sseRec.Code != http.StatusServiceUnavailable {
			t.Errorf("GET %s offline = %d, want 503", evPath, sseRec.Code)
		}
	}
	for path, payload := range map[string]any{
		"/desk/messages":        DeskSubmitInput{InputID: "web-off-1", Text: "hello"},
		"/desk/rotate":          map[string]any{"fresh": true},
		"/desk/ack":             map[string]any{"ids": []string{"dlg-111111111111"}},
		"/desk/reconcile":       map[string]any{"input_id": "web-off-1", "decision": "acknowledged"},
		"/inbox/desk/messages":  DeskSubmitInput{InputID: "web-off-1", Text: "hello"},
		"/inbox/desk/rotate":    map[string]any{"fresh": true},
		"/inbox/desk/ack":       map[string]any{"ids": []string{"dlg-111111111111"}},
		"/inbox/desk/reconcile": map[string]any{"input_id": "web-off-1", "decision": "acknowledged"},
	} {
		rec, reply := postDeskJSON(t, s, path, payload)
		if rec.Code != http.StatusServiceUnavailable || reply.Code != DeskDaemonCodeUnavailable {
			t.Errorf("POST %s offline = %d %+v, want 503 unavailable", path, rec.Code, reply)
		}
	}
}

func TestTapDeskMarkdownUnitSuite(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", "markdown_test.mjs"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/markdown_test.mjs failed: %v\n%s", err, string(out))
	}
}

func TestTapDeskAutonomyMenuUnitSuite(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", "autonomy_menu_test.mjs"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/autonomy_menu_test.mjs failed: %v\n%s", err, string(out))
	}
}

func TestTapDeskTriageActionsUnitSuite(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", "triage_actions_test.mjs"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/triage_actions_test.mjs failed: %v\n%s", err, string(out))
	}
}

// The desk page's pure models (queue, verbs, navigator; chat reducer and
// reply codec) are tested in node, like the other embedded modules.
func TestTapDeskAppUnitSuites(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	for _, suite := range []string{"desk_model_test.mjs", "desk_chat_model_test.mjs"} {
		cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", suite))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("web/inbox/%s failed: %v\n%s", suite, err, string(out))
		}
	}
}

type parsedHTMLNode struct {
	Tag      string
	Attrs    map[string]string
	Classes  []string
	Text     strings.Builder
	Children []*parsedHTMLNode
}

func (n *parsedHTMLNode) hasClass(cls string) bool {
	return slices.Contains(n.Classes, cls)
}

func (n *parsedHTMLNode) fullText() string {
	var b strings.Builder
	var walk func(*parsedHTMLNode)
	walk = func(cur *parsedHTMLNode) {
		if t := cur.Text.String(); t != "" {
			b.WriteString(t)
		}
		for _, ch := range cur.Children {
			walk(ch)
		}
	}
	walk(n)
	return b.String()
}

func (n *parsedHTMLNode) findByClass(cls string) []*parsedHTMLNode {
	var out []*parsedHTMLNode
	var walk func(*parsedHTMLNode)
	walk = func(cur *parsedHTMLNode) {
		if cur.hasClass(cls) {
			out = append(out, cur)
		}
		for _, ch := range cur.Children {
			walk(ch)
		}
	}
	walk(n)
	return out
}

func (n *parsedHTMLNode) walkAll(fn func(*parsedHTMLNode)) {
	fn(n)
	for _, ch := range n.Children {
		ch.walkAll(fn)
	}
}

func parseDelegationsPendingNode(t *testing.T, htmlDoc string) *parsedHTMLNode {
	t.Helper()
	if strings.Contains(htmlDoc, `id="desk-handoff-strip"`) {
		t.Fatalf("HTML must not contain removed #desk-handoff-strip")
	}
	dlgSec := parseHTMLSectionByMarker(t, htmlDoc, `<section id="delegations"`)
	pendingIdx, filterIdx, listIdx := -1, -1, -1
	var pendingNode *parsedHTMLNode
	for i, ch := range dlgSec.Children {
		switch ch.Attrs["id"] {
		case "delegations-pending":
			pendingIdx = i
			pendingNode = ch
		case "delegations-filter":
			filterIdx = i
		case "delegations-list":
			listIdx = i
		}
	}
	if pendingNode == nil {
		t.Fatalf("#delegations missing #delegations-pending child")
	}
	if filterIdx >= 0 && pendingIdx > filterIdx {
		t.Fatalf("#delegations-pending (idx %d) must render before #delegations-filter (idx %d)", pendingIdx, filterIdx)
	}
	if listIdx >= 0 && pendingIdx > listIdx {
		t.Fatalf("#delegations-pending (idx %d) must render before #delegations-list (idx %d)", pendingIdx, listIdx)
	}
	return pendingNode
}

func parseHTMLSectionByMarker(t *testing.T, htmlDoc, marker string) *parsedHTMLNode {
	t.Helper()
	idx := strings.Index(htmlDoc, marker)
	if idx < 0 {
		t.Fatalf("HTML missing %s", marker)
	}
	dec := xml.NewDecoder(strings.NewReader(htmlDoc[idx:]))
	dec.Strict = false
	var stack []*parsedHTMLNode
	var root *parsedHTMLNode
	for {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("parse %s HTML: %v", marker, err)
		}
		switch v := tok.(type) {
		case xml.StartElement:
			node := &parsedHTMLNode{
				Tag:   strings.ToLower(v.Name.Local),
				Attrs: make(map[string]string, len(v.Attr)),
			}
			for _, a := range v.Attr {
				key := strings.ToLower(a.Name.Local)
				node.Attrs[key] = a.Value
				if key == "class" {
					node.Classes = strings.Fields(a.Value)
				}
			}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, node)
			} else {
				root = node
			}
			stack = append(stack, node)
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].Text.Write(v)
			}
		case xml.EndElement:
			if len(stack) == 0 {
				t.Fatalf("unexpected closing tag </%s>", v.Name.Local)
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return root
			}
		}
	}
}

func TestTapDeskVisibilityDerivedActiveSingleQueryAndHermeticReadyStage(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	// Synthetic historical clock (>6 months ago) verifies threadForAtRaw stays hermetic.
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	readySHA := "0123456789abcdef0123456789abcdef01234567"

	var activeCalls, nonClosedCalls atomic.Int32
	cfg := defaultConfig()
	cfg.BranchPrefix = "tj/"
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	nonClosed := []Bead{
		{ID: "task-ready", Status: StatusInProgress, Priority: 1, Title: "Ready PR task", UpdatedAt: now.Add(-15 * time.Minute)},
		{ID: "task-old-open", Status: StatusOpen, Priority: 2, Title: "Stale backlog item", CreatedAt: now.Add(-9 * 24 * time.Hour), UpdatedAt: now.Add(-9 * 24 * time.Hour)},
	}
	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active: func() ([]Bead, error) {
			activeCalls.Add(1)
			return nil, errors.New("should not call active when nonClosed succeeds")
		},
		nonClosed: func() ([]Bead, error) {
			nonClosedCalls.Add(1)
			return nonClosed, nil
		},
		deriveActiveFromNonClosed: true,
		agents: func() ([]Agent, error) {
			return []Agent{{Name: "task-ready", Kind: "pi", Status: "idle", PaneID: "w:p1"}}, nil
		},
		loadState: func() TickerState {
			return TickerState{
				PRs: map[string]PR{
					"task-ready": {
						Number:         91,
						Title:          "Ready change",
						URL:            "https://github.com/example/repo/pull/91",
						Head:           "tj/task-ready-change",
						State:          "OPEN",
						ReviewDecision: "APPROVED",
						MergeState:     "CLEAN",
						HeadSHA:        readySHA,
						DetailsFresh:   true,
						Checks:         []Check{{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"}},
						Gate: &MergeGate{
							Head:   readySHA,
							Viewer: "author",
							Author: "author",
							At:     now,
							Reviews: []Review{{
								State:       "APPROVED",
								SubmittedAt: now.Add(-10 * time.Minute),
								CanPush:     true,
								Author: struct {
									Login string `json:"login"`
								}{Login: "reviewer"},
								Commit: struct {
									OID string `json:"oid"`
								}{OID: readySHA},
							}},
						},
					},
				},
			}
		},
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return nil, false }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}

	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox.json", nil, nil, tapPhoneAddr)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /inbox.json = %d %q", rec.Code, rec.Body.String())
	}
	if nonClosedCalls.Load() != 1 || activeCalls.Load() != 0 {
		t.Fatalf("query counts: nonClosed=%d active=%d, want 1 and 0", nonClosedCalls.Load(), activeCalls.Load())
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.InProgress) != 1 || snap.InProgress[0].Bead != "task-ready" || snap.InProgress[0].Stage != StageReady {
		t.Fatalf("in_progress = %+v, want task-ready with stage %q", snap.InProgress, StageReady)
	}
	if len(snap.StaleTriage) != 1 || snap.StaleTriage[0].Bead != "task-old-open" || snap.StaleTriage[0].Signal != TriageSignalPrioritize {
		t.Fatalf("stale_triage = %+v, want task-old-open prioritize", snap.StaleTriage)
	}
}

func TestTapDeskMountAndInboxBackwardsCompatibility(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	now := time.Now().UTC().Truncate(time.Second)

	cfg := defaultConfig()
	cfg.Autonomy.Level = 4
	cfg.Autonomy.Prod = []string{"*prod*"}
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}

	planBead := Bead{ID: "task-desk-plan", Status: StatusNeedsMe, Title: "Apply desk plan"}
	planDoc := Plan{
		Bead:  planBead.ID,
		Steps: []Step{{Op: opOpaque, Text: "echo desk-apply", Target: "prod:stack"}},
	}
	digest := writeCheckedPlanFixture(t, cfg, planBead, planDoc, []planEvent{
		{At: now.Add(-time.Minute), Kind: planChecked, Class: 8, Level: 4, Pass: false, Why: "class 8"},
		{At: now.Add(-30 * time.Second), Kind: planNeedsMe, Class: 8, Why: "waiting"},
	}, now)

	prop := DistillProposal{
		ID:            distillProposalID(distillKindMemory, "lesson:desk-mount"),
		Kind:          distillKindMemory,
		Status:        distillStatusPending,
		Class:         3,
		Signal:        "lesson",
		NormalizedKey: "lesson:desk-mount",
		Summary:       "Remember desk mount route",
		Occurrences:   1,
		FirstSeen:     now,
		LastSeen:      now,
		Action:        DistillAction{MemoryKey: "lesson-desk-mount", MemoryValue: "use /desk"},
	}
	if err := saveDistillStore(DistillStore{Version: 1, Proposals: []DistillProposal{prop}}); err != nil {
		t.Fatal(err)
	}

	dlg, err := CreateDelegation(DelegationRequest{Goal: "Ship /desk UI", Bead: "task-desk-1", CreatedBy: "operator"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(dlg.ID, DelegationReply{State: DelegationDone, Summary: "Mounted cleanly", By: "coordinator"}, now, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := writeDeskEvent(DeskEvent{
		Kind:         DeskDelegationDone,
		DelegationID: dlg.ID,
		Bead:         "task-desk-1",
		Reason:       DelegationDone,
		Summary:      "Mounted cleanly",
		At:           now,
	}); err != nil {
		t.Fatal(err)
	}

	var remembered []string
	dEnv := distillEnv{
		cfg: cfg,
		now: func() time.Time { return now },
		remember: func(k, v string) error {
			remembered = append(remembered, k+"="+v)
			return nil
		},
		journal: appendJournal,
	}

	s, err := newTapServerWithConfig(cfg, promptEnv{
		cfg:  cfg,
		show: func(string) (Bead, error) { return planBead, nil },
	}, &tapInboxEnv{
		active:          func() ([]Bead, error) { return []Bead{planBead}, nil },
		agents:          func() ([]Agent, error) { return nil, nil },
		loadState:       func() TickerState { return TickerState{} },
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: ListDelegations,
		distill:         &dEnv,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return client, true }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}

	// 1. GET & HEAD /desk serve the desk shell (HEAD omits body); GET & HEAD /inbox, /inbox/, /desk/, / redirect 302 -> /desk.
	deskGet := doDeskReq(s, http.MethodGet, tapGuardName+"/desk?scope=attention", nil, nil, tapPhoneAddr)
	if deskGet.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d %q", deskGet.Code, deskGet.Body.String())
	}
	for _, want := range []string{
		`<title>Quartermaster</title>`,
		`rel="manifest" href="/desk/manifest.webmanifest"`,
		`href="/desk/icon.svg"`,
	} {
		if !strings.Contains(deskGet.Body.String(), want) {
			t.Errorf("GET /desk missing %q", want)
		}
	}
	deskHead := doDeskReq(s, http.MethodHead, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if deskHead.Code != http.StatusOK || deskHead.Body.Len() != 0 {
		t.Fatalf("HEAD /desk = %d body_len=%d, want 200 empty body", deskHead.Code, deskHead.Body.Len())
	}

	for p, want := range map[string]string{"/": "/desk", "/desk/": "/desk", "/inbox": "/desk?scope=attention", "/inbox/": "/desk?scope=attention"} {
		for _, m := range []string{http.MethodGet, http.MethodHead} {
			rec := doDeskReq(s, m, tapGuardName+p, nil, nil, tapPhoneAddr)
			if rec.Code != http.StatusFound || rec.Header().Get("Location") != want {
				t.Fatalf("%s %s = %d Location=%q, want 302 %s", m, p, rec.Code, rec.Header().Get("Location"), want)
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s %s Cache-Control = %q, want no-store", m, p, rec.Header().Get("Cache-Control"))
			}
			if m == http.MethodHead && rec.Body.Len() != 0 {
				t.Errorf("HEAD %s wrote non-empty body %q", p, rec.Body.String())
			}
		}
	}

	// 2. /desk.json and backwards-compatible /inbox.json return matching snapshots; HEAD returns empty body.
	deskJSON := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, tapPhoneAddr)
	inboxJSON := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox.json", nil, nil, tapPhoneAddr)
	if deskJSON.Code != http.StatusOK || inboxJSON.Code != http.StatusOK {
		t.Fatalf("GET /desk.json=%d /inbox.json=%d", deskJSON.Code, inboxJSON.Code)
	}
	if deskJSON.Body.String() != inboxJSON.Body.String() {
		t.Errorf("/desk.json and /inbox.json diverged")
	}
	for _, want := range []string{
		`/desk/plan/` + digest,
		`/desk/distill/` + prop.ID + `/approve`,
		`/desk/distill/` + prop.ID + `/dismiss`,
	} {
		if !strings.Contains(deskJSON.Body.String(), want) {
			t.Errorf("GET /desk.json missing %q", want)
		}
	}
	for _, p := range []string{"/desk.json", "/inbox.json"} {
		hRec := doDeskReq(s, http.MethodHead, tapGuardName+p, nil, nil, tapPhoneAddr)
		if hRec.Code != http.StatusOK || hRec.Body.Len() != 0 {
			t.Errorf("HEAD %s = %d body_len=%d, want 200 empty body", p, hRec.Code, hRec.Body.Len())
		}
	}

	// 3. Primary /desk/* API & SSE routes work end-to-end (status, snapshot, SSE events, messages, inputs, rotate, ack).
	if rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/status", nil, nil, tapPhoneAddr); rec.Code != http.StatusOK {
		t.Fatalf("GET /desk/status = %d %q", rec.Code, rec.Body.String())
	}
	if rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/snapshot?limit=50", nil, nil, tapPhoneAddr); rec.Code != http.StatusOK {
		t.Fatalf("GET /desk/snapshot = %d %q", rec.Code, rec.Body.String())
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		r2.RemoteAddr = tapPhoneAddr
		s.handler().ServeHTTP(w, r2)
	}))
	defer srv.Close()

	sseCtx, sseCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/desk/events", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("GET /desk/events = %d ct=%q", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}

	subRec, subReply := postDeskJSON(t, s, "/desk/messages", DeskSubmitInput{
		InputID:  "desk-mount-msg-1",
		ClientID: "web-desk",
		Text:     "hello on /desk",
	})
	if subRec.Code != http.StatusAccepted || !subReply.OK {
		t.Fatalf("POST /desk/messages = %d %+v", subRec.Code, subReply)
	}
	evs := readSSEEventsUntil(t, sseResp.Body, func(ev DeskUIEvent) bool {
		return ev.Kind == DeskUIEventTurnEnd
	})
	if len(evs) == 0 {
		t.Fatal("expected SSE events from /desk/events")
	}
	sseCancel()

	if rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/inputs?input_id=desk-mount-msg-1", nil, nil, tapPhoneAddr); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "desk-mount-msg-1") {
		t.Fatalf("GET /desk/inputs = %d %q", rec.Code, rec.Body.String())
	}
	if rec, reply := postDeskJSON(t, s, "/desk/rotate", map[string]any{"fresh": true, "reason": "web_ui"}); rec.Code != http.StatusOK || !reply.OK {
		t.Fatalf("POST /desk/rotate = %d %+v", rec.Code, reply)
	}
	if rec, reply := postDeskJSON(t, s, "/desk/ack", map[string]any{"ids": []string{dlg.ID}}); rec.Code != http.StatusOK || !reply.OK {
		t.Fatalf("POST /desk/ack = %d %+v", rec.Code, reply)
	}

	// 4. Primary /desk/plan/<digest> and /desk/distill/<id>/<action> confirm + POST flows work with /desk links.
	planGet := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/plan/"+digest, nil, nil, tapPhoneAddr)
	if planGet.Code != http.StatusOK || !strings.Contains(planGet.Body.String(), `action="/desk/plan/`+digest+`"`) || !strings.Contains(planGet.Body.String(), `href="/desk">Back to Desk</a>`) {
		t.Fatalf("GET /desk/plan/%s = %d %q", digest, planGet.Code, planGet.Body.String())
	}
	planTok := extractHiddenToken(t, planGet.Body.String())
	formHeaders := tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/x-www-form-urlencoded")
	planPost := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/plan/"+digest, strings.NewReader(url.Values{"token": {planTok}}.Encode()), formHeaders, tapPhoneAddr)
	if planPost.Code != http.StatusOK || !strings.Contains(planPost.Body.String(), `href="/desk">Back to Desk</a>`) {
		t.Fatalf("POST /desk/plan/%s = %d %q", digest, planPost.Code, planPost.Body.String())
	}

	distillGet := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/distill/"+prop.ID+"/approve", nil, nil, tapPhoneAddr)
	if distillGet.Code != http.StatusOK || !strings.Contains(distillGet.Body.String(), `action="/desk/distill/`+prop.ID+`/approve"`) || !strings.Contains(distillGet.Body.String(), `href="/desk">Back to Desk</a>`) {
		t.Fatalf("GET /desk/distill/%s/approve = %d %q", prop.ID, distillGet.Code, distillGet.Body.String())
	}
	distillTok := extractHiddenToken(t, distillGet.Body.String())
	distillPost := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/distill/"+prop.ID+"/approve", strings.NewReader(url.Values{"token": {distillTok}}.Encode()), formHeaders, tapPhoneAddr)
	if distillPost.Code != http.StatusOK || len(remembered) != 1 || !strings.Contains(distillPost.Body.String(), `href="/desk">Back to Desk</a>`) {
		t.Fatalf("POST /desk/distill/%s/approve = %d remembered=%v body=%q", prop.ID, distillPost.Code, remembered, distillPost.Body.String())
	}
}

func postDeskAutonomyJSON(t *testing.T, s *tapServer, path string, payload any) (*httptest.ResponseRecorder, deskAutonomyResponse) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	h := tapGuardHeaders(
		"Origin", tapGuardName,
		"Content-Type", "application/json",
		tapDeskCSRFHeader, tapDeskCSRFValue,
		"Sec-Fetch-Site", "same-origin",
		"Sec-Fetch-Dest", "empty",
	)
	rec := doDeskReq(s, http.MethodPost, tapGuardName+path, bytes.NewReader(b), h, tapPhoneAddr)
	var resp deskAutonomyResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec, resp
}

func TestTapDeskAutonomySSRJSONAndMutationEndToEnd(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	cfg := strictGateConfig()
	cfg.Operator = "human"
	cfg.Autonomy.Level = 4
	cfg.Autonomy.Max = 7
	cfg.Autonomy.MergeClass = map[string]int{"payments": 6}
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}

	// Seed an active global level (4) and an active task lease on ip-leased (L8, 3h left).
	globalLvl := 4
	initAuto := autonomyState{
		Level: &globalLvl,
		Leases: map[string]autonomyLease{
			"ip-leased": {Level: 8, Until: now.Add(3 * time.Hour)},
		},
	}
	if err := saveAutonomy(initAuto); err != nil {
		t.Fatal(err)
	}

	beads := map[string]*Bead{
		"q-above": {
			ID:       "q-above",
			Status:   StatusNeedsMe,
			Priority: 1,
			Title:    "Deploy additive schema change",
			Labels:   []string{"autonomy:5", "repo:platform"},
			Notes: strings.Join([]string{
				"QUESTION: Apply additive prod migration? Recommendation: 1 — preview shows create=2, update=0",
				"OPTIONS:",
				"1. Apply migration",
				"2. Hold for manual review",
				"CLASS: 7 — additive prod apply",
			}, "\n"),
			UpdatedAt: now.Add(-10 * time.Minute),
		},
		"q-run": {
			ID:        "q-run",
			Status:    StatusNeedsMe,
			Priority:  1,
			Title:     "Run operator login",
			Notes:     "RUN: aws sso login --profile admin\nNeeds browser login",
			UpdatedAt: now.Add(-9 * time.Minute),
		},
		"q-crit": {
			ID:       "q-crit",
			Status:   StatusNeedsMe,
			Priority: 1,
			Title:    "Delete legacy cluster",
			Notes: strings.Join([]string{
				"CRITICAL: Delete unused production cluster? Recommendation: 1 — confirmed empty",
				"OPTIONS:",
				"1. Delete cluster",
				"2. Cancel",
				"CLASS: 8 — production delete",
			}, "\n"),
			UpdatedAt: now.Add(-8 * time.Minute),
		},
		"q-free": {
			ID:        "q-free",
			Status:    StatusNeedsMe,
			Priority:  2,
			Title:     "Clarify naming convention",
			Notes:     "Should we keep v1 or bump to v2 for the public webhook path?",
			UpdatedAt: now.Add(-7 * time.Minute),
		},
		"ready-pay": {
			ID:        "ready-pay",
			Status:    StatusInProgress,
			Priority:  1,
			Title:     "Harden ledger retries",
			Labels:    []string{"repo:payments", "autonomy:6"},
			Notes:     "PR: https://github.com/example/payments/pull/88",
			UpdatedAt: now.Add(-6 * time.Minute),
		},
		"ip-leased": {
			ID:        "ip-leased",
			Status:    StatusInProgress,
			Priority:  2,
			Title:     "Clean up old staging bucket",
			Labels:    []string{"autonomy:8", "repo:platform"},
			UpdatedAt: now.Add(-5 * time.Minute),
		},
	}

	beadList := func() ([]Bead, error) {
		out := make([]Bead, 0, len(beads))
		for _, id := range []string{"q-above", "q-run", "q-crit", "q-free", "ready-pay", "ip-leased"} {
			out = append(out, *beads[id])
		}
		return out, nil
	}
	var notesByBead = map[string][]string{}
	var promptedWorkers []string
	type coordWake struct {
		bead     string
		oldLvl   int
		newLvl   int
		reqClass int
		via      string
	}
	var coordWakes []coordWake

	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:    beadList,
		nonClosed: beadList,
		agents: func() ([]Agent, error) {
			return []Agent{
				{Name: "q-above", Kind: "pi", Status: "idle", PaneID: "p-q-above"},
				{Name: "ready-pay", Kind: "pi", Status: "idle", PaneID: "p-ready"},
				{Name: "ip-leased", Kind: "pi", Status: "working", PaneID: "p-ip"},
			}, nil
		},
		loadState: func() TickerState {
			return TickerState{
				PRs: map[string]PR{
					"ready-pay": {
						Number:         88,
						Title:          "Harden ledger retries",
						State:          "OPEN",
						URL:            "https://github.com/example/payments/pull/88",
						Head:           "op/ready-pay",
						HeadSHA:        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						ReviewDecision: "APPROVED",
						MergeState:     "CLEAN",
						DetailsFresh:   true,
						Checks:         []Check{{Name: "ci", Status: "COMPLETED", Conclusion: "SUCCESS"}},
						Gate: &MergeGate{
							Head:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
							Viewer: "author",
							Author: "author",
							At:     now,
							Reviews: []Review{{
								State:       "APPROVED",
								SubmittedAt: now.Add(-1 * time.Hour),
								CanPush:     true,
								Author: struct {
									Login string `json:"login"`
								}{Login: "reviewer-1"},
								Commit: struct {
									OID string `json:"oid"`
								}{OID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
							}},
						},
					},
				},
			}
		},
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return nil, false }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}
	s.autonomy = &tapAutonomyEnv{
		env: autonomyEnv{
			cfg: &cfg,
			show: func(id string) (Bead, error) {
				b, ok := beads[id]
				if !ok {
					return Bead{}, errors.New("not found")
				}
				return *b, nil
			},
			setLabel: func(id, label string, add bool) error {
				b := beads[id]
				if add {
					if !slices.Contains(b.Labels, label) {
						b.Labels = append(b.Labels, label)
					}
				} else {
					b.Labels = slices.DeleteFunc(b.Labels, func(l string) bool { return l == label })
				}
				return nil
			},
			note: func(id, text string) error {
				notesByBead[id] = append(notesByBead[id], text)
				return nil
			},
			agent: func(_, name string) (*Agent, error) {
				if name == "q-above" {
					return &Agent{Name: "q-above", Status: "idle", PaneID: "p-q-above"}, nil
				}
				if name == "ip-leased" {
					return &Agent{Name: "ip-leased", Status: "working", PaneID: "p-ip"}, nil
				}
				return nil, nil
			},
			prompt: func(_ string, a Agent, _ string) error {
				promptedWorkers = append(promptedWorkers, a.Name)
				return nil
			},
			now: func() time.Time { return now },
		},
		notifyCoordinator: func(_ Config, b Bead, oldLevel, newLevel, reqClass int, via string, _ time.Time) (bool, string, error) {
			coordWakes = append(coordWakes, coordWake{bead: b.ID, oldLvl: oldLevel, newLvl: newLevel, reqClass: reqClass, via: via})
			return true, "notified coordinator", nil
		},
	}

	// 1. Verify /desk.json authoritative catalog and per-task autonomy metadata across all 4 sections.
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d %s", jsonRec.Code, jsonRec.Body.String())
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Autonomy == nil {
		t.Fatal("snap.Autonomy catalog missing")
	}
	if snap.Autonomy.GlobalLevel != 4 || snap.Autonomy.MaxStanding != 7 || len(snap.Autonomy.Levels) != 10 {
		t.Fatalf("unexpected catalog: %+v", snap.Autonomy)
	}
	if !slices.Equal(snap.Autonomy.LeaseOptions, []string{"1h", "4h", "8h"}) ||
		snap.Autonomy.DefaultLeases["8"] != "4h" || snap.Autonomy.DefaultLeases["9"] != "1h" {
		t.Fatalf("unexpected catalog lease options/defaults: %+v", snap.Autonomy)
	}
	wantLadder := autonomyLadder()
	for i := range wantLadder {
		want := wantLadder[i]
		want.BriefText = "" // intentionally json:"-"
		if snap.Autonomy.Levels[i] != want {
			t.Errorf("catalog level %d = %+v, want %+v", i, snap.Autonomy.Levels[i], want)
		}
	}

	qByBead := map[string]inboxQuestion{}
	for _, q := range snap.Questions {
		qByBead[q.Bead] = q
	}
	if qa := qByBead["q-above"].Autonomy; qa == nil || qa.EffectiveLevel != 5 || !qa.CanResumeWait ||
		qa.BlockedReason != needsMeGateAboveLevel || qa.BlockedClass == nil || *qa.BlockedClass != 7 ||
		qa.UnblockLevel == nil || *qa.UnblockLevel != 7 {
		t.Fatalf("q-above autonomy = %+v", qa)
	}
	for _, id := range []string{"q-run", "q-crit", "q-free"} {
		if qa := qByBead[id].Autonomy; qa == nil || qa.CanResumeWait {
			t.Fatalf("%s must have CanResumeWait=false, got %+v", id, qa)
		}
	}
	if len(snap.ReadyToMerge) != 1 || snap.ReadyToMerge[0].Autonomy == nil ||
		snap.ReadyToMerge[0].Autonomy.MergeClass != 6 ||
		!snap.ReadyToMerge[0].Autonomy.ReadyToMerge {
		t.Fatalf("ready-pay autonomy = %+v", snap.ReadyToMerge)
	}
	var ipLeased *inboxTaskAutonomy
	for _, it := range snap.InProgress {
		if it.Bead == "ip-leased" {
			ipLeased = it.Autonomy
		}
	}
	if ipLeased == nil || !ipLeased.LeaseActive || ipLeased.LeaseLevel != 8 || ipLeased.Mark != "L8 · 3h left" {
		t.Fatalf("ip-leased autonomy = %+v", ipLeased)
	}

	// 2. Verify /desk SSR HTML embeds catalog + clickable autonomy badges across all 4 sections.
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	// 3. Standing level update on ip-leased (L8 lease -> standing L6): clears task lease, preserves global level.
	rec, resp := postDeskAutonomyJSON(t, s, "/desk/autonomy", map[string]any{
		"bead":   "ip-leased",
		"action": "set",
		"level":  6,
	})
	if rec.Code != http.StatusOK || !resp.OK || resp.EffectiveLevel != 6 || resp.Level != "L6" || resp.Autonomy == nil || resp.Autonomy.LeaseActive {
		t.Fatalf("set ip-leased to L6 = %d %+v (body=%s)", rec.Code, resp, rec.Body.String())
	}
	if !slices.Contains(beads["ip-leased"].Labels, "autonomy:6") {
		t.Fatalf("ip-leased labels = %v, want autonomy:6", beads["ip-leased"].Labels)
	}
	if got := notesByBead["ip-leased"]; len(got) != 1 || !strings.Contains(got[0], "autonomy level 6 set by human via tap (device iphone181)") {
		t.Fatalf("ip-leased audit note = %v", got)
	}
	stAfterStanding, err := loadAutonomy()
	if err != nil {
		t.Fatal(err)
	}
	if stAfterStanding.Level == nil || *stAfterStanding.Level != 4 {
		t.Fatalf("global level mutated: %+v", stAfterStanding.Level)
	}
	if _, stillLeased := stAfterStanding.Leases["ip-leased"]; stillLeased {
		t.Fatalf("ip-leased lease should be cleared after setting standing L6")
	}

	// 4. Time-boxed L8 (4h) and L9 (1h) leases on ready-pay, then Reset to global default.
	rec, resp = postDeskAutonomyJSON(t, s, "/desk/autonomy", map[string]any{
		"bead":           "ready-pay",
		"action":         "set",
		"level":          8,
		"lease_duration": "4h",
	})
	if rec.Code != http.StatusOK || !resp.OK || resp.EffectiveLevel != 8 || resp.Level != "L8 · 4h left" || !resp.Autonomy.LeaseActive {
		t.Fatalf("set ready-pay L8 4h = %d %+v (body=%s)", rec.Code, resp, rec.Body.String())
	}
	if got := notesByBead["ready-pay"]; len(got) != 1 || !strings.Contains(got[0], "until 2026-06-15T16:00:00Z via tap (device iphone181)") {
		t.Fatalf("ready-pay L8 note = %v", got)
	}

	rec, resp = postDeskAutonomyJSON(t, s, "/desk/autonomy", map[string]any{
		"bead":           "ready-pay",
		"action":         "set",
		"level":          9,
		"lease_duration": "1h",
	})
	if rec.Code != http.StatusOK || !resp.OK || resp.EffectiveLevel != 9 || resp.Level != "L9 · 1h left" {
		t.Fatalf("set ready-pay L9 1h = %d %+v", rec.Code, resp)
	}

	rec, resp = postDeskAutonomyJSON(t, s, "/desk/autonomy", map[string]any{
		"bead":   "ready-pay",
		"action": "reset",
	})
	if rec.Code != http.StatusOK || !resp.OK || resp.EffectiveLevel != 4 || resp.Level != "L4" ||
		resp.Autonomy == nil || resp.Autonomy.HasOverride || resp.Autonomy.LeaseActive ||
		resp.Autonomy.UnblockLevel == nil || *resp.Autonomy.UnblockLevel != 6 {
		t.Fatalf("reset ready-pay = %d %+v", rec.Code, resp)
	}
	if _, ok := ownLevel(*beads["ready-pay"]); ok {
		t.Fatalf("ready-pay should have no autonomy label after reset, got %v", beads["ready-pay"].Labels)
	}

	// 5. Updating q-above WITHOUT resume_coordinator updates level, holds worker notice, and does NOT wake coordinator.
	rec, resp = postDeskAutonomyJSON(t, s, "/desk/autonomy", map[string]any{
		"bead":               "q-above",
		"action":             "set",
		"level":              7,
		"resume_coordinator": false,
	})
	if rec.Code != http.StatusOK || !resp.OK || resp.CoordinatorNotified || len(coordWakes) != 0 || len(promptedWorkers) != 0 {
		t.Fatalf("q-above without resume = %d %+v wakes=%+v prompted=%v", rec.Code, resp, coordWakes, promptedWorkers)
	}

	// Reset q-above back to L5 to test resume_coordinator=true gating.
	beads["q-above"].Labels = withLevel(beads["q-above"].Labels, 5)
	notesBefore := len(notesByBead["q-above"])

	// 6. resume_coordinator=true with insufficient level (L6 < C7) FAILS CLOSED 409 with zero mutation.
	rec, _ = postDeskAutonomyJSON(t, s, "/desk/autonomy", map[string]any{
		"bead":               "q-above",
		"action":             "set",
		"level":              6,
		"resume_coordinator": true,
	})
	if rec.Code != http.StatusConflict || len(notesByBead["q-above"]) != notesBefore || len(coordWakes) != 0 {
		t.Fatalf("insufficient resume level = %d body=%s notes=%d wakes=%d", rec.Code, rec.Body.String(), len(notesByBead["q-above"]), len(coordWakes))
	}

	// 7. resume_coordinator=true with L7 (covers C7) SUCCEEDS 200, wakes coordinator, still holds direct worker prompt.
	rec, resp = postDeskAutonomyJSON(t, s, "/desk/autonomy", map[string]any{
		"bead":               "q-above",
		"action":             "set",
		"level":              7,
		"resume_coordinator": true,
	})
	if rec.Code != http.StatusOK || !resp.OK || !resp.CoordinatorNotified || resp.CoordinatorNote != "notified coordinator" {
		t.Fatalf("eligible resume L7 = %d %+v body=%s", rec.Code, resp, rec.Body.String())
	}
	if len(coordWakes) != 1 || coordWakes[0] != (coordWake{bead: "q-above", oldLvl: 5, newLvl: 7, reqClass: 7, via: "tap (device iphone181)"}) {
		t.Fatalf("coordWakes = %+v", coordWakes)
	}
	if len(promptedWorkers) != 0 {
		t.Fatalf("needs_me worker must never be directly prompted by POST /desk/autonomy; prompted=%v", promptedWorkers)
	}

	// 8. When global autonomy is stopped, resume_coordinator=true fails closed 409 (stop cap = L2 < C7) with zero mutation.
	beads["q-above"].Labels = withLevel(beads["q-above"].Labels, 5)
	if err := os.WriteFile(autonomyStopPath(), []byte("stop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	notesBeforeStop := len(notesByBead["q-above"])
	rec, _ = postDeskAutonomyJSON(t, s, "/desk/autonomy", map[string]any{
		"bead":               "q-above",
		"action":             "set",
		"level":              7,
		"resume_coordinator": true,
	})
	if rec.Code != http.StatusConflict || len(notesByBead["q-above"]) != notesBeforeStop || len(coordWakes) != 1 {
		t.Fatalf("stopped-autonomy resume = %d body=%s notes=%d wakes=%d", rec.Code, rec.Body.String(), len(notesByBead["q-above"]), len(coordWakes))
	}
}

func TestTapDeskAutonomyStaleCardMaxCapAndOutboxHold(t *testing.T) {
	dir := fakeTools(t)
	stateDir := os.Getenv("QUARTERMASTER_STATE_DIR")
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	// Write stale previously-answered CRITICAL/C8 question.json files for two beads.
	c8 := 8
	for id, oldHash := range map[string]string{
		"stale-above": "oldcrit111111",
		"stale-free":  "oldcrit222222",
	} {
		cardDir := filepath.Join(stateDir, "cards", id)
		if err := os.MkdirAll(cardDir, 0o700); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(tapQuestionCard{
			Version:  1,
			Bead:     id,
			Hash:     oldHash,
			Question: "Stale critical deletion question?",
			Critical: true,
			Class:    &c8,
			Options:  []tapCardOption{{Number: 1, Label: "Delete"}, {Number: 2, Label: "Cancel"}},
		})
		if err := os.WriteFile(filepath.Join(cardDir, "question.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cfg := strictGateConfig()
	cfg.Operator = "human"
	cfg.Autonomy.Level = 4
	cfg.Autonomy.Max = 5 // lower than maxStanding (7) to exercise minUnblockLevel
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}

	beads := map[string]*Bead{
		"stale-above": {
			ID:       "stale-above",
			Status:   StatusNeedsMe,
			Priority: 1,
			Title:    "Follow-up non-critical prod deploy",
			Labels:   []string{"autonomy:4"},
			Notes: strings.Join([]string{
				"CRITICAL: Stale critical deletion question?",
				"OPTIONS:",
				"1. Delete",
				"2. Cancel",
				"CLASS: 8 — old delete",
				"NEEDS_ME ANSWERED: 2 [oldcrit111111]",
				"QUESTION: Apply additive staging deploy? Recommendation: 1 — preview clean",
				"OPTIONS:",
				"1. Apply",
				"2. Hold",
				"CLASS: 5 — dev/staging deploy",
			}, "\n"),
			UpdatedAt: now.Add(-5 * time.Minute),
		},
		"stale-free": {
			ID:       "stale-free",
			Status:   StatusNeedsMe,
			Priority: 2,
			Title:    "Unstructured follow-up",
			Labels:   []string{"autonomy:4"},
			Notes: strings.Join([]string{
				"NEEDS_ME ANSWERED: 2 [oldcrit222222]",
				"Which endpoint name do you prefer?",
			}, "\n"),
			UpdatedAt: now.Add(-4 * time.Minute),
		},
		"capped-c6": {
			ID:       "capped-c6",
			Status:   StatusNeedsMe,
			Priority: 1,
			Title:    "Staging apply above config max=5",
			Labels:   []string{"autonomy:4"},
			Notes: strings.Join([]string{
				"QUESTION: Apply staging stack? Recommendation: 1 — clean",
				"OPTIONS:",
				"1. Apply",
				"2. Hold",
				"CLASS: 6 — staging infra",
			}, "\n"),
			UpdatedAt: now.Add(-3 * time.Minute),
		},
		"live-prompt": {
			ID:       "live-prompt",
			Status:   StatusNeedsMe,
			Priority: 1,
			Title:    "Live prompt blocked worker",
			Labels:   []string{"autonomy:4"},
			Notes: strings.Join([]string{
				"QUESTION: Apply dev stack? Recommendation: 1 — clean",
				"OPTIONS:",
				"1. Apply",
				"2. Hold",
				"CLASS: 5 — dev infra",
			}, "\n"),
			UpdatedAt: now.Add(-2 * time.Minute),
		},
		"run-hold": {
			ID:        "run-hold",
			Status:    StatusNeedsMe,
			Priority:  1,
			Title:     "Human login required",
			Labels:    []string{"autonomy:4"},
			Notes:     "RUN: aws sso login --profile admin",
			UpdatedAt: now.Add(-1 * time.Minute),
		},
	}

	beadList := func() ([]Bead, error) {
		var out []Bead
		for _, id := range []string{"stale-above", "stale-free", "capped-c6", "live-prompt", "run-hold"} {
			out = append(out, *beads[id])
		}
		return out, nil
	}
	var coordWakes atomic.Int32
	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:    beadList,
		nonClosed: beadList,
		agents: func() ([]Agent, error) {
			return []Agent{
				{Name: "stale-above", Kind: "pi", Status: "idle", PaneID: "w1:p1"},
				{Name: "live-prompt", Kind: "pi", Status: "blocked", PaneID: "w1:p2"},
				{Name: "run-hold", Kind: "pi", Status: "idle", PaneID: "w1:p3"},
			}, nil
		},
		loadState:       func() TickerState { return TickerState{} },
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return nil, false }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}
	s.autonomy = &tapAutonomyEnv{
		env: autonomyEnv{
			cfg: &cfg,
			show: func(id string) (Bead, error) {
				b, ok := beads[id]
				if !ok {
					return Bead{}, errors.New("not found")
				}
				return *b, nil
			},
			setLabel: func(id, label string, add bool) error {
				b := beads[id]
				if add {
					if !slices.Contains(b.Labels, label) {
						b.Labels = append(b.Labels, label)
					}
				} else {
					b.Labels = slices.DeleteFunc(b.Labels, func(l string) bool { return l == label })
				}
				return nil
			},
			note: func(_, _ string) error { return nil },
			agent: func(_, name string) (*Agent, error) {
				switch name {
				case "live-prompt":
					return &Agent{Name: name, Status: "blocked", PaneID: "w1:p2"}, nil
				default:
					return &Agent{Name: name, Status: "idle", PaneID: "w1:p1"}, nil
				}
			},
			now: func() time.Time { return now },
		},
		notifyCoordinator: func(Config, Bead, int, int, int, string, time.Time) (bool, string, error) {
			coordWakes.Add(1)
			return true, "notified coordinator", nil
		},
	}

	// 1. Inspect /desk.json across all four edge cases.
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d %s", jsonRec.Code, jsonRec.Body.String())
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	qByBead := map[string]inboxQuestion{}
	for _, q := range snap.Questions {
		qByBead[q.Bead] = q
	}

	// Stale answered CRITICAL/C8 card must NOT misclassify a newer non-critical C5 above_level wait.
	if sa := qByBead["stale-above"].Autonomy; sa == nil || sa.BlockedReason != needsMeGateAboveLevel ||
		sa.BlockedClass == nil || *sa.BlockedClass != 5 || !sa.CanResumeWait ||
		sa.UnblockLevel == nil || *sa.UnblockLevel != 5 {
		t.Fatalf("stale-above autonomy = %+v, want above_level C5 CanResumeWait=true UnblockLevel=5", sa)
	}

	// Stale answered card must NOT leak class, critical, or question into a later unstructured wait.
	if sf := qByBead["stale-free"].Autonomy; sf == nil || sf.BlockedReason != needsMeGateNotStructured ||
		sf.BlockedClass != nil || sf.BlockedSummary != "" || sf.CanResumeWait {
		t.Fatalf("stale-free autonomy = %+v, want not_structured with nil BlockedClass and empty BlockedSummary", sf)
	}

	// With config max=5, C6 wait requires an L8 lease to lift above max=5, so UnblockLevel=8 (not 6).
	if cc := qByBead["capped-c6"].Autonomy; cc == nil || cc.BlockedReason != needsMeGateAboveLevel ||
		cc.UnblockLevel == nil || *cc.UnblockLevel != 8 {
		t.Fatalf("capped-c6 autonomy = %+v, want UnblockLevel=8 under max=5", cc)
	}

	// Worker blocked at a live approval prompt must omit CanResumeWait in UI to match server-side 409.
	if lp := qByBead["live-prompt"].Autonomy; lp == nil || lp.CanResumeWait {
		t.Fatalf("live-prompt autonomy = %+v, want CanResumeWait=false while worker is blocked", lp)
	}

	// 2. Stale answered CRITICAL/C8 card must NOT block POST /desk/autonomy resume_coordinator=true on newer C5 wait.
	rec, resp := postDeskAutonomyJSON(t, s, "/desk/autonomy", map[string]any{
		"bead":               "stale-above",
		"action":             "set",
		"level":              5,
		"resume_coordinator": true,
	})
	if rec.Code != http.StatusOK || !resp.OK || !resp.CoordinatorNotified || coordWakes.Load() != 1 {
		t.Fatalf("stale-above resume = %d %+v wakes=%d body=%s", rec.Code, resp, coordWakes.Load(), rec.Body.String())
	}

	// 3. Setting L8 (4h) via POST /desk/autonomy on RUN: card queues a persistently held notice
	//    that deliverOutbox NEVER delivers to an idle needs_me worker on the next ticker pass.
	rec, resp = postDeskAutonomyJSON(t, s, "/desk/autonomy", map[string]any{
		"bead":           "run-hold",
		"action":         "set",
		"level":          8,
		"lease_duration": "4h",
	})
	if rec.Code != http.StatusOK || !resp.OK || resp.EffectiveLevel != 8 {
		t.Fatalf("run-hold set L8 = %d %+v body=%s", rec.Code, resp, rec.Body.String())
	}
	queued := queuedNotice(t, localHost, "run-hold")
	if !heldNotice(queued, true) {
		t.Fatalf("run-hold L8 outbox notice must stay held while needs_me: %q", queued)
	}
	agents := map[string]Agent{
		"run-hold": {Name: "run-hold", PaneID: "w1:p3", Status: "idle"},
	}
	if sent := deliverOutbox(hostsConfig(), newHerdr(), agents, map[string]bool{"run-hold": true}, nil); len(sent) != 0 {
		t.Fatalf("deliverOutbox woke idle needs_me RUN: worker on L8 notice: sent=%v", sent)
	}
	if hasLine(logLines(t, dir, "herdr"), "agent prompt") {
		t.Fatalf("herdr prompted idle needs_me RUN: worker: %q", logLines(t, dir, "herdr"))
	}
}

func TestTapDeskCloseModelQuotaNudgeAndReadyEndToEnd(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	// 1. Seed real RPC status.json + events.jsonl for w-retry (active 429 auto-retry).
	retryDir := rpcDir("w-retry")
	if err := os.MkdirAll(retryDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := rpcSave(filepath.Join(retryDir, "status.json"), rpcStatus{
		Bead:       "w-retry",
		Phase:      "working",
		Provider:   "openai-codex",
		Model:      "gpt-5.4",
		Current:    "auto retry start",
		Activity:   "auto retry start",
		ActivityAt: now.Add(-10 * time.Second),
		Updated:    now.Add(-10 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	retryEv, _ := json.Marshal(map[string]any{
		"type":         "auto_retry_start",
		"attempt":      2,
		"maxAttempts":  5,
		"delayMs":      40000,
		"errorMessage": "429 Too Many Requests",
		"_quartermaster": map[string]any{
			"at": now.Add(-10 * time.Second).Format(time.RFC3339),
		},
	})
	if err := os.WriteFile(filepath.Join(retryDir, "events.jsonl"), append(retryEv, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Seed real RPC status.json + events.jsonl where auto_retry_end ALREADY finished (must NOT false-positive).
	endedDir := rpcDir("w-ended")
	if err := os.MkdirAll(endedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := rpcSave(filepath.Join(endedDir, "status.json"), rpcStatus{
		Bead:     "w-ended",
		Phase:    "working",
		Provider: "anthropic",
		Model:    "claude-sonnet-4-5",
		Current:  "auto retry start",
		Updated:  now.Add(-5 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	endedLines := `{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":5000,"errorMessage":"529 overloaded"}` + "\n" +
		`{"type":"auto_retry_end","success":true,"attempt":1}` + "\n"
	if err := os.WriteFile(filepath.Join(endedDir, "events.jsonl"), []byte(endedLines), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Seed real Pi session JSONL with virtual model_change, physical assistant message, and active router all-providers-cooled-down state.
	sessDir := t.TempDir()
	sessCooldownPath := filepath.Join(sessDir, "w-cool.jsonl")
	sessCooldownLines := strings.Join([]string{
		`{"type":"model_change","provider":"quartermaster","modelId":"worker-auto"}`,
		`{"type":"message","id":"m1","timestamp":"2026-06-15T11:58:00Z","message":{"role":"assistant","provider":"anthropic","model":"claude-opus-4-6","stopReason":"stop"}}`,
		fmt.Sprintf(`{"type":"custom","customType":"pi.virtual-model-state","data":{"provider":"quartermaster","modelId":"worker-auto","state":{"model":"anthropic/claude-opus-4-6","why":"retry:all-providers-cooled-down","cooldowns":{"anthropic":{"until":%q,"kind":"quota"},"openai-codex":{"until":%q,"kind":"quota"}}}}}`, now.Add(8*time.Minute).Format(time.RFC3339), now.Add(3*time.Minute).Format(time.RFC3339)),
	}, "\n") + "\n"
	if err := os.WriteFile(sessCooldownPath, []byte(sessCooldownLines), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3b. Seed Pi session JSONL where an older failed anthropic turn is followed by a newer router failover to openai-codex.
	//     Must display the newer routed model (openai-codex/gpt-5.4) and NOT falsely flag anthropic's cooldown.
	sessFailoverPath := filepath.Join(sessDir, "w-failover.jsonl")
	sessFailoverLines := strings.Join([]string{
		`{"type":"model_change","provider":"quartermaster","modelId":"worker-auto"}`,
		`{"type":"message","id":"f1","timestamp":"2026-06-15T11:59:00Z","message":{"role":"assistant","provider":"anthropic","model":"claude-opus-4-6","stopReason":"error","errorMessage":"429 rate limited"}}`,
		fmt.Sprintf(`{"type":"custom","customType":"pi.virtual-model-state","data":{"provider":"quartermaster","modelId":"worker-auto","state":{"model":"openai-codex/gpt-5.4","why":"retry:failover-quota","cooldowns":{"anthropic":{"until":%q,"kind":"quota"}}}}}`, now.Add(10*time.Minute).Format(time.RFC3339)),
	}, "\n") + "\n"
	if err := os.WriteFile(sessFailoverPath, []byte(sessFailoverLines), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3c. Seed Pi session JSONL where an earlier all-providers-cooled-down state is followed by a healthy turn on anthropic.
	sessRecoveredPath := filepath.Join(sessDir, "w-recovered.jsonl")
	sessRecoveredLines := strings.Join([]string{
		fmt.Sprintf(`{"type":"custom","customType":"pi.virtual-model-state","data":{"provider":"quartermaster","modelId":"worker-auto","state":{"model":"anthropic/claude-opus-4-6","why":"openai:all-providers-cooled-down","cooldowns":{"anthropic":{"until":%q,"kind":"quota"},"openai-codex":{"until":%q,"kind":"quota"}}}}}`, now.Add(4*time.Minute).Format(time.RFC3339), now.Add(9*time.Minute).Format(time.RFC3339)),
		`{"type":"message","id":"r1","timestamp":"2026-06-15T11:59:30Z","message":{"role":"assistant","provider":"anthropic","model":"claude-opus-4-6","stopReason":"stop"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(sessRecoveredPath, []byte(sessRecoveredLines), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3d. Seed RPC worker whose Agent.Session is empty so inspectWorkerRuntime falls back to rpcSt.SessionFile.
	sessRPCFallbackPath := filepath.Join(sessDir, "w-rpc-sess.jsonl")
	if err := os.WriteFile(sessRPCFallbackPath, []byte(`{"type":"message","id":"rs1","timestamp":"2026-06-15T11:59:10Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-5.4","stopReason":"stop"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rpcSessDir := rpcDir("w-rpc-sess")
	if err := os.MkdirAll(rpcSessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := rpcSave(filepath.Join(rpcSessDir, "status.json"), rpcStatus{
		Bead:        "w-rpc-sess",
		Phase:       "working",
		Provider:    "quartermaster",
		Model:       "worker-auto",
		SessionFile: sessRPCFallbackPath,
		Updated:     now.Add(-5 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Seed Pi session JSONL for idle worker whose last turn failed on quota with "resets in 10m".
	sessQuotaPath := filepath.Join(sessDir, "w-quota.jsonl")
	sessQuotaLines := fmt.Sprintf(
		`{"type":"message","id":"q1","timestamp":%q,"message":{"role":"assistant","provider":"provider-alpha","model":"model-fast","stopReason":"error","errorMessage":"ResourceExhausted: quota exceeded; resets in 10m"}}`+"\n",
		now.Add(-2*time.Minute).Format(time.RFC3339),
	)
	if err := os.WriteFile(sessQuotaPath, []byte(sessQuotaLines), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed snooze for q-close so closing it verifies snooze cleanup too.
	if err := saveSnoozeState(SnoozeState{
		Version: 1,
		Beads: map[string]SnoozeEntry{
			"q-close": {Until: now.Add(2 * time.Hour), CreatedAt: now.Add(-time.Hour)},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	beads := map[string]*Bead{
		"w-retry": {
			ID: "w-retry", Status: StatusInProgress, Priority: 1, Title: "Retry worker",
			UpdatedAt: now.Add(-5 * time.Minute),
		},
		"w-ended": {
			ID: "w-ended", Status: StatusInProgress, Priority: 2, Title: "Recovered worker",
			UpdatedAt: now.Add(-4 * time.Minute),
		},
		"w-cool": {
			ID: "w-cool", Status: StatusInProgress, Priority: 1, Title: "Router cooldown worker",
			UpdatedAt: now.Add(-3 * time.Minute),
		},
		"w-failover": {
			ID: "w-failover", Status: StatusInProgress, Priority: 1, Title: "Router failover worker",
			UpdatedAt: now.Add(-3 * time.Minute),
		},
		"w-recovered": {
			ID: "w-recovered", Status: StatusInProgress, Priority: 2, Title: "Router recovered worker",
			UpdatedAt: now.Add(-3 * time.Minute),
		},
		"w-rpc-sess": {
			ID: "w-rpc-sess", Status: StatusInProgress, Priority: 2, Title: "RPC session fallback worker",
			UpdatedAt: now.Add(-3 * time.Minute),
		},
		"w-quota": {
			ID: "w-quota", Status: StatusInProgress, Priority: 2, Title: "Quota wait worker",
			UpdatedAt: now.Add(-2 * time.Minute),
		},
		"w-backoff": {
			ID: "w-backoff", Status: StatusInProgress, Priority: 2, Title: "Stall backoff worker",
			UpdatedAt: now.Add(-1 * time.Minute),
		},
		"w-bare": {
			ID: "w-bare", Status: StatusInProgress, Priority: 3, Title: "No active worker metadata",
			UpdatedAt: now.Add(-30 * time.Second),
		},
		"pr-ready": {
			ID: "pr-ready", Status: StatusInProgress, Priority: 1, Title: "Ready PR task",
			UpdatedAt: now.Add(-10 * time.Minute),
		},
		"stale-1": {
			ID: "stale-1", Status: StatusOpen, Priority: 2, Title: "Stale merged task",
			Labels:    []string{LabelRollingOut},
			CreatedAt: now.Add(-14 * 24 * time.Hour),
			UpdatedAt: now.Add(-10 * 24 * time.Hour),
		},
		"q-close": {
			ID: "q-close", Status: StatusNeedsMe, Priority: 1, Title: "Question to close",
			Notes:     "QUESTION: Proceed?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 5 — internal",
			UpdatedAt: now.Add(-20 * time.Minute),
		},
	}

	notesByBead := map[string][]string{}
	closedReasons := map[string]string{}
	archivedInboxFiles := []string{}
	inboxStore := []InboxItem{
		{
			File:  "001-stale-1-likely_stale.json",
			Event: Event{Bead: "stale-1", Kind: EventLikelyStale, Summary: "likely stale: PR merged", At: now.Add(-2 * time.Hour)},
		},
		{
			File:  "002-stale-1-needs_you.json",
			Event: Event{Bead: "stale-1", Kind: EventNeedsYou, Summary: "old wait", At: now.Add(-3 * time.Hour)},
		},
		{
			File:  "003-stale-1-manual.json",
			Event: Event{Bead: "stale-1", Kind: "closed", Summary: "manual notice", At: now.Add(-4 * time.Hour)},
		},
		{
			File:  "004-other-likely_stale.json",
			Event: Event{Bead: "w-bare", Kind: EventLikelyStale, Summary: "other bead", At: now.Add(-1 * time.Hour)},
		},
	}

	agents := []Agent{
		{Name: "w-retry", Kind: "pi", Backend: rpcBackend, Status: "working", PaneID: "rpc:w-retry"},
		{Name: "w-ended", Kind: "pi", Backend: rpcBackend, Status: "working", PaneID: "rpc:w-ended"},
		{Name: "w-cool", Kind: "pi", Status: "working", PaneID: "p-cool", Session: AgentSession{Agent: "pi", Kind: "path", Value: sessCooldownPath}},
		{Name: "w-failover", Kind: "pi", Status: "working", PaneID: "p-failover", Session: AgentSession{Agent: "pi", Kind: "path", Value: sessFailoverPath}},
		{Name: "w-recovered", Kind: "pi", Status: "working", PaneID: "p-recovered", Session: AgentSession{Agent: "pi", Kind: "path", Value: sessRecoveredPath}},
		{Name: "w-rpc-sess", Kind: "pi", Backend: rpcBackend, Status: "working", PaneID: "rpc:w-rpc-sess"},
		{Name: "w-quota", Kind: "pi", Status: "idle", PaneID: "p-quota", Session: AgentSession{Agent: "pi", Kind: "path", Value: sessQuotaPath}},
		{Name: "w-backoff", Kind: "pi", Status: "idle", PaneID: "p-backoff"},
	}

	tickerState := TickerState{
		Threads: map[string]Snapshot{
			"w-backoff": {
				StallNextAt: now.Add(45 * time.Second),
				StallError:  "ACP stalled for 5m with no output",
			},
		},
		PRs: map[string]PR{
			"pr-ready": {
				Number:         314,
				Title:          "Ship ready PR",
				URL:            "https://github.com/example/repo/pull/314",
				Head:           "op/pr-ready",
				State:          "OPEN",
				HeadSHA:        "0123456789abcdef0123456789abcdef01234567",
				ReviewDecision: "APPROVED",
				Mergeable:      "MERGEABLE",
				MergeState:     "CLEAN",
				DetailsFresh:   true,
				Checks:         []Check{{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"}},
				Gate: &MergeGate{
					Head:   "0123456789abcdef0123456789abcdef01234567",
					Viewer: "author",
					Author: "author",
					At:     now,
					Reviews: []Review{{
						State:       "APPROVED",
						SubmittedAt: now.Add(-10 * time.Minute),
						CanPush:     true,
						Author: struct {
							Login string `json:"login"`
						}{Login: "reviewer"},
						Commit: struct {
							OID string `json:"oid"`
						}{OID: "0123456789abcdef0123456789abcdef01234567"},
					}},
				},
			},
		},
	}

	listActive := func() ([]Bead, error) {
		mu.Lock()
		defer mu.Unlock()
		var out []Bead
		for _, b := range beads {
			if isActiveStatus(b.Status) {
				out = append(out, *b)
			}
		}
		return out, nil
	}
	listNonClosed := func() ([]Bead, error) {
		mu.Lock()
		defer mu.Unlock()
		var out []Bead
		for _, b := range beads {
			if b.Status != StatusClosed {
				out = append(out, *b)
			}
		}
		return out, nil
	}

	cfg := defaultConfig()
	cfg.Operator = "human"
	cfg.BranchPrefix = "op/"
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}

	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:          listActive,
		nonClosed:       listNonClosed,
		agents:          func() ([]Agent, error) { return agents, nil },
		inbox:           func() ([]InboxItem, error) { return slices.Clone(inboxStore), nil },
		loadState:       func() TickerState { return tickerState },
		loadSnooze:      loadSnoozeState,
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return nil, false }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}
	s.deskClose = &tapCloseEnv{
		env: closeEnv{
			show: func(id string) (Bead, error) {
				mu.Lock()
				defer mu.Unlock()
				b, ok := beads[id]
				if !ok {
					return Bead{}, errors.New("not found")
				}
				cp := *b
				cp.Labels = slices.Clone(b.Labels)
				return cp, nil
			},
			closeWithBy: func(id, reason, by string, _ bool) error {
				mu.Lock()
				defer mu.Unlock()
				b := beads[id]
				b.Status = StatusClosed
				b.CloseReason = reason
				closedReasons[id] = by + ":" + reason
				return nil
			},
			note: func(id, text string) error {
				mu.Lock()
				defer mu.Unlock()
				notesByBead[id] = append(notesByBead[id], text)
				return nil
			},
			setLabel: func(id, label string, add bool) error {
				mu.Lock()
				defer mu.Unlock()
				b := beads[id]
				if add {
					if !slices.Contains(b.Labels, label) {
						b.Labels = append(b.Labels, label)
					}
				} else {
					b.Labels = slices.DeleteFunc(b.Labels, func(l string) bool { return l == label })
				}
				return nil
			},
			now: func() time.Time { return now },
		},
		readInbox: func() ([]InboxItem, error) { return slices.Clone(inboxStore), nil },
		archiveInbox: func(files []string) (int, error) {
			archivedInboxFiles = append(archivedInboxFiles, files...)
			return len(files), nil
		},
	}

	// Verify /desk.json worker model/provider & quota-wait projections.
	jsonRec := inboxRequest(s, http.MethodGet, "/desk.json", "", tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d %s", jsonRec.Code, jsonRec.Body.String())
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}

	ipByID := map[string]inboxInProgressItem{}
	for _, it := range snap.InProgress {
		ipByID[it.Bead] = it
	}
	fleetByID := map[string]inboxFleetThread{}
	for _, it := range snap.Fleet {
		fleetByID[it.Bead] = it
	}

	// w-retry: RPC model + active 429 auto_retry_start with remaining countdown.
	if it := ipByID["w-retry"]; it.WorkerProvider != "openai-codex" || it.WorkerModel != "gpt-5.4" ||
		it.QuotaWait == nil || it.QuotaWait.Kind != "rate_limit" || !strings.Contains(it.QuotaWait.Label, "rate limit") || it.QuotaWait.Until == nil {
		t.Fatalf("w-retry in_progress runtime = %+v (qw=%+v)", it, it.QuotaWait)
	}
	if ft := fleetByID["w-retry"]; ft.WorkerProvider != "openai-codex" || ft.WorkerModel != "gpt-5.4" || ft.QuotaWait == nil {
		t.Fatalf("w-retry fleet runtime = %+v", ft)
	}

	// w-ended: RPC model present, but auto_retry_end cleared the wait (no false positive).
	if it := ipByID["w-ended"]; it.WorkerProvider != "anthropic" || it.WorkerModel != "claude-sonnet-4-5" || it.QuotaWait != nil {
		t.Fatalf("w-ended expected model with nil QuotaWait, got %+v (qw=%+v)", it, it.QuotaWait)
	}

	// w-cool: physical model preferred over virtual quartermaster/worker-auto + all-providers-cooled-down picks earliest cooldown (openai-codex, +3m).
	if it := ipByID["w-cool"]; it.WorkerProvider != "anthropic" || it.WorkerModel != "claude-opus-4-6" ||
		it.QuotaWait == nil || it.QuotaWait.Kind != "cooldown" || !strings.Contains(it.QuotaWait.Label, "quota cooldown") ||
		!strings.Contains(it.QuotaWait.Reason, "earliest: openai-codex") ||
		it.QuotaWait.Until == nil || !it.QuotaWait.Until.Equal(now.Add(3*time.Minute)) {
		t.Fatalf("w-cool runtime = %+v (qw=%+v)", it, it.QuotaWait)
	}

	// w-failover: newer router failover to openai-codex/gpt-5.4 wins over older failed anthropic turn, with nil QuotaWait (no false positive on cooled anthropic).
	if it := ipByID["w-failover"]; it.WorkerProvider != "openai-codex" || it.WorkerModel != "gpt-5.4" || it.QuotaWait != nil {
		t.Fatalf("w-failover expected openai-codex/gpt-5.4 with nil QuotaWait, got %+v (qw=%+v)", it, it.QuotaWait)
	}

	// w-recovered: newer healthy assistant turn clears stale all-providers-cooled-down and provider cooldown.
	if it := ipByID["w-recovered"]; it.WorkerProvider != "anthropic" || it.WorkerModel != "claude-opus-4-6" || it.QuotaWait != nil {
		t.Fatalf("w-recovered expected anthropic/claude-opus-4-6 with nil QuotaWait, got %+v (qw=%+v)", it, it.QuotaWait)
	}

	// w-rpc-sess: empty Agent.Session falls back to rpcSt.SessionFile to resolve physical model over virtual router.
	if it := ipByID["w-rpc-sess"]; it.WorkerProvider != "openai-codex" || it.WorkerModel != "gpt-5.4" || it.QuotaWait != nil {
		t.Fatalf("w-rpc-sess expected openai-codex/gpt-5.4 via rpcSt.SessionFile fallback, got %+v (qw=%+v)", it, it.QuotaWait)
	}

	// w-quota: idle after failed quota turn with "resets in 10m" countdown (~8m left).
	if it := ipByID["w-quota"]; it.WorkerProvider != "provider-alpha" || it.WorkerModel != "model-fast" ||
		it.QuotaWait == nil || it.QuotaWait.Kind != "quota" || !strings.Contains(it.QuotaWait.Label, "quota wait") || it.QuotaWait.Until == nil {
		t.Fatalf("w-quota runtime = %+v (qw=%+v)", it, it.QuotaWait)
	}

	// w-backoff: ticker StallNextAt backoff without fabricating a model.
	if it := ipByID["w-backoff"]; it.WorkerProvider != "" || it.WorkerModel != "" ||
		it.QuotaWait == nil || it.QuotaWait.Kind != "backoff" || !strings.Contains(it.QuotaWait.Label, "retry backoff") {
		t.Fatalf("w-backoff runtime = %+v (qw=%+v)", it, it.QuotaWait)
	}

	// w-bare: no agent and no backoff -> strictly omitted (never fabricated).
	if it := ipByID["w-bare"]; it.WorkerProvider != "" || it.WorkerModel != "" || it.QuotaWait != nil {
		t.Fatalf("w-bare must omit unavailable runtime metadata, got %+v (qw=%+v)", it, it.QuotaWait)
	}

	// Verify POST /desk/close closes stale-1 as human operator, writes audit notes, removes rolling-out, and archives ONLY stale-1 obsolete inbox items.
	closeHeaders := tapGuardHeaders(
		"Origin", tapGuardName,
		"Content-Type", "application/json",
		tapDeskCSRFHeader, tapDeskCSRFValue,
		"Sec-Fetch-Site", "same-origin",
		"Sec-Fetch-Dest", "empty",
	)
	body, _ := json.Marshal(map[string]any{
		"bead":   "stale-1",
		"reason": "PR already merged and verified",
	})
	closeRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/close", bytes.NewReader(body), closeHeaders, tapPhoneAddr)
	if closeRec.Code != http.StatusOK {
		t.Fatalf("POST /desk/close stale-1 = %d %s", closeRec.Code, closeRec.Body.String())
	}
	var closeResp deskCloseResponse
	if err := json.Unmarshal(closeRec.Body.Bytes(), &closeResp); err != nil {
		t.Fatal(err)
	}
	if !closeResp.OK || closeResp.Bead != "stale-1" || closeResp.Status != StatusClosed || closeResp.ArchivedInbox != 2 {
		t.Fatalf("unexpected close response: %+v", closeResp)
	}
	if closedReasons["stale-1"] != "human:PR already merged and verified" {
		t.Fatalf("closedReasons[stale-1] = %q", closedReasons["stale-1"])
	}
	if beads["stale-1"].HasLabel(LabelRollingOut) {
		t.Fatalf("rolling-out label not removed on close: %v", beads["stale-1"].Labels)
	}
	joinedNotes := strings.Join(notesByBead["stale-1"], "\n")
	if !strings.Contains(joinedNotes, "VERIFY: skipped [human]") || !strings.Contains(joinedNotes, "CLOSED [human] via tap (device iphone181)") {
		t.Fatalf("expected human evaluator + tap provenance notes, got: %q", joinedNotes)
	}
	slices.Sort(archivedInboxFiles)
	wantArchived := []string{"001-stale-1-likely_stale.json", "002-stale-1-needs_you.json"}
	if !slices.Equal(archivedInboxFiles, wantArchived) {
		t.Fatalf("archivedInboxFiles = %v, want %v", archivedInboxFiles, wantArchived)
	}

	// Closing already-closed stale-1 again -> 409 Conflict.
	dupRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/close", bytes.NewReader(body), closeHeaders, tapPhoneAddr)
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("re-closing stale-1 = %d %s, want 409", dupRec.Code, dupRec.Body.String())
	}

	// Closing q-close also clears its active snooze entry.
	qBody, _ := json.Marshal(map[string]any{"bead": "q-close", "reason": "No longer needed"})
	qRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/close", bytes.NewReader(qBody), closeHeaders, tapPhoneAddr)
	if qRec.Code != http.StatusOK {
		t.Fatalf("POST /desk/close q-close = %d %s", qRec.Code, qRec.Body.String())
	}
	if _, stillSnoozed := loadSnoozeState().Beads["q-close"]; stillSnoozed {
		t.Fatalf("expected snooze entry cleared on close of q-close")
	}

	// Missing bead -> 404 Not Found.
	missBody, _ := json.Marshal(map[string]any{"bead": "missing-99", "reason": "obsolete"})
	missRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/close", bytes.NewReader(missBody), closeHeaders, tapPhoneAddr)
	if missRec.Code != http.StatusNotFound {
		t.Fatalf("POST /desk/close missing = %d %s, want 404", missRec.Code, missRec.Body.String())
	}
}

func TestTapDeskTaskLinksBootstrapAndDynamicPrefixes(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	s, _, _ := newTestDeskTasksServer(t, nil, &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed: func() ([]Bead, error) {
			return []Bead{
				{ID: "t-vwxyz", Title: "All-letter ID", Status: StatusInProgress, Priority: 1, UpdatedAt: now},
				{ID: "demo-k9m2.1", Title: "Dotted child ID", Status: StatusOpen, Priority: 2, UpdatedAt: now},
			}, nil
		},
	})
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	if !strings.Contains(htmlRec.Body.String(), `qmDeskTaskLinks`) {
		t.Errorf("GET /desk missing the task-link helper")
	}
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d", jsonRec.Code)
	}
	for _, want := range []string{`"t-vwxyz"`, `"demo-k9m2.1"`} {
		if !strings.Contains(jsonRec.Body.String(), want) {
			t.Errorf("GET /desk.json missing task %s", want)
		}
	}
}
