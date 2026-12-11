package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// The writer gate of the restore/reopen barrier.
//
// Every connection a writer role (qm_app, qm_worker, qm_authority) makes runs
// the gate before it is used: in Open, in every new pooled connection
// (pgxpool AfterConnect), in DialDedicated and in HealthCheck. The gate
// refuses the connection unless
//
//   - qm_core.store_incarnation and qm_core.restore_barriers exist and are
//     readable,
//   - the live cluster incarnation equals the bound one, and
//   - no restore barrier is open.
//
// The maintenance path (the cluster admin role used by `store reopen`) and the
// read-only roles are not gated.

// ErrRestoreBarrier reports that a writer connection was refused because the
// store is behind a restore barrier.
var ErrRestoreBarrier = errors.New("postgres store is fenced by a restore barrier")

// Gate refusal reasons.
const (
	GateSchemaMissing      = "schema_missing"
	GateUnreadable         = "gate_unreadable"
	GateUnbound            = "incarnation_unbound"
	GateIncarnationChanged = "incarnation_changed"
	GateBarrierOpen        = "barrier_open"
)

// reopenGatedRoles are the writer roles the gate applies to.
var reopenGatedRoles = []string{RoleApp, RoleWorker, RoleAuthority}

// IsReopenGatedRole reports whether role is a writer role held behind the
// restore/reopen barrier.
func IsReopenGatedRole(role string) bool {
	return slices.Contains(reopenGatedRoles, strings.TrimSpace(role))
}

// Incarnation identifies one physical incarnation of the store database: the
// cluster system identifier (new on initdb), the WAL timeline (new after
// archive recovery or promotion) and the OID of qm_core.store_incarnation
// (new whenever a restore recreates the table).
type Incarnation struct {
	SystemIdentifier string `json:"system_identifier"`
	TimelineID       int64  `json:"timeline_id"`
	AnchorOID        int64  `json:"anchor_oid"`
}

// Equal reports whether i and o name the same incarnation.
func (i Incarnation) Equal(o Incarnation) bool {
	return i.SystemIdentifier == o.SystemIdentifier && i.TimelineID == o.TimelineID && i.AnchorOID == o.AnchorOID
}

func (i Incarnation) valid() bool {
	if i.TimelineID < 1 || i.AnchorOID < 1 || i.SystemIdentifier == "" {
		return false
	}
	_, err := strconv.ParseUint(i.SystemIdentifier, 10, 64)
	return err == nil
}

func (i Incarnation) String() string {
	return fmt.Sprintf("system %s timeline %d anchor %d", i.SystemIdentifier, i.TimelineID, i.AnchorOID)
}

// RestoreBarrierError is the typed refusal returned by the writer gate.
type RestoreBarrierError struct {
	Reason    string       `json:"reason"`
	BarrierID string       `json:"barrier_id,omitempty"`
	State     string       `json:"state,omitempty"`
	Live      *Incarnation `json:"live,omitempty"`
	Bound     *Incarnation `json:"bound,omitempty"`
	Detail    string       `json:"detail,omitempty"`
}

func (e *RestoreBarrierError) Error() string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(ErrRestoreBarrier.Error())
	b.WriteString(": ")
	switch e.Reason {
	case GateSchemaMissing:
		b.WriteString("restore barrier schema is missing (apply store migrations)")
	case GateUnreadable:
		b.WriteString("restore barrier state is unreadable")
	case GateUnbound:
		b.WriteString("store is not bound to a cluster incarnation")
	case GateIncarnationChanged:
		b.WriteString("cluster incarnation changed since the store was last released")
		if e.Live != nil && e.Bound != nil {
			fmt.Fprintf(&b, " (bound %s, live %s)", e.Bound, e.Live)
		}
	case GateBarrierOpen:
		fmt.Fprintf(&b, "barrier %s is %s", e.BarrierID, e.State)
	default:
		b.WriteString(e.Reason)
	}
	if e.Detail != "" {
		b.WriteString(": ")
		b.WriteString(e.Detail)
	}
	b.WriteString("; run `quartermaster store reopen status`")
	return b.String()
}

func (e *RestoreBarrierError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return []error{ErrRestoreBarrier, store.ErrUnavailable}
}

type gateBarrier struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Reason string `json:"reason"`
}

type gateSnapshot struct {
	Live        *Incarnation `json:"live"`
	Bound       *Incarnation `json:"bound"`
	OpenBarrier *gateBarrier `json:"open_barrier"`
}

const reopenGateSQL = `
SELECT json_build_object(
    'live', (SELECT json_build_object(
                 'system_identifier', l.system_identifier,
                 'timeline_id', l.timeline_id,
                 'anchor_oid', l.anchor_oid)
             FROM qm_core.live_store_incarnation() l),
    'bound', (SELECT json_build_object(
                  'system_identifier', b.system_identifier,
                  'timeline_id', b.timeline_id,
                  'anchor_oid', b.anchor_oid)
              FROM qm_core.store_incarnation b WHERE b.id = 1),
    'open_barrier', (SELECT json_build_object('id', r.id, 'state', r.state, 'reason', r.reason)
                     FROM qm_core.restore_barriers r
                     WHERE r.state <> 'released'
                     ORDER BY r.opened_at
                     LIMIT 1)
)::text`

func readGateSnapshot(ctx context.Context, q queryRower) (gateSnapshot, error) {
	var raw string
	if err := q.QueryRow(ctx, reopenGateSQL).Scan(&raw); err != nil {
		return gateSnapshot{}, err
	}
	var snap gateSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return gateSnapshot{}, fmt.Errorf("%w: parse restore barrier gate: %v", store.ErrCorrupt, err)
	}
	return snap, nil
}

// evaluateGate turns a gate snapshot into a refusal, or nil when writers may
// connect.
func evaluateGate(s gateSnapshot) error {
	if s.Live == nil || !s.Live.valid() {
		return &RestoreBarrierError{Reason: GateUnreadable, Detail: "live cluster incarnation unavailable"}
	}
	if s.OpenBarrier != nil {
		return &RestoreBarrierError{
			Reason: GateBarrierOpen, BarrierID: s.OpenBarrier.ID, State: s.OpenBarrier.State,
			Live: s.Live, Bound: s.Bound,
		}
	}
	if s.Bound == nil {
		return &RestoreBarrierError{Reason: GateUnbound, Live: s.Live}
	}
	if !s.Live.Equal(*s.Bound) {
		return &RestoreBarrierError{Reason: GateIncarnationChanged, Live: s.Live, Bound: s.Bound}
	}
	return nil
}

// checkReopenGate runs the writer gate on one connection.
func checkReopenGate(ctx context.Context, q queryRower) error {
	snap, err := readGateSnapshot(ctx, q)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			switch pgErr.Code {
			case "42P01", "42883", "3F000": // undefined_table, undefined_function, invalid_schema_name
				return &RestoreBarrierError{Reason: GateSchemaMissing, Detail: pgErr.Message}
			}
		}
		return &RestoreBarrierError{Reason: GateUnreadable, Detail: err.Error()}
	}
	return evaluateGate(snap)
}

// CheckReopenGate runs the writer gate on a pooled connection of db and
// returns a *RestoreBarrierError when writers must stay fenced. It applies
// to any role, so the maintenance path can ask what a writer would see.
func (db *DB) CheckReopenGate(ctx context.Context) error {
	if db == nil || db.pool == nil {
		return fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	conn, err := db.pool.Acquire(ctx)
	if err != nil {
		var rb *RestoreBarrierError
		if errors.As(err, &rb) {
			return rb
		}
		return fmt.Errorf("%w: acquire connection for restore barrier gate: %v", store.ErrUnavailable, err)
	}
	defer conn.Release()
	return checkReopenGate(ctx, conn.Conn())
}
