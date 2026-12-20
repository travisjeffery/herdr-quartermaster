package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A daemon restart removes the socket and token, and the new daemon only
// listens again after its child is ready — so "desk daemon ready" is already
// in the stream by the time a client can dial it. The client must show the
// offline gap while it lasts, keep dialling on its own, and stop claiming to
// be offline once the new stream is live.
func TestDeskAttachDaemonRestartClearsOfflineStatus(t *testing.T) {
	now := time.Now().UTC()
	before := &fakeDeskAttachClient{snapshots: []DeskDaemonSnapshot{{
		StreamID: "s1", BaseSeq: 1, LastSeq: 1, Cursor: "s1:1",
		Status: DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, StreamID: "s1", SessionID: "sess-1"},
		Events: []DeskUIEvent{{Seq: 1, StreamID: "s1", At: now, Kind: DeskUIEventDaemonNotice, Notice: "before-restart"}},
	}}}
	before.streamFn = func(_ context.Context, _ int, _ string, _ int64, onFrame func(DeskDaemonStreamFrame) error) error {
		if err := onFrame(DeskDaemonStreamFrame{Type: "ready", StreamID: "s1", BaseSeq: 1, LastSeq: 1}); err != nil {
			return err
		}
		return onFrame(DeskDaemonStreamFrame{Type: "closed", StreamID: "s1", LastSeq: 1})
	}

	after := &fakeDeskAttachClient{snapshots: []DeskDaemonSnapshot{{
		StreamID: "s1", BaseSeq: 1, LastSeq: 2, Cursor: "s1:2",
		Status: DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, StreamID: "s1", SessionID: "sess-1"},
		Events: []DeskUIEvent{
			{Seq: 1, StreamID: "s1", At: now, Kind: DeskUIEventDaemonNotice, Notice: "before-restart"},
			{Seq: 2, StreamID: "s1", At: now, Kind: DeskUIEventDaemonNotice, Reason: "started", Notice: "desk daemon ready"},
		},
	}}}
	after.streamFn = func(ctx context.Context, _ int, _ string, _ int64, onFrame func(DeskDaemonStreamFrame) error) error {
		if err := onFrame(DeskDaemonStreamFrame{Type: "ready", StreamID: "s1", BaseSeq: 1, LastSeq: 2}); err != nil {
			return err
		}
		if err := onFrame(DeskDaemonStreamFrame{Type: "event", Event: &DeskUIEvent{Seq: 3, StreamID: "s1", At: now, Kind: DeskUIEventDaemonNotice, Notice: "live-after-restart"}}); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}

	var dials atomic.Int32
	var daemonBack atomic.Bool
	sess := newDeskAttachSession(context.Background(), deskAttachOpts{
		ClientID: "tty-restart",
		Dial: func() (deskAttachClient, bool) {
			if dials.Add(1) == 1 {
				return before, true
			}
			if !daemonBack.Load() {
				return nil, false // socket and token are gone while the daemon restarts
			}
			return after, true
		},
		BackoffBase: 10 * time.Millisecond,
		BackoffMax:  30 * time.Millisecond,
	}, nil)
	attachTypeKeys(sess.model, "draft across restart")
	draftID := sess.model.draft.InputID
	sess.Start()
	defer sess.Close()

	// While the daemon is down the desk says so plainly, and keeps trying
	// without anyone touching it.
	waitDeskCondition(t, "desk reports the offline gap", func() bool {
		sess.Drain()
		return sess.model.conn == deskAttachConnOffline && strings.Contains(sess.model.Render(110, 40, now), "waiting to reconnect")
	})
	tries := dials.Load()
	waitDeskCondition(t, "desk keeps dialling during the gap", func() bool {
		sess.Drain()
		return dials.Load() > tries+2
	})

	daemonBack.Store(true)
	waitDeskCondition(t, "desk reconnects on its own", func() bool {
		sess.Drain()
		return sess.model.conn == deskAttachConnLive && sess.model.alive && sess.model.lastSeq == 3
	})

	rendered := sess.model.Render(110, 40, now)
	if !strings.Contains(rendered, "desk daemon ready") || !strings.Contains(rendered, "live-after-restart") {
		t.Fatalf("reconnected timeline missing the restart:\n%s", rendered)
	}
	for _, stale := range []string{"waiting to reconnect", "Desk daemon offline", "Reconnecting", "Daemon offline"} {
		if strings.Contains(rendered, stale) {
			t.Fatalf("live desk still says %q:\n%s", stale, rendered)
		}
	}
	if sess.model.draft.Text != "draft across restart" || sess.model.draft.InputID != draftID {
		t.Fatalf("draft lost across restart: %+v", sess.model.draft)
	}
}

// A wedged daemon leaves the socket open and says nothing. Without a read
// deadline the client sat in that read forever, showing Live, which is the
// one state worse than plainly offline. Heartbeats keep a healthy idle
// stream up; silence past three of them ends it so the loop can redial.
func TestDeskDaemonStreamSilenceEndsTheStream(t *testing.T) {
	if got := deskDaemonStreamReadTimeout(0); got != 3*deskDaemonHeartbeatDefault {
		t.Fatalf("unadvertised heartbeat timeout = %s, want %s", got, 3*deskDaemonHeartbeatDefault)
	}
	if got := deskDaemonStreamReadTimeout(10_000); got != 30*time.Second {
		t.Fatalf("10s heartbeat timeout = %s, want 30s", got)
	}

	dir, err := os.MkdirTemp("", "qsilent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "silent.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })

	go func() {
		c, aerr := l.Accept()
		if aerr != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = bufio.NewReader(c).ReadBytes('\n')
		send := func(f DeskDaemonStreamFrame) {
			b, _ := json.Marshal(f)
			_, _ = c.Write(append(b, '\n'))
		}
		send(DeskDaemonStreamFrame{Type: "ready", StreamID: "s1", HeartbeatMs: 100})
		// Heartbeats keep the stream up well past the first deadline, so
		// each one has to push the deadline out rather than merely arrive
		// before it...
		for range 15 {
			time.Sleep(200 * time.Millisecond)
			send(DeskDaemonStreamFrame{Type: "heartbeat", StreamID: "s1"})
		}
		// ...then the daemon wedges: socket open, nothing more to say.
		time.Sleep(10 * time.Second)
	}()

	frames := 0
	start := time.Now()
	err = NewDeskDaemonClient(sock, "tok").StreamEvents(context.Background(), "s1", 0, func(DeskDaemonStreamFrame) error {
		frames++
		return nil
	})
	elapsed := time.Since(start)
	var de *DeskDaemonError
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeUnavailable || !strings.Contains(err.Error(), "went silent") {
		t.Fatalf("silent stream err = %v, want unavailable silence", err)
	}
	if frames != 16 {
		t.Fatalf("frames = %d, want ready plus fifteen heartbeats", frames)
	}
	if elapsed < 4500*time.Millisecond || elapsed > 8*time.Second {
		t.Fatalf("silence detected after %s, want about the 2s floor past the last heartbeat", elapsed)
	}
}

// The stream loop owns the connection state. A submit that can't reach the
// daemon keeps the draft and says so, but it doesn't flip a live desk to
// offline — nothing would flip it back until the stream happened to drop.
// And a status the operator earned isn't wiped by the next reconnect.
func TestDeskAttachConnectionStatusBelongsToTheStream(t *testing.T) {
	m := newDeskAttachModel("tty-owner", false)
	m.ApplyConnState(deskAttachConnLive, "")
	attachTypeKeys(m, "keep me")
	m.ApplySubmitResult(m.draft.InputID, "keep me", DeskInputRecord{}, false, errDeskDaemonDown)
	if m.conn != deskAttachConnLive || !m.alive {
		t.Fatalf("failed submit moved the connection: conn=%s alive=%v", m.conn, m.alive)
	}
	if !strings.Contains(m.statusMsg, "Submit failed") || m.draft.Text != "keep me" {
		t.Fatalf("failed submit status=%q draft=%q", m.statusMsg, m.draft.Text)
	}

	// A drop replaces it, and the reconnect clears the drop rather than
	// leaving either message standing.
	m.ApplyConnState(deskAttachConnOffline, "")
	if !strings.Contains(m.statusMsg, "waiting to reconnect") {
		t.Fatalf("offline status = %q", m.statusMsg)
	}
	m.ApplyConnState(deskAttachConnLive, "")
	if m.statusMsg != "" {
		t.Fatalf("live status = %q, want cleared", m.statusMsg)
	}

	// A manual resync is a connection message too, so finishing it clears it.
	m.HandleKey("\x12") // Ctrl-R
	if !strings.Contains(m.statusMsg, "Resyncing") {
		t.Fatalf("resync status = %q", m.statusMsg)
	}
	m.ApplyConnState(deskAttachConnLive, "")
	if m.statusMsg != "" {
		t.Fatalf("status after resync = %q, want cleared", m.statusMsg)
	}

	// The operator's own status survives a reconnect it had nothing to do with.
	m.setStatus("Acknowledged: x", "ok")
	m.ApplyConnState(deskAttachConnLive, "")
	if m.statusMsg != "Acknowledged: x" {
		t.Fatalf("operator status = %q, want kept", m.statusMsg)
	}
}
