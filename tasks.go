package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

type Task struct {
	// Opaque legacy store CAS token captured on Show, never exposed in projections.
	answerRevision string
	ID             string `json:"id"`
	Title          string `json:"title"`
	Notes          string `json:"notes"`
	// Description is only in a show; the list leaves it out.
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	Status      string    `json:"status"`
	Priority    int       `json:"priority"`
	Type        string    `json:"issue_type"`
	Assignee    string    `json:"assignee"`
	Labels      []string  `json:"labels"`
	Parent      string    `json:"parent"`
	UpdatedAt   time.Time `json:"updated_at"`

	ClosedAt    time.Time `json:"closed_at"`
	CloseReason string    `json:"close_reason"`
	// DeferUntil hides an open task from ready work until it passes.
	DeferUntil *time.Time `json:"defer_until,omitempty"`

	Dependencies []Dependency `json:"dependencies"`
}

// Dependency is one edge out of a task: DependsOn blocks it when Type is
// "blocks"; parent-child and related edges never do.
type Dependency struct {
	DependsOn string `json:"depends_on_id"`
	Type      string `json:"type"`
}

// UnmarshalJSON accepts both the list's {depends_on_id, type} shape and the
// show's expanded {id, dependency_type} shape.
func (d *Dependency) UnmarshalJSON(data []byte) error {
	var raw struct {
		DependsOn      string `json:"depends_on_id"`
		Type           string `json:"type"`
		ID             string `json:"id"`
		DependencyType string `json:"dependency_type"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	d.DependsOn = raw.DependsOn
	if d.DependsOn == "" {
		d.DependsOn = raw.ID
	}
	d.Type = raw.Type
	if d.Type == "" {
		d.Type = raw.DependencyType
	}
	return nil
}

func (b Task) HasLabel(l string) bool {
	for _, x := range b.Labels {
		if x == l {
			return true
		}
	}
	return false
}

// parentIDs returns the unique parent task IDs of b: its Parent field plus
// any "parent-child" dependency edge.
func (b Task) parentIDs() []string {
	var out []string
	if b.Parent != "" {
		out = append(out, b.Parent)
	}
	for _, d := range b.Dependencies {
		if d.Type == "parent-child" && d.DependsOn != "" && !slices.Contains(out, d.DependsOn) {
			out = append(out, d.DependsOn)
		}
	}
	return out
}

// openChildCounts counts non-closed child tasks per parent task ID.
func openChildCounts(tasks []Task) map[string]int {
	counts := map[string]int{}
	for _, b := range tasks {
		if b.Status == StatusClosed {
			continue
		}
		if len(b.Dependencies) == 0 {
			if b.Parent != "" {
				counts[b.Parent]++
			}
			continue
		}
		for _, p := range b.parentIDs() {
			counts[p]++
		}
	}
	return counts
}

// ChildCounts holds a parent task's direct open (non-closed) and closed child
// counts.
type ChildCounts struct {
	Open   int
	Closed int
}

// Total returns the total number of direct children counted.
func (c ChildCounts) Total() int { return c.Open + c.Closed }

// childCounts counts direct open (non-closed) and closed child tasks per
// parent task ID.
func childCounts(tasks []Task) map[string]ChildCounts {
	counts := map[string]ChildCounts{}
	for _, b := range tasks {
		for _, p := range b.parentIDs() {
			c := counts[p]
			if b.Status == StatusClosed {
				c.Closed++
			} else {
				c.Open++
			}
			counts[p] = c
		}
	}
	return counts
}

func isActiveStatus(status string) bool {
	return status == StatusInProgress || status == StatusNeedsMe || status == StatusBlocked
}

const (
	StatusOpen       = "open"
	StatusInProgress = "in_progress"
	StatusBlocked    = "blocked"
	StatusNeedsMe    = "needs_me"
	StatusClosed     = "closed"
	LabelNext        = "next"
	LabelRollingOut  = "rolling-out"
)

var (
	errTaskNotFound   = errors.New("task not found")
	errMemoryNotFound = errors.New("memory not found")
)

type Tasks struct {
	// actor is recorded as the claimer: the agent being started, not whoever
	// pressed the key.
	actor string
	// dir pins the tasks directory when set, so callers resolve
	// quartermaster's configured workspace regardless of cwd or caller
	// environment.
	dir string
	// readonly passes --readonly to the tasks command for read-only wrappers.
	readonly bool
}

// tasksDir is the configured Tasks database directory for c: tasks_dir when
// set, else repo/.beads.
func (c Config) tasksDir() string {
	if c.TasksDir != "" {
		return c.TasksDir
	}
	if c.Repo != "" {
		return filepath.Join(c.Repo, compatTasksDirName)
	}
	return ""
}

// readTasks returns a read-only Tasks handle pinned to c's configured database.
func (c Config) readTasks() Tasks {
	return Tasks{dir: c.tasksDir(), readonly: true}
}

// tasksCommandEnv names the command that serves tasks when no store is
// configured. There isn't one in a real install: the store is Postgres, and
// a config without [store] is an isolated test config. Those tests put a
// stub on PATH and name it here, which is the seam the legacy bd fork used to
// be. Naming it explicitly is what stops a real config that forgot [store]
// from quietly reading whatever legacy database happens to be installed.
const tasksCommandEnv = "QUARTERMASTER_TASKS_COMMAND"

// tasksEnv is the environment that command runs with: environ with bd's old
// BEADS_*/BD_* names scrubbed, and the tasks directory and the actor pinned
// where they're given or carried over where they aren't.
func tasksEnv(environ []string, tasksDir, actor string) []string {
	env := slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return strings.HasPrefix(k, compatEnvTasksPrefix) || k == "BD_JSON_ENVELOPE"
	})
	if tasksDir != "" {
		env = withoutConfigEnv(env, isConfigEnvName)
		env = append(env, tasksDirEnvAssigns(tasksDir)...)
		if actor != "" {
			env = append(env, actorEnvAssigns(actor)...)
		}
		return env
	}
	dir, inherited := tasksDirEnvIn(env), actorEnvIn(env)
	env = withoutConfigEnv(env, isConfigEnvName)
	if dir != "" {
		env = append(env, tasksDirEnvAssigns(dir)...)
	}
	if actor == "" {
		actor = inherited
	}
	if actor != "" {
		env = append(env, actorEnvAssigns(actor)...)
	}
	return env
}

func (b Tasks) runRaw(args ...string) ([]byte, []byte, error) {
	name := strings.TrimSpace(os.Getenv(tasksCommandEnv))
	if name == "" {
		return nil, nil, fmt.Errorf("%w: no store is configured, so there's nowhere to read tasks from; set [store] backend = %q and run `quartermaster store init`", store.ErrUnavailable, storeBackendPG)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = tasksEnv(os.Environ(), b.dir, b.actor)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func (b Tasks) run(args ...string) ([]byte, error) {
	stdout, stderr, err := b.runRaw(args...)
	if err != nil {
		if len(bytes.TrimSpace(stderr)) == 0 {
			return nil, err
		}
		return nil, fmt.Errorf("tasks %s: %v: %s", args[0], err, strings.TrimSpace(string(stderr)))
	}
	return stdout, nil
}

func (b Tasks) effectiveActor() string {
	if a := strings.TrimSpace(b.actor); a != "" {
		return a
	}
	if a := actorEnvValue(os.Getenv); a != "" {
		return a
	}
	return toolName
}

func tasksFromStore(tasks []store.Task) []Task {
	if len(tasks) == 0 {
		return nil
	}
	out := make([]Task, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, taskFromStore(t))
	}
	return out
}

func taskFilterFromListArgs(args []string) (store.TaskFilter, error) {
	a, err := parseCLIArgs(args, filterSpec())
	if err != nil {
		return store.TaskFilter{}, err
	}
	return filterFrom(a)
}

// noteSources is a task's notes with the time and actor the store recorded,
// nil where there's no store to ask. Only the human views want them: the
// joined notes string is what every parser reads, and it carries neither.
func (b Tasks) noteSources(id string) []noteSource {
	rt, pg, err := openRuntimePG(context.Background())
	if !pg || err != nil {
		return nil
	}
	notes, err := rt.tasks.ListNotes(context.Background(), id)
	if err != nil {
		return nil
	}
	out := make([]noteSource, 0, len(notes))
	for _, n := range notes {
		out = append(out, noteSource{Body: n.Body, At: n.CreatedAt, Actor: n.Actor})
	}
	return out
}

// resolvedDir and invalidateTasksCache are retired no-op compatibility shims
// retained until untouched board.go removes its cache invalidation call.
func (b Tasks) resolvedDir() string { return "" }
func invalidateTasksCache(string)   {}

func (b Tasks) list(args ...string) ([]Task, error) {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return nil, err
		}
		f, ferr := taskFilterFromListArgs(args)
		if ferr != nil {
			return nil, ferr
		}
		tasks, terr := rt.tasks.List(context.Background(), f)
		if terr != nil {
			return nil, terr
		}
		return tasksFromStore(tasks), nil
	}
	out, err := b.run(append([]string{"list", "--json", "--limit", "0"}, args...)...)
	if err != nil {
		return nil, err
	}
	var tasks []Task
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &tasks); err != nil {
			return nil, err
		}
	}
	return tasks, nil
}

// Active is every task a worker could be on or a human could be owed.
func (b Tasks) Active() ([]Task, error) {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return nil, err
		}
		tasks, terr := rt.tasks.Active(context.Background())
		if terr != nil {
			return nil, terr
		}
		return tasksFromStore(tasks), nil
	}
	return b.list("--status", strings.Join([]string{StatusInProgress, StatusNeedsMe, StatusBlocked}, ","))
}

// NonClosed is every open, in_progress, needs_me, or blocked task.
func (b Tasks) NonClosed() ([]Task, error) {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return nil, err
		}
		tasks, terr := rt.tasks.NonClosed(context.Background())
		if terr != nil {
			return nil, terr
		}
		return tasksFromStore(tasks), nil
	}
	return b.list("--status", strings.Join(boardStatuses, ","))
}

func (b Tasks) Next() ([]Task, error) {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return nil, err
		}
		tasks, terr := rt.tasks.Next(context.Background())
		if terr != nil {
			return nil, terr
		}
		return tasksFromStore(tasks), nil
	}
	return b.list("--status", StatusOpen, "--label", LabelNext)
}

func (b Tasks) Ready() ([]Task, error) {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return nil, err
		}
		tasks, terr := rt.tasks.Ready(context.Background(), 30)
		if terr != nil {
			return nil, terr
		}
		return tasksFromStore(tasks), nil
	}
	out, err := b.run("ready", "--json", "--limit", "30")
	if err != nil {
		return nil, err
	}
	var tasks []Task
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &tasks); err != nil {
			return nil, err
		}
	}
	return tasks, nil
}

func (b Tasks) Show(id string) (Task, error) {
	if strings.TrimSpace(id) == "" {
		return Task{}, errors.New("task id is required")
	}
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return Task{}, err
		}
		t, terr := rt.tasks.Get(context.Background(), id)
		if terr != nil {
			if errors.Is(terr, store.ErrTaskNotFound) {
				return Task{}, fmt.Errorf("%w: %s", errTaskNotFound, id)
			}
			return Task{}, terr
		}
		return taskFromStore(t), nil
	}
	args := []string{"show", id, "--json"}
	if b.readonly {
		args = []string{"show", "--json", "--readonly", "--", id}
	}
	out, stderr, err := b.runRaw(args...)
	if err != nil {
		if isTaskNotFound(out, stderr) {
			return Task{}, fmt.Errorf("%w: %s", errTaskNotFound, id)
		}
		return Task{}, fmt.Errorf("tasks show: %v: %s", err, strings.TrimSpace(string(stderr)))
	}
	var rows []struct {
		Task
		Revision json.RawMessage `json:"revision"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return Task{}, err
	}
	if len(rows) == 0 {
		return Task{}, fmt.Errorf("%w: %s", errTaskNotFound, id)
	}
	row := rows[0]
	// Older readers may omit revision; reads still work, guarded writes don't.
	_ = json.Unmarshal(row.Revision, &row.Task.answerRevision)
	return row.Task, nil
}

func isTaskNotFound(stdout, stderr []byte) bool {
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

// Recall retrieves a stored memory by exact key without writing any state.
func (b Tasks) Recall(key string) (string, error) {
	if strings.TrimSpace(key) == "" {
		return "", errors.New("memory key is required")
	}
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return "", err
		}
		v, terr := rt.tasks.RecallMemory(context.Background(), key)
		if terr != nil {
			if errors.Is(terr, store.ErrMemoryNotFound) {
				return "", fmt.Errorf("%w: %s", errMemoryNotFound, key)
			}
			return "", terr
		}
		return v, nil
	}
	args := []string{"recall", "--json"}
	if b.readonly {
		args = append(args, "--readonly")
	}
	args = append(args, "--", key)
	out, stderr, err := b.runRaw(args...)
	var resp struct {
		Found *bool  `json:"found"`
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	parsed := json.Unmarshal(bytes.TrimSpace(out), &resp) == nil
	if err != nil {
		if parsed && resp.Found != nil && !*resp.Found {
			return "", fmt.Errorf("%w: %s", errMemoryNotFound, key)
		}
		if strings.Contains(strings.ToLower(string(stderr)), "no memory with key") {
			return "", fmt.Errorf("%w: %s", errMemoryNotFound, key)
		}
		return "", fmt.Errorf("tasks recall: %v: %s", err, strings.TrimSpace(string(stderr)))
	}
	if !parsed || resp.Found == nil {
		return "", fmt.Errorf("tasks recall: unexpected output for key %q", key)
	}
	if !*resp.Found {
		return "", fmt.Errorf("%w: %s", errMemoryNotFound, key)
	}
	return resp.Value, nil
}

// Remember stores a durable memory in the configured store.
func (b Tasks) Remember(key, value string) error {
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	if key == "" {
		return errors.New("memory key is required")
	}
	if value == "" {
		return errors.New("memory value is required")
	}
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		return rt.tasks.RememberMemory(context.Background(), key, value, b.effectiveActor())
	}
	_, err := b.run("remember", "--key", key, "--", value)
	return err
}

func (b Tasks) Claim(id string) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		return rt.tasks.Claim(context.Background(), id, b.effectiveActor())
	}
	_, err := b.run("update", id, "--claim")
	return err
}

func (b Tasks) SetStatus(id, status string) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		return rt.tasks.SetStatus(context.Background(), id, status)
	}
	_, err := b.run("update", id, "--status", status)
	return err
}

func (b Tasks) SetPriority(id string, priority int) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		_, terr := rt.tasks.Update(context.Background(), id, store.TaskUpdateInput{Priority: &priority})
		return terr
	}
	_, err := b.run("update", id, "--priority", strconv.Itoa(priority))
	return err
}

func (b Tasks) Note(id, text string) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		_, terr := rt.tasks.AddNote(context.Background(), id, b.effectiveActor(), text)
		return terr
	}
	_, err := b.run("note", id, text)
	return err
}

func (b Tasks) SetLabel(id, label string, on bool) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		return rt.tasks.SetLabel(context.Background(), id, label, on)
	}
	op := "add"
	if !on {
		op = "remove"
	}
	_, err := b.run("label", op, id, label)
	return err
}

// Close closes a task with the given reason via Postgres when active or the
// configured tasks CLI otherwise.
func (b Tasks) Close(id, reason string) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		return rt.tasks.Close(context.Background(), id, b.effectiveActor(), reason)
	}
	_, err := b.run("close", id, "--reason", reason)
	return err
}

// TaskCreateOpts configures task creation for helper commands such as
// chained rollout tasks and spawned reviewer tasks.
type TaskCreateOpts struct {
	Title       string
	Type        string
	Priority    int
	Description string
	Parent      string
	Labels      []string
	BlockedBy   []string
}

func (b Tasks) Create(opts TaskCreateOpts) (Task, error) {
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		return Task{}, errors.New("task title is required")
	}
	issueType := opts.Type
	if issueType == "" {
		issueType = "task"
	}
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return Task{}, err
		}
		in := store.TaskCreateInput{
			Title:       title,
			Type:        issueType,
			Priority:    opts.Priority,
			Description: opts.Description,
			Parent:      opts.Parent,
			Labels:      slices.Clone(opts.Labels),
			BlockedBy:   slices.Clone(opts.BlockedBy),
			IDPrefix:    rt.getRepoCfg().resolveTaskIDPrefix("", postgres.RepoKeyFromLabels(opts.Labels)),
		}
		t, terr := rt.tasks.Create(context.Background(), in)
		if terr != nil {
			return Task{}, terr
		}
		return taskFromStore(t), nil
	}
	args := []string{"create", title, "--json", "-t", issueType, "-p", strconv.Itoa(opts.Priority)}
	if opts.Description != "" {
		args = append(args, "-d", opts.Description)
	}
	if opts.Parent != "" {
		args = append(args, "--parent", opts.Parent)
	}
	if len(opts.Labels) > 0 {
		args = append(args, "-l", strings.Join(opts.Labels, ","))
	}
	if len(opts.BlockedBy) > 0 {
		deps := make([]string, 0, len(opts.BlockedBy))
		for _, dep := range opts.BlockedBy {
			if dep = strings.TrimSpace(dep); dep != "" {
				deps = append(deps, "blocked-by:"+dep)
			}
		}
		if len(deps) > 0 {
			args = append(args, "--deps", strings.Join(deps, ","))
		}
	}
	out, err := b.run(args...)
	if err != nil {
		return Task{}, err
	}
	trimmed := bytes.TrimSpace(out)
	var single Task
	if err := json.Unmarshal(trimmed, &single); err == nil && single.ID != "" {
		return single, nil
	}
	var list []Task
	if err := json.Unmarshal(trimmed, &list); err == nil && len(list) > 0 && list[0].ID != "" {
		return list[0], nil
	}
	return Task{}, fmt.Errorf("tasks create: unexpected JSON output: %s", shortTitle(string(trimmed), 120))
}

func (b Tasks) AddDep(id, dependsOn string) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		return rt.tasks.AddDep(context.Background(), id, dependsOn, store.DepBlocks)
	}
	_, err := b.run("dep", "add", id, dependsOn)
	return err
}

var prURL = regexp.MustCompile(`https://github\.com/([\w.-]+/[\w.-]+)/pull/(\d+)`)

// NotedPRs returns the PR URLs a task's notes mention, most recent last.
func NotedPRs(notes string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range prURL.FindAllString(notes, -1) {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

var slugNonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// branchFor names a task's branch: the id keeps it unique and traceable, the
// slug keeps it readable.
func branchFor(prefix string, b Task) string {
	slug := strings.Trim(slugNonAlnum.ReplaceAllString(strings.ToLower(b.Title), "-"), "-")
	if len(slug) > 28 {
		slug = slug[:28]
		if i := strings.LastIndex(slug, "-"); i > 0 {
			slug = slug[:i]
		}
	}
	name := prefix + agentName(b.ID)
	if slug != "" {
		name += "-" + slug
	}
	return name
}

// onTaskBranch reports whether head is a branch cut for b. Branches are
// <prefix><id>-<slug> and a sub-task's id gains a digit segment (backend-x.7
// is tj/backend-x-7-…), so after b's own stem a digit segment belongs to a
// child and only counts when head is exactly the branch quartermaster names for b.
func onTaskBranch(prefix, head string, b Task) bool {
	want := prefix + agentName(b.ID)
	if head == want || head == branchFor(prefix, b) {
		return true
	}
	rest, ok := strings.CutPrefix(head, want+"-")
	if !ok {
		return false
	}
	seg, _, _ := strings.Cut(rest, "-")
	_, err := strconv.Atoi(seg)
	return err != nil
}

func shortTitle(t string, n int) string {
	t = strings.Join(strings.Fields(t), " ")
	if len(t) <= n {
		return t
	}
	t = t[:n]
	if i := strings.LastIndex(t, " "); i > 0 {
		t = t[:i]
	}
	return strings.TrimRight(t, " ,:;-") + "…"
}
