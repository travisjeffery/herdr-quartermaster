package legacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *DistillStore implements store.DistillStore.
var _ store.DistillStore = (*DistillStore)(nil)

// DistillStore wraps <stateDir>/distill/proposals.json and <stateDir>/run/locks/distill.lock.
type DistillStore struct {
	s *Store
}

func (d *DistillStore) dir() string  { return filepath.Join(d.s.cfg.StateDir, "distill") }
func (d *DistillStore) path() string { return filepath.Join(d.dir(), "proposals.json") }

func (d *DistillStore) Load(ctx context.Context) (store.DistillState, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.DistillState{}, false, err
	}
	b, err := os.ReadFile(d.path())
	if errors.Is(err, fs.ErrNotExist) {
		return store.DistillState{
			Version:   store.DistillSchemaVersion,
			Proposals: []store.DistillProposal{},
		}, false, nil
	}
	if err != nil {
		return store.DistillState{}, false, err
	}
	var st store.DistillState
	if err := json.Unmarshal(b, &st); err != nil {
		return store.DistillState{}, false, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, d.path(), err)
	}
	if st.Version == 0 {
		st.Version = store.DistillSchemaVersion
	}
	if st.Proposals == nil {
		st.Proposals = []store.DistillProposal{}
	}
	return st, true, nil
}

func (d *DistillStore) Save(ctx context.Context, st store.DistillState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.s.checkWritable(); err != nil {
		return err
	}
	if st.Version == 0 {
		st.Version = store.DistillSchemaVersion
	}
	if st.Proposals == nil {
		st.Proposals = []store.DistillProposal{}
	}
	store.SortDistillProposals(st.Proposals)
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(d.path(), append(b, '\n'))
}

func (d *DistillStore) GetProposal(ctx context.Context, id string) (store.DistillProposal, bool, error) {
	st, _, err := d.Load(ctx)
	if err != nil {
		return store.DistillProposal{}, false, err
	}
	for _, p := range st.Proposals {
		if p.ID == id {
			return p, true, nil
		}
	}
	return store.DistillProposal{}, false, nil
}

func (d *DistillStore) UpsertProposal(ctx context.Context, p store.DistillProposal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.s.checkWritable(); err != nil {
		return err
	}
	if strings.TrimSpace(p.ID) == "" {
		if p.Kind == "" || p.NormalizedKey == "" {
			return fmt.Errorf("%w: proposal id or (kind, normalized_key) required", store.ErrInvalidInput)
		}
		p.ID = store.DistillProposalID(p.Kind, p.NormalizedKey)
	}
	return d.WithLock(ctx, func() error {
		st, _, err := d.Load(ctx)
		if err != nil {
			return err
		}
		replaced := false
		for i := range st.Proposals {
			if st.Proposals[i].ID == p.ID || (p.Kind != "" && p.NormalizedKey != "" &&
				st.Proposals[i].Kind == p.Kind && st.Proposals[i].NormalizedKey == p.NormalizedKey) {
				st.Proposals[i] = p
				replaced = true
				break
			}
		}
		if !replaced {
			st.Proposals = append(st.Proposals, p)
		}
		return d.Save(ctx, st)
	})
}

func (d *DistillStore) ListProposals(ctx context.Context, status string) ([]store.DistillProposal, error) {
	st, _, err := d.Load(ctx)
	if err != nil {
		return nil, err
	}
	status = strings.TrimSpace(status)
	out := make([]store.DistillProposal, 0, len(st.Proposals))
	for _, p := range st.Proposals {
		if status == "" || p.Status == status {
			out = append(out, p)
		}
	}
	store.SortDistillProposals(out)
	return out, nil
}

func (d *DistillStore) SetLastScanAt(ctx context.Context, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.s.checkWritable(); err != nil {
		return err
	}
	return d.WithLock(ctx, func() error {
		st, _, err := d.Load(ctx)
		if err != nil {
			return err
		}
		st.LastScanAt = at.UTC()
		return d.Save(ctx, st)
	})
}

func (d *DistillStore) WithLock(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.s.checkWritable(); err != nil {
		return err
	}
	locksDir := filepath.Join(d.s.runDir(), "locks")
	return withFlock(locksDir, filepath.Join(locksDir, "distill.lock"), fn)
}
