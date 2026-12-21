package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	testHeadSHA1 = "1111111111111111111111111111111111111111"
	testHeadSHA2 = "2222222222222222222222222222222222222222"
	testHeadSHA3 = "3333333333333333333333333333333333333333"
	testHeadSHA4 = "4444444444444444444444444444444444444444"
)

type fakeReviewEnv struct {
	tasks          map[string]Task
	headInfo       map[string]reviewHeadInfo
	changedFiles   map[string][]string
	changedErr     error
	tellErr        map[string]error
	closeErr       map[string]error
	resolveErr     map[string]error
	dispatchErr    error
	enforceErr     error
	enforceFn      func(b Task, action, by string) (string, error)
	now            time.Time
	nextCreatedSeq int

	created      []TaskCreateOpts
	closed       []struct{ Task, Reason string }
	resolved     []string
	notes        []string
	statuses     map[string]string
	tells        []struct{ Task, Text string }
	dispatches   []struct{ Task, Role, Agent, By string }
	enforceCalls []struct{ Task, Action, By string }
	events       []Event
	journal      []journalRecord
}

func newFakeReviewEnv(tasks ...Task) *fakeReviewEnv {
	m := make(map[string]Task, len(tasks))
	for _, b := range tasks {
		m[b.ID] = b
	}
	return &fakeReviewEnv{
		tasks:        m,
		headInfo:     map[string]reviewHeadInfo{},
		changedFiles: map[string][]string{},
		tellErr:      map[string]error{},
		closeErr:     map[string]error{},
		resolveErr:   map[string]error{},
		statuses:     map[string]string{},
		now:          time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC),
	}
}

func (f *fakeReviewEnv) env() reviewLoopEnv {
	return reviewLoopEnv{
		show: func(id string) (Task, error) {
			b, ok := f.tasks[id]
			if !ok {
				return Task{}, fmt.Errorf("%w: %s", errTaskNotFound, id)
			}
			return b, nil
		},
		note: func(id, text string) error {
			f.notes = append(f.notes, id+": "+text)
			if b, ok := f.tasks[id]; ok {
				if b.Notes != "" {
					b.Notes += "\n"
				}
				b.Notes += text
				f.tasks[id] = b
			}
			return nil
		},
		setStatus: func(id, status string) error {
			f.statuses[id] = status
			if b, ok := f.tasks[id]; ok {
				b.Status = status
				f.tasks[id] = b
			}
			return nil
		},
		createTask: func(opts TaskCreateOpts) (Task, error) {
			f.nextCreatedSeq++
			f.created = append(f.created, opts)
			id := fmt.Sprintf("rev-%d", f.nextCreatedSeq)
			created := Task{
				ID:          id,
				Title:       opts.Title,
				Type:        opts.Type,
				Priority:    opts.Priority,
				Parent:      opts.Parent,
				Labels:      opts.Labels,
				Description: opts.Description,
				Status:      StatusOpen,
			}
			f.tasks[id] = created
			return created, nil
		},
		closeTask: func(id, reason string) error {
			if err := f.closeErr[id]; err != nil {
				return err
			}
			f.closed = append(f.closed, struct{ Task, Reason string }{id, reason})
			if b, ok := f.tasks[id]; ok {
				b.Status = StatusClosed
				b.CloseReason = reason
				f.tasks[id] = b
			}
			return nil
		},
		resolveReviewer: func(id string) (string, error) {
			if err := f.resolveErr[id]; err != nil {
				return "", err
			}
			f.resolved = append(f.resolved, id)
			return "removed role directory /state/roles/" + id, nil
		},
		resolveHead: func(b Task) (reviewHeadInfo, error) {
			if info, ok := f.headInfo[b.ID]; ok {
				return info, nil
			}
			return reviewHeadInfo{}, errors.New("no head resolved")
		},
		changedFiles: func(b Task, info reviewHeadInfo) ([]string, error) {
			if f.changedErr != nil {
				return nil, f.changedErr
			}
			if files, ok := f.changedFiles[info.HeadSHA]; ok {
				return slices.Clone(files), nil
			}
			if files, ok := f.changedFiles[b.ID]; ok {
				return slices.Clone(files), nil
			}
			return nil, nil
		},
		tell: func(id, text string) (string, error) {
			if err := f.tellErr[id]; err != nil {
				return "", err
			}
			f.tells = append(f.tells, struct{ Task, Text string }{id, text})
			return "sent to " + id, nil
		},
		dispatchReviewer: func(id, role, agent, by string) (string, error) {
			if f.dispatchErr != nil {
				return "", f.dispatchErr
			}
			f.dispatches = append(f.dispatches, struct{ Task, Role, Agent, By string }{id, role, agent, by})
			return "started reviewer " + id, nil
		},
		enforce: func(b Task, action, by string) (string, error) {
			f.enforceCalls = append(f.enforceCalls, struct{ Task, Action, By string }{b.ID, action, by})
			if f.enforceFn != nil {
				return f.enforceFn(b, action, by)
			}
			if f.enforceErr != nil {
				return "", f.enforceErr
			}
			return "AUTO: [" + by + " L5 C3]", nil
		},
		event: func(e Event) error {
			f.events = append(f.events, e)
			return nil
		},
		journal: func(r journalRecord) error {
			f.journal = append(f.journal, r)
			return nil
		},
		now: func() time.Time { return f.now },
	}
}

func TestReviewPingPongLifecycleHeadDedupAndEscalation(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Repo = "/src/app"
	cfg.Repos = map[string]string{"svc": "/src/svc"}

	impl := Task{
		ID:          "task-impl",
		Title:       "Add rate limiter middleware",
		Status:      StatusInProgress,
		Priority:    2,
		Parent:      "epic-1",
		Labels:      []string{"repo:svc"},
		Description: "Design: token bucket per tenant.\n\n## Acceptance\n- Enforces burst limit\n- Returns 429 with Retry-After",
	}
	f := newFakeReviewEnv(impl)
	f.headInfo["task-impl"] = reviewHeadInfo{
		HeadSHA: testHeadSHA1,
		Branch:  "topic/rate-limiter",
		Workdir: "/wt/task-impl",
		PRURL:   "https://github.com/acme/svc/pull/12",
	}
	// Newly spawned reviewer has no running agent yet, so tell fails and dispatch runs.
	f.tellErr["rev-1"] = errors.New("rev-1 has no worker running")

	// Round 1 request with --spawn creates a worktree-free sibling reviewer task (never parented under impl).
	res1, err := requestReview(cfg, f.env(), "task-impl", ReviewRequestOpts{
		SpawnReviewer: true,
		MaxRounds:     2,
		By:            "coordinator",
	})
	if err != nil {
		t.Fatalf("round 1 requestReview: %v", err)
	}
	if res1.Deduplicated || res1.SpawnedTask != "rev-1" || res1.State.CurrentRound != 1 || res1.State.State != reviewStatePending {
		t.Fatalf("unexpected round 1 result: %+v", res1)
	}
	if len(f.created) != 1 {
		t.Fatalf("expected 1 created reviewer task, got %d", len(f.created))
	}
	if f.created[0].Parent != "epic-1" {
		t.Errorf("reviewer task parent = %q, want sibling parent epic-1 (never task-impl)", f.created[0].Parent)
	}
	if !strings.Contains(strings.Join(f.created[0].Labels, ","), "role:reviewer") || !strings.Contains(strings.Join(f.created[0].Labels, ","), "repo:svc") {
		t.Errorf("reviewer task labels = %v, want role:reviewer and repo:svc", f.created[0].Labels)
	}
	if !strings.Contains(res1.Prompt, "Enforces burst limit") || !strings.Contains(res1.Prompt, "quartermaster review verdict task-impl --head "+testHeadSHA1) {
		t.Errorf("round 1 prompt missing acceptance criteria or verdict command:\n%s", res1.Prompt)
	}
	if len(f.dispatches) != 1 || f.dispatches[0].Task != "rev-1" {
		t.Fatalf("expected reviewer dispatch for rev-1, got %+v", f.dispatches)
	}

	// Head-SHA deduplication: repeating request for the exact same pending head is a no-op.
	dup1, err := requestReview(cfg, f.env(), "task-impl", ReviewRequestOpts{HeadSHA: testHeadSHA1, SpawnReviewer: true})
	if err != nil {
		t.Fatalf("duplicate pending request failed: %v", err)
	}
	if !dup1.Deduplicated || dup1.State.CurrentRound != 1 || len(f.created) != 1 || len(f.dispatches) != 1 {
		t.Fatalf("duplicate pending request should not increment round or dispatch: %+v", dup1)
	}

	// Stale verdict head SHA must fail closed.
	if _, err := recordReviewVerdict(f.env(), "task-impl", ReviewVerdictInput{
		Verdict:  "cannot_merge",
		HeadSHA:  testHeadSHA2,
		Summary:  "wrong sha",
		Findings: []ReviewFinding{{File: "limiter.go", Line: 10, Summary: "bug"}},
	}); err == nil || !strings.Contains(err.Error(), "stale verdict head") {
		t.Fatalf("expected stale verdict head error, got %v", err)
	}

	// cannot_merge without concrete blocking finding must fail closed.
	if _, err := recordReviewVerdict(f.env(), "task-impl", ReviewVerdictInput{
		Verdict: "cannot merge",
		HeadSHA: testHeadSHA1,
		Summary: "needs polish",
	}); err == nil || !strings.Contains(err.Error(), "blocking --finding") {
		t.Fatalf("expected missing finding error, got %v", err)
	}

	// Round 1 cannot_merge verdict routes structured findings to implementer via tell.
	f.now = f.now.Add(2 * time.Minute)
	v1, err := recordReviewVerdict(f.env(), "task-impl", ReviewVerdictInput{
		Verdict: "cannot merge",
		HeadSHA: testHeadSHA1,
		Summary: "Missing Retry-After header and map race",
		Findings: []ReviewFinding{
			{File: "limiter.go", Line: 42, Summary: "unsynchronized bucket map write", Consequence: "panics under concurrent requests"},
			{File: "limiter.go", Line: 78, Summary: "429 omits Retry-After", Consequence: "violates acceptance criterion"},
		},
		Later: []string{"rename helper var"},
	})
	if err != nil {
		t.Fatalf("round 1 verdict: %v", err)
	}
	if v1.Escalated || !v1.Routed || v1.State.State != reviewStateChanges {
		t.Fatalf("unexpected round 1 verdict result: %+v", v1)
	}
	if len(f.tells) != 1 || f.tells[0].Task != "task-impl" ||
		!strings.Contains(f.tells[0].Text, "limiter.go:42: unsynchronized bucket map write — panics under concurrent requests") ||
		!strings.Contains(f.tells[0].Text, "round 2/2") {
		t.Fatalf("unexpected implementer tell feedback: %+v", f.tells)
	}
	if f.statuses["task-impl"] == StatusNeedsMe {
		t.Fatal("round 1 under cap should not escalate to needs_me")
	}

	// Head-SHA deduplication: cannot request round 2 on the exact same unfixed head SHA1.
	if _, err := requestReview(cfg, f.env(), "task-impl", ReviewRequestOpts{HeadSHA: testHeadSHA1}); err == nil || !strings.Contains(err.Error(), "already received cannot_merge") {
		t.Fatalf("expected same-head rejection after cannot_merge, got %v", err)
	}

	// Implementer commits head SHA2; reviewer rev-1 is now running, so tell delivers round 2 prompt.
	delete(f.tellErr, "rev-1")
	f.now = f.now.Add(5 * time.Minute)
	res2, err := requestReview(cfg, f.env(), "task-impl", ReviewRequestOpts{HeadSHA: testHeadSHA2})
	if err != nil {
		t.Fatalf("round 2 requestReview: %v", err)
	}
	if res2.State.CurrentRound != 2 || res2.State.State != reviewStatePending || res2.State.ReviewerTask != "rev-1" {
		t.Fatalf("unexpected round 2 state: %+v", res2)
	}
	if len(f.tells) != 2 || f.tells[1].Task != "rev-1" || !strings.Contains(f.tells[1].Text, "Prior round 1/2") {
		t.Fatalf("round 2 should tell existing reviewer rev-1 with prior findings: %+v", f.tells)
	}

	// Round 2 still cannot_merge -> cap (2/2) reached -> escalates cleanly to needs_me without telling implementer.
	f.now = f.now.Add(3 * time.Minute)
	v2, err := recordReviewVerdict(f.env(), "task-impl", ReviewVerdictInput{
		Verdict: "cannot_merge",
		HeadSHA: testHeadSHA2,
		Summary: "Burst refill still allows negative tokens",
		Findings: []ReviewFinding{
			{File: "limiter.go", Line: 51, Summary: "clock jump produces negative token balance", Consequence: "permanently blocks tenant"},
		},
	})
	if err != nil {
		t.Fatalf("round 2 verdict: %v", err)
	}
	if !v2.Escalated || v2.Routed || v2.State.State != reviewStateEscalated {
		t.Fatalf("round 2 cap should escalate without routing: %+v", v2)
	}
	if f.statuses["task-impl"] != StatusNeedsMe {
		t.Fatalf("task status = %q, want needs_me", f.statuses["task-impl"])
	}
	if len(f.tells) != 2 {
		t.Fatalf("escalation must not tell implementer (got %d tells)", len(f.tells))
	}
	// Structured QUESTION/OPTIONS note must be parseable for approval taps, with no class ritual.
	q, ok := parseNeedsMeQuestion(f.tasks["task-impl"].Notes)
	if !ok || q.ClassN != -1 || q.stopReason() != "" || q.recommendation() == nil || *q.recommendation() != 1 {
		t.Fatalf("escalation note should produce parseable routine QUESTION/OPTIONS rec=1: ok=%v q=%+v\nnotes:\n%s", ok, q, f.tasks["task-impl"].Notes)
	}

	// Further requests while escalated fail closed; automated callers cannot --reset.
	if _, err := requestReview(cfg, f.env(), "task-impl", ReviewRequestOpts{HeadSHA: testHeadSHA3, By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "escalated") {
		t.Fatalf("expected escalated refusal, got %v", err)
	}
	if _, err := requestReview(cfg, f.env(), "task-impl", ReviewRequestOpts{HeadSHA: testHeadSHA3, Reset: true, By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "--by human") {
		t.Fatalf("automated --reset must be refused, got %v", err)
	}

	// TJ can explicitly --reset --by TJ and pass on head SHA3.
	f.tasks["task-impl"] = func() Task { b := f.tasks["task-impl"]; b.Status = StatusInProgress; return b }()
	res3, err := requestReview(cfg, f.env(), "task-impl", ReviewRequestOpts{HeadSHA: testHeadSHA3, Reset: true, By: "TJ"})
	if err != nil || res3.State.CurrentRound != 1 || res3.State.State != reviewStatePending {
		t.Fatalf("TJ reset failed: res=%+v err=%v", res3, err)
	}
	v3, err := recordReviewVerdict(f.env(), "task-impl", ReviewVerdictInput{
		Verdict: "can merge",
		HeadSHA: testHeadSHA3,
		Summary: "All blockers resolved and race tests pass",
	})
	if err != nil || v3.State.State != reviewStateApproved || v3.State.PassedHeadSHA != testHeadSHA3 || !v3.Routed {
		t.Fatalf("round 3 can_merge failed: res=%+v err=%v", v3, err)
	}
	// Passing verdict must auto-close and resolve the spawned sibling reviewer,
	// while leaving the implementer task untouched.
	if !slices.Equal(v3.ReviewerClosed, []string{"rev-1"}) || !slices.Equal(v3.ReviewerResolved, []string{"rev-1"}) {
		t.Fatalf("expected rev-1 closed & resolved on can_merge, got closed=%v resolved=%v cleanup=%q",
			v3.ReviewerClosed, v3.ReviewerResolved, v3.ReviewerCleanup)
	}
	if f.tasks["rev-1"].Status != StatusClosed || !strings.Contains(f.tasks["rev-1"].CloseReason, "All blockers resolved and race tests pass") {
		t.Fatalf("rev-1 should be closed with verdict summary, got status=%q reason=%q", f.tasks["rev-1"].Status, f.tasks["rev-1"].CloseReason)
	}
	if f.tasks["task-impl"].Status != StatusInProgress {
		t.Fatalf("implementer task must never be closed by reviewer cleanup, got status=%q", f.tasks["task-impl"].Status)
	}

	// Repeating request on already-passed head deduplicates cleanly.
	dupPass, err := requestReview(cfg, f.env(), "task-impl", ReviewRequestOpts{HeadSHA: testHeadSHA3})
	if err != nil || !dupPass.Deduplicated {
		t.Fatalf("already-passed head should deduplicate: res=%+v err=%v", dupPass, err)
	}
}

func TestReviewLoopTickerNewHeadTriggerAndTellFailureFallback(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	now := time.Date(2026, 11, 26, 15, 0, 0, 0, time.UTC)

	impl := Task{ID: "task-pp", Title: "Refactor cache", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
	f := newFakeReviewEnv(impl)
	f.tellErr["task-pp"] = errors.New("task-pp has no worker running")

	// Ticker detects first clean head on review:required task -> emits exactly one review_needed event.
	curHead := testHeadSHA1
	var tickerEvents []Event
	trigEnv := reviewLoopTriggerEnv{
		resolveHead: func(th Thread) (string, bool) { return curHead, true },
		event:       func(e Event) error { tickerEvents = append(tickerEvents, e); return nil },
	}
	threads := []Thread{{Task: impl, Agent: &Agent{Name: "task-pp", Status: "idle"}}}
	checkReviewLoopsPass(cfg, trigEnv, threads, now)
	checkReviewLoopsPass(cfg, trigEnv, threads, now.Add(time.Minute))
	if len(tickerEvents) != 1 || tickerEvents[0].Kind != EventReviewNeeded || tickerEvents[0].Clears.Key != testHeadSHA1 {
		t.Fatalf("expected 1 deduplicated review_needed event for sha1, got %+v", tickerEvents)
	}

	// Request + cannot_merge verdict while implementer is offline falls back to review_feedback inbox event.
	if _, err := requestReview(cfg, f.env(), "task-pp", ReviewRequestOpts{HeadSHA: testHeadSHA1}); err != nil {
		t.Fatalf("request sha1: %v", err)
	}
	// Inbox condition for review_needed on sha1 is now obsolete once requested.
	if !inboxObsolete(InboxItem{Event: tickerEvents[0]}, map[string]Thread{"task-pp": threads[0]}) {
		t.Fatal("review_needed inbox item should become obsolete once review request starts for that head")
	}

	v1, err := recordReviewVerdict(f.env(), "task-pp", ReviewVerdictInput{
		Verdict:  "cannot_merge",
		HeadSHA:  testHeadSHA1,
		Summary:  "TTL bug",
		Findings: []ReviewFinding{{File: "cache.go", Line: 19, Summary: "zero TTL never expires"}},
	})
	if err != nil || v1.Routed {
		t.Fatalf("offline verdict should record without failing: v1=%+v err=%v", v1, err)
	}
	if len(f.events) != 1 || f.events[0].Kind != EventReviewFeedback {
		t.Fatalf("expected review_feedback fallback event, got %+v", f.events)
	}

	// Same head SHA1 must not trigger another review_needed.
	checkReviewLoopsPass(cfg, trigEnv, threads, now.Add(2*time.Minute))
	if len(tickerEvents) != 1 {
		t.Fatalf("same head sha1 should not emit second review_needed: %+v", tickerEvents)
	}

	// Pushing new head SHA2 emits exactly one review_needed for uncapped round 2 (never 2/0).
	curHead = testHeadSHA2
	checkReviewLoopsPass(cfg, trigEnv, threads, now.Add(3*time.Minute))
	checkReviewLoopsPass(cfg, trigEnv, threads, now.Add(4*time.Minute))
	if len(tickerEvents) != 2 || tickerEvents[1].Clears.Key != testHeadSHA2 || !strings.Contains(tickerEvents[1].Summary, "round 2;") || strings.Contains(tickerEvents[1].Summary, "/0") {
		t.Fatalf("expected 1 review_needed for sha2 round 2 (uncapped), got %+v", tickerEvents)
	}
}

func TestReviewCLIAndContextRendering(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	impl := Task{ID: "task-cli", Title: "Add metrics exporter", Status: StatusInProgress}
	f := newFakeReviewEnv(impl)

	// Request via CLI (--json).
	var buf bytes.Buffer
	if err := reviewCmd(cfg, f.env(), []string{"request", "task-cli", "--head", testHeadSHA1, "--max-rounds", "3", "--json"}, strings.NewReader(""), &buf); err != nil {
		t.Fatalf("reviewCmd request: %v", err)
	}
	var reqRes ReviewRequestResult
	if err := json.Unmarshal(buf.Bytes(), &reqRes); err != nil || reqRes.State.CurrentRound != 1 || reqRes.State.MaxRounds != 3 {
		t.Fatalf("unexpected request JSON: %v\n%s", err, buf.String())
	}

	// Verdict via JSON stdin (--file -).
	payload := `{"verdict":"cannot_merge","head_sha":"` + testHeadSHA1 + `","summary":"Missing timeout","findings":[{"file":"metrics.go","line":12,"summary":"no HTTP timeout","consequence":"hangs worker"}]}`
	buf.Reset()
	if err := reviewCmd(cfg, f.env(), []string{"verdict", "task-cli", "--file", "-", "--json"}, strings.NewReader(payload), &buf); err != nil {
		t.Fatalf("reviewCmd verdict --file -: %v", err)
	}
	var vRes ReviewVerdictResult
	if err := json.Unmarshal(buf.Bytes(), &vRes); err != nil || vRes.Verdict != reviewVerdictCannotMerge || !vRes.Routed {
		t.Fatalf("unexpected verdict JSON: %v\n%s", err, buf.String())
	}

	// Status CLI (single task + list).
	buf.Reset()
	if err := reviewCmd(cfg, f.env(), []string{"status", "task-cli"}, strings.NewReader(""), &buf); err != nil {
		t.Fatalf("reviewCmd status: %v", err)
	}
	if !strings.Contains(buf.String(), "changes_requested") || !strings.Contains(buf.String(), "metrics.go:12") {
		t.Errorf("status text missing details:\n%s", buf.String())
	}

	// Context rendering surfaces review_loop in both text and JSON.
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	threads := []Thread{{Task: impl, Agent: &Agent{Name: "task-cli", Kind: "pi", Status: "idle"}}}
	txt := renderContext(cfg, threads, nil, nil, nil, TickerState{}, nil, now)
	if !strings.Contains(txt, "review: round 1/3 changes_requested @1111111") {
		t.Errorf("context text missing review loop line:\n%s", txt)
	}
	jsonOut, err := renderContextWith(cfg, threads, nil, nil, nil, TickerState{}, nil, now, ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("context JSON: %v", err)
	}
	var doc struct {
		Threads []struct {
			Task       string `json:"task"` // compat: phase B (#434)
			ReviewLoop string `json:"review_loop"`
		} `json:"threads"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &doc); err != nil || len(doc.Threads) != 1 || !strings.Contains(doc.Threads[0].ReviewLoop, "changes_requested") {
		t.Fatalf("context JSON missing review_loop: %v %+v", err, doc.Threads)
	}
}

func TestReviewRiskPathSecurityRoleSelectionAndFallback(t *testing.T) {
	noWorktree := false
	secPatterns := []string{
		"**/auth/**",
		"**/iam/**",
		"**/.github/workflows/**",
		"**/migrations/**",
	}

	t.Run("routes matching diff to configured security-review role", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		cfg.Repo = "/src/app"
		cfg.Review.SecurityPaths = secPatterns
		cfg.Roles = map[string]RoleConfig{
			"security-review": {Worktree: &noWorktree, Brief: roleReviewer},
		}

		impl := Task{ID: "task-sec", Title: "Add OIDC token check", Status: StatusInProgress, Priority: 2, Parent: "epic-sec"}
		f := newFakeReviewEnv(impl)
		f.changedFiles[testHeadSHA1] = []string{"pkg/auth/oidc.go", "pkg/http/server.go"}
		f.tellErr["rev-1"] = errors.New("not running")

		res, err := requestReview(cfg, f.env(), "task-sec", ReviewRequestOpts{
			HeadSHA:       testHeadSHA1,
			SpawnReviewer: true,
			By:            "coordinator",
		})
		if err != nil {
			t.Fatalf("requestReview: %v", err)
		}
		if res.ReviewerRole != "security-review" {
			t.Fatalf("ReviewerRole = %q, want security-review", res.ReviewerRole)
		}
		if !slices.Equal(res.MatchedSecurityPaths, []string{"pkg/auth/oidc.go"}) {
			t.Fatalf("MatchedSecurityPaths = %v, want [pkg/auth/oidc.go]", res.MatchedSecurityPaths)
		}
		if len(f.created) != 1 || !slices.Contains(f.created[0].Labels, "role:security-review") {
			t.Fatalf("created task labels = %+v, want role:security-review", f.created)
		}
		if len(f.dispatches) != 1 || f.dispatches[0].Role != "security-review" {
			t.Fatalf("dispatches = %+v, want role=security-review", f.dispatches)
		}
		if !strings.Contains(res.Prompt, "Review role: `security-review`") || !strings.Contains(res.Prompt, "pkg/auth/oidc.go") {
			t.Errorf("prompt missing security role context:\n%s", res.Prompt)
		}
		if !strings.Contains(f.created[0].Description, "pkg/auth/oidc.go") {
			t.Errorf("reviewer description missing matched security path:\n%s", f.created[0].Description)
		}
	})

	t.Run("falls back to reviewer when security role is not configured", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		cfg.Repo = "/src/app"
		cfg.Review.SecurityPaths = secPatterns
		// Intentionally omit cfg.Roles["security-review"].

		impl := Task{ID: "task-fallback", Title: "Update CI workflow", Status: StatusInProgress, Priority: 2}
		f := newFakeReviewEnv(impl)
		f.changedFiles[testHeadSHA1] = []string{".github/workflows/ci.yml"}
		f.tellErr["rev-1"] = errors.New("not running")

		res, err := requestReview(cfg, f.env(), "task-fallback", ReviewRequestOpts{
			HeadSHA:       testHeadSHA1,
			SpawnReviewer: true,
			By:            "coordinator",
		})
		if err != nil {
			t.Fatalf("requestReview: %v", err)
		}
		if res.ReviewerRole != roleReviewer {
			t.Fatalf("ReviewerRole = %q, want fallback %q", res.ReviewerRole, roleReviewer)
		}
		if len(f.created) != 1 || !slices.Contains(f.created[0].Labels, "role:reviewer") {
			t.Fatalf("created task labels = %+v, want role:reviewer", f.created)
		}
		if len(f.dispatches) != 1 || f.dispatches[0].Role != roleReviewer {
			t.Fatalf("dispatches = %+v, want role=reviewer", f.dispatches)
		}
	})

	t.Run("routes non-matching diff to plain reviewer even when security role exists", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		cfg.Repo = "/src/app"
		cfg.Review.SecurityPaths = secPatterns
		cfg.Review.SecurityRole = "custom-sec"
		cfg.Roles = map[string]RoleConfig{
			"custom-sec": {Worktree: &noWorktree, Brief: roleReviewer},
		}

		impl := Task{ID: "task-normal", Title: "Tune cache size", Status: StatusInProgress, Priority: 2}
		f := newFakeReviewEnv(impl)
		f.changedFiles[testHeadSHA1] = []string{"pkg/cache/lru.go", "pkg/authz/helper.go"}
		f.tellErr["rev-1"] = errors.New("not running")

		res, err := requestReview(cfg, f.env(), "task-normal", ReviewRequestOpts{
			HeadSHA:       testHeadSHA1,
			SpawnReviewer: true,
			By:            "coordinator",
		})
		if err != nil {
			t.Fatalf("requestReview: %v", err)
		}
		if res.ReviewerRole != roleReviewer || len(res.MatchedSecurityPaths) != 0 {
			t.Fatalf("unexpected non-security routing: role=%q matched=%v", res.ReviewerRole, res.MatchedSecurityPaths)
		}
		if len(f.dispatches) != 1 || f.dispatches[0].Role != roleReviewer {
			t.Fatalf("dispatches = %+v, want role=reviewer", f.dispatches)
		}
	})

	t.Run("round 2 escalates from reviewer to security-review and cleans up both on can_merge", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		cfg.Repo = "/src/app"
		cfg.Review.SecurityPaths = secPatterns
		cfg.Roles = map[string]RoleConfig{
			"security-review": {Worktree: &noWorktree, Brief: roleReviewer},
		}

		impl := Task{ID: "task-esc", Title: "Add tenant filter", Status: StatusInProgress, Priority: 2}
		f := newFakeReviewEnv(impl)
		f.changedFiles[testHeadSHA1] = []string{"pkg/query/filter.go"}
		f.changedFiles[testHeadSHA2] = []string{"pkg/query/filter.go", "db/migrations/002_tenant.sql"}
		f.tellErr["rev-1"] = errors.New("not running")
		f.tellErr["rev-2"] = errors.New("not running")

		r1, err := requestReview(cfg, f.env(), "task-esc", ReviewRequestOpts{HeadSHA: testHeadSHA1, SpawnReviewer: true})
		if err != nil || r1.SpawnedTask != "rev-1" || r1.ReviewerRole != roleReviewer {
			t.Fatalf("round 1 unexpected: res=%+v err=%v", r1, err)
		}
		if _, err := recordReviewVerdict(f.env(), "task-esc", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA1,
			Summary:  "Missing DB index",
			Findings: []ReviewFinding{{File: "pkg/query/filter.go", Line: 20, Summary: "full table scan"}},
		}); err != nil {
			t.Fatalf("round 1 verdict: %v", err)
		}

		// Round 2 touches migrations/** -> spawns a fresh role:security-review sibling instead of reusing plain rev-1.
		r2, err := requestReview(cfg, f.env(), "task-esc", ReviewRequestOpts{HeadSHA: testHeadSHA2, SpawnReviewer: true})
		if err != nil || r2.SpawnedTask != "rev-2" || r2.ReviewerRole != "security-review" {
			t.Fatalf("round 2 should escalate to security-review rev-2: res=%+v err=%v", r2, err)
		}

		v2, err := recordReviewVerdict(f.env(), "task-esc", ReviewVerdictInput{
			Verdict: "can_merge",
			HeadSHA: testHeadSHA2,
			Summary: "Migration and query verified",
		})
		if err != nil {
			t.Fatalf("round 2 verdict: %v", err)
		}
		if !slices.Equal(v2.ReviewerClosed, []string{"rev-1", "rev-2"}) || !slices.Equal(v2.ReviewerResolved, []string{"rev-1", "rev-2"}) {
			t.Fatalf("expected both rev-1 and rev-2 cleaned up, got closed=%v resolved=%v", v2.ReviewerClosed, v2.ReviewerResolved)
		}
		if f.tasks["task-esc"].Status != StatusInProgress {
			t.Fatalf("implementer status = %q, want in_progress", f.tasks["task-esc"].Status)
		}
	})
}

func TestReviewGitChangedFilesAndCommitsAheadIntegration(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test User",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test User",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
	baseSHA := runGit("rev-parse", "HEAD")

	// Fresh branch at base commit has 0 commits ahead of main.
	runGit("checkout", "-b", "topic/auth-update")
	if gitWorktreeHasCommitsAhead(repo, "main", baseSHA) {
		t.Fatal("fresh branch at base commit should report no commits ahead")
	}

	// Commit a change under pkg/auth/ and verify real git diff inspection selects security-review.
	authDir := filepath.Join(repo, "pkg", "auth")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authDir, "verify.go"), []byte("package auth\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "pkg/auth/verify.go")
	runGit("commit", "-m", "add auth verifier")
	headSHA := runGit("rev-parse", "HEAD")

	if !gitWorktreeHasCommitsAhead(repo, "main", headSHA) {
		t.Fatal("branch with new commit should report commits ahead")
	}

	files, err := gitChangedFiles(repo, "main", headSHA)
	if err != nil {
		t.Fatalf("gitChangedFiles: %v", err)
	}
	if !slices.Equal(files, []string{"pkg/auth/verify.go"}) {
		t.Fatalf("gitChangedFiles = %v, want [pkg/auth/verify.go]", files)
	}

	noWorktree := false
	cfg := defaultConfig()
	cfg.Repo = repo
	cfg.BaseBranch = "main"
	cfg.Review.SecurityPaths = []string{"**/auth/**", "**/iam/**"}
	cfg.Roles = map[string]RoleConfig{
		"security-review": {Worktree: &noWorktree, Brief: roleReviewer},
	}

	impl := Task{ID: "task-git", Title: "Verify tokens", Status: StatusInProgress, Priority: 2}
	f := newFakeReviewEnv(impl)
	f.headInfo["task-git"] = reviewHeadInfo{HeadSHA: headSHA, Workdir: repo, Branch: "topic/auth-update"}
	f.tellErr["rev-1"] = errors.New("not running")
	env := f.env()
	env.changedFiles = func(b Task, info reviewHeadInfo) ([]string, error) {
		return liveChangedFiles(cfg, b, info)
	}

	res, err := requestReview(cfg, env, "task-git", ReviewRequestOpts{SpawnReviewer: true, By: "ticker"})
	if err != nil {
		t.Fatalf("requestReview with real git diff: %v", err)
	}
	if res.ReviewerRole != "security-review" || !slices.Equal(res.MatchedSecurityPaths, []string{"pkg/auth/verify.go"}) {
		t.Fatalf("unexpected real-git routing: role=%q matched=%v", res.ReviewerRole, res.MatchedSecurityPaths)
	}
}

func TestReviewAutoTriggerOnTickerAndFallbackGates(t *testing.T) {
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)

	t.Run("auto-triggers pre-PR and round-2 heads with dedup", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()

		impl := Task{ID: "task-auto", Title: "Add parser", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
		f := newFakeReviewEnv(impl)
		f.tellErr["rev-1"] = errors.New("not running")
		f.enforceFn = func(b Task, action, by string) (string, error) {
			return cfg.enforce(b, action, by)
		}

		curHead := testHeadSHA1
		var tickerEvents []Event
		trigEnv := reviewLoopTriggerEnv{
			resolveHead: func(th Thread) (string, bool) { return curHead, true },
			autoRequest: func(b Task, headSHA, prURL string) (ReviewRequestResult, error) {
				return requestReview(cfg, f.env(), b.ID, ReviewRequestOpts{
					HeadSHA:       headSHA,
					PRURL:         prURL,
					SpawnReviewer: true,
					By:            "ticker",
				})
			},
			event: func(e Event) error { tickerEvents = append(tickerEvents, e); return nil },
		}

		threads := []Thread{{Task: impl, Agent: &Agent{Name: "task-auto", Status: "idle"}}}
		lines1 := checkReviewLoopsPass(cfg, trigEnv, threads, now)
		if len(lines1) != 1 || !strings.Contains(lines1[0], "auto-triggered:") {
			t.Fatalf("expected auto-triggered line on round 1, got %v", lines1)
		}
		if len(tickerEvents) != 0 {
			t.Fatalf("successful auto-trigger should not emit redundant review_needed inbox event, got %+v", tickerEvents)
		}
		if len(f.created) != 1 || len(f.dispatches) != 1 {
			t.Fatalf("expected 1 spawned & dispatched reviewer, got created=%d dispatches=%d", len(f.created), len(f.dispatches))
		}

		// Head-SHA dedup: repeated ticks on sha1 do nothing.
		linesDup := checkReviewLoopsPass(cfg, trigEnv, threads, now.Add(time.Minute))
		if len(linesDup) != 0 || len(f.created) != 1 || len(f.dispatches) != 1 {
			t.Fatalf("duplicate tick on same head should be no-op: lines=%v created=%d", linesDup, len(f.created))
		}

		// Round 1 cannot_merge, then new open-PR head sha2 -> auto-triggers uncapped round 2 (never 2/0).
		if _, err := recordReviewVerdict(f.env(), "task-auto", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA1,
			Summary:  "Edge case panic",
			Findings: []ReviewFinding{{File: "parser.go", Line: 14, Summary: "nil deref on empty input"}},
		}); err != nil {
			t.Fatalf("round 1 verdict: %v", err)
		}
		delete(f.tellErr, "rev-1") // reviewer is now live
		curHead = testHeadSHA2
		threads[0].PR = &PR{State: "OPEN", HeadSHA: testHeadSHA2, URL: "https://github.com/example/repo/pull/42"}

		lines2 := checkReviewLoopsPass(cfg, trigEnv, threads, now.Add(2*time.Minute))
		if len(lines2) != 1 || !strings.Contains(lines2[0], "round 2 ") || strings.Contains(lines2[0], "/0") {
			t.Fatalf("expected uncapped round 2 auto-trigger on sha2, got %v", lines2)
		}
		st, ok, err := loadReviewLoop("task-auto")
		if err != nil || !ok || st.CurrentRound != 2 || st.MaxRounds != 0 || st.State != reviewStatePending || st.Rounds[1].PRURL != "https://github.com/example/repo/pull/42" {
			t.Fatalf("unexpected round 2 state: ok=%v err=%v st=%+v", ok, err, st)
		}
	})

	t.Run("a tripped breaker falls back to one review_needed event; dial-era labels spawn normally", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()

		lowTask := Task{ID: "task-low", Title: "Paused task", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
		if err := tripBreaker("task-low", "repeated review failures", now); err != nil {
			t.Fatal(err)
		}
		f := newFakeReviewEnv(lowTask)
		f.enforceFn = func(b Task, action, by string) (string, error) {
			return cfg.enforce(b, action, by)
		}

		var tickerEvents []Event
		trigEnv := reviewLoopTriggerEnv{
			resolveHead: func(th Thread) (string, bool) { return testHeadSHA1, true },
			autoRequest: func(b Task, headSHA, prURL string) (ReviewRequestResult, error) {
				return requestReview(cfg, f.env(), b.ID, ReviewRequestOpts{
					HeadSHA:       headSHA,
					PRURL:         prURL,
					SpawnReviewer: true,
					By:            "ticker",
				})
			},
			event: func(e Event) error { tickerEvents = append(tickerEvents, e); return nil },
		}
		threads := []Thread{{Task: lowTask, Agent: &Agent{Name: "task-low", Status: "idle"}}}
		checkReviewLoopsPass(cfg, trigEnv, threads, now)
		checkReviewLoopsPass(cfg, trigEnv, threads, now.Add(time.Minute))
		if len(f.created) != 0 || len(f.dispatches) != 0 {
			t.Fatalf("paused task must not spawn reviewer, got created=%d dispatches=%d", len(f.created), len(f.dispatches))
		}
		if len(tickerEvents) != 1 || tickerEvents[0].Kind != EventReviewNeeded || !strings.Contains(tickerEvents[0].Summary, "auto-trigger skipped") {
			t.Fatalf("expected 1 fallback review_needed event with skip reason, got %+v", tickerEvents)
		}

		// A task carrying only dial-era labels spawns its reviewer normally.
		labelled := Task{ID: "task-labelled", Title: "Old labels", Status: StatusInProgress, Labels: []string{reviewRequiredLabel, "autonomy:2", "gate:strict"}}
		f.tasks[labelled.ID] = labelled
		f.tellErr["rev-1"] = errors.New("not running")
		checkReviewLoopsPass(cfg, trigEnv, []Thread{{Task: labelled, Agent: &Agent{Name: "task-labelled", Status: "idle"}}}, now.Add(2*time.Minute))
		if len(f.created) != 1 || len(f.dispatches) != 1 {
			t.Fatalf("dial-era labels blocked the reviewer: created=%d dispatches=%d", len(f.created), len(f.dispatches))
		}
	})

	t.Run("respects auto_trigger = false and held/headless guards", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		off := false
		cfg := defaultConfig()
		cfg.Review.AutoTrigger = &off

		impl := Task{ID: "task-off", Title: "Manual review only", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
		autoCalls := 0
		var events []Event
		trigEnv := reviewLoopTriggerEnv{
			resolveHead: func(th Thread) (string, bool) { return testHeadSHA1, true },
			autoRequest: func(b Task, headSHA, prURL string) (ReviewRequestResult, error) {
				autoCalls++
				return ReviewRequestResult{}, nil
			},
			event: func(e Event) error { events = append(events, e); return nil },
		}
		checkReviewLoopsPass(cfg, trigEnv, []Thread{{Task: impl}}, now)
		if autoCalls != 0 || len(events) != 1 || events[0].Kind != EventReviewNeeded {
			t.Fatalf("auto_trigger=false should emit review_needed without autoRequest: calls=%d events=%+v", autoCalls, events)
		}
	})
}

func TestReviewCanMergeCleanupGuardsAndDeferredResolve(t *testing.T) {
	t.Run("manual non-spawned reviewer is not auto-closed", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		impl := Task{ID: "task-m", Title: "Manual reviewer test", Status: StatusInProgress}
		manualRev := Task{ID: "rev-manual", Title: "Human-managed reviewer", Status: StatusInProgress, Labels: []string{"role:reviewer"}}
		f := newFakeReviewEnv(impl, manualRev)

		if _, err := requestReview(cfg, f.env(), "task-m", ReviewRequestOpts{HeadSHA: testHeadSHA1, ReviewerTask: "rev-manual"}); err != nil {
			t.Fatalf("requestReview: %v", err)
		}
		res, err := recordReviewVerdict(f.env(), "task-m", ReviewVerdictInput{
			Verdict: "can_merge",
			HeadSHA: testHeadSHA1,
			Summary: "Looks good",
		})
		if err != nil {
			t.Fatalf("recordReviewVerdict: %v", err)
		}
		if len(res.ReviewerClosed) != 0 || len(f.closed) != 0 || len(f.resolved) != 0 {
			t.Fatalf("manual non-spawned reviewer should not be auto-closed/resolved: res=%+v closed=%v resolved=%v", res, f.closed, f.resolved)
		}
	})

	t.Run("never closes or resolves implementer task even on corrupted state", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		impl := Task{ID: "task-safe", Title: "Must stay open", Status: StatusInProgress}
		otherImpl := Task{ID: "task-other-impl", Title: "Another implementer", Status: StatusInProgress}
		f := newFakeReviewEnv(impl, otherImpl)

		if err := saveReviewLoop(ReviewLoopState{
			Version:          reviewLoopSchemaVersion,
			Task:             "task-safe",
			ReviewerTask:     "task-safe",
			ReviewerSpawned:  true,
			SpawnedReviewers: []string{"task-safe", "task-other-impl"},
			MaxRounds:        2,
			State:            reviewStatePending,
			CurrentRound:     1,
			LastHeadSHA:      testHeadSHA1,
			Rounds:           []ReviewRound{{Round: 1, HeadSHA: testHeadSHA1}},
		}); err != nil {
			t.Fatal(err)
		}

		res, err := recordReviewVerdict(f.env(), "task-safe", ReviewVerdictInput{
			Verdict: "can_merge",
			HeadSHA: testHeadSHA1,
			Summary: "Verified",
		})
		if err != nil {
			t.Fatalf("recordReviewVerdict: %v", err)
		}
		if len(f.closed) != 0 || len(f.resolved) != 0 || len(res.ReviewerClosed) != 0 {
			t.Fatalf("must never close or resolve implementer tasks: closed=%v resolved=%v", f.closed, f.resolved)
		}
		if f.tasks["task-safe"].Status != StatusInProgress || f.tasks["task-other-impl"].Status != StatusInProgress {
			t.Fatalf("implementer statuses modified: %+v", f.tasks)
		}
	})

	t.Run("defers resolve when reviewer agent is still working and finishes on next ticker pass", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		impl := Task{ID: "task-def", Title: "Deferred resolve", Status: StatusInProgress}
		f := newFakeReviewEnv(impl)
		f.tellErr["rev-1"] = errors.New("not running")

		if _, err := requestReview(cfg, f.env(), "task-def", ReviewRequestOpts{HeadSHA: testHeadSHA1, SpawnReviewer: true}); err != nil {
			t.Fatalf("requestReview: %v", err)
		}
		// Simulate the reviewer agent invoking `quartermaster review verdict` mid-turn.
		f.resolveErr["rev-1"] = errors.New("rev-1's agent is still working")

		res, err := recordReviewVerdict(f.env(), "task-def", ReviewVerdictInput{
			Verdict: "can_merge",
			HeadSHA: testHeadSHA1,
			Summary: "Clean diff and passing tests",
		})
		if err != nil {
			t.Fatalf("recordReviewVerdict should succeed even when resolve defers: %v", err)
		}
		if !slices.Equal(res.ReviewerClosed, []string{"rev-1"}) || len(res.ReviewerResolved) != 0 {
			t.Fatalf("expected rev-1 closed and resolve deferred: closed=%v resolved=%v", res.ReviewerClosed, res.ReviewerResolved)
		}
		if !slices.Equal(res.State.PendingResolveTasks, []string{"rev-1"}) {
			t.Fatalf("PendingResolveTasks = %v, want [rev-1]", res.State.PendingResolveTasks)
		}

		// Reviewer finishes its turn -> next ticker pass resolves rev-1 and clears PendingResolveTasks.
		delete(f.resolveErr, "rev-1")
		trigEnv := reviewLoopTriggerEnv{
			show:            f.env().show,
			resolveReviewer: f.env().resolveReviewer,
		}
		lines := checkReviewLoopsPass(cfg, trigEnv, nil, f.now.Add(15*time.Second))
		if len(lines) != 1 || !strings.Contains(lines[0], "resolved finished reviewer rev-1") {
			t.Fatalf("expected deferred resolve on next tick, got %v", lines)
		}
		if !slices.Equal(f.resolved, []string{"rev-1"}) {
			t.Fatalf("resolved = %v, want [rev-1]", f.resolved)
		}
		st, ok, err := loadReviewLoop("task-def")
		if err != nil || !ok || len(st.PendingResolveTasks) != 0 {
			t.Fatalf("PendingResolveTasks should be empty after deferred resolve: ok=%v err=%v pending=%v", ok, err, st.PendingResolveTasks)
		}
	})

	t.Run("skips cleanup when the reviewer is paused without failing verdict", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		impl := Task{ID: "task-lowrev", Title: "Paused reviewer cleanup", Status: StatusInProgress}
		f := newFakeReviewEnv(impl)
		f.tellErr["rev-1"] = errors.New("not running")

		if _, err := requestReview(cfg, f.env(), "task-lowrev", ReviewRequestOpts{HeadSHA: testHeadSHA1, SpawnReviewer: true}); err != nil {
			t.Fatalf("requestReview: %v", err)
		}
		if err := tripBreaker("rev-1", "repeated cleanup failures", f.now); err != nil {
			t.Fatal(err)
		}
		f.enforceFn = func(b Task, action, by string) (string, error) {
			return cfg.enforce(b, action, by)
		}

		res, err := recordReviewVerdict(f.env(), "task-lowrev", ReviewVerdictInput{
			Verdict: "can_merge",
			HeadSHA: testHeadSHA1,
			Summary: "Approved",
		})
		if err != nil {
			t.Fatalf("verdict should succeed even when cleanup is skipped: %v", err)
		}
		if len(res.ReviewerClosed) != 0 || len(res.ReviewerResolved) != 0 || !strings.Contains(res.ReviewerCleanup, "cleanup skipped") {
			t.Fatalf("expected cleanup skipped while paused, got res=%+v", res)
		}
		if f.tasks["rev-1"].Status == StatusClosed {
			t.Fatal("paused rev-1 should remain open")
		}
	})

	t.Run("liveReviewLoopEnv refuses only a tripped breaker", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		impl := Task{ID: "task-l4-rev", Title: "Active impl without next", Status: StatusInProgress, Labels: []string{reviewRequiredLabel, "autonomy:2"}}
		liveEnv := liveReviewLoopEnv(cfg, Herdr{})
		prefix, err := liveEnv.enforce(impl, "dispatch", "ticker")
		if err != nil || prefix != "AUTO: [ticker]" {
			t.Fatalf("liveReviewLoopEnv enforce(dispatch) = %q, %v; want AUTO: [ticker]", prefix, err)
		}
		lowImpl := Task{ID: "task-l2-rev", Title: "Paused impl", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
		if err := tripBreaker("task-l2-rev", "repeated failures", time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := liveEnv.enforce(lowImpl, "dispatch", "ticker"); !errors.Is(err, errBreaker) {
			t.Fatalf("liveReviewLoopEnv enforce(dispatch) while paused = %v, want errBreaker", err)
		}
	})
}

func TestReviewUncappedDefaultAndExplicitMaxRounds(t *testing.T) {
	t.Run("default uncapped runs 4 distinct-head rounds without escalating, rejects duplicate heads, and never renders /0", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		impl := Task{
			ID:          "task-uncap",
			Title:       "Uncapped review loop",
			Status:      StatusInProgress,
			Priority:    2,
			Labels:      []string{reviewRequiredLabel},
			Description: "## Acceptance\n- Passes all checks",
		}
		f := newFakeReviewEnv(impl)
		f.tellErr["rev-1"] = errors.New("not running")

		heads := []string{testHeadSHA1, testHeadSHA2, testHeadSHA3, testHeadSHA4}
		for i, sha := range heads[:3] {
			roundNum := i + 1
			res, err := requestReview(cfg, f.env(), "task-uncap", ReviewRequestOpts{
				HeadSHA:       sha,
				SpawnReviewer: i == 0,
				By:            "coordinator",
			})
			if err != nil {
				t.Fatalf("round %d request: %v", roundNum, err)
			}
			if res.State.MaxRounds != 0 || res.State.CurrentRound != roundNum || res.State.State != reviewStatePending {
				t.Fatalf("round %d state = %+v, want MaxRounds=0 CurrentRound=%d pending", roundNum, res.State, roundNum)
			}
			if strings.Contains(res.Message, "/0") || strings.Contains(res.Prompt, "/0") {
				t.Fatalf("round %d request rendered /0: msg=%q prompt=%q", roundNum, res.Message, res.Prompt)
			}
			if i == 0 {
				delete(f.tellErr, "rev-1")
			}

			// Duplicate pending request deduplicates cleanly without /0.
			dup, err := requestReview(cfg, f.env(), "task-uncap", ReviewRequestOpts{HeadSHA: sha})
			if err != nil || !dup.Deduplicated || strings.Contains(dup.Message, "/0") {
				t.Fatalf("round %d duplicate pending request: res=%+v err=%v", roundNum, dup, err)
			}

			f.now = f.now.Add(2 * time.Minute)
			v, err := recordReviewVerdict(f.env(), "task-uncap", ReviewVerdictInput{
				Verdict:  "cannot_merge",
				HeadSHA:  sha,
				Summary:  fmt.Sprintf("Blocker from round %d", roundNum),
				Findings: []ReviewFinding{{File: "main.go", Line: roundNum * 10, Summary: fmt.Sprintf("defect %d", roundNum)}},
			})
			if err != nil {
				t.Fatalf("round %d verdict: %v", roundNum, err)
			}
			if v.Escalated || !v.Routed || v.State.State != reviewStateChanges || v.State.MaxRounds != 0 {
				t.Fatalf("round %d uncapped verdict should route without escalating: %+v", roundNum, v)
			}
			if strings.Contains(v.Message, "/0") {
				t.Fatalf("round %d verdict message rendered /0: %q", roundNum, v.Message)
			}
			if f.statuses["task-uncap"] == StatusNeedsMe {
				t.Fatalf("round %d uncapped loop must not set needs_me", roundNum)
			}

			// Same head that just got cannot_merge is still refused (without /0).
			if _, err := requestReview(cfg, f.env(), "task-uncap", ReviewRequestOpts{HeadSHA: sha}); err == nil || !strings.Contains(err.Error(), "already received cannot_merge") || strings.Contains(err.Error(), "/0") {
				t.Fatalf("round %d duplicate head after cannot_merge: err=%v", roundNum, err)
			}
		}

		// Reloading persisted state must keep MaxRounds == 0 (never force back to 2).
		st, ok, err := loadReviewLoop("task-uncap")
		if err != nil || !ok || st.MaxRounds != 0 || st.CurrentRound != 3 {
			t.Fatalf("reloaded state = %+v (ok=%v err=%v), want MaxRounds=0 CurrentRound=3", st, ok, err)
		}

		// Context line and review status (single + table) must show round 3, never 3/0.
		if ctxLine := reviewLoopContextLine("task-uncap"); !strings.Contains(ctxLine, "round 3 changes_requested") || strings.Contains(ctxLine, "/0") {
			t.Fatalf("reviewLoopContextLine = %q, want 'round 3 changes_requested' without /0", ctxLine)
		}
		var statusBuf bytes.Buffer
		if err := reviewCmd(cfg, f.env(), []string{"status", "task-uncap"}, strings.NewReader(""), &statusBuf); err != nil {
			t.Fatalf("review status single: %v", err)
		}
		if !strings.Contains(statusBuf.String(), "rounds:   3\n") || !strings.Contains(statusBuf.String(), "round 3 @") || strings.Contains(statusBuf.String(), "/0") {
			t.Fatalf("review status single rendered unexpected output:\n%s", statusBuf.String())
		}
		statusBuf.Reset()
		if err := reviewCmd(cfg, f.env(), []string{"status"}, strings.NewReader(""), &statusBuf); err != nil {
			t.Fatalf("review status table: %v", err)
		}
		if strings.Contains(statusBuf.String(), "/0") || !strings.Contains(statusBuf.String(), "task-uncap") {
			t.Fatalf("review status table rendered /0 or missed task:\n%s", statusBuf.String())
		}

		// Ticker detects 4th head and formats round 4 cleanly without hitting a cap.
		var tickerEvents []Event
		trigEnv := reviewLoopTriggerEnv{
			resolveHead: func(th Thread) (string, bool) { return testHeadSHA4, true },
			event:       func(e Event) error { tickerEvents = append(tickerEvents, e); return nil },
		}
		off := false
		cfgNoAuto := cfg
		cfgNoAuto.Review.AutoTrigger = &off
		checkReviewLoopsPass(cfgNoAuto, trigEnv, []Thread{{Task: impl, Agent: &Agent{Name: "task-uncap", Status: "idle"}}}, f.now.Add(time.Minute))
		if len(tickerEvents) != 1 || !strings.Contains(tickerEvents[0].Summary, "round 4 (reviewer rev-1)") || strings.Contains(tickerEvents[0].Summary, "/0") {
			t.Fatalf("ticker round 4 event unexpected: %+v", tickerEvents)
		}

		// Round 4 passes with can_merge and closes/resolves rev-1 cleanly.
		res4, err := requestReview(cfg, f.env(), "task-uncap", ReviewRequestOpts{HeadSHA: testHeadSHA4})
		if err != nil || res4.State.CurrentRound != 4 || res4.State.MaxRounds != 0 {
			t.Fatalf("round 4 request: res=%+v err=%v", res4, err)
		}
		if !strings.Contains(res4.Prompt, "Skeptical review round 4 ") || !strings.Contains(res4.Prompt, "Prior round 3 ") || strings.Contains(res4.Prompt, "/0") {
			t.Fatalf("round 4 prompt formatting wrong:\n%s", res4.Prompt)
		}
		v4, err := recordReviewVerdict(f.env(), "task-uncap", ReviewVerdictInput{
			Verdict: "can_merge",
			HeadSHA: testHeadSHA4,
			Summary: "All 3 prior findings verified fixed",
		})
		if err != nil || v4.State.State != reviewStateApproved || v4.State.CurrentRound != 4 || v4.State.MaxRounds != 0 {
			t.Fatalf("round 4 can_merge: res=%+v err=%v", v4, err)
		}
		if strings.Contains(v4.Message, "/0") || !strings.Contains(v4.Message, "round 4 at") {
			t.Fatalf("round 4 verdict message unexpected: %q", v4.Message)
		}
		for _, n := range f.notes {
			if strings.Contains(n, "/0") {
				t.Errorf("task note rendered /0: %q", n)
			}
		}
		for _, tl := range f.tells {
			if strings.Contains(tl.Text, "/0") {
				t.Errorf("tell prompt rendered /0: %q", tl.Text)
			}
		}
		for _, cl := range f.closed {
			if strings.Contains(cl.Reason, "/0") {
				t.Errorf("reviewer close reason rendered /0: %q", cl.Reason)
			}
		}
	})

	t.Run("explicit positive [review] max_rounds config escalates at cap and requires operator --reset", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		cfg.Review.MaxRounds = 2
		impl := Task{ID: "task-cfgcap", Title: "Config capped loop", Status: StatusInProgress}
		f := newFakeReviewEnv(impl)

		// Omit --max-rounds: inherits [review] max_rounds = 2.
		res1, err := requestReview(cfg, f.env(), "task-cfgcap", ReviewRequestOpts{HeadSHA: testHeadSHA1})
		if err != nil || res1.State.MaxRounds != 2 || res1.State.CurrentRound != 1 {
			t.Fatalf("round 1 with config cap: res=%+v err=%v", res1, err)
		}
		v1, err := recordReviewVerdict(f.env(), "task-cfgcap", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA1,
			Summary:  "Bug 1",
			Findings: []ReviewFinding{{File: "a.go", Line: 1, Summary: "bug 1"}},
		})
		if err != nil || v1.Escalated {
			t.Fatalf("round 1 verdict: v1=%+v err=%v", v1, err)
		}

		// Round 2 omits --max-rounds: inherits MaxRounds=2 and escalates on cannot_merge.
		res2, err := requestReview(cfg, f.env(), "task-cfgcap", ReviewRequestOpts{HeadSHA: testHeadSHA2})
		if err != nil || res2.State.MaxRounds != 2 || res2.State.CurrentRound != 2 {
			t.Fatalf("round 2 with config cap: res=%+v err=%v", res2, err)
		}
		v2, err := recordReviewVerdict(f.env(), "task-cfgcap", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA2,
			Summary:  "Still broken",
			Findings: []ReviewFinding{{File: "a.go", Line: 2, Summary: "bug 2"}},
		})
		if err != nil || !v2.Escalated || v2.State.State != reviewStateEscalated || f.statuses["task-cfgcap"] != StatusNeedsMe {
			t.Fatalf("round 2 should escalate at config cap 2: v2=%+v err=%v status=%q", v2, err, f.statuses["task-cfgcap"])
		}

		// Passing explicit --max-rounds 0 while escalated MUST NOT bypass escalation without --reset --by <op>.
		if _, err := requestReview(cfg, f.env(), "task-cfgcap", ReviewRequestOpts{HeadSHA: testHeadSHA3, MaxRounds: 0, MaxRoundsSet: true, By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "escalated to needs_me after 2/2") {
			t.Fatalf("escalated loop must not be bypassed by --max-rounds 0, got %v", err)
		}
		if _, err := requestReview(cfg, f.env(), "task-cfgcap", ReviewRequestOpts{HeadSHA: testHeadSHA3, Reset: true, By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "--by human") {
			t.Fatalf("non-operator --reset must fail, got %v", err)
		}

		// Operator --reset without --max-rounds preserves cap 2; --reset with --max-rounds 0 uncaps it.
		b := f.tasks["task-cfgcap"]
		b.Status = StatusInProgress
		f.tasks["task-cfgcap"] = b
		resReset, err := requestReview(cfg, f.env(), "task-cfgcap", ReviewRequestOpts{HeadSHA: testHeadSHA3, Reset: true, MaxRounds: 0, MaxRoundsSet: true, By: "human"})
		if err != nil || resReset.State.CurrentRound != 1 || resReset.State.MaxRounds != 0 || resReset.State.State != reviewStatePending {
			t.Fatalf("operator --reset --max-rounds 0 failed: res=%+v err=%v", resReset, err)
		}
	})

	t.Run("CLI --max-rounds 0 overrides positive config cap, >5 allowed, and negative rejected", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		cfg.Review.MaxRounds = 2
		impl := Task{ID: "task-cli-cap", Title: "CLI flag precedence", Status: StatusInProgress}
		implHigh := Task{ID: "task-cli-high", Title: "High cap", Status: StatusInProgress}
		f := newFakeReviewEnv(impl, implHigh)

		// Negative --max-rounds rejected via CLI and direct API.
		var buf bytes.Buffer
		if err := reviewCmd(cfg, f.env(), []string{"request", "task-cli-cap", "--head", testHeadSHA1, "--max-rounds", "-1"}, strings.NewReader(""), &buf); err == nil || !strings.Contains(err.Error(), "--max-rounds must be >= 0") {
			t.Fatalf("negative CLI --max-rounds should fail, got %v", err)
		}
		if _, err := requestReview(cfg, f.env(), "task-cli-cap", ReviewRequestOpts{HeadSHA: testHeadSHA1, MaxRounds: -3}); err == nil || !strings.Contains(err.Error(), "--max-rounds must be >= 0") {
			t.Fatalf("negative direct MaxRounds should fail, got %v", err)
		}

		// Explicit --max-rounds 0 overrides [review] max_rounds = 2 (both before and after positional task ID).
		buf.Reset()
		if err := reviewCmd(cfg, f.env(), []string{"request", "--max-rounds", "0", "task-cli-cap", "--head", testHeadSHA1, "--json"}, strings.NewReader(""), &buf); err != nil {
			t.Fatalf("CLI --max-rounds 0 failed: %v", err)
		}
		var res0 ReviewRequestResult
		if err := json.Unmarshal(buf.Bytes(), &res0); err != nil || res0.State.MaxRounds != 0 || res0.State.CurrentRound != 1 {
			t.Fatalf("CLI --max-rounds 0 should set MaxRounds=0, got %+v err=%v", res0, err)
		}

		// Values above the former ceiling of 5 (e.g. 6) are accepted cleanly.
		buf.Reset()
		if err := reviewCmd(cfg, f.env(), []string{"request", "task-cli-high", "--head", testHeadSHA1, "--max-rounds", "6", "--json"}, strings.NewReader(""), &buf); err != nil {
			t.Fatalf("CLI --max-rounds 6 failed: %v", err)
		}
		var res6 ReviewRequestResult
		if err := json.Unmarshal(buf.Bytes(), &res6); err != nil || res6.State.MaxRounds != 6 {
			t.Fatalf("CLI --max-rounds 6 should set MaxRounds=6, got %+v err=%v", res6, err)
		}
	})

	t.Run("direct recordReviewVerdict without prior request respects uncapped default and config cap", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		implUncap := Task{ID: "task-direct-uncap", Title: "Direct uncapped", Status: StatusInProgress}
		implCap := Task{ID: "task-direct-cap", Title: "Direct capped", Status: StatusInProgress}
		f := newFakeReviewEnv(implUncap, implCap)

		for i, sha := range []string{testHeadSHA1, testHeadSHA2, testHeadSHA3} {
			v, err := recordReviewVerdict(f.env(), "task-direct-uncap", ReviewVerdictInput{
				Verdict:  "cannot_merge",
				HeadSHA:  sha,
				Summary:  fmt.Sprintf("finding %d", i+1),
				Findings: []ReviewFinding{{File: "x.go", Line: i + 1, Summary: "fix"}},
			})
			if err != nil || v.Escalated || v.State.MaxRounds != 0 || v.State.CurrentRound != i+1 {
				t.Fatalf("direct uncapped round %d failed: v=%+v err=%v", i+1, v, err)
			}
		}

		envCap := f.env()
		envCap.cfg.Review.MaxRounds = 1
		vCap, err := recordReviewVerdict(envCap, "task-direct-cap", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA1,
			Summary:  "capped at 1",
			Findings: []ReviewFinding{{File: "y.go", Line: 1, Summary: "fix"}},
		})
		if err != nil || !vCap.Escalated || vCap.State.MaxRounds != 1 {
			t.Fatalf("direct capped verdict should escalate at round 1/1: v=%+v err=%v", vCap, err)
		}
	})
}

func TestReviewLoopLiveCleanupClosesReviewerTask(t *testing.T) {
	stateDir := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(tasksCommandEnv, "tasks-stub")

	tasksLog := filepath.Join(stateDir, "tasks.log")
	stubScript := `#!/bin/sh
echo "$*" >> ` + shellQuote(tasksLog) + `
case "$1" in
  show)
    case "$2" in
      task-live)
        printf '%s\n' '[{"id":"task-live","title":"Implementer","status":"in_progress"}]'
        ;;
      rev-helper-1)
        printf '%s\n' '[{"id":"rev-helper-1","title":"Reviewer helper","status":"in_progress","labels":["role:reviewer"]}]'
        ;;
      task-other)
        printf '%s\n' '[{"id":"task-other","title":"Non-reviewer task","status":"in_progress"}]'
        ;;
    esac
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "tasks-stub"), []byte(stubScript), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := saveReviewLoop(ReviewLoopState{
		Version:          reviewLoopSchemaVersion,
		Task:             "task-live",
		ReviewerTask:     "rev-helper-1",
		ReviewerSpawned:  true,
		SpawnedReviewers: []string{"rev-helper-1", "task-other"},
		MaxRounds:        2,
		State:            reviewStatePending,
		CurrentRound:     1,
		LastHeadSHA:      testHeadSHA1,
		Rounds:           []ReviewRound{{Round: 1, HeadSHA: testHeadSHA1}},
	}); err != nil {
		t.Fatal(err)
	}

	liveEnv := liveReviewLoopEnv(defaultConfig(), Herdr{})
	res, err := recordReviewVerdict(liveEnv, "task-live", ReviewVerdictInput{
		Verdict: "can_merge",
		HeadSHA: testHeadSHA1,
		Summary: "LGTM",
	})
	if err != nil {
		t.Fatalf("recordReviewVerdict(liveEnv): %v", err)
	}
	if !slices.Equal(res.ReviewerClosed, []string{"rev-helper-1"}) {
		t.Fatalf("expected rev-helper-1 closed, got %v (cleanup=%q)", res.ReviewerClosed, res.ReviewerCleanup)
	}
	if strings.Contains(res.ReviewerCleanup, "unsupported_authority") {
		t.Fatalf("unexpected unsupported_authority in cleanup: %q", res.ReviewerCleanup)
	}
	if !strings.Contains(res.ReviewerCleanup, "cleanup refused for task-other (not a reviewer role)") {
		t.Fatalf("expected non-reviewer task-other to be refused, got cleanup=%q", res.ReviewerCleanup)
	}

	rawLog, err := os.ReadFile(tasksLog)
	if err != nil {
		t.Fatalf("read tasks.log: %v", err)
	}
	logText := string(rawLog)
	if !strings.Contains(logText, "close rev-helper-1 --reason Review passed (can_merge) for task-live round 1/2 at "+short(testHeadSHA1)+": LGTM") {
		t.Fatalf("expected tasks-stub close call for rev-helper-1, got:\n%s", logText)
	}
	if strings.Contains(logText, "close task-other") {
		t.Fatalf("must never close non-reviewer task-other, got:\n%s", logText)
	}
}

func TestReviewRoutinePRAutomatedGateSkipAndSecurityPathsEscalation(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	noWorktree := false
	secPatterns := []string{"**/auth/**", "**/migrations/**"}

	t.Run("skips routine PR covered by pending then passing automated review check, and explicit request still overrides", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		cfg.Review.SecurityPaths = secPatterns
		cfg.Roles = map[string]RoleConfig{
			"security-review": {Worktree: &noWorktree, Brief: roleReviewer},
		}

		impl := Task{ID: "task-routine", Title: "Polish cache metrics", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
		f := newFakeReviewEnv(impl)
		f.changedFiles[testHeadSHA1] = []string{"pkg/cache/metrics.go"}
		f.tellErr["rev-1"] = errors.New("not running")

		autoCalls := 0
		diffCalls := 0
		var events []Event
		trigEnv := reviewLoopTriggerEnv{
			resolveHead: resolveOpenPRReviewHead,
			changedFiles: func(th Thread, headSHA string) ([]string, error) {
				diffCalls++
				return []string{"pkg/cache/metrics.go"}, nil
			},
			autoRequest: func(b Task, headSHA, prURL string) (ReviewRequestResult, error) {
				autoCalls++
				return requestReview(cfg, f.env(), b.ID, ReviewRequestOpts{HeadSHA: headSHA, PRURL: prURL, SpawnReviewer: true, By: "ticker"})
			},
			event: func(e Event) error { events = append(events, e); return nil },
		}

		pr := &PR{
			State:   "OPEN",
			HeadSHA: testHeadSHA1,
			URL:     "https://github.com/example/repo/pull/101",
			Checks: []Check{
				{Name: "go test", Status: "COMPLETED", Conclusion: "SUCCESS"},
				{Name: "PR Review", Status: "IN_PROGRESS"},
			},
		}
		threads := []Thread{{Task: impl, PR: pr, Agent: &Agent{Name: "task-routine", Status: "idle"}}}

		// Tick 1: pending automated review check defers without spawning or emitting review_needed.
		lines1 := checkReviewLoopsPass(cfg, trigEnv, threads, now)
		if autoCalls != 0 || diffCalls != 1 || len(events) != 0 || len(lines1) != 1 || !strings.Contains(lines1[0], "skipped redundant review") || !strings.Contains(lines1[0], "pending") {
			t.Fatalf("pending gate tick unexpected: autoCalls=%d diffCalls=%d events=%+v lines=%v", autoCalls, diffCalls, events, lines1)
		}
		st, ok, err := loadReviewLoop("task-routine")
		if err != nil || !ok || st.SkippedHeadSHA != testHeadSHA1 || st.NotifiedHeadSHA != "" {
			t.Fatalf("pending skip state = %+v (ok=%v err=%v), want SkippedHeadSHA set and NotifiedHeadSHA empty", st, ok, err)
		}

		// Tick 2 while still pending: silent no-op and does not repeat git diff.
		linesDup := checkReviewLoopsPass(cfg, trigEnv, threads, now.Add(time.Minute))
		if len(linesDup) != 0 || autoCalls != 0 || diffCalls != 1 || len(events) != 0 {
			t.Fatalf("repeated pending tick should be silent no-op without re-diffing: lines=%v autoCalls=%d diffCalls=%d events=%+v", linesDup, autoCalls, diffCalls, events)
		}

		// Tick 3: automated review check finishes SUCCESS -> records conclusive skip with NotifiedHeadSHA.
		pr.Checks[1] = Check{Name: "PR Review", Status: "COMPLETED", Conclusion: "SUCCESS"}
		linesDone := checkReviewLoopsPass(cfg, trigEnv, threads, now.Add(2*time.Minute))
		if autoCalls != 0 || len(events) != 0 || len(linesDone) != 1 || !strings.Contains(linesDone[0], "success") {
			t.Fatalf("completed gate tick unexpected: autoCalls=%d events=%+v lines=%v", autoCalls, events, linesDone)
		}
		st, ok, err = loadReviewLoop("task-routine")
		if err != nil || !ok || st.NotifiedHeadSHA != testHeadSHA1 || st.SkippedHeadSHA != testHeadSHA1 {
			t.Fatalf("conclusive skip state = %+v (ok=%v err=%v)", st, ok, err)
		}

		// review status (single and table) clearly surfaces cap and skipped automated gate.
		var statusBuf bytes.Buffer
		if err := reviewCmd(cfg, f.env(), []string{"status", "task-routine"}, strings.NewReader(""), &statusBuf); err != nil {
			t.Fatalf("review status single: %v", err)
		}
		if !strings.Contains(statusBuf.String(), "cap:      uncapped") || !strings.Contains(statusBuf.String(), "skipped:  @1111111") {
			t.Fatalf("review status single missing cap/skipped details:\n%s", statusBuf.String())
		}
		statusBuf.Reset()
		if err := reviewCmd(cfg, f.env(), []string{"status"}, strings.NewReader(""), &statusBuf); err != nil {
			t.Fatalf("review status table: %v", err)
		}
		if !strings.Contains(statusBuf.String(), "skipped_gate") || !strings.Contains(statusBuf.String(), "1111111") {
			t.Fatalf("review status table missing skipped_gate:\n%s", statusBuf.String())
		}

		// Explicit manual review request still overrides an earlier automated-gate skip.
		reqRes, err := requestReview(cfg, f.env(), "task-routine", ReviewRequestOpts{
			HeadSHA:       testHeadSHA1,
			PRURL:         pr.URL,
			SpawnReviewer: true,
			By:            "coordinator",
		})
		if err != nil || reqRes.Deduplicated || reqRes.State.CurrentRound != 1 || reqRes.State.SkippedHeadSHA != "" || reqRes.State.SkippedGate != "" {
			t.Fatalf("explicit manual request after auto-skip failed: res=%+v err=%v", reqRes, err)
		}
	})

	t.Run("pending automated review check turning SKIPPED or TIMED_OUT falls back to triggering review", func(t *testing.T) {
		for _, conclusion := range []string{"SKIPPED", "TIMED_OUT"} {
			t.Run(conclusion, func(t *testing.T) {
				t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
				cfg := defaultConfig()
				impl := Task{ID: "task-fall", Title: "Routine PR", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
				f := newFakeReviewEnv(impl)
				f.tellErr["rev-1"] = errors.New("not running")

				autoCalls := 0
				trigEnv := reviewLoopTriggerEnv{
					resolveHead: resolveOpenPRReviewHead,
					autoRequest: func(b Task, headSHA, prURL string) (ReviewRequestResult, error) {
						autoCalls++
						return requestReview(cfg, f.env(), b.ID, ReviewRequestOpts{HeadSHA: headSHA, PRURL: prURL, SpawnReviewer: true, By: "ticker"})
					},
				}
				pr := &PR{
					State:   "OPEN",
					HeadSHA: testHeadSHA1,
					URL:     "https://github.com/example/repo/pull/102",
					Checks:  []Check{{Name: "PR Review", Status: "IN_PROGRESS"}},
				}
				threads := []Thread{{Task: impl, PR: pr, Agent: &Agent{Name: "task-fall", Status: "idle"}}}

				checkReviewLoopsPass(cfg, trigEnv, threads, now)
				if autoCalls != 0 {
					t.Fatalf("pending review check should defer first tick, got %d calls", autoCalls)
				}

				pr.Checks[0] = Check{Name: "PR Review", Status: "COMPLETED", Conclusion: conclusion}
				lines := checkReviewLoopsPass(cfg, trigEnv, threads, now.Add(time.Minute))
				if autoCalls != 1 || len(lines) != 1 || !strings.Contains(lines[0], "auto-triggered:") {
					t.Fatalf("check conclusion %s should fall back to auto-trigger: calls=%d lines=%v", conclusion, autoCalls, lines)
				}
			})
		}
	})

	t.Run("skips on current-head bot review or fresh approval, but never on non-code-review checks, ignored checks, truncated gates, or stale bot reviews", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.IgnoreChecks = []string{"PR Review"}

		// Non-code-review checks (Dependency Review, license-review, assign-reviewer,
		// request-review, review-required, require-review, policy/human checks,
		// preview/review-app environments), ignored matching checks, and stale bot
		// reviews MUST NOT count as coverage.
		notCovered := Thread{
			PR: &PR{
				State:   "OPEN",
				HeadSHA: testHeadSHA2,
				Checks: []Check{
					{Name: "go test", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "Dependency Review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "dependency-review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "review", WorkflowName: "Dependency Review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "license-review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "assign-reviewer", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "auto-assign-reviewer", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "request-review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "review-required", Status: "COMPLETED", Conclusion: "FAILURE"},
					{Name: "require-review", Status: "COMPLETED", Conclusion: "FAILURE"},
					{Name: "codeowners-review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "manual-review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "Schema Review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "deploy-preview", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "Deploy Review App", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "review-env", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "PR Review", Status: "COMPLETED", Conclusion: "SUCCESS"}, // excluded via cfg.IgnoreChecks
				},
				Reviews: []Review{
					{Author: struct {
						Login string `json:"login"`
					}{Login: "review-bot[bot]"}, State: "COMMENTED", Bot: true, Commit: struct {
						OID string `json:"oid"`
					}{OID: testHeadSHA1}},
				},
			},
		}
		if reason, concl := automatedPRReviewGate(cfg, notCovered, testHeadSHA2); reason != "" || concl {
			t.Fatalf("non-code-review/ignored/stale signals must not count as coverage: reason=%q concl=%v", reason, concl)
		}

		// Truncated review history (MoreReviews) or ReviewProblem must NOT count as conclusive current-head approval.
		baseApproval := Review{
			Author: struct {
				Login string `json:"login"`
			}{Login: "bob"},
			State:       "APPROVED",
			SubmittedAt: now.Add(-time.Hour),
			Commit: struct {
				OID string `json:"oid"`
			}{OID: testHeadSHA2},
			CanPush: true,
		}
		for name, gate := range map[string]*MergeGate{
			"truncated more_reviews": {Head: testHeadSHA2, Author: "alice", Viewer: "alice", At: now, MoreReviews: true, Reviews: []Review{baseApproval}},
			"review_problem":         {Head: testHeadSHA2, Author: "alice", Viewer: "alice", At: now, ReviewProblem: "deleted reviewer", Reviews: []Review{baseApproval}},
		} {
			th := Thread{PR: &PR{State: "OPEN", HeadSHA: testHeadSHA2, Gate: gate}}
			if reason, concl := automatedPRReviewGate(defaultConfig(), th, testHeadSHA2); reason != "" || concl {
				t.Fatalf("%s gate must not count as approval coverage: reason=%q concl=%v", name, reason, concl)
			}
		}

		// Current-head bot review covers testHeadSHA2 conclusively.
		botCovered := Thread{
			PR: &PR{
				State:   "OPEN",
				HeadSHA: testHeadSHA2,
				Reviews: []Review{
					{Author: struct {
						Login string `json:"login"`
					}{Login: "review-bot[bot]"}, State: "COMMENTED", Bot: true, Commit: struct {
						OID string `json:"oid"`
					}{OID: testHeadSHA2}},
				},
			},
		}
		if reason, concl := automatedPRReviewGate(cfg, botCovered, testHeadSHA2); !concl || !strings.Contains(reason, "review-bot[bot]") {
			t.Fatalf("current-head bot review should cover conclusively: reason=%q concl=%v", reason, concl)
		}

		// Fresh independent current-head approval with complete review history covers testHeadSHA2 conclusively.
		approved := Thread{
			PR: &PR{
				State:   "OPEN",
				HeadSHA: testHeadSHA2,
				Gate: &MergeGate{
					Head:    testHeadSHA2,
					Author:  "alice",
					Viewer:  "alice",
					At:      now,
					Reviews: []Review{baseApproval},
				},
			},
		}
		if reason, concl := automatedPRReviewGate(cfg, approved, testHeadSHA2); !concl || !strings.Contains(reason, "approval") {
			t.Fatalf("fresh current-head approval should cover conclusively: reason=%q concl=%v", reason, concl)
		}
	})

	t.Run("multi-job PR review workflow does not prematurely conclude on preflight or partial jobs", func(t *testing.T) {
		cfg := defaultConfig()

		// Preflight job should-run=SUCCESS with actual review job IN_PROGRESS -> pending (not conclusive).
		wfPending := Thread{
			PR: &PR{
				State:   "OPEN",
				HeadSHA: testHeadSHA1,
				Checks: []Check{
					{Name: "should-run", WorkflowName: "PR Review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "review", WorkflowName: "PR Review", Status: "IN_PROGRESS"},
				},
			},
		}
		if reason, concl := automatedPRReviewGate(cfg, wfPending, testHeadSHA1); concl || !strings.Contains(reason, "pending") {
			t.Fatalf("multi-job workflow with pending review job must stay non-conclusive: reason=%q concl=%v", reason, concl)
		}

		// Preflight job should-run=SUCCESS with actual review job SKIPPED or TIMED_OUT -> NOT covered (fallback triggers).
		for _, conclusion := range []string{"SKIPPED", "TIMED_OUT"} {
			wfIncomplete := Thread{
				PR: &PR{
					State:   "OPEN",
					HeadSHA: testHeadSHA1,
					Checks: []Check{
						{Name: "should-run", WorkflowName: "PR Review", Status: "COMPLETED", Conclusion: "SUCCESS"},
						{Name: "review", WorkflowName: "PR Review", Status: "COMPLETED", Conclusion: conclusion},
					},
				},
			}
			if reason, concl := automatedPRReviewGate(cfg, wfIncomplete, testHeadSHA1); reason != "" || concl {
				t.Fatalf("multi-job workflow with should-run=SUCCESS and review=%s must not count as coverage: reason=%q concl=%v", conclusion, reason, concl)
			}
		}

		// Two matched review checks in the same workflow where one is SUCCESS and one is IN_PROGRESS or TIMED_OUT.
		wfTwoJobsPending := Thread{
			PR: &PR{
				State:   "OPEN",
				HeadSHA: testHeadSHA1,
				Checks: []Check{
					{Name: "code-review-fast", WorkflowName: "PR Review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "pr-review", WorkflowName: "PR Review", Status: "IN_PROGRESS"},
				},
			},
		}
		if reason, concl := automatedPRReviewGate(cfg, wfTwoJobsPending, testHeadSHA1); concl || !strings.Contains(reason, "pending") {
			t.Fatalf("multi-job review workflow with second job pending must defer: reason=%q concl=%v", reason, concl)
		}
		wfTwoJobsTimedOut := Thread{
			PR: &PR{
				State:   "OPEN",
				HeadSHA: testHeadSHA1,
				Checks: []Check{
					{Name: "code-review-fast", WorkflowName: "PR Review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "pr-review", WorkflowName: "PR Review", Status: "COMPLETED", Conclusion: "TIMED_OUT"},
				},
			},
		}
		if reason, concl := automatedPRReviewGate(cfg, wfTwoJobsTimedOut, testHeadSHA1); reason != "" || concl {
			t.Fatalf("multi-job review workflow with timed-out review job must fall back: reason=%q concl=%v", reason, concl)
		}

		// Review job SUCCESS while sibling post-job in the same workflow is still IN_PROGRESS -> defer.
		wfSiblingPending := Thread{
			PR: &PR{
				State:   "OPEN",
				HeadSHA: testHeadSHA1,
				Checks: []Check{
					{Name: "review", WorkflowName: "PR Review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "publish", WorkflowName: "PR Review", Status: "IN_PROGRESS"},
				},
			},
		}
		if reason, concl := automatedPRReviewGate(cfg, wfSiblingPending, testHeadSHA1); concl || !strings.Contains(reason, "pending") {
			t.Fatalf("review workflow with pending sibling job must stay non-conclusive: reason=%q concl=%v", reason, concl)
		}

		// Multi-job workflow where both should-run and review completed SUCCESS -> conclusive coverage.
		wfDone := Thread{
			PR: &PR{
				State:   "OPEN",
				HeadSHA: testHeadSHA1,
				Checks: []Check{
					{Name: "should-run", WorkflowName: "PR Review", Status: "COMPLETED", Conclusion: "SUCCESS"},
					{Name: "review", WorkflowName: "PR Review", Status: "COMPLETED", Conclusion: "SUCCESS"},
				},
			},
		}
		if reason, concl := automatedPRReviewGate(cfg, wfDone, testHeadSHA1); !concl || !strings.Contains(reason, "review (success)") {
			t.Fatalf("completed multi-job review workflow should cover conclusively: reason=%q concl=%v", reason, concl)
		}
	})

	t.Run("security_paths diff always escalates even when automated PR review gate is present, and missing diff fails closed", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		cfg.Review.SecurityPaths = secPatterns
		cfg.Roles = map[string]RoleConfig{
			"security-review": {Worktree: &noWorktree, Brief: roleReviewer},
		}

		implSec := Task{ID: "task-sec-pr", Title: "Harden OIDC check", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
		implFailClosed := Task{ID: "task-fail-closed", Title: "Unknown diff PR", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
		f := newFakeReviewEnv(implSec, implFailClosed)
		f.changedFiles[testHeadSHA1] = []string{"pkg/auth/oidc.go"}
		f.tellErr["rev-1"] = errors.New("not running")
		f.tellErr["rev-2"] = errors.New("not running")

		prGate := func(sha string) *PR {
			return &PR{
				State:   "OPEN",
				HeadSHA: sha,
				URL:     "https://github.com/example/repo/pull/205",
				Checks:  []Check{{Name: "PR Review", Status: "COMPLETED", Conclusion: "SUCCESS"}},
				Reviews: []Review{{
					Author: struct {
						Login string `json:"login"`
					}{Login: "review-bot[bot]"},
					State: "COMMENTED",
					Bot:   true,
					Commit: struct {
						OID string `json:"oid"`
					}{OID: sha},
				}},
			}
		}

		trigEnv := reviewLoopTriggerEnv{
			resolveHead: resolveOpenPRReviewHead,
			changedFiles: func(th Thread, headSHA string) ([]string, error) {
				if th.Task.ID == "task-fail-closed" {
					return nil, errors.New("git diff unavailable")
				}
				return []string{"pkg/auth/oidc.go"}, nil
			},
			autoRequest: func(b Task, headSHA, prURL string) (ReviewRequestResult, error) {
				return requestReview(cfg, f.env(), b.ID, ReviewRequestOpts{HeadSHA: headSHA, PRURL: prURL, SpawnReviewer: true, By: "ticker"})
			},
		}

		lines := checkReviewLoopsPass(cfg, trigEnv, []Thread{
			{Task: implSec, PR: prGate(testHeadSHA1), Agent: &Agent{Name: "task-sec-pr", Status: "idle"}},
			{Task: implFailClosed, PR: prGate(testHeadSHA2), Agent: &Agent{Name: "task-fail-closed", Status: "idle"}},
		}, now)
		if len(lines) != 2 || !strings.Contains(lines[0], "auto-triggered:") || !strings.Contains(lines[1], "auto-triggered:") {
			t.Fatalf("security_paths and fail-closed diff error must both trigger review: lines=%v", lines)
		}
		if len(f.dispatches) != 2 || f.dispatches[0].Role != "security-review" {
			t.Fatalf("expected security-review escalation on task-sec-pr, got dispatches=%+v", f.dispatches)
		}
		// Even when security-review role is unconfigured (fallback to reviewer), matched security paths stay visible.
		cfgFallback := defaultConfig()
		cfgFallback.Review.SecurityPaths = secPatterns
		implFB := Task{ID: "task-sec-fb", Title: "Update migration", Status: StatusInProgress}
		fFB := newFakeReviewEnv(implFB)
		fFB.changedFiles[testHeadSHA3] = []string{"db/migrations/004_idx.sql"}
		fFB.tellErr["rev-1"] = errors.New("not running")
		resFB, err := requestReview(cfgFallback, fFB.env(), "task-sec-fb", ReviewRequestOpts{HeadSHA: testHeadSHA3, SpawnReviewer: true})
		if err != nil || resFB.ReviewerRole != roleReviewer || !strings.Contains(resFB.Prompt, "db/migrations/004_idx.sql") {
			t.Fatalf("fallback reviewer should still highlight matched security paths: res=%+v err=%v", resFB, err)
		}
	})

	t.Run("active changes_requested loop is never skipped by an automated PR review gate", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		impl := Task{ID: "task-active-cr", Title: "Fix retry bug", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
		f := newFakeReviewEnv(impl)
		f.tellErr["rev-1"] = errors.New("not running")

		if _, err := requestReview(cfg, f.env(), "task-active-cr", ReviewRequestOpts{HeadSHA: testHeadSHA1, SpawnReviewer: true}); err != nil {
			t.Fatalf("round 1 request: %v", err)
		}
		if _, err := recordReviewVerdict(f.env(), "task-active-cr", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA1,
			Summary:  "Missing nil guard",
			Findings: []ReviewFinding{{File: "retry.go", Line: 22, Summary: "nil deref"}},
		}); err != nil {
			t.Fatalf("round 1 verdict: %v", err)
		}
		delete(f.tellErr, "rev-1")

		pr := &PR{
			State:   "OPEN",
			HeadSHA: testHeadSHA2,
			URL:     "https://github.com/example/repo/pull/210",
			Checks:  []Check{{Name: "PR Review", Status: "COMPLETED", Conclusion: "SUCCESS"}},
		}
		trigEnv := reviewLoopTriggerEnv{
			resolveHead: resolveOpenPRReviewHead,
			autoRequest: func(b Task, headSHA, prURL string) (ReviewRequestResult, error) {
				return requestReview(cfg, f.env(), b.ID, ReviewRequestOpts{HeadSHA: headSHA, PRURL: prURL, SpawnReviewer: true, By: "ticker"})
			},
		}
		lines := checkReviewLoopsPass(cfg, trigEnv, []Thread{{Task: impl, PR: pr, Agent: &Agent{Name: "task-active-cr", Status: "idle"}}}, now)
		if len(lines) != 1 || !strings.Contains(lines[0], "auto-triggered:") {
			t.Fatalf("active changes_requested round 2 must not be skipped: lines=%v", lines)
		}
	})

	t.Run("draft PR defers auto-review while worker is working and triggers once idle or ready", func(t *testing.T) {
		draftWorking := Thread{
			PR:    &PR{State: "OPEN", IsDraft: true, HeadSHA: testHeadSHA1},
			Agent: &Agent{Name: "task-draft", Status: "working"},
		}
		if sha, ok := resolveOpenPRReviewHead(draftWorking); ok || sha != "" {
			t.Fatalf("draft PR with working agent should defer: sha=%q ok=%v", sha, ok)
		}
		draftIdle := Thread{
			PR:    &PR{State: "OPEN", IsDraft: true, HeadSHA: testHeadSHA1},
			Agent: &Agent{Name: "task-draft", Status: "idle"},
		}
		if sha, ok := resolveOpenPRReviewHead(draftIdle); !ok || sha != testHeadSHA1 {
			t.Fatalf("draft PR with idle agent should resolve head: sha=%q ok=%v", sha, ok)
		}
		readyWorking := Thread{
			PR:    &PR{State: "OPEN", IsDraft: false, HeadSHA: testHeadSHA1},
			Agent: &Agent{Name: "task-draft", Status: "working"},
		}
		if sha, ok := resolveOpenPRReviewHead(readyWorking); !ok || sha != testHeadSHA1 {
			t.Fatalf("non-draft PR should resolve head: sha=%q ok=%v", sha, ok)
		}
	})
}

func TestReviewActiveCycleDedupAndMidLoopCapSafety(t *testing.T) {
	t.Run("rejects reverted cannot_merge head and deduplicates reverted can_merge head within active cycle", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		impl := Task{ID: "task-dedup", Title: "Cycle head dedup", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
		f := newFakeReviewEnv(impl)

		// Round 1 on sha1 -> cannot_merge; Round 2 on sha2 -> cannot_merge.
		if _, err := requestReview(cfg, f.env(), "task-dedup", ReviewRequestOpts{HeadSHA: testHeadSHA1}); err != nil {
			t.Fatalf("round 1 request: %v", err)
		}
		if _, err := recordReviewVerdict(f.env(), "task-dedup", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA1,
			Summary:  "Bug 1",
			Findings: []ReviewFinding{{File: "a.go", Line: 1, Summary: "bug 1"}},
		}); err != nil {
			t.Fatalf("round 1 verdict: %v", err)
		}
		if _, err := requestReview(cfg, f.env(), "task-dedup", ReviewRequestOpts{HeadSHA: testHeadSHA2}); err != nil {
			t.Fatalf("round 2 request: %v", err)
		}
		if _, err := recordReviewVerdict(f.env(), "task-dedup", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA2,
			Summary:  "Bug 2",
			Findings: []ReviewFinding{{File: "a.go", Line: 2, Summary: "bug 2"}},
		}); err != nil {
			t.Fatalf("round 2 verdict: %v", err)
		}

		// Re-requesting earlier failing sha1 in the same cycle must fail closed.
		if _, err := requestReview(cfg, f.env(), "task-dedup", ReviewRequestOpts{HeadSHA: testHeadSHA1}); err == nil || !strings.Contains(err.Error(), "already received cannot_merge in round 1") {
			t.Fatalf("reverted failing head sha1 should be rejected, got %v", err)
		}
		// Ticker seeing reverted sha1 must also no-op.
		var tickerEvents []Event
		trigEnv := reviewLoopTriggerEnv{
			resolveHead: func(th Thread) (string, bool) { return testHeadSHA1, true },
			event:       func(e Event) error { tickerEvents = append(tickerEvents, e); return nil },
		}
		lines := checkReviewLoopsPass(cfg, trigEnv, []Thread{{Task: impl}}, f.now.Add(time.Minute))
		if len(lines) != 0 || len(tickerEvents) != 0 {
			t.Fatalf("ticker on already-reviewed active-cycle sha1 should no-op: lines=%v events=%+v", lines, tickerEvents)
		}

		// Round 3 on sha3 -> can_merge; Round 4 on sha4 -> cannot_merge; reverting to sha3 deduplicates cleanly.
		if _, err := requestReview(cfg, f.env(), "task-dedup", ReviewRequestOpts{HeadSHA: testHeadSHA3}); err != nil {
			t.Fatalf("round 3 request: %v", err)
		}
		if _, err := recordReviewVerdict(f.env(), "task-dedup", ReviewVerdictInput{
			Verdict: "can_merge",
			HeadSHA: testHeadSHA3,
			Summary: "Clean",
		}); err != nil {
			t.Fatalf("round 3 verdict: %v", err)
		}
		if _, err := requestReview(cfg, f.env(), "task-dedup", ReviewRequestOpts{HeadSHA: testHeadSHA4}); err != nil {
			t.Fatalf("round 4 request: %v", err)
		}
		if _, err := recordReviewVerdict(f.env(), "task-dedup", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA4,
			Summary:  "Regression",
			Findings: []ReviewFinding{{File: "a.go", Line: 4, Summary: "regression"}},
		}); err != nil {
			t.Fatalf("round 4 verdict: %v", err)
		}
		dup3, err := requestReview(cfg, f.env(), "task-dedup", ReviewRequestOpts{HeadSHA: testHeadSHA3})
		if err != nil || !dup3.Deduplicated {
			t.Fatalf("reverted can_merge head sha3 should deduplicate: res=%+v err=%v", dup3, err)
		}
		if dup3.State.State != reviewStateApproved || dup3.State.LastHeadSHA != testHeadSHA3 || dup3.State.PassedHeadSHA != testHeadSHA3 {
			t.Fatalf("reverting to active-cycle can_merge head sha3 should restore approved state: %+v", dup3.State)
		}
		if ctxLine := reviewLoopContextLine("task-dedup"); !strings.Contains(ctxLine, "can_merge @3333333") {
			t.Fatalf("context line after reverting to can_merge sha3 = %q, want can_merge @3333333", ctxLine)
		}

		// Operator --reset starts a fresh cycle where sha1 can be reviewed again.
		resReset, err := requestReview(cfg, f.env(), "task-dedup", ReviewRequestOpts{HeadSHA: testHeadSHA1, Reset: true, By: "human"})
		if err != nil || resReset.Deduplicated || resReset.State.CurrentRound != 1 {
			t.Fatalf("operator --reset should start fresh cycle on sha1: res=%+v err=%v", resReset, err)
		}
	})

	t.Run("superseded verdict-less head is never treated as pending when branch reverts to it", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		impl := Task{ID: "task-superseded", Title: "Superseded unreviewed head", Status: StatusInProgress, Labels: []string{reviewRequiredLabel}}
		f := newFakeReviewEnv(impl)

		// Round 1 starts on sha1 with no verdict recorded, then round 2 supersedes on sha2 and fails.
		if _, err := requestReview(cfg, f.env(), "task-superseded", ReviewRequestOpts{HeadSHA: testHeadSHA1}); err != nil {
			t.Fatalf("round 1 request: %v", err)
		}
		if _, err := requestReview(cfg, f.env(), "task-superseded", ReviewRequestOpts{HeadSHA: testHeadSHA2}); err != nil {
			t.Fatalf("round 2 superseding request: %v", err)
		}
		if _, err := recordReviewVerdict(f.env(), "task-superseded", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA2,
			Summary:  "Broken change on sha2",
			Findings: []ReviewFinding{{File: "s.go", Line: 8, Summary: "broken"}},
		}); err != nil {
			t.Fatalf("round 2 verdict: %v", err)
		}

		// Branch reverts to unreviewed sha1: ticker must trigger (not permanently skip),
		// and requestReview must start a real review round (not falsely deduplicate as pending).
		var events []Event
		off := false
		cfgNoAuto := cfg
		cfgNoAuto.Review.AutoTrigger = &off
		trigEnv := reviewLoopTriggerEnv{
			resolveHead: func(th Thread) (string, bool) { return testHeadSHA1, true },
			event:       func(e Event) error { events = append(events, e); return nil },
		}
		lines := checkReviewLoopsPass(cfgNoAuto, trigEnv, []Thread{{Task: impl}}, f.now.Add(time.Minute))
		if len(lines) != 1 || len(events) != 1 || events[0].Kind != EventReviewNeeded || events[0].Clears.Key != testHeadSHA1 {
			t.Fatalf("reverted unreviewed sha1 must trigger review_needed: lines=%v events=%+v", lines, events)
		}
		res3, err := requestReview(cfg, f.env(), "task-superseded", ReviewRequestOpts{HeadSHA: testHeadSHA1})
		if err != nil || res3.Deduplicated || res3.State.CurrentRound != 3 || res3.State.State != reviewStatePending || res3.State.LastHeadSHA != testHeadSHA1 {
			t.Fatalf("reverted unreviewed sha1 should start round 3 pending: res=%+v err=%v", res3, err)
		}
	})

	t.Run("automated callers cannot raise or uncap an active positive cap mid-loop, while tightening and operator overrides work", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		impl := Task{ID: "task-cap-guard", Title: "Mid-loop cap guard", Status: StatusInProgress}
		f := newFakeReviewEnv(impl)

		r1, err := requestReview(cfg, f.env(), "task-cap-guard", ReviewRequestOpts{HeadSHA: testHeadSHA1, MaxRounds: 3, MaxRoundsSet: true, By: "coordinator"})
		if err != nil || r1.State.MaxRounds != 3 || !strings.Contains(r1.Prompt, "Retry bound: round 1 of 3") {
			t.Fatalf("round 1 request unexpected: res=%+v err=%v", r1, err)
		}
		if _, err := recordReviewVerdict(f.env(), "task-cap-guard", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA1,
			Summary:  "Bug 1",
			Findings: []ReviewFinding{{File: "b.go", Line: 10, Summary: "bug"}},
		}); err != nil {
			t.Fatalf("round 1 verdict: %v", err)
		}

		// Automated caller cannot uncap (0) or raise (5) active cap 3.
		if _, err := requestReview(cfg, f.env(), "task-cap-guard", ReviewRequestOpts{HeadSHA: testHeadSHA2, MaxRounds: 0, MaxRoundsSet: true, By: "coordinator"}); err == nil || !strings.Contains(err.Error(), "cannot raise or remove active review round cap (3)") {
			t.Fatalf("automated caller uncapping active cap should fail: err=%v", err)
		}
		if _, err := requestReview(cfg, f.env(), "task-cap-guard", ReviewRequestOpts{HeadSHA: testHeadSHA2, MaxRounds: 5, MaxRoundsSet: true, By: "ticker"}); err == nil || !strings.Contains(err.Error(), "cannot raise or remove active review round cap (3)") {
			t.Fatalf("automated caller raising active cap should fail: err=%v", err)
		}

		// Tightening active cap (3 -> 2) is allowed, and review status + prompt reflect the tighter cap.
		r2, err := requestReview(cfg, f.env(), "task-cap-guard", ReviewRequestOpts{HeadSHA: testHeadSHA2, MaxRounds: 2, MaxRoundsSet: true, By: "coordinator"})
		if err != nil || r2.State.MaxRounds != 2 || !strings.Contains(r2.Prompt, "Retry bound: round 2 of 2") {
			t.Fatalf("tightening cap to 2 failed: res=%+v err=%v", r2, err)
		}
		var statusBuf bytes.Buffer
		if err := reviewCmd(cfg, f.env(), []string{"status", "task-cap-guard"}, strings.NewReader(""), &statusBuf); err != nil {
			t.Fatalf("review status: %v", err)
		}
		if !strings.Contains(statusBuf.String(), "cap:      2 rounds (remaining: 0; escalates to needs_me at cap)") {
			t.Fatalf("review status missing cap line:\n%s", statusBuf.String())
		}

		// Final-round warning in feedback prompt when cap=2 on round 1.
		fb := buildReviewFeedbackPrompt(impl, ReviewRound{
			Round:    1,
			HeadSHA:  testHeadSHA1,
			Summary:  "Defect",
			Findings: []ReviewFinding{{File: "b.go", Line: 10, Summary: "bug"}},
		}, 2)
		if !strings.Contains(fb, "round 2/2 (final round before needs_me escalation)") {
			t.Fatalf("feedback prompt missing final-round escalation notice:\n%s", fb)
		}

		// Operator (--by human) can raise active cap mid-loop (2 -> 4).
		if _, err := recordReviewVerdict(f.env(), "task-cap-guard", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA2,
			Summary:  "Still broken",
			Findings: []ReviewFinding{{File: "b.go", Line: 12, Summary: "bug 2"}},
		}); err != nil {
			t.Fatalf("round 2 escalate verdict: %v", err)
		}
		b := f.tasks["task-cap-guard"]
		b.Status = StatusInProgress
		f.tasks["task-cap-guard"] = b
		rReset, err := requestReview(cfg, f.env(), "task-cap-guard", ReviewRequestOpts{HeadSHA: testHeadSHA3, Reset: true, MaxRounds: 4, MaxRoundsSet: true, By: "human"})
		if err != nil || rReset.State.MaxRounds != 4 || rReset.State.CurrentRound != 1 {
			t.Fatalf("operator reset with MaxRounds=4 failed: res=%+v err=%v", rReset, err)
		}
		if _, err := recordReviewVerdict(f.env(), "task-cap-guard", ReviewVerdictInput{
			Verdict:  "cannot_merge",
			HeadSHA:  testHeadSHA3,
			Summary:  "One more",
			Findings: []ReviewFinding{{File: "b.go", Line: 15, Summary: "bug 3"}},
		}); err != nil {
			t.Fatalf("post-reset round 1 verdict: %v", err)
		}
		rRaise, err := requestReview(cfg, f.env(), "task-cap-guard", ReviewRequestOpts{HeadSHA: testHeadSHA4, MaxRounds: 6, MaxRoundsSet: true, By: "human"})
		if err != nil || rRaise.State.MaxRounds != 6 || rRaise.State.CurrentRound != 2 {
			t.Fatalf("operator raising active cap mid-loop failed: res=%+v err=%v", rRaise, err)
		}
	})
}
