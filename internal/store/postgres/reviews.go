package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *ReviewStore implements store.ReviewStore.
var _ store.ReviewStore = (*ReviewStore)(nil)

// ReviewStore persists review loops (qm_core.review_loops) and their per-head
// rounds (qm_core.review_rounds, unique per (task, round) and (task, head)).
type ReviewStore struct {
	opxBase
}

// NewReviewStore returns the Postgres ReviewStore over db.
func NewReviewStore(db *DB, opts OperationalOptions) *ReviewStore {
	return &ReviewStore{opxBase: opxNewBase(db, opts)}
}

const opxReviewLoopCols = `task_id, COALESCE(reviewer_task_id, ''), reviewer_role, reviewer_spawned, spawned_reviewers,
	pending_resolve_tasks, max_rounds, state, current_round, last_head_sha, passed_head_sha, notified_head_sha,
	skipped_head_sha, skipped_gate, escalated_at, escalated_why, updated_at`

const opxReviewRoundCols = `task_id, round, head_sha, pr_url, reviewer_task_id, reviewer_role, matched_security_paths,
	requested_at, requested_by, verdict, summary, findings_json, later_items, verdict_at, verdict_by, routed_at, route_result`

func opxScanReviewLoop(row pgx.Row) (store.ReviewLoopState, error) {
	st := store.ReviewLoopState{Version: store.ReviewLoopSchemaVersion}
	var (
		spawned, pending []string
		escalated        *time.Time
		updated          time.Time
	)
	if err := row.Scan(&st.Bead, &st.ReviewerBead, &st.ReviewerRole, &st.ReviewerSpawned, &spawned, &pending,
		&st.MaxRounds, &st.State, &st.CurrentRound, &st.LastHeadSHA, &st.PassedHeadSHA, &st.NotifiedHeadSHA,
		&st.SkippedHeadSHA, &st.SkippedGate, &escalated, &st.EscalatedWhy, &updated); err != nil {
		return store.ReviewLoopState{}, err
	}
	st.SpawnedReviewers = opxNilIfEmpty(spawned)
	st.PendingResolveBeads = opxNilIfEmpty(pending)
	st.EscalatedAt = opxFromNull(escalated)
	st.UpdatedAt = opxScanTime(updated)
	return st, nil
}

func opxScanReviewRound(rows pgx.Rows) (string, store.ReviewRound, error) {
	var (
		taskID              string
		rd                  store.ReviewRound
		paths, later        []string
		findings            []byte
		requested           time.Time
		verdictAt, routedAt *time.Time
	)
	if err := rows.Scan(&taskID, &rd.Round, &rd.HeadSHA, &rd.PRURL, &rd.Reviewer, &rd.ReviewerRole, &paths,
		&requested, &rd.RequestedBy, &rd.Verdict, &rd.Summary, &findings, &later, &verdictAt, &rd.VerdictBy,
		&routedAt, &rd.RouteResult); err != nil {
		return "", store.ReviewRound{}, err
	}
	rd.MatchedSecurityPaths = opxNilIfEmpty(paths)
	rd.Later = opxNilIfEmpty(later)
	rd.RequestedAt = opxScanTime(requested)
	rd.VerdictAt = opxFromNull(verdictAt)
	rd.RoutedAt = opxFromNull(routedAt)
	if len(findings) > 0 {
		if err := json.Unmarshal(findings, &rd.Findings); err != nil {
			return "", store.ReviewRound{}, fmt.Errorf("%w: review round findings for %s: %v", store.ErrCorrupt, taskID, err)
		}
		if len(rd.Findings) == 0 {
			rd.Findings = nil
		}
	}
	return taskID, rd, nil
}

func (r *ReviewStore) rounds(ctx context.Context, q opxQuerier, where string, args ...any) (map[string][]store.ReviewRound, error) {
	rows, err := q.Query(ctx, `SELECT `+opxReviewRoundCols+` FROM qm_core.review_rounds `+where+` ORDER BY task_id, round`, args...)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	out := map[string][]store.ReviewRound{}
	for rows.Next() {
		id, rd, err := opxScanReviewRound(rows)
		if err != nil {
			return nil, opxMapErr(err)
		}
		out[id] = append(out[id], rd)
	}
	return out, opxMapErr(rows.Err())
}

func (r *ReviewStore) Get(ctx context.Context, taskID string) (store.ReviewLoopState, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.ReviewLoopState{}, false, err
	}
	if err := opxCheckTaskID(taskID); err != nil {
		return store.ReviewLoopState{}, false, err
	}
	var (
		st    store.ReviewLoopState
		found bool
	)
	err := r.inReadTx(ctx, func(tx pgx.Tx) error {
		var err error
		st, err = opxScanReviewLoop(tx.QueryRow(ctx, `SELECT `+opxReviewLoopCols+` FROM qm_core.review_loops WHERE task_id = $1`, taskID))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		rds, err := r.rounds(ctx, tx, `WHERE task_id = $1`, taskID)
		if err != nil {
			return err
		}
		st.Rounds = rds[taskID]
		found = true
		return nil
	})
	if err != nil || !found {
		return store.ReviewLoopState{}, false, err
	}
	return st, true, nil
}

// Save replaces the loop and its rounds atomically.
func (r *ReviewStore) Save(ctx context.Context, st store.ReviewLoopState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.checkWritable(); err != nil {
		return err
	}
	if err := opxCheckTaskID(st.Bead); err != nil {
		return err
	}
	if st.Version == 0 {
		st.Version = store.ReviewLoopSchemaVersion
	}
	if st.Version != store.ReviewLoopSchemaVersion {
		return fmt.Errorf("%w: review loop version %d is unsupported", store.ErrInvalidInput, st.Version)
	}
	if st.MaxRounds < 0 {
		st.MaxRounds = store.DefaultReviewMaxRounds
	}
	return r.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.review_loops (task_id, reviewer_task_id, reviewer_role, reviewer_spawned,
				spawned_reviewers, pending_resolve_tasks, max_rounds, state, current_round, last_head_sha,
				passed_head_sha, notified_head_sha, skipped_head_sha, skipped_gate, escalated_at, escalated_why, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
			ON CONFLICT (task_id) DO UPDATE SET reviewer_task_id = EXCLUDED.reviewer_task_id,
				reviewer_role = EXCLUDED.reviewer_role, reviewer_spawned = EXCLUDED.reviewer_spawned,
				spawned_reviewers = EXCLUDED.spawned_reviewers, pending_resolve_tasks = EXCLUDED.pending_resolve_tasks,
				max_rounds = EXCLUDED.max_rounds, state = EXCLUDED.state, current_round = EXCLUDED.current_round,
				last_head_sha = EXCLUDED.last_head_sha, passed_head_sha = EXCLUDED.passed_head_sha,
				notified_head_sha = EXCLUDED.notified_head_sha, skipped_head_sha = EXCLUDED.skipped_head_sha,
				skipped_gate = EXCLUDED.skipped_gate, escalated_at = EXCLUDED.escalated_at,
				escalated_why = EXCLUDED.escalated_why, updated_at = EXCLUDED.updated_at`,
			st.Bead, opxNullText(st.ReviewerBead), st.ReviewerRole, st.ReviewerSpawned, opxStrs(st.SpawnedReviewers),
			opxStrs(st.PendingResolveBeads), st.MaxRounds, st.State, st.CurrentRound, st.LastHeadSHA,
			st.PassedHeadSHA, st.NotifiedHeadSHA, st.SkippedHeadSHA, st.SkippedGate, opxNullTime(st.EscalatedAt),
			st.EscalatedWhy, opxLedgerTime(st.UpdatedAt)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM qm_core.review_rounds WHERE task_id = $1`, st.Bead); err != nil {
			return err
		}
		for _, rd := range st.Rounds {
			findings := rd.Findings
			if findings == nil {
				findings = []store.ReviewFinding{}
			}
			raw, err := opxJSON(findings)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.review_rounds (task_id, round, head_sha, pr_url, reviewer_task_id, reviewer_role,
					matched_security_paths, requested_at, requested_by, verdict, summary, findings_json, later_items,
					verdict_at, verdict_by, routed_at, route_result)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`,
				st.Bead, rd.Round, rd.HeadSHA, rd.PRURL, rd.Reviewer, rd.ReviewerRole, opxStrs(rd.MatchedSecurityPaths),
				opxLedgerTime(rd.RequestedAt), rd.RequestedBy, rd.Verdict, rd.Summary, raw, opxStrs(rd.Later),
				opxNullTime(rd.VerdictAt), rd.VerdictBy, opxNullTime(rd.RoutedAt), rd.RouteResult); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *ReviewStore) List(ctx context.Context) ([]store.ReviewLoopState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var loops []store.ReviewLoopState
	err := r.inReadTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+opxReviewLoopCols+` FROM qm_core.review_loops`)
		if err != nil {
			return err
		}
		loops, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.ReviewLoopState, error) {
			return opxScanReviewLoop(row)
		})
		if err != nil || len(loops) == 0 {
			return err
		}
		rds, err := r.rounds(ctx, tx, ``)
		if err != nil {
			return err
		}
		for i := range loops {
			loops[i].Rounds = rds[loops[i].Bead]
		}
		return nil
	})
	if err != nil || len(loops) == 0 {
		return nil, err
	}
	sort.Slice(loops, func(i, j int) bool { return loops[i].Bead < loops[j].Bead })
	return loops, nil
}

func (r *ReviewStore) Delete(ctx context.Context, taskID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.checkWritable(); err != nil {
		return err
	}
	if err := opxCheckTaskID(taskID); err != nil {
		return err
	}
	pool, err := r.pool()
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `DELETE FROM qm_core.review_loops WHERE task_id = $1`, taskID)
	return opxMapErr(err)
}

// WithLock is a non-blocking per-task lock; contention fails with store.ErrBusy.
func (r *ReviewStore) WithLock(ctx context.Context, taskID string, fn func() error) error {
	if err := opxCheckTaskID(taskID); err != nil {
		return err
	}
	return r.withSessionLock(ctx, "review:"+taskID, true,
		fmt.Sprintf("review loop for %s is already updating", taskID), fn)
}
