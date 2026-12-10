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

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *VerifyStore implements store.VerifyStore.
var _ store.VerifyStore = (*VerifyStore)(nil)

// VerifyStore wraps <stateDir>/verify-state.json (falling back to reading
// embedded verified/verify_repos from legacy state.json when verify-state.json
// does not yet exist).
type VerifyStore struct {
	s *Store
}

func (v *VerifyStore) path() string      { return filepath.Join(v.s.cfg.StateDir, "verify-state.json") }
func (v *VerifyStore) lockPath() string  { return filepath.Join(v.s.cfg.StateDir, "verify-state.lock") }
func (v *VerifyStore) statePath() string { return filepath.Join(v.s.cfg.StateDir, "state.json") }

func (v *VerifyStore) Load(ctx context.Context) (store.VerifyState, error) {
	if err := ctx.Err(); err != nil {
		return store.VerifyState{}, err
	}
	out := store.VerifyState{
		Verified:    map[string]store.VerifyMark{},
		VerifyRepos: map[string]store.VerifyRepo{},
	}
	b, err := os.ReadFile(v.path())
	if errors.Is(err, fs.ErrNotExist) {
		// Legacy compatibility: read embedded verify maps from state.json if present.
		if sb, serr := os.ReadFile(v.statePath()); serr == nil {
			var legacyState store.VerifyState
			if json.Unmarshal(sb, &legacyState) == nil {
				if legacyState.Verified != nil {
					out.Verified = legacyState.Verified
				}
				if legacyState.VerifyRepos != nil {
					out.VerifyRepos = legacyState.VerifyRepos
				}
			}
		}
		return out, nil
	}
	if err != nil {
		return store.VerifyState{}, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return store.VerifyState{}, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, v.path(), err)
	}
	if out.Verified == nil {
		out.Verified = map[string]store.VerifyMark{}
	}
	if out.VerifyRepos == nil {
		out.VerifyRepos = map[string]store.VerifyRepo{}
	}
	return out, nil
}

func (v *VerifyStore) Save(ctx context.Context, st store.VerifyState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := v.s.checkWritable(); err != nil {
		return err
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeAtomic(v.path(), b)
}

func (v *VerifyStore) GetMark(ctx context.Context, taskID string) (store.VerifyMark, bool, error) {
	st, err := v.Load(ctx)
	if err != nil {
		return store.VerifyMark{}, false, err
	}
	m, ok := st.Verified[taskID]
	return m, ok, nil
}

func (v *VerifyStore) PutMark(ctx context.Context, taskID string, mark store.VerifyMark) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := v.s.checkWritable(); err != nil {
		return err
	}
	if strings.TrimSpace(taskID) == "" {
		return fmt.Errorf("%w: task id is required", store.ErrInvalidInput)
	}
	return withFlock(v.s.cfg.StateDir, v.lockPath(), func() error {
		st, err := v.Load(ctx)
		if err != nil {
			return err
		}
		st.Verified[taskID] = mark
		return v.Save(ctx, st)
	})
}

func (v *VerifyStore) DeleteMark(ctx context.Context, taskID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := v.s.checkWritable(); err != nil {
		return err
	}
	return withFlock(v.s.cfg.StateDir, v.lockPath(), func() error {
		st, err := v.Load(ctx)
		if err != nil {
			return err
		}
		if _, ok := st.Verified[taskID]; !ok {
			return nil
		}
		delete(st.Verified, taskID)
		return v.Save(ctx, st)
	})
}

func (v *VerifyStore) GetRepo(ctx context.Context, repoSlug string) (store.VerifyRepo, bool, error) {
	st, err := v.Load(ctx)
	if err != nil {
		return store.VerifyRepo{}, false, err
	}
	r, ok := st.VerifyRepos[repoSlug]
	return r, ok, nil
}

func (v *VerifyStore) PutRepo(ctx context.Context, repoSlug string, repo store.VerifyRepo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := v.s.checkWritable(); err != nil {
		return err
	}
	if strings.TrimSpace(repoSlug) == "" {
		return fmt.Errorf("%w: repo slug is required", store.ErrInvalidInput)
	}
	return withFlock(v.s.cfg.StateDir, v.lockPath(), func() error {
		st, err := v.Load(ctx)
		if err != nil {
			return err
		}
		st.VerifyRepos[repoSlug] = repo
		return v.Save(ctx, st)
	})
}
