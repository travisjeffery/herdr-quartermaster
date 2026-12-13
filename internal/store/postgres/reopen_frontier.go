package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// A Frontier is the write frontier a restored store must reach before writers
// may reconnect. It is captured under an open barrier with every writer
// disconnected, so no acknowledged write can follow it, and it is kept outside
// PGDATA in the reopen journal.
const (
	FrontierVersion = 1
	// FrontierKindFencedSnapshot is an exact per-table snapshot taken while
	// writers were fenced on the incarnation that acknowledged the writes.
	FrontierKindFencedSnapshot = "fenced_snapshot"
)

// reopenDigestExcluded lists tables left out of frontier parity: the barrier's
// own bookkeeping and heartbeat-only operational state.
var reopenDigestExcluded = map[string]string{
	"qm_core.store_incarnation": "restore barrier binding",
	"qm_core.restore_barriers":  "restore barrier history",
}

// ReopenDigestExcludedTables returns the tables frontier parity ignores.
func ReopenDigestExcludedTables() []string {
	return slices.Sorted(maps.Keys(reopenDigestExcluded))
}

// TableDigest is one table's row count and order-independent content digest.
type TableDigest struct {
	Rows   int64  `json:"rows"`
	SHA256 string `json:"sha256"`
}

// FrontierBreaker is one autonomy circuit breaker at the frontier, keyed by its
// stored scope.
type FrontierBreaker struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

// Frontier is the recorded write frontier.
type Frontier struct {
	V                  int                        `json:"v"`
	Kind               string                     `json:"kind"`
	InstallationID     string                     `json:"installation_id"`
	HistoryLineage     string                     `json:"history_lineage"`
	BarrierID          string                     `json:"barrier_id"`
	CapStamp           string                     `json:"cap_stamp"`
	ConnectionLimit    int32                      `json:"connection_limit"`
	RecordedAt         time.Time                  `json:"recorded_at"`
	Incarnation        Incarnation                `json:"incarnation"`
	WALLSN             string                     `json:"wal_lsn"`
	Archive            *ArchiveCoverage           `json:"archive_coverage,omitempty"`
	SchemaHead         int                        `json:"schema_head"`
	SchemaEpoch        int64                      `json:"schema_epoch"`
	EventLineage       string                     `json:"event_lineage"`
	EventEpoch         string                     `json:"event_epoch"`
	EventsMaxSeq       int64                      `json:"events_max_seq"`
	EventsMaxEventID   string                     `json:"events_max_event_id"`
	LastWriteAt        *time.Time                 `json:"last_write_at,omitempty"`
	AuthorityCommitPos int64                      `json:"authority_commit_pos"`
	AuthorityStateRoot string                     `json:"authority_state_root"`
	AutonomyStopped    bool                       `json:"autonomy_stopped"`
	AutonomyBreakers   map[string]FrontierBreaker `json:"autonomy_breakers"`
	Tables             map[string]TableDigest     `json:"tables"`
}

// SHA256 returns the hex digest of f's canonical JSON encoding.
func (f Frontier) SHA256() (string, error) {
	raw, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (f Frontier) validate() error {
	var bad []string
	if f.V != FrontierVersion {
		bad = append(bad, fmt.Sprintf("version %d (want %d)", f.V, FrontierVersion))
	}
	if f.Kind != FrontierKindFencedSnapshot {
		bad = append(bad, fmt.Sprintf("kind %q (want %q)", f.Kind, FrontierKindFencedSnapshot))
	}
	if strings.TrimSpace(f.InstallationID) == "" || strings.TrimSpace(f.HistoryLineage) == "" {
		bad = append(bad, "missing installation identity")
	}
	if !reopenBarrierIDRE.MatchString(f.BarrierID) {
		bad = append(bad, fmt.Sprintf("barrier id %q", f.BarrierID))
	}
	if f.RecordedAt.IsZero() {
		bad = append(bad, "missing recorded_at")
	}
	if !f.Incarnation.valid() {
		bad = append(bad, "missing incarnation")
	}
	if f.CapStamp == "" || f.ConnectionLimit < -1 || f.ConnectionLimit == 0 {
		bad = append(bad, "unknown or disabled source database connection policy")
	}
	if f.SchemaHead < 1 || len(f.Tables) == 0 {
		bad = append(bad, "missing schema head or table digests")
	}
	for name, d := range f.Tables {
		if d.Rows < 0 || len(d.SHA256) != 64 {
			bad = append(bad, fmt.Sprintf("table %s digest", name))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: invalid frontier: %s", store.ErrInvalidInput, strings.Join(bad, "; "))
	}
	return nil
}

// storeFacts is what parity compares, read from one snapshot.
type storeFacts struct {
	InstallationID     string
	HistoryLineage     string
	SchemaEpoch        int64
	SchemaHead         int
	WALLSN             string
	EventLineage       string
	EventEpoch         string
	EventsMaxSeq       int64
	EventsMaxEventID   string
	LastWriteAt        *time.Time
	AuthorityCommitPos int64
	AuthorityStateRoot string
	AutonomyStopped    bool
	AutonomyBreakers   map[string]FrontierBreaker
	Tables             map[string]TableDigest
}

// digestSessionSQL pins every setting that changes a row's text form so two
// clusters render identical rows identically.
var digestSessionSQL = []string{
	`SET LOCAL TimeZone = 'UTC'`,
	`SET LOCAL DateStyle = 'ISO, YMD'`,
	`SET LOCAL IntervalStyle = 'postgres'`,
	`SET LOCAL extra_float_digits = 1`,
	`SET LOCAL bytea_output = 'hex'`,
}

// collectStoreFacts reads every parity fact inside tx, which must be a
// REPEATABLE READ transaction so all of them come from one snapshot.
func collectStoreFacts(ctx context.Context, tx pgx.Tx) (storeFacts, error) {
	for _, s := range digestSessionSQL {
		if _, err := tx.Exec(ctx, s); err != nil {
			return storeFacts{}, fmt.Errorf("prepare digest session: %w", err)
		}
	}
	var f storeFacts
	if err := tx.QueryRow(ctx, `
		SELECT installation_id, history_lineage, schema_epoch
		FROM qm_core.store_identity WHERE id = 1`).Scan(&f.InstallationID, &f.HistoryLineage, &f.SchemaEpoch); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return storeFacts{}, fmt.Errorf("%w: qm_core.store_identity is empty", store.ErrCorrupt)
		}
		return storeFacts{}, fmt.Errorf("read qm_core.store_identity: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(version), 0) FROM qm_core.schema_migrations`).Scan(&f.SchemaHead); err != nil {
		return storeFacts{}, fmt.Errorf("read schema head: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT pg_current_wal_flush_lsn()::text`).Scan(&f.WALLSN); err != nil {
		return storeFacts{}, fmt.Errorf("read wal lsn: %w", err)
	}
	var lin, ep *string
	if err := tx.QueryRow(ctx, `SELECT lineage, epoch FROM qm_core.event_log_meta WHERE id = 1`).Scan(&lin, &ep); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return storeFacts{}, fmt.Errorf("read qm_core.event_log_meta: %w", err)
	}
	if lin != nil {
		f.EventLineage = *lin
	}
	if ep != nil {
		f.EventEpoch = *ep
	}
	var maxSeq *int64
	var maxID *string
	if err := tx.QueryRow(ctx, `
		SELECT seq, event_id FROM qm_core.events ORDER BY seq DESC LIMIT 1`).Scan(&maxSeq, &maxID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return storeFacts{}, fmt.Errorf("read events high water: %w", err)
	}
	if maxSeq != nil {
		f.EventsMaxSeq = *maxSeq
	}
	if maxID != nil {
		f.EventsMaxEventID = *maxID
	}
	if err := tx.QueryRow(ctx, `
		SELECT GREATEST(
			(SELECT max(created_at) FROM qm_core.events),
			(SELECT max(updated_at) FROM qm_core.tasks),
			(SELECT max(at) FROM qm_core.journal_entries))`).Scan(&f.LastWriteAt); err != nil {
		return storeFacts{}, fmt.Errorf("read last write time: %w", err)
	}
	if f.LastWriteAt != nil {
		t := f.LastWriteAt.UTC()
		f.LastWriteAt = &t
	}
	var pos *int64
	var root *string
	if err := tx.QueryRow(ctx, `
		SELECT commit_pos, state_root FROM qm_auth.installations WHERE installation_id = $1`,
		f.InstallationID).Scan(&pos, &root); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return storeFacts{}, fmt.Errorf("read authority frontier: %w", err)
	}
	if pos != nil {
		f.AuthorityCommitPos = *pos
	}
	if root != nil {
		f.AuthorityStateRoot = *root
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT stopped FROM qm_core.autonomy_config WHERE id = 1), false)`).Scan(&f.AutonomyStopped); err != nil {
		return storeFacts{}, fmt.Errorf("read autonomy stop: %w", err)
	}
	breakers, err := readBreakers(ctx, tx)
	if err != nil {
		return storeFacts{}, err
	}
	f.AutonomyBreakers = breakers
	tables, err := digestTables(ctx, tx)
	if err != nil {
		return storeFacts{}, err
	}
	f.Tables = tables
	return f, nil
}

func readBreakers(ctx context.Context, q pgx.Tx) (map[string]FrontierBreaker, error) {
	rows, err := q.Query(ctx, `SELECT scope, at, reason FROM qm_core.autonomy_breakers ORDER BY scope`)
	if err != nil {
		return nil, fmt.Errorf("read autonomy breakers: %w", err)
	}
	defer rows.Close()
	out := map[string]FrontierBreaker{}
	for rows.Next() {
		var scope string
		var b FrontierBreaker
		if err := rows.Scan(&scope, &b.At, &b.Reason); err != nil {
			return nil, fmt.Errorf("scan autonomy breaker: %w", err)
		}
		b.At = b.At.UTC()
		out[scope] = b
	}
	return out, rows.Err()
}

// digestTables digests every base table in qm_core and qm_auth except the
// excluded ones. Rows hash in their text form, sorted bytewise, so the digest
// is independent of physical order, OIDs and collation.
func digestTables(ctx context.Context, tx pgx.Tx) (map[string]TableDigest, error) {
	rows, err := tx.Query(ctx, `
		SELECT n.nspname, c.relname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname IN ('qm_core', 'qm_auth')
		  AND c.relkind IN ('r', 'p')
		  AND NOT c.relispartition
		ORDER BY 1, 2`)
	if err != nil {
		return nil, fmt.Errorf("list store tables: %w", err)
	}
	var names [][2]string
	for rows.Next() {
		var nsp, rel string
		if err := rows.Scan(&nsp, &rel); err != nil {
			rows.Close()
			return nil, err
		}
		if _, skip := reopenDigestExcluded[nsp+"."+rel]; skip {
			continue
		}
		names = append(names, [2]string{nsp, rel})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]TableDigest, len(names))
	for _, n := range names {
		ident := pgx.Identifier{n[0], n[1]}.Sanitize()
		d, err := digestOneTable(ctx, tx, ident)
		if err != nil {
			return nil, fmt.Errorf("digest %s.%s: %w", n[0], n[1], err)
		}
		out[n[0]+"."+n[1]] = d
	}
	return out, nil
}

// reopenDigestExcludedColumns lists non-semantic columns excluded when hashing
// specific tables for frontier parity:
//   - qm_core.autonomy_config: release unconditionally sets stopped/stopped_at.
//   - qm_core.tasks: maintenance-path authority replay updates closed/authority
//     columns with updated_at = now(); every semantic task column stays hashed.
//   - qm_auth.installations: recovery-control columns (excluded from
//     waitauthority.ComputeStateRoot) and updated_at change during maintenance
//     replay; all committed columns and state_root stay hashed, and reopen
//     evidence independently checks barrier_state and continuity_proved.
//   - qm_auth.close_proofs, qm_auth.audit_log, qm_auth.task_authority,
//     qm_auth.used_child_instances: wall-clock defaults and surrogate identity
//     IDs are not carried in witness redo snapshots; every semantic column
//     stays hashed and all authority rows are authenticated by state_root.
var reopenDigestExcludedColumns = map[string][]string{
	(pgx.Identifier{"qm_core", "autonomy_config"}).Sanitize():      {"stopped", "stopped_at"},
	(pgx.Identifier{"qm_core", "tasks"}).Sanitize():                {"updated_at"},
	(pgx.Identifier{"qm_auth", "installations"}).Sanitize():        {"barrier_state", "uncertainty_code", "uncertainty_reason", "continuity_proved", "witness_fence_term_floor", "witness_time_high_water_floor", "updated_at"},
	(pgx.Identifier{"qm_auth", "close_proofs"}).Sanitize():         {"id", "created_at"},
	(pgx.Identifier{"qm_auth", "audit_log"}).Sanitize():            {"id"},
	(pgx.Identifier{"qm_auth", "task_authority"}).Sanitize():       {"updated_at"},
	(pgx.Identifier{"qm_auth", "used_child_instances"}).Sanitize(): {"claimed_at"},
}

func digestOneTable(ctx context.Context, tx pgx.Tx, ident string) (TableDigest, error) {
	rowExpr := "t::text"
	if cols := reopenDigestExcludedColumns[ident]; len(cols) > 0 {
		var b strings.Builder
		b.WriteString("(to_jsonb(t)")
		for _, col := range cols {
			b.WriteString(" - '")
			b.WriteString(col)
			b.WriteByte('\'')
		}
		b.WriteString(")::text")
		rowExpr = b.String()
	}
	rows, err := tx.Query(ctx, "SELECT "+rowExpr+" FROM "+ident+" t ORDER BY "+rowExpr+" COLLATE \"C\"")
	if err != nil {
		return TableDigest{}, err
	}
	defer rows.Close()
	h := sha256.New()
	var n int64
	var lenBuf [8]byte
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			return TableDigest{}, err
		}
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(row)))
		h.Write(lenBuf[:])
		h.Write([]byte(row))
		n++
	}
	if err := rows.Err(); err != nil {
		return TableDigest{}, err
	}
	return TableDigest{Rows: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// TableMismatch is one table whose restored content differs from the
// frontier.
type TableMismatch struct {
	Table          string `json:"table"`
	FrontierRows   int64  `json:"frontier_rows"`
	RestoredRows   int64  `json:"restored_rows"`
	FrontierSHA256 string `json:"frontier_sha256,omitempty"`
	RestoredSHA256 string `json:"restored_sha256,omitempty"`
	Missing        string `json:"missing,omitempty"` // "restored" or "frontier"
}

// EventsParity compares the event log high water with the frontier.
type EventsParity struct {
	FrontierMaxSeq int64 `json:"frontier_max_seq"`
	RestoredMaxSeq int64 `json:"restored_max_seq"`
	MissingFrom    int64 `json:"missing_from,omitempty"`
	MissingTo      int64 `json:"missing_to,omitempty"`
	EpochMatches   bool  `json:"epoch_matches"`
}

// AuthorityParity compares the authority commit frontier with the frontier.
type AuthorityParity struct {
	FrontierCommitPos int64 `json:"frontier_commit_pos"`
	RestoredCommitPos int64 `json:"restored_commit_pos"`
	StateRootMatches  bool  `json:"state_root_matches"`
}

// UncoveredInterval is the stretch of acknowledged history the restored store
// does not contain.
type UncoveredInterval struct {
	From         *time.Time `json:"from,omitempty"` // last write the restored store holds
	To           time.Time  `json:"to"`             // the frontier
	EventSeqFrom int64      `json:"event_seq_from,omitempty"`
	EventSeqTo   int64      `json:"event_seq_to,omitempty"`
}

type parityResult struct {
	failures  []string
	tables    []TableMismatch
	events    EventsParity
	authority AuthorityParity
	uncovered *UncoveredInterval
}

// compareFrontier checks restored facts against an exact fenced frontier.
func compareFrontier(f Frontier, got storeFacts) parityResult {
	var r parityResult
	if got.InstallationID != f.InstallationID || got.HistoryLineage != f.HistoryLineage {
		r.failures = append(r.failures, fmt.Sprintf("store identity %s/%s != frontier %s/%s",
			got.InstallationID, got.HistoryLineage, f.InstallationID, f.HistoryLineage))
	}
	if got.SchemaHead != f.SchemaHead {
		r.failures = append(r.failures, fmt.Sprintf("schema head %d != frontier %d", got.SchemaHead, f.SchemaHead))
	}
	names := map[string]struct{}{}
	for n := range f.Tables {
		names[n] = struct{}{}
	}
	for n := range got.Tables {
		names[n] = struct{}{}
	}
	for _, n := range slices.Sorted(maps.Keys(names)) {
		want, inF := f.Tables[n]
		have, inG := got.Tables[n]
		switch {
		case !inG:
			r.tables = append(r.tables, TableMismatch{Table: n, FrontierRows: want.Rows, FrontierSHA256: want.SHA256, Missing: "restored"})
		case !inF:
			r.tables = append(r.tables, TableMismatch{Table: n, RestoredRows: have.Rows, RestoredSHA256: have.SHA256, Missing: "frontier"})
		case n == "qm_core.autonomy_breakers" && breakerSubset(got.AutonomyBreakers, f.AutonomyBreakers) && want.Rows == int64(len(f.AutonomyBreakers)) && have.Rows == int64(len(got.AutonomyBreakers)):
			// The external frontier supplies the missing rows. Release restores
			// them, then checks their exact digest before admitting writers.
			continue
		case want != have:
			r.tables = append(r.tables, TableMismatch{Table: n, FrontierRows: want.Rows, RestoredRows: have.Rows, FrontierSHA256: want.SHA256, RestoredSHA256: have.SHA256})
		}
	}
	if len(r.tables) > 0 {
		r.failures = append(r.failures, fmt.Sprintf("%d table(s) differ from the frontier", len(r.tables)))
	}
	r.events = EventsParity{
		FrontierMaxSeq: f.EventsMaxSeq,
		RestoredMaxSeq: got.EventsMaxSeq,
		EpochMatches:   got.EventLineage == f.EventLineage && got.EventEpoch == f.EventEpoch,
	}
	if got.EventsMaxSeq < f.EventsMaxSeq {
		r.events.MissingFrom, r.events.MissingTo = got.EventsMaxSeq+1, f.EventsMaxSeq
		r.failures = append(r.failures, fmt.Sprintf("events %d..%d are missing", r.events.MissingFrom, r.events.MissingTo))
	} else if got.EventsMaxSeq > f.EventsMaxSeq {
		r.failures = append(r.failures, fmt.Sprintf("events high water %d is past the frontier %d", got.EventsMaxSeq, f.EventsMaxSeq))
	} else if got.EventsMaxEventID != f.EventsMaxEventID {
		r.failures = append(r.failures, fmt.Sprintf("event at seq %d is %q, frontier has %q", f.EventsMaxSeq, got.EventsMaxEventID, f.EventsMaxEventID))
	}
	r.authority = AuthorityParity{
		FrontierCommitPos: f.AuthorityCommitPos,
		RestoredCommitPos: got.AuthorityCommitPos,
		StateRootMatches:  got.AuthorityStateRoot == f.AuthorityStateRoot,
	}
	if got.AuthorityCommitPos != f.AuthorityCommitPos || got.AuthorityStateRoot != f.AuthorityStateRoot {
		r.failures = append(r.failures, fmt.Sprintf("authority commit %d (%q) != frontier %d (%q)",
			got.AuthorityCommitPos, got.AuthorityStateRoot, f.AuthorityCommitPos, f.AuthorityStateRoot))
	}
	if !r.events.EpochMatches || got.SchemaEpoch != f.SchemaEpoch {
		r.failures = append(r.failures, "schema or event epoch differs from the recorded frontier")
	}
	if len(r.failures) > 0 {
		// Row timestamps are not a commit clock. Don't report one as the
		// start of the uncovered interval when that bound is unknown.
		r.uncovered = &UncoveredInterval{To: f.RecordedAt}
		if r.events.MissingTo > 0 {
			r.uncovered.EventSeqFrom, r.uncovered.EventSeqTo = r.events.MissingFrom, r.events.MissingTo
		}
	}
	sort.Strings(r.failures)
	return r
}

func breakerSubset(have, want map[string]FrontierBreaker) bool {
	for scope, b := range have {
		w, ok := want[scope]
		if !ok || !b.At.Equal(w.At) || b.Reason != w.Reason {
			return false
		}
	}
	return true
}

func newFrontier(facts storeFacts, barrierID string, recordedAt time.Time, inc Incarnation) Frontier {
	return Frontier{
		V:                  FrontierVersion,
		Kind:               FrontierKindFencedSnapshot,
		InstallationID:     facts.InstallationID,
		HistoryLineage:     facts.HistoryLineage,
		BarrierID:          barrierID,
		RecordedAt:         recordedAt.UTC(),
		Incarnation:        inc,
		WALLSN:             facts.WALLSN,
		SchemaHead:         facts.SchemaHead,
		SchemaEpoch:        facts.SchemaEpoch,
		EventLineage:       facts.EventLineage,
		EventEpoch:         facts.EventEpoch,
		EventsMaxSeq:       facts.EventsMaxSeq,
		EventsMaxEventID:   facts.EventsMaxEventID,
		LastWriteAt:        facts.LastWriteAt,
		AuthorityCommitPos: facts.AuthorityCommitPos,
		AuthorityStateRoot: facts.AuthorityStateRoot,
		AutonomyStopped:    facts.AutonomyStopped,
		AutonomyBreakers:   facts.AutonomyBreakers,
		Tables:             facts.Tables,
	}
}
