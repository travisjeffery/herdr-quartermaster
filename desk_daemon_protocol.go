package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Local 0600 Unix socket JSON/NDJSON protocol, Go client, process lifecycle
// helpers, and HTTP/SSE projection helpers for the supervised background desk
// daemon.

const (
	deskDaemonHeartbeatDefault  = 15 * time.Second
	deskDaemonClientTimeout     = 5 * time.Second
	deskDaemonWriteTimeout      = 5 * time.Second
	deskDaemonMaxConns          = 32
	deskDaemonMaxSubscribers    = 32
	deskDaemonMaxReqBytes       = 1 << 20
	deskDaemonMaxReplyBytes     = 8 << 20
	deskSubmitWithAttachmentsOp = "submit_with_attachments"
)

// DeskDaemonRequest is one JSON line sent to desk-daemon.sock.
type DeskDaemonRequest struct {
	Token         string   `json:"token"`
	Op            string   `json:"op"`
	InputID       string   `json:"input_id,omitempty"`
	ClientID      string   `json:"client_id,omitempty"`
	Text          string   `json:"text,omitempty"`
	AttachmentIDs []string `json:"attachment_ids,omitempty"`
	StreamID      string   `json:"stream_id,omitempty"`
	AfterSeq      int64    `json:"after_seq,omitempty"`
	Limit         int      `json:"limit,omitempty"`
	Follow        bool     `json:"follow,omitempty"`
	Generation    string   `json:"generation,omitempty"`
	Fresh         *bool    `json:"fresh,omitempty"`
	Reason        string   `json:"reason,omitempty"`
	Through       string   `json:"through,omitempty"`
	IDs           []string `json:"ids,omitempty"`
	Decision      string   `json:"decision,omitempty"`
	Note          string   `json:"note,omitempty"`
	// Mode is a submitted input's mode: "queue", "parallel" (its own lane,
	// desk_daemon_lanes.go) or empty (steer into a running turn).
	Mode string `json:"mode,omitempty"`
	// ReplyTo is a submitted input's reply reference, sent only under
	// submit_reply.
	ReplyTo *DeskReplyTo `json:"reply_to,omitempty"`
}

// DeskDaemonReply is one JSON line returned for non-streaming ops.
type DeskDaemonReply struct {
	OK            bool                `json:"ok"`
	Code          string              `json:"code,omitempty"`
	Error         string              `json:"error,omitempty"`
	Status        *DeskDaemonStatus   `json:"status,omitempty"`
	Snapshot      *DeskDaemonSnapshot `json:"snapshot,omitempty"`
	Input         *DeskInputRecord    `json:"input,omitempty"`
	Inputs        []DeskInputRecord   `json:"inputs,omitempty"`
	Attachment    *DeskAttachmentRef  `json:"attachment,omitempty"`
	Deduped       bool                `json:"deduped,omitempty"`
	Acks          []deskAck           `json:"acks,omitempty"`
	WakeAck       string              `json:"wake_ack,omitempty"`
	WakeQueued    bool                `json:"wake_queued,omitempty"`
	StreamID      string              `json:"stream_id,omitempty"`
	BaseSeq       int64               `json:"base_seq,omitempty"`
	LastSeq       int64               `json:"last_seq,omitempty"`
	ResetRequired bool                `json:"reset_required,omitempty"`
	ResetReason   string              `json:"reset_reason,omitempty"`
	Events        []DeskUIEvent       `json:"events,omitempty"`
}

// DeskDaemonStreamFrame is one NDJSON frame emitted for op="events" with follow=true.
type DeskDaemonStreamFrame struct {
	Type          string       `json:"type"` // ready, event, heartbeat, reset_required, closed, error
	Code          string       `json:"code,omitempty"`
	StreamID      string       `json:"stream_id,omitempty"`
	BaseSeq       int64        `json:"base_seq,omitempty"`
	LastSeq       int64        `json:"last_seq,omitempty"`
	ResetRequired bool         `json:"reset_required,omitempty"`
	ResetReason   string       `json:"reset_reason,omitempty"`
	Error         string       `json:"error,omitempty"`
	HeartbeatMs   int64        `json:"heartbeat_ms,omitempty"` // ready only: how often an idle stream heartbeats
	Event         *DeskUIEvent `json:"event,omitempty"`
}

// DeskDaemonSnapshot is a point-in-time read-only projection of the desk daemon.
type DeskDaemonSnapshot struct {
	Version         int               `json:"v"`
	StreamID        string            `json:"stream_id"`
	BaseSeq         int64             `json:"base_seq"`
	LastSeq         int64             `json:"last_seq"`
	Cursor          string            `json:"cursor"`
	AsOf            time.Time         `json:"as_of"`
	Status          DeskDaemonStatus  `json:"status"`
	Events          []DeskUIEvent     `json:"events"`
	HasMoreBefore   bool              `json:"has_more_before,omitempty"`
	Inputs          []DeskInputRecord `json:"inputs"`
	UncertainInputs []DeskInputRecord `json:"uncertain_inputs,omitempty"`
	HandoffRefs     []DeskHandoffRef  `json:"handoff_refs,omitempty"`
	HandoffOverflow int               `json:"handoff_overflow,omitempty"`
}

// DeskDaemonEventsPage is a non-streaming batch read from the UI event stream.
type DeskDaemonEventsPage struct {
	StreamID      string        `json:"stream_id"`
	BaseSeq       int64         `json:"base_seq"`
	LastSeq       int64         `json:"last_seq"`
	Cursor        string        `json:"cursor"`
	ResetRequired bool          `json:"reset_required,omitempty"`
	ResetReason   string        `json:"reset_reason,omitempty"`
	Events        []DeskUIEvent `json:"events"`
}

// DeskSubmitInput is the client payload for idempotent desk submission.
type DeskSubmitInput struct {
	InputID       string   `json:"input_id"`
	ClientID      string   `json:"client_id,omitempty"`
	Text          string   `json:"text"`
	AttachmentIDs []string `json:"attachment_ids,omitempty"`
	// ReplyTo names the earlier timeline message this input replies to.
	ReplyTo *DeskReplyTo `json:"reply_to,omitempty"`
	// Mode "queue" waits for the running turn to settle; "parallel" runs it
	// at once in a parallel lane of its own; empty steers the input into a
	// running turn.
	Mode string `json:"mode,omitempty"`
}

func (s *deskDaemon) listen() error {
	sock := deskDaemonSocket()
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = l.Close()
		return err
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		_ = l.Close()
		return err
	}
	s.token = hex.EncodeToString(b[:])
	// Write token only after the socket is listening so clients that read the
	// token always find a live socket.
	if err := writeAtomicMode(sock+".token", []byte(s.token+"\n"), 0o600); err != nil {
		_ = l.Close()
		return err
	}
	s.listener = l
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		slots := make(chan struct{}, deskDaemonMaxConns)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
			default:
				_ = c.Close()
				continue
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				released := false
				release := func() {
					if !released {
						released = true
						<-slots
					}
				}
				defer func() {
					release()
					_ = c.Close()
				}()
				s.serveConn(c, release)
			}()
		}
	}()
	return nil
}

// tryListenDeskInbox optionally exposes the model-free desk-inbox.sock wakeup
// channel when explicitly configured and no live in-process desk TUI owns it.
func (s *deskDaemon) tryListenDeskInbox() {
	sock := piDeskSocket()
	if _, err := os.Stat(sock); err == nil {
		probe, derr := net.DialTimeout("unix", sock, 250*time.Millisecond)
		if derr == nil {
			_ = probe.Close()
			return // live listener (e.g. interactive Pi desk TUI) owns desk-inbox.sock
		}
		_ = os.Remove(sock)
		_ = os.Remove(sock + ".token")
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = l.Close()
		return
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		_ = l.Close()
		return
	}
	s.inboxToken = hex.EncodeToString(b[:])
	if err := writeAtomicMode(sock+".token", []byte(s.inboxToken+"\n"), 0o600); err != nil {
		_ = l.Close()
		return
	}
	s.inboxListener = l
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer func() { _ = c.Close() }()
				s.serveDeskInboxConn(c)
			}()
		}
	}()
}

func (s *deskDaemon) serveDeskInboxConn(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(piControlTimeout))
	line, err := bufio.NewReader(io.LimitReader(c, 8<<10)).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req piRequest
	res := piResponse{Error: "bad request"}
	if json.Unmarshal(line, &req) == nil {
		if subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.inboxToken)) != 1 {
			res = piResponse{Error: "bad token"}
		} else {
			res = s.handleDeskInbox(req)
		}
	}
	if b, merr := json.Marshal(res); merr == nil {
		_, _ = c.Write(append(b, '\n'))
	}
}

func (s *deskDaemon) handleDeskInbox(req piRequest) piResponse {
	s.mu.Lock()
	session := s.meta.SessionFile
	busy := s.busy
	ack := s.meta.WakeAck
	queued := s.wakePending > s.meta.WakeAck || s.wakeFlight != ""
	s.mu.Unlock()
	if req.Session != "" && session != "" && req.Session != session {
		return piResponse{Error: "stale session"}
	}
	switch req.Op {
	case "inbox":
		newAck, newQueued, err := s.enqueueWake(req.Through)
		if err != nil {
			return piResponse{Error: err.Error()}
		}
		ack, queued = newAck, newQueued
	case "inbox_status":
	default:
		return piResponse{Error: "desk channel only accepts inbox notifications"}
	}
	wakeState := "idle"
	if busy {
		wakeState = "busy"
	} else if queued {
		wakeState = "queued"
	}
	return piResponse{
		OK:        true,
		Session:   session,
		Idle:      !busy,
		Ack:       ack,
		Queued:    queued,
		WakeState: wakeState,
	}
}

func (s *deskDaemon) serveConn(c net.Conn, releaseSlot func()) {
	_ = c.SetDeadline(time.Now().Add(deskDaemonClientTimeout))
	line, err := bufio.NewReader(io.LimitReader(c, deskDaemonMaxReqBytes)).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req DeskDaemonRequest
	if json.Unmarshal(line, &req) != nil {
		writeDeskDaemonReply(c, DeskDaemonReply{Code: DeskDaemonCodeBadRequest, Error: "bad request"})
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.token)) != 1 {
		writeDeskDaemonReply(c, DeskDaemonReply{Code: DeskDaemonCodeUnauthorized, Error: "unauthorized"})
		return
	}
	if req.Op == "events" && req.Follow {
		releaseSlot()
		s.serveEventsStream(c, req)
		return
	}
	writeDeskDaemonReply(c, s.handle(req))
}

func writeDeskDaemonReply(w io.Writer, reply DeskDaemonReply) {
	if b, err := json.Marshal(reply); err == nil {
		_, _ = w.Write(append(b, '\n'))
	}
}

func writeDeskStreamFrame(c net.Conn, frame DeskDaemonStreamFrame) error {
	b, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	_ = c.SetWriteDeadline(time.Now().Add(deskDaemonWriteTimeout))
	_, err = c.Write(append(b, '\n'))
	return err
}

func (s *deskDaemon) serveEventsStream(c net.Conn, req DeskDaemonRequest) {
	// Clear read deadline; each outbound frame uses its own write deadline.
	_ = c.SetDeadline(time.Time{})

	backlog, sub, streamID, baseSeq, lastSeq, resetReason, err := s.stream.Subscribe(req.StreamID, req.AfterSeq, deskDaemonMaxSubscribers)
	if err != nil {
		code := DeskDaemonCodeUnavailable
		var de *DeskDaemonError
		if errors.As(err, &de) && de.Code != "" {
			code = de.Code
		}
		_ = writeDeskStreamFrame(c, DeskDaemonStreamFrame{Type: "error", Code: code, Error: err.Error()})
		return
	}
	if resetReason != "" {
		_ = writeDeskStreamFrame(c, DeskDaemonStreamFrame{
			Type:          "reset_required",
			StreamID:      streamID,
			BaseSeq:       baseSeq,
			LastSeq:       lastSeq,
			ResetRequired: true,
			ResetReason:   resetReason,
			Error:         "cursor reset required: " + resetReason,
		})
		return
	}
	defer s.stream.Unsubscribe(sub)

	if err := writeDeskStreamFrame(c, DeskDaemonStreamFrame{
		Type:        "ready",
		StreamID:    streamID,
		BaseSeq:     baseSeq,
		LastSeq:     lastSeq,
		HeartbeatMs: s.heartbeatEvery.Milliseconds(),
	}); err != nil {
		return
	}
	lastSent := req.AfterSeq
	for i := range backlog {
		ev := backlog[i]
		if err := writeDeskStreamFrame(c, DeskDaemonStreamFrame{Type: "event", Event: &ev}); err != nil {
			return
		}
		lastSent = ev.Seq
	}

	// Detect client half-close/disconnect promptly while idle.
	clientGone := make(chan struct{})
	go func() {
		defer close(clientGone)
		var buf [1]byte
		_, _ = c.Read(buf[:])
	}()

	ticker := time.NewTicker(s.heartbeatEvery)
	defer ticker.Stop()

	for {
		select {
		case <-s.stop:
			_ = writeDeskStreamFrame(c, DeskDaemonStreamFrame{Type: "closed", StreamID: streamID, LastSeq: lastSent})
			return
		case <-clientGone:
			return
		case <-sub.overflow:
			sid, bseq, lseq := s.stream.Info()
			_ = writeDeskStreamFrame(c, DeskDaemonStreamFrame{
				Type:          "reset_required",
				StreamID:      sid,
				BaseSeq:       bseq,
				LastSeq:       lseq,
				ResetRequired: true,
				ResetReason:   "slow_consumer",
				Error:         "subscriber fell behind; reload snapshot",
			})
			return
		case ev := <-sub.ch:
			if ev.Seq <= lastSent {
				continue
			}
			evCopy := ev
			if err := writeDeskStreamFrame(c, DeskDaemonStreamFrame{Type: "event", Event: &evCopy}); err != nil {
				return
			}
			lastSent = ev.Seq
		case <-ticker.C:
			sid, bseq, lseq := s.stream.Info()
			if err := writeDeskStreamFrame(c, DeskDaemonStreamFrame{
				Type:     "heartbeat",
				StreamID: sid,
				BaseSeq:  bseq,
				LastSeq:  lseq,
			}); err != nil {
				return
			}
		}
	}
}

func deskDaemonErrorReply(err error) DeskDaemonReply {
	var de *DeskDaemonError
	if errors.As(err, &de) {
		return DeskDaemonReply{
			OK:            false,
			Code:          de.Code,
			Error:         de.Error(),
			Input:         de.Input,
			ResetRequired: de.ResetRequired,
			ResetReason:   de.ResetReason,
			StreamID:      de.StreamID,
			BaseSeq:       de.BaseSeq,
			LastSeq:       de.LastSeq,
		}
	}
	return DeskDaemonReply{OK: false, Error: err.Error()}
}

func (s *deskDaemon) handle(req DeskDaemonRequest) DeskDaemonReply {
	switch req.Op {
	case "status":
		st := s.status()
		return DeskDaemonReply{OK: true, Status: &st}

	case "abort":
		if err := s.abortTurn(); err != nil {
			return deskDaemonErrorReply(err)
		}
		st := s.status()
		return DeskDaemonReply{OK: true, Status: &st}

	case "snapshot":
		snap, err := s.buildSnapshot(req.Limit)
		if err != nil {
			return deskDaemonErrorReply(err)
		}
		return DeskDaemonReply{OK: true, Snapshot: &snap}

	case "events":
		limit := req.Limit
		if limit <= 0 {
			limit = deskDaemonEventDefaultLimit
		}
		if limit > deskDaemonEventMaxLimit {
			limit = deskDaemonEventMaxLimit
		}
		events, sid, bseq, lseq, resetReason, err := s.stream.ReadAfter(req.StreamID, req.AfterSeq, limit)
		if err != nil {
			return deskDaemonErrorReply(err)
		}
		if resetReason != "" {
			return DeskDaemonReply{
				OK:            false,
				Code:          DeskDaemonCodeResetRequired,
				Error:         "cursor reset required: " + resetReason,
				StreamID:      sid,
				BaseSeq:       bseq,
				LastSeq:       lseq,
				ResetRequired: true,
				ResetReason:   resetReason,
			}
		}
		return DeskDaemonReply{
			OK:       true,
			StreamID: sid,
			BaseSeq:  bseq,
			LastSeq:  lseq,
			Events:   events,
		}

	case "submit", deskSubmitWithAttachmentsOp, deskSubmitReplyOp:
		if req.Op != deskSubmitOp(len(req.AttachmentIDs) > 0, req.ReplyTo != nil) {
			return deskDaemonErrorReply(&DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "use submit for text only, submit_with_attachments with one or more attachment_ids, or submit_reply with a reply_to"})
		}
		rec, deduped, err := s.admitInputReply(req.InputID, req.ClientID, req.Text, req.AttachmentIDs, req.Mode, req.ReplyTo)
		if err != nil {
			return deskDaemonErrorReply(err)
		}
		return DeskDaemonReply{OK: true, Input: &rec, Deduped: deduped}

	case "inputs":
		if strings.TrimSpace(req.InputID) != "" {
			rec, err := loadDeskInput(strings.TrimSpace(req.InputID))
			if errors.Is(err, fs.ErrNotExist) {
				return deskDaemonErrorReply(&DeskDaemonError{Code: DeskDaemonCodeNotFound, Message: fmt.Sprintf("unknown input_id %q", req.InputID)})
			}
			if err != nil {
				return deskDaemonErrorReply(err)
			}
			return DeskDaemonReply{OK: true, Input: &rec, Inputs: []DeskInputRecord{rec}}
		}
		all, err := listDeskInputs()
		if err != nil {
			return deskDaemonErrorReply(err)
		}
		return DeskDaemonReply{OK: true, Inputs: all}

	case "reconcile":
		rec, err := s.reconcileInput(req.InputID, req.Decision, req.Note)
		if err != nil {
			return deskDaemonErrorReply(err)
		}
		return DeskDaemonReply{OK: true, Input: &rec}

	case "rotate":
		fresh := true
		if req.Fresh != nil {
			fresh = *req.Fresh
		}
		st, err := s.beginRotation(req.Generation, fresh, req.Reason)
		if err != nil {
			return deskDaemonErrorReply(err)
		}
		return DeskDaemonReply{OK: true, Status: &st}

	case "wake":
		ack, queued, err := s.enqueueWake(req.Through)
		if err != nil {
			return deskDaemonErrorReply(err)
		}
		return DeskDaemonReply{OK: true, WakeAck: ack, WakeQueued: queued}

	case "ack":
		if len(req.IDs) == 0 {
			return deskDaemonErrorReply(&DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "ack requires at least one id"})
		}
		// The page posts acknowledgements here on the operator's behalf.
		acks, err := ackDeskEventsBy(req.IDs, "operator", "desk")
		if err != nil {
			return deskDaemonErrorReply(&DeskDaemonError{Code: DeskDaemonCodeConflict, Message: err.Error()})
		}
		var newlyAcked []string
		for _, a := range acks {
			if !a.Already {
				newlyAcked = append(newlyAcked, a.ID)
			}
		}
		if len(newlyAcked) > 0 {
			s.mu.Lock()
			gen, sid := s.meta.Generation, s.meta.SessionID
			s.mu.Unlock()
			_, _ = s.stream.Append(DeskUIEvent{
				Kind:       DeskUIEventDeskAck,
				Generation: gen,
				SessionID:  sid,
				AckIDs:     newlyAcked,
				Notice:     "acknowledged " + strings.Join(newlyAcked, ", "),
			})
		}
		return DeskDaemonReply{OK: true, Acks: acks}

	case "stop":
		s.mu.Lock()
		s.stopping = true
		s.meta.Phase = deskDaemonPhaseStopping
		err := s.saveLocked()
		s.mu.Unlock()
		s.stopOnce.Do(func() { close(s.stop) })
		if err != nil {
			return deskDaemonErrorReply(err)
		}
		return DeskDaemonReply{OK: true}
	}
	return deskDaemonErrorReply(&DeskDaemonError{
		Code:    DeskDaemonCodeBadRequest,
		Message: fmt.Sprintf("unknown desk daemon op %q (want status, snapshot, events, submit, submit_with_attachments, submit_reply, inputs, reconcile, rotate, wake, ack or stop)", req.Op),
	})
}

func (s *deskDaemon) buildSnapshot(limit int) (DeskDaemonSnapshot, error) {
	events, hasMoreBefore, sid, bseq, lseq, err := s.stream.ReadTail(limit)
	if err != nil {
		return DeskDaemonSnapshot{}, err
	}
	inputs, err := listDeskInputs()
	if err != nil {
		return DeskDaemonSnapshot{}, err
	}
	var uncertain []DeskInputRecord
	for _, in := range inputs {
		if in.State == DeskInputUncertain {
			uncertain = append(uncertain, in)
		}
	}
	st := s.status()
	st.UncertainInputs = len(uncertain)

	deskEvs, _ := readDeskEvents()
	delegations, _ := ListDelegations()
	refs, overflow := projectDeskHandoff(deskEvs, delegations)

	return DeskDaemonSnapshot{
		Version:         deskDaemonSchemaVersion,
		StreamID:        sid,
		BaseSeq:         bseq,
		LastSeq:         lseq,
		Cursor:          FormatDeskUICursor(sid, lseq),
		AsOf:            time.Now().UTC(),
		Status:          st,
		Events:          events,
		HasMoreBefore:   hasMoreBefore,
		Inputs:          inputs,
		UncertainInputs: uncertain,
		HandoffRefs:     refs,
		HandoffOverflow: overflow,
	}, nil
}

// DeskDaemonClient speaks the local 0600 Unix socket protocol.
type DeskDaemonClient struct {
	sock  string
	token string
}

// NewDeskDaemonClient creates a client for an explicit socket and token.
func NewDeskDaemonClient(sock, token string) *DeskDaemonClient {
	return &DeskDaemonClient{sock: sock, token: strings.TrimSpace(token)}
}

// DialDeskDaemon locates the live desk daemon socket and token if present.
func DialDeskDaemon() (*DeskDaemonClient, bool) {
	sock := deskDaemonSocket()
	tok, err := os.ReadFile(sock + ".token")
	if err != nil || len(bytes.TrimSpace(tok)) == 0 {
		return nil, false
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode()&os.ModeSocket == 0 {
		return nil, false
	}
	return NewDeskDaemonClient(sock, string(tok)), true
}

func (c *DeskDaemonClient) call(ctx context.Context, req DeskDaemonRequest) (DeskDaemonReply, error) {
	if c == nil || c.sock == "" {
		return DeskDaemonReply{}, errDeskDaemonDown
	}
	req.Token = c.token
	dialer := net.Dialer{Timeout: deskDaemonClientTimeout}
	conn, err := dialer.DialContext(ctx, "unix", c.sock)
	if err != nil {
		return DeskDaemonReply{}, fmt.Errorf("%w: %v", errDeskDaemonDown, err)
	}
	defer func() { _ = conn.Close() }()
	deadline := time.Now().Add(deskDaemonClientTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	b, err := json.Marshal(req)
	if err != nil {
		return DeskDaemonReply{}, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return DeskDaemonReply{}, err
	}
	line, err := bufio.NewReader(io.LimitReader(conn, deskDaemonMaxReplyBytes)).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return DeskDaemonReply{}, err
	}
	var r DeskDaemonReply
	if err := json.Unmarshal(line, &r); err != nil {
		return DeskDaemonReply{}, fmt.Errorf("bad reply from %s: %w", filepath.Base(c.sock), err)
	}
	if !r.OK {
		code := r.Code
		if code == "" {
			code = DeskDaemonCodeUnavailable
		}
		return r, &DeskDaemonError{
			Code:          code,
			Message:       r.Error,
			Input:         r.Input,
			ResetRequired: r.ResetRequired,
			ResetReason:   r.ResetReason,
			StreamID:      r.StreamID,
			BaseSeq:       r.BaseSeq,
			LastSeq:       r.LastSeq,
		}
	}
	return r, nil
}

func (c *DeskDaemonClient) Status(ctx context.Context) (DeskDaemonStatus, error) {
	r, err := c.call(ctx, DeskDaemonRequest{Op: "status"})
	if err != nil {
		return DeskDaemonStatus{}, err
	}
	if r.Status == nil {
		return DeskDaemonStatus{}, errors.New("desk daemon returned empty status")
	}
	return *r.Status, nil
}

func (c *DeskDaemonClient) Snapshot(ctx context.Context, limit int) (DeskDaemonSnapshot, error) {
	r, err := c.call(ctx, DeskDaemonRequest{Op: "snapshot", Limit: limit})
	if err != nil {
		return DeskDaemonSnapshot{}, err
	}
	if r.Snapshot == nil {
		return DeskDaemonSnapshot{}, errors.New("desk daemon returned empty snapshot")
	}
	return *r.Snapshot, nil
}

func (c *DeskDaemonClient) Events(ctx context.Context, streamID string, afterSeq int64, limit int) (DeskDaemonEventsPage, error) {
	r, err := c.call(ctx, DeskDaemonRequest{Op: "events", StreamID: streamID, AfterSeq: afterSeq, Limit: limit, Follow: false})
	if err != nil {
		var de *DeskDaemonError
		if errors.As(err, &de) && de.ResetRequired {
			return DeskDaemonEventsPage{
				StreamID:      de.StreamID,
				BaseSeq:       de.BaseSeq,
				LastSeq:       de.LastSeq,
				Cursor:        FormatDeskUICursor(de.StreamID, de.LastSeq),
				ResetRequired: true,
				ResetReason:   de.ResetReason,
				Events:        []DeskUIEvent{},
			}, err
		}
		return DeskDaemonEventsPage{}, err
	}
	evs := r.Events
	if evs == nil {
		evs = []DeskUIEvent{}
	}
	cursorSeq := afterSeq
	if len(evs) > 0 {
		cursorSeq = evs[len(evs)-1].Seq
	} else if r.LastSeq > cursorSeq {
		cursorSeq = r.LastSeq
	}
	return DeskDaemonEventsPage{
		StreamID: r.StreamID,
		BaseSeq:  r.BaseSeq,
		LastSeq:  r.LastSeq,
		Cursor:   FormatDeskUICursor(r.StreamID, cursorSeq),
		Events:   evs,
	}, nil
}

// deskDaemonStreamReadTimeout is how long a stream may say nothing at all
// before the client treats the connection as dead. The daemon heartbeats an
// idle stream, so three missed periods means nobody is on the other end,
// however open the socket looks. The floor keeps a fast test heartbeat from
// turning ordinary scheduling delay into a reconnect.
func deskDaemonStreamReadTimeout(heartbeatMs int64) time.Duration {
	period := deskDaemonHeartbeatDefault
	if heartbeatMs > 0 {
		period = time.Duration(heartbeatMs) * time.Millisecond
	}
	return max(3*period, 2*time.Second)
}

// StreamEvents opens a streaming NDJSON tail from (streamID, afterSeq),
// invoking onFrame for every frame until ctx ends, the daemon closes, the
// stream goes silent past deskDaemonStreamReadTimeout, or onFrame returns a
// non-nil error.
func (c *DeskDaemonClient) StreamEvents(ctx context.Context, streamID string, afterSeq int64, onFrame func(DeskDaemonStreamFrame) error) error {
	if c == nil || c.sock == "" {
		return errDeskDaemonDown
	}
	dialer := net.Dialer{Timeout: deskDaemonClientTimeout}
	conn, err := dialer.DialContext(ctx, "unix", c.sock)
	if err != nil {
		return fmt.Errorf("%w: %v", errDeskDaemonDown, err)
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	defer func() {
		close(done)
		_ = conn.Close()
	}()

	req := DeskDaemonRequest{
		Token:    c.token,
		Op:       "events",
		StreamID: streamID,
		AfterSeq: afterSeq,
		Follow:   true,
	}
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(deskDaemonWriteTimeout))
	if _, err := conn.Write(append(b, '\n')); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &DeskDaemonError{Code: DeskDaemonCodeUnavailable, Message: "desk daemon closed event stream during handshake: " + err.Error()}
	}
	_ = conn.SetWriteDeadline(time.Time{})

	br := bufio.NewReaderSize(conn, 64<<10)
	sawReady := false
	sawTerminal := false
	// A daemon too old to advertise its heartbeat uses the default period.
	readTimeout := deskDaemonStreamReadTimeout(0)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		line, rerr := br.ReadBytes('\n')
		if rerr != nil {
			var nerr net.Error
			if ctx.Err() == nil && errors.As(rerr, &nerr) && nerr.Timeout() {
				return &DeskDaemonError{Code: DeskDaemonCodeUnavailable, Message: fmt.Sprintf("desk daemon stream went silent for %s", readTimeout)}
			}
		}
		if len(line) > 0 {
			var frame DeskDaemonStreamFrame
			if uerr := json.Unmarshal(bytes.TrimSpace(line), &frame); uerr != nil {
				return fmt.Errorf("bad desk daemon stream frame: %w", uerr)
			}
			// Handle both typed stream error frames and untyped DeskDaemonReply
			// error responses (e.g., unauthorized or bad_request from serveConn).
			if frame.Type == "error" || (frame.Type == "" && (frame.Error != "" || frame.Code != "")) {
				code := frame.Code
				if code == "" {
					code = DeskDaemonCodeUnavailable
				}
				msg := frame.Error
				if msg == "" {
					msg = code
				}
				return &DeskDaemonError{Code: code, Message: msg}
			}
			if frame.Type == "" {
				return &DeskDaemonError{Code: DeskDaemonCodeUnavailable, Message: "malformed desk daemon stream frame"}
			}
			if frame.Type == "ready" {
				sawReady = true
				readTimeout = deskDaemonStreamReadTimeout(frame.HeartbeatMs)
			}
			if frame.Type == "reset_required" || frame.Type == "closed" {
				sawTerminal = true
			}
			if err := onFrame(frame); err != nil {
				return err
			}
			if sawTerminal {
				return nil
			}
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !sawReady && !sawTerminal {
				return &DeskDaemonError{Code: DeskDaemonCodeUnavailable, Message: "desk daemon closed event stream before ready"}
			}
			if errors.Is(rerr, io.EOF) {
				if !sawTerminal {
					return io.ErrUnexpectedEOF
				}
				return nil
			}
			return rerr
		}
	}
}

func (c *DeskDaemonClient) Submit(ctx context.Context, in DeskSubmitInput) (DeskInputRecord, bool, error) {
	// Legacy daemons ignore unknown fields on "submit", but reject unknown
	// operations. Never retry an image submission or a reply using the
	// text-only op.
	op := deskSubmitOp(len(in.AttachmentIDs) > 0, in.ReplyTo != nil)
	r, err := c.call(ctx, DeskDaemonRequest{
		Op:            op,
		InputID:       in.InputID,
		ClientID:      in.ClientID,
		Text:          in.Text,
		AttachmentIDs: in.AttachmentIDs,
		ReplyTo:       in.ReplyTo,
		Mode:          in.Mode,
	})
	if err != nil {
		var de *DeskDaemonError
		if op == deskSubmitReplyOp && errors.As(err, &de) && de.Code == DeskDaemonCodeBadRequest && strings.HasPrefix(de.Message, "unknown desk daemon op") {
			return DeskInputRecord{}, false, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "the running desk daemon is an older build that cannot take a reply; restart it, or send the message without replying"}
		}
		return DeskInputRecord{}, false, err
	}
	if r.Input == nil {
		return DeskInputRecord{}, false, errors.New("desk daemon returned empty input record")
	}
	return *r.Input, r.Deduped, nil
}

func (c *DeskDaemonClient) Inputs(ctx context.Context, inputID string) ([]DeskInputRecord, error) {
	r, err := c.call(ctx, DeskDaemonRequest{Op: "inputs", InputID: inputID})
	if err != nil {
		return nil, err
	}
	if r.Inputs == nil {
		return []DeskInputRecord{}, nil
	}
	return r.Inputs, nil
}

func (c *DeskDaemonClient) Reconcile(ctx context.Context, inputID, decision, note string) (DeskInputRecord, error) {
	r, err := c.call(ctx, DeskDaemonRequest{Op: "reconcile", InputID: inputID, Decision: decision, Note: note})
	if err != nil {
		return DeskInputRecord{}, err
	}
	if r.Input == nil {
		return DeskInputRecord{}, errors.New("desk daemon returned empty reconciled record")
	}
	return *r.Input, nil
}

func (c *DeskDaemonClient) Rotate(ctx context.Context, generation string, fresh bool, reason string) (DeskDaemonStatus, error) {
	f := fresh
	r, err := c.call(ctx, DeskDaemonRequest{Op: "rotate", Generation: generation, Fresh: &f, Reason: reason})
	if err != nil {
		return DeskDaemonStatus{}, err
	}
	if r.Status == nil {
		return DeskDaemonStatus{}, errors.New("desk daemon returned empty rotate status")
	}
	return *r.Status, nil
}

func (c *DeskDaemonClient) Wake(ctx context.Context, through string) (ack string, queued bool, err error) {
	r, err := c.call(ctx, DeskDaemonRequest{Op: "wake", Through: through})
	return r.WakeAck, r.WakeQueued, err
}

func (c *DeskDaemonClient) Ack(ctx context.Context, ids []string) ([]deskAck, error) {
	r, err := c.call(ctx, DeskDaemonRequest{Op: "ack", IDs: ids})
	return r.Acks, err
}

func (c *DeskDaemonClient) Stop(ctx context.Context) error {
	_, err := c.call(ctx, DeskDaemonRequest{Op: "stop"})
	return err
}

// DeskDaemonStatusNow returns live daemon status from its socket, or an
// offline read-only status derived from daemon.json and disk state.
func DeskDaemonStatusNow() (DeskDaemonStatus, error) {
	if c, ok := DialDeskDaemon(); ok {
		if st, err := c.Status(context.Background()); err == nil {
			return st, nil
		}
	}
	return loadDeskDaemonStatusOffline()
}

func loadDeskDaemonStatusOffline() (DeskDaemonStatus, error) {
	inputs, err := listDeskInputs()
	if err != nil {
		return DeskDaemonStatus{}, err
	}
	pending, uncertain := 0, 0
	for _, in := range inputs {
		switch in.State {
		case DeskInputAdmitted:
			pending++
		case DeskInputUncertain:
			uncertain++
		}
	}
	m, err := loadDeskDaemonMeta()
	if errors.Is(err, fs.ErrNotExist) {
		return DeskDaemonStatus{
			Phase:           deskDaemonPhaseNone,
			PendingInputs:   pending,
			UncertainInputs: uncertain,
		}, nil
	}
	if err != nil {
		return DeskDaemonStatus{}, err
	}
	st := m.status()
	st.PendingInputs = pending
	st.UncertainInputs = uncertain
	if _, sid, bseq, lseq, serr := readDeskUIStreamOffline(deskDaemonUIEventsPath(), m.StreamID); serr == nil {
		st.StreamID, st.BaseSeq, st.LastSeq = sid, bseq, lseq
	}
	switch m.Phase {
	case deskDaemonPhaseStopped, deskDaemonPhaseFailed:
	default:
		if m.Backend == rpcBackend && !sameProcess(m.PID, m.PIDStart) {
			st.Stale = true
		}
	}
	return st, nil
}

// LoadDeskDaemonSnapshotOffline builds a strictly read-only snapshot from disk
// when the desk daemon is not running.
func LoadDeskDaemonSnapshotOffline(limit int) (DeskDaemonSnapshot, error) {
	st, err := loadDeskDaemonStatusOffline()
	if err != nil {
		return DeskDaemonSnapshot{}, err
	}
	all, sid, bseq, lseq, err := readDeskUIStreamOffline(deskDaemonUIEventsPath(), st.StreamID)
	if err != nil {
		return DeskDaemonSnapshot{}, err
	}
	if limit <= 0 {
		limit = deskDaemonEventDefaultLimit
	}
	if limit > deskDaemonEventMaxLimit {
		limit = deskDaemonEventMaxLimit
	}
	hasMoreBefore := false
	events := all
	if len(events) > limit {
		hasMoreBefore = true
		events = events[len(events)-limit:]
	}
	inputs, err := listDeskInputs()
	if err != nil {
		return DeskDaemonSnapshot{}, err
	}
	var uncertain []DeskInputRecord
	for _, in := range inputs {
		if in.State == DeskInputUncertain {
			uncertain = append(uncertain, in)
		}
	}
	deskEvs, _ := readDeskEvents()
	delegations, _ := ListDelegations()
	refs, overflow := projectDeskHandoff(deskEvs, delegations)

	return DeskDaemonSnapshot{
		Version:         deskDaemonSchemaVersion,
		StreamID:        sid,
		BaseSeq:         bseq,
		LastSeq:         lseq,
		Cursor:          FormatDeskUICursor(sid, lseq),
		AsOf:            time.Now().UTC(),
		Status:          st,
		Events:          events,
		HasMoreBefore:   hasMoreBefore,
		Inputs:          inputs,
		UncertainInputs: uncertain,
		HandoffRefs:     refs,
		HandoffOverflow: overflow,
	}, nil
}

func liveDeskDaemon() (st DeskDaemonStatus, alive, up bool) {
	c, ok := DialDeskDaemon()
	if !ok {
		return DeskDaemonStatus{}, false, false
	}
	st, err := c.Status(context.Background())
	if err != nil {
		return DeskDaemonStatus{}, false, false
	}
	return st, st.Alive, true
}

func deskDaemonGone(before, now deskDaemonMeta) bool {
	if before.Generation != "" && now.Generation != before.Generation {
		return true
	}
	if sameProcess(now.ChildPID, now.ChildStart) {
		return false
	}
	if now.Phase == deskDaemonPhaseStopped || now.Phase == deskDaemonPhaseFailed {
		return true
	}
	return now.PID > 0 && now.PID != os.Getpid() && !sameProcess(now.PID, now.PIDStart)
}

func deskDaemonServeArgv(fresh bool) []string {
	argv := []string{"desk", "daemon", "serve-desk"}
	if fresh {
		argv = append(argv, "--fresh")
	}
	return argv
}

// StartDeskDaemon spawns a detached supervised desk daemon process and waits
// up to wait for its authenticated Unix socket to report live. Never starts a
// second instance.
func StartDeskDaemon(argv []string, wait time.Duration) (DeskDaemonStatus, error) {
	if wait <= 0 {
		wait = deskDaemonStartWait
	}
	deadline := time.Now().Add(wait)
	for {
		st, alive, up := liveDeskDaemon()
		if alive {
			return st, nil
		}
		if !up {
			break
		}
		if time.Now().After(deadline) {
			return DeskDaemonStatus{}, errors.New("desk daemon is still stopping")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := rpcPrivateDir(deskStateDir()); err != nil {
		return DeskDaemonStatus{}, err
	}
	if err := rpcPrivateDir(deskDaemonDir()); err != nil {
		return DeskDaemonStatus{}, err
	}
	bin, err := os.Executable()
	if err != nil {
		return DeskDaemonStatus{}, err
	}
	logf, err := os.OpenFile(deskDaemonSupervisorLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return DeskDaemonStatus{}, err
	}
	defer func() { _ = logf.Close() }()
	cmd := exec.Command(bin, argv...)
	cmd.Env = append(withoutLayerEnv(os.Environ()),
		"QUARTERMASTER_STATE_DIR="+stateDir(),
		"QUARTERMASTER_CONFIG_DIR="+configDir(),
		layerEnv+"="+layerDesk,
	)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return DeskDaemonStatus{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timeout := time.NewTimer(time.Until(deadline))
	defer timeout.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if !deskDaemonLeaseHeld() {
				return DeskDaemonStatus{}, fmt.Errorf("desk daemon supervisor exited (%v); see %s", err, logf.Name())
			}
			done = nil // another supervisor is starting: wait for it
		case <-timeout.C:
			return DeskDaemonStatus{}, fmt.Errorf("desk daemon did not answer within %s; see %s and daemon.json before retrying", wait, logf.Name())
		case <-tick.C:
			if st, alive, _ := liveDeskDaemon(); alive {
				return st, nil
			}
		}
	}
}

// StopDeskDaemon requests graceful shutdown and waits up to wait for the
// supervisor and its Pi child to exit.
func StopDeskDaemon(wait time.Duration) error {
	if wait <= 0 {
		wait = deskDaemonStopWait
	}
	before, _ := loadDeskDaemonMeta()
	c, ok := DialDeskDaemon()
	if !ok {
		return nil
	}
	if err := c.Stop(context.Background()); err != nil {
		if errors.Is(err, errDeskDaemonDown) {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(wait)
	for {
		if m, err := loadDeskDaemonMeta(); err == nil && deskDaemonGone(before, m) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("desk daemon is still stopping after %s (pi finishes its running turn first)", wait)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// HTTP & SSE projection helpers for Web UI / Tailnet tapServer mounting
// ---------------------------------------------------------------------------

// DeskDaemonHTTPProjection adapts a DeskDaemonClient (plus offline read-only
// fallbacks) onto HTTP JSON and Server-Sent Events handlers.
//
// Hosting servers (such as Tailnet tapServer) wrap every handler with their
// own transport authentication, device allowlist, origin/CSRF checks, and
// method routing. GET and SSE handlers are strictly render-only: they never
// mutate state, execute commands, trigger model turns, or grant approvals.
type DeskDaemonHTTPProjection struct {
	Dial           func() (*DeskDaemonClient, bool)
	MaxSubmitBytes int64
	// AuthorizeTick is called before writing SSE headers and before each SSE
	// frame or keepalive so a hosting server can enforce device revocation and
	// terminate immediately with zero further bytes.
	AuthorizeTick func(r *http.Request) bool
}

func (h *DeskDaemonHTTPProjection) dial() (*DeskDaemonClient, bool) {
	if h != nil && h.Dial != nil {
		return h.Dial()
	}
	return DialDeskDaemon()
}

func (h *DeskDaemonHTTPProjection) maxSubmitBytes() int64 {
	if h != nil && h.MaxSubmitBytes > 0 {
		return h.MaxSubmitBytes
	}
	return deskDaemonInputMaxBytes + deskReplySelectionMaxBytes + (8 << 10)
}

func (h *DeskDaemonHTTPProjection) authorized(r *http.Request) bool {
	if h != nil && h.AuthorizeTick != nil {
		return h.AuthorizeTick(r)
	}
	return true
}

func writeDeskHTTPJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeDeskHTTPError(w http.ResponseWriter, err error) {
	if errors.Is(err, errDeskDaemonDown) {
		writeDeskHTTPJSON(w, http.StatusServiceUnavailable, DeskDaemonReply{
			OK:    false,
			Code:  DeskDaemonCodeUnavailable,
			Error: err.Error(),
		})
		return
	}
	var de *DeskDaemonError
	if errors.As(err, &de) {
		writeDeskHTTPJSON(w, de.HTTPStatus(), DeskDaemonReply{
			OK:            false,
			Code:          de.Code,
			Error:         de.Error(),
			Input:         de.Input,
			ResetRequired: de.ResetRequired,
			ResetReason:   de.ResetReason,
			StreamID:      de.StreamID,
			BaseSeq:       de.BaseSeq,
			LastSeq:       de.LastSeq,
		})
		return
	}
	writeDeskHTTPJSON(w, http.StatusInternalServerError, DeskDaemonReply{
		OK:    false,
		Error: err.Error(),
	})
}

// WriteDeskSSEEvent formats one render-only DeskUIEvent as an SSE event block.
func WriteDeskSSEEvent(w io.Writer, ev DeskUIEvent) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", FormatDeskUICursor(ev.StreamID, ev.Seq), ev.Kind, b)
	return err
}

// WriteDeskSSEReset formats an explicit reset_required SSE event block.
func WriteDeskSSEReset(w io.Writer, streamID string, baseSeq, lastSeq int64, reason string) error {
	payload, err := json.Marshal(map[string]any{
		"reset_required": true,
		"reset_reason":   reason,
		"stream_id":      streamID,
		"base_seq":       baseSeq,
		"last_seq":       lastSeq,
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: reset_required\ndata: %s\n\n", payload)
	return err
}

func parseDeskHTTPCursorParams(r *http.Request) (streamID string, afterSeq int64, err error) {
	if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
		return ParseDeskUICursor(raw)
	}
	q := r.URL.Query()
	if raw := strings.TrimSpace(q.Get("cursor")); raw != "" {
		return ParseDeskUICursor(raw)
	}
	streamID = strings.TrimSpace(q.Get("stream_id"))
	if streamID != "" && !deskStreamIDRE.MatchString(streamID) {
		return "", 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("invalid stream_id %q", streamID)}
	}
	if rawSeq := strings.TrimSpace(q.Get("after_seq")); rawSeq != "" {
		n, perr := strconv.ParseInt(rawSeq, 10, 64)
		if perr != nil || n < 0 {
			return "", 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("invalid after_seq %q", rawSeq)}
		}
		afterSeq = n
	}
	return streamID, afterSeq, nil
}

func parseDeskHTTPLimit(r *http.Request) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return deskDaemonEventDefaultLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > deskDaemonEventMaxLimit {
		return 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("limit must be between 1 and %d", deskDaemonEventMaxLimit)}
	}
	return n, nil
}

// ServeStatus handles GET status (live via daemon socket, or offline fallback
// when the daemon is down).
func (h *DeskDaemonHTTPProjection) ServeStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeDeskHTTPError(w, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "status requires GET"})
		return
	}
	if c, ok := h.dial(); ok {
		st, err := c.Status(r.Context())
		if err == nil {
			writeDeskHTTPJSON(w, http.StatusOK, DeskDaemonReply{OK: true, Status: &st})
			return
		}
		if !errors.Is(err, errDeskDaemonDown) {
			writeDeskHTTPError(w, err)
			return
		}
	}
	st, err := loadDeskDaemonStatusOffline()
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	writeDeskHTTPJSON(w, http.StatusOK, DeskDaemonReply{OK: true, Status: &st})
}

// ServeSnapshot handles GET snapshot (live via daemon socket, or offline
// read-only fallback when the daemon is down).
func (h *DeskDaemonHTTPProjection) ServeSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeDeskHTTPError(w, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "snapshot requires GET"})
		return
	}
	limit, err := parseDeskHTTPLimit(r)
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	if c, ok := h.dial(); ok {
		snap, err := c.Snapshot(r.Context(), limit)
		if err == nil {
			writeDeskHTTPJSON(w, http.StatusOK, DeskDaemonReply{OK: true, Snapshot: &snap})
			return
		}
		if !errors.Is(err, errDeskDaemonDown) {
			writeDeskHTTPError(w, err)
			return
		}
	}
	snap, err := LoadDeskDaemonSnapshotOffline(limit)
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	writeDeskHTTPJSON(w, http.StatusOK, DeskDaemonReply{OK: true, Snapshot: &snap})
}

// ServeEventsSSE streams render-only DeskUIEvent records as Server-Sent Events.
// A stale/mismatched initial cursor returns HTTP 410 Gone with reset_required;
// a mid-stream reset (e.g. slow consumer) emits event: reset_required and closes.
func (h *DeskDaemonHTTPProjection) ServeEventsSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeDeskHTTPError(w, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "events requires GET"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeDeskHTTPError(w, &DeskDaemonError{Code: DeskDaemonCodeUnavailable, Message: "streaming is not supported"})
		return
	}
	streamID, afterSeq, err := parseDeskHTTPCursorParams(r)
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	if !h.authorized(r) {
		writeDeskHTTPError(w, &DeskDaemonError{Code: DeskDaemonCodeUnauthorized, Message: "unauthorized"})
		return
	}
	c, ok := h.dial()
	if !ok {
		writeDeskHTTPError(w, errDeskDaemonDown)
		return
	}

	headersSent := false
	err = c.StreamEvents(r.Context(), streamID, afterSeq, func(frame DeskDaemonStreamFrame) error {
		if !h.authorized(r) {
			if !headersSent {
				writeDeskHTTPError(w, &DeskDaemonError{Code: DeskDaemonCodeUnauthorized, Message: "unauthorized"})
				headersSent = true
			}
			return context.Canceled
		}
		switch frame.Type {
		case "reset_required":
			if !headersSent {
				writeDeskHTTPJSON(w, http.StatusGone, DeskDaemonReply{
					OK:            false,
					Code:          DeskDaemonCodeResetRequired,
					Error:         frame.Error,
					StreamID:      frame.StreamID,
					BaseSeq:       frame.BaseSeq,
					LastSeq:       frame.LastSeq,
					ResetRequired: true,
					ResetReason:   frame.ResetReason,
				})
				headersSent = true
				return nil
			}
			if werr := WriteDeskSSEReset(w, frame.StreamID, frame.BaseSeq, frame.LastSeq, frame.ResetReason); werr != nil {
				return werr
			}
			flusher.Flush()
			return nil
		case "ready":
			if !headersSent {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("X-Accel-Buffering", "no")
				w.Header().Set("X-Content-Type-Options", "nosniff")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, ": connected\n\n")
				flusher.Flush()
				headersSent = true
			}
		case "event":
			if frame.Event == nil {
				return nil
			}
			if !headersSent {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("X-Accel-Buffering", "no")
				w.Header().Set("X-Content-Type-Options", "nosniff")
				w.WriteHeader(http.StatusOK)
				headersSent = true
			}
			if werr := WriteDeskSSEEvent(w, *frame.Event); werr != nil {
				return werr
			}
			flusher.Flush()
		case "heartbeat":
			if headersSent {
				if _, werr := fmt.Fprint(w, ": keepalive\n\n"); werr != nil {
					return werr
				}
				flusher.Flush()
			}
		case "closed":
			return nil
		}
		return nil
	})
	if !headersSent {
		if err != nil && !errors.Is(err, context.Canceled) {
			writeDeskHTTPError(w, err)
		} else if err == nil {
			writeDeskHTTPError(w, &DeskDaemonError{Code: DeskDaemonCodeUnavailable, Message: "desk daemon closed event stream before ready"})
		}
	}
}

func decodeDeskHTTPBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Method != http.MethodPost {
		return &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "endpoint requires POST"}
	}
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct != "" {
		mt, _, _ := strings.Cut(ct, ";")
		if !strings.EqualFold(strings.TrimSpace(mt), "application/json") {
			return &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "Content-Type must be application/json"}
		}
	}
	body := http.MaxBytesReader(w, r.Body, maxBytes)
	raw, rerr := io.ReadAll(body)
	if rerr != nil {
		return &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid JSON body: " + rerr.Error()}
	}
	raw, _ = compatjson.Normalize(raw, dst)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid JSON body: " + err.Error()}
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "unexpected trailing JSON content"}
	}
	return nil
}

// ServeSubmit handles POST idempotent input admission.
// Returns 202 Accepted for new admissions, 200 OK for equal-payload retries,
// and 409 Conflict for mismatched payload retries on an existing input_id.
func (h *DeskDaemonHTTPProjection) ServeSubmit(w http.ResponseWriter, r *http.Request) {
	var in DeskSubmitInput
	if err := decodeDeskHTTPBody(w, r, h.maxSubmitBytes(), &in); err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	c, ok := h.dial()
	if !ok {
		writeDeskHTTPError(w, errDeskDaemonDown)
		return
	}
	rec, deduped, err := c.Submit(r.Context(), in)
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	code := http.StatusAccepted
	if deduped {
		code = http.StatusOK
	}
	writeDeskHTTPJSON(w, code, DeskDaemonReply{OK: true, Input: &rec, Deduped: deduped})
}

// ServeInputs handles GET durable input inspection (including uncertain inputs).
func (h *DeskDaemonHTTPProjection) ServeInputs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeDeskHTTPError(w, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "inputs requires GET"})
		return
	}
	q := r.URL.Query()
	inputID := strings.TrimSpace(q.Get("input_id"))
	onlyUncertain := q.Get("uncertain") == "1" || strings.EqualFold(q.Get("uncertain"), "true")

	var inputs []DeskInputRecord
	var err error
	usedLive := false
	if c, ok := h.dial(); ok {
		inputs, err = c.Inputs(r.Context(), inputID)
		if err == nil || !errors.Is(err, errDeskDaemonDown) {
			usedLive = true
		}
	}
	if !usedLive {
		if inputID != "" {
			var rec DeskInputRecord
			rec, err = loadDeskInput(inputID)
			if errors.Is(err, fs.ErrNotExist) {
				err = &DeskDaemonError{Code: DeskDaemonCodeNotFound, Message: fmt.Sprintf("unknown input_id %q", inputID)}
			} else if err == nil {
				inputs = []DeskInputRecord{rec}
			}
		} else {
			inputs, err = listDeskInputs()
		}
	}
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	if onlyUncertain {
		filtered := make([]DeskInputRecord, 0, len(inputs))
		for _, in := range inputs {
			if in.State == DeskInputUncertain {
				filtered = append(filtered, in)
			}
		}
		inputs = filtered
	}
	reply := DeskDaemonReply{OK: true, Inputs: inputs}
	if inputID != "" && len(inputs) == 1 {
		rec := inputs[0]
		reply.Input = &rec
	}
	writeDeskHTTPJSON(w, http.StatusOK, reply)
}

// ServeReconcile handles POST explicit reconciliation of an uncertain input.
func (h *DeskDaemonHTTPProjection) ServeReconcile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		InputID  string `json:"input_id"`
		Decision string `json:"decision,omitempty"`
		Note     string `json:"note,omitempty"`
	}
	if err := decodeDeskHTTPBody(w, r, 16<<10, &body); err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	c, ok := h.dial()
	if !ok {
		writeDeskHTTPError(w, errDeskDaemonDown)
		return
	}
	rec, err := c.Reconcile(r.Context(), body.InputID, body.Decision, body.Note)
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	writeDeskHTTPJSON(w, http.StatusOK, DeskDaemonReply{OK: true, Input: &rec})
}

// ServeRotate handles POST settled between-turn model-session rotation.
func (h *DeskDaemonHTTPProjection) ServeRotate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Generation string `json:"generation,omitempty"`
		Fresh      *bool  `json:"fresh,omitempty"`
		Reason     string `json:"reason,omitempty"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeDeskHTTPBody(w, r, 16<<10, &body); err != nil {
			writeDeskHTTPError(w, err)
			return
		}
	} else if r.Method != http.MethodPost {
		writeDeskHTTPError(w, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "endpoint requires POST"})
		return
	}
	fresh := true
	if body.Fresh != nil {
		fresh = *body.Fresh
	}
	c, ok := h.dial()
	if !ok {
		writeDeskHTTPError(w, errDeskDaemonDown)
		return
	}
	st, err := c.Rotate(r.Context(), body.Generation, fresh, body.Reason)
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	writeDeskHTTPJSON(w, http.StatusOK, DeskDaemonReply{OK: true, Status: &st})
}

// ServeAck handles POST desk result acknowledgement via the daemon.
func (h *DeskDaemonHTTPProjection) ServeAck(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := decodeDeskHTTPBody(w, r, 16<<10, &body); err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	c, ok := h.dial()
	if !ok {
		writeDeskHTTPError(w, errDeskDaemonDown)
		return
	}
	acks, err := c.Ack(r.Context(), body.IDs)
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	writeDeskHTTPJSON(w, http.StatusOK, DeskDaemonReply{OK: true, Acks: acks})
}

// Abort stops the desk's running turn; pi answers once the session is idle.
func (c *DeskDaemonClient) Abort(ctx context.Context) (DeskDaemonStatus, error) {
	r, err := c.call(ctx, DeskDaemonRequest{Op: "abort"})
	if err != nil {
		return DeskDaemonStatus{}, err
	}
	if r.Status == nil {
		return DeskDaemonStatus{}, errors.New("desk daemon returned empty status")
	}
	return *r.Status, nil
}
