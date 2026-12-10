package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *DistillStore implements store.DistillStore.
var _ store.DistillStore = (*DistillStore)(nil)

// DistillStore persists distillation proposals (qm_core.distill_proposals,
// unique per (kind, normalized_key)) and the scan watermark
// (qm_core.distill_scan_state).
type DistillStore struct {
	opxBase
}

// NewDistillStore returns the Postgres DistillStore over db.
func NewDistillStore(db *DB, opts OperationalOptions) *DistillStore {
	return &DistillStore{opxBase: opxNewBase(db, opts)}
}

const opxDistillCols = `id, kind, status, class, signal, normalized_key, summary, occurrences, first_seen, last_seen,
	source_tasks, evidence, seen_fingerprints, action_json, approved_at, approved_by, approved_via, applied_at,
	applied_result, dismissed_at, dismissed_by, dismissed_via, dismiss_reason`

func opxScanDistill(row pgx.Row) (store.DistillProposal, error) {
	var (
		p                                store.DistillProposal
		first, last                      time.Time
		sources, evidence, fps           []string
		action                           []byte
		approvedAt, appliedAt, dismissed *time.Time
	)
	if err := row.Scan(&p.ID, &p.Kind, &p.Status, &p.Class, &p.Signal, &p.NormalizedKey, &p.Summary, &p.Occurrences,
		&first, &last, &sources, &evidence, &fps, &action, &approvedAt, &p.ApprovedBy, &p.ApprovedVia, &appliedAt,
		&p.AppliedResult, &dismissed, &p.DismissedBy, &p.DismissedVia, &p.DismissReason); err != nil {
		return store.DistillProposal{}, err
	}
	p.FirstSeen, p.LastSeen = opxScanTime(first), opxScanTime(last)
	p.SourceBeads, p.Evidence, p.SeenFingerprints = opxNilIfEmpty(sources), opxNilIfEmpty(evidence), opxNilIfEmpty(fps)
	if err := opxUnmarshal("distill proposal "+p.ID+" action", action, &p.Action); err != nil {
		return store.DistillProposal{}, err
	}
	p.ApprovedAt, p.AppliedAt, p.DismissedAt = opxFromNull(approvedAt), opxFromNull(appliedAt), opxFromNull(dismissed)
	return p, nil
}

func (d *DistillStore) proposals(ctx context.Context, q opxQuerier, where string, args ...any) ([]store.DistillProposal, error) {
	rows, err := q.Query(ctx, `SELECT `+opxDistillCols+` FROM qm_core.distill_proposals `+where, args...)
	if err != nil {
		return nil, opxMapErr(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.DistillProposal, error) {
		return opxScanDistill(row)
	})
	if err != nil {
		return nil, opxMapErr(err)
	}
	store.SortDistillProposals(out)
	return out, nil
}

func opxUpsertDistill(ctx context.Context, tx pgx.Tx, p store.DistillProposal) error {
	action, err := opxJSON(p.Action)
	if err != nil {
		return err
	}
	// A proposal replaces any stored row with the same id or (kind, key).
	if _, err := tx.Exec(ctx, `DELETE FROM qm_core.distill_proposals WHERE id = $1 OR (kind = $2 AND normalized_key = $3)`,
		p.ID, p.Kind, p.NormalizedKey); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO qm_core.distill_proposals (`+opxDistillCols+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23)`,
		p.ID, p.Kind, p.Status, p.Class, p.Signal, p.NormalizedKey, p.Summary, p.Occurrences,
		opxLedgerTime(p.FirstSeen), opxLedgerTime(p.LastSeen), opxStrs(p.SourceBeads), opxStrs(p.Evidence),
		opxStrs(p.SeenFingerprints), action, opxNullTime(p.ApprovedAt), p.ApprovedBy, p.ApprovedVia,
		opxNullTime(p.AppliedAt), p.AppliedResult, opxNullTime(p.DismissedAt), p.DismissedBy, p.DismissedVia,
		p.DismissReason)
	return err
}

// Load returns every proposal in canonical review order. ok reports whether any
// proposal or scan watermark has been stored.
func (d *DistillStore) Load(ctx context.Context) (store.DistillState, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.DistillState{}, false, err
	}
	st := store.DistillState{Version: store.DistillSchemaVersion, Proposals: []store.DistillProposal{}}
	var scanRow bool
	err := d.inReadTx(ctx, func(tx pgx.Tx) error {
		ps, err := d.proposals(ctx, tx, ``)
		if err != nil {
			return err
		}
		if ps != nil {
			st.Proposals = ps
		}
		var scan *time.Time
		err = tx.QueryRow(ctx, `SELECT last_scan_at FROM qm_core.distill_scan_state WHERE id = 1`).Scan(&scan)
		scanRow = err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		st.LastScanAt = opxFromNull(scan)
		return nil
	})
	if err != nil {
		return store.DistillState{}, false, err
	}
	return st, scanRow || len(st.Proposals) > 0, nil
}

// Save replaces the whole proposal set and scan watermark atomically.
func (d *DistillStore) Save(ctx context.Context, st store.DistillState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkWritable(); err != nil {
		return err
	}
	if st.Version != 0 && st.Version != store.DistillSchemaVersion {
		return fmt.Errorf("%w: distill state version %d is unsupported", store.ErrInvalidInput, st.Version)
	}
	return d.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "distill"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM qm_core.distill_proposals`); err != nil {
			return err
		}
		for _, p := range st.Proposals {
			if strings.TrimSpace(p.ID) == "" {
				if p.Kind == "" || p.NormalizedKey == "" {
					return fmt.Errorf("%w: proposal id or (kind, normalized_key) required", store.ErrInvalidInput)
				}
				p.ID = store.DistillProposalID(p.Kind, p.NormalizedKey)
			}
			if err := opxUpsertDistill(ctx, tx, p); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO qm_core.distill_scan_state (id, last_scan_at) VALUES (1, $1)
			ON CONFLICT (id) DO UPDATE SET last_scan_at = EXCLUDED.last_scan_at`, opxNullTime(st.LastScanAt))
		return err
	})
}

func (d *DistillStore) GetProposal(ctx context.Context, id string) (store.DistillProposal, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.DistillProposal{}, false, err
	}
	pool, err := d.pool()
	if err != nil {
		return store.DistillProposal{}, false, err
	}
	ps, err := d.proposals(ctx, pool, `WHERE id = $1`, id)
	if err != nil || len(ps) == 0 {
		return store.DistillProposal{}, false, err
	}
	return ps[0], true, nil
}

// UpsertProposal takes the distill lock itself; callers already inside
// WithLock must use Load/Save instead.
func (d *DistillStore) UpsertProposal(ctx context.Context, p store.DistillProposal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkWritable(); err != nil {
		return err
	}
	if strings.TrimSpace(p.ID) == "" {
		if p.Kind == "" || p.NormalizedKey == "" {
			return fmt.Errorf("%w: proposal id or (kind, normalized_key) required", store.ErrInvalidInput)
		}
		p.ID = store.DistillProposalID(p.Kind, p.NormalizedKey)
	}
	return d.WithLock(ctx, func() error {
		return d.inTx(ctx, func(tx pgx.Tx) error {
			if err := opxXactLock(ctx, tx, "distill"); err != nil {
				return err
			}
			return opxUpsertDistill(ctx, tx, p)
		})
	})
}

func (d *DistillStore) ListProposals(ctx context.Context, status string) ([]store.DistillProposal, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pool, err := d.pool()
	if err != nil {
		return nil, err
	}
	status = strings.TrimSpace(status)
	var out []store.DistillProposal
	if status == "" {
		out, err = d.proposals(ctx, pool, ``)
	} else {
		out, err = d.proposals(ctx, pool, `WHERE status = $1`, status)
	}
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []store.DistillProposal{}
	}
	return out, nil
}

// SetLastScanAt takes the distill lock itself; callers already inside
// WithLock must use Load/Save instead.
func (d *DistillStore) SetLastScanAt(ctx context.Context, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkWritable(); err != nil {
		return err
	}
	return d.WithLock(ctx, func() error {
		return d.inTx(ctx, func(tx pgx.Tx) error {
			if err := opxXactLock(ctx, tx, "distill"); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO qm_core.distill_scan_state (id, last_scan_at) VALUES (1, $1)
				ON CONFLICT (id) DO UPDATE SET last_scan_at = EXCLUDED.last_scan_at`, opxNullTime(at))
			return err
		})
	})
}

// WithLock is a blocking, non-reentrant distill lock.
func (d *DistillStore) WithLock(ctx context.Context, fn func() error) error {
	return d.withSessionLock(ctx, "distill", false, "", fn)
}
