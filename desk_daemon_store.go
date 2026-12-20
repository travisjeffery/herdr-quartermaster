package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Durable render-only UI event stream and idempotent input admission store for
// the supervised background desk daemon (<state>/desk/daemon/).
//
// Everything stored here belongs strictly to the operator-facing desk daemon
// and is completely separate from Layer 2 (<state>/coordinator/exec/).
// Replaying events or loading a snapshot is strictly read-only and never
// replays commands, sends coordinator asks, executes tools, or grants/replays
// approvals.

const (
	deskDaemonSchemaVersion     = 1
	deskDaemonInputMaxBytes     = 256 << 10
	deskDaemonEventDefaultLimit = 200
	deskDaemonEventMaxLimit     = 2000
	deskDaemonSubscriberBuf     = 256
	deskDaemonDeltaMaxBytes     = 8 << 10
)

// Durable input admission states.
const (
	DeskInputAdmitted   = "admitted"
	DeskInputInFlight   = "inflight"
	DeskInputAccepted   = "accepted"
	DeskInputCompleted  = "completed"
	DeskInputRejected   = "rejected"
	DeskInputUncertain  = "uncertain"
	DeskInputReconciled = "reconciled"
)

// Render-only UI event stream kinds.
const (
	DeskUIEventInputAdmitted          = "input_admitted"
	DeskUIEventInputState             = "input_state"
	DeskUIEventTurnStart              = "turn_start"
	DeskUIEventAssistantTextDelta     = "assistant_text_delta"
	DeskUIEventAssistantThinkingDelta = "assistant_thinking_delta"
	DeskUIEventAssistantMessage       = "assistant_message"
	DeskUIEventToolStart              = "tool_start"
	DeskUIEventToolUpdate             = "tool_update"
	DeskUIEventToolEnd                = "tool_end"
	DeskUIEventTurnEnd                = "turn_end"
	DeskUIEventTurnRetry              = "turn_retry"
	DeskUIEventHandoffRefs            = "handoff_refs"
	DeskUIEventDeskAck                = "desk_ack"
	DeskUIEventSessionRotated         = "session_rotated"
	DeskUIEventDaemonNotice           = "daemon_notice"
)

// Structured error codes shared between the Unix socket protocol, Go client,
// and HTTP/SSE projection helpers.
const (
	DeskDaemonCodeBadRequest    = "bad_request"
	DeskDaemonCodeUnauthorized  = "unauthorized"
	DeskDaemonCodeNotFound      = "not_found"
	DeskDaemonCodeConflict      = "conflict"
	DeskDaemonCodeUnsettled     = "unsettled"
	DeskDaemonCodeResetRequired = "reset_required"
	DeskDaemonCodeStopping      = "stopping"
	DeskDaemonCodeUnavailable   = "unavailable"
)

var (
	deskInputIDRE        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}$`)
	deskStreamIDRE       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}$`)
	errDeskDaemonRunning = errors.New("desk daemon is already running")
	errDeskDaemonDown    = errors.New("desk daemon is not running")
)

func deskDaemonDir() string         { return filepath.Join(deskStateDir(), "daemon") }
func deskDaemonMetaPath() string    { return filepath.Join(deskDaemonDir(), "daemon.json") }
func deskDaemonLeasePath() string   { return filepath.Join(deskDaemonDir(), "lease") }
func deskDaemonSessionsDir() string { return filepath.Join(deskDaemonDir(), "sessions") }
func deskDaemonInputsDir() string   { return filepath.Join(deskDaemonDir(), "inputs") }
func deskDaemonInputPath(id string) string {
	return filepath.Join(deskDaemonInputsDir(), id+".json")
}
func deskDaemonUIEventsPath() string { return filepath.Join(deskDaemonDir(), "ui-events.jsonl") }
func deskDaemonTranscriptPath() string {
	return filepath.Join(deskDaemonDir(), "events.jsonl")
}
func deskDaemonStderrPath() string { return filepath.Join(deskDaemonDir(), "stderr.log") }
func deskDaemonSupervisorLogPath() string {
	return filepath.Join(deskDaemonDir(), "supervisor.log")
}
func deskDaemonSocket() string { return piControlSocket("desk-daemon") }

// DeskDaemonError carries a machine-readable code alongside any durable input
// or stream cursor metadata needed by callers and HTTP projections.
type DeskDaemonError struct {
	Code          string           `json:"code"`
	Message       string           `json:"error"`
	Input         *DeskInputRecord `json:"input,omitempty"`
	ResetRequired bool             `json:"reset_required,omitempty"`
	ResetReason   string           `json:"reset_reason,omitempty"`
	StreamID      string           `json:"stream_id,omitempty"`
	BaseSeq       int64            `json:"base_seq,omitempty"`
	LastSeq       int64            `json:"last_seq,omitempty"`
}

func (e *DeskDaemonError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

// HTTPStatus maps the daemon error code to its canonical HTTP status code.
func (e *DeskDaemonError) HTTPStatus() int {
	if e == nil {
		return http.StatusOK
	}
	switch e.Code {
	case DeskDaemonCodeBadRequest:
		return http.StatusBadRequest
	case DeskDaemonCodePayloadTooLarge:
		return http.StatusRequestEntityTooLarge
	case DeskDaemonCodeUnauthorized:
		return http.StatusUnauthorized
	case DeskDaemonCodeNotFound:
		return http.StatusNotFound
	case DeskDaemonCodeConflict, DeskDaemonCodeUnsettled:
		return http.StatusConflict
	case DeskDaemonCodeResetRequired:
		return http.StatusGone
	case DeskDaemonCodeStopping, DeskDaemonCodeUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// DeskInputRecord is the durable admission and reconciliation record for one
// client-submitted desk prompt (<state>/desk/daemon/inputs/<input_id>.json).
// Unsent drafts stay strictly on the client; the daemon persists only
// explicitly submitted inputs.
type DeskInputRecord struct {
	InputID       string              `json:"input_id"`
	ClientID      string              `json:"client_id,omitempty"`
	Text          string              `json:"text"`
	Attachments   []DeskAttachmentRef `json:"attachments,omitempty"`
	ReplyTo       *DeskReplyRef       `json:"reply_to,omitempty"`
	PayloadSHA256 string              `json:"payload_sha256"`
	// Mode "queue" held the input until the running turn settled;
	// "parallel" ran it in a lane of its own (desk_daemon_lanes.go); empty
	// lets it be steered into a running turn.
	Mode              string    `json:"mode,omitempty"`
	State             string    `json:"state"`
	Generation        string    `json:"generation,omitempty"`
	SessionID         string    `json:"session_id,omitempty"`
	SessionFile       string    `json:"session_file,omitempty"`
	RPCRequestID      string    `json:"rpc_request_id,omitempty"`
	TurnID            string    `json:"turn_id,omitempty"`
	SessionConfirmed  bool      `json:"session_confirmed,omitempty"`
	Error             string    `json:"error,omitempty"`
	ReconcileDecision string    `json:"reconcile_decision,omitempty"`
	ReconcileNote     string    `json:"reconcile_note,omitempty"`
	AdmittedAt        time.Time `json:"admitted_at"`
	SentAt            time.Time `json:"sent_at,omitzero"`
	AcceptedAt        time.Time `json:"accepted_at,omitzero"`
	CompletedAt       time.Time `json:"completed_at,omitzero"`
	UncertainAt       time.Time `json:"uncertain_at,omitzero"`
	ReconciledAt      time.Time `json:"reconciled_at,omitzero"`
	UpdatedAt         time.Time `json:"updated_at"`
	// Lane names the parallel lane a "parallel" input runs in.
	Lane string `json:"lane,omitempty"`
}

// DeskUIEvent is one strictly render-only record in ui-events.jsonl.
type DeskUIEvent struct {
	Seq          int64               `json:"seq"`
	StreamID     string              `json:"stream_id"`
	At           time.Time           `json:"at"`
	Kind         string              `json:"kind"`
	Generation   string              `json:"generation,omitempty"`
	SessionID    string              `json:"session_id,omitempty"`
	TurnID       string              `json:"turn_id,omitempty"`
	InputID      string              `json:"input_id,omitempty"`
	ClientID     string              `json:"client_id,omitempty"`
	InputState   string              `json:"input_state,omitempty"`
	PayloadHash  string              `json:"payload_sha256,omitempty"`
	Role         string              `json:"role,omitempty"`
	Text         string              `json:"text,omitempty"`
	Attachments  []DeskAttachmentRef `json:"attachments,omitempty"`
	ReplyTo      *DeskReplyRef       `json:"reply_to,omitempty"`
	Delta        string              `json:"delta,omitempty"`
	ToolCallID   string              `json:"tool_call_id,omitempty"`
	ToolName     string              `json:"tool_name,omitempty"`
	ToolSummary  string              `json:"tool_summary,omitempty"`
	Error        bool                `json:"error,omitempty"`
	Truncated    bool                `json:"truncated,omitempty"`
	WakeThrough  string              `json:"wake_through,omitempty"`
	Refs         []DeskHandoffRef    `json:"refs,omitempty"`
	RefsOverflow int                 `json:"refs_overflow,omitempty"`
	AckIDs       []string            `json:"ack_ids,omitempty"`
	OldSessionID string              `json:"old_session_id,omitempty"`
	NewSessionID string              `json:"new_session_id,omitempty"`
	Reason       string              `json:"reason,omitempty"`
	Notice       string              `json:"notice,omitempty"`
	Provider     string              `json:"provider,omitempty"`
	Model        string              `json:"model,omitempty"`
	// Lane names the parallel lane an event belongs to; empty is the main
	// lane.
	Lane string `json:"lane,omitempty"`
	// Attempt and MaxAttempts say which of pi's automatic retries a
	// turn_retry is waiting on; its Notice is the error being retried.
	Attempt     int `json:"attempt,omitempty"`
	MaxAttempts int `json:"max_attempts,omitempty"`
}

// FormatDeskUICursor encodes a (stream_id, seq) cursor for SSE Last-Event-ID
// and HTTP query parameters.
func FormatDeskUICursor(streamID string, seq int64) string {
	if streamID == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d", streamID, max(seq, 0))
}

// ParseDeskUICursor parses a "<stream_id>:<seq>" cursor.
func ParseDeskUICursor(raw string) (streamID string, seq int64, err error) {
	raw = strings.TrimSpace(raw)
	idx := strings.LastIndexByte(raw, ':')
	if idx <= 0 || idx == len(raw)-1 {
		return "", 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("invalid desk UI cursor %q (want <stream_id>:<seq>)", raw)}
	}
	id := raw[:idx]
	if !deskStreamIDRE.MatchString(id) {
		return "", 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("invalid desk stream_id %q", id)}
	}
	n, perr := strconv.ParseInt(raw[idx+1:], 10, 64)
	if perr != nil || n < 0 {
		return "", 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("invalid desk cursor sequence in %q", raw)}
	}
	return id, n, nil
}

func validDeskInputID(id string) error {
	if !deskInputIDRE.MatchString(id) {
		return &DeskDaemonError{
			Code:    DeskDaemonCodeBadRequest,
			Message: fmt.Sprintf("invalid input_id %q (must match [a-zA-Z0-9][a-zA-Z0-9._-]{0,79})", id),
		}
	}
	return nil
}

func validateDeskSubmitText(text string) error {
	if strings.TrimSpace(text) == "" {
		return &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "input text must not be empty"}
	}
	if len(text) > deskDaemonInputMaxBytes {
		return &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("input text exceeds %d bytes", deskDaemonInputMaxBytes)}
	}
	return nil
}

func validateDeskSubmitInput(text string, attachmentIDs []string) error {
	if len(attachmentIDs) > deskAttachmentMaxPerMessage {
		return &DeskDaemonError{
			Code:    DeskDaemonCodeBadRequest,
			Message: fmt.Sprintf("too many image attachments (%d; max %d per message)", len(attachmentIDs), deskAttachmentMaxPerMessage),
		}
	}
	if strings.TrimSpace(text) == "" && len(attachmentIDs) == 0 {
		return &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "input text or image attachment is required"}
	}
	if len(text) > deskDaemonInputMaxBytes {
		return &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("input text exceeds %d bytes", deskDaemonInputMaxBytes)}
	}
	return nil
}

// deskInputPayloadHash returns the canonical SHA-256 hex digest of a submitted
// input text payload.
func deskInputPayloadHash(text string) string {
	return sha256Hex([]byte(text))
}

// deskInputPayloadHashWithAttachments preserves the exact text-only SHA-256
// when no attachments are present, and folds canonical attachment IDs + blob
// digests into the payload digest whenever images are attached.
func deskInputPayloadHashWithAttachments(text string, attachments []DeskAttachmentRef) string {
	if len(attachments) == 0 {
		return deskInputPayloadHash(text)
	}
	var b strings.Builder
	b.WriteString("desk-input-v2\x00")
	b.WriteString(strconv.Itoa(len(text)))
	b.WriteByte(':')
	b.WriteString(text)
	for _, a := range attachments {
		b.WriteByte('\x00')
		b.WriteString(a.ID)
		b.WriteByte(':')
		b.WriteString(a.SHA256)
	}
	return sha256Hex([]byte(b.String()))
}

func loadDeskInput(id string) (DeskInputRecord, error) {
	var rec DeskInputRecord
	if err := validDeskInputID(id); err != nil {
		return rec, err
	}
	err := rpcLoad(deskDaemonInputPath(id), &rec)
	return rec, err
}

func saveDeskInput(rec DeskInputRecord) error {
	if err := validDeskInputID(rec.InputID); err != nil {
		return err
	}
	if err := rpcPrivateDir(deskDaemonDir()); err != nil {
		return err
	}
	if err := rpcPrivateDir(deskDaemonInputsDir()); err != nil {
		return err
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = time.Now().UTC()
	}
	return rpcSave(deskDaemonInputPath(rec.InputID), rec)
}

// listDeskInputs reads all durable input records sorted oldest-first by
// (AdmittedAt, InputID). Read-only: a missing directory yields an empty slice.
func listDeskInputs() ([]DeskInputRecord, error) {
	entries, err := os.ReadDir(deskDaemonInputsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return []DeskInputRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]DeskInputRecord, 0, len(entries))
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || validDeskInputID(id) != nil {
			continue
		}
		rec, err := loadDeskInput(id)
		if err != nil {
			return nil, fmt.Errorf("read desk input %s: %w", id, err)
		}
		if rec.InputID != id {
			return nil, fmt.Errorf("desk input identity mismatch for %s", id)
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].AdmittedAt.Equal(out[j].AdmittedAt) {
			return out[i].AdmittedAt.Before(out[j].AdmittedAt)
		}
		return out[i].InputID < out[j].InputID
	})
	return out, nil
}

// deskSessionHasInput checks whether sessionFile contains a persisted user
// message matching text (either exact or with a desk handoff header prepended).
// Used solely as diagnostic evidence on uncertain inputs; never triggers resend.
func deskSessionHasInput(sessionFile, text string) bool {
	if sessionFile == "" || text == "" {
		return false
	}
	f, err := os.Open(sessionFile)
	if err != nil {
		return false
	}
	defer f.Close()
	found := false
	forEachLine(f, deskDaemonRPCMaxRecord, func(line []byte) bool {
		var e struct {
			Type    string `json:"type"`
			Message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "message" || e.Message.Role != "user" {
			return true
		}
		for _, mt := range messageTexts(e.Message.Content) {
			if mt == text || ((strings.HasPrefix(mt, deskDaemonHandoffTag) || strings.HasPrefix(mt, deskDaemonCarryTag) || strings.HasPrefix(mt, deskDaemonLanesTag) || strings.HasPrefix(mt, deskSettledTag)) && strings.HasSuffix(mt, "\n\n"+text)) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

type deskUISubscriber struct {
	ch       chan DeskUIEvent
	overflow chan struct{}
	once     sync.Once
}

func (s *deskUISubscriber) markOverflow() {
	s.once.Do(func() { close(s.overflow) })
}

// deskUIStream owns the durable append-only ui-events.jsonl log and live
// in-process fan-out to subscribed clients.
type deskUIStream struct {
	mu       sync.Mutex
	path     string
	file     *os.File
	streamID string
	baseSeq  int64
	lastSeq  int64
	subs     map[*deskUISubscriber]struct{}
	closed   bool
}

func newDeskStreamID() string {
	return "dstream-" + rpcID()[:16]
}

// openDeskUIStream opens (or initializes) ui-events.jsonl with mode 0600,
// recovering stream_id, base_seq, and last_seq from existing complete lines.
// When no valid events remain on disk (including a 0-byte truncated or unlinked
// ui-events.jsonl), it always mints a fresh stream_id distinct from
// priorStreamID so reconnecting SSE clients never collide with reset sequence
// numbers.
func openDeskUIStream(path, priorStreamID string) (*deskUIStream, error) {
	if err := rpcPrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	events, validEnd, corruptCommitted, err := scanDeskUIEventsFileDetailed(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if fi, statErr := os.Stat(path); statErr == nil && validEnd < fi.Size() {
		// If a prior crash left a partial trailing non-newline record or
		// corrupt suffix, truncate back to the last valid newline and sync so
		// new appends stay valid JSONL.
		if truncErr := os.Truncate(path, validEnd); truncErr != nil {
			return nil, truncErr
		}
		tf, oerr := os.OpenFile(path, os.O_RDWR, 0o600)
		if oerr != nil {
			return nil, oerr
		}
		syncErr := tf.Sync()
		closeErr := tf.Close()
		if syncErr != nil {
			return nil, syncErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	priorStreamID = strings.TrimSpace(priorStreamID)
	var streamID string
	var baseSeq, lastSeq int64
	if len(events) > 0 {
		streamID = events[0].StreamID
		baseSeq = events[0].Seq
		lastSeq = events[len(events)-1].Seq
		if corruptCommitted {
			// Committed history after validEnd was lost; mint a fresh stream_id
			// and rewrite the surviving prefix so reconnecting SSE clients with
			// prior cursors receive 410 Gone (stream_id_mismatch) instead of
			// colliding with rolled-back sequence numbers.
			streamID = newDistinctDeskStreamID(streamID, priorStreamID)
			if err := rewriteDeskUIEventsAtomic(path, streamID, events); err != nil {
				return nil, err
			}
		}
	} else {
		baseSeq = 1
		lastSeq = 0
		// No surviving events on disk (fresh start, torn log, 0-byte truncation,
		// or unlinked ui-events.jsonl): always mint a fresh stream_id distinct
		// from priorStreamID so SSE clients holding cursors on the previous
		// stream receive 410 Gone (stream_id_mismatch) instead of silently
		// dropping seq 1..N events after restart.
		streamID = newDistinctDeskStreamID(priorStreamID)
	}
	if streamID == "" || !deskStreamIDRE.MatchString(streamID) {
		streamID = newDistinctDeskStreamID(priorStreamID)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &deskUIStream{
		path:     path,
		file:     f,
		streamID: streamID,
		baseSeq:  baseSeq,
		lastSeq:  lastSeq,
		subs:     map[*deskUISubscriber]struct{}{},
	}, nil
}

func newDistinctDeskStreamID(avoid ...string) string {
	for {
		next := newDeskStreamID()
		conflict := false
		for _, prev := range avoid {
			if prev != "" && next == prev {
				conflict = true
				break
			}
		}
		if !conflict {
			return next
		}
	}
}

func rewriteDeskUIEventsAtomic(path, streamID string, events []DeskUIEvent) error {
	var buf bytes.Buffer
	for _, ev := range events {
		ev.StreamID = streamID
		b, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".ui-events-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// scanDeskUIEventsFile reads all complete, valid JSONL DeskUIEvent records
// from path and reports the byte offset immediately after the last newline-
// terminated valid line. Strictly read-only.
func scanDeskUIEventsFile(path string) (events []DeskUIEvent, validBytes int64, err error) {
	events, validBytes, _, err = scanDeskUIEventsFileDetailed(path)
	return events, validBytes, err
}

func scanDeskUIEventsFileDetailed(path string) (events []DeskUIEvent, validBytes int64, corruptCommitted bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, false, err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64<<10)
	var offset int64
	for {
		line, rerr := br.ReadBytes('\n')
		if len(line) == 0 && errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return events, validBytes, corruptCommitted, rerr
		}
		if len(line) == 0 || line[len(line)-1] != '\n' {
			// Unterminated partial record at EOF; do not certify it.
			break
		}
		trimmed := bytes.TrimRight(line, "\r\n")
		var ev DeskUIEvent
		if json.Unmarshal(trimmed, &ev) != nil || ev.Seq <= 0 || ev.StreamID == "" || ev.Kind == "" {
			// Stop before malformed committed record.
			corruptCommitted = true
			break
		}
		if len(events) > 0 && (ev.StreamID != events[0].StreamID || ev.Seq != events[len(events)-1].Seq+1) {
			corruptCommitted = true
			break
		}
		events = append(events, ev)
		offset += int64(len(line))
		validBytes = offset
		if errors.Is(rerr, io.EOF) {
			break
		}
	}
	return events, validBytes, corruptCommitted, nil
}

// readDeskUIStreamOffline reads ui-events.jsonl read-only without creating any
// file or directory.
func readDeskUIStreamOffline(path, fallbackStreamID string) (events []DeskUIEvent, streamID string, baseSeq, lastSeq int64, err error) {
	events, _, err = scanDeskUIEventsFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return []DeskUIEvent{}, fallbackStreamID, 1, 0, nil
	}
	if err != nil {
		return nil, "", 0, 0, err
	}
	if len(events) > 0 {
		return events, events[0].StreamID, events[0].Seq, events[len(events)-1].Seq, nil
	}
	return []DeskUIEvent{}, fallbackStreamID, 1, 0, nil
}

func validateDeskUICursor(curStreamID string, baseSeq, lastSeq int64, reqStreamID string, afterSeq int64) (resetReason string, err error) {
	if afterSeq < 0 {
		return "", &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("after_seq %d must be non-negative", afterSeq)}
	}
	if reqStreamID != "" && !deskStreamIDRE.MatchString(reqStreamID) {
		return "", &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: fmt.Sprintf("invalid stream_id %q", reqStreamID)}
	}
	if reqStreamID != "" && reqStreamID != curStreamID {
		return "stream_id_mismatch", nil
	}
	if afterSeq > lastSeq {
		return "cursor_ahead_of_stream", nil
	}
	if baseSeq > 1 && afterSeq < baseSeq-1 {
		return "cursor_expired", nil
	}
	return "", nil
}

func (u *deskUIStream) Info() (streamID string, baseSeq, lastSeq int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.streamID, u.baseSeq, u.lastSeq
}

// Append assigns the next monotonic seq and stream_id, writes and fsyncs the
// record to ui-events.jsonl, and broadcasts to live subscribers.
func (u *deskUIStream) Append(ev DeskUIEvent) (DeskUIEvent, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed || u.file == nil {
		return DeskUIEvent{}, errors.New("desk UI event stream is closed")
	}
	if ev.Kind == "" {
		return DeskUIEvent{}, errors.New("desk UI event requires a kind")
	}
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	nextSeq := u.lastSeq + 1
	ev.Seq = nextSeq
	ev.StreamID = u.streamID
	b, err := json.Marshal(ev)
	if err != nil {
		return DeskUIEvent{}, err
	}
	b = append(b, '\n')
	if _, err := u.file.Write(b); err != nil {
		return DeskUIEvent{}, err
	}
	if err := u.file.Sync(); err != nil {
		return DeskUIEvent{}, err
	}
	if u.lastSeq == 0 {
		u.baseSeq = nextSeq
	}
	u.lastSeq = nextSeq
	for sub := range u.subs {
		select {
		case sub.ch <- ev:
		default:
			sub.markOverflow()
			delete(u.subs, sub)
		}
	}
	return ev, nil
}

// ReadAfter returns events with seq > afterSeq (up to limit) or an explicit
// resetReason when the cursor is mismatched/expired/ahead.
func (u *deskUIStream) ReadAfter(reqStreamID string, afterSeq int64, limit int) (events []DeskUIEvent, streamID string, baseSeq, lastSeq int64, resetReason string, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.readAfterLocked(reqStreamID, afterSeq, limit)
}

func (u *deskUIStream) readAfterLocked(reqStreamID string, afterSeq int64, limit int) (events []DeskUIEvent, streamID string, baseSeq, lastSeq int64, resetReason string, err error) {
	streamID, baseSeq, lastSeq = u.streamID, u.baseSeq, u.lastSeq
	resetReason, err = validateDeskUICursor(streamID, baseSeq, lastSeq, reqStreamID, afterSeq)
	if err != nil || resetReason != "" {
		return nil, streamID, baseSeq, lastSeq, resetReason, err
	}
	all, _, scanErr := scanDeskUIEventsFile(u.path)
	if scanErr != nil && !errors.Is(scanErr, fs.ErrNotExist) {
		return nil, streamID, baseSeq, lastSeq, "", scanErr
	}
	out := make([]DeskUIEvent, 0)
	for _, ev := range all {
		if ev.Seq <= afterSeq {
			continue
		}
		out = append(out, ev)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	if afterSeq < lastSeq {
		expectedCount := lastSeq - afterSeq
		if limit > 0 && int64(limit) < expectedCount {
			expectedCount = int64(limit)
		}
		if int64(len(out)) < expectedCount {
			return nil, streamID, baseSeq, lastSeq, "stream_gap", nil
		}
		wantSeq := afterSeq + 1
		for _, ev := range out {
			if ev.StreamID != streamID || ev.Seq != wantSeq {
				return nil, streamID, baseSeq, lastSeq, "stream_gap", nil
			}
			wantSeq++
		}
	}
	return out, streamID, baseSeq, lastSeq, "", nil
}

// ReadTail returns the newest limit events (in ascending seq order) for a
// snapshot.
func (u *deskUIStream) ReadTail(limit int) (events []DeskUIEvent, hasMoreBefore bool, streamID string, baseSeq, lastSeq int64, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	streamID, baseSeq, lastSeq = u.streamID, u.baseSeq, u.lastSeq
	all, _, scanErr := scanDeskUIEventsFile(u.path)
	if scanErr != nil && !errors.Is(scanErr, fs.ErrNotExist) {
		return nil, false, streamID, baseSeq, lastSeq, scanErr
	}
	if limit <= 0 {
		limit = deskDaemonEventDefaultLimit
	}
	if limit > deskDaemonEventMaxLimit {
		limit = deskDaemonEventMaxLimit
	}
	if len(all) > limit {
		hasMoreBefore = true
		all = all[len(all)-limit:]
	}
	if all == nil {
		all = []DeskUIEvent{}
	}
	return all, hasMoreBefore, streamID, baseSeq, lastSeq, nil
}

// All returns every committed event in seq order, for resolving a reply's
// reference to an earlier message.
func (u *deskUIStream) All() ([]DeskUIEvent, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	events, _, err := scanDeskUIEventsFile(u.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return events, nil
}

// Subscribe validates the cursor, registers a live subscriber, and reads any
// backlog after afterSeq atomically under u.mu so zero events are dropped in
// the handoff from backlog to live tail.
func (u *deskUIStream) Subscribe(reqStreamID string, afterSeq int64, maxSubs int) (backlog []DeskUIEvent, sub *deskUISubscriber, streamID string, baseSeq, lastSeq int64, resetReason string, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil, nil, u.streamID, u.baseSeq, u.lastSeq, "", &DeskDaemonError{Code: DeskDaemonCodeStopping, Message: "desk UI event stream is closed"}
	}
	backlog, streamID, baseSeq, lastSeq, resetReason, err = u.readAfterLocked(reqStreamID, afterSeq, 0)
	if err != nil || resetReason != "" {
		return nil, nil, streamID, baseSeq, lastSeq, resetReason, err
	}
	if maxSubs > 0 && len(u.subs) >= maxSubs {
		return nil, nil, streamID, baseSeq, lastSeq, "", &DeskDaemonError{Code: DeskDaemonCodeUnavailable, Message: "too many active desk UI stream subscribers"}
	}
	sub = &deskUISubscriber{
		ch:       make(chan DeskUIEvent, deskDaemonSubscriberBuf),
		overflow: make(chan struct{}),
	}
	u.subs[sub] = struct{}{}
	return backlog, sub, streamID, baseSeq, lastSeq, "", nil
}

func (u *deskUIStream) Unsubscribe(sub *deskUISubscriber) {
	if sub == nil {
		return
	}
	u.mu.Lock()
	delete(u.subs, sub)
	u.mu.Unlock()
}

func (u *deskUIStream) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil
	}
	u.closed = true
	for sub := range u.subs {
		delete(u.subs, sub)
	}
	if u.file != nil {
		err := u.file.Close()
		u.file = nil
		return err
	}
	return nil
}

const deskDaemonDeltaCarryBytes = 128

func deskDaemonSafeDelta(s string) (string, bool) {
	s = rpcViewRedact(s)
	if len(s) <= deskDaemonDeltaMaxBytes {
		return s, false
	}
	return strings.ToValidUTF8(s[:deskDaemonDeltaMaxBytes], ""), true
}

// deskDaemonSafeDeltaWithCarry redacts s while also checking a small sliding
// lookback window (*carry) so credentials split across consecutive streaming
// deltas are redacted instead of leaking across chunk boundaries.
func deskDaemonSafeDeltaWithCarry(carry *string, raw string) (string, bool) {
	safe, trunc := deskDaemonSafeDelta(raw)
	if carry == nil {
		return safe, trunc
	}
	prev := *carry
	combined := prev + raw
	if len(combined) > deskDaemonDeltaCarryBytes {
		*carry = strings.ToValidUTF8(combined[len(combined)-deskDaemonDeltaCarryBytes:], "")
	} else {
		*carry = combined
	}
	if prev == "" {
		return safe, trunc
	}
	redactedCombined := rpcViewRedact(combined)
	if redactedCombined != rpcViewRedact(prev)+rpcViewRedact(raw) && strings.Contains(redactedCombined, "[redacted]") {
		return "[redacted]", trunc
	}
	return safe, trunc
}
