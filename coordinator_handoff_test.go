package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeHandoffStore is a scratch Tasks database for handoff tests.
type fakeHandoffStore struct {
	tasks   map[string]*Task
	order   []string
	creates int
	updates int
	notes   map[string][]string
}

func newFakeHandoffStore() *fakeHandoffStore {
	return &fakeHandoffStore{tasks: map[string]*Task{}, notes: map[string][]string{}}
}

func (f *fakeHandoffStore) add(b Task) {
	f.tasks[b.ID] = &b
	f.order = append(f.order, b.ID)
}

func (f *fakeHandoffStore) env(obs handoffObservation, now time.Time) coordinatorHandoffEnv {
	return coordinatorHandoffEnv{
		observe: func(time.Time) handoffObservation { return obs },
		open: func() ([]Task, error) {
			var all []Task
			for _, id := range f.order {
				all = append(all, *f.tasks[id])
			}
			return newestHandoffTasks(all), nil
		},
		create: func(o TaskCreateOpts) (Task, error) {
			f.creates++
			b := Task{ID: fmt.Sprintf("qm-h%d", f.creates), Title: o.Title, Description: o.Description,
				Status: StatusOpen, Priority: o.Priority, Type: o.Type, Labels: o.Labels, CreatedAt: now, UpdatedAt: now}
			f.add(b)
			return b, nil
		},
		update: func(id, title, desc string) error {
			b, ok := f.tasks[id]
			if !ok {
				return errTaskNotFound
			}
			f.updates++
			b.Title, b.Description, b.UpdatedAt = title, desc, now
			return nil
		},
		setStatus: func(id, status string) error {
			b, ok := f.tasks[id]
			if !ok {
				return errTaskNotFound
			}
			b.Status = status
			return nil
		},
		note: func(id, text string) error {
			f.notes[id] = append(f.notes[id], text)
			return nil
		},
		now: func() time.Time { return now },
	}
}

var handoffNow = time.Date(2026, 3, 4, 15, 0, 0, 0, time.UTC)

func handoffCfg() Config {
	return Config{CoordinatorName: "quartermaster", CoordinatorAgent: "claude", BranchPrefix: "qm/"}
}

// handoffObservationFixture is live state with one of everything Part A
// lists, plus things it must leave out.
func handoffObservationFixture() handoffObservation {
	due := handoffNow.Add(6 * time.Hour)
	return handoffObservation{
		Threads: []Thread{
			{Task: Task{ID: "qm-n1", Title: "Pick a cache size", Status: StatusNeedsMe,
				Notes: "started on the cache\nQUESTION: Which cache size? Recommendation: 2 — fits the budget\nOPTIONS:\n1. 64 MiB\n2. 128 MiB\nCLASS: 3 — config change"},
				Agent: &Agent{Name: "qm-n1", Kind: "claude", Status: "idle"}},
			{Task: Task{ID: "qm-r1", Title: "Rotate a test key", Status: StatusNeedsMe,
				Notes: "RUN: make rotate-test-key\nneeds a hardware token"}},
			{Task: Task{ID: "qm-p1", Title: "Add retries", Status: StatusInProgress},
				Agent: &Agent{Name: "qm-p1", Kind: "pi", Status: "idle"},
				PR:    &PR{Number: 12, Title: "Add retries to the fetcher", URL: "https://example.test/o/r/pull/12", State: "OPEN", ReviewDecision: "APPROVED", MergeState: "BLOCKED"}},
			{Task: Task{ID: "qm-c1", Title: "Tidy logging", Status: StatusInProgress},
				PR: &PR{Number: 13, Title: "Tidy logging", URL: "https://example.test/o/r/pull/13", State: "OPEN", ReviewDecision: "CHANGES_REQUESTED"}},
			{Task: Task{ID: "qm-d1", Title: "Draft idea", Status: StatusInProgress},
				PR: &PR{Number: 14, URL: "https://example.test/o/r/pull/14", State: "OPEN", IsDraft: true, ReviewDecision: "APPROVED"}},
			{Task: Task{ID: "qm-o1", Title: "Unreviewed change", Status: StatusInProgress},
				PR: &PR{Number: 15, URL: "https://example.test/o/r/pull/15", State: "OPEN", ReviewDecision: "REVIEW_REQUIRED"}},
			{Task: Task{ID: "qm-w1", Title: "Write the parser", Status: StatusInProgress},
				Agent: &Agent{Name: "qm-w1", Kind: "codex", Status: "working"}},
			{Task: Task{ID: "qm-h9", Title: "Coordinator handoff 2026-03-03", Status: StatusNeedsMe, Labels: []string{labelCoordinatorHandoff}}},
		},
		Agents: map[string]Agent{"quartermaster": {Name: "quartermaster", Kind: "pi", Status: "idle"}},
		Inbox: []InboxItem{
			{Event: Event{Task: "qm-p1", Kind: EventReady, Summary: "PR #12 is ready to merge", At: handoffNow.Add(-2 * time.Hour)}, File: "1-qm-p1-ready_to_merge.json"},
			{Event: Event{Task: "qm-h9", Kind: EventNeedsYou, Summary: "handoff waiting", At: handoffNow.Add(-time.Hour)}, File: "2-qm-h9-needs_you.json"},
		},
		Schedules: []ScheduleSummary{
			{Name: "weekly-deps", Enabled: true, Cadence: "every 168h", NextDueAt: &due, ActiveTask: "qm-s1", ActiveStatus: StatusInProgress},
			{Name: "paused-sweep", Enabled: false, Cadence: "every 24h", ActiveTask: "qm-s2", ActiveStatus: StatusOpen},
			{Name: "daily-report", Enabled: true, Cadence: "cron 0 9 * * *"},
		},
		Worktrees: []HandoffWorktree{{Repo: "/src/app", Path: "/src/wt/qm-old1", Branch: "qm/qm-old1-done-thing", Task: "qm-old1"}},
	}
}

func TestBuildCoordinatorHandoffState(t *testing.T) {
	// qm-h9 is not in skip: its coordinator-handoff label is enough.
	st := buildCoordinatorHandoffState(handoffObservationFixture(), nil)

	var needs []string
	for _, n := range st.NeedsMe {
		needs = append(needs, n.Task+": "+n.Question)
	}
	want := []string{
		"qm-n1: QUESTION: Which cache size? Recommendation: 2 — fits the budget",
		"qm-r1: RUN: make rotate-test-key",
	}
	if !slices.Equal(needs, want) {
		t.Errorf("needs_me = %q, want %q", needs, want)
	}
	if len(st.Inbox) != 1 || st.Inbox[0].Task != "qm-p1" {
		t.Errorf("inbox = %+v, want only qm-p1 (the handoff task's own item is left out)", st.Inbox)
	}
	var prs []string
	for _, p := range st.PRs {
		prs = append(prs, fmt.Sprintf("%s #%d %s", p.Task, p.Number, p.Status))
	}
	if want := []string{"qm-p1 #12 approved", "qm-c1 #13 changes requested"}; !slices.Equal(prs, want) {
		t.Errorf("PRs = %q, want %q (drafts and unreviewed PRs are left out)", prs, want)
	}
	var workers []string
	for _, w := range st.Workers {
		workers = append(workers, w.Task+" "+w.Kind+" "+w.Status+": "+w.WaitingOn)
	}
	wantWorkers := []string{
		"qm-n1 claude idle: the operator's answer",
		"qm-p1 pi idle: review on PR #12",
		"qm-w1 codex working: nothing: it is working",
	}
	if !slices.Equal(workers, wantWorkers) {
		t.Errorf("workers = %q, want %q", workers, wantWorkers)
	}
	if len(st.Schedules) != 1 || st.Schedules[0].Name != "weekly-deps" || st.Schedules[0].ActiveTask != "qm-s1" {
		t.Errorf("schedules = %+v, want only weekly-deps (paused or without an active task are left out)", st.Schedules)
	}
	if len(st.Worktrees) != 1 || st.Worktrees[0].Task != "qm-old1" {
		t.Errorf("worktrees = %+v", st.Worktrees)
	}
	for _, w := range st.Workers {
		if w.Task == "qm-h9" {
			t.Error("the handoff task itself is listed as a worker")
		}
	}

	// Empty state marshals as empty lists, not null.
	empty, _ := json.Marshal(buildCoordinatorHandoffState(handoffObservation{}, nil))
	if strings.Contains(string(empty), "null") {
		t.Errorf("empty state has nulls: %s", empty)
	}
}

func TestHandoffQuestion(t *testing.T) {
	for notes, want := range map[string]string{
		"":                                    "(no question noted)",
		"Should the job run hourly or daily?": "Should the job run hourly or daily?",
		"CRITICAL: drops a table\nQUESTION: Drop the old table? Recommendation: 2 — keep it\nOPTIONS:\n1. Drop\n2. Keep\nCLASS: 8 — prod delete": "[critical] QUESTION: Drop the old table? Recommendation: 2 — keep it",
		"RUN: make login\nneeds a browser": "RUN: make login",
	} {
		if got := handoffQuestion(notes); got != want {
			t.Errorf("handoffQuestion(%q) = %q, want %q", notes, got, want)
		}
	}
	long := "QUESTION: " + strings.Repeat("word ", 80)
	if got := handoffQuestion(long); len(got) > handoffLineLimit+len("…") || strings.Contains(got, "\n") {
		t.Errorf("question not cut to one short line: %q", got)
	}
}

func TestNewestHandoffTasks(t *testing.T) {
	t0 := handoffNow
	got := newestHandoffTasks([]Task{
		{ID: "qm-a", Status: StatusNeedsMe, Labels: []string{labelCoordinatorHandoff}, UpdatedAt: t0},
		{ID: "qm-b", Status: StatusInProgress, Labels: []string{labelCoordinatorHandoff}, UpdatedAt: t0.Add(time.Hour)},
		{ID: "qm-c", Status: StatusClosed, Labels: []string{labelCoordinatorHandoff}, UpdatedAt: t0.Add(2 * time.Hour)},
		{ID: "qm-d", Status: StatusNeedsMe, UpdatedAt: t0.Add(3 * time.Hour)},
	})
	var ids []string
	for _, b := range got {
		ids = append(ids, b.ID)
	}
	if !slices.Equal(ids, []string{"qm-b", "qm-a"}) {
		t.Fatalf("open handoff tasks = %v, want [qm-b qm-a]", ids)
	}
}

func TestClosedTaskWorktrees(t *testing.T) {
	closed := []Task{{ID: "qm-old1", Title: "Done thing", Status: StatusClosed}, {ID: "qm-old2", Title: "Reopened later", Status: StatusClosed}}
	active := []Task{{ID: "qm-live", Title: "Live work", Status: StatusInProgress}}
	gone := branchFor("qm/", closed[0])
	wts := []Worktree{
		{Branch: "main", Path: "/src/app", Linked: false},
		{Branch: gone, Path: "/src/wt/old1", Linked: true},
		{Branch: branchFor("qm/", active[0]), Path: "/src/wt/live", Linked: true},
		{Branch: branchFor("qm/", closed[1]), Path: "/src/wt/old2", Linked: true},
		{Branch: "qm/unrelated", Path: "/src/wt/other", Linked: true},
	}
	// qm-old2's branch is the PR head the ticker recorded for an active task.
	heads := map[string]string{branchFor("qm/", closed[1]): "qm-live"}
	got := closedTaskWorktrees("qm/", "/src/app", wts, closed, active, heads)
	if len(got) != 1 || got[0].Task != "qm-old1" || got[0].Path != "/src/wt/old1" || got[0].Branch != gone {
		t.Fatalf("leftover worktrees = %+v, want only /src/wt/old1 for qm-old1", got)
	}
}

const handoffNotesV1 = `### Asked the operator, not on any task
1. Whether to rotate the staging signing key this week; no answer yet.
2. Offered to draft release notes for the next tag; not answered.

### Loose ends
- The scratch branch try-cache can go once qm-n1 lands.
`

const handoffNotesV2 = "Only one thing left: the release notes offer still stands.\n"

// The first handoff creates one needs_me task and the record; the second
// updates both instead of creating more.
func TestCoordinatorHandoffCreatesThenUpdatesOneTask(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	store := newFakeHandoffStore()
	cfg := handoffCfg()

	res, err := recordCoordinatorHandoff(cfg, store.env(handoffObservationFixture(), handoffNow), handoffNotesV1, "context is long")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created || res.Revision != 1 || store.creates != 1 || len(store.tasks) != 1 {
		t.Fatalf("first handoff: created=%v revision=%d creates=%d task=%d", res.Created, res.Revision, store.creates, len(store.tasks))
	}
	b := *store.tasks[res.Task]
	if b.Status != StatusNeedsMe || !b.HasLabel(labelCoordinatorHandoff) || b.Title != "Coordinator handoff 2026-03-04" {
		t.Fatalf("task = %+v", b)
	}
	for _, want := range []string{
		"## Part A: live state",
		"### Waiting on the operator (needs_me)",
		"1. qm-n1 Pick a cache size: QUESTION: Which cache size?",
		"2. qm-r1 Rotate a test key: RUN: make rotate-test-key",
		"### Unhandled inbox items",
		"- qm-p1 ready_to_merge, 2h ago: PR #12 is ready to merge",
		"### Open PRs reviewed or ready, not merged",
		"- qm-p1 PR #12 approved: Add retries to the fetcher https://example.test/o/r/pull/12",
		"- qm-c1 PR #13 changes requested",
		"### Active workers",
		"- qm-w1 (codex working) Write the parser: waiting on nothing: it is working",
		"### Schedules skipped by an active task",
		"- weekly-deps (every 168h): its run due 2026-03-04T21:00:00Z is skipped while qm-s1 is in_progress",
		"### Worktrees left behind by closed tasks",
		"- /src/wt/qm-old1 (qm/qm-old1-done-thing): qm-old1 is closed",
		"Reason: context is long",
		"## Part B: from the outgoing coordinator\n\n" + handoffNotesV1,
		"## Acceptance",
	} {
		if !strings.Contains(b.Description, want) {
			t.Errorf("description lacks %q:\n%s", want, b.Description)
		}
	}
	if strings.Contains(b.Description, "qm-h9") {
		t.Errorf("description lists another handoff task:\n%s", b.Description)
	}
	if got := acceptanceCriteria(b.Description); len(got) != 3 {
		t.Errorf("acceptance criteria = %q, want 3", got)
	}
	if len(store.notes[res.Task]) != 1 || !strings.Contains(store.notes[res.Task][0], "/quit") {
		t.Errorf("notes = %q, want one naming the pi coordinator's /quit", store.notes[res.Task])
	}

	path := coordinatorHandoffPath()
	if path != filepath.Join(stateDir(), "handoffs", "coordinator.json") || res.RecordPath != path {
		t.Fatalf("record path %q / %q", path, res.RecordPath)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("record mode %v, want 0600", fi.Mode().Perm())
	}
	rec, ok, err := loadCoordinatorHandoff()
	if err != nil || !ok {
		t.Fatalf("load: %v %v", ok, err)
	}
	if rec.Version != coordinatorHandoffSchemaVersion || rec.Task != res.Task || rec.Revision != 1 || rec.Notes != handoffNotesV1 || rec.Kind != "pi" {
		t.Fatalf("record = %+v", rec)
	}
	if !slices.Equal(rec.NextCommands, []string{"/quit", "quartermaster coordinator"}) {
		t.Errorf("next commands = %q", rec.NextCommands)
	}

	// The ticker now sees the handoff task itself as a needs_me thread.
	obs := handoffObservationFixture()
	obs.Threads = append(obs.Threads, Thread{Task: b})
	obs.Inbox = append(obs.Inbox, InboxItem{Event: Event{Task: b.ID, Kind: EventNeedsYou, Summary: "handoff", At: handoffNow}, File: "3.json"})
	later := handoffNow.Add(26 * time.Hour)
	res2, err := recordCoordinatorHandoff(cfg, store.env(obs, later), handoffNotesV2, "")
	if err != nil {
		t.Fatal(err)
	}
	if res2.Created || res2.Task != res.Task || res2.Revision != 2 {
		t.Fatalf("second handoff: created=%v task=%s revision=%d", res2.Created, res2.Task, res2.Revision)
	}
	if store.creates != 1 || store.updates != 1 || len(store.tasks) != 1 {
		t.Fatalf("second handoff made tasks: creates=%d updates=%d task=%d", store.creates, store.updates, len(store.tasks))
	}
	b = *store.tasks[res.Task]
	if b.Title != "Coordinator handoff 2026-03-05" || !strings.Contains(b.Description, handoffNotesV2) || strings.Contains(b.Description, "rotate the staging") {
		t.Fatalf("updated task:\n%s\n%s", b.Title, b.Description)
	}
	for _, n := range res2.Handoff.State.NeedsMe {
		if n.Task == res.Task {
			t.Error("the handoff lists its own task as waiting on the operator")
		}
	}
	for _, it := range res2.Handoff.State.Inbox {
		if it.Task == res.Task {
			t.Error("the handoff lists its own task's inbox item")
		}
	}
	rec, _, _ = loadCoordinatorHandoff()
	if rec.Revision != 2 || rec.Task != res.Task || !rec.CreatedAt.Equal(handoffNow) || !rec.UpdatedAt.Equal(later) {
		t.Fatalf("updated record = %+v", rec)
	}
	if len(rec.History) != 1 || rec.History[0].Revision != 1 || rec.History[0].Notes != handoffNotesV1 || rec.History[0].Reason != "context is long" {
		t.Fatalf("history = %+v", rec.History)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("handoffs dir holds %d entries, want only coordinator.json", len(entries))
	}
}

func TestCoordinatorHandoffEmptyNotesAndReopenedTask(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	store := newFakeHandoffStore()
	// A handoff task the incoming coordinator already picked up, and an older
	// stray one: the newest is updated and put back to needs_me.
	store.add(Task{ID: "qm-h1", Title: "Coordinator handoff 2026-03-01", Status: StatusNeedsMe, Labels: []string{labelCoordinatorHandoff}, UpdatedAt: handoffNow.Add(-72 * time.Hour)})
	store.add(Task{ID: "qm-h2", Title: "Coordinator handoff 2026-03-03", Status: StatusInProgress, Labels: []string{labelCoordinatorHandoff}, UpdatedAt: handoffNow.Add(-time.Hour)})

	res, err := recordCoordinatorHandoff(handoffCfg(), store.env(handoffObservation{}, handoffNow), " \n", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Created || res.Task != "qm-h2" || store.creates != 0 {
		t.Fatalf("got task %s created=%v creates=%d, want qm-h2 updated", res.Task, res.Created, store.creates)
	}
	b := store.tasks["qm-h2"]
	if b.Status != StatusNeedsMe {
		t.Errorf("status %s, want needs_me", b.Status)
	}
	if !strings.Contains(b.Description, "## Part B: from the outgoing coordinator\n\nnone supplied\n") {
		t.Errorf("empty notes not recorded as none supplied:\n%s", b.Description)
	}
	if !strings.Contains(b.Description, "### Waiting on the operator (needs_me)\n\nnone\n") {
		t.Errorf("empty section not marked none:\n%s", b.Description)
	}
	if res.Handoff.Revision != 1 {
		t.Errorf("revision %d: a record for another task does not carry over", res.Handoff.Revision)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "also open: qm-h1") {
		t.Errorf("warnings = %q", res.Warnings)
	}
	// The coordinator kind falls back to config when its agent is not seen.
	if res.NextCommands[0] != "/exit" {
		t.Errorf("next = %q", res.NextCommands)
	}
}

func TestCoordinatorHandoffKeepsGoingWhenStateIsPartial(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	store := newFakeHandoffStore()
	obs := handoffObservation{Warnings: []string{"threads: herdr agent list: connection refused"}}
	res, err := recordCoordinatorHandoff(handoffCfg(), store.env(obs, handoffNow), "notes", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(store.tasks[res.Task].Description, "### Gather warnings (Part A may be incomplete)\n\n- threads: herdr agent list: connection refused\n") {
		t.Errorf("warning not in the description:\n%s", store.tasks[res.Task].Description)
	}
}

func TestCoordinatorHandoffCmd(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	store := newFakeHandoffStore()
	env := store.env(handoffObservation{}, handoffNow)
	cfg := handoffCfg()

	for _, o := range []coordinatorHandoffOpts{
		{Handoff: true, Show: true},
		{NotesFile: "notes.md"},
		{Show: true, NotesFile: "notes.md"},
		{Show: true, Reason: "why"},
	} {
		if err := coordinatorHandoffCmd(cfg, env, o, strings.NewReader(""), &bytes.Buffer{}); err == nil {
			t.Errorf("%+v: no usage error", o)
		}
	}
	var out bytes.Buffer
	if err := coordinatorHandoffCmd(cfg, env, coordinatorHandoffOpts{Show: true}, nil, &out); err == nil || !errors.Is(err, errCoordinatorHandoff) {
		t.Errorf("show with no record: %v", err)
	}
	if store.creates != 0 {
		t.Fatal("a usage error created a task")
	}

	// Notes from stdin, text output.
	out.Reset()
	if err := coordinatorHandoffCmd(cfg, env, coordinatorHandoffOpts{Handoff: true, NotesFile: "-"}, strings.NewReader("from stdin\n"), &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Coordinator handoff recorded in qm-h1 (created, revision 1).", "Part B: 1 line(s) of notes.", "1. Exit the old coordinator: /exit in its pane", "2. Start the next one:       quartermaster coordinator", "read qm-h1 before answering"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if !strings.Contains(store.tasks["qm-h1"].Description, "from stdin\n") {
		t.Error("stdin notes not in the description")
	}

	// Notes from a file, JSON output.
	notes := filepath.Join(t.TempDir(), "notes.md")
	if err := os.WriteFile(notes, []byte(handoffNotesV1), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := coordinatorHandoffCmd(cfg, env, coordinatorHandoffOpts{Handoff: true, NotesFile: notes, Reason: "fresh start", JSON: true}, nil, &out); err != nil {
		t.Fatal(err)
	}
	var res CoordinatorHandoffResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("%v:\n%s", err, out.String())
	}
	if res.Task != "qm-h1" || res.Created || res.Revision != 2 || res.Handoff.Notes != handoffNotesV1 || res.Handoff.Reason != "fresh start" {
		t.Fatalf("result = %+v", res)
	}

	// show prints the latest record.
	out.Reset()
	if err := coordinatorHandoffCmd(cfg, env, coordinatorHandoffOpts{Show: true}, nil, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"qm-h1: Coordinator handoff 2026-03-04", "Reason: fresh start", handoffNotesV1, "1 earlier revision(s)", "Next: /exit in the old coordinator's pane, then `quartermaster coordinator`."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("show lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := coordinatorHandoffCmd(cfg, env, coordinatorHandoffOpts{Show: true, JSON: true}, nil, &out); err != nil {
		t.Fatal(err)
	}
	var rec CoordinatorHandoff
	if err := json.Unmarshal(out.Bytes(), &rec); err != nil || rec.Task != "qm-h1" || rec.Revision != 2 {
		t.Fatalf("show --json = %+v, %v", rec, err)
	}
}

// However much state there is, the description fits in one bd argument
// (Linux caps one at 128 KiB) and every item stays in the record.
func TestCoordinatorHandoffDescriptionIsBounded(t *testing.T) {
	long := strings.Repeat("x", 1000)
	due := handoffNow
	var st CoordinatorHandoffState
	for i := range 200 {
		id := fmt.Sprintf("qm-%d", i)
		st.NeedsMe = append(st.NeedsMe, HandoffNeedsMe{Task: id, Title: long, Question: shortTitle(long, handoffLineLimit)})
		st.Inbox = append(st.Inbox, HandoffInboxItem{Task: id, Kind: "needs_you", Summary: long, At: handoffNow})
		st.PRs = append(st.PRs, HandoffPR{Task: id, Number: i, Title: long, URL: "https://example.test/o/r/pull/" + strconv.Itoa(i), Status: "approved"})
		st.Workers = append(st.Workers, HandoffWorker{Task: id, Title: long, Kind: "claude", Status: "idle", WaitingOn: "review on PR #1", State: "review · PR #1 approved · L4"})
		st.Schedules = append(st.Schedules, HandoffSchedule{Name: id, Cadence: "every 1h", NextDueAt: &due, ActiveTask: id, ActiveStatus: StatusOpen})
		st.Worktrees = append(st.Worktrees, HandoffWorktree{Path: "/src/wt/" + id, Branch: "qm/" + id, Task: id})
	}
	rec := CoordinatorHandoff{Revision: 1, UpdatedAt: handoffNow, Coordinator: "quartermaster", State: st,
		Notes: strings.Repeat("n", handoffMaxNotes), Warnings: []string{long, long}}
	desc := renderCoordinatorHandoff(rec, "/state/handoffs/coordinator.json")
	if len(desc) > 100<<10 {
		t.Fatalf("description is %d bytes", len(desc))
	}
	if n := strings.Count(desc, "- … and 160 more in the record"); n != 6 {
		t.Errorf("%d sections say how many more the record holds, want all 6", n)
	}
	if !strings.Contains(desc, "40. qm-39 ") || strings.Contains(desc, "41. qm-40 ") {
		t.Error("the numbered needs_me list is not capped at 40")
	}
}

func TestReadHandoffNotes(t *testing.T) {
	if got, err := readHandoffNotes("", strings.NewReader("ignored")); got != "" || err != nil {
		t.Errorf("no path read %q, %v", got, err)
	}
	if _, err := readHandoffNotes("-", strings.NewReader(strings.Repeat("x", handoffMaxNotes+1))); err == nil {
		t.Error("oversized notes accepted")
	}
	if _, err := readHandoffNotes("-", strings.NewReader("a\x00b")); err == nil {
		t.Error("NUL in notes accepted")
	}
	if _, err := readHandoffNotes(filepath.Join(t.TempDir(), "missing"), nil); err == nil {
		t.Error("missing notes file accepted")
	}
}

// fakeHandoffTools puts a herdr and a bd that log their calls on PATH. herdr
// lists a running coordinator and one worker; bd lists one needs_me task, one
// in-progress task and a closed task whose worktree is left behind.
func fakeHandoffTools(t *testing.T) (dir string, cfg Config) {
	t.Helper()
	dir = t.TempDir()
	repo := filepath.Join(dir, "repo")
	cfg = Config{Repo: repo, TasksDir: filepath.Join(dir, "beads"), BranchPrefix: "qm/", CoordinatorName: "quartermaster",
		CoordinatorAgent: "claude", Forge: forgeNone, HerdrSocket: filepath.Join(dir, "herdr.sock")}
	for _, d := range []string{repo, cfg.TasksDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := Task{ID: "qm-old1", Title: "Done thing", Status: StatusClosed}
	herdr := `#!/bin/sh
echo "$*" >> "` + filepath.Join(dir, "herdr.log") + `"
case "$1 $2" in
"agent list") echo '{"result":{"agents":[{"name":"quartermaster","agent":"pi","agent_status":"idle","pane_id":"w1:p1","workspace_id":"w1"},{"name":"qm-w1","agent":"claude","agent_status":"working","pane_id":"w2:p1","workspace_id":"w2"}]}}' ;;
"worktree list") echo '{"result":{"worktrees":[{"branch":"main","path":"` + repo + `","is_linked_worktree":false},{"branch":"` + branchFor("qm/", old) + `","path":"` + filepath.Join(dir, "wt-old1") + `","is_linked_worktree":true}]}}' ;;
*) echo '{"result":{}}' ;;
esac
`
	bd := `#!/bin/sh
echo "$*" >> "` + filepath.Join(dir, "tasks.log") + `"
case "$1" in
list)
  case "$*" in
  *coordinator-handoff*) echo '[]' ;;
  *"--status closed"*) echo '[{"id":"qm-old1","title":"Done thing","status":"closed"}]' ;;
  *) echo '[{"id":"qm-w1","title":"Write the parser","status":"in_progress"},{"id":"qm-n1","title":"Pick a size","status":"needs_me","notes":"QUESTION: Which size?"}]' ;;
  esac ;;
create) echo '{"id":"qm-h1","title":"Coordinator handoff","status":"open","labels":["coordinator-handoff"]}' ;;
*) echo '{}' ;;
esac
`
	for name, script := range map[string]string{"herdr": herdr, "tasks-stub": bd} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(dir, "state"))
	return dir, cfg
}

// The handoff only lists agents and worktrees: it never stops, signals or
// types into the running coordinator (or any other agent).
func TestCoordinatorHandoffNeverTouchesRunningCoordinator(t *testing.T) {
	dir, cfg := fakeHandoffTools(t)
	notes := filepath.Join(dir, "notes.md")
	if err := os.WriteFile(notes, []byte(handoffNotesV1), 0o600); err != nil {
		t.Fatal(err)
	}
	h := Herdr{bin: filepath.Join(dir, "herdr")}.on(cfg.coordSocket())
	var out bytes.Buffer
	err := coordinatorHandoffCmd(cfg, liveCoordinatorHandoffEnv(cfg, h), coordinatorHandoffOpts{Handoff: true, NotesFile: notes, JSON: true}, nil, &out)
	if err != nil {
		t.Fatal(err)
	}
	var res CoordinatorHandoffResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("%v:\n%s", err, out.String())
	}

	herdrCalls := logLines(t, dir, "herdr")
	if len(herdrCalls) == 0 || herdrCalls[0] == "" {
		t.Fatal("herdr was never asked for live state")
	}
	for _, c := range herdrCalls {
		if !strings.HasPrefix(c, "agent list") && !strings.HasPrefix(c, "worktree list --cwd ") {
			t.Errorf("herdr call %q is not a read; the handoff must not stop, signal or type into an agent", c)
		}
	}
	if !hasLine(herdrCalls, "agent list") || !hasLine(herdrCalls, "worktree list --cwd "+cfg.Repo) {
		t.Errorf("herdr calls %q", herdrCalls)
	}

	tasksCalls := logLines(t, dir, "tasks")
	for _, want := range []string{"list --json --limit 0 --status open,in_progress,needs_me,blocked --label coordinator-handoff", "create Coordinator handoff ", "update qm-h1 --status needs_me", "note qm-h1 Coordinator handoff revision 1 recorded: exit the old coordinator (/quit in its pane)"} {
		if !hasLine(tasksCalls, want) {
			t.Errorf("no bd call starting %q in:\n%s", want, strings.Join(tasksCalls, "\n"))
		}
	}
	// The description spans lines in the log; the label is create's last argument.
	if tasksLog, _ := os.ReadFile(filepath.Join(dir, "tasks.log")); !strings.Contains(string(tasksLog), "## Acceptance") || !strings.Contains(string(tasksLog), " -l coordinator-handoff\n") {
		t.Errorf("create without the description or the label:\n%s", tasksLog)
	}

	st := res.Handoff.State
	if len(st.NeedsMe) != 1 || st.NeedsMe[0].Question != "QUESTION: Which size?" {
		t.Errorf("needs_me = %+v", st.NeedsMe)
	}
	if len(st.Workers) != 1 || st.Workers[0].Task != "qm-w1" || st.Workers[0].Status != "working" {
		t.Errorf("workers = %+v", st.Workers)
	}
	if len(st.Worktrees) != 1 || st.Worktrees[0].Task != "qm-old1" || st.Worktrees[0].Path != filepath.Join(dir, "wt-old1") {
		t.Errorf("worktrees = %+v", st.Worktrees)
	}
	if res.Handoff.Kind != "pi" || res.NextCommands[0] != "/quit" {
		t.Errorf("coordinator kind %q next %q, want the live pi coordinator's /quit", res.Handoff.Kind, res.NextCommands)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %q", res.Warnings)
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "handoffs", "coordinator.json")); err != nil {
		t.Errorf("record not written: %v", err)
	}
}

// startCoordinatorHarness is a fake herdr with no coordinator running, and a
// ticker that already runs, so openCoordinator takes its start path without
// spawning anything.
func startCoordinatorHarness(t *testing.T, startErr string) (cfg Config, bin, calls string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(dir, "state"))
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg = Config{CoordinatorName: "quartermaster", CoordinatorAgent: "claude", HerdrSocket: filepath.Join(dir, "herdr.sock")}
	for path, content := range map[string]string{
		pidPath():    strconv.Itoa(os.Getpid()),
		socketFile(): cfg.coordSocket(),
		nameFile():   tickerName,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	calls = filepath.Join(dir, "calls")
	bin = filepath.Join(dir, "herdr")
	start := `echo '{"result":{}}'`
	if startErr != "" {
		start = `echo '` + startErr + `' >&2; exit 1`
	}
	script := `#!/bin/sh
echo "$*" >> ` + calls + `
case "$1 $2" in
"agent list") echo '{"result":{"agents":[]}}' ;;
"workspace create") echo '{"result":{"workspace":{"workspace_id":"w5"},"root_pane":{"pane_id":"w5:p1"}}}' ;;
"agent start") ` + start + ` ;;
*) echo '{"result":{}}' ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return cfg, bin, calls
}

func withHandoffLookup(t *testing.T, id string) {
	t.Helper()
	old := coordinatorHandoffLookup
	t.Cleanup(func() { coordinatorHandoffLookup = old })
	coordinatorHandoffLookup = func(Config) (Task, bool) {
		if id == "" {
			return Task{}, false
		}
		return Task{ID: id, Status: StatusNeedsMe, Labels: []string{labelCoordinatorHandoff}}, true
	}
}

const coordinatorFirstPrompt = "Run `quartermaster context` and give me a short status: what needs me, what's in review, what's ready to start."

// startCalls is the herdr calls a coordinator start made before this change,
// with the first prompt it sends.
func startCalls(prompt string) string {
	return "agent list\n" +
		"workspace create --cwd " + coordinatorHome() + " --label quartermaster --focus\n" +
		"pane run w5:p1 export QUARTERMASTER_ACTOR='claude'\n" +
		"agent start quartermaster --kind claude --pane w5:p1 --timeout 30000\n" +
		"agent prompt quartermaster " + prompt + "\n"
}

func TestOpenCoordinatorStartUnchangedWithoutHandoff(t *testing.T) {
	cfg, bin, calls := startCoordinatorHarness(t, "")
	withHandoffLookup(t, "")
	msg, err := openCoordinator(cfg, Herdr{bin: bin}, "")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(calls)
	if want := startCalls(coordinatorFirstPrompt); string(got) != want {
		t.Fatalf("herdr calls:\n%s\nwant (byte-identical to a start without handoffs):\n%s", got, want)
	}
	if msg != "started the coordinator in w5:p1" {
		t.Errorf("message %q", msg)
	}
}

func TestOpenCoordinatorStartReadsHandoffFirst(t *testing.T) {
	cfg, bin, calls := startCoordinatorHarness(t, "")
	withHandoffLookup(t, "qm-h7")
	if _, err := openCoordinator(cfg, Herdr{bin: bin}, ""); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(calls)
	prompt := coordinatorHandoffPrompt("qm-h7", coordinatorFirstPrompt)
	if want := startCalls(prompt); string(got) != want {
		t.Fatalf("herdr calls:\n%s\nwant:\n%s", got, want)
	}
	for _, want := range []string{"Before answering anything, read task qm-h7", "`quartermaster show qm-h7`", coordinatorFirstPrompt} {
		if !strings.Contains(prompt, want) {
			t.Errorf("first prompt lacks %q: %s", want, prompt)
		}
	}
	if strings.Contains(prompt, "\n") {
		t.Error("first prompt spans lines")
	}
}

// A coordinator that opens on a startup prompt gets the handoff prompt queued.
func TestOpenCoordinatorQueuesHandoffPrompt(t *testing.T) {
	cfg, bin, _ := startCoordinatorHarness(t, "agent_not_ready: folder trust")
	withHandoffLookup(t, "qm-h7")
	msg, err := openCoordinator(cfg, Herdr{bin: bin}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "startup prompt") {
		t.Errorf("message %q", msg)
	}
	got, err := os.ReadFile(filepath.Join(outboxDir(), "quartermaster.md"))
	if err != nil || string(got) != coordinatorHandoffPrompt("qm-h7", coordinatorFirstPrompt) {
		t.Fatalf("queued brief %q, %v", got, err)
	}
}

// Focusing a running coordinator never looks for a handoff.
func TestOpenCoordinatorFocusSkipsHandoff(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	old := coordinatorHandoffLookup
	t.Cleanup(func() { coordinatorHandoffLookup = old })
	coordinatorHandoffLookup = func(Config) (Task, bool) {
		t.Error("looked for a handoff while focusing a running coordinator")
		return Task{}, false
	}
	bin, calls := fakeHerdrBin(t, dir, `[{"name":"quartermaster","pane_id":"w1:p1","workspace_id":"w1"}]`, "quartermaster")
	msg, err := openCoordinator(Config{CoordinatorName: "quartermaster", CoordinatorAgent: "claude"}, Herdr{bin: bin}, "")
	if err != nil || msg != "focused the coordinator" {
		t.Fatalf("%q, %v", msg, err)
	}
	got, _ := os.ReadFile(calls)
	if want := "agent list\nworkspace get w1\nagent focus quartermaster\n"; string(got) != want {
		t.Fatalf("herdr calls:\n%s\nwant:\n%s", got, want)
	}
}
