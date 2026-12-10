package postgres

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *VerifyStore implements store.VerifyStore.
var _ store.VerifyStore = (*VerifyStore)(nil)

// VerifyStore persists per-task staleness verify marks (qm_core.verify_marks)
// and per-repo default-branch heads (qm_core.verify_repos).
type VerifyStore struct {
	opxBase
}

// NewVerifyStore returns the Postgres VerifyStore over db.
func NewVerifyStore(db *DB, opts OperationalOptions) *VerifyStore {
	return &VerifyStore{opxBase: opxNewBase(db, opts)}
}

// opxVerifyInputs is the inputs_json shape: the reference sets and the failed
// run a mark was computed from.
type opxVerifyInputs struct {
	Refs      []string         `json:"refs,omitempty"`
	Present   []string         `json:"present,omitempty"`
	Gone      []string         `json:"gone,omitempty"`
	FailedRun *store.ActionRun `json:"failed_run,omitempty"`
}

const opxVerifyMarkCols = `task_id, task_updated_at, linear_updated, prs_fingerprint, main_head_sha, description_snap,
	inputs_json, evidence_json, line, acted, rejected, rejected_count, full_at, checked_at`

func opxScanVerifyMark(row pgx.Row) (string, store.VerifyMark, error) {
	var (
		id                         string
		m                          store.VerifyMark
		inputs, evidence           []byte
		rejected                   []string
		updated, fullAt, checkedAt time.Time
	)
	if err := row.Scan(&id, &updated, &m.Linear, &m.PRs, &m.Main, &m.Desc, &inputs, &evidence, &m.Line, &m.Acted,
		&rejected, &m.RejectedN, &fullAt, &checkedAt); err != nil {
		return "", store.VerifyMark{}, err
	}
	m.Updated, m.FullAt, m.At = opxScanTime(updated), opxScanTime(fullAt), opxScanTime(checkedAt)
	m.Rejected = opxNilIfEmpty(rejected)
	var in opxVerifyInputs
	if err := opxUnmarshal("verify mark inputs for "+id, inputs, &in); err != nil {
		return "", store.VerifyMark{}, err
	}
	m.Refs, m.Present, m.Gone, m.FailedRun = in.Refs, in.Present, in.Gone, in.FailedRun
	if err := opxUnmarshal("verify mark evidence for "+id, evidence, &m.Evidence); err != nil {
		return "", store.VerifyMark{}, err
	}
	if len(m.Evidence) == 0 {
		m.Evidence = nil
	}
	return id, m, nil
}

func opxPutVerifyMark(ctx context.Context, q opxQuerier, taskID string, m store.VerifyMark) error {
	inputs, err := opxJSON(opxVerifyInputs{Refs: m.Refs, Present: m.Present, Gone: m.Gone, FailedRun: m.FailedRun})
	if err != nil {
		return err
	}
	evidence := m.Evidence
	if evidence == nil {
		evidence = map[string]store.VerifyEvidence{}
	}
	ev, err := opxJSON(evidence)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO qm_core.verify_marks (task_id, task_updated_at, linear_updated, prs_fingerprint, main_head_sha,
			description_snap, inputs_json, evidence_json, line, acted, rejected, rejected_count, full_at, checked_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (task_id) DO UPDATE SET task_updated_at = EXCLUDED.task_updated_at,
			linear_updated = EXCLUDED.linear_updated, prs_fingerprint = EXCLUDED.prs_fingerprint,
			main_head_sha = EXCLUDED.main_head_sha, description_snap = EXCLUDED.description_snap,
			inputs_json = EXCLUDED.inputs_json, evidence_json = EXCLUDED.evidence_json, line = EXCLUDED.line,
			acted = EXCLUDED.acted, rejected = EXCLUDED.rejected, rejected_count = EXCLUDED.rejected_count,
			full_at = EXCLUDED.full_at, checked_at = EXCLUDED.checked_at`,
		taskID, opxLedgerTime(m.Updated), m.Linear, m.PRs, m.Main, m.Desc, inputs, ev, m.Line, m.Acted,
		opxStrs(m.Rejected), m.RejectedN, opxLedgerTime(m.FullAt), opxLedgerTime(m.At))
	return err
}

func opxPutVerifyRepo(ctx context.Context, q opxQuerier, slug string, repo store.VerifyRepo) error {
	_, err := q.Exec(ctx, `
		INSERT INTO qm_core.verify_repos (repo_slug, head_sha, searched_at) VALUES ($1, $2, $3)
		ON CONFLICT (repo_slug) DO UPDATE SET head_sha = EXCLUDED.head_sha, searched_at = EXCLUDED.searched_at`,
		slug, repo.Head, opxLedgerTime(repo.Searched))
	return err
}

func (v *VerifyStore) Load(ctx context.Context) (store.VerifyState, error) {
	if err := ctx.Err(); err != nil {
		return store.VerifyState{}, err
	}
	out := store.VerifyState{Verified: map[string]store.VerifyMark{}, VerifyRepos: map[string]store.VerifyRepo{}}
	err := v.inReadTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+opxVerifyMarkCols+` FROM qm_core.verify_marks`)
		if err != nil {
			return err
		}
		for rows.Next() {
			id, m, err := opxScanVerifyMark(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out.Verified[id] = m
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT repo_slug, head_sha, searched_at FROM qm_core.verify_repos`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				slug     string
				repo     store.VerifyRepo
				searched time.Time
			)
			if err := rows.Scan(&slug, &repo.Head, &searched); err != nil {
				return err
			}
			repo.Searched = opxScanTime(searched)
			out.VerifyRepos[slug] = repo
		}
		return rows.Err()
	})
	if err != nil {
		return store.VerifyState{}, err
	}
	return out, nil
}

// Save replaces every mark and repo head atomically.
func (v *VerifyStore) Save(ctx context.Context, st store.VerifyState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := v.checkWritable(); err != nil {
		return err
	}
	return v.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "verify"); err != nil {
			return err
		}
		ids := slices.Sorted(maps.Keys(st.Verified))
		for _, id := range ids {
			if strings.TrimSpace(id) == "" {
				return fmt.Errorf("%w: task id is required", store.ErrInvalidInput)
			}
			if err := opxPutVerifyMark(ctx, tx, id, st.Verified[id]); err != nil {
				return err
			}
		}
		slugs := slices.Sorted(maps.Keys(st.VerifyRepos))
		for _, slug := range slugs {
			if strings.TrimSpace(slug) == "" {
				return fmt.Errorf("%w: repo slug is required", store.ErrInvalidInput)
			}
			if err := opxPutVerifyRepo(ctx, tx, slug, st.VerifyRepos[slug]); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM qm_core.verify_marks WHERE NOT (task_id = ANY($1))`, opxStrs(ids)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM qm_core.verify_repos WHERE NOT (repo_slug = ANY($1))`, opxStrs(slugs))
		return err
	})
}

func (v *VerifyStore) GetMark(ctx context.Context, taskID string) (store.VerifyMark, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.VerifyMark{}, false, err
	}
	pool, err := v.pool()
	if err != nil {
		return store.VerifyMark{}, false, err
	}
	_, m, err := opxScanVerifyMark(pool.QueryRow(ctx, `SELECT `+opxVerifyMarkCols+` FROM qm_core.verify_marks WHERE task_id = $1`, taskID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.VerifyMark{}, false, nil
	}
	if err != nil {
		return store.VerifyMark{}, false, opxMapErr(err)
	}
	return m, true, nil
}

func (v *VerifyStore) PutMark(ctx context.Context, taskID string, mark store.VerifyMark) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := v.checkWritable(); err != nil {
		return err
	}
	if strings.TrimSpace(taskID) == "" {
		return fmt.Errorf("%w: task id is required", store.ErrInvalidInput)
	}
	pool, err := v.pool()
	if err != nil {
		return err
	}
	return opxMapErr(opxPutVerifyMark(ctx, pool, taskID, mark))
}

func (v *VerifyStore) DeleteMark(ctx context.Context, taskID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := v.checkWritable(); err != nil {
		return err
	}
	pool, err := v.pool()
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `DELETE FROM qm_core.verify_marks WHERE task_id = $1`, taskID)
	return opxMapErr(err)
}

func (v *VerifyStore) GetRepo(ctx context.Context, repoSlug string) (store.VerifyRepo, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.VerifyRepo{}, false, err
	}
	pool, err := v.pool()
	if err != nil {
		return store.VerifyRepo{}, false, err
	}
	var (
		repo     store.VerifyRepo
		searched time.Time
	)
	err = pool.QueryRow(ctx, `SELECT head_sha, searched_at FROM qm_core.verify_repos WHERE repo_slug = $1`, repoSlug).Scan(&repo.Head, &searched)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.VerifyRepo{}, false, nil
	}
	if err != nil {
		return store.VerifyRepo{}, false, opxMapErr(err)
	}
	repo.Searched = opxScanTime(searched)
	return repo, true, nil
}

func (v *VerifyStore) PutRepo(ctx context.Context, repoSlug string, repo store.VerifyRepo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := v.checkWritable(); err != nil {
		return err
	}
	if strings.TrimSpace(repoSlug) == "" {
		return fmt.Errorf("%w: repo slug is required", store.ErrInvalidInput)
	}
	pool, err := v.pool()
	if err != nil {
		return err
	}
	return opxMapErr(opxPutVerifyRepo(ctx, pool, repoSlug, repo))
}
