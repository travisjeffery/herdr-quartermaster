package waitauthority

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ReleaseRequest carries the explicit separate release-authority confirmation
// required after continuity is proved before reopening from STOPPED.
type ReleaseRequest struct {
	NewFenceTerm                   uint64
	IsolationConfirmed             bool
	ValidClockAndConfig            bool
	IndeterminateDispositionsOwned bool
	OperatorPrincipal              string
}

// StoppedObservation is the non-authoritative history-only RunEnvelope emitted
// when an installation is held in a fail-closed STOPPED barrier (Golden G2).
type StoppedObservation struct {
	V                   int                `json:"v"`
	Kind                string             `json:"kind"`
	RunID               string             `json:"run_id"`
	RunKind             string             `json:"run_kind"`
	Verb                string             `json:"verb,omitempty"`
	InstallationLineage string             `json:"installation_lineage"`
	AuthorityGrade      AuthorityGrade     `json:"authority_grade"`
	State               RunState           `json:"state"`
	Terminal            bool               `json:"terminal"`
	Canceled            bool               `json:"canceled"`
	Bead                string             `json:"bead"`
	Wait                map[string]any     `json:"wait"`
	Obligations         []any              `json:"obligations"`
	Authorization       AuthorizationView  `json:"authorization"`
	Effects             []StoppedEffectRef `json:"effects"`
	CloseProof          any                `json:"close_proof"`
	Result              any                `json:"result"`
	Lineage             any                `json:"lineage"`
	AsOf                AsOf               `json:"as_of"`
	CreatedAt           string             `json:"created_at"`
	UpdatedAt           string             `json:"updated_at"`
	FinishedAt          *string            `json:"finished_at"`
	Redactions          []string           `json:"redactions"`
}

type StoppedEffectRef struct {
	SlotID     string           `json:"slot_id"`
	Kind       string           `json:"kind"`
	Target     string           `json:"target,omitempty"`
	Head       string           `json:"head,omitempty"`
	Attempt    int              `json:"attempt"`
	ReceiptID  *string          `json:"receipt_id"`
	UseUntil   *string          `json:"use_until"`
	State      EffectState      `json:"state"`
	Provenance EffectProvenance `json:"provenance"`
	Evidence   any              `json:"evidence"`
}

// NewStoppedBarrierError builds the exact Golden G2 503 unavailable error.
func NewStoppedBarrierError() *ProtocolError {
	return newOrderedError(
		CodeUnavailable,
		"Installation is in fail-closed STOPPED barrier: restore continuity to independent frontier F cannot be proved.",
		detailField{Key: "barrier_state", Val: string(BarrierStopped)},
		detailField{Key: "uncertainty_code", Val: string(UncertaintyHistoryUnproven)},
		detailField{Key: "authoritative_negative_allowed", Val: false},
		detailField{Key: "new_receipts_allowed", Val: false},
		detailField{Key: "new_close_admissions", Val: 0},
	)
}

// EnterStoppedBarrier places the installation into fail-closed STOPPED mode
// (used on startup, failover, restore, witness loss, or reconnect).
func (e *Engine) EnterStoppedBarrier(ctx context.Context, code UncertaintyCode, reason string) error {
	if code == "" {
		code = UncertaintyHistoryUnproven
	}
	e.forcedStopped.Store(true)
	return e.store.RunTx(ctx, func(tx StoreTx) error {
		m := tx.Meta()
		m.Barrier = BarrierStopped
		m.ContinuityProved = false
		m.UncertaintyCode = code
		m.UncertaintyReason = reason
		tx.SetMeta(m)
		return nil
	})
}

// VerifyRestoreContinuity executes the H2 restore read-barrier and redo replay
// verifier against the rollback-independent witness:
//   - Always enters/remains in STOPPED until explicit separate release.
//   - If DB is behind F with gap-free authenticated redo to F: replays original
//     committed transactions read/repair-only (zero re-execution, zero new
//     receipts/times/effects) and proves state root == F.
//   - If DB matches F with matching full state root: proves continuity.
//   - If witness quorum is lost, DB is ahead of F, redo is missing/digest-only,
//     roots/epochs mismatch, clock rolled back, or concurrent old writers remain:
//     holds indefinitely STOPPED and returns 503 unavailable (G2).
func (e *Engine) VerifyRestoreContinuity(ctx context.Context) (*WitnessFrontier, *ProtocolError) {
	var (
		meta     InstallationMeta
		currSnap *StateSnapshot
	)
	if err := e.store.RunTx(ctx, func(tx StoreTx) error {
		meta = tx.Meta()
		currSnap = tx.Snapshot()
		return nil
	}); err != nil {
		// Storage could not be read: nothing was learned about continuity and
		// nothing can be latched; report unavailable and stay refused.
		return nil, NewStoppedBarrierError()
	}
	if e.requireEnrollment && (meta.Barrier != BarrierStopped || EnrolledWitnessID(currSnap) == "" || EnrolledWitnessID(currSnap) != witnessIdentity(e.witness)) {
		// A delayed verifier must not re-stop an installation already released
		// by another process. A pre-enrollment restore cannot authenticate redo.
		return nil, NewStoppedBarrierError()
	}
	currRoot := ComputeStateRoot(currSnap)
	// Every latch below is conditional on storage still being at the position
	// and root read above, so a stale verifier never stops storage that
	// another verifier or an explicit release has since moved on.
	latch := func(code UncertaintyCode, reason string) *ProtocolError {
		e.latchIfUnchanged(ctx, meta.CommitPos, currRoot, code, reason)
		return NewStoppedBarrierError()
	}

	if e.witness == nil {
		return nil, latch(UncertaintyHistoryUnproven, "witness_unavailable")
	}
	frontier, err := e.witness.ReadBarrier(ctx, meta.InstallationID, meta.HistoryLineage)
	if err != nil {
		return nil, latch(UncertaintyHistoryUnproven, "witness_read_barrier_failed")
	}
	if enrolled := EnrolledWitnessID(currSnap); enrolled != "" && witnessIdentity(e.witness) != enrolled {
		return nil, latch(UncertaintyHistoryUnproven, "witness_identity_mismatch")
	}
	// Sample the clock after the read barrier so a commit sealed while this
	// verifier waited is never mistaken for a clock rollback.
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, latch(UncertaintyHistoryUnproven, "unbounded_clock")
	}
	now = normalizeStoredTime(now)
	if !frontier.QuorumVerified || !frontier.NoConcurrentOldWriters {
		return nil, latch(UncertaintyHistoryUnproven, "witness_quorum_or_fencing_unverified")
	}
	if frontier.InstallationID != meta.InstallationID || frontier.HistoryLineage != meta.HistoryLineage {
		return nil, latch(UncertaintyHistoryUnproven, "witness_lineage_mismatch")
	}
	if frontier.Epoch != meta.Epoch {
		return nil, latch(UncertaintyHistoryUnproven, "witness_epoch_mismatch")
	}
	if !frontier.TimeHighWater.IsZero() && now.Before(frontier.TimeHighWater) {
		return nil, latch(UncertaintyHistoryUnproven, "clock_rollback_below_witness_high_water")
	}
	// DB ahead of attested frontier F MUST fail closed (never promote DB).
	if meta.CommitPos > frontier.FrontierPos {
		return nil, latch(UncertaintyHistoryUnproven, "db_ahead_of_attested_frontier")
	}

	if meta.CommitPos == frontier.FrontierPos {
		if currRoot != frontier.FrontierStateRoot {
			return nil, latch(UncertaintyHistoryUnproven, "state_root_mismatch_at_frontier")
		}
		if err := e.store.RunTx(ctx, func(tx StoreTx) error {
			if err := sameCommittedState(tx, meta.CommitPos, currRoot); err != nil {
				return err
			}
			m := tx.Meta()
			m.Barrier = BarrierStopped
			m.ContinuityProved = true
			m.UncertaintyCode = ""
			m.UncertaintyReason = ""
			// Record witness fence/clock floors strictly as recovery-control state
			// without mutating committed Meta.FenceTerm or Meta.LastTimeHighWater
			// (which are hashed into ComputeStateRoot).
			if frontier.FenceTerm > m.WitnessFenceTermFloor {
				m.WitnessFenceTermFloor = frontier.FenceTerm
			}
			if hw := normalizeStoredTime(frontier.TimeHighWater); hw.After(m.WitnessTimeHighWaterFloor) {
				m.WitnessTimeHighWaterFloor = hw
			}
			tx.SetMeta(m)
			return nil
		}); err != nil {
			if !errors.Is(err, errContinuityRaced) {
				return nil, latch(UncertaintyHistoryUnproven, "continuity_record_failed")
			}
			return nil, NewStoppedBarrierError()
		}
		return &frontier, nil
	}

	// DB is behind F: verify starting state root and gap-free replayable redo
	// chain from meta.CommitPos + 1 through frontier.FrontierPos.
	if meta.CommitPos < frontier.CheckpointPos {
		return nil, latch(UncertaintyHistoryUnproven, "db_behind_retained_checkpoint")
	}
	expectedStartRoot := frontier.CheckpointRoot
	if meta.CommitPos > frontier.CheckpointPos {
		found := false
		for _, entry := range frontier.RedoEntries {
			if entry.CommitPos == meta.CommitPos {
				expectedStartRoot = entry.NewStateRoot
				found = true
				break
			}
		}
		if !found {
			return nil, latch(UncertaintyHistoryUnproven, "missing_base_commit_in_witness")
		}
	}
	if currRoot != expectedStartRoot {
		return nil, latch(UncertaintyHistoryUnproven, "restored_snapshot_root_mismatch")
	}

	// Replay gap-free entries strictly read/repair-only (no re-execution, no new receipts).
	prevRoot := currRoot
	var (
		replayedSnap    *StateSnapshot
		replayedCommits []WitnessCommitRecord
	)
	for pos := meta.CommitPos + 1; pos <= frontier.FrontierPos; pos++ {
		var matched *WitnessCommitRecord
		for i := range frontier.RedoEntries {
			if frontier.RedoEntries[i].CommitPos == pos {
				matched = &frontier.RedoEntries[i]
				break
			}
		}
		if matched == nil || len(matched.RedoSnapshotJSON) == 0 {
			return nil, latch(UncertaintyHistoryUnproven, fmt.Sprintf("missing_replayable_redo_at_pos_%d", pos))
		}
		if matched.Epoch != meta.Epoch || matched.PrevStateRoot != prevRoot {
			return nil, latch(UncertaintyHistoryUnproven, fmt.Sprintf("broken_redo_chain_at_pos_%d", pos))
		}
		snap, err := UnmarshalSnapshot(matched.RedoSnapshotJSON)
		if err != nil {
			return nil, latch(UncertaintyCorruptRecord, fmt.Sprintf("corrupt_redo_payload_at_pos_%d", pos))
		}
		if ComputeStateRoot(snap) != matched.NewStateRoot {
			return nil, latch(UncertaintyHistoryUnproven, fmt.Sprintf("redo_root_verification_failed_at_pos_%d", pos))
		}
		prevRoot = matched.NewStateRoot
		replayedSnap = snap
		replayedCommits = append(replayedCommits, *matched)
	}

	if replayedSnap == nil || prevRoot != frontier.FrontierStateRoot {
		return nil, latch(UncertaintyHistoryUnproven, "final_replayed_root_mismatch")
	}
	// Replayed history that records an enrollment must name this witness.
	if enrolled := EnrolledWitnessID(replayedSnap); enrolled != "" && witnessIdentity(e.witness) != enrolled {
		return nil, latch(UncertaintyHistoryUnproven, "witness_identity_mismatch")
	}

	// Commit reconstructed state while staying STOPPED until explicit release.
	if err := e.store.RunTx(ctx, func(tx StoreTx) error {
		if err := sameCommittedState(tx, meta.CommitPos, currRoot); err != nil {
			return err
		}
		replayedSnap.Meta.Barrier = BarrierStopped
		replayedSnap.Meta.ContinuityProved = true
		replayedSnap.Meta.UncertaintyCode = ""
		replayedSnap.Meta.UncertaintyReason = ""
		if frontier.FenceTerm > replayedSnap.Meta.WitnessFenceTermFloor {
			replayedSnap.Meta.WitnessFenceTermFloor = frontier.FenceTerm
		}
		if hw := normalizeStoredTime(frontier.TimeHighWater); hw.After(replayedSnap.Meta.WitnessTimeHighWaterFloor) {
			replayedSnap.Meta.WitnessTimeHighWaterFloor = hw
		}
		tx.ReplaceSnapshot(replayedSnap)
		recordReplayedCommits(tx, replayedCommits)
		return nil
	}); err != nil {
		// Storage refused the witness redo (for example a row the replay needs
		// was lost with the restore): continuity stays unproven and STOPPED.
		// A concurrent verifier that already moved storage is not a rejection.
		if !errors.Is(err, errContinuityRaced) {
			return nil, latch(UncertaintyHistoryUnproven, "redo_replay_rejected_by_storage")
		}
		return nil, NewStoppedBarrierError()
	}
	return &frontier, nil
}

// latchIfUnchanged enters STOPPED (clearing proved continuity) only while
// storage is still at commit position pos with state root root.
func (e *Engine) latchIfUnchanged(ctx context.Context, pos uint64, root string, code UncertaintyCode, reason string) {
	latched := false
	_ = e.store.RunTx(ctx, func(tx StoreTx) error {
		if err := sameCommittedState(tx, pos, root); err != nil {
			return err
		}
		m := tx.Meta()
		m.Barrier = BarrierStopped
		m.ContinuityProved = false
		m.UncertaintyCode = code
		m.UncertaintyReason = reason
		tx.SetMeta(m)
		latched = true
		return nil
	})
	if latched {
		e.forcedStopped.Store(true)
	}
}

// errContinuityRaced aborts a continuity transaction whose storage changed
// after it was verified (another verifier or a release got there first).
var errContinuityRaced = errors.New("storage changed during continuity verification")

// sameCommittedState requires storage to still be at the commit position and
// state root that the verifier compared against the witness.
func sameCommittedState(tx StoreTx, pos uint64, root string) error {
	if tx.Meta().CommitPos != pos || tx.PrevStateRoot() != root {
		return errContinuityRaced
	}
	return nil
}

func recordReplayedCommits(tx StoreTx, commits []WitnessCommitRecord) {
	if rtx, ok := tx.(interface{ SetReplayedCommits([]WitnessCommitRecord) }); ok {
		rtx.SetReplayedCommits(commits)
	}
}

// ReleaseFromStopped performs the explicit separate release transition opening
// the same logical history under a strictly higher monotone fence term once
// continuity, isolation, clock/config validity, and indeterminate dispositions
// are all confirmed.
func (e *Engine) ReleaseFromStopped(ctx context.Context, req ReleaseRequest) *ProtocolError {
	now, bounded := e.clock.Now()
	if !bounded {
		return NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	var (
		outErr        *ProtocolError
		witnessSealed bool
	)
	err := e.store.RunTx(ctx, func(tx StoreTx) error {
		m := tx.Meta()
		if m.Barrier != BarrierStopped || !m.ContinuityProved {
			outErr = NewStoppedBarrierError()
			return outErr
		}
		if !req.IsolationConfirmed || !req.ValidClockAndConfig || !req.IndeterminateDispositionsOwned {
			outErr = NewStoppedBarrierError()
			return outErr
		}
		minFence := max(m.FenceTerm, m.WitnessFenceTermFloor)
		if req.NewFenceTerm <= minFence {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":             "fence_term_must_advance",
				"current_fence_term": minFence,
				"requested_term":     req.NewFenceTerm,
			}, "Release requires a strictly higher monotone fence term.")
			return outErr
		}
		minClock := m.LastTimeHighWater
		if m.WitnessTimeHighWaterFloor.After(minClock) {
			minClock = m.WitnessTimeHighWaterFloor
		}
		if !minClock.IsZero() && now.Before(minClock) {
			outErr = NewStoppedBarrierError()
			return outErr
		}
		m.FenceTerm = req.NewFenceTerm
		m.Barrier = BarrierActive
		m.ContinuityProved = false
		m.WitnessFenceTermFloor = 0
		m.WitnessTimeHighWaterFloor = time.Time{}
		m.UncertaintyCode = ""
		m.UncertaintyReason = ""
		tx.SetMeta(m)
		tx.AppendAudit(AuditEntry{
			CommitPos:  m.CommitPos + 1,
			Operation:  "barrier.release",
			Actor:      req.OperatorPrincipal,
			ObjectID:   m.InstallationID,
			Outcome:    "active",
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "barrier.release", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, err, witnessSealed); perr != nil {
		return perr
	}
	e.forcedStopped.Store(false)
	return nil
}

// ObserveInStoppedBarrier returns a non-authoritative history-only observation
// (matching Golden G2 Block 2) when the installation is in a STOPPED barrier.
func (e *Engine) ObserveInStoppedBarrier(ctx context.Context, runID, cursorPos string) (*StoppedObservation, *ProtocolError) {
	now, _ := e.clock.Now()
	var obs *StoppedObservation
	if err := e.store.RunTx(ctx, func(tx StoreTx) error {
		m := tx.Meta()
		snap := tx.Snapshot()
		var target *TargetRecord
		for _, t := range snap.Targets {
			if t.RunID == runID {
				target = t
				break
			}
		}
		if target == nil {
			// Even if absent in local snapshot, NEVER emit authoritative negative
			// while STOPPED; return uncertain unknown observation.
			obs = &StoppedObservation{
				V:                   ProtocolVersion,
				Kind:                "run",
				RunID:               runID,
				RunKind:             "verb",
				InstallationLineage: m.HistoryLineage,
				AuthorityGrade:      AuthorityGradeAuthoritativeV2,
				State:               RunStateUnknown,
				Terminal:            false,
				Canceled:            false,
				Wait:                map[string]any{"kind": string(WaitKindUnknown)},
				Obligations:         []any{},
				Authorization: AuthorizationView{
					Status:          AuthStatusUnknown,
					Mode:            AuthModeUnknown,
					EvaluationState: EvalNotApplicable,
					Holds:           []string{string(UncertaintyHistoryUnproven)},
				},
				Effects: []StoppedEffectRef{},
				AsOf: AsOf{
					Store:         AsOfAuthoritative,
					Position:      cursorPos,
					Quality:       QualityUnproven,
					ObservedAt:    now.UTC().Format(time.RFC3339),
					Authoritative: false,
					Uncertainty: &Uncertainty{
						Code:                         UncertaintyHistoryUnproven,
						AuthoritativeNegativeAllowed: false,
						Reason:                       "witness_frontier_unverified_after_restore",
					},
				},
				CreatedAt:  now.UTC().Format(time.RFC3339),
				UpdatedAt:  now.UTC().Format(time.RFC3339),
				Redactions: []string{"tap_tokens", "host_paths"},
			}
			return nil
		}
		effects := make([]StoppedEffectRef, 0)
		for _, slot := range tx.ListEffectSlotsForTarget(target.TargetID) {
			effects = append(effects, StoppedEffectRef{
				SlotID:     slot.SlotID,
				Kind:       slot.Kind,
				Target:     slot.Target,
				Head:       slot.HeadSHA,
				Attempt:    slot.Attempt,
				ReceiptID:  nil,
				UseUntil:   nil,
				State:      EffectUnknown,
				Provenance: EffectProvAuthoritativeV2,
				Evidence:   nil,
			})
		}
		obs = &StoppedObservation{
			V:                   ProtocolVersion,
			Kind:                "run",
			RunID:               target.RunID,
			RunKind:             target.RunKind,
			Verb:                target.Verb,
			InstallationLineage: m.HistoryLineage,
			AuthorityGrade:      AuthorityGradeAuthoritativeV2,
			State:               RunStateUnknown,
			Terminal:            false,
			Canceled:            false,
			Bead:                target.BeadID,
			Wait:                map[string]any{"kind": string(WaitKindUnknown)},
			Obligations:         []any{},
			Authorization: AuthorizationView{
				Status:          AuthStatusUnknown,
				Mode:            AuthModeUnknown,
				EvaluationState: EvalNotApplicable,
				Holds:           []string{string(UncertaintyHistoryUnproven)},
			},
			Effects: effects,
			AsOf: AsOf{
				Store:         AsOfAuthoritative,
				Position:      cursorPos,
				Quality:       QualityUnproven,
				ObservedAt:    now.UTC().Format(time.RFC3339),
				Authoritative: false,
				Uncertainty: &Uncertainty{
					Code:                         UncertaintyHistoryUnproven,
					AuthoritativeNegativeAllowed: false,
					Reason:                       "witness_frontier_unverified_after_restore",
				},
			},
			CreatedAt:  target.CreatedAt.UTC().Format(time.RFC3339),
			UpdatedAt:  target.UpdatedAt.UTC().Format(time.RFC3339),
			Redactions: []string{"tap_tokens", "host_paths"},
		}
		return nil
	}); err != nil {
		return nil, NewStoppedBarrierError()
	}
	return obs, nil
}
