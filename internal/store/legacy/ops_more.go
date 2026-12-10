package legacy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

var layer2HashRE = regexp.MustCompile(`^[0-9a-f]{8}$`)

// ---------------------------------------------------------------------------
// WatchOps (watches/watches.json, watches/watches.lock)

type watchFile struct {
	Version int           `json:"version"`
	Watches []store.Watch `json:"watches"`
}

func (o *OpsStore) watchesDir() string      { return filepath.Join(o.s.cfg.StateDir, "watches") }
func (o *OpsStore) watchesPath() string     { return filepath.Join(o.watchesDir(), "watches.json") }
func (o *OpsStore) watchesLockPath() string { return filepath.Join(o.watchesDir(), "watches.lock") }

func (o *OpsStore) LoadWatches(ctx context.Context) ([]store.Watch, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(o.watchesPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var wf watchFile
	if err := json.Unmarshal(b, &wf); err != nil {
		return nil, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, o.watchesPath(), err)
	}
	return wf.Watches, nil
}

func (o *OpsStore) SaveWatches(ctx context.Context, watches []store.Watch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if watches == nil {
		watches = []store.Watch{}
	}
	b, err := json.MarshalIndent(watchFile{Version: 1, Watches: watches}, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(o.watchesPath(), append(b, '\n'))
}

func (o *OpsStore) WithWatchesLock(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	return withFlock(o.watchesDir(), o.watchesLockPath(), fn)
}

// ---------------------------------------------------------------------------
// TimerOps (timers/<id>.json, timers/lock)

func (o *OpsStore) timersDir() string      { return filepath.Join(o.s.cfg.StateDir, "timers") }
func (o *OpsStore) timersLockPath() string { return filepath.Join(o.timersDir(), "lock") }

func (o *OpsStore) timerPath(id string) (string, error) {
	if err := safePathSegment(id); err != nil {
		return "", err
	}
	return filepath.Join(o.timersDir(), id+".json"), nil
}

func (o *OpsStore) GetTimer(ctx context.Context, id string) (store.Timer, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.Timer{}, false, err
	}
	p, err := o.timerPath(id)
	if err != nil {
		return store.Timer{}, false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return store.Timer{}, false, nil
	}
	if err != nil {
		return store.Timer{}, false, err
	}
	var t store.Timer
	if err := json.Unmarshal(b, &t); err != nil {
		return store.Timer{}, false, fmt.Errorf("%w: timer %s: %v", store.ErrCorrupt, id, err)
	}
	return t, true, nil
}

func (o *OpsStore) SaveTimer(ctx context.Context, t store.Timer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	p, err := o.timerPath(t.ID)
	if err != nil {
		return err
	}
	if t.V == 0 {
		t.V = 1
	}
	b, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(p, append(b, '\n'))
}

func (o *OpsStore) ListTimers(ctx context.Context) ([]store.Timer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(o.timersDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.Timer
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(ent.Name(), ".json")
		if t, ok, err := o.GetTimer(ctx, id); err == nil && ok {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].DueAt.Equal(out[j].DueAt) {
			return out[i].DueAt.Before(out[j].DueAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (o *OpsStore) DeleteTimer(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	p, err := o.timerPath(id)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (o *OpsStore) WithTimersLock(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	return withFlock(o.timersDir(), o.timersLockPath(), fn)
}

// ---------------------------------------------------------------------------
// ScheduleOps (schedules.json, schedules.lock)

func (o *OpsStore) schedulePath() string { return filepath.Join(o.s.cfg.StateDir, "schedules.json") }
func (o *OpsStore) scheduleLockPath() string {
	return filepath.Join(o.s.cfg.StateDir, "schedules.lock")
}

func (o *OpsStore) LoadScheduleState(ctx context.Context) (store.ScheduleState, error) {
	if err := ctx.Err(); err != nil {
		return store.ScheduleState{}, err
	}
	st := store.ScheduleState{Version: 1, Schedules: map[string]store.ScheduleStateEntry{}}
	b, err := os.ReadFile(o.schedulePath())
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return store.ScheduleState{}, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return store.ScheduleState{}, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, o.schedulePath(), err)
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Schedules == nil {
		st.Schedules = map[string]store.ScheduleStateEntry{}
	}
	return st, nil
}

func (o *OpsStore) SaveScheduleState(ctx context.Context, st store.ScheduleState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Schedules == nil {
		st.Schedules = map[string]store.ScheduleStateEntry{}
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(o.schedulePath(), append(b, '\n'))
}

func (o *OpsStore) WithScheduleLock(ctx context.Context, fn func(*store.ScheduleState) (bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	return withFlock(o.s.cfg.StateDir, o.scheduleLockPath(), func() error {
		st, err := o.LoadScheduleState(ctx)
		if err != nil {
			return err
		}
		dirty, err := fn(&st)
		if dirty {
			if serr := o.SaveScheduleState(ctx, st); serr != nil {
				return errors.Join(err, serr)
			}
		}
		return err
	})
}

// ---------------------------------------------------------------------------
// SnoozeOps (snooze.json, snooze.lock)

func (o *OpsStore) snoozePath() string     { return filepath.Join(o.s.cfg.StateDir, "snooze.json") }
func (o *OpsStore) snoozeLockPath() string { return filepath.Join(o.s.cfg.StateDir, "snooze.lock") }

func (o *OpsStore) LoadSnoozeState(ctx context.Context) (store.SnoozeState, error) {
	if err := ctx.Err(); err != nil {
		return store.SnoozeState{}, err
	}
	st := store.SnoozeState{Version: 1, Beads: map[string]store.SnoozeEntry{}}
	b, err := os.ReadFile(o.snoozePath())
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return store.SnoozeState{}, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return store.SnoozeState{Version: 1, Beads: map[string]store.SnoozeEntry{}}, nil
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Beads == nil {
		st.Beads = map[string]store.SnoozeEntry{}
	}
	return st, nil
}

func (o *OpsStore) SaveSnoozeState(ctx context.Context, st store.SnoozeState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Beads == nil {
		st.Beads = map[string]store.SnoozeEntry{}
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(o.snoozePath(), append(b, '\n'))
}

func (o *OpsStore) MutateSnoozeState(ctx context.Context, now time.Time, fn func(*store.SnoozeState) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if now.IsZero() {
		now = o.s.now()
	}
	return withFlock(o.s.cfg.StateDir, o.snoozeLockPath(), func() error {
		st, err := o.LoadSnoozeState(ctx)
		if err != nil {
			return err
		}
		for id, e := range st.Beads {
			if !now.Before(e.Until) {
				delete(st.Beads, id)
			}
		}
		if err := fn(&st); err != nil {
			return err
		}
		return o.SaveSnoozeState(ctx, st)
	})
}

// ---------------------------------------------------------------------------
// SourceHealthOps (source-health.json, source-health.lock)

func (o *OpsStore) sourceHealthPath() string {
	return filepath.Join(o.s.cfg.StateDir, "source-health.json")
}
func (o *OpsStore) sourceHealthLockPath() string {
	return filepath.Join(o.s.cfg.StateDir, "source-health.lock")
}

func (o *OpsStore) LoadSourceHealth(ctx context.Context) (store.SourceHealthState, error) {
	if err := ctx.Err(); err != nil {
		return store.SourceHealthState{}, err
	}
	st := store.SourceHealthState{Version: 1, Sources: map[string]store.SourceHealth{}}
	b, err := os.ReadFile(o.sourceHealthPath())
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return store.SourceHealthState{}, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return store.SourceHealthState{}, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, o.sourceHealthPath(), err)
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Sources == nil {
		st.Sources = map[string]store.SourceHealth{}
	}
	return st, nil
}

func (o *OpsStore) SaveSourceHealth(ctx context.Context, st store.SourceHealthState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Sources == nil {
		st.Sources = map[string]store.SourceHealth{}
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(o.sourceHealthPath(), append(b, '\n'))
}

func (o *OpsStore) UpdateSourceHealth(ctx context.Context, fn func(*store.SourceHealthState) (bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	return withFlock(o.s.cfg.StateDir, o.sourceHealthLockPath(), func() error {
		st, err := o.LoadSourceHealth(ctx)
		if err != nil {
			return err
		}
		dirty, err := fn(&st)
		if err != nil {
			return err
		}
		if dirty {
			return o.SaveSourceHealth(ctx, st)
		}
		return nil
	})
}

// ---------------------------------------------------------------------------
// PlanOps (plans/<digest>/plan.json, plans/<digest>/events.jsonl)

func (o *OpsStore) plansDir() string { return filepath.Join(o.s.cfg.StateDir, "plans") }

func (o *OpsStore) planDir(digest string) (string, error) {
	if err := safePathSegment(digest); err != nil {
		return "", err
	}
	return filepath.Join(o.plansDir(), digest), nil
}

func (o *OpsStore) SavePlan(ctx context.Context, digest string, plan store.ExecutionPlan) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.planDir(digest)
	if err != nil {
		return err
	}
	wantDigest, err := plan.Digest()
	if err != nil {
		return err
	}
	if wantDigest != digest {
		return fmt.Errorf("%w: plan digest mismatch (got %s, want %s)", store.ErrInvalidInput, digest, wantDigest)
	}
	p := filepath.Join(dir, "plan.json")
	if _, err := os.Stat(p); err == nil {
		// Plans are content-addressed and immutable once stored.
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	b, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(p, append(b, '\n'))
}

func (o *OpsStore) GetPlan(ctx context.Context, digest string) (store.ExecutionPlan, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.ExecutionPlan{}, false, err
	}
	dir, err := o.planDir(digest)
	if err != nil {
		return store.ExecutionPlan{}, false, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "plan.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return store.ExecutionPlan{}, false, nil
	}
	if err != nil {
		return store.ExecutionPlan{}, false, err
	}
	var p store.ExecutionPlan
	if err := json.Unmarshal(b, &p); err != nil {
		return store.ExecutionPlan{}, false, fmt.Errorf("%w: plan %s: %v", store.ErrCorrupt, digest, err)
	}
	if d, err := p.Digest(); err != nil || d != digest {
		return store.ExecutionPlan{}, false, fmt.Errorf("%w: plan %s digest mismatch", store.ErrCorrupt, digest)
	}
	return p, true, nil
}

func (o *OpsStore) ListPlanDigests(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(o.plansDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ent := range entries {
		if ent.IsDir() && !strings.HasPrefix(ent.Name(), ".") {
			out = append(out, ent.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

func (o *OpsStore) AppendPlanEvent(ctx context.Context, digest string, ev store.PlanEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.planDir(digest)
	if err != nil {
		return err
	}
	if ev.At.IsZero() {
		ev.At = o.s.now()
	}
	ev.At = ev.At.UTC()
	return appendPrivateJSONL(filepath.Join(dir, "events.jsonl"), ev)
}

func (o *OpsStore) ListPlanEvents(ctx context.Context, digest string) ([]store.PlanEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := o.planDir(digest)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.PlanEvent
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var ev store.PlanEvent
		if json.Unmarshal(trimmed, &ev) == nil && ev.Kind != "" {
			out = append(out, ev)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// WorkflowOps (workflows/<id>/spec.json, workflows/<id>/events.jsonl)

func (o *OpsStore) workflowsDir() string { return filepath.Join(o.s.cfg.StateDir, "workflows") }

func (o *OpsStore) workflowDir(id string) (string, error) {
	if !store.ValidTaskID(id) {
		return "", fmt.Errorf("%w: invalid workflow id %q", store.ErrInvalidInput, id)
	}
	return filepath.Join(o.workflowsDir(), id), nil
}

func (o *OpsStore) SaveWorkflow(ctx context.Context, spec store.WorkflowSpec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.workflowDir(spec.ID)
	if err != nil {
		return err
	}
	if spec.Version == 0 {
		spec.Version = 1
	}
	wantDigest, err := spec.ComputeDigest()
	if err != nil {
		return err
	}
	if spec.Digest == "" {
		spec.Digest = wantDigest
	} else if spec.Digest != wantDigest {
		return fmt.Errorf("%w: workflow %s digest mismatch", store.ErrInvalidInput, spec.ID)
	}
	p := filepath.Join(dir, "spec.json")
	if _, err := os.Stat(p); err == nil {
		return fmt.Errorf("%w: workflow %s already exists", store.ErrAlreadyExists, spec.ID)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	b, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(p, append(b, '\n'))
}

func (o *OpsStore) GetWorkflow(ctx context.Context, id string) (store.WorkflowSpec, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.WorkflowSpec{}, false, err
	}
	dir, err := o.workflowDir(id)
	if err != nil {
		return store.WorkflowSpec{}, false, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "spec.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return store.WorkflowSpec{}, false, nil
	}
	if err != nil {
		return store.WorkflowSpec{}, false, err
	}
	var spec store.WorkflowSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		return store.WorkflowSpec{}, false, fmt.Errorf("%w: workflow %s: %v", store.ErrCorrupt, id, err)
	}
	if spec.ID != id {
		return store.WorkflowSpec{}, false, fmt.Errorf("%w: workflow %s id mismatch (%s)", store.ErrCorrupt, id, spec.ID)
	}
	if wantDigest, err := spec.ComputeDigest(); err != nil || wantDigest != spec.Digest {
		return store.WorkflowSpec{}, false, fmt.Errorf("%w: workflow %s digest mismatch", store.ErrCorrupt, id)
	}
	return spec, true, nil
}

func (o *OpsStore) ListWorkflows(ctx context.Context) ([]store.WorkflowSpec, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(o.workflowsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.WorkflowSpec
	for _, ent := range entries {
		if !ent.IsDir() || !store.ValidTaskID(ent.Name()) {
			continue
		}
		if w, ok, err := o.GetWorkflow(ctx, ent.Name()); err == nil && ok {
			out = append(out, w)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (o *OpsStore) AppendWorkflowEvent(ctx context.Context, id string, ev store.WorkflowEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.workflowDir(id)
	if err != nil {
		return err
	}
	if ev.At.IsZero() {
		ev.At = o.s.now()
	}
	ev.At = ev.At.UTC()
	return appendPrivateJSONL(filepath.Join(dir, "events.jsonl"), ev)
}

func (o *OpsStore) ListWorkflowEvents(ctx context.Context, id string) ([]store.WorkflowEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := o.workflowDir(id)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, "events.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []store.WorkflowEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev store.WorkflowEvent
		if json.Unmarshal(line, &ev) == nil && ev.Kind != "" {
			out = append(out, ev)
		}
	}
	return out, sc.Err()
}

// ---------------------------------------------------------------------------
// CouncilOps (councils/<id>/state.json)

func (o *OpsStore) councilsDir() string { return filepath.Join(o.s.cfg.StateDir, "councils") }

func (o *OpsStore) councilPath(id string) (string, error) {
	if !store.ValidTaskID(id) {
		return "", fmt.Errorf("%w: invalid council task id %q", store.ErrInvalidInput, id)
	}
	return filepath.Join(o.councilsDir(), id, "state.json"), nil
}

func (o *OpsStore) SaveCouncil(ctx context.Context, st store.CouncilState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	p, err := o.councilPath(st.Bead)
	if err != nil {
		return err
	}
	if st.Version == 0 {
		st.Version = 1
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(p, append(b, '\n'))
}

func (o *OpsStore) GetCouncil(ctx context.Context, id string) (store.CouncilState, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.CouncilState{}, false, err
	}
	p, err := o.councilPath(id)
	if err != nil {
		return store.CouncilState{}, false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return store.CouncilState{}, false, nil
	}
	if err != nil {
		return store.CouncilState{}, false, err
	}
	var st store.CouncilState
	if err := json.Unmarshal(b, &st); err != nil {
		return store.CouncilState{}, false, fmt.Errorf("%w: council %s: %v", store.ErrCorrupt, id, err)
	}
	return st, true, nil
}

func (o *OpsStore) ListCouncils(ctx context.Context) ([]store.CouncilState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(o.councilsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.CouncilState
	for _, ent := range entries {
		if !ent.IsDir() || !store.ValidTaskID(ent.Name()) {
			continue
		}
		if c, ok, err := o.GetCouncil(ctx, ent.Name()); err == nil && ok {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bead < out[j].Bead })
	return out, nil
}

// ---------------------------------------------------------------------------
// TapNonceOps (tap/used.json, tap/lease — NEVER reads or touches tap/secret)

func (o *OpsStore) tapDir() string      { return filepath.Join(o.s.cfg.StateDir, "tap") }
func (o *OpsStore) tapUsedPath() string { return filepath.Join(o.tapDir(), "used.json") }

func (o *OpsStore) ConsumeTapNonce(ctx context.Context, nonce string, expiresAt, now time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := o.s.checkWritable(); err != nil {
		return false, err
	}
	nonce = strings.TrimSpace(nonce)
	if nonce == "" {
		return false, fmt.Errorf("%w: tap nonce is required", store.ErrInvalidInput)
	}
	if now.IsZero() {
		now = o.s.now()
	}
	alreadySpent := false
	err := withFlock(o.tapDir(), filepath.Join(o.tapDir(), "lease"), func() error {
		used := map[string]int64{}
		b, err := os.ReadFile(o.tapUsedPath())
		if err == nil {
			if jerr := json.Unmarshal(b, &used); jerr != nil {
				return fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, o.tapUsedPath(), jerr)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		nowUnix := now.UTC().Unix()
		for n, exp := range used {
			if nowUnix > exp {
				delete(used, n)
			}
		}
		if _, seen := used[nonce]; seen {
			alreadySpent = true
			return nil
		}
		used[nonce] = expiresAt.UTC().Unix()
		out, err := json.MarshalIndent(used, "", "  ")
		if err != nil {
			return err
		}
		return writeAtomicPrivate(o.tapUsedPath(), out)
	})
	return alreadySpent, err
}

// ---------------------------------------------------------------------------
// NotifyOps (notify/status.json, notify/lease)

func (o *OpsStore) notifyDir() string        { return filepath.Join(o.s.cfg.StateDir, "notify") }
func (o *OpsStore) notifyStatusPath() string { return filepath.Join(o.notifyDir(), "status.json") }
func (o *OpsStore) notifyLeasePath() string  { return filepath.Join(o.notifyDir(), "lease") }

func (o *OpsStore) LoadNotifyStatus(ctx context.Context) (store.NotifyStatusFile, error) {
	if err := ctx.Err(); err != nil {
		return store.NotifyStatusFile{}, err
	}
	b, err := os.ReadFile(o.notifyStatusPath())
	if errors.Is(err, fs.ErrNotExist) {
		return store.NotifyStatusFile{
			Version:  1,
			Sinks:    map[string]store.NotifySinkState{},
			Episodes: map[string]store.NotifyEpisode{},
		}, nil
	}
	if err != nil {
		return store.NotifyStatusFile{}, err
	}
	var st store.NotifyStatusFile
	if err := json.Unmarshal(b, &st); err != nil {
		return store.NotifyStatusFile{}, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, o.notifyStatusPath(), err)
	}
	if st.Version != 1 {
		return store.NotifyStatusFile{}, fmt.Errorf("%w: unsupported notify status version %d", store.ErrCorrupt, st.Version)
	}
	if st.Sinks == nil {
		st.Sinks = map[string]store.NotifySinkState{}
	}
	if st.Episodes == nil {
		st.Episodes = map[string]store.NotifyEpisode{}
	}
	return st, nil
}

func (o *OpsStore) SaveNotifyStatus(ctx context.Context, st store.NotifyStatusFile) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if st.Version == 0 {
		st.Version = 1
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(o.notifyStatusPath(), append(b, '\n'))
}

func (o *OpsStore) WithNotifyLock(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	return withFlock(o.notifyDir(), o.notifyLeasePath(), fn)
}

// ---------------------------------------------------------------------------
// DesktopOps (desktop/notifications.json, desktop/lease)

const desktopMaxAttempts = 3

func (o *OpsStore) desktopDir() string  { return filepath.Join(o.s.cfg.StateDir, "desktop") }
func (o *OpsStore) desktopPath() string { return filepath.Join(o.desktopDir(), "notifications.json") }

func (o *OpsStore) LoadDesktopJournal(ctx context.Context) (store.DesktopJournal, error) {
	if err := ctx.Err(); err != nil {
		return store.DesktopJournal{}, err
	}
	b, err := os.ReadFile(o.desktopPath())
	if errors.Is(err, fs.ErrNotExist) {
		return store.DesktopJournal{Version: 1, Items: map[string]store.DesktopReceipt{}}, nil
	}
	if err != nil {
		return store.DesktopJournal{}, err
	}
	var j store.DesktopJournal
	if err := json.Unmarshal(b, &j); err != nil {
		return store.DesktopJournal{}, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, o.desktopPath(), err)
	}
	if j.Version != 1 || j.Items == nil {
		return store.DesktopJournal{}, fmt.Errorf("%w: invalid desktop notification journal", store.ErrCorrupt)
	}
	for _, r := range j.Items {
		switch r.State {
		case "detected", "attempting", "submitted", "failed", "unknown":
		default:
			return store.DesktopJournal{}, fmt.Errorf("%w: invalid desktop notification state %q", store.ErrCorrupt, r.State)
		}
		if r.Attempts < 0 || r.Attempts > desktopMaxAttempts || r.Detected.IsZero() {
			return store.DesktopJournal{}, fmt.Errorf("%w: invalid desktop notification receipt", store.ErrCorrupt)
		}
	}
	return j, nil
}

func (o *OpsStore) SaveDesktopJournal(ctx context.Context, j store.DesktopJournal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if j.Version == 0 {
		j.Version = 1
	}
	if j.Items == nil {
		j.Items = map[string]store.DesktopReceipt{}
	}
	b, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(o.desktopPath(), b)
}

func (o *OpsStore) WithDesktopLock(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	return withFlockNB(o.desktopDir(), filepath.Join(o.desktopDir(), "lease"), "desktop notifications already reconciling", fn)
}

// ---------------------------------------------------------------------------
// InboxRunnerOps (inbox-runner.json)

func (o *OpsStore) inboxRunnerPath() string {
	return filepath.Join(o.s.cfg.StateDir, "inbox-runner.json")
}

func (o *OpsStore) LoadInboxRunnerState(ctx context.Context) (store.InboxRunnerState, error) {
	if err := ctx.Err(); err != nil {
		return store.InboxRunnerState{}, err
	}
	st := store.InboxRunnerState{Version: 1, Attempts: map[string]store.InboxRunnerAttempt{}}
	b, err := os.ReadFile(o.inboxRunnerPath())
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return store.InboxRunnerState{}, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return store.InboxRunnerState{}, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, o.inboxRunnerPath(), err)
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Attempts == nil {
		st.Attempts = map[string]store.InboxRunnerAttempt{}
	}
	return st, nil
}

func (o *OpsStore) SaveInboxRunnerState(ctx context.Context, st store.InboxRunnerState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if st.Version == 0 {
		st.Version = 1
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(o.inboxRunnerPath(), append(b, '\n'))
}

// ---------------------------------------------------------------------------
// DigestOps (digest-state.json)

func (o *OpsStore) digestStatePath() string {
	return filepath.Join(o.s.cfg.StateDir, "digest-state.json")
}

func (o *OpsStore) LoadDigestState(ctx context.Context) (store.DigestState, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.DigestState{}, false, err
	}
	b, err := os.ReadFile(o.digestStatePath())
	if errors.Is(err, fs.ErrNotExist) {
		return store.DigestState{}, false, nil
	}
	if err != nil {
		return store.DigestState{}, false, err
	}
	var st store.DigestState
	if err := json.Unmarshal(b, &st); err != nil {
		return store.DigestState{}, false, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, o.digestStatePath(), err)
	}
	return st, true, nil
}

func (o *OpsStore) SaveDigestState(ctx context.Context, st store.DigestState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeAtomic(o.digestStatePath(), b)
}

// ---------------------------------------------------------------------------
// Layer2DecisionOps (coordinator/exec/decisions/<hash>.json)

func (o *OpsStore) layer2DecisionsDir() string {
	return filepath.Join(o.s.cfg.StateDir, "coordinator", "exec", "decisions")
}

func (o *OpsStore) layer2DecisionPath(hash string) (string, error) {
	if !layer2HashRE.MatchString(hash) {
		return "", fmt.Errorf("%w: invalid layer2 decision hash %q", store.ErrInvalidInput, hash)
	}
	return filepath.Join(o.layer2DecisionsDir(), hash+".json"), nil
}

func (o *OpsStore) GetLayer2Decision(ctx context.Context, hash string) (store.Layer2Decision, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.Layer2Decision{}, false, err
	}
	p, err := o.layer2DecisionPath(hash)
	if err != nil {
		return store.Layer2Decision{}, false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return store.Layer2Decision{}, false, nil
	}
	if err != nil {
		return store.Layer2Decision{}, false, err
	}
	var d store.Layer2Decision
	if err := json.Unmarshal(b, &d); err != nil {
		return store.Layer2Decision{}, false, fmt.Errorf("%w: layer2 decision %s: %v", store.ErrCorrupt, hash, err)
	}
	return d, true, nil
}

func (o *OpsStore) SaveLayer2Decision(ctx context.Context, d store.Layer2Decision) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	p, err := o.layer2DecisionPath(d.Hash)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(p, append(b, '\n'))
}

func (o *OpsStore) ListLayer2Decisions(ctx context.Context) ([]store.Layer2Decision, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(o.layer2DecisionsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.Layer2Decision
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		hash := strings.TrimSuffix(ent.Name(), ".json")
		if d, ok, err := o.GetLayer2Decision(ctx, hash); err == nil && ok {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].RaisedAt.Equal(out[j].RaisedAt) {
			return out[i].RaisedAt.Before(out[j].RaisedAt)
		}
		return out[i].Hash < out[j].Hash
	})
	return out, nil
}

func (o *OpsStore) DeleteLayer2Decision(ctx context.Context, hash string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	p, err := o.layer2DecisionPath(hash)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
