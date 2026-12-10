package legacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *ReviewStore implements store.ReviewStore.
var _ store.ReviewStore = (*ReviewStore)(nil)

// ReviewStore wraps <stateDir>/review-loops/<taskID>.json and non-blocking
// per-task flock locks at <stateDir>/run/locks/review-<taskID>.lock.
type ReviewStore struct {
	s *Store
}

func (r *ReviewStore) dir() string { return filepath.Join(r.s.cfg.StateDir, "review-loops") }

func (r *ReviewStore) path(taskID string) (string, error) {
	if !store.ValidTaskID(taskID) {
		return "", fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, taskID)
	}
	return filepath.Join(r.dir(), taskID+".json"), nil
}

func (r *ReviewStore) Get(ctx context.Context, taskID string) (store.ReviewLoopState, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.ReviewLoopState{}, false, err
	}
	p, err := r.path(taskID)
	if err != nil {
		return store.ReviewLoopState{}, false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return store.ReviewLoopState{}, false, nil
	}
	if err != nil {
		return store.ReviewLoopState{}, false, err
	}
	var st store.ReviewLoopState
	if err := json.Unmarshal(b, &st); err != nil {
		return store.ReviewLoopState{}, false, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, p, err)
	}
	if st.Version == 0 {
		st.Version = store.ReviewLoopSchemaVersion
	}
	if st.MaxRounds < 0 {
		st.MaxRounds = store.DefaultReviewMaxRounds
	}
	return st, true, nil
}

func (r *ReviewStore) Save(ctx context.Context, st store.ReviewLoopState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.s.checkWritable(); err != nil {
		return err
	}
	p, err := r.path(st.Bead)
	if err != nil {
		return err
	}
	if st.Version == 0 {
		st.Version = store.ReviewLoopSchemaVersion
	}
	if st.MaxRounds < 0 {
		st.MaxRounds = store.DefaultReviewMaxRounds
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(p, append(b, '\n'))
}

func (r *ReviewStore) List(ctx context.Context) ([]store.ReviewLoopState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(r.dir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.ReviewLoopState
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(ent.Name(), ".json")
		st, ok, err := r.Get(ctx, id)
		if err == nil && ok {
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bead < out[j].Bead })
	return out, nil
}

func (r *ReviewStore) Delete(ctx context.Context, taskID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.s.checkWritable(); err != nil {
		return err
	}
	p, err := r.path(taskID)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (r *ReviewStore) WithLock(ctx context.Context, taskID string, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.s.checkWritable(); err != nil {
		return err
	}
	if !store.ValidTaskID(taskID) {
		return fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, taskID)
	}
	locksDir := filepath.Join(r.s.runDir(), "locks")
	lockPath := filepath.Join(locksDir, "review-"+taskID+".lock")
	return withFlockNB(locksDir, lockPath, fmt.Sprintf("review loop for %s is already updating", taskID), fn)
}
