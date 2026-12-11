package waitauthority

import (
	"context"
	"errors"
	"time"
)

// ContinuityStatus classifies storage against the rollback-independent
// witness frontier F. Only ContinuityVerified permits authority writes.
type ContinuityStatus string

const (
	// ContinuityVerified: storage is ACTIVE and its commit position, state
	// root, installation, lineage, and epoch equal F.
	ContinuityVerified ContinuityStatus = "verified"
	// ContinuityStopped: storage already holds a STOPPED (or quarantined)
	// barrier; only an explicit release reopens it.
	ContinuityStopped ContinuityStatus = "stopped"
	// ContinuityBehind: storage is behind F (for example restored from an
	// older backup). UncoveredFrom..UncoveredTo names the missing commits.
	ContinuityBehind ContinuityStatus = "behind"
	// ContinuityAhead: storage claims commits the witness never sealed.
	ContinuityAhead ContinuityStatus = "ahead"
	// ContinuityDiverged: same position, different state root (or epoch).
	ContinuityDiverged ContinuityStatus = "diverged"
	// ContinuityForeign: the witness belongs to another installation/lineage.
	ContinuityForeign ContinuityStatus = "foreign"
	// ContinuityUnavailable: storage, witness, or clock could not be read or
	// validated (missing, torn, corrupt, insecure witness; unbounded clock).
	ContinuityUnavailable ContinuityStatus = "unavailable"
	ContinuityUnconfirmed ContinuityStatus = "unconfirmed" // DB commit outcome needs explicit release
)

// ContinuityResult is the read-only verified-frontier report consumed by
// restore/reopen gates. Producing it never mutates storage or the witness.
type ContinuityResult struct {
	Status ContinuityStatus `json:"status"`
	Reason string           `json:"reason,omitempty"`

	InstallationID string `json:"installation_id,omitempty"`
	HistoryLineage string `json:"history_lineage,omitempty"`
	Epoch          uint64 `json:"epoch"`

	StorageCommitPos        uint64          `json:"storage_commit_pos"`
	StorageStateRoot        string          `json:"storage_state_root,omitempty"`
	StorageFenceTerm        uint64          `json:"storage_fence_term"`
	StorageBarrier          BarrierState    `json:"storage_barrier,omitempty"`
	StorageUncertainty      UncertaintyCode `json:"storage_uncertainty,omitempty"`
	StorageContinuityProved bool            `json:"storage_continuity_proved"`

	WitnessFrontierPos    uint64    `json:"witness_frontier_pos"`
	WitnessFrontierRoot   string    `json:"witness_frontier_root,omitempty"`
	WitnessFenceTerm      uint64    `json:"witness_fence_term"`
	WitnessCheckpointPos  uint64    `json:"witness_checkpoint_pos"`
	WitnessTimeHighWater  time.Time `json:"witness_time_high_water,omitzero"`
	WitnessRedoReplayable bool      `json:"witness_redo_replayable"`

	// UncoveredFrom..UncoveredTo (inclusive) is the commit interval present on
	// one side only (behind: witness-only; ahead: storage-only).
	UncoveredFrom uint64 `json:"uncovered_from,omitempty"`
	UncoveredTo   uint64 `json:"uncovered_to,omitempty"`

	// WitnessID is the identity of the witness read (empty for witnesses
	// without one); EnrolledWitnessID is the identity sealed into storage at
	// enrollment. A mismatch is reported as ContinuityForeign.
	WitnessID         string `json:"witness_id,omitempty"`
	EnrolledWitnessID string `json:"enrolled_witness_id,omitempty"`

	CheckedAt time.Time `json:"checked_at"`
}

// Verified reports whether storage provably sits exactly at the witness
// frontier with an ACTIVE barrier.
func (r ContinuityResult) Verified() bool { return r.Status == ContinuityVerified }

// CheckContinuity compares committed storage with a fresh witness read barrier
// and classifies the result. Storage, witness, and clock are all read inside
// one storage transaction that changes nothing, so the storage owner's
// serialization lock (held by every writer from witness append through commit)
// keeps an in-flight commit from looking like a gap or a clock rollback. It
// never enters or leaves a barrier, replays, or appends. Callers that see
// anything other than ContinuityVerified must refuse authority writes.
func (e *Engine) CheckContinuity(ctx context.Context) ContinuityResult {
	res, _ := e.compareContinuity(ctx, false)
	return res
}

// VerifyEnrolledSnapshot compares a frozen storage snapshot in maintenance
// mode. Unlike CheckContinuity, it never accepts a fixture location or an
// installation that lacks a witness enrollment record.
func (w *FileWitness) VerifyEnrolledSnapshot(ctx context.Context, snap *StateSnapshot) (ContinuityResult, error) {
	if snap == nil || !w.Independence().Qualified() || EnrolledWitnessID(snap) != w.ID() {
		return ContinuityResult{Status: ContinuityUnavailable}, errors.New("independent witness enrollment not verified")
	}
	f, err := w.ReadBarrier(ctx, snap.Meta.InstallationID, snap.Meta.HistoryLineage)
	now, bounded := (SystemClock{}).Now()
	r := classifyContinuity(snap, w, f, err, now, bounded)
	if !r.Verified() {
		return r, errors.New("authority continuity not verified: " + r.Reason)
	}
	return r, nil
}

// GateContinuity is the startup gate: it classifies like CheckContinuity and,
// in the same storage transaction, latches the STOPPED barrier when an ACTIVE
// installation positively disagrees with a correctly identified witness
// (behind, ahead, or diverged). Process-local problems (witness unreadable or
// foreign, clock unbounded or behind, storage unavailable) are reported but
// never latched, so one misconfigured process cannot stop the installation.
// latched reports whether this call performed the ACTIVE -> STOPPED transition.
func (e *Engine) GateContinuity(ctx context.Context) (res ContinuityResult, latched bool) {
	return e.compareContinuity(ctx, true)
}

func (e *Engine) compareContinuity(ctx context.Context, latch bool) (ContinuityResult, bool) {
	var (
		res     ContinuityResult
		latched bool
	)
	err := e.store.RunTx(ctx, func(tx StoreTx) error {
		snap := tx.Snapshot()
		var (
			f    WitnessFrontier
			ferr error
		)
		if e.witness != nil {
			f, ferr = e.witness.ReadBarrier(ctx, snap.Meta.InstallationID, snap.Meta.HistoryLineage)
		}
		// Sample the clock after the read barrier, under the lock.
		now, bounded := e.clock.Now()
		res = classifyContinuity(snap, e.witness, f, ferr, normalizeStoredTime(now), bounded)
		if !latch || snap.Meta.Barrier != BarrierActive {
			return nil
		}
		switch res.Status {
		case ContinuityBehind, ContinuityAhead, ContinuityDiverged, ContinuityUnconfirmed:
			m := tx.Meta()
			m.Barrier = BarrierStopped
			m.ContinuityProved = false
			m.UncertaintyCode = UncertaintyHistoryUnproven
			m.UncertaintyReason = "startup_continuity_" + string(res.Status)
			tx.SetMeta(m)
			latched = true
		}
		return nil
	})
	if err != nil {
		return ContinuityResult{
			Status:    ContinuityUnavailable,
			Reason:    "storage_unavailable: " + err.Error(),
			CheckedAt: normalizeStoredTime(time.Now()),
		}, false
	}
	if latched {
		e.forcedStopped.Store(true)
	}
	return res, latched
}

func classifyContinuity(snap *StateSnapshot, w Witness, f WitnessFrontier, ferr error, now time.Time, bounded bool) ContinuityResult {
	m := snap.Meta
	res := ContinuityResult{CheckedAt: now}
	res.InstallationID, res.HistoryLineage, res.Epoch = m.InstallationID, m.HistoryLineage, m.Epoch
	res.StorageCommitPos, res.StorageFenceTerm = m.CommitPos, m.FenceTerm
	res.StorageStateRoot = ComputeStateRoot(snap)
	res.StorageBarrier, res.StorageUncertainty = m.Barrier, m.UncertaintyCode
	res.StorageContinuityProved = m.ContinuityProved
	res.EnrolledWitnessID = EnrolledWitnessID(snap)

	if w == nil {
		res.Status, res.Reason = ContinuityUnavailable, "witness_unavailable"
		return withStoredBarrier(res, m)
	}
	res.WitnessID = witnessIdentity(w)
	if ferr != nil {
		res.Status, res.Reason = ContinuityUnavailable, "witness_read_barrier_failed: "+ferr.Error()
		if errors.Is(ferr, ErrWitnessForeign) {
			res.Status = ContinuityForeign
		}
		return withStoredBarrier(res, m)
	}
	res.WitnessFrontierPos, res.WitnessFrontierRoot = f.FrontierPos, f.FrontierStateRoot
	res.WitnessFenceTerm, res.WitnessCheckpointPos = f.FenceTerm, f.CheckpointPos
	res.WitnessTimeHighWater = f.TimeHighWater
	res.WitnessRedoReplayable = redoCovers(f, m.CommitPos)

	switch {
	case !bounded:
		res.Status, res.Reason = ContinuityUnavailable, "unbounded_clock"
	case !f.QuorumVerified || !f.NoConcurrentOldWriters:
		res.Status, res.Reason = ContinuityUnavailable, "witness_quorum_or_fencing_unverified"
	case f.InstallationID != m.InstallationID || f.HistoryLineage != m.HistoryLineage:
		res.Status, res.Reason = ContinuityForeign, "witness_lineage_mismatch"
	case res.EnrolledWitnessID != "" && res.EnrolledWitnessID != res.WitnessID:
		res.Status, res.Reason = ContinuityForeign, "witness_identity_mismatch"
	case f.Epoch != m.Epoch:
		res.Status, res.Reason = ContinuityDiverged, "witness_epoch_mismatch"
	case !f.TimeHighWater.IsZero() && now.Before(f.TimeHighWater):
		res.Status, res.Reason = ContinuityUnavailable, "clock_rollback_below_witness_high_water"
	case m.CommitPos > f.FrontierPos:
		res.Status, res.Reason = ContinuityAhead, "storage_ahead_of_witness_frontier"
		res.UncoveredFrom, res.UncoveredTo = f.FrontierPos+1, m.CommitPos
	case m.CommitPos < f.FrontierPos:
		res.Status, res.Reason = ContinuityBehind, "storage_behind_witness_frontier"
		res.UncoveredFrom, res.UncoveredTo = m.CommitPos+1, f.FrontierPos
	case res.StorageStateRoot != f.FrontierStateRoot:
		res.Status, res.Reason = ContinuityDiverged, "state_root_mismatch_at_frontier"
	case f.PendingConfirmation:
		res.Status, res.Reason = ContinuityUnconfirmed, "witness_commit_unconfirmed"
	default:
		res.Status = ContinuityVerified
	}
	return withStoredBarrier(res, m)
}

// withStoredBarrier lets a persisted STOPPED barrier dominate any comparison:
// a stopped installation is reported stopped (keeping the comparison detail in
// Reason) until an explicit release reopens it.
func withStoredBarrier(res ContinuityResult, m InstallationMeta) ContinuityResult {
	if m.Barrier == BarrierActive {
		return res
	}
	detail := string(res.Status)
	if res.Reason != "" {
		detail += ": " + res.Reason
	}
	res.Status = ContinuityStopped
	res.Reason = "barrier_" + string(m.Barrier)
	if m.UncertaintyReason != "" {
		res.Reason += " (" + m.UncertaintyReason + ")"
	}
	res.Reason += "; witness comparison " + detail
	return res
}

// redoCovers reports whether f carries replayable redo for every commit after
// storagePos (so VerifyRestoreContinuity could repair a behind store).
func redoCovers(f WitnessFrontier, storagePos uint64) bool {
	if storagePos >= f.FrontierPos {
		return storagePos == f.FrontierPos
	}
	if storagePos < f.CheckpointPos {
		return false
	}
	have := make(map[uint64]bool, len(f.RedoEntries))
	for _, e := range f.RedoEntries {
		if len(e.RedoSnapshotJSON) > 0 {
			have[e.CommitPos] = true
		}
	}
	for p := storagePos + 1; p <= f.FrontierPos; p++ {
		if !have[p] {
			return false
		}
	}
	return true
}
