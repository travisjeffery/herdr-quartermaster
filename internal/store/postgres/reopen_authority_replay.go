package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// AuthorityReplayReport describes the outcome of replaying witnessed authority
// commits inside a fenced reopen maintenance transaction.
type AuthorityReplayReport struct {
	OK                 bool                               `json:"ok"`
	BarrierID          string                             `json:"barrier_id"`
	WitnessID          string                             `json:"witness_id,omitempty"`
	InstallationID     string                             `json:"installation_id,omitempty"`
	HistoryLineage     string                             `json:"history_lineage,omitempty"`
	Epoch              uint64                             `json:"epoch"`
	FromCommitPos      uint64                             `json:"from_commit_pos"`
	ToCommitPos        uint64                             `json:"to_commit_pos"`
	ReplayedCommits    uint64                             `json:"replayed_commits"`
	WitnessFrontierPos uint64                             `json:"witness_frontier_pos"`
	StorageStateRoot   string                             `json:"storage_state_root,omitempty"`
	WitnessStateRoot   string                             `json:"witness_state_root,omitempty"`
	FenceTerm          uint64                             `json:"fence_term"`
	FenceTermFloor     uint64                             `json:"fence_term_floor"`
	Barrier            waitauthority.BarrierState         `json:"barrier,omitempty"`
	ContinuityProved   bool                               `json:"continuity_proved"`
	Reason             string                             `json:"reason,omitempty"`
	Independence       *waitauthority.WitnessIndependence `json:"independence,omitempty"`
}

// ReplayAuthorityWitness replays witnessed authority redo commits into a fenced
// restored store inside the reopen maintenance transaction (cluster admin role,
// local postmaster with TCP disabled, database connection limit 0, zero writer
// sessions). It never opens a writer role (qm_app, qm_worker, qm_authority) and
// never mutates the witness.
//
// Authority writes execute inside a savepoint under SET LOCAL ROLE qm_authority
// so guard_task_lifecycle(), deferred FK constraints, and exact round-trip
// verification all run in full while pg_stat_activity keeps zero writer
// sessions. When commits are replayed (or when the witness holds an unconfirmed
// commit), qm_auth.installations stays STOPPED with continuity_proved=true and
// witness fence/clock floors recorded so authority writes still require an
// explicit higher-fence `store witness release` after `store reopen release`.
// Unreplayable intervals (missing task rows, broken redo chain, DB ahead, root
// mismatch) roll back all partial replay writes, latch STOPPED with
// continuity_proved=false, and return ErrReopenRefused.
func (r *Reopener) ReplayAuthorityWitness(ctx context.Context, witnessDir string) (AuthorityReplayReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	witnessDir = strings.TrimSpace(witnessDir)
	if witnessDir == "" {
		return AuthorityReplayReport{}, fmt.Errorf("%w: authority witness directory is required", ErrReopenRefused)
	}
	var (
		rep        AuthorityReplayReport
		refuseText string
	)
	err := r.inTx(ctx, true, func(tx pgx.Tx) error {
		snap, err := readGate(ctx, tx)
		if err != nil {
			return err
		}
		open, err := openBarrierForUpdate(ctx, tx)
		if err != nil {
			return err
		}
		if open == nil {
			if evaluateGate(snap) == nil {
				return ErrNoBarrier
			}
			return fmt.Errorf("%w: fence the restored store first (`store reopen fence`)", ErrReopenRefused)
		}
		rep.BarrierID = open.ID
		if !open.ObservedIncarnation.Equal(*snap.Live) {
			return fmt.Errorf("%w: open barrier %s belongs to another incarnation; run `store reopen fence` on this target first", ErrReopenRefused, open.ID)
		}
		if err := checkCapStamp(ctx, tx, open.CapStamp); err != nil {
			return err
		}
		if err := verifyDatabaseFence(ctx, tx); err != nil {
			return err
		}

		var storeInstID, storeLineage, pgdata string
		if err := tx.QueryRow(ctx, `
			SELECT installation_id, history_lineage, current_setting('data_directory')
			FROM qm_core.store_identity WHERE id = 1
		`).Scan(&storeInstID, &storeLineage, &pgdata); err != nil {
			return fmt.Errorf("read qm_core.store_identity: %w", err)
		}

		instID, storedRoot, err := readSingleAuthorityInstallation(ctx, tx)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrReopenRefused, err)
		}
		if instID != storeInstID {
			return fmt.Errorf("%w: qm_auth.installations installation %q disagrees with qm_core.store_identity %q", ErrReopenRefused, instID, storeInstID)
		}

		// Preserve lock order: acquire PostgreSQL authority advisory lock and
		// row locks BEFORE taking the witness flock.
		if err := authLock(ctx, tx, "quartermaster:wait_authority:"+instID); err != nil {
			return err
		}
		currSnap, err := authLoadSnapshot(ctx, tx, instID, true)
		if err != nil {
			return err
		}
		currRoot := waitauthority.ComputeStateRoot(currSnap)
		if storedRoot != currRoot {
			return fmt.Errorf("%w: stored authority root differs from normalized state", ErrReopenRefused)
		}
		if currSnap.Meta.HistoryLineage != storeLineage {
			return fmt.Errorf("%w: qm_auth.installations lineage %q disagrees with qm_core.store_identity %q", ErrReopenRefused, currSnap.Meta.HistoryLineage, storeLineage)
		}

		rep.InstallationID = currSnap.Meta.InstallationID
		rep.HistoryLineage = currSnap.Meta.HistoryLineage
		rep.Epoch = currSnap.Meta.Epoch
		rep.FromCommitPos = currSnap.Meta.CommitPos
		rep.ToCommitPos = currSnap.Meta.CommitPos
		rep.StorageStateRoot = currRoot
		rep.FenceTerm = currSnap.Meta.FenceTerm
		rep.FenceTermFloor = currSnap.Meta.WitnessFenceTermFloor
		rep.Barrier = currSnap.Meta.Barrier
		rep.ContinuityProved = currSnap.Meta.ContinuityProved

		if currSnap.Meta.Barrier == waitauthority.BarrierQuarantined {
			return fmt.Errorf("%w: authority installation %s is quarantined", ErrReopenRefused, instID)
		}
		enrolledID := waitauthority.EnrolledWitnessID(currSnap)
		if enrolledID == "" {
			return fmt.Errorf("%w: installation %s has no enrolled authority witness", ErrReopenRefused, instID)
		}

		// Strictly qualify the witness directory against the live PGDATA with
		// zero same-device override. Any witness-open, independence, identity,
		// or clock fault fails closed without latching a barrier.
		wit, err := waitauthority.OpenFileWitnessContext(ctx, waitauthority.FileWitnessOptions{
			Dir:            witnessDir,
			ProtectedPaths: []string{pgdata},
		})
		if err != nil {
			return fmt.Errorf("%w: open authority witness: %v", ErrReopenRefused, err)
		}
		indep := wit.Independence()
		rep.WitnessID = wit.ID()
		rep.Independence = &indep
		if !indep.Qualified() {
			return fmt.Errorf("%w: authority witness location is not independently qualified", ErrReopenRefused)
		}
		if wit.ID() != enrolledID {
			return fmt.Errorf("%w: witness_identity_mismatch (enrolled %s, opened %s)", ErrReopenRefused, enrolledID, wit.ID())
		}
		frontier, err := wit.ReadBarrier(ctx, currSnap.Meta.InstallationID, currSnap.Meta.HistoryLineage)
		if err != nil {
			return fmt.Errorf("%w: read authority witness barrier: %v", ErrReopenRefused, err)
		}
		now, bounded := (waitauthority.SystemClock{}).Now()
		if !bounded {
			return fmt.Errorf("%w: unbounded_clock", ErrReopenRefused)
		}
		now = now.UTC().Truncate(time.Microsecond)
		if !frontier.QuorumVerified || !frontier.NoConcurrentOldWriters {
			return fmt.Errorf("%w: witness_quorum_or_fencing_unverified", ErrReopenRefused)
		}
		if frontier.InstallationID != currSnap.Meta.InstallationID || frontier.HistoryLineage != currSnap.Meta.HistoryLineage {
			return fmt.Errorf("%w: witness_lineage_mismatch", ErrReopenRefused)
		}
		if !frontier.TimeHighWater.IsZero() && now.Before(frontier.TimeHighWater) {
			return fmt.Errorf("%w: clock_rollback_below_witness_high_water", ErrReopenRefused)
		}

		rep.WitnessFrontierPos = frontier.FrontierPos
		rep.WitnessStateRoot = frontier.FrontierStateRoot

		resetBarrierToFenced := func() error {
			_, err := tx.Exec(ctx, `
				UPDATE qm_core.restore_barriers
				SET state = 'fenced', frontier_sha256 = '', verify_report = NULL, updated_at = now()
				WHERE id = $1`, open.ID)
			return err
		}
		latchRefusal := func(code waitauthority.UncertaintyCode, reason, detail string) error {
			latched := currSnap.Clone()
			latched.Meta.Barrier = waitauthority.BarrierStopped
			latched.Meta.ContinuityProved = false
			latched.Meta.UncertaintyCode = code
			latched.Meta.UncertaintyReason = reason
			if !latched.Equal(currSnap) {
				if err := runAsLocalAuthorityRole(ctx, tx, func(sp pgx.Tx) error {
					return authCommitWorkingState(ctx, sp, instID, currSnap, latched, nil)
				}); err != nil {
					return err
				}
			}
			if err := resetBarrierToFenced(); err != nil {
				return err
			}
			rep.OK = false
			rep.Barrier = waitauthority.BarrierStopped
			rep.ContinuityProved = false
			rep.Reason = reason
			refuseText = detail
			return nil
		}

		if frontier.Epoch != currSnap.Meta.Epoch {
			return latchRefusal(waitauthority.UncertaintyHistoryUnproven, "witness_epoch_mismatch",
				fmt.Sprintf("witness epoch %d != storage epoch %d", frontier.Epoch, currSnap.Meta.Epoch))
		}
		if currSnap.Meta.CommitPos > frontier.FrontierPos {
			return latchRefusal(waitauthority.UncertaintyHistoryUnproven, "db_ahead_of_attested_frontier",
				fmt.Sprintf("storage commit %d is ahead of witness frontier %d", currSnap.Meta.CommitPos, frontier.FrontierPos))
		}

		// Already at the witness frontier: verify state root and ensure stopped
		// or unconfirmed installations record proved continuity and floors.
		if currSnap.Meta.CommitPos == frontier.FrontierPos {
			if currRoot != frontier.FrontierStateRoot {
				return latchRefusal(waitauthority.UncertaintyHistoryUnproven, "state_root_mismatch_at_frontier",
					fmt.Sprintf("storage root %s != witness root %s at commit %d", currRoot, frontier.FrontierStateRoot, frontier.FrontierPos))
			}
			if currSnap.Meta.Barrier == waitauthority.BarrierActive && !frontier.PendingConfirmation {
				rep.OK = true
				rep.Reason = "already_at_witness_frontier"
				return nil
			}
			updated := currSnap.Clone()
			updated.Meta.Barrier = waitauthority.BarrierStopped
			updated.Meta.ContinuityProved = true
			updated.Meta.UncertaintyCode = ""
			updated.Meta.UncertaintyReason = ""
			applyWitnessFloors(&updated.Meta, frontier)
			if !updated.Equal(currSnap) {
				if err := runAsLocalAuthorityRole(ctx, tx, func(sp pgx.Tx) error {
					return authCommitWorkingState(ctx, sp, instID, currSnap, updated, nil)
				}); err != nil {
					return err
				}
				if err := resetBarrierToFenced(); err != nil {
					return err
				}
			}
			rep.OK = true
			rep.Barrier = updated.Meta.Barrier
			rep.ContinuityProved = updated.Meta.ContinuityProved
			rep.FenceTermFloor = updated.Meta.WitnessFenceTermFloor
			rep.Reason = "continuity_proved_at_witness_frontier"
			return nil
		}

		// Storage is behind the witness frontier: verify starting root and a
		// gap-free authenticated redo chain to frontier.FrontierPos.
		if currSnap.Meta.CommitPos < frontier.CheckpointPos {
			return latchRefusal(waitauthority.UncertaintyHistoryUnproven, "db_behind_retained_checkpoint",
				fmt.Sprintf("storage commit %d is behind witness checkpoint %d", currSnap.Meta.CommitPos, frontier.CheckpointPos))
		}
		expectedStartRoot := frontier.CheckpointRoot
		if currSnap.Meta.CommitPos > frontier.CheckpointPos {
			found := false
			for _, entry := range frontier.RedoEntries {
				if entry.CommitPos == currSnap.Meta.CommitPos {
					expectedStartRoot = entry.NewStateRoot
					found = true
					break
				}
			}
			if !found {
				return latchRefusal(waitauthority.UncertaintyHistoryUnproven, "missing_base_commit_in_witness",
					fmt.Sprintf("witness lacks base commit %d", currSnap.Meta.CommitPos))
			}
		}
		if currRoot != expectedStartRoot {
			return latchRefusal(waitauthority.UncertaintyHistoryUnproven, "restored_snapshot_root_mismatch",
				fmt.Sprintf("restored root %s != witness base root %s at commit %d", currRoot, expectedStartRoot, currSnap.Meta.CommitPos))
		}

		prevRoot := currRoot
		var (
			replayedSnap    *waitauthority.StateSnapshot
			replayedCommits []waitauthority.WitnessCommitRecord
		)
		for pos := currSnap.Meta.CommitPos + 1; pos <= frontier.FrontierPos; pos++ {
			var matched *waitauthority.WitnessCommitRecord
			for i := range frontier.RedoEntries {
				if frontier.RedoEntries[i].CommitPos == pos {
					matched = &frontier.RedoEntries[i]
					break
				}
			}
			if matched == nil || len(matched.RedoSnapshotJSON) == 0 {
				reason := fmt.Sprintf("missing_replayable_redo_at_pos_%d", pos)
				return latchRefusal(waitauthority.UncertaintyHistoryUnproven, reason, reason)
			}
			if matched.InstallationID != currSnap.Meta.InstallationID ||
				matched.HistoryLineage != currSnap.Meta.HistoryLineage ||
				matched.Epoch != currSnap.Meta.Epoch ||
				matched.PrevStateRoot != prevRoot {
				reason := fmt.Sprintf("broken_redo_chain_at_pos_%d", pos)
				return latchRefusal(waitauthority.UncertaintyHistoryUnproven, reason, reason)
			}
			stepSnap, uerr := waitauthority.UnmarshalSnapshot(matched.RedoSnapshotJSON)
			if uerr != nil {
				reason := fmt.Sprintf("corrupt_redo_payload_at_pos_%d", pos)
				return latchRefusal(waitauthority.UncertaintyCorruptRecord, reason, reason)
			}
			if waitauthority.ComputeStateRoot(stepSnap) != matched.NewStateRoot {
				reason := fmt.Sprintf("redo_root_verification_failed_at_pos_%d", pos)
				return latchRefusal(waitauthority.UncertaintyHistoryUnproven, reason, reason)
			}
			if stepSnap.Meta.CommitPos != pos ||
				stepSnap.Meta.InstallationID != currSnap.Meta.InstallationID ||
				stepSnap.Meta.HistoryLineage != currSnap.Meta.HistoryLineage ||
				stepSnap.Meta.Epoch != currSnap.Meta.Epoch {
				reason := fmt.Sprintf("redo_metadata_mismatch_at_pos_%d", pos)
				return latchRefusal(waitauthority.UncertaintyHistoryUnproven, reason, reason)
			}
			prevRoot = matched.NewStateRoot
			replayedSnap = stepSnap
			replayedCommits = append(replayedCommits, *matched)
		}
		if replayedSnap == nil || prevRoot != frontier.FrontierStateRoot {
			return latchRefusal(waitauthority.UncertaintyHistoryUnproven, "final_replayed_root_mismatch",
				"final replayed state root disagrees with witness frontier")
		}
		if replayedEnrolled := waitauthority.EnrolledWitnessID(replayedSnap); replayedEnrolled != "" && replayedEnrolled != wit.ID() {
			return fmt.Errorf("%w: witness_identity_mismatch in replayed history (enrolled %s, opened %s)", ErrReopenRefused, replayedEnrolled, wit.ID())
		}

		targetSnap := replayedSnap.Clone()
		targetSnap.Meta.Barrier = waitauthority.BarrierStopped
		targetSnap.Meta.ContinuityProved = true
		targetSnap.Meta.UncertaintyCode = ""
		targetSnap.Meta.UncertaintyReason = ""
		applyWitnessFloors(&targetSnap.Meta, frontier)

		replayErr := runAsLocalAuthorityRole(ctx, tx, func(sp pgx.Tx) error {
			if err := authCheckReplayTaskRowsExist(ctx, sp, currSnap, replayedCommits); err != nil {
				return err
			}
			return authCommitWorkingState(ctx, sp, instID, currSnap, targetSnap, replayedCommits)
		})
		if replayErr != nil {
			return latchRefusal(waitauthority.UncertaintyHistoryUnproven, "redo_replay_rejected_by_storage",
				fmt.Sprintf("redo_replay_rejected_by_storage: %v", replayErr))
		}
		if err := resetBarrierToFenced(); err != nil {
			return err
		}

		rep.OK = true
		rep.ToCommitPos = targetSnap.Meta.CommitPos
		rep.ReplayedCommits = uint64(len(replayedCommits))
		rep.StorageStateRoot = prevRoot
		rep.FenceTerm = targetSnap.Meta.FenceTerm
		rep.FenceTermFloor = targetSnap.Meta.WitnessFenceTermFloor
		rep.Barrier = targetSnap.Meta.Barrier
		rep.ContinuityProved = targetSnap.Meta.ContinuityProved
		rep.Reason = "replayed_to_witness_frontier"
		return nil
	})
	if err != nil {
		return rep, err
	}
	if !rep.OK {
		return rep, fmt.Errorf("%w: %s", ErrReopenRefused, refuseText)
	}
	return rep, nil
}

// VerifyProvedAuthorityFrontier is a strictly read-only maintenance check
// extending VerifyAuthorityFrontier for stores whose authority was replayed to
// the independent enrolled witness frontier on the maintenance path. It accepts
// either:
//   - an ACTIVE installation verified by VerifyAuthorityFrontier, or
//   - a STOPPED installation with continuity_proved=true, zero uncertainty,
//     recorded witness fence/clock floors, exact state-root integrity, and an
//     independent enrolled witness whose fresh read barrier matches storage's
//     installation, lineage, epoch, commit position, and state root.
//
// It never opens a writer connection, enrolls, replays, or releases.
func VerifyProvedAuthorityFrontier(ctx context.Context, tx pgx.Tx, witnessDir string) (waitauthority.ContinuityResult, error) {
	refuse := func(err error) (waitauthority.ContinuityResult, error) {
		return waitauthority.ContinuityResult{Status: waitauthority.ContinuityUnavailable}, err
	}
	var id, root, pgdata string
	rows, err := tx.Query(ctx, `SELECT installation_id, state_root, current_setting('data_directory') FROM qm_auth.installations LIMIT 2`)
	if err != nil {
		return refuse(err)
	}
	_, err = pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (struct{}, error) {
		return struct{}{}, row.Scan(&id, &root, &pgdata)
	})
	if err != nil {
		return refuse(fmt.Errorf("authority installation unavailable or ambiguous: %w", err))
	}
	snap, err := authLoadSnapshot(ctx, tx, id, false)
	if err != nil {
		return refuse(err)
	}
	computedRoot := waitauthority.ComputeStateRoot(snap)
	if root != computedRoot {
		return refuse(errors.New("stored authority root differs from normalized state"))
	}
	w, err := waitauthority.OpenFileWitnessContext(ctx, waitauthority.FileWitnessOptions{
		Dir:            witnessDir,
		ProtectedPaths: []string{pgdata},
	})
	if err != nil {
		return refuse(err)
	}
	if snap.Meta.Barrier == waitauthority.BarrierStopped && snap.Meta.ContinuityProved {
		return verifyProvedStoppedSnapshot(ctx, snap, computedRoot, w)
	}
	return w.VerifyEnrolledSnapshot(ctx, snap)
}

// VerifyAuthorityFrontierForReopen checks independent authority witness
// continuity on the reopen maintenance transaction and requires exact agreement
// among the database's qm_core.store_identity, qm_auth.installations, the
// independent enrolled witness, and the recorded reopen frontier f.
func VerifyAuthorityFrontierForReopen(ctx context.Context, tx pgx.Tx, witnessDir string, f Frontier) (waitauthority.ContinuityResult, error) {
	if f.AuthorityCommitPos < 0 {
		return waitauthority.ContinuityResult{Status: waitauthority.ContinuityUnavailable}, errors.New("recorded frontier has negative authority commit position")
	}
	cont, err := VerifyProvedAuthorityFrontier(ctx, tx, witnessDir)
	if err != nil {
		return cont, err
	}
	wantPos := uint64(f.AuthorityCommitPos)
	if cont.InstallationID != f.InstallationID ||
		cont.HistoryLineage != f.HistoryLineage ||
		cont.StorageCommitPos != wantPos ||
		cont.WitnessFrontierPos != wantPos ||
		cont.StorageStateRoot == "" ||
		cont.StorageStateRoot != f.AuthorityStateRoot ||
		cont.WitnessFrontierRoot != f.AuthorityStateRoot {
		return cont, errors.New("authority witness disagrees with recorded frontier")
	}
	var storeInstID, storeLineage string
	if err := tx.QueryRow(ctx, `SELECT installation_id, history_lineage FROM qm_core.store_identity WHERE id = 1`).Scan(&storeInstID, &storeLineage); err != nil {
		return cont, fmt.Errorf("read qm_core.store_identity: %w", err)
	}
	if cont.InstallationID != storeInstID || cont.HistoryLineage != storeLineage {
		return cont, errors.New("authority witness disagrees with store_identity")
	}
	return cont, nil
}

func verifyProvedStoppedSnapshot(ctx context.Context, snap *waitauthority.StateSnapshot, computedRoot string, w *waitauthority.FileWitness) (waitauthority.ContinuityResult, error) {
	m := snap.Meta
	enrolledID := waitauthority.EnrolledWitnessID(snap)
	res := waitauthority.ContinuityResult{
		Status:                  waitauthority.ContinuityUnavailable,
		InstallationID:          m.InstallationID,
		HistoryLineage:          m.HistoryLineage,
		Epoch:                   m.Epoch,
		StorageCommitPos:        m.CommitPos,
		StorageStateRoot:        computedRoot,
		StorageFenceTerm:        m.FenceTerm,
		StorageBarrier:          m.Barrier,
		StorageUncertainty:      m.UncertaintyCode,
		StorageContinuityProved: m.ContinuityProved,
		WitnessID:               w.ID(),
		EnrolledWitnessID:       enrolledID,
	}
	if m.Barrier != waitauthority.BarrierStopped || !m.ContinuityProved || m.UncertaintyCode != "" || m.UncertaintyReason != "" {
		res.Status = waitauthority.ContinuityStopped
		return res, errors.New("authority continuity is not cleanly proved in STOPPED barrier")
	}
	if !w.Independence().Qualified() || enrolledID != w.ID() {
		return res, errors.New("independent witness enrollment not verified")
	}
	wf, err := w.ReadBarrier(ctx, m.InstallationID, m.HistoryLineage)
	if err != nil {
		if errors.Is(err, waitauthority.ErrWitnessForeign) {
			res.Status = waitauthority.ContinuityForeign
		}
		return res, err
	}
	now, bounded := (waitauthority.SystemClock{}).Now()
	if !bounded {
		return res, errors.New("unbounded clock")
	}
	now = now.UTC().Truncate(time.Microsecond)
	res.CheckedAt = now
	res.WitnessFrontierPos = wf.FrontierPos
	res.WitnessFrontierRoot = wf.FrontierStateRoot
	res.WitnessFenceTerm = wf.FenceTerm
	res.WitnessCheckpointPos = wf.CheckpointPos
	res.WitnessTimeHighWater = wf.TimeHighWater
	if !wf.QuorumVerified || !wf.NoConcurrentOldWriters {
		return res, errors.New("witness quorum or fencing unverified")
	}
	if wf.InstallationID != m.InstallationID || wf.HistoryLineage != m.HistoryLineage || wf.Epoch != m.Epoch {
		res.Status = waitauthority.ContinuityForeign
		return res, errors.New("witness identity or epoch disagrees with storage")
	}
	if !wf.TimeHighWater.IsZero() && now.Before(wf.TimeHighWater) {
		return res, errors.New("clock rollback below witness high water")
	}
	if m.CommitPos != wf.FrontierPos || computedRoot != wf.FrontierStateRoot {
		res.Status = waitauthority.ContinuityDiverged
		return res, fmt.Errorf("storage commit %d (%s) disagrees with witness frontier %d (%s)", m.CommitPos, computedRoot, wf.FrontierPos, wf.FrontierStateRoot)
	}
	if m.WitnessFenceTermFloor < wf.FenceTerm {
		res.Status = waitauthority.ContinuityStopped
		return res, fmt.Errorf("recorded witness fence floor %d is below witness fence term %d", m.WitnessFenceTermFloor, wf.FenceTerm)
	}
	if !wf.TimeHighWater.IsZero() && m.WitnessTimeHighWaterFloor.Before(wf.TimeHighWater) {
		res.Status = waitauthority.ContinuityStopped
		return res, errors.New("recorded witness time floor is below witness high water")
	}
	res.Status = waitauthority.ContinuityStopped
	res.WitnessRedoReplayable = true
	if wf.PendingConfirmation {
		res.Reason = "barrier_STOPPED; witness comparison unconfirmed: witness_commit_unconfirmed"
	} else {
		res.Reason = "barrier_STOPPED; witness comparison verified"
	}
	return res, nil
}

func readSingleAuthorityInstallation(ctx context.Context, tx pgx.Tx) (instID, stateRoot string, err error) {
	rows, err := tx.Query(ctx, `SELECT installation_id, state_root FROM qm_auth.installations LIMIT 2`)
	if err != nil {
		return "", "", fmt.Errorf("read qm_auth.installations: %w", err)
	}
	type instRow struct {
		id   string
		root string
	}
	row, err := pgx.CollectExactlyOneRow(rows, func(r pgx.CollectableRow) (instRow, error) {
		var out instRow
		return out, r.Scan(&out.id, &out.root)
	})
	if err != nil {
		return "", "", fmt.Errorf("authority installation unavailable or ambiguous: %w", err)
	}
	return row.id, row.root, nil
}

// runAsLocalAuthorityRole runs fn inside a savepoint on the existing admin
// maintenance transaction after SET LOCAL ROLE qm_authority, resetting the role
// before releasing the savepoint. On error the savepoint rolls back every write
// and PostgreSQL automatically reverts SET LOCAL ROLE. No writer connection or
// writer session is ever opened.
func runAsLocalAuthorityRole(ctx context.Context, tx pgx.Tx, fn func(pgx.Tx) error) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	rollback := func() {
		rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sp.Rollback(rbCtx)
	}
	if _, err := sp.Exec(ctx, `SET LOCAL ROLE qm_authority`); err != nil {
		rollback()
		return fmt.Errorf("assume %s inside maintenance transaction: %w", RoleAuthority, err)
	}
	if err := fn(sp); err != nil {
		rollback()
		return err
	}
	if _, err := sp.Exec(ctx, `RESET ROLE`); err != nil {
		rollback()
		return fmt.Errorf("reset maintenance role: %w", err)
	}
	return sp.Commit(ctx)
}

func applyWitnessFloors(m *waitauthority.InstallationMeta, wf waitauthority.WitnessFrontier) {
	if wf.FenceTerm > m.WitnessFenceTermFloor {
		m.WitnessFenceTermFloor = wf.FenceTerm
	}
	if hw := wf.TimeHighWater.UTC().Truncate(time.Microsecond); hw.After(m.WitnessTimeHighWaterFloor) {
		m.WitnessTimeHighWaterFloor = hw
	}
}

// authCheckReplayTaskRowsExist verifies that every task touched by the replayed
// authority interval already exists in qm_core.tasks, so maintenance replay
// never synthesizes missing task rows lost from a logical dump.
func authCheckReplayTaskRowsExist(ctx context.Context, q authQuerier, before *waitauthority.StateSnapshot, commits []waitauthority.WitnessCommitRecord) error {
	checked := map[string]bool{}
	requireTask := func(taskID string) error {
		if taskID == "" || checked[taskID] {
			return nil
		}
		var exists bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM qm_core.tasks WHERE id = $1)`, taskID).Scan(&exists); err != nil {
			return fmt.Errorf("check task %s for replay: %w", taskID, err)
		}
		if !exists {
			return fmt.Errorf("task %s: %w", taskID, store.ErrTaskNotFound)
		}
		checked[taskID] = true
		return nil
	}
	cur := before
	for _, rec := range commits {
		stepSnap, err := waitauthority.UnmarshalSnapshot(rec.RedoSnapshotJSON)
		if err != nil {
			return fmt.Errorf("%w: decode replayed commit %d: %v", store.ErrCorrupt, rec.CommitPos, err)
		}
		changedDirect, err := authDiffKeys("direct_close", cur.DirectCloses, stepSnap.DirectCloses)
		if err != nil {
			return err
		}
		for _, k := range changedDirect {
			if dc := stepSnap.DirectCloses[k]; dc != nil {
				if err := requireTask(dc.TaskID); err != nil {
					return err
				}
			}
		}
		changedBeads, err := authDiffKeys("bead", cur.Beads, stepSnap.Beads)
		if err != nil {
			return err
		}
		for _, id := range changedBeads {
			if err := requireTask(id); err != nil {
				return err
			}
		}
		cur = stepSnap
	}
	return nil
}
