package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// fakeTaskStore is an in-memory store.TaskStore for CLI tests.
type fakeTaskStore struct {
	mu        sync.Mutex
	tasks     map[string]*store.Task
	notes     map[string][]store.TaskNote
	memories  map[string]store.Memory
	proposals []store.MemoryProposal
	created   []store.TaskCreateInput
	calls     []string
}

var _ store.TaskStore = (*fakeTaskStore)(nil)

func newFakeTaskStore() *fakeTaskStore {
	return &fakeTaskStore{tasks: map[string]*store.Task{}, notes: map[string][]store.TaskNote{}, memories: map[string]store.Memory{}}
}

func (f *fakeTaskStore) call(s string) { f.calls = append(f.calls, s) }

func (f *fakeTaskStore) get(id string) (*store.Task, error) {
	t, ok := f.tasks[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", store.ErrTaskNotFound, id)
	}
	return t, nil
}

func (f *fakeTaskStore) snapshot(t *store.Task) store.Task {
	c := *t
	c.Labels = slices.Clone(t.Labels)
	c.Dependencies = slices.Clone(t.Dependencies)
	c.Notes = store.FormatTaskNotes(f.notes[t.ID])
	return c
}

func (f *fakeTaskStore) Get(_ context.Context, id string) (store.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("get " + id)
	t, err := f.get(id)
	if err != nil {
		return store.Task{}, err
	}
	return f.snapshot(t), nil
}

func (f *fakeTaskStore) List(_ context.Context, filter store.TaskFilter) ([]store.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call(fmt.Sprintf("list %+v", filter))
	var out []store.Task
	for _, id := range slices.Sorted(func(yield func(string) bool) {
		for k := range f.tasks {
			if !yield(k) {
				return
			}
		}
	}) {
		t := f.tasks[id]
		if len(filter.Statuses) > 0 && !slices.Contains(filter.Statuses, t.Status) {
			continue
		}
		if len(filter.Statuses) == 0 && !filter.IncludeClosed && t.Status == store.StatusClosed {
			continue
		}
		if filter.Assignee != "" && t.Assignee != filter.Assignee {
			continue
		}
		if filter.ParentID != "" && t.Parent != filter.ParentID {
			continue
		}
		if !filter.ClosedAfter.IsZero() && !t.ClosedAt.After(filter.ClosedAfter) {
			continue
		}
		match := true
		for _, l := range filter.Labels {
			match = match && t.HasLabel(l)
		}
		if !match || (filter.Query != "" && !strings.Contains(strings.ToLower(t.Title), strings.ToLower(filter.Query))) {
			continue
		}
		snap := f.snapshot(t)
		if filter.Brief {
			snap.Notes = ""
		}
		out = append(out, snap)
		if filter.Limit > 0 && len(out) == filter.Limit {
			break
		}
	}
	return out, nil
}

func (f *fakeTaskStore) Active(ctx context.Context) ([]store.Task, error) {
	return f.List(ctx, store.TaskFilter{Statuses: store.ActiveTaskStatuses})
}
func (f *fakeTaskStore) NonClosed(ctx context.Context) ([]store.Task, error) {
	return f.List(ctx, store.TaskFilter{Statuses: store.NonClosedTaskStatuses})
}
func (f *fakeTaskStore) Next(ctx context.Context) ([]store.Task, error) {
	return f.List(ctx, store.TaskFilter{Statuses: []string{store.StatusOpen}, Labels: []string{store.LabelNext}})
}
func (f *fakeTaskStore) Ready(ctx context.Context, limit int) ([]store.Task, error) {
	f.call(fmt.Sprintf("ready %d", limit))
	return f.List(ctx, store.TaskFilter{Statuses: []string{store.StatusOpen}})
}
func (f *fakeTaskStore) Search(ctx context.Context, q string, filter store.TaskFilter) ([]store.Task, error) {
	filter.Query = q
	return f.List(ctx, filter)
}
func (f *fakeTaskStore) ListChildren(ctx context.Context, parent string) ([]store.Task, error) {
	return f.List(ctx, store.TaskFilter{ParentID: parent, IncludeClosed: true})
}
func (f *fakeTaskStore) ListNotes(_ context.Context, id string) ([]store.TaskNote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.notes[id]), nil
}

func (f *fakeTaskStore) Create(_ context.Context, in store.TaskCreateInput) (store.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, in)
	prefix := store.NormalizeTaskIDPrefix(in.IDPrefix)
	if prefix == "" {
		for _, l := range in.Labels {
			if k, ok := strings.CutPrefix(l, "repo:"); ok {
				prefix = store.NormalizeTaskIDPrefix(k)
			}
		}
	}
	if prefix == "" {
		prefix = store.FallbackTaskIDPrefix
	}
	id := in.ID
	if id == "" {
		id = fmt.Sprintf("%s-f%04d", prefix, len(f.created))
	}
	typ := in.Type
	if typ == "" {
		typ = "task"
	}
	t := &store.Task{
		ID: id, Title: in.Title, Description: in.Description, Status: store.StatusOpen,
		Priority: in.Priority, Type: typ, Assignee: in.Assignee, Labels: in.Labels, Parent: in.Parent,
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), UpdatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	if in.Parent != "" {
		t.Dependencies = append(t.Dependencies, store.Dependency{DependsOn: in.Parent, Type: store.DepParentChild})
	}
	for _, b := range in.BlockedBy {
		t.Dependencies = append(t.Dependencies, store.Dependency{DependsOn: b, Type: store.DepBlocks})
	}
	f.tasks[id] = t
	return f.snapshot(t), nil
}

func (f *fakeTaskStore) Update(_ context.Context, id string, in store.TaskUpdateInput) (store.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("update " + id)
	t, err := f.get(id)
	if err != nil {
		return store.Task{}, err
	}
	if in.Status != nil {
		if *in.Status == store.StatusClosed {
			return store.Task{}, store.ErrCloseRequiresAuthority
		}
		t.Status = *in.Status
	}
	if in.Title != nil {
		t.Title = *in.Title
	}
	if in.Assignee != nil {
		t.Assignee = *in.Assignee
	}
	if in.Priority != nil {
		t.Priority = *in.Priority
	}
	return f.snapshot(t), nil
}

func (f *fakeTaskStore) Claim(_ context.Context, id, actor string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("claim " + id + " " + actor)
	t, err := f.get(id)
	if err != nil {
		return err
	}
	if t.Assignee != "" && t.Assignee != actor {
		return store.ErrConflict
	}
	t.Assignee, t.Status = actor, store.StatusInProgress
	return nil
}

func (f *fakeTaskStore) Unclaim(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, err := f.get(id)
	if err != nil {
		return err
	}
	t.Assignee, t.Status = "", store.StatusOpen
	return nil
}

func (f *fakeTaskStore) SetStatus(ctx context.Context, id, status string) error {
	_, err := f.Update(ctx, id, store.TaskUpdateInput{Status: &status})
	return err
}

func (f *fakeTaskStore) Close(_ context.Context, id, _, _ string) error {
	f.call("close " + id)
	return nil
}

func (f *fakeTaskStore) Reopen(_ context.Context, id, _, _ string) error {
	f.call("reopen " + id)
	return store.ErrUnauthorized
}

func (f *fakeTaskStore) AddNote(_ context.Context, id, actor, body string) (store.TaskNote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.get(id); err != nil {
		return store.TaskNote{}, err
	}
	n := store.TaskNote{TaskID: id, Seq: len(f.notes[id]) + 1, Actor: actor, Body: body}
	f.notes[id] = append(f.notes[id], n)
	return n, nil
}

func (f *fakeTaskStore) SetLabel(_ context.Context, id, label string, on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, err := f.get(id)
	if err != nil {
		return err
	}
	t.Labels = slices.DeleteFunc(t.Labels, func(l string) bool { return l == label })
	if on {
		t.Labels = append(t.Labels, label)
	}
	return nil
}

func (f *fakeTaskStore) AddDep(_ context.Context, id, dep, typ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, err := f.get(id)
	if err != nil {
		return err
	}
	if typ == "" {
		typ = store.DepBlocks
	}
	t.Dependencies = append(t.Dependencies, store.Dependency{DependsOn: dep, Type: typ})
	return nil
}

func (f *fakeTaskStore) RemoveDep(_ context.Context, id, dep, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, err := f.get(id)
	if err != nil {
		return err
	}
	t.Dependencies = slices.DeleteFunc(t.Dependencies, func(d store.Dependency) bool { return d.DependsOn == dep })
	return nil
}

func (f *fakeTaskStore) RecallMemory(_ context.Context, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.memories[key]
	if !ok {
		return "", store.ErrMemoryNotFound
	}
	return m.Value, nil
}

func (f *fakeTaskStore) RememberMemory(_ context.Context, key, value, actor string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.memories[strings.TrimSpace(key)] = store.Memory{Key: strings.TrimSpace(key), Value: strings.TrimSpace(value), UpdatedBy: actor}
	return nil
}

func (f *fakeTaskStore) ListMemories(context.Context) ([]store.Memory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Memory
	for _, k := range slices.Sorted(func(yield func(string) bool) {
		for k := range f.memories {
			if !yield(k) {
				return
			}
		}
	}) {
		out = append(out, f.memories[k])
	}
	return out, nil
}

func (f *fakeTaskStore) DeleteMemory(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.memories[key]; !ok {
		return store.ErrMemoryNotFound
	}
	delete(f.memories, key)
	return nil
}

func (f *fakeTaskStore) ProposeMemory(_ context.Context, p store.MemoryProposal) (store.MemoryProposal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p.ID = fmt.Sprintf("mp-fake%06d", len(f.proposals)+1)
	p.Status = store.MemoryProposalPending
	p.CreatedAt = time.Date(2026, 12, 19, 21, 0, len(f.proposals), 0, time.UTC)
	f.proposals = append(f.proposals, p)
	return p, nil
}

func (f *fakeTaskStore) ListMemoryProposals(_ context.Context, status string, limit int) ([]store.MemoryProposal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.MemoryProposal
	for i := len(f.proposals) - 1; i >= 0; i-- { // newest first, as the store lists them
		if status == "" || f.proposals[i].Status == status {
			out = append(out, f.proposals[i])
		}
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, nil
}

func (f *fakeTaskStore) ResolveMemoryProposal(_ context.Context, id string, accept bool, by string) (store.MemoryProposal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.proposals {
		p := &f.proposals[i]
		if p.ID != id {
			continue
		}
		if p.Status != store.MemoryProposalPending {
			return *p, fmt.Errorf("%w: %s was already %s", store.ErrInvalidTransition, id, p.Status)
		}
		p.Status, p.ResolvedBy = store.MemoryProposalDropped, by
		if accept {
			p.Status = store.MemoryProposalAccepted
			f.memories[p.Key] = store.Memory{Key: p.Key, Value: p.Value, UpdatedBy: by}
		}
		return *p, nil
	}
	return store.MemoryProposal{}, fmt.Errorf("%w: %s", store.ErrProposalNotFound, id)
}

type taskHarness struct {
	fs      *fakeTaskStore
	out     *bytes.Buffer
	opened  []string
	backend string
	// closes records CloseTask calls as "id|reason|by".
	closes []string
}

func newTaskHarness(backend string) *taskHarness {
	return &taskHarness{fs: newFakeTaskStore(), out: &bytes.Buffer{}, backend: backend}
}

func (h *taskHarness) env(cfg Config, extraEnv map[string]string) taskEnv {
	return taskEnv{
		Cfg:    cfg,
		Getenv: func(k string) string { return extraEnv[k] },
		Stdout: h.out,
		Stderr: &bytes.Buffer{},
		Backend: func() (string, error) {
			return h.backend, nil
		},
		Open: func(_ context.Context, backend, actor string) (store.TaskStore, func(), error) {
			h.opened = append(h.opened, backend+" as "+actor)
			return h.fs, func() {}, nil
		},
		User: func() (string, error) { return "osuser", nil },
		CloseTask: func(id, reason, by string, _ io.Writer) error {
			h.closes = append(h.closes, id+"|"+reason+"|"+by)
			return nil
		},
	}
}

func (h *taskHarness) run(t *testing.T, cfg Config, env map[string]string, args ...string) (string, error) {
	t.Helper()
	h.out.Reset()
	err := taskCmd(h.env(cfg, env), args)
	return h.out.String(), err
}

func TestStoreBackendSelection(t *testing.T) {
	for _, tc := range []struct {
		val, want string
		bad       bool
	}{
		{"", "", false},
		{" Postgres ", storeBackendPG, false},
		{"legacy", "", true},
		{"dolt", "", true},
		{"mysql", "", true},
		{"beads", "", true},
		{"sqlite", "", true},
	} {
		got, err := storeBackend(func(k string) string {
			if k == storeBackendEnv {
				return tc.val
			}
			return ""
		})
		if (err != nil) != tc.bad || got != tc.want {
			t.Errorf("storeBackend(%q) = %q, %v", tc.val, got, err)
		}
	}
}

func TestTaskCmdCreateRepoPrefixAndDefaults(t *testing.T) {
	h := newTaskHarness(storeBackendPG)
	cfg := Config{Repo: "/src/main", Repos: map[string]string{"main-ws": "/src/main", "acme-widgets": "/src/acme/widgets", "other-widgets": "/src/other/widgets"}}

	// No repo: the primary repo's [repos] key is the prefix (never the path basename).
	out, err := h.run(t, cfg, nil, "create", "Primary", "task", "-p", "P1", "-t", "bug", "--json")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	var created store.Task
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatalf("create --json: %v\n%s", err, out)
	}
	if created.Title != "Primary task" || created.Priority != 1 || created.Type != "bug" || !strings.HasPrefix(created.ID, "main-ws-") {
		t.Fatalf("created = %+v", created)
	}
	if in := h.fs.created[0]; in.IDPrefix != "main-ws" || len(in.Labels) != 0 {
		t.Fatalf("create input = %+v", in)
	}

	// --repo adds the routing label; the store derives the prefix from it.
	if _, err := h.run(t, cfg, nil, "create", "--title", "Widgets", "--repo", "acme-widgets", "-l", "next,review:required", "--deps", "x-1,blocked-by:x-2"); err != nil {
		t.Fatalf("create --repo: %v", err)
	}
	in := h.fs.created[1]
	if in.IDPrefix != "" || !slices.Equal(in.Labels, []string{"next", "review:required", "repo:acme-widgets"}) || !slices.Equal(in.BlockedBy, []string{"x-1", "x-2"}) {
		t.Fatalf("create --repo input = %+v", in)
	}
	if !strings.Contains(h.out.String(), "Created issue: acme-widgets-") {
		t.Fatalf("create text output = %q", h.out.String())
	}

	// Explicit --prefix wins; unknown repo keys and conflicting labels are refused.
	if _, err := h.run(t, cfg, nil, "create", "X", "--prefix", "Scratch"); err != nil || h.fs.created[2].IDPrefix != "Scratch" {
		t.Fatalf("create --prefix: %v %+v", err, h.fs.created)
	}
	if _, err := h.run(t, cfg, nil, "create", "X", "--repo", "nope"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("unknown --repo error = %v", err)
	}
	if _, err := h.run(t, cfg, nil, "create", "X", "--repo", "acme-widgets", "-l", "repo:other-widgets"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("conflicting --repo error = %v", err)
	}
	if _, err := h.run(t, cfg, nil, "create", "X", "--title", "Y"); err == nil {
		t.Fatalf("double title accepted")
	}
	if _, err := h.run(t, cfg, nil, "create", "X", "-p", "7"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("bad priority error = %v", err)
	}

	// A repo label without --repo leaves the prefix to the store.
	if _, err := h.run(t, cfg, nil, "create", "Labelled", "-l", "repo:other-widgets"); err != nil || h.fs.created[3].IDPrefix != "" {
		t.Fatalf("create with repo label: %v %+v", err, h.fs.created[3])
	}
	// Ambiguous or unnamed primary repos fall back to the store default.
	if got := defaultRepoKey(Config{Repo: "/src/main"}); got != "" {
		t.Fatalf("defaultRepoKey without [repos] = %q", got)
	}
	if got := defaultRepoKey(Config{Repo: "/src/main", Repos: map[string]string{"a": "/src/main", "b": "/src/main/"}}); got != "" {
		t.Fatalf("ambiguous defaultRepoKey = %q", got)
	}
}

func TestTaskCmdVerbsAndCloseRefusal(t *testing.T) {
	h := newTaskHarness(storeBackendPG)
	cfg := Config{}
	if _, err := h.run(t, cfg, map[string]string{"QUARTERMASTER_ACTOR": "worker-x"}, "create", "First"); err != nil {
		t.Fatalf("create: %v", err)
	}
	taskID := "t-f0001"
	if _, err := h.run(t, cfg, map[string]string{"QUARTERMASTER_ACTOR": "worker-x"}, "claim", taskID); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if h.fs.tasks[taskID].Assignee != "worker-x" || h.opened[len(h.opened)-1] != "postgres as worker-x" {
		t.Fatalf("claim actor = %q opened %v", h.fs.tasks[taskID].Assignee, h.opened)
	}
	if _, err := h.run(t, cfg, nil, "update", taskID, "--status", "blocked", "--add-label", "next", "--append-notes", "why", "--actor", "me"); err != nil {
		t.Fatalf("update: %v", err)
	}
	got := h.fs.tasks[taskID]
	if got.Status != store.StatusBlocked || !got.HasLabel("next") || h.fs.notes[taskID][0].Body != "why" || h.fs.notes[taskID][0].Actor != "me" {
		t.Fatalf("after update = %+v notes %+v", got, h.fs.notes[taskID])
	}
	if _, err := h.run(t, cfg, nil, "note", taskID, "two", "words"); err != nil || h.fs.notes[taskID][1].Body != "two words" || h.fs.notes[taskID][1].Actor != "osuser" {
		t.Fatalf("note: %v %+v", err, h.fs.notes[taskID])
	}
	if _, err := h.run(t, cfg, nil, "label", "remove", taskID, "next"); err != nil || got.HasLabel("next") {
		t.Fatalf("label remove: %v %v", err, got.Labels)
	}
	if _, err := h.run(t, cfg, nil, "dep", "add", taskID, "t-zzz", "--type", "related"); err != nil {
		t.Fatalf("dep add: %v", err)
	}
	if _, err := h.run(t, cfg, nil, "status", taskID, "needs_me"); err != nil || got.Status != store.StatusNeedsMe {
		t.Fatalf("status: %v %q", err, got.Status)
	}
	out, err := h.run(t, cfg, nil, "show", taskID, "--json")
	if err != nil {
		t.Fatalf("show --json: %v", err)
	}
	var shown []store.Task
	if err := json.Unmarshal([]byte(out), &shown); err != nil || len(shown) != 1 || shown[0].Notes != "why\ntwo words" {
		t.Fatalf("show --json = %s, %v", out, err)
	}
	if out, err := h.run(t, cfg, nil, "show", taskID); err != nil || !strings.Contains(out, "Notes:\n- why\n- two words") {
		t.Fatalf("show text = %q, %v", out, err)
	}
	if out, err := h.run(t, cfg, nil, "list", "--status", "needs_me", "--json"); err != nil || !strings.Contains(out, taskID) {
		t.Fatalf("list = %q, %v", out, err)
	}
	if out, err := h.run(t, cfg, nil, "list", "--status", "open", "--json"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("empty list json = %q, %v", out, err)
	}
	if out, err := h.run(t, cfg, nil, "search", "first", "--all"); err != nil || !strings.Contains(out, taskID+" [P2] [needs_me] First") {
		t.Fatalf("search = %q, %v", out, err)
	}

	// Every close verb goes through the close checks of `quartermaster close`
	// (CloseTask), never a raw status write.
	for _, args := range [][]string{
		{"close", taskID, "--reason", "shipped"},
		{"update", taskID, "--status", "closed"},
		{"status", taskID, "closed"},
	} {
		before := len(h.closes)
		if _, err := h.run(t, cfg, nil, args...); err != nil {
			t.Fatalf("%v error = %v", args, err)
		}
		if len(h.closes) != before+1 || !strings.HasPrefix(h.closes[len(h.closes)-1], taskID+"|") {
			t.Fatalf("%v did not close through CloseTask: %v", args, h.closes)
		}
	}
	if !strings.HasPrefix(h.closes[0], taskID+"|shipped|") || !strings.Contains(h.closes[1], "task update --status closed") {
		t.Fatalf("close reasons = %v", h.closes)
	}
	if got.Status == store.StatusClosed {
		t.Fatalf("task was closed")
	}
	if _, err := h.run(t, cfg, nil, "reopen", taskID, "--reason", "x"); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("reopen error = %v", err)
	}
	if _, err := h.run(t, cfg, nil, "frobnicate"); err == nil {
		t.Fatalf("unknown verb accepted")
	}
	if _, err := h.run(t, cfg, nil, "list", "--bogus"); err == nil {
		t.Fatalf("unknown flag accepted")
	}
	if out, err := h.run(t, cfg, nil, "help"); err != nil || !strings.Contains(out, "quartermaster task create") {
		t.Fatalf("help = %q, %v", out, err)
	}
	h.fs.memories["lesson"] = store.Memory{Key: "lesson", Value: "remember this"}
	if out, err := h.run(t, cfg, nil, "prime"); err != nil || !strings.Contains(out, "quartermaster close <id>") || !strings.Contains(out, "quartermaster memory search <words>") || strings.Contains(out, "remember this") {
		t.Fatalf("prime = %q, %v", out, err)
	}
}

// TestTaskPrimeMemories: prime carries the body of a lesson that plainly
// applies to the worker's task, names the weaker matches as keys, and stays
// small however many memories are stored.
func TestTaskPrimeMemories(t *testing.T) {
	h := newTaskHarness(storeBackendPG)
	cfg := Config{}
	for i := range 2000 {
		k := fmt.Sprintf("bulk-%04d", i)
		h.fs.memories[k] = store.Memory{Key: k, Value: "unrelated lesson about widgets " + strings.Repeat("x", 400)}
	}
	h.fs.memories["release-apply-gate"] = store.Memory{Key: "release-apply-gate", Value: "Release apply needs a passing gate plan preview first."}
	h.fs.memories["review-rerun"] = store.Memory{Key: "review-rerun", Value: "Rerun the review after pushing a fix."}

	out, err := h.run(t, cfg, nil, "prime")
	if err != nil {
		t.Fatalf("prime: %v", err)
	}
	if len(out) > 1024 || strings.Contains(out, "###") || !strings.Contains(out, "2002 stored lessons") {
		t.Fatalf("prime without a task = %d bytes:\n%s", len(out), out)
	}

	created, err := h.run(t, cfg, nil, "create", "Roll out the release apply gate change", "-d", "Preview the gate plan before applying.", "--json")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	var task struct{ ID string }
	if err := json.Unmarshal([]byte(created), &task); err != nil || task.ID == "" {
		t.Fatalf("create --json = %q, %v", created, err)
	}
	out, err = h.run(t, cfg, map[string]string{"QUARTERMASTER_BEAD": task.ID}, "prime")
	if err != nil {
		t.Fatalf("prime for task: %v", err)
	}
	if !strings.Contains(out, "`release-apply-gate`: Release apply needs a passing gate plan preview first.") || strings.Contains(out, "bulk-") || strings.Contains(out, "review-rerun") {
		t.Fatalf("prime for task named the wrong memories:\n%s", out)
	}
	if len(out) > 1024+primeTaskMemoryBodyChars {
		t.Fatalf("prime for task = %d bytes", len(out))
	}

	// A task that shares at most one term with any memory, and names no
	// repository to fall back on, is offered nothing.
	created, err = h.run(t, cfg, nil, "create", "Tidy widgets", "--json")
	if err != nil || json.Unmarshal([]byte(created), &task) != nil {
		t.Fatalf("create: %q, %v", created, err)
	}
	if out, err = h.run(t, cfg, map[string]string{"QUARTERMASTER_BEAD": task.ID}, "prime"); err != nil || strings.Contains(out, "may apply") || strings.Contains(out, "look like they apply") {
		t.Fatalf("prime for an unmatched task = %q, %v", out, err)
	}
	// An unknown task still primes.
	if out, err = h.run(t, cfg, map[string]string{"QUARTERMASTER_BEAD": "t-missing"}, "prime"); err != nil || !strings.Contains(out, "quartermaster close <id>") {
		t.Fatalf("prime for a missing task = %q, %v", out, err)
	}
}

func TestMemorySearch(t *testing.T) {
	h := newTaskHarness(storeBackendPG)
	env := h.env(Config{}, nil)
	for i := range 8 {
		k := fmt.Sprintf("deploy-note-%d", i)
		h.fs.memories[k] = store.Memory{Key: k, Value: "a deploy lesson"}
	}
	h.fs.memories["cdn-ratelimit-override"] = store.Memory{Key: "cdn-ratelimit-override", Value: "Set the rate-limit rule to log-only, then deploy."}

	if err := memoryCLI(Config{}, env, []string{"search", "cdn", "deploy"}, false); err != nil {
		t.Fatalf("memory search: %v", err)
	}
	out := h.out.String()
	if !strings.HasPrefix(out, "### cdn-ratelimit-override\n") {
		t.Fatalf("best match not first:\n%s", out)
	}
	if strings.Count(out, "### ") != defaultMemorySearchLimit || !strings.Contains(out, "4 more memories match") {
		t.Fatalf("search not limited to %d with a count of the rest:\n%s", defaultMemorySearchLimit, out)
	}

	h.out.Reset()
	if err := memoryCLI(Config{}, env, []string{"search", "kubernetes"}, false); err != nil || !strings.Contains(h.out.String(), "No memories match") {
		t.Fatalf("no-match search = %q, %v", h.out.String(), err)
	}
	h.out.Reset()
	if err := memoryCLI(Config{}, env, []string{"search", "ratelimit"}, true); err != nil {
		t.Fatalf("memory search --json: %v", err)
	}
	var got []memoryOutput
	if err := json.Unmarshal(h.out.Bytes(), &got); err != nil || len(got) != 1 || got[0].Key != "cdn-ratelimit-override" {
		t.Fatalf("memory search --json = %s, %v", h.out.String(), err)
	}
	if err := memoryCLI(Config{}, env, []string{"search"}, false); err == nil {
		t.Fatalf("memory search without words accepted")
	}
}

func TestMemoryTerms(t *testing.T) {
	got := memoryTerms("Fix the Builder apply-gate for ABC-3710 and the builder")
	want := []string{"builder", "apply", "gate", "abc", "3710"}
	if !slices.Equal(got, want) {
		t.Fatalf("memoryTerms = %q, want %q", got, want)
	}
}

func TestMemoryCLIBackends(t *testing.T) {
	h := newTaskHarness(storeBackendPG)
	env := h.env(Config{}, map[string]string{"QUARTERMASTER_ACTOR": "w1"})
	if err := memoryCLI(Config{}, env, []string{"set", "deploy", "always", "verify"}, false); err != nil {
		t.Fatalf("memory set: %v", err)
	}
	if m := h.fs.memories["deploy"]; m.Value != "always verify" || m.UpdatedBy != "w1" {
		t.Fatalf("memory = %+v", m)
	}
	h.out.Reset()
	if err := memoryCLI(Config{}, env, []string{"get", "deploy"}, true); err != nil {
		t.Fatalf("memory get: %v", err)
	}
	var got memoryOutput
	if err := json.Unmarshal(h.out.Bytes(), &got); err != nil || got != (memoryOutput{Key: "deploy", Value: "always verify"}) {
		t.Fatalf("memory get --json = %s, %v", h.out.String(), err)
	}
	h.out.Reset()
	if err := memoryCLI(Config{}, env, []string{"list"}, false); err != nil || h.out.String() != "deploy: always verify\n" {
		t.Fatalf("memory list = %q, %v", h.out.String(), err)
	}
	if err := memoryCLI(Config{}, env, []string{"delete", "deploy"}, false); err != nil {
		t.Fatalf("memory delete: %v", err)
	}
	if err := memoryCLI(Config{}, env, []string{"delete", "deploy"}, false); !errors.Is(err, store.ErrMemoryNotFound) {
		t.Fatalf("memory delete missing = %v", err)
	}
	if err := memoryCLI(Config{}, env, []string{"bogus"}, false); err == nil {
		t.Fatalf("memory bogus accepted")
	}

	// Retired legacy/dolt/mysql backends fail closed before opening any store.
	for _, retired := range []string{storeBackendLegacy, "dolt", "mysql", "beads"} {
		rh := newTaskHarness(retired)
		if err := memoryCLI(Config{}, taskEnv{
			Getenv: func(k string) string {
				if k == storeBackendEnv {
					return retired
				}
				return ""
			},
			Stdout: rh.out,
			Stderr: rh.out,
		}, []string{"set", "k", "v"}, false); !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "retired") {
			t.Fatalf("retired(%q) memory set error = %v, want retired ErrInvalidInput", retired, err)
		}
		if len(rh.opened) != 0 {
			t.Fatalf("retired(%q) memory opened a store: %v", retired, rh.opened)
		}
	}
}

func TestParseCLIArgs(t *testing.T) {
	spec := newFlagSpec().flag("json", false, "--json").flag("label", true, "--label", "-l").flag("limit", true, "--limit")
	a, err := parseCLIArgs([]string{"x", "--label=a,b", "-l", "c", "--json", "y", "--limit", "3", "--", "--literal"}, spec)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a.pos, []string{"x", "y", "--literal"}) || !slices.Equal(a.list("label"), []string{"a", "b", "c"}) || !a.bools["json"] {
		t.Fatalf("parsed = %+v", a)
	}
	if v, _ := a.str("limit"); v != "3" {
		t.Fatalf("limit = %q", v)
	}
	if _, err := parseCLIArgs([]string{"--limit"}, spec); err == nil {
		t.Fatalf("missing value accepted")
	}
	if _, err := parseCLIArgs([]string{"--json=maybe"}, spec); err == nil {
		t.Fatalf("bad bool accepted")
	}
	for raw, want := range map[string]int{"0": 0, "P3": 3, "p4": 4} {
		if got, err := parsePriority(raw); err != nil || got != want {
			t.Errorf("parsePriority(%q) = %d, %v", raw, got, err)
		}
	}
	if _, err := parsePriority("5"); err == nil {
		t.Fatalf("priority 5 accepted")
	}
	if tm, err := parseDeferTime("2026-03-04"); err != nil || !tm.Equal(time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("parseDeferTime = %v, %v", tm, err)
	}
}

func TestOpenTaskStorePostgresNeedsInitializedCluster(t *testing.T) {
	// A short root, so the derived socket path stays under the Unix limit
	// whatever TMPDIR is.
	root, err := trackedShortTempDir("qmo", storeDefaultPort)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	dirs := map[string]string{}
	for _, d := range []string{"c", "h", "r"} {
		dirs[d] = filepath.Join(root, d)
		if err := os.Mkdir(dirs[d], 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"QUARTERMASTER_CONFIG_DIR": dirs["c"], "HOME": dirs["h"], "XDG_RUNTIME_DIR": dirs["r"]}
	_, _, err = openTaskStore(context.Background(), Config{}, func(k string) string { return env[k] }, storeBackendPG, "w")
	if !errors.Is(err, store.ErrUnavailable) || !strings.Contains(err.Error(), "quartermaster store init") {
		t.Fatalf("openTaskStore without a cluster = %v", err)
	}
	if _, _, err := openTaskStore(context.Background(), Config{}, func(string) string { return "" }, "dolt", "w"); err == nil {
		t.Fatalf("unknown backend accepted")
	}
}

func TestTaskCmdUpdateClaimValidatesBeforeMutating(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{"claim with invalid status", []string{"update", "t-1", "--claim", "--status", "bogus"}, store.ErrInvalidInput},
		{"claim with invalid priority", []string{"update", "t-1", "--claim", "--priority", "9"}, store.ErrInvalidInput},
		{"claim with invalid defer", []string{"update", "t-1", "--claim", "--defer", "not-a-date"}, store.ErrInvalidInput},
		{"claim with empty title", []string{"update", "t-1", "--claim", "--title", "   "}, store.ErrInvalidInput},
		{"claim with self parent", []string{"update", "t-1", "--claim", "--parent", "t-1"}, store.ErrInvalidInput},
		{"claim with blank note", []string{"update", "t-1", "--claim", "--append-notes", "  "}, store.ErrInvalidInput},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTaskHarness(storeBackendPG)
			h.fs.tasks["t-1"] = &store.Task{ID: "t-1", Title: "Open task", Status: store.StatusOpen, Priority: 2}
			_, err := h.run(t, Config{}, map[string]string{"QUARTERMASTER_ACTOR": "worker-a"}, tc.args...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("update %v error = %v, want %v", tc.args, err, tc.wantErr)
			}
			if got := h.fs.tasks["t-1"]; got.Status != store.StatusOpen || got.Assignee != "" {
				t.Fatalf("failed update mutated task: %+v", got)
			}
			if len(h.fs.calls) != 0 {
				t.Fatalf("failed update reached store: %v", h.fs.calls)
			}
		})
	}
}

func TestTaskCmdBlockedAppliesFiltersAndLimit(t *testing.T) {
	h := newTaskHarness(storeBackendPG)
	// Blocker outside every task filter (no parent, no label, no assignee).
	h.fs.tasks["t-0-blocker"] = &store.Task{ID: "t-0-blocker", Title: "Live blocker", Status: store.StatusOpen}
	h.fs.tasks["t-0-done"] = &store.Task{ID: "t-0-done", Title: "Closed blocker", Status: store.StatusClosed}
	// Unblocked task sorts first so we verify --limit runs after blocked filtering.
	h.fs.tasks["t-1-free"] = &store.Task{
		ID: "t-1-free", Title: "Unblocked", Status: store.StatusOpen, Parent: "p-1",
		Labels: []string{"repo:a"}, Assignee: "alice",
		Dependencies: []store.Dependency{{DependsOn: "t-0-done", Type: store.DepBlocks}},
	}
	h.fs.tasks["t-2-blk"] = &store.Task{
		ID: "t-2-blk", Title: "Blocked 1", Status: store.StatusOpen, Parent: "p-1",
		Labels: []string{"repo:a"}, Assignee: "alice",
		Dependencies: []store.Dependency{{DependsOn: "t-0-blocker", Type: store.DepBlocks}},
	}
	h.fs.tasks["t-3-blk"] = &store.Task{
		ID: "t-3-blk", Title: "Blocked 2", Status: store.StatusInProgress, Parent: "p-1",
		Labels: []string{"repo:a"}, Assignee: "bob",
		Dependencies: []store.Dependency{{DependsOn: "t-0-blocker", Type: store.DepBlocks}},
	}
	h.fs.tasks["t-4-other"] = &store.Task{
		ID: "t-4-other", Title: "Other parent", Status: store.StatusOpen, Parent: "p-2",
		Labels: []string{"repo:b"}, Assignee: "alice",
		Dependencies: []store.Dependency{{DependsOn: "t-0-blocker", Type: store.DepBlocks}},
	}

	readIDs := func(args ...string) []string {
		t.Helper()
		out, err := h.run(t, Config{}, nil, append(args, "--json")...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		var tasks []store.Task
		if err := json.Unmarshal([]byte(out), &tasks); err != nil {
			t.Fatalf("%v json: %v\n%s", args, err, out)
		}
		ids := make([]string, 0, len(tasks))
		for _, tk := range tasks {
			ids = append(ids, tk.ID)
		}
		return ids
	}

	if got := readIDs("blocked"); !slices.Equal(got, []string{"t-2-blk", "t-3-blk", "t-4-other"}) {
		t.Fatalf("blocked = %v", got)
	}
	if got := readIDs("blocked", "--parent", "p-1"); !slices.Equal(got, []string{"t-2-blk", "t-3-blk"}) {
		t.Fatalf("blocked --parent p-1 = %v", got)
	}
	if got := readIDs("blocked", "--label", "repo:b"); !slices.Equal(got, []string{"t-4-other"}) {
		t.Fatalf("blocked --label repo:b = %v", got)
	}
	if got := readIDs("blocked", "--assignee", "bob"); !slices.Equal(got, []string{"t-3-blk"}) {
		t.Fatalf("blocked --assignee bob = %v", got)
	}
	if got := readIDs("blocked", "--status", "in_progress"); !slices.Equal(got, []string{"t-3-blk"}) {
		t.Fatalf("blocked --status in_progress = %v", got)
	}
	if got := readIDs("blocked", "--parent", "p-1", "--limit", "1"); !slices.Equal(got, []string{"t-2-blk"}) {
		t.Fatalf("blocked --parent p-1 --limit 1 = %v, want [t-2-blk]", got)
	}
	if _, err := h.run(t, Config{}, nil, "blocked", "--limit", "-1"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("blocked --limit -1 error = %v", err)
	}
	if _, err := h.run(t, Config{}, nil, "blocked", "--status", "bogus"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("blocked --status bogus error = %v", err)
	}
}

func TestTaskCmdListClosedAfterAndBrief(t *testing.T) {
	h := newTaskHarness(storeBackendPG)
	tOld := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	h.fs.tasks["t-old"] = &store.Task{ID: "t-old", Title: "Old", Status: store.StatusClosed, ClosedAt: tOld}
	h.fs.tasks["t-new"] = &store.Task{ID: "t-new", Title: "New", Status: store.StatusClosed, ClosedAt: tNew}
	h.fs.notes["t-new"] = []store.TaskNote{{TaskID: "t-new", Seq: 1, Body: "detailed note"}}

	out, err := h.run(t, Config{}, nil, "list", "--status", "closed", "--closed-after", "2026-01-15T00:00:00Z", "--json")
	if err != nil {
		t.Fatalf("list --closed-after: %v", err)
	}
	var got []store.Task
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != 1 || got[0].ID != "t-new" || got[0].Notes != "detailed note" {
		t.Fatalf("list --closed-after = %+v, %v", got, err)
	}

	out, err = h.run(t, Config{}, nil, "list", "--status", "closed", "--closed-after", "2026-01-15T00:00:00Z", "--brief", "--json")
	if err != nil {
		t.Fatalf("list --brief: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != 1 || got[0].ID != "t-new" || got[0].Notes != "" {
		t.Fatalf("list --brief = %+v, %v", got, err)
	}

	if _, err := h.run(t, Config{}, nil, "list", "--closed-after", "not-a-time"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("invalid --closed-after error = %v", err)
	}
}

func TestRunTaskStoreCommandsWithoutRepo(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	// task help works without any repo in config.toml.
	if err := run([]string{"task", "help"}); err != nil {
		t.Fatalf("run(task help) without repo = %v", err)
	}

	// Under Postgres, task and memory bypass errNoRepo and reach their handlers.
	t.Setenv(storeBackendEnv, storeBackendPG)
	if err := run([]string{"task", "list"}); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("run(task list) without repo under postgres = %v, want store.ErrUnavailable", err)
	}
	if err := run([]string{"memory", "set", "k", "v"}); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("run(memory set) without repo under postgres = %v, want store.ErrUnavailable", err)
	}
	// The compatibility command and the proxy are gone, and say so as unknown
	// commands rather than reaching a store. A configured repo gets past
	// errNoRepo, which they no longer bypass.
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("repo = \"/tmp/repo\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"bd-compat", "bd-proxy"} {
		if err := run([]string{gone, "list"}); err == nil || !strings.Contains(err.Error(), "unknown") {
			t.Fatalf("run(%s list) = %v, want an unknown-command error", gone, err)
		}
	}

	// Retired QUARTERMASTER_STORE values fail closed with ErrInvalidInput without returning errNoRepo.
	t.Setenv(storeBackendEnv, storeBackendLegacy)
	t.Setenv("PATH", t.TempDir())
	if err := run([]string{"task", "list"}); !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("run(task list) with retired QUARTERMASTER_STORE=legacy = %v, want retired ErrInvalidInput", err)
	}
	if err := run([]string{"memory", "get", "k"}); !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("run(memory get) with retired QUARTERMASTER_STORE=legacy = %v, want retired ErrInvalidInput", err)
	}
}

func TestTaskCmdConfigBackendRepoPrefixes(t *testing.T) {
	cfgDir := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	t.Setenv(storeBackendEnv, "")
	t.Cleanup(closeRuntimeStores)

	cfgTOML := `repo = "/tmp/my-app"

[repos]
my-app = "/tmp/my-app"
infra = "/tmp/infra"
model = "/tmp/model"

[repo_prefixes]
my-app = "app"
infra = "inf"
model = "mdl"

[store]
backend = "postgres"
`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	// Config [store] backend = "postgres" activates Postgres without QUARTERMASTER_STORE.
	if got, err := storeBackend(os.Getenv); err != nil || got != storeBackendPG {
		t.Fatalf("storeBackend(config postgres) = (%q, %v), want (%q, nil)", got, err, storeBackendPG)
	}
	qmBin := filepath.Join(t.TempDir(), "quartermaster")

	// [repo_prefixes] flows through task create (top-level, cross-repo child,
	// default primary repo, explicit --prefix override; dotted same-repo child IDs are covered
	// against real Postgres in store_cutover_e2e_test.go).
	h := newTaskHarness(storeBackendPG)
	out, err := h.run(t, cfg, nil, "create", "Top infra task", "--label", "repo:infra", "--json")
	if err != nil {
		t.Fatalf("task create infra: %v", err)
	}
	var topInfra store.Task
	if err := json.Unmarshal([]byte(out), &topInfra); err != nil {
		t.Fatalf("parse topInfra: %v", err)
	}
	if !strings.HasPrefix(topInfra.ID, "inf-") {
		t.Fatalf("topInfra.ID = %q, want inf-*", topInfra.ID)
	}

	out, err = h.run(t, cfg, nil, "create", "Cross-repo child", "--parent", topInfra.ID, "--label", "repo:model", "--json")
	if err != nil {
		t.Fatalf("task create cross-repo child: %v", err)
	}
	var crossChild store.Task
	if err := json.Unmarshal([]byte(out), &crossChild); err != nil {
		t.Fatalf("parse crossChild: %v", err)
	}
	if !strings.HasPrefix(crossChild.ID, "mdl-") {
		t.Fatalf("crossChild.ID = %q, want mdl-*", crossChild.ID)
	}

	out, err = h.run(t, cfg, nil, "create", "Default repo task", "--json")
	if err != nil {
		t.Fatalf("task create default repo: %v", err)
	}
	var defTask store.Task
	if err := json.Unmarshal([]byte(out), &defTask); err != nil {
		t.Fatalf("parse defTask: %v", err)
	}
	if !strings.HasPrefix(defTask.ID, "app-") {
		t.Fatalf("defTask.ID = %q, want app-*", defTask.ID)
	}

	out, err = h.run(t, cfg, nil, "create", "Explicit prefix task", "--prefix", "custom", "--label", "repo:infra", "--json")
	if err != nil {
		t.Fatalf("task create explicit prefix: %v", err)
	}
	var customTask store.Task
	if err := json.Unmarshal([]byte(out), &customTask); err != nil {
		t.Fatalf("parse customTask: %v", err)
	}
	if !strings.HasPrefix(customTask.ID, "custom-") {
		t.Fatalf("customTask.ID = %q, want custom-*", customTask.ID)
	}

	// Retired/invalid QUARTERMASTER_STORE fails closed in storeBackend. The
	// shims don't consult the store at all any more: gh, pulumi and tofu route
	// through the executor whatever the store is, and there's no bd shim.
	for _, bad := range []string{storeBackendLegacy, "dolt", "mysql", "beads", "sqlite"} {
		t.Setenv(storeBackendEnv, bad)
		if _, err := storeBackend(os.Getenv); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("storeBackend(env %q) err = %v, want ErrInvalidInput", bad, err)
		}
	}
	t.Setenv(storeBackendEnv, "")
	if _, err := writeShims(qmBin); err != nil {
		t.Fatalf("writeShims: %v", err)
	}
	for _, tool := range shimTools {
		if _, err := os.Stat(filepath.Join(stateDir, "shims", tool)); err != nil {
			t.Errorf("writeShims didn't write %s: %v", tool, err)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "shims", "bd")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("writeShims wrote a bd shim, stat err = %v", err)
	}
}
