package waitauthority

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// WitnessCommitRecord is one synchronously committed record written to the
// rollback-independent witness log as part of ApplyWait's commit protocol.
type WitnessCommitRecord struct {
	InstallationID   string    `json:"installation_id"`
	HistoryLineage   string    `json:"history_lineage"`
	Epoch            uint64    `json:"epoch"`
	FenceTerm        uint64    `json:"fence_term"`
	CommitPos        uint64    `json:"commit_pos"`
	PrevStateRoot    string    `json:"prev_state_root"`
	NewStateRoot     string    `json:"new_state_root"`
	CommittedAt      time.Time `json:"committed_at"`
	Operation        string    `json:"operation"`
	RedoSnapshotJSON []byte    `json:"redo_snapshot_json"`
}

// WitnessAttestation confirms synchronous quorum durability of one commit.
type WitnessAttestation struct {
	CommitPos      uint64    `json:"commit_pos"`
	StateRoot      string    `json:"state_root"`
	Epoch          uint64    `json:"epoch"`
	FenceTerm      uint64    `json:"fence_term"`
	QuorumVerified bool      `json:"quorum_verified"`
	CommittedAt    time.Time `json:"committed_at"`
}

// WitnessFrontier is a fresh independent quorum read-barrier proof attesting
// the latest durable committed frontier F and replayable redo suffix.
type WitnessFrontier struct {
	InstallationID         string                `json:"installation_id"`
	HistoryLineage         string                `json:"history_lineage"`
	Epoch                  uint64                `json:"epoch"`
	FenceTerm              uint64                `json:"fence_term"`
	FrontierPos            uint64                `json:"frontier_pos"`
	FrontierStateRoot      string                `json:"frontier_state_root"`
	CheckpointPos          uint64                `json:"checkpoint_pos"`
	CheckpointRoot         string                `json:"checkpoint_root"`
	CheckpointSnapshotJSON []byte                `json:"checkpoint_snapshot_json,omitempty"`
	RedoEntries            []WitnessCommitRecord `json:"redo_entries,omitempty"`
	TimeHighWater          time.Time             `json:"time_high_water"`
	QuorumVerified         bool                  `json:"quorum_verified"`
	NoConcurrentOldWriters bool                  `json:"no_concurrent_old_writers"`
	PendingConfirmation    bool                  `json:"pending_confirmation,omitempty"`
}

// Witness is the rollback-independent commit log and read-barrier custodian.
// It cannot choose an option, issue an approval, append a human RAN: result,
// synthesize missing rows, or independently release an effect.
type Witness interface {
	AppendCommit(ctx context.Context, rec WitnessCommitRecord) (WitnessAttestation, error)
	ReadBarrier(ctx context.Context, installationID, historyLineage string) (WitnessFrontier, error)
}

// WitnessFaults enables deterministic H2/S1 and H2/S2 fault injection in tests.
type WitnessFaults struct {
	FailAppend                 bool
	LoseQuorum                 bool
	OmitRedoAfterPos           *uint64 // digest-only without replayable redo suffix
	ReturnStaleFrontierPos     *uint64
	CorruptFrontierRoot        string
	OverrideEpoch              *uint64
	ConcurrentOldWriterPresent bool
}

// InMemoryWitness is a thread-safe rollback-independent witness implementation
// supporting certified checkpoints, redo replay, and deterministic fault injection.
type InMemoryWitness struct {
	mu             sync.Mutex
	installationID string
	historyLineage string
	epoch          uint64
	fenceTerm      uint64
	checkpointPos  uint64
	checkpointRoot string
	checkpointJSON []byte
	entries        []WitnessCommitRecord
	timeHighWater  time.Time
	faults         WitnessFaults
}

// NewInMemoryWitness initializes an independent witness anchored at genesis or
// a known-good certified checkpoint snapshot.
func NewInMemoryWitness(snap *StateSnapshot) (*InMemoryWitness, error) {
	if snap == nil {
		return nil, errors.New("witness requires non-nil initial snapshot")
	}
	raw, err := MarshalSnapshotDeterministic(snap)
	if err != nil {
		return nil, err
	}
	root := SHA256Digest(raw)
	return &InMemoryWitness{
		installationID: snap.Meta.InstallationID,
		historyLineage: snap.Meta.HistoryLineage,
		epoch:          snap.Meta.Epoch,
		fenceTerm:      snap.Meta.FenceTerm,
		checkpointPos:  snap.Meta.CommitPos,
		checkpointRoot: root,
		checkpointJSON: raw,
		timeHighWater:  snap.Meta.LastTimeHighWater,
	}, nil
}

// SetFaults updates the active fault-injection settings atomically.
func (w *InMemoryWitness) SetFaults(f WitnessFaults) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.faults = f
}

// AdvanceFenceTerm updates the witness's active monotone fence term when a new
// fenced storage owner opens under a higher term.
func (w *InMemoryWitness) AdvanceFenceTerm(term uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if term < w.fenceTerm {
		return fmt.Errorf("witness fence term regression: %d < %d", term, w.fenceTerm)
	}
	w.fenceTerm = term
	return nil
}

// AppendCommit synchronously appends one commit record under the witness's
// monotone fence term and commit position ordering.
func (w *InMemoryWitness) AppendCommit(_ context.Context, rec WitnessCommitRecord) (WitnessAttestation, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.faults.FailAppend || w.faults.LoseQuorum {
		return WitnessAttestation{}, errors.New("witness quorum unavailable for synchronous commit")
	}
	if rec.InstallationID != w.installationID || rec.HistoryLineage != w.historyLineage {
		return WitnessAttestation{}, errors.New("witness installation/lineage mismatch")
	}
	if rec.Epoch != w.epoch {
		return WitnessAttestation{}, fmt.Errorf("witness epoch mismatch: got %d, want %d", rec.Epoch, w.epoch)
	}
	if rec.FenceTerm < w.fenceTerm {
		return WitnessAttestation{}, fmt.Errorf("stale fence term %d < witness term %d", rec.FenceTerm, w.fenceTerm)
	}
	expectedPos := w.latestPosLocked() + 1
	if rec.CommitPos != expectedPos {
		return WitnessAttestation{}, fmt.Errorf("non-contiguous commit_pos %d, want %d", rec.CommitPos, expectedPos)
	}
	expectedPrev := w.latestRootLocked()
	if rec.PrevStateRoot != expectedPrev {
		return WitnessAttestation{}, fmt.Errorf("prev_state_root mismatch: got %s, want %s", rec.PrevStateRoot, expectedPrev)
	}
	if len(rec.RedoSnapshotJSON) == 0 {
		return WitnessAttestation{}, errors.New("witness commit requires replayable redo payload")
	}
	if !w.timeHighWater.IsZero() && rec.CommittedAt.Before(w.timeHighWater) {
		return WitnessAttestation{}, fmt.Errorf("clock rollback detected: %s < high-water %s", rec.CommittedAt.Format(time.RFC3339), w.timeHighWater.Format(time.RFC3339))
	}

	cp := rec
	cp.RedoSnapshotJSON = append([]byte(nil), rec.RedoSnapshotJSON...)
	w.entries = append(w.entries, cp)
	if rec.FenceTerm > w.fenceTerm {
		w.fenceTerm = rec.FenceTerm
	}
	if rec.CommittedAt.After(w.timeHighWater) {
		w.timeHighWater = rec.CommittedAt
	}
	return WitnessAttestation{
		CommitPos:      rec.CommitPos,
		StateRoot:      rec.NewStateRoot,
		Epoch:          rec.Epoch,
		FenceTerm:      rec.FenceTerm,
		QuorumVerified: true,
		CommittedAt:    rec.CommittedAt,
	}, nil
}

// ReadBarrier returns a fresh quorum read-barrier proof of frontier F.
func (w *InMemoryWitness) ReadBarrier(_ context.Context, installationID, historyLineage string) (WitnessFrontier, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.faults.LoseQuorum {
		return WitnessFrontier{}, errors.New("witness quorum unavailable")
	}
	if installationID != w.installationID || historyLineage != w.historyLineage {
		return WitnessFrontier{}, errors.New("witness installation/lineage mismatch")
	}

	epoch := w.epoch
	if w.faults.OverrideEpoch != nil {
		epoch = *w.faults.OverrideEpoch
	}

	frontierPos := w.latestPosLocked()
	frontierRoot := w.latestRootLocked()

	entries := make([]WitnessCommitRecord, 0, len(w.entries))
	for _, e := range w.entries {
		if w.faults.ReturnStaleFrontierPos != nil && e.CommitPos > *w.faults.ReturnStaleFrontierPos {
			continue
		}
		cp := e
		if w.faults.OmitRedoAfterPos != nil && e.CommitPos > *w.faults.OmitRedoAfterPos {
			cp.RedoSnapshotJSON = nil
		} else {
			cp.RedoSnapshotJSON = append([]byte(nil), e.RedoSnapshotJSON...)
		}
		entries = append(entries, cp)
	}

	if w.faults.ReturnStaleFrontierPos != nil {
		target := *w.faults.ReturnStaleFrontierPos
		if target <= w.checkpointPos {
			frontierPos = w.checkpointPos
			frontierRoot = w.checkpointRoot
		} else {
			for _, e := range entries {
				if e.CommitPos == target {
					frontierPos = e.CommitPos
					frontierRoot = e.NewStateRoot
					break
				}
			}
		}
	}
	if w.faults.CorruptFrontierRoot != "" {
		frontierRoot = w.faults.CorruptFrontierRoot
	}

	return WitnessFrontier{
		InstallationID:         w.installationID,
		HistoryLineage:         w.historyLineage,
		Epoch:                  epoch,
		FenceTerm:              w.fenceTerm,
		FrontierPos:            frontierPos,
		FrontierStateRoot:      frontierRoot,
		CheckpointPos:          w.checkpointPos,
		CheckpointRoot:         w.checkpointRoot,
		CheckpointSnapshotJSON: append([]byte(nil), w.checkpointJSON...),
		RedoEntries:            entries,
		TimeHighWater:          w.timeHighWater,
		QuorumVerified:         !w.faults.LoseQuorum && w.faults.ReturnStaleFrontierPos == nil,
		NoConcurrentOldWriters: !w.faults.ConcurrentOldWriterPresent,
	}, nil
}

func (w *InMemoryWitness) latestPosLocked() uint64 {
	if len(w.entries) == 0 {
		return w.checkpointPos
	}
	return w.entries[len(w.entries)-1].CommitPos
}

func (w *InMemoryWitness) latestRootLocked() string {
	if len(w.entries) == 0 {
		return w.checkpointRoot
	}
	return w.entries[len(w.entries)-1].NewStateRoot
}

// ComputeStateRoot computes a deterministic full-state SHA-256 root covering
// every protected entity in snap (materialized rows and indexes).
func ComputeStateRoot(snap *StateSnapshot) string {
	raw, err := MarshalSnapshotDeterministic(snap)
	if err != nil {
		return ""
	}
	return SHA256Digest(raw)
}

// MarshalSnapshotDeterministic serializes snap deterministically across all maps
// and slices so state roots and store_after == store_before comparisons are
// exact and order-independent.
func MarshalSnapshotDeterministic(snap *StateSnapshot) ([]byte, error) {
	if snap == nil {
		return nil, errors.New("nil snapshot")
	}
	// Strip transient barrier/observation fields? No — Meta including CommitPos,
	// FenceTerm, Epoch, InstallationID, HistoryLineage is protected. Barrier and
	// ContinuityProved are recovery-control state outside committed history root
	// so restoring snapshot 41 -> replaying to 43 produces the exact committed root
	// at 43 regardless of being in STOPPED recovery mode!
	norm := snap.Clone()
	norm.Meta.Barrier = ""
	norm.Meta.UncertaintyCode = ""
	norm.Meta.UncertaintyReason = ""
	norm.Meta.ContinuityProved = false
	norm.Meta.WitnessFenceTermFloor = 0
	norm.Meta.WitnessTimeHighWaterFloor = time.Time{}

	// Sort slice fields deterministically inside records where order is set-valued.
	for _, b := range norm.Beads {
		slices.Sort(b.NotedPRs)
	}
	// Go's encoding/json sorts map keys deterministically; structs serialize in
	// fixed field order. We use SetEscapeHTML(false) for deterministic UTF-8.
	return marshalNoEscape(norm)
}

// UnmarshalSnapshot reconstructs a StateSnapshot from serialized redo JSON.
func UnmarshalSnapshot(raw []byte) (*StateSnapshot, error) {
	var snap StateSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, err
	}
	snap.ensureMaps()
	return &snap, nil
}
