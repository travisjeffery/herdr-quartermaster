package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// seqRand yields fill[i] for every byte of the i-th Read (the last value repeats).
type seqRand struct {
	mu    sync.Mutex
	fill  []byte
	calls int
}

func (r *seqRand) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.fill[min(r.calls, len(r.fill)-1)]
	r.calls++
	for i := range p {
		p[i] = v
	}
	return len(p), nil
}

func newTaskStoreAs(t *testing.T, pg *ephemeralPG, role, actor string, opts ...func(*TaskStoreOptions)) *TaskStore {
	t.Helper()
	o := TaskStoreOptions{Actor: actor}
	for _, fn := range opts {
		fn(&o)
	}
	ts, err := NewTaskStore(pg.openRole(t, role), o)
	if err != nil {
		t.Fatalf("NewTaskStore(%s): %v", role, err)
	}
	return ts
}

// closeAsAuthority closes id through qm_authority with a matching close proof,
// the only storage path the guard trigger admits.
func closeAsAuthority(t *testing.T, ctx context.Context, authDB *DB, id string) {
	t.Helper()
	tx, err := authDB.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin authority close: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_auth.close_proofs (task_id, task_incarnation, close_mode, eval_state, commit_pos, fence_term, verifier_status, proof_json)
		SELECT id, incarnation, 'direct_local_operator', 'verifier_passed', 1, 1, 'pass', '{}'::jsonb
		FROM qm_core.tasks WHERE id = $1`, id); err != nil {
		t.Fatalf("insert close proof: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE qm_core.tasks
		SET status = 'closed', close_admissions = close_admissions + 1, closed_at = now(), close_reason = 'done'
		WHERE id = $1`, id); err != nil {
		t.Fatalf("authority close: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit authority close: %v", err)
	}
}

var shortIDSuffix = `-[0-9a-z]{5}$`

func resetTaskTables(t *testing.T, ctx context.Context, adminDB *DB) {
	t.Helper()
	if _, err := adminDB.Pool().Exec(ctx, `TRUNCATE qm_auth.close_proofs, qm_core.task_dependencies, qm_core.task_labels, qm_core.task_notes, qm_core.tasks, qm_core.memories CASCADE`); err != nil {
		t.Fatalf("truncate task tables: %v", err)
	}
}

// TestPostgresTaskStore shares one ephemeral Postgres cluster across subtests
// so the task store tests do not contend with migrate_test.go's parallel initdb
// clusters during full `go test -race -count=1 ./...` runs.
func TestPostgresTaskStore(t *testing.T) {
	pg := startEphemeralPG(t, pgClusterOpts{})
	pg.migrateAndSeedIdentity(t)
	adminDB := pg.openAdmin(t)
	reset := func(t *testing.T) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		resetTaskTables(t, ctx, adminDB)
	}

	t.Run("RepoPrefixedIDs", func(t *testing.T) {
		reset(t)
		testPostgresTaskStoreRepoPrefixedIDs(t, pg)
	})
	t.Run("IDCollisionRetry", func(t *testing.T) {
		reset(t)
		testPostgresTaskStoreIDCollisionRetry(t, pg)
	})
	t.Run("RoundTripNotesLabelsDepsMemories", func(t *testing.T) {
		reset(t)
		testPostgresTaskStoreRoundTripNotesLabelsDepsMemories(t, pg)
	})
	t.Run("WorkerCloseGuard", func(t *testing.T) {
		reset(t)
		testPostgresTaskStoreWorkerCloseGuard(t, pg)
	})
}

func testPostgresTaskStoreRepoPrefixedIDs(t *testing.T, pg *ephemeralPG) {
	ts := newTaskStoreAs(t, pg, RoleWorker, "worker-a")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	mustCreate := func(in store.TaskCreateInput) store.Task {
		t.Helper()
		task, err := ts.Create(ctx, in)
		if err != nil {
			t.Fatalf("Create(%+v): %v", in, err)
		}
		return task
	}

	repoless := mustCreate(store.TaskCreateInput{Title: "No repo", Priority: 2})
	if !regexp.MustCompile(`^t` + shortIDSuffix).MatchString(repoless.ID) {
		t.Fatalf("repo-less id = %q, want t-<short>", repoless.ID)
	}

	// Two orgs with the same repository basename stay distinct through their [repos] keys.
	orgA := mustCreate(store.TaskCreateInput{Title: "Org A", Labels: []string{"repo:Org_A.Widgets"}})
	orgB := mustCreate(store.TaskCreateInput{Title: "Org B", Labels: []string{"repo:org-b-widgets"}})
	if !regexp.MustCompile(`^org-a-widgets` + shortIDSuffix).MatchString(orgA.ID) {
		t.Fatalf("org A id = %q, want org-a-widgets-<short>", orgA.ID)
	}
	if !regexp.MustCompile(`^org-b-widgets` + shortIDSuffix).MatchString(orgB.ID) {
		t.Fatalf("org B id = %q, want org-b-widgets-<short>", orgB.ID)
	}

	// An explicit IDPrefix wins over the repo label and is normalized.
	explicit := mustCreate(store.TaskCreateInput{Title: "Explicit", IDPrefix: "  42 Main Space!! ", Labels: []string{"repo:ignored"}})
	if !regexp.MustCompile(`^main-space` + shortIDSuffix).MatchString(explicit.ID) {
		t.Fatalf("explicit id = %q, want main-space-<short>", explicit.ID)
	}
	// A prefix with nothing usable falls back to the repo key, then t.
	unusable := mustCreate(store.TaskCreateInput{Title: "Unusable", IDPrefix: "123 ---", Labels: []string{"repo:___"}})
	if !regexp.MustCompile(`^t` + shortIDSuffix).MatchString(unusable.ID) {
		t.Fatalf("unusable-prefix id = %q, want t-<short>", unusable.ID)
	}
	// Generated IDs are valid agent names.
	herdrName := regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	for _, id := range []string{repoless.ID, orgA.ID, orgB.ID, explicit.ID, unusable.ID} {
		if !herdrName.MatchString(id) {
			t.Fatalf("generated id %q is not a valid agent name", id)
		}
	}
	long := mustCreate(store.TaskCreateInput{Title: "Long", Labels: []string{"repo:" + strings.Repeat("abcdefghij", 6)}})
	if !herdrName.MatchString(long.ID) || len(long.ID) > 32 {
		t.Fatalf("long-prefix id %q exceeds agent-name bounds", long.ID)
	}

	// Same-repo children (no repo label, or the parent's) take dotted ids and inherit the repo label.
	c1 := mustCreate(store.TaskCreateInput{Title: "Child 1", Parent: orgA.ID})
	c2 := mustCreate(store.TaskCreateInput{Title: "Child 2", Parent: orgA.ID, Labels: []string{"repo:Org_A.Widgets"}})
	if c1.ID != orgA.ID+".1" || c2.ID != orgA.ID+".2" {
		t.Fatalf("same-repo child ids = %q, %q; want %s.1, %s.2", c1.ID, c2.ID, orgA.ID, orgA.ID)
	}
	if !c1.HasLabel("repo:Org_A.Widgets") {
		t.Fatalf("same-repo child did not inherit the parent's repo label: %v", c1.Labels)
	}
	grand := mustCreate(store.TaskCreateInput{Title: "Grandchild", Parent: c1.ID})
	if grand.ID != c1.ID+".1" {
		t.Fatalf("grandchild id = %q, want %s.1", grand.ID, c1.ID)
	}
	// A cross-repo child gets its own prefix while parent_id still points at the parent.
	cross := mustCreate(store.TaskCreateInput{Title: "Cross", Parent: orgA.ID, Labels: []string{"repo:org-b-widgets"}})
	if !regexp.MustCompile(`^org-b-widgets` + shortIDSuffix).MatchString(cross.ID) {
		t.Fatalf("cross-repo child id = %q, want org-b-widgets-<short>", cross.ID)
	}
	if cross.Parent != orgA.ID || !slices.Contains(cross.ParentIDs(), orgA.ID) {
		t.Fatalf("cross-repo child parent = %q deps=%+v, want %s", cross.Parent, cross.Dependencies, orgA.ID)
	}
	// A child of a repo-less parent naming no repo stays dotted.
	rc := mustCreate(store.TaskCreateInput{Title: "Repo-less child", Parent: repoless.ID})
	if rc.ID != repoless.ID+".1" || RepoKeyFromLabels(rc.Labels) != "" {
		t.Fatalf("repo-less child = %q labels %v", rc.ID, rc.Labels)
	}

	// Primary-repo parent (no repo: label, prefix from DefaultRepoKey): a child
	// explicitly naming the primary repo still gets a dotted ID, while a child
	// naming a different repo gets that repo's prefix.
	primaryTS := newTaskStoreAs(t, pg, RoleWorker, "worker-a", func(o *TaskStoreOptions) {
		o.DefaultRepoKey = "main-ws"
	})
	primaryParent, err := primaryTS.Create(ctx, store.TaskCreateInput{Title: "Primary parent"})
	if err != nil {
		t.Fatalf("Create primary parent: %v", err)
	}
	if !regexp.MustCompile(`^main-ws`+shortIDSuffix).MatchString(primaryParent.ID) || RepoKeyFromLabels(primaryParent.Labels) != "" {
		t.Fatalf("primary parent = %q labels %v", primaryParent.ID, primaryParent.Labels)
	}
	samePrimaryChild, err := primaryTS.Create(ctx, store.TaskCreateInput{
		Title:  "Explicit primary child",
		Parent: primaryParent.ID,
		Labels: []string{"repo:main-ws"},
	})
	if err != nil {
		t.Fatalf("Create explicit primary child: %v", err)
	}
	if samePrimaryChild.ID != primaryParent.ID+".1" {
		t.Fatalf("explicit primary child id = %q, want %s.1", samePrimaryChild.ID, primaryParent.ID)
	}
	otherRepoChild, err := primaryTS.Create(ctx, store.TaskCreateInput{
		Title:  "Cross repo child of primary",
		Parent: primaryParent.ID,
		Labels: []string{"repo:org-b-widgets"},
	})
	if err != nil {
		t.Fatalf("Create cross repo child of primary: %v", err)
	}
	if !regexp.MustCompile(`^org-b-widgets` + shortIDSuffix).MatchString(otherRepoChild.ID) {
		t.Fatalf("cross repo child of primary id = %q, want org-b-widgets-<short>", otherRepoChild.ID)
	}

	// The parent filter runs in SQL (parent_id or parent-child edge), including cross-repo children.
	kids, err := ts.ListChildren(ctx, orgA.ID)
	if err != nil {
		t.Fatalf("ListChildren: %v", err)
	}
	var kidIDs []string
	for _, k := range kids {
		kidIDs = append(kidIDs, k.ID)
	}
	slices.Sort(kidIDs)
	want := []string{c1.ID, c2.ID, cross.ID}
	slices.Sort(want)
	if !slices.Equal(kidIDs, want) {
		t.Fatalf("children = %v, want %v", kidIDs, want)
	}
	found, err := ts.Search(ctx, "Cross", store.TaskFilter{ParentID: orgA.ID})
	if err != nil || len(found) != 1 || found[0].ID != cross.ID {
		t.Fatalf("Search with ParentID = %+v, %v", found, err)
	}

	// IDs are immutable: the guard trigger refuses renames even for the store's role.
	if _, err := ts.db.Pool().Exec(ctx, `UPDATE qm_core.tasks SET id = 'renamed' WHERE id = $1`, orgA.ID); err == nil {
		t.Fatalf("task id rename unexpectedly succeeded")
	}
}

func testPostgresTaskStoreIDCollisionRetry(t *testing.T, pg *ephemeralPG) {
	r := &seqRand{fill: []byte{0, 0, 1}}
	ts := newTaskStoreAs(t, pg, RoleWorker, "worker-a", func(o *TaskStoreOptions) { o.Rand = r })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	a, err := ts.Create(ctx, store.TaskCreateInput{Title: "A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	b, err := ts.Create(ctx, store.TaskCreateInput{Title: "B"})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	if a.ID != "t-00000" || b.ID != "t-11111" {
		t.Fatalf("ids = %q, %q; want t-00000 then a retried t-11111", a.ID, b.ID)
	}

	// Concurrent same-repo children (>taskIDAttempts) serialize via per-parent
	// advisory lock and never collide on dotted ids.
	const nChildren = 16
	type created struct {
		id  string
		err error
	}
	results := make(chan created, nChildren)
	for i := range nChildren {
		go func(i int) {
			c, err := ts.Create(ctx, store.TaskCreateInput{Title: fmt.Sprintf("kid %d", i), Parent: a.ID})
			results <- created{id: c.ID, err: err}
		}(i)
	}
	var ids []string
	for range nChildren {
		r := <-results
		if r.err != nil {
			t.Fatalf("concurrent child: %v", r.err)
		}
		ids = append(ids, r.id)
	}
	slices.Sort(ids)
	if got := slices.Compact(slices.Clone(ids)); len(got) != len(ids) {
		t.Fatalf("duplicate child ids: %v", ids)
	}
	for _, id := range ids {
		if !regexp.MustCompile(`^t-00000\.([1-9]|1[0-6])$`).MatchString(id) {
			t.Fatalf("unexpected child id %q", id)
		}
	}
}

func testPostgresTaskStoreRoundTripNotesLabelsDepsMemories(t *testing.T, pg *ephemeralPG) {
	ts := newTaskStoreAs(t, pg, RoleWorker, "worker-a")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	defer0 := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	task, err := ts.Create(ctx, store.TaskCreateInput{
		Title: "Wire parity", Type: "feature", Priority: 1, Description: "body",
		Design: "design", AcceptanceCriteria: "- works", Assignee: "worker-a",
		Labels: []string{"next", "repo:main", "next", " "}, DeferUntil: &defer0,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if task.Status != store.StatusOpen || task.Type != "feature" || task.Priority != 1 ||
		task.Design != "design" || task.AcceptanceCriteria != "- works" || task.Incarnation != 1 ||
		task.DeferUntil == nil || !task.DeferUntil.Equal(defer0) {
		t.Fatalf("unexpected created task: %+v", task)
	}
	if !slices.Equal(task.Labels, []string{"next", "repo:main"}) {
		t.Fatalf("labels = %v", task.Labels)
	}

	// Normalized notes keep seq/actor/timestamps and project to the newline blob.
	bodies := []string{"first note", "QUESTION: pick\nOPTIONS:\n1. A", "PR: https://example.com/pr/1"}
	for i, b := range bodies {
		n, err := ts.AddNote(ctx, task.ID, "", b)
		if err != nil {
			t.Fatalf("AddNote %d: %v", i, err)
		}
		if n.Seq != i+1 || n.Actor != "worker-a" || n.CreatedAt.IsZero() || n.ID == 0 {
			t.Fatalf("note %d = %+v", i, n)
		}
	}
	if _, err := ts.AddNote(ctx, task.ID, "", "   "); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("blank note error = %v", err)
	}
	if _, err := ts.AddNote(ctx, "missing-1", "", "x"); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("note on missing task error = %v", err)
	}
	got, err := ts.Get(ctx, task.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if want := strings.Join(bodies, "\n"); got.Notes != want {
		t.Fatalf("Notes = %q, want %q", got.Notes, want)
	}
	notes, err := ts.ListNotes(ctx, task.ID)
	if err != nil || len(notes) != 3 || store.FormatTaskNotes(notes) != got.Notes {
		t.Fatalf("ListNotes = %+v, %v", notes, err)
	}
	if !got.UpdatedAt.After(task.UpdatedAt) && !got.UpdatedAt.Equal(task.UpdatedAt) {
		t.Fatalf("updated_at went backwards")
	}

	// Concurrent appenders get gap-free unique sequence numbers.
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := ts.AddNote(ctx, task.ID, "w", fmt.Sprintf("c%d", i)); err != nil {
				t.Errorf("concurrent AddNote: %v", err)
			}
		}(i)
	}
	wg.Wait()
	notes, _ = ts.ListNotes(ctx, task.ID)
	for i, n := range notes {
		if n.Seq != i+1 {
			t.Fatalf("note seqs not contiguous: %+v", notes)
		}
	}

	// Bead wire JSON parity: core keys always present, decodes back losslessly.
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal map: %v", err)
	}
	for _, k := range []string{"id", "title", "notes", "description", "created_at", "status", "priority", "issue_type", "assignee", "labels", "parent", "updated_at", "closed_at", "close_reason", "dependencies"} {
		if _, ok := doc[k]; !ok {
			t.Errorf("wire JSON missing %q: %s", k, raw)
		}
	}
	var back store.Task
	if err := json.Unmarshal(raw, &back); err != nil || back.ID != got.ID || back.Notes != got.Notes || !slices.Equal(back.Labels, got.Labels) {
		t.Fatalf("wire JSON round trip = %+v, %v", back, err)
	}

	// Labels and dependencies.
	other, err := ts.Create(ctx, store.TaskCreateInput{Title: "Blocker"})
	if err != nil {
		t.Fatalf("Create blocker: %v", err)
	}
	if err := ts.SetLabel(ctx, task.ID, "review:required", true); err != nil {
		t.Fatalf("SetLabel on: %v", err)
	}
	if err := ts.SetLabel(ctx, task.ID, "next", false); err != nil {
		t.Fatalf("SetLabel off: %v", err)
	}
	if err := ts.AddDep(ctx, task.ID, other.ID, ""); err != nil {
		t.Fatalf("AddDep: %v", err)
	}
	if err := ts.AddDep(ctx, task.ID, other.ID, ""); err != nil {
		t.Fatalf("AddDep idempotent: %v", err)
	}
	if err := ts.AddDep(ctx, other.ID, task.ID, store.DepBlocks); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("cycle AddDep error = %v", err)
	}
	if err := ts.AddDep(ctx, task.ID, task.ID, store.DepRelated); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("self dep error = %v", err)
	}
	if err := ts.AddDep(ctx, task.ID, "nope-zzzzz", ""); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("missing target dep error = %v", err)
	}
	if err := ts.AddDep(ctx, task.ID, "external:other:abc-1", store.DepRelated); err != nil {
		t.Fatalf("external dep: %v", err)
	}
	if err := ts.AddDep(ctx, task.ID, other.ID, "bogus"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("bad dep type error = %v", err)
	}
	got, _ = ts.Get(ctx, task.ID)
	if !slices.Equal(got.Labels, []string{"repo:main", "review:required"}) {
		t.Fatalf("labels after edits = %v", got.Labels)
	}
	if len(got.Dependencies) != 2 || got.Dependencies[0] != (store.Dependency{DependsOn: other.ID, Type: store.DepBlocks}) ||
		got.Dependencies[1] != (store.Dependency{DependsOn: "external:other:abc-1", Type: store.DepRelated, IsExternal: true}) {
		t.Fatalf("dependencies = %+v", got.Dependencies)
	}

	// ready_tasks: blocked by an open blocker; ready once unblocked.
	readyIDs := func() []string {
		t.Helper()
		ready, err := ts.Ready(ctx, 0)
		if err != nil {
			t.Fatalf("Ready: %v", err)
		}
		var ids []string
		for _, r := range ready {
			ids = append(ids, r.ID)
		}
		return ids
	}
	if ids := readyIDs(); slices.Contains(ids, task.ID) || !slices.Contains(ids, other.ID) {
		t.Fatalf("ready with open blocker = %v", ids)
	}
	if err := ts.RemoveDep(ctx, task.ID, other.ID, store.DepBlocks); err != nil {
		t.Fatalf("RemoveDep: %v", err)
	}
	if err := ts.RemoveDep(ctx, task.ID, other.ID, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("RemoveDep missing error = %v", err)
	}
	if ids := readyIDs(); !slices.Contains(ids, task.ID) {
		t.Fatalf("ready after unblock = %v", ids)
	}

	// Filters: labels (AND), assignee, statuses, query, limit, Next.
	if err := ts.SetLabel(ctx, other.ID, store.LabelNext, true); err != nil {
		t.Fatalf("label next: %v", err)
	}
	next, err := ts.Next(ctx)
	if err != nil || len(next) != 1 || next[0].ID != other.ID {
		t.Fatalf("Next = %+v, %v", next, err)
	}
	byLabel, err := ts.List(ctx, store.TaskFilter{Labels: []string{"repo:main", "review:required"}})
	if err != nil || len(byLabel) != 1 || byLabel[0].ID != task.ID {
		t.Fatalf("List by labels = %+v, %v", byLabel, err)
	}
	byQuery, err := ts.Search(ctx, "100%_wire", store.TaskFilter{})
	if err != nil || len(byQuery) != 0 {
		t.Fatalf("LIKE metacharacters not escaped: %+v, %v", byQuery, err)
	}
	byQuery, err = ts.Search(ctx, "wire PAR", store.TaskFilter{Assignee: "worker-a"})
	if err != nil || len(byQuery) != 1 || byQuery[0].ID != task.ID {
		t.Fatalf("Search = %+v, %v", byQuery, err)
	}
	if _, err := ts.List(ctx, store.TaskFilter{Statuses: []string{"bogus"}}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("bad status filter error = %v", err)
	}
	limited, err := ts.List(ctx, store.TaskFilter{Limit: 1, Brief: true})
	if err != nil || len(limited) != 1 || limited[0].Notes != "" {
		t.Fatalf("limited brief list = %+v, %v", limited, err)
	}

	// Update / claim / unclaim / status.
	title, prio, design := "Renamed", 3, "new design"
	upd, err := ts.Update(ctx, task.ID, store.TaskUpdateInput{Title: &title, Priority: &prio, Design: &design, ClearDefer: true})
	if err != nil || upd.Title != title || upd.Priority != 3 || upd.Design != design || upd.DeferUntil != nil {
		t.Fatalf("Update = %+v, %v", upd, err)
	}
	newParent := other.ID
	upd, err = ts.Update(ctx, task.ID, store.TaskUpdateInput{Parent: &newParent})
	if err != nil || upd.Parent != other.ID || !slices.Contains(upd.ParentIDs(), other.ID) {
		t.Fatalf("reparent = %+v, %v", upd, err)
	}
	clear := ""
	upd, err = ts.Update(ctx, task.ID, store.TaskUpdateInput{Parent: &clear})
	if err != nil || upd.Parent != "" || len(upd.ParentIDs()) != 0 {
		t.Fatalf("clear parent = %+v, %v", upd, err)
	}
	if err := ts.Claim(ctx, other.ID, "worker-b"); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if err := ts.Claim(ctx, other.ID, "worker-c"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("Claim by another error = %v", err)
	}
	if err := ts.Claim(ctx, other.ID, "worker-b"); err != nil {
		t.Fatalf("re-Claim by holder: %v", err)
	}
	o, _ := ts.Get(ctx, other.ID)
	if o.Status != store.StatusInProgress || o.Assignee != "worker-b" {
		t.Fatalf("claimed = %+v", o)
	}
	active, _ := ts.Active(ctx)
	if len(active) != 1 || active[0].ID != other.ID {
		t.Fatalf("Active = %+v", active)
	}
	if err := ts.Unclaim(ctx, other.ID); err != nil {
		t.Fatalf("Unclaim: %v", err)
	}
	o, _ = ts.Get(ctx, other.ID)
	if o.Status != store.StatusOpen || o.Assignee != "" {
		t.Fatalf("unclaimed = %+v", o)
	}
	if err := ts.SetStatus(ctx, other.ID, store.StatusNeedsMe); err != nil {
		t.Fatalf("SetStatus needs_me: %v", err)
	}
	if err := ts.SetStatus(ctx, other.ID, store.StatusClosed); !errors.Is(err, store.ErrCloseRequiresAuthority) {
		t.Fatalf("SetStatus closed error = %v", err)
	}
	closed := store.StatusClosed
	if _, err := ts.Update(ctx, other.ID, store.TaskUpdateInput{Status: &closed}); !errors.Is(err, store.ErrCloseRequiresAuthority) {
		t.Fatalf("Update status closed error = %v", err)
	}
	if _, err := ts.Get(ctx, "missing-1"); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("Get missing error = %v", err)
	}
	pinned := true
	if _, err := ts.Update(ctx, other.ID, store.TaskUpdateInput{Pinned: &pinned}); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("qm_worker pinned update error = %v", err)
	}
	if _, err := ts.Create(ctx, store.TaskCreateInput{Title: "helper", TaskKind: store.TaskKindReviewHelper}); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("qm_worker helper create error = %v", err)
	}
	if _, err := ts.Create(ctx, store.TaskCreateInput{Title: "orphan", Parent: "missing-1"}); !errors.Is(err, store.ErrTaskNotFound) {
		t.Fatalf("missing parent error = %v", err)
	}

	// Memories.
	if err := ts.RememberMemory(ctx, "lesson", "  value one ", ""); err != nil {
		t.Fatalf("RememberMemory: %v", err)
	}
	if err := ts.RememberMemory(ctx, "lesson", "value two", "worker-z"); err != nil {
		t.Fatalf("RememberMemory upsert: %v", err)
	}
	if v, err := ts.RecallMemory(ctx, "lesson"); err != nil || v != "value two" {
		t.Fatalf("RecallMemory = %q, %v", v, err)
	}
	mems, err := ts.ListMemories(ctx)
	if err != nil || len(mems) != 1 || mems[0].UpdatedBy != "worker-z" {
		t.Fatalf("ListMemories = %+v, %v", mems, err)
	}
	if err := ts.DeleteMemory(ctx, "lesson"); err != nil {
		t.Fatalf("DeleteMemory: %v", err)
	}
	if _, err := ts.RecallMemory(ctx, "lesson"); !errors.Is(err, store.ErrMemoryNotFound) {
		t.Fatalf("Recall deleted error = %v", err)
	}
	if err := ts.DeleteMemory(ctx, "lesson"); !errors.Is(err, store.ErrMemoryNotFound) {
		t.Fatalf("Delete missing error = %v", err)
	}
	if err := ts.RememberMemory(ctx, "k", " ", ""); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("blank memory error = %v", err)
	}
}

func testPostgresTaskStoreWorkerCloseGuard(t *testing.T, pg *ephemeralPG) {
	ts := newTaskStoreAs(t, pg, RoleWorker, "worker-a")
	authDB := pg.openRole(t, RoleAuthority)
	authTS, err := NewTaskStore(authDB, TaskStoreOptions{Actor: "authority"})
	if err != nil {
		t.Fatalf("NewTaskStore authority: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	parent, err := ts.Create(ctx, store.TaskCreateInput{Title: "Parent"})
	if err != nil {
		t.Fatalf("Create parent: %v", err)
	}
	child, err := ts.Create(ctx, store.TaskCreateInput{Title: "Child", Parent: parent.ID})
	if err != nil {
		t.Fatalf("Create child: %v", err)
	}

	// qm_worker cannot close, spoof close columns, or drop the guard, even with raw SQL.
	for _, sql := range []string{
		`UPDATE qm_core.tasks SET status = 'closed' WHERE id = $1`,
		`UPDATE qm_core.tasks SET status = 'closed', closed_at = now() WHERE id = $1`,
		`UPDATE qm_core.tasks SET close_reason = 'spoof' WHERE id = $1`,
		`DELETE FROM qm_core.tasks WHERE id = $1`,
	} {
		if _, err := ts.db.Pool().Exec(ctx, sql, child.ID); err == nil {
			t.Fatalf("qm_worker raw statement succeeded: %s", sql)
		}
	}
	for _, sql := range []string{
		`DROP TRIGGER trg_tasks_guard_lifecycle ON qm_core.tasks`,
		`ALTER TABLE qm_core.tasks DISABLE ROW LEVEL SECURITY`,
		`INSERT INTO qm_core.tasks (id, title, status) VALUES ('t-raw01', 'x', 'closed')`,
	} {
		if _, err := ts.db.Pool().Exec(ctx, sql); err == nil {
			t.Fatalf("qm_worker raw statement succeeded: %s", sql)
		}
	}
	if got, _ := ts.Get(ctx, child.ID); got.Status != store.StatusOpen {
		t.Fatalf("child status after refused closes = %q", got.Status)
	}

	// mapPGError turns the guard's refusal into ErrCloseRequiresAuthority.
	_, rawErr := authDB.Pool().Exec(ctx, `UPDATE qm_core.tasks SET status = 'closed', close_admissions = 1, closed_at = now() WHERE id = $1`, child.ID)
	if !errors.Is(mapPGError(rawErr, "close"), store.ErrCloseRequiresAuthority) {
		t.Fatalf("authority close without proof mapped to %v", mapPGError(rawErr, "close"))
	}

	before := time.Now().Add(-time.Minute)
	closeAsAuthority(t, ctx, authDB, child.ID)

	got, err := ts.Get(ctx, child.ID)
	if err != nil || got.Status != store.StatusClosed || got.ClosedAt.IsZero() || got.CloseReason != "done" || got.CloseAdmissions != 1 {
		t.Fatalf("closed child = %+v, %v", got, err)
	}
	title := "edit closed"
	if _, err := ts.Update(ctx, child.ID, store.TaskUpdateInput{Title: &title}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("update closed error = %v", err)
	}
	if err := ts.Claim(ctx, child.ID, ""); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("claim closed error = %v", err)
	}
	if err := ts.Reopen(ctx, child.ID, "", "again"); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("worker reopen error = %v", err)
	}
	if err := ts.Reopen(ctx, parent.ID, "", ""); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("reopen open task error = %v", err)
	}
	// Notes and labels on a closed task are still recorded without touching close state.
	if _, err := ts.AddNote(ctx, child.ID, "", "post-close note"); err != nil {
		t.Fatalf("note on closed task: %v", err)
	}
	if err := ts.SetLabel(ctx, child.ID, "rolling-out", true); err != nil {
		t.Fatalf("label on closed task: %v", err)
	}
	got, _ = ts.Get(ctx, child.ID)
	if got.Status != store.StatusClosed || got.Notes != "post-close note" || !got.HasLabel("rolling-out") {
		t.Fatalf("closed child after note/label = %+v", got)
	}

	// Default lists (and an all-whitespace Statuses slice) hide closed tasks;
	// children and ClosedAfter include them.
	nonClosed, _ := ts.NonClosed(ctx)
	for _, task := range nonClosed {
		if task.ID == child.ID {
			t.Fatalf("NonClosed includes closed task")
		}
	}
	blankStatuses, err := ts.List(ctx, store.TaskFilter{Statuses: []string{" ", ""}})
	if err != nil {
		t.Fatalf("List blank statuses: %v", err)
	}
	for _, task := range blankStatuses {
		if task.ID == child.ID {
			t.Fatalf("all-whitespace Statuses leaked closed task")
		}
	}
	kids, _ := ts.ListChildren(ctx, parent.ID)
	if len(kids) != 1 || kids[0].ID != child.ID {
		t.Fatalf("ListChildren = %+v", kids)
	}
	recent, err := ts.List(ctx, store.TaskFilter{IncludeClosed: true, ClosedAfter: before})
	if err != nil || len(recent) != 1 || recent[0].ID != child.ID {
		t.Fatalf("ClosedAfter list = %+v, %v", recent, err)
	}

	// The authority role may reopen; the guard bumps the incarnation.
	if err := authTS.Reopen(ctx, child.ID, "", "needs more work"); err != nil {
		t.Fatalf("authority reopen: %v", err)
	}
	got, _ = ts.Get(ctx, child.ID)
	if got.Status != store.StatusOpen || got.Incarnation != 2 || !got.ClosedAt.IsZero() || got.CloseReason != "" ||
		!strings.HasSuffix(got.Notes, "Reopened: needs more work") {
		t.Fatalf("reopened child = %+v", got)
	}
}

func TestMapPGErrorAndPrefixHelpers(t *testing.T) {
	cases := []struct {
		err     error
		want    error
		notWant error
	}{
		{&pgconn.PgError{Code: "42501", Message: "wait_authority: direct non-closed -> closed transition forbidden"}, store.ErrCloseRequiresAuthority, nil},
		{&pgconn.PgError{Code: "42501", Message: "wait_authority: direct closed insert forbidden for role qm_worker"}, store.ErrCloseRequiresAuthority, nil},
		{&pgconn.PgError{Code: "42501", Message: "wait_authority: closed insert requires close_admissions > 0"}, store.ErrCloseRequiresAuthority, nil},
		{&pgconn.PgError{Code: "42501", Message: "wait_authority: close transition requires non-null closed_at"}, store.ErrCloseRequiresAuthority, nil},
		{&pgconn.PgError{Code: "42501", Message: "wait_authority: missing close_proof for task t-1 incarnation 1"}, store.ErrCloseRequiresAuthority, nil},
		{&pgconn.PgError{Code: "42501", Message: "wait_authority: reopen of closed task t-1 requires qm_authority"}, store.ErrUnauthorized, store.ErrCloseRequiresAuthority},
		{&pgconn.PgError{Code: "42501", Message: "wait_authority: updating closed task t-1 requires qm_authority"}, store.ErrUnauthorized, store.ErrCloseRequiresAuthority},
		{&pgconn.PgError{Code: "42501", Message: "wait_authority: cannot change incarnation while task t-1 remains closed"}, store.ErrUnauthorized, store.ErrCloseRequiresAuthority},
		{&pgconn.PgError{Code: "42501", Message: "wait_authority: close_admissions change on task t-1 requires qm_authority"}, store.ErrUnauthorized, store.ErrCloseRequiresAuthority},
		{&pgconn.PgError{Code: "42501", Message: "permission denied for table tasks"}, store.ErrUnauthorized, store.ErrCloseRequiresAuthority},
		{&pgconn.PgError{Code: "23505"}, store.ErrConflict, nil},
		{&pgconn.PgError{Code: "23503"}, store.ErrTaskNotFound, nil},
		{&pgconn.PgError{Code: "23514"}, store.ErrInvalidInput, nil},
		{&pgconn.PgError{Code: "40001"}, store.ErrBusy, nil},
		{&pgconn.PgError{Code: "08006"}, store.ErrUnavailable, nil},
	}
	for _, tc := range cases {
		got := mapPGError(tc.err, "op")
		if !errors.Is(got, tc.want) {
			t.Errorf("mapPGError(%v) = %v, want %v", tc.err, got, tc.want)
		}
		if tc.notWant != nil && errors.Is(got, tc.notWant) {
			t.Errorf("mapPGError(%v) = %v, must not match %v", tc.err, got, tc.notWant)
		}
	}
	if mapPGError(nil, "op") != nil {
		t.Fatalf("mapPGError(nil) != nil")
	}
	for _, tc := range []struct{ explicit, repo, want string }{
		{"", "", "t"},
		{"", "Org_A.Widgets", "org-a-widgets"},
		{"Work", "repo", "work"},
		{"999", "", "t"},
		{"", "-x-", "x"},
	} {
		if got := idPrefix(tc.explicit, tc.repo); got != tc.want {
			t.Errorf("idPrefix(%q, %q) = %q, want %q", tc.explicit, tc.repo, got, tc.want)
		}
	}
	if got := RepoKeyFromLabels([]string{"next", "repo:", "repo: main "}); got != "main" {
		t.Fatalf("RepoKeyFromLabels = %q", got)
	}
}
