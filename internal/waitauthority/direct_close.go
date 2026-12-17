package waitauthority

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// OperationDirectClose is the commit/audit operation name for a witness-sealed
// direct task close.
const OperationDirectClose = "task.close.direct"

// Direct close modes and evaluation states (the qm_auth.close_proofs values
// the CLI close path has always written).
const (
	DirectCloseModeOperator = "direct_local_operator"
	DirectCloseModeVerifier = "standalone_verifier_cli"

	DirectCloseEvalOperator = "operator_eval"
	DirectCloseEvalVerified = "verified_pass"
	// DirectCloseEvalSkipped is the historical state for a non-operator close
	// admitted without the verifier before the automated gate model.
	DirectCloseEvalSkipped = "verifier_skipped"
)

// DirectCloseRecord is one task close admitted outside the wait protocol (the
// CLI close after its autonomy and verifier gates) and sealed against the
// rollback-independent witness like any other authority commit, so a storage
// restore that loses it is detected and, when the witness still holds its
// redo, replayed read/repair-only.
type DirectCloseRecord struct {
	TaskID          string    `json:"task_id"`
	Incarnation     int       `json:"incarnation"`
	CloseMode       string    `json:"close_mode"`
	EvalState       string    `json:"eval_state"`
	VerifierStatus  string    `json:"verifier_status"`
	Actor           string    `json:"actor"`
	Reason          string    `json:"reason"`
	CommitPos       uint64    `json:"commit_pos"`
	FenceTerm       uint64    `json:"fence_term"`
	ClosedAt        time.Time `json:"closed_at"`
	TaskCreatedAt   time.Time `json:"task_created_at"`
	PriorAdmissions int       `json:"prior_admissions"`
}

// DirectCloseKey is the snapshot key of a direct close: one per task incarnation.
func DirectCloseKey(taskID string, incarnation int) string {
	return fmt.Sprintf("%s#%d", taskID, incarnation)
}

// DirectCloseRequest asks the authority to seal a direct close of TaskID at
// Incarnation. The storage owner re-checks, under its row lock, that the task
// still exists at that incarnation and is not closed.
type DirectCloseRequest struct {
	TaskID          string
	Incarnation     int
	TaskCreatedAt   time.Time
	PriorAdmissions int
	// Operator selects direct_local_operator/operator_eval/not_run; otherwise
	// standalone_verifier_cli/verified_pass/pass.
	Operator bool
	// VerifierSkipped (non-operator only) selects the historical
	// standalone_verifier_cli/verifier_skipped/not_run sealing for records
	// admitted before verification became unconditional.
	VerifierSkipped bool
	Actor           string
	Reason          string
}

func validDirectCloseTaskID(id string) bool {
	if id == "" || len(id) > 256 || strings.TrimSpace(id) != id {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '#' {
			return false
		}
	}
	return true
}

// CommitDirectClose records req as a DirectCloseRecord at the next commit
// position and seals it against the witness before the storage transaction
// commits. It fails closed (503 STOPPED) without a witness, under a STOPPED
// barrier, on an unbounded clock, and on any witness or post-seal storage
// failure (which also latches STOPPED).
func (e *Engine) CommitDirectClose(ctx context.Context, req DirectCloseRequest) (*DirectCloseRecord, *ProtocolError) {
	if !validDirectCloseTaskID(req.TaskID) || req.Incarnation < 1 {
		return nil, NewError(CodeInvalidRequest, map[string]any{
			"reason": "invalid_direct_close",
		}, "Direct close requires a task id and incarnation >= 1.")
	}
	if e.witness == nil {
		perr := NewStoppedBarrierError()
		perr.InternalReason = "witness_unavailable"
		return nil, perr
	}
	mode, eval, verifier := DirectCloseModeVerifier, DirectCloseEvalVerified, string(VerifierPass)
	switch {
	case req.Operator:
		mode, eval, verifier = DirectCloseModeOperator, DirectCloseEvalOperator, string(VerifierNotRun)
	case req.VerifierSkipped:
		eval, verifier = DirectCloseEvalSkipped, string(VerifierNotRun)
	}
	var (
		out           *DirectCloseRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		// Sample the clock under the storage owner's lock so a writer that
		// committed while this one waited can never look like a clock rollback.
		now, perr := e.lockedNow()
		if perr != nil {
			outErr = perr
			return perr
		}
		m := tx.Meta()
		if perr := e.checkTxBarrierAndFence(ctx, tx, m.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		if _, governed := tx.GetBead(req.TaskID); governed {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":  "authority_governed_task",
				"task_id": req.TaskID,
			}, "Task %s is governed by the wait authority; close it through the authority close path.", req.TaskID)
			return outErr
		}
		if _, exists := tx.GetDirectClose(DirectCloseKey(req.TaskID, req.Incarnation)); exists {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":      "already_closed",
				"task_id":     req.TaskID,
				"incarnation": req.Incarnation,
			}, "Task %s incarnation %d already has a sealed close.", req.TaskID, req.Incarnation)
			return outErr
		}
		rec := &DirectCloseRecord{
			TaskID:          req.TaskID,
			Incarnation:     req.Incarnation,
			CloseMode:       mode,
			EvalState:       eval,
			VerifierStatus:  verifier,
			Actor:           strings.TrimSpace(req.Actor),
			Reason:          req.Reason,
			CommitPos:       m.CommitPos + 1,
			FenceTerm:       m.FenceTerm,
			ClosedAt:        now,
			TaskCreatedAt:   normalizeStoredTime(req.TaskCreatedAt),
			PriorAdmissions: req.PriorAdmissions,
		}
		tx.PutDirectClose(rec)
		tx.AppendAudit(AuditEntry{
			CommitPos:  rec.CommitPos,
			Operation:  OperationDirectClose,
			Actor:      rec.Actor,
			ObjectID:   rec.TaskID,
			Outcome:    "closed",
			Reason:     mode,
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, OperationDirectClose, &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *rec
		out = &cp
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return out, nil
}

// OperationWitnessEnroll is the commit/audit operation recording, inside the
// sealed history, which witness the installation was enrolled with.
const OperationWitnessEnroll = "witness.enroll"

// RecordWitnessEnrollment seals an audit entry naming witnessID as the first
// commit against a freshly enrolled witness. Storage that already carries an
// enrollment entry refuses, so a lost witness can never be silently replaced.
func (e *Engine) RecordWitnessEnrollment(ctx context.Context, witnessID, actor string) *ProtocolError {
	if e.witness == nil || !ValidateIdentifier(witnessID) {
		return NewStoppedBarrierError()
	}
	if id := witnessIdentity(e.witness); id != "" && id != witnessID {
		return NewError(CodeInvalidRequest, map[string]any{
			"reason": "witness_identity_mismatch",
		}, "Enrollment names witness %s but the engine seals against %s.", witnessID, id)
	}
	var (
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		now, perr := e.lockedNow()
		if perr != nil {
			outErr = perr
			return perr
		}
		m := tx.Meta()
		if perr := e.checkTxBarrierAndFence(ctx, tx, m.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		if prior := txEnrolledWitnessID(tx); prior != "" {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":     "witness_already_enrolled",
				"witness_id": prior,
			}, "Installation is already enrolled with witness %s; re-enrollment is refused.", prior)
			return outErr
		}
		tx.AppendAudit(AuditEntry{
			CommitPos:  m.CommitPos + 1,
			Operation:  OperationWitnessEnroll,
			Actor:      strings.TrimSpace(actor),
			ObjectID:   witnessID,
			Outcome:    "enrolled",
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, OperationWitnessEnroll, &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		return nil
	})
	return e.finalizeTxErr(ctx, outErr, txErr, witnessSealed)
}

// EnrolledWitnessID returns the witness id recorded by the most recent
// enrollment audit entry in snap, or "".
func EnrolledWitnessID(snap *StateSnapshot) string {
	if snap == nil {
		return ""
	}
	return enrolledWitnessInAudit(snap.Audit)
}

func enrolledWitnessInAudit(audit []AuditEntry) string {
	for i := len(audit) - 1; i >= 0; i-- {
		if audit[i].Operation == OperationWitnessEnroll {
			return audit[i].ObjectID
		}
	}
	return ""
}

// txEnrolledWitnessID reads the enrolled witness id from the working state
// without cloning the snapshot when the transaction allows it.
func txEnrolledWitnessID(tx StoreTx) string {
	switch mt := tx.(type) {
	case *MemTx:
		return enrolledWitnessInAudit(mt.state.Audit)
	case *SealingTx:
		return enrolledWitnessInAudit(mt.state.Audit)
	}
	return EnrolledWitnessID(tx.Snapshot())
}

// lockedNow samples the engine clock; callers invoke it inside RunTx.
func (e *Engine) lockedNow() (time.Time, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return time.Time{}, NewStoppedBarrierError()
	}
	return normalizeStoredTime(now), nil
}

// identifiedWitness is implemented by witnesses with a durable identity minted
// at enrollment (FileWitness).
type identifiedWitness interface {
	ID() string
}

func witnessIdentity(w Witness) string {
	if iw, ok := w.(identifiedWitness); ok {
		return iw.ID()
	}
	return ""
}
