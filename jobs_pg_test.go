package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"
)

// pgJobFixture is the job store on a real PostgreSQL cluster, with the
// ticker's job pass driven against fakes for everything outside the store
// (GitHub, the workers).
type pgJobFixture struct {
	store   *storePGTestEnv
	cfg     Config
	op      string
	now     time.Time
	pr      PR
	merges  int
	merged  []string
	viewErr error
}

func newPGJobFixture(t *testing.T) *pgJobFixture {
	t.Helper()
	f := &pgJobFixture{store: newStorePGTestEnv(t), cfg: defaultConfig(), now: time.Now().UTC()}
	f.op = f.cfg.operatorName()
	return f
}

func (f *pgJobFixture) env() JobEnv {
	bd := Tasks{}
	return JobEnv{
		Cfg:       f.cfg,
		Show:      bd.Show,
		Active:    bd.Active,
		Note:      bd.Note,
		SetStatus: bd.SetStatus,
		PRForTask: func(id string) (PR, bool) {
			if f.pr.URL == "" {
				return PR{}, false
			}
			return f.pr, true
		},
		TaskForPR: func(string) (string, bool) { return "", false },
		ViewPR: func(context.Context, string) (PR, error) {
			if f.viewErr != nil {
				return PR{}, f.viewErr
			}
			return f.pr, nil
		},
		MergePR: func(ctx context.Context, b Task, pr PR, by string) (string, error) {
			f.merges++
			return runJobMergePlan(ctx, f.cfg, b, pr, by, f.now)
		},
		Dispatch:    func(b Task, by string) (string, error) { return "dispatched " + b.ID, nil },
		Resume:      func(b Task, by string) (string, error) { return "resumed " + b.ID, nil },
		StopWorker:  func(b Task) (string, error) { return "stopped " + b.ID, nil },
		FleetStatus: func() (string, error) { return "1 working", nil },
		Now:         func() time.Time { return f.now },
		Logf:        func(string, ...any) {},
	}
}

// tick is the ticker's job pass, as the loop runs it.
func (f *pgJobFixture) tick(env JobEnv) {
	Ticker{cfg: f.cfg, jobEnv: &env, log: log.New(io.Discard, "", 0)}.processJobs(nil, nil, nil, f.now)
}

func (f *pgJobFixture) job(t *testing.T, id string) JobView {
	t.Helper()
	spec, events, err := loadJob(id)
	if err != nil {
		t.Fatalf("loadJob %s: %v", id, err)
	}
	return reconstructJob(spec, events, f.now)
}

// installFakeMergeRunner makes the in-process executor's github.pr.merge a
// fake that records its calls, so MERGE runs end to end with no executor
// service and no GitHub.
func installFakeMergeRunner(t *testing.T) *fakeRunner {
	t.Helper()
	r := &fakeRunner{dir: t.TempDir(), safe: true}
	prev := opRunners["github.pr.merge"]
	opRunners["github.pr.merge"] = r
	t.Cleanup(func() { opRunners["github.pr.merge"] = prev })
	return r
}

func TestJobsRunEndToEndOnPostgres(t *testing.T) {
	f := newPGJobFixture(t)
	ctx := context.Background()
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok {
		t.Fatalf("openRuntimePG = %v, %v", ok, err)
	}
	task := f.store.create(t, "Ship the change")
	other := f.store.create(t, "Something else")
	f.pr = PR{URL: "https://github.com/acme/app/pull/55", Number: 55, State: "OPEN", HeadSHA: strings.Repeat("a", 40)}
	runner := installFakeMergeRunner(t)

	// The ticker wakes on a new job: the insert notifies its listener.
	ln, err := rt.tickerListener()
	if err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wake, ok := ln.Subscribe(wctx)
	if !ok {
		t.Fatal("could not subscribe to the ticker's wakeups")
	}
	drain := func() {
		for {
			select {
			case <-wake:
			case <-time.After(300 * time.Millisecond):
				return
			}
		}
	}
	drain()

	merge, err := submitJob(JobRequest{Verb: JobVerbMerge, Target: task, By: f.op, Why: "from the desk", Class: -1}, "desk-merge-1", f.now)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(5 * time.Second):
		t.Fatal("submitting a job did not wake the ticker")
	}
	var rows int
	if err := rt.appDB.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.jobs WHERE id = $1 AND state = 'queued'`, merge.Job).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("queued job rows = %d, %v", rows, err)
	}

	// Resubmitting the same key and request is the same job, not a second.
	again, err := submitJob(JobRequest{Verb: JobVerbMerge, Target: task, By: f.op, Why: "from the desk", Class: -1}, "desk-merge-1", f.now)
	if err != nil || again.Job != merge.Job || !again.Deduped {
		t.Fatalf("resubmit = %+v, %v", again, err)
	}
	// The same key for a different request is refused.
	if _, err := submitJob(JobRequest{Verb: JobVerbMerge, Target: other, By: f.op, Class: -1}, "desk-merge-1", f.now); !errors.Is(err, errJobKeyConflict) {
		t.Fatalf("conflicting resubmit: %v", err)
	}

	hold, _ := submitJob(JobRequest{Verb: JobVerbHold, Target: other, By: f.op, Why: "vendor", Class: -1}, "desk-hold-1", f.now.Add(time.Second))
	dispatchHeld, _ := submitJob(JobRequest{Verb: JobVerbDispatch, Target: other, By: f.op, Class: -1}, "desk-dispatch-1", f.now.Add(2*time.Second))
	status, _ := submitJob(JobRequest{Verb: JobVerbStatus, By: f.op, Class: -1}, "desk-status-1", f.now.Add(3*time.Second))
	stop, _ := submitJob(JobRequest{Verb: JobVerbStop, Target: task, By: f.op, Class: -1}, "desk-stop-1", f.now.Add(4*time.Second))
	resume, _ := submitJob(JobRequest{Verb: JobVerbResume, Target: other, By: f.op, Class: -1}, "desk-resume-1", f.now.Add(5*time.Second))

	f.tick(f.env())

	v := f.job(t, merge.Job)
	if v.State != JobStateDone || f.merges != 1 || runner.calls() != 1 || !strings.Contains(v.AuditNote, "MERGED [job:") {
		t.Fatalf("MERGE through the in-process executor: state %s why %q merges %d runner calls %d note %q", v.State, v.Why, f.merges, runner.calls(), v.AuditNote)
	}
	if b, _ := (Tasks{}).Show(task); !strings.Contains(b.Notes, "MERGED [job:") {
		t.Fatalf("the merge note is not on the task: %q", b.Notes)
	}
	for name, want := range map[string]struct {
		id, state, why string
	}{
		"hold":          {hold.Job, JobStateDone, ""},
		"held dispatch": {dispatchHeld.Job, JobStateBlocked, "on hold"},
		"status":        {status.Job, JobStateDone, ""},
		"stop":          {stop.Job, JobStateDone, ""},
		"resume":        {resume.Job, JobStateDone, ""},
	} {
		got := f.job(t, want.id)
		if got.State != want.state || !strings.Contains(got.Why, want.why) {
			t.Errorf("%s: state %s why %q, want %s %q", name, got.State, got.Why, want.state, want.why)
		}
	}
	if err := rt.appDB.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.jobs WHERE id = $1 AND state = 'done' AND terminal`, merge.Job).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("the jobs table does not say done: %d, %v", rows, err)
	}
	// Each step is a run.* event, which the desk stream carries.
	evs, err := rt.readEventSnapshotMatching(ctx, 0, EventFilter{Kinds: deskStreamKinds}, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	finished := 0
	for _, ev := range evs.Events {
		if ev.Kind == qmpEventRunFinished && ev.Subject.Run == merge.Job {
			finished++
		}
	}
	if finished != 1 {
		t.Fatalf("run.finished events for the merge job = %d", finished)
	}

	// A refused merge says why.
	f.pr = PR{URL: "https://github.com/acme/app/pull/56", Number: 56, State: "CLOSED", HeadSHA: strings.Repeat("b", 40)}
	refused, _ := submitJob(JobRequest{Verb: JobVerbMerge, Target: other, By: f.op, Class: -1}, "desk-merge-2", f.now.Add(6*time.Second))
	f.tick(f.env())
	if got := f.job(t, refused.Job); got.State != JobStateBlocked || !strings.Contains(got.Why, "is closed") {
		t.Fatalf("refused merge: state %s why %q", got.State, got.Why)
	}
	// So does one the merge step itself refuses.
	f.pr = PR{URL: "https://github.com/acme/app/pull/57", Number: 57, State: "OPEN", HeadSHA: strings.Repeat("c", 40)}
	runner.preErr = errors.New("required checks are not green")
	gated, _ := submitJob(JobRequest{Verb: JobVerbMerge, Target: other, By: f.op, Class: -1}, "desk-merge-3", f.now.Add(7*time.Second))
	f.tick(f.env())
	// The executor hands a failed precondition back to the operator.
	if got := f.job(t, gated.Job); got.State != JobStateNeedsTJ || !strings.Contains(got.Why, "required checks are not green") {
		t.Fatalf("gated merge: state %s why %q", got.State, got.Why)
	}
}

func TestJobsReconcileACrashedMergeOnPostgres(t *testing.T) {
	f := newPGJobFixture(t)
	task := f.store.create(t, "Ship the change")
	f.pr = PR{URL: "https://github.com/acme/app/pull/58", Number: 58, State: "OPEN", HeadSHA: strings.Repeat("d", 40)}
	installFakeMergeRunner(t)
	j, err := submitJob(JobRequest{Verb: JobVerbMerge, Target: task, By: f.op, Class: -1}, "desk-merge-crash", f.now)
	if err != nil {
		t.Fatal(err)
	}
	// The ticker dies after writing its intent and before the effect.
	crashed := f.env()
	crashed.OnAfterIntent = func(string) error { return errors.New("ticker killed") }
	f.tick(crashed)
	if v := f.job(t, j.Job); v.State != JobStateRunning {
		t.Fatalf("after the crash: %s", v.State)
	}
	// The PR merged meanwhile (the effect landed before the crash was
	// noticed): the restarted ticker settles it without merging again.
	f.pr.State = "MERGED"
	f.tick(f.env())
	v := f.job(t, j.Job)
	if v.State != JobStateDone || f.merges != 0 {
		t.Fatalf("reconciled: state %s why %q merges %d", v.State, v.Why, f.merges)
	}
}

func TestDeskActionCreatesATaskOnPostgres(t *testing.T) {
	newStorePGTestEnv(t)
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", nil)
	code, a, body := postDeskAction(t, s, `{"verb":"CREATE_TASK","args":{"title":"Write the runbook","description":"For the restore drill.","priority":"1"},"key":"new-1"}`, deskMutationHeaders())
	if code != http.StatusOK || a.State != JobStateDone || a.Task == "" {
		t.Fatalf("create = %d %s", code, body)
	}
	b, err := (Tasks{}).Show(a.Task)
	if err != nil || b.Title != "Write the runbook" || b.Priority != 1 || b.Description != "For the restore drill." || !strings.Contains(b.Notes, "CREATED [") || !strings.Contains(b.Notes, "via desk tap (device iphone181)") {
		t.Fatalf("created task = %+v, %v", b, err)
	}
	// The same key does not create a second task.
	if code, again, _ := postDeskAction(t, s, `{"verb":"CREATE_TASK","args":{"title":"Write the runbook","description":"For the restore drill.","priority":"1"},"key":"new-1"}`, deskMutationHeaders()); code != http.StatusOK || again.Task != a.Task || !again.Deduped {
		t.Fatalf("resubmit = %d %+v", code, again)
	}
	// The outcome is on the log the desk stream tails.
	rt, _, _ := openRuntimePG(context.Background())
	evs, err := rt.readEventSnapshotMatching(context.Background(), 0, EventFilter{Kinds: deskStreamKinds}, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evs.Events {
		found = found || (ev.Kind == qmpEventRunFinished && ev.Subject.Run == a.ID && ev.Subject.Task == a.Task)
	}
	if !found {
		t.Fatal("no run.finished event for the action")
	}
}

// Through the endpoint: a merge posted from the desk runs on the ticker and
// its outcome, a refusal with the gate's reason here, is read back by ID.
func TestDeskMergeActionReportsTheGatesReasonOnPostgres(t *testing.T) {
	f := newPGJobFixture(t)
	task := f.store.create(t, "Ship the change")
	f.pr = PR{URL: "https://github.com/acme/app/pull/60", Number: 60, State: "OPEN", HeadSHA: strings.Repeat("e", 40)}
	runner := installFakeMergeRunner(t)
	runner.preErr = errors.New("required review is missing")
	s := newTestDeskTapServer(t, f.cfg, "iphone181", nil)
	code, a, body := postDeskAction(t, s, `{"verb":"MERGE","target":"`+task+`","key":"merge-60"}`, deskMutationHeaders())
	if code != http.StatusAccepted || a.State != JobStateQueued {
		t.Fatalf("merge = %d %s", code, body)
	}
	f.tick(f.env())
	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/actions/"+a.ID, nil, nil, tapPhoneAddr)
	var got deskAction
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}
	if got.State != JobStateNeedsTJ || !got.Done || !strings.Contains(got.Why, "required review is missing") || got.Task != task {
		t.Fatalf("merge action after the tick = %+v", got)
	}
	if line := got.Why; strings.Contains(line, "via desk tap") {
		t.Fatalf("the device leaked into the job request: %q", line)
	}
}
