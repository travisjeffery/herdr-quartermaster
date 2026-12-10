package legacy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *TaskStore implements store.TaskStore.
var _ store.TaskStore = (*TaskStore)(nil)

// TaskStore wraps legacy bd CLI operations with pinned BEADS_DIR/BEADS_ACTOR
// environment hygiene, beads-cache invalidation, and close-gate enforcement.
type TaskStore struct {
	s *Store
}

// BeadsEnv returns environ with BD_JSON_ENVELOPE removed and, when beadsDir is
// set, every BEADS_* variable replaced by the pinned BEADS_DIR (plus
// BEADS_ACTOR when actor is set), matching beads.go's beadsEnv.
func BeadsEnv(environ []string, beadsDir, actor string) []string {
	env := slices.Clone(environ)
	if beadsDir != "" {
		env = slices.DeleteFunc(env, func(kv string) bool {
			return strings.HasPrefix(kv, "BEADS_") || strings.HasPrefix(kv, "BD_JSON_ENVELOPE=")
		})
		env = append(env, "BEADS_DIR="+beadsDir)
		if actor != "" {
			env = append(env, "BEADS_ACTOR="+actor)
		}
		return env
	}
	env = slices.DeleteFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, "BD_JSON_ENVELOPE=")
	})
	if actor != "" {
		env = append(env, "BEADS_ACTOR="+actor)
	}
	return env
}

func (t *TaskStore) runRaw(ctx context.Context, actorOverride string, args ...string) ([]byte, []byte, error) {
	actor := t.s.cfg.Actor
	if strings.TrimSpace(actorOverride) != "" {
		actor = strings.TrimSpace(actorOverride)
	}
	env := BeadsEnv(os.Environ(), t.s.cfg.BeadsDir, actor)
	if t.s.cfg.BDRunner != nil {
		return t.s.cfg.BDRunner(ctx, env, args...)
	}
	runCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
	}
	cmd := exec.CommandContext(runCtx, t.s.cfg.BDBinary, args...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func (t *TaskStore) run(ctx context.Context, actorOverride string, args ...string) ([]byte, error) {
	stdout, stderr, err := t.runRaw(ctx, actorOverride, args...)
	if err != nil {
		sub := ""
		if len(args) > 0 {
			sub = args[0]
		}
		return nil, fmt.Errorf("bd %s: %w: %s", sub, err, strings.TrimSpace(string(stderr)))
	}
	return stdout, nil
}

func (t *TaskStore) invalidateCache() {
	if t.s.cfg.StateDir == "" || t.s.cfg.BeadsDir == "" {
		return
	}
	dir := filepath.Join(t.s.cfg.StateDir, "beads-cache")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	sum := sha256.Sum256([]byte(filepath.Clean(t.s.cfg.BeadsDir)))
	prefix := hex.EncodeToString(sum[:8]) + "-"
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func isTaskNotFoundOutput(stdout, stderr []byte) bool {
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(bytes.TrimSpace(stdout), &payload) == nil && payload.Error != "" {
		msg := strings.ToLower(payload.Error)
		return strings.Contains(msg, "no issues found") || strings.Contains(msg, "issue not found")
	}
	low := strings.ToLower(string(stderr))
	if strings.Contains(low, "database") {
		return false
	}
	return strings.Contains(low, "no issues found") || (strings.Contains(low, "issue ") && strings.Contains(low, " not found"))
}

func (t *TaskStore) Get(ctx context.Context, id string) (store.Task, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return store.Task{}, fmt.Errorf("%w: task id is required", store.ErrInvalidInput)
	}
	args := []string{"show", id, "--json"}
	if t.s.cfg.ReadOnly {
		args = []string{"show", "--json", "--readonly", "--", id}
	}
	out, stderr, err := t.runRaw(ctx, "", args...)
	if err != nil {
		if isTaskNotFoundOutput(out, stderr) {
			return store.Task{}, fmt.Errorf("%w: %s", store.ErrTaskNotFound, id)
		}
		return store.Task{}, fmt.Errorf("bd show: %w: %s", err, strings.TrimSpace(string(stderr)))
	}
	var tasks []store.Task
	if err := json.Unmarshal(out, &tasks); err != nil {
		var single store.Task
		if serr := json.Unmarshal(out, &single); serr == nil && single.ID != "" {
			return single, nil
		}
		return store.Task{}, err
	}
	if len(tasks) == 0 {
		return store.Task{}, fmt.Errorf("%w: %s", store.ErrTaskNotFound, id)
	}
	return tasks[0], nil
}

// legacyBoardStatuses matches root boarddata.go's boardStatuses: every
// non-closed status accepted by live `bd list --status` and `bd search --status`.
// (StatusPaused is an RFC/waitauthority status not accepted by live bd CLI.)
var legacyBoardStatuses = []string{
	store.StatusOpen,
	store.StatusInProgress,
	store.StatusNeedsMe,
	store.StatusBlocked,
}

func filterLegacyBDStatuses(statuses []string) (filtered []string, onlyUnsupported bool) {
	if len(statuses) == 0 {
		return nil, false
	}
	for _, raw := range statuses {
		s := strings.TrimSpace(raw)
		if s == "" || s == store.StatusPaused {
			continue
		}
		if !slices.Contains(filtered, s) {
			filtered = append(filtered, s)
		}
	}
	if len(filtered) == 0 {
		return nil, true
	}
	return filtered, false
}

func (t *TaskStore) List(ctx context.Context, filter store.TaskFilter) ([]store.Task, error) {
	query := strings.ToLower(strings.TrimSpace(filter.Query))
	limit := "0"
	if filter.Limit > 0 && query == "" {
		// With a local Query filter, fetch unlimited rows and apply Limit after
		// filtering so matches beyond the first Limit rows are not dropped.
		limit = strconv.Itoa(filter.Limit)
	}
	args := []string{"list", "--json", "--limit", limit}
	if t.s.cfg.ReadOnly {
		args = append(args, "--readonly")
	}
	if len(filter.Statuses) > 0 {
		filtered, onlyUnsupported := filterLegacyBDStatuses(filter.Statuses)
		if onlyUnsupported {
			return nil, nil
		}
		args = append(args, "--status", strings.Join(filtered, ","))
	} else if filter.IncludeClosed {
		args = append(args, "--all")
	}
	if len(filter.Labels) > 0 {
		args = append(args, "--label", strings.Join(filter.Labels, ","))
	}
	if filter.Assignee != "" {
		args = append(args, "--assignee", filter.Assignee)
	}
	if filter.ParentID != "" {
		args = append(args, "--parent", filter.ParentID)
	}
	if !filter.ClosedAfter.IsZero() {
		args = append(args, "--closed-after", filter.ClosedAfter.UTC().Format(time.RFC3339))
	}
	if filter.Brief {
		args = append(args, "--brief")
	}
	out, err := t.run(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	var tasks []store.Task
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &tasks); err != nil {
			return nil, err
		}
	}
	if query != "" {
		tasks = slices.DeleteFunc(tasks, func(item store.Task) bool {
			return !strings.Contains(strings.ToLower(item.Title), query) &&
				!strings.Contains(strings.ToLower(item.Description), query) &&
				!strings.Contains(strings.ToLower(item.ID), query)
		})
		if filter.Limit > 0 && len(tasks) > filter.Limit {
			tasks = tasks[:filter.Limit]
		}
	}
	return tasks, nil
}

func (t *TaskStore) Active(ctx context.Context) ([]store.Task, error) {
	return t.List(ctx, store.TaskFilter{Statuses: store.ActiveTaskStatuses})
}

func (t *TaskStore) NonClosed(ctx context.Context) ([]store.Task, error) {
	return t.List(ctx, store.TaskFilter{Statuses: legacyBoardStatuses})
}

func (t *TaskStore) Next(ctx context.Context) ([]store.Task, error) {
	return t.List(ctx, store.TaskFilter{
		Statuses: []string{store.StatusOpen},
		Labels:   []string{store.LabelNext},
	})
}

func (t *TaskStore) Ready(ctx context.Context, limit int) ([]store.Task, error) {
	if limit <= 0 {
		limit = store.DefaultReadyTasksLimit
	}
	args := []string{"ready", "--json", "--limit", strconv.Itoa(limit)}
	if t.s.cfg.ReadOnly {
		args = append(args, "--readonly")
	}
	out, err := t.run(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	var tasks []store.Task
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &tasks); err != nil {
			return nil, err
		}
	}
	return tasks, nil
}

func (t *TaskStore) Search(ctx context.Context, query string, filter store.TaskFilter) ([]store.Task, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return t.List(ctx, filter)
	}
	args := []string{"search", query, "--json"}
	if t.s.cfg.ReadOnly {
		args = append(args, "--readonly")
	}
	if len(filter.Statuses) > 0 {
		filtered, onlyUnsupported := filterLegacyBDStatuses(filter.Statuses)
		if onlyUnsupported {
			return nil, nil
		}
		args = append(args, "--status", strings.Join(filtered, ","))
	} else if filter.IncludeClosed {
		args = append(args, "--status", "all")
	} else {
		// Live `bd search` includes closed issues by default; narrow explicitly
		// to non-closed board statuses unless IncludeClosed or Statuses is set.
		args = append(args, "--status", strings.Join(legacyBoardStatuses, ","))
	}
	if len(filter.Labels) > 0 {
		args = append(args, "--label", strings.Join(filter.Labels, ","))
	}
	if filter.Assignee != "" {
		args = append(args, "--assignee", filter.Assignee)
	}
	if !filter.ClosedAfter.IsZero() {
		args = append(args, "--closed-after", filter.ClosedAfter.UTC().Format(time.RFC3339))
	}
	parentID := strings.TrimSpace(filter.ParentID)
	if parentID != "" {
		// `bd search` has no --parent flag; fetch unfiltered up to unlimited
		// rows and apply ParentID and Limit locally.
		args = append(args, "--limit", "0")
	} else if filter.Limit > 0 {
		args = append(args, "--limit", strconv.Itoa(filter.Limit))
	} else {
		args = append(args, "--limit", "0")
	}
	out, err := t.run(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	var tasks []store.Task
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &tasks); err != nil {
			return nil, err
		}
	}
	if parentID != "" {
		// Live `bd search --json` rows omit parent and dependencies, so the
		// parent filter is the intersection with `bd list --parent` children.
		children, err := t.ListChildren(ctx, parentID)
		if err != nil {
			return nil, err
		}
		childIDs := make(map[string]bool, len(children))
		for _, c := range children {
			childIDs[c.ID] = true
		}
		tasks = slices.DeleteFunc(tasks, func(item store.Task) bool {
			return !childIDs[item.ID]
		})
		if filter.Limit > 0 && len(tasks) > filter.Limit {
			tasks = tasks[:filter.Limit]
		}
	}
	return tasks, nil
}

func (t *TaskStore) ListChildren(ctx context.Context, parentID string) ([]store.Task, error) {
	parentID = strings.TrimSpace(parentID)
	if parentID == "" {
		return nil, fmt.Errorf("%w: parent task id is required", store.ErrInvalidInput)
	}
	return t.List(ctx, store.TaskFilter{ParentID: parentID, IncludeClosed: true})
}

func (t *TaskStore) ListNotes(ctx context.Context, taskID string) ([]store.TaskNote, error) {
	task, err := t.Get(ctx, taskID)
	if err != nil {
		return nil, err
	}
	return store.SplitLegacyNotes(task.ID, task.Notes), nil
}

func (t *TaskStore) Create(ctx context.Context, in store.TaskCreateInput) (store.Task, error) {
	if err := t.s.checkWritable(); err != nil {
		return store.Task{}, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return store.Task{}, fmt.Errorf("%w: task title is required", store.ErrInvalidInput)
	}
	if in.Priority < 0 || in.Priority > 4 {
		return store.Task{}, fmt.Errorf("%w: priority %d out of range [0, 4]", store.ErrInvalidInput, in.Priority)
	}
	issueType := strings.TrimSpace(in.Type)
	if issueType == "" {
		issueType = store.DefaultTaskIssueType
	}
	args := []string{"create", title, "--json", "-t", issueType, "-p", strconv.Itoa(in.Priority)}
	if in.Description != "" {
		args = append(args, "-d", in.Description)
	}
	if in.Design != "" {
		args = append(args, "--design", in.Design)
	}
	if in.AcceptanceCriteria != "" {
		args = append(args, "--acceptance", in.AcceptanceCriteria)
	}
	if in.Parent != "" {
		args = append(args, "--parent", in.Parent)
	}
	if in.Assignee != "" {
		args = append(args, "--assignee", in.Assignee)
	}
	if len(in.Labels) > 0 {
		args = append(args, "-l", strings.Join(in.Labels, ","))
	}
	if len(in.BlockedBy) > 0 {
		deps := make([]string, 0, len(in.BlockedBy))
		for _, dep := range in.BlockedBy {
			if dep = strings.TrimSpace(dep); dep != "" {
				deps = append(deps, "blocked-by:"+dep)
			}
		}
		if len(deps) > 0 {
			args = append(args, "--deps", strings.Join(deps, ","))
		}
	}
	if in.DeferUntil != nil && !in.DeferUntil.IsZero() {
		args = append(args, "--defer", in.DeferUntil.UTC().Format(time.RFC3339))
	}
	out, err := t.run(ctx, "", args...)
	if err != nil {
		return store.Task{}, err
	}
	t.invalidateCache()
	trimmed := bytes.TrimSpace(out)
	var single store.Task
	if err := json.Unmarshal(trimmed, &single); err == nil && single.ID != "" {
		return single, nil
	}
	var list []store.Task
	if err := json.Unmarshal(trimmed, &list); err == nil && len(list) > 0 && list[0].ID != "" {
		return list[0], nil
	}
	return store.Task{}, fmt.Errorf("%w: bd create returned unexpected JSON", store.ErrCorrupt)
}

func (t *TaskStore) Update(ctx context.Context, id string, in store.TaskUpdateInput) (store.Task, error) {
	if err := t.s.checkWritable(); err != nil {
		return store.Task{}, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return store.Task{}, fmt.Errorf("%w: task id is required", store.ErrInvalidInput)
	}
	if in.Status != nil {
		status := strings.TrimSpace(*in.Status)
		if status == store.StatusClosed {
			return store.Task{}, store.ErrCloseRequiresAuthority
		}
		if !store.IsValidTaskStatus(status) {
			return store.Task{}, fmt.Errorf("%w: invalid task status %q", store.ErrInvalidInput, status)
		}
	}
	args := []string{"update", id}
	if in.Title != nil {
		args = append(args, "--title", *in.Title)
	}
	if in.Description != nil {
		args = append(args, "-d", *in.Description)
	}
	if in.Design != nil {
		args = append(args, "--design", *in.Design)
	}
	if in.AcceptanceCriteria != nil {
		args = append(args, "--acceptance", *in.AcceptanceCriteria)
	}
	if in.Status != nil {
		args = append(args, "--status", strings.TrimSpace(*in.Status))
	}
	if in.Priority != nil {
		if *in.Priority < 0 || *in.Priority > 4 {
			return store.Task{}, fmt.Errorf("%w: priority %d out of range [0, 4]", store.ErrInvalidInput, *in.Priority)
		}
		args = append(args, "-p", strconv.Itoa(*in.Priority))
	}
	if in.Type != nil {
		args = append(args, "-t", *in.Type)
	}
	if in.Assignee != nil {
		args = append(args, "--assignee", *in.Assignee)
	}
	if in.Parent != nil {
		args = append(args, "--parent", *in.Parent)
	}
	if in.ClearDefer {
		args = append(args, "--defer", "")
	} else if in.DeferUntil != nil && !in.DeferUntil.IsZero() {
		args = append(args, "--defer", in.DeferUntil.UTC().Format(time.RFC3339))
	}
	if in.Pinned != nil {
		return store.Task{}, fmt.Errorf("%w: updating pinned is not supported by the legacy bd backend", store.ErrInvalidInput)
	}
	if len(args) == 2 {
		return t.Get(ctx, id)
	}
	if _, err := t.run(ctx, "", args...); err != nil {
		return store.Task{}, err
	}
	t.invalidateCache()
	return t.Get(ctx, id)
}

func (t *TaskStore) Claim(ctx context.Context, id, actor string) error {
	if err := t.s.checkWritable(); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: task id is required", store.ErrInvalidInput)
	}
	if _, err := t.run(ctx, actor, "update", id, "--claim"); err != nil {
		return err
	}
	t.invalidateCache()
	return nil
}

func (t *TaskStore) Unclaim(ctx context.Context, id string) error {
	if err := t.s.checkWritable(); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: task id is required", store.ErrInvalidInput)
	}
	if _, err := t.run(ctx, "", "unclaim", id); err != nil {
		return err
	}
	t.invalidateCache()
	return nil
}

func (t *TaskStore) SetStatus(ctx context.Context, id, status string) error {
	if err := t.s.checkWritable(); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	status = strings.TrimSpace(status)
	if id == "" {
		return fmt.Errorf("%w: task id is required", store.ErrInvalidInput)
	}
	if status == store.StatusClosed {
		return store.ErrCloseRequiresAuthority
	}
	if !store.IsValidTaskStatus(status) {
		return fmt.Errorf("%w: invalid task status %q", store.ErrInvalidInput, status)
	}
	if _, err := t.run(ctx, "", "update", id, "--status", status); err != nil {
		return err
	}
	t.invalidateCache()
	return nil
}

func (t *TaskStore) Reopen(ctx context.Context, id, actor, reason string) error {
	if err := t.s.checkWritable(); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: task id is required", store.ErrInvalidInput)
	}
	args := []string{"reopen", id}
	if strings.TrimSpace(reason) != "" {
		args = append(args, "--reason", strings.TrimSpace(reason))
	}
	if _, err := t.run(ctx, actor, args...); err != nil {
		return err
	}
	t.invalidateCache()
	return nil
}

func (t *TaskStore) AddNote(ctx context.Context, taskID, actor, body string) (store.TaskNote, error) {
	if err := t.s.checkWritable(); err != nil {
		return store.TaskNote{}, err
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return store.TaskNote{}, fmt.Errorf("%w: task id is required", store.ErrInvalidInput)
	}
	if strings.TrimSpace(body) == "" {
		return store.TaskNote{}, fmt.Errorf("%w: note body is required", store.ErrInvalidInput)
	}
	if _, err := t.run(ctx, actor, "note", taskID, body); err != nil {
		return store.TaskNote{}, err
	}
	t.invalidateCache()
	return store.TaskNote{
		TaskID:    taskID,
		Actor:     strings.TrimSpace(actor),
		Body:      body,
		CreatedAt: t.s.now(),
	}, nil
}

func (t *TaskStore) SetLabel(ctx context.Context, taskID, label string, on bool) error {
	if err := t.s.checkWritable(); err != nil {
		return err
	}
	taskID = strings.TrimSpace(taskID)
	label = strings.TrimSpace(label)
	if taskID == "" || label == "" {
		return fmt.Errorf("%w: task id and label are required", store.ErrInvalidInput)
	}
	op := "add"
	if !on {
		op = "remove"
	}
	if _, err := t.run(ctx, "", "label", op, taskID, label); err != nil {
		return err
	}
	t.invalidateCache()
	return nil
}

func (t *TaskStore) AddDep(ctx context.Context, taskID, dependsOn, depType string) error {
	if err := t.s.checkWritable(); err != nil {
		return err
	}
	taskID = strings.TrimSpace(taskID)
	dependsOn = strings.TrimSpace(dependsOn)
	depType = strings.TrimSpace(depType)
	if taskID == "" || dependsOn == "" {
		return fmt.Errorf("%w: task id and dependsOn are required", store.ErrInvalidInput)
	}
	if depType == "" {
		depType = store.DepBlocks
	}
	if !store.IsValidDepType(depType) {
		return fmt.Errorf("%w: invalid dependency type %q", store.ErrInvalidInput, depType)
	}
	args := []string{"dep", "add", taskID, dependsOn}
	if depType != store.DepBlocks {
		args = append(args, "--type", depType)
	}
	if _, err := t.run(ctx, "", args...); err != nil {
		return err
	}
	t.invalidateCache()
	return nil
}

func (t *TaskStore) RemoveDep(ctx context.Context, taskID, dependsOn, depType string) error {
	if err := t.s.checkWritable(); err != nil {
		return err
	}
	taskID = strings.TrimSpace(taskID)
	dependsOn = strings.TrimSpace(dependsOn)
	depType = strings.TrimSpace(depType)
	if taskID == "" || dependsOn == "" {
		return fmt.Errorf("%w: task id and dependsOn are required", store.ErrInvalidInput)
	}
	if depType != "" && !store.IsValidDepType(depType) {
		return fmt.Errorf("%w: invalid dependency type %q", store.ErrInvalidInput, depType)
	}
	// Live `bd dep remove <issue-id> <depends-on-id>` takes no --type flag.
	if _, err := t.run(ctx, "", "dep", "remove", taskID, dependsOn); err != nil {
		return err
	}
	t.invalidateCache()
	return nil
}

func (t *TaskStore) RecallMemory(ctx context.Context, key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", fmt.Errorf("%w: memory key is required", store.ErrInvalidInput)
	}
	args := []string{"recall", "--json"}
	if t.s.cfg.ReadOnly {
		args = append(args, "--readonly")
	}
	args = append(args, "--", key)
	out, stderr, err := t.runRaw(ctx, "", args...)
	var resp struct {
		Found *bool  `json:"found"`
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	parsed := json.Unmarshal(bytes.TrimSpace(out), &resp) == nil
	if err != nil {
		if parsed && resp.Found != nil && !*resp.Found {
			return "", fmt.Errorf("%w: %s", store.ErrMemoryNotFound, key)
		}
		if strings.Contains(strings.ToLower(string(stderr)), "no memory with key") {
			return "", fmt.Errorf("%w: %s", store.ErrMemoryNotFound, key)
		}
		return "", fmt.Errorf("bd recall: %w: %s", err, strings.TrimSpace(string(stderr)))
	}
	if !parsed || resp.Found == nil {
		return "", fmt.Errorf("%w: unexpected bd recall output for key %q", store.ErrCorrupt, key)
	}
	if !*resp.Found {
		return "", fmt.Errorf("%w: %s", store.ErrMemoryNotFound, key)
	}
	return resp.Value, nil
}

func (t *TaskStore) RememberMemory(ctx context.Context, key, value, actor string) error {
	if err := t.s.checkWritable(); err != nil {
		return err
	}
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	if key == "" {
		return fmt.Errorf("%w: memory key is required", store.ErrInvalidInput)
	}
	if value == "" {
		return fmt.Errorf("%w: memory value is required", store.ErrInvalidInput)
	}
	if _, err := t.run(ctx, actor, "remember", "--key", key, "--", value); err != nil {
		return err
	}
	t.invalidateCache()
	return nil
}

func (t *TaskStore) ListMemories(ctx context.Context) ([]store.Memory, error) {
	args := []string{"memories", "--json"}
	if t.s.cfg.ReadOnly {
		args = append(args, "--readonly")
	}
	out, err := t.run(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var list []store.Memory
	if err := json.Unmarshal(trimmed, &list); err == nil {
		sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
		return list, nil
	}
	var kv map[string]string
	if err := json.Unmarshal(trimmed, &kv); err == nil {
		list = make([]store.Memory, 0, len(kv))
		for k, v := range kv {
			list = append(list, store.Memory{Key: k, Value: v})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
		return list, nil
	}
	return nil, fmt.Errorf("%w: unexpected bd memories JSON output", store.ErrCorrupt)
}

func (t *TaskStore) DeleteMemory(ctx context.Context, key string) error {
	if err := t.s.checkWritable(); err != nil {
		return err
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("%w: memory key is required", store.ErrInvalidInput)
	}
	_, stderr, err := t.runRaw(ctx, "", "forget", "--", key)
	if err != nil {
		if strings.Contains(strings.ToLower(string(stderr)), "no memory with key") ||
			strings.Contains(strings.ToLower(string(stderr)), "not found") {
			return fmt.Errorf("%w: %s", store.ErrMemoryNotFound, key)
		}
		return fmt.Errorf("bd forget: %w: %s", err, strings.TrimSpace(string(stderr)))
	}
	t.invalidateCache()
	return nil
}

// Compile-time guard against accidentally referencing errors unused.
var _ = errors.Is
