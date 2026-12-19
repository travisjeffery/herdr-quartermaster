package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *EventStore implements store.EventStore.
var _ store.EventStore = (*EventStore)(nil)

const (
	// DefaultEventSafetyNet bounds how long a waiter blocks on a live LISTEN
	// session before re-running catch-up on its own (defense in depth only;
	// wakeups normally arrive through NOTIFY within milliseconds).
	DefaultEventSafetyNet = 5 * time.Second
	// DefaultEventDegradedPoll is the bounded re-check interval used only while
	// the LISTEN session is down (connecting or reconnecting).
	DefaultEventDegradedPoll = 250 * time.Millisecond
)

// EventStoreConfig configures the Postgres-backed sequenced event log.
type EventStoreConfig struct {
	// CursorKeyPath is the absolute path of the local AES-256-GCM cur1.* cursor
	// key file (conventionally <state>/events/cursor.key). The key is never
	// stored in PostgreSQL, so pg_dump archives never contain it; a path inside
	// PGDATA is refused. Reusing the legacy file keeps outstanding cur1.*
	// cursors decryptable across the backend switch.
	CursorKeyPath string
	// ReadOnly refuses Append and never creates the key file or meta row.
	ReadOnly bool
	// Now overrides the clock (tests).
	Now func() time.Time
	// SafetyNet bounds a single wait on a live LISTEN session (default 5s).
	SafetyNet time.Duration
	// DegradedPoll is the re-check interval while LISTEN is down (default 250ms).
	DegradedPoll time.Duration
}

// EventStore persists protocol events in qm_core.events and serves unscoped and
// confidential cur1.* scoped polls and waits. Waits are woken by LISTEN
// qm_events on a dedicated connection rather than by polling.
type EventStore struct {
	db  *DB
	cfg EventStoreConfig

	keyMu sync.Mutex

	listenOnce sync.Once
	listener   *Listener
	listenErr  error
}

// NewEventStore returns an EventStore over db. It validates the cursor key
// location but does not touch the database or the key file.
func NewEventStore(db *DB, cfg EventStoreConfig) (*EventStore, error) {
	if db == nil || db.pool == nil {
		return nil, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	keyPath := strings.TrimSpace(cfg.CursorKeyPath)
	if keyPath == "" || !filepath.IsAbs(keyPath) {
		return nil, fmt.Errorf("%w: event cursor key path must be absolute", store.ErrInvalidInput)
	}
	keyPath = filepath.Clean(keyPath)
	for _, dataDir := range []string{db.cfg.ExpectedPGData, db.Durability().DataDirectory} {
		if pgevPathWithin(keyPath, dataDir) {
			return nil, fmt.Errorf("%w: event cursor key %s must live outside PGDATA %s", store.ErrInvalidInput, keyPath, dataDir)
		}
	}
	cfg.CursorKeyPath = keyPath
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.SafetyNet <= 0 {
		cfg.SafetyNet = DefaultEventSafetyNet
	}
	if cfg.DegradedPoll <= 0 {
		cfg.DegradedPoll = DefaultEventDegradedPoll
	}
	return &EventStore{db: db, cfg: cfg}, nil
}

// Close stops the shared LISTEN session, if one was started.
func (e *EventStore) Close() {
	if e == nil {
		return
	}
	e.listenOnce.Do(func() { e.listenErr = errors.New("event store closed") })
	if e.listener != nil {
		e.listener.Close()
	}
}

// Listener returns the shared qm_events listener, creating it on first use.
func (e *EventStore) Listener() (*Listener, error) {
	e.listenOnce.Do(func() {
		e.listener, e.listenErr = NewListener(e.db, ChannelEvents)
	})
	return e.listener, e.listenErr
}

func (e *EventStore) now() time.Time { return e.cfg.Now().UTC() }

// pgevPathWithin reports whether path equals or is nested under dir, after
// resolving symlinks on whatever prefix of each exists.
func pgevPathWithin(path, dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false
	}
	p := pgevResolve(path)
	d := pgevResolve(filepath.Clean(dir))
	rel, err := filepath.Rel(d, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// pgevResolve resolves symlinks on the longest existing ancestor of path.
func pgevResolve(path string) string {
	path = filepath.Clean(path)
	var tail []string
	cur := path
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{r}, tail...)...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}

func pgevMintTag(prefix string, nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(b), nil
}

// ---------------------------------------------------------------------------
// Cursor key (local 0600 file, never in PostgreSQL)
// ---------------------------------------------------------------------------

func (e *EventStore) readCursorKey() ([]byte, error) {
	f, err := os.OpenFile(e.cfg.CursorKeyPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: event cursor key %s is not a regular file", store.ErrCorrupt, e.cfg.CursorKeyPath)
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: event cursor key %s is not a regular file", store.ErrCorrupt, e.cfg.CursorKeyPath)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w: event cursor key %s has mode %04o; want 0600", store.ErrCorrupt, e.cfg.CursorKeyPath, fi.Mode().Perm())
	}
	b, err := io.ReadAll(io.LimitReader(f, store.CursorKeyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) != store.CursorKeyBytes {
		return nil, fmt.Errorf("%w: event cursor key has invalid length %d", store.ErrCorrupt, len(b))
	}
	return b, nil
}

// cursorKey loads the local cursor key from disk on each call so external
// rotation, removal, or permission drift takes effect immediately. When create
// is set and the store is writable, a missing key is generated in a private
// 0600 temp file, fsynced, and published atomically via link(2) so concurrent
// processes never observe a 0-byte key or overwrite each other.
// A missing key with create unset returns (nil, nil).
func (e *EventStore) cursorKey(create bool) ([]byte, error) {
	b, err := e.readCursorKey()
	if err == nil {
		return b, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if !create || e.cfg.ReadOnly {
		return nil, nil
	}
	e.keyMu.Lock()
	defer e.keyMu.Unlock()
	if b, err := e.readCursorKey(); err == nil {
		return b, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return e.createCursorKeyLocked()
}

func (e *EventStore) createCursorKeyLocked() ([]byte, error) {
	dir := filepath.Dir(e.cfg.CursorKeyPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	key := make([]byte, store.CursorKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".cursor.key.tmp-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	_, werr := tmp.Write(key)
	if werr == nil {
		werr = tmp.Chmod(0o600)
	}
	if werr == nil {
		werr = tmp.Sync()
	}
	if err := errors.Join(werr, tmp.Close()); err != nil {
		return nil, err
	}
	if err := os.Link(tmpName, e.cfg.CursorKeyPath); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return e.readCursorKey()
		}
		return nil, err
	}
	_ = os.Remove(tmpName)
	if df, derr := os.Open(dir); derr == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return key, nil
}

// ---------------------------------------------------------------------------
// Meta row and bounds
// ---------------------------------------------------------------------------

type pgevMeta struct {
	ok          bool
	lineage     string
	epoch       string
	floorSeq    int64
	notifyCount int64
}

// ensureMetaLocked creates the singleton event_log_meta row when absent and
// locks it FOR UPDATE for the rest of tx. Holding this lock across the insert
// serializes appenders, so commit order equals seq order and a reader that has
// observed seq N can never later see a newly committed seq < N.
func pgevEnsureMetaLocked(ctx context.Context, tx pgx.Tx) (pgevMeta, error) {
	lin, err := pgevMintTag("lin", 8)
	if err != nil {
		return pgevMeta{}, err
	}
	ep, err := pgevMintTag("ep", 8)
	if err != nil {
		return pgevMeta{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.event_log_meta (id, lineage, epoch)
		VALUES (1, $1, $2)
		ON CONFLICT (id) DO NOTHING
	`, lin, ep); err != nil {
		return pgevMeta{}, fmt.Errorf("insert qm_core.event_log_meta: %w", err)
	}
	m := pgevMeta{ok: true}
	if err := tx.QueryRow(ctx, `
		SELECT lineage, epoch, floor_seq, notify_count
		FROM qm_core.event_log_meta WHERE id = 1
		FOR UPDATE
	`).Scan(&m.lineage, &m.epoch, &m.floorSeq, &m.notifyCount); err != nil {
		return pgevMeta{}, fmt.Errorf("lock qm_core.event_log_meta: %w", err)
	}
	if m.lineage == "" || m.epoch == "" {
		if m.lineage == "" {
			m.lineage = lin
		}
		if m.epoch == "" {
			m.epoch = ep
		}
		if _, err := tx.Exec(ctx, `
			UPDATE qm_core.event_log_meta SET lineage = $1, epoch = $2, updated_at = now() WHERE id = 1
		`, m.lineage, m.epoch); err != nil {
			return pgevMeta{}, fmt.Errorf("update qm_core.event_log_meta: %w", err)
		}
	}
	return m, nil
}

func (e *EventStore) ensureMeta(ctx context.Context) error {
	tx, err := e.db.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := pgevEnsureMetaLocked(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type pgevSnapshot struct {
	meta      pgevMeta
	latestSeq int64
	floorSeq  int64
}

func (s pgevSnapshot) bounds() store.EventBounds {
	return store.EventBounds{
		Lineage:     s.meta.lineage,
		Epoch:       s.meta.epoch,
		FloorSeq:    s.floorSeq,
		HighWater:   s.latestSeq,
		NotifyCount: uint64(max(s.meta.notifyCount, 0)),
	}
}

type pgevQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func pgevReadBounds(ctx context.Context, q pgevQuerier) (pgevSnapshot, error) {
	var (
		snap   pgevSnapshot
		lo, hi *int64
		lin    *string
		ep     *string
		floor  *int64
		notify *int64
	)
	if err := q.QueryRow(ctx, `
		SELECT m.lineage, m.epoch, m.floor_seq, m.notify_count, e.lo, e.hi
		FROM (SELECT min(seq) AS lo, max(seq) AS hi FROM qm_core.events) e
		LEFT JOIN qm_core.event_log_meta m ON m.id = 1
	`).Scan(&lin, &ep, &floor, &notify, &lo, &hi); err != nil {
		return pgevSnapshot{}, fmt.Errorf("read event bounds: %w", err)
	}
	if lin != nil {
		snap.meta = pgevMeta{ok: true, lineage: *lin, epoch: *ep, floorSeq: *floor, notifyCount: *notify}
	}
	if hi != nil {
		snap.latestSeq = *hi
	}
	// A migrated log may retain no rows below an imported floor; the high
	// water never drops below floor-1.
	if snap.meta.floorSeq > 1 && snap.latestSeq < snap.meta.floorSeq-1 {
		snap.latestSeq = snap.meta.floorSeq - 1
	}
	// event_log_meta.floor_seq is the authoritative retention floor when meta
	// exists. A Postgres IDENTITY column leaves sequence gaps on rolled-back
	// inserts, so min(seq) must only be used as a fallback when meta is absent.
	switch {
	case snap.meta.ok && snap.meta.floorSeq > 0:
		snap.floorSeq = snap.meta.floorSeq
	case lo != nil:
		snap.floorSeq = *lo
	case snap.latestSeq > 0:
		snap.floorSeq = snap.latestSeq + 1
	}
	return snap, nil
}

// pgevQueryEvents returns up to limit events with seq > after that match f,
// in seq order, and whether more matching events exist.
func pgevQueryEvents(ctx context.Context, q pgevQuerier, after int64, f store.EventFilter, limit int) ([]store.ProtocolEvent, bool, error) {
	conds := []string{"seq > $1"}
	args := []any{after}
	if f.Task != "" {
		args = append(args, f.Task)
		conds = append(conds, fmt.Sprintf("coalesce(payload->'subject'->>'task', payload->'subject'->>'bead') = $%d", len(args))) // payloads from before B2 carry the old key
	}
	if len(f.Kinds) > 0 {
		var exact, prefixes []string
		for _, k := range f.Kinds {
			if p, ok := strings.CutSuffix(k, ".*"); ok {
				prefixes = append(prefixes, p+".")
			} else {
				exact = append(exact, k)
			}
		}
		args = append(args, exact, prefixes)
		conds = append(conds, fmt.Sprintf(
			"(kind = ANY($%d::text[]) OR EXISTS (SELECT 1 FROM unnest($%d::text[]) AS p(prefix) WHERE starts_with(kind, p.prefix)))",
			len(args)-1, len(args)))
	}
	if len(f.Audiences) > 0 {
		args = append(args, f.Audiences)
		conds = append(conds, fmt.Sprintf("audiences && $%d::text[]", len(args)))
	}
	args = append(args, limit+1)
	sql := "SELECT seq, payload FROM qm_core.events WHERE " + strings.Join(conds, " AND ") +
		fmt.Sprintf(" ORDER BY seq LIMIT $%d", len(args))
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, false, fmt.Errorf("query events: %w", err)
	}
	defer rows.Close()
	var out []store.ProtocolEvent
	hasMore := false
	for rows.Next() {
		var (
			seq     int64
			payload []byte
		)
		if err := rows.Scan(&seq, &payload); err != nil {
			return nil, false, fmt.Errorf("scan event: %w", err)
		}
		var ev store.ProtocolEvent
		if err := json.Unmarshal(payload, &ev); err != nil {
			return nil, false, fmt.Errorf("%w: event seq %d payload: %v", store.ErrCorrupt, seq, err)
		}
		ev.Seq = seq
		// Defense in depth: the SQL predicate and the canonical matcher must agree.
		if !f.Matches(ev) {
			continue
		}
		if len(out) == limit {
			hasMore = true
			break
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("read events: %w", err)
	}
	return out, hasMore, nil
}

// readPage reads bounds and one page of events from a single REPEATABLE READ
// snapshot, so the returned high water never runs ahead of the returned rows.
func (e *EventStore) readPage(ctx context.Context, after int64, f store.EventFilter, limit int) (pgevSnapshot, []store.ProtocolEvent, bool, error) {
	tx, err := e.db.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return pgevSnapshot{}, nil, false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	snap, err := pgevReadBounds(ctx, tx)
	if err != nil {
		return pgevSnapshot{}, nil, false, err
	}
	evs, hasMore, err := pgevQueryEvents(ctx, tx, after, f, limit)
	if err != nil {
		return pgevSnapshot{}, nil, false, err
	}
	return snap, evs, hasMore, tx.Commit(ctx)
}

func pgevUnavailable(err error) error {
	var coded *store.CodedError
	if errors.As(err, &coded) {
		return err
	}
	return store.NewCodedError("unavailable", store.ErrUnavailable, true, nil, "could not read event log: %v", err)
}

// ---------------------------------------------------------------------------
// store.EventStore
// ---------------------------------------------------------------------------

// Append validates, sanitizes, and durably inserts ev, returning it with its
// assigned seq. The qm_events NOTIFY is delivered only after COMMIT.
func (e *EventStore) Append(ctx context.Context, ev store.ProtocolEvent) (store.ProtocolEvent, error) {
	if err := ctx.Err(); err != nil {
		return store.ProtocolEvent{}, err
	}
	if e.cfg.ReadOnly {
		return store.ProtocolEvent{}, store.ErrReadOnly
	}
	if !store.EventKindRE.MatchString(ev.Kind) {
		return store.ProtocolEvent{}, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "kind"}, "invalid event kind %q", ev.Kind)
	}
	ev.V = store.ProtocolVersion
	ev.Seq = 0
	if ev.ID == "" {
		id, err := pgevMintTag(store.EventIDPrefix, 6)
		if err != nil {
			return store.ProtocolEvent{}, err
		}
		ev.ID = id
	}
	if ev.At.IsZero() {
		ev.At = e.now()
	}
	ev.At = ev.At.UTC()
	ev = store.SanitizeProtocolEvent(ev)
	if _, err := e.cursorKey(true); err != nil {
		return store.ProtocolEvent{}, err
	}
	payload, err := store.MarshalNoEscape(ev)
	if err != nil {
		return store.ProtocolEvent{}, err
	}
	audiences := ev.Audience
	if audiences == nil {
		audiences = []string{}
	}

	tx, err := e.db.pool.Begin(ctx)
	if err != nil {
		return store.ProtocolEvent{}, fmt.Errorf("%w: begin event append: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	meta, err := pgevEnsureMetaLocked(ctx, tx)
	if err != nil {
		return store.ProtocolEvent{}, err
	}
	var seq int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO qm_core.events
			(event_id, lineage, epoch, kind, audience, audiences, task_id, run_id, payload, created_at)
		VALUES ($1, $2, $3, $4, $5, $6,
			(SELECT t.id FROM qm_core.tasks t WHERE t.id = NULLIF($7, '')),
			$8, $9, $10)
		RETURNING seq
	`, ev.ID, meta.lineage, meta.epoch, ev.Kind, strings.Join(audiences, ","), audiences,
		ev.Subject.Task, ev.Subject.Run, payload, ev.At).Scan(&seq); err != nil {
		return store.ProtocolEvent{}, fmt.Errorf("insert qm_core.events: %w", err)
	}
	if store.IsDeviceNotifyEvent(ev) {
		if _, err := tx.Exec(ctx, `
			UPDATE qm_core.event_log_meta SET notify_count = notify_count + 1, updated_at = now() WHERE id = 1
		`); err != nil {
			return store.ProtocolEvent{}, fmt.Errorf("update notify count: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return store.ProtocolEvent{}, fmt.Errorf("commit event append: %w", err)
	}
	ev.Seq = seq
	return ev, nil
}

// Bounds returns the live lineage, epoch, retained floor, high water, and
// device notify count.
func (e *EventStore) Bounds(ctx context.Context) (store.EventBounds, error) {
	if err := ctx.Err(); err != nil {
		return store.EventBounds{}, err
	}
	snap, err := pgevReadBounds(ctx, e.db.pool)
	if err != nil {
		return store.EventBounds{}, err
	}
	return snap.bounds(), nil
}

// Poll returns events after req.Since (unscoped, raw seq visible).
func (e *EventStore) Poll(ctx context.Context, req store.EventPollRequest) (store.EventPollResponse, error) {
	if err := ctx.Err(); err != nil {
		return store.EventPollResponse{}, err
	}
	if req.Since < 0 {
		return store.EventPollResponse{}, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "since"}, "--since must be a non-negative integer")
	}
	limit := req.Limit
	if limit == 0 {
		limit = store.EventLogDefaultLimit
	}
	if limit < 1 || limit > store.EventLogMaxLimit {
		return store.EventPollResponse{}, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "limit", "max": store.EventLogMaxLimit}, "--limit %d: want 1 to %d", limit, store.EventLogMaxLimit)
	}
	filter, err := req.Filter.Validate()
	if err != nil {
		return store.EventPollResponse{}, err
	}
	snap, events, hasMore, err := e.readPage(ctx, req.Since, filter, limit)
	if err != nil {
		return store.EventPollResponse{}, pgevUnavailable(err)
	}
	truncated := req.Since > 0 &&
		(req.Since > snap.latestSeq || (snap.floorSeq > 1 && req.Since < snap.floorSeq-1))
	if events == nil {
		events = []store.ProtocolEvent{}
	}
	nextSince := snap.latestSeq
	if hasMore && len(events) > 0 {
		nextSince = events[len(events)-1].Seq
	}
	return store.EventPollResponse{
		V:         store.ProtocolVersion,
		Events:    events,
		NextSince: nextSince,
		LatestSeq: snap.latestSeq,
		HasMore:   hasMore,
		Truncated: truncated,
	}, nil
}

// waitLoop runs validation and an initial read before starting LISTEN, then
// follows subscribe-then-catch-up until poll reports a result or the deadline
// passes. poll returns done=true to stop.
func (e *EventStore) waitLoop(ctx context.Context, timeout time.Duration, poll func() (bool, error)) (timedOut bool, err error) {
	deadline := time.Now().Add(timeout)
	done, err := poll()
	if err != nil {
		return false, err
	}
	if done {
		return false, nil
	}
	if time.Until(deadline) <= 0 {
		return true, nil
	}
	ln, lerr := e.Listener()
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			done, err := poll()
			if err != nil {
				return false, err
			}
			return !done, nil
		}
		// 1. Subscribe BEFORE catch-up so nothing committed after the read is missed.
		var (
			wake <-chan struct{}
			live bool
		)
		if lerr == nil {
			subCtx, cancel := context.WithDeadline(ctx, deadline)
			wake, live = ln.Subscribe(subCtx)
			cancel()
		}
		if ctx.Err() != nil {
			return true, nil
		}
		// 2. Catch up from the durable position.
		done, err := poll()
		if err != nil {
			return false, err
		}
		if done {
			return false, nil
		}
		// 3. Block on a wakeup with a bounded safety net, never past deadline.
		remaining = time.Until(deadline)
		if remaining <= 0 {
			return true, nil
		}
		interval := e.cfg.SafetyNet
		if !live {
			interval = e.cfg.DegradedPoll
		}
		timer := time.NewTimer(min(remaining, interval))
		select {
		case <-ctx.Done():
			timer.Stop()
			return true, nil
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Wait blocks until at least one event after req.Since matches, the timeout
// elapses, or ctx is done.
func (e *EventStore) Wait(ctx context.Context, req store.EventPollRequest, timeout time.Duration, recheck func() error) (store.EventPollResponse, bool, error) {
	if timeout <= 0 || timeout > store.EventLogMaxWait {
		return store.EventPollResponse{}, false, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "timeout", "max": store.EventLogMaxWait.String()},
			"--timeout %s: want > 0 and <= %s", timeout, store.EventLogMaxWait)
	}
	var resp store.EventPollResponse
	poll := func() (bool, error) {
		if recheck != nil {
			if err := recheck(); err != nil {
				return false, err
			}
		}
		r, err := e.Poll(ctx, req)
		if err != nil {
			return false, err
		}
		resp = r
		if len(r.Events) == 0 {
			return false, nil
		}
		if recheck != nil {
			if err := recheck(); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	timedOut, err := e.waitLoop(ctx, timeout, poll)
	if err != nil {
		return store.EventPollResponse{}, false, err
	}
	if timedOut {
		resp.TimedOut = true
	}
	return resp, timedOut, nil
}

type pgevPinnedCut struct {
	pinned        bool
	lineage       string
	epoch         string
	startAfterSeq int64
}

func pgevCursorExpired() error {
	return store.NewCodedError("cursor_expired", store.ErrCursorExpired, false,
		map[string]any{"resnapshot_required": true}, "cursor is expired or older than retained history")
}

// PollScoped serves one confidential scoped page. Scoped events never carry the
// global seq, and continuation is a cur1.* AEAD cursor bound to the caller.
func (e *EventStore) PollScoped(ctx context.Context, req store.ScopedEventPollRequest) (store.ScopedEventPage, store.EventBounds, error) {
	return e.pollScoped(ctx, req, pgevPinnedCut{})
}

func (e *EventStore) pollScoped(ctx context.Context, req store.ScopedEventPollRequest, cut pgevPinnedCut) (store.ScopedEventPage, store.EventBounds, error) {
	if err := ctx.Err(); err != nil {
		return store.ScopedEventPage{}, store.EventBounds{}, err
	}
	now := req.Now
	if now.IsZero() {
		now = e.now()
	}
	now = now.UTC()

	limit := req.Limit
	if limit == 0 {
		limit = store.EventLogScopedDefaultLimit
	}
	if limit < 1 || limit > store.EventLogScopedMaxLimit {
		return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "limit", "max": store.EventLogScopedMaxLimit}, "--limit %d: want 1 to %d", limit, store.EventLogScopedMaxLimit)
	}
	filter, err := req.Filter.Validate()
	if err != nil {
		return store.ScopedEventPage{}, store.EventBounds{}, err
	}
	scope := req.Scope
	if scope.PrincipalID == "" {
		return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("not_authorized", store.ErrUnauthorized, false, nil, "missing caller principal")
	}
	if !req.GrantExpiresAt.IsZero() && !now.Before(req.GrantExpiresAt.UTC()) {
		return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("not_authorized", store.ErrUnauthorized, false, nil, "caller grant has expired")
	}
	if scope.Task != "" {
		if filter.Task != "" && filter.Task != scope.Task {
			return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("not_authorized", store.ErrUnauthorized, false, nil, "requested task is outside caller scope")
		}
		filter.Task = scope.Task
	}
	if scope.Audience != "" {
		if len(filter.Audiences) > 0 {
			for _, a := range filter.Audiences {
				if a != scope.Audience {
					return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("not_authorized", store.ErrUnauthorized, false, nil, "requested audience is outside caller scope")
				}
			}
		} else {
			filter.Audiences = []string{scope.Audience}
		}
	}
	if scope.StreamKind == "" {
		scope.StreamKind = store.CursorStreamEvents
	}
	if scope.Sort == "" {
		scope.Sort = "seq_asc"
	}
	if scope.Projection == "" {
		scope.Projection = "minimal"
	}
	scope.FilterHash = filter.FilterHash()

	readOnly := req.ReadOnly || e.cfg.ReadOnly
	hasCursor := strings.TrimSpace(req.Cursor) != ""
	key := req.Key
	if len(key) == 0 {
		k, kerr := e.cursorKey(!readOnly && !hasCursor)
		if kerr != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("unavailable", store.ErrUnavailable, true, nil, "cursor key unreadable: %v", kerr)
		}
		key = k
	}

	initSnap, err := pgevReadBounds(ctx, e.db.pool)
	if err != nil {
		return store.ScopedEventPage{}, store.EventBounds{}, pgevUnavailable(err)
	}
	if (!initSnap.meta.ok || initSnap.meta.lineage == "" || initSnap.meta.epoch == "") && !readOnly && !hasCursor {
		if merr := e.ensureMeta(ctx); merr != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("unavailable", store.ErrUnavailable, true, nil, "could not initialize event cursor state: %v", merr)
		}
		if initSnap, err = pgevReadBounds(ctx, e.db.pool); err != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, pgevUnavailable(err)
		}
	}
	bounds := initSnap.bounds()

	checkPinned := func(b store.EventBounds) error {
		if cut.lineage != "" && (b.Lineage != cut.lineage || b.Epoch != cut.epoch) {
			return pgevCursorExpired()
		}
		if cut.startAfterSeq > b.HighWater || (b.FloorSeq > 1 && cut.startAfterSeq < b.FloorSeq-1) {
			return pgevCursorExpired()
		}
		return nil
	}

	var startAfter int64
	switch {
	case hasCursor:
		p, oerr := store.OpenEventCursor(key, req.Cursor, scope, bounds, now)
		if oerr != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, oerr
		}
		startAfter = p.LastPos
	case cut.pinned:
		if perr := checkPinned(bounds); perr != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, perr
		}
		startAfter = cut.startAfterSeq
	case req.FromLatest:
		startAfter = initSnap.latestSeq
	}

	snap, evs, hasMore, err := e.readPage(ctx, startAfter, filter, limit)
	if err != nil {
		return store.ScopedEventPage{}, store.EventBounds{}, pgevUnavailable(err)
	}
	if !snap.meta.ok && initSnap.meta.ok {
		snap.meta = initSnap.meta
	}
	bounds = snap.bounds()
	if hasCursor {
		// Re-check against the page snapshot: lineage/epoch rotation or floor
		// advance between the two reads must expire the cursor, not misalign it.
		if bounds.Lineage != initSnap.meta.lineage || bounds.Epoch != initSnap.meta.epoch ||
			startAfter > bounds.HighWater || (bounds.FloorSeq > 1 && startAfter < bounds.FloorSeq-1) {
			return store.ScopedEventPage{}, store.EventBounds{}, pgevCursorExpired()
		}
	}
	if !hasCursor && cut.pinned {
		if perr := checkPinned(bounds); perr != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, perr
		}
	}

	events := make([]store.ScopedEvent, 0, len(evs))
	var lastSeq int64
	var lastID string
	for _, ev := range evs {
		events = append(events, store.ToScopedEvent(ev))
		lastSeq, lastID = ev.Seq, ev.ID
	}
	nextPos := snap.latestSeq
	if hasMore && len(events) > 0 {
		nextPos = lastSeq
	}

	var nextCursor string
	if len(key) == store.CursorKeyBytes {
		tok, _, serr := store.SealEventCursor(key, scope, bounds, nextPos, lastID, now, req.TTL, req.GrantExpiresAt)
		if serr != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, serr
		}
		nextCursor = tok
	}
	return store.ScopedEventPage{
		V:          store.ProtocolVersion,
		Events:     events,
		NextCursor: nextCursor,
		HasMore:    hasMore,
		AsOf:       now,
	}, bounds, nil
}

// WaitScoped blocks until the caller's scoped view has at least one new event,
// the timeout elapses, or ctx is done. A cursor-less wait pins its cut at the
// high water observed by its first read, so events committed during the wait
// are returned rather than skipped.
func (e *EventStore) WaitScoped(ctx context.Context, req store.ScopedEventPollRequest, timeout time.Duration, recheck func() error) (store.ScopedEventPage, bool, error) {
	if timeout <= 0 || timeout > store.EventLogMaxWait {
		return store.ScopedEventPage{}, false, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "timeout", "max": store.EventLogMaxWait.String()},
			"--timeout %s: want > 0 and <= %s", timeout, store.EventLogMaxWait)
	}
	nowFn := func() time.Time {
		if req.NowFn != nil {
			return req.NowFn().UTC()
		}
		if !req.Now.IsZero() {
			return req.Now.UTC()
		}
		return e.now()
	}
	var (
		cut  pgevPinnedCut
		page store.ScopedEventPage
	)
	poll := func() (bool, error) {
		if recheck != nil {
			if err := recheck(); err != nil {
				return false, err
			}
		}
		r := req
		r.Now = nowFn()
		p, b, err := e.pollScoped(ctx, r, cut)
		if err != nil {
			return false, err
		}
		page = p
		if len(p.Events) == 0 {
			if strings.TrimSpace(req.Cursor) == "" && !cut.pinned {
				cut = pgevPinnedCut{pinned: true, lineage: b.Lineage, epoch: b.Epoch, startAfterSeq: b.HighWater}
				req.FromLatest = false
			}
			return false, nil
		}
		if recheck != nil {
			if err := recheck(); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	timedOut, err := e.waitLoop(ctx, timeout, poll)
	if err != nil {
		return store.ScopedEventPage{}, false, err
	}
	if timedOut {
		page.TimedOut = true
	}
	return page, timedOut, nil
}
