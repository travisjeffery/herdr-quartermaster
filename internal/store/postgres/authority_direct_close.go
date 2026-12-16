package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// Witness-sealed direct closes are stored in qm_auth.close_proofs (no new
// table or migration): proof_json carries the marker authDirectClosePath and
// the exact DirectCloseRecord, and the row's columns must agree with it. Rows
// without the marker (legacy imports and closes written before sealing) are
// not part of the authority snapshot.
const authDirectClosePath = "direct_close_v1"

type authDirectCloseProof struct {
	AuthorityPath string                          `json:"authority_path"`
	Record        waitauthority.DirectCloseRecord `json:"record"`
	// Keys the CLI close path has always written, kept for proof readers.
	TaskID         string `json:"task_id"`
	Incarnation    int    `json:"incarnation"`
	CloseMode      string `json:"close_mode"`
	By             string `json:"by"`
	Reason         string `json:"reason"`
	VerifierStatus string `json:"verifier_status"`
}

func authLoadDirectCloses(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT task_id, task_incarnation, close_mode, eval_state, commit_pos, fence_term,
			verifier_status, proof_json, COALESCE(t.created_at = (proof_json->'record'->>'task_created_at')::timestamptz
			AND t.incarnation >= task_incarnation
			AND t.close_admissions >= 1+(proof_json->'record'->>'prior_admissions')::integer
			AND (t.incarnation > task_incarnation OR (t.status='closed' AND t.closed_at=(proof_json->'record'->>'closed_at')::timestamptz
			 AND t.close_reason=proof_json->'record'->>'reason' AND t.last_close_eval_state=p.eval_state
			 AND t.close_admissions=1+(proof_json->'record'->>'prior_admissions')::integer)), false)
		FROM qm_auth.close_proofs p LEFT JOIN qm_core.tasks t ON t.id=p.task_id
		WHERE proof_json->>'authority_path' = $1 ORDER BY p.id`, authDirectClosePath)
	if err != nil {
		return fmt.Errorf("%w: load direct closes: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			taskID, mode, eval, verifier string
			inc                          int
			pos, term                    int64
			raw                          []byte
			rowMatches                   bool
		)
		if err := rows.Scan(&taskID, &inc, &mode, &eval, &pos, &term, &verifier, &raw, &rowMatches); err != nil {
			return fmt.Errorf("%w: scan direct close: %v", store.ErrCorrupt, err)
		}
		var p authDirectCloseProof
		if err := authUnmarshal(raw, &p, "direct close proof"); err != nil {
			return err
		}
		r := p.Record
		r.ClosedAt = r.ClosedAt.UTC()
		if !rowMatches || p.TaskID != taskID || p.Incarnation != inc || p.CloseMode != mode || p.By != r.Actor || p.Reason != r.Reason || p.VerifierStatus != verifier || r.TaskID != taskID || r.Incarnation != inc || r.CloseMode != mode || r.EvalState != eval ||
			r.VerifierStatus != verifier || pos < 0 || term < 0 || r.CommitPos != uint64(pos) || r.FenceTerm != uint64(term) {
			return fmt.Errorf("%w: direct close proof columns disagree with its record for %s#%d", store.ErrCorrupt, taskID, inc)
		}
		key := waitauthority.DirectCloseKey(r.TaskID, r.Incarnation)
		if _, dup := snap.DirectCloses[key]; dup {
			return fmt.Errorf("%w: duplicate direct close proof for %s", store.ErrCorrupt, key)
		}
		rec := r
		snap.DirectCloses[key] = &rec
	}
	return rows.Err()
}

// authWriteDirectCloses applies each new DirectCloseRecord: it locks the task
// row, requires the sealed incarnation and a non-closed status, inserts the
// close proof at the record's commit position and fence term, and closes the
// task through guard_task_lifecycle(). Records are immutable once written.
// seed (fault-injection rewrites) re-inserts the proof for an already closed
// task without touching the row.
func authWriteDirectCloses(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, seed bool) error {
	changed, err := authDiffKeys("direct_close", before.DirectCloses, after.DirectCloses)
	if err != nil {
		return err
	}
	for _, key := range changed {
		if _, existed := before.DirectCloses[key]; existed {
			return fmt.Errorf("%w: direct close %s was rewritten", ErrAuthorityUnsupported, key)
		}
		r := after.DirectCloses[key]
		if r == nil || waitauthority.DirectCloseKey(r.TaskID, r.Incarnation) != key {
			return fmt.Errorf("%w: direct close key %q does not match its record", ErrAuthorityUnsupported, key)
		}
		if err := authValidDirectClose(r); err != nil {
			return err
		}
		if err := authApplyDirectClose(ctx, q, r, seed); err != nil {
			return err
		}
	}
	return nil
}

func authValidDirectClose(r *waitauthority.DirectCloseRecord) error {
	switch {
	case r.CloseMode == waitauthority.DirectCloseModeOperator && r.EvalState == waitauthority.DirectCloseEvalOperator &&
		r.VerifierStatus == string(waitauthority.VerifierNotRun):
	case r.CloseMode == waitauthority.DirectCloseModeVerifier && r.EvalState == waitauthority.DirectCloseEvalVerified &&
		r.VerifierStatus == string(waitauthority.VerifierPass):
	case r.CloseMode == waitauthority.DirectCloseModeVerifier && r.EvalState == waitauthority.DirectCloseEvalSkipped &&
		r.VerifierStatus == string(waitauthority.VerifierNotRun):
	default:
		return fmt.Errorf("%w: direct close %s#%d has unrecognized mode %q/%q/%q",
			ErrAuthorityUnsupported, r.TaskID, r.Incarnation, r.CloseMode, r.EvalState, r.VerifierStatus)
	}
	if r.Incarnation < 1 || r.CommitPos == 0 || r.ClosedAt.IsZero() {
		return fmt.Errorf("%w: direct close %s#%d is missing incarnation, commit position, or close time",
			ErrAuthorityUnsupported, r.TaskID, r.Incarnation)
	}
	return nil
}

func authApplyDirectClose(ctx context.Context, q authQuerier, r *waitauthority.DirectCloseRecord, seed bool) error {
	var (
		status          string
		incarnation     int
		closeAdmissions int
		created         time.Time
	)
	err := q.QueryRow(ctx, `SELECT status, incarnation, close_admissions, created_at FROM qm_core.tasks WHERE id = $1 FOR UPDATE`,
		r.TaskID).Scan(&status, &incarnation, &closeAdmissions, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("task %s: %w", r.TaskID, store.ErrTaskNotFound)
	}
	if err != nil {
		return fmt.Errorf("lock task %s for direct close: %w", r.TaskID, err)
	}
	if incarnation != r.Incarnation {
		return fmt.Errorf("%w: task %s is at incarnation %d, close was sealed for %d", store.ErrConflict, r.TaskID, incarnation, r.Incarnation)
	}
	alreadyClosed := status == store.StatusClosed
	want := r.PriorAdmissions
	if seed && alreadyClosed {
		want++
	}
	if !created.Equal(r.TaskCreatedAt) || closeAdmissions != want {
		return fmt.Errorf("%w: task %s does not match the sealed close preconditions", store.ErrConflict, r.TaskID)
	}
	if alreadyClosed && !seed {
		return fmt.Errorf("%w: task %s is already closed", store.ErrConflict, r.TaskID)
	}
	proof, err := authJSON(authDirectCloseProof{
		AuthorityPath:  authDirectClosePath,
		Record:         *r,
		TaskID:         r.TaskID,
		Incarnation:    r.Incarnation,
		CloseMode:      r.CloseMode,
		By:             r.Actor,
		Reason:         r.Reason,
		VerifierStatus: r.VerifierStatus,
	})
	if err != nil {
		return err
	}
	pos, err := authU64(r.CommitPos, "commit_pos")
	if err != nil {
		return err
	}
	term, err := authU64(r.FenceTerm, "fence_term")
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO qm_auth.close_proofs (
			task_id, task_incarnation, close_mode, eval_state, commit_pos, fence_term, verifier_status, proof_json
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		r.TaskID, r.Incarnation, r.CloseMode, r.EvalState, pos, term, r.VerifierStatus, proof); err != nil {
		return fmt.Errorf("insert direct close proof for %s: %w", r.TaskID, err)
	}
	if alreadyClosed {
		return nil
	}
	if _, err := q.Exec(ctx, `UPDATE qm_core.tasks SET
			status = 'closed', close_admissions = $2, close_reason = $3, closed_at = $4,
			last_close_eval_state = $5, updated_at = now()
		WHERE id = $1`, r.TaskID, closeAdmissions+1, r.Reason, r.ClosedAt, r.EvalState); err != nil {
		return fmt.Errorf("close task %s: %w", r.TaskID, err)
	}
	return nil
}
