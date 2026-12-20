package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// orphanHarness drives the review loop the way the ticker does, against a
// fake task store whose reviewer workers the test starts, closes and stops.
type orphanHarness struct {
	t        *testing.T
	cfg      Config
	f        *fakeReviewEnv
	head     string
	busy     map[string]bool // reviewer worker in a turn
	stopped  map[string]bool // reviewer worker gone
	unknown  bool            // this pass could not observe workers
	events   []Event
	noticed  map[string]bool
	attempts map[string]bool
	autoReqs int
}

func newOrphanHarness(t *testing.T, cfg Config, impl Task) *orphanHarness {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	return &orphanHarness{
		t:       t,
		cfg:     cfg,
		f:       newFakeReviewEnv(impl),
		head:    testHeadSHA1,
		busy:    map[string]bool{},
		stopped: map[string]bool{},
		noticed: map[string]bool{}, attempts: map[string]bool{},
	}
}

func (h *orphanHarness) trigEnv() reviewLoopTriggerEnv {
	return reviewLoopTriggerEnv{
		resolveHead: func(th Thread) (string, bool) { return h.head, true },
		autoRequest: func(b Task, headSHA, prURL string) (ReviewRequestResult, error) {
			h.autoReqs++
			return requestReview(h.cfg, h.f.env(), b.ID, ReviewRequestOpts{HeadSHA: headSHA, PRURL: prURL, SpawnReviewer: true, By: "ticker"})
		},
		show:  h.f.env().show,
		event: func(e Event) error { h.events = append(h.events, e); return nil },
		reviewerBusy: func(id string) (bool, bool) {
			if h.unknown {
				return false, false
			}
			return h.busy[id] && !h.stopped[id], true
		},
		orphanNoticed:       func(task, key string) bool { return h.noticed[task+"/"+key] },
		markOrphanNoticed:   func(task, key string) { h.noticed[task+"/"+key] = true },
		orphanAttempted:     func(task, key string) bool { return h.attempts[task+"/"+key] },
		markOrphanAttempted: func(task, key string) { h.attempts[task+"/"+key] = true },
	}
}

func (h *orphanHarness) tick(impl string, at time.Time) []string {
	h.t.Helper()
	return checkReviewLoopsPass(h.cfg, h.trigEnv(), []Thread{{Task: h.f.tasks[impl], Agent: &Agent{Name: impl, Status: "idle"}}}, at)
}

// startReviewer marks a spawned reviewer task as claimed and its worker busy,
// as dispatch leaves it.
func (h *orphanHarness) startReviewer(id string) {
	b := h.f.tasks[id]
	b.Status = StatusInProgress
	h.f.tasks[id] = b
	h.busy[id] = true
	delete(h.f.tellErr, id)
}

func (h *orphanHarness) closeReviewer(id string) {
	b := h.f.tasks[id]
	b.Status = StatusClosed
	h.f.tasks[id] = b
}

func (h *orphanHarness) loop(id string) ReviewLoopState {
	h.t.Helper()
	st, ok, err := loadReviewLoop(id)
	if err != nil || !ok {
		h.t.Fatalf("load review loop %s: ok=%v err=%v", id, ok, err)
	}
	return st
}

func (h *orphanHarness) verdict(impl, head, summary string) ReviewVerdictResult {
	h.t.Helper()
	res, err := recordReviewVerdict(h.f.env(), impl, ReviewVerdictInput{Verdict: "can_merge", HeadSHA: head, Summary: summary, NoRoute: true})
	if err != nil {
		h.t.Fatalf("verdict at %s: %v", short(head), err)
	}
	return res
}

func tellsTo(f *fakeReviewEnv, id string) int {
	n := 0
	for _, tl := range f.tells {
		if tl.Task == id {
			n++
		}
	}
	return n
}

// The incident: round 1 passes, the implementer pushes a fix while the
// round-1 reviewer is still running its close verifier, and the ticker asks
// for round 2 with --spawn. The reviewer is still in_progress, so the prompt
// queues behind the close; the reviewer then closes and its worker is stopped
// without ever delivering the queue. The round must still get a verdict.
func TestReviewRoundRequestedWhileReviewerClosesGetsVerdict(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	impl := Task{ID: "task-close", Title: "Verification", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
	h := newOrphanHarness(t, defaultConfig(), impl)
	h.f.tellErr["rev-1"] = errors.New("rev-1 has no worker running")
	// Live, the can_merge cleanup can't close the reviewer itself (helper
	// closes are refused); the reviewer closes its own task, verifier and all.
	h.f.closeErr["rev-1"] = errors.New("helper close refused")
	h.f.closeErr["rev-2"] = errors.New("helper close refused")

	if lines := h.tick("task-close", now); len(lines) != 1 || !strings.Contains(lines[0], "auto-triggered: started review round 1") {
		t.Fatalf("round 1 not auto-triggered: %v", lines)
	}
	h.startReviewer("rev-1")
	h.verdict("task-close", testHeadSHA1, "round 1 clean")

	// rev-1 recorded can_merge and is closing (verifier running, worker busy,
	// task still in_progress) when the Later fix lands. Nothing at request time
	// distinguishes it from a reviewer that will stay for round 2, so the
	// ticker queues the round to it, exactly as the incident did.
	h.head = testHeadSHA2
	lines := h.tick("task-close", now.Add(time.Minute))
	if len(lines) != 1 || !strings.Contains(lines[0], "started review round 2") || tellsTo(h.f, "rev-1") != 1 {
		t.Fatalf("round 2 should queue to the still-open rev-1: lines=%v tells=%+v", lines, h.f.tells)
	}

	// The close finishes and the worker is stopped mid-turn, dropping the
	// queued follow-up. The implementer parks at needs_me waiting on a verdict
	// that, before this fix, would never arrive: the ticker skipped pending
	// loops and review request deduplicated against the pending round.
	h.closeReviewer("rev-1")
	h.stopped["rev-1"] = true
	impl = h.f.tasks["task-close"]
	impl.Status = StatusNeedsMe
	h.f.tasks["task-close"] = impl

	lines = h.tick("task-close", now.Add(2*time.Minute))
	if len(lines) != 1 || !strings.Contains(lines[0], "re-requested review round 2") || !strings.Contains(lines[0], "rev-1 closed without a verdict") {
		t.Fatalf("orphaned round 2 not recovered by the ticker: %v", lines)
	}
	st := h.loop("task-close")
	if st.CurrentRound != 2 || len(st.Rounds) != 2 || st.State != reviewStatePending || st.Rounds[1].Reviewer != "rev-2" || st.ReviewerTask != "rev-2" {
		t.Fatalf("the same round 2 should belong to rev-2: %+v", st)
	}
	if !slices.Contains(st.SpawnedReviewers, "rev-2") || len(h.f.created) != 2 {
		t.Fatalf("expected a second spawned reviewer: created=%d spawned=%v", len(h.f.created), st.SpawnedReviewers)
	}
	last := h.f.tells[len(h.f.tells)-1]
	if last.Task != "rev-2" || !strings.Contains(last.Text, testHeadSHA2) {
		t.Fatalf("rev-2 was not told round 2 at the new head: %+v", h.f.tells)
	}
	// The session didn't persist, so the experiment journal must not count
	// this round as a persistent one.
	var recs []journalRecord
	for _, r := range h.f.journal {
		if r.Action == "round_request" {
			recs = append(recs, r)
		}
	}
	if len(recs) == 0 || !strings.Contains(recs[len(recs)-1].Text, "reviewer closed without a verdict") {
		t.Fatalf("replacement round should journal why it isn't persistent: %+v", recs)
	}

	h.startReviewer("rev-2")
	if lines := h.tick("task-close", now.Add(3*time.Minute)); len(lines) != 0 || len(h.events) != 0 {
		t.Fatalf("live round 2 reviewer should leave the loop alone: lines=%v events=%+v", lines, h.events)
	}
	res := h.verdict("task-close", testHeadSHA2, "round 2 clean")
	if res.State.State != reviewStateApproved || res.State.PassedHeadSHA != testHeadSHA2 || res.State.CurrentRound != 2 {
		t.Fatalf("round 2 verdict not recorded: %+v", res.State)
	}
}

// A reviewer that stays open after cannot_merge keeps its rounds: recovery
// must not turn the persistent default into a fresh reviewer a round.
func TestReviewPersistentReviewerKeepsLaterRounds(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	impl := Task{ID: "task-persist", Title: "Verification", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
	h := newOrphanHarness(t, defaultConfig(), impl)
	h.f.tellErr["rev-1"] = errors.New("rev-1 has no worker running")
	h.tick("task-persist", now)
	h.startReviewer("rev-1")
	if _, err := recordReviewVerdict(h.f.env(), "task-persist", ReviewVerdictInput{
		Verdict: "cannot_merge", HeadSHA: testHeadSHA1, Summary: "one defect", NoRoute: true,
		Findings: []ReviewFinding{{File: "a.go", Line: 1, Summary: "defect"}},
	}); err != nil {
		t.Fatalf("cannot_merge: %v", err)
	}
	h.head = testHeadSHA2
	if lines := h.tick("task-persist", now.Add(time.Minute)); len(lines) != 1 || !strings.Contains(lines[0], "started review round 2") {
		t.Fatalf("round 2 not auto-triggered: %v", lines)
	}
	st := h.loop("task-persist")
	if len(h.f.created) != 1 || st.Rounds[1].Reviewer != "rev-1" || tellsTo(h.f, "rev-1") != 1 {
		t.Fatalf("the open reviewer should keep round 2: created=%d st=%+v", len(h.f.created), st)
	}
	if !strings.Contains(h.f.tells[0].Text, "Prior round 1") {
		t.Fatalf("the persistent prompt should carry prior findings:\n%s", h.f.tells[0].Text)
	}
}

// A round already queued to a reviewer that then closed and was stopped is
// recovered by the ticker: the same round goes to a fresh reviewer, but only
// once the closed reviewer's worker can no longer deliver it.
func TestReviewOrphanedPendingRoundIsHandedToFreshReviewer(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	impl := Task{ID: "task-orph", Title: "Verification", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
	h := newOrphanHarness(t, defaultConfig(), impl)
	h.f.tellErr["rev-1"] = errors.New("rev-1 has no worker running")

	h.tick("task-orph", now)
	h.startReviewer("rev-1")
	h.verdict("task-orph", testHeadSHA1, "round 1 clean")

	// A coordinator (no --spawn) asks rev-1 for round 2: pi queues it behind
	// the close rev-1 is running.
	h.head = testHeadSHA2
	if _, err := requestReview(h.cfg, h.f.env(), "task-orph", ReviewRequestOpts{HeadSHA: testHeadSHA2}); err != nil {
		t.Fatalf("round 2 request: %v", err)
	}
	if tellsTo(h.f, "rev-1") != 1 {
		t.Fatalf("round 2 should be queued to rev-1: %+v", h.f.tells)
	}

	// rev-1 closes; its worker is still in its turn and may yet run the queue.
	h.closeReviewer("rev-1")
	if lines := h.tick("task-orph", now.Add(time.Minute)); len(lines) != 0 || len(h.f.created) != 1 || len(h.events) != 0 {
		t.Fatalf("closed reviewer still working must be left alone: lines=%v created=%d events=%+v", lines, len(h.f.created), h.events)
	}
	// An incomplete worker observation proves nothing either.
	h.stopped["rev-1"] = true
	h.unknown = true
	if lines := h.tick("task-orph", now.Add(2*time.Minute)); len(lines) != 0 || len(h.f.created) != 1 {
		t.Fatalf("unknown worker state must not replace the reviewer: lines=%v created=%d", lines, len(h.f.created))
	}

	// The worker is stopped without delivering the queue: the round is orphaned.
	h.unknown = false
	lines := h.tick("task-orph", now.Add(3*time.Minute))
	if len(lines) != 1 || !strings.Contains(lines[0], "re-requested review round 2") || !strings.Contains(lines[0], "rev-1 closed without a verdict") {
		t.Fatalf("orphaned round 2 not re-requested: %v", lines)
	}
	st := h.loop("task-orph")
	if st.CurrentRound != 2 || len(st.Rounds) != 2 || st.State != reviewStatePending || st.Rounds[1].Reviewer != "rev-2" || st.Rounds[1].HeadSHA != testHeadSHA2 {
		t.Fatalf("round 2 should be the same round handed to rev-2: %+v", st)
	}
	if !slices.ContainsFunc(h.f.notes, func(n string) bool {
		return strings.HasPrefix(n, "task-orph: REVIEW REQUEST: round 2 head=") && strings.Contains(n, "reviewer=rev-2 replaces=rev-1 (closed without a verdict)")
	}) {
		t.Fatalf("implementer note should record the hand-over: %v", h.f.notes)
	}
	last := h.f.tells[len(h.f.tells)-1]
	if last.Task != "rev-2" || !strings.Contains(last.Text, "round 2") || strings.Contains(last.Text, "Prior round 2") {
		t.Fatalf("rev-2 should be told round 2 itself: %+v", last)
	}

	h.startReviewer("rev-2")
	if lines := h.tick("task-orph", now.Add(4*time.Minute)); len(lines) != 0 || len(h.f.created) != 2 || len(h.events) != 0 {
		t.Fatalf("the handed-over round should not be re-requested again: lines=%v created=%d events=%+v", lines, len(h.f.created), h.events)
	}
	res := h.verdict("task-orph", testHeadSHA2, "round 2 clean")
	if res.State.State != reviewStateApproved || res.State.CurrentRound != 2 {
		t.Fatalf("round 2 verdict not recorded: %+v", res.State)
	}
}

// With auto-trigger off the ticker cannot hand the round over itself, so it
// raises one review_needed item that clears once someone does.
func TestReviewOrphanedPendingRoundIsSurfacedWhenNotAutoTriggered(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	off := false
	cfg := defaultConfig()
	cfg.Review.AutoTrigger = &off
	impl := Task{ID: "task-off", Title: "Manual loop", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
	h := newOrphanHarness(t, cfg, impl)
	h.f.tellErr["rev-1"] = errors.New("rev-1 has no worker running")

	if _, err := requestReview(cfg, h.f.env(), "task-off", ReviewRequestOpts{HeadSHA: testHeadSHA1, SpawnReviewer: true}); err != nil {
		t.Fatalf("round 1 request: %v", err)
	}
	h.startReviewer("rev-1")
	h.closeReviewer("rev-1")
	h.stopped["rev-1"] = true

	lines := h.tick("task-off", now)
	lines = append(lines, h.tick("task-off", now.Add(time.Minute))...)
	if h.autoReqs != 0 || len(h.f.created) != 1 {
		t.Fatalf("auto_trigger=false must not replace the reviewer: autoReqs=%d created=%d", h.autoReqs, len(h.f.created))
	}
	if len(h.events) != 1 || len(lines) != 1 {
		t.Fatalf("expected exactly one orphaned-round notice: events=%+v lines=%v", h.events, lines)
	}
	ev := h.events[0]
	if ev.Kind != EventReviewNeeded || ev.Clears == nil || ev.Clears.Kind != inboxReviewOrphaned || ev.Clears.Key != reviewOrphanKey(testHeadSHA1, "rev-1") ||
		!strings.Contains(ev.Summary, "reviewer rev-1 closed without a verdict") || !strings.Contains(ev.Summary, "review request task-off --head "+testHeadSHA1+" --spawn") {
		t.Fatalf("unexpected orphaned-round notice: %+v", ev)
	}
	item := InboxItem{Event: ev, File: "orphan.json"}
	active := map[string]Thread{"task-off": {Task: h.f.tasks["task-off"]}}
	if inboxObsolete(item, active) {
		t.Fatal("the notice must stay while the round is orphaned")
	}

	// review status names the orphaned round, in text and JSON.
	var buf bytes.Buffer
	if err := reviewCmd(cfg, h.f.env(), []string{"status", "task-off"}, strings.NewReader(""), &buf); err != nil {
		t.Fatalf("review status: %v", err)
	}
	if !strings.Contains(buf.String(), "orphaned: reviewer rev-1 closed without a verdict for round 1") {
		t.Fatalf("review status should flag the orphaned round:\n%s", buf.String())
	}
	buf.Reset()
	if err := reviewCmd(cfg, h.f.env(), []string{"status"}, strings.NewReader(""), &buf); err != nil {
		t.Fatalf("review status table: %v", err)
	}
	if !strings.Contains(buf.String(), "pending!") || !strings.Contains(buf.String(), "! task-off: reviewer rev-1 closed") {
		t.Fatalf("review status table should flag the orphaned round:\n%s", buf.String())
	}
	buf.Reset()
	if err := reviewCmd(cfg, h.f.env(), []string{"status", "task-off", "--json"}, strings.NewReader(""), &buf); err != nil {
		t.Fatalf("review status --json: %v", err)
	}
	var js struct {
		Task    string `json:"task"`
		State   string `json:"state"`
		Problem string `json:"pending_reviewer_problem"`
	}
	if err := json.Unmarshal(buf.Bytes(), &js); err != nil || js.Task != "task-off" || js.State != reviewStatePending || !strings.Contains(js.Problem, "rev-1 closed") {
		t.Fatalf("review status --json = %s (err %v)", buf.String(), err)
	}

	// Without --spawn the request says what to do instead of silently deduplicating.
	dup, err := requestReview(cfg, h.f.env(), "task-off", ReviewRequestOpts{HeadSHA: testHeadSHA1})
	if err != nil || !dup.Deduplicated || !strings.Contains(dup.Message, "rerun with --spawn") {
		t.Fatalf("request without --spawn: res=%+v err=%v", dup, err)
	}
	// With --spawn it hands the round to a fresh reviewer, and the notice clears.
	res, err := requestReview(cfg, h.f.env(), "task-off", ReviewRequestOpts{HeadSHA: testHeadSHA1, SpawnReviewer: true})
	if err != nil || res.Deduplicated || res.SpawnedTask != "rev-2" || res.State.CurrentRound != 1 || len(res.State.Rounds) != 1 || res.State.Rounds[0].Reviewer != "rev-2" {
		t.Fatalf("request --spawn should replace the orphaned round's reviewer: res=%+v err=%v", res, err)
	}
	if !inboxObsolete(item, active) {
		t.Fatal("the notice should clear once the round has a new reviewer")
	}
	buf.Reset()
	if err := reviewCmd(cfg, h.f.env(), []string{"status", "task-off"}, strings.NewReader(""), &buf); err != nil || strings.Contains(buf.String(), "orphaned:") {
		t.Fatalf("review status still flags a handed-over round (err %v):\n%s", err, buf.String())
	}
}

// A capped loop at its last round can still hand that round to a fresh
// reviewer: replacing a reviewer adds no round.
func TestReviewOrphanedRoundReplacementIgnoresRoundCap(t *testing.T) {
	impl := Task{ID: "task-cap", Title: "Capped", Status: StatusInProgress}
	h := newOrphanHarness(t, defaultConfig(), impl)
	h.f.tellErr["rev-1"] = errors.New("rev-1 has no worker running")
	if _, err := requestReview(h.cfg, h.f.env(), "task-cap", ReviewRequestOpts{HeadSHA: testHeadSHA1, SpawnReviewer: true, MaxRounds: 1}); err != nil {
		t.Fatalf("round 1 request: %v", err)
	}
	h.closeReviewer("rev-1")
	res, err := requestReview(h.cfg, h.f.env(), "task-cap", ReviewRequestOpts{HeadSHA: testHeadSHA1, SpawnReviewer: true})
	if err != nil || res.State.CurrentRound != 1 || res.State.State != reviewStatePending || res.State.Rounds[0].Reviewer != "rev-2" {
		t.Fatalf("capped round 1/1 should be handed to rev-2: res=%+v err=%v", res, err)
	}
	if h.f.statuses["task-cap"] == StatusNeedsMe {
		t.Fatal("replacing a reviewer must not escalate the cap")
	}
}

// review status flags an open reviewer whose worker is stopped: its queued
// round is lost even though the task is still open.
func TestReviewStatusFlagsStoppedReviewerWorker(t *testing.T) {
	impl := Task{ID: "task-stop", Title: "Stopped reviewer", Status: StatusInProgress}
	h := newOrphanHarness(t, defaultConfig(), impl)
	h.f.tellErr["rev-1"] = errors.New("rev-1 has no worker running")
	if _, err := requestReview(h.cfg, h.f.env(), "task-stop", ReviewRequestOpts{HeadSHA: testHeadSHA1, SpawnReviewer: true}); err != nil {
		t.Fatalf("round 1 request: %v", err)
	}
	h.startReviewer("rev-1")
	phase := "working"
	env := h.f.env()
	env.reviewerWorker = func(id string) string {
		if id == "rev-1" {
			return phase
		}
		return ""
	}
	if problem, orphaned := pendingReviewerProblem(env, h.loop("task-stop")); problem != "" || orphaned {
		t.Fatalf("working reviewer flagged: %q", problem)
	}
	phase = "stopped"
	var buf bytes.Buffer
	if err := reviewCmd(h.cfg, env, []string{"status", "task-stop"}, strings.NewReader(""), &buf); err != nil {
		t.Fatalf("review status: %v", err)
	}
	if !strings.Contains(buf.String(), "orphaned: reviewer rev-1 is open but its worker is stopped, so round 1 is not being reviewed") {
		t.Fatalf("review status should flag the stopped reviewer:\n%s", buf.String())
	}
	// A closed reviewer still in its turn is reported, not called orphaned.
	h.closeReviewer("rev-1")
	phase = "working"
	if problem, orphaned := pendingReviewerProblem(env, h.loop("task-stop")); orphaned || !strings.Contains(problem, "may yet deliver it") {
		t.Fatalf("closed-but-working reviewer: problem=%q orphaned=%v", problem, orphaned)
	}
}

func TestReviewerAgentBusyFromTickObservation(t *testing.T) {
	agents := map[string]Agent{
		agentName("rev-work"): {Name: agentName("rev-work"), Status: "working"},
		agentName("rev-idle"): {Name: agentName("rev-idle"), Status: "idle"},
	}
	native := func(id string) bool { return id == "rev-native" }
	busy := reviewerAgentBusy(agents, false, native)
	for _, tc := range []struct {
		id          string
		busy, known bool
	}{
		{"rev-work", true, true},
		{"rev-idle", false, true},
		{"rev-native", false, true}, // a native worker absent from the list is gone
		{"rev-pane", false, false},  // a pane absent from an incomplete list is unknown
	} {
		if b, k := busy(tc.id); b != tc.busy || k != tc.known {
			t.Errorf("reviewerBusy(%s) = %v,%v want %v,%v", tc.id, b, k, tc.busy, tc.known)
		}
	}
	if b, k := reviewerAgentBusy(agents, true, native)("rev-pane"); b || !k {
		t.Errorf("complete observation: rev-pane = %v,%v want false,true", b, k)
	}
	if _, k := reviewerAgentBusy(nil, false, native)("rev-native"); k {
		t.Error("no observation at all must stay unknown")
	}
}

// A pending round whose implementer closed is history. The live store keeps
// plenty of them, and review status flagging every one would bury the round
// that is actually stuck.
func TestReviewStatusIgnoresPendingRoundOfClosedImplementer(t *testing.T) {
	impl := Task{ID: "task-done", Title: "Done", Status: StatusInProgress}
	h := newOrphanHarness(t, defaultConfig(), impl)
	h.f.tellErr["rev-1"] = errors.New("rev-1 has no worker running")
	if _, err := requestReview(h.cfg, h.f.env(), "task-done", ReviewRequestOpts{HeadSHA: testHeadSHA1, SpawnReviewer: true}); err != nil {
		t.Fatalf("round 1 request: %v", err)
	}
	h.closeReviewer("rev-1")
	if problem, _ := pendingReviewerProblem(h.f.env(), h.loop("task-done")); problem == "" {
		t.Fatal("an open implementer's orphaned round should be flagged")
	}
	impl = h.f.tasks["task-done"]
	impl.Status = StatusClosed
	h.f.tasks["task-done"] = impl
	if problem, orphaned := pendingReviewerProblem(h.f.env(), h.loop("task-done")); problem != "" || orphaned {
		t.Fatalf("closed implementer flagged: %q %v", problem, orphaned)
	}
	var buf bytes.Buffer
	if err := reviewCmd(h.cfg, h.f.env(), []string{"status"}, strings.NewReader(""), &buf); err != nil {
		t.Fatalf("review status: %v", err)
	}
	if strings.Contains(buf.String(), "pending!") {
		t.Fatalf("review status should leave closed loops alone:\n%s", buf.String())
	}
}

// A hand-over that fails after creating the reviewer task saves no loop
// state, so the ticker tries once and then leaves the manual command in the
// inbox instead of minting a reviewer task every tick.
func TestReviewOrphanedRoundFailedHandoverIsNotRetriedEveryTick(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	impl := Task{ID: "task-fail", Title: "Verification", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
	h := newOrphanHarness(t, defaultConfig(), impl)
	h.f.tellErr["rev-1"] = errors.New("rev-1 has no worker running")
	h.tick("task-fail", now)
	h.startReviewer("rev-1")
	h.closeReviewer("rev-1")
	h.stopped["rev-1"] = true
	// The replacement reviewer task gets created, then dispatch refuses.
	h.f.tellErr["rev-2"] = errors.New("rev-2 has no worker running")
	h.f.dispatchErr = errors.New("no worker slot")

	for i := range 4 {
		h.tick("task-fail", now.Add(time.Duration(i+1)*time.Minute))
	}
	if h.autoReqs != 2 || len(h.f.created) != 2 {
		t.Fatalf("expected one hand-over attempt: autoReqs=%d created=%d", h.autoReqs, len(h.f.created))
	}
	if len(h.events) != 1 || !strings.Contains(h.events[0].Summary, "no worker slot") ||
		!strings.Contains(h.events[0].Summary, "review request task-fail --head "+testHeadSHA1+" --spawn") {
		t.Fatalf("expected one inbox item with the manual command: %+v", h.events)
	}
}
