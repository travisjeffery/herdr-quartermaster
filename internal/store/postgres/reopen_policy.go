package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// A physical copy replays both the barrier row and the pg_database tuple
// written by the same fencing transaction. A later ALTER DATABASE (including
// setting a zero limit again) produces a different tuple. Never infer the
// origin of a zero limit from its value or from the target's copy alone.
func readCapStamp(ctx context.Context, tx pgx.Tx) (limit int32, stamp string, err error) {
	err = tx.QueryRow(ctx, `SELECT datconnlimit, oid::text || '/' || xmin::text || '/' || ctid::text FROM pg_catalog.pg_database WHERE datname=current_database()`).Scan(&limit, &stamp)
	return
}

func checkCapStamp(ctx context.Context, tx pgx.Tx, want string) error {
	limit, stamp, err := readCapStamp(ctx, tx)
	if err != nil {
		return err
	}
	if want == "" {
		return fmt.Errorf("%w: this database has not been fenced (run `store reopen fence` on it)", ErrReopenRefused)
	}
	if limit != 0 || want != stamp {
		return fmt.Errorf("%w: database cap changed since fencing", ErrReopenRefused)
	}
	return nil
}

func (r *Reopener) bindDatabaseFence(ctx context.Context, tx pgx.Tx, snap gateSnapshot, b Barrier, created bool) (Barrier, error) {
	limit, stamp, err := readCapStamp(ctx, tx)
	if err != nil {
		return b, err
	}
	same := b.ObservedIncarnation.Equal(*snap.Live)
	if !created && same && limit == 0 && stamp == b.CapStamp {
		return b, nil
	}
	policy := limit
	switch {
	case !created && same:
		// An administrator changed this database policy since the fence. Keep the
		// stricter policy; an independently imposed zero stays zero.
		if b.OriginalConnLimit >= 0 && (policy < 0 || b.OriginalConnLimit < policy) {
			policy = b.OriginalConnLimit
		}
	case !created && !same && limit == 0 && snap.Bound != nil && b.BoundIncarnation != nil && b.BoundIncarnation.Equal(*snap.Bound) && b.ObservedIncarnation.Equal(*snap.Bound) && snap.Live.SystemIdentifier == snap.Bound.SystemIdentifier && snap.Live.AnchorOID == snap.Bound.AnchorOID && snap.Live.TimelineID > snap.Bound.TimelineID && b.CapStamp == stamp && r.opts.Journal != nil:
		var id string
		if err := tx.QueryRow(ctx, `SELECT installation_id FROM qm_core.store_identity WHERE id=1`).Scan(&id); err != nil {
			return b, err
		}
		// If evidence is unavailable, don't overwrite the source stamp: keep the
		// already-zero database fenced so an operator can retry the comparison.
		f, _, err := r.freshFrontier(id, *snap.Live, b.ID)
		if err != nil {
			return b, err
		}
		if f.BarrierID != b.ID || !f.Incarnation.Equal(*snap.Bound) || f.CapStamp != stamp || f.ConnectionLimit != b.OriginalConnLimit {
			return b, fmt.Errorf("%w: inherited cap does not match the recorded source fence", ErrReopenRefused)
		}
		policy = f.ConnectionLimit
	}
	if limit != 0 {
		if err := setDatabaseConnectionLimit(ctx, tx, 0); err != nil {
			return b, err
		}
		limit, stamp, err = readCapStamp(ctx, tx)
		if err != nil {
			return b, err
		}
		if limit != 0 {
			return b, ErrReopenRefused
		}
	}
	observed, err := json.Marshal(snap.Live)
	if err != nil {
		return b, err
	}
	return scanBarrier(tx.QueryRow(ctx, `UPDATE qm_core.restore_barriers SET state='fenced',verify_report=NULL,frontier_sha256='',observed_incarnation=$2::jsonb,original_conn_limit=$3,cap_stamp=$4,updated_at=now() WHERE id=$1 RETURNING `+barrierColumns, b.ID, string(observed), policy, stamp))
}

// revertRestoreLeases does what lease expiry does for every lease, inside
// the release transaction, so a lease dropped here can never leave behind
// the level it raised. A global lease puts autonomy_config.level back to the
// level it replaced; a task lease replaces the task's level labels with the
// level it replaced (or none), exactly like the ticker's expiry does. A
// closed or missing task only loses its lease, also like expiry. A global
// override that disagrees with its lease cannot have been written by the
// lease (both are saved together), so it is ambiguous and refuses. No
// notices, breakers or runtime writers are touched.
func revertRestoreLeases(ctx context.Context, tx pgx.Tx) (int64, error) {
	type lease struct {
		scope string
		level int
		prev  *int
	}
	rows, err := tx.Query(ctx, `SELECT scope, level, prev_level FROM qm_core.autonomy_leases ORDER BY scope FOR UPDATE`)
	if err != nil {
		return 0, err
	}
	leases, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (lease, error) {
		var l lease
		err := row.Scan(&l.scope, &l.level, &l.prev)
		return l, err
	})
	if err != nil {
		return 0, err
	}
	for _, l := range leases {
		if l.prev != nil && (*l.prev < 0 || *l.prev > 9) {
			return 0, fmt.Errorf("%w: invalid prior level for lease %q", ErrReopenRefused, l.scope)
		}
		if l.scope == opxAutonomyGlobalScope {
			var cur *int
			if err := tx.QueryRow(ctx, `SELECT level FROM qm_core.autonomy_config WHERE id = 1 FOR UPDATE`).Scan(&cur); err != nil {
				return 0, fmt.Errorf("%w: global lease without a global level: %v", ErrReopenRefused, err)
			}
			if cur == nil || *cur != l.level {
				return 0, fmt.Errorf("%w: global level disagrees with its lease", ErrReopenRefused)
			}
			if _, err := tx.Exec(ctx, `UPDATE qm_core.autonomy_config SET level = $1, updated_at = now() WHERE id = 1`, l.prev); err != nil {
				return 0, err
			}
			continue
		}
		var status string
		err := tx.QueryRow(ctx, `SELECT status FROM qm_core.tasks WHERE id = $1 FOR UPDATE`, l.scope).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && status == "closed") {
			continue
		}
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM qm_core.task_labels WHERE task_id = $1
			AND (label LIKE 'autonomy:%' OR label IN ('autonomous', 'supervised'))`, l.scope); err != nil {
			return 0, err
		}
		if l.prev != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO qm_core.task_labels (task_id, label) VALUES ($1, $2)`, l.scope, "autonomy:"+strconv.Itoa(*l.prev)); err != nil {
				return 0, err
			}
		}
	}
	tag, err := tx.Exec(ctx, `DELETE FROM qm_core.autonomy_leases`)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() != int64(len(leases)) {
		return 0, fmt.Errorf("%w: lease count changed", ErrReopenRefused)
	}
	return tag.RowsAffected(), nil
}

// finishTapWindow observes a committed release. No time read before that
// commit (including clock_timestamp() just before COMMIT) can bound how long
// hooks, fsync or commit will take. Until this update commits the INSERT
// trigger refuses every potentially affected nonce. A retry never shortens
// a previously finalized window.
func (r *Reopener) finishTapWindow(ctx context.Context, rep ReleaseReport) (ReleaseReport, error) {
	err := r.inTx(ctx, true, func(tx pgx.Tx) error {
		b, err := scanBarrier(tx.QueryRow(ctx, `SELECT `+barrierColumns+` FROM qm_core.restore_barriers WHERE id=$1 AND state='released' FOR UPDATE`, rep.BarrierID))
		if err != nil {
			return err
		}
		if b.ReleaseReport == nil {
			return ErrReopenRefused
		}
		rep = *b.ReleaseReport
		if !rep.TapWindow.Pending {
			if rep.TapWindow.End.IsZero() {
				return ErrReopenRefused
			}
			return nil
		}
		gate, err := readGate(ctx, tx)
		if err != nil {
			return err
		}
		if !rep.Incarnation.Equal(*gate.Live) {
			return fmt.Errorf("%w: cannot finalize a foreign release", ErrReopenRefused)
		}
		err = tx.QueryRow(ctx, `UPDATE qm_core.tap_nonce_windows SET window_end=clock_timestamp()+$2::interval WHERE barrier_id=$1 AND window_end IS NULL RETURNING window_end`, b.ID, pgInterval(r.opts.TapClockSkew)).Scan(&rep.TapWindow.End)
		if err != nil {
			return err
		}
		rep.TapWindow.End = rep.TapWindow.End.UTC()
		rep.TapWindow.Pending = false
		raw, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE qm_core.restore_barriers SET release_report=$2::jsonb,updated_at=clock_timestamp() WHERE id=$1`, b.ID, string(raw))
		return err
	})
	return rep, err
}
