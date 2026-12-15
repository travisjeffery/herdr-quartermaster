package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// CommandWaitRef identifies the structural rows expected by a reader. It is
// not evidence of their origin. In particular, never derive one from RUN text.
type CommandWaitRef struct {
	InstallationID, HistoryLineage string
	Epoch, FenceTerm               int64
	TaskID                         string
	Incarnation                    int
	ObligationID                   string
	ObligationVersion              int
	CreatedCommitPos               int64
	TargetRef, DecisionID          string
	TargetAttempt, DecisionRev     int
}

// CommandWaitObservation contains local database observations, not a witnessed
// wait head. CoreDigest covers title, ordered note sequence/actor/body, and the
// optional card JSON read by GetQuestionCard. It is NOT a task revision: an
// edit followed by its inverse can reproduce it.
type CommandWaitObservation struct {
	LocalCommitPos                             int64
	LocalStateRoot, DecisionDigest, CoreDigest string
}

// ObserveCommandWait compares an explicit occurrence, command bytes and open
// decision to a single read-only MVCC snapshot. Never chooses between siblings
// or returns a best-effort observation on error. A matching result proves only
// what is present in these rows, not continuity, pairing provenance, operator
// identity, completeness of the presentation, or permission to report.
func (s *AuthorityStore) ObserveCommandWait(ctx context.Context, ref CommandWaitRef, command []byte) (CommandWaitObservation, error) {
	var zero CommandWaitObservation
	if len(command) == 0 || !ref.valid() {
		return zero, fmt.Errorf("%w: incomplete command wait reference", store.ErrInvalidInput)
	}
	if ref.InstallationID != s.installationID {
		return zero, fmt.Errorf("%w: foreign command wait", store.ErrConflict)
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return zero, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	obs, err := observeCommandWaitTx(ctx, tx, ref, waitauthority.SHA256Digest(command))
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(ctx); err != nil {
		return zero, err
	}
	return obs, nil
}

func (ref CommandWaitRef) valid() bool {
	return store.ValidTaskID(ref.TaskID) && ref.Incarnation > 0 && ref.ObligationVersion > 0 &&
		ref.CreatedCommitPos > 0 && ref.TargetAttempt > 0 && ref.DecisionRev > 0 && waitauthority.ValidateTargetRef(ref.TargetRef) &&
		waitauthority.ValidateObligationID(ref.ObligationID) && waitauthority.ValidateDecisionID(ref.DecisionID)
}

func observeCommandWaitTx(ctx context.Context, tx pgx.Tx, ref CommandWaitRef, commandDigest string) (CommandWaitObservation, error) {
	var zero, obs CommandWaitObservation
	// Entity tables are shared by the single installation. Fail closed if
	// the core identity, authority identity or installation cardinality differs.
	err := tx.QueryRow(ctx, `SELECT i.commit_pos, i.state_root, d.auth_digest
		FROM qm_core.store_identity c
		JOIN qm_auth.installations i USING (installation_id, history_lineage)
		JOIN qm_core.tasks t ON t.id=$5
		JOIN qm_auth.task_authority a ON a.task_id=t.id
		JOIN qm_auth.obligations o ON o.task_id=t.id AND o.task_incarnation=t.incarnation
		JOIN qm_auth.decisions d ON d.task_id=t.id AND d.task_incarnation=t.incarnation
		WHERE c.id=1 AND i.installation_id=$1 AND i.history_lineage=$2 AND i.epoch=$3 AND i.fence_term=$4
		  AND i.barrier_state='active' AND i.mode='authoritative_v2'
		  AND NOT EXISTS (SELECT 1 FROM qm_auth.installations WHERE installation_id<>i.installation_id)
		  AND t.status='needs_me' AND t.incarnation=$6
		  AND o.kind='human_command' AND o.state='pending' AND o.obligation_id=$7 AND o.version=$8
		  AND o.created_commit_pos=$9 AND o.created_commit_pos<=i.commit_pos AND o.command_digest=$10
		  AND o.target_ref=$11 AND d.target_ref=o.target_ref AND d.target_attempt=$12
		  AND d.state='open' AND d.receipt_id='' AND d.decision_id=a.active_decision_id AND d.decision_id=$13 AND d.rev=$14
		  AND NOT EXISTS (SELECT 1 FROM qm_auth.obligations sibling WHERE sibling.task_id=t.id
		                  AND sibling.state='pending' AND sibling.obligation_id<>o.obligation_id)
		  AND NOT EXISTS (SELECT 1 FROM qm_auth.decisions sibling WHERE sibling.task_id=t.id AND sibling.state='open'
		                  AND (sibling.decision_id,sibling.rev)<>(d.decision_id,d.rev))`,
		ref.InstallationID, ref.HistoryLineage, ref.Epoch, ref.FenceTerm, ref.TaskID, ref.Incarnation,
		ref.ObligationID, ref.ObligationVersion, ref.CreatedCommitPos, commandDigest,
		ref.TargetRef, ref.TargetAttempt, ref.DecisionID, ref.DecisionRev).Scan(&obs.LocalCommitPos, &obs.LocalStateRoot, &obs.DecisionDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return zero, fmt.Errorf("%w: no unique matching command wait", store.ErrConflict)
	}
	if err != nil {
		return zero, fmt.Errorf("read command wait: %w", err)
	}
	obs.CoreDigest, err = commandWaitCoreDigest(ctx, tx, ref.TaskID)
	if err != nil {
		return zero, err
	}
	return obs, nil
}

// Stream fixed-size, tagged leaf hashes; note boundaries and absent vs present
// card are significant. card_json::text is PostgreSQL's jsonb rendering, not a
// portable signing format. A change of representation is a mismatch, never a
// reason to accept two encodings. No note or card text leaves the query.
func commandWaitCoreDigest(ctx context.Context, tx pgx.Tx, taskID string) (string, error) {
	rows, err := tx.Query(ctx, `SELECT tag, seq, leaf FROM (
		SELECT 0 AS tag, 0 AS seq, sha256(convert_to(title,'UTF8')) AS leaf FROM qm_core.tasks WHERE id=$1
		UNION ALL SELECT 1, seq, sha256(convert_to(actor,'UTF8')) FROM qm_core.task_notes WHERE task_id=$1
		UNION ALL SELECT 2, seq, sha256(convert_to(body,'UTF8')) FROM qm_core.task_notes WHERE task_id=$1
		UNION ALL SELECT 3, 0, sha256(convert_to(card_json::text,'UTF8')) FROM qm_core.question_cards WHERE task_id=$1
	) parts ORDER BY seq, tag`, taskID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	h := sha256.New()
	h.Write([]byte("qm/command-wait/core-observation/1\x00"))
	for rows.Next() {
		var tag, seq uint32
		var leaf []byte
		if err := rows.Scan(&tag, &seq, &leaf); err != nil {
			return "", err
		}
		var label [8]byte
		binary.BigEndian.PutUint32(label[:4], tag)
		binary.BigEndian.PutUint32(label[4:], seq)
		h.Write(label[:])
		h.Write(leaf)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
