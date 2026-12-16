package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// RunBoardTx runs fn in one authority transaction (installation lock, then
// task row locks, then witness seal) with read access to the core rows the
// Board presents, so a Board wait head is compared with the actual rows in the
// same transaction that spends or records anything.
func (s *AuthorityStore) RunBoardTx(ctx context.Context, fn func(waitauthority.StoreTx, waitauthority.BoardPresentationReader) error) error {
	return s.runTxWith(ctx, func(stx waitauthority.StoreTx, tx pgx.Tx) error {
		return fn(stx, pgBoardReader{tx: tx, installationID: s.installationID})
	}, pgx.Tx.Commit)
}

type pgBoardReader struct {
	tx             pgx.Tx
	installationID string
}

func (r pgBoardReader) BoardCoreView(ctx context.Context, taskID string) (waitauthority.BoardCoreView, bool, error) {
	var v waitauthority.BoardCoreView
	// Lock the owning row: core writers serialize behind this transaction.
	err := r.tx.QueryRow(ctx, `SELECT status, incarnation FROM qm_core.tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&v.Status, &v.Incarnation)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, false, nil
	}
	if err != nil {
		return v, false, fmt.Errorf("lock task %s: %w", taskID, err)
	}
	if v.CoreDigest, err = commandWaitCoreDigest(ctx, r.tx, taskID); err != nil {
		return v, false, err
	}
	return v, true, nil
}

func (r pgBoardReader) BoardCommitAt(ctx context.Context, pos uint64) (waitauthority.BoardCommitEvidence, bool, error) {
	var ev waitauthority.BoardCommitEvidence
	p, err := authU64(pos, "commit_pos")
	if err != nil {
		return ev, false, err
	}
	err = r.tx.QueryRow(ctx, `SELECT operation, prev_state_root, new_state_root FROM qm_auth.commits
		WHERE installation_id=$1 AND commit_pos=$2`, r.installationID, p).Scan(&ev.Operation, &ev.PrevStateRoot, &ev.NewStateRoot)
	if errors.Is(err, pgx.ErrNoRows) {
		return ev, false, nil
	}
	return ev, err == nil, err
}

// BoardCutoverAnchor is the position and root this store's commit log starts
// from: the seeded (imported) state, or the current state if nothing has been
// committed since seeding.
func (r pgBoardReader) BoardCutoverAnchor(ctx context.Context) (uint64, string, error) {
	var (
		pos  int64
		root string
	)
	err := r.tx.QueryRow(ctx, `SELECT commit_pos-1, prev_state_root FROM qm_auth.commits
		WHERE installation_id=$1 ORDER BY commit_pos LIMIT 1`, r.installationID).Scan(&pos, &root)
	if errors.Is(err, pgx.ErrNoRows) {
		err = r.tx.QueryRow(ctx, `SELECT commit_pos, state_root FROM qm_auth.installations WHERE installation_id=$1`,
			r.installationID).Scan(&pos, &root)
	}
	if err != nil {
		return 0, "", err
	}
	if pos < 0 {
		return 0, "", fmt.Errorf("%w: negative cutover position", store.ErrCorrupt)
	}
	return uint64(pos), root, nil
}

// ---------------------------------------------------------------------------
// Loading and writing Board state

func authLoadBoard(ctx context.Context, q authQuerier, snap *waitauthority.StateSnapshot, _ bool) error {
	rows, err := q.Query(ctx, `SELECT obligation_id, obligation_version, task_id, task_incarnation, decision_id, decision_rev,
			state, wait_rev, COALESCE(import_source_key, ''), record_json
		FROM qm_auth.board_wait_heads ORDER BY obligation_id, obligation_version`)
	if err != nil {
		return fmt.Errorf("%w: load board wait heads: %v", store.ErrUnavailable, err)
	}
	for rows.Next() {
		var (
			obl, task, dec, state, src string
			ver, inc, decRev           int
			rev                        int64
			raw                        []byte
		)
		if err := rows.Scan(&obl, &ver, &task, &inc, &dec, &decRev, &state, &rev, &src, &raw); err != nil {
			rows.Close()
			return fmt.Errorf("%w: scan board wait head: %v", store.ErrCorrupt, err)
		}
		var w waitauthority.BoardWaitRecord
		if err := authUnmarshal(raw, &w, "board wait head"); err != nil {
			rows.Close()
			return err
		}
		if w.ObligationID != obl || w.ObligationVersion != ver || w.TaskID != task || w.Incarnation != inc ||
			w.Selection.DecisionID != dec || w.Selection.DecisionRev != decRev || w.State != state ||
			rev < 0 || w.WaitRev != uint64(rev) || w.ImportSourceKey != src {
			rows.Close()
			return fmt.Errorf("%w: board wait head columns disagree with its record for %s@%d", store.ErrCorrupt, obl, ver)
		}
		snap.BoardWaits[w.Key()] = &w
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = q.Query(ctx, `SELECT challenge_id, obligation_id, obligation_version, spent, record_json
		FROM qm_auth.board_report_challenges ORDER BY challenge_id`)
	if err != nil {
		return fmt.Errorf("%w: load board report challenges: %v", store.ErrUnavailable, err)
	}
	for rows.Next() {
		var (
			id, obl string
			ver     int
			spent   bool
			raw     []byte
		)
		if err := rows.Scan(&id, &obl, &ver, &spent, &raw); err != nil {
			rows.Close()
			return fmt.Errorf("%w: scan board report challenge: %v", store.ErrCorrupt, err)
		}
		var c waitauthority.BoardReportChallenge
		if err := authUnmarshal(raw, &c, "board report challenge"); err != nil {
			rows.Close()
			return err
		}
		if c.ChallengeID != id || c.WaitKey != waitauthority.BoardWaitKey(obl, ver) || c.Spent != spent {
			rows.Close()
			return fmt.Errorf("%w: board report challenge columns disagree with its record for %s", store.ErrCorrupt, id)
		}
		snap.BoardChallenges[id] = &c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = q.Query(ctx, `SELECT obligation_id, obligation_version, challenge_id, record_json
		FROM qm_auth.board_reports ORDER BY obligation_id, obligation_version`)
	if err != nil {
		return fmt.Errorf("%w: load board reports: %v", store.ErrUnavailable, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			obl, chg string
			ver      int
			raw      []byte
		)
		if err := rows.Scan(&obl, &ver, &chg, &raw); err != nil {
			return fmt.Errorf("%w: scan board report: %v", store.ErrCorrupt, err)
		}
		var r waitauthority.BoardReportRecord
		if err := authUnmarshal(raw, &r, "board report"); err != nil {
			return err
		}
		if r.WaitKey != waitauthority.BoardWaitKey(obl, ver) || r.ChallengeID != chg {
			return fmt.Errorf("%w: board report columns disagree with its record for %s@%d", store.ErrCorrupt, obl, ver)
		}
		snap.BoardReports[r.WaitKey] = &r
	}
	return rows.Err()
}

// authWriteBoard applies Board state changes. Heads only move from active to
// retired or reported, challenges only from unspent to spent with an
// unchanged body, and reports are insert-only.
func authWriteBoard(ctx context.Context, q authQuerier, before, after *waitauthority.StateSnapshot, _ bool) error {
	heads, err := authDiffKeys("board_wait", before.BoardWaits, after.BoardWaits)
	if err != nil {
		return err
	}
	for _, key := range heads {
		w := after.BoardWaits[key]
		if w == nil || w.Key() != key {
			return fmt.Errorf("%w: board wait key %q does not match its record", ErrAuthorityUnsupported, key)
		}
		raw, err := json.Marshal(w)
		if err != nil {
			return err
		}
		var src any
		if w.ImportSourceKey != "" {
			src = w.ImportSourceKey
		}
		rev, err := authU64(w.WaitRev, "wait_rev")
		if err != nil {
			return err
		}
		prev, existed := before.BoardWaits[key]
		if !existed {
			if _, err := q.Exec(ctx, `INSERT INTO qm_auth.board_wait_heads (obligation_id, obligation_version, task_id,
					task_incarnation, decision_id, decision_rev, state, wait_rev, import_source_key, record_json)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
				w.ObligationID, w.ObligationVersion, w.TaskID, w.Incarnation, w.Selection.DecisionID, w.Selection.DecisionRev,
				w.State, rev, src, raw); err != nil {
				return fmt.Errorf("insert board wait head %s: %w", key, err)
			}
			continue
		}
		if prev.State != waitauthority.BoardWaitActive || w.State == waitauthority.BoardWaitActive ||
			prev.Command != w.Command || prev.TaskID != w.TaskID || prev.Incarnation != w.Incarnation ||
			prev.PresentationDigest != w.PresentationDigest || prev.ImportSourceKey != w.ImportSourceKey || w.WaitRev <= prev.WaitRev {
			return fmt.Errorf("%w: board wait head %s was rewritten", ErrAuthorityUnsupported, key)
		}
		if _, err := q.Exec(ctx, `UPDATE qm_auth.board_wait_heads SET state=$3, wait_rev=$4, record_json=$5
			WHERE obligation_id=$1 AND obligation_version=$2 AND state='active'`,
			w.ObligationID, w.ObligationVersion, w.State, rev, raw); err != nil {
			return fmt.Errorf("update board wait head %s: %w", key, err)
		}
	}

	chgs, err := authDiffKeys("board_report_challenge", before.BoardChallenges, after.BoardChallenges)
	if err != nil {
		return err
	}
	for _, id := range chgs {
		c := after.BoardChallenges[id]
		if c == nil || c.ChallengeID != id {
			return fmt.Errorf("%w: board challenge key %q does not match its record", ErrAuthorityUnsupported, id)
		}
		w, ok := after.BoardWaits[c.WaitKey]
		if !ok {
			return fmt.Errorf("%w: board challenge %s names no wait head", ErrAuthorityUnsupported, id)
		}
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		prev, existed := before.BoardChallenges[id]
		if !existed {
			if _, err := q.Exec(ctx, `INSERT INTO qm_auth.board_report_challenges (challenge_id, obligation_id, obligation_version, spent, record_json)
				VALUES ($1,$2,$3,$4,$5)`, id, w.ObligationID, w.ObligationVersion, c.Spent, raw); err != nil {
				return fmt.Errorf("insert board challenge %s: %w", id, err)
			}
			continue
		}
		if prev.Spent || !c.Spent || prev.BodyDigest != c.BodyDigest || prev.Nonce != c.Nonce || prev.WaitKey != c.WaitKey {
			return fmt.Errorf("%w: board challenge %s was rewritten", ErrAuthorityUnsupported, id)
		}
		if _, err := q.Exec(ctx, `UPDATE qm_auth.board_report_challenges SET spent=TRUE, record_json=$2
			WHERE challenge_id=$1 AND NOT spent`, id, raw); err != nil {
			return fmt.Errorf("spend board challenge %s: %w", id, err)
		}
	}

	reps, err := authDiffKeys("board_report", before.BoardReports, after.BoardReports)
	if err != nil {
		return err
	}
	for _, key := range reps {
		if _, existed := before.BoardReports[key]; existed {
			return fmt.Errorf("%w: board report %s was rewritten", ErrAuthorityUnsupported, key)
		}
		r := after.BoardReports[key]
		w, ok := after.BoardWaits[key]
		if r == nil || r.WaitKey != key || !ok {
			return fmt.Errorf("%w: board report key %q does not match its record", ErrAuthorityUnsupported, key)
		}
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO qm_auth.board_reports (obligation_id, obligation_version, challenge_id, record_json)
			VALUES ($1,$2,$3,$4)`, w.ObligationID, w.ObligationVersion, r.ChallengeID, raw); err != nil {
			return fmt.Errorf("insert board report %s: %w", key, err)
		}
	}
	return nil
}
