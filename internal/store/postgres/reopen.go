package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// The restore/reopen barrier state machine.
//
//	fence ──► (record-frontier) ──► verify ──► release
//	  ▲                               │
//	  └────────── refused ◄───────────┘
//
// A barrier opens explicitly (Fence) or because the writer gate found the
// cluster incarnation changed (Verify opens it). While a barrier is open every
// writer connection is refused. Verify compares the store with the latest
// fresh frontier in the reopen journal and records verified or refused.
// Release re-runs that check and then, in one transaction, rotates the event
// epoch, bumps schema_epoch, raises the event sequence past the frontier,
// stops autonomy, drops autonomy leases, reapplies the frontier's breakers,
// records the tap nonce window, runs the restore hooks, checks every
// post-condition, rebinds the incarnation and marks the barrier released.
//
// Every step runs on the maintenance path: a cluster admin connection that the
// writer gate does not apply to. A healthy start never reaches any of this.

var (
	// ErrReopenRefused reports that verification or release refused to reopen
	// writers. The store stays fenced.
	ErrReopenRefused = errors.New("store reopen refused")
	// ErrNoBarrier reports that no barrier is open and none is needed.
	ErrNoBarrier = errors.New("no restore barrier is open")
)

// Barrier states.
const (
	BarrierFenced   = "fenced"
	BarrierRefused  = "refused"
	BarrierVerified = "verified"
	BarrierReleased = "released"
)

// Barrier open reasons.
const (
	BarrierReasonOperator           = "operator_fence"
	BarrierReasonIncarnationChanged = "incarnation_changed"
	BarrierReasonUnbound            = "incarnation_unbound"
)

const (
	reopenLockKey = "qm:store-reopen"
	// DefaultTapClockSkew widens the tap nonce window past the release to
	// cover tokens minted by a clock running slightly behind the server's.
	DefaultTapClockSkew = 2 * time.Minute
	// DefaultWriterDrainTimeout bounds how long Fence waits for terminated
	// writer sessions to exit.
	DefaultWriterDrainTimeout = 10 * time.Second
)

var reopenBarrierIDRE = regexp.MustCompile(`^rb-[0-9a-f]{16}$`)

// RestoreHookInput is what a RestoreHook sees.
type RestoreHookInput struct {
	BarrierID      string
	Live           Incarnation
	Bound          *Incarnation
	Frontier       Frontier
	FrontierSHA256 string
	Now            time.Time
	// Set for ApplyRestore only: the event log before and after rotation.
	PreviousEventLineage string
	PreviousEventEpoch   string
	EventLineage         string
	EventEpoch           string
	EventsHighWater      int64
}

// RestoreHook lets another restore-safety component take part in the
// barrier. VerifyRestore runs in the verification snapshot and again inside
// the release transaction before any effect; ApplyRestore runs inside the
// release transaction after the barrier's own effects and before its
// post-condition checks. Any error keeps writers fenced and rolls the release
// back. Hooks must not perform effects outside tx.
type RestoreHook interface {
	Name() string
	VerifyRestore(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error
	ApplyRestore(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error
}

// ReopenOptions configures a Reopener.
type ReopenOptions struct {
	// Journal is required for RecordFrontier, Verify and Release.
	Journal *ReopenJournal
	Hooks   []RestoreHook
	// VerifyEvidence must check independent physical recovery, authority and
	// receipt evidence under the same fence. Absence is not success.
	VerifyEvidence func(context.Context, pgx.Tx, RestoreHookInput) error
	CaptureArchive func(context.Context, Frontier) *ArchiveCoverage
	// TapTokenTTL is the longest validity of a tap token; Release requires it.
	TapTokenTTL time.Duration
	// TapClockSkew widens the tap nonce window (default DefaultTapClockSkew).
	TapClockSkew time.Duration
	// WriterDrainTimeout bounds Fence's wait for writers to exit.
	WriterDrainTimeout time.Duration
}

// Reopener runs the barrier state machine over a maintenance connection.
type Reopener struct {
	db   *DB
	opts ReopenOptions
	// afterReleaseCommit, when set (tests only), runs after the release
	// commits and before the nonce window is finished; an error stands in
	// for a crash between the two.
	afterReleaseCommit func() error
}

// NewReopener returns a Reopener over db, which must be a cluster admin
// connection for every mutating step.
func NewReopener(db *DB, opts ReopenOptions) (*Reopener, error) {
	if db == nil || db.pool == nil {
		return nil, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	if opts.TapClockSkew <= 0 {
		opts.TapClockSkew = DefaultTapClockSkew
	}
	if opts.WriterDrainTimeout <= 0 {
		opts.WriterDrainTimeout = DefaultWriterDrainTimeout
	}
	seen := map[string]bool{}
	for _, h := range opts.Hooks {
		if h == nil || strings.TrimSpace(h.Name()) == "" || seen[h.Name()] {
			return nil, fmt.Errorf("%w: restore hooks need unique non-empty names", store.ErrInvalidInput)
		}
		seen[h.Name()] = true
	}
	return &Reopener{db: db, opts: opts}, nil
}

// Barrier is one restore_barriers row.
type Barrier struct {
	ID                  string         `json:"id"`
	State               string         `json:"state"`
	Reason              string         `json:"reason"`
	Detail              string         `json:"detail,omitempty"`
	ObservedIncarnation Incarnation    `json:"observed_incarnation"`
	CapStamp            string         `json:"cap_stamp"`
	OriginalConnLimit   int32          `json:"original_connection_limit"`
	BoundIncarnation    *Incarnation   `json:"bound_incarnation,omitempty"`
	FrontierSHA256      string         `json:"frontier_sha256,omitempty"`
	OpenedAt            time.Time      `json:"opened_at"`
	UpdatedAt           time.Time      `json:"updated_at"`
	ReleasedAt          *time.Time     `json:"released_at,omitempty"`
	VerifyReport        *VerifyReport  `json:"verify_report,omitempty"`
	ReleaseReport       *ReleaseReport `json:"release_report,omitempty"`
}

// ReopenStatus is a read-only view of the barrier.
type ReopenStatus struct {
	Live               Incarnation          `json:"live"`
	Bound              *Incarnation         `json:"bound,omitempty"`
	IncarnationMatches bool                 `json:"incarnation_matches"`
	WritersAllowed     bool                 `json:"writers_allowed"`
	Gate               *RestoreBarrierError `json:"gate,omitempty"`
	OpenBarrier        *Barrier             `json:"open_barrier,omitempty"`
	LastReleased       *Barrier             `json:"last_released,omitempty"`
	WriterSessions     int                  `json:"writer_sessions"`
	EventLineage       string               `json:"event_lineage"`
	EventEpoch         string               `json:"event_epoch"`
	SchemaEpoch        int64                `json:"schema_epoch"`
	Journal            string               `json:"journal,omitempty"`
	Frontier           *FrontierStatus      `json:"frontier,omitempty"`
}

// FrontierStatus describes the latest journaled frontier.
type FrontierStatus struct {
	SHA256     string    `json:"sha256"`
	BarrierID  string    `json:"barrier_id"`
	RecordedAt time.Time `json:"recorded_at"`
	Fresh      bool      `json:"fresh"`
	Problem    string    `json:"problem,omitempty"`
}

// HookResult is one hook's outcome.
type HookResult struct {
	Name  string `json:"name"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// VerifyReport is the outcome of comparing the store with the frontier.
type VerifyReport struct {
	OK                 bool               `json:"ok"`
	BarrierID          string             `json:"barrier_id"`
	State              string             `json:"state"`
	CheckedAt          time.Time          `json:"checked_at"`
	Incarnation        Incarnation        `json:"incarnation"`
	FrontierSHA256     string             `json:"frontier_sha256,omitempty"`
	FrontierBarrierID  string             `json:"frontier_barrier_id,omitempty"`
	FrontierRecordedAt *time.Time         `json:"frontier_recorded_at,omitempty"`
	Failures           []string           `json:"failures,omitempty"`
	Tables             []TableMismatch    `json:"tables,omitempty"`
	Events             *EventsParity      `json:"events,omitempty"`
	Authority          *AuthorityParity   `json:"authority,omitempty"`
	Uncovered          *UncoveredInterval `json:"uncovered,omitempty"`
	Hooks              []HookResult       `json:"hooks,omitempty"`
}

// TapNonceWindow is the recorded tap nonce rejection window.
type TapNonceWindow struct {
	Pending bool      `json:"pending,omitempty"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	TTL     string    `json:"ttl"`
}

// ReleaseReport records what a release did.
type ReleaseReport struct {
	BarrierID          string         `json:"barrier_id"`
	ReleasedAt         time.Time      `json:"released_at"`
	FrontierSHA256     string         `json:"frontier_sha256"`
	Incarnation        Incarnation    `json:"incarnation"`
	PreviousBinding    *Incarnation   `json:"previous_binding,omitempty"`
	EventLineage       string         `json:"event_lineage"`
	PreviousEventEpoch string         `json:"previous_event_epoch"`
	EventEpoch         string         `json:"event_epoch"`
	SchemaEpoch        int64          `json:"schema_epoch"`
	EventSeqFloor      int64          `json:"event_seq_floor"`
	AutonomyStopped    bool           `json:"autonomy_stopped"`
	LeasesDropped      int64          `json:"leases_dropped"`
	BreakersReapplied  []string       `json:"breakers_reapplied,omitempty"`
	TapWindow          TapNonceWindow `json:"tap_window"`
	Hooks              []string       `json:"hooks,omitempty"`
	Checks             []string       `json:"checks"`
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func newBarrierID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "rb-" + hex.EncodeToString(b[:]), nil
}

func newReleaseEpoch(avoid ...string) (string, error) {
	for range 8 {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		ep := "ep-rb" + hex.EncodeToString(b[:])
		if !slices.Contains(avoid, ep) {
			return ep, nil
		}
	}
	return "", errors.New("mint rotated event epoch: no distinct value")
}

func (r *Reopener) requireAdmin(ctx context.Context, q pgx.Tx) error {
	var super, private bool
	if err := q.QueryRow(ctx, `SELECT current_setting('is_superuser') = 'on', inet_client_addr() IS NULL AND current_setting('listen_addresses') = ''`).Scan(&super, &private); err != nil {
		return err
	}
	if !super {
		return fmt.Errorf("%w: the reopen maintenance path requires the cluster admin role", store.ErrUnauthorized)
	}
	if !private {
		return fmt.Errorf("%w: reopen requires a local maintenance postmaster with TCP disabled", ErrReopenRefused)
	}
	return nil
}

func (r *Reopener) requireJournal() error {
	if r.opts.Journal == nil {
		return fmt.Errorf("%w: a reopen journal outside PGDATA is required", store.ErrInvalidInput)
	}
	return nil
}

// inTx runs fn in a REPEATABLE READ transaction under the reopen lock. The
// lock is a session lock taken before BEGIN, so the transaction's snapshot
// always sees whatever the previous holder committed.
func (r *Reopener) inTx(ctx context.Context, admin bool, fn func(tx pgx.Tx) error) error {
	pooled, err := r.db.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("%w: acquire reopen connection: %v", store.ErrUnavailable, err)
	}
	conn := pooled.Conn()
	locked := false
	defer func() {
		if locked {
			unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, uerr := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, reopenLockKey); uerr != nil {
				// Never hand back a pooled connection that may still hold the lock.
				_ = conn.Close(context.Background())
			}
		}
		pooled.Release()
	}()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, reopenLockKey); err != nil {
		return fmt.Errorf("%w: acquire reopen lock: %v", store.ErrUnavailable, err)
	}
	locked = true
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return fmt.Errorf("%w: begin reopen transaction: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if admin {
		if err := r.requireAdmin(ctx, tx); err != nil {
			return err
		}
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func readGate(ctx context.Context, tx pgx.Tx) (gateSnapshot, error) {
	snap, err := readGateSnapshot(ctx, tx)
	if err != nil {
		return gateSnapshot{}, fmt.Errorf("read restore barrier state (apply store migrations first): %w", err)
	}
	if snap.Live == nil || !snap.Live.valid() {
		return gateSnapshot{}, fmt.Errorf("%w: live cluster incarnation unavailable", store.ErrUnavailable)
	}
	return snap, nil
}

const barrierColumns = `id, state, reason, detail, observed_incarnation, cap_stamp, original_conn_limit, bound_incarnation, frontier_sha256,
	opened_at, updated_at, released_at, verify_report, release_report`

func scanBarrier(row pgx.Row) (Barrier, error) {
	var (
		b                     Barrier
		observed, bound       []byte
		verifyRaw, releaseRaw []byte
	)
	if err := row.Scan(&b.ID, &b.State, &b.Reason, &b.Detail, &observed, &b.CapStamp, &b.OriginalConnLimit, &bound, &b.FrontierSHA256,
		&b.OpenedAt, &b.UpdatedAt, &b.ReleasedAt, &verifyRaw, &releaseRaw); err != nil {
		return Barrier{}, err
	}
	if err := json.Unmarshal(observed, &b.ObservedIncarnation); err != nil {
		return Barrier{}, fmt.Errorf("%w: barrier %s observed incarnation: %v", store.ErrCorrupt, b.ID, err)
	}
	if len(bound) > 0 && string(bound) != "null" {
		var inc Incarnation
		if err := json.Unmarshal(bound, &inc); err != nil {
			return Barrier{}, fmt.Errorf("%w: barrier %s bound incarnation: %v", store.ErrCorrupt, b.ID, err)
		}
		b.BoundIncarnation = &inc
	}
	if len(verifyRaw) > 0 && string(verifyRaw) != "null" {
		var v VerifyReport
		if err := json.Unmarshal(verifyRaw, &v); err != nil {
			return Barrier{}, fmt.Errorf("%w: barrier %s verify report: %v", store.ErrCorrupt, b.ID, err)
		}
		b.VerifyReport = &v
	}
	if len(releaseRaw) > 0 && string(releaseRaw) != "null" {
		var rr ReleaseReport
		if err := json.Unmarshal(releaseRaw, &rr); err != nil {
			return Barrier{}, fmt.Errorf("%w: barrier %s release report: %v", store.ErrCorrupt, b.ID, err)
		}
		b.ReleaseReport = &rr
	}
	return b, nil
}

func openBarrierForUpdate(ctx context.Context, tx pgx.Tx) (*Barrier, error) {
	b, err := scanBarrier(tx.QueryRow(ctx, `SELECT `+barrierColumns+`
		FROM qm_core.restore_barriers WHERE state <> 'released' FOR UPDATE`))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read open restore barrier: %w", err)
	}
	return &b, nil
}

// ensureOpenBarrier returns the open barrier, opening one when the gate
// requires it (or when force is set, for an operator fence).
func ensureOpenBarrier(ctx context.Context, tx pgx.Tx, snap gateSnapshot, force bool, detail string) (*Barrier, bool, error) {
	open, err := openBarrierForUpdate(ctx, tx)
	if err != nil || open != nil {
		return open, false, err
	}
	reason := ""
	switch {
	case snap.Bound == nil:
		reason = BarrierReasonUnbound
	case !snap.Live.Equal(*snap.Bound):
		reason = BarrierReasonIncarnationChanged
	case force:
		reason = BarrierReasonOperator
	default:
		return nil, false, nil
	}
	id, err := newBarrierID()
	if err != nil {
		return nil, false, err
	}
	observed, _ := json.Marshal(snap.Live)
	var bound []byte
	if snap.Bound != nil {
		bound, _ = json.Marshal(snap.Bound)
	}
	b, err := scanBarrier(tx.QueryRow(ctx, `
		INSERT INTO qm_core.restore_barriers (id, state, reason, detail, observed_incarnation, bound_incarnation, original_conn_limit)
		VALUES ($1, 'fenced', $2, $3, $4::jsonb, $5::jsonb, (SELECT datconnlimit FROM pg_database WHERE datname=current_database()))
		RETURNING `+barrierColumns, id, reason, detail, string(observed), nullableJSON(bound)))
	if err != nil {
		return nil, false, fmt.Errorf("open restore barrier: %w", err)
	}
	return &b, true, nil
}

func nullableJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

func writerSessions(ctx context.Context, q pgx.Tx) (int, error) {
	var n int
	err := q.QueryRow(ctx, `
		SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND usename = ANY($1) AND pid <> pg_backend_pid()`,
		reopenGatedRoles).Scan(&n)
	return n, err
}

// ---------------------------------------------------------------------------
// Status
// ---------------------------------------------------------------------------

// Status reports the barrier state without changing anything.
func (r *Reopener) Status(ctx context.Context) (ReopenStatus, error) {
	var st ReopenStatus
	tx, err := r.db.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return st, fmt.Errorf("%w: begin status transaction: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	snap, err := readGate(ctx, tx)
	if err != nil {
		return st, err
	}
	st.Live, st.Bound = *snap.Live, snap.Bound
	st.IncarnationMatches = snap.Bound != nil && snap.Live.Equal(*snap.Bound)
	if gerr := evaluateGate(snap); gerr != nil {
		var rb *RestoreBarrierError
		if errors.As(gerr, &rb) {
			st.Gate = rb
		}
	} else {
		st.WritersAllowed = true
	}
	open, err := scanBarrier(tx.QueryRow(ctx, `SELECT `+barrierColumns+` FROM qm_core.restore_barriers WHERE state <> 'released'`))
	switch {
	case err == nil:
		st.OpenBarrier = &open
	case !errors.Is(err, pgx.ErrNoRows):
		return st, fmt.Errorf("read open restore barrier: %w", err)
	}
	last, err := scanBarrier(tx.QueryRow(ctx, `SELECT `+barrierColumns+` FROM qm_core.restore_barriers
		WHERE state = 'released' ORDER BY released_at DESC LIMIT 1`))
	switch {
	case err == nil:
		st.LastReleased = &last
	case !errors.Is(err, pgx.ErrNoRows):
		return st, fmt.Errorf("read last released barrier: %w", err)
	}
	if st.WriterSessions, err = writerSessions(ctx, tx); err != nil {
		return st, err
	}
	var installationID string
	if err := tx.QueryRow(ctx, `SELECT installation_id, schema_epoch FROM qm_core.store_identity WHERE id = 1`).Scan(&installationID, &st.SchemaEpoch); err != nil {
		return st, fmt.Errorf("read store identity: %w", err)
	}
	var lin, ep *string
	if err := tx.QueryRow(ctx, `SELECT lineage, epoch FROM qm_core.event_log_meta WHERE id = 1`).Scan(&lin, &ep); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return st, fmt.Errorf("read event log meta: %w", err)
	}
	if lin != nil {
		st.EventLineage, st.EventEpoch = *lin, *ep
	}
	if r.opts.Journal != nil {
		st.Journal = r.opts.Journal.Path()
		entries, jerr := r.opts.Journal.Entries()
		if jerr != nil {
			st.Frontier = &FrontierStatus{Problem: jerr.Error()}
		} else if f, idx, ferr := latestFrontier(entries, installationID); ferr == nil {
			fs := &FrontierStatus{SHA256: entries[idx].FrontierSHA256, BarrierID: f.BarrierID, RecordedAt: f.RecordedAt, Fresh: true}
			openID := ""
			if st.OpenBarrier != nil {
				openID = st.OpenBarrier.ID
			}
			if cerr := checkFrontierFresh(entries, idx, st.Live, openID); cerr != nil {
				fs.Fresh, fs.Problem = false, cerr.Error()
			}
			st.Frontier = fs
		}
	}
	return st, nil
}

// ---------------------------------------------------------------------------
// Fence
// ---------------------------------------------------------------------------

// Fence opens a barrier (or returns the open one), then terminates every
// writer session so pooled writers reconnect through the gate and are
// refused. It waits until no writer session remains.
func (r *Reopener) Fence(ctx context.Context, detail string) (Barrier, error) {
	var out Barrier
	err := r.inTx(ctx, true, func(tx pgx.Tx) error {
		snap, err := readGate(ctx, tx)
		if err != nil {
			return err
		}
		b, created, err := ensureOpenBarrier(ctx, tx, snap, true, strings.TrimSpace(detail))
		if err != nil {
			return err
		}
		out, err = r.bindDatabaseFence(ctx, tx, snap, *b, created)
		return err
	})
	if err != nil {
		return Barrier{}, err
	}
	// A crash between the cap commit and this drain is recoverable on the
	// bound source. Revalidate inside the lock; targets never author receipts.
	err = r.inTx(ctx, true, func(tx pgx.Tx) error {
		open, err := openBarrierForUpdate(ctx, tx)
		if err != nil {
			return err
		}
		if open == nil || open.ID != out.ID {
			return ErrNoBarrier
		}
		if err := r.terminateWriters(ctx, tx); err != nil {
			return err
		}
		if err := checkCapStamp(ctx, tx, open.CapStamp); err != nil {
			return err
		}
		if r.opts.Journal == nil {
			return nil
		}
		snap, err := readGate(ctx, tx)
		if err != nil {
			return err
		}
		if open.Reason != BarrierReasonOperator || snap.Bound == nil || !open.ObservedIncarnation.Equal(*snap.Live) || !snap.Bound.Equal(*snap.Live) || open.BoundIncarnation == nil || !open.BoundIncarnation.Equal(*snap.Live) {
			return nil
		}
		var installationID, lastRelease string
		if err := tx.QueryRow(ctx, `SELECT s.installation_id,b.barrier_id FROM qm_core.store_identity s JOIN qm_core.store_incarnation b USING(id) WHERE s.id=1`).Scan(&installationID, &lastRelease); err != nil {
			return err
		}
		return r.opts.Journal.ensureSourceFence(installationID, lastRelease, *open, *snap.Live)
	})
	if err != nil {
		return out, err
	}
	return out, nil
}

func (r *Reopener) terminateWriters(ctx context.Context, tx pgx.Tx) error {
	deadline := time.Now().Add(r.opts.WriterDrainTimeout)
	for {
		var remaining int
		if _, err := tx.Exec(ctx, "SELECT pg_stat_clear_snapshot()"); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			WITH k AS (
				SELECT pg_terminate_backend(s.pid) AS ok FROM pg_stat_activity s JOIN pg_roles r ON r.rolname=s.usename
				WHERE s.datname = current_database() AND NOT r.rolsuper AND s.backend_type='client backend'
			)
			SELECT count(*) FROM k`).Scan(&remaining); err != nil {
			return fmt.Errorf("terminate writer sessions: %w", err)
		}
		if remaining == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: %d writer session(s) still connected after %s", store.ErrBusy, remaining, r.opts.WriterDrainTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ---------------------------------------------------------------------------
// RecordFrontier
// ---------------------------------------------------------------------------

// RecordFrontier captures an exact frontier of the live store and journals it.
// It requires an open barrier, no writer session, and a store still bound to
// the live incarnation: a frontier is only meaningful on the incarnation that
// acknowledged the writes, never on a restored copy before it is released.
func (r *Reopener) RecordFrontier(ctx context.Context) (Frontier, string, error) {
	if err := r.requireJournal(); err != nil {
		return Frontier{}, "", err
	}
	var f Frontier
	err := r.inTx(ctx, true, func(tx pgx.Tx) error {
		snap, err := readGate(ctx, tx)
		if err != nil {
			return err
		}
		if snap.Bound == nil || !snap.Live.Equal(*snap.Bound) {
			return fmt.Errorf("%w: the live cluster is not the incarnation the store is bound to; a frontier must come from the incarnation that acknowledged the writes", ErrReopenRefused)
		}
		open, err := openBarrierForUpdate(ctx, tx)
		if err != nil {
			return err
		}
		if open == nil {
			return fmt.Errorf("%w: fence writers first (`store reopen fence`); a frontier taken while writers run is not a frontier", ErrReopenRefused)
		}
		if err := verifyDatabaseFence(ctx, tx); err != nil {
			return err
		}
		facts, err := collectStoreFacts(ctx, tx)
		if err != nil {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
			return err
		}
		f = newFrontier(facts, open.ID, now, *snap.Live)
		if err := checkCapStamp(ctx, tx, open.CapStamp); err != nil {
			return err
		}
		f.ConnectionLimit, f.CapStamp = open.OriginalConnLimit, open.CapStamp
		if r.opts.CaptureArchive != nil {
			f.Archive = r.opts.CaptureArchive(ctx, f)
		}
		if err := f.validate(); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			UPDATE qm_core.restore_barriers
			SET state = 'fenced', frontier_sha256 = '', verify_report = NULL, updated_at = now()
			WHERE id = $1`, open.ID)
		return err
	})
	if err != nil {
		return Frontier{}, "", err
	}
	sum, err := f.SHA256()
	if err != nil {
		return Frontier{}, "", err
	}
	inc := f.Incarnation
	if _, err := r.opts.Journal.Append(ReopenJournalEntry{
		Kind: JournalFrontier, InstallationID: f.InstallationID, BarrierID: f.BarrierID,
		FrontierSHA256: sum, Incarnation: &inc, Frontier: &f,
	}); err != nil {
		return Frontier{}, "", fmt.Errorf("journal frontier: %w", err)
	}
	return f, sum, nil
}

// ---------------------------------------------------------------------------
// Verify and Release
// ---------------------------------------------------------------------------

// freshFrontier loads the latest frontier for installationID and checks it is
// still fresh for a reopen of openBarrierID on live.
func (r *Reopener) freshFrontier(installationID string, live Incarnation, openBarrierID string) (Frontier, string, error) {
	entries, err := r.opts.Journal.Entries()
	if err != nil {
		return Frontier{}, "", err
	}
	f, idx, err := latestFrontier(entries, installationID)
	if err != nil {
		return Frontier{}, "", err
	}
	if err := f.validate(); err != nil {
		return Frontier{}, "", err
	}
	if err := checkFrontierFresh(entries, idx, live, openBarrierID); err != nil {
		return Frontier{}, "", err
	}
	return f, entries[idx].FrontierSHA256, nil
}

// evaluate compares the store with frontier f and runs every hook's
// VerifyRestore. It never writes.
func (r *Reopener) evaluate(ctx context.Context, tx pgx.Tx, b *Barrier, snap gateSnapshot, f Frontier, sum string, now time.Time) (VerifyReport, error) {
	rep := VerifyReport{
		BarrierID: b.ID, CheckedAt: now.UTC(), Incarnation: *snap.Live,
		FrontierSHA256: sum, FrontierBarrierID: f.BarrierID,
	}
	ra := f.RecordedAt
	rep.FrontierRecordedAt = &ra
	if !b.ObservedIncarnation.Equal(*snap.Live) || snap.Bound == nil || !snap.Bound.Equal(f.Incarnation) || now.Before(f.RecordedAt) {
		rep.Failures = append(rep.Failures, "restored binding or clock does not match the recorded source")
	}
	if err := checkCapStamp(ctx, tx, b.CapStamp); err != nil {
		rep.Failures = append(rep.Failures, err.Error())
	}
	if err := verifyDatabaseFence(ctx, tx); err != nil {
		rep.Failures = append(rep.Failures, err.Error())
	}
	facts, err := collectStoreFacts(ctx, tx)
	if err != nil {
		return rep, err
	}
	pr := compareFrontier(f, facts)
	rep.Failures = append(rep.Failures, pr.failures...)
	rep.Tables, rep.Uncovered = pr.tables, pr.uncovered
	rep.Events, rep.Authority = &pr.events, &pr.authority
	in := RestoreHookInput{BarrierID: b.ID, Live: *snap.Live, Bound: snap.Bound, Frontier: f, FrontierSHA256: sum, Now: now}
	if r.opts.VerifyEvidence == nil {
		rep.Failures = append(rep.Failures, "independent recovery evidence validator unavailable; release disabled")
	} else if len(rep.Failures) == 0 {
		if err := runHook(ctx, tx, r.opts.VerifyEvidence, in, false); err != nil {
			rep.Failures = append(rep.Failures, "independent recovery evidence: "+err.Error())
		}
	}
	for _, h := range r.opts.Hooks {
		hr := HookResult{Name: h.Name(), OK: true}
		if err := runHook(ctx, tx, h.VerifyRestore, in, false); err != nil {
			hr.OK, hr.Error = false, err.Error()
			rep.Failures = append(rep.Failures, "hook "+h.Name()+": "+err.Error())
		}
		rep.Hooks = append(rep.Hooks, hr)
	}
	rep.OK = len(rep.Failures) == 0
	rep.State = BarrierRefused
	if rep.OK {
		rep.State = BarrierVerified
	}
	return rep, nil
}

// runHook runs fn under a savepoint so a hook error never leaves tx aborted.
func runHook(ctx context.Context, tx pgx.Tx, fn func(context.Context, pgx.Tx, RestoreHookInput) error, in RestoreHookInput, apply bool) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if herr := fn(ctx, sp, in); herr != nil {
		_ = sp.Rollback(ctx)
		return herr
	}
	if !apply {
		return sp.Rollback(ctx)
	}
	return sp.Commit(ctx)
}

// Verify compares the store with the latest fresh frontier and records the
// outcome on the open barrier, opening one if the gate requires it. It
// returns ErrReopenRefused (with the report) when the store must stay fenced
// and ErrNoBarrier when writers are not fenced at all.
func (r *Reopener) Verify(ctx context.Context) (VerifyReport, error) {
	if err := r.requireJournal(); err != nil {
		return VerifyReport{}, err
	}
	var rep VerifyReport
	err := r.inTx(ctx, true, func(tx pgx.Tx) error {
		snap, err := readGate(ctx, tx)
		if err != nil {
			return err
		}
		b, _, err := ensureOpenBarrier(ctx, tx, snap, false, "")
		if err != nil {
			return err
		}
		if b == nil {
			return ErrNoBarrier
		}
		var now time.Time
		var installationID string
		if err := tx.QueryRow(ctx, `SELECT now(), (SELECT installation_id FROM qm_core.store_identity WHERE id = 1)`).Scan(&now, &installationID); err != nil {
			return err
		}
		f, sum, ferr := r.freshFrontier(installationID, *snap.Live, b.ID)
		if ferr != nil {
			rep = VerifyReport{OK: false, BarrierID: b.ID, State: BarrierRefused, CheckedAt: now.UTC(), Incarnation: *snap.Live,
				Failures: []string{ferr.Error()}}
		} else if rep, err = r.evaluate(ctx, tx, b, snap, f, sum, now); err != nil {
			return err
		}
		raw, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			UPDATE qm_core.restore_barriers
			SET state = $2, frontier_sha256 = $3, verify_report = $4::jsonb, updated_at = now()
			WHERE id = $1`, b.ID, rep.State, rep.FrontierSHA256, string(raw))
		return err
	})
	if err != nil {
		return rep, err
	}
	if !rep.OK {
		return rep, fmt.Errorf("%w: %s", ErrReopenRefused, strings.Join(rep.Failures, "; "))
	}
	return rep, nil
}

// Release reopens writers after a verified barrier. barrierID must name the
// open barrier. Everything below happens in one transaction, so a crash at
// any point leaves the store fenced and the release can simply be re-run.
func (r *Reopener) Release(ctx context.Context, barrierID string) (ReleaseReport, error) {
	if err := r.requireJournal(); err != nil {
		return ReleaseReport{}, err
	}
	if r.opts.TapTokenTTL <= 0 {
		return ReleaseReport{}, fmt.Errorf("%w: the tap token TTL is required to bound the tap nonce window", store.ErrInvalidInput)
	}
	barrierID = strings.TrimSpace(barrierID)
	var (
		rep            ReleaseReport
		installationID string
		alreadyDone    bool
	)
	err := r.inTx(ctx, true, func(tx pgx.Tx) error {
		snap, err := readGate(ctx, tx)
		if err != nil {
			return err
		}
		b, err := openBarrierForUpdate(ctx, tx)
		if err != nil {
			return err
		}
		if b == nil {
			done, derr := scanBarrier(tx.QueryRow(ctx, `SELECT `+barrierColumns+` FROM qm_core.restore_barriers WHERE id = $1`, barrierID))
			if derr == nil && done.State == BarrierReleased && done.ReleaseReport != nil && evaluateGate(snap) == nil {
				rep, alreadyDone = *done.ReleaseReport, true
				return nil
			}
			return fmt.Errorf("%w: barrier %s is not open (run `store reopen verify`)", ErrReopenRefused, barrierID)
		}
		if b.ID != barrierID {
			return fmt.Errorf("%w: the open barrier is %s, not %s", ErrReopenRefused, b.ID, barrierID)
		}
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT now(), (SELECT installation_id FROM qm_core.store_identity WHERE id = 1)`).Scan(&now, &installationID); err != nil {
			return err
		}
		if b.State != BarrierVerified || b.VerifyReport == nil || !b.VerifyReport.OK || !b.VerifyReport.Incarnation.Equal(*snap.Live) {
			return fmt.Errorf("%w: barrier %s is %s; run `store reopen verify` on this cluster first", ErrReopenRefused, b.ID, b.State)
		}
		f, sum, err := r.freshFrontier(installationID, *snap.Live, b.ID)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrReopenRefused, err)
		}
		if sum != b.FrontierSHA256 {
			return fmt.Errorf("%w: the latest frontier %s is not the one barrier %s verified (%s); verify again", ErrReopenRefused, sum, b.ID, b.FrontierSHA256)
		}
		// Re-check inside this transaction: nothing may have changed since Verify.
		check, err := r.evaluate(ctx, tx, b, snap, f, sum, now)
		if err != nil {
			return err
		}
		if !check.OK {
			return fmt.Errorf("%w: %s", ErrReopenRefused, strings.Join(check.Failures, "; "))
		}
		rep, err = r.applyRelease(ctx, tx, b, snap, f, sum, now)
		if err != nil {
			return err
		}
		// Last operation before COMMIT. A failed validator or safety hook does
		// not consume the frontier. An uncertain commit DOES: never use that
		// frontier again, even on another restored copy.
		live := *snap.Live
		_, err = r.opts.Journal.Append(ReopenJournalEntry{
			Kind: JournalReleaseIntent, InstallationID: installationID, BarrierID: b.ID, FrontierSHA256: sum, Incarnation: &live,
		})
		return err
	})
	if err != nil {
		return ReleaseReport{}, err
	}
	// Only a transaction *after* the writer release committed can observe a
	// safe upper endpoint for the nonce window. Until then no overlapping
	// token can be spent, even across a slow COMMIT or process crash.
	if r.afterReleaseCommit != nil && !alreadyDone {
		if err := r.afterReleaseCommit(); err != nil {
			return rep, err
		}
	}
	rep, err = r.finishTapWindow(ctx, rep)
	if err != nil {
		return rep, fmt.Errorf("writer barrier committed; nonce exclusion remains fail-closed: %w", err)
	}
	if alreadyDone {
		return rep, nil
	}
	inc := rep.Incarnation
	if _, err := r.opts.Journal.Append(ReopenJournalEntry{
		Kind: JournalReleased, InstallationID: installationID, BarrierID: rep.BarrierID, FrontierSHA256: rep.FrontierSHA256, Incarnation: &inc,
	}); err != nil {
		return rep, fmt.Errorf("barrier %s is released but journaling the completion failed (the recorded intent already marks the frontier used): %w", rep.BarrierID, err)
	}
	return rep, nil
}

// applyRelease performs the release effects and checks every post-condition.
func (r *Reopener) applyRelease(ctx context.Context, tx pgx.Tx, b *Barrier, snap gateSnapshot, f Frontier, sum string, now time.Time) (ReleaseReport, error) {
	live := *snap.Live
	rep := ReleaseReport{BarrierID: b.ID, FrontierSHA256: sum, Incarnation: live, PreviousBinding: snap.Bound}

	// 1. Rotate the event epoch so every cursor minted before the release
	//    expires, whatever position it holds.
	var prevLineage, prevEpoch *string
	if err := tx.QueryRow(ctx, `SELECT lineage, epoch FROM qm_core.event_log_meta WHERE id = 1 FOR UPDATE`).Scan(&prevLineage, &prevEpoch); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return rep, fmt.Errorf("lock event log meta: %w", err)
	}
	if prevEpoch != nil {
		rep.PreviousEventEpoch = *prevEpoch
	}
	newEpoch, err := newReleaseEpoch(rep.PreviousEventEpoch, f.EventEpoch)
	if err != nil {
		return rep, err
	}
	lineage := f.EventLineage
	if prevLineage != nil && *prevLineage != "" {
		lineage = *prevLineage
	}
	if lineage == "" {
		var lb [8]byte
		if _, err := rand.Read(lb[:]); err != nil {
			return rep, err
		}
		lineage = "lin-" + hex.EncodeToString(lb[:])
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.event_log_meta (id, lineage, epoch) VALUES (1, $1, $2)
		ON CONFLICT (id) DO UPDATE SET lineage = EXCLUDED.lineage, epoch = EXCLUDED.epoch, updated_at = now()`,
		lineage, newEpoch); err != nil {
		return rep, fmt.Errorf("rotate event epoch: %w", err)
	}
	rep.EventLineage, rep.EventEpoch = lineage, newEpoch

	// 2. Bump the store schema epoch.
	var prevSchemaEpoch int64
	if err := tx.QueryRow(ctx, `SELECT schema_epoch FROM qm_core.store_identity WHERE id = 1 FOR UPDATE`).Scan(&prevSchemaEpoch); err != nil {
		return rep, fmt.Errorf("lock store identity: %w", err)
	}
	if err := tx.QueryRow(ctx, `UPDATE qm_core.store_identity SET schema_epoch = schema_epoch + 1 WHERE id = 1 RETURNING schema_epoch`).Scan(&rep.SchemaEpoch); err != nil {
		return rep, fmt.Errorf("bump schema epoch: %w", err)
	}

	// 3. Exact parity requires the restored sequence to have reached every
	// acknowledged position. Do not use setval (it survives a rollback).
	seqName, err := eventSeqName(ctx, tx)
	if err != nil {
		return rep, err
	}
	if err := tx.QueryRow(ctx, "SELECT CASE WHEN is_called THEN last_value ELSE last_value-1 END FROM "+seqName).Scan(&rep.EventSeqFloor); err != nil {
		return rep, err
	}
	if rep.EventSeqFloor < f.EventsMaxSeq {
		return rep, fmt.Errorf("%w: event sequence behind frontier", ErrReopenRefused)
	}

	// 4. Autonomy fails closed: stop it, drop every lease (a lease revoked
	//    after the backup would otherwise come back), and reapply the
	//    frontier's breakers.
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.autonomy_config (id, level, stopped, stopped_at, updated_at)
		VALUES (1, NULL, true, now(), now())
		ON CONFLICT (id) DO UPDATE SET stopped = true, stopped_at = now(), updated_at = now()`); err != nil {
		return rep, fmt.Errorf("stop autonomy: %w", err)
	}
	rep.AutonomyStopped = true
	rep.LeasesDropped, err = revertRestoreLeases(ctx, tx)
	if err != nil {
		return rep, err
	}
	for _, scope := range sortedKeys(f.AutonomyBreakers) {
		br := f.AutonomyBreakers[scope]
		tag, err := tx.Exec(ctx, `INSERT INTO qm_core.autonomy_breakers (scope, at, reason) VALUES ($1, $2, $3) ON CONFLICT (scope) DO NOTHING`,
			scope, br.At, br.Reason)
		if err != nil {
			return rep, fmt.Errorf("reapply breaker %s: %w", scope, err)
		}
		if tag.RowsAffected() > 0 {
			rep.BreakersReapplied = append(rep.BreakersReapplied, scope)
		}
	}

	// 5. Reject tap nonces whose validity overlaps the uncovered interval:
	//    from the last write the store holds through the release.
	var lastWrite *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT GREATEST(
			(SELECT max(created_at) FROM qm_core.events),
			(SELECT max(updated_at) FROM qm_core.tasks),
			(SELECT max(at) FROM qm_core.journal_entries))`).Scan(&lastWrite); err != nil {
		return rep, fmt.Errorf("read last write time: %w", err)
	}
	start := f.RecordedAt
	if lastWrite != nil && lastWrite.Before(start) {
		start = *lastWrite
	}
	var window TapNonceWindow
	if err := tx.QueryRow(ctx, `
		INSERT INTO qm_core.tap_nonce_windows (barrier_id, window_start, window_end, token_ttl)
		VALUES ($1, $2, NULL, $3::interval)
		RETURNING window_start, token_ttl::text`,
		b.ID, start, pgInterval(r.opts.TapTokenTTL)).Scan(&window.Start, &window.TTL); err != nil {
		return rep, fmt.Errorf("record tap nonce window: %w", err)
	}
	window.Start, window.Pending = window.Start.UTC(), true
	rep.TapWindow = window

	// 6. Restore hooks.
	in := RestoreHookInput{
		BarrierID: b.ID, Live: live, Bound: snap.Bound, Frontier: f, FrontierSHA256: sum, Now: now,
		PreviousEventEpoch: rep.PreviousEventEpoch, EventLineage: lineage, EventEpoch: newEpoch,
		EventsHighWater: max(f.EventsMaxSeq, rep.EventSeqFloor),
	}
	if prevLineage != nil {
		in.PreviousEventLineage = *prevLineage
	}
	for _, h := range r.opts.Hooks {
		if err := runHook(ctx, tx, h.ApplyRestore, in, true); err != nil {
			return rep, fmt.Errorf("%w: hook %s: %v", ErrReopenRefused, h.Name(), err)
		}
		rep.Hooks = append(rep.Hooks, h.Name())
	}

	// 7. Rebind and close the barrier.
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.store_incarnation (id, system_identifier, timeline_id, anchor_oid, barrier_id, bound_at)
		VALUES (1, $1, $2, $3, $4, now())
		ON CONFLICT (id) DO UPDATE SET system_identifier = EXCLUDED.system_identifier,
			timeline_id = EXCLUDED.timeline_id, anchor_oid = EXCLUDED.anchor_oid,
			barrier_id = EXCLUDED.barrier_id, bound_at = EXCLUDED.bound_at`,
		live.SystemIdentifier, live.TimelineID, live.AnchorOID, b.ID); err != nil {
		return rep, fmt.Errorf("rebind store incarnation: %w", err)
	}
	rep.ReleasedAt = now.UTC()

	// 8. Post-conditions, checked on the release path itself before commit.
	checks, err := checkReleasePostconditions(ctx, tx, b.ID, f, rep, prevSchemaEpoch, live)
	if err != nil {
		return rep, fmt.Errorf("%w: post-condition failed: %v", ErrReopenRefused, err)
	}
	rep.Checks = checks
	// Never restore a policy wider than either the recorded source or the
	// target's pre-fence limit. Unknown/zero policy stays closed.
	limit := f.ConnectionLimit
	if b.OriginalConnLimit >= 0 && (limit < 0 || b.OriginalConnLimit < limit) {
		limit = b.OriginalConnLimit
	}
	if limit == 0 {
		return rep, fmt.Errorf("%w: pre-fence connection policy did not admit writers", ErrReopenRefused)
	}
	if err := setDatabaseConnectionLimit(ctx, tx, limit); err != nil {
		return rep, err
	}

	raw, err := json.Marshal(rep)
	if err != nil {
		return rep, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE qm_core.restore_barriers
		SET state = 'released', released_at = now(), updated_at = now(), release_report = $2::jsonb
		WHERE id = $1`, b.ID, string(raw)); err != nil {
		return rep, fmt.Errorf("mark barrier released: %w", err)
	}
	var after gateSnapshot
	if after, err = readGate(ctx, tx); err != nil {
		return rep, err
	}
	if gerr := evaluateGate(after); gerr != nil {
		return rep, fmt.Errorf("%w: writer gate still closed after release: %v", ErrReopenRefused, gerr)
	}
	return rep, nil
}

func checkReleasePostconditions(ctx context.Context, tx pgx.Tx, barrierID string, f Frontier, rep ReleaseReport, prevSchemaEpoch int64, live Incarnation) ([]string, error) {
	var checks []string
	var epoch string
	if err := tx.QueryRow(ctx, `SELECT epoch FROM qm_core.event_log_meta WHERE id = 1`).Scan(&epoch); err != nil {
		return checks, err
	}
	if epoch != rep.EventEpoch || epoch == rep.PreviousEventEpoch || epoch == f.EventEpoch {
		return checks, fmt.Errorf("event epoch %q was not rotated away from %q/%q", epoch, rep.PreviousEventEpoch, f.EventEpoch)
	}
	checks = append(checks, "event_epoch_rotated")
	var schemaEpoch int64
	if err := tx.QueryRow(ctx, `SELECT schema_epoch FROM qm_core.store_identity WHERE id = 1`).Scan(&schemaEpoch); err != nil {
		return checks, err
	}
	if schemaEpoch != prevSchemaEpoch+1 {
		return checks, fmt.Errorf("schema_epoch %d, want %d", schemaEpoch, prevSchemaEpoch+1)
	}
	checks = append(checks, "schema_epoch_bumped")
	seqName, err := eventSeqName(ctx, tx)
	if err != nil {
		return checks, err
	}
	var next int64
	if err := tx.QueryRow(ctx, `
		SELECT CASE WHEN is_called THEN last_value + 1 ELSE last_value END FROM `+seqName).Scan(&next); err != nil {
		return checks, fmt.Errorf("read event sequence: %w", err)
	}
	if next <= f.EventsMaxSeq {
		return checks, fmt.Errorf("next event seq %d would reissue frontier seq %d", next, f.EventsMaxSeq)
	}
	checks = append(checks, "event_seq_past_frontier")
	var stopped bool
	var leases int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT stopped FROM qm_core.autonomy_config WHERE id = 1), false),
		(SELECT count(*) FROM qm_core.autonomy_leases)`).Scan(&stopped, &leases); err != nil {
		return checks, err
	}
	if !stopped || leases != 0 {
		return checks, fmt.Errorf("autonomy stopped=%v with %d lease(s)", stopped, leases)
	}
	checks = append(checks, "autonomy_stopped", "autonomy_leases_dropped")
	for _, scope := range sortedKeys(f.AutonomyBreakers) {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM qm_core.autonomy_breakers WHERE scope = $1)`, scope).Scan(&ok); err != nil {
			return checks, err
		}
		if !ok {
			return checks, fmt.Errorf("breaker %s is missing", scope)
		}
	}
	d, err := digestOneTable(ctx, tx, (pgx.Identifier{"qm_core", "autonomy_breakers"}).Sanitize())
	if err != nil {
		return checks, err
	}
	if d != f.Tables["qm_core.autonomy_breakers"] {
		return checks, errors.New("reapplied circuit breakers differ from the exact source digest")
	}
	checks = append(checks, "autonomy_breakers_present")
	// The window has no upper endpoint yet; even a future synthetic token
	// must be refused until a subsequent transaction observes this commit.
	sp, err := tx.Begin(ctx)
	if err != nil {
		return checks, err
	}
	var inside, after int64
	probe := func(exp string) (int64, error) {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return 0, err
		}
		tag, err := sp.Exec(ctx, `
			INSERT INTO qm_core.tap_used_nonces (nonce, expires_at)
			SELECT $1, `+exp+` FROM qm_core.tap_nonce_windows WHERE barrier_id = $2
			ON CONFLICT (nonce) DO NOTHING`, "reopen-probe-"+hex.EncodeToString(b[:]), barrierID)
		if err != nil {
			return 0, err
		}
		return tag.RowsAffected(), nil
	}
	inside, err = probe(`window_start + token_ttl / 2`)
	if err == nil {
		after, err = probe(`clock_timestamp() + token_ttl + interval '1 day'`)
	}
	if rerr := sp.Rollback(ctx); err == nil {
		err = rerr
	}
	if err != nil {
		return checks, fmt.Errorf("probe tap nonce window: %w", err)
	}
	if inside != 0 || after != 0 {
		return checks, fmt.Errorf("tap nonce window probe: inside accepted=%d after accepted=%d", inside, after)
	}
	checks = append(checks, "tap_nonce_window_enforced")
	var bound Incarnation
	if err := tx.QueryRow(ctx, `SELECT system_identifier, timeline_id, anchor_oid FROM qm_core.store_incarnation WHERE id = 1`).
		Scan(&bound.SystemIdentifier, &bound.TimelineID, &bound.AnchorOID); err != nil {
		return checks, err
	}
	if !bound.Equal(live) {
		return checks, fmt.Errorf("store bound to %s, live is %s", bound, live)
	}
	checks = append(checks, "incarnation_rebound")
	return checks, nil
}

// eventSeqName returns the quoted, schema-qualified name of the identity
// sequence behind qm_core.events.seq, as the catalog reports it.
func eventSeqName(ctx context.Context, tx pgx.Tx) (string, error) {
	var name *string
	if err := tx.QueryRow(ctx, `SELECT pg_get_serial_sequence('qm_core.events', 'seq')`).Scan(&name); err != nil {
		return "", fmt.Errorf("resolve event sequence: %w", err)
	}
	if name == nil || *name == "" {
		return "", fmt.Errorf("%w: qm_core.events.seq has no sequence", store.ErrCorrupt)
	}
	return *name, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// pgInterval renders d as a PostgreSQL interval literal in microseconds.
func pgInterval(d time.Duration) string {
	return fmt.Sprintf("%d microseconds", d.Microseconds())
}
