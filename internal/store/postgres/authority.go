package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// AuthorityStore implements waitauthority.StorageBackend over the normalized
// qm_auth.* tables plus the authority-owned columns of qm_core.tasks.
//
// Every RunTx executes as one PostgreSQL transaction connected as qm_authority:
//
//	BEGIN -> pg_advisory_xact_lock(installation) -> SELECT installations FOR UPDATE
//	-> load normalized state (authority task rows locked FOR NO KEY UPDATE)
//	-> fn(tx) over an in-memory working copy
//	-> pre-seal hook stages changed rows + commit_pos CAS + SET CONSTRAINTS ALL IMMEDIATE
//	   + exact reload round-trip check BEFORE Witness.AppendCommit
//	-> Witness.AppendCommit -> COMMIT.
//
// The storage-level close gate is qm_core.guard_task_lifecycle(): a task row can
// only enter status = 'closed' as qm_authority, with an incremented
// close_admissions and a qm_auth.close_proofs row for the current incarnation.
// This store writes that proof row in the same transaction as the transition;
// no other role (and no raw SQL caller without a matching proof) can close a task.
//
// The rollback-independent waitauthority.Witness is deliberately NOT stored here.
// A table inside PGDATA cannot prove that PGDATA itself was not restored to an
// older snapshot, so the Engine keeps sealing every commit against a Witness that
// lives in a separate failure domain; this store only records the committed
// state root and commit log so restore verification can compare the two.
type AuthorityStore struct {
	db                    *DB
	pool                  *pgxpool.Pool
	installationID        string
	lockKey               string
	faultAdmin            *pgxpool.Pool
	totalProtectedLookups atomic.Int64
}

var _ waitauthority.StorageBackend = (*AuthorityStore)(nil)

var (
	// ErrAuthorityRole indicates the authority store was opened on a connection
	// whose current_user is not qm_authority.
	ErrAuthorityRole = errors.New("postgres authority store requires role qm_authority")
	// ErrAuthorityRoundTrip indicates the normalized rows written for a
	// transaction do not reload to exactly the committed in-memory state, so the
	// transaction is rolled back rather than letting storage and witness diverge.
	ErrAuthorityRoundTrip = errors.New("postgres authority normalized round-trip mismatch")
	// ErrAuthorityUnsupported indicates a state change the normalized schema
	// cannot represent (deletions, unrepresentable values, unknown close path).
	ErrAuthorityUnsupported = errors.New("postgres authority unsupported state change")
)

// AuthorityOption configures an AuthorityStore.
type AuthorityOption func(*AuthorityStore)

// WithFaultInjectionAdmin supplies a superuser pool used ONLY by
// ReplaceStateForFaultInjection to simulate an out-of-band PGDATA restore in
// qualification tests. Production stores never set it.
func WithFaultInjectionAdmin(pool *pgxpool.Pool) AuthorityOption {
	return func(s *AuthorityStore) { s.faultAdmin = pool }
}

func authorityInstallationLockKey(installationID string) string {
	return "quartermaster:wait_authority:" + installationID
}

// NewAuthorityStore binds an AuthorityStore to installationID on db, which must
// be connected as qm_authority.
func NewAuthorityStore(ctx context.Context, db *DB, installationID string, opts ...AuthorityOption) (*AuthorityStore, error) {
	if db == nil || db.Pool() == nil {
		return nil, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	if !waitauthority.ValidateIdentifier(installationID) {
		return nil, fmt.Errorf("%w: invalid installation_id %q", store.ErrInvalidInput, installationID)
	}
	var who string
	if err := db.Pool().QueryRow(ctx, `SELECT current_user`).Scan(&who); err != nil {
		return nil, fmt.Errorf("%w: query current_user: %v", store.ErrUnavailable, err)
	}
	if who != RoleAuthority {
		return nil, fmt.Errorf("%w (connected as %q)", ErrAuthorityRole, who)
	}
	s := &AuthorityStore{
		db:             db,
		pool:           db.Pool(),
		installationID: installationID,
		lockKey:        authorityInstallationLockKey(installationID),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s, nil
}

// InstallationID returns the installation this store is bound to.
func (s *AuthorityStore) InstallationID() string { return s.installationID }

// TotalProtectedLookups reports cumulative protected lookups across RunTx calls.
func (s *AuthorityStore) TotalProtectedLookups() int64 { return s.totalProtectedLookups.Load() }

// ResetProtectedLookups resets the cumulative protected lookup counter.
func (s *AuthorityStore) ResetProtectedLookups() { s.totalProtectedLookups.Store(0) }

// SeedSnapshot initializes the installation row and writes snap into the
// normalized tables in one transaction. It refuses an already initialized
// installation and verifies an exact round trip before committing.
func (s *AuthorityStore) SeedSnapshot(ctx context.Context, snap *waitauthority.StateSnapshot) error {
	if snap == nil {
		return fmt.Errorf("%w: nil snapshot", store.ErrInvalidInput)
	}
	if snap.Meta.InstallationID != s.installationID {
		return fmt.Errorf("%w: snapshot installation %q != store installation %q", store.ErrInvalidInput, snap.Meta.InstallationID, s.installationID)
	}
	want := snap.Clone()
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("%w: begin seed tx: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := authLock(ctx, tx, authSeedLockKey); err != nil {
		return err
	}
	if err := authLock(ctx, tx, s.lockKey); err != nil {
		return err
	}
	var existingID string
	err = tx.QueryRow(ctx, `SELECT installation_id FROM qm_auth.installations LIMIT 1`).Scan(&existingID)
	if err == nil {
		return fmt.Errorf("%w: database already initialized for installation %q", store.ErrConflict, existingID)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("check installation: %w", err)
	}
	if err := authInsertInstallation(ctx, tx, want); err != nil {
		return err
	}
	empty := waitauthority.NewStateSnapshot(want.Meta)
	if err := authWriteEntities(ctx, tx, empty, want, true); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return fmt.Errorf("validate deferred constraints: %w", err)
	}
	if err := authVerifyRoundTrip(ctx, tx, s.installationID, want); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%w: commit seed tx: %v", store.ErrUnavailable, err)
	}
	return nil
}

// Snapshot returns the committed state, or nil when it cannot be loaded.
func (s *AuthorityStore) Snapshot() *waitauthority.StateSnapshot {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	snap, err := s.LoadSnapshot(ctx)
	if err != nil {
		return nil
	}
	return snap
}

// LoadSnapshot reads the committed state in one consistent read-only transaction.
func (s *AuthorityStore) LoadSnapshot(ctx context.Context) (*waitauthority.StateSnapshot, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("%w: begin snapshot tx: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	return authLoadSnapshot(ctx, tx, s.installationID, false)
}

// RunTx executes fn inside one serialized PostgreSQL transaction (see the type
// documentation). Pre-seal rejection rolls back. After sealing, only a
// confirmed COMMIT may clear the independent pending marker.
func (s *AuthorityStore) RunTx(ctx context.Context, fn func(tx waitauthority.StoreTx) error) error {
	return s.runTx(ctx, fn, pgx.Tx.Commit)
}

func (s *AuthorityStore) runTx(ctx context.Context, fn func(waitauthority.StoreTx) error, commit func(pgx.Tx, context.Context) error) error {
	return s.runTxWith(ctx, func(stx waitauthority.StoreTx, _ pgx.Tx) error { return fn(stx) }, commit)
}

func (s *AuthorityStore) runTxWith(ctx context.Context, fn func(waitauthority.StoreTx, pgx.Tx) error, commit func(pgx.Tx, context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("%w: begin authority tx: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if err := authLock(ctx, tx, s.lockKey); err != nil {
		return err
	}
	before, err := authLoadSnapshot(ctx, tx, s.installationID, true)
	if err != nil {
		return err
	}
	mtx := waitauthority.NewSealingTx(before.Clone())
	var storedRoot string
	if err := tx.QueryRow(ctx, `SELECT state_root FROM qm_auth.installations WHERE installation_id=$1`, s.installationID).Scan(&storedRoot); err != nil {
		return err
	}
	if storedRoot != mtx.PrevStateRoot() {
		return fmt.Errorf("%w: saved authority root differs from normalized state", store.ErrCorrupt)
	}
	defer mtx.Finish(false)
	var stagedSnap *waitauthority.StateSnapshot
	mtx.SetPreSealHook(func(hookCtx context.Context, snap *waitauthority.StateSnapshot) error {
		if snap.Equal(before) {
			return nil
		}
		if err := authCommitWorkingState(hookCtx, tx, s.installationID, before, snap, mtx.ReplayedCommits()); err != nil {
			return authPreSealProtocolError(err)
		}
		stagedSnap = snap
		return nil
	})
	fnErr := fn(mtx, tx)
	s.totalProtectedLookups.Add(mtx.ProtectedLookups())
	if fnErr != nil {
		return fnErr
	}

	after := mtx.Snapshot()
	if err := authFinalizeWorkingState(ctx, tx, s.installationID, before, stagedSnap, after, mtx.ReplayedCommits()); err != nil {
		return err
	}
	if err := commit(tx, ctx); err != nil {
		return fmt.Errorf("%w: commit authority tx: %v", store.ErrUnavailable, err)
	}
	return mtx.Finish(true)
}

func authFinalizeWorkingState(ctx context.Context, q authQuerier, installationID string, before, stagedSnap, after *waitauthority.StateSnapshot, replayed []waitauthority.WitnessCommitRecord) error {
	if stagedSnap != nil {
		if !after.Equal(stagedSnap) {
			return fmt.Errorf("%w: authority state mutated after pre-seal validation", ErrAuthorityUnsupported)
		}
		return nil
	}
	if after.Equal(before) {
		return nil
	}
	return authCommitWorkingState(ctx, q, installationID, before, after, replayed)
}

func authCommitWorkingState(ctx context.Context, q authQuerier, installationID string, before, after *waitauthority.StateSnapshot, replayed []waitauthority.WitnessCommitRecord) error {
	if after.Meta.InstallationID != installationID {
		return fmt.Errorf("%w: installation_id cannot change (%q -> %q)", ErrAuthorityUnsupported, installationID, after.Meta.InstallationID)
	}
	if len(replayed) > 0 {
		if err := authApplyReplayedCommits(ctx, q, before, after, replayed); err != nil {
			return err
		}
	} else {
		if err := authWriteEntities(ctx, q, before, after, false); err != nil {
			return err
		}
		if err := authUpdateInstallation(ctx, q, before, after, true); err != nil {
			return err
		}
	}
	if _, err := q.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return fmt.Errorf("validate deferred constraints: %w", err)
	}
	return authVerifyRoundTrip(ctx, q, installationID, after)
}

// authPreSealProtocolError maps a pre-seal staging failure into a structured
// ProtocolError (never setting witness_commit_failed) so deterministic SQL,
// constraint, or round-trip rejections abort cleanly before Witness.AppendCommit
// and leave the installation ACTIVE.
func authPreSealProtocolError(err error) *waitauthority.ProtocolError {
	if errors.Is(err, store.ErrUnavailable) {
		return waitauthority.NewError(waitauthority.CodeUnavailable, map[string]any{
			"reason": "storage_unavailable",
		}, "Storage unavailable before witness seal: %v", err)
	}
	if errors.Is(err, store.ErrConflict) {
		return waitauthority.NewError(waitauthority.CodeInvalidTransition, map[string]any{
			"reason": "storage_conflict",
		}, "Storage conflict before witness seal: %v", err)
	}
	if errors.Is(err, store.ErrNotFound) {
		return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
			"reason": "storage_not_found",
		}, "Storage row missing before witness seal: %v", err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "42501" {
			return waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
				"reason":   "storage_close_gate_rejected",
				"sqlstate": pgErr.Code,
			}, "Storage close gate rejected transition before witness seal: %v", err)
		}
		if strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23") {
			return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
				"reason":   "storage_constraint_rejected",
				"sqlstate": pgErr.Code,
			}, "Storage constraint rejected transition before witness seal: %v", err)
		}
	}
	if errors.Is(err, ErrAuthorityUnsupported) || errors.Is(err, ErrAuthorityRoundTrip) || errors.Is(err, store.ErrInvalidInput) {
		return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
			"reason": "storage_validation_rejected",
		}, "Storage validation rejected transition before witness seal: %v", err)
	}
	return waitauthority.NewError(waitauthority.CodeUnavailable, map[string]any{
		"reason": "storage_preseal_failed",
	}, "Storage staging failed before witness seal: %v", err)
}

// ReplaceStateForFaultInjection simulates an out-of-band restore of PGDATA to
// snap (for example restoring an older filesystem snapshot) without going
// through ApplyWait: triggers are bypassed, commit log rows after snap's
// commit_pos are dropped, and every qm_auth row is rewritten. It requires the
// superuser pool supplied by WithFaultInjectionAdmin and exists only so
// restore-continuity qualification can run against real storage.
func (s *AuthorityStore) ReplaceStateForFaultInjection(ctx context.Context, snap *waitauthority.StateSnapshot) error {
	if s.faultAdmin == nil {
		return fmt.Errorf("%w: fault injection requires WithFaultInjectionAdmin", ErrAuthorityUnsupported)
	}
	if snap == nil || snap.Meta.InstallationID != s.installationID {
		return fmt.Errorf("%w: fault injection snapshot must target installation %q", store.ErrInvalidInput, s.installationID)
	}
	want := snap.Clone()
	tx, err := s.faultAdmin.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("%w: begin fault injection tx: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := authLock(ctx, tx, s.lockKey); err != nil {
		return err
	}
	if err := authClearForFaultInjection(ctx, tx, s.installationID, want); err != nil {
		return err
	}
	if err := authUpsertInstallationRaw(ctx, tx, want); err != nil {
		return err
	}
	empty := waitauthority.NewStateSnapshot(want.Meta)
	if err := authWriteEntities(ctx, tx, empty, want, true); err != nil {
		return err
	}
	if err := authVerifyRoundTrip(ctx, tx, s.installationID, want); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%w: commit fault injection tx: %v", store.ErrUnavailable, err)
	}
	return nil
}

func authClearForFaultInjection(ctx context.Context, q authQuerier, installationID string, want *waitauthority.StateSnapshot) error {
	if _, err := q.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		return fmt.Errorf("fault injection: disable triggers: %w", err)
	}
	for _, tbl := range []string{
		"board_reports", "board_report_challenges", "board_wait_heads",
		"audit_log", "outbox", "idempotency_keys", "cancellations", "deliveries",
		"submissions", "challenges", "obligations", "used_child_instances",
		"effect_slots", "receipts", "decisions", "targets", "close_proofs", "verifier_verdicts",
	} {
		if _, err := q.Exec(ctx, `DELETE FROM qm_auth.`+tbl); err != nil {
			return fmt.Errorf("fault injection: clear qm_auth.%s: %w", tbl, err)
		}
	}
	if _, err := q.Exec(ctx, `DELETE FROM qm_core.tasks
		WHERE id IN (SELECT task_id FROM qm_auth.task_authority) AND NOT (id = ANY($1))`, authSortedKeys(want.Beads)); err != nil {
		return fmt.Errorf("fault injection: clear post-restore authority tasks: %w", err)
	}
	if _, err := q.Exec(ctx, `DELETE FROM qm_auth.task_authority`); err != nil {
		return fmt.Errorf("fault injection: clear qm_auth.task_authority: %w", err)
	}
	pos, err := authU64(want.Meta.CommitPos, "commit_pos")
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM qm_auth.commits WHERE installation_id = $1 AND commit_pos > $2`, installationID, pos); err != nil {
		return fmt.Errorf("fault injection: truncate commit log: %w", err)
	}
	if _, err := q.Exec(ctx, `DELETE FROM qm_auth.installations WHERE installation_id <> $1`, installationID); err != nil {
		return fmt.Errorf("fault injection: clear foreign installations: %w", err)
	}
	return nil
}

// AuthorityCommit is one row of qm_auth.commits.
type AuthorityCommit struct {
	CommitPos     uint64
	FenceTerm     uint64
	PrevStateRoot string
	NewStateRoot  string
	Operation     string
	CommittedAt   time.Time
}

// CommitLog returns the installation's qm_auth.commits rows in commit order.
func (s *AuthorityStore) CommitLog(ctx context.Context) ([]AuthorityCommit, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT commit_pos, fence_term, prev_state_root, new_state_root, operation, committed_at
		FROM qm_auth.commits WHERE installation_id = $1 ORDER BY commit_pos`, s.installationID)
	if err != nil {
		return nil, fmt.Errorf("query qm_auth.commits: %w", err)
	}
	defer rows.Close()
	var out []AuthorityCommit
	for rows.Next() {
		var c AuthorityCommit
		var pos, term int64
		if err := rows.Scan(&pos, &term, &c.PrevStateRoot, &c.NewStateRoot, &c.Operation, &c.CommittedAt); err != nil {
			return nil, fmt.Errorf("scan qm_auth.commits: %w", err)
		}
		c.CommitPos, c.FenceTerm, c.CommittedAt = uint64(pos), uint64(term), c.CommittedAt.UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

// StateRoot returns the committed state root recorded on the installation row.
func (s *AuthorityStore) StateRoot(ctx context.Context) (string, error) {
	var root string
	err := s.pool.QueryRow(ctx, `SELECT state_root FROM qm_auth.installations WHERE installation_id = $1`, s.installationID).Scan(&root)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("installation %q: %w", s.installationID, store.ErrNotFound)
	}
	return root, err
}

// NormalizeLegacyClosedForImport rewrites closed beads that carry no close
// admission or close timestamp (legacy history predating the storage close
// gate) so they satisfy qm_core.tasks' closed-row invariant: close_admissions
// becomes 1 and closed_at becomes at. It returns the normalized bead IDs. The
// seeded snapshot (and any witness anchored to it) must be built from the
// normalized copy so storage and witness agree on the state root.
func NormalizeLegacyClosedForImport(snap *waitauthority.StateSnapshot, at time.Time) []string {
	if snap == nil {
		return nil
	}
	var ids []string
	for id, b := range snap.Beads {
		if b == nil || b.Status != waitauthority.BeadStatusClosed {
			continue
		}
		changed := false
		if b.CloseAdmissions <= 0 {
			b.CloseAdmissions = 1
			changed = true
		}
		if b.ClosedAt == nil {
			t := at.UTC().Truncate(time.Microsecond)
			b.ClosedAt = &t
			changed = true
		}
		if changed {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// ---------------------------------------------------------------------------
// Internal helpers

type authQuerier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

const (
	authUnclaimedChildPrefix = "~unclaimed:"
	authSeedLockKey          = "quartermaster:wait_authority:seed"
)

func authLock(ctx context.Context, q authQuerier, key string) error {
	if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key); err != nil {
		return fmt.Errorf("%w: acquire authority advisory lock: %v", store.ErrUnavailable, err)
	}
	return nil
}

func authU64(v uint64, field string) (int64, error) {
	if v > math.MaxInt64 {
		return 0, fmt.Errorf("%w: %s %d exceeds BIGINT", ErrAuthorityUnsupported, field, v)
	}
	return int64(v), nil
}

func authTimeOrNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func authTimePtr(p *time.Time) any {
	if p == nil {
		return nil
	}
	return *p
}

func authStrPtr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func authInt64Ptr(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func authUTCPtr(p *time.Time) *time.Time {
	if p == nil {
		return nil
	}
	t := p.UTC()
	return &t
}

func authJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal json: %v", ErrAuthorityUnsupported, err)
	}
	return raw, nil
}

// authJSONOrNull encodes v, mapping a JSON null to SQL NULL.
func authJSONOrNull(v any) (any, error) {
	raw, err := authJSON(v)
	if err != nil {
		return nil, err
	}
	if string(raw) == "null" {
		return nil, nil
	}
	return raw, nil
}

func authSameJSON(a, b any) bool {
	ra, ea := json.Marshal(a)
	rb, eb := json.Marshal(b)
	return ea == nil && eb == nil && string(ra) == string(rb)
}

func authUpsertSQL(table string, pk []string, cols []string) string {
	ph := make([]string, len(cols))
	for i := range cols {
		ph[i] = fmt.Sprintf("$%d", i+1)
	}
	isPK := make(map[string]bool, len(pk))
	for _, c := range pk {
		isPK[c] = true
	}
	var sets []string
	for _, c := range cols {
		if !isPK[c] {
			sets = append(sets, c+" = EXCLUDED."+c)
		}
	}
	return fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s) ON CONFLICT (%s) DO UPDATE SET %s",
		table, strings.Join(cols, ", "), strings.Join(ph, ", "), strings.Join(pk, ", "), strings.Join(sets, ", "))
}

func authSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// authDiffKeys returns keys whose value changed or appeared, sorted, and
// refuses deletions (the schema keeps authority history append/update-only).
func authDiffKeys[V any](section string, before, after map[string]V) ([]string, error) {
	for k := range before {
		if _, ok := after[k]; !ok {
			return nil, fmt.Errorf("%w: %s %q was deleted", ErrAuthorityUnsupported, section, k)
		}
	}
	var changed []string
	for _, k := range authSortedKeys(after) {
		if prev, ok := before[k]; ok && authSameJSON(prev, after[k]) {
			continue
		}
		changed = append(changed, k)
	}
	return changed, nil
}

// ---------------------------------------------------------------------------
// Installation row

const authInstallationCols = `installation_id, history_lineage, epoch, mode, min_version, fence_term, commit_pos,
	barrier_state, uncertainty_code, uncertainty_reason, continuity_proved,
	witness_fence_term_floor, witness_time_high_water_floor, last_time_high_water, state_root, updated_at`

func authInstallationArgs(snap *waitauthority.StateSnapshot) ([]any, error) {
	m := snap.Meta
	epoch, err := authU64(m.Epoch, "epoch")
	if err != nil {
		return nil, err
	}
	term, err := authU64(m.FenceTerm, "fence_term")
	if err != nil {
		return nil, err
	}
	pos, err := authU64(m.CommitPos, "commit_pos")
	if err != nil {
		return nil, err
	}
	floor, err := authU64(m.WitnessFenceTermFloor, "witness_fence_term_floor")
	if err != nil {
		return nil, err
	}
	return []any{
		m.InstallationID, m.HistoryLineage, epoch, string(m.Mode), m.MinVersion, term, pos,
		string(m.Barrier), string(m.UncertaintyCode), m.UncertaintyReason, m.ContinuityProved,
		floor, authTimeOrNull(m.WitnessTimeHighWaterFloor), m.LastTimeHighWater, waitauthority.ComputeStateRoot(snap),
	}, nil
}

func authInsertInstallation(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot) error {
	args, err := authInstallationArgs(snap)
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO qm_auth.installations (`+authInstallationCols+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, now())`, args...); err != nil {
		return fmt.Errorf("insert qm_auth.installations: %w", err)
	}
	return nil
}

func authUpsertInstallationRaw(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot) error {
	args, err := authInstallationArgs(snap)
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO qm_auth.installations (`+authInstallationCols+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, now())
		ON CONFLICT (installation_id) DO UPDATE SET
			history_lineage = EXCLUDED.history_lineage, epoch = EXCLUDED.epoch, mode = EXCLUDED.mode,
			min_version = EXCLUDED.min_version, fence_term = EXCLUDED.fence_term, commit_pos = EXCLUDED.commit_pos,
			barrier_state = EXCLUDED.barrier_state, uncertainty_code = EXCLUDED.uncertainty_code,
			uncertainty_reason = EXCLUDED.uncertainty_reason, continuity_proved = EXCLUDED.continuity_proved,
			witness_fence_term_floor = EXCLUDED.witness_fence_term_floor,
			witness_time_high_water_floor = EXCLUDED.witness_time_high_water_floor,
			last_time_high_water = EXCLUDED.last_time_high_water, state_root = EXCLUDED.state_root,
			updated_at = now()`, args...); err != nil {
		return fmt.Errorf("upsert qm_auth.installations: %w", err)
	}
	return nil
}

// authUpdateInstallation advances the installation row with a commit_pos
// compare-and-swap and appends a qm_auth.commits row when commit_pos advanced
// and writeCommitRow is true.
func authUpdateInstallation(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, writeCommitRow bool) error {
	if after.Meta.CommitPos < before.Meta.CommitPos {
		return fmt.Errorf("%w: commit_pos regression %d -> %d", ErrAuthorityUnsupported, before.Meta.CommitPos, after.Meta.CommitPos)
	}
	args, err := authInstallationArgs(after)
	if err != nil {
		return err
	}
	prevPos, err := authU64(before.Meta.CommitPos, "commit_pos")
	if err != nil {
		return err
	}
	args = append(args, prevPos)
	tag, err := q.Exec(ctx, `UPDATE qm_auth.installations SET
			history_lineage = $2, epoch = $3, mode = $4, min_version = $5, fence_term = $6, commit_pos = $7,
			barrier_state = $8, uncertainty_code = $9, uncertainty_reason = $10, continuity_proved = $11,
			witness_fence_term_floor = $12, witness_time_high_water_floor = $13, last_time_high_water = $14,
			state_root = $15, updated_at = now()
		WHERE installation_id = $1 AND commit_pos = $16`, args...)
	if err != nil {
		return fmt.Errorf("update qm_auth.installations: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w: qm_auth.installations commit_pos CAS conflict (expected %d, affected %d)", store.ErrConflict, before.Meta.CommitPos, tag.RowsAffected())
	}
	if !writeCommitRow || after.Meta.CommitPos == before.Meta.CommitPos {
		return nil
	}
	op := "state.update"
	if n := len(after.Audit); n > len(before.Audit) {
		op = after.Audit[n-1].Operation
	}
	return authInsertCommitRow(ctx, q, after.Meta.InstallationID, after.Meta.CommitPos, after.Meta.FenceTerm,
		waitauthority.ComputeStateRoot(before), waitauthority.ComputeStateRoot(after), op, after.Meta.LastTimeHighWater)
}

func authInsertCommitRow(ctx context.Context, q authQuerier, installationID string, commitPos, fenceTerm uint64, prevRoot, newRoot, op string, committedAt time.Time) error {
	pos, err := authU64(commitPos, "commit_pos")
	if err != nil {
		return err
	}
	term, err := authU64(fenceTerm, "fence_term")
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO qm_auth.commits
			(installation_id, commit_pos, fence_term, prev_state_root, new_state_root, operation, committed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		installationID, pos, term, prevRoot, newRoot, op, committedAt); err != nil {
		return fmt.Errorf("insert qm_auth.commits: %w", err)
	}
	return nil
}

// authApplyReplayedCommits steps through each witness-verified redo commit
// inside one PostgreSQL transaction so multi-commit restore replay (including
// close -> reopen -> re-close sequences) passes through guard_task_lifecycle()
// and reconstructs a gap-free qm_auth.commits hash chain.
func authApplyReplayedCommits(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, commits []waitauthority.WitnessCommitRecord) error {
	expectedPos := before.Meta.CommitPos + 1
	if commits[0].CommitPos != expectedPos || commits[len(commits)-1].CommitPos != after.Meta.CommitPos {
		return fmt.Errorf("%w: replayed commits [%d..%d] do not bridge %d -> %d",
			ErrAuthorityUnsupported, commits[0].CommitPos, commits[len(commits)-1].CommitPos, before.Meta.CommitPos, after.Meta.CommitPos)
	}
	cur := before
	for _, rec := range commits {
		if rec.CommitPos != expectedPos {
			return fmt.Errorf("%w: non-contiguous replayed commit %d (want %d)", ErrAuthorityUnsupported, rec.CommitPos, expectedPos)
		}
		stepSnap, err := waitauthority.UnmarshalSnapshot(rec.RedoSnapshotJSON)
		if err != nil {
			return fmt.Errorf("%w: decode replayed commit %d: %v", store.ErrCorrupt, rec.CommitPos, err)
		}
		if err := authWriteEntities(ctx, q, cur, stepSnap, false); err != nil {
			return err
		}
		if err := authInsertCommitRow(ctx, q, after.Meta.InstallationID, rec.CommitPos, rec.FenceTerm,
			rec.PrevStateRoot, rec.NewStateRoot, rec.Operation, rec.CommittedAt); err != nil {
			return err
		}
		cur = stepSnap
		expectedPos++
	}
	if err := authWriteEntities(ctx, q, cur, after, false); err != nil {
		return err
	}
	return authUpdateInstallation(ctx, q, before, after, false)
}

// ---------------------------------------------------------------------------
// Entity writes

// authWriteEntities writes every entity that differs between before and after.
// seed marks initial loads and fault-injection rewrites (closed beads get an
// import_legacy_closed proof).
func authWriteEntities(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, seed bool) error {
	// Only qm_auth.close_proofs.task_id is DEFERRABLE; deferring it lets a
	// pre-closed task and its proof land in one transaction.
	if _, err := q.Exec(ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
		return fmt.Errorf("defer constraints: %w", err)
	}
	steps := []func(context.Context, authQuerier, *waitauthority.StateSnapshot, *waitauthority.StateSnapshot, bool) error{
		authWriteBeads,
		authWriteDirectCloses,
		authWriteTargets,
		authWriteDecisions,
		authWriteReceipts,
		authWriteEffectSlots,
		authWriteUsedChildren,
		authWriteObligations,
		authWriteChallenges,
		authWriteBoard,
		authWriteSubmissions,
		authWriteDeliveries,
		authWriteCancellations,
		authWriteIdempotency,
		authWriteOutbox,
		authWriteAudit,
	}
	for _, step := range steps {
		if err := step(ctx, q, before, after, seed); err != nil {
			return err
		}
	}
	return nil
}

func authCloseMode(b *waitauthority.BeadRecord, seed bool) (string, error) {
	switch {
	case seed:
		return "import_legacy_closed", nil
	case b.Kind == waitauthority.BeadKindInternalReviewHelper || b.Kind == waitauthority.BeadKindInternalCouncilHelper:
		return "helper_cleanup", nil
	case b.LastCloseEvalState == waitauthority.EvalHumanEvaluated:
		return "direct_local_operator", nil
	case b.LastCloseEvalState == waitauthority.EvalVerifierPassed:
		return "standalone_verifier_cli", nil
	default:
		return "", fmt.Errorf("%w: bead %q closed without a recognized close path (eval_state=%q)", ErrAuthorityUnsupported, b.BeadID, b.LastCloseEvalState)
	}
}

func authInsertCloseProof(ctx context.Context, q authQuerier, after *waitauthority.StateSnapshot, b *waitauthority.BeadRecord, mode string) error {
	proofJSON, err := authJSON(b.CloseProof)
	if err != nil {
		return err
	}
	verifier := "not_run"
	if b.CloseProof != nil {
		switch b.CloseProof.Verifier {
		case waitauthority.VerifierPass, waitauthority.VerifierFail:
			verifier = string(b.CloseProof.Verifier)
		}
	}
	pos, err := authU64(after.Meta.CommitPos, "commit_pos")
	if err != nil {
		return err
	}
	term, err := authU64(after.Meta.FenceTerm, "fence_term")
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO qm_auth.close_proofs
			(task_id, task_incarnation, close_mode, eval_state, commit_pos, fence_term,
			 criteria_rev, criteria_digest, verifier_status, proof_json)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		b.BeadID, b.Incarnation, mode, string(b.LastCloseEvalState), pos, term,
		b.CriteriaRev, b.CriteriaDigest, verifier, proofJSON); err != nil {
		return fmt.Errorf("insert qm_auth.close_proofs for %s: %w", b.BeadID, err)
	}
	return nil
}

func authWriteBeads(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, seed bool) error {
	changed, err := authDiffKeys("bead", before.Beads, after.Beads)
	if err != nil {
		return err
	}
	for _, id := range changed {
		b := after.Beads[id]
		if b == nil || b.BeadID != id {
			return fmt.Errorf("%w: bead map key %q does not match record", ErrAuthorityUnsupported, id)
		}
		dbStatus, rowExists, err := authLockTaskRow(ctx, q, id)
		if err != nil {
			return err
		}
		wasClosed := rowExists && dbStatus == string(waitauthority.BeadStatusClosed)
		if err := authWriteBeadProof(ctx, q, after, before.Beads[id], b, wasClosed, seed); err != nil {
			return err
		}
		if err := authWriteTaskRow(ctx, q, b, rowExists, wasClosed); err != nil {
			return err
		}
		if err := authWriteTaskAuthority(ctx, q, b); err != nil {
			return err
		}
		if err := authWriteVerifierVerdicts(ctx, q, before.Beads[id], b); err != nil {
			return err
		}
	}
	return nil
}

func authLockTaskRow(ctx context.Context, q authQuerier, id string) (status string, exists bool, err error) {
	err = q.QueryRow(ctx, `SELECT status FROM qm_core.tasks WHERE id = $1 FOR NO KEY UPDATE`, id).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("lock qm_core.tasks %s: %w", id, err)
	}
	return status, true, nil
}

// authWriteBeadProof inserts the qm_auth.close_proofs row that the storage
// close gate requires for a non-closed -> closed transition, and imports a
// retained older-incarnation proof when seeding reopened history.
func authWriteBeadProof(ctx context.Context, q authQuerier, after *waitauthority.StateSnapshot, prev, b *waitauthority.BeadRecord, wasClosed, seed bool) error {
	nowClosed := b.Status == waitauthority.BeadStatusClosed
	if nowClosed && (!wasClosed || seed) {
		prevAdmissions := 0
		if prev != nil {
			prevAdmissions = prev.CloseAdmissions
		}
		if !seed && b.CloseAdmissions <= prevAdmissions {
			return fmt.Errorf("%w: refusing closed transition for %s without a new close admission", ErrAuthorityUnsupported, b.BeadID)
		}
		mode, err := authCloseMode(b, seed)
		if err != nil {
			return err
		}
		return authInsertCloseProof(ctx, q, after, b, mode)
	}
	if b.CloseProof == nil || (prev != nil && authSameJSON(prev.CloseProof, b.CloseProof)) {
		return nil
	}
	if !authCanImportRetainedProof(b, seed) {
		return fmt.Errorf("%w: close proof for %s changed without a close transition", ErrAuthorityUnsupported, b.BeadID)
	}
	retained := *b
	retained.Incarnation = b.CloseProof.BeadIncarnation
	return authInsertCloseProof(ctx, q, after, &retained, "import_legacy_closed")
}

// authCanImportRetainedProof reports whether b carries an older-incarnation
// close proof that may be imported while seeding reopened history. A proof row
// for the current incarnation is never imported on a non-closed bead because
// it would pre-authorize a close the authority never admitted.
func authCanImportRetainedProof(b *waitauthority.BeadRecord, seed bool) bool {
	return seed && b.Status != waitauthority.BeadStatusClosed &&
		b.CloseProof.BeadIncarnation > 0 && b.CloseProof.BeadIncarnation < b.Incarnation
}

func authWriteTaskRow(ctx context.Context, q authQuerier, b *waitauthority.BeadRecord, rowExists, wasClosed bool) error {
	waitGen, err := authU64(b.WaitGen, "wait_gen")
	if err != nil {
		return err
	}
	args := []any{
		b.BeadID, string(b.Status), string(b.Kind), b.Assignee, b.Incarnation, waitGen,
		b.CriteriaRev, b.CriteriaDigest, b.DeliverableDigest, b.EvidenceBundleDigest, b.VerifierContextHash,
		b.CloseAdmissions, b.ExemptAdmissions, string(b.LastCloseEvalState), b.CloseReason, authTimePtr(b.ClosedAt),
	}
	if !rowExists {
		if _, err := q.Exec(ctx, `INSERT INTO qm_core.tasks
				(id, title, status, bead_kind, assignee, incarnation, wait_gen,
				 criteria_rev, criteria_digest, deliverable_digest, evidence_bundle_digest, verifier_context_digest,
				 close_admissions, exempt_admissions, last_close_eval_state, close_reason, closed_at)
			VALUES ($1, $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`, args...); err != nil {
			return fmt.Errorf("insert qm_core.tasks %s: %w", b.BeadID, err)
		}
		return nil
	}
	if _, err := q.Exec(ctx, `UPDATE qm_core.tasks SET
			status = $2, bead_kind = $3, assignee = $4, incarnation = $5, wait_gen = $6,
			criteria_rev = $7, criteria_digest = $8, deliverable_digest = $9,
			evidence_bundle_digest = $10, verifier_context_digest = $11,
			close_admissions = $12, exempt_admissions = $13, last_close_eval_state = $14,
			close_reason = $15, closed_at = $16, updated_at = now()
		WHERE id = $1`, args...); err != nil {
		return fmt.Errorf("update qm_core.tasks %s: %w", b.BeadID, err)
	}
	if wasClosed && b.Status != waitauthority.BeadStatusClosed && (b.CloseReason != "" || b.LastCloseEvalState != "") {
		// guard_task_lifecycle() clears close metadata on reopen; restore the
		// authority's own view with a non-closed -> non-closed update.
		if _, err := q.Exec(ctx, `UPDATE qm_core.tasks SET close_reason = $2, last_close_eval_state = $3 WHERE id = $1`,
			b.BeadID, b.CloseReason, string(b.LastCloseEvalState)); err != nil {
			return fmt.Errorf("restore reopened close metadata for %s: %w", b.BeadID, err)
		}
	}
	return nil
}

func authWriteTaskAuthority(ctx context.Context, q authQuerier, b *waitauthority.BeadRecord) error {
	reqCriteria, err := authJSON(b.RequestedCriteria)
	if err != nil {
		return err
	}
	holds, err := authJSON(b.Holds)
	if err != nil {
		return err
	}
	failures, err := authJSON(b.VerifierFailures)
	if err != nil {
		return err
	}
	latestPass, err := authJSONOrNull(b.LatestVerifierPass)
	if err != nil {
		return err
	}
	notedPRs := b.NotedPRs
	if notedPRs == nil {
		notedPRs = []string{}
	}
	if _, err := q.Exec(ctx, authUpsertSQL("qm_auth.task_authority", []string{"task_id"}, []string{
		"task_id", "write_stamp", "recipient_incarnation", "requested_criteria_json", "noted_prs",
		"holds_json", "active_decision_id", "consecutive_fails", "max_verifier_rounds",
		"verifier_failures_json", "latest_verifier_pass_json",
	}), b.BeadID, b.WriteStamp, b.RecipientIncarnation, reqCriteria, notedPRs,
		holds, b.ActiveDecisionID, b.ConsecutiveFails, b.MaxVerifierRounds,
		failures, latestPass); err != nil {
		return fmt.Errorf("upsert qm_auth.task_authority %s: %w", b.BeadID, err)
	}
	return nil
}

// authWriteVerifierVerdicts appends normalized pass and failure verdicts into
// qm_auth.verifier_verdicts whenever a bead's verifier state changes. Existing
// verdict rows are immutable (ON CONFLICT DO NOTHING) so prior-incarnation
// failure history can never be overwritten after ReopenBead.
func authWriteVerifierVerdicts(ctx context.Context, q authQuerier, prev, b *waitauthority.BeadRecord) error {
	const insertSQL = `INSERT INTO qm_auth.verifier_verdicts
			(verdict_id, task_id, task_incarnation, round, outcome, backend,
			 evidence_bundle_digest, verifier_context_digest, verdict_json, evaluated_at, freshness_until)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (verdict_id) DO NOTHING`
	if err := authWriteVerifierPass(ctx, q, insertSQL, prev, b); err != nil {
		return err
	}
	return authWriteVerifierFailures(ctx, q, insertSQL, prev, b)
}

func authWriteVerifierPass(ctx context.Context, q authQuerier, sql string, prev, b *waitauthority.BeadRecord) error {
	v := b.LatestVerifierPass
	if v == nil || v.VerdictID == "" || (prev != nil && authSameJSON(prev.LatestVerifierPass, v)) {
		return nil
	}
	raw, err := authJSON(v)
	if err != nil {
		return err
	}
	inc := v.BeadIncarnation
	if inc < 1 {
		inc = b.Incarnation
	}
	if _, err := q.Exec(ctx, sql, v.VerdictID, b.BeadID, inc, v.Round, authVerdictOutcome(v.Outcome), v.Backend,
		v.EvaluatedEvidenceBundleDigest, v.VerifierContextDigest, raw, v.EvaluatedAt, v.FreshnessUntil); err != nil {
		return fmt.Errorf("insert qm_auth.verifier_verdicts %s: %w", v.VerdictID, err)
	}
	return nil
}

func authWriteVerifierFailures(ctx context.Context, q authQuerier, sql string, prev, b *waitauthority.BeadRecord) error {
	if len(b.VerifierFailures) == 0 || (prev != nil && authSameJSON(prev.VerifierFailures, b.VerifierFailures)) {
		return nil
	}
	seen := make(map[string]struct{})
	if prev != nil {
		for _, f := range prev.VerifierFailures {
			seen[f.VerdictID] = struct{}{}
		}
	}
	for _, f := range b.VerifierFailures {
		if f.VerdictID == "" {
			continue
		}
		if _, already := seen[f.VerdictID]; already {
			continue
		}
		raw, err := authJSON(f)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, sql, f.VerdictID, b.BeadID, b.Incarnation, f.Round, string(waitauthority.VerifierFail),
			f.Backend, f.EvaluatedEvidenceBundleDigest, f.VerifierContextDigest, raw, f.EvaluatedAt, f.EvaluatedAt); err != nil {
			return fmt.Errorf("insert qm_auth.verifier_verdicts %s: %w", f.VerdictID, err)
		}
	}
	return nil
}

func authVerdictOutcome(o waitauthority.VerifierStatus) string {
	switch o {
	case waitauthority.VerifierPass, waitauthority.VerifierFail, waitauthority.VerifierNotRun:
		return string(o)
	default:
		return string(waitauthority.VerifierNotRun)
	}
}

func authWriteTargets(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("target", before.Targets, after.Targets)
	if err != nil {
		return err
	}
	sql := authUpsertSQL("qm_auth.targets", []string{"target_id"}, []string{
		"target_id", "run_id", "run_kind", "verb", "task_id", "task_incarnation", "attempt", "cancel_gen",
		"state", "terminal", "canceled", "parent_run_id", "root_run_id", "depth", "slot",
		"trigger_decision_id", "trigger_receipt_id", "trigger_slot_id", "head_sha", "head_drifted",
		"effect_manifest_digest", "checked_preview_digest", "created_at", "updated_at", "finished_at",
	})
	for _, k := range changed {
		t := after.Targets[k]
		if t.TargetID != k {
			return fmt.Errorf("%w: target map key %q does not match record", ErrAuthorityUnsupported, k)
		}
		gen, err := authU64(t.CancelGen, "cancel_gen")
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, sql, t.TargetID, t.RunID, t.RunKind, t.Verb, t.BeadID, t.BeadIncarnation, t.Attempt, gen,
			string(t.State), t.Terminal, t.Canceled, t.ParentRunID, t.RootRunID, t.Depth, t.Slot,
			t.TriggerDecisionID, t.TriggerReceiptID, t.TriggerSlotID, t.HeadSHA, t.HeadDrifted,
			t.EffectManifestDigest, t.CheckedPreviewDigest, t.CreatedAt, t.UpdatedAt, authTimePtr(t.FinishedAt)); err != nil {
			return fmt.Errorf("upsert qm_auth.targets %s: %w", k, err)
		}
	}
	return nil
}

func authWriteDecisions(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("decision", before.Decisions, after.Decisions)
	if err != nil {
		return err
	}
	sql := authUpsertSQL("qm_auth.decisions", []string{"decision_id", "rev"}, []string{
		"decision_id", "rev", "task_id", "task_incarnation", "target_ref", "target_attempt", "target_cancel_gen",
		"auth_digest", "canonical_terms_bytes", "terms_json", "state", "expires_at", "use_ttl_seconds",
		"absolute_use_until_cap", "owner_actor", "recipient_id", "allowed_text_mode", "human_only", "critical",
		"class", "receipt_id", "superseded_by_decision", "superseded_by_rev", "disposition_hold_reason",
		"owned_by_target_id", "created_at",
	})
	for _, k := range changed {
		d := after.Decisions[k]
		if waitauthority.DecisionKey(d.DecisionID, d.Rev) != k {
			return fmt.Errorf("%w: decision map key %q does not match record", ErrAuthorityUnsupported, k)
		}
		gen, err := authU64(d.TargetCancelGen, "target_cancel_gen")
		if err != nil {
			return err
		}
		terms, err := authJSONOrNull(d.Terms)
		if err != nil {
			return err
		}
		var canon any
		if len(d.CanonicalTermsBytes) > 0 {
			canon = d.CanonicalTermsBytes
		}
		if _, err := q.Exec(ctx, sql, d.DecisionID, d.Rev, d.BeadID, d.BeadIncarnation, d.TargetRef, d.TargetAttempt, gen,
			d.AuthDigest, canon, terms, string(d.State), authTimePtr(d.ExpiresAt), authInt64Ptr(d.UseTTLSeconds),
			authTimePtr(d.AbsoluteUseUntilCap), d.OwnerActor, d.RecipientID, d.AllowedTextMode, d.HumanOnly, d.Critical,
			d.Class, d.ReceiptID, d.SupersededByDecision, d.SupersededByRev, d.DispositionHoldReason,
			d.OwnedByTargetID, d.CreatedAt); err != nil {
			return fmt.Errorf("upsert qm_auth.decisions %s: %w", k, err)
		}
	}
	return nil
}

func authWriteReceipts(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("receipt", before.Receipts, after.Receipts)
	if err != nil {
		return err
	}
	sql := authUpsertSQL("qm_auth.receipts", []string{"receipt_id"}, []string{
		"receipt_id", "installation_id", "history_lineage", "epoch", "decision_id", "rev", "task_id",
		"task_incarnation", "target_ref", "auth_digest", "disposition", "choice_tag", "option_id",
		"option_or_text_digest", "comment_present", "comment_text", "comment_digest", "successor_terms_digest",
		"reason_text", "reason_digest", "chooser_json", "auth_mode", "accepted_at", "use_until", "commit_pos",
	})
	for _, k := range changed {
		r := after.Receipts[k]
		if r.ReceiptID != k {
			return fmt.Errorf("%w: receipt map key %q does not match record", ErrAuthorityUnsupported, k)
		}
		epoch, err := authU64(r.Epoch, "epoch")
		if err != nil {
			return err
		}
		pos, err := authU64(r.CommitPos, "commit_pos")
		if err != nil {
			return err
		}
		chooser, err := authJSON(r.Chooser)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, sql, r.ReceiptID, r.InstallationID, r.HistoryLineage, epoch, r.DecisionID, r.Rev, r.BeadID,
			r.BeadIncarnation, r.TargetRef, r.AuthDigest, r.Disposition, r.ChoiceTag, authStrPtr(r.OptionID),
			authStrPtr(r.OptionOrTextDigest), r.CommentPresent, authStrPtr(r.CommentText), authStrPtr(r.CommentDigest),
			authStrPtr(r.SuccessorTermsDigest), authStrPtr(r.ReasonText), authStrPtr(r.ReasonDigest), chooser,
			string(r.AuthMode), r.AcceptedAt, authTimePtr(r.UseUntil), pos); err != nil {
			return fmt.Errorf("upsert qm_auth.receipts %s: %w", k, err)
		}
	}
	return nil
}

func authWriteEffectSlots(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("effect slot", before.EffectSlots, after.EffectSlots)
	if err != nil {
		return err
	}
	sql := authUpsertSQL("qm_auth.effect_slots", []string{"target_id", "slot_id"}, []string{
		"target_id", "slot_id", "child_instance_id", "task_id", "task_incarnation", "attempt", "decision_id",
		"decision_rev", "receipt_id", "kind", "target", "head_sha", "use_until", "use_gen", "state",
		"provenance", "intent_key", "evidence", "fence_term", "sink_fenceable", "invalidated", "invalid_reason",
	})
	for _, k := range changed {
		x := after.EffectSlots[k]
		if waitauthority.EffectSlotKey(x.TargetID, x.SlotID) != k {
			return fmt.Errorf("%w: effect slot map key %q does not match record", ErrAuthorityUnsupported, k)
		}
		if strings.HasPrefix(x.ChildInstanceID, authUnclaimedChildPrefix) {
			return fmt.Errorf("%w: child_instance_id %q uses the reserved unclaimed prefix", ErrAuthorityUnsupported, x.ChildInstanceID)
		}
		child := x.ChildInstanceID
		if child == "" {
			child = authUnclaimedChildPrefix + k
		}
		useGen, err := authU64(x.UseGen, "use_gen")
		if err != nil {
			return err
		}
		term, err := authU64(x.FenceTerm, "fence_term")
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, sql, x.TargetID, x.SlotID, child, x.BeadID, x.BeadIncarnation, x.Attempt, x.DecisionID,
			x.DecisionRev, x.ReceiptID, x.Kind, x.Target, x.HeadSHA, x.UseUntil, useGen, string(x.State),
			string(x.Provenance), x.IntentKey, authStrPtr(x.Evidence), term, x.SinkFenceable, x.Invalidated,
			x.InvalidReason); err != nil {
			return fmt.Errorf("upsert qm_auth.effect_slots %s: %w", k, err)
		}
	}
	return nil
}

func authWriteUsedChildren(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("used child instance", before.UsedChildInstances, after.UsedChildInstances)
	if err != nil {
		return err
	}
	for _, k := range changed {
		if _, err := q.Exec(ctx, `INSERT INTO qm_auth.used_child_instances (child_instance_id, slot_key) VALUES ($1, $2)
			ON CONFLICT (child_instance_id) DO UPDATE SET slot_key = EXCLUDED.slot_key`, k, after.UsedChildInstances[k]); err != nil {
			return fmt.Errorf("upsert qm_auth.used_child_instances %s: %w", k, err)
		}
	}
	return nil
}

func authWriteObligations(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("obligation", before.Obligations, after.Obligations)
	if err != nil {
		return err
	}
	sql := authUpsertSQL("qm_auth.obligations", []string{"obligation_id"}, []string{
		"obligation_id", "version", "task_id", "task_incarnation", "kind", "state", "issuer", "target_ref",
		"command_digest", "evidence_requirement", "created_at", "created_commit_pos", "resolved_at",
		"human_reported_at", "reported_outcome_digest", "reporter_json",
	})
	for _, k := range changed {
		o := after.Obligations[k]
		if o.ObligationID != k {
			return fmt.Errorf("%w: obligation map key %q does not match record", ErrAuthorityUnsupported, k)
		}
		pos, err := authU64(o.CreatedCommitPos, "created_commit_pos")
		if err != nil {
			return err
		}
		reporter, err := authJSONOrNull(o.Reporter)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, sql, o.ObligationID, o.Version, o.BeadID, o.BeadIncarnation, o.Kind, string(o.State), o.Issuer,
			o.TargetRef, o.CommandDigest, o.EvidenceRequirement, o.CreatedAt, pos, authTimePtr(o.ResolvedAt),
			authTimePtr(o.HumanReportedAt), o.ReportedOutcomeDigest, reporter); err != nil {
			return fmt.Errorf("upsert qm_auth.obligations %s: %w", k, err)
		}
	}
	return nil
}

// authChallengeBindings carries every ChallengeRecord field that has no
// dedicated qm_auth.challenges column. Tags mirror ChallengeRecord exactly.
type authChallengeBindings struct {
	DecisionID                      string     `json:"decision_id,omitempty"`
	Rev                             int        `json:"rev,omitempty"`
	AuthDigest                      string     `json:"auth_digest,omitempty"`
	TargetRef                       string     `json:"target_ref,omitempty"`
	Disposition                     string     `json:"disposition,omitempty"`
	ChoiceTag                       string     `json:"choice_tag,omitempty"`
	OptionOrTextDigest              *string    `json:"option_id_or_text_digest,omitempty"`
	CommentPresent                  bool       `json:"comment_present,omitempty"`
	CommentDigest                   *string    `json:"comment_digest,omitempty"`
	ExpectedSuccessorTermsDigest    string     `json:"expected_successor_terms_digest,omitempty"`
	ExpectedReasonDigest            string     `json:"expected_reason_digest,omitempty"`
	ObligationID                    string     `json:"obligation_id,omitempty"`
	ObligationVersion               int        `json:"obligation_version,omitempty"`
	CommandDigest                   string     `json:"command_digest,omitempty"`
	ReportedOutcomeDigest           string     `json:"reported_outcome_digest,omitempty"`
	HumanReportedAt                 *time.Time `json:"human_reported_at,omitempty"`
	CriteriaRev                     int        `json:"criteria_rev,omitempty"`
	CriteriaDigest                  string     `json:"criteria_digest,omitempty"`
	EvaluatedDeliverableDigest      string     `json:"evaluated_deliverable_digest,omitempty"`
	EvaluatedEvidenceBundleDigest   string     `json:"evaluated_evidence_bundle_digest,omitempty"`
	PriorFailuresAcknowledged       []string   `json:"prior_failures_acknowledged,omitempty"`
	PriorFailuresAcknowledgedDigest string     `json:"prior_failures_acknowledged_digest,omitempty"`
	DeviceID                        string     `json:"device_id,omitempty"`
	PresentationNonce               string     `json:"presentation_nonce,omitempty"`
	PresentationExpiresAt           *time.Time `json:"presentation_expires_at,omitempty"`
}

func authWriteChallenges(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("challenge", before.Challenges, after.Challenges)
	if err != nil {
		return err
	}
	sql := authUpsertSQL("qm_auth.challenges", []string{"challenge_id"}, []string{
		"challenge_id", "scope", "nonce", "channel_mechanism", "operator_channel_id", "issued_at", "expires_at",
		"installation_id", "history_lineage", "task_id", "task_incarnation", "bindings_json",
		"expected_successor_terms_bytes", "spent", "spent_at", "spent_by_receipt_id", "spent_by_attestation_id",
	})
	for _, k := range changed {
		c := after.Challenges[k]
		if c.ChallengeID != k {
			return fmt.Errorf("%w: challenge map key %q does not match record", ErrAuthorityUnsupported, k)
		}
		bindings, err := authJSON(authChallengeBindings{
			DecisionID: c.DecisionID, Rev: c.Rev, AuthDigest: c.AuthDigest, TargetRef: c.TargetRef,
			Disposition: c.Disposition, ChoiceTag: c.ChoiceTag, OptionOrTextDigest: c.OptionOrTextDigest,
			CommentPresent: c.CommentPresent, CommentDigest: c.CommentDigest,
			ExpectedSuccessorTermsDigest: c.ExpectedSuccessorTermsDigest, ExpectedReasonDigest: c.ExpectedReasonDigest,
			ObligationID: c.ObligationID, ObligationVersion: c.ObligationVersion, CommandDigest: c.CommandDigest,
			ReportedOutcomeDigest: c.ReportedOutcomeDigest, HumanReportedAt: c.HumanReportedAt,
			CriteriaRev: c.CriteriaRev, CriteriaDigest: c.CriteriaDigest,
			EvaluatedDeliverableDigest: c.EvaluatedDeliverableDigest, EvaluatedEvidenceBundleDigest: c.EvaluatedEvidenceBundleDigest,
			PriorFailuresAcknowledged: c.PriorFailuresAcknowledged, PriorFailuresAcknowledgedDigest: c.PriorFailuresAcknowledgedDigest,
			DeviceID: c.DeviceID, PresentationNonce: c.PresentationNonce, PresentationExpiresAt: c.PresentationExpiresAt,
		})
		if err != nil {
			return err
		}
		var successor any
		if len(c.ExpectedSuccessorTermsBytes) > 0 {
			successor = c.ExpectedSuccessorTermsBytes
		}
		if _, err := q.Exec(ctx, sql, c.ChallengeID, string(c.Scope), c.Nonce, string(c.ChannelMechanism), c.OperatorChannelID,
			c.IssuedAt, c.ExpiresAt, c.InstallationID, c.HistoryLineage, c.BeadID, c.BeadIncarnation, bindings,
			successor, c.Spent, authTimePtr(c.SpentAt), c.SpentByReceiptID, c.SpentByAttestationID); err != nil {
			return fmt.Errorf("upsert qm_auth.challenges %s: %w", k, err)
		}
	}
	return nil
}

func authWriteSubmissions(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("submission", before.Submissions, after.Submissions)
	if err != nil {
		return err
	}
	sql := authUpsertSQL("qm_auth.submissions", []string{"submission_id"}, []string{
		"submission_id", "task_id", "decision_id", "decision_rev", "target_id", "principal_id",
		"idempotency_hash", "state", "receipt_id", "created_at", "updated_at",
	})
	for _, k := range changed {
		x := after.Submissions[k]
		if x.SubmissionID != k {
			return fmt.Errorf("%w: submission map key %q does not match record", ErrAuthorityUnsupported, k)
		}
		if _, err := q.Exec(ctx, sql, x.SubmissionID, x.BeadID, x.DecisionID, x.DecisionRev, x.TargetID, x.PrincipalID,
			x.IdempotencyHash, string(x.State), x.ReceiptID, x.CreatedAt, x.UpdatedAt); err != nil {
			return fmt.Errorf("upsert qm_auth.submissions %s: %w", k, err)
		}
	}
	return nil
}

func authWriteDeliveries(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("delivery", before.Deliveries, after.Deliveries)
	if err != nil {
		return err
	}
	sql := authUpsertSQL("qm_auth.deliveries", []string{"delivery_id"}, []string{
		"delivery_id", "task_id", "decision_id", "receipt_id", "target_id", "recipient_id", "state",
		"not_after", "acked_at", "reconciliation_marker",
	})
	for _, k := range changed {
		x := after.Deliveries[k]
		if x.DeliveryID != k {
			return fmt.Errorf("%w: delivery map key %q does not match record", ErrAuthorityUnsupported, k)
		}
		if _, err := q.Exec(ctx, sql, x.DeliveryID, x.BeadID, x.DecisionID, x.ReceiptID, x.TargetID, x.RecipientID,
			string(x.State), authTimePtr(x.NotAfter), authTimePtr(x.AckedAt), x.ReconciliationMarker); err != nil {
			return fmt.Errorf("upsert qm_auth.deliveries %s: %w", k, err)
		}
	}
	return nil
}

func authWriteCancellations(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("cancellation", before.Cancellations, after.Cancellations)
	if err != nil {
		return err
	}
	sql := authUpsertSQL("qm_auth.cancellations", []string{"cancel_id"}, []string{
		"cancel_id", "target_kind", "target_id", "task_id", "incarnation", "expected_stamp", "principal_id",
		"reason", "idempotency_hash", "disposition", "created_at",
	})
	for _, k := range changed {
		x := after.Cancellations[k]
		if x.CancelID != k {
			return fmt.Errorf("%w: cancellation map key %q does not match record", ErrAuthorityUnsupported, k)
		}
		if _, err := q.Exec(ctx, sql, x.CancelID, string(x.TargetKind), x.TargetID, x.BeadID, x.Incarnation, x.ExpectedStamp,
			x.PrincipalID, x.Reason, x.IdempotencyHash, x.Disposition, x.CreatedAt); err != nil {
			return fmt.Errorf("upsert qm_auth.cancellations %s: %w", k, err)
		}
	}
	return nil
}

// authIdempotencyEnvelope preserves the exact cached response bytes and the
// free-form status inside qm_auth.idempotency_keys.response_json (JSONB would
// otherwise re-serialize the cached response and change its digest).
type authIdempotencyEnvelope struct {
	V            int     `json:"v"`
	Status       string  `json:"status"`
	ResponseText *string `json:"response_text"`
}

func authWriteIdempotency(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("idempotency key", before.Idempotency, after.Idempotency)
	if err != nil {
		return err
	}
	sql := authUpsertSQL("qm_auth.idempotency_keys", []string{"key_hash"}, []string{
		"key_hash", "lineage", "principal_id", "family", "client_key", "request_digest", "state",
		"run_id", "run_kind", "response_json", "tombstone_state", "created_at", "done_at",
	})
	for _, k := range changed {
		r := after.Idempotency[k]
		if r.KeyHash != k {
			return fmt.Errorf("%w: idempotency map key %q does not match record", ErrAuthorityUnsupported, k)
		}
		env := authIdempotencyEnvelope{V: 1, Status: r.Status}
		if len(r.ResponseJSON) > 0 {
			s := string(r.ResponseJSON)
			env.ResponseText = &s
		}
		envJSON, err := authJSON(env)
		if err != nil {
			return err
		}
		state := "done"
		switch {
		case r.Tombstone:
			state = "tombstone"
		case r.Status == "pending":
			state = "pending"
		}
		var doneAt any
		if state == "done" {
			doneAt = r.AcceptedAt
		}
		if _, err := q.Exec(ctx, sql, r.KeyHash, r.Lineage, r.PrincipalID, r.Operation, r.ClientKey, r.RequestDigest, state,
			r.RunID, r.RunKind, envJSON, r.TombstoneState, r.AcceptedAt, doneAt); err != nil {
			return fmt.Errorf("upsert qm_auth.idempotency_keys %s: %w", k, err)
		}
	}
	return nil
}

func authWriteOutbox(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	changed, err := authDiffKeys("outbox", before.Outbox, after.Outbox)
	if err != nil {
		return err
	}
	sql := authUpsertSQL("qm_auth.outbox", []string{"outbox_id"}, []string{
		"outbox_id", "sink", "object_id", "payload", "acked", "acked_at", "created_at",
	})
	for _, k := range changed {
		x := after.Outbox[k]
		if x.OutboxID != k {
			return fmt.Errorf("%w: outbox map key %q does not match record", ErrAuthorityUnsupported, k)
		}
		if _, err := q.Exec(ctx, sql, x.OutboxID, x.Sink, x.ObjectID, x.Payload, x.Acked, authTimePtr(x.AckedAt), x.CreatedAt); err != nil {
			return fmt.Errorf("upsert qm_auth.outbox %s: %w", k, err)
		}
	}
	return nil
}

func authWriteAudit(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	if len(after.Audit) < len(before.Audit) {
		return fmt.Errorf("%w: audit log shrank (%d -> %d)", ErrAuthorityUnsupported, len(before.Audit), len(after.Audit))
	}
	for i := range before.Audit {
		if !authSameJSON(before.Audit[i], after.Audit[i]) {
			return fmt.Errorf("%w: audit entry %d was rewritten", ErrAuthorityUnsupported, i)
		}
	}
	for _, e := range after.Audit[len(before.Audit):] {
		pos, err := authU64(e.CommitPos, "commit_pos")
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO qm_auth.audit_log (commit_pos, operation, actor, object_id, outcome, reason, recorded_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, pos, e.Operation, e.Actor, e.ObjectID, e.Outcome, e.Reason, e.RecordedAt); err != nil {
			return fmt.Errorf("insert qm_auth.audit_log: %w", err)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Loading

// authLoadSnapshot reconstructs the StateSnapshot from the normalized tables.
// With lock, the installation row is locked FOR UPDATE and every authority task
// row FOR NO KEY UPDATE so concurrent writers cannot interleave.
func authLoadSnapshot(ctx context.Context, q authQuerier, installationID string, lock bool) (*waitauthority.StateSnapshot, error) {
	meta, err := authLoadMeta(ctx, q, installationID, lock)
	if err != nil {
		return nil, err
	}
	snap := waitauthority.NewStateSnapshot(meta)
	loaders := []func(context.Context, authQuerier, *waitauthority.StateSnapshot, bool) error{
		authLoadBeads, authLoadDecisions, authLoadReceipts, authLoadSubmissions, authLoadTargets,
		authLoadDeliveries, authLoadEffectSlots, authLoadObligations, authLoadChallenges,
		authLoadIdempotency, authLoadCancellations, authLoadAudit, authLoadOutbox, authLoadUsedChildren,
		authLoadDirectCloses, authLoadBoard,
	}
	for _, load := range loaders {
		if err := load(ctx, q, snap, lock); err != nil {
			return nil, err
		}
	}
	return snap, nil
}

func authLoadMeta(ctx context.Context, q authQuerier, installationID string, lock bool) (waitauthority.InstallationMeta, error) {
	sql := `SELECT installation_id, history_lineage, epoch, mode, min_version, fence_term, commit_pos,
			barrier_state, uncertainty_code, uncertainty_reason, continuity_proved,
			witness_fence_term_floor, witness_time_high_water_floor, last_time_high_water
		FROM qm_auth.installations WHERE installation_id = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	var (
		m                       waitauthority.InstallationMeta
		mode, barrier, uncCode  string
		epoch, term, pos, floor int64
		floorAt                 *time.Time
		highWater               time.Time
	)
	err := q.QueryRow(ctx, sql, installationID).Scan(&m.InstallationID, &m.HistoryLineage, &epoch, &mode, &m.MinVersion,
		&term, &pos, &barrier, &uncCode, &m.UncertaintyReason, &m.ContinuityProved, &floor, &floorAt, &highWater)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, fmt.Errorf("installation %q not initialized in qm_auth.installations: %w", installationID, store.ErrNotFound)
	}
	if err != nil {
		return m, fmt.Errorf("%w: load qm_auth.installations: %v", store.ErrUnavailable, err)
	}
	m.Epoch, m.FenceTerm, m.CommitPos, m.WitnessFenceTermFloor = uint64(epoch), uint64(term), uint64(pos), uint64(floor)
	m.Mode = waitauthority.AuthorityGrade(mode)
	m.Barrier = waitauthority.BarrierState(barrier)
	m.UncertaintyCode = waitauthority.UncertaintyCode(uncCode)
	if floorAt != nil {
		m.WitnessTimeHighWaterFloor = floorAt.UTC()
	}
	m.LastTimeHighWater = highWater.UTC()
	return m, nil
}

func authUnmarshal(raw []byte, dst any, what string) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%w: decode %s: %v", store.ErrCorrupt, what, err)
	}
	return nil
}

func authLoadBeads(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, lock bool) error {
	sql := `SELECT t.id, t.bead_kind, t.incarnation, t.status, t.wait_gen, t.assignee, t.criteria_rev,
			t.criteria_digest, t.deliverable_digest, t.evidence_bundle_digest, t.verifier_context_digest,
			t.close_admissions, t.exempt_admissions, t.last_close_eval_state, t.close_reason, t.closed_at,
			a.write_stamp, a.recipient_incarnation, a.requested_criteria_json, a.noted_prs, a.holds_json,
			a.active_decision_id, a.consecutive_fails, a.max_verifier_rounds, a.verifier_failures_json,
			a.latest_verifier_pass_json,
			(SELECT p.proof_json FROM qm_auth.close_proofs p WHERE p.task_id = t.id
				AND COALESCE(p.proof_json->>'authority_path', '') <> 'direct_close_v1' ORDER BY p.id DESC LIMIT 1)
		FROM qm_auth.task_authority a
		JOIN qm_core.tasks t ON t.id = a.task_id
		ORDER BY t.id`
	if lock {
		sql += ` FOR NO KEY UPDATE OF t`
	}
	rows, err := q.Query(ctx, sql)
	if err != nil {
		return fmt.Errorf("%w: load authority tasks: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			b                                          waitauthority.BeadRecord
			kind, status, evalState                    string
			waitGen                                    int64
			closedAt                                   *time.Time
			reqCriteria, holds, failures, pass, proofs []byte
			notedPRs                                   []string
		)
		if err := rows.Scan(&b.BeadID, &kind, &b.Incarnation, &status, &waitGen, &b.Assignee, &b.CriteriaRev,
			&b.CriteriaDigest, &b.DeliverableDigest, &b.EvidenceBundleDigest, &b.VerifierContextHash,
			&b.CloseAdmissions, &b.ExemptAdmissions, &evalState, &b.CloseReason, &closedAt,
			&b.WriteStamp, &b.RecipientIncarnation, &reqCriteria, &notedPRs, &holds,
			&b.ActiveDecisionID, &b.ConsecutiveFails, &b.MaxVerifierRounds, &failures, &pass, &proofs); err != nil {
			return fmt.Errorf("%w: scan authority task: %v", store.ErrCorrupt, err)
		}
		b.Kind = waitauthority.BeadKind(kind)
		b.Status = waitauthority.BeadStatus(status)
		b.WaitGen = uint64(waitGen)
		b.LastCloseEvalState = waitauthority.EvaluationState(evalState)
		b.ClosedAt = authUTCPtr(closedAt)
		if len(notedPRs) > 0 {
			b.NotedPRs = notedPRs
		}
		for _, f := range []struct {
			raw  []byte
			dst  any
			name string
		}{
			{reqCriteria, &b.RequestedCriteria, "requested_criteria_json"},
			{holds, &b.Holds, "holds_json"},
			{failures, &b.VerifierFailures, "verifier_failures_json"},
			{pass, &b.LatestVerifierPass, "latest_verifier_pass_json"},
			{proofs, &b.CloseProof, "close_proofs.proof_json"},
		} {
			if err := authUnmarshal(f.raw, f.dst, f.name+" for "+b.BeadID); err != nil {
				return err
			}
		}
		rec := b
		snap.Beads[b.BeadID] = &rec
	}
	return rows.Err()
}

func authLoadDecisions(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT decision_id, rev, task_id, task_incarnation, target_ref, target_attempt,
			target_cancel_gen, auth_digest, canonical_terms_bytes, terms_json, state, expires_at, use_ttl_seconds,
			absolute_use_until_cap, owner_actor, recipient_id, allowed_text_mode, human_only, critical, class,
			receipt_id, superseded_by_decision, superseded_by_rev, disposition_hold_reason, owned_by_target_id, created_at
		FROM qm_auth.decisions`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.decisions: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			d               waitauthority.DecisionRecord
			gen             int64
			canon, terms    []byte
			state           string
			expires, absCap *time.Time
			createdAt       time.Time
			ttl             *int64
		)
		if err := rows.Scan(&d.DecisionID, &d.Rev, &d.BeadID, &d.BeadIncarnation, &d.TargetRef, &d.TargetAttempt,
			&gen, &d.AuthDigest, &canon, &terms, &state, &expires, &ttl, &absCap, &d.OwnerActor, &d.RecipientID,
			&d.AllowedTextMode, &d.HumanOnly, &d.Critical, &d.Class, &d.ReceiptID, &d.SupersededByDecision,
			&d.SupersededByRev, &d.DispositionHoldReason, &d.OwnedByTargetID, &createdAt); err != nil {
			return fmt.Errorf("%w: scan qm_auth.decisions: %v", store.ErrCorrupt, err)
		}
		d.TargetCancelGen = uint64(gen)
		if len(canon) > 0 {
			d.CanonicalTermsBytes = canon
		}
		if err := authUnmarshal(terms, &d.Terms, "terms_json"); err != nil {
			return err
		}
		d.State = waitauthority.DecisionState(state)
		d.ExpiresAt, d.AbsoluteUseUntilCap, d.UseTTLSeconds = authUTCPtr(expires), authUTCPtr(absCap), ttl
		d.CreatedAt = createdAt.UTC()
		rec := d
		snap.Decisions[waitauthority.DecisionKey(d.DecisionID, d.Rev)] = &rec
	}
	return rows.Err()
}

func authLoadReceipts(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT receipt_id, installation_id, history_lineage, epoch, decision_id, rev, task_id,
			task_incarnation, target_ref, auth_digest, disposition, choice_tag, option_id, option_or_text_digest,
			comment_present, comment_text, comment_digest, successor_terms_digest, reason_text, reason_digest,
			chooser_json, auth_mode, accepted_at, use_until, commit_pos
		FROM qm_auth.receipts`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.receipts: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r          waitauthority.ReceiptRecord
			epoch, pos int64
			chooser    []byte
			authMode   string
			accepted   time.Time
			useUntil   *time.Time
		)
		if err := rows.Scan(&r.ReceiptID, &r.InstallationID, &r.HistoryLineage, &epoch, &r.DecisionID, &r.Rev, &r.BeadID,
			&r.BeadIncarnation, &r.TargetRef, &r.AuthDigest, &r.Disposition, &r.ChoiceTag, &r.OptionID,
			&r.OptionOrTextDigest, &r.CommentPresent, &r.CommentText, &r.CommentDigest, &r.SuccessorTermsDigest,
			&r.ReasonText, &r.ReasonDigest, &chooser, &authMode, &accepted, &useUntil, &pos); err != nil {
			return fmt.Errorf("%w: scan qm_auth.receipts: %v", store.ErrCorrupt, err)
		}
		r.Epoch, r.CommitPos = uint64(epoch), uint64(pos)
		if err := authUnmarshal(chooser, &r.Chooser, "chooser_json"); err != nil {
			return err
		}
		r.AuthMode = waitauthority.AuthMode(authMode)
		r.AcceptedAt, r.UseUntil = accepted.UTC(), authUTCPtr(useUntil)
		rec := r
		snap.Receipts[r.ReceiptID] = &rec
	}
	return rows.Err()
}

func authLoadSubmissions(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT submission_id, task_id, decision_id, decision_rev, target_id, principal_id,
			idempotency_hash, state, receipt_id, created_at, updated_at
		FROM qm_auth.submissions`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.submissions: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			x                waitauthority.SubmissionRecord
			state            string
			created, updated time.Time
		)
		if err := rows.Scan(&x.SubmissionID, &x.BeadID, &x.DecisionID, &x.DecisionRev, &x.TargetID, &x.PrincipalID,
			&x.IdempotencyHash, &state, &x.ReceiptID, &created, &updated); err != nil {
			return fmt.Errorf("%w: scan qm_auth.submissions: %v", store.ErrCorrupt, err)
		}
		x.State = waitauthority.SubmissionState(state)
		x.CreatedAt, x.UpdatedAt = created.UTC(), updated.UTC()
		rec := x
		snap.Submissions[x.SubmissionID] = &rec
	}
	return rows.Err()
}

func authLoadTargets(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT target_id, run_id, run_kind, verb, task_id, task_incarnation, attempt, cancel_gen,
			state, terminal, canceled, parent_run_id, root_run_id, depth, slot, trigger_decision_id,
			trigger_receipt_id, trigger_slot_id, head_sha, head_drifted, effect_manifest_digest,
			checked_preview_digest, created_at, updated_at, finished_at
		FROM qm_auth.targets`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.targets: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			t                waitauthority.TargetRecord
			gen              int64
			state            string
			created, updated time.Time
			finished         *time.Time
		)
		if err := rows.Scan(&t.TargetID, &t.RunID, &t.RunKind, &t.Verb, &t.BeadID, &t.BeadIncarnation, &t.Attempt, &gen,
			&state, &t.Terminal, &t.Canceled, &t.ParentRunID, &t.RootRunID, &t.Depth, &t.Slot, &t.TriggerDecisionID,
			&t.TriggerReceiptID, &t.TriggerSlotID, &t.HeadSHA, &t.HeadDrifted, &t.EffectManifestDigest,
			&t.CheckedPreviewDigest, &created, &updated, &finished); err != nil {
			return fmt.Errorf("%w: scan qm_auth.targets: %v", store.ErrCorrupt, err)
		}
		t.CancelGen = uint64(gen)
		t.State = waitauthority.RunState(state)
		t.CreatedAt, t.UpdatedAt, t.FinishedAt = created.UTC(), updated.UTC(), authUTCPtr(finished)
		rec := t
		snap.Targets[t.TargetID] = &rec
	}
	return rows.Err()
}

func authLoadDeliveries(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT delivery_id, task_id, decision_id, receipt_id, target_id, recipient_id, state,
			not_after, acked_at, reconciliation_marker
		FROM qm_auth.deliveries`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.deliveries: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			x               waitauthority.DeliveryRecord
			state           string
			notAfter, acked *time.Time
		)
		if err := rows.Scan(&x.DeliveryID, &x.BeadID, &x.DecisionID, &x.ReceiptID, &x.TargetID, &x.RecipientID, &state,
			&notAfter, &acked, &x.ReconciliationMarker); err != nil {
			return fmt.Errorf("%w: scan qm_auth.deliveries: %v", store.ErrCorrupt, err)
		}
		x.State = waitauthority.DeliveryState(state)
		x.NotAfter, x.AckedAt = authUTCPtr(notAfter), authUTCPtr(acked)
		rec := x
		snap.Deliveries[x.DeliveryID] = &rec
	}
	return rows.Err()
}

func authLoadEffectSlots(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT target_id, slot_id, child_instance_id, task_id, task_incarnation, attempt,
			decision_id, decision_rev, receipt_id, kind, target, head_sha, use_until, use_gen, state, provenance,
			intent_key, evidence, fence_term, sink_fenceable, invalidated, invalid_reason
		FROM qm_auth.effect_slots`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.effect_slots: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			x                 waitauthority.EffectSlotRecord
			useUntil          time.Time
			useGen, term      int64
			state, provenance string
		)
		if err := rows.Scan(&x.TargetID, &x.SlotID, &x.ChildInstanceID, &x.BeadID, &x.BeadIncarnation, &x.Attempt,
			&x.DecisionID, &x.DecisionRev, &x.ReceiptID, &x.Kind, &x.Target, &x.HeadSHA, &useUntil, &useGen, &state,
			&provenance, &x.IntentKey, &x.Evidence, &term, &x.SinkFenceable, &x.Invalidated, &x.InvalidReason); err != nil {
			return fmt.Errorf("%w: scan qm_auth.effect_slots: %v", store.ErrCorrupt, err)
		}
		key := waitauthority.EffectSlotKey(x.TargetID, x.SlotID)
		if x.ChildInstanceID == authUnclaimedChildPrefix+key {
			x.ChildInstanceID = ""
		}
		x.UseUntil, x.UseGen, x.FenceTerm = useUntil.UTC(), uint64(useGen), uint64(term)
		x.State, x.Provenance = waitauthority.EffectState(state), waitauthority.EffectProvenance(provenance)
		rec := x
		snap.EffectSlots[key] = &rec
	}
	return rows.Err()
}

func authLoadObligations(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT obligation_id, version, task_id, task_incarnation, kind, state, issuer, target_ref,
			command_digest, evidence_requirement, created_at, created_commit_pos, resolved_at, human_reported_at,
			reported_outcome_digest, reporter_json
		FROM qm_auth.obligations`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.obligations: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			o                  waitauthority.ObligationRecord
			state              string
			created            time.Time
			pos                int64
			resolved, reported *time.Time
			reporter           []byte
		)
		if err := rows.Scan(&o.ObligationID, &o.Version, &o.BeadID, &o.BeadIncarnation, &o.Kind, &state, &o.Issuer,
			&o.TargetRef, &o.CommandDigest, &o.EvidenceRequirement, &created, &pos, &resolved, &reported,
			&o.ReportedOutcomeDigest, &reporter); err != nil {
			return fmt.Errorf("%w: scan qm_auth.obligations: %v", store.ErrCorrupt, err)
		}
		o.State = waitauthority.ObligationState(state)
		o.CreatedAt, o.CreatedCommitPos = created.UTC(), uint64(pos)
		o.ResolvedAt, o.HumanReportedAt = authUTCPtr(resolved), authUTCPtr(reported)
		if err := authUnmarshal(reporter, &o.Reporter, "reporter_json"); err != nil {
			return err
		}
		rec := o
		snap.Obligations[o.ObligationID] = &rec
	}
	return rows.Err()
}

func authLoadChallenges(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT challenge_id, scope, nonce, channel_mechanism, operator_channel_id, issued_at,
			expires_at, installation_id, history_lineage, task_id, task_incarnation, bindings_json,
			expected_successor_terms_bytes, spent, spent_at, spent_by_receipt_id, spent_by_attestation_id
		FROM qm_auth.challenges`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.challenges: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			c                 waitauthority.ChallengeRecord
			scope, mech       string
			issued, expires   time.Time
			bindingsRaw, succ []byte
			spentAt           *time.Time
			bindings          authChallengeBindings
		)
		if err := rows.Scan(&c.ChallengeID, &scope, &c.Nonce, &mech, &c.OperatorChannelID, &issued, &expires,
			&c.InstallationID, &c.HistoryLineage, &c.BeadID, &c.BeadIncarnation, &bindingsRaw, &succ, &c.Spent,
			&spentAt, &c.SpentByReceiptID, &c.SpentByAttestationID); err != nil {
			return fmt.Errorf("%w: scan qm_auth.challenges: %v", store.ErrCorrupt, err)
		}
		if err := authUnmarshal(bindingsRaw, &bindings, "bindings_json"); err != nil {
			return err
		}
		c.Scope, c.ChannelMechanism = waitauthority.CapabilityScope(scope), waitauthority.ChannelMechanism(mech)
		c.IssuedAt, c.ExpiresAt, c.SpentAt = issued.UTC(), expires.UTC(), authUTCPtr(spentAt)
		if len(succ) > 0 {
			c.ExpectedSuccessorTermsBytes = succ
		}
		bindings.applyTo(&c)
		rec := c
		snap.Challenges[c.ChallengeID] = &rec
	}
	return rows.Err()
}

func (b authChallengeBindings) applyTo(c *waitauthority.ChallengeRecord) {
	c.DecisionID, c.Rev, c.AuthDigest, c.TargetRef = b.DecisionID, b.Rev, b.AuthDigest, b.TargetRef
	c.Disposition, c.ChoiceTag, c.OptionOrTextDigest = b.Disposition, b.ChoiceTag, b.OptionOrTextDigest
	c.CommentPresent, c.CommentDigest = b.CommentPresent, b.CommentDigest
	c.ExpectedSuccessorTermsDigest, c.ExpectedReasonDigest = b.ExpectedSuccessorTermsDigest, b.ExpectedReasonDigest
	c.ObligationID, c.ObligationVersion, c.CommandDigest = b.ObligationID, b.ObligationVersion, b.CommandDigest
	c.ReportedOutcomeDigest, c.HumanReportedAt = b.ReportedOutcomeDigest, authUTCPtr(b.HumanReportedAt)
	c.CriteriaRev, c.CriteriaDigest = b.CriteriaRev, b.CriteriaDigest
	c.EvaluatedDeliverableDigest, c.EvaluatedEvidenceBundleDigest = b.EvaluatedDeliverableDigest, b.EvaluatedEvidenceBundleDigest
	c.PriorFailuresAcknowledged, c.PriorFailuresAcknowledgedDigest = b.PriorFailuresAcknowledged, b.PriorFailuresAcknowledgedDigest
	c.DeviceID, c.PresentationNonce, c.PresentationExpiresAt = b.DeviceID, b.PresentationNonce, authUTCPtr(b.PresentationExpiresAt)
}

func authLoadIdempotency(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT key_hash, lineage, principal_id, family, client_key, request_digest, state,
			run_id, run_kind, response_json, tombstone_state, created_at
		FROM qm_auth.idempotency_keys`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.idempotency_keys: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r        waitauthority.IdempotencyRecord
			state    string
			envRaw   []byte
			created  time.Time
			envelope authIdempotencyEnvelope
		)
		if err := rows.Scan(&r.KeyHash, &r.Lineage, &r.PrincipalID, &r.Operation, &r.ClientKey, &r.RequestDigest, &state,
			&r.RunID, &r.RunKind, &envRaw, &r.TombstoneState, &created); err != nil {
			return fmt.Errorf("%w: scan qm_auth.idempotency_keys: %v", store.ErrCorrupt, err)
		}
		if err := authUnmarshal(envRaw, &envelope, "idempotency response_json"); err != nil {
			return err
		}
		r.Status = envelope.Status
		if envelope.ResponseText != nil {
			r.ResponseJSON = []byte(*envelope.ResponseText)
		}
		r.Tombstone = state == "tombstone"
		r.AcceptedAt = created.UTC()
		rec := r
		snap.Idempotency[r.KeyHash] = &rec
	}
	return rows.Err()
}

func authLoadCancellations(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT cancel_id, target_kind, target_id, task_id, incarnation, expected_stamp,
			principal_id, reason, idempotency_hash, disposition, created_at
		FROM qm_auth.cancellations`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.cancellations: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			x       waitauthority.CancellationRecord
			kind    string
			created time.Time
		)
		if err := rows.Scan(&x.CancelID, &kind, &x.TargetID, &x.BeadID, &x.Incarnation, &x.ExpectedStamp,
			&x.PrincipalID, &x.Reason, &x.IdempotencyHash, &x.Disposition, &created); err != nil {
			return fmt.Errorf("%w: scan qm_auth.cancellations: %v", store.ErrCorrupt, err)
		}
		x.TargetKind, x.CreatedAt = waitauthority.ObjectKind(kind), created.UTC()
		rec := x
		snap.Cancellations[x.CancelID] = &rec
	}
	return rows.Err()
}

func authLoadAudit(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT commit_pos, operation, actor, object_id, outcome, reason, recorded_at
		FROM qm_auth.audit_log ORDER BY id`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.audit_log: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			e        waitauthority.AuditEntry
			pos      int64
			recorded time.Time
		)
		if err := rows.Scan(&pos, &e.Operation, &e.Actor, &e.ObjectID, &e.Outcome, &e.Reason, &recorded); err != nil {
			return fmt.Errorf("%w: scan qm_auth.audit_log: %v", store.ErrCorrupt, err)
		}
		e.CommitPos, e.RecordedAt = uint64(pos), recorded.UTC()
		snap.Audit = append(snap.Audit, e)
	}
	return rows.Err()
}

func authLoadOutbox(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT outbox_id, sink, object_id, payload, acked, acked_at, created_at FROM qm_auth.outbox`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.outbox: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			x       waitauthority.OutboxRecord
			acked   *time.Time
			created time.Time
		)
		if err := rows.Scan(&x.OutboxID, &x.Sink, &x.ObjectID, &x.Payload, &x.Acked, &acked, &created); err != nil {
			return fmt.Errorf("%w: scan qm_auth.outbox: %v", store.ErrCorrupt, err)
		}
		x.AckedAt, x.CreatedAt = authUTCPtr(acked), created.UTC()
		rec := x
		snap.Outbox[x.OutboxID] = &rec
	}
	return rows.Err()
}

func authLoadUsedChildren(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT child_instance_id, slot_key FROM qm_auth.used_child_instances`)
	if err != nil {
		return fmt.Errorf("%w: load qm_auth.used_child_instances: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var child, slotKey string
		if err := rows.Scan(&child, &slotKey); err != nil {
			return fmt.Errorf("%w: scan qm_auth.used_child_instances: %v", store.ErrCorrupt, err)
		}
		snap.UsedChildInstances[child] = slotKey
	}
	return rows.Err()
}

// authVerifyRoundTrip reloads the state inside the writing transaction and
// requires it to equal want byte-for-byte, so the committed normalized rows
// always hash to the same state root the Engine sealed against its Witness.
func authVerifyRoundTrip(ctx context.Context, q authQuerier, installationID string, want *waitauthority.StateSnapshot) error {
	got, err := authLoadSnapshot(ctx, q, installationID, false)
	if err != nil {
		return err
	}
	if got.Equal(want) {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrAuthorityRoundTrip, authDescribeDiff(want, got))
}

func authDescribeDiff(want, got *waitauthority.StateSnapshot) string {
	sections := []struct {
		name   string
		wv, gv any
	}{
		{"meta", want.Meta, got.Meta}, {"beads", want.Beads, got.Beads}, {"decisions", want.Decisions, got.Decisions},
		{"receipts", want.Receipts, got.Receipts}, {"submissions", want.Submissions, got.Submissions},
		{"targets", want.Targets, got.Targets}, {"deliveries", want.Deliveries, got.Deliveries},
		{"effect_slots", want.EffectSlots, got.EffectSlots}, {"obligations", want.Obligations, got.Obligations},
		{"challenges", want.Challenges, got.Challenges}, {"idempotency", want.Idempotency, got.Idempotency},
		{"cancellations", want.Cancellations, got.Cancellations}, {"audit", want.Audit, got.Audit},
		{"outbox", want.Outbox, got.Outbox}, {"used_child_instances", want.UsedChildInstances, got.UsedChildInstances},
		{"direct_closes", want.DirectCloses, got.DirectCloses},
		{"board_waits", want.BoardWaits, got.BoardWaits}, {"board_report_challenges", want.BoardChallenges, got.BoardChallenges},
		{"board_reports", want.BoardReports, got.BoardReports},
	}
	var diffs []string
	for _, s := range sections {
		if !authSameJSON(s.wv, s.gv) {
			diffs = append(diffs, s.name)
		}
	}
	if len(diffs) == 0 {
		return "snapshot encoding differs"
	}
	return "sections differ: " + strings.Join(diffs, ", ") + " (timestamps must be microsecond-aligned)"
}
