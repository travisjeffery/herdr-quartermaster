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
	html := htmlRec.Body.String() + activityTestHTML(t, s, "goals")
	for _, want := range []string{
		"Background desk daemon is offline (opt-in)",
		"task-offline-q",
		"Approve staging toggle",
		"task-offline-w",
		"Build feature",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("offline /desk HTML missing %q", want)
		}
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

func TestTapDeskUnifiedUIResponsivePWADelegationsAndFleet(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Now().UTC().Truncate(time.Second)

	// Seed active, parked, and recent terminal delegations.
	dActive, err := CreateDelegation(DelegationRequest{Goal: "Ship canary metrics", Bead: "task-work", CreatedBy: "operator"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TransitionDelegation(dActive.ID, DelegationRunning, "Started metrics rollout", "coordinator", now); err != nil {
		t.Fatal(err)
	}
	dParked, err := CreateDelegation(DelegationRequest{Goal: "Wait on DNS cutover window", Bead: "task-park", CreatedBy: "operator"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TransitionDelegation(dParked.ID, DelegationParked, "Waiting for maintenance window", "coordinator", now); err != nil {
		t.Fatal(err)
	}
	dDone, err := CreateDelegation(DelegationRequest{Goal: "Verify backups", Bead: "task-done", CreatedBy: "operator"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(dDone.ID, DelegationReply{State: DelegationDone, Summary: "Backup check passed", By: "coordinator"}, now, nil); err != nil {
		t.Fatal(err)
	}

	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	beads := []Bead{
		{ID: "task-work", Status: StatusInProgress, Title: "Working worker thread"},
		{ID: "task-fail", Status: StatusInProgress, Title: "Failing checks PR"},
		{ID: "task-blk", Status: StatusBlocked, Title: "Externally blocked task"},
	}
	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active: func() ([]Bead, error) { return beads, nil },
		agents: func() ([]Agent, error) {
			return []Agent{
				{Name: "task-work", Kind: "pi", Status: "working", PaneID: "w1:p1"},
				{Name: "task-fail", Kind: "pi", Status: "idle", PaneID: "w2:p1"},
			}, nil
		},
		loadState: func() TickerState {
			return TickerState{
				PRs: map[string]PR{
					"task-fail": {
						Number: 77,
						Title:  "Fix parser",
						URL:    "https://github.com/example/repo/pull/77",
						State:  "OPEN",
						Checks: []Check{{Name: "unit", Status: "COMPLETED", Conclusion: "FAILURE"}},
					},
				},
			}
		},
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: ListDelegations,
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

	// 1. PWA manifest and icon (primary /desk/* and legacy /inbox/* aliases).
	for _, manPath := range []string{"/desk/manifest.webmanifest", "/inbox/manifest.webmanifest"} {
		manRec := doDeskReq(s, http.MethodGet, tapGuardName+manPath, nil, nil, tapPhoneAddr)
		if manRec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", manPath, manRec.Code)
		}
		var manifest struct {
			Name     string `json:"name"`
			StartURL string `json:"start_url"`
			Scope    string `json:"scope"`
			Display  string `json:"display"`
			Icons    []struct {
				Src string `json:"src"`
			} `json:"icons"`
		}
		if err := json.Unmarshal(manRec.Body.Bytes(), &manifest); err != nil {
			t.Fatalf("invalid manifest JSON at %s: %v", manPath, err)
		}
		if manifest.StartURL != "/desk" || manifest.Scope != "/desk" || manifest.Display != "standalone" || len(manifest.Icons) == 0 || manifest.Icons[0].Src != "/desk/icon.svg" {
			t.Fatalf("unexpected manifest at %s: %+v", manPath, manifest)
		}
	}

	for _, iconPath := range []string{"/desk/icon.svg", "/inbox/icon.svg"} {
		iconRec := doDeskReq(s, http.MethodGet, tapGuardName+iconPath, nil, nil, tapPhoneAddr)
		if iconRec.Code != http.StatusOK || !strings.Contains(iconRec.Body.String(), "<svg") {
			t.Fatalf("GET %s = %d %q", iconPath, iconRec.Code, iconRec.Body.String())
		}
	}

	// 2. Unified /desk.json delegations & fleet visibility.
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, tapPhoneAddr)
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.FleetCounts.ActiveDelegations != 1 || snap.FleetCounts.ParkedDelegations != 1 || snap.FleetCounts.RecentDelegations != 1 {
		t.Fatalf("delegation counts = %+v", snap.FleetCounts)
	}
	if snap.FleetCounts.TotalThreads != 3 || snap.FleetCounts.Working != 1 || snap.FleetCounts.Failing != 1 || snap.FleetCounts.Blocked != 1 {
		t.Fatalf("fleet counts = %+v", snap.FleetCounts)
	}

	// 3. Unified /desk HTML responsive layout, PWA tags, desk chat controls, delegations, and fleet.
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	html := htmlRec.Body.String() + activityTestHTML(t, s, "goals") + activityTestHTML(t, s, "delegations")
	for _, want := range []string{
		`viewport-fit=cover`,
		`rel="manifest" href="/desk/manifest.webmanifest"`,
		`href="/desk/icon.svg"`,
		`<title>Quartermaster Desk</title>`,
		`<h1>Quartermaster Desk</h1>`,
		`href="/desk">Refresh</a>`,
		`href="/desk.json">JSON</a>`,
		`apple-mobile-web-app-capable`,
		`data-tab-target="desk"`,
		`data-tab-target="inbox"`,
		`href="/desk?scope=attention#activity"`,
		`data-layout-mode="split"`,
		`id="desk-panel"`,
		`id="desk-format-md-btn"`,
		`id="desk-format-raw-btn"`,
		`data-desk-format="markdown"`,
		`data-desk-format="raw"`,
		`id="desk-activity-all-btn"`,
		`id="desk-activity-responses-btn"`,
		`data-desk-activity="all"`,
		`data-desk-activity="responses"`,
		`aria-label="Assistant activity visibility"`,
		`id="desk-follow-btn"`,
		`data-desk-follow="on"`,
		`data-desk-follow-state="following"`,
		`id="desk-rotate-btn"`,
		`id="desk-composer"`,
		`id="desk-input"`,
		`id="desk-timeline"`,
		`id="delegations-pending"`,
		"Ship canary metrics",
		"Wait on DNS cutover window",
		"Verify backups",
		"Backup check passed",
		"Working worker thread",
		"Failing checks PR",
		"PR #77",
		"Externally blocked task",
		"qm_desk_draft_v1",
		"qm_desk_markdown_v1",
		"qm_desk_activity_mode_v1",
		"qm_desk_follow_scroll_v1",
		"qm_desk_keybind_mode_v1",
		"qm_desk_filter_v1_",
		"qmDeskMarkdown",
		"qmDeskScrollFollow",
		"qmDeskKeybinds",
		"qmDeskFilters",
		"Last-Event-ID",
		"reset_required",
		"/desk/messages",
		"/desk/rotate",
		"/desk/ack",
		"/desk/reconcile",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("GET /desk HTML missing %q", want)
		}
	}

	if strings.Contains(html, `id="desk-handoff-strip"`) {
		t.Errorf("GET /desk HTML must not render removed #desk-handoff-strip inside .desk-panel")
	}

	// Structurally verify the Desk Chat header actions include both segmented controls
	// (Markdown/Raw and All/Responses) with accessible group & aria-pressed attributes.
	deskSec := parseHTMLSectionByMarker(t, html, `<section id="desk"`)
	headActions := deskSec.findByClass("desk-head-actions")
	if len(headActions) != 1 {
		t.Fatalf("expected 1 .desk-head-actions inside #desk, got %d", len(headActions))
	}
	segs := headActions[0].findByClass("desk-seg")
	if len(segs) != 2 {
		t.Fatalf("expected 2 .desk-seg groups in .desk-head-actions, got %d", len(segs))
	}
	if segs[0].Attrs["role"] != "group" || segs[0].Attrs["aria-label"] != "Assistant message format" {
		t.Errorf("first .desk-seg attrs = %+v", segs[0].Attrs)
	}
	actSeg := segs[1]
	if actSeg.Attrs["role"] != "group" || actSeg.Attrs["aria-label"] != "Assistant activity visibility" {
		t.Errorf("activity .desk-seg attrs = %+v", actSeg.Attrs)
	}
	actBtns := actSeg.findByClass("desk-seg-btn")
	if len(actBtns) != 2 {
		t.Fatalf("expected 2 buttons in activity toggle group, got %d", len(actBtns))
	}
	respBtn, allBtn := actBtns[0], actBtns[1]
	if respBtn.Tag != "button" || respBtn.Attrs["type"] != "button" || respBtn.Attrs["id"] != "desk-activity-responses-btn" ||
		respBtn.Attrs["data-desk-activity"] != "responses" || respBtn.Attrs["aria-pressed"] != "true" || !respBtn.hasClass("active") ||
		strings.TrimSpace(respBtn.fullText()) != "Responses" {
		t.Errorf("unexpected Responses toggle button: tag=%q classes=%v attrs=%+v text=%q", respBtn.Tag, respBtn.Classes, respBtn.Attrs, respBtn.fullText())
	}
	if allBtn.Tag != "button" || allBtn.Attrs["type"] != "button" || allBtn.Attrs["id"] != "desk-activity-all-btn" ||
		allBtn.Attrs["data-desk-activity"] != "all" || allBtn.Attrs["aria-pressed"] != "false" || allBtn.hasClass("active") ||
		strings.TrimSpace(allBtn.fullText()) != "All" {
		t.Errorf("unexpected All toggle button: tag=%q classes=%v attrs=%+v text=%q", allBtn.Tag, allBtn.Classes, allBtn.Attrs, allBtn.fullText())
	}
	followBtns := headActions[0].findByClass("desk-toggle-btn")
	if len(followBtns) != 1 {
		t.Fatalf("expected 1 .desk-toggle-btn (Follow toggle) in .desk-head-actions, got %d", len(followBtns))
	}
	followBtn := followBtns[0]
	if followBtn.Tag != "button" || followBtn.Attrs["type"] != "button" || followBtn.Attrs["id"] != "desk-follow-btn" ||
		followBtn.Attrs["data-desk-follow"] != "on" || followBtn.Attrs["data-desk-follow-state"] != "following" ||
		followBtn.Attrs["aria-pressed"] != "true" || !followBtn.hasClass("active") ||
		strings.TrimSpace(followBtn.fullText()) != "Follow" {
		t.Errorf("unexpected Follow toggle button: tag=%q classes=%v attrs=%+v text=%q", followBtn.Tag, followBtn.Classes, followBtn.Attrs, followBtn.fullText())
	}
}

func TestTapDeskClientJSRuntimeFlows(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	scriptPath := filepath.Join(t.TempDir(), "desk_runtime_test.mjs")
	harness := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const markdownJS = fs.readFileSync(process.argv[2], 'utf8');
const deskJS = fs.readFileSync(process.argv[3], 'utf8');

class MockText {
  constructor(text) {
    this.nodeType = 3;
    this.tagName = '#TEXT';
    this.textContent = String(text);
    this.children = [];
    this.attrs = {};
  }
}

class MockClassList {
  constructor(el) { this.el = el; this.set = new Set(); }
  add(...cs) { cs.forEach(c => this.set.add(c)); this.el._className = [...this.set].join(' '); }
  remove(...cs) { cs.forEach(c => this.set.delete(c)); this.el._className = [...this.set].join(' '); }
  toggle(c, force) {
    if (force === undefined) { this.set.has(c) ? this.set.delete(c) : this.set.add(c); }
    else if (force) this.set.add(c); else this.set.delete(c);
    this.el._className = [...this.set].join(' ');
  }
  contains(c) { return this.set.has(c); }
}

class MockEl {
  constructor(tag, id = '') {
    this.tagName = tag.toUpperCase();
    this.id = id;
    this.attrs = {};
    this.children = [];
    this.listeners = {};
    this.style = {};
    this._className = '';
    this.classList = new MockClassList(this);
    this.textContent = '';
    this.value = '';
    this.disabled = false;
    this.checked = false;
    this.open = false;
    this.scrollTop = 0;
    this.scrollHeight = 1000;
    this.clientHeight = 300;
  }
  set className(v) {
    this._className = v;
    this.classList.set = new Set(String(v).split(/\s+/).filter(Boolean));
  }
  get className() { return this._className; }
  get firstChild() { return this.children[0] || null; }
  get childNodes() { return this.children; }
  appendChild(c) { this.children.push(c); return c; }
  removeChild(c) {
    const i = this.children.indexOf(c);
    if (i >= 0) this.children.splice(i, 1);
    // Simulate real browser behavior: emptying a scroll container collapses scrollHeight and resets scrollTop to 0.
    if (this.children.length === 0) this.scrollTop = 0;
    return c;
  }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); }
  dispatch(ev, obj = {}) { (this.listeners[ev] || []).forEach(fn => fn({ preventDefault() {}, ...obj })); }
  focus() {}
}

class MockStorage {
  constructor() { this.map = new Map(); }
  getItem(k) { return this.map.has(k) ? this.map.get(k) : null; }
  setItem(k, v) { this.map.set(k, String(v)); }
  removeItem(k) { this.map.delete(k); }
}

function dumpText(node) {
  return [node.textContent, ...node.children.map(dumpText)].filter(Boolean).join('\n');
}

function findByTag(node, tag, out = []) {
  if (node.tagName === tag.toUpperCase()) out.push(node);
  for (const c of node.children || []) findByTag(c, tag, out);
  return out;
}

function findByClass(node, cls, out = []) {
  if (node.classList?.contains(cls)) out.push(node);
  for (const c of node.children || []) findByClass(c, cls, out);
  return out;
}

function makePushStream() {
  const queue = [];
  let waiter = null;
  let closed = false;
  const enc = new TextEncoder();
  return {
    push(chunk) {
      const bytes = enc.encode(chunk);
      if (waiter) { const w = waiter; waiter = null; w({ done: false, value: bytes }); }
      else queue.push(bytes);
    },
    close() {
      closed = true;
      if (waiter) { const w = waiter; waiter = null; w({ done: true, value: undefined }); }
    },
    body: {
      getReader() {
        return {
          read() {
            if (queue.length > 0) return Promise.resolve({ done: false, value: queue.shift() });
            if (closed) return Promise.resolve({ done: true, value: undefined });
            return new Promise((res) => { waiter = res; });
          }
        };
      }
    }
  };
}

function sseFrame(ev) {
  return 'id: ' + ev.stream_id + ':' + ev.seq + '\nevent: ' + ev.kind + '\ndata: ' + JSON.stringify(ev) + '\n\n';
}

const flush = () => new Promise((r) => setTimeout(r, 20));

const byId = new Map();
const make = (tag, id) => { const e = new MockEl(tag, id); byId.set(id, e); return e; };

const shell = make('main', 'qm-shell');
shell.setAttribute('data-default-tab', 'inbox');
make('span', 'qm-desk-dot');
make('a', 'qm-desk-pill');
make('span', 'qm-desk-pill-state');
make('div', 'desk-panel');
const statusTag = make('span', 'desk-status-tag');
const sessionTag = make('span', 'desk-session-tag');
const formatMdBtn = make('button', 'desk-format-md-btn');
const formatRawBtn = make('button', 'desk-format-raw-btn');
const activityResponsesBtn = make('button', 'desk-activity-responses-btn');
const activityAllBtn = make('button', 'desk-activity-all-btn');
const rotateBtn = make('button', 'desk-rotate-btn');
make('button', 'desk-reconnect-btn');
make('div', 'desk-banners');
const delegationsPending = make('div', 'delegations-pending');
const timeline = make('div', 'desk-timeline');
const jumpBtn = make('button', 'desk-jump-latest');
const form = make('form', 'desk-composer');
const input = make('textarea', 'desk-input');
make('button', 'desk-send-btn');
make('span', 'desk-composer-status');
make('span', 'desk-draft-meta');
make('input', 'qm-autorefresh');

const sidebarAckBtn = new MockEl('button');
sidebarAckBtn.setAttribute('data-desk-ack', 'dlg-sidebar-1');
sidebarAckBtn.textContent = 'Ack result';

const localStorage = new MockStorage();
const sessionStorage = new MockStorage();
localStorage.setItem('qm_desk_draft_v1', JSON.stringify({ text: 'keep my draft', pendingInputId: '', pendingText: '' }));

const liveStream = makePushStream();
let deferredSubmitResolve = null;
let lastSubmittedBody = null;

const mockFetch = async (url, opts = {}) => {
  if (url.startsWith('/desk/snapshot')) {
    // Snapshot with historical crashed turn (no turn_end), stale session_id, historical handoff_refs,
    // and authoritative live idle status with fresh session_id and empty live handoff_refs.
    return {
      status: 200, ok: true,
      async text() {
        return JSON.stringify({
          ok: true,
          snapshot: {
            stream_id: 'dstream-1',
            base_seq: 1,
            last_seq: 4,
            cursor: 'dstream-1:4',
            status: { alive: true, phase: 'idle', busy: false, session_id: 'ses-fresh-2' },
            events: [
              { seq: 1, stream_id: 'dstream-1', session_id: 'ses-stale-1', kind: 'input_admitted', input_id: 'constructor', text: 'crashed prompt', input_state: 'admitted' },
              { seq: 2, stream_id: 'dstream-1', session_id: 'ses-stale-1', kind: 'turn_start', turn_id: 't-crash', input_id: 'constructor' },
              { seq: 3, stream_id: 'dstream-1', session_id: 'ses-stale-1', kind: 'assistant_text_delta', turn_id: 't-crash', delta: 'partial before crash' },
              { seq: 4, stream_id: 'dstream-1', session_id: 'ses-stale-1', kind: 'handoff_refs', refs: [{ kind: 'delegation_done', id: 'dlg-old-acked' }] }
            ],
            inputs: [
              { input_id: 'constructor', text: 'crashed prompt', state: 'uncertain', session_confirmed: true, error: 'pi exited' }
            ],
            uncertain_inputs: [
              { input_id: 'constructor', text: 'crashed prompt', state: 'uncertain', session_confirmed: true, error: 'pi exited' }
            ],
            handoff_refs: []
          }
        });
      }
    };
  }
  if (url.startsWith('/desk/events')) {
    return { status: 200, ok: true, body: liveStream.body };
  }
  if (url === '/desk/messages') {
    lastSubmittedBody = JSON.parse(opts.body);
    return new Promise((resolve) => {
      deferredSubmitResolve = resolve;
    });
  }
  if (url === '/desk/rotate') {
    return {
      status: 200, ok: true,
      async text() {
        return JSON.stringify({ ok: true, status: { alive: true, phase: 'rotating', session_id: 'ses-fresh-2' } });
      }
    };
  }
  throw new Error('unexpected fetch: ' + url);
};

const document = {
  visibilityState: 'visible',
  activeElement: null,
  body: new MockEl('body'),
  getElementById: (id) => byId.get(id) || null,
  querySelectorAll: (sel) => (sel === '[data-desk-ack]' ? [sidebarAckBtn] : []),
  createElement: (tag) => new MockEl(tag),
  createTextNode: (text) => new MockText(text),
  addEventListener: () => {},
};
const windowObj = {
  localStorage,
  sessionStorage,
  crypto: globalThis.crypto,
  location: { hash: '', reload() {} },
  addEventListener: () => {},
};

const ctx = vm.createContext({
  window: windowObj,
  document,
  navigator: {},
  fetch: mockFetch,
  AbortController,
  TextDecoder,
  setTimeout,
  clearTimeout,
  setInterval: () => 1,
  clearInterval: () => {},
  Date, Math, JSON, Number, String, Array, Object, Boolean, Uint8Array, RegExp, URL, parseInt, encodeURIComponent,
});
vm.runInContext(markdownJS, ctx);
vm.runInContext(deskJS, ctx);
await flush();

// --- Assert Markdown toggle defaults ON & Responses-only activity mode defaults ON ---
assert.equal(formatMdBtn.getAttribute('aria-pressed'), 'true', 'Markdown toggle must default ON');
assert.equal(formatRawBtn.getAttribute('aria-pressed'), 'false', 'Raw button must default off');
assert.equal(timeline.getAttribute('data-format-mode'), 'markdown', 'timeline format mode must default to markdown');
assert.equal(activityResponsesBtn.getAttribute('aria-pressed'), 'true', 'Responses-only toggle must default ON');
assert.equal(activityAllBtn.getAttribute('aria-pressed'), 'false', 'All activity button must default off');
assert.equal(timeline.getAttribute('data-activity-mode'), 'responses', 'timeline activity mode must default to responses');

// --- Assert Finding 2 (applySnapshot authority) + prototype-safe map keys ---
assert.equal(input.value, 'keep my draft', 'draft must survive snapshot load');
assert.equal(statusTag.textContent, 'Uncertain (1)', 'authoritative idle+uncertain status must not be clobbered by historical turn_start');
assert.equal(sessionTag.textContent, 'session ses-fresh-2', 'authoritative session_id must not be clobbered by historical events');
assert.equal(rotateBtn.disabled, false, 'New context must remain enabled when snap.status is idle');
assert.equal(delegationsPending.classList.contains('hidden'), true, 'historical handoff_refs must not clobber empty live snap.handoff_refs');
const snapText = dumpText(timeline);
assert.ok(snapText.includes('partial before crash'), 'crashed turn partial text preserved');
assert.ok(!snapText.includes('\nstreaming\n') && !snapText.endsWith('\nstreaming'), 'crashed turn must not stay stuck streaming after idle snapshot');

// --- Assert Finding 1 (multi-message tool-calling turn sharing one turn_id) ---
liveStream.push(': connected\n\n');
liveStream.push(sseFrame({ seq: 5, stream_id: 'dstream-1', kind: 'turn_start', turn_id: 't-tool', input_id: 'inp-tool' }));
liveStream.push(sseFrame({ seq: 6, stream_id: 'dstream-1', kind: 'assistant_text_delta', turn_id: 't-tool', delta: 'Checking logs...' }));
liveStream.push(sseFrame({ seq: 7, stream_id: 'dstream-1', kind: 'assistant_message', turn_id: 't-tool', text: 'Checking logs...' }));
await flush();
assert.ok(dumpText(timeline).includes('streaming'), 'pre-tool assistant_message must NOT clear turn streaming indicator before turn_end');
assert.equal(rotateBtn.disabled, true, 'rotate must stay disabled during tool turn');

liveStream.push(sseFrame({ seq: 8, stream_id: 'dstream-1', kind: 'tool_start', turn_id: 't-tool', tool_call_id: 'call-1', tool_name: 'bash', tool_summary: 'ls' }));
liveStream.push(sseFrame({ seq: 9, stream_id: 'dstream-1', kind: 'tool_end', turn_id: 't-tool', tool_call_id: 'call-1', tool_name: 'bash', tool_summary: 'ok' }));
liveStream.push(sseFrame({ seq: 10, stream_id: 'dstream-1', kind: 'assistant_text_delta', turn_id: 't-tool', delta: 'Found ' }));
await flush();
const midToolResponsesText = dumpText(timeline);
assert.ok(midToolResponsesText.includes('Checking logs...'), 'preamble text preserved in Responses-only default');
assert.ok(!midToolResponsesText.includes('bash (done)'), 'tool chip hidden by default in Responses-only mode');
assert.ok(midToolResponsesText.includes('Found '), 'post-tool assistant_text_delta streams live in Responses-only mode');

// Opt in to All activity mode: retained tool chip renders immediately in chronological order without reconnecting.
activityAllBtn.dispatch('click');
assert.equal(localStorage.getItem('qm_desk_activity_mode_v1'), 'all', 'All preference persisted');
assert.equal(timeline.getAttribute('data-activity-mode'), 'all');
const midToolText = dumpText(timeline);
assert.ok(midToolText.includes('Checking logs...'), 'preamble text preserved after tool call');
assert.ok(midToolText.includes('bash (done)'), 'tool chip restored when opting into All mode');
assert.ok(midToolText.includes('Found '), 'post-tool assistant_text_delta MUST stream live instead of being dropped');
assert.ok(midToolText.indexOf('Checking logs...') < midToolText.indexOf('bash (done)'), 'preamble before tool');
assert.ok(midToolText.indexOf('bash (done)') < midToolText.indexOf('Found '), 'tool before post-tool answer');

// --- Assert Finding 3 (scrollback preservation when scrolled up during streaming) ---
timeline.scrollTop = 180;
timeline.dispatch('scroll');
liveStream.push(sseFrame({ seq: 11, stream_id: 'dstream-1', kind: 'assistant_text_delta', turn_id: 't-tool', delta: 'the fix.' }));
await flush();
assert.equal(timeline.scrollTop, 180, 'scrollTop must be preserved when scrolled up during streaming');
assert.equal(jumpBtn.classList.contains('hidden'), false, 'jump-to-latest button must stay visible when scrolled up');

liveStream.push(sseFrame({ seq: 12, stream_id: 'dstream-1', kind: 'assistant_message', turn_id: 't-tool', text: 'Found the fix.' }));
liveStream.push(sseFrame({ seq: 13, stream_id: 'dstream-1', kind: 'turn_end', turn_id: 't-tool', input_id: 'inp-tool' }));
await flush();
const finalToolText = dumpText(timeline);
assert.ok(finalToolText.includes('Checking logs...') && finalToolText.includes('Found the fix.'), 'both preamble and final answer preserved after turn_end');
assert.equal(rotateBtn.disabled, false, 'rotate re-enables after turn_end');

// --- Assert Finding 2b (live rejected/inline-completed input_state clears busy/phase) ---
liveStream.push(sseFrame({ seq: 14, stream_id: 'dstream-1', kind: 'input_admitted', input_id: 'inp-rej', text: 'bad', input_state: 'admitted' }));
liveStream.push(sseFrame({ seq: 15, stream_id: 'dstream-1', kind: 'input_state', input_id: 'inp-rej', input_state: 'inflight' }));
await flush();
assert.equal(rotateBtn.disabled, true, 'busy on inflight disables rotate');
liveStream.push(sseFrame({ seq: 16, stream_id: 'dstream-1', kind: 'input_state', input_id: 'inp-rej', input_state: 'rejected', error: true, notice: 'provider rejected' }));
await flush();
assert.equal(rotateBtn.disabled, false, 'rejected input_state must clear busy and re-enable rotate');

// --- Assert Finding 4 (SSE input_state ahead of HTTP POST 202 must never regress state) ---
input.value = 'fast command';
form.dispatch('submit');
await flush();
assert.ok(lastSubmittedBody && lastSubmittedBody.input_id, 'POST submit fired');
const fastId = lastSubmittedBody.input_id;
liveStream.push(sseFrame({ seq: 17, stream_id: 'dstream-1', kind: 'input_admitted', input_id: fastId, text: 'fast command', input_state: 'admitted' }));
liveStream.push(sseFrame({ seq: 18, stream_id: 'dstream-1', kind: 'input_state', input_id: fastId, input_state: 'inflight' }));
liveStream.push(sseFrame({ seq: 19, stream_id: 'dstream-1', kind: 'input_state', input_id: fastId, input_state: 'completed' }));
await flush();
// Now resolve HTTP 202 with stale admission state 'admitted'.
deferredSubmitResolve({
  status: 202, ok: true,
  async text() {
    return JSON.stringify({ ok: true, deduped: false, input: { input_id: fastId, text: 'fast command', state: 'admitted' } });
  }
});
await flush();
const fastBubbleText = dumpText(timeline.children[timeline.children.length - 1]);
assert.ok(fastBubbleText.includes('done'), 'HTTP 202 admitted must not regress completed input bubble back to admitted: ' + fastBubbleText);
assert.ok(!fastBubbleText.includes('admitted'), 'HTTP 202 regressed bubble to admitted: ' + fastBubbleText);
assert.equal(rotateBtn.disabled, false, 'inline completed input must leave daemon idle');

// --- Assert non-blocking rotate phase & cross-device sidebar ack ---
rotateBtn.dispatch('click');
await flush();
assert.equal(rotateBtn.disabled, true, 'rotate button must stay disabled while status.phase === rotating');
liveStream.push(sseFrame({ seq: 20, stream_id: 'dstream-1', kind: 'session_rotated', old_session_id: 'ses-fresh-2', new_session_id: 'ses-fresh-3', reason: 'web_ui' }));
await flush();
assert.equal(rotateBtn.disabled, false, 'rotate button re-enables after session_rotated');
assert.equal(sessionTag.textContent, 'session ses-fresh-3');

liveStream.push(sseFrame({ seq: 21, stream_id: 'dstream-1', kind: 'desk_ack', ack_ids: ['dlg-sidebar-1'] }));
await flush();
assert.equal(sidebarAckBtn.textContent, 'Acked', 'cross-device desk_ack updates sidebar Ack button');
assert.equal(sidebarAckBtn.disabled, true);

// --- Assert Markdown rendering, XSS rejection, and Raw toggle state preservation ---
input.value = 'unsent draft stays intact';
input.dispatch('input');
const mdTurnStart = '## Report\n\nCheck **bold**, \x60inline_code\x60, foo_bar_baz, [Docs](https://example.com/docs), [Bad](javascript:alert(1)), <script>alert(1)</script>\n\n\x60\x60\x60go\nfmt.Println("hi")';
liveStream.push(sseFrame({ seq: 22, stream_id: 'dstream-1', kind: 'turn_start', turn_id: 't-md', input_id: 'inp-md' }));
liveStream.push(sseFrame({ seq: 23, stream_id: 'dstream-1', kind: 'assistant_thinking_delta', turn_id: 't-md', delta: 'inspecting markdown toggle' }));
liveStream.push(sseFrame({ seq: 24, stream_id: 'dstream-1', kind: 'assistant_text_delta', turn_id: 't-md', delta: mdTurnStart }));
await flush();

const thinkingNodes = findByTag(timeline, 'details');
assert.equal(thinkingNodes.length, 1, 'thinking disclosure rendered');
thinkingNodes[0].open = true;
thinkingNodes[0].dispatch('toggle');

timeline.scrollTop = 180;
timeline.dispatch('scroll');

const mdBubblesBefore = findByClass(timeline, 'md-body');
const mdBubble = mdBubblesBefore[mdBubblesBefore.length - 1];
assert.ok(mdBubble, 'assistant text rendered with md-body in Markdown mode');
assert.equal(findByTag(mdBubble, 'h2').length, 1, 'heading rendered');
assert.equal(findByTag(mdBubble, 'strong').length, 1, 'bold rendered');
assert.equal(findByTag(mdBubble, 'em').length, 0, 'foo_bar_baz must not trigger italics');
assert.equal(findByTag(mdBubble, 'pre').length, 1, 'streaming unclosed code fence rendered safely');
assert.equal(findByTag(mdBubble, 'script').length, 0, 'raw <script> must never become a script element');
const mdLinks = findByTag(mdBubble, 'a');
assert.equal(mdLinks.length, 1, 'only safe http/https link rendered');
assert.equal(mdLinks[0].getAttribute('href'), 'https://example.com/docs');
assert.equal(mdLinks[0].getAttribute('target'), '_blank');
assert.equal(mdLinks[0].getAttribute('rel'), 'noopener noreferrer');
assert.ok(dumpText(mdBubble).includes('<script>alert(1)</script>'), 'XSS tag preserved as escaped text');
assert.ok(dumpText(mdBubble).includes('[Bad](javascript:alert(1))'), 'rejected link rendered as plain text');

// Toggle to Raw: immediate re-render preserving draft, thinking open state, and scrollTop.
formatRawBtn.dispatch('click');
assert.equal(localStorage.getItem('qm_desk_markdown_v1'), 'raw', 'Raw preference persisted');
assert.equal(formatMdBtn.getAttribute('aria-pressed'), 'false');
assert.equal(formatRawBtn.getAttribute('aria-pressed'), 'true');
assert.equal(timeline.getAttribute('data-format-mode'), 'raw');
assert.equal(input.value, 'unsent draft stays intact', 'draft preserved across Markdown->Raw toggle');
assert.equal(findByTag(timeline, 'details')[0].open, true, 'thinking <details> open state preserved across toggle');
assert.equal(timeline.scrollTop, 180, 'scrollTop preserved across toggle');
assert.equal(findByClass(timeline, 'md-body').length, 0, 'no md-body bubbles remain in Raw mode');
const rawBubbles = findByClass(timeline, 'msg-raw');
const activeRawBubble = rawBubbles[rawBubbles.length - 1];
assert.ok(activeRawBubble.textContent.includes('## Report') && activeRawBubble.textContent.includes('**bold**'), 'Raw mode shows unformatted markdown text');
assert.equal(activeRawBubble.children.length, 0, 'Raw mode renders strictly plain text');

// New streaming delta while in Raw mode respects Raw mode and keeps thinking open.
liveStream.push(sseFrame({ seq: 25, stream_id: 'dstream-1', kind: 'assistant_text_delta', turn_id: 't-md', delta: '\n\x60\x60\x60\n\n- done' }));
await flush();
assert.equal(findByClass(timeline, 'md-body').length, 0, 'streaming delta in Raw mode must stay Raw');
assert.equal(findByTag(timeline, 'details')[0].open, true, 'thinking <details> open state survives streaming delta');
assert.ok(dumpText(timeline).includes('- done'), 'new streaming delta rendered in Raw mode');

// Toggle back to Markdown: immediate re-render of closed fence + list preserving state.
formatMdBtn.dispatch('click');
assert.equal(localStorage.getItem('qm_desk_markdown_v1'), 'markdown', 'Markdown preference persisted');
assert.equal(formatMdBtn.getAttribute('aria-pressed'), 'true');
assert.equal(formatRawBtn.getAttribute('aria-pressed'), 'false');
assert.equal(timeline.getAttribute('data-format-mode'), 'markdown');
assert.equal(input.value, 'unsent draft stays intact', 'draft preserved across Raw->Markdown toggle');
assert.equal(findByTag(timeline, 'details')[0].open, true, 'thinking <details> open state preserved across Raw->Markdown toggle');
assert.equal(timeline.scrollTop, 180, 'scrollTop preserved across Raw->Markdown toggle');
const mdBubblesAfter = findByClass(timeline, 'md-body');
const finalMdBubble = mdBubblesAfter[mdBubblesAfter.length - 1];
assert.equal(findByTag(finalMdBubble, 'ul').length, 1, 'streamed list rendered after switching back to Markdown');
assert.equal(findByClass(finalMdBubble, 'md-code-streaming').length, 0, 'closed fence clears streaming class');
assert.equal(findByTag(finalMdBubble, 'script').length, 0, 'still zero script elements after toggle');

// If toggling format shrinks the timeline during bubble re-render so no overflow remains, jumpBtn must hide.
timeline.scrollTop = 180;
timeline.dispatch('scroll');
assert.equal(jumpBtn.classList.contains('hidden'), false, 'jumpBtn visible while scrolled up with overflow');
const origRemove = finalMdBubble.removeChild.bind(finalMdBubble);
finalMdBubble.removeChild = (child) => {
  timeline.scrollHeight = 250;
  return origRemove(child);
};
formatRawBtn.dispatch('click');
assert.equal(timeline.scrollTop, 0, 'scrollTop clamps to 0 when timeline fits without overflow');
assert.equal(jumpBtn.classList.contains('hidden'), true, 'jumpBtn must hide when toggled timeline fits without overflow');
timeline.scrollHeight = 1000;
formatMdBtn.dispatch('click');

liveStream.close();

// --- Assert persisted Raw / All preferences & storage-failure safety on fresh boot ---
const runBootCheck = async (storageImpl, wantMode, wantActivity) => {
  const bootIds = new Map();
  const bMake = (tag, id) => { const e = new MockEl(tag, id); bootIds.set(id, e); return e; };
  bMake('main', 'qm-shell');
  bMake('div', 'desk-panel');
  const bMdBtn = bMake('button', 'desk-format-md-btn');
  const bRawBtn = bMake('button', 'desk-format-raw-btn');
  const bRespBtn = bMake('button', 'desk-activity-responses-btn');
  const bAllBtn = bMake('button', 'desk-activity-all-btn');
  const bTimeline = bMake('div', 'desk-timeline');
  const bDoc = {
    visibilityState: 'visible',
    activeElement: null,
    body: new MockEl('body'),
    getElementById: (id) => bootIds.get(id) || null,
    querySelectorAll: () => [],
    createElement: (tag) => new MockEl(tag),
    createTextNode: (text) => new MockText(text),
    addEventListener: () => {},
  };
  const bWin = {
    localStorage: storageImpl,
    sessionStorage: storageImpl,
    crypto: globalThis.crypto,
    location: { hash: '', reload() {} },
    addEventListener: () => {},
  };
  const bCtx = vm.createContext({
    window: bWin,
    document: bDoc,
    navigator: {},
    fetch: async () => ({ status: 200, ok: true, async text() { return JSON.stringify({ ok: true, snapshot: { status: { alive: false, phase: 'none' }, events: [{ seq: 1, kind: 'assistant_message', turn_id: 't-1', text: '**hello**' }] } }); } }),
    AbortController, TextDecoder,
    setTimeout: () => 1, clearTimeout: () => {}, setInterval: () => 1, clearInterval: () => {},
    Date, Math, JSON, Number, String, Array, Object, Boolean, Uint8Array, RegExp, URL, parseInt, encodeURIComponent,
  });
  vm.runInContext(markdownJS, bCtx);
  vm.runInContext(deskJS, bCtx);
  await flush();
  assert.equal(bTimeline.getAttribute('data-format-mode'), wantMode);
  assert.equal(bMdBtn.getAttribute('aria-pressed'), wantMode === 'markdown' ? 'true' : 'false');
  assert.equal(bRawBtn.getAttribute('aria-pressed'), wantMode === 'raw' ? 'true' : 'false');
  assert.equal(bTimeline.getAttribute('data-activity-mode'), wantActivity);
  assert.equal(bRespBtn.getAttribute('aria-pressed'), wantActivity === 'responses' ? 'true' : 'false');
  assert.equal(bAllBtn.getAttribute('aria-pressed'), wantActivity === 'all' ? 'true' : 'false');
  bRawBtn.dispatch('click');
  assert.equal(bTimeline.getAttribute('data-format-mode'), 'raw');
  bMdBtn.dispatch('click');
  assert.equal(bTimeline.getAttribute('data-format-mode'), 'markdown');
  bAllBtn.dispatch('click');
  assert.equal(bTimeline.getAttribute('data-activity-mode'), 'all');
  bRespBtn.dispatch('click');
  assert.equal(bTimeline.getAttribute('data-activity-mode'), 'responses');
};

const rawSavedStorage = new MockStorage();
rawSavedStorage.setItem('qm_desk_markdown_v1', 'raw');
rawSavedStorage.setItem('qm_desk_activity_mode_v1', 'all');
await runBootCheck(rawSavedStorage, 'raw', 'all');

const throwingStorage = {
  getItem() { throw new Error('storage disabled'); },
  setItem() { throw new Error('storage disabled'); },
  removeItem() { throw new Error('storage disabled'); },
};
await runBootCheck(throwingStorage, 'markdown', 'responses');

process.exit(0);
`
	if err := os.WriteFile(scriptPath, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodeBin, scriptPath, filepath.Join("web", "inbox", "markdown.js"), filepath.Join("web", "inbox", "desk.js"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("desk.js runtime harness failed: %v\n%s", err, string(out))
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

func TestTapDeskKeybindsUnitSuite(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", "keybinds_test.mjs"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/keybinds_test.mjs failed: %v\n%s", err, string(out))
	}
}

func TestTapDeskResponsesOnlyUnitSuite(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", "desk_responses_test.mjs"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/desk_responses_test.mjs failed: %v\n%s", err, string(out))
	}
}

func TestTapDeskFollowScrollUnitSuite(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", "desk_follow_test.mjs"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/desk_follow_test.mjs failed: %v\n%s", err, string(out))
	}
}

func TestTapDeskFiltersUnitSuite(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", "filters_test.mjs"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/filters_test.mjs failed: %v\n%s", err, string(out))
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

func TestTapDeskBacklogDecisionUnitSuite(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", "backlog_decision_test.mjs"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/backlog_decision_test.mjs failed: %v\n%s", err, string(out))
	}
}

func TestTapDeskSidebarUnitSuite(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", "sidebar_test.mjs"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/sidebar_test.mjs failed: %v\n%s", err, string(out))
	}
}

func TestTapDeskKeybindsRuntimeFlows(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	scriptPath := filepath.Join(t.TempDir(), "desk_keybinds_runtime_test.mjs")
	harness := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const markdownJS = fs.readFileSync(process.argv[2], 'utf8');
const keybindsJS = fs.readFileSync(process.argv[3], 'utf8');
const deskJS = fs.readFileSync(process.argv[4], 'utf8');

class MockText {
  constructor(text) {
    this.nodeType = 3;
    this.tagName = '#TEXT';
    this.textContent = String(text);
    this.children = [];
    this.attrs = {};
  }
}

class MockClassList {
  constructor(el) { this.el = el; this.set = new Set(); }
  add(...cs) { cs.forEach(c => this.set.add(c)); this.el._className = [...this.set].join(' '); }
  remove(...cs) { cs.forEach(c => this.set.delete(c)); this.el._className = [...this.set].join(' '); }
  toggle(c, force) {
    if (force === undefined) { this.set.has(c) ? this.set.delete(c) : this.set.add(c); }
    else if (force) this.set.add(c); else this.set.delete(c);
    this.el._className = [...this.set].join(' ');
  }
  contains(c) { return this.set.has(c); }
}

class MockEl {
  constructor(tag, id = '', byId = null) {
    this.tagName = tag.toUpperCase();
    this._id = id;
    this._byId = byId;
    if (id && byId) byId.set(id, this);
    this.parentNode = null;
    this.attrs = {};
    this.children = [];
    this.listeners = {};
    this.style = {};
    this._className = '';
    this.classList = new MockClassList(this);
    this.textContent = '';
    this.value = '';
    this.placeholder = '';
    this.selectionStart = 0;
    this.selectionEnd = 0;
    this.disabled = false;
    this.checked = false;
    this.open = false;
    this._scrollTop = 700;
    this.smoothLag = false;
    this.scrollToCalls = [];
    this.scrollHeight = 1000;
    this.clientHeight = 300;
    this.blurred = false;
  }
  get scrollTop() { return this._scrollTop; }
  set scrollTop(v) {
    // When smoothLag is enabled, simulate CSS scroll-behavior: smooth leaving scrollTop lagging synchronously.
    if (!this.smoothLag) this._scrollTop = v;
  }
  scrollTo(opts) {
    this.scrollToCalls.push(opts);
    if (opts && typeof opts.top === 'number') {
      if (opts.behavior === 'instant' || !this.smoothLag) {
        this._scrollTop = opts.top;
      }
    }
  }
  get id() { return this._id; }
  set id(v) {
    this._id = String(v || '');
    if (this._id && this._byId) this._byId.set(this._id, this);
  }
  set className(v) {
    this._className = v;
    this.classList.set = new Set(String(v).split(/\s+/).filter(Boolean));
  }
  get className() { return this._className; }
  get firstChild() { return this.children[0] || null; }
  get childNodes() { return this.children; }
  appendChild(c) {
    c.parentNode = this;
    this.children.push(c);
    return c;
  }
  insertBefore(c, ref) {
    c.parentNode = this;
    const idx = this.children.indexOf(ref);
    if (idx === -1) this.children.push(c);
    else this.children.splice(idx, 0, c);
    return c;
  }
  removeChild(c) {
    const i = this.children.indexOf(c);
    if (i >= 0) {
      this.children.splice(i, 1);
      c.parentNode = null;
    }
    return c;
  }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); }
  setSelectionRange(start, end) {
    this.selectionStart = start;
    this.selectionEnd = end;
  }
  focus() { this.blurred = false; }
  blur() { this.blurred = true; }
  dispatch(ev, obj = {}) {
    let prevented = false;
    const event = {
      preventDefault() { prevented = true; },
      ...obj,
    };
    (this.listeners[ev] || []).forEach(fn => fn(event));
    return { prevented };
  }
}

class MockStorage {
  constructor() { this.map = new Map(); }
  getItem(k) { return this.map.has(k) ? this.map.get(k) : null; }
  setItem(k, v) { this.map.set(k, String(v)); }
  removeItem(k) { this.map.delete(k); }
}

const flush = () => new Promise((r) => setTimeout(r, 25));

function bootEnv({ storage, initialDraft, failNextSubmit = false } = {}) {
  const byId = new Map();
  const mk = (tag, id = '', cls = '') => {
    const e = new MockEl(tag, id, byId);
    if (cls) e.className = cls;
    return e;
  };

  const shell = mk('main', 'qm-shell');
  shell.setAttribute('data-default-tab', 'desk');
  mk('span', 'qm-desk-dot');
  mk('a', 'qm-desk-pill');
  mk('span', 'qm-desk-pill-state');

  const panel = mk('div', 'desk-panel');
  const head = mk('div', '', 'desk-head');
  const headActions = mk('div', '', 'desk-head-actions');
  const formatSeg = mk('div', '', 'desk-seg');
  const formatMdBtn = mk('button', 'desk-format-md-btn', 'desk-seg-btn active');
  const formatRawBtn = mk('button', 'desk-format-raw-btn', 'desk-seg-btn');
  formatSeg.appendChild(formatMdBtn);
  formatSeg.appendChild(formatRawBtn);
  const rotateBtn = mk('button', 'desk-rotate-btn');
  const reconnectBtn = mk('button', 'desk-reconnect-btn');
  headActions.appendChild(formatSeg);
  headActions.appendChild(rotateBtn);
  headActions.appendChild(reconnectBtn);
  head.appendChild(headActions);
  panel.appendChild(head);

  mk('span', 'desk-status-tag');
  mk('span', 'desk-session-tag');
  mk('div', 'desk-banners');
  mk('div', 'delegations-pending');
  const timeline = mk('div', 'desk-timeline');
  const jumpBtn = mk('button', 'desk-jump-latest', 'btn btn-sm btn-primary jump-latest hidden');
  const form = mk('form', 'desk-composer', 'desk-composer');
  const input = mk('textarea', 'desk-input', 'composer-input');
  const sendBtn = mk('button', 'desk-send-btn');
  const composerStatus = mk('div', '', 'composer-status');
  const statusText = mk('span', 'desk-composer-status');
  const draftMeta = mk('span', 'desk-draft-meta');
  composerStatus.appendChild(statusText);
  composerStatus.appendChild(draftMeta);
  form.appendChild(input);
  form.appendChild(composerStatus);
  panel.appendChild(timeline);
  panel.appendChild(form);

  const localStorage = storage || new MockStorage();
  const sessionStorage = new MockStorage();
  if (initialDraft) {
    localStorage.setItem('qm_desk_draft_v1', JSON.stringify(initialDraft));
  }

  const submitted = [];
  let failSubmit = failNextSubmit;
  const mockFetch = async (url, opts = {}) => {
    if (url.startsWith('/desk/snapshot')) {
      return {
        status: 200,
        ok: true,
        async text() {
          return JSON.stringify({
            ok: true,
            snapshot: {
              stream_id: 'dstream-kb',
              last_seq: 1,
              cursor: 'dstream-kb:1',
              status: { alive: true, phase: 'idle', busy: false, session_id: 'sess-kb-1' },
              events: [{ seq: 1, stream_id: 'dstream-kb', kind: 'assistant_message', turn_id: 't-1', text: 'Ready **now**.' }],
              inputs: [],
              uncertain_inputs: [],
              handoff_refs: [],
            },
          });
        },
      };
    }
    if (url.startsWith('/desk/events')) {
      return {
        status: 200,
        ok: true,
        body: { getReader() { return { read() { return new Promise(() => {}); } }; } },
      };
    }
    if (url === '/desk/messages') {
      const body = JSON.parse(opts.body);
      submitted.push(body);
      if (failSubmit) {
        failSubmit = false;
        throw new Error('transient network drop');
      }
      return {
        status: 202,
        ok: true,
        async text() {
          return JSON.stringify({
            ok: true,
            input: { input_id: body.input_id, text: body.text, state: 'admitted', admitted_at: '2026-12-14T20:00:00Z' },
          });
        },
      };
    }
    if (url === '/desk/rotate') {
      return {
        status: 200,
        ok: true,
        async text() {
          return JSON.stringify({ ok: true, status: { alive: true, phase: 'idle', session_id: 'sess-kb-2' } });
        },
      };
    }
    return { status: 200, ok: true, async text() { return '{}'; } };
  };

  const doc = {
    visibilityState: 'visible',
    activeElement: input,
    body: mk('body'),
    getElementById: (id) => byId.get(id) || null,
    querySelectorAll: () => [],
    createElement: (tag) => new MockEl(tag, '', byId),
    createTextNode: (text) => new MockText(text),
    addEventListener: () => {},
  };
  const win = {
    localStorage,
    sessionStorage,
    crypto: globalThis.crypto,
    location: { hash: '', reload() {} },
    addEventListener: () => {},
  };
  const ctx = vm.createContext({
    window: win,
    document: doc,
    navigator: {},
    fetch: mockFetch,
    AbortController,
    TextDecoder,
    setTimeout,
    clearTimeout,
    setInterval: () => 1,
    clearInterval: () => {},
    Date,
    Math,
    JSON,
    Number,
    String,
    Array,
    Object,
    Boolean,
    Uint8Array,
    RegExp,
    Set,
    URL,
    parseInt,
    encodeURIComponent,
  });

  vm.runInContext(markdownJS, ctx);
  vm.runInContext(keybindsJS, ctx);
  vm.runInContext(deskJS, ctx);

  return {
    byId,
    panel,
    headActions,
    composerStatus,
    formatMdBtn,
    formatRawBtn,
    rotateBtn,
    timeline,
    jumpBtn,
    form,
    input,
    sendBtn,
    localStorage,
    submitted,
    setFailSubmit(v) { failSubmit = v; },
  };
}

// 1. Default Emacs mode mounts toolbar selector before rotateBtn (Emacs selected, Vim/Standard opt-in) and hides Vim badge.
const env = bootEnv({
  initialDraft: { text: 'alpha beta', pendingInputId: 'web-retry-1', pendingText: 'alpha beta' },
});
await flush();

const emacsBtn = env.byId.get('desk-keybind-emacs-btn');
const vimBtn = env.byId.get('desk-keybind-vim-btn');
const stdBtn = env.byId.get('desk-keybind-standard-btn');
const vimBadge = env.byId.get('desk-vim-badge');
const kbSeg = env.byId.get('desk-keybind-seg');
assert.ok(emacsBtn && vimBtn && stdBtn && vimBadge && kbSeg, 'keybind controls and Vim badge mounted');
assert.equal(env.headActions.children.indexOf(kbSeg), env.headActions.children.indexOf(env.rotateBtn) - 1, 'keybind selector sits before rotate button');
assert.equal(kbSeg.children[0], emacsBtn, 'Emacs is first/default button in toolbar selector');
assert.equal(env.composerStatus.children[0], vimBadge, 'Vim badge sits at start of composer-status');
assert.equal(emacsBtn.getAttribute('aria-pressed'), 'true', 'Emacs active by default');
assert.equal(vimBtn.getAttribute('aria-pressed'), 'false', 'Vim opt-in by default');
assert.equal(stdBtn.getAttribute('aria-pressed'), 'false', 'Standard opt-in by default');
assert.equal(env.panel.getAttribute('data-keybind-mode'), 'emacs');
assert.equal(vimBadge.classList.contains('hidden'), true);

// 2. Default Emacs mode works immediately without clicking toggle: cursor-only motion preserves pendingInputId, edit invalidates pendingInputId.
env.input.setSelectionRange(10, 10);
const ctrlARes = env.input.dispatch('keydown', { key: 'a', ctrlKey: true });
assert.equal(ctrlARes.prevented, true);
assert.equal(env.input.selectionStart, 0);
let savedDraft = JSON.parse(env.localStorage.getItem('qm_desk_draft_v1'));
assert.equal(savedDraft.pendingInputId, 'web-retry-1', 'cursor-only motion preserves pendingInputId');

// Alt-F + Ctrl-K performs partial edit, persists remaining draft, and clears stale pendingInputId.
env.input.dispatch('keydown', { key: 'f', altKey: true });
assert.equal(env.input.selectionStart, 5);
env.input.dispatch('keydown', { key: 'k', ctrlKey: true });
assert.equal(env.input.value, 'alpha');
savedDraft = JSON.parse(env.localStorage.getItem('qm_desk_draft_v1'));
assert.equal(savedDraft.text, 'alpha');
assert.equal(savedDraft.pendingInputId, '', 'Emacs edit clears stale pendingInputId');
// Ctrl-Y yanks killed text back cleanly.
env.input.dispatch('keydown', { key: 'y', ctrlKey: true });
assert.equal(env.input.value, 'alpha beta');
// Full-line kill removes empty draft key cleanly; yank restores it.
env.input.dispatch('keydown', { key: 'a', ctrlKey: true });
env.input.dispatch('keydown', { key: 'k', ctrlKey: true });
assert.equal(env.input.value, '');
assert.equal(env.localStorage.getItem('qm_desk_draft_v1'), null);
env.input.dispatch('keydown', { key: 'y', ctrlKey: true });
assert.equal(env.input.value, 'alpha beta');

// Opt-in Standard mode persists preference and stops intercepting Ctrl-A.
stdBtn.dispatch('click');
assert.equal(env.localStorage.getItem('qm_desk_keybind_mode_v1'), 'standard');
assert.equal(stdBtn.getAttribute('aria-pressed'), 'true');
assert.equal(emacsBtn.getAttribute('aria-pressed'), 'false');
assert.equal(env.input.dispatch('keydown', { key: 'a', ctrlKey: true }).prevented, false);

// 3. Opt-in Vim mode: INSERT -> NORMAL via Esc without blurring, pending badge, edits, undo, timeline scroll.
vimBtn.dispatch('click');
assert.equal(env.localStorage.getItem('qm_desk_keybind_mode_v1'), 'vim');
assert.equal(vimBadge.classList.contains('hidden'), false);
assert.equal(vimBadge.textContent, 'INSERT');
assert.equal(env.input.classList.contains('vim-normal'), false);

// Simulate transient failed submit to establish a retryable pendingInputId.
env.setFailSubmit(true);
env.input.dispatch('keydown', { key: 'Enter', ctrlKey: true });
await flush();
assert.equal(env.submitted.length, 1);
const retryId = env.submitted[0].input_id;
assert.ok(retryId, 'submit allocated input_id');

// Esc enters NORMAL without blurring and preserves draft + pendingInputId.
const escRes = env.input.dispatch('keydown', { key: 'Escape' });
assert.equal(escRes.prevented, true);
assert.equal(env.input.blurred, false);
assert.equal(vimBadge.textContent, 'NORMAL');
assert.equal(env.input.classList.contains('vim-normal'), true);

// Timeline scroll in NORMAL mode (Ctrl-U and J/K) uses instant scrollTo even under CSS smooth-scroll lag,
// updates scrollTop & jumpBtn, preserves pendingInputId, and stays unstuck when subsequent SSE updates render.
env.timeline.scrollTop = 700;
env.timeline.smoothLag = true;
env.timeline.scrollToCalls = [];
const scrollUp = env.input.dispatch('keydown', { key: 'u', ctrlKey: true });
assert.equal(scrollUp.prevented, true);
assert.equal(env.timeline.scrollTop, 550);
assert.deepEqual({ ...env.timeline.scrollToCalls[0] }, { top: 550, behavior: 'instant' });
assert.equal(env.jumpBtn.classList.contains('hidden'), false, 'jumpBtn visible immediately under smooth-scroll CSS');
// Rapid repeated K accumulates from instant 550 -> 478 rather than stale 700.
env.input.dispatch('keydown', { key: 'K', shiftKey: true });
assert.equal(env.timeline.scrollTop, 478);
assert.deepEqual({ ...env.timeline.scrollToCalls[1] }, { top: 478, behavior: 'instant' });
env.input.dispatch('keydown', { key: 'J', shiftKey: true });
assert.equal(env.timeline.scrollTop, 550);
// Re-rendering via Markdown/Raw toggle while unstuck must NOT snap back to bottom.
env.formatRawBtn.dispatch('click');
assert.equal(env.timeline.scrollTop, 550, 'scroll position stays unstuck after timeline re-render');
env.timeline.smoothLag = false;
savedDraft = JSON.parse(env.localStorage.getItem('qm_desk_draft_v1'));
assert.equal(savedDraft.pendingInputId, retryId, 'timeline scroll preserves pendingInputId');

// Context rotation preserves Vim NORMAL state and draft.
env.rotateBtn.dispatch('click');
await flush();
assert.equal(vimBadge.textContent, 'NORMAL', 'Vim NORMAL survives Markdown toggle and context rotation');
assert.equal(env.input.value, 'alpha beta');

// Pending count+operator appears in Vim badge ("NORMAL · 2d").
env.input.dispatch('keydown', { key: '2' });
env.input.dispatch('keydown', { key: 'd' });
assert.equal(vimBadge.textContent, 'NORMAL · 2d');
env.input.dispatch('keydown', { key: 'Escape' });
assert.equal(vimBadge.textContent, 'NORMAL');

// IME composition guard in Vim NORMAL/INSERT.
env.input.dispatch('compositionstart');
const imeRes = env.input.dispatch('keydown', { key: 'x' });
assert.equal(imeRes.prevented, false);
assert.equal(env.input.value, 'alpha beta');
env.input.dispatch('compositionend');

// Retry send from Vim NORMAL mode sends exact same input_id, clears draft, and returns to INSERT mode.
env.input.dispatch('keydown', { key: 'Enter', metaKey: true });
await flush();
assert.equal(env.submitted.length, 2);
assert.equal(env.submitted[1].input_id, retryId, 'retry from Vim NORMAL reused exact pendingInputId');
assert.equal(env.input.value, '');
assert.equal(vimBadge.textContent, 'INSERT', 'successful send resets Vim back to INSERT for next prompt');

// Vim edits + cursor-move paste undo (no duplicate snapshot) + Ctrl-[ inside live composer persist draft accurately.
env.input.value = 'one two\nthree';
env.input.setSelectionRange(13, 13);
env.input.dispatch('input');
env.input.dispatch('keydown', { key: '[', ctrlKey: true });
assert.equal(vimBadge.textContent, 'NORMAL');
env.input.dispatch('keydown', { key: 'g' });
env.input.dispatch('keydown', { key: 'g' });
env.input.dispatch('keydown', { key: 'd' });
env.input.dispatch('keydown', { key: 'w' });
assert.equal(env.input.value, 'two\nthree');
assert.equal(JSON.parse(env.localStorage.getItem('qm_desk_draft_v1')).text, 'two\nthree');
// Move cursor (simulating mouse click / passthrough arrow) before pasting; single undo restores pre-paste, second restores pre-dw.
env.input.setSelectionRange(9, 9);
env.input.dispatch('mousedown');
env.input.dispatch('paste');
env.input.value = 'two\nthree!';
env.input.setSelectionRange(10, 10);
env.input.dispatch('input');
env.input.dispatch('keydown', { key: 'u' });
assert.equal(env.input.value, 'two\nthree', 'first undo reverts paste');
env.input.dispatch('keydown', { key: 'u' });
assert.equal(env.input.value, 'one two\nthree', 'second undo reaches prior dw without duplicate snapshot');

// 4. Fresh boot restores persisted opt-in Vim and Standard modes; throwing localStorage falls back cleanly to Emacs.
const persistedVimStorage = new MockStorage();
persistedVimStorage.setItem('qm_desk_keybind_mode_v1', 'vim');
const env2 = bootEnv({ storage: persistedVimStorage });
await flush();
assert.equal(env2.byId.get('desk-keybind-vim-btn').getAttribute('aria-pressed'), 'true');
assert.equal(env2.byId.get('desk-keybind-emacs-btn').getAttribute('aria-pressed'), 'false');
assert.equal(env2.byId.get('desk-vim-badge').textContent, 'INSERT');

const persistedStdStorage = new MockStorage();
persistedStdStorage.setItem('qm_desk_keybind_mode_v1', 'standard');
const env2b = bootEnv({ storage: persistedStdStorage });
await flush();
assert.equal(env2b.byId.get('desk-keybind-standard-btn').getAttribute('aria-pressed'), 'true');
assert.equal(env2b.byId.get('desk-keybind-emacs-btn').getAttribute('aria-pressed'), 'false');

const throwingStorage = {
  getItem() { throw new Error('storage blocked'); },
  setItem() { throw new Error('storage blocked'); },
  removeItem() { throw new Error('storage blocked'); },
};
const env3 = bootEnv({ storage: throwingStorage });
await flush();
assert.equal(env3.byId.get('desk-keybind-emacs-btn').getAttribute('aria-pressed'), 'true', 'throwing localStorage falls back to Emacs default');
assert.equal(env3.byId.get('desk-keybind-vim-btn').getAttribute('aria-pressed'), 'false');
env3.byId.get('desk-keybind-vim-btn').dispatch('click');
assert.equal(env3.byId.get('desk-vim-badge').textContent, 'INSERT');

process.exit(0);
`
	if err := os.WriteFile(scriptPath, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodeBin, scriptPath, filepath.Join("web", "inbox", "markdown.js"), filepath.Join("web", "inbox", "keybinds.js"), filepath.Join("web", "inbox", "desk.js"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("desk.js keybinds runtime harness failed: %v\n%s", err, string(out))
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

func TestTapDeskHandoffStripSSRAndDaemonPromptIntact(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	now := time.Now().UTC().Truncate(time.Second)

	// Seed 18 pending decision_needed events (exceeding projectDeskHandoff's 16-ref cap).
	for i := 1; i <= 18; i++ {
		if _, err := writeDeskEvent(DeskEvent{
			Kind:       DeskDecisionNeeded,
			Bead:       fmt.Sprintf("task-dec-%02d", i),
			ExpectHash: fmt.Sprintf("h%07d", i),
			Question:   fmt.Sprintf("Approve rollout step %d?", i),
			At:         now.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			t.Fatal(err)
		}
	}

	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
		return client, true
	})
	s.inbox.listDelegations = ListDelegations

	// 1. Daemon snapshot & prompt-attachment STILL keep decision_needed refs + overflow intact.
	deskSnapRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox/desk/snapshot", nil, nil, tapPhoneAddr)
	if deskSnapRec.Code != http.StatusOK {
		t.Fatalf("GET /inbox/desk/snapshot = %d", deskSnapRec.Code)
	}
	var deskSnapReply DeskDaemonReply
	if err := json.Unmarshal(deskSnapRec.Body.Bytes(), &deskSnapReply); err != nil {
		t.Fatal(err)
	}
	if deskSnapReply.Snapshot == nil || len(deskSnapReply.Snapshot.HandoffRefs) != 16 || deskSnapReply.Snapshot.HandoffOverflow != 2 {
		t.Fatalf("daemon snapshot handoff refs=%d overflow=%d, want 16 + overflow 2",
			len(deskSnapReply.Snapshot.HandoffRefs), deskSnapReply.Snapshot.HandoffOverflow)
	}
	promptWithHandoff := buildDeskPromptWithHandoff("check status")
	if !strings.Contains(promptWithHandoff, "decision_needed") || !strings.Contains(promptWithHandoff, "and 2 more") {
		t.Fatalf("daemon prompt attachment lost decision_needed refs: %q", promptWithHandoff)
	}

	// 2. Snapshot with ONLY decision_needed events: /desk SSR omits #desk-handoff-strip and hides #delegations-pending.
	onlyDecJSONRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox.json", nil, nil, tapPhoneAddr)
	var onlyDecSnap inboxSnapshot
	if err := json.Unmarshal(onlyDecJSONRec.Body.Bytes(), &onlyDecSnap); err != nil {
		t.Fatal(err)
	}
	if len(onlyDecSnap.HandoffResults) != 0 {
		t.Fatalf("expected 0 HandoffResults with only decision_needed events, got %+v", onlyDecSnap.HandoffResults)
	}

	onlyDecHTMLRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk?scope=delegations", nil, nil, tapPhoneAddr)
	if onlyDecHTMLRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", onlyDecHTMLRec.Code)
	}
	onlyDecHTML := onlyDecHTMLRec.Body.String()
	deskPanel := parseHTMLSectionByMarker(t, onlyDecHTML, `<div id="desk-panel"`)
	if len(deskPanel.findByClass("desk-handoff")) != 0 || len(deskPanel.findByClass("handoff-row")) != 0 {
		t.Fatalf(".desk-panel must never render pinned handoff strip or rows")
	}
	onlyDecPending := parseDelegationsPendingNode(t, onlyDecHTML)
	if !onlyDecPending.hasClass("hidden") {
		t.Fatalf("expected #delegations-pending to be hidden when only decision_needed exist, classes=%v", onlyDecPending.Classes)
	}
	if rows := onlyDecPending.findByClass("handoff-row"); len(rows) != 0 {
		t.Fatalf("expected 0 handoff rows, got %d", len(rows))
	}
	if text := onlyDecPending.fullText(); strings.Contains(text, "decision_needed") || strings.Contains(text, "task-dec-") {
		t.Fatalf("#delegations-pending leaked decision_needed content: %q", text)
	}

	// 3. Add a running delegation (must stay excluded) plus unacked delegation_done & delegation_failed results.
	dRunning, err := CreateDelegation(DelegationRequest{
		Goal:      "Background sync still running",
		Bead:      "task-run",
		CreatedBy: "operator",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TransitionDelegation(dRunning.ID, DelegationRunning, "working", "coordinator", now); err != nil {
		t.Fatal(err)
	}

	dDone, err := CreateDelegation(DelegationRequest{
		Goal:      "Verify ingress routing",
		Bead:      "task-done",
		CreatedBy: "operator",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(dDone.ID, DelegationReply{
		State:   DelegationDone,
		Summary: "All 4 ingress checks passed",
		By:      "coordinator",
	}, now, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := writeDeskEvent(DeskEvent{
		Kind:         DeskDelegationDone,
		DelegationID: dDone.ID,
		Bead:         "task-done",
		Question:     "Verify ingress routing",
		Reason:       DelegationDone,
		Summary:      "All 4 ingress checks passed",
		At:           now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	dFail, err := CreateDelegation(DelegationRequest{
		Goal:      "Rotate staging certificate",
		Bead:      "task-fail",
		CreatedBy: "operator",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(dFail.ID, DelegationReply{
		State:   DelegationBlocked,
		Summary: "DNS challenge did not propagate",
		Error:   "TXT record lookup timed out",
		By:      "coordinator",
	}, now, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := writeDeskEvent(DeskEvent{
		Kind:         DeskDelegationFailed,
		DelegationID: dFail.ID,
		Bead:         "task-fail",
		Question:     "Rotate staging certificate",
		Reason:       DelegationBlocked,
		Summary:      "DNS challenge did not propagate",
		Evidence:     []string{"TXT record lookup timed out"},
		At:           now.Add(2 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	mixedJSONRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox.json", nil, nil, tapPhoneAddr)
	var mixedSnap inboxSnapshot
	if err := json.Unmarshal(mixedJSONRec.Body.Bytes(), &mixedSnap); err != nil {
		t.Fatal(err)
	}
	if len(mixedSnap.HandoffResults) != 2 {
		t.Fatalf("expected 2 actionable HandoffResults, got %+v", mixedSnap.HandoffResults)
	}
	if mixedSnap.HandoffResults[0].ID != dDone.ID || mixedSnap.HandoffResults[0].Title != "Verify ingress routing" ||
		mixedSnap.HandoffResults[0].Summary != "All 4 ingress checks passed" || mixedSnap.HandoffResults[0].State != DelegationDone {
		t.Fatalf("unexpected first HandoffResult: %+v", mixedSnap.HandoffResults[0])
	}
	if mixedSnap.HandoffResults[1].ID != dFail.ID || mixedSnap.HandoffResults[1].Title != "Rotate staging certificate" ||
		mixedSnap.HandoffResults[1].Summary != "DNS challenge did not propagate" || mixedSnap.HandoffResults[1].Error != "TXT record lookup timed out" ||
		mixedSnap.HandoffResults[1].State != DelegationBlocked {
		t.Fatalf("unexpected second HandoffResult: %+v", mixedSnap.HandoffResults[1])
	}

	mixedHTMLRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk?scope=delegations", nil, nil, tapPhoneAddr)
	mixedHTML := mixedHTMLRec.Body.String()
	mixedPanel := parseHTMLSectionByMarker(t, mixedHTML, `<div id="desk-panel"`)
	if len(mixedPanel.findByClass("handoff-row")) != 0 {
		t.Fatalf(".desk-panel must never render handoff rows above chat")
	}
	mixedPending := parseDelegationsPendingNode(t, mixedHTML)
	if mixedPending.hasClass("hidden") {
		t.Fatalf("expected #delegations-pending visible with 2 actionable delegation results")
	}
	badges := mixedPending.findByClass("delegations-pending-badge")
	if len(badges) != 1 || badges[0].fullText() != "2" || badges[0].Attrs["data-pending-count"] != "2" {
		t.Fatalf("unexpected pending count badge: %+v", badges)
	}
	var ackAllBtn *parsedHTMLNode
	mixedPending.walkAll(func(n *parsedHTMLNode) {
		if n.Tag == "button" && n.Attrs["data-desk-ack-all"] == "1" {
			ackAllBtn = n
		}
	})
	if ackAllBtn == nil || ackAllBtn.fullText() != "Ack all" {
		t.Fatalf("missing Ack all button in #delegations-pending")
	}
	if _, disabled := ackAllBtn.Attrs["disabled"]; disabled {
		t.Fatalf("Ack all button should be enabled while daemon is alive")
	}
	rows := mixedPending.findByClass("handoff-row")
	if len(rows) != 2 {
		t.Fatalf("expected 2 handoff rows, got %d", len(rows))
	}
	for i, want := range []struct {
		id, kind, state, bead, title, summary, errText string
	}{
		{dDone.ID, string(DeskDelegationDone), DelegationDone, "task-done", "Verify ingress routing", "All 4 ingress checks passed", ""},
		{dFail.ID, string(DeskDelegationFailed), DelegationBlocked, "task-fail", "Rotate staging certificate", "DNS challenge did not propagate", "TXT record lookup timed out"},
	} {
		row := rows[i]
		if row.Attrs["data-handoff-id"] != want.id || row.Attrs["data-handoff-kind"] != want.kind ||
			row.Attrs["data-handoff-state"] != want.state || row.Attrs["data-handoff-bead"] != want.bead {
			t.Fatalf("row[%d] attrs = %v, want id=%s kind=%s state=%s bead=%s", i, row.Attrs, want.id, want.kind, want.state, want.bead)
		}
		if titles := row.findByClass("handoff-title"); len(titles) != 1 || titles[0].fullText() != want.title {
			t.Fatalf("row[%d] title = %+v, want %q", i, titles, want.title)
		}
		var foundAck, foundExpand, foundSummaryBody *parsedHTMLNode
		row.walkAll(func(n *parsedHTMLNode) {
			if n.Tag == "button" && n.Attrs["data-desk-ack"] == want.id {
				foundAck = n
			}
			if n.Tag == "button" && n.Attrs["data-handoff-expand"] == want.id {
				foundExpand = n
			}
			if n.hasClass("handoff-summary-body") {
				foundSummaryBody = n
			}
		})
		if foundAck == nil || foundAck.fullText() != "Ack" || !foundAck.hasClass("handoff-ack-btn") {
			t.Fatalf("row[%d] missing working top-right Ack button for %s", i, want.id)
		}
		if _, disabled := foundAck.Attrs["disabled"]; disabled {
			t.Fatalf("row[%d] Ack button should be enabled while daemon is alive", i)
		}
		if foundExpand == nil || foundExpand.fullText() != "Show more" || foundExpand.Attrs["aria-expanded"] != "false" {
			t.Fatalf("row[%d] missing accessible expand toggle: %+v", i, foundExpand)
		}
		if foundSummaryBody == nil || foundExpand.Attrs["aria-controls"] != foundSummaryBody.Attrs["id"] {
			t.Fatalf("row[%d] expand aria-controls mismatch: btn=%+v body=%+v", i, foundExpand, foundSummaryBody)
		}
		if clamped := row.findByClass("handoff-summary-clamped"); len(clamped) == 0 {
			t.Fatalf("row[%d] missing CSS clamp class on summary", i)
		}
		if want.errText != "" {
			errs := row.findByClass("handoff-error")
			if len(errs) != 1 || errs[0].fullText() != want.errText {
				t.Fatalf("row[%d] error = %+v, want %q", i, errs, want.errText)
			}
		}
	}
	mixedText := mixedPending.fullText()
	if strings.Contains(mixedText, "decision_needed") || strings.Contains(mixedText, "task-dec-") || strings.Contains(mixedText, dRunning.ID) {
		t.Fatalf("#delegations-pending leaked excluded items: %q", mixedText)
	}

	// 4. Acknowledge both results -> #delegations-pending immediately hides on SSR while decision_needed stays intact for daemon prompt.
	if rec, reply := postDeskJSON(t, s, "/inbox/desk/ack", map[string]any{"ids": []string{dDone.ID, dFail.ID}}); rec.Code != http.StatusOK || !reply.OK {
		t.Fatalf("POST /inbox/desk/ack = %d %+v", rec.Code, reply)
	}
	afterAckHTMLRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk?scope=delegations", nil, nil, tapPhoneAddr)
	afterAckPending := parseDelegationsPendingNode(t, afterAckHTMLRec.Body.String())
	if !afterAckPending.hasClass("hidden") || len(afterAckPending.findByClass("handoff-row")) != 0 {
		t.Fatalf("expected #delegations-pending hidden with 0 rows after acking all results, classes=%v rows=%d",
			afterAckPending.Classes, len(afterAckPending.findByClass("handoff-row")))
	}
	afterPrompt := buildDeskPromptWithHandoff("check status")
	if !strings.Contains(afterPrompt, "decision_needed") || !strings.Contains(afterPrompt, "and 3 more") {
		t.Fatalf("acknowledging delegation results altered daemon decision_needed prompt attachment: %q", afterPrompt)
	}
}

func TestTapDeskClientJSRuntimeHandoffStripFlows(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	scriptPath := filepath.Join(t.TempDir(), "desk_handoff_strip_test.mjs")
	harness := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const markdownJS = fs.readFileSync(process.argv[2], 'utf8');
const deskJS = fs.readFileSync(process.argv[3], 'utf8');

class MockText {
  constructor(text) {
    this.nodeType = 3;
    this.tagName = '#TEXT';
    this.textContent = String(text);
    this.children = [];
    this.attrs = {};
  }
}

class MockClassList {
  constructor(el) { this.el = el; this.set = new Set(); }
  add(...cs) { cs.forEach(c => this.set.add(c)); this.el._className = [...this.set].join(' '); }
  remove(...cs) { cs.forEach(c => this.set.delete(c)); this.el._className = [...this.set].join(' '); }
  toggle(c, force) {
    if (force === undefined) { this.set.has(c) ? this.set.delete(c) : this.set.add(c); }
    else if (force) this.set.add(c); else this.set.delete(c);
    this.el._className = [...this.set].join(' ');
  }
  contains(c) { return this.set.has(c); }
}

class MockEl {
  constructor(tag, id = '') {
    this.tagName = tag.toUpperCase();
    this.id = id;
    this.attrs = {};
    this.children = [];
    this.listeners = {};
    this.style = {};
    this._className = '';
    this.classList = new MockClassList(this);
    this.textContent = '';
    this.value = '';
    this.disabled = false;
    this.checked = false;
    this.open = false;
    this.scrollTop = 0;
    this.scrollHeight = 1000;
    this.clientHeight = 300;
  }
  set className(v) {
    this._className = v;
    this.classList.set = new Set(String(v).split(/\s+/).filter(Boolean));
  }
  get className() { return this._className; }
  get firstChild() { return this.children[0] || null; }
  get childNodes() { return this.children; }
  appendChild(c) { this.children.push(c); return c; }
  removeChild(c) {
    const i = this.children.indexOf(c);
    if (i >= 0) this.children.splice(i, 1);
    return c;
  }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); }
  dispatch(ev, obj = {}) { (this.listeners[ev] || []).forEach(fn => fn({ preventDefault() {}, ...obj })); }
  focus() {}
}

class MockStorage {
  constructor() { this.map = new Map(); }
  getItem(k) { return this.map.has(k) ? this.map.get(k) : null; }
  setItem(k, v) { this.map.set(k, String(v)); }
  removeItem(k) { this.map.delete(k); }
}

function dumpText(node) {
  return [node.textContent, ...node.children.map(dumpText)].filter(Boolean).join('\n');
}

function findByClass(node, cls, out = []) {
  if (node.classList?.contains(cls)) out.push(node);
  for (const c of node.children || []) findByClass(c, cls, out);
  return out;
}

function findByAttr(node, attr, out = []) {
  if (typeof node.getAttribute === 'function' && node.getAttribute(attr) !== null) out.push(node);
  for (const c of node.children || []) findByAttr(c, attr, out);
  return out;
}

function walkNodes(node, fn) {
  fn(node);
  for (const c of node.children || []) walkNodes(c, fn);
}

function makePushStream() {
  const queue = [];
  let waiter = null;
  let closed = false;
  const enc = new TextEncoder();
  return {
    push(chunk) {
      const bytes = enc.encode(chunk);
      if (waiter) { const w = waiter; waiter = null; w({ done: false, value: bytes }); }
      else queue.push(bytes);
    },
    close() {
      closed = true;
      if (waiter) { const w = waiter; waiter = null; w({ done: true, value: undefined }); }
    },
    body: {
      getReader() {
        return {
          read() {
            if (queue.length > 0) return Promise.resolve({ done: false, value: queue.shift() });
            if (closed) return Promise.resolve({ done: true, value: undefined });
            return new Promise((res) => { waiter = res; });
          }
        };
      }
    }
  };
}

function sseFrame(ev) {
  return 'id: ' + ev.stream_id + ':' + ev.seq + '\nevent: ' + ev.kind + '\ndata: ' + JSON.stringify(ev) + '\n\n';
}

const flush = () => new Promise((r) => setTimeout(r, 25));

function bootDeskEnv({ snapshot, inboxJSON, seedDOM }) {
  const byId = new Map();
  const make = (tag, id) => { const e = new MockEl(tag, id); byId.set(id, e); return e; };
  const root = new MockEl('body');
  const shell = make('main', 'qm-shell');
  root.appendChild(shell);
  make('span', 'qm-desk-dot');
  make('a', 'qm-desk-pill');
  make('span', 'qm-desk-pill-state');
  const panel = make('div', 'desk-panel');
  shell.appendChild(panel);
  make('span', 'desk-status-tag');
  make('span', 'desk-session-tag');
  make('button', 'desk-format-md-btn');
  make('button', 'desk-format-raw-btn');
  make('button', 'desk-rotate-btn');
  make('button', 'desk-reconnect-btn');
  make('div', 'desk-banners');
  const timeline = make('div', 'desk-timeline');
  panel.appendChild(timeline);
  make('button', 'desk-jump-latest');
  make('form', 'desk-composer');
  make('textarea', 'desk-input');
  make('button', 'desk-send-btn');
  make('span', 'desk-composer-status');
  make('span', 'desk-draft-meta');
  const delegationsSec = make('section', 'delegations');
  const pendingBox = make('div', 'delegations-pending');
  pendingBox.className = 'delegations-pending hidden';
  delegationsSec.appendChild(pendingBox);
  shell.appendChild(delegationsSec);

  if (seedDOM) seedDOM({ pendingBox, delegationsSec, MockEl });

  const liveStream = makePushStream();
  const ackCalls = [];
  let inboxFetches = 0;

  const mockFetch = async (url, opts = {}) => {
    if (url.startsWith('/desk/snapshot')) {
      return {
        status: 200, ok: true,
        async text() { return JSON.stringify({ ok: true, snapshot }); }
      };
    }
    if (url.startsWith('/desk/events')) {
      return { status: 200, ok: true, body: liveStream.body };
    }
    if (url === '/desk.json') {
      inboxFetches += 1;
      const body = typeof inboxJSON === 'function' ? inboxJSON() : (inboxJSON || { version: 1, delegations: [], handoff_results: [] });
      return {
        status: 200, ok: true,
        async text() { return JSON.stringify(body); }
      };
    }
    if (url === '/desk/ack') {
      const parsed = JSON.parse(opts.body);
      ackCalls.push(parsed.ids);
      return {
        status: 200, ok: true,
        async text() { return JSON.stringify({ ok: true, acks: parsed.ids.map(id => ({ id })) }); }
      };
    }
    throw new Error('unexpected fetch: ' + url);
  };

  const document = {
    visibilityState: 'visible',
    activeElement: null,
    body: root,
    getElementById: (id) => byId.get(id) || null,
    querySelectorAll: (sel) => {
      if (sel === '[data-desk-ack]') return findByAttr(root, 'data-desk-ack');
      if (sel === '[data-desk-ack-all]') return findByAttr(root, 'data-desk-ack-all');
      return [];
    },
    createElement: (tag) => new MockEl(tag),
    createTextNode: (text) => new MockText(text),
    addEventListener: () => {},
  };
  const windowObj = {
    localStorage: new MockStorage(),
    sessionStorage: new MockStorage(),
    crypto: globalThis.crypto,
    location: { hash: '', reload() {} },
    addEventListener: () => {},
  };
  const ctx = vm.createContext({
    window: windowObj,
    document,
    navigator: {},
    fetch: mockFetch,
    AbortController,
    TextDecoder,
    setTimeout,
    clearTimeout,
    setInterval: () => 1,
    clearInterval: () => {},
    Date, Math, JSON, Number, String, Array, Object, Boolean, Uint8Array, RegExp, URL, parseInt, encodeURIComponent,
  });
  vm.runInContext(markdownJS, ctx);
  vm.runInContext(deskJS, ctx);
  return { panel, pendingBox, delegationsSec, timeline, liveStream, ackCalls, getInboxFetches: () => inboxFetches };
}

// --- Flow 1: Snapshot with ONLY decision_needed (+ non-terminal + overflow) stays completely hidden ---
{
  const decRefs = [];
  for (let i = 1; i <= 14; i += 1) {
    decRefs.push({
      kind: 'decision_needed',
      id: '179634861558586756' + i + '-task-' + i + '-decision_needed',
      subject: 'task-' + i,
      expect_hash: '3fd6e24' + i,
    });
  }
  decRefs.push({ kind: 'running', id: 'dlg-running-0001', subject: 'task-run' });
  decRefs.push({ kind: 'result_awaiting_notification', id: 'dlg-await-0002', subject: 'task-wait' });

  const env = bootDeskEnv({
    snapshot: {
      stream_id: 'dstream-only-dec',
      base_seq: 1,
      last_seq: 1,
      cursor: 'dstream-only-dec:1',
      status: { alive: true, phase: 'idle', busy: false, session_id: 'ses-1' },
      events: [],
      inputs: [],
      uncertain_inputs: [],
      handoff_refs: decRefs,
      handoff_overflow: 4,
    },
    inboxJSON: { version: 1, delegations: [], handoff_results: [] },
  });
  await flush();
  assert.equal(env.pendingBox.classList.contains('hidden'), true, 'pending block must stay hidden when only decision_needed/non-terminal refs exist');
  assert.equal(env.pendingBox.children.length, 0, 'pending block must render 0 child nodes');
  assert.equal(dumpText(env.pendingBox), '', 'pending block must leak zero raw decision_needed IDs');
  assert.equal(findByClass(env.panel, 'handoff-row').length, 0, '.desk-panel must render zero pending rows');

  // Live SSE decision_needed wake must keep pending block hidden.
  env.liveStream.push(': connected\n\n');
  env.liveStream.push(sseFrame({
    seq: 2, stream_id: 'dstream-only-dec', kind: 'handoff_refs',
    refs: [{ kind: 'decision_needed', id: '1799-task-live-decision_needed', subject: 'task-live', expect_hash: 'abcdef12' }],
    refs_overflow: 1,
  }));
  await flush();
  assert.equal(env.pendingBox.classList.contains('hidden'), true, 'live SSE decision_needed must keep pending block hidden');
  assert.equal(env.pendingBox.children.length, 0);
  env.liveStream.close();
}

// --- Flow 2: Mixed decision_needed + actionable delegation results + SSE enrichment + expand/collapse + Ack & Ack all ---
{
  let sidebarDoneBtn = null;
  let inboxPayload = {
    version: 1,
    handoff_results: [
      { id: 'dlg-live-3', kind: 'delegation_done', state: 'done', bead: 'task-live-3', title: 'Warm build cache', summary: 'Cache hit ratio up to 96%' },
    ],
    delegations: [
      { id: 'dlg-live-3', state: 'done', bead: 'task-live-3', goal: 'Warm build cache', summary: 'Cache hit ratio up to 96%', needs_ack: true },
    ],
  };

  const env = bootDeskEnv({
    seedDOM: ({ delegationsSec, MockEl }) => {
      const addCard = (id, state, bead, goal, summary, errText) => {
        const art = new MockEl('article');
        art.className = 'fleet-row';
        art.setAttribute('data-delegation-id', id);
        art.setAttribute('data-delegation-state', state);
        art.setAttribute('data-delegation-bead', bead);
        art.setAttribute('data-delegation-needs-ack', '1');
        const g = new MockEl('div'); g.className = 'dlg-goal'; g.textContent = goal; art.appendChild(g);
        if (summary) { const s = new MockEl('div'); s.className = 'dlg-summary'; s.textContent = summary; art.appendChild(s); }
        if (errText) { const e = new MockEl('div'); e.className = 'dlg-summary dlg-error'; e.textContent = errText; art.appendChild(e); }
        const btn = new MockEl('button'); btn.setAttribute('data-desk-ack', id); btn.textContent = 'Ack result';
        art.appendChild(btn);
        delegationsSec.appendChild(art);
        return btn;
      };
      sidebarDoneBtn = addCard('dlg-done-1', 'done', 'task-done', 'Audit ingress policy', 'All 4 checks green', '');
      addCard('dlg-fail-2', 'blocked', 'task-fail', 'Rotate staging cert', 'DNS propagation stalled', 'TXT record timed out');
    },
    snapshot: {
      stream_id: 'dstream-mixed',
      base_seq: 1,
      last_seq: 1,
      cursor: 'dstream-mixed:1',
      status: { alive: true, phase: 'idle', busy: false, session_id: 'ses-2' },
      events: [],
      inputs: [],
      uncertain_inputs: [],
      handoff_refs: [
        { kind: 'decision_needed', id: '1796-task-dec-decision_needed', subject: 'task-dec', expect_hash: 'aa11bb22' },
        { kind: 'delegation_done', id: 'dlg-done-1', subject: 'task-done' },
        { kind: 'running', id: 'dlg-run-0', subject: 'task-run' },
        { kind: 'delegation_failed', id: 'dlg-fail-2', subject: 'task-fail' },
      ],
      handoff_overflow: 0,
    },
    inboxJSON: () => inboxPayload,
  });
  await flush();

  assert.equal(env.pendingBox.classList.contains('hidden'), false, 'pending block must be visible for actionable delegation results');
  let rows = findByClass(env.pendingBox, 'handoff-row');
  assert.equal(rows.length, 2, 'only actionable delegation results should render');
  let badges = findByClass(env.pendingBox, 'delegations-pending-badge');
  assert.equal(badges.length, 1);
  assert.equal(badges[0].textContent, '2', 'count badge shows exact actionable count');
  const pendingText = dumpText(env.pendingBox);
  assert.ok(pendingText.includes('Pending delegation results'), 'header shows pending title: ' + pendingText);
  assert.ok(pendingText.includes('Audit ingress policy') && pendingText.includes('All 4 checks green'), 'done delegation title+summary shown');
  assert.ok(pendingText.includes('Rotate staging cert') && pendingText.includes('DNS propagation stalled') && pendingText.includes('TXT record timed out'), 'failed delegation title+summary+error shown');
  assert.ok(!pendingText.includes('decision_needed') && !pendingText.includes('1796-task-dec') && !pendingText.includes('dlg-run-0'), 'excluded refs must never appear');

  // Toggle expand/collapse on first row and verify state persists across SSE wake.
  const expandBtn = findByAttr(rows[0], 'data-handoff-expand')[0];
  assert.ok(expandBtn && expandBtn.getAttribute('aria-expanded') === 'false' && expandBtn.textContent === 'Show more');
  expandBtn.dispatch('click');
  assert.equal(rows[0].classList.contains('expanded'), true);
  assert.equal(expandBtn.getAttribute('aria-expanded'), 'true');
  assert.equal(expandBtn.textContent, 'Show less');

  // Decision-only SSE wake must preserve existing actionable rows and expanded state.
  env.liveStream.push(': connected\n\n');
  env.liveStream.push(sseFrame({
    seq: 2, stream_id: 'dstream-mixed', kind: 'handoff_refs',
    refs: [{ kind: 'decision_needed', id: '1800-task-new-decision_needed', subject: 'task-new', expect_hash: 'cc33dd44' }],
  }));
  await flush();
  rows = findByClass(env.pendingBox, 'handoff-row');
  assert.equal(rows.length, 2, 'decision_needed SSE wake must not clobber existing actionable rows');
  assert.equal(rows[0].classList.contains('expanded'), true, 'expanded summary state survives SSE refresh');

  // New live delegation_done SSE event triggers /desk.json enrichment and renders title+summary.
  env.liveStream.push(sseFrame({
    seq: 3, stream_id: 'dstream-mixed', kind: 'handoff_refs',
    refs: [{ kind: 'delegation_done', id: 'dlg-live-3', subject: 'task-live-3' }],
  }));
  await flush();
  rows = findByClass(env.pendingBox, 'handoff-row');
  assert.equal(rows.length, 3, 'live delegation_done merges into pending block');
  assert.equal(findByClass(env.pendingBox, 'delegations-pending-badge')[0].textContent, '3');
  const enrichedText = dumpText(env.pendingBox);
  assert.ok(enrichedText.includes('Warm build cache') && enrichedText.includes('Cache hit ratio up to 96%'), 'live delegation enriched via /desk.json: ' + enrichedText);

  // Ack first result via its Ack button -> optimistically hides immediately.
  const doneAckBtn = findByAttr(rows[0], 'data-desk-ack')[0];
  assert.ok(doneAckBtn && doneAckBtn.textContent === 'Ack' && doneAckBtn.disabled === false);
  doneAckBtn.dispatch('click');
  assert.equal(findByClass(env.pendingBox, 'handoff-row').length, 2, 'Ack button optimistically hides row immediately');
  await flush();
  assert.deepEqual(env.ackCalls, [['dlg-done-1']], 'Ack button posts delegation ID to /desk/ack');
  assert.equal(sidebarDoneBtn.textContent, 'Acked', 'matching sidebar Ack button updates');
  assert.equal(sidebarDoneBtn.disabled, true);
  assert.equal(findByClass(env.pendingBox, 'handoff-row').length, 2);

  // Ack all remaining results via Ack all button -> optimistically hides block immediately.
  const ackAllBtn = findByAttr(env.pendingBox, 'data-desk-ack-all')[0];
  assert.ok(ackAllBtn && ackAllBtn.textContent === 'Ack all' && ackAllBtn.disabled === false);
  ackAllBtn.dispatch('click');
  assert.equal(env.pendingBox.classList.contains('hidden'), true, 'Ack all optimistically hides #delegations-pending immediately');
  assert.equal(env.pendingBox.children.length, 0);
  await flush();
  assert.deepEqual(env.ackCalls, [['dlg-done-1'], ['dlg-fail-2', 'dlg-live-3']]);
  assert.equal(env.pendingBox.classList.contains('hidden'), true);
  assert.equal(env.pendingBox.children.length, 0);
  env.liveStream.close();
}

// --- Flow 3: Overflow recovery surfaces unacked delegation hidden past 16 decision_needed refs ---
{
  const sixteenDecs = [];
  for (let i = 1; i <= 16; i += 1) {
    sixteenDecs.push({ kind: 'decision_needed', id: '1900-task-' + i + '-decision_needed', subject: 'task-' + i, expect_hash: 'dead' + i });
  }
  let overflowInboxPayload = {
    version: 1,
    handoff_results: [
      { id: 'dlg-overflow-1', kind: 'delegation_done', state: 'done', bead: 'task-ovf', title: 'Complete overflow recovery', summary: 'Visible despite 16 decision_needed refs' },
    ],
    delegations: [],
  };
  const env = bootDeskEnv({
    snapshot: {
      stream_id: 'dstream-overflow',
      base_seq: 1,
      last_seq: 1,
      cursor: 'dstream-overflow:1',
      status: { alive: true, phase: 'idle', busy: false, session_id: 'ses-3' },
      events: [],
      inputs: [],
      uncertain_inputs: [],
      handoff_refs: sixteenDecs,
      handoff_overflow: 2,
    },
    inboxJSON: () => overflowInboxPayload,
  });
  await flush();
  assert.equal(env.pendingBox.classList.contains('hidden'), false, 'overflowed unacked delegation result recovered via /desk.json');
  let rows = findByClass(env.pendingBox, 'handoff-row');
  assert.equal(rows.length, 1);
  const txt = dumpText(env.pendingBox);
  assert.ok(txt.includes('Complete overflow recovery') && txt.includes('Visible despite 16 decision_needed refs'));
  assert.ok(!txt.includes('1900-task-'), 'decision_needed refs excluded even during overflow recovery');
  findByAttr(rows[0], 'data-desk-ack')[0].dispatch('click');
  await flush();
  assert.equal(env.pendingBox.classList.contains('hidden'), true, 'pending block hides after acking overflow-recovered result');

  // Live SSE handoff_refs wake with refs_overflow > 0 also recovers overflowed delegation results via /desk.json.
  overflowInboxPayload = {
    version: 1,
    handoff_results: [
      { id: 'dlg-overflow-live-2', kind: 'delegation_failed', state: 'blocked', bead: 'task-ovf-2', title: 'Live overflowed failure', summary: 'Recovered from SSE refs_overflow' },
    ],
    delegations: [],
  };
  env.liveStream.push(': connected\n\n');
  env.liveStream.push(sseFrame({
    seq: 2, stream_id: 'dstream-overflow', kind: 'handoff_refs',
    refs: sixteenDecs,
    refs_overflow: 1,
  }));
  await flush();
  assert.equal(env.pendingBox.classList.contains('hidden'), false, 'SSE refs_overflow recovers hidden delegation result');
  rows = findByClass(env.pendingBox, 'handoff-row');
  assert.equal(rows.length, 1);
  assert.ok(dumpText(env.pendingBox).includes('Live overflowed failure'));
  findByAttr(rows[0], 'data-desk-ack')[0].dispatch('click');
  await flush();
  assert.equal(env.pendingBox.classList.contains('hidden'), true);
  env.liveStream.close();
}

// --- Flow 4: XSS payloads in delegation title/summary/error/bead render strictly as text nodes ---
{
  const xssTitle = '<script>alert("t")</script><img src=x onerror=alert(1)>';
  const xssSummary = '"><svg onload=alert("s")></svg>';
  const xssError = '<iframe src="javascript:alert(2)"></iframe>';
  const xssBead = 'task-<b>xss</b>';

  const env = bootDeskEnv({
    snapshot: {
      stream_id: 'dstream-xss',
      base_seq: 1,
      last_seq: 1,
      cursor: 'dstream-xss:1',
      status: { alive: true, phase: 'idle', busy: false, session_id: 'ses-4' },
      events: [],
      inputs: [],
      uncertain_inputs: [],
      handoff_refs: [
        { kind: 'delegation_failed', id: 'dlg-xss-1', subject: xssBead, title: xssTitle, summary: xssSummary, error: xssError },
      ],
      handoff_overflow: 0,
    },
  });
  await flush();
  assert.equal(env.pendingBox.classList.contains('hidden'), false);
  const allowedTags = new Set(['DIV', 'SPAN', 'BUTTON', '#TEXT']);
  walkNodes(env.pendingBox, (node) => {
    assert.ok(allowedTags.has(node.tagName), 'unexpected injected element tag: ' + node.tagName);
    for (const attr of Object.keys(node.attrs || {})) {
      assert.ok(!attr.toLowerCase().startsWith('on'), 'forbidden inline event handler attribute: ' + attr);
      assert.notEqual(attr.toLowerCase(), 'style', 'forbidden inline style attribute');
    }
  });
  const text = dumpText(env.pendingBox);
  assert.ok(text.includes(xssTitle), 'XSS title preserved as plain text node');
  assert.ok(text.includes(xssSummary), 'XSS summary preserved as plain text node');
  assert.ok(text.includes(xssError), 'XSS error preserved as plain text node');
  assert.ok(text.includes(xssBead), 'XSS bead preserved as plain text node');
  env.liveStream.close();
}

process.exit(0);
`
	if err := os.WriteFile(scriptPath, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodeBin, scriptPath, filepath.Join("web", "inbox", "markdown.js"), filepath.Join("web", "inbox", "desk.js"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("desk.js pending delegations runtime harness failed: %v\n%s", err, string(out))
	}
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

func TestTapDeskVisibilitySSRAndJSON(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}

	activeBeads := []Bead{
		// Needs You beads at different priorities and freshness.
		{ID: "task-q-p2", Status: StatusNeedsMe, Priority: 2, Title: "Lower priority fresh", UpdatedAt: now.Add(-5 * time.Minute), Notes: "QUESTION: Defer P2?\nOPTIONS:\n1. Yes\n2. No"},
		{ID: "task-q-p1-old", Status: StatusNeedsMe, Priority: 1, Title: "Older P1 question", UpdatedAt: now.Add(-2 * time.Hour), Notes: "QUESTION: Old P1?\nOPTIONS:\n1. Yes\n2. No"},
		{ID: "task-q-p1-new", Status: StatusNeedsMe, Priority: 1, Title: "Fresh P1 question", UpdatedAt: now.Add(-15 * time.Minute), Notes: "QUESTION: Fresh P1?\nOPTIONS:\n1. Yes\n2. No"},
		// In Progress parent with open + closed children.
		{ID: "task-parent", Status: StatusInProgress, Priority: 1, Title: "Multi-step rollout", UpdatedAt: now.Add(-30 * time.Minute)},
		{ID: "task-child-active", Status: StatusInProgress, Priority: 1, Parent: "task-parent", Title: "Active subtask", UpdatedAt: now.Add(-10 * time.Minute)},
		// In Progress items without children across lifecycle stages.
		{ID: "task-stage-code", Status: StatusInProgress, Priority: 2, Title: "Implement parser", UpdatedAt: now.Add(-45 * time.Minute)},
		{ID: "task-stage-ci", Status: StatusInProgress, Priority: 2, Title: "Wait for checks", UpdatedAt: now.Add(-20 * time.Minute)},
		{ID: "task-stage-rev", Status: StatusInProgress, Priority: 2, Title: "Wait for review", UpdatedAt: now.Add(-3 * time.Hour)},
		{ID: "task-stage-roll", Status: StatusInProgress, Priority: 2, Title: "Canary rollout", Labels: []string{LabelRollingOut}, UpdatedAt: now.Add(-1 * time.Hour)},
		// Stale active items (>7d).
		{ID: "task-stale-merged", Status: StatusInProgress, Priority: 2, Title: "Merged stale task", UpdatedAt: now.Add(-10 * 24 * time.Hour)},
		{ID: "task-stale-needs", Status: StatusNeedsMe, Priority: 1, Title: "Stale waiting decision", UpdatedAt: now.Add(-9 * 24 * time.Hour), Notes: "QUESTION: Ship old change?\nOPTIONS:\n1. Yes\n2. No"},
	}
	nonClosedBeads := append(slices.Clone(activeBeads),
		Bead{ID: "task-child-open", Status: StatusOpen, Priority: 1, Parent: "task-parent", Title: "Open subtask", UpdatedAt: now.Add(-20 * time.Minute)},
		Bead{ID: "task-stale-open", Status: StatusOpen, Priority: 1, Title: "Stale open backlog", CreatedAt: now.Add(-12 * 24 * time.Hour), UpdatedAt: now.Add(-12 * 24 * time.Hour)},
		Bead{ID: "task-stale-likely", Status: StatusOpen, Priority: 3, Title: "Likely stale open", CreatedAt: now.Add(-11 * 24 * time.Hour), UpdatedAt: now.Add(-11 * 24 * time.Hour)},
	)
	closedBeads := []Bead{
		{ID: "task-child-done-1", Status: StatusClosed, Parent: "task-parent", ClosedAt: now.Add(-time.Hour)},
		{ID: "task-child-done-2", Status: StatusClosed, Parent: "task-parent", ClosedAt: now.Add(-2 * time.Hour)},
	}

	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:    func() ([]Bead, error) { return activeBeads, nil },
		nonClosed: func() ([]Bead, error) { return nonClosedBeads, nil },
		closed:    func() ([]Bead, error) { return closedBeads, nil },
		inbox: func() ([]InboxItem, error) {
			return []InboxItem{{Event: Event{Bead: "task-stale-likely", Kind: EventLikelyStale, Summary: "likely stale"}}}, nil
		},
		agents: func() ([]Agent, error) {
			return []Agent{
				{Name: "task-parent", Kind: "pi", Status: "working", PaneID: "w:p1"},
				{Name: "task-stage-code", Kind: "pi", Status: "working", PaneID: "w:p2"},
				{Name: "task-stage-ci", Kind: "pi", Status: "idle", PaneID: "w:p3"},
				{Name: "task-stage-rev", Kind: "pi", Status: "idle", PaneID: "w:p4"},
			}, nil
		},
		loadState: func() TickerState {
			return TickerState{
				PRs: map[string]PR{
					"task-stage-ci":     {Number: 51, State: "OPEN", URL: "https://github.com/example/repo/pull/51", Checks: []Check{{Name: "test", Status: "IN_PROGRESS"}}},
					"task-stage-rev":    {Number: 52, State: "OPEN", URL: "https://github.com/example/repo/pull/52", ReviewDecision: "REVIEW_REQUIRED", Checks: []Check{{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"}}},
					"task-stage-roll":   {Number: 53, State: "MERGED", URL: "https://github.com/example/repo/pull/53"},
					"task-stale-merged": {Number: 54, State: "MERGED", URL: "https://github.com/example/repo/pull/54"},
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

	// 1. Verify /inbox.json structured fields and ordering.
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /inbox.json = %d %q", jsonRec.Code, jsonRec.Body.String())
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}

	// Active Needs You sorted by priority + freshness (P1 15m before P1 2h before P2 5m).
	gotQ := make([]string, len(snap.Questions))
	for i, q := range snap.Questions {
		gotQ[i] = q.Bead
	}
	wantQ := []string{"task-q-p1-new", "task-q-p1-old", "task-q-p2"}
	if !slices.Equal(gotQ, wantQ) {
		t.Fatalf("active questions order = %v, want %v", gotQ, wantQ)
	}
	if snap.Questions[0].Age != "15m" || snap.Questions[1].Age != "2h" || snap.Questions[2].Age != "5m" {
		t.Fatalf("question ages = [%q %q %q], want [15m 2h 5m]", snap.Questions[0].Age, snap.Questions[1].Age, snap.Questions[2].Age)
	}

	// In Progress items: child progress (2/4 w-50) vs lifecycle stages.
	ipByID := make(map[string]inboxInProgressItem, len(snap.InProgress))
	for _, it := range snap.InProgress {
		ipByID[it.Bead] = it
	}
	if parent := ipByID["task-parent"]; parent.ChildProgress == nil || parent.ChildProgress.Done != 2 || parent.ChildProgress.Total != 4 || parent.ChildProgress.WidthBucket != 50 || parent.Stage != "" || parent.Age != "30m" {
		t.Fatalf("task-parent in_progress = %+v", parent)
	}
	for id, wantStage := range map[string]string{
		"task-stage-code": StageCoding,
		"task-stage-ci":   StageCI,
		"task-stage-rev":  StageReview,
		"task-stage-roll": StageRollout,
	} {
		it := ipByID[id]
		if it.Stage != wantStage || it.ChildProgress != nil {
			t.Errorf("%s: stage=%q child_progress=%+v, want stage=%q nil progress", id, it.Stage, it.ChildProgress, wantStage)
		}
	}

	// Stale / Triage items (>7d only) with close? vs prioritize signals.
	staleByID := make(map[string]inboxStaleTriageItem, len(snap.StaleTriage))
	for _, it := range snap.StaleTriage {
		staleByID[it.Bead] = it
	}
	if snap.FleetCounts.StaleTriage != 4 || len(snap.StaleTriage) != 4 {
		t.Fatalf("stale_triage count = %d (fleet_counts=%d), items=%+v", len(snap.StaleTriage), snap.FleetCounts.StaleTriage, snap.StaleTriage)
	}
	if it := staleByID["task-stale-merged"]; it.Signal != TriageSignalClose || it.Age != "10d" || !strings.Contains(it.Reason, "PR #54 merged") {
		t.Errorf("task-stale-merged = %+v", it)
	}
	if it := staleByID["task-stale-likely"]; it.Signal != TriageSignalClose || it.Age != "11d" {
		t.Errorf("task-stale-likely = %+v", it)
	}
	if it := staleByID["task-stale-needs"]; it.Signal != TriageSignalPrioritize || it.Age != "9d" {
		t.Errorf("task-stale-needs = %+v", it)
	}
	if it := staleByID["task-stale-open"]; it.Signal != TriageSignalPrioritize || it.Age != "12d" {
		t.Errorf("task-stale-open = %+v", it)
	}

	// 2. Verify /desk SSR HTML structurally with zero inline style/on* attributes.
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk?scope=questions", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	body := htmlRec.Body.String()

	qSec := parseHTMLSectionByMarker(t, body, `<section id="questions"`)
	var renderedQOrder []string
	for _, card := range qSec.findByClass("card") {
		if card.hasClass("parked") {
			continue
		}
		if id := card.Attrs["data-question-bead"]; id != "" {
			renderedQOrder = append(renderedQOrder, id)
		}
	}
	if !slices.Equal(renderedQOrder, wantQ) {
		t.Fatalf("SSR active question card order = %v, want %v", renderedQOrder, wantQ)
	}
	if qText := qSec.fullText(); !strings.Contains(qText, "15m") || !strings.Contains(qText, "2h") || !strings.Contains(qText, "5m") {
		t.Errorf("SSR #questions missing age badges: %q", qText)
	}

	ipSec := activityTestSection(t, s, "in-progress")
	ipText := ipSec.fullText()
	for _, want := range []string{"2/4 done", "coding", "CI", "review", "rollout", "30m"} {
		if !strings.Contains(ipText, want) {
			t.Errorf("SSR #in-progress missing %q in %q", want, ipText)
		}
	}
	if !strings.Contains(ipText, "Worker details") {
		t.Error("missing opt-in worker context")
	}
	staleSec := parseHTMLSectionByMarker(t, activityTestHTML(t, s, "stale-triage"), `<section id="stale-triage"`)
	staleCards := staleSec.findByClass("triage-card")
	if len(staleCards) != 4 {
		t.Fatalf("SSR #stale-triage card count = %d, want 4", len(staleCards))
	}
	staleText := staleSec.fullText()
	for _, want := range []string{"close?", "prioritize", "10d", "11d", "9d", "12d", "PR #54 merged"} {
		if !strings.Contains(staleText, want) {
			t.Errorf("SSR #stale-triage missing %q in %q", want, staleText)
		}
	}

	for name, sec := range map[string]*parsedHTMLNode{
		"questions":    qSec,
		"in-progress":  ipSec,
		"stale-triage": staleSec,
	} {
		sec.walkAll(func(n *parsedHTMLNode) {
			for attr := range n.Attrs {
				if attr == "style" || strings.HasPrefix(attr, "on") {
					t.Errorf("forbidden inline attribute %q on <%s> inside #%s", attr, n.Tag, name)
				}
			}
		})
	}
}

func TestTapDeskClientJSRuntimeVisibilityFlows(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	scriptPath := filepath.Join(t.TempDir(), "desk_visibility_runtime_test.mjs")
	harness := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const markdownJS = fs.readFileSync(process.argv[2], 'utf8');
const deskJS = fs.readFileSync(process.argv[3], 'utf8');

class MockText {
  constructor(text) { this.nodeType = 3; this.tagName = '#TEXT'; this.textContent = String(text); this.children = []; this.attrs = {}; }
}
class MockClassList {
  constructor(el) { this.el = el; this.set = new Set(); }
  add(...cs) { cs.forEach(c => this.set.add(c)); this.el._className = [...this.set].join(' '); }
  remove(...cs) { cs.forEach(c => this.set.delete(c)); this.el._className = [...this.set].join(' '); }
  toggle(c, force) {
    if (force === undefined) { this.set.has(c) ? this.set.delete(c) : this.set.add(c); }
    else if (force) this.set.add(c); else this.set.delete(c);
    this.el._className = [...this.set].join(' ');
  }
  contains(c) { return this.set.has(c); }
}
class MockEl {
  constructor(tag, id = '') {
    this.tagName = tag.toUpperCase();
    this.id = id;
    this.attrs = {};
    this.children = [];
    this.listeners = {};
    this.style = {};
    this._className = '';
    this.classList = new MockClassList(this);
    this.textContent = '';
    this.value = '';
    this.disabled = false;
    this.checked = false;
    this.scrollTop = 0;
    this.scrollHeight = 1000;
    this.clientHeight = 300;
  }
  set className(v) { this._className = v; this.classList.set = new Set(String(v).split(/\s+/).filter(Boolean)); }
  get className() { return this._className; }
  get firstChild() { return this.children[0] || null; }
  get childNodes() { return this.children; }
  appendChild(c) { this.children.push(c); return c; }
  removeChild(c) { const i = this.children.indexOf(c); if (i >= 0) this.children.splice(i, 1); return c; }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); }
  dispatch(ev, obj = {}) { (this.listeners[ev] || []).forEach(fn => fn({ preventDefault() {}, ...obj })); }
}
class MockStorage {
  constructor() { this.map = new Map(); }
  getItem(k) { return this.map.has(k) ? this.map.get(k) : null; }
  setItem(k, v) { this.map.set(k, String(v)); }
  removeItem(k) { this.map.delete(k); }
}
function dumpText(node) { return [node.textContent, ...node.children.map(dumpText)].filter(Boolean).join('\n'); }
function findByClass(node, cls, out = []) {
  if (node.classList?.contains(cls)) out.push(node);
  for (const c of node.children || []) findByClass(c, cls, out);
  return out;
}
function walkNodes(node, fn) {
  fn(node);
  for (const c of node.children || []) walkNodes(c, fn);
}
function makeStream() {
  return { body: { getReader() { return { read() { return new Promise(() => {}); } }; } } };
}
const flush = async () => { for (let i = 0; i < 8; i += 1) await new Promise(r => setTimeout(r, 5)); };

const byId = new Map();
const mk = (tag, id, cls = '') => {
  const e = new MockEl(tag, id);
  if (cls) e.className = cls;
  if (id) byId.set(id, e);
  return e;
};
const shell = mk('main', 'qm-shell');
shell.setAttribute('data-default-tab', 'inbox');
shell.setAttribute('data-active-tab', 'inbox');
mk('div', 'desk-panel');
mk('span', 'qm-desk-dot');
mk('a', 'qm-desk-pill');
mk('span', 'qm-desk-pill-state');
mk('span', 'desk-status-tag');
mk('span', 'desk-session-tag');
mk('div', 'desk-banners');
mk('div', 'delegations-pending');
mk('div', 'desk-timeline');
mk('button', 'desk-jump-latest');
mk('form', 'desk-composer');
mk('textarea', 'desk-input');
mk('button', 'desk-send-btn');
mk('button', 'desk-rotate-btn');
mk('button', 'desk-reconnect-btn');
mk('span', 'desk-composer-status');
mk('span', 'desk-draft-meta');
const ipPill = mk('a', 'qm-in-progress-pill', 'pill');
const ipCount = mk('span', 'qm-in-progress-count', 'n');
const ipHeadCount = mk('span', 'in-progress-head-count');
const ipList = mk('div', 'in-progress-list');
const stPill = mk('a', 'qm-stale-pill', 'pill');
const stCount = mk('span', 'qm-stale-count', 'n');
const stHeadCount = mk('span', 'stale-triage-head-count');
const stList = mk('div', 'stale-triage-list');

const xssTitle = '<script>alert("vis")</script><img src=x onerror=alert(1)>';
const xssReason = '"><svg onload=alert(2)></svg>';
const inboxPayload = {
  version: 1,
  fleet_counts: { in_progress: 2, stale_triage: 2 },
  in_progress: [
    {
      bead: 'task-ip-1',
      title: xssTitle,
      priority: 1,
      age: '30m',
      pr_number: 77,
      pr_url: 'javascript:alert(1)',
      child_progress: { done: 3, total: 5, width_bucket: 60, label: '3/5' },
    },
    {
      bead: 'task-ip-2',
      title: 'Verify review stage',
      priority: 2,
      stage: 'review',
      age: '2h',
      pr_number: 78,
      pr_url: 'https://github.com/example/repo/pull/78',
    },
  ],
  stale_triage: [
    {
      bead: 'task-st-1',
      title: 'Merged long ago',
      priority: 2,
      signal: 'close?',
      age: '10d',
      reason: xssReason,
      pr_number: 79,
      pr_url: 'javascript:alert(2)',
    },
    {
      bead: 'task-st-2',
      title: 'Old waiting task',
      priority: 1,
      signal: 'prioritize',
      age: '9d',
      reason: 'waiting on decision',
    },
  ],
};

const winListeners = {};
const sandbox = {
  console,
  URL,
  TextDecoder,
  TextEncoder,
  setTimeout,
  clearTimeout,
  setInterval: () => 1,
  clearInterval: () => {},
  AbortController,
  localStorage: new MockStorage(),
  sessionStorage: new MockStorage(),
  location: { hash: '#stale-triage', reload() {} },
  navigator: {},
  addEventListener(ev, fn) { (winListeners[ev] ||= []).push(fn); },
  document: {
    visibilityState: 'visible',
    activeElement: null,
    getElementById(id) { return byId.get(id) || null; },
    querySelectorAll() { return []; },
    createElement(tag) { return new MockEl(tag); },
    createTextNode(t) { return new MockText(t); },
    addEventListener() {},
  },
  fetch: async (url) => {
    if (url.startsWith('/desk/snapshot')) {
      return {
        status: 200,
        ok: true,
        text: async () => JSON.stringify({
          ok: true,
          snapshot: {
            stream_id: 's1', base_seq: 1, last_seq: 1, cursor: 's1:1',
            status: { alive: true, phase: 'idle', busy: false, session_id: 'ses-1' },
            events: [], inputs: [], uncertain_inputs: [],
            handoff_refs: [{ kind: 'delegation_done', id: 'dlg-vis-1', subject: 'task-ip-1' }],
            handoff_overflow: 0,
          },
        }),
      };
    }
    if (url === '/desk.json') {
      return { status: 200, ok: true, text: async () => JSON.stringify(inboxPayload) };
    }
    if (url.startsWith('/desk/events')) {
      return { status: 200, ok: true, ...makeStream() };
    }
    throw new Error('unexpected fetch: ' + url);
  },
};
sandbox.window = sandbox;
vm.runInNewContext(markdownJS + '\n' + deskJS, sandbox);
await flush();

// 1. #stale-triage hash switches mobile tab to fleet.
assert.equal(shell.getAttribute('data-active-tab'), 'fleet');

// 2. #in-progress updated via DOM with width-bucket class, stage badge, and safe URL filtering.
assert.equal(ipCount.textContent, '2');
assert.equal(ipHeadCount.textContent, '2');
assert.equal(ipPill.classList.contains('has'), true);
const fills = findByClass(ipList, 'vis-bar-fill');
assert.equal(fills.length, 1);
assert.equal(fills[0].classList.contains('w-60'), true);
const ipText = dumpText(ipList);
assert.ok(ipText.includes('3/5 done') && ipText.includes('review') && ipText.includes('30m') && ipText.includes(xssTitle));

// 3. #stale-triage updated via DOM with close? vs prioritize signals and XSS escaped as text.
assert.equal(stCount.textContent, '2');
assert.equal(stHeadCount.textContent, '2');
assert.equal(stPill.classList.contains('has-warn'), true);
const stText = dumpText(stList);
assert.ok(stText.includes('close?') && stText.includes('prioritize') && stText.includes('10d') && stText.includes(xssReason));

// 4. Zero inline style/on* attributes and zero javascript: hrefs across both rendered containers.
const allowedTags = new Set(['DIV', 'ARTICLE', 'SPAN', 'A', 'BUTTON', 'UL', 'LI', 'STRONG', '#TEXT']);
for (const root of [ipList, stList]) {
  walkNodes(root, (node) => {
    assert.ok(allowedTags.has(node.tagName), 'unexpected element tag: ' + node.tagName);
    for (const [k, v] of Object.entries(node.attrs || {})) {
      assert.ok(!k.toLowerCase().startsWith('on'), 'forbidden inline event attr: ' + k);
      assert.notEqual(k.toLowerCase(), 'style', 'forbidden inline style attr');
      if (k.toLowerCase() === 'href') {
        assert.ok(!String(v).toLowerCase().startsWith('javascript:'), 'unsafe href leaked: ' + v);
      }
    }
  });
}

process.exit(0);
`
	if err := os.WriteFile(scriptPath, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodeBin, scriptPath, filepath.Join("web", "inbox", "markdown.js"), filepath.Join("web", "inbox", "desk.js"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("desk.js visibility runtime harness failed: %v\n%s", err, string(out))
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

	// 1. GET & HEAD /desk serve SSR HTML cleanly (HEAD omits body); GET & HEAD /inbox, /inbox/, /desk/, / redirect 302 -> /desk.
	deskGet := doDeskReq(s, http.MethodGet, tapGuardName+"/desk?scope=attention", nil, nil, tapPhoneAddr)
	if deskGet.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d %q", deskGet.Code, deskGet.Body.String())
	}
	for _, want := range []string{
		`<title>Quartermaster Desk (3)</title>`,
		`<h1>Quartermaster Desk</h1>`,
		`rel="manifest" href="/desk/manifest.webmanifest"`,
		`href="/desk/icon.svg"`,
		`href="/desk">Refresh</a>`,
		`href="/desk.json">JSON</a>`,
		`/desk/plan/` + digest,
		`/desk/distill/` + prop.ID + `/approve`,
		`/desk/distill/` + prop.ID + `/dismiss`,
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

func TestTapDeskFiltersExpandAndAskSSRAndJSON(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	// Seed 6 milestones on api-10 to verify bounded projection (last 4 only) and evidence stripping.
	msDir := filepath.Join(stateDir, "cards", "api-10")
	if err := os.MkdirAll(msDir, 0o700); err != nil {
		t.Fatal(err)
	}
	syntheticTok := "ghp_" + "1234567890abcdef123456"
	var msBuf strings.Builder
	for i := 1; i <= 6; i++ {
		line, _ := json.Marshal(tapMilestoneCard{
			Version:  1,
			At:       fmt.Sprintf("11:0%d", i),
			Bead:     "api-10",
			Phase:    fmt.Sprintf("step-%d", i),
			Status:   "ok",
			Summary:  fmt.Sprintf("Completed milestone %d", i),
			Evidence: map[string]any{"raw_secret": syntheticTok},
		})
		msBuf.Write(line)
		msBuf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(msDir, "milestones.jsonl"), []byte(msBuf.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	dlgWithBead, err := CreateDelegation(DelegationRequest{
		Goal:      "Ship cache rollout",
		Bead:      "api-10",
		CreatedBy: "operator",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	dlgNoBead, err := CreateDelegation(DelegationRequest{
		Goal:      "General backlog review",
		CreatedBy: "operator",
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	notesSixLines := strings.Join([]string{
		"Note 1 older",
		"Note 2 older",
		"Note 3 kept",
		"Note 4 kept",
		"Note 5 kept",
		"Note 6 latest " + strings.Repeat("x", 240),
	}, "\n")

	cfg := defaultConfig()
	cfg.BranchPrefix = "op/"
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	activeBeads := []Bead{
		{
			ID:        "api-10",
			Status:    StatusInProgress,
			Priority:  1,
			Title:     "Cache implementation",
			Labels:    []string{"repo:gateway"},
			Notes:     notesSixLines,
			UpdatedAt: now.Add(-15 * time.Minute),
		},
		{
			ID:        "web-20",
			Status:    StatusNeedsMe,
			Priority:  1,
			Title:     "Approve nav tweaks",
			Labels:    []string{"repo:frontend"},
			Notes:     "QUESTION: Ship nav update?\nOPTIONS:\n1. Yes\n2. No\nPR: https://github.com/example/frontend/pull/205",
			UpdatedAt: now.Add(-10 * time.Minute),
		},
		{
			ID:        "ops-30",
			Status:    StatusInProgress,
			Priority:  2,
			Title:     "Merge ready PR",
			Labels:    []string{"repo:infra"},
			UpdatedAt: now.Add(-5 * time.Minute),
		},
	}

	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:    func() ([]Bead, error) { return activeBeads, nil },
		nonClosed: func() ([]Bead, error) { return activeBeads, nil },
		agents: func() ([]Agent, error) {
			return []Agent{
				{Name: "api-10", Kind: "pi", Status: "working", Backend: "rpc", PaneID: "w:p1"},
				{Name: "ops-30", Kind: "pi", Status: "idle", PaneID: "w:p2"},
			}, nil
		},
		loadState: func() TickerState {
			return TickerState{
				PRs: map[string]PR{
					"api-10": {
						Number:         101,
						State:          "OPEN",
						URL:            "https://github.com/example/gateway/pull/101",
						ReviewDecision: "REVIEW_REQUIRED",
						Checks: []Check{
							{Name: "unit", Status: "COMPLETED", Conclusion: "SUCCESS"},
							{Name: "lint", Status: "IN_PROGRESS"},
						},
					},
					"ops-30": {
						Number:         303,
						Title:          "Ready infra PR",
						State:          "OPEN",
						URL:            "https://github.com/example/infra/pull/303",
						Head:           "op/ops-30-ready",
						HeadSHA:        "0123456789abcdef0123456789abcdef01234567",
						ReviewDecision: "APPROVED",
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
		},
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: ListDelegations,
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

	// 1. Verify /desk.json enriched snapshot fields are populated and bounded.
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d %q", jsonRec.Code, jsonRec.Body.String())
	}
	if strings.Contains(jsonRec.Body.String(), syntheticTok) {
		t.Fatal("milestone evidence secret leaked into /desk.json")
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}

	var apiIP inboxInProgressItem
	for _, it := range snap.InProgress {
		if it.Bead == "api-10" {
			apiIP = it
		}
	}
	if apiIP.Repo != "gateway" {
		t.Errorf("api-10 in_progress repo = %q, want gateway", apiIP.Repo)
	}
	if !strings.Contains(apiIP.WorkerSummary, "pi working (rpc)") {
		t.Errorf("api-10 worker_summary = %q, want pi working (rpc)", apiIP.WorkerSummary)
	}
	if len(apiIP.Milestones) != inboxRowMaxMilestones || apiIP.Milestones[0].Phase != "step-3" || apiIP.Milestones[3].Phase != "step-6" {
		t.Errorf("api-10 milestones = %+v, want last 4 (step-3..step-6)", apiIP.Milestones)
	}
	if len(apiIP.RecentNotes) != inboxRowMaxNotes || apiIP.RecentNotes[0] != "Note 3 kept" {
		t.Errorf("api-10 recent_notes = %+v, want last 4 starting at Note 3 kept", apiIP.RecentNotes)
	}
	if len([]rune(apiIP.RecentNotes[3])) > inboxRowNoteMaxRunes+1 {
		t.Errorf("api-10 latest note not bounded: len=%d", len([]rune(apiIP.RecentNotes[3])))
	}
	if apiIP.PRChecks == nil || apiIP.PRChecks.State != "open" || apiIP.PRChecks.Passing != 1 || apiIP.PRChecks.Pending != 1 || !strings.Contains(apiIP.PRChecks.Summary, "1 running") {
		t.Errorf("api-10 pr_checks = %+v", apiIP.PRChecks)
	}

	var apiFleet inboxFleetThread
	for _, it := range snap.Fleet {
		if it.Bead == "api-10" {
			apiFleet = it
		}
	}
	if apiFleet.Repo != "gateway" || len(apiFleet.Milestones) != inboxRowMaxMilestones || len(apiFleet.RecentNotes) != inboxRowMaxNotes || apiFleet.PRChecks == nil {
		t.Errorf("api-10 fleet enrichment incomplete: %+v", apiFleet)
	}

	if len(snap.Questions) != 1 || snap.Questions[0].Repo != "frontend" || snap.Questions[0].PRNumber != 205 {
		t.Errorf("questions enrichment = %+v", snap.Questions)
	}

	dlgByID := map[string]inboxDelegation{}
	for _, d := range snap.Delegations {
		dlgByID[d.ID] = d
	}
	if dlgByID[dlgWithBead.ID].Repo != "gateway" || dlgByID[dlgWithBead.ID].PRNumber != 101 {
		t.Errorf("delegation with bead context = %+v", dlgByID[dlgWithBead.ID])
	}
	if dlgByID[dlgNoBead.ID].Repo != "" || dlgByID[dlgNoBead.ID].PRNumber != 0 {
		t.Errorf("delegation without bead context = %+v", dlgByID[dlgNoBead.ID])
	}

	// 2. Verify /desk SSR HTML renders filter hosts, expandable rows, and Ask buttons structurally.
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	// Attention leads with the Catch-up queue and no longer repeats the
	// source panels; each panel keeps its filter host under its own scope.
	body := activityTestHTML(t, s, "questions") + activityTestHTML(t, s, "ready") + activityTestHTML(t, s, "delegations")
	if att := activityTestHTML(t, s, "attention"); strings.Contains(att, `<section id="questions"`) {
		t.Error("Attention repeats the Questions panel below the Catch-up queue")
	}

	for _, secID := range []string{"questions", "delegations"} {
		sec := parseHTMLSectionByMarker(t, body, `<section id="`+secID+`"`)
		hosts := sec.findByClass("sec-filter-host")
		if len(hosts) != 1 || hosts[0].Attrs["data-filter-section"] != secID {
			t.Errorf("#%s missing .sec-filter-host: %+v", secID, hosts)
		}
	}

	// Worker context is a native opt-in disclosure in both filtered timelines.
	for _, scope := range []string{"in-progress", "fleet"} {
		sec := activityTestSection(t, s, scope)
		if len(sec.findByClass("ga-worker")) == 0 || len(sec.findByClass("row-ask-btn")) == 0 {
			t.Fatalf("%s missing opt-in worker actions", scope)
		}
		txt := sec.fullText()
		for _, want := range []string{"pi working (rpc)", "Completed milestone 6", "Note 3 kept"} {
			if !strings.Contains(txt, want) {
				t.Errorf("%s missing %q", scope, want)
			}
		}
	}

	// Ask buttons exist on #questions, #ready, and ONLY on delegations with a task/bead ID.
	qSec := parseHTMLSectionByMarker(t, body, `<section id="questions"`)
	if got := qSec.findByClass("row-ask-btn"); len(got) != 1 || got[0].Attrs["data-ask-bead"] != "web-20" {
		t.Errorf("#questions ask buttons = %+v", got)
	}
	readySec := parseHTMLSectionByMarker(t, body, `<section id="ready"`)
	if got := readySec.findByClass("row-ask-btn"); len(got) != 1 || got[0].Attrs["data-ask-bead"] != "ops-30" {
		t.Errorf("#ready ask buttons = %+v", got)
	}
	dlgSec := parseHTMLSectionByMarker(t, body, `<section id="delegations"`)
	if got := dlgSec.findByClass("row-ask-btn"); len(got) != 1 || got[0].Attrs["data-ask-bead"] != "api-10" {
		t.Errorf("#delegations ask buttons = %+v, want only api-10 (not bead-less delegation)", got)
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
	body := htmlRec.Body.String()
	if !strings.Contains(body, `data-autonomy-catalog="`) {
		t.Fatal("SSR HTML missing data-autonomy-catalog attribute on #qm-shell")
	}
	for _, secID := range []string{"questions", "ready", "in-progress", "fleet"} {
		sec := activityTestSection(t, s, secID)
		btns := sec.findByClass("autonomy-badge-btn")
		if len(btns) == 0 {
			t.Fatalf("#%s missing clickable .autonomy-badge-btn", secID)
		}
		for _, btn := range btns {
			if btn.Tag != "button" || btn.Attrs["type"] != "button" ||
				btn.Attrs["data-autonomy-section"] != map[string]string{"in-progress": "fleet", "fleet": "fleet", "questions": "questions", "ready": "ready"}[secID] ||
				btn.Attrs["data-autonomy-bead"] == "" ||
				btn.Attrs["aria-haspopup"] != "dialog" ||
				btn.Attrs["aria-expanded"] != "false" {
				t.Errorf("#%s malformed autonomy badge button: tag=%q attrs=%+v", secID, btn.Tag, btn.Attrs)
			}
		}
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

	// Verify SSR HTML renders inline Close, model/quota badges, Nudge, and Ready PR quick action.
	htmlRec := inboxRequest(s, http.MethodGet, "/desk", "", tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d %s", htmlRec.Code, htmlRec.Body.String())
	}
	html := htmlRec.Body.String() + activityTestHTML(t, s, "attention") + activityTestHTML(t, s, "questions") + activityTestHTML(t, s, "fleet") + activityTestHTML(t, s, "stale-triage")
	for _, want := range []string{
		`data-close-bead="stale-1" data-close-section="stale-triage"`,
		`data-close-bead="q-close" data-close-section="questions"`,
		`openai-codex/gpt-5.4`,
		`anthropic/claude-opus-4-6`,
		`worker-model-tag`,
		`worker-quota-tag`,
		`data-nudge-bead="w-retry"`,
		`data-nudge-bead="w-bare"`,
		`data-ready-merge-bead="pr-ready" data-ready-merge-pr="314"`,
		`Ask Desk to merge / roll out`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("GET /desk HTML missing %q", want)
		}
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
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk?scope=goals", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	body := htmlRec.Body.String()
	for _, want := range []string{`qmDeskTaskLinks`, `data-task-index="`, `href="/desk/tasks/t-vwxyz"`} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /desk missing %q", want)
		}
	}
}

func TestTapDeskCollapsibleSidebarSSR(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	dActive, err := CreateDelegation(DelegationRequest{Goal: "Ship sidebar nav", Bead: "task-ip", CreatedBy: "operator"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TransitionDelegation(dActive.ID, DelegationRunning, "Working", "coordinator", now); err != nil {
		t.Fatal(err)
	}

	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	beads := []Bead{
		{ID: "task-q-act", Status: StatusNeedsMe, Title: "Active decision", Priority: 1, UpdatedAt: now, Notes: "QUESTION: Proceed?\nOPTIONS:\n1. Yes\n2. No"},
		{ID: "task-q-park", Status: StatusNeedsMe, Title: "Snoozed decision", Priority: 2, UpdatedAt: now, Notes: "QUESTION: Later?\nOPTIONS:\n1. Yes"},
		{ID: "task-ip", Status: StatusInProgress, Title: "In-progress work", Priority: 2, UpdatedAt: now},
		{ID: "task-stale", Status: StatusOpen, Title: "Old open item", Priority: 3, UpdatedAt: now.Add(-10 * 24 * time.Hour), CreatedAt: now.Add(-10 * 24 * time.Hour)},
	}

	makeServer := func(snooze SnoozeState) *tapServer {
		t.Helper()
		s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
			active: func() ([]Bead, error) { return beads, nil },
			agents: func() ([]Agent, error) {
				return []Agent{{Name: "task-ip", Kind: "pi", Status: "working", PaneID: "w1:p1"}}, nil
			},
			loadState:       func() TickerState { return TickerState{} },
			loadSnooze:      func() SnoozeState { return snooze },
			listDelegations: ListDelegations,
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
		return s
	}

	// Case 1: With 1 active question and 1 parked (snoozed) question.
	sParked := makeServer(SnoozeState{
		Beads: map[string]SnoozeEntry{
			"task-q-park": {Until: now.Add(2 * time.Hour)},
		},
	})
	rec := doDeskReq(sParked, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", rec.Code)
	}
	html := rec.Body.String()

	hdrStart := strings.Index(html, `<header class="app-header">`)
	hdrEnd := strings.Index(html, `</header>`)
	if hdrStart < 0 || hdrEnd < hdrStart {
		t.Fatalf("GET /desk missing <header class=\"app-header\">")
	}
	headerHTML := html[hdrStart:hdrEnd]
	for _, forbidden := range []string{`<nav class="badges"`, `class="badges"`, `id="qm-desk-pill"`, `id="qm-in-progress-pill"`, `href="/desk?scope=questions#activity"`} {
		if strings.Contains(headerHTML, forbidden) {
			t.Errorf("header still contains removed pill row fragment %q", forbidden)
		}
	}
	for _, wantHdr := range []string{
		`id="qm-sidebar-toggle"`,
		`aria-expanded="false"`,
		`aria-controls="qm-sidebar"`,
		`id="qm-sidebar-toggle-badge"`,
		`data-needs-you-count="1"`,
	} {
		if !strings.Contains(headerHTML, wantHdr) {
			t.Errorf("header missing %q", wantHdr)
		}
	}

	wsStart := strings.Index(html, `<div id="qm-workspace" class="qm-workspace">`)
	shellStart := strings.Index(html, `<main id="qm-shell"`)
	if wsStart < 0 || shellStart < wsStart {
		t.Fatalf("GET /desk missing workspace/sidebar wrapper before <main id=\"qm-shell\">")
	}
	sidebarHTML := html[wsStart:shellStart]
	for _, wantSide := range []string{
		`id="qm-sidebar-backdrop"`,
		`<aside id="qm-sidebar" class="qm-sidebar" aria-label="Workspace navigation">`,
		`id="qm-sidebar-close"`,
		`<nav id="qm-sidebar-nav" class="qm-sidebar-nav" aria-label="Workspace sections">`,
		`id="qm-desk-pill"`,
		`id="qm-desk-pill-state"`,
		`href="#desk"`,
		`id="qm-prompts-pill"`,
		`id="qm-prompts-count"`,
		`href="/desk?scope=prompts#activity"`,
		`id="qm-questions-pill"`,
		`id="qm-questions-count"`,
		`href="/desk?scope=questions#activity"`,
		`id="qm-parked-pill" class="pill qm-nav-item" href="/desk?scope=parked#activity"`,
		`id="qm-parked-count" class="n">1</span>`,
		`id="qm-plans-pill"`,
		`id="qm-plans-count"`,
		`href="/desk?scope=plans#activity"`,
		`id="qm-proposals-pill"`,
		`id="qm-proposals-count"`,
		`href="/desk?scope=proposals#activity"`,
		`id="qm-ready-pill"`,
		`id="qm-ready-count"`,
		`href="/desk?scope=ready#activity"`,
		`id="qm-in-progress-pill"`,
		`id="qm-in-progress-count" class="n">1</span>`,
		`href="/desk?scope=in-progress#activity"`,
		`id="qm-stale-pill"`,
		`id="qm-stale-count" class="n">1</span>`,
		`href="/desk?scope=stale-triage#activity"`,
		`id="qm-delegations-pill"`,
		`id="qm-delegations-count" class="n">1</span>`,
		`href="/desk?scope=delegations#activity"`,
		`id="qm-fleet-pill"`,
		`id="qm-fleet-count"`,
		`href="/desk?scope=fleet#activity"`,
	} {
		if !strings.Contains(sidebarHTML, wantSide) {
			t.Errorf("sidebar HTML missing %q", wantSide)
		}
	}

	// Verify embedded JS & reclaimed header CSS are present in the page.
	for _, wantAsset := range []string{
		`qmDeskSidebar`,
		`--header-h:56px`,
		`--sidebar-w:212px`,
		`top:calc(var(--header-h) + 12px)`,
	} {
		if !strings.Contains(html, wantAsset) {
			t.Errorf("GET /desk missing embedded sidebar asset fragment %q", wantAsset)
		}
	}
	if strings.Contains(html, `.badges{`) {
		t.Errorf("GET /desk still embeds legacy .badges header CSS")
	}

	// Case 2: With 0 parked questions, #qm-parked-pill stays in DOM with .hidden class and toggle badge reflects 2 active questions.
	sNoParked := makeServer(SnoozeState{})
	rec2 := doDeskReq(sNoParked, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /desk (no parked) = %d", rec2.Code)
	}
	html2 := rec2.Body.String()
	if !strings.Contains(html2, `id="qm-parked-pill" class="pill qm-nav-item hidden" href="/desk?scope=parked#activity"`) {
		t.Errorf("expected #qm-parked-pill to be hidden when parked count is 0")
	}
	if !strings.Contains(html2, `data-needs-you-count="2"`) {
		t.Errorf("expected toggle badge count 2 when both questions are active")
	}
}
