package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Sequenced event log (<state>/events/log.jsonl) and confidential, scope-bound
// AEAD cursor primitives (cur1.*).
//
// Every protocol noun emits typed qmp/1 events through qmpEmit into
// <state>/events/log.jsonl under a cross-process flock + in-process RWMutex,
// assigning a strictly increasing global sequence number (seq >= 1) preserved
// across size rotations and ticker restarts.
//
// Reads take only a shared read lock (LOCK_SH on O_RDONLY when the lock file
// already exists) and never create files or directories on empty/read-only
// state trees.
//
// Confidential cur1.* cursors encrypt and authenticate cursor state with
// AES-256-GCM under a dedicated <state>/events/cursor.key strictly separate
// from <state>/tap/secret. Scoped reads omit raw global seq and foreign counts
// so hidden-scope activity never leaks via sequence gaps or totals.

const (
	eventLogVersion            = 1
	eventLogDefaultLimit       = 50
	eventLogMaxLimit           = 500
	eventLogScopedDefaultLimit = 50
	eventLogScopedMaxLimit     = 100
	eventLogDefaultWait        = 25 * time.Second
	eventLogMaxHTTPWait        = 25 * time.Second
	eventLogMaxWait            = 10 * time.Minute
	eventLogWaitPollInterval   = 15 * time.Millisecond

	cursorPrefix          = "cur1."
	cursorAAD             = "cur1"
	cursorKeyBytes        = 32
	cursorNonceBytes      = 12
	cursorMaxTTL          = 10 * time.Minute
	cursorDefaultTTL      = 10 * time.Minute
	cursorStreamEvents    = "events"
	cursorStreamRuns      = "runs"
	cursorStreamDecisions = "decisions"
)

// Tunable rotation thresholds; tests lower these to exercise multi-segment
// rotation and retention eviction deterministically.
var (
	eventLogMaxFileBytes int64 = 4 << 20 // 4 MiB per segment
	eventLogMaxArchives  int   = 4       // retain up to 4 rotated segments + active log.jsonl
)

var (
	eventLogSegRE      = regexp.MustCompile(`^seg-([0-9]{20})-([0-9]{20})\.jsonl$`)
	eventLogKindFilter = regexp.MustCompile(`^[a-z][a-z0-9_]*\.(?:[a-z][a-z0-9_]*|\*)$`)
	eventLogAudienceRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	stageECursorRE     = regexp.MustCompile(`^cur1\.[A-Za-z0-9_-]+$`)
)

func eventsDir() string          { return filepath.Join(stateDir(), "events") }
func eventLogPath() string       { return filepath.Join(eventsDir(), "log.jsonl") }
func eventLogMetaPath() string   { return filepath.Join(eventsDir(), "meta.json") }
func eventLogLockPath() string   { return filepath.Join(eventsDir(), "lock") }
func eventCursorKeyPath() string { return filepath.Join(eventsDir(), "cursor.key") }

// eventLogMeta is stored atomically in <state>/events/meta.json.
type eventLogMeta struct {
	V               int    `json:"v"`
	Lineage         string `json:"lineage"`
	Epoch           string `json:"epoch"`
	LatestSeq       int64  `json:"latest_seq"`
	FloorSeq        int64  `json:"floor_seq"`
	ActiveFirstSeq  int64  `json:"active_first_seq,omitempty"`
	ActiveSize      int64  `json:"active_size,omitempty"`
	NotifyCount     uint64 `json:"notify_count,omitempty"`
	NotifySyncedSeq int64  `json:"notify_synced_seq,omitempty"`
}

// ---------------------------------------------------------------------------
// Locking and wake broadcast

var eventLogLocks sync.Map // eventsDir() -> *sync.RWMutex

func eventLogRW(dir string) *sync.RWMutex {
	m, _ := eventLogLocks.LoadOrStore(dir, &sync.RWMutex{})
	return m.(*sync.RWMutex)
}

func withEventLogWriteLock(fn func() error) error {
	dir := eventsDir()
	rw := eventLogRW(dir)
	rw.Lock()
	defer rw.Unlock()
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	lf, err := os.OpenFile(eventLogLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// withEventLogReadLock acquires an in-process RLock and, when the lock file
// already exists on disk, a shared flock on an O_RDONLY descriptor. It never
// creates any directory or file, so reads stay strictly inert on empty or
// read-only state trees.
func withEventLogReadLock(fn func() error) error {
	dir := eventsDir()
	rw := eventLogRW(dir)
	rw.RLock()
	defer rw.RUnlock()
	lf, err := os.Open(eventLogLockPath())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fn()
		}
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_SH); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	return fn()
}

var (
	eventLogWakeMu    sync.Mutex
	eventLogWakeChans = map[string]chan struct{}{}
)

func eventLogWakeChan(dir string) <-chan struct{} {
	eventLogWakeMu.Lock()
	defer eventLogWakeMu.Unlock()
	ch, ok := eventLogWakeChans[dir]
	if !ok {
		ch = make(chan struct{})
		eventLogWakeChans[dir] = ch
	}
	return ch
}

// eventLogWakeChanFor returns a wakeup channel backed by PostgreSQL LISTEN
// qm_events when Postgres is active, falling back to the in-process wake map
// under legacy or when LISTEN cannot be opened.
func eventLogWakeChanFor(ctx context.Context, dir string) <-chan struct{} {
	if ctx == nil {
		ctx = context.Background()
	}
	if rt, ok, err := openRuntimePG(ctx); err == nil && ok {
		if ln, lerr := rt.events.Listener(); lerr == nil {
			ch, _ := ln.Subscribe(ctx)
			return ch
		}
	}
	return eventLogWakeChan(dir)
}

func eventLogBroadcastWake(dir string) {
	eventLogWakeMu.Lock()
	if ch, ok := eventLogWakeChans[dir]; ok {
		close(ch)
		delete(eventLogWakeChans, dir)
	}
	eventLogWakeMu.Unlock()
}

// ---------------------------------------------------------------------------
// Event sink & sanitization

// eventLogSink is the default qmpEventSink: every emitted protocol event is
// sanitized and persisted to <state>/events/log.jsonl with a global seq, and
// also mirrored to the journal when journal is non-nil.
type eventLogSink struct {
	journal qmpEventSink
}

func (s eventLogSink) Emit(e qmpEvent) error {
	_, logErr := eventLogAppend(e)
	var journalErr error
	if s.journal != nil {
		journalErr = s.journal.Emit(e)
	}
	return errors.Join(logErr, journalErr)
}

func sanitizeEventLogEvent(e qmpEvent) qmpEvent {
	e.Text = sanitizeDesktopText(e.Text)
	e.Subject = qmpSubject{
		Task:     sanitizeDesktopText(e.Subject.Task),
		Run:      sanitizeDesktopText(e.Subject.Run),
		Decision: sanitizeDesktopText(e.Subject.Decision),
		Message:  sanitizeDesktopText(e.Subject.Message),
		Signal:   sanitizeDesktopText(e.Subject.Signal),
		Lease:    sanitizeDesktopText(e.Subject.Lease),
	}
	if len(e.Audience) > 0 {
		cleanAud := make([]string, 0, len(e.Audience))
		for _, a := range e.Audience {
			a = strings.TrimSpace(a)
			if a != "" && eventLogAudienceRE.MatchString(a) && !slices.Contains(cleanAud, a) {
				cleanAud = append(cleanAud, a)
			}
		}
		e.Audience = cleanAud
	}
	if len(e.Data) > 0 {
		e.Data = sanitizeEventData(e.Kind, e.Data)
	}
	return e
}

func sanitizeNotifyAt(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if _, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return s
	}
	return sanitizeDesktopLine(s, 64)
}

func sanitizeEventData(kind string, raw json.RawMessage) json.RawMessage {
	if strings.HasPrefix(kind, "notify.") {
		var env NotifyEnvelope
		if err := json.Unmarshal(raw, &env); err == nil && strings.TrimSpace(env.Event) != "" {
			clean := sanitizeNotifyEnvelope(env)
			clean.At = sanitizeNotifyAt(clean.At)
			if b, merr := marshalNoEscape(clean); merr == nil {
				return b
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	sanitized := sanitizeJSONValue("", v)
	b, err := marshalNoEscape(sanitized)
	if err != nil {
		return nil
	}
	return b
}

func sanitizeJSONValue(key string, v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			ck := sanitizeDesktopText(k)
			if ck == "" {
				continue
			}
			out[ck] = sanitizeJSONValue(ck, val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = sanitizeJSONValue(key, val)
		}
		return out
	case string:
		if key == "inbox_url" || key == "review_url" {
			return validateSafeInboxURL(x)
		}
		// Preserve valid RFC3339 timestamps verbatim (cannot hold URLs or secrets).
		if _, err := time.Parse(time.RFC3339Nano, x); err == nil {
			return x
		}
		return sanitizeDesktopText(x)
	default:
		return v
	}
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// isDeviceNotifyEvent reports whether e is a device-audience notification event
// for one of the existing notify feed kinds.
func isDeviceNotifyEvent(e qmpEvent) bool {
	if !slices.Contains(e.Audience, "device") {
		return false
	}
	kind, ok := strings.CutPrefix(e.Kind, "notify.")
	return ok && isNotifyFeedEvent(kind)
}

// ---------------------------------------------------------------------------
// Metadata, rotation, append & snapshot reads

func mintHexTag(prefix string, nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(b), nil
}

func readEventLogMeta() (eventLogMeta, bool, error) {
	b, err := os.ReadFile(eventLogMetaPath())
	if errors.Is(err, fs.ErrNotExist) {
		return eventLogMeta{}, false, nil
	}
	if err != nil {
		return eventLogMeta{}, false, err
	}
	var m eventLogMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return eventLogMeta{}, false, fmt.Errorf("event log meta corrupt: %w", err)
	}
	if m.V != eventLogVersion {
		return eventLogMeta{}, false, fmt.Errorf("unsupported event log meta version %d", m.V)
	}
	return m, true, nil
}

func writeEventLogMeta(m eventLogMeta) error {
	m.V = eventLogVersion
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(eventLogMetaPath(), append(b, '\n'))
}

type eventLogSegment struct {
	Name     string
	Path     string
	FirstSeq int64
	LastSeq  int64
}

func listEventLogSegments(dir string) ([]eventLogSegment, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var segs []eventLogSegment
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := eventLogSegRE.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		first, err1 := strconv.ParseInt(m[1], 10, 64)
		last, err2 := strconv.ParseInt(m[2], 10, 64)
		if err1 != nil || err2 != nil || first <= 0 || last < first {
			continue
		}
		segs = append(segs, eventLogSegment{
			Name:     e.Name(),
			Path:     filepath.Join(dir, e.Name()),
			FirstSeq: first,
			LastSeq:  last,
		})
	}
	sort.Slice(segs, func(i, j int) bool {
		if segs[i].FirstSeq != segs[j].FirstSeq {
			return segs[i].FirstSeq < segs[j].FirstSeq
		}
		return segs[i].LastSeq < segs[j].LastSeq
	})
	return segs, nil
}

// readEventLogFile reads every complete, valid JSONL qmpEvent line from path.
// Incomplete trailing lines lacking a terminating newline (e.g. mid-crash) are
// skipped cleanly so readers never fail on a torn final write.
func readEventLogFile(path string, minSeq int64) ([]qmpEvent, int64, int64, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, 0, nil
	}
	if err != nil {
		return nil, 0, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, 0, err
	}
	if fi.Size() == 0 {
		return nil, 0, 0, nil
	}
	scan := bufio.NewScanner(io.LimitReader(f, fi.Size()))
	scan.Buffer(make([]byte, 4096), 4<<20)
	scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i + 1, data[:i], nil
		}
		// Require a terminating newline; ignore torn trailing fragments.
		return 0, nil, nil
	})
	var (
		out      []qmpEvent
		firstSeq int64
		lastSeq  int64
	)
	for scan.Scan() {
		line := bytes.TrimSpace(scan.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev qmpEvent
		if err := json.Unmarshal(line, &ev); err != nil || ev.Seq <= 0 || ev.Kind == "" {
			continue
		}
		if firstSeq == 0 || ev.Seq < firstSeq {
			firstSeq = ev.Seq
		}
		if ev.Seq > lastSeq {
			lastSeq = ev.Seq
		}
		if ev.Seq > minSeq {
			out = append(out, ev)
		}
	}
	if err := scan.Err(); err != nil {
		return out, firstSeq, lastSeq, err
	}
	return out, firstSeq, lastSeq, nil
}

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func prepareEventLogEvent(e qmpEvent) (qmpEvent, error) {
	if !qmpEventKindRE.MatchString(e.Kind) {
		return e, fmt.Errorf("eventlog: invalid event kind %q", e.Kind)
	}
	e = sanitizeEventLogEvent(e)
	e.V = qmpVersion
	if e.ID == "" {
		id, err := qmpNewID(qmpIDEvent)
		if err != nil {
			return e, err
		}
		e.ID = id
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	e.At = e.At.UTC()
	return e, nil
}

// eventLogAppend sanitizes, stamps, assigns the next strictly increasing global
// seq under lock (rotating when active log.jsonl reaches eventLogMaxFileBytes),
// and appends e to <state>/events/log.jsonl.
func eventLogAppend(e qmpEvent) (qmpEvent, error) {
	e, err := prepareEventLogEvent(e)
	if err != nil {
		return e, err
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return e, err
	} else if ok {
		sev := toStoreProtocolEvent(e)
		w, aerr := rt.events.Append(context.Background(), sev)
		if aerr != nil {
			return e, qmpErrFromStore(aerr)
		}
		out := fromStoreProtocolEvent(w)
		eventLogBroadcastWake(eventsDir())
		return out, nil
	}
	var written qmpEvent
	err = withEventLogWriteLock(func() error {
		var err error
		written, err = eventLogAppendLocked(e)
		return err
	})
	if err == nil {
		eventLogBroadcastWake(eventsDir())
	}
	return written, err
}

func toStoreProtocolEvent(e qmpEvent) store.ProtocolEvent {
	return store.ProtocolEvent{
		V:        e.V,
		Seq:      e.Seq,
		ID:       e.ID,
		Kind:     e.Kind,
		At:       e.At,
		Audience: slices.Clone(e.Audience),
		Subject: store.EventSubject{
			Task:     e.Subject.Task,
			Run:      e.Subject.Run,
			Decision: e.Subject.Decision,
			Message:  e.Subject.Message,
			Signal:   e.Subject.Signal,
			Lease:    e.Subject.Lease,
		},
		Data: slices.Clone(e.Data),
		Text: e.Text,
	}
}

func fromStoreProtocolEvent(e store.ProtocolEvent) qmpEvent {
	return qmpEvent{
		V:        e.V,
		Seq:      e.Seq,
		ID:       e.ID,
		Kind:     e.Kind,
		At:       e.At,
		Audience: slices.Clone(e.Audience),
		Subject: qmpSubject{
			Task:     e.Subject.Task,
			Run:      e.Subject.Run,
			Decision: e.Subject.Decision,
			Message:  e.Subject.Message,
			Signal:   e.Subject.Signal,
			Lease:    e.Subject.Lease,
		},
		Data: slices.Clone(e.Data),
		Text: e.Text,
	}
}

func toStoreEventPollRequest(req EventPollRequest) store.EventPollRequest {
	return store.EventPollRequest{
		Since: req.Since,
		Limit: req.Limit,
		Filter: store.EventFilter{
			Kinds:     slices.Clone(req.Filter.Kinds),
			Audiences: slices.Clone(req.Filter.Audiences),
			Task:      req.Filter.Task,
		},
	}
}

func fromStoreEventPollResponse(r store.EventPollResponse) EventPollResponse {
	evs := make([]qmpEvent, len(r.Events))
	for i, ev := range r.Events {
		evs[i] = fromStoreProtocolEvent(ev)
	}
	return EventPollResponse{
		V:         r.V,
		Events:    evs,
		NextSince: r.NextSince,
		LatestSeq: r.LatestSeq,
		HasMore:   r.HasMore,
		Truncated: r.Truncated,
		TimedOut:  r.TimedOut,
	}
}

func toStoreScopedPollRequest(req ScopedEventPollRequest) store.ScopedEventPollRequest {
	return store.ScopedEventPollRequest{
		Scope: store.CursorScope{
			PrincipalID:   req.Scope.PrincipalID,
			RevocationGen: req.Scope.RevocationGen,
			Audience:      req.Scope.Audience,
			Task:          req.Scope.Task,
			Projection:    req.Scope.Projection,
			StreamKind:    req.Scope.StreamKind,
			Sort:          req.Scope.Sort,
			FilterHash:    req.Scope.FilterHash,
		},
		Filter: store.EventFilter{
			Kinds:     slices.Clone(req.Filter.Kinds),
			Audiences: slices.Clone(req.Filter.Audiences),
			Task:      req.Filter.Task,
		},
		Cursor:         req.Cursor,
		Limit:          req.Limit,
		FromLatest:     req.FromLatest,
		TTL:            req.TTL,
		GrantExpiresAt: req.GrantExpiresAt,
		Now:            req.Now,
		NowFn:          req.NowFn,
		Key:            req.Key,
		ReadOnly:       req.ReadOnly,
	}
}

func fromStoreScopedPage(p store.ScopedEventPage) ScopedEventPage {
	evs := make([]ScopedEvent, len(p.Events))
	for i, se := range p.Events {
		evs[i] = ScopedEvent{
			V:        se.V,
			ID:       se.ID,
			Kind:     se.Kind,
			At:       se.At,
			Audience: slices.Clone(se.Audience),
			Subject: qmpSubject{
				Task:     se.Subject.Task,
				Run:      se.Subject.Run,
				Decision: se.Subject.Decision,
				Message:  se.Subject.Message,
				Signal:   se.Subject.Signal,
				Lease:    se.Subject.Lease,
			},
			Data: slices.Clone(se.Data),
			Text: se.Text,
			seq:  se.Seq(),
		}
	}
	return ScopedEventPage{
		V:          p.V,
		Events:     evs,
		NextCursor: p.NextCursor,
		HasMore:    p.HasMore,
		TimedOut:   p.TimedOut,
		AsOf:       p.AsOf,
	}
}

func eventLogAppendLocked(e qmpEvent) (qmpEvent, error) {
	dir := eventsDir()
	meta, hasMeta, err := readEventLogMeta()
	if err != nil {
		return e, err
	}
	if !hasMeta {
		lin, err := mintHexTag("lin", 8)
		if err != nil {
			return e, err
		}
		ep, err := mintHexTag("ep", 8)
		if err != nil {
			return e, err
		}
		meta = eventLogMeta{V: eventLogVersion, Lineage: lin, Epoch: ep}
	}
	if meta.Lineage == "" {
		lin, err := mintHexTag("lin", 8)
		if err != nil {
			return e, err
		}
		meta.Lineage = lin
	}
	if meta.Epoch == "" {
		ep, err := mintHexTag("ep", 8)
		if err != nil {
			return e, err
		}
		meta.Epoch = ep
	}

	// Ensure the dedicated cursor key exists alongside the event log so
	// subsequent read-only scoped queries can encrypt/decrypt without writes.
	if _, err := loadOrCreateEventCursorKeyLocked(); err != nil {
		return e, err
	}

	// Recover latest_seq / floor_seq / notify_count from disk in case a prior
	// writer crashed between log.jsonl fsync/rotation and meta.json rename.
	// In steady state (meta matches active log.jsonl size and segments), this
	// stays O(1) without re-scanning active log.jsonl.
	segs, err := listEventLogSegments(dir)
	if err != nil {
		return e, err
	}
	segAhead := false
	for _, s := range segs {
		if s.LastSeq > meta.LatestSeq {
			segAhead = true
			segEvs, _, _, serr := readEventLogFile(s.Path, meta.LatestSeq)
			if serr != nil {
				return e, serr
			}
			for _, ev := range segEvs {
				if isDeviceNotifyEvent(ev) {
					meta.NotifyCount++
				}
			}
			meta.LatestSeq = s.LastSeq
		}
	}
	logPath := eventLogPath()
	fi, statErr := os.Stat(logPath)
	var activeFirst, activeLast int64
	if hasMeta && !segAhead && statErr == nil && fi.Size() == meta.ActiveSize &&
		meta.ActiveFirstSeq > 0 && meta.LatestSeq >= meta.ActiveFirstSeq {
		activeFirst = meta.ActiveFirstSeq
		activeLast = meta.LatestSeq
	} else {
		var activeEvents []qmpEvent
		activeEvents, activeFirst, activeLast, err = readEventLogFile(logPath, meta.LatestSeq)
		if err != nil {
			return e, err
		}
		if activeLast > meta.LatestSeq {
			for _, ev := range activeEvents {
				if isDeviceNotifyEvent(ev) {
					meta.NotifyCount++
				}
			}
			meta.LatestSeq = activeLast
		}
	}

	// Rotate active log.jsonl when it has reached or exceeded eventLogMaxFileBytes.
	if statErr == nil && fi.Size() >= eventLogMaxFileBytes && activeFirst > 0 && activeLast >= activeFirst {
		archName := fmt.Sprintf("seg-%020d-%020d.jsonl", activeFirst, activeLast)
		archPath := filepath.Join(dir, archName)
		if err := os.Rename(logPath, archPath); err != nil {
			return e, err
		}
		syncDir(dir)
		segs = append(segs, eventLogSegment{Name: archName, Path: archPath, FirstSeq: activeFirst, LastSeq: activeLast})
		sort.Slice(segs, func(i, j int) bool { return segs[i].FirstSeq < segs[j].FirstSeq })
		maxArch := max(eventLogMaxArchives, 0)
		for len(segs) > maxArch {
			oldest := segs[0]
			if err := os.Remove(oldest.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return e, err
			}
			segs = segs[1:]
		}
		syncDir(dir)
		activeFirst = 0
	}

	nextSeq := meta.LatestSeq + 1
	e.Seq = nextSeq

	line, err := marshalNoEscape(e)
	if err != nil {
		return e, err
	}
	line = append(line, '\n')

	f, err := os.OpenFile(logPath, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return e, err
	}
	if sfi, serr := f.Stat(); serr == nil && sfi.Size() > 0 {
		var last [1]byte
		if _, rerr := f.ReadAt(last[:], sfi.Size()-1); rerr == nil && last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	_, werr := f.Write(line)
	if werr == nil {
		werr = f.Sync()
	}
	var newActiveSize int64
	if werr == nil {
		if afi, serr := f.Stat(); serr == nil {
			newActiveSize = afi.Size()
		}
	}
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		return e, err
	}

	meta.LatestSeq = nextSeq
	if activeFirst > 0 {
		meta.ActiveFirstSeq = activeFirst
	} else {
		meta.ActiveFirstSeq = nextSeq
	}
	meta.ActiveSize = newActiveSize
	if len(segs) > 0 {
		meta.FloorSeq = segs[0].FirstSeq
	} else {
		meta.FloorSeq = meta.ActiveFirstSeq
	}
	if isDeviceNotifyEvent(e) {
		meta.NotifyCount++
	}
	if err := writeEventLogMeta(meta); err != nil {
		return e, err
	}
	return e, nil
}

// eventLogSnapshot is a consistent read-only view of retained events after minSeq.
type eventLogSnapshot struct {
	Meta      eventLogMeta
	HasMeta   bool
	LatestSeq int64
	FloorSeq  int64
	Events    []qmpEvent
}

// readEventLogBounds returns the log's metadata, floor_seq, and latest_seq
// without reading archived event segments. Strictly read-only.
func readEventLogBounds() (eventLogSnapshot, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return eventLogSnapshot{}, err
	} else if ok {
		b, berr := rt.events.Bounds(context.Background())
		if berr != nil {
			return eventLogSnapshot{}, berr
		}
		return eventLogSnapshot{
			Meta: eventLogMeta{
				V:           eventLogVersion,
				Lineage:     b.Lineage,
				Epoch:       b.Epoch,
				LatestSeq:   b.HighWater,
				FloorSeq:    b.FloorSeq,
				NotifyCount: b.NotifyCount,
			},
			HasMeta:   b.Lineage != "",
			LatestSeq: b.HighWater,
			FloorSeq:  b.FloorSeq,
		}, nil
	}
	var snap eventLogSnapshot
	err := withEventLogReadLock(func() error {
		dir := eventsDir()
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		meta, hasMeta, err := readEventLogMeta()
		if err != nil {
			return err
		}
		snap.Meta = meta
		snap.HasMeta = hasMeta
		snap.LatestSeq = meta.LatestSeq

		segs, err := listEventLogSegments(dir)
		if err != nil {
			return err
		}
		var floorSeq int64
		var maxSegLast int64
		if len(segs) > 0 {
			floorSeq = segs[0].FirstSeq
			maxSegLast = segs[len(segs)-1].LastSeq
			if maxSegLast > snap.LatestSeq {
				snap.LatestSeq = maxSegLast
			}
		}
		fi, statErr := os.Stat(eventLogPath())
		var activeFirst, activeLast int64
		if hasMeta && maxSegLast <= meta.LatestSeq && statErr == nil &&
			fi.Size() == meta.ActiveSize && meta.ActiveFirstSeq > 0 && meta.LatestSeq >= meta.ActiveFirstSeq {
			activeFirst = meta.ActiveFirstSeq
			activeLast = meta.LatestSeq
		} else {
			_, activeFirst, activeLast, err = readEventLogFile(eventLogPath(), snap.LatestSeq)
			if err != nil {
				return err
			}
		}
		if floorSeq == 0 && activeFirst > 0 {
			floorSeq = activeFirst
		}
		if activeLast > snap.LatestSeq {
			snap.LatestSeq = activeLast
		}
		if floorSeq > 0 {
			snap.FloorSeq = floorSeq
		} else if meta.FloorSeq > 0 {
			snap.FloorSeq = meta.FloorSeq
		} else if snap.LatestSeq > 0 {
			snap.FloorSeq = snap.LatestSeq + 1
		}
		return nil
	})
	return snap, err
}

func readEventLogSnapshot(minSeq int64) (eventLogSnapshot, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return eventLogSnapshot{}, err
	} else if ok {
		return rt.readEventSnapshot(context.Background(), minSeq)
	}
	var snap eventLogSnapshot
	err := withEventLogReadLock(func() error {
		var rerr error
		snap, rerr = readEventLogSnapshotLocked(minSeq)
		return rerr
	})
	return snap, err
}

// readEventLogSnapshotMatching reads the log's bounds and the retained events
// with Seq > minSeq that match f and, with workerSafe, that a worker's
// stream may carry. On the Postgres store the narrowing happens in SQL, so a
// reader that keeps a few kinds does not fetch the whole log; the events are
// the ones readEventLogSnapshot followed by the same filter returns. A limit
// above zero keeps only the first limit of them, for a reader that pages.
func readEventLogSnapshotMatching(minSeq int64, f EventFilter, workerSafe bool, limit int) (eventLogSnapshot, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return eventLogSnapshot{}, err
	} else if ok {
		return rt.readEventSnapshotMatching(context.Background(), minSeq, f, workerSafe, limit)
	}
	snap, err := readEventLogSnapshot(minSeq)
	if err != nil {
		return eventLogSnapshot{}, err
	}
	snap.Events = slices.DeleteFunc(snap.Events, func(ev qmpEvent) bool {
		return !f.matches(ev) || (workerSafe && !isWorkerSafeEvent(ev))
	})
	if limit > 0 && len(snap.Events) > limit {
		snap.Events = snap.Events[:limit]
	}
	return snap, nil
}

// readEventLogSnapshotLocked reads retained events with Seq > minSeq. Callers
// must hold either withEventLogReadLock or withEventLogWriteLock.
func readEventLogSnapshotLocked(minSeq int64) (eventLogSnapshot, error) {
	var snap eventLogSnapshot
	dir := eventsDir()
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return snap, nil
	} else if err != nil {
		return snap, err
	}
	meta, hasMeta, err := readEventLogMeta()
	if err != nil {
		return snap, err
	}
	metaLatest := meta.LatestSeq
	snap.Meta = meta
	snap.HasMeta = hasMeta
	snap.LatestSeq = metaLatest

	segs, err := listEventLogSegments(dir)
	if err != nil {
		return snap, err
	}
	var floorSeq int64
	if len(segs) > 0 {
		floorSeq = segs[0].FirstSeq
	}
	seen := map[int64]bool{}
	for _, s := range segs {
		if s.LastSeq > snap.LatestSeq {
			snap.LatestSeq = s.LastSeq
		}
		if minSeq > 0 && s.LastSeq <= minSeq {
			continue
		}
		evs, _, _, err := readEventLogFile(s.Path, minSeq)
		if err != nil {
			return snap, err
		}
		for _, ev := range evs {
			if !seen[ev.Seq] {
				seen[ev.Seq] = true
				snap.Events = append(snap.Events, ev)
			}
		}
	}
	activeEvs, activeFirst, activeLast, err := readEventLogFile(eventLogPath(), minSeq)
	if err != nil {
		return snap, err
	}
	if floorSeq == 0 && activeFirst > 0 {
		floorSeq = activeFirst
	}
	if activeLast > snap.LatestSeq {
		snap.LatestSeq = activeLast
	}
	for _, ev := range activeEvs {
		if !seen[ev.Seq] {
			seen[ev.Seq] = true
			snap.Events = append(snap.Events, ev)
		}
	}
	sort.Slice(snap.Events, func(i, j int) bool {
		return snap.Events[i].Seq < snap.Events[j].Seq
	})
	// Recover Meta.NotifyCount for device notify events persisted past a stale
	// meta.json after an interrupted write.
	if snap.LatestSeq > metaLatest && minSeq <= metaLatest {
		for _, ev := range snap.Events {
			if ev.Seq > metaLatest && isDeviceNotifyEvent(ev) {
				snap.Meta.NotifyCount++
			}
		}
	}
	if floorSeq > 0 {
		snap.FloorSeq = floorSeq
	} else if meta.FloorSeq > 0 {
		snap.FloorSeq = meta.FloorSeq
	} else if snap.LatestSeq > 0 {
		snap.FloorSeq = snap.LatestSeq + 1
	}
	return snap, nil
}

// ---------------------------------------------------------------------------
// Filtering & local CLI poll/wait

// EventFilter filters events by kind, audience, and/or subject task.
type EventFilter struct {
	Kinds     []string
	Audiences []string
	Task      string
}

func validateEventFilter(f EventFilter) (EventFilter, error) {
	var out EventFilter
	out.Task = strings.TrimSpace(f.Task)
	if out.Task != "" && !taskName.MatchString(out.Task) {
		return EventFilter{}, qmpErr(qmpInvalidRequest, map[string]any{"field": taskKey},
			"task %q is not a valid task id", out.Task)
	}
	for _, k := range f.Kinds {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if !eventLogKindFilter.MatchString(k) {
			return EventFilter{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "kinds"},
				"kind %q is not a valid event kind (noun.action or noun.*)", k)
		}
		// The log holds kinds from both sides of the rename (issue 434,
		// B2), so a filter naming either spelling matches both. The SQL
		// narrowing and the Go matcher both read this list, which is what
		// keeps them agreeing.
		for _, spelling := range wireValueSpellings(k) {
			if !slices.Contains(out.Kinds, spelling) {
				out.Kinds = append(out.Kinds, spelling)
			}
		}
	}
	slices.Sort(out.Kinds)
	for _, a := range f.Audiences {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if !eventLogAudienceRE.MatchString(a) {
			return EventFilter{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "audience"},
				"audience %q is not a valid audience name", a)
		}
		if !slices.Contains(out.Audiences, a) {
			out.Audiences = append(out.Audiences, a)
		}
	}
	slices.Sort(out.Audiences)
	return out, nil
}

func (f EventFilter) matches(e qmpEvent) bool {
	if f.Task != "" && e.Subject.Task != f.Task {
		return false
	}
	if len(f.Kinds) > 0 {
		matched := false
		for _, k := range f.Kinds {
			if prefix, ok := strings.CutSuffix(k, ".*"); ok {
				if strings.HasPrefix(e.Kind, prefix+".") {
					matched = true
					break
				}
			} else if e.Kind == k {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(f.Audiences) > 0 {
		matched := false
		for _, want := range f.Audiences {
			if slices.Contains(e.Audience, want) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// filterHash produces a stable canonical SHA-256 hex digest of f for binding
// into confidential cur1.* cursors.
func (f EventFilter) filterHash() string {
	norm := struct {
		Audiences []string `json:"audiences"`
		Task      string   `json:"bead"` // compat: phase B (#434)
		Kinds     []string `json:"kinds"`
	}{
		Audiences: f.Audiences,
		Task:      f.Task,
		Kinds:     f.Kinds,
	}
	if norm.Audiences == nil {
		norm.Audiences = []string{}
	}
	if norm.Kinds == nil {
		norm.Kinds = []string{}
	}
	b, _ := json.Marshal(norm)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// EventPollRequest configures an un-scoped local poll (`events poll --since`).
type EventPollRequest struct {
	Since  int64
	Limit  int
	Filter EventFilter
}

// EventPollResponse is the qmp/1 wire payload of `events poll --since --json`.
type EventPollResponse struct {
	V         int        `json:"v"`
	Events    []qmpEvent `json:"events"`
	NextSince int64      `json:"next_since"`
	LatestSeq int64      `json:"latest_seq"`
	HasMore   bool       `json:"has_more"`
	Truncated bool       `json:"truncated"`
	TimedOut  bool       `json:"timed_out,omitempty"`
}

func pollEventLog(req EventPollRequest) (EventPollResponse, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return EventPollResponse{}, qmpErr(qmpUnavailable, nil, "could not read event log: %v", err)
	} else if ok {
		resp, perr := rt.events.Poll(context.Background(), toStoreEventPollRequest(req))
		if perr != nil {
			return EventPollResponse{}, qmpErrFromStore(perr)
		}
		return fromStoreEventPollResponse(resp), nil
	}
	if req.Since < 0 {
		return EventPollResponse{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "since"},
			"--since must be a non-negative integer")
	}
	limit := req.Limit
	if limit == 0 {
		limit = eventLogDefaultLimit
	}
	if limit < 1 || limit > eventLogMaxLimit {
		return EventPollResponse{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "limit", "max": eventLogMaxLimit},
			"--limit %d: want 1 to %d", limit, eventLogMaxLimit)
	}
	filter, err := validateEventFilter(req.Filter)
	if err != nil {
		return EventPollResponse{}, err
	}
	snap, err := readEventLogSnapshot(req.Since)
	if err != nil {
		return EventPollResponse{}, qmpErr(qmpUnavailable, nil, "could not read event log: %v", err)
	}
	truncated := false
	if req.Since > 0 {
		if req.Since > snap.LatestSeq {
			truncated = true
		} else if snap.FloorSeq > 1 && req.Since < snap.FloorSeq-1 {
			truncated = true
		}
	}
	events := make([]qmpEvent, 0, min(limit, len(snap.Events)))
	hasMore := false
	for _, ev := range snap.Events {
		if ev.Seq <= req.Since {
			continue
		}
		if !filter.matches(ev) {
			continue
		}
		if len(events) < limit {
			events = append(events, ev)
		} else {
			hasMore = true
			break
		}
	}
	nextSince := snap.LatestSeq
	if hasMore && len(events) > 0 {
		nextSince = events[len(events)-1].Seq
	}
	return EventPollResponse{
		V:         qmpVersion,
		Events:    events,
		NextSince: nextSince,
		LatestSeq: snap.LatestSeq,
		HasMore:   hasMore,
		Truncated: truncated,
	}, nil
}

// waitEventLog blocks until at least one matching event after req.Since arrives,
// ctx cancels, or timeout elapses. recheck, when non-nil, is called at open, on
// every wake, and immediately before returning any response.
func waitEventLog(ctx context.Context, req EventPollRequest, timeout time.Duration, recheck func() error) (EventPollResponse, bool, error) {
	if rt, ok, err := openRuntimePG(ctx); err != nil {
		return EventPollResponse{}, false, qmpErr(qmpUnavailable, nil, "could not read event log: %v", err)
	} else if ok {
		resp, timedOut, werr := rt.events.Wait(ctx, toStoreEventPollRequest(req), timeout, recheck)
		if werr != nil {
			return EventPollResponse{}, false, qmpErrFromStore(werr)
		}
		return fromStoreEventPollResponse(resp), timedOut, nil
	}
	if timeout <= 0 || timeout > eventLogMaxWait {
		return EventPollResponse{}, false, qmpErr(qmpInvalidRequest, map[string]any{"field": "timeout", "max": eventLogMaxWait.String()},
			"--timeout %s: want > 0 and <= %s", timeout, eventLogMaxWait)
	}
	if recheck != nil {
		if err := recheck(); err != nil {
			return EventPollResponse{}, false, err
		}
	}
	// Validate parameters immediately before entering the wait loop.
	resp, err := pollEventLog(req)
	if err != nil {
		return EventPollResponse{}, false, err
	}
	if len(resp.Events) > 0 {
		if recheck != nil {
			if err := recheck(); err != nil {
				return EventPollResponse{}, false, err
			}
		}
		return resp, false, nil
	}

	deadline := time.Now().Add(timeout)
	dir := eventsDir()
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if recheck != nil {
				if err := recheck(); err != nil {
					return EventPollResponse{}, false, err
				}
			}
			resp, err = pollEventLog(req)
			if err != nil {
				return EventPollResponse{}, false, err
			}
			if len(resp.Events) > 0 {
				if recheck != nil {
					if err := recheck(); err != nil {
						return EventPollResponse{}, false, err
					}
				}
				return resp, false, nil
			}
			resp.TimedOut = true
			return resp, true, nil
		}
		// Subscribe before re-checking disk so we cannot miss an in-process write.
		ch := eventLogWakeChan(dir)
		if recheck != nil {
			if err := recheck(); err != nil {
				return EventPollResponse{}, false, err
			}
		}
		resp, err = pollEventLog(req)
		if err != nil {
			return EventPollResponse{}, false, err
		}
		if len(resp.Events) > 0 {
			if recheck != nil {
				if err := recheck(); err != nil {
					return EventPollResponse{}, false, err
				}
			}
			return resp, false, nil
		}
		sleep := min(remaining, eventLogWaitPollInterval)
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			resp.TimedOut = true
			return resp, true, nil
		case <-ch:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// ---------------------------------------------------------------------------
// Confidential, scope-bound AEAD cursors (cur1.*)

// CursorScope identifies the caller principal, authorization scope, and query
// binding sealed inside a cur1.* token.
type CursorScope struct {
	PrincipalID   string // backend-derived principal (e.g. "device:handheld-1", "worker:task-14", "local:operator")
	RevocationGen string // principal/allowlist generation; changes invalidate cursors with 403 not_authorized
	Audience      string // caller-bound audience scope ("" for fleet)
	Task          string // caller-bound task scope ("" for fleet)
	Projection    string // projection profile (e.g. "minimal", "full", "worker", "device")
	StreamKind    string // "events", "runs", or "decisions"
	Sort          string // stable sort key (e.g. "seq_asc", "created_at_asc")
	FilterHash    string // canonical SHA-256 hex of normalized filter parameters
}

func (s CursorScope) principalScopeHash() string {
	h := sha256.New()
	_, _ = io.WriteString(h, s.PrincipalID)
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, s.Audience)
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, s.Task)
	return hex.EncodeToString(h.Sum(nil))
}

// EventCursorBounds describes the current live bounds of the installation and
// stream against which a cur1.* cursor is checked.
type EventCursorBounds struct {
	Lineage   string
	Epoch     string
	FloorSeq  int64
	HighWater int64
}

// CursorPayload is the confidential AEAD-encrypted body of a cur1.* token.
type CursorPayload struct {
	V                  int       `json:"v"`
	Lineage            string    `json:"lineage"`
	Epoch              string    `json:"epoch"`
	PrincipalScopeHash string    `json:"psh"`
	RevocationGen      string    `json:"rgen"`
	Projection         string    `json:"proj"`
	FilterHash         string    `json:"fh"`
	Sort               string    `json:"sort"`
	StreamKind         string    `json:"sk"`
	SnapshotHighWater  int64     `json:"hw"`
	LastPos            int64     `json:"pos"`
	LastKey            string    `json:"key,omitempty"`
	ExpiresAt          time.Time `json:"exp"`
}

// loadEventCursorKey reads <state>/events/cursor.key without creating any file.
func loadEventCursorKey() ([]byte, error) {
	b, err := os.ReadFile(eventCursorKeyPath())
	if err != nil {
		return nil, err
	}
	if len(b) != cursorKeyBytes {
		return nil, fmt.Errorf("event cursor key at %s has invalid length %d", eventCursorKeyPath(), len(b))
	}
	return b, nil
}

// loadOrCreateEventCursorKeyLocked loads <state>/events/cursor.key or creates
// a fresh 32-byte random key atomically (0600, O_CREATE|O_EXCL). Strictly
// separate from <state>/tap/secret so tap rotation never breaks read cursors.
func loadOrCreateEventCursorKeyLocked() ([]byte, error) {
	if b, err := loadEventCursorKey(); err == nil {
		return b, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := ensurePrivateDir(eventsDir()); err != nil {
		return nil, err
	}
	key := make([]byte, cursorKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(eventCursorKeyPath(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return loadEventCursorKey()
	}
	if err != nil {
		return nil, err
	}
	_, werr := f.Write(key)
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(eventCursorKeyPath())
		return nil, err
	}
	return key, nil
}

func loadOrCreateEventCursorKey() ([]byte, error) {
	if b, err := loadEventCursorKey(); err == nil {
		return b, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var key []byte
	err := withEventLogWriteLock(func() error {
		var kerr error
		key, kerr = loadOrCreateEventCursorKeyLocked()
		return kerr
	})
	return key, err
}

// ensureEventLogBounds loads current (lineage, epoch, floor, high-water) from
// disk, initializing meta.json + cursor.key if needed (only when minting a
// cursor on an empty state dir and readOnly is false).
func ensureEventLogMetaAndKey() (eventLogMeta, []byte, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return eventLogMeta{}, nil, err
	} else if ok {
		return rt.ensureEventMetaAndKey(context.Background())
	}
	var (
		meta eventLogMeta
		key  []byte
	)
	err := withEventLogWriteLock(func() error {
		var err error
		key, err = loadOrCreateEventCursorKeyLocked()
		if err != nil {
			return err
		}
		m, hasMeta, err := readEventLogMeta()
		if err != nil {
			return err
		}
		if !hasMeta || m.Lineage == "" || m.Epoch == "" {
			if m.Lineage == "" {
				if m.Lineage, err = mintHexTag("lin", 8); err != nil {
					return err
				}
			}
			if m.Epoch == "" {
				if m.Epoch, err = mintHexTag("ep", 8); err != nil {
					return err
				}
			}
			m.V = eventLogVersion
			if err := writeEventLogMeta(m); err != nil {
				return err
			}
		}
		meta = m
		return nil
	})
	return meta, key, err
}

// sealEventCursor encrypts and authenticates a scoped cursor into cur1.<b64url>
// with AES-256-GCM. TTL is strictly bounded to <= 10m and <= grantExpiresAt.
func sealEventCursor(key []byte, scope CursorScope, bounds EventCursorBounds, lastPos int64, lastKey string, now time.Time, ttl time.Duration, grantExpiresAt time.Time) (string, time.Time, error) {
	if len(key) != cursorKeyBytes {
		return "", time.Time{}, qmpErr(qmpUnavailable, nil, "cursor encryption key unavailable")
	}
	if scope.PrincipalID == "" || scope.StreamKind == "" {
		return "", time.Time{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "cursor"}, "cursor scope requires principal and stream kind")
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if ttl <= 0 || ttl > cursorMaxTTL {
		ttl = cursorMaxTTL
	}
	exp := now.Add(ttl)
	if !grantExpiresAt.IsZero() {
		g := grantExpiresAt.UTC()
		if !now.Before(g) {
			return "", time.Time{}, qmpErr(qmpNotAuthorized, nil, "caller grant has expired")
		}
		if g.Before(exp) {
			exp = g
		}
	}
	payload := CursorPayload{
		V:                  qmpVersion,
		Lineage:            bounds.Lineage,
		Epoch:              bounds.Epoch,
		PrincipalScopeHash: scope.principalScopeHash(),
		RevocationGen:      scope.RevocationGen,
		Projection:         scope.Projection,
		FilterHash:         scope.FilterHash,
		Sort:               scope.Sort,
		StreamKind:         scope.StreamKind,
		SnapshotHighWater:  bounds.HighWater,
		LastPos:            lastPos,
		LastKey:            lastKey,
		ExpiresAt:          exp,
	}
	plain, err := marshalNoEscape(payload)
	if err != nil {
		return "", time.Time{}, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", time.Time{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", time.Time{}, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", time.Time{}, err
	}
	sealed := gcm.Seal(nonce, nonce, plain, []byte(cursorAAD))
	return cursorPrefix + base64.RawURLEncoding.EncodeToString(sealed), exp, nil
}

// openEventCursor decrypts and validates a cur1.* token in strict security order:
//  1. Prefix / base64 / AEAD integrity / schema -> 400 cursor_invalid
//  2. Principal scope hash & revocation generation -> 403 not_authorized
//     (checked BEFORE filter, epoch, TTL, or retention floor so cross-scope
//     callers never learn whether a foreign cursor is expired or evicted)
//  3. Stream kind / projection / filter hash / sort -> 400 cursor_invalid
//  4. Lineage / epoch / TTL (now >= expires_at) / floor / high-water ->
//     410 cursor_expired ({"resnapshot_required": true})
func openEventCursor(key []byte, token string, scope CursorScope, bounds EventCursorBounds, now time.Time) (CursorPayload, error) {
	invalid := func() *qmpError {
		return qmpErr(qmpCursorInvalid, map[string]any{"field": "cursor"},
			"cursor is malformed, tampered, or does not match this query")
	}
	expired := func() *qmpError {
		return qmpErr(qmpCursorExpired, map[string]any{"resnapshot_required": true},
			"cursor is expired or older than retained history; fetch a fresh scoped snapshot and resume after that cut")
	}

	trimmed := strings.TrimSpace(token)
	if !stageECursorRE.MatchString(trimmed) {
		return CursorPayload{}, invalid()
	}
	raw, ok := strings.CutPrefix(trimmed, cursorPrefix)
	if !ok || raw == "" || len(key) != cursorKeyBytes {
		return CursorPayload{}, invalid()
	}
	sealed, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return CursorPayload{}, invalid()
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return CursorPayload{}, qmpErr(qmpUnavailable, nil, "cursor decryption unavailable")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return CursorPayload{}, qmpErr(qmpUnavailable, nil, "cursor decryption unavailable")
	}
	if len(sealed) < gcm.NonceSize()+gcm.Overhead() {
		return CursorPayload{}, invalid()
	}
	nonce, ct := sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, []byte(cursorAAD))
	if err != nil {
		return CursorPayload{}, invalid()
	}
	var p CursorPayload
	if err := json.Unmarshal(plain, &p); err != nil || p.V != qmpVersion || p.ExpiresAt.IsZero() || p.LastPos < 0 || p.SnapshotHighWater < 0 {
		return CursorPayload{}, invalid()
	}

	// Step 2: Principal/scope & revocation check FIRST — zero cross-scope oracle.
	wantPSH := scope.principalScopeHash()
	pshMatch := len(p.PrincipalScopeHash) == len(wantPSH) &&
		subtle.ConstantTimeCompare([]byte(p.PrincipalScopeHash), []byte(wantPSH)) == 1
	rgenMatch := len(p.RevocationGen) == len(scope.RevocationGen) &&
		subtle.ConstantTimeCompare([]byte(p.RevocationGen), []byte(scope.RevocationGen)) == 1
	if !pshMatch || !rgenMatch {
		return CursorPayload{}, qmpErr(qmpNotAuthorized, nil, "cursor is not authorized for this caller or scope")
	}

	// Step 3: Query binding (stream, projection, filter, sort).
	if p.StreamKind != scope.StreamKind || p.Projection != scope.Projection ||
		p.FilterHash != scope.FilterHash || p.Sort != scope.Sort {
		return CursorPayload{}, invalid()
	}

	// Step 4: Lineage, epoch, TTL (equality expires), retention floor, high-water.
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if p.Lineage != bounds.Lineage || p.Epoch != bounds.Epoch {
		return CursorPayload{}, expired()
	}
	if !now.Before(p.ExpiresAt) {
		return CursorPayload{}, expired()
	}
	if p.LastPos > bounds.HighWater {
		return CursorPayload{}, expired()
	}
	if bounds.FloorSeq > 1 && p.LastPos < bounds.FloorSeq-1 {
		return CursorPayload{}, expired()
	}
	return p, nil
}

// ScopedEvent is one protocol event projected for a scoped caller. It omits
// the global seq from JSON so foreign-scope activity produces zero
// sequence-gap leakage, while keeping an unexported seq for internal adapters
// (e.g. per-event SSE Last-Event-ID cursor sealing) without re-scanning.
type ScopedEvent struct {
	V        int             `json:"v"`
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	At       time.Time       `json:"at"`
	Audience []string        `json:"audience,omitempty"`
	Subject  qmpSubject      `json:"subject"`
	Data     json.RawMessage `json:"data,omitempty"`
	Text     string          `json:"text,omitempty"`
	seq      int64           `json:"-"`
}

func (e ScopedEvent) eventSeq() int64 { return e.seq }

func toScopedEvent(e qmpEvent) ScopedEvent {
	return ScopedEvent{
		V:        e.V,
		ID:       e.ID,
		Kind:     e.Kind,
		At:       e.At,
		Audience: slices.Clone(e.Audience),
		Subject:  e.Subject,
		Data:     e.Data,
		Text:     e.Text,
		seq:      e.Seq,
	}
}

// ScopedEventPage is the confidential scoped response shared by CLI --cursor,
// future Tailnet GET /v1/events (T2a), and MCP qm_events_poll (T4-RO).
type ScopedEventPage struct {
	V          int           `json:"v"`
	Events     []ScopedEvent `json:"events"`
	NextCursor string        `json:"next_cursor,omitempty"`
	HasMore    bool          `json:"has_more"`
	TimedOut   bool          `json:"timed_out,omitempty"`
	AsOf       time.Time     `json:"as_of"`
}

// ScopedEventPollRequest configures a confidential scoped event poll.
type ScopedEventPollRequest struct {
	Scope          CursorScope
	Filter         EventFilter
	Cursor         string
	Limit          int
	FromLatest     bool          // when Cursor == "", start at latest high-water instead of oldest retained
	TTL            time.Duration // <= 10m; clamped to cursorMaxTTL
	GrantExpiresAt time.Time     // optional upper bound on cursor lifetime
	Now            time.Time
	NowFn          func() time.Time // optional clock for wait re-checks
	Key            []byte           // optional caller-supplied 32-byte key (keeps read-only callers 100% inert on empty dirs)
	ReadOnly       bool             // if true, never create cursor.key or meta.json on disk
	cutPinned      bool             // internal: startAfterSeq is an exact pinned cut from a cursor-less wait
	cutLineage     string           // internal: lineage observed when cut was pinned
	cutEpoch       string           // internal: epoch observed when cut was pinned
	startAfterSeq  int64            // internal: frozen cut for cursor-less wait
}

func pollEventLogScoped(req ScopedEventPollRequest) (ScopedEventPage, error) {
	page, _, err := pollEventLogScopedWithBounds(req)
	return page, err
}

func pollEventLogScopedWithBounds(req ScopedEventPollRequest) (ScopedEventPage, EventCursorBounds, error) {
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()

	limit := req.Limit
	if limit == 0 {
		limit = eventLogScopedDefaultLimit
	}
	if limit < 1 || limit > eventLogScopedMaxLimit {
		return ScopedEventPage{}, EventCursorBounds{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "limit", "max": eventLogScopedMaxLimit},
			"--limit %d: want 1 to %d", limit, eventLogScopedMaxLimit)
	}
	filter, err := validateEventFilter(req.Filter)
	if err != nil {
		return ScopedEventPage{}, EventCursorBounds{}, err
	}
	scope := req.Scope
	if scope.PrincipalID == "" {
		return ScopedEventPage{}, EventCursorBounds{}, qmpErr(qmpNotAuthorized, nil, "missing caller principal")
	}
	if !req.GrantExpiresAt.IsZero() && !now.Before(req.GrantExpiresAt.UTC()) {
		return ScopedEventPage{}, EventCursorBounds{}, qmpErr(qmpNotAuthorized, nil, "caller grant has expired")
	}
	// Enforce scope-level task & audience constraints into the effective filter.
	if scope.Task != "" {
		if filter.Task != "" && filter.Task != scope.Task {
			return ScopedEventPage{}, EventCursorBounds{}, qmpErr(qmpNotAuthorized, nil, "requested task is outside caller scope")
		}
		filter.Task = scope.Task
	}
	if scope.Audience != "" {
		if len(filter.Audiences) > 0 {
			for _, a := range filter.Audiences {
				if a != scope.Audience {
					return ScopedEventPage{}, EventCursorBounds{}, qmpErr(qmpNotAuthorized, nil, "requested audience is outside caller scope")
				}
			}
		} else {
			filter.Audiences = []string{scope.Audience}
		}
	}
	if scope.StreamKind == "" {
		scope.StreamKind = cursorStreamEvents
	}
	if scope.Sort == "" {
		scope.Sort = "seq_asc"
	}
	if scope.Projection == "" {
		scope.Projection = "minimal"
	}
	scope.FilterHash = filter.filterHash()

	// Load encryption key without mutating disk when verifying an incoming cursor
	// or when ReadOnly is set.
	key := req.Key
	if len(key) == 0 {
		k, kerr := loadEventCursorKey()
		if kerr == nil {
			key = k
		} else if !errors.Is(kerr, fs.ErrNotExist) {
			return ScopedEventPage{}, EventCursorBounds{}, qmpErr(qmpUnavailable, nil, "cursor key unreadable: %v", kerr)
		}
	}

	// Fast bounds check before scanning segments: validates incoming cursors
	// (400/403/410) before touching any event data, and enables O(delta)
	// segment skipping for valid cursors.
	initSnap, err := readEventLogBounds()
	if err != nil {
		return ScopedEventPage{}, EventCursorBounds{}, qmpErr(qmpUnavailable, nil, "could not read event log: %v", err)
	}
	if (!initSnap.HasMeta || len(key) == 0) && !req.ReadOnly && req.Cursor == "" {
		meta, createdKey, merr := ensureEventLogMetaAndKey()
		if merr != nil {
			return ScopedEventPage{}, EventCursorBounds{}, qmpErr(qmpUnavailable, nil, "could not initialize event cursor state: %v", merr)
		}
		if !initSnap.HasMeta {
			initSnap.Meta = meta
			initSnap.HasMeta = true
		}
		if len(key) == 0 {
			key = createdKey
		}
	}

	bounds := EventCursorBounds{
		Lineage:   initSnap.Meta.Lineage,
		Epoch:     initSnap.Meta.Epoch,
		FloorSeq:  initSnap.FloorSeq,
		HighWater: initSnap.LatestSeq,
	}

	var startAfter int64
	hasCursor := strings.TrimSpace(req.Cursor) != ""
	checkPinnedExpired := func(b EventCursorBounds) *qmpError {
		if req.cutLineage != "" && (b.Lineage != req.cutLineage || b.Epoch != req.cutEpoch) {
			return qmpErr(qmpCursorExpired, map[string]any{"resnapshot_required": true},
				"cursor is expired or older than retained history; fetch a fresh scoped snapshot and resume after that cut")
		}
		if req.startAfterSeq > b.HighWater || (b.FloorSeq > 1 && req.startAfterSeq < b.FloorSeq-1) {
			return qmpErr(qmpCursorExpired, map[string]any{"resnapshot_required": true},
				"cursor is expired or older than retained history; fetch a fresh scoped snapshot and resume after that cut")
		}
		return nil
	}
	if hasCursor {
		p, oerr := openEventCursor(key, req.Cursor, scope, bounds, now)
		if oerr != nil {
			return ScopedEventPage{}, EventCursorBounds{}, oerr
		}
		startAfter = p.LastPos
	} else if req.cutPinned {
		if eerr := checkPinnedExpired(bounds); eerr != nil {
			return ScopedEventPage{}, EventCursorBounds{}, eerr
		}
		startAfter = req.startAfterSeq
	} else if req.FromLatest {
		startAfter = initSnap.LatestSeq
	} else if req.startAfterSeq > 0 {
		startAfter = req.startAfterSeq
	}

	// One page and the event that says there is another: the loop below
	// keeps no more, and without a cursor this would otherwise be the log.
	snap, err := readEventLogSnapshotMatching(startAfter, filter, false, limit+1)
	if err != nil {
		return ScopedEventPage{}, EventCursorBounds{}, qmpErr(qmpUnavailable, nil, "could not read event log: %v", err)
	}
	if !snap.HasMeta && initSnap.HasMeta {
		snap.Meta = initSnap.Meta
		snap.HasMeta = true
	}
	bounds = EventCursorBounds{
		Lineage:   snap.Meta.Lineage,
		Epoch:     snap.Meta.Epoch,
		FloorSeq:  snap.FloorSeq,
		HighWater: snap.LatestSeq,
	}
	// Re-check retention floor against the actual snapshot in case a rotation
	// evicted startAfter between bounds check and snapshot read.
	if hasCursor && bounds.FloorSeq > 1 && startAfter < bounds.FloorSeq-1 {
		return ScopedEventPage{}, EventCursorBounds{}, qmpErr(qmpCursorExpired, map[string]any{"resnapshot_required": true},
			"cursor is expired or older than retained history; fetch a fresh scoped snapshot and resume after that cut")
	}
	if !hasCursor && req.cutPinned {
		if eerr := checkPinnedExpired(bounds); eerr != nil {
			return ScopedEventPage{}, EventCursorBounds{}, eerr
		}
	}

	events := make([]ScopedEvent, 0, min(limit, len(snap.Events)))
	hasMore := false
	var lastEmittedSeq int64
	var lastEmittedID string
	for _, ev := range snap.Events {
		if ev.Seq <= startAfter {
			continue
		}
		if !filter.matches(ev) {
			continue
		}
		if len(events) < limit {
			events = append(events, toScopedEvent(ev))
			lastEmittedSeq = ev.Seq
			lastEmittedID = ev.ID
		} else {
			hasMore = true
			break
		}
	}

	nextPos := snap.LatestSeq
	nextKey := ""
	if hasMore && len(events) > 0 {
		nextPos = lastEmittedSeq
		nextKey = lastEmittedID
	} else if len(events) > 0 {
		nextKey = lastEmittedID
	}

	var nextCursor string
	if len(key) == cursorKeyBytes {
		tok, _, serr := sealEventCursor(key, scope, bounds, nextPos, nextKey, now, req.TTL, req.GrantExpiresAt)
		if serr != nil {
			return ScopedEventPage{}, EventCursorBounds{}, serr
		}
		nextCursor = tok
	}

	return ScopedEventPage{
		V:          qmpVersion,
		Events:     events,
		NextCursor: nextCursor,
		HasMore:    hasMore,
		AsOf:       now,
	}, bounds, nil
}

// waitEventLogScoped long-polls the sequenced log under confidential cur1.*
// semantics, re-checking caller auth/revocation (via recheck), grant lifetime,
// and caller-supplied cursor TTL at open, on every wake, and immediately before
// emitting a response.
func waitEventLogScoped(ctx context.Context, req ScopedEventPollRequest, timeout time.Duration, recheck func() error) (ScopedEventPage, bool, error) {
	if !req.cutPinned && req.startAfterSeq == 0 {
		if rt, ok, err := openRuntimePG(ctx); err != nil {
			return ScopedEventPage{}, false, qmpErr(qmpUnavailable, nil, "could not read event log: %v", err)
		} else if ok {
			page, timedOut, werr := rt.events.WaitScoped(ctx, toStoreScopedPollRequest(req), timeout, recheck)
			if werr != nil {
				return ScopedEventPage{}, false, qmpErrFromStore(werr)
			}
			return fromStoreScopedPage(page), timedOut, nil
		}
	}
	if timeout <= 0 || timeout > eventLogMaxWait {
		return ScopedEventPage{}, false, qmpErr(qmpInvalidRequest, map[string]any{"field": "timeout", "max": eventLogMaxWait.String()},
			"--timeout %s: want > 0 and <= %s", timeout, eventLogMaxWait)
	}
	nowFn := func() time.Time {
		if req.NowFn != nil {
			return req.NowFn().UTC()
		}
		if !req.Now.IsZero() {
			return req.Now.UTC()
		}
		return time.Now().UTC()
	}
	pollOnce := func() (ScopedEventPage, EventCursorBounds, error) {
		r := req
		r.Now = nowFn()
		return pollEventLogScopedWithBounds(r)
	}
	if recheck != nil {
		if err := recheck(); err != nil {
			return ScopedEventPage{}, false, err
		}
	}
	page, obsBounds, err := pollOnce()
	if err != nil {
		return ScopedEventPage{}, false, err
	}
	if len(page.Events) > 0 {
		if recheck != nil {
			if err := recheck(); err != nil {
				return ScopedEventPage{}, false, err
			}
		}
		return page, false, nil
	}

	// When the caller supplied no cursor, keep req.Cursor empty and pin the
	// internal cut directly from obsBounds so long waits (up to 10m), short
	// per-cursor TTLs, and mid-wait GrantExpiresAt checks never trip a spurious
	// 410 cursor_expired on an internally minted token while still detecting
	// mid-wait retention-floor eviction or epoch changes.
	if strings.TrimSpace(req.Cursor) == "" {
		req.cutPinned = true
		req.cutLineage = obsBounds.Lineage
		req.cutEpoch = obsBounds.Epoch
		req.startAfterSeq = obsBounds.HighWater
		req.FromLatest = false
	}

	deadline := time.Now().Add(timeout)
	dir := eventsDir()
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if recheck != nil {
				if err := recheck(); err != nil {
					return ScopedEventPage{}, false, err
				}
			}
			page, _, err = pollOnce()
			if err != nil {
				return ScopedEventPage{}, false, err
			}
			if len(page.Events) > 0 {
				if recheck != nil {
					if err := recheck(); err != nil {
						return ScopedEventPage{}, false, err
					}
				}
				return page, false, nil
			}
			page.TimedOut = true
			return page, true, nil
		}
		ch := eventLogWakeChanFor(ctx, dir)
		if recheck != nil {
			if err := recheck(); err != nil {
				return ScopedEventPage{}, false, err
			}
		}
		page, _, err = pollOnce()
		if err != nil {
			return ScopedEventPage{}, false, err
		}
		if len(page.Events) > 0 {
			if recheck != nil {
				if err := recheck(); err != nil {
					return ScopedEventPage{}, false, err
				}
			}
			return page, false, nil
		}
		sleep := min(remaining, eventLogWaitPollInterval)
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			page.TimedOut = true
			return page, true, nil
		case <-ch:
			timer.Stop()
		case <-timer.C:
		}
	}
}
