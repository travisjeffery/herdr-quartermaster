package waitauthority

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// SealingTx extends the storage working copy with the actual outcome of
// COMMIT. A prepared witness stays locked and durably pending until Finish.
// Defer Finish(false) before invoking the engine; call Finish(true) ONLY after
// a successful COMMIT reply. A lost process releases flock, not the hold.
type SealingTx struct {
	*MemTx
	finish func(bool) error
}

func NewSealingTx(s *StateSnapshot) *SealingTx { return &SealingTx{MemTx: NewMemTx(s)} }
func (t *SealingTx) Finish(committed bool) error {
	if t.finish == nil {
		return nil
	}
	f := t.finish
	t.finish = nil
	return f(committed)
}

func (e *Engine) appendSealed(ctx context.Context, tx StoreTx, r WitnessCommitRecord) (WitnessAttestation, error) {
	if w, ok := e.witness.(*FileWitness); ok {
		if t, ok := tx.(*SealingTx); ok {
			if t.finish != nil {
				return WitnessAttestation{}, errors.New("duplicate witness seal in transaction")
			}
			att, done, err := w.prepareCommit(ctx, r, r.Operation == "barrier.release")
			t.finish = done
			return att, err
		}
		return WitnessAttestation{}, errors.New("storage does not confirm its file witness after COMMIT")
	}
	return e.witness.AppendCommit(ctx, r)
}

const witnessStatusFile = "authority-witness.status"

type witnessStatus struct {
	ID      string `json:"witness"`
	Pos     uint64 `json:"position"`
	Root    string `json:"root"`
	Pending bool   `json:"pending"`
}
type witnessStatusEnvelope struct {
	State    witnessStatus `json:"state"`
	Checksum string        `json:"checksum"`
}

func (w *FileWitness) saveStatus(s *fileWitnessState, pending bool) error {
	v := witnessStatus{ID: s.genesis.WitnessID, Pos: s.latestPos(), Root: s.latestRoot(), Pending: pending}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data, err := json.Marshal(witnessStatusEnvelope{v, SHA256Digest(raw)})
	if err != nil {
		return err
	}
	return writeFileAtomic(w.dir, witnessStatusFile, witnessStatusFile+".tmp", data)
}

// A pending marker is written BEFORE append and fsync'd independently of the
// SQL database. Its anchor is either the tip (append never completed), or the
// immediate predecessor of the tip (SQL commit outcome is uncertain).
func (w *FileWitness) readStatus(s *fileWitnessState) error {
	path := filepath.Join(w.dir, witnessStatusFile)
	f, err := openNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("witness commit status: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err = checkWitnessFileInfo(path, fi); err != nil {
		return err
	}
	if fi.Size() > 4096 {
		return ErrWitnessCorrupt
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return err
	}
	var env witnessStatusEnvelope
	if json.Unmarshal(data, &env) != nil {
		return ErrWitnessCorrupt
	}
	v := env.State
	raw, err := json.Marshal(v)
	if err != nil || SHA256Digest(raw) != env.Checksum || v.ID != s.genesis.WitnessID {
		return ErrWitnessCorrupt
	}
	tip := v.Pos == s.latestPos() && v.Root == s.latestRoot()
	predecessor := false
	if n := len(s.entries); n > 0 {
		r := s.entries[n-1]
		predecessor = r.CommitPos > 0 && r.CommitPos-1 == v.Pos && r.PrevStateRoot == v.Root
	}
	if !tip && !(v.Pending && predecessor) {
		return fmt.Errorf("%w: status does not match the log", ErrWitnessCorrupt)
	}
	s.pending = v.Pending
	return nil
}
