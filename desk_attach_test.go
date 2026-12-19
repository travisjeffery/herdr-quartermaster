package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func attachTypeKeys(m *deskAttachModel, s string) {
	for _, r := range s {
		_ = m.HandleKey(string(r))
	}
}

func TestDeskAttachSplitKeysAndBracketedPaste(t *testing.T) {
	// Split UTF-8 rune across reads + CSI sequence + Alt-Enter + trailing lone ESC deferred in rest.
	raw := []byte("a\xe2\x80") // incomplete '…' (E2 80 A6)
	keys, rest := deskAttachSplitKeys(raw)
	if !slices.Equal(keys, []string{"a"}) || string(rest) != "\xe2\x80" {
		t.Fatalf("partial utf8: keys=%q rest=%x", keys, rest)
	}
	keys, rest = deskAttachSplitKeys(append(rest, 0xa6, 0x1b, '\r', 0x1b, '[', '5', '~', 0x1b))
	want := []string{"…", "\x1b\r", "\x1b[5~"}
	if !slices.Equal(keys, want) || string(rest) != "\x1b" {
		t.Fatalf("combined split: keys=%q want=%q rest=%q", keys, want, rest)
	}

	// Trailing lone ESC reassembles with continuation bytes across read boundaries:
	// split bracketed-paste end (\x1b + [201~), split arrow (\x1b + [A), split Alt+Enter (\x1b + \r).
	for _, tc := range []struct {
		cont string
		want string
	}{
		{"[201~", "\x1b[201~"},
		{"[A", "\x1b[A"},
		{"\r", "\x1b\r"},
	} {
		_, partial := deskAttachSplitKeys([]byte{0x1b})
		if string(partial) != "\x1b" {
			t.Fatalf("lone ESC not deferred: %q", partial)
		}
		got, rem := deskAttachSplitKeys(append(partial, []byte(tc.cont)...))
		if !slices.Equal(got, []string{tc.want}) || len(rem) != 0 {
			t.Fatalf("reassemble ESC+%q: got=%q rem=%q", tc.cont, got, rem)
		}
	}

	// Incomplete CSI sequence held in rest until final byte arrives.
	keys, rest = deskAttachSplitKeys([]byte("\x1b[200"))
	if len(keys) != 0 || string(rest) != "\x1b[200" {
		t.Fatalf("partial csi: keys=%q rest=%q", keys, rest)
	}
	keys, rest = deskAttachSplitKeys(append(rest, '~'))
	if !slices.Equal(keys, []string{"\x1b[200~"}) || len(rest) != 0 {
		t.Fatalf("completed csi: keys=%q rest=%q", keys, rest)
	}

	// Unknown Alt+<key> chords stay whole and never detach an idle client or inject stray text.
	keys, rest = deskAttachSplitKeys([]byte("\x1bb\x1bf\x1b\x7f"))
	if !slices.Equal(keys, []string{"\x1bb", "\x1bf", "\x1b\x7f"}) || len(rest) != 0 {
		t.Fatalf("alt chords: keys=%q rest=%q", keys, rest)
	}
	mAlt := newDeskAttachModel("tty-alt", false)
	for _, k := range []string{"\x1bb", "\x1bf"} {
		mAlt.HandleKey(k)
		if mAlt.quit || mAlt.draft.Text != "" {
			t.Fatalf("idle alt chord %q mutated state: quit=%v draft=%q", k, mAlt.quit, mAlt.draft.Text)
		}
	}
	attachTypeKeys(mAlt, "hello world")
	mAlt.HandleKey("\x1b\x7f")
	if mAlt.draft.Text != "hello " {
		t.Fatalf("Alt+Backspace draft = %q, want %q", mAlt.draft.Text, "hello ")
	}

	// Bracketed paste inserts newlines verbatim instead of submitting.
	m := newDeskAttachModel("tty-paste", false)
	for _, k := range []string{"\x1b[200~", "l", "1", "\r", "l", "2", "\x1b[201~"} {
		if act := m.HandleKey(k); act.Kind != deskAttachActionNone {
			t.Fatalf("paste key %q triggered action %+v", k, act)
		}
	}
	if m.draft.Text != "l1\nl2" || m.inPaste {
		t.Fatalf("draft after paste = %q inPaste=%v", m.draft.Text, m.inPaste)
	}

	// Ctrl-C is NEVER swallowed by bracketed paste mode (prevents permanent lockout).
	mLock := newDeskAttachModel("tty-paste-ctrlc", false)
	mLock.HandleKey("\x1b[200~")
	mLock.HandleKey("a")
	if !mLock.inPaste {
		t.Fatal("expected inPaste=true")
	}
	mLock.HandleKey("\x03") // exits paste mode and arms confirmDetach
	if mLock.inPaste {
		t.Fatal("Ctrl-C did not exit bracketed paste mode")
	}
	mLock.HandleKey("\x03") // second Ctrl-C detaches cleanly
	if !mLock.quit {
		t.Fatal("second Ctrl-C did not detach after exiting paste mode")
	}
}

func TestDeskAttachModelLiveTurnAndRendering(t *testing.T) {
	m := newDeskAttachModel("tty-client-1", false)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }

	m.ApplySnapshot(DeskDaemonSnapshot{
		StreamID: "dstream-abc123",
		BaseSeq:  1,
		LastSeq:  1,
		Cursor:   "dstream-abc123:1",
		Status: DeskDaemonStatus{
			Alive:     true,
			Phase:     deskDaemonPhaseIdle,
			SessionID: "sess-1",
			StreamID:  "dstream-abc123",
		},
		Events: []DeskUIEvent{
			{Seq: 1, StreamID: "dstream-abc123", At: now, Kind: DeskUIEventDaemonNotice, Reason: "started", Notice: "desk daemon ready"},
		},
	})
	m.ApplyConnState(deskAttachConnLive, "")

	// Stream a full turn with every event kind, including a credential-like
	// tool summary and an ANSI escape attempt to verify sanitization/redaction.
	seq := int64(2)
	emit := func(ev DeskUIEvent) {
		ev.Seq = seq
		ev.StreamID = "dstream-abc123"
		ev.At = now.Add(time.Duration(seq) * time.Second)
		seq++
		if reset := m.ApplyLiveEvent(ev); reset {
			t.Fatalf("unexpected stream_id reset on seq %d", ev.Seq)
		}
	}

	emit(DeskUIEvent{Kind: DeskUIEventInputAdmitted, InputID: "in-1", ClientID: "tty-client-1", InputState: DeskInputAdmitted, Text: "check status"})
	if got := m.Render(110, 32, now); !strings.Contains(got, "[admitted]") {
		t.Fatalf("missing [admitted] badge:\n%s", got)
	}

	emit(DeskUIEvent{Kind: DeskUIEventInputState, InputID: "in-1", InputState: DeskInputAccepted})
	if got := m.Render(110, 32, now); !strings.Contains(got, "[running]") {
		t.Fatalf("missing [running] badge:\n%s", got)
	}

	emit(DeskUIEvent{Kind: DeskUIEventTurnStart, TurnID: "turn-1", InputID: "in-1"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantThinkingDelta, TurnID: "turn-1", Delta: "analyzing logs\nchecking tests"})
	emit(DeskUIEvent{Kind: DeskUIEventToolStart, TurnID: "turn-1", ToolCallID: "tc-1", ToolName: "bash", ToolSummary: "echo ok"})
	emit(DeskUIEvent{Kind: DeskUIEventToolUpdate, TurnID: "turn-1", ToolCallID: "tc-1", ToolName: "bash", ToolSummary: "running Bearer supersecrettoken123456"})
	emit(DeskUIEvent{Kind: DeskUIEventToolEnd, TurnID: "turn-1", ToolCallID: "tc-1", ToolName: "bash", ToolSummary: "\x1b[31mfinished\x1b[0m Bearer supersecrettoken123456"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantTextDelta, TurnID: "turn-1", Delta: "All checks "})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantTextDelta, TurnID: "turn-1", Delta: "are green."})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantMessage, TurnID: "turn-1", Text: "All checks are green.", Provider: "prov", Model: "mod-1"})
	emit(DeskUIEvent{Kind: DeskUIEventTurnEnd, TurnID: "turn-1", InputID: "in-1"})
	emit(DeskUIEvent{Kind: DeskUIEventInputState, InputID: "in-1", InputState: DeskInputCompleted})

	// Additional durable state badges: rejected -> failed, uncertain -> uncertain, reconciled -> reconciled.
	emit(DeskUIEvent{Kind: DeskUIEventInputAdmitted, InputID: "in-fail", Text: "bad prompt"})
	emit(DeskUIEvent{Kind: DeskUIEventInputState, InputID: "in-fail", InputState: DeskInputRejected, Error: true, Notice: "provider rejected"})
	emit(DeskUIEvent{Kind: DeskUIEventInputAdmitted, InputID: "in-unc", Text: "crashed prompt"})
	emit(DeskUIEvent{Kind: DeskUIEventInputState, InputID: "in-unc", InputState: DeskInputUncertain, Error: true, Notice: "pi exited"})
	if len(m.uncertain) != 1 || m.uncertain[0].InputID != "in-unc" {
		t.Fatalf("uncertain list = %+v", m.uncertain)
	}
	uncView := m.Render(120, 48, now)
	if !strings.Contains(uncView, "[uncertain]") || !strings.Contains(uncView, "awaiting /reconcile") {
		t.Fatalf("missing uncertain badge/banner:\n%s", uncView)
	}
	emit(DeskUIEvent{Kind: DeskUIEventInputState, InputID: "in-unc", InputState: DeskInputReconciled, Reason: "acknowledged"})
	if len(m.uncertain) != 0 {
		t.Fatalf("uncertain list not cleared after reconciled: %+v", m.uncertain)
	}

	// Render-only handoff_refs, desk_ack, and session_rotated divider.
	emit(DeskUIEvent{
		Kind:         DeskUIEventHandoffRefs,
		Refs:         []DeskHandoffRef{{Kind: "delegation_done", ID: "dlg-111122223333", Subject: "task-9"}},
		RefsOverflow: 2,
	})
	handoffView := m.Render(120, 48, now)
	if !strings.Contains(handoffView, "handoff (render-only") || !strings.Contains(handoffView, "dlg-111122223333") || !strings.Contains(handoffView, "+2 more") {
		t.Fatalf("missing handoff card:\n%s", handoffView)
	}
	emit(DeskUIEvent{Kind: DeskUIEventDeskAck, AckIDs: []string{"dlg-111122223333"}, Notice: "acknowledged dlg-111122223333"})
	emit(DeskUIEvent{Kind: DeskUIEventSessionRotated, OldSessionID: "sess-1", NewSessionID: "sess-2", Reason: "manual"})

	// Responses-only by default: thinking and tool rows are hidden while
	// responses, user badges, handoffs, acks, rotations, and notices remain visible.
	defaultFrame := m.Render(120, 80, now)
	for _, want := range []string{
		"[done]",
		"[failed]",
		"[reconciled]",
		"All checks are green.",
		"prov/mod-1",
		"ack acknowledged dlg-111122223333",
		"context rotated: sess-1 → sess-2 (manual)",
		"desk daemon ready",
	} {
		if !strings.Contains(defaultFrame, want) {
			t.Errorf("default responses-only frame missing %q:\n%s", want, defaultFrame)
		}
	}
	for _, hidden := range []string{"▸ thinking", "▾ thinking", "✓ tool bash (done)", "supersecrettoken123456", "analyzing logs"} {
		if strings.Contains(defaultFrame, hidden) {
			t.Fatalf("default responses-only frame leaked %q:\n%s", hidden, defaultFrame)
		}
	}

	// Reveal full activity with Ctrl-O -> collapsed thinking and redacted tool row appear.
	m.HandleKey("\x0f")
	frame := m.Render(120, 80, now)
	for _, want := range []string{
		"[done]",
		"[failed]",
		"[reconciled]",
		"▸ thinking",
		"✓ tool bash (done)",
		"[redacted]",
		"All checks are green.",
		"prov/mod-1",
		"ack acknowledged dlg-111122223333",
		"context rotated: sess-1 → sess-2 (manual)",
		"desk daemon ready",
	} {
		if !strings.Contains(frame, want) {
			t.Errorf("full-activity frame missing %q:\n%s", want, frame)
		}
	}
	if strings.Contains(frame, "supersecrettoken123456") {
		t.Fatalf("secret leaked in rendered frame:\n%s", frame)
	}
	if strings.Contains(frame, "analyzing logs") {
		t.Fatalf("collapsed thinking unexpectedly expanded full first line:\n%s", frame)
	}

	// Toggle thinking with Ctrl-T -> expanded muted thinking appears.
	m.HandleKey("\x14")
	expanded := m.Render(120, 80, now)
	if !strings.Contains(expanded, "▾ thinking") || !strings.Contains(expanded, "analyzing logs") {
		t.Fatalf("expanded thinking missing content:\n%s", expanded)
	}

	// Compact and tiny terminal dimensions never panic.
	for _, dim := range [][2]int{{10, 4}, {20, 7}, {40, 8}, {80, 14}} {
		out := m.Render(dim[0], dim[1], now)
		if out == "" {
			t.Fatalf("empty render for %dx%d", dim[0], dim[1])
		}
	}

	// Scrolling up pauses follow; Ctrl-G resumes live tail.
	m.Render(120, 14, now)
	m.HandleKey("\x1b[5~") // PgUp
	if m.stickToBottom {
		t.Fatal("PgUp did not disengage stickToBottom")
	}
	m.HandleKey("\x07") // Ctrl-G
	if !m.stickToBottom {
		t.Fatal("Ctrl-G did not restore stickToBottom")
	}
}

func TestDeskAttachDraftPreservationAndIdempotentRetry(t *testing.T) {
	m := newDeskAttachModel("tty-draft", false)
	nextID := 0
	m.newID = func() string {
		nextID++
		return fmt.Sprintf("tty-draft-%d", nextID)
	}

	attachTypeKeys(m, "keep this unsent draft")
	origID := m.draft.InputID
	if origID == "" || validDeskInputID(origID) != nil {
		t.Fatalf("invalid generated input_id: %q", origID)
	}

	// Incoming stream events, reconnects, snapshot resets, and context rotations
	// must never alter or clear the unsent draft or its stable input_id.
	m.ApplyLiveEvent(DeskUIEvent{Seq: 1, StreamID: "s1", Kind: DeskUIEventInputAdmitted, InputID: "other-1", Text: "from web"})
	m.ApplyConnState(deskAttachConnReconnecting, "socket dropped")
	m.ApplyResetRequired("slow_consumer")
	m.ApplySnapshot(DeskDaemonSnapshot{
		StreamID: "s2",
		BaseSeq:  1,
		LastSeq:  5,
		Status:   DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, SessionID: "sess-new"},
	})
	m.ApplyLiveEvent(DeskUIEvent{Seq: 6, StreamID: "s2", Kind: DeskUIEventSessionRotated, OldSessionID: "sess-old", NewSessionID: "sess-new", Reason: "manual"})

	if m.draft.Text != "keep this unsent draft" || m.draft.InputID != origID {
		t.Fatalf("draft mutated across stream/resync/rotate: text=%q id=%q (want id=%q)", m.draft.Text, m.draft.InputID, origID)
	}

	// First submit attempt fails with a transport timeout -> draft & input_id preserved.
	act1 := m.HandleKey("\r")
	if act1.Kind != deskAttachActionSubmit || act1.InputID != origID || act1.Text != "keep this unsent draft" {
		t.Fatalf("first submit action = %+v, want input_id=%q", act1, origID)
	}
	m.ApplySubmitResult(act1.InputID, act1.Text, DeskInputRecord{}, false, context.DeadlineExceeded)
	if m.draft.Text != "keep this unsent draft" || m.draft.InputID != origID || !m.draft.RetryReady() {
		t.Fatalf("failed submit did not preserve retry state: %+v", m.draft)
	}

	// Retry sends the EXACT same input_id -> daemon deduplicates -> composer clears cleanly.
	act2 := m.HandleKey("\r")
	if act2.Kind != deskAttachActionSubmit || act2.InputID != origID || act2.Text != "keep this unsent draft" {
		t.Fatalf("retry submit action = %+v, want identical input_id=%q", act2, origID)
	}
	m.ApplySubmitResult(act2.InputID, act2.Text, DeskInputRecord{
		InputID: origID, Text: "keep this unsent draft", State: DeskInputAdmitted,
	}, true, nil)
	if m.draft.Text != "" || m.draft.InputID != "" || !strings.Contains(m.statusMsg, "deduped") {
		t.Fatalf("deduped retry did not clear draft cleanly: draft=%+v status=%q", m.draft, m.statusMsg)
	}

	// Editing a failed draft rotates input_id so a modified payload cannot 409-collide.
	attachTypeKeys(m, "draft v1")
	idV1 := m.draft.InputID
	act3 := m.HandleKey("\r")
	m.ApplySubmitResult(act3.InputID, act3.Text, DeskInputRecord{}, false, errors.New("temporary error"))
	attachTypeKeys(m, " edited")
	if m.draft.InputID == idV1 || m.draft.InputID == "" {
		t.Fatalf("editing after failed attempt kept old input_id %q", m.draft.InputID)
	}
	if m.draft.RetryReady() {
		t.Fatal("edited draft should no longer be marked RetryReady for previous attempt")
	}

	// Literal slash escape ("//hello") submits "/hello" and clears composer on success.
	m.draft.Clear()
	attachTypeKeys(m, "//hello")
	actSlash := m.HandleKey("\r")
	if actSlash.Kind != deskAttachActionSubmit || actSlash.Text != "/hello" {
		t.Fatalf("escaped slash action = %+v, want submit text=/hello", actSlash)
	}
	m.ApplySubmitResult(actSlash.InputID, actSlash.Text, DeskInputRecord{
		InputID: actSlash.InputID, Text: "/hello", State: DeskInputAdmitted,
	}, false, nil)
	if m.draft.Text != "" {
		t.Fatalf("escaped slash draft not cleared: %q", m.draft.Text)
	}
}

func TestDeskAttachSlashCommandsAndAuthorityWall(t *testing.T) {
	m := newDeskAttachModel("tty-cmd", false)
	m.alive = true
	m.phase = deskDaemonPhaseIdle
	m.generation = "gen-42"
	m.uncertain = []DeskInputRecord{{InputID: "in-unc-1", Text: "retry me carefully", State: DeskInputUncertain}}

	// /new -> op:rotate (fresh=true by default)
	attachTypeKeys(m, "/new clean topic")
	act := m.HandleKey("\r")
	if act.Kind != deskAttachActionRotate || !act.Fresh || act.Reason != "clean topic" || act.Generation != "gen-42" {
		t.Fatalf("/new action = %+v", act)
	}

	// /new --resume
	attachTypeKeys(m, "/new --resume after restart")
	act = m.HandleKey("\r")
	if act.Kind != deskAttachActionRotate || act.Fresh || act.Reason != "after restart" {
		t.Fatalf("/new --resume action = %+v", act)
	}

	// /reconcile (list, reconcile with positional/flag args, and copy)
	attachTypeKeys(m, "/reconcile")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionListUncertain {
		t.Fatalf("/reconcile action = %+v", act)
	}
	attachTypeKeys(m, "/reconcile in-unc-1 --note verified manually")
	act = m.HandleKey("\r")
	if act.Kind != deskAttachActionReconcile || act.InputID != "in-unc-1" || act.Decision != "acknowledged" || act.Note != "verified manually" {
		t.Fatalf("/reconcile --note action = %+v", act)
	}
	attachTypeKeys(m, "/reconcile copy in-unc-1")
	act = m.HandleKey("\r")
	if act.Kind != deskAttachActionNone || m.draft.Text != "retry me carefully" || m.draft.InputID == "" || m.draft.InputID == "in-unc-1" {
		t.Fatalf("/reconcile copy draft = %+v, act = %+v", m.draft, act)
	}
	m.draft.Clear()

	// /ack and /status
	attachTypeKeys(m, "/ack dlg-1 dlg-2")
	act = m.HandleKey("\r")
	if act.Kind != deskAttachActionAck || !slices.Equal(act.IDs, []string{"dlg-1", "dlg-2"}) {
		t.Fatalf("/ack action = %+v", act)
	}
	attachTypeKeys(m, "/status")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionStatus {
		t.Fatalf("/status action = %+v", act)
	}

	// /stop stops the running turn (never the daemon); /queue sends after it.
	attachTypeKeys(m, "/stop")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionAbort {
		t.Fatalf("/stop action = %+v", act)
	}
	attachTypeKeys(m, "/queue then check staging")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionSubmit || act.Mode != deskInputModeQueue || act.Text != "then check staging" {
		t.Fatalf("/queue action = %+v", act)
	}
	m.draft = deskAttachDraft{}
	attachTypeKeys(m, "/queue")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionNone {
		t.Fatalf("empty /queue action = %+v", act)
	}

	// Hard authority wall: decision/approval commands are strictly refused.
	for _, forbidden := range []string{
		"/answer b-1 1",
		"/approve plan-1",
		"/grant b-1",
		"/confirm yes",
		"/deny b-1",
		"/reject b-1",
		"/unknowncmd foo",
	} {
		attachTypeKeys(m, forbidden)
		if act := m.HandleKey("\r"); act.Kind != deskAttachActionNone {
			t.Fatalf("forbidden command %q emitted action %+v", forbidden, act)
		}
		if m.quit {
			t.Fatalf("forbidden command %q caused quit", forbidden)
		}
	}

	// Esc when busy refuses accidental exit; Esc when idle detaches cleanly.
	m.busy = true
	m.HandleKey("\x1b")
	if m.quit {
		t.Fatal("Esc detached while turn was busy")
	}
	m.busy = false
	attachTypeKeys(m, "unsent")
	m.HandleKey("\x1b")
	if m.quit || m.draft.Text != "unsent" {
		t.Fatalf("Esc disrupted unsent draft: quit=%v draft=%q", m.quit, m.draft.Text)
	}
	// First Ctrl-C with draft warns; second Ctrl-C detaches cleanly.
	m.HandleKey("\x03")
	if m.quit {
		t.Fatal("first Ctrl-C with unsent draft detached immediately")
	}
	m.HandleKey("\x03")
	if !m.quit {
		t.Fatal("second Ctrl-C did not detach")
	}

	// Clean detach via Esc when idle, Ctrl-C when empty, and /detach.
	for _, seq := range [][]string{{"\x1b"}, {"\x03"}, {"/", "d", "e", "t", "a", "c", "h", "\r"}} {
		m2 := newDeskAttachModel("tty-detach", false)
		for _, k := range seq {
			if act := m2.HandleKey(k); act.Kind != deskAttachActionNone {
				t.Fatalf("detach %q produced daemon action %+v", seq, act)
			}
		}
		if !m2.quit {
			t.Fatalf("detach %q did not set quit", seq)
		}
	}
}

type fakeStreamCall struct {
	streamID string
	afterSeq int64
}

type fakeDeskAttachClient struct {
	mu          sync.Mutex
	snapshots   []DeskDaemonSnapshot
	snapCalls   int
	streamCalls []fakeStreamCall
	streamFn    func(ctx context.Context, callIdx int, streamID string, afterSeq int64, onFrame func(DeskDaemonStreamFrame) error) error
}

func (f *fakeDeskAttachClient) Status(context.Context) (DeskDaemonStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.snapshots) == 0 {
		return DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle}, nil
	}
	idx := min(max(0, f.snapCalls-1), len(f.snapshots)-1)
	return f.snapshots[idx].Status, nil
}

func (f *fakeDeskAttachClient) Snapshot(context.Context, int) (DeskDaemonSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	idx := min(f.snapCalls, len(f.snapshots)-1)
	f.snapCalls++
	return f.snapshots[idx], nil
}

func (f *fakeDeskAttachClient) StreamEvents(ctx context.Context, streamID string, afterSeq int64, onFrame func(DeskDaemonStreamFrame) error) error {
	f.mu.Lock()
	callIdx := len(f.streamCalls)
	f.streamCalls = append(f.streamCalls, fakeStreamCall{streamID: streamID, afterSeq: afterSeq})
	fn := f.streamFn
	f.mu.Unlock()
	return fn(ctx, callIdx, streamID, afterSeq, onFrame)
}

func (f *fakeDeskAttachClient) Submit(context.Context, DeskSubmitInput) (DeskInputRecord, bool, error) {
	return DeskInputRecord{}, false, errors.New("not implemented")
}
func (f *fakeDeskAttachClient) Inputs(context.Context, string) ([]DeskInputRecord, error) {
	return nil, nil
}
func (f *fakeDeskAttachClient) Reconcile(context.Context, string, string, string) (DeskInputRecord, error) {
	return DeskInputRecord{}, nil
}
func (f *fakeDeskAttachClient) Rotate(context.Context, string, bool, string) (DeskDaemonStatus, error) {
	return DeskDaemonStatus{}, nil
}
func (f *fakeDeskAttachClient) Ack(context.Context, []string) ([]deskAck, error) {
	return nil, nil
}

func (f *fakeDeskAttachClient) Abort(ctx context.Context) (DeskDaemonStatus, error) {
	return f.Status(ctx)
}

func TestDeskAttachCursorResumeResetRequiredAndReconnect(t *testing.T) {
	now := time.Now().UTC()
	var dialCount atomic.Int32
	fc := &fakeDeskAttachClient{
		snapshots: []DeskDaemonSnapshot{
			{
				StreamID: "s1",
				BaseSeq:  1,
				LastSeq:  2,
				Cursor:   "s1:2",
				Status:   DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, StreamID: "s1", SessionID: "sess-1"},
				Events: []DeskUIEvent{
					{Seq: 1, StreamID: "s1", At: now, Kind: DeskUIEventDaemonNotice, Notice: "snap-1-a"},
					{Seq: 2, StreamID: "s1", At: now, Kind: DeskUIEventDaemonNotice, Notice: "snap-1-b"},
				},
			},
			{
				StreamID: "s2",
				BaseSeq:  10,
				LastSeq:  11,
				Cursor:   "s2:11",
				Status:   DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, StreamID: "s2", SessionID: "sess-2"},
				Events: []DeskUIEvent{
					{Seq: 10, StreamID: "s2", At: now, Kind: DeskUIEventDaemonNotice, Notice: "resynced-after-reset"},
					{Seq: 11, StreamID: "s2", At: now, Kind: DeskUIEventDaemonNotice, Notice: "resynced-tail"},
				},
			},
			{
				StreamID: "s2",
				BaseSeq:  10,
				LastSeq:  13,
				Cursor:   "s2:13",
				Status:   DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, StreamID: "s2", SessionID: "sess-3"},
				Events: []DeskUIEvent{
					{Seq: 10, StreamID: "s2", At: now, Kind: DeskUIEventDaemonNotice, Notice: "resynced-after-reset"},
					{Seq: 13, StreamID: "s2", At: now, Kind: DeskUIEventDaemonNotice, Notice: "resynced-after-reconnect"},
				},
			},
		},
	}

	fc.streamFn = func(ctx context.Context, callIdx int, streamID string, afterSeq int64, onFrame func(DeskDaemonStreamFrame) error) error {
		switch callIdx {
		case 0:
			// First stream: ready -> duplicate seq ignored -> live seq 3 -> heartbeat -> reset_required.
			if err := onFrame(DeskDaemonStreamFrame{Type: "ready", StreamID: "s1", BaseSeq: 1, LastSeq: 2}); err != nil {
				return err
			}
			_ = onFrame(DeskDaemonStreamFrame{Type: "event", Event: &DeskUIEvent{Seq: 2, StreamID: "s1", At: now, Kind: DeskUIEventDaemonNotice, Notice: "dup-ignored"}})
			if err := onFrame(DeskDaemonStreamFrame{Type: "event", Event: &DeskUIEvent{Seq: 3, StreamID: "s1", At: now, Kind: DeskUIEventDaemonNotice, Notice: "live-3"}}); err != nil {
				return err
			}
			// Heartbeat ahead of lastSeq must never advance cursor.
			if err := onFrame(DeskDaemonStreamFrame{Type: "heartbeat", StreamID: "s1", BaseSeq: 1, LastSeq: 99}); err != nil {
				return err
			}
			return onFrame(DeskDaemonStreamFrame{Type: "reset_required", StreamID: "s2", BaseSeq: 10, LastSeq: 11, ResetRequired: true, ResetReason: "slow_consumer"})

		case 1:
			// Second stream (after reset_required resync): emit event 12 then drop unexpectedly.
			if err := onFrame(DeskDaemonStreamFrame{Type: "ready", StreamID: "s2", BaseSeq: 10, LastSeq: 11}); err != nil {
				return err
			}
			if err := onFrame(DeskDaemonStreamFrame{Type: "event", Event: &DeskUIEvent{Seq: 12, StreamID: "s2", At: now, Kind: DeskUIEventDaemonNotice, Notice: "live-12"}}); err != nil {
				return err
			}
			return io.ErrUnexpectedEOF

		default:
			// Third stream (after reconnect resync): deliver live event 14 and stay open until Close().
			if err := onFrame(DeskDaemonStreamFrame{Type: "ready", StreamID: "s2", BaseSeq: 10, LastSeq: 13}); err != nil {
				return err
			}
			if err := onFrame(DeskDaemonStreamFrame{Type: "event", Event: &DeskUIEvent{Seq: 14, StreamID: "s2", At: now, Kind: DeskUIEventDaemonNotice, Notice: "live-14"}}); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
	}

	sess := newDeskAttachSession(context.Background(), deskAttachOpts{
		ClientID: "tty-resync",
		Dial: func() (deskAttachClient, bool) {
			dialCount.Add(1)
			return fc, true
		},
		BackoffBase: 10 * time.Millisecond,
		BackoffMax:  30 * time.Millisecond,
	}, nil)

	// Type an unsent draft BEFORE streaming starts; it must survive every resync/reconnect.
	attachTypeKeys(sess.model, "unsent across resets")
	origDraftID := sess.model.draft.InputID

	sess.Start()
	defer sess.Close()

	waitDeskCondition(t, "stream resync and reconnect completion", func() bool {
		sess.Drain()
		return sess.model.resyncCount >= 3 && sess.model.lastSeq == 14 && sess.model.conn == deskAttachConnLive
	})

	fc.mu.Lock()
	calls := slices.Clone(fc.streamCalls)
	snapCalls := fc.snapCalls
	fc.mu.Unlock()

	if snapCalls < 3 {
		t.Fatalf("snapshot calls = %d, want >= 3", snapCalls)
	}
	wantCalls := []fakeStreamCall{
		{streamID: "s1", afterSeq: 2},
		{streamID: "s2", afterSeq: 11},
		{streamID: "s2", afterSeq: 13},
	}
	if len(calls) < 3 || !slices.Equal(calls[:3], wantCalls) {
		t.Fatalf("stream cursor calls = %+v, want %+v", calls, wantCalls)
	}
	if dialCount.Load() < 3 {
		t.Fatalf("dial count = %d, want >= 3 (re-dial on reconnect)", dialCount.Load())
	}
	if sess.model.draft.Text != "unsent across resets" || sess.model.draft.InputID != origDraftID {
		t.Fatalf("draft lost/changed across reset+reconnect: text=%q id=%q want id=%q", sess.model.draft.Text, sess.model.draft.InputID, origDraftID)
	}
	rendered := sess.model.Render(110, 40, now)
	if !strings.Contains(rendered, "resynced-after-reconnect") || !strings.Contains(rendered, "live-14") {
		t.Fatalf("final rendered timeline missing resynced/live events:\n%s", rendered)
	}
}

func TestDeskAttachEndToEndLiveDaemonRotateReconcileAckAndDetach(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	daemonClient, stopDaemon := startTestDeskDaemon(t, env.options())

	sess := newDeskAttachSession(context.Background(), deskAttachOpts{
		ClientID:    "tty-e2e",
		Dial:        dialDeskAttachDefault,
		BackoffBase: 20 * time.Millisecond,
		BackoffMax:  100 * time.Millisecond,
	}, nil)
	sess.Start()

	waitDeskCondition(t, "attach session live on real daemon", func() bool {
		sess.Drain()
		return sess.model.conn == deskAttachConnLive && sess.model.alive && sess.model.streamID != ""
	})
	origStreamID := sess.model.streamID
	origSessionID := sess.model.sessionID

	// 1. Submit a prompt through composer and observe full live streaming turn.
	attachTypeKeys(sess.model, "hello from attach")
	firstInputID := sess.model.draft.InputID
	sess.Dispatch(sess.model.HandleKey("\r"))
	waitDeskCondition(t, "first turn completed in attach model", func() bool {
		sess.Drain()
		it := sess.model.inputsByID[firstInputID]
		return it != nil && it.InputState == DeskInputCompleted && !sess.model.busy
	})
	// Default responses-only view shows response text while hiding thinking/tool rows.
	defaultFrame := sess.model.Render(120, 48, time.Now())
	for _, want := range []string{
		"hello from attach",
		"[done]",
		"reply: hello from attach",
		"fake-provider/fake-model",
	} {
		if !strings.Contains(defaultFrame, want) {
			t.Errorf("default live turn render missing %q:\n%s", want, defaultFrame)
		}
	}
	for _, hidden := range []string{"▸ thinking", "✓ tool bash (done)"} {
		if strings.Contains(defaultFrame, hidden) {
			t.Errorf("default responses-only render unexpectedly showed %q:\n%s", hidden, defaultFrame)
		}
	}

	// Toggling full activity via Ctrl-O reveals retained thinking and tool rows immediately.
	sess.model.HandleKey("\x0f")
	frame := sess.model.Render(120, 48, time.Now())
	for _, want := range []string{
		"hello from attach",
		"[done]",
		"▸ thinking",
		"✓ tool bash (done)",
		"reply: hello from attach",
		"fake-provider/fake-model",
	} {
		if !strings.Contains(frame, want) {
			t.Errorf("full-activity live turn render missing %q:\n%s", want, frame)
		}
	}

	// 2. Idempotent retry against the real daemon: simulate a client retrying
	//    with the same input_id after an unconfirmed submit -> zero double-send!
	promptsBefore := len(env.promptMessages(t))
	sess.model.draft.Text = "hello from attach"
	sess.model.draft.InputID = firstInputID
	sess.model.draft.AttemptedRaw = "hello from attach"
	sess.model.draft.AttemptedText = "hello from attach"
	sess.Dispatch(sess.model.HandleKey("\r"))
	waitDeskCondition(t, "idempotent retry deduped", func() bool {
		sess.Drain()
		return !sess.model.draft.Sending && sess.model.draft.Text == ""
	})
	if !strings.Contains(sess.model.statusMsg, "deduped") {
		t.Fatalf("status after retry = %q, want deduped", sess.model.statusMsg)
	}
	if got := len(env.promptMessages(t)); got != promptsBefore {
		t.Fatalf("idempotent retry double-sent to Pi: prompts=%d, want %d", got, promptsBefore)
	}

	// 3. /status against real daemon.
	attachTypeKeys(sess.model, "/status")
	sess.Dispatch(sess.model.HandleKey("\r"))
	waitDeskCondition(t, "/status notice appended", func() bool {
		sess.Drain()
		for _, it := range sess.model.items {
			if it.Kind == deskAttachItemNotice && it.Local && strings.Contains(it.Notice, "phase=idle") {
				return true
			}
		}
		return false
	})

	// 4. Settled /new rotation keeps earlier timeline visible and stream_id continuous.
	attachTypeKeys(sess.model, "/new fresh-context")
	sess.Dispatch(sess.model.HandleKey("\r"))
	waitDeskCondition(t, "session_rotated received", func() bool {
		sess.Drain()
		for _, it := range sess.model.items {
			if it.Kind == deskAttachItemRotated && it.OldSessionID == origSessionID && it.NewSessionID != "" && it.NewSessionID != origSessionID {
				return true
			}
		}
		return false
	})
	if sess.model.streamID != origStreamID {
		t.Fatalf("stream_id changed across /new rotation: %q -> %q", origStreamID, sess.model.streamID)
	}
	rotFrame := sess.model.Render(120, 60, time.Now())
	if !strings.Contains(rotFrame, "reply: hello from attach") || !strings.Contains(rotFrame, "context rotated:") {
		t.Fatalf("rotation did not preserve earlier timeline + divider:\n%s", rotFrame)
	}

	// 5. Handoff wake + /ack via attach client.
	now := time.Now().UTC()
	d, err := CreateDelegation(DelegationRequest{Goal: "ship attach", Task: "b-attach-1"}, now)
	if err != nil {
		t.Fatal(err)
	}
	d, err = ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, By: "coordinator", Summary: "all green"}, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	evDone, _, err := emitDeskDelegationEvent(d, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := daemonClient.Wake(context.Background(), deskStamp(evDone.At.UnixNano())); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "handoff_refs received in attach model", func() bool {
		sess.Drain()
		for _, r := range sess.model.handoffRefs {
			if r.ID == d.ID {
				return true
			}
		}
		return false
	})
	attachTypeKeys(sess.model, "/ack "+d.ID)
	sess.Dispatch(sess.model.HandleKey("\r"))
	waitDeskCondition(t, "desk_ack received and handoff cleared", func() bool {
		sess.Drain()
		return sess.model.ackedIDs[d.ID] && len(sess.model.handoffRefs) == 0
	})

	// 6. Mid-turn Pi crash -> daemon restarts -> attach reconnects/resyncs ->
	//    /reconcile resolves the uncertain input without resending it.
	attachTypeKeys(sess.model, "CRASH-MID-TURN do not resend")
	crashID := sess.model.draft.InputID
	sess.Dispatch(sess.model.HandleKey("\r"))
	waitDeskCondition(t, "daemon crashes mid-turn and marks input uncertain", func() bool {
		sess.Drain()
		rec, err := loadDeskInput(crashID)
		return err == nil && rec.State == DeskInputUncertain
	})
	stopDaemon()

	// Preserve an unsent draft across daemon restart + reconnect!
	attachTypeKeys(sess.model, "survives daemon restart")
	restartDraftID := sess.model.draft.InputID

	daemonClient2, _ := startTestDeskDaemon(t, env.options())
	waitDeskCondition(t, "attach automatically reconnects and resyncs uncertain input", func() bool {
		sess.Drain()
		return sess.model.conn == deskAttachConnLive && len(sess.model.uncertain) == 1 && sess.model.uncertain[0].InputID == crashID
	})
	if sess.model.draft.Text != "survives daemon restart" || sess.model.draft.InputID != restartDraftID {
		t.Fatalf("draft not preserved across daemon restart: %+v", sess.model.draft)
	}
	sess.model.draft.Clear()

	attachTypeKeys(sess.model, "/reconcile "+crashID+" acknowledged inspected")
	sess.Dispatch(sess.model.HandleKey("\r"))
	waitDeskCondition(t, "uncertain input reconciled via /reconcile", func() bool {
		sess.Drain()
		return len(sess.model.uncertain) == 0 && sess.model.inputsByID[crashID] != nil && sess.model.inputsByID[crashID].InputState == DeskInputReconciled
	})

	// 7. Clean detach (/detach) leaves the background desk daemon running untouched.
	beforeDetach, err := daemonClient2.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	attachTypeKeys(sess.model, "/detach")
	if act := sess.model.HandleKey("\r"); act.Kind != deskAttachActionNone || !sess.model.quit {
		t.Fatalf("/detach: act=%+v quit=%v", act, sess.model.quit)
	}
	sess.Close()

	afterDetach, err := daemonClient2.Status(context.Background())
	if err != nil {
		t.Fatalf("daemon unreachable after attach detach: %v", err)
	}
	if !afterDetach.Alive || afterDetach.PID != beforeDetach.PID || afterDetach.ChildPID != beforeDetach.ChildPID || afterDetach.SessionID != beforeDetach.SessionID {
		t.Fatalf("detach affected background daemon: before=%+v after=%+v", beforeDetach, afterDetach)
	}
}

func TestDeskAttachConcurrentMultiClientAndWebUISSE(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	_, _ = startTestDeskDaemon(t, env.options())

	// Start two terminal attach clients concurrently alongside an HTTP SSE
	// projection client (matching the Tailnet /inbox Web UI stream path).
	c1 := newDeskAttachSession(context.Background(), deskAttachOpts{ClientID: "tty-a", Dial: dialDeskAttachDefault}, nil)
	c2 := newDeskAttachSession(context.Background(), deskAttachOpts{ClientID: "tty-b", Dial: dialDeskAttachDefault}, nil)
	c1.Start()
	defer c1.Close()
	c2.Start()
	defer c2.Close()

	waitDeskCondition(t, "both terminal clients live", func() bool {
		c1.Drain()
		c2.Drain()
		return c1.model.conn == deskAttachConnLive && c2.model.conn == deskAttachConnLive
	})

	// Hold an unsent draft in client 2 while client 1 and Web UI stream turns.
	attachTypeKeys(c2.model, "client-2 private draft")
	c2DraftID := c2.model.draft.InputID

	proj := &DeskDaemonHTTPProjection{Dial: DialDeskDaemon}
	mux := http.NewServeMux()
	mux.HandleFunc("/events", proj.ServeEventsSSE)
	mux.HandleFunc("/submit", proj.ServeSubmit)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	sseCtx, cancelSSE := context.WithCancel(context.Background())
	defer cancelSSE()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/events?cursor="+c1.model.cursor, nil)
	if err != nil {
		t.Fatal(err)
	}
	sseResp, err := srv.Client().Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sseResp.Body.Close() }()

	var sseMu sync.Mutex
	var sseBuf bytes.Buffer
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		buf := make([]byte, 4096)
		for {
			n, rerr := sseResp.Body.Read(buf)
			if n > 0 {
				sseMu.Lock()
				_, _ = sseBuf.Write(buf[:n])
				sseMu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}()

	// Client 1 submits -> Client 1, Client 2, AND Web UI SSE all receive the live turn.
	attachTypeKeys(c1.model, "from terminal one")
	id1 := c1.model.draft.InputID
	c1.Dispatch(c1.model.HandleKey("\r"))
	waitDeskCondition(t, "all three concurrent clients receive client 1 turn", func() bool {
		c1.Drain()
		c2.Drain()
		sseMu.Lock()
		sseText := sseBuf.String()
		sseMu.Unlock()
		return c1.model.inputsByID[id1] != nil && c1.model.inputsByID[id1].InputState == DeskInputCompleted &&
			c2.model.inputsByID[id1] != nil && c2.model.inputsByID[id1].InputState == DeskInputCompleted &&
			strings.Contains(sseText, "reply: from terminal one")
	})

	// Web UI submits via HTTP projection -> both terminal clients see it while
	// Client 2 keeps its unsent draft untouched!
	webResp, err := srv.Client().Post(srv.URL+"/submit", "application/json", strings.NewReader(`{"input_id":"web-multi-1","client_id":"web-ui","text":"from web inbox"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = webResp.Body.Close()
	if webResp.StatusCode != http.StatusAccepted {
		t.Fatalf("web submit status = %d, want 202", webResp.StatusCode)
	}
	waitDeskCondition(t, "terminal clients receive web UI turn", func() bool {
		c1.Drain()
		c2.Drain()
		return c1.model.inputsByID["web-multi-1"] != nil && c1.model.inputsByID["web-multi-1"].InputState == DeskInputCompleted &&
			c2.model.inputsByID["web-multi-1"] != nil && c2.model.inputsByID["web-multi-1"].InputState == DeskInputCompleted
	})
	if c2.model.draft.Text != "client-2 private draft" || c2.model.draft.InputID != c2DraftID {
		t.Fatalf("client 2 draft altered by concurrent turns: %+v", c2.model.draft)
	}

	// Client 1 detaches cleanly; Client 2 and Web UI remain live and functional.
	c1.Close()
	c2.Dispatch(c2.model.HandleKey("\r")) // submit client 2's preserved draft!
	waitDeskCondition(t, "client 2 and SSE receive turn after client 1 detached", func() bool {
		c2.Drain()
		sseMu.Lock()
		sseText := sseBuf.String()
		sseMu.Unlock()
		return c2.model.inputsByID[c2DraftID] != nil && c2.model.inputsByID[c2DraftID].InputState == DeskInputCompleted &&
			strings.Contains(sseText, "reply: client-2 private draft")
	})

	cancelSSE()
	_ = sseResp.Body.Close()
	<-sseDone
}

func TestDeskAttachOperatorFenceOfflineGuidanceAndConfigWiring(t *testing.T) {
	dir := t.TempDir()
	cfgDir, repo := filepath.Join(dir, "config"), filepath.Join(dir, "repo")
	for _, d := range []string{cfgDir, repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(dir, "state"))
	cfgDefaultTOML := "repo = " + jsonString(repo) + "\ncoordinator_mode = \"delegated\"\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgDefaultTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	// Mark ticker as already running in this temp state dir so openDeskSession
	// never spawns a real background ticker subprocess during tests.
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		pidPath():    strconv.Itoa(os.Getpid()),
		socketFile(): (Config{}).coordSocket(),
		nameFile():   tickerName,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Subcommand registered and visible in help.
	if !slices.ContainsFunc(registeredCommands(), func(s string) bool {
		return strings.HasPrefix(s, "quartermaster desk attach ")
	}) {
		t.Fatalf("desk attach missing from registeredCommands: %v", registeredCommands())
	}

	// 2. Operator fence refuses QUARTERMASTER_LAYER=exec and legacy env.
	for _, envName := range []string{layerEnv, layerEnvLegacy} {
		t.Run("fence_"+envName, func(t *testing.T) {
			t.Setenv(envName, layerExec)
			err := run([]string{"desk", "attach"})
			if !errors.Is(err, errLayer2Operator) {
				t.Fatalf("desk attach under %s=exec: err = %v, want errLayer2Operator", envName, err)
			}
			// Direct deskAttachCmd also enforces fence.
			err = deskAttachCmd(commandEnv{
				Cfg:    Config{},
				Stdout: io.Discard,
				Getenv: func(k string) string {
					if k == envName {
						return layerExec
					}
					return ""
				},
			}, nil)
			if !errors.Is(err, errLayer2Operator) {
				t.Fatalf("deskAttachCmd under %s=exec: err = %v, want errLayer2Operator", envName, err)
			}
		})
	}

	// 3. Explicit `quartermaster desk attach` with default [desk] daemon = false:
	//    - offline gives clear actionable guidance
	//    - --start starts daemon cleanly and attaches
	//    - already-live daemon attaches explicitly even when daemon = false
	defaultCfg := Config{CoordinatorMode: coordinatorModeDelegated, Desk: DeskConfig{Daemon: false}}
	err := runDeskAttach(defaultCfg, deskAttachOpts{
		Dial: func() (deskAttachClient, bool) { return nil, false },
	})
	if !errors.Is(err, errDeskDaemonDown) || !strings.Contains(err.Error(), "quartermaster desk daemon start") || !strings.Contains(err.Error(), "quartermaster desk attach --start") {
		t.Fatalf("offline guidance err = %v", err)
	}

	started := false
	attached := false
	fc := &fakeDeskAttachClient{
		snapshots: []DeskDaemonSnapshot{{Status: DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle}}},
	}
	err = runDeskAttach(defaultCfg, deskAttachOpts{
		Start: true,
		Dial: func() (deskAttachClient, bool) {
			if !started {
				return nil, false
			}
			return fc, true
		},
		StartDaemon: func(time.Duration) (DeskDaemonStatus, error) {
			started = true
			return DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle}, nil
		},
		RunTUI: func(context.Context, Config, deskAttachOpts) error {
			attached = true
			return nil
		},
	})
	if err != nil || !started || !attached {
		t.Fatalf("desk attach --start: err=%v started=%v attached=%v", err, started, attached)
	}

	attached = false
	err = runDeskAttach(defaultCfg, deskAttachOpts{
		Dial: func() (deskAttachClient, bool) { return fc, true },
		RunTUI: func(context.Context, Config, deskAttachOpts) error {
			attached = true
			return nil
		},
	})
	if err != nil || !attached {
		t.Fatalf("explicit attach with daemon=false while live: err=%v attached=%v", err, attached)
	}

	// Non-TTY stdin returns a clear error instead of failing raw-mode ioctl.
	err = runDeskAttach(defaultCfg, deskAttachOpts{
		Dial:   func() (deskAttachClient, bool) { return fc, true },
		Stdin:  strings.NewReader(""),
		Stdout: io.Discard,
	})
	if err == nil || !strings.Contains(err.Error(), "requires an interactive terminal") {
		t.Fatalf("non-TTY attach err = %v", err)
	}

	// Default [desk] daemon = false keeps bare `quartermaster desk` completely unchanged.
	origAttach := deskOpenAttach
	t.Cleanup(func() { deskOpenAttach = origAttach })

	var gotAttachOpts []deskAttachOpts
	deskOpenAttach = func(_ Config, opts deskAttachOpts) error {
		gotAttachOpts = append(gotAttachOpts, opts)
		return nil
	}

	bin, calls := fakeHerdrBin(t, dir, `[{"name":"quartermaster-desk","kind":"pi","status":"idle","pane_id":"p1","cwd":`+jsonString((Config{}).deskDir())+`},{"name":"quartermaster","kind":"pi","status":"idle","pane_id":"p2","cwd":`+jsonString(coordinatorHome())+`}]`, "quartermaster")
	t.Setenv("HERDR_BIN_PATH", bin)
	if err := run([]string{"desk"}); err != nil {
		t.Fatalf("bare desk with default [desk] daemon=false: %v", err)
	}
	if len(gotAttachOpts) != 0 {
		t.Fatalf("bare desk with daemon=false unexpectedly called daemon attach: %+v", gotAttachOpts)
	}
	if !strings.Contains(herdrCalls(t, calls), "agent focus quartermaster-desk") {
		t.Fatalf("bare desk with daemon=false did not focus classic desk session: %s", herdrCalls(t, calls))
	}

	// 4. Bare `quartermaster desk` with opt-in [desk] daemon = true:
	//    - attaches with Start=true by default
	//    - attaches with Start=false when --no-start is set
	//    - --direct opens classic in-process desk session (does not call attach)
	//    - refused under QUARTERMASTER_LAYER=exec
	//    - fails closed in direct coordinator_mode

	cfgDaemonTOML := "repo = " + jsonString(repo) + "\ncoordinator_mode = \"delegated\"\n[desk]\ndaemon = true\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgDaemonTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"desk"}); err != nil {
		t.Fatalf("desk with [desk] daemon=true: %v", err)
	}
	if err := run([]string{"desk", "--no-start"}); err != nil {
		t.Fatalf("desk --no-start with [desk] daemon=true: %v", err)
	}
	if len(gotAttachOpts) != 2 || !gotAttachOpts[0].Start || gotAttachOpts[1].Start {
		t.Fatalf("attach calls = %+v, want [Start:true, Start:false]", gotAttachOpts)
	}

	// Operator fence also refuses bare `quartermaster desk` attach under Layer 2.
	t.Run("desk_daemon_layer2_fence", func(t *testing.T) {
		t.Setenv(layerEnv, layerExec)
		err := run([]string{"desk"})
		if !errors.Is(err, errLayer2Operator) {
			t.Fatalf("desk under exec layer err = %v, want errLayer2Operator", err)
		}
	})

	// Flag validation for [desk] daemon = true.
	parseFlags := func(args ...string) ([]string, *flag.FlagSet, bool, bool) {
		fs := flag.NewFlagSet("desk", flag.ContinueOnError)
		fs.String("agent", "", "")
		d := fs.Bool("direct", false, "")
		ns := fs.Bool("no-start", false, "")
		fs.Bool("exec", false, "")
		pos, err := interspersed(fs, args)
		if err != nil {
			t.Fatal(err)
		}
		return pos, fs, *d, *ns
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, ""},
		{[]string{"--no-start"}, ""},
		{[]string{"--direct"}, ""},
		{[]string{"--direct", "--agent", "claude"}, ""},
		{[]string{"--direct", "--no-start"}, "exclusive"},
		{[]string{"--agent", "pi"}, "--agent requires --direct"},
		{[]string{"--exec"}, "not --exec"},
		{[]string{"--no-start", "attach"}, "put flags after the subcommand: quartermaster desk attach"},
	} {
		pos, fs, d, ns := parseFlags(tc.args...)
		err := deskDaemonOpenArgsCheck(pos, fs, d, ns)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("deskDaemonOpenArgsCheck(%q) = %v, want %q", tc.args, err, tc.want)
		}
	}

	// --direct bypasses background daemon attach and invokes classic openDeskSession.
	beforeAttachCalls := len(gotAttachOpts)
	if err := run([]string{"desk", "--direct"}); err != nil {
		t.Fatalf("desk --direct with [desk] daemon=true: %v", err)
	}
	if len(gotAttachOpts) != beforeAttachCalls {
		t.Fatal("desk --direct unexpectedly called daemon attach")
	}
	if strings.Count(herdrCalls(t, calls), "agent focus quartermaster-desk") < 2 {
		t.Fatalf("desk --direct did not focus in-process desk via herdr: %s", herdrCalls(t, calls))
	}

	// Direct coordinator_mode fails closed even when [desk] daemon = true.
	cfgDirectTOML := "repo = " + jsonString(repo) + "\n[desk]\ndaemon = true\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgDirectTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"desk"}); err == nil || !strings.Contains(err.Error(), `quartermaster desk needs coordinator_mode = "delegated"`) {
		t.Fatalf("desk with daemon=true in direct mode err = %v", err)
	}
}

func TestDeskAttachUnsettledRotateRefusedPreservesTimelineAndDraft(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	_, _ = startTestDeskDaemon(t, env.options())

	sess := newDeskAttachSession(context.Background(), deskAttachOpts{
		ClientID: "tty-unsettled",
		Dial:     dialDeskAttachDefault,
	}, nil)
	sess.Start()
	defer sess.Close()

	waitDeskCondition(t, "attach live", func() bool {
		sess.Drain()
		return sess.model.conn == deskAttachConnLive
	})

	// Start a held turn so the daemon is actively busy (unsettled).
	attachTypeKeys(sess.model, "HOLD mid-turn")
	holdID := sess.model.draft.InputID
	sess.Dispatch(sess.model.HandleKey("\r"))
	waitDeskCondition(t, "held turn running", func() bool {
		sess.Drain()
		_, err := os.Stat(env.inTurnPath)
		return err == nil && sess.model.busy
	})

	// Request /new while unsettled -> daemon rejects with 409 unsettled, keeping timeline intact.
	attachTypeKeys(sess.model, "/new while busy")
	sess.Dispatch(sess.model.HandleKey("\r"))
	waitDeskCondition(t, "unsettled rotate refused", func() bool {
		sess.Drain()
		return strings.Contains(sess.model.statusMsg, "Rotate refused:") && !sess.model.rotating
	})

	// Type an unsent draft while the held turn completes -> preserved across turn completion!
	attachTypeKeys(sess.model, "next prompt waiting")
	nextDraftID := sess.model.draft.InputID
	if err := os.WriteFile(env.holdPath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "held turn settles", func() bool {
		sess.Drain()
		it := sess.model.inputsByID[holdID]
		return it != nil && it.InputState == DeskInputCompleted && !sess.model.busy
	})
	if sess.model.draft.Text != "next prompt waiting" || sess.model.draft.InputID != nextDraftID {
		t.Fatalf("unsent draft disturbed during turn completion: %+v", sess.model.draft)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestDeskAttachFDLoopRealDaemonAndCtrlCDetach(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	daemonClient, _ := startTestDeskDaemon(t, env.options())

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = inR.Close()
		_ = inW.Close()
	}()

	var out syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	loopErr := make(chan error, 1)
	go func() {
		loopErr <- runDeskAttachFDLoop(ctx, inR, &out, func() (int, int) { return 110, 32 }, deskAttachOpts{
			ClientID: "tty-fdloop",
			Dial:     dialDeskAttachDefault,
		})
	}()

	waitDeskCondition(t, "initial live frame rendered", func() bool {
		return strings.Contains(out.String(), "DESK ATTACH · Live")
	})

	// Type a message + Enter into stdin pipe and wait for live streamed reply.
	if _, err := inW.WriteString("hello over terminal loop\r"); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "streamed reply rendered on terminal output", func() bool {
		s := out.String()
		return strings.Contains(s, "reply: hello over terminal loop") && strings.Contains(s, "[done]")
	})

	// Detach cleanly with Ctrl-C when composer is idle; daemon must stay alive untouched.
	before, err := daemonClient.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inW.WriteString("\x03"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-loopErr:
		if err != nil {
			t.Fatalf("runDeskAttachFDLoop returned error on Ctrl-C detach: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Ctrl-C detach")
	}

	after, err := daemonClient.Status(context.Background())
	if err != nil {
		t.Fatalf("daemon unreachable after Ctrl-C detach: %v", err)
	}
	if !after.Alive || after.PID != before.PID || after.ChildPID != before.ChildPID || after.SessionID != before.SessionID {
		t.Fatalf("Ctrl-C detach affected daemon: before=%+v after=%+v", before, after)
	}
}

func TestDeskAttachFDLoopSplitPasteAndIdleEscDetach(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	daemonClient, _ := startTestDeskDaemon(t, env.options())

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = inR.Close()
		_ = inW.Close()
	}()

	var out syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	loopErr := make(chan error, 1)
	go func() {
		loopErr <- runDeskAttachFDLoop(ctx, inR, &out, func() (int, int) { return 110, 32 }, deskAttachOpts{
			ClientID: "tty-splitpaste",
			Dial:     dialDeskAttachDefault,
		})
	}()

	waitDeskCondition(t, "initial live frame rendered", func() bool {
		return strings.Contains(out.String(), "DESK ATTACH · Live")
	})

	// Paste an exact 249-byte payload (\x1b[200~ (6) + 249 + \x1b (1) = 256 bytes,
	// forcing the 256-byte read buffer to split right after the ESC of \x1b[201~).
	payload249 := "P249-" + strings.Repeat("a", 240) + "-END"
	if len(payload249) != 249 {
		t.Fatalf("payload len = %d, want 249", len(payload249))
	}
	if _, err := inW.WriteString("\x1b[200~" + payload249 + "\x1b[201~\r"); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "249-byte split paste submitted and replied cleanly", func() bool {
		msgs := env.promptMessages(t)
		for _, msg := range msgs {
			if strings.Contains(msg, payload249) {
				return !strings.Contains(msg, "[201~")
			}
		}
		return false
	})
	waitDeskCondition(t, "249-byte turn completed and idle", func() bool {
		return strings.Contains(out.String(), "[done]") && strings.Contains(out.String(), "DESK ATTACH · Live")
	})

	// Also verify a standalone bare Esc (0x1b) disambiguates after deskAttachEscTimeout
	// and detaches cleanly while leaving the background daemon untouched.
	before, err := daemonClient.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inW.WriteString("\x1b"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-loopErr:
		if err != nil {
			t.Fatalf("runDeskAttachFDLoop returned error on bare Esc detach: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for bare Esc detach")
	}

	after, err := daemonClient.Status(context.Background())
	if err != nil {
		t.Fatalf("daemon unreachable after bare Esc detach: %v", err)
	}
	if !after.Alive || after.PID != before.PID || after.ChildPID != before.ChildPID {
		t.Fatalf("bare Esc detach affected daemon: before=%+v after=%+v", before, after)
	}
}

func TestDeskAttachRotateReplyRaceAndStatusRecovery(t *testing.T) {
	now := time.Now().UTC()
	m := newDeskAttachModel("tty-rot-race", false)
	m.ApplySnapshot(DeskDaemonSnapshot{
		StreamID: "s1",
		BaseSeq:  1,
		LastSeq:  1,
		Status: DeskDaemonStatus{
			Alive:      true,
			Phase:      deskDaemonPhaseIdle,
			Generation: "gen-1",
			SessionID:  "sess-1",
			StreamID:   "s1",
		},
	})
	m.ApplyConnState(deskAttachConnLive, "")

	// Case 1: Live session_rotated event advances generation to gen-2 BEFORE
	// the async c.Rotate reply carrying pre-rotation gen-1 lands.
	attachTypeKeys(m, "/new fast-rotate")
	act := m.HandleKey("\r")
	if act.Kind != deskAttachActionRotate || act.Generation != "gen-1" {
		t.Fatalf("/new act = %+v", act)
	}
	m.ApplyLiveEvent(DeskUIEvent{
		Seq:          2,
		StreamID:     "s1",
		At:           now,
		Kind:         DeskUIEventSessionRotated,
		Generation:   "gen-2",
		SessionID:    "sess-2",
		OldSessionID: "sess-1",
		NewSessionID: "sess-2",
		Reason:       "fast-rotate",
	})
	// Late pre-rotation reply from c.Rotate arrives AFTER session_rotated!
	m.ApplyRotateResult(act.Generation, DeskDaemonStatus{
		Alive:      true,
		Phase:      deskDaemonPhaseRotating,
		Generation: "gen-1",
		SessionID:  "sess-1",
		Rotation:   &deskDaemonRotation{FromGeneration: "gen-1", OldSessionID: "sess-1", Result: "starting"},
	}, nil)

	if m.rotating || m.phase != deskDaemonPhaseIdle || m.generation != "gen-2" || m.sessionID != "sess-2" {
		t.Fatalf("stale rotate reply wedged or reverted state: rotating=%v phase=%q gen=%q sess=%q",
			m.rotating, m.phase, m.generation, m.sessionID)
	}
	if !m.isIdleForEsc() {
		t.Fatal("bare Esc detach broken after raced rotate reply")
	}

	// Next /new must use gen-2 (not reverted gen-1).
	attachTypeKeys(m, "/new second-rotate")
	act2 := m.HandleKey("\r")
	if act2.Kind != deskAttachActionRotate || act2.Generation != "gen-2" {
		t.Fatalf("second /new used wrong generation: %+v", act2)
	}

	// Case 2: Resynced snapshot for gen-3 lands before stale c.Rotate reply for gen-2.
	m.ApplySnapshot(DeskDaemonSnapshot{
		StreamID: "s1",
		BaseSeq:  1,
		LastSeq:  5,
		Status: DeskDaemonStatus{
			Alive:      true,
			Phase:      deskDaemonPhaseIdle,
			Generation: "gen-3",
			SessionID:  "sess-3",
			StreamID:   "s1",
		},
	})
	m.ApplyRotateResult(act2.Generation, DeskDaemonStatus{
		Alive:      true,
		Phase:      deskDaemonPhaseRotating,
		Generation: "gen-2",
		SessionID:  "sess-2",
	}, nil)
	if m.rotating || m.phase != deskDaemonPhaseIdle || m.generation != "gen-3" {
		t.Fatalf("stale rotate reply after snapshot wedged state: rotating=%v phase=%q gen=%q", m.rotating, m.phase, m.generation)
	}

	// Case 3: ApplyStatusResult syncs m.rotating back to false when daemon is idle.
	m.rotating = true
	m.phase = deskDaemonPhaseRotating
	m.ApplyStatusResult(DeskDaemonStatus{
		Alive:      true,
		Phase:      deskDaemonPhaseIdle,
		Generation: "gen-3",
		SessionID:  "sess-3",
		StreamID:   "s1",
	}, nil)
	if m.rotating || m.phase != deskDaemonPhaseIdle {
		t.Fatalf("ApplyStatusResult did not clear rotating: rotating=%v phase=%q", m.rotating, m.phase)
	}
}

func TestDeskAttachUTF8TruncationReconcileNoteAndSendingWidth(t *testing.T) {
	now := time.Now().UTC()
	m := newDeskAttachModel("tty-utf8", false)
	m.alive = true
	m.conn = deskAttachConnLive

	// Multi-byte UTF-8 thinking snippet (>64 bytes, 70 multi-byte runes) and uncertain preview (>80 bytes).
	multiByte := strings.Repeat("語", 90)
	m.ApplyLiveEvent(DeskUIEvent{Seq: 1, StreamID: "s1", At: now, Kind: DeskUIEventTurnStart, TurnID: "t1"})
	m.ApplyLiveEvent(DeskUIEvent{Seq: 2, StreamID: "s1", At: now, Kind: DeskUIEventAssistantThinkingDelta, TurnID: "t1", Delta: multiByte})
	m.ApplyInputsResult([]DeskInputRecord{{InputID: "u1", Text: multiByte, State: DeskInputUncertain}}, nil)

	// Reconcile note renders cleanly in green/dim (✓), NOT red error (!).
	m.ApplyReconcileResult(DeskInputRecord{
		InputID:           "u1",
		Text:              "prompt text",
		State:             DeskInputReconciled,
		ReconcileDecision: "acknowledged",
		ReconcileNote:     "checked transcript",
	}, nil)

	frame := m.Render(110, 40, now)
	if !utf8.ValidString(frame) {
		t.Fatal("rendered frame contains invalid UTF-8 after truncation")
	}
	// Also render with full activity visible to verify UTF-8 truncation in thinking summaries.
	m.HandleKey("\x0f")
	fullFrame := m.Render(110, 40, now)
	if !utf8.ValidString(fullFrame) || !strings.Contains(fullFrame, "▸ thinking") {
		t.Fatalf("full-activity rendered frame invalid UTF-8 or missing thinking summary:\n%s", fullFrame)
	}
	if strings.Contains(frame, "! checked transcript") {
		t.Fatalf("reconcile note rendered as error (!):\n%s", frame)
	}
	if !strings.Contains(frame, "✓ acknowledged: checked transcript") {
		t.Fatalf("reconcile note missing benign ✓ line:\n%s", frame)
	}

	// Composer width uses display cell width for "… " (2 cells, not 4 bytes).
	m.draft.Text = strings.Repeat("x", 30)
	m.draft.Cursor = 30
	m.draft.Sending = true
	rows := m.renderComposerRows(20, 4)
	if len(rows) < 2 {
		t.Fatalf("expected wrapped composer rows, got %d", len(rows))
	}
	// Strip ANSI escapes from first row and verify exact display width == 20.
	plain := strings.NewReplacer(ansiBold, "", ansiReset, "", ansiDim, "").Replace(rows[0])
	if got := deskAttachCellWidth(plain); got != 20 {
		t.Fatalf("sending composer row cell width = %d, want 20 (%q)", got, plain)
	}
}

func TestDeskAttachNonTTYStartDoesNotStartDaemon(t *testing.T) {
	cfg := Config{CoordinatorMode: coordinatorModeDelegated, Desk: DeskConfig{Daemon: false}}
	startCalled := false
	err := runDeskAttach(cfg, deskAttachOpts{
		Start:  true,
		Stdin:  strings.NewReader(""),
		Stdout: io.Discard,
		Dial:   func() (deskAttachClient, bool) { return nil, false },
		StartDaemon: func(time.Duration) (DeskDaemonStatus, error) {
			startCalled = true
			return DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle}, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "requires an interactive terminal") {
		t.Fatalf("non-TTY --start err = %v, want requires an interactive terminal", err)
	}
	if startCalled {
		t.Fatal("StartDaemon was called even though stdin was not a TTY")
	}
}

func TestDeskAttachConsecutivePreReadyResetBackoff(t *testing.T) {
	var streamAttempts atomic.Int32
	fc := &fakeDeskAttachClient{
		snapshots: []DeskDaemonSnapshot{
			{
				StreamID: "s1",
				BaseSeq:  1,
				LastSeq:  1,
				Status:   DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, StreamID: "s1"},
			},
		},
		streamFn: func(ctx context.Context, _ int, _ string, _ int64, onFrame func(DeskDaemonStreamFrame) error) error {
			streamAttempts.Add(1)
			// Immediately emit reset_required with NO intervening ready frame.
			return onFrame(DeskDaemonStreamFrame{
				Type:          "reset_required",
				StreamID:      "s1",
				ResetRequired: true,
				ResetReason:   "cursor_expired",
			})
		},
	}

	sess := newDeskAttachSession(context.Background(), deskAttachOpts{
		ClientID:    "tty-reset-backoff",
		Dial:        func() (deskAttachClient, bool) { return fc, true },
		BackoffBase: 40 * time.Millisecond,
		BackoffMax:  160 * time.Millisecond,
	}, nil)
	sess.Start()
	time.Sleep(150 * time.Millisecond)
	sess.Close()

	// Without backoff this would spin hundreds/thousands of times in 150ms.
	// With 1 immediate retry + 40ms + 80ms backoff, attempts stay tightly bounded.
	got := streamAttempts.Load()
	if got < 2 || got > 6 {
		t.Fatalf("consecutive pre-ready reset attempts in 150ms = %d, want bounded [2..6]", got)
	}
}

func attachSeedScrollableTimeline(m *deskAttachModel, count int) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for i := 1; i <= count; i++ {
		m.ApplyLiveEvent(DeskUIEvent{
			Seq:      int64(i),
			StreamID: "s-scroll",
			At:       now.Add(time.Duration(i) * time.Second),
			Kind:     DeskUIEventDaemonNotice,
			Notice:   fmt.Sprintf("timeline notice line %02d", i),
		})
	}
	m.Render(100, 14, now)
}

func stripDeskAttachANSI(s string) string {
	return ansiSeq.ReplaceAllString(s, "")
}

func TestDeskAttachKeybindsFlagConfigAndSlashCommand(t *testing.T) {
	fc := &fakeDeskAttachClient{
		snapshots: []DeskDaemonSnapshot{{Status: DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle}}},
	}

	// 1. Resolution precedence: unset -> emacs, config [desk] keybinds -> config value,
	//    CLI --keybinds -> overrides config, invalid -> fails fast before dialing.
	for _, tc := range []struct {
		name     string
		cfgMode  string
		flagMode string
		wantMode string
		wantErr  string
	}{
		{name: "default_unset", wantMode: deskKeybindsEmacs},
		{name: "config_vim", cfgMode: deskKeybindsVim, wantMode: deskKeybindsVim},
		{name: "config_default", cfgMode: deskKeybindsDefault, wantMode: deskKeybindsDefault},
		{name: "flag_overrides_config", cfgMode: deskKeybindsDefault, flagMode: "VIM", wantMode: deskKeybindsVim},
		{name: "invalid_flag", cfgMode: deskKeybindsEmacs, flagMode: "vi", wantErr: "invalid --keybinds"},
		{name: "invalid_config", cfgMode: "nano", wantErr: "invalid [desk] keybinds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialed := false
			var gotOpts deskAttachOpts
			err := runDeskAttach(Config{Desk: DeskConfig{Keybinds: tc.cfgMode}}, deskAttachOpts{
				Keybinds: tc.flagMode,
				Dial: func() (deskAttachClient, bool) {
					dialed = true
					return fc, true
				},
				RunTUI: func(_ context.Context, _ Config, opts deskAttachOpts) error {
					gotOpts = opts
					return nil
				},
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				if dialed {
					t.Fatal("invalid keybinds unexpectedly dialed daemon")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err = %v", err)
			}
			if gotOpts.Keybinds != tc.wantMode {
				t.Fatalf("resolved Keybinds = %q, want %q", gotOpts.Keybinds, tc.wantMode)
			}
		})
	}

	// 2. CLI help mentions --keybinds and explicit empty --keybinds "" is rejected.
	var helpOut bytes.Buffer
	if err := deskAttachCmd(commandEnv{Stdout: &helpOut, Getenv: func(string) string { return "" }}, []string{"--help"}); err != nil {
		t.Fatalf("--help err = %v", err)
	}
	if !strings.Contains(helpOut.String(), "--keybinds default|emacs|vim") {
		t.Fatalf("--help missing --keybinds usage: %q", helpOut.String())
	}
	if err := deskAttachCmd(commandEnv{Stdout: io.Discard, Getenv: func(string) string { return "" }}, []string{"--keybinds", ""}); err == nil || !strings.Contains(err.Error(), "invalid --keybinds") {
		t.Fatalf("empty --keybinds err = %v, want invalid --keybinds", err)
	}
	if err := deskAttachCmd(commandEnv{Stdout: io.Discard, Getenv: func(string) string { return "" }}, []string{"--keybinds", "bogus"}); err == nil || !strings.Contains(err.Error(), "invalid --keybinds") {
		t.Fatalf("bogus --keybinds err = %v, want invalid --keybinds", err)
	}

	// 3. Runtime /keybinds slash command, status badges, and /help text.
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	m := newDeskAttachModel("tty-kb", false)
	m.alive = true
	m.conn = deskAttachConnLive
	if m.KeybindMode() != deskAttachKeybindEmacs {
		t.Fatalf("default mode = %q, want emacs", m.KeybindMode())
	}
	if frame := m.Render(100, 24, now); !strings.Contains(frame, "[EMACS]") {
		t.Fatalf("missing [EMACS] badge:\n%s", frame)
	}

	// /keybinds with no args reports active mode without changing it.
	attachTypeKeys(m, "/keybinds")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionNone {
		t.Fatalf("/keybinds emitted daemon action %+v", act)
	}
	if m.KeybindMode() != deskAttachKeybindEmacs || !strings.Contains(m.statusMsg, "Keybinds: emacs") {
		t.Fatalf("after /keybinds: mode=%q status=%q", m.KeybindMode(), m.statusMsg)
	}

	// Invalid /keybinds arg keeps current mode intact.
	attachTypeKeys(m, "/keybinds vi")
	m.HandleKey("\r")
	if m.KeybindMode() != deskAttachKeybindEmacs || m.statusTone != "err" {
		t.Fatalf("invalid /keybinds mutated state: mode=%q tone=%q status=%q", m.KeybindMode(), m.statusTone, m.statusMsg)
	}
	attachTypeKeys(m, "/keybinds vim extra")
	m.HandleKey("\r")
	if m.KeybindMode() != deskAttachKeybindEmacs || m.statusTone != "warn" {
		t.Fatalf("extra args /keybinds mutated state: mode=%q tone=%q", m.KeybindMode(), m.statusTone)
	}

	// Switch to default -> [DEFAULT] badge.
	attachTypeKeys(m, "/keybinds default")
	m.HandleKey("\r")
	if m.KeybindMode() != deskAttachKeybindDefault {
		t.Fatalf("mode = %q, want default", m.KeybindMode())
	}
	if frame := m.Render(100, 24, now); !strings.Contains(frame, "[DEFAULT]") {
		t.Fatalf("missing [DEFAULT] badge:\n%s", frame)
	}

	// Switch to vim -> starts in INSERT with [VIM INSERT] badge and I> prefix.
	attachTypeKeys(m, "/keybinds vim")
	m.HandleKey("\r")
	if m.KeybindMode() != deskAttachKeybindVim || m.VimSubmode() != deskAttachVimInsert {
		t.Fatalf("mode=%q submode=%q, want vim/INSERT", m.KeybindMode(), m.VimSubmode())
	}
	if frame := m.Render(100, 24, now); !strings.Contains(frame, "[VIM INSERT]") || !strings.Contains(frame, "I> ") {
		t.Fatalf("missing [VIM INSERT] / I> badge:\n%s", frame)
	}

	// Esc enters NORMAL with [VIM NORMAL] badge, N> prefix, and pending operator/count display.
	attachTypeKeys(m, "héllo 世界")
	m.HandleKey("\x1b")
	if m.VimSubmode() != deskAttachVimNormal {
		t.Fatalf("submode = %q, want NORMAL", m.VimSubmode())
	}
	m.HandleKey("2")
	m.HandleKey("d")
	normalFrame := m.Render(100, 24, now)
	if !strings.Contains(normalFrame, "[VIM NORMAL 2d]") || !strings.Contains(normalFrame, "N> ") {
		t.Fatalf("missing [VIM NORMAL 2d] / N> badge:\n%s", normalFrame)
	}
	// Verify every composer row in Vim NORMAL (with multi-byte UTF-8 + block cursor) has exact cell width.
	for _, width := range []int{16, 20, 40} {
		rows := m.renderComposerRows(width, 4)
		for idx, row := range rows {
			plain := stripDeskAttachANSI(row)
			if got := deskAttachCellWidth(plain); got != width {
				t.Fatalf("vim normal composer row %d width=%d, want %d (%q)", idx, got, width, plain)
			}
		}
		statusPlain := stripDeskAttachANSI(m.renderStatusLine(width))
		if got := deskAttachCellWidth(statusPlain); got != width {
			t.Fatalf("status line width=%d, want %d (%q)", got, width, statusPlain)
		}
	}
	m.HandleKey("\x1b") // cancel pending 2d

	// /help mentions /keybinds.
	m.HandleKey("d")
	m.HandleKey("d")
	m.HandleKey("i")
	attachTypeKeys(m, "/help")
	m.HandleKey("\r")
	helpFrame := m.Render(110, 40, now)
	if !strings.Contains(helpFrame, "/keybinds [default|emacs|vim]") {
		t.Fatalf("/help missing /keybinds documentation:\n%s", helpFrame)
	}
}

func TestDeskAttachDefaultKeybindsMode(t *testing.T) {
	m := newDeskAttachModelWithKeybinds("tty-default", false, deskAttachKeybindDefault)
	attachSeedScrollableTimeline(m, 30)

	// Standard typing, arrows, Home/End, Ctrl-Left/Right, Backspace, Delete, Tab, newline.
	attachTypeKeys(m, "hello world")
	m.HandleKey("\x1b[H") // Home
	if m.draft.Cursor != 0 {
		t.Fatalf("Home cursor = %d, want 0", m.draft.Cursor)
	}
	m.HandleKey("\x1b[1;5C") // Ctrl-Right
	if m.draft.Cursor != 5 {
		t.Fatalf("Ctrl-Right cursor = %d, want 5", m.draft.Cursor)
	}
	m.HandleKey("\x1b[1;5D") // Ctrl-Left
	if m.draft.Cursor != 0 {
		t.Fatalf("Ctrl-Left cursor = %d, want 0", m.draft.Cursor)
	}
	m.HandleKey("\x1b[3~") // Delete 'h'
	if m.draft.Text != "ello world" {
		t.Fatalf("Delete text = %q, want %q", m.draft.Text, "ello world")
	}
	m.HandleKey("\x1b[F") // End
	m.HandleKey("\x7f")   // Backspace 'd'
	if m.draft.Text != "ello worl" {
		t.Fatalf("Backspace text = %q, want %q", m.draft.Text, "ello worl")
	}

	// Emacs chords must NOT mutate text or cursor in default mode.
	beforeText, beforeCursor := m.draft.Text, m.draft.Cursor
	for _, emacsKey := range []string{"\x01", "\x05", "\x02", "\x06", "\x0b", "\x15", "\x17", "\x19", "\x1bb", "\x1bf", "\x1bd", "\x10", "\x0e", "\x04"} {
		m.HandleKey(emacsKey)
		if m.draft.Text != beforeText || m.draft.Cursor != beforeCursor || m.quit {
			t.Fatalf("default mode reacted to emacs key %q: text=%q cursor=%d quit=%v", emacsKey, m.draft.Text, m.draft.Cursor, m.quit)
		}
	}

	// Multiline Up/Down navigates composer lines; single-line Up/Down scrolls timeline.
	m.HandleKey("\x1b\r") // Alt+Enter newline
	attachTypeKeys(m, "second")
	m.HandleKey("\x1b[A") // Up -> line 0
	if m.draft.Cursor > len([]rune("ello worl")) {
		t.Fatalf("multiline Up cursor = %d, expected on first line", m.draft.Cursor)
	}
	m.HandleKey("\x1b[B") // Down -> line 1
	if m.draft.Cursor <= len([]rune("ello worl")) {
		t.Fatalf("multiline Down cursor = %d, expected on second line", m.draft.Cursor)
	}

	// Esc with draft preserves draft; empty Ctrl-D detaches; idle Esc detaches.
	m.HandleKey("\x1b")
	if m.quit || m.draft.Text == "" {
		t.Fatalf("Esc with draft quit=%v text=%q", m.quit, m.draft.Text)
	}
	m.clearDraft()
	m.HandleKey("\x1b[A") // single-line/empty Up scrolls timeline
	if m.stickToBottom {
		t.Fatal("Up on empty draft did not scroll timeline")
	}
	m.HandleKey("\x07") // Ctrl-G restores live tail
	if !m.stickToBottom {
		t.Fatal("Ctrl-G did not restore stickToBottom")
	}
	m.HandleKey("\x04") // Ctrl-D when empty detaches
	if !m.quit {
		t.Fatal("Ctrl-D on empty draft in default mode did not detach")
	}

	m2 := newDeskAttachModelWithKeybinds("tty-default-esc", false, deskAttachKeybindDefault)
	m2.HandleKey("\x1b")
	if !m2.quit {
		t.Fatal("idle Esc in default mode did not detach")
	}
}

func TestDeskAttachEmacsKeybindsAndKillRing(t *testing.T) {
	m := newDeskAttachModelWithKeybinds("tty-emacs", false, deskAttachKeybindEmacs)
	attachSeedScrollableTimeline(m, 30)

	// Alt-B / Alt-F word navigation across ASCII, punctuation, and multi-byte UTF-8.
	attachTypeKeys(m, "café-naïve world")
	m.HandleKey("\x1bb") // before "world"
	if m.draft.Cursor != 11 {
		t.Fatalf("Alt-B #1 cursor = %d, want 11", m.draft.Cursor)
	}
	m.HandleKey("\x1bb") // before "naïve"
	if m.draft.Cursor != 5 {
		t.Fatalf("Alt-B #2 cursor = %d, want 5", m.draft.Cursor)
	}
	m.HandleKey("\x1bb") // before "café"
	if m.draft.Cursor != 0 {
		t.Fatalf("Alt-B #3 cursor = %d, want 0", m.draft.Cursor)
	}
	m.HandleKey("\x1bf") // after "café"
	if m.draft.Cursor != 4 {
		t.Fatalf("Alt-F #1 cursor = %d, want 4", m.draft.Cursor)
	}
	m.HandleKey("\x1bf") // after "naïve"
	if m.draft.Cursor != 10 {
		t.Fatalf("Alt-F #2 cursor = %d, want 10", m.draft.Cursor)
	}

	// Alt-D forward-kill word -> kill-ring -> Ctrl-Y yank.
	m.HandleKey("\x01")  // Ctrl-A
	m.HandleKey("\x1bd") // Alt-D kills "café"
	if m.draft.Text != "-naïve world" || m.draft.Cursor != 0 {
		t.Fatalf("after Alt-D #1: text=%q cursor=%d", m.draft.Text, m.draft.Cursor)
	}
	m.HandleKey("\x1bd") // consecutive Alt-D merges "-naïve" -> kill-ring top = "café-naïve"
	if m.draft.Text != " world" || m.draft.Cursor != 0 {
		t.Fatalf("after Alt-D #2: text=%q cursor=%d", m.draft.Text, m.draft.Cursor)
	}
	m.HandleKey("\x19") // Ctrl-Y restores "café-naïve"
	if m.draft.Text != "café-naïve world" || m.draft.Cursor != 10 {
		t.Fatalf("after Ctrl-Y: text=%q cursor=%d", m.draft.Text, m.draft.Cursor)
	}

	// Ctrl-D forward-delete when non-empty (and no-op at end of non-empty draft — never detaches).
	m.HandleKey("\x04") // deletes ' ' at index 10
	if m.draft.Text != "café-naïveworld" || m.quit {
		t.Fatalf("Ctrl-D mid-draft: text=%q quit=%v", m.draft.Text, m.quit)
	}
	m.HandleKey("\x05") // Ctrl-E to end
	m.HandleKey("\x04") // at end of non-empty draft: must NOT detach
	if m.quit || m.draft.Text != "café-naïveworld" {
		t.Fatalf("Ctrl-D at end of non-empty draft: text=%q quit=%v", m.draft.Text, m.quit)
	}

	// Ctrl-K, Ctrl-U, Ctrl-W kill-ring + Ctrl-Y + Alt-Y yank-pop.
	m.clearDraft()
	attachTypeKeys(m, "alpha beta gamma")
	m.HandleKey("\x17") // Ctrl-W kills "gamma"
	if m.draft.Text != "alpha beta " {
		t.Fatalf("after Ctrl-W: %q", m.draft.Text)
	}
	m.HandleKey("\x01") // non-kill breaks consecutive merge
	m.HandleKey("\x06") // Ctrl-F x5 -> before " beta "
	m.HandleKey("\x06")
	m.HandleKey("\x06")
	m.HandleKey("\x06")
	m.HandleKey("\x06")
	m.HandleKey("\x0b") // Ctrl-K kills " beta "
	if m.draft.Text != "alpha" {
		t.Fatalf("after Ctrl-K: %q", m.draft.Text)
	}
	m.HandleKey("\x02") // Ctrl-B breaks consecutive merge
	m.HandleKey("\x15") // Ctrl-U kills "alph"
	if m.draft.Text != "a" || m.draft.Cursor != 0 {
		t.Fatalf("after Ctrl-U: text=%q cursor=%d", m.draft.Text, m.draft.Cursor)
	}
	m.HandleKey("\x19") // Ctrl-Y yanks "alph"
	if m.draft.Text != "alpha" {
		t.Fatalf("after Ctrl-Y #1: %q", m.draft.Text)
	}
	m.HandleKey("\x1by") // Alt-Y cycles to " beta "
	if m.draft.Text != " beta a" {
		t.Fatalf("after Alt-Y #1: %q", m.draft.Text)
	}
	m.HandleKey("\x1by") // Alt-Y cycles to "gamma"
	if m.draft.Text != "gammaa" {
		t.Fatalf("after Alt-Y #2: %q", m.draft.Text)
	}

	// Consecutive backward kills (Ctrl-W + Ctrl-W) prepend in kill-ring.
	m.clearDraft()
	attachTypeKeys(m, "one two three")
	m.HandleKey("\x17") // kills "three"
	m.HandleKey("\x17") // merges "two " before "three" -> "two three"
	if m.draft.Text != "one " {
		t.Fatalf("after 2x Ctrl-W: %q", m.draft.Text)
	}
	m.HandleKey("\x19") // Ctrl-Y restores "two three"
	if m.draft.Text != "one two three" {
		t.Fatalf("after merged Ctrl-Y: %q", m.draft.Text)
	}

	// Ctrl-P / Ctrl-N: single-line scrolls timeline; multiline navigates composer lines first.
	m.clearDraft()
	attachTypeKeys(m, "single")
	m.HandleKey("\x10") // Ctrl-P scrolls up
	if m.stickToBottom {
		t.Fatal("single-line Ctrl-P did not scroll timeline up")
	}
	m.HandleKey("\x07") // live tail
	m.HandleKey("\n")
	attachTypeKeys(m, "second")
	m.HandleKey("\x10") // Ctrl-P moves to line 0 without scrolling timeline
	if !m.stickToBottom || m.draft.Cursor != 6 {
		t.Fatalf("multiline Ctrl-P: stick=%v cursor=%d, want true / 6", m.stickToBottom, m.draft.Cursor)
	}
	m.HandleKey("\x0e") // Ctrl-N moves back to line 1
	if m.draft.Cursor != 13 {
		t.Fatalf("multiline Ctrl-N cursor = %d, want 13", m.draft.Cursor)
	}
	m.HandleKey("\x10") // back to line 0
	m.HandleKey("\x10") // already on line 0 -> scrolls timeline up
	if m.stickToBottom {
		t.Fatal("Ctrl-P at first line did not scroll timeline")
	}

	// Ctrl-D when empty detaches cleanly.
	m.clearDraft()
	m.HandleKey("\x04")
	if !m.quit {
		t.Fatal("Ctrl-D on empty draft in emacs mode did not detach")
	}
}

func TestDeskAttachVimModalEditingFull(t *testing.T) {
	m := newDeskAttachModelWithKeybinds("tty-vim", false, deskAttachKeybindVim)
	attachSeedScrollableTimeline(m, 40)

	// 1. Starts in INSERT; Esc enters NORMAL without detaching even when idle!
	if m.VimSubmode() != deskAttachVimInsert {
		t.Fatalf("initial vim submode = %q, want INSERT", m.VimSubmode())
	}
	m.HandleKey("\x1b")
	if m.quit || m.VimSubmode() != deskAttachVimNormal {
		t.Fatalf("idle Esc in vim: quit=%v submode=%q", m.quit, m.VimSubmode())
	}
	// Repeated Esc in NORMAL still never detaches.
	m.HandleKey("\x1b")
	if m.quit || m.VimSubmode() != deskAttachVimNormal {
		t.Fatalf("repeated Esc in vim NORMAL: quit=%v submode=%q", m.quit, m.VimSubmode())
	}

	// 2. Timeline scrolling in NORMAL mode (empty composer):
	//    k/j, Ctrl-U/Ctrl-D (never detaches!), Ctrl-B/Ctrl-F, Ctrl-Y/Ctrl-E, gg/G.
	m.HandleKey("k")
	if m.stickToBottom {
		t.Fatal("k in NORMAL on empty composer did not scroll up")
	}
	offAfterK := m.scrollFromTop
	m.HandleKey("j")
	if !m.stickToBottom && m.scrollFromTop <= offAfterK {
		t.Fatalf("j did not scroll down: before=%d after=%d", offAfterK, m.scrollFromTop)
	}
	m.HandleKey("\x15") // Ctrl-U half-page up
	if m.stickToBottom || m.quit {
		t.Fatalf("Ctrl-U in NORMAL: stick=%v quit=%v", m.stickToBottom, m.quit)
	}
	offAfterU := m.scrollFromTop
	m.HandleKey("\x04") // Ctrl-D half-page down (MUST NOT detach even when empty!)
	if m.quit {
		t.Fatal("Ctrl-D in vim NORMAL detached on empty composer")
	}
	if !m.stickToBottom && m.scrollFromTop <= offAfterU {
		t.Fatalf("Ctrl-D did not scroll down: before=%d after=%d", offAfterU, m.scrollFromTop)
	}
	m.HandleKey("g")
	m.HandleKey("g") // gg -> top of timeline
	if m.stickToBottom || m.scrollFromTop != 0 {
		t.Fatalf("gg on empty composer: stick=%v off=%d", m.stickToBottom, m.scrollFromTop)
	}
	m.HandleKey("G") // G -> live bottom
	if !m.stickToBottom {
		t.Fatal("G on empty composer did not jump to bottom")
	}
	m.HandleKey("\x02") // Ctrl-B full-page up
	if m.stickToBottom {
		t.Fatal("Ctrl-B did not scroll up")
	}
	m.HandleKey("\x06") // Ctrl-F full-page down
	if !m.stickToBottom {
		t.Fatal("Ctrl-F did not scroll back to bottom")
	}

	// 3. Insert entry i/a/I/A/o/O + motions h/j/k/l, w/b/e, 0/^/$, gg/G + UTF-8.
	m.HandleKey("i")
	if m.VimSubmode() != deskAttachVimInsert {
		t.Fatal("i did not enter INSERT")
	}
	attachTypeKeys(m, "  héllo 世界 foo")
	m.HandleKey("\x1b") // NORMAL: cursor backs up onto 'o' (index 13)
	if m.VimSubmode() != deskAttachVimNormal || m.draft.Cursor != 13 {
		t.Fatalf("after Esc from insert: submode=%q cursor=%d, want NORMAL / 13", m.VimSubmode(), m.draft.Cursor)
	}
	m.HandleKey("0")
	if m.draft.Cursor != 0 {
		t.Fatalf("0 cursor = %d, want 0", m.draft.Cursor)
	}
	m.HandleKey("^")
	if m.draft.Cursor != 2 { // 'h'
		t.Fatalf("^ cursor = %d, want 2", m.draft.Cursor)
	}
	m.HandleKey("e")
	if m.draft.Cursor != 6 { // 'o' in héllo
		t.Fatalf("e cursor = %d, want 6", m.draft.Cursor)
	}
	m.HandleKey("w")
	if m.draft.Cursor != 8 { // '世'
		t.Fatalf("w cursor = %d, want 8", m.draft.Cursor)
	}
	m.HandleKey("w")
	if m.draft.Cursor != 11 { // 'f'
		t.Fatalf("w #2 cursor = %d, want 11", m.draft.Cursor)
	}
	m.HandleKey("2")
	m.HandleKey("b") // 2b -> back to 'h' (index 2)
	if m.draft.Cursor != 2 {
		t.Fatalf("2b cursor = %d, want 2", m.draft.Cursor)
	}
	m.HandleKey("3")
	m.HandleKey("l") // 3l -> index 5
	if m.draft.Cursor != 5 {
		t.Fatalf("3l cursor = %d, want 5", m.draft.Cursor)
	}
	m.HandleKey("2")
	m.HandleKey("h") // 2h -> index 3
	if m.draft.Cursor != 3 {
		t.Fatalf("2h cursor = %d, want 3", m.draft.Cursor)
	}
	m.HandleKey("$")
	if m.draft.Cursor != 13 {
		t.Fatalf("$ cursor = %d, want 13", m.draft.Cursor)
	}

	// a, A, I, o, O insert entry + undo of o/O.
	m.HandleKey("A")
	attachTypeKeys(m, "!")
	m.HandleKey("\x1b")
	if m.draft.Text != "  héllo 世界 foo!" {
		t.Fatalf("after A: %q", m.draft.Text)
	}
	m.HandleKey("I")
	attachTypeKeys(m, ">")
	m.HandleKey("\x1b")
	if m.draft.Text != "  >héllo 世界 foo!" {
		t.Fatalf("after I: %q", m.draft.Text)
	}
	m.HandleKey("a")
	attachTypeKeys(m, " ")
	m.HandleKey("\x1b")
	if m.draft.Text != "  > héllo 世界 foo!" {
		t.Fatalf("after a: %q", m.draft.Text)
	}
	m.HandleKey("o")
	attachTypeKeys(m, "line2")
	m.HandleKey("\x1b")
	m.HandleKey("O")
	attachTypeKeys(m, "line1.5")
	m.HandleKey("\x1b")
	if m.draft.Text != "  > héllo 世界 foo!\nline1.5\nline2" {
		t.Fatalf("after o/O: %q", m.draft.Text)
	}

	// Multiline j/k/gg/G + numeric line jump 2G and 3gg.
	m.HandleKey("g")
	m.HandleKey("g") // line 0 first non-blank ('>')
	if m.draft.Cursor != 2 {
		t.Fatalf("multiline gg cursor = %d, want 2", m.draft.Cursor)
	}
	m.HandleKey("G") // last line ('l' of line2)
	if want := len([]rune("  > héllo 世界 foo!\nline1.5\n")); m.draft.Cursor != want {
		t.Fatalf("multiline G cursor = %d, want %d", m.draft.Cursor, want)
	}
	m.HandleKey("k") // up to line1.5
	if want := len([]rune("  > héllo 世界 foo!\n")); m.draft.Cursor != want {
		t.Fatalf("multiline k cursor = %d, want %d", m.draft.Cursor, want)
	}
	m.HandleKey("j") // down to line2
	if want := len([]rune("  > héllo 世界 foo!\nline1.5\n")); m.draft.Cursor != want {
		t.Fatalf("multiline j cursor = %d, want %d", m.draft.Cursor, want)
	}
	m.HandleKey("2")
	m.HandleKey("G") // line 2 (1-indexed -> "line1.5")
	if want := len([]rune("  > héllo 世界 foo!\n")); m.draft.Cursor != want {
		t.Fatalf("2G cursor = %d, want %d", m.draft.Cursor, want)
	}

	// 4. Operators & edits: x, xp, dw vs cw, D, C, dd, cc, yy, p, P, counts, and u!
	m.clearDraft()
	attachTypeKeys(m, "one two three four")
	m.HandleKey("\x1b")
	m.HandleKey("0")
	// dw consumes trailing space; cw preserves trailing space.
	m.HandleKey("d")
	m.HandleKey("w")
	if m.draft.Text != "two three four" {
		t.Fatalf("dw text = %q, want %q", m.draft.Text, "two three four")
	}
	m.HandleKey("u")
	if m.draft.Text != "one two three four" || m.draft.Cursor != 0 {
		t.Fatalf("u after dw: text=%q cursor=%d", m.draft.Text, m.draft.Cursor)
	}
	m.HandleKey("c")
	m.HandleKey("w")
	if m.VimSubmode() != deskAttachVimInsert || m.draft.Text != " two three four" {
		t.Fatalf("cw state: submode=%q text=%q", m.VimSubmode(), m.draft.Text)
	}
	attachTypeKeys(m, "ONE")
	m.HandleKey("\x1b")
	if m.draft.Text != "ONE two three four" {
		t.Fatalf("after cw+ONE: %q", m.draft.Text)
	}
	// Single u undoes the entire cw+insert session atomically!
	m.HandleKey("u")
	if m.draft.Text != "one two three four" {
		t.Fatalf("u after cw+ONE: %q, want %q", m.draft.Text, "one two three four")
	}

	// d2w and 2dw and 2cw count prefixes.
	m.HandleKey("0")
	m.HandleKey("d")
	m.HandleKey("2")
	m.HandleKey("w")
	if m.draft.Text != "three four" {
		t.Fatalf("d2w text = %q, want %q", m.draft.Text, "three four")
	}
	m.HandleKey("u")
	m.HandleKey("2")
	m.HandleKey("c")
	m.HandleKey("w")
	attachTypeKeys(m, "pair")
	m.HandleKey("\x1b")
	if m.draft.Text != "pair three four" {
		t.Fatalf("2cw text = %q, want %q", m.draft.Text, "pair three four")
	}

	// x, 3x, xp transpose, D, C.
	m.clearDraft()
	attachTypeKeys(m, "abcdef")
	m.HandleKey("\x1b")
	m.HandleKey("0")
	m.HandleKey("x") // deletes 'a' -> "bcdef"
	m.HandleKey("p") // pastes 'a' after 'b' -> "bacdef"
	if m.draft.Text != "bacdef" || m.draft.Cursor != 1 {
		t.Fatalf("xp transpose: text=%q cursor=%d", m.draft.Text, m.draft.Cursor)
	}
	m.HandleKey("3")
	m.HandleKey("x") // deletes "acd" -> "bef"
	if m.draft.Text != "bef" {
		t.Fatalf("3x text = %q, want %q", m.draft.Text, "bef")
	}
	m.HandleKey("D") // deletes "ef" -> "b"
	if m.draft.Text != "b" {
		t.Fatalf("D text = %q, want %q", m.draft.Text, "b")
	}
	m.HandleKey("C") // deletes "b" + INSERT
	attachTypeKeys(m, "replaced")
	m.HandleKey("\x1b")
	if m.draft.Text != "replaced" {
		t.Fatalf("C text = %q, want %q", m.draft.Text, "replaced")
	}
	m.HandleKey("2")
	m.HandleKey("u") // undoes C and D -> "bef"
	if m.draft.Text != "bef" {
		t.Fatalf("2u text = %q, want %q", m.draft.Text, "bef")
	}

	// dd, 2dd, cc, yy, 2yy, p, 2p, P (linewise).
	m.clearDraft()
	attachTypeKeys(m, "L1")
	m.HandleKey("\n")
	attachTypeKeys(m, "L2")
	m.HandleKey("\n")
	attachTypeKeys(m, "L3")
	m.HandleKey("\x1b")
	m.HandleKey("g")
	m.HandleKey("g")
	m.HandleKey("y")
	m.HandleKey("y")
	m.HandleKey("p")
	if m.draft.Text != "L1\nL1\nL2\nL3" {
		t.Fatalf("yy+p text = %q, want %q", m.draft.Text, "L1\nL1\nL2\nL3")
	}
	m.HandleKey("2")
	m.HandleKey("d")
	m.HandleKey("d") // deletes L1 + L2 (lines 1..2) -> "L1\nL3"
	if m.draft.Text != "L1\nL3" {
		t.Fatalf("2dd text = %q, want %q", m.draft.Text, "L1\nL3")
	}
	m.HandleKey("c")
	m.HandleKey("c") // changes L3 -> "L1\n" in INSERT
	attachTypeKeys(m, "L3-new")
	m.HandleKey("\x1b")
	if m.draft.Text != "L1\nL3-new" {
		t.Fatalf("cc text = %q, want %q", m.draft.Text, "L1\nL3-new")
	}
	m.HandleKey("u") // undoes cc+insert; unnamed register still holds "L3" from cc
	if m.draft.Text != "L1\nL3" {
		t.Fatalf("u after cc text = %q, want %q", m.draft.Text, "L1\nL3")
	}
	m.HandleKey("2")
	m.HandleKey("p") // pastes "L3" twice below L3
	if m.draft.Text != "L1\nL3\nL3\nL3" {
		t.Fatalf("2p after cc+u text = %q, want %q", m.draft.Text, "L1\nL3\nL3\nL3")
	}
	m.HandleKey("g")
	m.HandleKey("g")
	m.HandleKey("2")
	m.HandleKey("y")
	m.HandleKey("y") // yanks "L1\nL3"
	m.HandleKey("P") // pastes "L1\nL3" above line 0
	if m.draft.Text != "L1\nL3\nL1\nL3\nL3\nL3" {
		t.Fatalf("2yy+P text = %q, want %q", m.draft.Text, "L1\nL3\nL1\nL3\nL3\nL3")
	}

	// Single-line dd + p restores without stray leading newline.
	m.clearDraft()
	attachTypeKeys(m, "solo")
	m.HandleKey("\x1b")
	m.HandleKey("d")
	m.HandleKey("d")
	if m.draft.Text != "" {
		t.Fatalf("solo dd text = %q, want empty", m.draft.Text)
	}
	m.HandleKey("p")
	if m.draft.Text != "solo" {
		t.Fatalf("solo dd+p text = %q, want %q", m.draft.Text, "solo")
	}

	// Pending operator canceled cleanly by Esc; coalesced fast Esc+<key> executes in NORMAL.
	m.HandleKey("2")
	m.HandleKey("d")
	m.HandleKey("\x1b") // cancel 2d
	if m.draft.Text != "solo" || m.editor.vimPendingDisplay() != "" {
		t.Fatalf("Esc cancel failed: text=%q pending=%q", m.draft.Text, m.editor.vimPendingDisplay())
	}
	m.HandleKey("A")
	attachTypeKeys(m, " world")
	// Coalesced Esc+b then d+w (as arrives over fast TTY/SSH reads).
	m.HandleKey("\x1bb")
	if m.VimSubmode() != deskAttachVimNormal || m.draft.Cursor != 5 {
		t.Fatalf("fast Esc+b: submode=%q cursor=%d", m.VimSubmode(), m.draft.Cursor)
	}
	m.HandleKey("d")
	m.HandleKey("w")
	if m.draft.Text != "solo " {
		t.Fatalf("after fast Esc+b dw: %q", m.draft.Text)
	}

	// 5. Bracketed paste in Vim NORMAL mode inserts verbatim (never executes Vim commands!)
	//    and collapses CRLF, and single `u` undoes the entire paste.
	m.clearDraft()
	m.HandleKey("\x1b") // NORMAL on empty draft
	for _, k := range []string{"\x1b[200~", "d", "d", "x", "世", "\r", "\n", "界", "\x1b[201~"} {
		m.HandleKey(k)
	}
	if m.draft.Text != "ddx世\n界" || m.VimSubmode() != deskAttachVimNormal {
		t.Fatalf("bracketed paste in NORMAL: text=%q submode=%q", m.draft.Text, m.VimSubmode())
	}
	m.HandleKey("u")
	if m.draft.Text != "" {
		t.Fatalf("u after bracketed paste in NORMAL: %q, want empty", m.draft.Text)
	}

	// 6. Stream events, snapshots, and rotations never disturb Vim mode/submode/draft/undo.
	m.HandleKey("i")
	attachTypeKeys(m, "keep vim draft")
	m.HandleKey("\x1b")
	origID := m.draft.InputID
	m.ApplyLiveEvent(DeskUIEvent{Seq: 99, StreamID: "s-scroll", Kind: DeskUIEventDaemonNotice, Notice: "incoming"})
	m.ApplySnapshot(DeskDaemonSnapshot{StreamID: "s-new", BaseSeq: 1, LastSeq: 1, Status: DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle}})
	if m.KeybindMode() != deskAttachKeybindVim || m.VimSubmode() != deskAttachVimNormal || m.draft.Text != "keep vim draft" || m.draft.InputID != origID {
		t.Fatalf("stream/snapshot disturbed vim state: mode=%q sub=%q draft=%+v", m.KeybindMode(), m.VimSubmode(), m.draft)
	}

	// 7. Sending guard blocks Vim NORMAL mutations and insert entry while submit is in flight.
	act := m.HandleKey("\r") // submit from NORMAL mode
	if act.Kind != deskAttachActionSubmit || act.Text != "keep vim draft" || !m.draft.Sending {
		t.Fatalf("submit from NORMAL: act=%+v sending=%v", act, m.draft.Sending)
	}
	m.HandleKey("x")
	m.HandleKey("i")
	if m.draft.Text != "keep vim draft" || m.VimSubmode() != deskAttachVimNormal {
		t.Fatalf("Sending guard breached: text=%q submode=%q", m.draft.Text, m.VimSubmode())
	}
	m.ApplySubmitResult(act.InputID, act.Text, DeskInputRecord{InputID: act.InputID, Text: act.Text, State: DeskInputAdmitted}, false, nil)
	if m.draft.Text != "" || m.VimSubmode() != deskAttachVimInsert {
		t.Fatalf("after submit clear: text=%q submode=%q, want empty/INSERT", m.draft.Text, m.VimSubmode())
	}

	// 8. Clean detach in Vim mode via /detach and Ctrl-C when idle.
	attachTypeKeys(m, "/detach")
	m.HandleKey("\r")
	if !m.quit {
		t.Fatal("/detach in vim mode did not detach")
	}
	m2 := newDeskAttachModelWithKeybinds("tty-vim-ctrlc", false, deskAttachKeybindVim)
	m2.HandleKey("\x1b") // NORMAL, idle
	m2.HandleKey("\x03") // Ctrl-C when empty detaches cleanly
	if !m2.quit {
		t.Fatal("Ctrl-C in idle vim NORMAL did not detach")
	}
}

func TestDeskAttachFDLoopVimEscDoesNotDetachAndCtrlCDetaches(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	daemonClient, _ := startTestDeskDaemon(t, env.options())

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = inR.Close()
		_ = inW.Close()
	}()

	var out syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	loopErr := make(chan error, 1)
	go func() {
		loopErr <- runDeskAttachFDLoop(ctx, inR, &out, func() (int, int) { return 110, 32 }, deskAttachOpts{
			ClientID: "tty-vim-fdloop",
			Keybinds: deskKeybindsVim,
			Dial:     dialDeskAttachDefault,
		})
	}()

	waitDeskCondition(t, "vim attach starts in VIM INSERT", func() bool {
		s := out.String()
		return strings.Contains(s, "DESK ATTACH · Live") && strings.Contains(s, "[VIM INSERT]")
	})

	// Bare Esc disambiguates after deskAttachEscTimeout and enters VIM NORMAL without detaching!
	if _, err := inW.WriteString("\x1b"); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "bare Esc enters VIM NORMAL without detaching", func() bool {
		return strings.Contains(out.String(), "[VIM NORMAL]")
	})
	select {
	case err := <-loopErr:
		t.Fatalf("vim bare Esc unexpectedly exited FD loop: %v", err)
	default:
	}

	// Edit with vim modal commands: i -> type -> Esc -> b -> cw -> replace -> Enter.
	if _, err := inW.WriteString("ihello typo"); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "vim insert rendered draft", func() bool {
		return strings.Contains(out.String(), "hello typo")
	})
	markBeforeEsc := len(out.String())
	if _, err := inW.WriteString("\x1b"); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "second bare Esc returned to VIM NORMAL", func() bool {
		return strings.Contains(out.String()[markBeforeEsc:], "[VIM NORMAL]")
	})
	if _, err := inW.WriteString("bcwvim\r"); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "vim-edited prompt submitted and replied", func() bool {
		return strings.Contains(out.String(), "reply: hello vim") && strings.Contains(out.String(), "[done]")
	})

	// Detach cleanly via Ctrl-C while leaving background daemon untouched.
	before, err := daemonClient.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inW.WriteString("\x03"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-loopErr:
		if err != nil {
			t.Fatalf("runDeskAttachFDLoop returned error on Ctrl-C: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Ctrl-C detach in vim mode")
	}

	after, err := daemonClient.Status(context.Background())
	if err != nil {
		t.Fatalf("daemon unreachable after vim Ctrl-C detach: %v", err)
	}
	if !after.Alive || after.PID != before.PID || after.ChildPID != before.ChildPID {
		t.Fatalf("vim Ctrl-C detach affected daemon: before=%+v after=%+v", before, after)
	}
}

func TestDeskAttachResponsesOnlyFlagConfigAndSlashCommand(t *testing.T) {
	fc := &fakeDeskAttachClient{
		snapshots: []DeskDaemonSnapshot{{Status: DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle}}},
	}

	// 1. Resolution precedence: unset defaults to true (responses-only), config [desk] responses_only
	//    opts into full activity when false, CLI flags (--show-activity, --responses-only=false,
	//    --responses-only, --show-thinking) override config, and contradictory flags fail fast.
	for _, tc := range []struct {
		name    string
		cfgVal  *bool
		opts    deskAttachOpts
		want    bool
		wantErr string
	}{
		{name: "default_omitted_is_true", cfgVal: nil, want: true},
		{name: "config_true", cfgVal: boolPtr(true), want: true},
		{name: "config_false_opts_into_full_activity", cfgVal: boolPtr(false), want: false},
		{name: "show_activity_overrides_default", cfgVal: nil, opts: deskAttachOpts{ShowActivity: true, ShowActivitySet: true}, want: false},
		{name: "show_activity_overrides_config_true", cfgVal: boolPtr(true), opts: deskAttachOpts{ShowActivity: true, ShowActivitySet: true}, want: false},
		{name: "show_activity_false_overrides_config_false", cfgVal: boolPtr(false), opts: deskAttachOpts{ShowActivity: false, ShowActivitySet: true}, want: true},
		{name: "responses_only_false_overrides_default", cfgVal: nil, opts: deskAttachOpts{ResponsesOnly: false, ResponsesOnlySet: true}, want: false},
		{name: "responses_only_true_overrides_config_false", cfgVal: boolPtr(false), opts: deskAttachOpts{ResponsesOnly: true, ResponsesOnlySet: true}, want: true},
		{name: "show_thinking_reveals_activity_over_default", cfgVal: nil, opts: deskAttachOpts{ShowThinking: true}, want: false},
		{name: "show_thinking_reveals_activity_over_config_true", cfgVal: boolPtr(true), opts: deskAttachOpts{ShowThinking: true}, want: false},
		{name: "show_thinking_with_responses_only_false_ok", cfgVal: nil, opts: deskAttachOpts{ShowThinking: true, ResponsesOnly: false, ResponsesOnlySet: true}, want: false},
		{name: "show_thinking_with_show_activity_ok", cfgVal: nil, opts: deskAttachOpts{ShowThinking: true, ShowActivity: true, ShowActivitySet: true}, want: false},
		{name: "direct_opts_show_activity_without_flagset", cfgVal: nil, opts: deskAttachOpts{ShowActivity: true}, want: false},
		{name: "conflict_responses_only_true_and_show_activity", cfgVal: nil, opts: deskAttachOpts{ResponsesOnly: true, ResponsesOnlySet: true, ShowActivity: true, ShowActivitySet: true}, wantErr: "cannot be combined"},
		{name: "conflict_responses_only_true_and_show_thinking", cfgVal: nil, opts: deskAttachOpts{ResponsesOnly: true, ResponsesOnlySet: true, ShowThinking: true}, wantErr: "cannot be combined"},
		{name: "conflict_responses_only_false_and_show_activity_false", cfgVal: nil, opts: deskAttachOpts{ResponsesOnly: false, ResponsesOnlySet: true, ShowActivity: false, ShowActivitySet: true}, wantErr: "cannot be combined"},
		{name: "conflict_show_activity_false_and_show_thinking", cfgVal: nil, opts: deskAttachOpts{ShowActivity: false, ShowActivitySet: true, ShowThinking: true}, wantErr: "cannot be combined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialed := false
			var gotOpts deskAttachOpts
			opts := tc.opts
			opts.Dial = func() (deskAttachClient, bool) {
				dialed = true
				return fc, true
			}
			opts.RunTUI = func(_ context.Context, _ Config, resolved deskAttachOpts) error {
				gotOpts = resolved
				return nil
			}
			err := runDeskAttach(Config{Desk: DeskConfig{ResponsesOnly: tc.cfgVal}}, opts)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				if dialed {
					t.Fatal("conflicting flags unexpectedly dialed daemon")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err = %v", err)
			}
			if gotOpts.ResponsesOnly != tc.want {
				t.Fatalf("resolved ResponsesOnly = %v, want %v", gotOpts.ResponsesOnly, tc.want)
			}
			if !gotOpts.ResponsesOnlySet {
				t.Fatal("runDeskAttach should mark resolved ResponsesOnlySet=true")
			}
		})
	}

	// 2. Session defaults to ResponsesOnly=true and honors opt-ins (--show-activity, --show-thinking, --responses-only=false).
	sessDefault := newDeskAttachSession(context.Background(), deskAttachOpts{
		ClientID: "tty-ro-default-sess",
		Dial:     func() (deskAttachClient, bool) { return fc, true },
	}, nil)
	if !sessDefault.model.ResponsesOnly() {
		t.Fatal("newDeskAttachSession default should start in responses-only mode")
	}
	sessActivity := newDeskAttachSession(context.Background(), deskAttachOpts{
		ClientID:     "tty-ro-activity-sess",
		ShowActivity: true,
		Dial:         func() (deskAttachClient, bool) { return fc, true },
	}, nil)
	if sessActivity.model.ResponsesOnly() {
		t.Fatal("newDeskAttachSession with ShowActivity=true should disable responses-only")
	}
	sessThinking := newDeskAttachSession(context.Background(), deskAttachOpts{
		ClientID:     "tty-ro-thinking-sess",
		ShowThinking: true,
		Dial:         func() (deskAttachClient, bool) { return fc, true },
	}, nil)
	if sessThinking.model.ResponsesOnly() || !sessThinking.model.showThinking {
		t.Fatalf("newDeskAttachSession with ShowThinking=true: responsesOnly=%v showThinking=%v, want false/true", sessThinking.model.ResponsesOnly(), sessThinking.model.showThinking)
	}
	sessFlagFalse := newDeskAttachSession(context.Background(), deskAttachOpts{
		ClientID:         "tty-ro-false-sess",
		ResponsesOnly:    false,
		ResponsesOnlySet: true,
		Dial:             func() (deskAttachClient, bool) { return fc, true },
	}, nil)
	if sessFlagFalse.model.ResponsesOnly() {
		t.Fatal("newDeskAttachSession with ResponsesOnlySet=true, ResponsesOnly=false should disable responses-only")
	}

	// 3. CLI flag parsing (--show-activity, --responses-only=false, --show-thinking, --help, conflicts).
	for _, tc := range []struct {
		name    string
		args    []string
		cfgVal  *bool
		want    bool
		wantErr string
	}{
		{name: "no_flags_default_true", args: nil, cfgVal: nil, want: true},
		{name: "no_flags_cfg_false", args: nil, cfgVal: boolPtr(false), want: false},
		{name: "show_activity_flag", args: []string{"--show-activity"}, cfgVal: nil, want: false},
		{name: "responses_only_false_flag", args: []string{"--responses-only=false"}, cfgVal: boolPtr(true), want: false},
		{name: "responses_only_bare_overrides_cfg_false", args: []string{"--responses-only"}, cfgVal: boolPtr(false), want: true},
		{name: "show_thinking_flag_reveals_activity", args: []string{"--show-thinking"}, cfgVal: boolPtr(true), want: false},
		{name: "conflict_responses_only_and_show_activity", args: []string{"--responses-only", "--show-activity"}, cfgVal: nil, wantErr: "cannot be combined"},
		{name: "conflict_responses_only_and_show_thinking", args: []string{"--responses-only", "--show-thinking"}, cfgVal: nil, wantErr: "cannot be combined"},
	} {
		t.Run("cli/"+tc.name, func(t *testing.T) {
			parsed, showHelp, err := parseDeskAttachFlags(tc.args)
			if err != nil || showHelp {
				t.Fatalf("parseDeskAttachFlags(%q) = (%+v, %v, %v)", tc.args, parsed, showHelp, err)
			}
			var gotOpts deskAttachOpts
			parsed.Dial = func() (deskAttachClient, bool) { return fc, true }
			parsed.RunTUI = func(_ context.Context, _ Config, opts deskAttachOpts) error {
				gotOpts = opts
				return nil
			}
			err = runDeskAttach(Config{Desk: DeskConfig{ResponsesOnly: tc.cfgVal}}, parsed)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("runDeskAttach err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("runDeskAttach err = %v", err)
			}
			if gotOpts.ResponsesOnly != tc.want {
				t.Fatalf("resolved ResponsesOnly = %v, want %v", gotOpts.ResponsesOnly, tc.want)
			}
		})
	}
	var helpOut bytes.Buffer
	if err := deskAttachCmd(commandEnv{Stdout: &helpOut, Getenv: func(string) string { return "" }}, []string{"--help"}); err != nil {
		t.Fatalf("--help err = %v", err)
	}
	for _, flagName := range []string{"--show-activity", "--show-thinking", "--responses-only"} {
		if !strings.Contains(helpOut.String(), flagName) {
			t.Fatalf("--help missing %s usage: %q", flagName, helpOut.String())
		}
	}
	if err := deskAttachCmd(commandEnv{Stdout: io.Discard, Getenv: func(string) string { return "" }}, []string{"--responses-only=notabool"}); err == nil || !strings.Contains(err.Error(), "--responses-only") {
		t.Fatalf("invalid --responses-only err = %v, want usage containing --responses-only", err)
	}

	// 4. Runtime /responses and /activity slash commands: default ON, toggles, explicit args, invalid args, /help.
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	m := newDeskAttachModel("tty-ro-slash", false)
	m.alive = true
	m.conn = deskAttachConnLive
	if !m.ResponsesOnly() {
		t.Fatal("default ResponsesOnly should be true")
	}
	onFrame := m.Render(110, 24, now)
	if !strings.Contains(onFrame, "· responses-only") || !strings.Contains(onFrame, "RESPONSES-ONLY: Ctrl-O /activity") {
		t.Fatalf("default responses-only header/hint missing:\n%s", onFrame)
	}

	// Toggle OFF (show full activity) with bare /responses.
	attachTypeKeys(m, "/responses")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionNone {
		t.Fatalf("/responses emitted daemon action %+v", act)
	}
	if m.ResponsesOnly() || m.draft.Text != "" {
		t.Fatalf("after /responses toggle off: responsesOnly=%v draft=%q", m.ResponsesOnly(), m.draft.Text)
	}
	if frame := m.Render(110, 24, now); !strings.Contains(frame, "thinking:muted") || strings.Contains(frame, "· responses-only") {
		t.Fatalf("full-activity header unexpected:\n%s", frame)
	}

	// Toggle back ON with bare /responses.
	attachTypeKeys(m, "/responses")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionNone {
		t.Fatalf("/responses toggle on emitted daemon action %+v", act)
	}
	if !m.ResponsesOnly() {
		t.Fatal("second /responses did not toggle back on")
	}

	// Explicit /responses off / on / all (case-insensitive).
	attachTypeKeys(m, "/responses OFF")
	m.HandleKey("\r")
	if m.ResponsesOnly() {
		t.Fatal("/responses OFF did not disable responses-only")
	}
	attachTypeKeys(m, "/responses ON")
	m.HandleKey("\r")
	if !m.ResponsesOnly() {
		t.Fatal("/responses ON did not enable responses-only")
	}
	attachTypeKeys(m, "/responses all")
	m.HandleKey("\r")
	if m.ResponsesOnly() {
		t.Fatal("/responses all did not disable responses-only")
	}

	// /activity toggle and explicit on/off (case-insensitive).
	attachTypeKeys(m, "/activity")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionNone {
		t.Fatalf("/activity emitted daemon action %+v", act)
	}
	if !m.ResponsesOnly() {
		t.Fatal("/activity toggle from full activity did not re-enable responses-only")
	}
	attachTypeKeys(m, "/activity ON")
	m.HandleKey("\r")
	if m.ResponsesOnly() {
		t.Fatal("/activity ON did not show full activity")
	}
	attachTypeKeys(m, "/activity off")
	m.HandleKey("\r")
	if !m.ResponsesOnly() {
		t.Fatal("/activity off did not enable responses-only")
	}
	attachTypeKeys(m, "/activity")
	m.HandleKey("\r")
	if m.ResponsesOnly() {
		t.Fatal("/activity toggle from responses-only did not show full activity")
	}

	// Invalid / extra args keep current state intact for both /responses and /activity.
	attachTypeKeys(m, "/responses on")
	m.HandleKey("\r")
	for _, tc := range []struct {
		cmd  string
		tone string
	}{
		{"/responses bogus", "err"},
		{"/responses off extra", "warn"},
		{"/activity bogus", "err"},
		{"/activity on extra", "warn"},
	} {
		attachTypeKeys(m, tc.cmd)
		m.HandleKey("\r")
		if !m.ResponsesOnly() || m.statusTone != tc.tone {
			t.Fatalf("%q mutated state: on=%v tone=%q want %q status=%q", tc.cmd, m.ResponsesOnly(), m.statusTone, tc.tone, m.statusMsg)
		}
	}

	// /help documents /responses, /activity, /thinking, and Ctrl-O.
	attachTypeKeys(m, "/help")
	m.HandleKey("\r")
	helpFrame := m.Render(120, 44, now)
	for _, want := range []string{"/responses [on|off|all]", "/activity [on|off]", "Ctrl-O"} {
		if !strings.Contains(helpFrame, want) {
			t.Fatalf("/help missing %q:\n%s", want, helpFrame)
		}
	}
}

func TestDeskAttachResponsesOnlyKeybindAcrossModes(t *testing.T) {
	now := time.Date(2026, 12, 14, 15, 5, 0, 0, time.UTC)

	// Verify Ctrl-O (\x0f) toggles between default responses-only (true) and full
	// activity (false) cleanly across default, emacs, and vim (INSERT and NORMAL)
	// without mutating drafts or colliding with editor chords.
	t.Run("default_mode", func(t *testing.T) {
		m := newDeskAttachModelWithKeybinds("tty-ro-default", false, deskAttachKeybindDefault)
		m.alive = true
		m.conn = deskAttachConnLive
		if !m.ResponsesOnly() {
			t.Fatal("default mode should start in responses-only")
		}
		attachTypeKeys(m, "draft text")
		origID := m.draft.InputID
		origCursor := m.draft.Cursor

		if act := m.HandleKey("\x0f"); act.Kind != deskAttachActionNone {
			t.Fatalf("Ctrl-O emitted action %+v", act)
		}
		if m.ResponsesOnly() || m.draft.Text != "draft text" || m.draft.Cursor != origCursor || m.draft.InputID != origID {
			t.Fatalf("default Ctrl-O corrupted state: on=%v draft=%+v", m.ResponsesOnly(), m.draft)
		}
		// Standard editing continues working after toggling.
		m.HandleKey("\x1b[H") // Home
		m.HandleKey("\x1b[3~")
		if m.draft.Text != "raft text" {
			t.Fatalf("default editing broken after Ctrl-O: %q", m.draft.Text)
		}
		m.HandleKey("\x0f")
		if !m.ResponsesOnly() {
			t.Fatal("second Ctrl-O in default mode did not toggle back to responses-only")
		}
	})

	t.Run("emacs_mode", func(t *testing.T) {
		m := newDeskAttachModelWithKeybinds("tty-ro-emacs", false, deskAttachKeybindEmacs)
		m.alive = true
		m.conn = deskAttachConnLive
		if !m.ResponsesOnly() {
			t.Fatal("emacs mode should start in responses-only")
		}
		attachTypeKeys(m, "hello world")
		m.HandleKey("\x17") // Ctrl-W kills "world" -> kill-ring
		if m.draft.Text != "hello " {
			t.Fatalf("Ctrl-W draft = %q", m.draft.Text)
		}
		origID := m.draft.InputID

		if act := m.HandleKey("\x0f"); act.Kind != deskAttachActionNone {
			t.Fatalf("Ctrl-O in emacs emitted action %+v", act)
		}
		if m.ResponsesOnly() || m.draft.Text != "hello " || m.draft.InputID != origID {
			t.Fatalf("emacs Ctrl-O corrupted draft: on=%v draft=%+v", m.ResponsesOnly(), m.draft)
		}
		// Emacs kill-ring and navigation remain fully intact.
		m.HandleKey("\x19") // Ctrl-Y yanks "world"
		m.HandleKey("\x01") // Ctrl-A line start
		m.HandleKey("\x05") // Ctrl-E line end
		if m.draft.Text != "hello world" || m.draft.Cursor != 11 {
			t.Fatalf("emacs editing broken after Ctrl-O: text=%q cursor=%d", m.draft.Text, m.draft.Cursor)
		}
		m.HandleKey("\x0f")
		if !m.ResponsesOnly() {
			t.Fatal("second Ctrl-O in emacs mode did not toggle back to responses-only")
		}
	})

	t.Run("vim_insert_and_normal", func(t *testing.T) {
		m := newDeskAttachModelWithKeybinds("tty-ro-vim", false, deskAttachKeybindVim)
		m.alive = true
		m.conn = deskAttachConnLive
		if !m.ResponsesOnly() {
			t.Fatal("vim mode should start in responses-only")
		}
		attachTypeKeys(m, "alpha beta")
		origID := m.draft.InputID

		// Ctrl-O in VIM INSERT toggles responses-only off (full activity) and stays in INSERT.
		if act := m.HandleKey("\x0f"); act.Kind != deskAttachActionNone {
			t.Fatalf("Ctrl-O in vim INSERT emitted action %+v", act)
		}
		if m.ResponsesOnly() || m.VimSubmode() != deskAttachVimInsert || m.draft.Text != "alpha beta" || m.draft.InputID != origID {
			t.Fatalf("vim INSERT Ctrl-O unexpected: on=%v sub=%q draft=%+v", m.ResponsesOnly(), m.VimSubmode(), m.draft)
		}

		// Esc enters NORMAL, start a pending operator ("2d"), then Ctrl-O toggles back to responses-only,
		// clears pending, and stays in NORMAL.
		m.HandleKey("\x1b")
		m.HandleKey("2")
		m.HandleKey("d")
		if m.editor.vimPendingDisplay() != "2d" {
			t.Fatalf("pending = %q, want 2d", m.editor.vimPendingDisplay())
		}
		m.HandleKey("\x0f")
		if !m.ResponsesOnly() || m.VimSubmode() != deskAttachVimNormal || m.editor.vimPendingDisplay() != "" || m.draft.Text != "alpha beta" {
			t.Fatalf("vim NORMAL Ctrl-O unexpected: on=%v sub=%q pending=%q text=%q", m.ResponsesOnly(), m.VimSubmode(), m.editor.vimPendingDisplay(), m.draft.Text)
		}

		// Vim NORMAL motions and edits still work cleanly after Ctrl-O.
		m.HandleKey("0")
		m.HandleKey("d")
		m.HandleKey("w")
		if m.draft.Text != "beta" {
			t.Fatalf("vim dw after Ctrl-O = %q, want %q", m.draft.Text, "beta")
		}
		m.HandleKey("u")
		if m.draft.Text != "alpha beta" {
			t.Fatalf("vim undo after Ctrl-O = %q, want %q", m.draft.Text, "alpha beta")
		}
	})

	t.Run("bracketed_paste_ignores_ctrl_o", func(t *testing.T) {
		m := newDeskAttachModel("tty-ro-paste", false)
		for _, k := range []string{"\x1b[200~", "\x0f", "o", "k", "\x1b[201~"} {
			m.HandleKey(k)
		}
		if !m.ResponsesOnly() || m.draft.Text != "ok" {
			t.Fatalf("bracketed paste Ctrl-O: on=%v draft=%q", m.ResponsesOnly(), m.draft.Text)
		}
	})

	t.Run("exact_cell_widths_in_both_modes", func(t *testing.T) {
		for _, ro := range []bool{true, false} {
			for _, mode := range []deskAttachKeybindMode{deskAttachKeybindDefault, deskAttachKeybindEmacs, deskAttachKeybindVim} {
				m := newDeskAttachModelWithKeybinds("tty-ro-width", false, mode)
				m.alive = true
				m.conn = deskAttachConnLive
				m.responsesOnly = ro
				for _, w := range []int{20, 40, 80, 110} {
					frame := m.Render(w, 12, now)
					rows := strings.Split(strings.TrimPrefix(frame, "\x1b[H"), "\x1b[K\r\n")
					for i, row := range rows {
						plain := stripDeskAttachANSI(strings.TrimSuffix(row, "\x1b[K"))
						if got := deskAttachCellWidth(plain); got != w {
							t.Fatalf("ro=%v mode=%s w=%d row=%d cellWidth=%d want %d (%q)", ro, mode, w, i, got, w, plain)
						}
					}
				}
			}
		}
	})
}

func TestDeskAttachResponsesOnlyNonDestructiveAndStreamingUX(t *testing.T) {
	m := newDeskAttachModel("tty-ro-stream", false)
	if !m.ResponsesOnly() {
		t.Fatal("model should default to responses-only on startup")
	}
	now := time.Date(2026, 12, 14, 15, 10, 0, 0, time.UTC)
	m.now = func() time.Time { return now }

	m.ApplySnapshot(DeskDaemonSnapshot{
		StreamID: "dstream-ro1",
		BaseSeq:  1,
		LastSeq:  1,
		Cursor:   "dstream-ro1:1",
		Status: DeskDaemonStatus{
			Alive:     true,
			Phase:     deskDaemonPhaseIdle,
			SessionID: "sess-ro-1",
			StreamID:  "dstream-ro1",
		},
		Events: []DeskUIEvent{
			{Seq: 1, StreamID: "dstream-ro1", At: now, Kind: DeskUIEventDaemonNotice, Reason: "started", Notice: "daemon ready"},
		},
	})
	m.ApplyConnState(deskAttachConnLive, "")

	seq := int64(2)
	emit := func(ev DeskUIEvent) {
		ev.Seq = seq
		ev.StreamID = "dstream-ro1"
		ev.At = now.Add(time.Duration(seq) * time.Second)
		seq++
		if m.ApplyLiveEvent(ev) {
			t.Fatalf("unexpected reset on seq %d", ev.Seq)
		}
	}

	// 1. Active streaming turn with ONLY thinking + tool activity before text arrives.
	emit(DeskUIEvent{Kind: DeskUIEventInputAdmitted, InputID: "in-1", ClientID: "tty-ro-stream", InputState: DeskInputAdmitted, Text: "run diagnostics"})
	emit(DeskUIEvent{Kind: DeskUIEventTurnStart, TurnID: "turn-stream", InputID: "in-1", Provider: "prov", Model: "mod-a"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantThinkingDelta, TurnID: "turn-stream", Delta: "inspecting logs\nrunning checks"})
	emit(DeskUIEvent{Kind: DeskUIEventToolStart, TurnID: "turn-stream", ToolCallID: "tc-1", ToolName: "bash", ToolSummary: "go test ./..."})
	emit(DeskUIEvent{Kind: DeskUIEventToolEnd, TurnID: "turn-stream", ToolCallID: "tc-1", ToolName: "bash", ToolSummary: "ok"})

	streamingHidden := stripDeskAttachANSI(m.Render(110, 32, now))
	if !strings.Contains(streamingHidden, "working…") {
		t.Fatalf("streaming thinking/tool-only turn missing working… indicator:\n%s", streamingHidden)
	}
	for _, hidden := range []string{"▸ thinking", "▾ thinking", "inspecting logs", "tool bash", "go test"} {
		if strings.Contains(streamingHidden, hidden) {
			t.Fatalf("responses-only leaked hidden activity %q during stream:\n%s", hidden, streamingHidden)
		}
	}

	// Whitespace-only delta before real text still shows working….
	emit(DeskUIEvent{Kind: DeskUIEventAssistantTextDelta, TurnID: "turn-stream", Delta: "  \n"})
	wsHidden := stripDeskAttachANSI(m.Render(110, 32, now))
	if !strings.Contains(wsHidden, "working…") {
		t.Fatalf("whitespace-only streaming text should keep working… indicator:\n%s", wsHidden)
	}

	// 2. Real response text arrives -> replaces working… indicator, thinking/tool remain hidden.
	emit(DeskUIEvent{Kind: DeskUIEventAssistantTextDelta, TurnID: "turn-stream", Delta: "All diagnostics passed."})
	streamingText := stripDeskAttachANSI(m.Render(110, 32, now))
	if !strings.Contains(streamingText, "All diagnostics passed.▍") {
		t.Fatalf("streaming response text missing:\n%s", streamingText)
	}
	if strings.Contains(streamingText, "working…") {
		t.Fatalf("working… indicator remained after response text arrived:\n%s", streamingText)
	}
	for _, hidden := range []string{"▸ thinking", "inspecting logs", "tool bash"} {
		if strings.Contains(streamingText, hidden) {
			t.Fatalf("responses-only leaked %q once text arrived:\n%s", hidden, streamingText)
		}
	}

	emit(DeskUIEvent{Kind: DeskUIEventAssistantMessage, TurnID: "turn-stream", Text: "All diagnostics passed.", Provider: "prov", Model: "mod-a"})
	emit(DeskUIEvent{Kind: DeskUIEventTurnEnd, TurnID: "turn-stream", InputID: "in-1"})
	emit(DeskUIEvent{Kind: DeskUIEventInputState, InputID: "in-1", InputState: DeskInputCompleted})

	// 3. Settled tool-only / thinking-only turn with zero response text -> no empty assistant block rendered.
	emit(DeskUIEvent{Kind: DeskUIEventTurnStart, TurnID: "turn-tool-only", Provider: "prov", Model: "tool-only-model"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantThinkingDelta, TurnID: "turn-tool-only", Delta: "silent internal step"})
	emit(DeskUIEvent{Kind: DeskUIEventToolStart, TurnID: "turn-tool-only", ToolCallID: "tc-2", ToolName: "read", ToolSummary: "config.go"})
	emit(DeskUIEvent{Kind: DeskUIEventToolEnd, TurnID: "turn-tool-only", ToolCallID: "tc-2", ToolName: "read", ToolSummary: "config.go"})
	emit(DeskUIEvent{Kind: DeskUIEventTurnEnd, TurnID: "turn-tool-only"})

	// 4. Settled turn with only thinking + whitespace text -> also omitted in responses-only mode.
	emit(DeskUIEvent{Kind: DeskUIEventTurnStart, TurnID: "turn-ws-only", Provider: "prov", Model: "ws-only-model"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantThinkingDelta, TurnID: "turn-ws-only", Delta: "whitespace-only reply"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantMessage, TurnID: "turn-ws-only", Text: "   \n  ", Provider: "prov", Model: "ws-only-model"})
	emit(DeskUIEvent{Kind: DeskUIEventTurnEnd, TurnID: "turn-ws-only"})

	// Non-assistant items (handoff, ack, rotation, notice) stay visible in responses-only mode.
	emit(DeskUIEvent{Kind: DeskUIEventHandoffRefs, Refs: []DeskHandoffRef{{Kind: "delegation_done", ID: "dlg-ro-1", Subject: "task-1"}}})
	emit(DeskUIEvent{Kind: DeskUIEventDeskAck, AckIDs: []string{"dlg-ro-1"}, Notice: "acknowledged dlg-ro-1"})
	emit(DeskUIEvent{Kind: DeskUIEventSessionRotated, OldSessionID: "sess-ro-1", NewSessionID: "sess-ro-2", Reason: "manual"})

	settledHidden := stripDeskAttachANSI(m.Render(120, 60, now))
	for _, want := range []string{
		"run diagnostics",
		"All diagnostics passed.",
		"prov/mod-a",
		"handoff (render-only",
		"ack acknowledged dlg-ro-1",
		"context rotated: sess-ro-1 → sess-ro-2 (manual)",
		"daemon ready",
	} {
		if !strings.Contains(settledHidden, want) {
			t.Fatalf("responses-only settled frame missing %q:\n%s", want, settledHidden)
		}
	}
	for _, hidden := range []string{
		"▸ thinking",
		"▾ thinking",
		"inspecting logs",
		"tool bash",
		"tool-only-model",
		"silent internal step",
		"tool read",
		"ws-only-model",
		"whitespace-only reply",
		"working…",
	} {
		if strings.Contains(settledHidden, hidden) {
			t.Fatalf("responses-only settled frame leaked %q:\n%s", hidden, settledHidden)
		}
	}

	// Verify underlying segments were retained intact in memory (non-destructive).
	if turn := m.turnsByID["turn-stream"]; turn == nil || len(turn.Segments) != 3 {
		t.Fatalf("turn-stream segments mutated in memory: %+v", turn)
	}
	if turn := m.turnsByID["turn-tool-only"]; turn == nil || len(turn.Segments) != 2 {
		t.Fatalf("turn-tool-only segments mutated in memory: %+v", turn)
	}

	// 5. Toggle OFF (Ctrl-O) immediately restores all thinking + tool rows without reconnecting.
	m.HandleKey("\x0f")
	if m.ResponsesOnly() {
		t.Fatal("Ctrl-O did not disable responses-only")
	}
	restored := stripDeskAttachANSI(m.Render(120, 80, now))
	for _, want := range []string{
		"▸ thinking",
		"✓ tool bash (done)",
		"All diagnostics passed.",
		"prov/tool-only-model",
		"✓ tool read (done)",
		"prov/ws-only-model",
	} {
		if !strings.Contains(restored, want) {
			t.Fatalf("restored full-activity frame missing %q:\n%s", want, restored)
		}
	}

	// 6. Toggle back ON and resync snapshot -> responsesOnly persists and snapshot segments remain restorable.
	m.HandleKey("\x0f")
	if !m.ResponsesOnly() {
		t.Fatal("Ctrl-O did not re-enable responses-only")
	}
	m.ApplySnapshot(DeskDaemonSnapshot{
		StreamID: "dstream-ro2",
		BaseSeq:  1,
		LastSeq:  4,
		Status:   DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, SessionID: "sess-ro-2", StreamID: "dstream-ro2"},
		Events: []DeskUIEvent{
			{Seq: 1, StreamID: "dstream-ro2", At: now, Kind: DeskUIEventTurnStart, TurnID: "snap-turn", Provider: "prov", Model: "mod-snap"},
			{Seq: 2, StreamID: "dstream-ro2", At: now, Kind: DeskUIEventAssistantThinkingDelta, TurnID: "snap-turn", Delta: "snapshot reasoning"},
			{Seq: 3, StreamID: "dstream-ro2", At: now, Kind: DeskUIEventToolEnd, TurnID: "snap-turn", ToolCallID: "tc-s1", ToolName: "grep", ToolSummary: "foo"},
			{Seq: 4, StreamID: "dstream-ro2", At: now, Kind: DeskUIEventAssistantMessage, TurnID: "snap-turn", Text: "Snapshot reply.", Provider: "prov", Model: "mod-snap"},
		},
	})
	if !m.ResponsesOnly() {
		t.Fatal("ApplySnapshot reset responsesOnly")
	}
	snapHidden := stripDeskAttachANSI(m.Render(110, 32, now))
	if !strings.Contains(snapHidden, "Snapshot reply.") || strings.Contains(snapHidden, "tool grep") || strings.Contains(snapHidden, "▸ thinking") {
		t.Fatalf("snapshot under responses-only unexpected:\n%s", snapHidden)
	}
	m.HandleKey("\x0f")
	snapRestored := stripDeskAttachANSI(m.Render(110, 32, now))
	if !strings.Contains(snapRestored, "▸ thinking") || !strings.Contains(snapRestored, "✓ tool grep (done)") {
		t.Fatalf("toggling off after snapshot did not restore thinking/tools:\n%s", snapRestored)
	}
}

func TestDeskAttachThinkingAndCtrlTWithResponsesOnly(t *testing.T) {
	now := time.Date(2026, 12, 14, 15, 20, 0, 0, time.UTC)
	snap := DeskDaemonSnapshot{
		StreamID: "dstream-th",
		BaseSeq:  1,
		LastSeq:  4,
		Status:   DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, SessionID: "sess-th", StreamID: "dstream-th"},
		Events: []DeskUIEvent{
			{Seq: 1, StreamID: "dstream-th", At: now, Kind: DeskUIEventTurnStart, TurnID: "t1", Provider: "prov", Model: "m1"},
			{Seq: 2, StreamID: "dstream-th", At: now, Kind: DeskUIEventAssistantThinkingDelta, TurnID: "t1", Delta: "first reasoning line\nsecond reasoning line"},
			{Seq: 3, StreamID: "dstream-th", At: now, Kind: DeskUIEventToolEnd, TurnID: "t1", ToolCallID: "tc1", ToolName: "bash", ToolSummary: "echo hi"},
			{Seq: 4, StreamID: "dstream-th", At: now, Kind: DeskUIEventAssistantMessage, TurnID: "t1", Text: "Final answer.", Provider: "prov", Model: "m1"},
		},
	}

	// 1. Starting with showThinking=true (--show-thinking) automatically reveals activity so thinking is visible.
	mShow := newDeskAttachModel("tty-ro-showthinking", true)
	mShow.alive = true
	mShow.conn = deskAttachConnLive
	mShow.ApplySnapshot(snap)
	if mShow.ResponsesOnly() || !mShow.showThinking {
		t.Fatalf("showThinking=true model: responsesOnly=%v showThinking=%v, want false/true", mShow.ResponsesOnly(), mShow.showThinking)
	}
	showFrame := stripDeskAttachANSI(mShow.Render(110, 32, now))
	for _, want := range []string{"thinking:on", "▾ thinking", "first reasoning line", "✓ tool bash (done)", "Final answer."} {
		if !strings.Contains(showFrame, want) {
			t.Fatalf("--show-thinking frame missing %q:\n%s", want, showFrame)
		}
	}

	// 2. Default startup starts in responses-only (thinking and tools hidden).
	m := newDeskAttachModel("tty-ro-thinking", false)
	m.alive = true
	m.conn = deskAttachConnLive
	m.ApplySnapshot(snap)
	if !m.ResponsesOnly() || m.showThinking {
		t.Fatalf("default model: responsesOnly=%v showThinking=%v, want true/false", m.ResponsesOnly(), m.showThinking)
	}
	initial := stripDeskAttachANSI(m.Render(110, 32, now))
	if !strings.Contains(initial, "· responses-only") || strings.Contains(initial, "first reasoning line") || strings.Contains(initial, "second reasoning line") || strings.Contains(initial, "tool bash") {
		t.Fatalf("default responses-only render unexpected:\n%s", initial)
	}

	// 3. Pressing Ctrl-T from responses-only turns off responses-only AND expands thinking so it is immediately visible.
	if act := m.HandleKey("\x14"); act.Kind != deskAttachActionNone {
		t.Fatalf("Ctrl-T emitted action %+v", act)
	}
	if m.ResponsesOnly() || !m.showThinking || m.statusTone != "ok" {
		t.Fatalf("Ctrl-T from responses-only: on=%v showThinking=%v tone=%q msg=%q", m.ResponsesOnly(), m.showThinking, m.statusTone, m.statusMsg)
	}
	expanded := stripDeskAttachANSI(m.Render(110, 32, now))
	for _, want := range []string{"thinking:on", "▾ thinking", "first reasoning line", "✓ tool bash (done)", "Final answer."} {
		if !strings.Contains(expanded, want) {
			t.Fatalf("Ctrl-T from responses-only missing %q:\n%s", want, expanded)
		}
	}

	// 4. Pressing Ctrl-T again while full activity is visible collapses thinking to muted (keeping activity visible).
	m.HandleKey("\x14")
	if m.ResponsesOnly() || m.showThinking {
		t.Fatalf("second Ctrl-T: on=%v showThinking=%v, want false/false", m.ResponsesOnly(), m.showThinking)
	}
	collapsed := stripDeskAttachANSI(m.Render(110, 32, now))
	if !strings.Contains(collapsed, "thinking:muted") || !strings.Contains(collapsed, "▸ thinking") || !strings.Contains(collapsed, "✓ tool bash (done)") || strings.Contains(collapsed, "first reasoning line") {
		t.Fatalf("collapsed full-activity render unexpected:\n%s", collapsed)
	}

	// 5. Return to responses-only via Ctrl-O, then run /thinking -> reveals activity AND expands thinking.
	m.HandleKey("\x0f")
	if !m.ResponsesOnly() {
		t.Fatal("Ctrl-O did not re-enable responses-only")
	}
	attachTypeKeys(m, "/thinking")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionNone {
		t.Fatalf("/thinking emitted action %+v", act)
	}
	if m.ResponsesOnly() || !m.showThinking || m.draft.Text != "" {
		t.Fatalf("/thinking from responses-only: on=%v showThinking=%v draft=%q", m.ResponsesOnly(), m.showThinking, m.draft.Text)
	}
	expandedViaSlash := stripDeskAttachANSI(m.Render(110, 32, now))
	if !strings.Contains(expandedViaSlash, "thinking:on") || !strings.Contains(expandedViaSlash, "▾ thinking") || !strings.Contains(expandedViaSlash, "first reasoning line") || !strings.Contains(expandedViaSlash, "✓ tool bash (done)") {
		t.Fatalf("/thinking from responses-only did not reveal expanded thinking + tools:\n%s", expandedViaSlash)
	}

	// 6. Even when showThinking was already true before entering responses-only, Ctrl-T still exits responses-only with thinking expanded (not collapsed).
	m.HandleKey("\x0f")
	if !m.ResponsesOnly() || !m.showThinking {
		t.Fatalf("before Ctrl-T re-reveal: on=%v showThinking=%v", m.ResponsesOnly(), m.showThinking)
	}
	m.HandleKey("\x14")
	if m.ResponsesOnly() || !m.showThinking {
		t.Fatalf("Ctrl-T re-reveal from responses-only: on=%v showThinking=%v, want false/true", m.ResponsesOnly(), m.showThinking)
	}
}

func TestDeskAttachFDLoopResponsesOnlyToggle(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	daemonClient, _ := startTestDeskDaemon(t, env.options())

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = inR.Close()
		_ = inW.Close()
	}()

	var out syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	loopErr := make(chan error, 1)
	go func() {
		// Default startup (no --responses-only flag needed): starts in responses-only mode.
		loopErr <- runDeskAttachFDLoop(ctx, inR, &out, func() (int, int) { return 110, 32 }, deskAttachOpts{
			ClientID: "tty-ro-fdloop",
			Dial:     dialDeskAttachDefault,
		})
	}()

	waitDeskCondition(t, "attach defaults to responses-only mode on startup", func() bool {
		s := out.String()
		return strings.Contains(s, "DESK ATTACH · Live") && strings.Contains(s, "· responses-only")
	})

	// Ctrl-O toggles full activity ON (responses-only OFF) live over the FD loop.
	markOff := len(out.String())
	if _, err := inW.WriteString("\x0f"); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "Ctrl-O toggled full activity ON", func() bool {
		return strings.Contains(out.String()[markOff:], "thinking:muted")
	})

	// Ctrl-O toggles back to responses-only.
	markOn := len(out.String())
	if _, err := inW.WriteString("\x0f"); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "Ctrl-O toggled responses-only back ON", func() bool {
		return strings.Contains(out.String()[markOn:], "· responses-only")
	})

	// Ctrl-T from responses-only reveals full activity AND expands thinking.
	markThink := len(out.String())
	if _, err := inW.WriteString("\x14"); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "Ctrl-T from responses-only revealed activity and expanded thinking", func() bool {
		return strings.Contains(out.String()[markThink:], "thinking:on")
	})

	// Clean detach via Ctrl-C leaves daemon untouched.
	before, err := daemonClient.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inW.WriteString("\x03"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-loopErr:
		if err != nil {
			t.Fatalf("runDeskAttachFDLoop returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Ctrl-C detach")
	}
	after, err := daemonClient.Status(context.Background())
	if err != nil || !after.Alive || after.PID != before.PID {
		t.Fatalf("daemon affected by detach: before=%+v after=%+v err=%v", before, after, err)
	}
}

func TestDeskAttachStripToolCallLines(t *testing.T) {
	for _, tc := range []struct {
		name        string
		in          string
		wantText    string
		wantVisible bool
	}{
		{
			name:        "single_tool_call",
			in:          "[tool call: codemode]",
			wantText:    "",
			wantVisible: false,
		},
		{
			name:        "multiple_tool_calls",
			in:          "[tool call: read]\n[tool call: bash]",
			wantText:    "",
			wantVisible: false,
		},
		{
			name:        "empty_tool_name",
			in:          "[tool call: ]",
			wantText:    "",
			wantVisible: false,
		},
		{
			name:        "preamble_plus_tool_call",
			in:          "Checking...\n[tool call: codemode]",
			wantText:    "Checking...",
			wantVisible: true,
		},
		{
			name:        "preamble_blank_plus_multiple_tools",
			in:          "Checking...\n\n[tool call: read]\n[tool call: bash]",
			wantText:    "Checking...",
			wantVisible: true,
		},
		{
			name:        "leading_tool_call_plus_response",
			in:          "[tool call: read]\n\nDone.",
			wantText:    "Done.",
			wantVisible: true,
		},
		{
			name:        "surrounding_prose_collapses_extra_blank",
			in:          "Step 1.\n\n[tool call: bash]\n\nStep 2.",
			wantText:    "Step 1.\n\nStep 2.",
			wantVisible: true,
		},
		{
			name:        "fenced_backtick_preserved_outside_stripped",
			in:          "Example:\n```text\n[tool call: codemode]\n```\n[tool call: bash]",
			wantText:    "Example:\n```text\n[tool call: codemode]\n```",
			wantVisible: true,
		},
		{
			name:        "fenced_tilde_preserved",
			in:          "~~~text\n[tool call: codemode]\n~~~",
			wantText:    "~~~text\n[tool call: codemode]\n~~~",
			wantVisible: true,
		},
		{
			name:        "four_backtick_outer_fence_preserved",
			in:          "````md\n```\n[tool call: codemode]\n```\n````\n[tool call: read]",
			wantText:    "````md\n```\n[tool call: codemode]\n```\n````",
			wantVisible: true,
		},
		{
			name:        "inline_triple_backtick_does_not_open_fence",
			in:          "```inline```\n[tool call: codemode]",
			wantText:    "```inline```",
			wantVisible: true,
		},
		{
			name:        "inline_prose_not_stripped",
			in:          "See [tool call: codemode] for details.\n[tool call: a] and [b]",
			wantText:    "See [tool call: codemode] for details.\n[tool call: a] and [b]",
			wantVisible: true,
		},
		{
			name:        "control_and_zero_width_only_hidden",
			in:          "\x00\x07\x1b\u200b",
			wantText:    "",
			wantVisible: false,
		},
		{
			name:        "control_wrapped_tool_call_hidden",
			in:          "\x07[tool call: codemode]\u200b",
			wantText:    "",
			wantVisible: false,
		},
		{
			name:        "plain_response_unchanged",
			in:          "Line 1\n\n\nLine 2",
			wantText:    "Line 1\n\n\nLine 2",
			wantVisible: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, visible := deskAttachVisibleResponseText(tc.in)
			if visible != tc.wantVisible || got != tc.wantText {
				t.Fatalf("deskAttachVisibleResponseText(%q) = (%q, %v), want (%q, %v)", tc.in, got, visible, tc.wantText, tc.wantVisible)
			}
		})
	}
}

func TestDeskAttachResponsesOnlySynthesizedToolCallLines(t *testing.T) {
	m := newDeskAttachModel("tty-ro-toolcall", false)
	if !m.ResponsesOnly() {
		t.Fatal("model should start in responses-only mode")
	}
	now := time.Date(2026, 12, 14, 15, 45, 0, 0, time.UTC)
	m.now = func() time.Time { return now }

	m.ApplySnapshot(DeskDaemonSnapshot{
		StreamID: "dstream-tc",
		BaseSeq:  1,
		LastSeq:  1,
		Status: DeskDaemonStatus{
			Alive:     true,
			Phase:     deskDaemonPhaseIdle,
			SessionID: "sess-tc",
			StreamID:  "dstream-tc",
		},
		Events: []DeskUIEvent{
			{Seq: 1, StreamID: "dstream-tc", At: now, Kind: DeskUIEventDaemonNotice, Reason: "started", Notice: "daemon ready"},
		},
	})
	m.ApplyConnState(deskAttachConnLive, "")

	seq := int64(2)
	emit := func(ev DeskUIEvent) {
		ev.Seq = seq
		ev.StreamID = "dstream-tc"
		ev.At = now.Add(time.Duration(seq) * time.Second)
		seq++
		if m.ApplyLiveEvent(ev) {
			t.Fatalf("unexpected stream reset on seq %d", ev.Seq)
		}
	}

	// 1. Live streaming turn where daemon message_end emits `[tool call: codemode]`
	//    before tool execution completes: must stay hidden and keep `working…` visible.
	emit(DeskUIEvent{Kind: DeskUIEventInputAdmitted, InputID: "in-1", ClientID: "tty-ro-toolcall", InputState: DeskInputAdmitted, Text: "inspect cluster"})
	emit(DeskUIEvent{Kind: DeskUIEventTurnStart, TurnID: "turn-live", InputID: "in-1", Provider: "prov", Model: "live-model"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantThinkingDelta, TurnID: "turn-live", Delta: "planning codemode call"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantMessage, TurnID: "turn-live", Text: "[tool call: codemode]", Provider: "prov", Model: "live-model"})
	emit(DeskUIEvent{Kind: DeskUIEventToolStart, TurnID: "turn-live", ToolCallID: "tc-1", ToolName: "codemode", ToolSummary: "running script"})

	streamingView := stripDeskAttachANSI(m.Render(110, 32, now))
	if !strings.Contains(streamingView, "working…") {
		t.Fatalf("daemon [tool call: codemode] prematurely dismissed working…:\n%s", streamingView)
	}
	for _, hidden := range []string{"[tool call: codemode]", "planning codemode call", "tool codemode"} {
		if strings.Contains(streamingView, hidden) {
			t.Fatalf("responses-only leaked %q during streaming tool turn:\n%s", hidden, streamingView)
		}
	}

	// Tool completes and real assistant response arrives -> replaces `working…`.
	emit(DeskUIEvent{Kind: DeskUIEventToolEnd, TurnID: "turn-live", ToolCallID: "tc-1", ToolName: "codemode", ToolSummary: "done"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantTextDelta, TurnID: "turn-live", Delta: "Cluster is healthy."})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantMessage, TurnID: "turn-live", Text: "Cluster is healthy.", Provider: "prov", Model: "live-model"})
	emit(DeskUIEvent{Kind: DeskUIEventTurnEnd, TurnID: "turn-live", InputID: "in-1"})
	emit(DeskUIEvent{Kind: DeskUIEventInputState, InputID: "in-1", InputState: DeskInputCompleted})

	// 2. Settled tool-only turn with multi-line synthesized `[tool call: ...]` message_end.
	emit(DeskUIEvent{Kind: DeskUIEventTurnStart, TurnID: "turn-settled-tools", Provider: "prov", Model: "daemon-tool-only"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantMessage, TurnID: "turn-settled-tools", Text: "[tool call: read]\n[tool call: bash]", Provider: "prov", Model: "daemon-tool-only"})
	emit(DeskUIEvent{Kind: DeskUIEventToolEnd, TurnID: "turn-settled-tools", ToolCallID: "tc-2", ToolName: "read", ToolSummary: "a.go"})
	emit(DeskUIEvent{Kind: DeskUIEventToolEnd, TurnID: "turn-settled-tools", ToolCallID: "tc-3", ToolName: "bash", ToolSummary: "go test"})
	emit(DeskUIEvent{Kind: DeskUIEventTurnEnd, TurnID: "turn-settled-tools"})

	// 3. Settled mixed turn: preamble prose + `[tool call: codemode]`.
	emit(DeskUIEvent{Kind: DeskUIEventTurnStart, TurnID: "turn-mixed", Provider: "prov", Model: "mixed-model"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantMessage, TurnID: "turn-mixed", Text: "Checking...\n[tool call: codemode]", Provider: "prov", Model: "mixed-model"})
	emit(DeskUIEvent{Kind: DeskUIEventToolEnd, TurnID: "turn-mixed", ToolCallID: "tc-4", ToolName: "codemode", ToolSummary: "checked"})
	emit(DeskUIEvent{Kind: DeskUIEventTurnEnd, TurnID: "turn-mixed"})

	// 4. Settled turn with fenced code block containing `[tool call: example]` plus real outside `[tool call: real_tool]`.
	emit(DeskUIEvent{Kind: DeskUIEventTurnStart, TurnID: "turn-fenced", Provider: "prov", Model: "fenced-model"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantMessage, TurnID: "turn-fenced", Text: "Literal example:\n```text\n[tool call: example]\n```\n[tool call: real_tool]", Provider: "prov", Model: "fenced-model"})
	emit(DeskUIEvent{Kind: DeskUIEventTurnEnd, TurnID: "turn-fenced"})

	// 5. Streaming then settled control/zero-width-only text segment -> keeps working… while streaming, omitted once settled.
	emit(DeskUIEvent{Kind: DeskUIEventTurnStart, TurnID: "turn-ctrl-only", Provider: "prov", Model: "ctrl-only-model"})
	emit(DeskUIEvent{Kind: DeskUIEventAssistantMessage, TurnID: "turn-ctrl-only", Text: "\x00\x07\x1b\u200b", Provider: "prov", Model: "ctrl-only-model"})
	ctrlStreamView := stripDeskAttachANSI(m.Render(120, 60, now))
	if !strings.Contains(ctrlStreamView, "working…") {
		t.Fatalf("control-only streaming turn dismissed working…:\n%s", ctrlStreamView)
	}
	emit(DeskUIEvent{Kind: DeskUIEventTurnEnd, TurnID: "turn-ctrl-only"})

	settledView := stripDeskAttachANSI(m.Render(120, 60, now))
	for _, want := range []string{
		"Cluster is healthy.",
		"prov/mixed-model",
		"Checking...",
		"Literal example:",
		"[tool call: example]",
	} {
		if !strings.Contains(settledView, want) {
			t.Fatalf("responses-only settled frame missing %q:\n%s", want, settledView)
		}
	}
	for _, hidden := range []string{
		"[tool call: codemode]",
		"[tool call: read]",
		"[tool call: bash]",
		"[tool call: real_tool]",
		"daemon-tool-only",
		"ctrl-only-model",
		"working…",
		"tool codemode",
		"tool read",
		"tool bash",
	} {
		if strings.Contains(settledView, hidden) {
			t.Fatalf("responses-only settled frame leaked %q:\n%s", hidden, settledView)
		}
	}

	// Verify raw seg.Text values were NEVER mutated in memory.
	if got := m.turnsByID["turn-settled-tools"].Segments[0].Text; got != "[tool call: read]\n[tool call: bash]" {
		t.Fatalf("turn-settled-tools seg.Text mutated to %q", got)
	}
	if got := m.turnsByID["turn-mixed"].Segments[0].Text; got != "Checking...\n[tool call: codemode]" {
		t.Fatalf("turn-mixed seg.Text mutated to %q", got)
	}

	// 6. Toggling back to full activity (Ctrl-O) restores all synthesized lines, tool-only turns, and tool rows immediately.
	m.HandleKey("\x0f")
	if m.ResponsesOnly() {
		t.Fatal("Ctrl-O did not reveal full activity")
	}
	fullView := stripDeskAttachANSI(m.Render(120, 90, now))
	for _, want := range []string{
		"[tool call: codemode]",
		"[tool call: read]",
		"[tool call: bash]",
		"[tool call: real_tool]",
		"prov/daemon-tool-only",
		"✓ tool codemode (done)",
		"✓ tool read (done)",
		"✓ tool bash (done)",
		"▸ thinking",
	} {
		if !strings.Contains(fullView, want) {
			t.Fatalf("full-activity restored frame missing %q:\n%s", want, fullView)
		}
	}

	// Toggling back to responses-only hides them again cleanly.
	m.HandleKey("\x0f")
	reHidden := stripDeskAttachANSI(m.Render(120, 60, now))
	for _, hidden := range []string{"[tool call: codemode]", "[tool call: read]", "[tool call: real_tool]", "daemon-tool-only"} {
		if strings.Contains(reHidden, hidden) {
			t.Fatalf("re-enabled responses-only leaked %q:\n%s", hidden, reHidden)
		}
	}
}
