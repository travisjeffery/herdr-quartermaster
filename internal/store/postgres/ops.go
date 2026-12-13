package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// ---------------------------------------------------------------------------
// Shared plumbing for the operational stores (runs, reviews, verify, distill,
// friction, ops).
//
// Conventions shared by every operational store:
//
//   - Append-only event tables are the source of truth; materialized columns on
//     the parent row are recomputed from the same fold the legacy store uses and
//     written in the same transaction as the appended event.
//   - Session advisory locks on a dedicated pooled connection replace the legacy
//     flock files. Where the legacy lock is non-blocking the Postgres lock is a
//     try-lock that fails with store.ErrBusy.
//   - Task references: a column that is the only copy of a task reference must
//     name an existing task (store.ErrTaskNotFound otherwise), except the
//     append-only audit journal (journal_entries.task_id), which preserves
//     non-task subjects (such as "quartermaster-exec" or refused tap targets)
//     verbatim. A column that only indexes a reference whose lossless copy
//     lives in a JSON payload is filled when the task exists and left NULL
//     otherwise.
//   - Timestamps are truncated to microseconds (PostgreSQL precision) before
//     they are written so a write's return value equals a later read.

// OperationalOptions configures the Postgres operational stores.
type OperationalOptions struct {
	// Now overrides the wall clock (defaults to time.Now).
	Now func() time.Time
	// ReadOnly rejects every write and lock with store.ErrReadOnly.
	ReadOnly bool
}

type opxBase struct {
	db       *DB
	now      func() time.Time
	readOnly bool
}

func opxNewBase(db *DB, opts OperationalOptions) opxBase {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return opxBase{db: db, now: now, readOnly: opts.ReadOnly}
}

func (b opxBase) pool() (*pgxpool.Pool, error) {
	if b.db == nil || b.db.Pool() == nil {
		return nil, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	return b.db.Pool(), nil
}

func (b opxBase) checkWritable() error {
	if b.readOnly {
		return store.ErrReadOnly
	}
	return nil
}

// opxQuerier is satisfied by *pgxpool.Pool, *pgx.Conn, and pgx.Tx.
type opxQuerier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// inTx runs fn in a read-committed transaction and commits on success.
func (b opxBase) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	pool, err := b.pool()
	if err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return opxMapErr(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := fn(tx); err != nil {
		return opxMapErr(err)
	}
	return opxMapErr(tx.Commit(ctx))
}

// inReadTx runs fn inside a read-only REPEATABLE READ transaction so multi-query
// readers observe a single consistent database snapshot.
func (b opxBase) inReadTx(ctx context.Context, fn func(pgx.Tx) error) error {
	pool, err := b.pool()
	if err != nil {
		return err
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return opxMapErr(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := fn(tx); err != nil {
		return opxMapErr(err)
	}
	return opxMapErr(tx.Commit(ctx))
}

type opxLockKey struct {
	pool *pgxpool.Pool
	key  string
}

type opxLockEntry struct {
	ch   chan struct{}
	refs int
}

var (
	opxLockMu  sync.Mutex
	opxLockMap = map[opxLockKey]*opxLockEntry{}
)

// opxLockID hashes key to a deterministic 64-bit PostgreSQL advisory lock key.
func opxLockID(key string) int64 {
	sum := sha256.Sum256([]byte("qm:opx:" + key))
	return int64(binary.BigEndian.Uint64(sum[:8]))
}

// opxAcquireLocalLock serializes in-process goroutines sharing pool before they
// acquire a pooled DB connection for a session advisory lock, preventing pool
// starvation when waiters exceed MaxConns while keeping distinct *DB pools
// contending directly in PostgreSQL.
func opxAcquireLocalLock(ctx context.Context, pool *pgxpool.Pool, key string, try bool, busyMsg string) (func(), error) {
	k := opxLockKey{pool: pool, key: key}
	opxLockMu.Lock()
	e := opxLockMap[k]
	if e == nil {
		e = &opxLockEntry{ch: make(chan struct{}, 1)}
		opxLockMap[k] = e
	}
	e.refs++
	opxLockMu.Unlock()

	releaseRef := func() {
		opxLockMu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(opxLockMap, k)
		}
		opxLockMu.Unlock()
	}

	if try {
		select {
		case e.ch <- struct{}{}:
		default:
			releaseRef()
			return nil, fmt.Errorf("%w: %s", store.ErrBusy, busyMsg)
		}
	} else {
		select {
		case e.ch <- struct{}{}:
		case <-ctx.Done():
			releaseRef()
			return nil, ctx.Err()
		}
	}

	return func() {
		<-e.ch
		releaseRef()
	}, nil
}

// opxXactLock takes a transaction-scoped advisory lock on key, namespaced
// separately from session locks so a Save called inside a With*Lock callback
// never deadlocks against the caller's session lock.
func opxXactLock(ctx context.Context, tx pgx.Tx, key string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, opxLockID("xact:"+key))
	return err
}

// withSessionLock holds a session advisory lock on key on a dedicated pooled
// connection for the duration of fn. When try is set the lock is not waited for
// and contention fails with store.ErrBusy carrying busyMsg.
func (b opxBase) withSessionLock(ctx context.Context, key string, try bool, busyMsg string, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.checkWritable(); err != nil {
		return err
	}
	pool, err := b.pool()
	if err != nil {
		return err
	}
	sessKey := "sess:" + key
	localUnlock, err := opxAcquireLocalLock(ctx, pool, sessKey, try, busyMsg)
	if err != nil {
		return err
	}
	defer localUnlock()

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return opxMapErr(err)
	}
	lockID := opxLockID(sessKey)
	if try {
		var ok bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, lockID).Scan(&ok); err != nil {
			conn.Release()
			return opxMapErr(err)
		}
		if !ok {
			conn.Release()
			return fmt.Errorf("%w: %s", store.ErrBusy, busyMsg)
		}
	} else if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockID); err != nil {
		// A canceled wait may leave the session in an unknown state.
		_ = conn.Conn().Close(context.Background())
		conn.Release()
		return opxMapErr(err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var released bool
		if err := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock($1)`, lockID).Scan(&released); err != nil || !released {
			// Never return a connection that might still hold the lock.
			_ = conn.Conn().Close(context.Background())
		}
		conn.Release()
	}()
	return fn()
}

// opxMapErr maps PostgreSQL errors onto the shared store sentinels while
// keeping the server message.
func opxMapErr(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch {
	case pgErr.Code == "23503":
		return fmt.Errorf("%w: %s", opxFKSentinel(pgErr.ConstraintName), pgErr.Message)
	case pgErr.Code == "23505":
		return fmt.Errorf("%w: %s", store.ErrConflict, pgErr.Message)
	case pgErr.Code == "23514" || pgErr.Code == "23502" || strings.HasPrefix(pgErr.Code, "22"):
		return fmt.Errorf("%w: %s", store.ErrInvalidInput, pgErr.Message)
	case pgErr.Code == "42501":
		return fmt.Errorf("%w: %s", store.ErrUnauthorized, pgErr.Message)
	case pgErr.Code == "25006":
		return fmt.Errorf("%w: %s", store.ErrReadOnly, pgErr.Message)
	case pgErr.Code == "40001" || pgErr.Code == "40P01" || pgErr.Code == "55P03":
		return fmt.Errorf("%w: %s", store.ErrBusy, pgErr.Message)
	}
	return err
}

func opxFKSentinel(constraint string) error {
	switch {
	case strings.HasSuffix(constraint, "_job_id_fkey"):
		return store.ErrJobNotFound
	case strings.HasSuffix(constraint, "_delegation_id_fkey"):
		return store.ErrDelegationNotFound
	case strings.HasSuffix(constraint, "task_id_fkey"):
		return store.ErrTaskNotFound
	default:
		return store.ErrNotFound
	}
}

// opxTime normalizes t to UTC at PostgreSQL's microsecond precision.
func opxTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Truncate(time.Microsecond)
}

// opxNullTime maps the zero time to SQL NULL.
func opxNullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := opxTime(t)
	return &u
}

func opxNullTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	return opxNullTime(*t)
}

func opxFromNull(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return opxTime(*t)
}

func opxPtrFromNull(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := opxTime(*t)
	return &u
}

func opxScanTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	u := t.UTC()
	if u.IsZero() {
		return time.Time{}
	}
	return u
}

// opxNullSince maps the zero time to SQL NULL and rounds sub-microsecond
// timestamps up to the next microsecond so SQL `at >= $1` matches Go's
// `!at.Before(since)` against microsecond-precision TIMESTAMPTZ values.
func opxNullSince(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	tr := u.Truncate(time.Microsecond)
	if u.After(tr) {
		tr = tr.Add(time.Microsecond)
	}
	return &tr
}

// opxNullText maps "" to SQL NULL.
func opxNullText(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// opxStrs maps nil to an empty array for NOT NULL TEXT[] columns.
func opxStrs(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// opxNilIfEmpty maps an empty array read back from PostgreSQL to nil so
// omitempty JSON shapes match the legacy store.
func opxNilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

// opxJSON marshals v for a JSON/JSONB parameter.
func opxJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: encode json: %v", store.ErrInvalidInput, err)
	}
	return b, nil
}

func opxUnmarshal(what string, b []byte, v any) error {
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%w: %s: %v", store.ErrCorrupt, what, err)
	}
	return nil
}

// opxTaskRef is the SQL expression for a best-effort task index column.
const opxTaskRef = `(SELECT t.id FROM qm_core.tasks t WHERE t.id = NULLIF(%s, ''))`

func opxTaskRefExpr(param string) string { return fmt.Sprintf(opxTaskRef, param) }

func opxSafeSegment(seg string) error {
	seg = strings.TrimSpace(seg)
	if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "/\\\x00") {
		return fmt.Errorf("%w: unsafe path segment %q", store.ErrInvalidInput, seg)
	}
	return nil
}

func opxAgentName(taskID string) string {
	return strings.ReplaceAll(strings.ToLower(taskID), ".", "-")
}

// ---------------------------------------------------------------------------
// OpsStore

// Compile-time check that *OpsStore implements store.OpsStore.
var _ store.OpsStore = (*OpsStore)(nil)

var (
	opxDeskSlugUnsafeRE = regexp.MustCompile(`[^a-z0-9_-]+`)
	opxLayer2HashRE     = regexp.MustCompile(`^[0-9a-f]{8}$`)
)

const opxDesktopMaxAttempts = 3

// OpsStore persists all remaining operational Quartermaster state in qm_core.
type OpsStore struct {
	opxBase
}

// NewOpsStore returns the Postgres OpsStore over db.
func NewOpsStore(db *DB, opts OperationalOptions) *OpsStore {
	return &OpsStore{opxBase: opxNewBase(db, opts)}
}

func (o *OpsStore) begin(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return o.checkWritable()
}

func (o *OpsStore) q() (opxQuerier, error) { return o.pool() }

// ---------------------------------------------------------------------------
// TickerOps (ticker_meta singleton + per-task ticker_snapshots)

func (o *OpsStore) LoadTickerHeartbeat(ctx context.Context) (store.TickerHeartbeat, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.TickerHeartbeat{}, false, err
	}
	q, err := o.q()
	if err != nil {
		return store.TickerHeartbeat{}, false, err
	}
	return o.loadHeartbeat(ctx, q)
}

func (o *OpsStore) loadHeartbeat(ctx context.Context, q opxQuerier) (store.TickerHeartbeat, bool, error) {
	var (
		last      *time.Time
		intervals []byte
	)
	err := q.QueryRow(ctx, `SELECT last_tick, intervals_json FROM qm_core.ticker_meta WHERE id = 1`).Scan(&last, &intervals)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.TickerHeartbeat{}, false, nil
	}
	if err != nil {
		return store.TickerHeartbeat{}, false, opxMapErr(err)
	}
	if last == nil || last.IsZero() {
		return store.TickerHeartbeat{}, false, nil
	}
	hb := store.TickerHeartbeat{LastTick: opxScanTime(*last)}
	if len(intervals) > 0 {
		var iv store.TickerIntervals
		if json.Unmarshal(intervals, &iv) == nil {
			hb.Intervals = &iv
		}
	}
	return hb, true, nil
}

func (o *OpsStore) SaveTickerHeartbeat(ctx context.Context, hb store.TickerHeartbeat) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	var iv []byte
	if hb.Intervals != nil {
		if iv, err = opxJSON(hb.Intervals); err != nil {
			return err
		}
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.ticker_meta (id, last_tick, intervals_json, updated_at)
		VALUES (1, $1, $2, now())
		ON CONFLICT (id) DO UPDATE SET last_tick = EXCLUDED.last_tick,
			intervals_json = EXCLUDED.intervals_json, updated_at = now()`,
		opxNullTime(hb.LastTick), iv)
	return opxMapErr(err)
}

func (o *OpsStore) LoadTickerState(ctx context.Context) (store.TickerState, error) {
	if err := ctx.Err(); err != nil {
		return store.TickerState{}, err
	}
	st := store.TickerState{}
	err := o.inReadTx(ctx, func(tx pgx.Tx) error {
		var raw []byte
		err := tx.QueryRow(ctx, `SELECT state_json FROM qm_core.ticker_meta WHERE id = 1`).Scan(&raw)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &st)
		}
		if st.Threads == nil {
			st.Threads = map[string]store.TickerSnapshot{}
		}
		rows, err := tx.Query(ctx, `SELECT task_id, snapshot_json FROM qm_core.ticker_snapshots`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var (
				id   string
				snap []byte
			)
			if err := rows.Scan(&id, &snap); err != nil {
				rows.Close()
				return err
			}
			var ts store.TickerSnapshot
			if json.Unmarshal(snap, &ts) == nil {
				st.Threads[id] = ts
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if hb, ok, err := o.loadHeartbeat(ctx, tx); err == nil && ok && hb.LastTick.After(st.LastTick) {
			st.LastTick = hb.LastTick
			if hb.Intervals != nil {
				st.Intervals = hb.Intervals
			}
		}
		if st.PRs == nil {
			st.PRs = map[string]store.PRSnapshot{}
		}
		return nil
	})
	if err != nil {
		return store.TickerState{}, err
	}
	return st, nil
}

// SaveTickerState stores per-task thread snapshots in ticker_snapshots (for
// threads naming an existing task) and the rest of the state, including any
// threads for unknown tasks, in ticker_meta.state_json. Like the legacy store it
// drops verify maps (owned by VerifyStore) and clears the heartbeat.
func (o *OpsStore) SaveTickerState(ctx context.Context, st store.TickerState) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	return o.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "ticker"); err != nil {
			return err
		}
		ids := slices.Sorted(maps.Keys(st.Threads))
		known := map[string]bool{}
		rows, err := tx.Query(ctx, `SELECT id FROM qm_core.tasks WHERE id = ANY($1)`, opxStrs(ids))
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			known[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		core := st
		core.Verified = nil
		core.VerifyRepos = nil
		core.Threads = map[string]store.TickerSnapshot{}
		var keep []string
		for _, id := range ids {
			snap := st.Threads[id]
			if !known[id] {
				core.Threads[id] = snap
				continue
			}
			b, err := opxJSON(snap)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.ticker_snapshots (task_id, snapshot_json, updated_at)
				VALUES ($1, $2, now())
				ON CONFLICT (task_id) DO UPDATE SET snapshot_json = EXCLUDED.snapshot_json, updated_at = now()`,
				id, b); err != nil {
				return err
			}
			keep = append(keep, id)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM qm_core.ticker_snapshots WHERE NOT (task_id = ANY($1))`, opxStrs(keep)); err != nil {
			return err
		}
		b, err := opxJSON(core)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO qm_core.ticker_meta (id, last_tick, intervals_json, state_json, updated_at)
			VALUES (1, NULL, NULL, $1, now())
			ON CONFLICT (id) DO UPDATE SET last_tick = NULL, intervals_json = NULL,
				state_json = EXCLUDED.state_json, updated_at = now()`, b)
		return err
	})
}

// ---------------------------------------------------------------------------
// InboxOps (inbox_items; ids keep the legacy <unixnano>-<agent>-<kind>.json shape)

func opxInboxID(ev store.InboxEvent) string {
	return fmt.Sprintf("%d-%s-%s.json", ev.At.UnixNano(), opxAgentName(ev.Bead), ev.Kind)
}

// opxIDTime recovers the nanosecond timestamp encoded in a legacy-shaped id.
func opxIDTime(id string, fallback time.Time) time.Time {
	if prefix, _, ok := strings.Cut(id, "-"); ok {
		if ns, err := strconv.ParseInt(prefix, 10, 64); err == nil {
			return time.Unix(0, ns).UTC()
		}
	}
	return opxScanTime(fallback)
}

func (o *OpsStore) WriteInboxEvent(ctx context.Context, ev store.InboxEvent) (string, error) {
	if err := o.begin(ctx); err != nil {
		return "", err
	}
	if strings.TrimSpace(ev.Kind) == "" {
		return "", fmt.Errorf("%w: inbox event kind is required", store.ErrInvalidInput)
	}
	if err := opxSafeSegment(ev.Kind); err != nil {
		return "", err
	}
	if ev.Bead != "" {
		if err := opxSafeSegment(opxAgentName(ev.Bead)); err != nil {
			return "", err
		}
	}
	if ev.At.IsZero() {
		ev.At = o.now()
	}
	ev.At = ev.At.UTC()
	id := opxInboxID(ev)
	if err := opxSafeSegment(id); err != nil {
		return "", err
	}
	var clears []byte
	if ev.Clears != nil {
		var err error
		if clears, err = opxJSON(ev.Clears); err != nil {
			return "", err
		}
	}
	q, err := o.q()
	if err != nil {
		return "", err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.inbox_items (id, task_id, kind, summary, clears_json, created_at, archived_at)
		VALUES ($1, $2, $3, $4, $5, $6, NULL)
		ON CONFLICT (id) DO UPDATE SET task_id = EXCLUDED.task_id, kind = EXCLUDED.kind,
			summary = EXCLUDED.summary, clears_json = EXCLUDED.clears_json,
			created_at = EXCLUDED.created_at, archived_at = NULL`,
		id, opxNullText(ev.Bead), ev.Kind, ev.Summary, clears, opxTime(ev.At))
	if err != nil {
		return "", opxMapErr(err)
	}
	return id, nil
}

func (o *OpsStore) listInbox(ctx context.Context, archived bool, since time.Time) ([]store.InboxItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	cond := "archived_at IS NULL"
	if archived {
		cond = "archived_at IS NOT NULL"
	}
	rows, err := q.Query(ctx, `SELECT id, COALESCE(task_id, ''), kind, summary, clears_json, created_at
		FROM qm_core.inbox_items WHERE `+cond)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.InboxItem
	for rows.Next() {
		var (
			it      store.InboxItem
			clears  []byte
			created time.Time
		)
		if err := rows.Scan(&it.ID, &it.Bead, &it.Kind, &it.Summary, &clears, &created); err != nil {
			return nil, opxMapErr(err)
		}
		it.At = opxIDTime(it.ID, created)
		if len(clears) > 0 {
			var c store.InboxCondition
			if json.Unmarshal(clears, &c) == nil {
				it.Clears = &c
			}
		}
		if !since.IsZero() && it.At.Before(since) {
			continue
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, opxMapErr(err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (o *OpsStore) ListInbox(ctx context.Context) ([]store.InboxItem, error) {
	return o.listInbox(ctx, false, time.Time{})
}

func (o *OpsStore) ListArchivedInbox(ctx context.Context, since time.Time) ([]store.InboxItem, error) {
	return o.listInbox(ctx, true, since)
}

func (o *OpsStore) archive(ctx context.Context, table string, ids []string) (int, error) {
	if err := o.begin(ctx); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	for _, id := range ids {
		if err := opxSafeSegment(id); err != nil {
			return 0, err
		}
	}
	q, err := o.q()
	if err != nil {
		return 0, err
	}
	tag, err := q.Exec(ctx, `UPDATE qm_core.`+table+` SET archived_at = now()
		WHERE id = ANY($1) AND archived_at IS NULL`, ids)
	if err != nil {
		return 0, opxMapErr(err)
	}
	return int(tag.RowsAffected()), nil
}

func (o *OpsStore) ArchiveInbox(ctx context.Context, ids []string) (int, error) {
	return o.archive(ctx, "inbox_items", ids)
}

// ---------------------------------------------------------------------------
// DeskOps (desk_events, desk_cursors, desk_escalations)

func opxDeskSlug(e store.DeskEvent) string {
	raw := "fleet"
	isDlg := e.Kind == store.DeskKindDelegationDone || e.Kind == store.DeskKindDelegationFailed
	switch {
	case isDlg && e.DelegationID != "":
		raw = e.DelegationID
	case e.Bead != "":
		raw = opxAgentName(e.Bead)
	case e.Target != "":
		raw = e.Target
	case e.DelegationID != "":
		raw = e.DelegationID
	}
	s := strings.Trim(opxDeskSlugUnsafeRE.ReplaceAllString(strings.ToLower(raw), "-"), "-")
	if s == "" {
		return "fleet"
	}
	return s
}

func (o *OpsStore) WriteDeskEvent(ctx context.Context, ev store.DeskEvent) (store.DeskEvent, string, error) {
	if err := o.begin(ctx); err != nil {
		return store.DeskEvent{}, "", err
	}
	if ev.Kind != store.DeskKindDecisionNeeded && ev.Kind != store.DeskKindDelegationDone && ev.Kind != store.DeskKindDelegationFailed {
		return store.DeskEvent{}, "", fmt.Errorf("%w: unknown desk event kind %q", store.ErrInvalidInput, ev.Kind)
	}
	var name string
	err := o.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO qm_core.desk_cursors (id, version, last_unix_nano)
			VALUES (1, 1, 0) ON CONFLICT (id) DO NOTHING`); err != nil {
			return err
		}
		var last int64
		if err := tx.QueryRow(ctx, `SELECT last_unix_nano FROM qm_core.desk_cursors WHERE id = 1 FOR UPDATE`).Scan(&last); err != nil {
			return err
		}
		// Like the legacy writer, never reuse a timestamp already present in an
		// active or archived event id, even if the stored cursor was lowered.
		// Nested CASE guarantees the regex guard evaluates before any numeric cast.
		var maxID *int64
		if err := tx.QueryRow(ctx, `SELECT max(CASE
			WHEN id ~ '^[0-9]{1,19}-' THEN
				CASE WHEN split_part(id, '-', 1)::numeric <= 9223372036854775807
					THEN split_part(id, '-', 1)::bigint
				END
		END)
		FROM qm_core.desk_events`).Scan(&maxID); err != nil {
			return err
		}
		if maxID != nil && *maxID > last {
			last = *maxID
		}
		at := ev.At
		if at.IsZero() {
			at = o.now()
		}
		ns := at.UTC().UnixNano()
		if ns <= last {
			ns = last + 1
		}
		ev.At = time.Unix(0, ns).UTC()
		name = fmt.Sprintf("%d-%s-%s.json", ns, opxDeskSlug(ev), ev.Kind)
		payload, err := opxJSON(ev)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE qm_core.desk_cursors SET version = 1, last_unix_nano = $1, updated_at = now() WHERE id = 1`, ns); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO qm_core.desk_events (id, kind, task_id, delegation_id, payload_json, created_at, archived_at)
			VALUES ($1, $2, `+opxTaskRefExpr("$3")+`, $4, $5, $6, NULL)
			ON CONFLICT (id) DO UPDATE SET kind = EXCLUDED.kind, task_id = EXCLUDED.task_id,
				delegation_id = EXCLUDED.delegation_id, payload_json = EXCLUDED.payload_json,
				created_at = EXCLUDED.created_at, archived_at = NULL`,
			name, ev.Kind, ev.Bead, ev.DelegationID, payload, opxTime(ev.At))
		return err
	})
	if err != nil {
		return store.DeskEvent{}, "", err
	}
	return ev, name, nil
}

func (o *OpsStore) ListDeskEvents(ctx context.Context) ([]store.DeskEventItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT id, payload_json FROM qm_core.desk_events WHERE archived_at IS NULL`)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.DeskEventItem
	for rows.Next() {
		var (
			id      string
			payload []byte
		)
		if err := rows.Scan(&id, &payload); err != nil {
			return nil, opxMapErr(err)
		}
		var ev store.DeskEvent
		if json.Unmarshal(payload, &ev) != nil {
			continue
		}
		out = append(out, store.DeskEventItem{DeskEvent: ev, ID: id})
	}
	if err := rows.Err(); err != nil {
		return nil, opxMapErr(err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (o *OpsStore) ArchiveDeskEvents(ctx context.Context, ids []string) (int, error) {
	return o.archive(ctx, "desk_events", ids)
}

func (o *OpsStore) LoadDeskEscalations(ctx context.Context) (store.DeskEscalations, error) {
	if err := ctx.Err(); err != nil {
		return store.DeskEscalations{}, err
	}
	esc := store.DeskEscalations{Version: 1, Seen: map[string]time.Time{}, Routed: map[string]string{}}
	q, err := o.q()
	if err != nil {
		return store.DeskEscalations{}, err
	}
	var seen, routed []byte
	err = q.QueryRow(ctx, `SELECT version, seen_json, routed_json FROM qm_core.desk_escalations WHERE id = 1`).Scan(&esc.Version, &seen, &routed)
	if errors.Is(err, pgx.ErrNoRows) {
		return esc, nil
	}
	if err != nil {
		return store.DeskEscalations{}, opxMapErr(err)
	}
	if err := opxUnmarshal("desk escalations seen", seen, &esc.Seen); err != nil {
		return store.DeskEscalations{}, err
	}
	if err := opxUnmarshal("desk escalations routed", routed, &esc.Routed); err != nil {
		return store.DeskEscalations{}, err
	}
	if esc.Version == 0 {
		esc.Version = 1
	}
	if esc.Seen == nil {
		esc.Seen = map[string]time.Time{}
	}
	if esc.Routed == nil {
		esc.Routed = map[string]string{}
	}
	return esc, nil
}

func (o *OpsStore) SaveDeskEscalations(ctx context.Context, esc store.DeskEscalations) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if esc.Version == 0 {
		esc.Version = 1
	}
	if esc.Seen == nil {
		esc.Seen = map[string]time.Time{}
	}
	if esc.Routed == nil {
		esc.Routed = map[string]string{}
	}
	seen, err := opxJSON(esc.Seen)
	if err != nil {
		return err
	}
	routed, err := opxJSON(esc.Routed)
	if err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.desk_escalations (id, version, seen_json, routed_json, updated_at)
		VALUES (1, $1, $2, $3, now())
		ON CONFLICT (id) DO UPDATE SET version = EXCLUDED.version, seen_json = EXCLUDED.seen_json,
			routed_json = EXCLUDED.routed_json, updated_at = now()`, esc.Version, seen, routed)
	return opxMapErr(err)
}

func (o *OpsStore) LoadDeskCursor(ctx context.Context) (store.DeskCursor, error) {
	if err := ctx.Err(); err != nil {
		return store.DeskCursor{}, err
	}
	q, err := o.q()
	if err != nil {
		return store.DeskCursor{}, err
	}
	var c store.DeskCursor
	err = q.QueryRow(ctx, `SELECT version, last_unix_nano FROM qm_core.desk_cursors WHERE id = 1`).Scan(&c.Version, &c.Last)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.DeskCursor{Version: 1}, nil
	}
	if err != nil {
		return store.DeskCursor{}, opxMapErr(err)
	}
	if c.Version == 0 {
		c.Version = 1
	}
	return c, nil
}

func (o *OpsStore) SaveDeskCursor(ctx context.Context, cur store.DeskCursor) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if cur.Version == 0 {
		cur.Version = 1
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.desk_cursors (id, version, last_unix_nano, updated_at)
		VALUES (1, $1, $2, now())
		ON CONFLICT (id) DO UPDATE SET version = EXCLUDED.version,
			last_unix_nano = EXCLUDED.last_unix_nano, updated_at = now()`, cur.Version, cur.Last)
	return opxMapErr(err)
}

// ---------------------------------------------------------------------------
// OutboxOps (outbox_messages with one pending row per (host, agent, kind);
// outbox_channel_cursors + outbox_ledger_entries for the delivery ledger)

func opxOutboxHost(host string) (string, error) {
	if host == "" || host == store.OutboxHostLocal {
		return store.OutboxHostLocal, nil
	}
	if err := opxSafeSegment(host); err != nil {
		return "", err
	}
	return host, nil
}

func opxOutboxKind(kind string) (string, error) {
	switch kind {
	case "", store.OutboxKindBrief:
		return store.OutboxKindBrief, nil
	case store.OutboxKindAutonomy:
		return store.OutboxKindAutonomy, nil
	default:
		return "", fmt.Errorf("%w: unknown outbox kind %q", store.ErrInvalidInput, kind)
	}
}

func (o *OpsStore) QueueOutbox(ctx context.Context, msg store.OutboxMessage) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxSafeSegment(msg.Agent); err != nil {
		return err
	}
	host, err := opxOutboxHost(msg.Host)
	if err != nil {
		return err
	}
	kind, err := opxOutboxKind(msg.Kind)
	if err != nil {
		return err
	}
	return o.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "outbox:"+host); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO qm_core.outbox_messages (host, agent_name, kind, body)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (host, agent_name, kind) WHERE delivered_at IS NULL
			DO UPDATE SET body = EXCLUDED.body, created_at = now()`, host, msg.Agent, kind, msg.Body)
		return err
	})
}

func (o *OpsStore) ListOutbox(ctx context.Context, host string) ([]store.OutboxMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h, err := opxOutboxHost(host)
	if err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT agent_name, kind, body FROM qm_core.outbox_messages
		WHERE host = $1 AND delivered_at IS NULL`, h)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.OutboxMessage
	for rows.Next() {
		m := store.OutboxMessage{Host: h}
		if err := rows.Scan(&m.Agent, &m.Kind, &m.Body); err != nil {
			return nil, opxMapErr(err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, opxMapErr(err)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Agent != out[j].Agent {
			return out[i].Agent < out[j].Agent
		}
		return out[i].Kind < out[j].Kind
	})
	return out, nil
}

// ConsumeOutbox marks the pending message delivered. The row lock taken by the
// UPDATE guarantees at most one concurrent consumer receives ok=true.
func (o *OpsStore) ConsumeOutbox(ctx context.Context, host, agent, kind string) (store.OutboxMessage, bool, error) {
	if err := o.begin(ctx); err != nil {
		return store.OutboxMessage{}, false, err
	}
	if err := opxSafeSegment(agent); err != nil {
		return store.OutboxMessage{}, false, err
	}
	h, err := opxOutboxHost(host)
	if err != nil {
		return store.OutboxMessage{}, false, err
	}
	k, err := opxOutboxKind(kind)
	if err != nil {
		return store.OutboxMessage{}, false, err
	}
	q, err := o.q()
	if err != nil {
		return store.OutboxMessage{}, false, err
	}
	var body string
	err = q.QueryRow(ctx, `UPDATE qm_core.outbox_messages SET delivered_at = now()
		WHERE host = $1 AND agent_name = $2 AND kind = $3 AND delivered_at IS NULL
		RETURNING body`, h, agent, k).Scan(&body)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.OutboxMessage{}, false, nil
	}
	if err != nil {
		return store.OutboxMessage{}, false, opxMapErr(err)
	}
	return store.OutboxMessage{Host: h, Agent: agent, Kind: k, Body: body}, true, nil
}

func (o *OpsStore) ClearOutbox(ctx context.Context, agent string) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxSafeSegment(agent); err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `DELETE FROM qm_core.outbox_messages WHERE agent_name = $1 AND delivered_at IS NULL`, agent)
	return opxMapErr(err)
}

// MoveOutbox renames the local pending messages of fromAgent to toAgent, kind by
// kind, leaving any kind toAgent already has pending untouched.
func (o *OpsStore) MoveOutbox(ctx context.Context, fromAgent, toAgent string) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxSafeSegment(fromAgent); err != nil {
		return err
	}
	if err := opxSafeSegment(toAgent); err != nil {
		return err
	}
	return o.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "outbox:"+store.OutboxHostLocal); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE qm_core.outbox_messages m SET agent_name = $2
			WHERE m.host = $3 AND m.agent_name = $1 AND m.delivered_at IS NULL
			  AND NOT EXISTS (
				SELECT 1 FROM qm_core.outbox_messages d
				WHERE d.host = m.host AND d.agent_name = $2 AND d.kind = m.kind AND d.delivered_at IS NULL
			  )`, fromAgent, toAgent, store.OutboxHostLocal)
		return err
	})
}

func opxNormalizeLedger(l *store.OutboxLedger) {
	if l.Version == 0 {
		l.Version = 1
	}
	if l.Channels == nil {
		l.Channels = map[string]store.OutboxSurfaceState{}
	}
	for k, ch := range l.Channels {
		if ch.Entries == nil {
			ch.Entries = map[string]store.OutboxEntry{}
			l.Channels[k] = ch
		}
	}
}

func (o *OpsStore) LoadOutboxLedger(ctx context.Context) (store.OutboxLedger, error) {
	if err := ctx.Err(); err != nil {
		return store.OutboxLedger{}, err
	}
	var out store.OutboxLedger
	err := o.inReadTx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = o.loadLedger(ctx, tx)
		return err
	})
	return out, err
}

// opxZeroSentinel is stored for an unset cursor UpdatedAt.
var opxZeroSentinel = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)

func (o *OpsStore) loadLedger(ctx context.Context, q opxQuerier) (store.OutboxLedger, error) {
	l := store.OutboxLedger{Version: 1, Channels: map[string]store.OutboxSurfaceState{}}
	rows, err := q.Query(ctx, `SELECT channel, cursor, updated_at FROM qm_core.outbox_channel_cursors`)
	if err != nil {
		return store.OutboxLedger{}, opxMapErr(err)
	}
	for rows.Next() {
		var (
			ch  string
			st  store.OutboxSurfaceState
			upd time.Time
		)
		if err := rows.Scan(&ch, &st.Cursor, &upd); err != nil {
			rows.Close()
			return store.OutboxLedger{}, opxMapErr(err)
		}
		st.UpdatedAt = opxScanTime(upd)
		st.Entries = map[string]store.OutboxEntry{}
		l.Channels[ch] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return store.OutboxLedger{}, opxMapErr(err)
	}
	rows, err = q.Query(ctx, `SELECT channel, item_id, last_reported_status, first_reported_at,
		last_reported_at, day_count, content_hash FROM qm_core.outbox_ledger_entries`)
	if err != nil {
		return store.OutboxLedger{}, opxMapErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			ch          string
			e           store.OutboxEntry
			first, last time.Time
		)
		if err := rows.Scan(&ch, &e.ItemID, &e.LastReportedStatus, &first, &last, &e.DayCount, &e.ContentHash); err != nil {
			return store.OutboxLedger{}, opxMapErr(err)
		}
		e.FirstReportedAt, e.LastReportedAt = opxScanTime(first), opxScanTime(last)
		st, ok := l.Channels[ch]
		if !ok {
			st = store.OutboxSurfaceState{Entries: map[string]store.OutboxEntry{}}
		}
		st.Entries[e.ItemID] = e
		l.Channels[ch] = st
	}
	if err := rows.Err(); err != nil {
		return store.OutboxLedger{}, opxMapErr(err)
	}
	return l, nil
}

func (o *OpsStore) saveLedger(ctx context.Context, tx pgx.Tx, ledger store.OutboxLedger) error {
	opxNormalizeLedger(&ledger)
	channels := slices.Sorted(maps.Keys(ledger.Channels))
	for _, ch := range channels {
		st := ledger.Channels[ch]
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.outbox_channel_cursors (channel, cursor, updated_at)
			VALUES ($1, $2, $3)
			ON CONFLICT (channel) DO UPDATE SET cursor = EXCLUDED.cursor, updated_at = EXCLUDED.updated_at`,
			ch, st.Cursor, opxLedgerTime(st.UpdatedAt)); err != nil {
			return err
		}
		items := slices.Sorted(maps.Keys(st.Entries))
		for _, key := range items {
			e := st.Entries[key]
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.outbox_ledger_entries (channel, item_id, last_reported_status,
					first_reported_at, last_reported_at, day_count, content_hash)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (channel, item_id) DO UPDATE SET
					last_reported_status = EXCLUDED.last_reported_status,
					first_reported_at = EXCLUDED.first_reported_at,
					last_reported_at = EXCLUDED.last_reported_at,
					day_count = EXCLUDED.day_count,
					content_hash = EXCLUDED.content_hash`,
				ch, key, e.LastReportedStatus, opxLedgerTime(e.FirstReportedAt), opxLedgerTime(e.LastReportedAt),
				e.DayCount, e.ContentHash); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM qm_core.outbox_ledger_entries
			WHERE channel = $1 AND NOT (item_id = ANY($2))`, ch, opxStrs(items)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM qm_core.outbox_ledger_entries WHERE NOT (channel = ANY($1))`, opxStrs(channels)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM qm_core.outbox_channel_cursors WHERE NOT (channel = ANY($1))`, opxStrs(channels))
	return err
}

func opxLedgerTime(t time.Time) time.Time {
	if t.IsZero() {
		return opxZeroSentinel
	}
	return opxTime(t)
}

func (o *OpsStore) SaveOutboxLedger(ctx context.Context, ledger store.OutboxLedger) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	return o.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "outbox-ledger"); err != nil {
			return err
		}
		return o.saveLedger(ctx, tx, ledger)
	})
}

func (o *OpsStore) WithOutboxLedgerLock(ctx context.Context, fn func(*store.OutboxLedger) (bool, error)) error {
	return o.withSessionLock(ctx, "outbox-ledger", false, "", func() error {
		l, err := o.LoadOutboxLedger(ctx)
		if err != nil {
			return err
		}
		dirty, err := fn(&l)
		if err != nil {
			return err
		}
		if dirty {
			return o.SaveOutboxLedger(ctx, l)
		}
		return nil
	})
}

// ---------------------------------------------------------------------------
// AutonomyOps (autonomy_config singleton + autonomy_leases + autonomy_breakers)
//
// LoadAutonomy reports ok=true only once SaveAutonomy has run, matching the
// legacy autonomy.json existence check. SetAutonomyStopped alone creates the
// singleton row with updated_at = '-infinity' as the "never saved" marker.

// opxAutonomyGlobalScope encodes the legacy empty-string global scope key ("")
// in qm_core.autonomy_leases and qm_core.autonomy_breakers so it satisfies the
// non-empty scope CHECK constraint without colliding with any valid task ID.
const opxAutonomyGlobalScope = "*"

func opxEncodeAutonomyScope(scope string) (string, error) {
	if scope == opxAutonomyGlobalScope {
		return "", fmt.Errorf("%w: autonomy scope %q is reserved", store.ErrInvalidInput, scope)
	}
	if scope == "" {
		return opxAutonomyGlobalScope, nil
	}
	return scope, nil
}

func opxDecodeAutonomyScope(scope string) string {
	if scope == opxAutonomyGlobalScope {
		return ""
	}
	return scope
}

func (o *OpsStore) LoadAutonomy(ctx context.Context) (store.AutonomyState, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.AutonomyState{}, false, err
	}
	var (
		st    store.AutonomyState
		found bool
	)
	err := o.inReadTx(ctx, func(tx pgx.Tx) error {
		var (
			level *int
			saved bool
		)
		err := tx.QueryRow(ctx, `SELECT level, updated_at > '-infinity'::timestamptz FROM qm_core.autonomy_config WHERE id = 1`).Scan(&level, &saved)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !saved) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		st = store.AutonomyState{Level: level}
		rows, err := tx.Query(ctx, `SELECT scope, level, until_at, prev_level FROM qm_core.autonomy_leases`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var (
				scope string
				l     store.AutonomyLease
				until time.Time
			)
			if err := rows.Scan(&scope, &l.Level, &until, &l.Prev); err != nil {
				rows.Close()
				return err
			}
			l.Until = opxScanTime(until)
			if st.Leases == nil {
				st.Leases = map[string]store.AutonomyLease{}
			}
			st.Leases[opxDecodeAutonomyScope(scope)] = l
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT scope, at, reason FROM qm_core.autonomy_breakers`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				scope string
				b     store.AutonomyBreaker
				at    time.Time
			)
			if err := rows.Scan(&scope, &at, &b.Reason); err != nil {
				return err
			}
			b.At = opxScanTime(at)
			if st.Breakers == nil {
				st.Breakers = map[string]store.AutonomyBreaker{}
			}
			st.Breakers[opxDecodeAutonomyScope(scope)] = b
		}
		return rows.Err()
	})
	if err != nil || !found {
		return store.AutonomyState{}, false, err
	}
	return st, true, nil
}

// SaveAutonomy replaces the level, leases and breakers atomically, preserving
// the independent emergency stop flag.
func (o *OpsStore) SaveAutonomy(ctx context.Context, st store.AutonomyState) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	return o.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "autonomy"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.autonomy_config (id, level, updated_at) VALUES (1, $1, now())
			ON CONFLICT (id) DO UPDATE SET level = EXCLUDED.level, updated_at = now()`, st.Level); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM qm_core.autonomy_leases`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM qm_core.autonomy_breakers`); err != nil {
			return err
		}
		for _, scope := range slices.Sorted(maps.Keys(st.Leases)) {
			l := st.Leases[scope]
			dbScope, err := opxEncodeAutonomyScope(scope)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO qm_core.autonomy_leases (scope, level, until_at, prev_level, updated_at)
				VALUES ($1, $2, $3, $4, now())`, dbScope, l.Level, opxLedgerTime(l.Until), l.Prev); err != nil {
				return err
			}
		}
		for _, scope := range slices.Sorted(maps.Keys(st.Breakers)) {
			b := st.Breakers[scope]
			dbScope, err := opxEncodeAutonomyScope(scope)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO qm_core.autonomy_breakers (scope, at, reason) VALUES ($1, $2, $3)`,
				dbScope, opxLedgerTime(b.At), b.Reason); err != nil {
				return err
			}
		}
		return nil
	})
}

func (o *OpsStore) IsAutonomyStopped(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	q, err := o.q()
	if err != nil {
		return false, err
	}
	var stopped bool
	err = q.QueryRow(ctx, `SELECT stopped FROM qm_core.autonomy_config WHERE id = 1`).Scan(&stopped)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return stopped, opxMapErr(err)
}

func (o *OpsStore) SetAutonomyStopped(ctx context.Context, stopped bool, at time.Time) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	var stoppedAt *time.Time
	if stopped {
		if at.IsZero() {
			at = o.now()
		}
		stoppedAt = opxNullTime(at)
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.autonomy_config (id, level, stopped, stopped_at, updated_at)
		VALUES (1, NULL, $1, $2, '-infinity'::timestamptz)
		ON CONFLICT (id) DO UPDATE SET stopped = EXCLUDED.stopped, stopped_at = EXCLUDED.stopped_at`,
		stopped, stoppedAt)
	return opxMapErr(err)
}

// ---------------------------------------------------------------------------
// JournalOps (append-only journal_entries)

func (o *OpsStore) AppendJournal(ctx context.Context, rec store.JournalRecord) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if rec.At.IsZero() {
		rec.At = o.now()
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.journal_entries (at, kind, task_id, class, action, amount, pass, text, verifier_context)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		opxTime(rec.At), rec.Kind, opxNullText(rec.Bead), rec.Class, rec.Action, rec.Amount, rec.Pass, rec.Text, rec.VerifierContext)
	return opxMapErr(err)
}

func (o *OpsStore) ReadJournal(ctx context.Context, since time.Time) ([]store.JournalRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT at, kind, COALESCE(task_id, ''), class, action, amount, pass, text, verifier_context
		FROM qm_core.journal_entries WHERE ($1::timestamptz IS NULL OR at >= $1) ORDER BY id`, opxNullSince(since))
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.JournalRecord
	for rows.Next() {
		var (
			r  store.JournalRecord
			at time.Time
		)
		if err := rows.Scan(&at, &r.Kind, &r.Bead, &r.Class, &r.Action, &r.Amount, &r.Pass, &r.Text, &r.VerifierContext); err != nil {
			return nil, opxMapErr(err)
		}
		r.At = opxScanTime(at)
		if r.At.IsZero() {
			continue
		}
		out = append(out, r)
	}
	return out, opxMapErr(rows.Err())
}

// ---------------------------------------------------------------------------
// CardOps (question_cards, append-only task_milestones)

func opxCheckTaskID(taskID string) error {
	if !store.ValidTaskID(taskID) {
		return fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, taskID)
	}
	return nil
}

func (o *OpsStore) GetQuestionCard(ctx context.Context, taskID string) (store.QuestionCard, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.QuestionCard{}, false, err
	}
	if err := opxCheckTaskID(taskID); err != nil {
		return store.QuestionCard{}, false, err
	}
	q, err := o.q()
	if err != nil {
		return store.QuestionCard{}, false, err
	}
	var raw []byte
	err = q.QueryRow(ctx, `SELECT card_json FROM qm_core.question_cards WHERE task_id = $1`, taskID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.QuestionCard{}, false, nil
	}
	if err != nil {
		return store.QuestionCard{}, false, opxMapErr(err)
	}
	var c store.QuestionCard
	if err := opxUnmarshal("question card for "+taskID, raw, &c); err != nil {
		return store.QuestionCard{}, false, err
	}
	if c.Version != 1 {
		return store.QuestionCard{}, false, fmt.Errorf("%w: question card for %s: unsupported version %d", store.ErrCorrupt, taskID, c.Version)
	}
	return c, true, nil
}

func (o *OpsStore) SaveQuestionCard(ctx context.Context, card store.QuestionCard) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckTaskID(card.Bead); err != nil {
		return err
	}
	if card.Version == 0 {
		card.Version = 1
	}
	if card.Version != 1 {
		return fmt.Errorf("%w: question card version %d is unsupported", store.ErrInvalidInput, card.Version)
	}
	raw, err := opxJSON(card)
	if err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.question_cards (task_id, version, hash, question, details, critical, class,
			class_reason, card_json, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now())
		ON CONFLICT (task_id) DO UPDATE SET version = EXCLUDED.version, hash = EXCLUDED.hash,
			question = EXCLUDED.question, details = EXCLUDED.details, critical = EXCLUDED.critical,
			class = EXCLUDED.class, class_reason = EXCLUDED.class_reason, card_json = EXCLUDED.card_json,
			created_at = EXCLUDED.created_at, updated_at = now()`,
		card.Bead, card.Version, card.Hash, card.Question, card.Details, card.Critical, card.Class,
		card.ClassReason, raw, opxLedgerTime(card.CreatedAt))
	return opxMapErr(err)
}

func (o *OpsStore) ClearQuestionCard(ctx context.Context, taskID string) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckTaskID(taskID); err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `DELETE FROM qm_core.question_cards WHERE task_id = $1`, taskID)
	return opxMapErr(err)
}

func (o *OpsStore) ListQuestionCards(ctx context.Context) ([]store.QuestionCard, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT card_json FROM qm_core.question_cards`)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.QuestionCard
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, opxMapErr(err)
		}
		var c store.QuestionCard
		if json.Unmarshal(raw, &c) == nil && c.Version == 1 {
			out = append(out, c)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, opxMapErr(err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bead < out[j].Bead })
	return out, nil
}

func (o *OpsStore) AppendMilestone(ctx context.Context, rec store.MilestoneRecord) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckTaskID(rec.Bead); err != nil {
		return err
	}
	if rec.Version == 0 {
		rec.Version = 1
	}
	if rec.At.IsZero() {
		rec.At = o.now()
	}
	var ev []byte
	if rec.Evidence != nil {
		var err error
		if ev, err = opxJSON(rec.Evidence); err != nil {
			return err
		}
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.task_milestones (task_id, version, phase, status, summary, evidence_json, at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		rec.Bead, rec.Version, rec.Phase, rec.Status, rec.Summary, ev, opxTime(rec.At))
	return opxMapErr(err)
}

func (o *OpsStore) ListMilestones(ctx context.Context, taskID string) ([]store.MilestoneRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := opxCheckTaskID(taskID); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT version, phase, status, summary, evidence_json, at
		FROM qm_core.task_milestones WHERE task_id = $1 AND phase <> '' ORDER BY id`, taskID)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.MilestoneRecord
	for rows.Next() {
		m := store.MilestoneRecord{Bead: taskID}
		var (
			ev []byte
			at time.Time
		)
		if err := rows.Scan(&m.Version, &m.Phase, &m.Status, &m.Summary, &ev, &at); err != nil {
			return nil, opxMapErr(err)
		}
		m.At = opxScanTime(at)
		if len(ev) > 0 {
			var e store.MilestoneEvidence
			if json.Unmarshal(ev, &e) == nil {
				m.Evidence = &e
			}
		}
		out = append(out, m)
	}
	return out, opxMapErr(rows.Err())
}

// ---------------------------------------------------------------------------
// MessageOps (worker_messages + append-only worker_message_events)

func (o *OpsStore) SaveMessage(ctx context.Context, msg store.WorkerMessage) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxSafeSegment(msg.ID); err != nil {
		return err
	}
	if msg.V == 0 {
		msg.V = store.ProtocolVersion
	}
	raw, err := opxJSON(msg)
	if err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.worker_messages (id, client_key, to_task_id, urgency, state, message_json,
			created_at, updated_at, delivered_at)
		VALUES ($1, $2, `+opxTaskRefExpr("$3")+`, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (id) DO UPDATE SET client_key = EXCLUDED.client_key, to_task_id = EXCLUDED.to_task_id,
			urgency = EXCLUDED.urgency, state = EXCLUDED.state, message_json = EXCLUDED.message_json,
			created_at = EXCLUDED.created_at, updated_at = EXCLUDED.updated_at, delivered_at = EXCLUDED.delivered_at`,
		msg.ID, opxNullText(msg.Key), msg.To.Bead, msg.Urgency, msg.State, raw,
		opxLedgerTime(msg.CreatedAt), opxLedgerTime(msg.UpdatedAt), opxNullTimePtr(msg.DeliveredAt))
	return opxMapErr(err)
}

func (o *OpsStore) GetMessage(ctx context.Context, id string) (store.WorkerMessage, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.WorkerMessage{}, false, err
	}
	if err := opxSafeSegment(id); err != nil {
		return store.WorkerMessage{}, false, err
	}
	q, err := o.q()
	if err != nil {
		return store.WorkerMessage{}, false, err
	}
	var raw []byte
	err = q.QueryRow(ctx, `SELECT message_json FROM qm_core.worker_messages WHERE id = $1`, id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.WorkerMessage{}, false, nil
	}
	if err != nil {
		return store.WorkerMessage{}, false, opxMapErr(err)
	}
	var m store.WorkerMessage
	if err := opxUnmarshal("message "+id, raw, &m); err != nil {
		return store.WorkerMessage{}, false, err
	}
	return m, true, nil
}

func (o *OpsStore) ListMessages(ctx context.Context) ([]store.WorkerMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT message_json FROM qm_core.worker_messages`)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.WorkerMessage
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, opxMapErr(err)
		}
		var m store.WorkerMessage
		if json.Unmarshal(raw, &m) == nil {
			out = append(out, m)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, opxMapErr(err)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (o *OpsStore) AppendMessageEvent(ctx context.Context, id string, ev store.WorkerMessageEvent) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxSafeSegment(id); err != nil {
		return err
	}
	if ev.At.IsZero() {
		ev.At = o.now()
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.worker_message_events (message_id, at, state, transport, reason, by_actor)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, opxTime(ev.At), ev.State, ev.Transport, ev.Reason, ev.By)
	return opxMapErr(err)
}

func (o *OpsStore) ListMessageEvents(ctx context.Context, id string) ([]store.WorkerMessageEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := opxSafeSegment(id); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT at, state, transport, reason, by_actor FROM qm_core.worker_message_events
		WHERE message_id = $1 AND state <> '' ORDER BY id`, id)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.WorkerMessageEvent
	for rows.Next() {
		var (
			e  store.WorkerMessageEvent
			at time.Time
		)
		if err := rows.Scan(&at, &e.State, &e.Transport, &e.Reason, &e.By); err != nil {
			return nil, opxMapErr(err)
		}
		e.At = opxScanTime(at)
		out = append(out, e)
	}
	return out, opxMapErr(rows.Err())
}

// ---------------------------------------------------------------------------
// SignalOps (append-only signals sequenced per (task, name))

func opxCheckSignalKey(taskID, name string) error {
	if err := opxCheckTaskID(taskID); err != nil {
		return err
	}
	return opxSafeSegment(name)
}

func (o *OpsStore) AppendSignal(ctx context.Context, rec store.SignalRecord) (store.SignalRecord, error) {
	if err := o.begin(ctx); err != nil {
		return store.SignalRecord{}, err
	}
	if err := opxCheckSignalKey(rec.Bead, rec.Name); err != nil {
		return store.SignalRecord{}, err
	}
	if rec.V == 0 {
		rec.V = store.ProtocolVersion
	}
	if rec.At.IsZero() {
		rec.At = o.now()
	}
	rec.At = opxTime(rec.At)
	rec.ExpiresAt = opxPtrFromNull(rec.ExpiresAt)
	var by []byte
	if rec.By != nil {
		var err error
		if by, err = opxJSON(rec.By); err != nil {
			return store.SignalRecord{}, err
		}
	}
	evidence := rec.Evidence
	if evidence == nil {
		evidence = []store.SignalEvidence{}
	}
	evRaw, err := opxJSON(evidence)
	if err != nil {
		return store.SignalRecord{}, err
	}
	err = o.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "signal:"+rec.Bead+"/"+rec.Name); err != nil {
			return err
		}
		if rec.Seq <= 0 {
			if err := tx.QueryRow(ctx, `SELECT COALESCE(max(seq), 0) + 1 FROM qm_core.signals
				WHERE task_id = $1 AND name = $2`, rec.Bead, rec.Name).Scan(&rec.Seq); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO qm_core.signals (signal_id, task_id, name, seq, value, source, by_json,
				evidence_json, note, expires_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			rec.ID, rec.Bead, rec.Name, rec.Seq, rec.Value, rec.Source, by, evRaw, rec.Note,
			rec.ExpiresAt, rec.At)
		return err
	})
	if err != nil {
		return store.SignalRecord{}, err
	}
	return rec, nil
}

func (o *OpsStore) querySignals(ctx context.Context, taskID, name, suffix string) ([]store.SignalRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := opxCheckSignalKey(taskID, name); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT signal_id, seq, value, source, by_json, evidence_json, note, expires_at, created_at
		FROM qm_core.signals WHERE task_id = $1 AND name = $2 `+suffix, taskID, name)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.SignalRecord
	for rows.Next() {
		r := store.SignalRecord{V: store.ProtocolVersion, Bead: taskID, Name: name}
		var (
			by, ev  []byte
			expires *time.Time
			at      time.Time
		)
		if err := rows.Scan(&r.ID, &r.Seq, &r.Value, &r.Source, &by, &ev, &r.Note, &expires, &at); err != nil {
			return nil, opxMapErr(err)
		}
		if len(by) > 0 {
			var a store.Actor
			if json.Unmarshal(by, &a) == nil {
				r.By = &a
			}
		}
		if len(ev) > 0 {
			_ = json.Unmarshal(ev, &r.Evidence)
			if len(r.Evidence) == 0 {
				r.Evidence = nil
			}
		}
		r.ExpiresAt = opxPtrFromNull(expires)
		r.At = opxScanTime(at)
		out = append(out, r)
	}
	return out, opxMapErr(rows.Err())
}

func (o *OpsStore) ListSignals(ctx context.Context, taskID, name string) ([]store.SignalRecord, error) {
	return o.querySignals(ctx, taskID, name, "ORDER BY id")
}

func (o *OpsStore) LatestSignal(ctx context.Context, taskID, name string) (store.SignalRecord, bool, error) {
	list, err := o.querySignals(ctx, taskID, name, "ORDER BY id DESC LIMIT 1")
	if err != nil || len(list) == 0 {
		return store.SignalRecord{}, false, err
	}
	return list[0], true, nil
}

// ---------------------------------------------------------------------------
// LeaseOps (resource_leases: fencing column is the monotonic fence counter,
// lease_json the current lease record; append-only resource_lease_events)

func opxCheckResource(resource string) error {
	if strings.TrimSpace(resource) == "" {
		return fmt.Errorf("%w: lease resource is required", store.ErrInvalidInput)
	}
	return nil
}

func (o *OpsStore) GetLease(ctx context.Context, resource string) (*store.ResourceLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := opxCheckResource(resource); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	var raw []byte
	err = q.QueryRow(ctx, `SELECT lease_json FROM qm_core.resource_leases WHERE resource = $1`, resource).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && len(raw) == 0) {
		return nil, nil
	}
	if err != nil {
		return nil, opxMapErr(err)
	}
	var l store.ResourceLease
	if err := json.Unmarshal(raw, &l); err != nil || l.ID == "" {
		return nil, fmt.Errorf("%w: lease record for %q", store.ErrCorrupt, resource)
	}
	return &l, nil
}

func (o *OpsStore) SaveLease(ctx context.Context, lease store.ResourceLease) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckResource(lease.Resource); err != nil {
		return err
	}
	if lease.V == 0 {
		lease.V = store.ProtocolVersion
	}
	raw, err := opxJSON(lease)
	if err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.resource_leases (resource, lease_id, holder_task_id, fencing, state, expires_at, lease_json, updated_at)
		VALUES ($1, $2, `+opxTaskRefExpr("$3")+`, 0, $4, $5, $6, now())
		ON CONFLICT (resource) DO UPDATE SET lease_id = EXCLUDED.lease_id, holder_task_id = EXCLUDED.holder_task_id,
			state = EXCLUDED.state, expires_at = EXCLUDED.expires_at, lease_json = EXCLUDED.lease_json, updated_at = now()`,
		lease.Resource, lease.ID, lease.Holder.Bead, lease.State, opxNullTime(lease.ExpiresAt), raw)
	return opxMapErr(err)
}

func (o *OpsStore) ListLeases(ctx context.Context) ([]store.ResourceLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT lease_json FROM qm_core.resource_leases WHERE lease_json IS NOT NULL`)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.ResourceLease
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, opxMapErr(err)
		}
		var l store.ResourceLease
		if json.Unmarshal(raw, &l) == nil && l.ID != "" {
			out = append(out, l)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, opxMapErr(err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Resource < out[j].Resource })
	return out, nil
}

func (o *OpsStore) ReadLeaseFence(ctx context.Context, resource string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := opxCheckResource(resource); err != nil {
		return 0, err
	}
	q, err := o.q()
	if err != nil {
		return 0, err
	}
	var n int64
	err = q.QueryRow(ctx, `SELECT fencing FROM qm_core.resource_leases WHERE resource = $1`, resource).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return n, opxMapErr(err)
}

// NextLeaseFence atomically increments the fence counter; it is monotonic even
// without WithLeaseLock.
func (o *OpsStore) NextLeaseFence(ctx context.Context, resource string) (int64, error) {
	if err := o.begin(ctx); err != nil {
		return 0, err
	}
	if err := opxCheckResource(resource); err != nil {
		return 0, err
	}
	q, err := o.q()
	if err != nil {
		return 0, err
	}
	var n int64
	err = q.QueryRow(ctx, `
		INSERT INTO qm_core.resource_leases (resource, fencing, updated_at) VALUES ($1, 1, now())
		ON CONFLICT (resource) DO UPDATE SET fencing = qm_core.resource_leases.fencing + 1, updated_at = now()
		RETURNING fencing`, resource).Scan(&n)
	return n, opxMapErr(err)
}

func (o *OpsStore) AppendLeaseEvent(ctx context.Context, resource string, ev store.ResourceLeaseEvent) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckResource(resource); err != nil {
		return err
	}
	if ev.V == 0 {
		ev.V = store.ProtocolVersion
	}
	if ev.At.IsZero() {
		ev.At = o.now()
	}
	ev.At = ev.At.UTC()
	raw, err := opxJSON(ev)
	if err != nil {
		return err
	}
	return o.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO qm_core.resource_leases (resource) VALUES ($1)
			ON CONFLICT (resource) DO NOTHING`, resource); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO qm_core.resource_lease_events (resource, at, event, lease_id, holder_task_id, fencing, payload_json)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			resource, opxTime(ev.At), ev.Event, ev.Lease, ev.Holder, max(ev.Fencing, 0), raw)
		return err
	})
}

func (o *OpsStore) ListLeaseEvents(ctx context.Context, resource string) ([]store.ResourceLeaseEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := opxCheckResource(resource); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT payload_json FROM qm_core.resource_lease_events WHERE resource = $1 ORDER BY id`, resource)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.ResourceLeaseEvent
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, opxMapErr(err)
		}
		var ev store.ResourceLeaseEvent
		if json.Unmarshal(raw, &ev) == nil {
			out = append(out, ev)
		}
	}
	return out, opxMapErr(rows.Err())
}

func (o *OpsStore) WithLeaseLock(ctx context.Context, resource string, fn func() error) error {
	if err := opxCheckResource(resource); err != nil {
		return err
	}
	return o.withSessionLock(ctx, "lease:"+resource, false, "", fn)
}

// ---------------------------------------------------------------------------
// WatchOps (watches; config_json holds the full watch record)

func (o *OpsStore) LoadWatches(ctx context.Context) ([]store.Watch, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT config_json FROM qm_core.watches`)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.Watch
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, opxMapErr(err)
		}
		var w store.Watch
		if err := opxUnmarshal("watch", raw, &w); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, opxMapErr(err)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// SaveWatches replaces the full watch set atomically.
func (o *OpsStore) SaveWatches(ctx context.Context, watches []store.Watch) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	return o.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "watches"); err != nil {
			return err
		}
		ids := make([]string, 0, len(watches))
		for _, w := range watches {
			if strings.TrimSpace(w.ID) == "" {
				return fmt.Errorf("%w: watch id is required", store.ErrInvalidInput)
			}
			raw, err := opxJSON(w)
			if err != nil {
				return err
			}
			ids = append(ids, w.ID)
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.watches (id, task_id, kind, status, config_json, next_check_at, created_at, updated_at)
				VALUES ($1, `+opxTaskRefExpr("$2")+`, $3, $4, $5, $6, $7, now())
				ON CONFLICT (id) DO UPDATE SET task_id = EXCLUDED.task_id, kind = EXCLUDED.kind,
					status = EXCLUDED.status, config_json = EXCLUDED.config_json,
					next_check_at = EXCLUDED.next_check_at, created_at = EXCLUDED.created_at, updated_at = now()`,
				w.ID, w.Bead, w.Kind, w.Status, raw, opxLedgerTime(w.NextCheck), opxLedgerTime(w.CreatedAt)); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `DELETE FROM qm_core.watches WHERE NOT (id = ANY($1))`, opxStrs(ids))
		return err
	})
}

func (o *OpsStore) WithWatchesLock(ctx context.Context, fn func() error) error {
	return o.withSessionLock(ctx, "watches", false, "", fn)
}

// ---------------------------------------------------------------------------
// TimerOps (timers)

func (o *OpsStore) GetTimer(ctx context.Context, id string) (store.Timer, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.Timer{}, false, err
	}
	if err := opxSafeSegment(id); err != nil {
		return store.Timer{}, false, err
	}
	list, err := o.queryTimers(ctx, `WHERE id = $1`, id)
	if err != nil || len(list) == 0 {
		return store.Timer{}, false, err
	}
	return list[0], true, nil
}

func (o *OpsStore) queryTimers(ctx context.Context, where string, args ...any) ([]store.Timer, error) {
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT id, COALESCE(task_id, ''), due_at, created_at, created_by, reason, status,
		fired_at, canceled_at FROM qm_core.timers `+where, args...)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.Timer
	for rows.Next() {
		t := store.Timer{V: 1}
		var (
			due, created    time.Time
			fired, canceled *time.Time
		)
		if err := rows.Scan(&t.ID, &t.Bead, &due, &created, &t.CreatedBy, &t.Reason, &t.Status, &fired, &canceled); err != nil {
			return nil, opxMapErr(err)
		}
		t.DueAt, t.CreatedAt = opxScanTime(due), opxScanTime(created)
		t.FiredAt, t.CanceledAt = opxPtrFromNull(fired), opxPtrFromNull(canceled)
		out = append(out, t)
	}
	return out, opxMapErr(rows.Err())
}

func (o *OpsStore) SaveTimer(ctx context.Context, t store.Timer) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxSafeSegment(t.ID); err != nil {
		return err
	}
	if t.V != 0 && t.V != 1 {
		return fmt.Errorf("%w: timer version %d is unsupported", store.ErrInvalidInput, t.V)
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.timers (id, task_id, due_at, status, reason, created_by, created_at, fired_at, canceled_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (id) DO UPDATE SET task_id = EXCLUDED.task_id, due_at = EXCLUDED.due_at,
			status = EXCLUDED.status, reason = EXCLUDED.reason, created_by = EXCLUDED.created_by,
			created_at = EXCLUDED.created_at, fired_at = EXCLUDED.fired_at, canceled_at = EXCLUDED.canceled_at`,
		t.ID, opxNullText(t.Bead), opxLedgerTime(t.DueAt), t.Status, t.Reason, t.CreatedBy,
		opxLedgerTime(t.CreatedAt), opxNullTimePtr(t.FiredAt), opxNullTimePtr(t.CanceledAt))
	return opxMapErr(err)
}

func (o *OpsStore) ListTimers(ctx context.Context) ([]store.Timer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := o.queryTimers(ctx, ``)
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].DueAt.Equal(out[j].DueAt) {
			return out[i].DueAt.Before(out[j].DueAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (o *OpsStore) DeleteTimer(ctx context.Context, id string) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxSafeSegment(id); err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `DELETE FROM qm_core.timers WHERE id = $1`, id)
	return opxMapErr(err)
}

func (o *OpsStore) WithTimersLock(ctx context.Context, fn func() error) error {
	return o.withSessionLock(ctx, "timers", false, "", fn)
}

// ---------------------------------------------------------------------------
// ScheduleOps (schedule_runs; state_json holds the full entry)

func (o *OpsStore) LoadScheduleState(ctx context.Context) (store.ScheduleState, error) {
	if err := ctx.Err(); err != nil {
		return store.ScheduleState{}, err
	}
	q, err := o.q()
	if err != nil {
		return store.ScheduleState{}, err
	}
	return o.loadSchedules(ctx, q)
}

func (o *OpsStore) loadSchedules(ctx context.Context, q opxQuerier) (store.ScheduleState, error) {
	st := store.ScheduleState{Version: 1, Schedules: map[string]store.ScheduleStateEntry{}}
	rows, err := q.Query(ctx, `SELECT name, state_json FROM qm_core.schedule_runs`)
	if err != nil {
		return store.ScheduleState{}, opxMapErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			name string
			raw  []byte
		)
		if err := rows.Scan(&name, &raw); err != nil {
			return store.ScheduleState{}, opxMapErr(err)
		}
		var e store.ScheduleStateEntry
		if err := opxUnmarshal("schedule "+name, raw, &e); err != nil {
			return store.ScheduleState{}, err
		}
		st.Schedules[name] = e
	}
	return st, opxMapErr(rows.Err())
}

func (o *OpsStore) saveSchedules(ctx context.Context, tx pgx.Tx, st store.ScheduleState) error {
	names := slices.Sorted(maps.Keys(st.Schedules))
	for _, name := range names {
		e := st.Schedules[name]
		raw, err := opxJSON(e)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.schedule_runs (name, last_eval_at, last_outcome, last_task_id, state_json, updated_at)
			VALUES ($1, $2, $3, `+opxTaskRefExpr("$4")+`, $5, now())
			ON CONFLICT (name) DO UPDATE SET last_eval_at = EXCLUDED.last_eval_at, last_outcome = EXCLUDED.last_outcome,
				last_task_id = EXCLUDED.last_task_id, state_json = EXCLUDED.state_json, updated_at = now()`,
			name, opxNullTime(e.LastFiredAt), e.LastOutcome, e.LastBeadID, raw); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `DELETE FROM qm_core.schedule_runs WHERE NOT (name = ANY($1))`, opxStrs(names))
	return err
}

func (o *OpsStore) SaveScheduleState(ctx context.Context, st store.ScheduleState) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	return o.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "schedules"); err != nil {
			return err
		}
		return o.saveSchedules(ctx, tx, st)
	})
}

// WithScheduleLock saves a dirty state even when fn fails, matching the legacy
// store, and joins both errors. Runs fn outside any database transaction so
// slow schedule executions cannot hit idle_in_transaction_session_timeout or
// starve the connection pool.
func (o *OpsStore) WithScheduleLock(ctx context.Context, fn func(*store.ScheduleState) (bool, error)) error {
	return o.withSessionLock(ctx, "schedules", false, "", func() error {
		st, err := o.LoadScheduleState(ctx)
		if err != nil {
			return err
		}
		dirty, fnErr := fn(&st)
		var saveErr error
		if dirty {
			saveErr = o.SaveScheduleState(ctx, st)
		}
		return errors.Join(fnErr, saveErr)
	})
}

// ---------------------------------------------------------------------------
// SnoozeOps (task_snoozes)

func (o *OpsStore) LoadSnoozeState(ctx context.Context) (store.SnoozeState, error) {
	if err := ctx.Err(); err != nil {
		return store.SnoozeState{}, err
	}
	q, err := o.q()
	if err != nil {
		return store.SnoozeState{}, err
	}
	return o.loadSnoozes(ctx, q)
}

func (o *OpsStore) loadSnoozes(ctx context.Context, q opxQuerier) (store.SnoozeState, error) {
	st := store.SnoozeState{Version: 1, Beads: map[string]store.SnoozeEntry{}}
	rows, err := q.Query(ctx, `SELECT task_id, until_at, created_at, task_updated_at, asked_hash, reason FROM qm_core.task_snoozes`)
	if err != nil {
		return store.SnoozeState{}, opxMapErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id             string
			e              store.SnoozeEntry
			until, created time.Time
			updated        *time.Time
		)
		if err := rows.Scan(&id, &until, &created, &updated, &e.Asked, &e.Reason); err != nil {
			return store.SnoozeState{}, opxMapErr(err)
		}
		e.Until, e.CreatedAt, e.BeadUpdated = opxScanTime(until), opxScanTime(created), opxFromNull(updated)
		st.Beads[id] = e
	}
	return st, opxMapErr(rows.Err())
}

func (o *OpsStore) saveSnoozes(ctx context.Context, tx pgx.Tx, st store.SnoozeState) error {
	ids := slices.Sorted(maps.Keys(st.Beads))
	for _, id := range ids {
		e := st.Beads[id]
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.task_snoozes (task_id, until_at, created_at, task_updated_at, asked_hash, reason)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (task_id) DO UPDATE SET until_at = EXCLUDED.until_at, created_at = EXCLUDED.created_at,
				task_updated_at = EXCLUDED.task_updated_at, asked_hash = EXCLUDED.asked_hash, reason = EXCLUDED.reason`,
			id, opxLedgerTime(e.Until), opxLedgerTime(e.CreatedAt), opxNullTime(e.BeadUpdated), e.Asked, e.Reason); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `DELETE FROM qm_core.task_snoozes WHERE NOT (task_id = ANY($1))`, opxStrs(ids))
	return err
}

func (o *OpsStore) SaveSnoozeState(ctx context.Context, st store.SnoozeState) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	return o.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "snooze"); err != nil {
			return err
		}
		return o.saveSnoozes(ctx, tx, st)
	})
}

func (o *OpsStore) MutateSnoozeState(ctx context.Context, now time.Time, fn func(*store.SnoozeState) error) error {
	if now.IsZero() {
		now = o.now()
	}
	return o.withSessionLock(ctx, "snooze", false, "", func() error {
		st, err := o.LoadSnoozeState(ctx)
		if err != nil {
			return err
		}
		for id, e := range st.Beads {
			if !now.Before(e.Until) {
				delete(st.Beads, id)
			}
		}
		if err := fn(&st); err != nil {
			return err
		}
		return o.SaveSnoozeState(ctx, st)
	})
}

// ---------------------------------------------------------------------------
// SourceHealthOps (source_health)

func (o *OpsStore) LoadSourceHealth(ctx context.Context) (store.SourceHealthState, error) {
	if err := ctx.Err(); err != nil {
		return store.SourceHealthState{}, err
	}
	q, err := o.q()
	if err != nil {
		return store.SourceHealthState{}, err
	}
	return o.loadSourceHealth(ctx, q)
}

func (o *OpsStore) loadSourceHealth(ctx context.Context, q opxQuerier) (store.SourceHealthState, error) {
	st := store.SourceHealthState{Version: 1, Sources: map[string]store.SourceHealth{}}
	rows, err := q.Query(ctx, `SELECT source, state, last_ok_at, last_error_at, last_error, consecutive_failures,
		bookmark_frozen FROM qm_core.source_health`)
	if err != nil {
		return store.SourceHealthState{}, opxMapErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			h         store.SourceHealth
			ok, errAt *time.Time
		)
		if err := rows.Scan(&h.Source, &h.State, &ok, &errAt, &h.LastError, &h.ConsecutiveFailures, &h.BookmarkFrozen); err != nil {
			return store.SourceHealthState{}, opxMapErr(err)
		}
		h.LastOKAt, h.LastErrorAt = opxPtrFromNull(ok), opxPtrFromNull(errAt)
		st.Sources[h.Source] = h
	}
	return st, opxMapErr(rows.Err())
}

func (o *OpsStore) saveSourceHealth(ctx context.Context, tx pgx.Tx, st store.SourceHealthState) error {
	keys := slices.Sorted(maps.Keys(st.Sources))
	for _, key := range keys {
		h := st.Sources[key]
		if h.Source != "" && h.Source != key {
			return fmt.Errorf("%w: source health key %q names source %q", store.ErrInvalidInput, key, h.Source)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.source_health (source, state, last_ok_at, last_error_at, last_error,
				consecutive_failures, bookmark_frozen, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now())
			ON CONFLICT (source) DO UPDATE SET state = EXCLUDED.state, last_ok_at = EXCLUDED.last_ok_at,
				last_error_at = EXCLUDED.last_error_at, last_error = EXCLUDED.last_error,
				consecutive_failures = EXCLUDED.consecutive_failures, bookmark_frozen = EXCLUDED.bookmark_frozen,
				updated_at = now()`,
			key, h.State, opxNullTimePtr(h.LastOKAt), opxNullTimePtr(h.LastErrorAt), h.LastError,
			h.ConsecutiveFailures, h.BookmarkFrozen); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `DELETE FROM qm_core.source_health WHERE NOT (source = ANY($1))`, opxStrs(keys))
	return err
}

func (o *OpsStore) SaveSourceHealth(ctx context.Context, st store.SourceHealthState) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	return o.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "source-health"); err != nil {
			return err
		}
		return o.saveSourceHealth(ctx, tx, st)
	})
}

func (o *OpsStore) UpdateSourceHealth(ctx context.Context, fn func(*store.SourceHealthState) (bool, error)) error {
	return o.withSessionLock(ctx, "source-health", false, "", func() error {
		st, err := o.LoadSourceHealth(ctx)
		if err != nil {
			return err
		}
		dirty, err := fn(&st)
		if err != nil {
			return err
		}
		if dirty {
			return o.SaveSourceHealth(ctx, st)
		}
		return nil
	})
}

// ---------------------------------------------------------------------------
// PlanOps (content-addressed execution_plans + append-only execution_plan_events)

func (o *OpsStore) SavePlan(ctx context.Context, digest string, plan store.ExecutionPlan) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxSafeSegment(digest); err != nil {
		return err
	}
	want, err := plan.Digest()
	if err != nil {
		return err
	}
	if want != digest {
		return fmt.Errorf("%w: plan digest mismatch (got %s, want %s)", store.ErrInvalidInput, digest, want)
	}
	raw, err := opxJSON(plan)
	if err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	// Plans are content-addressed and immutable once stored.
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.execution_plans (digest, task_id, actor, source, plan_json)
		VALUES ($1, `+opxTaskRefExpr("$2")+`, $3, $4, $5)
		ON CONFLICT (digest) DO NOTHING`, digest, plan.Bead, plan.Actor, plan.Source, raw)
	return opxMapErr(err)
}

func (o *OpsStore) GetPlan(ctx context.Context, digest string) (store.ExecutionPlan, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.ExecutionPlan{}, false, err
	}
	if err := opxSafeSegment(digest); err != nil {
		return store.ExecutionPlan{}, false, err
	}
	q, err := o.q()
	if err != nil {
		return store.ExecutionPlan{}, false, err
	}
	var raw []byte
	err = q.QueryRow(ctx, `SELECT plan_json FROM qm_core.execution_plans WHERE digest = $1`, digest).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ExecutionPlan{}, false, nil
	}
	if err != nil {
		return store.ExecutionPlan{}, false, opxMapErr(err)
	}
	var p store.ExecutionPlan
	if err := opxUnmarshal("plan "+digest, raw, &p); err != nil {
		return store.ExecutionPlan{}, false, err
	}
	if d, err := p.Digest(); err != nil || d != digest {
		return store.ExecutionPlan{}, false, fmt.Errorf("%w: plan %s digest mismatch", store.ErrCorrupt, digest)
	}
	return p, true, nil
}

func (o *OpsStore) ListPlanDigests(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT digest FROM qm_core.execution_plans`)
	if err != nil {
		return nil, opxMapErr(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, opxMapErr(err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Strings(out)
	return out, nil
}

func (o *OpsStore) AppendPlanEvent(ctx context.Context, digest string, ev store.PlanEvent) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxSafeSegment(digest); err != nil {
		return err
	}
	if ev.At.IsZero() {
		ev.At = o.now()
	}
	ev.At = ev.At.UTC()
	raw, err := opxJSON(ev)
	if err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO qm_core.execution_plan_events (digest, at, kind, payload_json)
		VALUES ($1, $2, $3, $4)`, digest, opxTime(ev.At), ev.Kind, raw)
	return opxMapErr(err)
}

func (o *OpsStore) ListPlanEvents(ctx context.Context, digest string) ([]store.PlanEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := opxSafeSegment(digest); err != nil {
		return nil, err
	}
	return opxListPayloads[store.PlanEvent](ctx, o, `SELECT payload_json FROM qm_core.execution_plan_events
		WHERE digest = $1 AND kind <> '' ORDER BY id`, digest)
}

func opxListPayloads[T any](ctx context.Context, o *OpsStore, sql string, args ...any) ([]T, error) {
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, opxMapErr(err)
		}
		var v T
		if json.Unmarshal(raw, &v) == nil {
			out = append(out, v)
		}
	}
	return out, opxMapErr(rows.Err())
}

// ---------------------------------------------------------------------------
// WorkflowOps (immutable workflows + append-only workflow_events)

func opxCheckWorkflowID(id string) error {
	if !store.ValidTaskID(id) {
		return fmt.Errorf("%w: invalid workflow id %q", store.ErrInvalidInput, id)
	}
	return nil
}

func (o *OpsStore) SaveWorkflow(ctx context.Context, spec store.WorkflowSpec) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckWorkflowID(spec.ID); err != nil {
		return err
	}
	if spec.Version == 0 {
		spec.Version = 1
	}
	want, err := spec.ComputeDigest()
	if err != nil {
		return err
	}
	if spec.Digest == "" {
		spec.Digest = want
	} else if spec.Digest != want {
		return fmt.Errorf("%w: workflow %s digest mismatch", store.ErrInvalidInput, spec.ID)
	}
	raw, err := opxJSON(spec)
	if err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	createdAt := spec.Created
	if createdAt.IsZero() {
		createdAt = o.now()
	}
	tag, err := q.Exec(ctx, `
		INSERT INTO qm_core.workflows (id, task_id, digest, spec_json, created_at)
		VALUES ($1, `+opxTaskRefExpr("$2")+`, $3, $4, $5)
		ON CONFLICT (id) DO NOTHING`, spec.ID, spec.Bead, spec.Digest, raw, opxTime(createdAt))
	if err != nil {
		return opxMapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: workflow %s already exists", store.ErrAlreadyExists, spec.ID)
	}
	return nil
}

func (o *OpsStore) GetWorkflow(ctx context.Context, id string) (store.WorkflowSpec, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.WorkflowSpec{}, false, err
	}
	if err := opxCheckWorkflowID(id); err != nil {
		return store.WorkflowSpec{}, false, err
	}
	q, err := o.q()
	if err != nil {
		return store.WorkflowSpec{}, false, err
	}
	var raw []byte
	err = q.QueryRow(ctx, `SELECT spec_json FROM qm_core.workflows WHERE id = $1`, id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.WorkflowSpec{}, false, nil
	}
	if err != nil {
		return store.WorkflowSpec{}, false, opxMapErr(err)
	}
	spec, err := opxDecodeWorkflow(id, raw)
	if err != nil {
		return store.WorkflowSpec{}, false, err
	}
	return spec, true, nil
}

func opxDecodeWorkflow(id string, raw []byte) (store.WorkflowSpec, error) {
	var spec store.WorkflowSpec
	if err := opxUnmarshal("workflow "+id, raw, &spec); err != nil {
		return store.WorkflowSpec{}, err
	}
	if spec.ID != id {
		return store.WorkflowSpec{}, fmt.Errorf("%w: workflow %s id mismatch (%s)", store.ErrCorrupt, id, spec.ID)
	}
	if want, err := spec.ComputeDigest(); err != nil || want != spec.Digest {
		return store.WorkflowSpec{}, fmt.Errorf("%w: workflow %s digest mismatch", store.ErrCorrupt, id)
	}
	return spec, nil
}

func (o *OpsStore) ListWorkflows(ctx context.Context) ([]store.WorkflowSpec, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT id, spec_json FROM qm_core.workflows`)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.WorkflowSpec
	for rows.Next() {
		var (
			id  string
			raw []byte
		)
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, opxMapErr(err)
		}
		if spec, err := opxDecodeWorkflow(id, raw); err == nil {
			out = append(out, spec)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, opxMapErr(err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (o *OpsStore) AppendWorkflowEvent(ctx context.Context, id string, ev store.WorkflowEvent) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckWorkflowID(id); err != nil {
		return err
	}
	if ev.At.IsZero() {
		ev.At = o.now()
	}
	ev.At = ev.At.UTC()
	raw, err := opxJSON(ev)
	if err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO qm_core.workflow_events (workflow_id, at, kind, payload_json)
		VALUES ($1, $2, $3, $4)`, id, opxTime(ev.At), ev.Kind, raw)
	return opxMapErr(err)
}

func (o *OpsStore) ListWorkflowEvents(ctx context.Context, id string) ([]store.WorkflowEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := opxCheckWorkflowID(id); err != nil {
		return nil, err
	}
	return opxListPayloads[store.WorkflowEvent](ctx, o, `SELECT payload_json FROM qm_core.workflow_events
		WHERE workflow_id = $1 AND kind <> '' ORDER BY id`, id)
}

// ---------------------------------------------------------------------------
// CouncilOps (councils keyed by task id; council_members is a derived index)

func (o *OpsStore) SaveCouncil(ctx context.Context, st store.CouncilState) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if !store.ValidTaskID(st.Bead) {
		return fmt.Errorf("%w: invalid council task id %q", store.ErrInvalidInput, st.Bead)
	}
	if st.Version == 0 {
		st.Version = 1
	}
	raw, err := opxJSON(st)
	if err != nil {
		return err
	}
	return o.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.councils (id, task_id, panel, phase, state_json, created_at, updated_at)
			VALUES ($1, `+opxTaskRefExpr("$1")+`, $2, $3, $4, $5, $6)
			ON CONFLICT (id) DO UPDATE SET task_id = EXCLUDED.task_id, panel = EXCLUDED.panel,
				phase = EXCLUDED.phase, state_json = EXCLUDED.state_json, updated_at = EXCLUDED.updated_at`,
			st.Bead, st.Panel, st.Phase, raw, opxLedgerTime(st.StartedAt), opxLedgerTime(st.UpdatedAt)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM qm_core.council_members WHERE council_id = $1`, st.Bead); err != nil {
			return err
		}
		for _, m := range st.Members {
			mraw, err := opxJSON(m)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.council_members (council_id, role, label, helper_task_id, status, member_json)
				VALUES ($1, $2, $3, `+opxTaskRefExpr("$4")+`, $5, $6)
				ON CONFLICT (council_id, role) DO UPDATE SET label = EXCLUDED.label,
					helper_task_id = EXCLUDED.helper_task_id, status = EXCLUDED.status, member_json = EXCLUDED.member_json`,
				st.Bead, m.Role, m.Label, m.HelperBead, m.Status, mraw); err != nil {
				return err
			}
		}
		return nil
	})
}

func (o *OpsStore) GetCouncil(ctx context.Context, id string) (store.CouncilState, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.CouncilState{}, false, err
	}
	if !store.ValidTaskID(id) {
		return store.CouncilState{}, false, fmt.Errorf("%w: invalid council task id %q", store.ErrInvalidInput, id)
	}
	q, err := o.q()
	if err != nil {
		return store.CouncilState{}, false, err
	}
	var raw []byte
	err = q.QueryRow(ctx, `SELECT state_json FROM qm_core.councils WHERE id = $1`, id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.CouncilState{}, false, nil
	}
	if err != nil {
		return store.CouncilState{}, false, opxMapErr(err)
	}
	var st store.CouncilState
	if err := opxUnmarshal("council "+id, raw, &st); err != nil {
		return store.CouncilState{}, false, err
	}
	return st, true, nil
}

func (o *OpsStore) ListCouncils(ctx context.Context) ([]store.CouncilState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := opxListPayloads[store.CouncilState](ctx, o, `SELECT state_json FROM qm_core.councils`)
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bead < out[j].Bead })
	return out, nil
}

// ---------------------------------------------------------------------------
// TapNonceOps (tap_used_nonces; signing keys never enter the database)

// ConsumeTapNonce prunes expired nonces and atomically records nonce. Expiry
// keeps the legacy whole-second granularity: a nonce is pruned once
// now.Unix() > expiresAt.Unix().
func (o *OpsStore) ConsumeTapNonce(ctx context.Context, nonce string, expiresAt, now time.Time) (bool, error) {
	if err := o.begin(ctx); err != nil {
		return false, err
	}
	nonce = strings.TrimSpace(nonce)
	if nonce == "" {
		return false, fmt.Errorf("%w: tap nonce is required", store.ErrInvalidInput)
	}
	if now.IsZero() {
		now = o.now()
	}
	nowSec := time.Unix(now.UTC().Unix(), 0).UTC()
	expSec := time.Unix(expiresAt.UTC().Unix(), 0).UTC()
	spent := false
	err := o.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM qm_core.tap_used_nonces WHERE expires_at < $1`, nowSec); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO qm_core.tap_used_nonces (nonce, expires_at, consumed_at)
			VALUES ($1, $2, $3) ON CONFLICT (nonce) DO NOTHING`, nonce, expSec, opxTime(now))
		if err != nil {
			return err
		}
		spent = tag.RowsAffected() == 0
		return nil
	})
	return spent, err
}

// ---------------------------------------------------------------------------
// NotifyOps, DesktopOps, InboxRunnerOps, DigestOps (singleton JSON documents)

func (o *OpsStore) loadSingleton(ctx context.Context, table, column string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	q, err := o.q()
	if err != nil {
		return nil, false, err
	}
	var raw []byte
	err = q.QueryRow(ctx, `SELECT `+column+` FROM qm_core.`+table+` WHERE id = 1`).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, opxMapErr(err)
	}
	return raw, true, nil
}

func (o *OpsStore) saveSingleton(ctx context.Context, table, column string, version *int, v any) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	raw, err := opxJSON(v)
	if err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	if version == nil {
		_, err = q.Exec(ctx, `INSERT INTO qm_core.`+table+` (id, `+column+`, updated_at) VALUES (1, $1, now())
			ON CONFLICT (id) DO UPDATE SET `+column+` = EXCLUDED.`+column+`, updated_at = now()`, raw)
	} else {
		_, err = q.Exec(ctx, `INSERT INTO qm_core.`+table+` (id, version, `+column+`, updated_at) VALUES (1, $1, $2, now())
			ON CONFLICT (id) DO UPDATE SET version = EXCLUDED.version, `+column+` = EXCLUDED.`+column+`, updated_at = now()`,
			*version, raw)
	}
	return opxMapErr(err)
}

func (o *OpsStore) LoadNotifyStatus(ctx context.Context) (store.NotifyStatusFile, error) {
	raw, ok, err := o.loadSingleton(ctx, "notify_deliveries", "state_json")
	if err != nil {
		return store.NotifyStatusFile{}, err
	}
	if !ok {
		return store.NotifyStatusFile{
			Version:  1,
			Sinks:    map[string]store.NotifySinkState{},
			Episodes: map[string]store.NotifyEpisode{},
		}, nil
	}
	var st store.NotifyStatusFile
	if err := opxUnmarshal("notify status", raw, &st); err != nil {
		return store.NotifyStatusFile{}, err
	}
	if st.Version != 1 {
		return store.NotifyStatusFile{}, fmt.Errorf("%w: unsupported notify status version %d", store.ErrCorrupt, st.Version)
	}
	if st.Sinks == nil {
		st.Sinks = map[string]store.NotifySinkState{}
	}
	if st.Episodes == nil {
		st.Episodes = map[string]store.NotifyEpisode{}
	}
	return st, nil
}

func (o *OpsStore) SaveNotifyStatus(ctx context.Context, st store.NotifyStatusFile) error {
	if st.Version == 0 {
		st.Version = 1
	}
	v := st.Version
	return o.saveSingleton(ctx, "notify_deliveries", "state_json", &v, st)
}

func (o *OpsStore) WithNotifyLock(ctx context.Context, fn func() error) error {
	return o.withSessionLock(ctx, "notify", false, "", fn)
}

func (o *OpsStore) LoadDesktopJournal(ctx context.Context) (store.DesktopJournal, error) {
	raw, ok, err := o.loadSingleton(ctx, "desktop_notifications", "journal_json")
	if err != nil {
		return store.DesktopJournal{}, err
	}
	if !ok {
		return store.DesktopJournal{Version: 1, Items: map[string]store.DesktopReceipt{}}, nil
	}
	var j store.DesktopJournal
	if err := opxUnmarshal("desktop notification journal", raw, &j); err != nil {
		return store.DesktopJournal{}, err
	}
	if j.Version != 1 || j.Items == nil {
		return store.DesktopJournal{}, fmt.Errorf("%w: invalid desktop notification journal", store.ErrCorrupt)
	}
	for _, r := range j.Items {
		switch r.State {
		case "detected", "attempting", "submitted", "failed", "unknown":
		default:
			return store.DesktopJournal{}, fmt.Errorf("%w: invalid desktop notification state %q", store.ErrCorrupt, r.State)
		}
		if r.Attempts < 0 || r.Attempts > opxDesktopMaxAttempts || r.Detected.IsZero() {
			return store.DesktopJournal{}, fmt.Errorf("%w: invalid desktop notification receipt", store.ErrCorrupt)
		}
	}
	return j, nil
}

func (o *OpsStore) SaveDesktopJournal(ctx context.Context, j store.DesktopJournal) error {
	if j.Version == 0 {
		j.Version = 1
	}
	if j.Items == nil {
		j.Items = map[string]store.DesktopReceipt{}
	}
	v := j.Version
	return o.saveSingleton(ctx, "desktop_notifications", "journal_json", &v, j)
}

func (o *OpsStore) WithDesktopLock(ctx context.Context, fn func() error) error {
	return o.withSessionLock(ctx, "desktop", true, "desktop notifications already reconciling", fn)
}

func (o *OpsStore) LoadInboxRunnerState(ctx context.Context) (store.InboxRunnerState, error) {
	st := store.InboxRunnerState{Version: 1, Attempts: map[string]store.InboxRunnerAttempt{}}
	raw, ok, err := o.loadSingleton(ctx, "inbox_runner_state", "state_json")
	if err != nil || !ok {
		return st, err
	}
	if err := opxUnmarshal("inbox runner state", raw, &st); err != nil {
		return store.InboxRunnerState{}, err
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Attempts == nil {
		st.Attempts = map[string]store.InboxRunnerAttempt{}
	}
	return st, nil
}

func (o *OpsStore) SaveInboxRunnerState(ctx context.Context, st store.InboxRunnerState) error {
	if st.Version == 0 {
		st.Version = 1
	}
	v := st.Version
	return o.saveSingleton(ctx, "inbox_runner_state", "state_json", &v, st)
}

func (o *OpsStore) LoadDigestState(ctx context.Context) (store.DigestState, bool, error) {
	raw, ok, err := o.loadSingleton(ctx, "digest_state", "state_json")
	if err != nil || !ok {
		return store.DigestState{}, false, err
	}
	var st store.DigestState
	if err := opxUnmarshal("digest state", raw, &st); err != nil {
		return store.DigestState{}, false, err
	}
	return st, true, nil
}

func (o *OpsStore) SaveDigestState(ctx context.Context, st store.DigestState) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	raw, err := opxJSON(st)
	if err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO qm_core.digest_state (id, at, state_json, updated_at) VALUES (1, $1, $2, now())
		ON CONFLICT (id) DO UPDATE SET at = EXCLUDED.at, state_json = EXCLUDED.state_json, updated_at = now()`,
		opxNullTime(st.At), raw)
	return opxMapErr(err)
}

// ---------------------------------------------------------------------------
// Layer2DecisionOps (layer2_decisions)

func opxCheckLayer2Hash(hash string) error {
	if !opxLayer2HashRE.MatchString(hash) {
		return fmt.Errorf("%w: invalid layer2 decision hash %q", store.ErrInvalidInput, hash)
	}
	return nil
}

func (o *OpsStore) queryLayer2(ctx context.Context, where string, args ...any) ([]store.Layer2Decision, error) {
	q, err := o.q()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT hash, dialog_json, answer_json, raised_count, raised_at, last_raised_at
		FROM qm_core.layer2_decisions `+where, args...)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.Layer2Decision
	for rows.Next() {
		var (
			d             store.Layer2Decision
			dialog, ans   []byte
			raised, lastR time.Time
		)
		if err := rows.Scan(&d.Hash, &dialog, &ans, &d.Raised, &raised, &lastR); err != nil {
			return nil, opxMapErr(err)
		}
		if err := opxUnmarshal("layer2 decision "+d.Hash, dialog, &d.Dialog); err != nil {
			return nil, err
		}
		if len(ans) > 0 && string(ans) != "null" {
			var a store.Layer2Answer
			if err := opxUnmarshal("layer2 decision answer "+d.Hash, ans, &a); err != nil {
				return nil, err
			}
			d.Answer = &a
		}
		d.RaisedAt, d.LastRaisedAt = opxScanTime(raised), opxScanTime(lastR)
		out = append(out, d)
	}
	return out, opxMapErr(rows.Err())
}

func (o *OpsStore) GetLayer2Decision(ctx context.Context, hash string) (store.Layer2Decision, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.Layer2Decision{}, false, err
	}
	if err := opxCheckLayer2Hash(hash); err != nil {
		return store.Layer2Decision{}, false, err
	}
	list, err := o.queryLayer2(ctx, `WHERE hash = $1`, hash)
	if err != nil || len(list) == 0 {
		return store.Layer2Decision{}, false, err
	}
	return list[0], true, nil
}

func (o *OpsStore) SaveLayer2Decision(ctx context.Context, d store.Layer2Decision) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckLayer2Hash(d.Hash); err != nil {
		return err
	}
	dialog, err := opxJSON(d.Dialog)
	if err != nil {
		return err
	}
	var ans []byte
	if d.Answer != nil {
		if ans, err = opxJSON(d.Answer); err != nil {
			return err
		}
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.layer2_decisions (hash, dialog_json, answer_json, raised_count, raised_at, last_raised_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (hash) DO UPDATE SET dialog_json = EXCLUDED.dialog_json, answer_json = EXCLUDED.answer_json,
			raised_count = EXCLUDED.raised_count, raised_at = EXCLUDED.raised_at, last_raised_at = EXCLUDED.last_raised_at`,
		d.Hash, dialog, ans, d.Raised, opxLedgerTime(d.RaisedAt), opxLedgerTime(d.LastRaisedAt))
	return opxMapErr(err)
}

func (o *OpsStore) ListLayer2Decisions(ctx context.Context) ([]store.Layer2Decision, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := o.queryLayer2(ctx, ``)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b store.Layer2Decision) int {
		if c := a.RaisedAt.Compare(b.RaisedAt); c != 0 {
			return c
		}
		return strings.Compare(a.Hash, b.Hash)
	})
	return out, nil
}

func (o *OpsStore) DeleteLayer2Decision(ctx context.Context, hash string) error {
	if err := o.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckLayer2Hash(hash); err != nil {
		return err
	}
	q, err := o.q()
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `DELETE FROM qm_core.layer2_decisions WHERE hash = $1`, hash)
	return opxMapErr(err)
}

// ---------------------------------------------------------------------------
// Delegation-wait idempotency housekeeping (qm_core.idempotency_keys)

const (
	// DelegationWaitIdempotencyFamily is the qm_core.idempotency_keys family
	// storing active delegation --wait deadline records.
	DelegationWaitIdempotencyFamily = "delegation-wait"

	// DefaultDelegationWaitSweepTTL is the default grace window after a wait
	// deadline (or creation/completion time for malformed or terminal records)
	// before a lingering pending delegation-wait row is swept.
	DefaultDelegationWaitSweepTTL = 15 * time.Minute

	// DefaultDelegationWaitSweepLimit bounds how many stale delegation-wait
	// rows one sweep pass deletes.
	DefaultDelegationWaitSweepLimit = 256

	// MaxDelegationWaitSweepLimit caps the batch size accepted by
	// SweepStaleDelegationWaits so a single sweep pass stays bounded.
	MaxDelegationWaitSweepLimit = 4096
)

const sweepStaleDelegationWaitsSQL = `
WITH candidates AS (
	SELECT k.family, k.client_key
	FROM qm_core.idempotency_keys k
	WHERE k.family = 'delegation-wait'
	  AND k.state = 'pending'
	  AND (
		CASE
			WHEN jsonb_typeof(k.result_json) = 'object'
			 AND jsonb_typeof(k.result_json->'deadline') = 'string'
			 AND (k.result_json->>'deadline') ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}[Tt][0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?([Zz]|[+-][0-9]{2}:[0-9]{2})$'
			 AND pg_input_is_valid(k.result_json->>'deadline', 'timestamptz')
			THEN CASE
				WHEN (k.result_json->>'deadline')::timestamptz = '0001-01-01T00:00:00Z'::timestamptz
				THEN k.created_at <= $1
				ELSE (k.result_json->>'deadline')::timestamptz <= $1
			END
			ELSE k.created_at <= $1
		END
		OR EXISTS (
			SELECT 1
			FROM qm_core.delegations d
			WHERE d.id = k.object_id
			  AND d.terminal = TRUE
			  AND COALESCE(d.finished_at, d.updated_at) <= $1
		)
	  )
	ORDER BY k.created_at ASC, k.client_key ASC
	LIMIT $2
	FOR UPDATE OF k SKIP LOCKED
)
DELETE FROM qm_core.idempotency_keys k
USING candidates c
WHERE k.family = c.family AND k.client_key = c.client_key`

// SweepStaleDelegationWaits deletes up to limit stale pending delegation-wait
// rows from qm_core.idempotency_keys and returns the count removed.
//
// A pending row in family 'delegation-wait' is eligible once cutoff = now - ttl
// has passed for:
//   - its RFC3339 deadline in result_json->>'deadline' (deadline <= cutoff),
//   - its created_at timestamp when result_json lacks a valid non-zero RFC3339
//     deadline (created_at <= cutoff), or
//   - its delegation's terminal timestamp when the delegation is already
//     terminal (COALESCE(finished_at, updated_at) <= cutoff).
//
// Active waits, done idempotency records, and rows belonging to other families
// are never modified. Zero ttl or limit select DefaultDelegationWaitSweepTTL
// and DefaultDelegationWaitSweepLimit; negative values or limits above
// MaxDelegationWaitSweepLimit return store.ErrInvalidInput.
func (o *OpsStore) SweepStaleDelegationWaits(ctx context.Context, now time.Time, ttl time.Duration, limit int) (int, error) {
	if err := o.begin(ctx); err != nil {
		return 0, err
	}
	if ttl < 0 {
		return 0, fmt.Errorf("%w: delegation wait sweep ttl must be non-negative", store.ErrInvalidInput)
	}
	if ttl == 0 {
		ttl = DefaultDelegationWaitSweepTTL
	}
	if limit < 0 || limit > MaxDelegationWaitSweepLimit {
		return 0, fmt.Errorf("%w: delegation wait sweep limit %d out of range (0..%d)", store.ErrInvalidInput, limit, MaxDelegationWaitSweepLimit)
	}
	if limit == 0 {
		limit = DefaultDelegationWaitSweepLimit
	}
	if now.IsZero() {
		now = o.now()
	}
	cutoff := opxTime(now.Add(-ttl))
	q, err := o.q()
	if err != nil {
		return 0, err
	}
	tag, err := q.Exec(ctx, sweepStaleDelegationWaitsSQL, cutoff, limit)
	if err != nil {
		return 0, opxMapErr(err)
	}
	return int(tag.RowsAffected()), nil
}
