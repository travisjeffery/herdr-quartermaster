package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitconsumer"
)

const jobTestSHA = "0123456789abcdef0123456789abcdef01234567"

type jobTestHarness struct {
	t   *testing.T
	cfg Config
	now time.Time

	mu          sync.Mutex
	beads       map[string]Bead
	prs         map[string]PR
	prToBead    map[string]string
	beadToPR    map[string]string
	workers     map[string]*Agent
	prompts     map[string]string // bead -> screen text
	noteCalls   int
	tellCalls   int
	mergeCalls  int
	dispCalls   int
	resumeCalls int
	closeCalls  int
	stopCalls   int
	lastTells   []string
	lastMergeBy string
	onAfterInt  func(jobID string) error
	onAfterEff  func(jobID string) error
}

func newJobTestHarness(t *testing.T, globalLevel int) *jobTestHarness {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir())
	cfg := strictGateConfig() // the dial as written, no fast gate floor
	cfg.Autonomy.Level = globalLevel
	cfg.Autonomy.Max = 7
	return &jobTestHarness{
		t:        t,
		cfg:      cfg,
		now:      time.Date(2026, 11, 24, 15, 0, 0, 0, time.UTC),
		beads:    map[string]Bead{},
		prs:      map[string]PR{},
		prToBead: map[string]string{},
		beadToPR: map[string]string{},
		workers:  map[string]*Agent{},
		prompts:  map[string]string{},
	}
}

func (h *jobTestHarness) env() JobEnv {
	pEnv := promptEnv{
		show: h.show,
		agent: func(_ string, name string) (*Agent, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for id, a := range h.workers {
				if agentName(id) == name || a.Name == name {
					cp := *a
					return &cp, nil
				}
			}
			return nil, nil
		},
		read: func(_, pane string) (string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for id, a := range h.workers {
				if a.PaneID == pane {
					return h.prompts[id], nil
				}
			}
			return "", nil
		},
		keys: func(_, pane string, _ ...string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			for id, a := range h.workers {
				if a.PaneID == pane {
					// Clear the prompt once keys are sent.
					h.prompts[id] = ""
					a.Status = "working"
				}
			}
			return nil
		},
		note:      h.note,
		setStatus: h.setStatus,
		tell: func(_ string, _ *Agent, text string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.tellCalls++
			h.lastTells = append(h.lastTells, text)
			return nil
		},
		sleep: func(time.Duration) {},
		level: func(id string) (int, string) {
			b, err := h.show(id)
			if err != nil {
				return 0, err.Error()
			}
			return h.cfg.beadLevel(b, autonomyStopped())
		},
	}

	pEnv.commitAnswer = fixtureAnswerWriter(pEnv)
	return JobEnv{
		Cfg:       h.cfg,
		Show:      h.show,
		Note:      h.note,
		SetStatus: h.setStatus,
		Prompt:    pEnv,
		ViewPR: func(_ context.Context, url string) (PR, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			pr, ok := h.prs[url]
			if !ok {
				return PR{}, fmt.Errorf("PR %s not found", url)
			}
			return pr, nil
		},
		PRForBead: func(id string) (PR, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			u, ok := h.beadToPR[id]
			if !ok {
				return PR{}, false
			}
			pr, ok := h.prs[u]
			return pr, ok
		},
		BeadForPR: func(url string) (string, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			id, ok := h.prToBead[url]
			return id, ok
		},
		MergePR: func(_ context.Context, b Bead, pr PR, by string) (string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.mergeCalls++
			h.lastMergeBy = by
			cur := h.prs[pr.URL]
			cur.State = "MERGED"
			h.prs[pr.URL] = cur
			return fmt.Sprintf("merged %s at %s", pr.URL, short(pr.HeadSHA)), nil
		},
		Dispatch: func(b Bead, _ string) (string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.dispCalls++
			cur := h.beads[b.ID]
			cur.Status = StatusInProgress
			h.beads[b.ID] = cur
			h.workers[b.ID] = &Agent{Name: agentName(b.ID), Status: "working", PaneID: "p-" + b.ID}
			return fmt.Sprintf("started pi on %s", b.ID), nil
		},
		Resume: func(b Bead, _ string) (string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.resumeCalls++
			h.workers[b.ID] = &Agent{Name: agentName(b.ID), Status: "idle", PaneID: "p-" + b.ID}
			return fmt.Sprintf("resumed pi on %s", b.ID), nil
		},
		Close: func(b Bead, reason, _ string) (string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.closeCalls++
			cur := h.beads[b.ID]
			cur.Status = StatusClosed
			h.beads[b.ID] = cur
			return fmt.Sprintf("closed %s: %s", b.ID, reason), nil
		},
		StopWorker: func(b Bead) (string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.stopCalls++
			delete(h.workers, b.ID)
			return fmt.Sprintf("stopped worker for %s; bead stays claimed", b.ID), nil
		},
		FleetStatus: func() (string, error) {
			return "1 needs you · 2 working", nil
		},
		Now: func() time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.now
		},
		Logf:          func(string, ...any) {},
		OnAfterIntent: h.onAfterInt,
		OnAfterEffect: h.onAfterEff,
	}
}

func (h *jobTestHarness) show(id string) (Bead, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b, ok := h.beads[id]
	if !ok {
		return Bead{}, fmt.Errorf("bead %s not found", id)
	}
	return b, nil
}

func (h *jobTestHarness) note(id, text string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.noteCalls++
	b := h.beads[id]
	if b.Notes != "" {
		b.Notes += "\n"
	}
	b.Notes += text
	h.beads[id] = b
	return nil
}

func (h *jobTestHarness) setStatus(id, status string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.beads[id]
	b.Status = status
	h.beads[id] = b
	return nil
}

func (h *jobTestHarness) runCLI(args ...string) (string, error) {
	var buf bytes.Buffer
	err := jobCmd(h.cfg, h.env(), args, &buf)
	return buf.String(), err
}

func parseQMStatusBlock(t *testing.T, output string) map[string]string {
	t.Helper()
	re := regexp.MustCompile("(?s)```qm-status\\n(.*?)```")
	m := re.FindStringSubmatch(output)
	if m == nil {
		t.Fatalf("missing ```qm-status block in output:\n%s", output)
	}
	fields := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(m[1]), "\n") {
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || k == "" || v == "" {
			t.Fatalf("malformed qm-status line %q", line)
		}
		if strings.ContainsAny(v, " \t\r\n") {
			t.Fatalf("qm-status value for %q contains whitespace: %q", k, v)
		}
		fields[k] = v
	}
	return fields
}

func TestJobRequestParsing(t *testing.T) {
	cases := []struct {
		name     string
		tokens   []string
		key      string
		why      string
		text     string
		wantVerb string
		wantTgt  string
		wantCh   string
		wantFT   string
		wantWhy  string
		wantKey  string
		wantErr  bool
	}{
		{
			name:     "answer option with em-dash why",
			tokens:   []string{"ANSWER", "task-1", "2", "—", "TJ", "tapped", "option", "2"},
			key:      "app-20261124-0001",
			wantVerb: JobVerbAnswer,
			wantTgt:  "task-1",
			wantCh:   "2",
			wantWhy:  "TJ tapped option 2",
			wantKey:  "app-20261124-0001",
		},
		{
			name:     "quoted single string with req tag and free text",
			tokens:   []string{"[req:app-20261124-0002] ANSWER task-2 — Keep   two  spaces verbatim"},
			wantVerb: JobVerbAnswer,
			wantTgt:  "task-2",
			wantFT:   "Keep   two  spaces verbatim",
			wantKey:  "app-20261124-0002",
		},
		{
			name:     "merge by PR URL",
			tokens:   []string{"merge", "https://github.com/acme/app/pull/42"},
			key:      "app-20261124-0003",
			wantVerb: JobVerbMerge,
			wantTgt:  "https://github.com/acme/app/pull/42",
			wantKey:  "app-20261124-0003",
		},
		{
			name:     "fleet status without target",
			tokens:   []string{"STATUS"},
			wantVerb: JobVerbStatus,
		},
		{
			name:     "close with reason",
			tokens:   []string{"CLOSE", "task-3", "—", "verified", "live"},
			wantVerb: JobVerbClose,
			wantTgt:  "task-3",
			wantWhy:  "verified live",
		},
		{
			name:    "close without reason fails",
			tokens:  []string{"CLOSE", "task-3"},
			wantErr: true,
		},
		{
			name:    "bare merge fails",
			tokens:  []string{"MERGE"},
			wantErr: true,
		},
		{
			name:    "unknown verb fails",
			tokens:  []string{"DELETE", "task-1"},
			wantErr: true,
		},
		{
			name:    "req tag conflicts with key flag",
			tokens:  []string{"[req:k-a]", "STATUS"},
			key:     "k-b",
			wantErr: true,
		},
		{
			name:    "free text over 2000 runes fails",
			tokens:  []string{"ANSWER", "task-1"},
			text:    strings.Repeat("x", jobMaxFreeTextRune+1),
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, key, err := parseJobRequest(tc.tokens, tc.key, tc.why, tc.text, "", "coordinator", -1)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got req=%+v", req)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if req.Verb != tc.wantVerb || req.Target != tc.wantTgt || req.Choice != tc.wantCh || req.FreeText != tc.wantFT || req.Why != tc.wantWhy || key != tc.wantKey {
				t.Fatalf("got req=%+v key=%q, want verb=%q target=%q choice=%q ft=%q why=%q key=%q",
					req, key, tc.wantVerb, tc.wantTgt, tc.wantCh, tc.wantFT, tc.wantWhy, tc.wantKey)
			}
		})
	}
}

func TestJobSubmitDurableAndRetrieveAfterTickerRestartNoCoordinator(t *testing.T) {
	h := newJobTestHarness(t, 4)
	h.beads["task-1"] = Bead{
		ID:     "task-1",
		Status: StatusNeedsMe,
		Notes:  "QUESTION: Ship canary first? Recommendation: 2\nOPTIONS:\n1. All at once\n2. Canary first\nCLASS: 2 — safe choice",
	}
	h.workers["task-1"] = &Agent{Name: "task-1", Status: "idle", PaneID: "p-1"}

	// Submit returns durable ID immediately without running any daemon or coordinator session.
	out, err := h.runCLI("submit", "--key", "app-20261124-0017", "--by", "TJ", "--", "ANSWER", "task-1", "2", "—", "TJ tapped option 2")
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	fields := strings.Fields(strings.TrimSpace(out))
	if len(fields) != 2 || !strings.HasPrefix(fields[0], "job=") || fields[1] != "state=queued" {
		t.Fatalf("unexpected submit output: %q", out)
	}
	jobID := strings.TrimPrefix(fields[0], "job=")
	if !jobIDRE.MatchString(jobID) {
		t.Fatalf("job id is not 64-char hex digest: %q", jobID)
	}

	// Status and list work before any ticker pass, using a 6-char prefix, with no daemon alive.
	statusOut, err := h.runCLI("status", jobID[:6])
	if err != nil {
		t.Fatalf("status before tick failed: %v", err)
	}
	if !strings.Contains(statusOut, "state=queued") || !strings.Contains(statusOut, "key=app-20261124-0017") {
		t.Fatalf("unexpected status output:\n%s", statusOut)
	}
	if _, err := h.runCLI("result", jobID); !errors.Is(err, errJobNotTerminal) {
		t.Fatalf("expected errJobNotTerminal while queued, got %v", err)
	}

	// Simulate ticker #1 running with NO coordinator session alive (agents map empty).
	env1 := h.env()
	ticker1 := Ticker{cfg: h.cfg, log: log.New(io.Discard, "", 0), jobEnv: &env1}
	ticker1.processJobs(&TickerState{}, nil, map[string]Agent{}, h.now)

	// Simulate killing ticker #1 and restarting a fresh ticker #2 (no in-memory state carried over).
	h.now = h.now.Add(2 * time.Minute)
	env2 := h.env()
	ticker2 := Ticker{cfg: h.cfg, log: log.New(io.Discard, "", 0), jobEnv: &env2}
	ticker2.processJobs(&TickerState{}, nil, map[string]Agent{}, h.now)

	// Status & result retrieval work cleanly after ticker restart with no coordinator session.
	var statusJSON JobView
	rawStatus, err := h.runCLI("status", jobID[:8], "--json")
	if err != nil {
		t.Fatalf("status --json after restart failed: %v", err)
	}
	if err := json.Unmarshal([]byte(rawStatus), &statusJSON); err != nil {
		t.Fatalf("unmarshal status JSON: %v", err)
	}
	if statusJSON.State != JobStateDone || statusJSON.Bead != "task-1" || statusJSON.BeadStatus != StatusInProgress {
		t.Fatalf("unexpected status view: %+v", statusJSON)
	}

	resultText, err := h.runCLI("result", jobID[:8])
	if err != nil {
		t.Fatalf("result failed: %v", err)
	}
	if !strings.Contains(resultText, "[req:app-20261124-0017]") || !strings.Contains(resultText, "NEEDS_ME ANSWERED: 2 Canary first") {
		t.Fatalf("result missing correlation tag or audit note:\n%s", resultText)
	}
	qm := parseQMStatusBlock(t, resultText)
	if qm["req"] != "app-20261124-0017" || qm["state"] != "done" || qm["bead"] != "task-1" || qm["bead_status"] != "in_progress" || qm["job"] != jobID {
		t.Fatalf("unexpected qm-status fields: %+v", qm)
	}

	// Verify answer ran strictly once across both ticker instances.
	if h.noteCalls != 1 || h.tellCalls != 1 {
		t.Fatalf("expected 1 note and 1 tell, got note=%d tell=%d", h.noteCalls, h.tellCalls)
	}
}

func TestJobIdempotencyKeyDedupConflictAndConcurrentSubmit(t *testing.T) {
	h := newJobTestHarness(t, 4)
	h.beads["task-1"] = Bead{ID: "task-1", Status: StatusOpen, Labels: []string{LabelNext}}

	// Concurrent submits with the same idempotency key must all return the exact same job ID.
	const n = 10
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	req := JobRequest{Verb: JobVerbDispatch, Target: "task-1", By: "coordinator", Class: -1}
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			v, err := submitJob(req, "req-concurrent-1", h.now)
			ids[idx] = v.Job
			errs[idx] = err
		}(i)
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("goroutine %d submit failed: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("goroutine %d returned different id %s != %s", i, ids[i], ids[0])
		}
	}

	// Execute queued jobs once.
	if got := processPendingJobs(context.Background(), h.env()); got != 1 {
		t.Fatalf("expected 1 progressed job, got %d", got)
	}
	if h.dispCalls != 1 {
		t.Fatalf("expected 1 dispatch call, got %d", h.dispCalls)
	}

	// Re-submitting the same key after completion returns the original done job and never re-runs.
	dup, err := submitJob(req, "req-concurrent-1", h.now.Add(time.Minute))
	if err != nil {
		t.Fatalf("resubmit failed: %v", err)
	}
	if !dup.Deduped || dup.Job != ids[0] || dup.State != JobStateDone {
		t.Fatalf("unexpected deduped view: %+v", dup)
	}
	if got := processPendingJobs(context.Background(), h.env()); got != 0 {
		t.Fatalf("expected 0 progressed jobs after dedup, got %d", got)
	}
	if h.dispCalls != 1 {
		t.Fatalf("dispatch duplicated after resubmit: %d", h.dispCalls)
	}

	// Re-submitting the same key with a DIFFERENT request must return conflict.
	other := JobRequest{Verb: JobVerbStop, Target: "task-1", By: "coordinator", Class: -1}
	if _, err := submitJob(other, "req-concurrent-1", h.now); !errors.Is(err, errJobKeyConflict) {
		t.Fatalf("expected errJobKeyConflict, got %v", err)
	}

	// Crash-window repair: delete keys/<key>.json while job.json remains on disk; resubmit repairs index.
	kp, err := jobKeyPath("req-concurrent-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(kp); err != nil {
		t.Fatal(err)
	}
	repaired, err := submitJob(req, "req-concurrent-1", h.now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("resubmit repair failed: %v", err)
	}
	if !repaired.Deduped || repaired.Job != ids[0] || repaired.State != JobStateDone {
		t.Fatalf("unexpected repaired view: %+v", repaired)
	}
	if _, err := os.Stat(kp); err != nil {
		t.Fatalf("expected key index repaired on disk: %v", err)
	}

	// Unselected open bead DISPATCH job at L4 parks as Class 5; at L5 it dispatches cleanly.
	h.beads["task-unsel"] = Bead{ID: "task-unsel", Status: StatusOpen}
	jPark, err := submitJob(JobRequest{Verb: JobVerbDispatch, Target: "task-unsel", By: "coordinator", Class: -1}, "req-unsel-l4", h.now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("submit unselected dispatch at L4: %v", err)
	}
	processPendingJobs(context.Background(), h.env())
	sPark, ePark, err := loadJob(jPark.Job)
	if err != nil {
		t.Fatalf("load parked job: %v", err)
	}
	vPark := reconstructJob(sPark, ePark, h.now.Add(4*time.Minute))
	if vPark.State != JobStateParked || vPark.Class != 5 {
		t.Fatalf("unselected dispatch at L4 = state %s class %d, want parked class 5", vPark.State, vPark.Class)
	}

	h5 := newJobTestHarness(t, 5)
	h5.beads["task-unsel-5"] = Bead{ID: "task-unsel-5", Status: StatusOpen}
	jOk, err := submitJob(JobRequest{Verb: JobVerbDispatch, Target: "task-unsel-5", By: "coordinator", Class: -1}, "req-unsel-l5", h5.now)
	if err != nil {
		t.Fatalf("submit unselected dispatch at L5: %v", err)
	}
	processPendingJobs(context.Background(), h5.env())
	sOk, eOk, err := loadJob(jOk.Job)
	if err != nil {
		t.Fatalf("load L5 job: %v", err)
	}
	vOk := reconstructJob(sOk, eOk, h5.now.Add(time.Minute))
	if vOk.State != JobStateDone || vOk.Class != 5 || h5.dispCalls != 1 {
		t.Fatalf("unselected dispatch at L5 = state %s class %d calls=%d, want done class 5 calls=1", vOk.State, vOk.Class, h5.dispCalls)
	}
}

func TestJobAnswerNeedsMeAtMostOnceAndFreeText(t *testing.T) {
	h := newJobTestHarness(t, 4)
	h.beads["task-1"] = Bead{
		ID:     "task-1",
		Status: StatusNeedsMe,
		Notes:  "QUESTION: Pick rollout mode?\nOPTIONS:\n1. Fast\n2. Safe\nCLASS: 4 — rollout",
	}
	h.workers["task-1"] = &Agent{Name: "task-1", Status: "idle", PaneID: "p-1"}

	// Two distinct jobs (different idempotency keys) racing for the same live question.
	j1, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: "task-1", Choice: "2", By: "TJ", Class: -1}, "key-first", h.now)
	if err != nil {
		t.Fatal(err)
	}
	j2, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: "task-1", Choice: "1", By: "TJ", Class: -1}, "key-second", h.now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}

	processPendingJobs(context.Background(), h.env())

	s1, e1, _ := loadJob(j1.Job)
	v1 := reconstructJob(s1, e1, h.now)
	s2, e2, _ := loadJob(j2.Job)
	v2 := reconstructJob(s2, e2, h.now)

	if v1.State != JobStateDone {
		t.Fatalf("first answer job should be done, got %+v", v1)
	}
	if v2.State != JobStateBlocked || !strings.Contains(v2.Why, "already answered") {
		t.Fatalf("second answer job should be blocked (already answered), got %+v", v2)
	}
	if h.noteCalls != 1 || h.tellCalls != 1 {
		t.Fatalf("expected exactly 1 answer effect, got note=%d tell=%d", h.noteCalls, h.tellCalls)
	}

	// Free-text answer on a needs_me bead WITHOUT an OPTIONS block lands verbatim.
	h.beads["task-2"] = Bead{
		ID:     "task-2",
		Status: StatusNeedsMe,
		Notes:  "QUESTION: Which accounts should be included?",
	}
	verbatim := "Include account-a  and account-b; leave the rest off."
	ftReq, ftKey, err := parseJobRequest([]string{"ANSWER", "task-2", "—", verbatim}, "key-freetext-1", "", "", "", "TJ", -1)
	if err != nil {
		t.Fatal(err)
	}
	jf1, err := submitJob(ftReq, ftKey, h.now)
	if err != nil {
		t.Fatal(err)
	}
	jf2, err := submitJob(ftReq, "key-freetext-2", h.now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	processPendingJobs(context.Background(), h.env())

	sf1, ef1, _ := loadJob(jf1.Job)
	vf1 := reconstructJob(sf1, ef1, h.now)
	sf2, ef2, _ := loadJob(jf2.Job)
	vf2 := reconstructJob(sf2, ef2, h.now)
	if vf1.State != JobStateDone || !strings.Contains(vf1.AuditNote, verbatim) {
		t.Fatalf("free-text job failed or altered text: %+v", vf1)
	}
	if vf2.State != JobStateBlocked || !strings.Contains(vf2.Why, "already answered") {
		t.Fatalf("second free-text job should be blocked, got %+v", vf2)
	}
	if h.beads["task-2"].Status != StatusInProgress {
		t.Fatalf("expected task-2 back to in_progress, got %s", h.beads["task-2"].Status)
	}
}

func TestJobAnswerCommittedBeforeNotificationCheck(t *testing.T) {
	h := newJobTestHarness(t, 4)
	const id = "task-sample"
	h.beads[id] = Bead{ID: id, Status: StatusNeedsMe, Notes: exampleChoice}
	h.workers[id] = &Agent{Name: id, Status: "idle", PaneID: "p-1"}
	q, ok := parseNeedsMeQuestion(exampleChoice)
	if !ok {
		t.Fatal("invalid fixture")
	}
	env := h.env()
	commit := env.Prompt.commitAnswer
	env.Prompt.commitAnswer = func(expected Bead, note string) error {
		if err := commit(expected, note); err != nil {
			return err
		}
		return h.note(id, "A later observation")
	}
	job, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: id, Choice: "2", By: h.cfg.operatorName(), Class: -1}, "test-commit-notify", h.now)
	if err != nil {
		t.Fatal(err)
	}
	processPendingJobs(context.Background(), env)
	processPendingJobs(context.Background(), env)
	spec, events, err := loadJob(job.Job)
	if err != nil {
		t.Fatal(err)
	}
	v := reconstructJob(spec, events, h.now)
	if v.State != JobStateDone || v.Attempts != 1 || !strings.Contains(v.Summary, "worker not prompted") || !strings.Contains(v.Summary, q.Hash) || h.tellCalls != 0 {
		t.Fatalf("unexpected committed job outcome: %+v", v)
	}
	choice, _, _, audit, ok := tapAnswerForCard(h.cfg, id, q.Hash)
	if !ok || choice != 2 || v.AuditNote != audit || strings.Count(h.beads[id].Notes, "NEEDS_ME ANSWERED:") != 1 {
		t.Fatal("exact committed job answer missing or duplicated")
	}
}

func TestJobConcurrentAnswerRaceAppliesAtMostOnce(t *testing.T) {
	h := newJobTestHarness(t, 4)
	h.beads["task-race"] = Bead{
		ID:     "task-race",
		Status: StatusNeedsMe,
		Notes:  "QUESTION: Proceed?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 2 — test",
	}

	j1, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: "task-race", Choice: "1", By: "TJ", Class: -1}, "race-a", h.now)
	if err != nil {
		t.Fatal(err)
	}
	j2, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: "task-race", Choice: "2", By: "TJ", Class: -1}, "race-b", h.now)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var doneCount, blockedCount atomic.Int32
	for _, id := range []string{j1.Job, j2.Job} {
		wg.Add(1)
		go func(jid string) {
			defer wg.Done()
			v, serr := stepJob(context.Background(), h.env(), jid)
			if serr != nil {
				t.Errorf("stepJob %s: %v", short(jid), serr)
				return
			}
			switch v.State {
			case JobStateDone:
				doneCount.Add(1)
			case JobStateBlocked:
				blockedCount.Add(1)
			}
		}(id)
	}
	wg.Wait()

	if doneCount.Load() != 1 || blockedCount.Load() != 1 {
		t.Fatalf("expected 1 done and 1 blocked under race, got done=%d blocked=%d", doneCount.Load(), blockedCount.Load())
	}
	if h.noteCalls != 1 {
		t.Fatalf("expected exactly 1 note written under concurrent race, got %d", h.noteCalls)
	}
}

func TestJobAnswerApprovalPromptAtMostOnceAndClassifierGuard(t *testing.T) {
	h := newJobTestHarness(t, 4)
	h.beads["task-p"] = Bead{ID: "task-p", Status: StatusInProgress}
	h.workers["task-p"] = &Agent{Name: "task-p", Status: "blocked", PaneID: "p-1"}
	h.prompts["task-p"] = strings.Join([]string{
		"──────────────────────────────",
		"Bash command",
		"git status",
		"❯ 1. Yes",
		"  2. No",
		"Enter to confirm · Esc to cancel",
	}, "\n")

	j1, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: "task-p", Choice: "1", By: "coordinator", Class: 2}, "prompt-1", h.now)
	if err != nil {
		t.Fatal(err)
	}
	j2, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: "task-p", Choice: "1", By: "coordinator", Class: 2}, "prompt-2", h.now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	processPendingJobs(context.Background(), h.env())

	s1, e1, _ := loadJob(j1.Job)
	v1 := reconstructJob(s1, e1, h.now)
	s2, e2, _ := loadJob(j2.Job)
	v2 := reconstructJob(s2, e2, h.now)
	if v1.State != JobStateDone {
		t.Fatalf("expected prompt job 1 done, got %+v", v1)
	}
	if v2.State != JobStateBlocked {
		t.Fatalf("expected prompt job 2 blocked, got %+v", v2)
	}

	// Standing permission ("Don't ask again") by coordinator is class 9 -> needs_tj.
	h.workers["task-p"].Status = "blocked"
	h.prompts["task-p"] = strings.Join([]string{
		"──────────────────────────────",
		"Bash command",
		"rm -rf build",
		"❯ 1. Yes, don't ask again for this session",
		"  2. No",
		"Enter to confirm · Esc to cancel",
	}, "\n")
	j3, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: "task-p", Choice: "1", By: "coordinator", Class: 2}, "prompt-standing", h.now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	processPendingJobs(context.Background(), h.env())
	s3, e3, _ := loadJob(j3.Job)
	v3 := reconstructJob(s3, e3, h.now)
	if v3.State != JobStateNeedsTJ || v3.Class != 9 {
		t.Fatalf("expected standing-permission prompt to stop in needs_tj class 9, got %+v", v3)
	}
}

func TestJobParkedNeedsMeWaitMultiDayAndAtMostOnceResume(t *testing.T) {
	// Autonomy L2 < merge class 4 -> MERGE job parks on a needs_me question.
	h := newJobTestHarness(t, 2)
	prURL := "https://github.com/acme/app/pull/77"
	h.beads["task-m"] = Bead{ID: "task-m", Status: StatusInProgress}
	h.prs[prURL] = PR{URL: prURL, Number: 77, State: "OPEN", HeadSHA: jobTestSHA}
	h.beadToPR["task-m"] = prURL
	h.prToBead[prURL] = "task-m"

	jm, err := submitJob(JobRequest{Verb: JobVerbMerge, Target: prURL, By: "coordinator", Class: -1}, "merge-req-1", h.now)
	if err != nil {
		t.Fatal(err)
	}

	// Tick 1: job parks on needs_me approval question.
	processPendingJobs(context.Background(), h.env())
	sm, em, _ := loadJob(jm.Job)
	vm := reconstructJob(sm, em, h.now)
	if vm.State != JobStateParked || vm.ParkHash == "" || vm.Bead != "task-m" {
		t.Fatalf("expected parked merge job with park hash, got %+v", vm)
	}
	if h.beads["task-m"].Status != StatusNeedsMe {
		t.Fatalf("expected bead set to needs_me, got %s", h.beads["task-m"].Status)
	}

	// Advance 5 days across multiple ticker passes: job stays parked, never expires silently, and list shows age.
	for d := 1; d <= 5; d++ {
		h.now = h.now.Add(24 * time.Hour)
		processPendingJobs(context.Background(), h.env())
	}
	listOut, err := h.runCLI("list", "--bead", "task-m")
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if !strings.Contains(listOut, "parked") || !strings.Contains(listOut, "5d") {
		t.Fatalf("expected job list to show parked age 5d:\n%s", listOut)
	}
	if h.mergeCalls != 0 {
		t.Fatalf("merge must not run while parked, got %d", h.mergeCalls)
	}

	// A non-TJ note (even if trailing prose mentions "by TJ") must NOT unlock the parked approval.
	_ = h.note("task-m", fmt.Sprintf("NEEDS_ME ANSWERED: 1 Approve [%s] by coordinator via job deadbeef — approved by TJ", vm.ParkHash))
	processPendingJobs(context.Background(), h.env())
	sm, em, _ = loadJob(jm.Job)
	if cur := reconstructJob(sm, em, h.now); cur.State != JobStateParked || h.mergeCalls != 0 {
		t.Fatalf("non-TJ answer must not unlock parked job: state=%s merges=%d", cur.State, h.mergeCalls)
	}

	// Restore clean question note and have TJ answer option 1 via ANSWER job.
	// Note: reset bead notes back to the parked question so ANSWER parses it cleanly.
	b := h.beads["task-m"]
	b.Notes = vm.AuditNote
	h.beads["task-m"] = b

	ja, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: "task-m", Choice: "1", By: "TJ", Class: -1}, "tj-approve-1", h.now)
	if err != nil {
		t.Fatal(err)
	}
	// Single tick runs ANSWER job AND immediately wakes the parked MERGE job!
	processPendingJobs(context.Background(), h.env())

	sa, ea, _ := loadJob(ja.Job)
	va := reconstructJob(sa, ea, h.now)
	sm, em, _ = loadJob(jm.Job)
	vm = reconstructJob(sm, em, h.now)
	if va.State != JobStateDone {
		t.Fatalf("expected TJ answer job done, got %+v", va)
	}
	if vm.State != JobStateDone || vm.PRState != "merged" || vm.Head != jobTestSHA {
		t.Fatalf("expected parked merge job done after TJ approval, got %+v", vm)
	}
	if h.mergeCalls != 1 || h.lastMergeBy != "TJ" {
		t.Fatalf("expected exactly 1 merge as TJ, got calls=%d by=%q", h.mergeCalls, h.lastMergeBy)
	}

	// Additional ticks and duplicate answer job must NEVER re-apply the parked answer.
	jaDup, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: "task-m", Choice: "1", By: "TJ", Class: -1}, "tj-approve-2", h.now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	processPendingJobs(context.Background(), h.env())
	processPendingJobs(context.Background(), h.env())
	sd, ed, _ := loadJob(jaDup.Job)
	vd := reconstructJob(sd, ed, h.now)
	if vd.State != JobStateBlocked {
		t.Fatalf("duplicate answer after parked resume should be blocked, got %+v", vd)
	}
	if h.mergeCalls != 1 {
		t.Fatalf("parked merge applied more than once: %d", h.mergeCalls)
	}

	// Test decline (option 2) on a second parked job.
	prURL2 := "https://github.com/acme/app/pull/78"
	h.beads["task-m2"] = Bead{ID: "task-m2", Status: StatusInProgress}
	h.prs[prURL2] = PR{URL: prURL2, Number: 78, State: "OPEN", HeadSHA: jobTestSHA}
	h.beadToPR["task-m2"] = prURL2
	jm2, err := submitJob(JobRequest{Verb: JobVerbMerge, Target: "task-m2", By: "coordinator", Class: -1}, "merge-req-2", h.now)
	if err != nil {
		t.Fatal(err)
	}
	processPendingJobs(context.Background(), h.env())
	sm2, em2, _ := loadJob(jm2.Job)
	vm2 := reconstructJob(sm2, em2, h.now)
	if vm2.State != JobStateParked {
		t.Fatalf("expected second merge job parked, got %+v", vm2)
	}
	// Simulate phone tap recording option 2 in journalNeedsMe.
	_ = appendJournal(journalRecord{
		At:   h.now,
		Kind: journalNeedsMe,
		Bead: "task-m2",
		Text: fmt.Sprintf("NEEDS_ME ANSWERED: 2 Decline [%s] by TJ via tap (device phone)", vm2.ParkHash),
	})
	processPendingJobs(context.Background(), h.env())
	sm2, em2, _ = loadJob(jm2.Job)
	vm2 = reconstructJob(sm2, em2, h.now)
	if vm2.State != JobStateBlocked || !strings.Contains(vm2.Why, "declined") {
		t.Fatalf("expected declined parked job blocked, got %+v", vm2)
	}
	if h.mergeCalls != 1 {
		t.Fatalf("declined merge must never execute, got total mergeCalls=%d", h.mergeCalls)
	}
}

func TestJobCancelBeforeAndAfterEffect(t *testing.T) {
	h := newJobTestHarness(t, 2)
	h.beads["task-c1"] = Bead{ID: "task-c1", Status: StatusOpen}
	h.beads["task-c2"] = Bead{ID: "task-c2", Status: StatusInProgress}

	// 1. Cancel a queued job before execution.
	jq, err := submitJob(JobRequest{Verb: JobVerbDispatch, Target: "task-c1", By: "TJ", Class: -1}, "cancel-q", h.now)
	if err != nil {
		t.Fatal(err)
	}
	out, err := h.runCLI("cancel", jq.Job[:8], "--reason", "changed mind")
	if err != nil {
		t.Fatalf("cancel queued failed: %v", err)
	}
	if !strings.Contains(out, "state=blocked") || !strings.Contains(out, "canceled=true") {
		t.Fatalf("unexpected cancel output: %q", out)
	}
	processPendingJobs(context.Background(), h.env())
	if h.dispCalls != 0 {
		t.Fatalf("canceled queued job still executed!")
	}

	// 2. Cancel a parked job before TJ answers.
	jp, err := submitJob(JobRequest{Verb: JobVerbDispatch, Target: "task-c2", By: "coordinator", Class: -1}, "cancel-p", h.now)
	if err != nil {
		t.Fatal(err)
	}
	processPendingJobs(context.Background(), h.env())
	sp, ep, _ := loadJob(jp.Job)
	vp := reconstructJob(sp, ep, h.now)
	if vp.State != JobStateParked {
		t.Fatalf("expected parked, got %+v", vp)
	}
	if _, err := cancelJob(h.env(), jp.Job, "no longer needed", "TJ"); err != nil {
		t.Fatalf("cancel parked failed: %v", err)
	}
	// Late answer after cancel must not execute the canceled job.
	_ = appendJournal(journalRecord{
		At:   h.now,
		Kind: journalNeedsMe,
		Bead: "task-c2",
		Text: fmt.Sprintf("NEEDS_ME ANSWERED: 1 Approve [%s] by TJ via tap", vp.ParkHash),
	})
	processPendingJobs(context.Background(), h.env())
	if h.dispCalls != 0 {
		t.Fatalf("canceled parked job executed after late answer!")
	}

	// 3. Cannot cancel an already terminal (done) job.
	js, err := submitJob(JobRequest{Verb: JobVerbStatus, Target: "task-c1", By: "coordinator", Class: -1}, "cancel-done", h.now)
	if err != nil {
		t.Fatal(err)
	}
	processPendingJobs(context.Background(), h.env())
	if _, err := cancelJob(h.env(), js.Job, "too late", "TJ"); !errors.Is(err, errJobNotCancel) {
		t.Fatalf("expected errJobNotCancel for done job, got %v", err)
	}
}

func TestJobCrashWindows(t *testing.T) {
	simCrash := errors.New("simulated ticker crash")

	t.Run("crash after job.json before events.jsonl", func(t *testing.T) {
		h := newJobTestHarness(t, 4)
		h.beads["task-w1"] = Bead{ID: "task-w1", Status: StatusInProgress}
		spec := JobSpec{
			Version:   jobSchemaVersion,
			Key:       "crash-no-events",
			Request:   JobRequest{Verb: JobVerbStatus, Target: "task-w1", By: "coordinator", Class: -1},
			CreatedAt: h.now,
		}
		id, err := spec.digest()
		if err != nil {
			t.Fatal(err)
		}
		spec.ID = id
		if err := storeJobSpec(spec); err != nil {
			t.Fatal(err)
		}
		// No events.jsonl yet; ticker restart must pick it up and complete it.
		processPendingJobs(context.Background(), h.env())
		s, evs, err := loadJob(id)
		if err != nil {
			t.Fatal(err)
		}
		if v := reconstructJob(s, evs, h.now); v.State != JobStateDone {
			t.Fatalf("expected done after recovery, got %+v", v)
		}
	})

	t.Run("torn trailing JSONL line ignored safely", func(t *testing.T) {
		h := newJobTestHarness(t, 4)
		h.beads["task-w2"] = Bead{ID: "task-w2", Status: StatusInProgress}
		j, err := submitJob(JobRequest{Verb: JobVerbStatus, Target: "task-w2", By: "coordinator", Class: -1}, "torn-line", h.now)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(jobDir(j.Job), "events.jsonl")
		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString("{\"at\":\"2026-11-24T15:00:00Z\",\"kind\":\"int")
		_ = f.Close()

		s, evs, err := loadJob(j.Job)
		if err != nil {
			t.Fatalf("loadJob with torn line failed: %v", err)
		}
		if v := reconstructJob(s, evs, h.now); v.State != JobStateQueued {
			t.Fatalf("expected queued despite torn trailing line, got %+v", v)
		}
	})

	t.Run("ANSWER needs_me crashes after effect before outcome settles once", func(t *testing.T) {
		h := newJobTestHarness(t, 4)
		h.beads["task-w3"] = Bead{
			ID:     "task-w3",
			Status: StatusNeedsMe,
			Notes:  "QUESTION: Deploy now?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 2 — test",
		}
		h.workers["task-w3"] = &Agent{Name: "task-w3", Status: "idle", PaneID: "p-w3"}
		h.onAfterEff = func(string) error { return simCrash }

		j, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: "task-w3", Choice: "1", By: "TJ", Class: -1}, "crash-ans-after", h.now)
		if err != nil {
			t.Fatal(err)
		}
		// Ticker #1 applies answer, then crashes before writing outcome/done.
		processPendingJobs(context.Background(), h.env())
		s, evs, _ := loadJob(j.Job)
		mid := reconstructJob(s, evs, h.now)
		if mid.State != JobStateRunning || !mid.intentPending {
			t.Fatalf("expected running+intentPending after simulated crash, got %+v", mid)
		}
		if h.noteCalls != 1 || h.tellCalls != 1 {
			t.Fatalf("expected 1 effect before crash, got note=%d tell=%d", h.noteCalls, h.tellCalls)
		}

		// Ticker #2 restarts (crash hook cleared) and reconciles via probe without re-applying.
		h.onAfterEff = nil
		processPendingJobs(context.Background(), h.env())
		s, evs, _ = loadJob(j.Job)
		after := reconstructJob(s, evs, h.now)
		if after.State != JobStateDone {
			t.Fatalf("expected recovered job done, got %+v", after)
		}
		if h.noteCalls != 1 || h.tellCalls != 1 {
			t.Fatalf("crash recovery duplicated answer effect! note=%d tell=%d", h.noteCalls, h.tellCalls)
		}
	})

	t.Run("ANSWER needs_me crashes after intent before effect never blind retries", func(t *testing.T) {
		h := newJobTestHarness(t, 4)
		h.beads["task-w4"] = Bead{
			ID:     "task-w4",
			Status: StatusNeedsMe,
			Notes:  "QUESTION: Deploy now?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 2 — test",
		}
		h.onAfterInt = func(string) error { return simCrash }

		j, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: "task-w4", Choice: "1", By: "TJ", Class: -1}, "crash-ans-before", h.now)
		if err != nil {
			t.Fatal(err)
		}
		processPendingJobs(context.Background(), h.env())
		if h.noteCalls != 0 {
			t.Fatalf("expected 0 note calls before crash, got %d", h.noteCalls)
		}

		// Restart ticker: ANSWER is not retry-safe -> stops in needs_tj instead of blind-retrying.
		h.onAfterInt = nil
		processPendingJobs(context.Background(), h.env())
		s, evs, _ := loadJob(j.Job)
		after := reconstructJob(s, evs, h.now)
		if after.State != JobStateNeedsTJ {
			t.Fatalf("expected needs_tj after intent-only crash on ANSWER, got %+v", after)
		}
		if h.noteCalls != 0 {
			t.Fatalf("non-retry-safe ANSWER should not blind-retry, got noteCalls=%d", h.noteCalls)
		}
	})

	t.Run("MERGE crashes after merge before outcome recovers via probe once", func(t *testing.T) {
		h := newJobTestHarness(t, 4)
		prURL := "https://github.com/acme/app/pull/88"
		h.beads["task-w5"] = Bead{ID: "task-w5", Status: StatusInProgress}
		h.prs[prURL] = PR{URL: prURL, Number: 88, State: "OPEN", HeadSHA: jobTestSHA}
		h.beadToPR["task-w5"] = prURL
		h.onAfterEff = func(string) error { return simCrash }

		j, err := submitJob(JobRequest{Verb: JobVerbMerge, Target: "task-w5", By: "coordinator", Class: -1}, "crash-merge-after", h.now)
		if err != nil {
			t.Fatal(err)
		}
		processPendingJobs(context.Background(), h.env())
		if h.mergeCalls != 1 {
			t.Fatalf("expected 1 merge before crash, got %d", h.mergeCalls)
		}
		h.onAfterEff = nil
		processPendingJobs(context.Background(), h.env())
		s, evs, _ := loadJob(j.Job)
		after := reconstructJob(s, evs, h.now)
		if after.State != JobStateDone || after.PRState != "merged" {
			t.Fatalf("expected recovered merge done, got %+v", after)
		}
		if h.mergeCalls != 1 {
			t.Fatalf("merge ran twice on recovery: %d", h.mergeCalls)
		}
	})

	t.Run("MERGE crashes after intent before merge retries safely", func(t *testing.T) {
		h := newJobTestHarness(t, 4)
		prURL := "https://github.com/acme/app/pull/89"
		h.beads["task-w6"] = Bead{ID: "task-w6", Status: StatusInProgress}
		h.prs[prURL] = PR{URL: prURL, Number: 89, State: "OPEN", HeadSHA: jobTestSHA}
		h.beadToPR["task-w6"] = prURL
		h.onAfterInt = func(string) error { return simCrash }

		j, err := submitJob(JobRequest{Verb: JobVerbMerge, Target: "task-w6", By: "coordinator", Class: -1}, "crash-merge-before", h.now)
		if err != nil {
			t.Fatal(err)
		}
		processPendingJobs(context.Background(), h.env())
		if h.mergeCalls != 0 {
			t.Fatalf("expected 0 merge calls before crash, got %d", h.mergeCalls)
		}
		h.onAfterInt = nil
		processPendingJobs(context.Background(), h.env())
		s, evs, _ := loadJob(j.Job)
		after := reconstructJob(s, evs, h.now)
		if after.State != JobStateDone || h.mergeCalls != 1 {
			t.Fatalf("expected retry-safe merge to complete once, state=%s calls=%d", after.State, h.mergeCalls)
		}
	})

	t.Run("pre-existing CLOSE job is unconditionally refused with 0 closes and 0 legacy mutations", func(t *testing.T) {
		h := newJobTestHarness(t, 2)
		h.beads["task-w7"] = Bead{ID: "task-w7", Status: StatusInProgress}

		j, err := submitJob(JobRequest{Verb: JobVerbClose, Target: "task-w7", Why: "verified", By: "coordinator", Class: -1}, "crash-parked-close", h.now)
		if err != nil {
			t.Fatal(err)
		}
		eventsBefore, err := os.ReadFile(filepath.Join(jobDir(j.Job), "events.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		processPendingJobs(context.Background(), h.env())
		eventsAfter, err := os.ReadFile(filepath.Join(jobDir(j.Job), "events.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(eventsBefore, eventsAfter) {
			t.Fatalf("pre-existing CLOSE job mutated legacy events.jsonl:\nbefore=%s\nafter=%s", eventsBefore, eventsAfter)
		}
		if h.closeCalls != 0 {
			t.Fatalf("expected 0 close calls on delegated CLOSE, got %d", h.closeCalls)
		}
	})

	t.Run("crash after outcome(ok) on non-CLOSE verb settles cleanly", func(t *testing.T) {
		h := newJobTestHarness(t, 4)
		h.beads["task-w8"] = Bead{ID: "task-w8", Status: StatusInProgress}
		j, err := submitJob(JobRequest{Verb: JobVerbHold, Target: "task-w8", Why: "hold", By: "TJ", Class: -1}, "crash-after-outcome", h.now)
		if err != nil {
			t.Fatal(err)
		}
		spec, _, _ := loadJob(j.Job)
		_ = appendJobEvent(spec, jobEvent{At: h.now, Kind: jobEventClaimed, Bead: "task-w8", Class: -1, Level: -1})
		_ = appendJobEvent(spec, jobEvent{At: h.now, Kind: jobEventIntent, Attempt: 1, Bead: "task-w8", Class: 3, Level: -1})
		_ = appendJobEvent(spec, jobEvent{At: h.now, Kind: jobEventOutcome, Attempt: 1, Bead: "task-w8", BeadStatus: StatusInProgress, Class: 3, Level: -1, Result: resultOK, Summary: "held task-w8"})

		processPendingJobs(context.Background(), h.env())
		s, evs, _ := loadJob(j.Job)
		after := reconstructJob(s, evs, h.now)
		if after.State != JobStateDone || h.closeCalls != 0 {
			t.Fatalf("expected done with 0 extra close calls, got state=%s calls=%d", after.State, h.closeCalls)
		}
	})
}

func TestJobAllGateVerbsAndListFiltering(t *testing.T) {
	h := newJobTestHarness(t, 4)
	h.beads["task-v"] = Bead{ID: "task-v", Status: StatusOpen}
	h.beads["task-other"] = Bead{ID: "task-other", Status: StatusInProgress}

	// STATUS (fleet)
	jsFleet, err := submitJob(JobRequest{Verb: JobVerbStatus, By: "coordinator", Class: -1}, "v-status-fleet", h.now)
	if err != nil {
		t.Fatal(err)
	}
	// HOLD task-v
	jHold, err := submitJob(JobRequest{Verb: JobVerbHold, Target: "task-v", Why: "wait on vendor", By: "coordinator", Class: -1}, "v-hold", h.now.Add(1*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	// DISPATCH task-v while held -> must be blocked
	jDispBlocked, err := submitJob(JobRequest{Verb: JobVerbDispatch, Target: "task-v", By: "coordinator", Class: -1}, "v-disp-held", h.now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	// RESUME task-v -> clears hold & resumes
	jResume, err := submitJob(JobRequest{Verb: JobVerbResume, Target: "task-v", By: "coordinator", Class: -1}, "v-resume", h.now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	// STOP task-v -> stops worker, keeps bead claimed
	jStop, err := submitJob(JobRequest{Verb: JobVerbStop, Target: "task-v", By: "coordinator", Class: -1}, "v-stop", h.now.Add(4*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	// CLOSE task-v
	jClose, err := submitJob(JobRequest{Verb: JobVerbClose, Target: "task-v", Why: "verified", By: "coordinator", Class: -1}, "v-close", h.now.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	// STATUS task-other
	jOther, err := submitJob(JobRequest{Verb: JobVerbStatus, Target: "task-other", By: "coordinator", Class: -1}, "v-status-other", h.now.Add(6*time.Second))
	if err != nil {
		t.Fatal(err)
	}

	processPendingJobs(context.Background(), h.env())

	checkState := func(id, want string) JobView {
		t.Helper()
		s, e, err := loadJob(id)
		if err != nil {
			t.Fatalf("loadJob %s: %v", id, err)
		}
		v := reconstructJob(s, e, h.now.Add(10*time.Second))
		if v.State != want {
			t.Fatalf("job %s (%s): got state %s (why=%q), want %s", short(id), v.Verb, v.State, v.Why, want)
		}
		return v
	}

	vf := checkState(jsFleet.Job, JobStateDone)
	if !strings.Contains(vf.Summary, "1 needs you") {
		t.Fatalf("unexpected fleet summary: %q", vf.Summary)
	}
	checkState(jHold.Job, JobStateDone)
	vb := checkState(jDispBlocked.Job, JobStateBlocked)
	if !strings.Contains(vb.Why, "on hold") {
		t.Fatalf("expected hold block reason, got %q", vb.Why)
	}
	checkState(jResume.Job, JobStateDone)
	checkState(jStop.Job, JobStateDone)
	// CLOSE is unconditionally disabled under D1 Option 2 and leaves legacy events immutable.
	vc := checkState(jClose.Job, JobStateQueued)
	if vc.BeadStatus == StatusClosed || h.closeCalls != 0 {
		t.Fatalf("delegated CLOSE must never execute or close bead: status=%q calls=%d", vc.BeadStatus, h.closeCalls)
	}
	checkState(jOther.Job, JobStateDone)

	// Verify list ordering (newest first), --bead filter, --state filter, --limit, and --json.
	raw, err := h.runCLI("list", "--bead", "task-v", "--json")
	if err != nil {
		t.Fatalf("list --json failed: %v", err)
	}
	var listed []JobView
	if err := json.Unmarshal([]byte(raw), &listed); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(listed) != 5 {
		t.Fatalf("expected 5 jobs for task-v, got %d", len(listed))
	}
	if listed[0].Job != jClose.Job || listed[len(listed)-1].Job != jHold.Job {
		t.Fatalf("expected newest-first order (close first, hold last), got first=%s last=%s", listed[0].Verb, listed[len(listed)-1].Verb)
	}

	rawBlocked, err := h.runCLI("list", "--state", "blocked", "--limit", "1", "--json")
	if err != nil {
		t.Fatalf("list --state blocked failed: %v", err)
	}
	var blocked []JobView
	if err := json.Unmarshal([]byte(rawBlocked), &blocked); err != nil {
		t.Fatal(err)
	}
	if len(blocked) != 1 || blocked[0].Job != jDispBlocked.Job {
		t.Fatalf("unexpected filtered blocked list: %+v", blocked)
	}
}

func TestJobCLIEndToEndNoDaemonOrConfig(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir())

	// Capture stdout from main.go run() with no config.toml and no running daemon.
	capture := func(args ...string) (string, error) {
		orig := os.Stdout
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout = w
		runErr := run(args)
		_ = w.Close()
		os.Stdout = orig
		b, _ := io.ReadAll(r)
		_ = r.Close()
		return string(b), runErr
	}

	out, err := capture("job", "submit", "--key", "cli-no-daemon-1", "--", "STATUS", "task-cli")
	if err != nil {
		t.Fatalf("run job submit failed: %v", err)
	}
	if !strings.Contains(out, "job=") || !strings.Contains(out, "state=queued") {
		t.Fatalf("unexpected submit stdout: %q", out)
	}
	id := strings.TrimPrefix(strings.Fields(strings.TrimSpace(out))[0], "job=")

	stOut, err := capture("job", "status", id[:6])
	if err != nil {
		t.Fatalf("run job status failed: %v", err)
	}
	if !strings.Contains(stOut, "state=queued") || !strings.Contains(stOut, "bead=task-cli") {
		t.Fatalf("unexpected status stdout:\n%s", stOut)
	}

	listOut, err := capture("job", "list")
	if err != nil {
		t.Fatalf("run job list failed: %v", err)
	}
	if !strings.Contains(listOut, id[:12]) || !strings.Contains(listOut, "cli-no-daemon-1") {
		t.Fatalf("unexpected list stdout:\n%s", listOut)
	}
}

func newV2AuthCTestEngine(t *testing.T, baseNow time.Time, seed ...func(*waitauthority.StateSnapshot)) (*waitauthority.Engine, *waitauthority.MemoryStore, *waitauthority.FixedClock, *waitconsumer.Consumer, waitauthority.IngressContext) {
	t.Helper()
	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID:   "inst-auth-0000000000000001",
		HistoryLineage:   "inst-auth-0000000000000001",
		Epoch:            1,
		FenceTerm:        1,
		Mode:             waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:       waitauthority.ProtocolVersion,
		Barrier:          waitauthority.BarrierActive,
		ContinuityProved: true,
	})
	specs, critDig := waitconsumer.CanonicalCriterionSpecs([]string{"tests pass", "lint clean"})
	snap.Beads["work-0142"] = &waitauthority.BeadRecord{
		BeadID:            "work-0142",
		Kind:              waitauthority.BeadKindTask,
		Incarnation:       1,
		Status:            waitauthority.BeadStatusInProgress,
		CriteriaRev:       1,
		CriteriaDigest:    critDig,
		RequestedCriteria: specs,
		DeliverableDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("deliverable-v1")),
	}
	for _, fn := range seed {
		if fn != nil {
			fn(snap)
		}
	}
	store := waitauthority.NewMemoryStore(snap)
	witness, err := waitauthority.NewInMemoryWitness(snap)
	if err != nil {
		t.Fatalf("NewInMemoryWitness: %v", err)
	}
	clock := waitauthority.NewFixedClock(baseNow)
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, store, witness, clock)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	ingress := waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "coordinator",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: true,
		HasRichReadGrant:           true,
	}
	return eng, store, clock, waitconsumer.NewConsumer(eng, 1, clock), ingress
}

func TestV2AuthC_D1DelegatedCloseRefusalAnd5FrozenLegacyHistories(t *testing.T) {
	base := time.Date(2026, 12, 6, 2, 22, 0, 0, time.UTC)
	eng, _, _, consumer, ingress := newV2AuthCTestEngine(t, base)

	// 1. CLI `job submit --verb CLOSE` and positional `CLOSE` unconditionally
	// return 503 / exit 15 unsupported_authority (G4a), creating 0 job records.
	t.Run("job submit CLOSE unconditionally refused 503 with 0 records", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			args   []string
			asJSON bool
		}{
			{"flag_verb_close_json", []string{"--verb", "CLOSE", "--why", "done", "--key", "close-flag-json", "--json", "work-0142"}, true},
			{"flag_verb_close_sep_json", []string{"--verb", "CLOSE", "--why", "done", "--json", "--", "work-0142"}, true},
			{"positional_close_json", []string{"--why", "done", "--json", "--", "CLOSE", "work-0142"}, true},
			{"flag_verb_close_text", []string{"--verb", "CLOSE", "--why", "done", "--key", "close-flag-text", "work-0142"}, false},
			{"positional_close_text", []string{"--why", "done", "--", "CLOSE", "work-0142"}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stateDir := t.TempDir()
				t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
				var out bytes.Buffer
				err := jobSubmitCmd(tc.args, func() time.Time { return base }, &out)
				assertJobSubmitCloseRefusal(t, stateDir, tc.asJSON, err, out.Bytes())
			})
		}
	})

	// 2. All 5 frozen digest-valid legacy histories (G4b-1..G4b-4) using strict
	// claimed/target_hash/answer_choice stay 100% byte-for-byte immutable across
	// v2 refusal AND external close; parser is NOT loosened (literal running fails).
	t.Run("all 5 frozen legacy histories immutable and parser strict", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)

		histories := []struct {
			name      string
			id        string
			jobJSON   string
			eventsL   string
			wantState string
		}{
			{
				name:      "G4b-1_unanswered_parked",
				id:        "2baf65f1150fa4c1c8e05d9dd29438dcdfd1083d146fe509c9208eceaf1c37df",
				wantState: JobStateParked,
				jobJSON: `{
  "version": 1,
  "id": "2baf65f1150fa4c1c8e05d9dd29438dcdfd1083d146fe509c9208eceaf1c37df",
  "key": "v9-legacy-close-unanswered-parked",
  "request": {
    "verb": "CLOSE",
    "target": "work-0142",
    "why": "legacy close fixture",
    "class": 3,
    "by": "coordinator"
  },
  "created_at": "2026-12-06T02:19:00Z"
}
`,
				eventsL: "{\"at\":\"2026-12-06T02:19:00Z\",\"kind\":\"queued\",\"bead\":\"work-0142\",\"class\":-1,\"level\":-1,\"effective_by\":\"coordinator\"}\n" +
					"{\"at\":\"2026-12-06T02:19:05Z\",\"kind\":\"claimed\",\"bead\":\"work-0142\",\"class\":-1,\"level\":-1,\"effective_by\":\"coordinator\"}\n" +
					"{\"at\":\"2026-12-06T02:19:10Z\",\"kind\":\"parked\",\"bead\":\"work-0142\",\"bead_status\":\"needs_me\",\"class\":3,\"level\":2,\"target_kind\":\"needs_me\",\"target_hash\":\"a1b2c3d4\",\"why\":\"class 3 exceeds level 2\"}\n",
			},
			{
				name:      "G4b-2a_answered_nonterminal",
				id:        "0d5e76b05e501f7c16cc1a7fd5ea1dcd27a4ca7375bac24537fddb8c6e4fa19b",
				wantState: JobStateRunning,
				jobJSON: `{
  "version": 1,
  "id": "0d5e76b05e501f7c16cc1a7fd5ea1dcd27a4ca7375bac24537fddb8c6e4fa19b",
  "key": "v9-legacy-close-answered-nonterminal",
  "request": {
    "verb": "CLOSE",
    "target": "work-0142",
    "why": "legacy close fixture",
    "class": 3,
    "by": "coordinator"
  },
  "created_at": "2026-12-06T02:19:00Z"
}
`,
				eventsL: "{\"at\":\"2026-12-06T02:19:00Z\",\"kind\":\"queued\",\"bead\":\"work-0142\",\"class\":-1,\"level\":-1,\"effective_by\":\"coordinator\"}\n" +
					"{\"at\":\"2026-12-06T02:19:05Z\",\"kind\":\"claimed\",\"bead\":\"work-0142\",\"class\":-1,\"level\":-1,\"effective_by\":\"coordinator\"}\n" +
					"{\"at\":\"2026-12-06T02:19:10Z\",\"kind\":\"parked\",\"bead\":\"work-0142\",\"bead_status\":\"needs_me\",\"class\":3,\"level\":2,\"target_kind\":\"needs_me\",\"target_hash\":\"a1b2c3d4\",\"why\":\"class 3 exceeds level 2\"}\n" +
					"{\"at\":\"2026-12-06T02:20:00Z\",\"kind\":\"answer_applied\",\"bead\":\"work-0142\",\"bead_status\":\"in_progress\",\"class\":3,\"level\":2,\"target_kind\":\"needs_me\",\"target_hash\":\"a1b2c3d4\",\"effective_by\":\"operator\",\"by\":\"operator\",\"answer_choice\":1}\n",
			},
			{
				name:      "G4b-2b_answered_blocked",
				id:        "69b852cc62e35603367da24b773e81ea3b5081950aef4a76c0626095f8a534ca",
				wantState: JobStateBlocked,
				jobJSON: `{
  "version": 1,
  "id": "69b852cc62e35603367da24b773e81ea3b5081950aef4a76c0626095f8a534ca",
  "key": "v9-legacy-close-answered-blocked",
  "request": {
    "verb": "CLOSE",
    "target": "work-0142",
    "why": "legacy close fixture",
    "class": 3,
    "by": "coordinator"
  },
  "created_at": "2026-12-06T02:19:00Z"
}
`,
				eventsL: "{\"at\":\"2026-12-06T02:19:00Z\",\"kind\":\"queued\",\"bead\":\"work-0142\",\"class\":-1,\"level\":-1,\"effective_by\":\"coordinator\"}\n" +
					"{\"at\":\"2026-12-06T02:19:05Z\",\"kind\":\"claimed\",\"bead\":\"work-0142\",\"class\":-1,\"level\":-1,\"effective_by\":\"coordinator\"}\n" +
					"{\"at\":\"2026-12-06T02:19:10Z\",\"kind\":\"parked\",\"bead\":\"work-0142\",\"bead_status\":\"needs_me\",\"class\":3,\"level\":2,\"target_kind\":\"needs_me\",\"target_hash\":\"a1b2c3d4\",\"why\":\"class 3 exceeds level 2\"}\n" +
					"{\"at\":\"2026-12-06T02:20:00Z\",\"kind\":\"answer_applied\",\"bead\":\"work-0142\",\"bead_status\":\"in_progress\",\"class\":3,\"level\":2,\"target_kind\":\"needs_me\",\"target_hash\":\"a1b2c3d4\",\"effective_by\":\"operator\",\"by\":\"operator\",\"answer_choice\":2}\n" +
					"{\"at\":\"2026-12-06T02:20:30Z\",\"kind\":\"blocked\",\"bead\":\"work-0142\",\"bead_status\":\"open\",\"class\":3,\"level\":2,\"why\":\"declined by operator\"}\n",
			},
			{
				name:      "G4b-3_never_parked_canceled",
				id:        "7f4002ac29ca5bf859426d0fc388f2bc9f692704b185f07a69a3e64f27a95a7f",
				wantState: JobStateBlocked,
				jobJSON: `{
  "version": 1,
  "id": "7f4002ac29ca5bf859426d0fc388f2bc9f692704b185f07a69a3e64f27a95a7f",
  "key": "v9-legacy-close-never-parked-canceled",
  "request": {
    "verb": "CLOSE",
    "target": "work-0142",
    "why": "legacy close fixture",
    "class": 3,
    "by": "coordinator"
  },
  "created_at": "2026-12-06T02:19:00Z"
}
`,
				eventsL: "{\"at\":\"2026-12-06T02:19:00Z\",\"kind\":\"queued\",\"bead\":\"work-0142\",\"class\":-1,\"level\":-1,\"effective_by\":\"coordinator\"}\n" +
					"{\"at\":\"2026-12-06T02:19:20Z\",\"kind\":\"canceled\",\"bead\":\"work-0142\",\"class\":-1,\"level\":-1,\"why\":\"canceled prior to execution\"}\n",
			},
			{
				name:      "G4b-4_never_parked_queued",
				id:        "09610ee381fd900822b35a305a2cf41b7e0b11c57d3e17d418ca566022657c42",
				wantState: JobStateQueued,
				jobJSON: `{
  "version": 1,
  "id": "09610ee381fd900822b35a305a2cf41b7e0b11c57d3e17d418ca566022657c42",
  "key": "v9-legacy-close-never-parked-queued",
  "request": {
    "verb": "CLOSE",
    "target": "work-0142",
    "why": "legacy close fixture",
    "class": 3,
    "by": "coordinator"
  },
  "created_at": "2026-12-06T02:19:00Z"
}
`,
				eventsL: "{\"at\":\"2026-12-06T02:19:00Z\",\"kind\":\"queued\",\"bead\":\"work-0142\",\"class\":-1,\"level\":-1,\"effective_by\":\"coordinator\"}\n",
			},
		}

		// Write all 5 frozen histories.
		for _, hx := range histories {
			dir := jobDir(hx.id)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "job.json"), []byte(hx.jobJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(hx.eventsL), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		runOpts := WorkRunOptions{
			StateDir: stateDir,
			Now:      base,
			InboxURL: "http://control-host.example.ts.net:8642/inbox",
		}

		// Snapshot GetRunCanonical projections before stepping.
		beforeProj := make(map[string][]byte, len(histories))
		for _, hx := range histories {
			envRun, err := GetRunCanonical("run-v-"+hx.id, runOpts)
			if err != nil {
				t.Fatalf("%s GetRunCanonical before: %v", hx.name, err)
			}
			if envRun.State != hx.wantState {
				t.Fatalf("%s state=%q want %q", hx.name, envRun.State, hx.wantState)
			}
			raw, _ := json.Marshal(envRun)
			beforeProj[hx.id] = raw
		}

		// Step ALL 5 histories under BOTH open bead (with operator answer note)
		// AND externally closed bead (verifying deleted "is already closed" no-op!).
		for _, extStatus := range []string{StatusOpen, StatusClosed} {
			var refusals []waitconsumer.WitnessedRefusalEvent
			closeCalls := 0
			env := JobEnv{
				Cfg: defaultConfig(),
				Show: func(id string) (Bead, error) {
					return Bead{
						ID:     id,
						Status: extStatus,
						Notes:  "NEEDS_ME ANSWERED: 1 Approve [a1b2c3d4] by TJ via tap",
					}, nil
				},
				Close: func(Bead, string, string) (string, error) {
					closeCalls++
					return "forged close", nil
				},
				Now:      func() time.Time { return base },
				Consumer: consumer,
				Ingress:  ingress,
				Refusals: &refusals,
			}

			for _, hx := range histories {
				_, err := stepJob(context.Background(), env, hx.id)
				var perr *waitauthority.ProtocolError
				if extStatus == StatusClosed {
					if !errors.As(err, &perr) || perr.Code != waitauthority.CodeInvalidTransition || perr.HTTPStatus() != http.StatusConflict ||
						perr.Details["reason"] != "already_closed_by_other_attempt" || perr.Details["effects_disposition"] != "disabled" {
						t.Fatalf("%s (bead=closed) expected 409 invalid_transition already_closed_by_other_attempt, got %v", hx.name, err)
					}
				} else {
					if !errors.As(err, &perr) || perr.Code != waitauthority.CodeUnsupportedAuthority || perr.HTTPStatus() != http.StatusServiceUnavailable {
						t.Fatalf("%s (bead=%s) expected 503 unsupported_authority, got %v", hx.name, extStatus, err)
					}
				}
				// Verify probeJobEffect also NEVER synthesizes happened=true even when bead is externally closed!
				spec, evs, _ := loadJob(hx.id)
				view := reconstructJob(spec, evs, base)
				happened, known, retrySafe, _, _, _, _ := probeJobEffect(context.Background(), env, spec, view)
				if happened || known || retrySafe {
					t.Fatalf("%s probeJobEffect(bead=%s) must never synthesize success: happened=%v known=%v retrySafe=%v", hx.name, extStatus, happened, known, retrySafe)
				}

				// Byte-for-byte legacy immutability check!
				gotJob, _ := os.ReadFile(filepath.Join(jobDir(hx.id), "job.json"))
				gotEvs, _ := os.ReadFile(filepath.Join(jobDir(hx.id), "events.jsonl"))
				if string(gotJob) != hx.jobJSON || string(gotEvs) != hx.eventsL {
					t.Fatalf("%s mutated legacy files under bead=%s!", hx.name, extStatus)
				}
				afterRun, err := GetRunCanonical("run-v-"+hx.id, runOpts)
				if err != nil {
					t.Fatalf("%s GetRunCanonical after: %v", hx.name, err)
				}
				afterRaw, _ := json.Marshal(afterRun)
				if !bytes.Equal(beforeProj[hx.id], afterRaw) {
					t.Fatalf("%s GetRunCanonical projection mutated!\nbefore=%s\nafter=%s", hx.name, beforeProj[hx.id], afterRaw)
				}
			}
			if closeCalls != 0 {
				t.Fatalf("expected 0 close calls across all 5 histories (bead=%s), got %d", extStatus, closeCalls)
			}
			if len(refusals) != len(histories) {
				t.Fatalf("expected %d witnessed refusal events, got %d", len(histories), len(refusals))
			}
			for _, ref := range refusals {
				if ref.EffectsDisposition != "disabled" || ref.CloseAdmissions != 0 || ref.ExemptAdmissions != 0 || ref.NewReceiptsMinted != 0 || ref.Evaluator != nil {
					t.Fatalf("unexpected refusal event: %+v", ref)
				}
			}
		}

		// Verify strict legacy parser is NOT loosened: literal "running" event kind MUST fail!
		badDir := t.TempDir()
		t.Setenv("QUARTERMASTER_STATE_DIR", badDir)
		badID := histories[0].id
		if err := os.MkdirAll(jobDir(badID), 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(jobDir(badID), "job.json"), []byte(histories[0].jobJSON), 0o600)
		_ = os.WriteFile(filepath.Join(jobDir(badID), "events.jsonl"), []byte("{\"at\":\"2026-12-06T02:19:05Z\",\"kind\":\"running\",\"bead\":\"work-0142\"}\n"), 0o600)
		if _, err := GetRunCanonical("run-v-"+badID, WorkRunOptions{StateDir: badDir, Now: base}); err == nil {
			t.Fatal("strict legacy parser must reject literal 'running' event kind")
		}
		_ = eng
	})
}

func TestV2AuthC_JobH1MergeFencingInDoubtAndH3Cancel(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	headH := "3d281b0b378cf6013303f6ffa64f32467adac775"
	headH2 := "9999999999999999999999999999999999999999"
	prURL := "https://github.com/example/service-api/pull/88"

	setupAuthMerge := func(t *testing.T) (*waitauthority.Engine, *waitauthority.FixedClock, *waitconsumer.Consumer, waitauthority.IngressContext, *PlanAuthorityBinding) {
		t.Helper()
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		eng, _, clock, consumer, ingress := newV2AuthCTestEngine(t, base)
		adm, perr := eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{
			FenceTerm: 1, Ingress: ingress, IdempotencyKey: "job-merge-88",
			RunKind: "verb", Verb: "MERGE", BeadID: "work-0142", HeadSHA: headH,
		})
		if perr != nil {
			t.Fatalf("SubmitRun: %v", perr)
		}
		ttl := int64(3600)
		dec, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
			FenceTerm: 1, Ingress: ingress, DecisionID: "dec-3e4f5a6b7c8d", Rev: 1,
			BeadID: "work-0142", TargetRef: adm.Admission.RunID, TargetAttempt: 1,
			OwnedByTargetID: adm.Admission.RunID, UseTTLSeconds: &ttl, Class: 4,
			OwnerActor: "coordinator", RecipientID: "worker:work-0142",
		})
		if perr != nil {
			t.Fatalf("PublishDecision: %v", perr)
		}
		rcpt, perr := eng.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
			FenceTerm: 1, Ingress: ingress, AgentName: "coordinator",
			DecisionID: dec.DecisionID, Rev: dec.Rev, OptionID: "1", StatedClass: 4, AutonomyLevel: 5,
		})
		if perr != nil {
			t.Fatalf("CommitAgentChoice: %v", perr)
		}
		binding := &PlanAuthorityBinding{
			BeadIncarnation: 1,
			ChildInstanceID: "job-child-1",
			DecisionID:      dec.DecisionID,
			DecisionRev:     1,
			ReceiptID:       rcpt.ReceiptID,
			TargetID:        adm.Admission.RunID,
			Attempt:         1,
			SlotID:          "slot-1",
			UseUntil:        rcpt.UseUntil.UTC(),
			IntentKey:       "job-merge-intent-1",
		}
		return eng, clock, consumer, ingress, binding
	}

	// H1/S1: 10:56 admitted vs separate unused-slot 11:00 equality refused.
	t.Run("H1/S1 10:56 admitted and separate 11:00 equality refused", func(t *testing.T) {
		_, clockA, consumerA, ingressA, bindingA := setupAuthMerge(t)
		sinkA := waitconsumer.NewInMemoryConditionalSink(1, headH, clockA)
		clockA.Set(base.Add(56 * time.Minute))
		jA, err := submitJobAuthoritative(ctx, JobEnv{Consumer: consumerA, Ingress: ingressA}, JobRequest{Verb: JobVerbMerge, Target: "work-0142", By: "coordinator", Class: 4}, "m-a", base.Add(56*time.Minute))
		if err != nil {
			t.Fatalf("submitJobAuthoritative A: %v", err)
		}
		envA := JobEnv{
			Cfg: defaultConfig(), Show: func(string) (Bead, error) { return Bead{ID: "work-0142", Status: StatusInProgress}, nil },
			Now: func() time.Time { t0, _ := clockA.Now(); return t0 }, Consumer: consumerA, Ingress: ingressA,
			MergeSink: sinkA, AuthBinding: bindingA, BoundRepo: "example/service-api", BoundPRNumber: 88, BoundBaseRef: "main", BoundMethod: "squash", BoundHeadSHA: headH,
		}
		if v, err := stepJob(ctx, envA, jA.Job); err != nil || v.State != JobStateDone || sinkA.SendCount() != 1 {
			t.Fatalf("History A (10:56) failed: v=%+v err=%v sends=%d", v, err, sinkA.SendCount())
		}

		// Separate unused-slot History B at exact 11:00 equality -> 410 decision_expired, 0 sends.
		_, clockB, consumerB, ingressB, bindingB := setupAuthMerge(t)
		sinkB := waitconsumer.NewInMemoryConditionalSink(1, headH, clockB)
		clockB.Set(base.Add(60 * time.Minute))
		jB, err := submitJobAuthoritative(ctx, JobEnv{Consumer: consumerB, Ingress: ingressB}, JobRequest{Verb: JobVerbMerge, Target: "work-0142", By: "coordinator", Class: 4}, "m-b", base.Add(60*time.Minute))
		if err != nil {
			t.Fatalf("submitJobAuthoritative B: %v", err)
		}
		envB := JobEnv{
			Cfg: defaultConfig(), Show: func(string) (Bead, error) { return Bead{ID: "work-0142", Status: StatusInProgress}, nil },
			Now: func() time.Time { t0, _ := clockB.Now(); return t0 }, Consumer: consumerB, Ingress: ingressB,
			MergeSink: sinkB, AuthBinding: bindingB, BoundRepo: "example/service-api", BoundPRNumber: 88, BoundBaseRef: "main", BoundMethod: "squash", BoundHeadSHA: headH,
		}
		_, err = stepJob(ctx, envB, jB.Job)
		var perr *waitauthority.ProtocolError
		if !errors.As(err, &perr) || perr.Code != waitauthority.CodeDecisionExpired || sinkB.SendCount() != 0 {
			t.Fatalf("History B (11:00) expected 410 decision_expired with 0 sends, got err=%v sends=%d", err, sinkB.SendCount())
		}
	})

	// H1/S2: Unfenceable sink -> 503 disabled 0 sends; H->H2->H drift -> 0 sends.
	t.Run("H1/S2 unfenceable sink disabled and head drift H->H2->H blocked", func(t *testing.T) {
		eng, clock, consumer, ingress, binding := setupAuthMerge(t)
		unfence := &waitconsumer.UnfenceableSink{}
		clock.Set(base.Add(5 * time.Minute))
		jU, err := submitJob(JobRequest{Verb: JobVerbMerge, Target: prURL, By: "coordinator", Class: 4}, "m-unfence", base.Add(5*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		envU := JobEnv{
			Cfg: defaultConfig(), Show: func(string) (Bead, error) { return Bead{ID: "work-0142", Status: StatusInProgress}, nil },
			Now: func() time.Time { t0, _ := clock.Now(); return t0 }, Consumer: consumer, Ingress: ingress,
			MergeSink: unfence, AuthBinding: binding, BoundRepo: "example/service-api", BoundPRNumber: 88, BoundBaseRef: "main", BoundMethod: "squash", BoundHeadSHA: headH,
		}
		envU.AuthBinding.BeadIncarnation = 1
		// Use bead target so BeadID resolves cleanly.
		jU2, _ := submitJob(JobRequest{Verb: JobVerbMerge, Target: "work-0142", By: "coordinator", Class: 4}, "m-unfence-2", base.Add(5*time.Minute))
		_, err = stepJob(ctx, envU, jU2.Job)
		var perr *waitauthority.ProtocolError
		if !errors.As(err, &perr) || perr.Code != waitauthority.CodeUnsupportedAuthority || unfence.SendCount() != 0 {
			t.Fatalf("unfenceable sink expected 503 with 0 sends, got err=%v sends=%d", err, unfence.SendCount())
		}

		// Head drift H -> H2 -> H permanently invalidates target.
		if _, derr := eng.ObserveTargetHead(ctx, 1, ingress, binding.TargetID, headH2); derr != nil {
			t.Fatal(derr)
		}
		if _, derr := eng.ObserveTargetHead(ctx, 1, ingress, binding.TargetID, headH); derr != nil {
			t.Fatal(derr)
		}
		sink := waitconsumer.NewInMemoryConditionalSink(1, headH, clock)
		envU.MergeSink = sink
		envU.AuthBinding.ChildInstanceID = "job-child-drift"
		jDrift, _ := submitJob(JobRequest{Verb: JobVerbMerge, Target: "work-0142", By: "coordinator", Class: 4}, "m-drift", base.Add(6*time.Minute))
		_, err = stepJob(ctx, envU, jDrift.Job)
		if err == nil || sink.SendCount() != 0 {
			t.Fatalf("H->H2->H drift expected refusal with 0 sends, got err=%v sends=%d", err, sink.SendCount())
		}
		_ = jU
	})

	// H1/S3: Lost reply enters IN_DOUBT; correlated probe proves applied -> done with 0 resends.
	t.Run("H1/S3 IN_DOUBT correlated probe recovery", func(t *testing.T) {
		_, clock, consumer, ingress, binding := setupAuthMerge(t)
		sink := waitconsumer.NewInMemoryConditionalSink(1, headH, clock)
		sink.LoseNextReply = true
		sink.LoseReplyApplied = true
		clock.Set(base.Add(5 * time.Minute))

		j, _ := submitJob(JobRequest{Verb: JobVerbMerge, Target: "work-0142", By: "coordinator", Class: 4}, "m-indoubt", base.Add(5*time.Minute))
		env := JobEnv{
			Cfg: defaultConfig(), Show: func(string) (Bead, error) { return Bead{ID: "work-0142", Status: StatusInProgress}, nil },
			Now: func() time.Time { t0, _ := clock.Now(); return t0 }, Consumer: consumer, Ingress: ingress,
			MergeSink: sink, AuthBinding: binding, BoundRepo: "example/service-api", BoundPRNumber: 88, BoundBaseRef: "main", BoundMethod: "squash", BoundHeadSHA: headH,
		}
		_, err := stepJob(ctx, env, j.Job)
		var perr *waitauthority.ProtocolError
		if !errors.As(err, &perr) || perr.Code != waitauthority.CodeEffectIndeterminate || sink.SendCount() != 1 {
			t.Fatalf("expected 409 effect_indeterminate with 1 send, got err=%v sends=%d", err, sink.SendCount())
		}
		// Reconcile directly via Consumer.RecoverInDoubt -> succeeded with 0 resends.
		recOut, recErr := consumer.RecoverInDoubt(ctx, waitconsumer.RecoverRequest{
			Ingress: ingress,
			Manifest: waitconsumer.EffectManifest{
				BeadID: "work-0142", BeadIncarnation: 1, TargetID: binding.TargetID,
				Verb: JobVerbMerge, Kind: "github.pr.merge", Target: prURL,
				Repo: "example/service-api", PRNumber: 88, HeadSHA: headH, BaseRef: "main", MergeMethod: "squash",
				SlotID: binding.SlotID, ChildInstanceID: binding.ChildInstanceID, DecisionID: binding.DecisionID,
				DecisionRev: 1, ReceiptID: binding.ReceiptID, Attempt: 1, UseUntil: binding.UseUntil, IntentKey: binding.IntentKey,
			},
			ObservedHead: headH, RetryAllowed: true, MaxRetries: 1,
		}, sink)
		if recErr != nil || recOut.State != waitauthority.EffectSucceeded || sink.SendCount() != 1 || sink.ProbeCount() != 1 {
			t.Fatalf("RecoverInDoubt unexpected: out=%+v err=%v sends=%d probes=%d", recOut, recErr, sink.SendCount(), sink.ProbeCount())
		}
	})

	// H3: cancelJob via ApplyWait preserves R and RUN A / RUN B and refuses Layer-2 default-operator claim.
	t.Run("H3 cancelJob preserves R and RUN A / RUN B", func(t *testing.T) {
		eng, clock, consumer, ingress, binding := setupAuthMerge(t)
		_, _ = eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: ingress, ObligationID: "obl-223344556677",
			BeadID: "work-0142", Issuer: "coordinator", TargetRef: "work-0142",
			CommandDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("run-a")),
		})
		j, _ := submitJob(JobRequest{Verb: JobVerbMerge, Target: "work-0142", By: "coordinator", Class: 4}, "m-cancel", base.Add(2*time.Minute))
		env := JobEnv{
			Cfg: defaultConfig(), Show: func(string) (Bead, error) { return Bead{ID: "work-0142", Status: StatusNeedsMe}, nil },
			Now: func() time.Time { t0, _ := clock.Now(); return t0 }, Consumer: consumer, Ingress: ingress,
			AuthBinding: binding, CancelKey: "job-cnl-1", CancelExpectedStamp: "cancel_gen:1",
		}
		if _, err := cancelJob(env, j.Job, "operator stopped", "operator"); err != nil {
			t.Fatalf("cancelJob failed: %v", err)
		}
		_, _ = eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: ingress, ObligationID: "obl-334455667788",
			BeadID: "work-0142", Issuer: "coordinator", TargetRef: "work-0142",
			CommandDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("run-b")),
		})
		if got := consumer.PendingObligationsForBead("work-0142"); !slices.Equal(got, []string{"obl-223344556677", "obl-334455667788"}) {
			t.Fatalf("RUN A / RUN B did not survive cancel: %v", got)
		}
		if _, ok := eng.Store().Snapshot().Receipts[binding.ReceiptID]; !ok {
			t.Fatal("receipt R must remain intact after cancelJob")
		}
	})

	// H1/S2 & H1/S3: ViewPR error fails closed on both execMergeJobAuthoritative and
	// reconcilePendingJob (never falls back to stale BoundHeadSHA), and reconcilePendingJob
	// recovers IN_DOUBT JobVerbDispatch via DispatchSink.
	t.Run("ViewPR errors fail closed and reconcilePendingJob handles live ViewPR and DispatchSink", func(t *testing.T) {
		_, clock, consumer, ingress, binding := setupAuthMerge(t)
		sink := waitconsumer.NewInMemoryConditionalSink(1, headH, clock)
		clock.Set(base.Add(5 * time.Minute))

		// 1. execMergeJobAuthoritative fails closed 503 when ViewPR errors (0 sends).
		jErr, _ := submitJob(JobRequest{Verb: JobVerbMerge, Target: "work-0142", By: "coordinator", Class: 4}, "m-viewpr-err", base.Add(5*time.Minute))
		envErr := JobEnv{
			Cfg: defaultConfig(), Show: func(string) (Bead, error) { return Bead{ID: "work-0142", Status: StatusInProgress}, nil },
			ViewPR: func(context.Context, string) (PR, error) { return PR{}, errors.New("github 502") },
			Now:    func() time.Time { t0, _ := clock.Now(); return t0 }, Consumer: consumer, Ingress: ingress,
			MergeSink: sink, AuthBinding: binding, BoundRepo: "example/service-api", BoundPRNumber: 88, BoundBaseRef: "main", BoundMethod: "squash", BoundHeadSHA: headH,
		}
		_, err := stepJob(ctx, envErr, jErr.Job)
		var perr *waitauthority.ProtocolError
		if !errors.As(err, &perr) || perr.Code != waitauthority.CodeUnavailable || perr.Details["reason"] != "head_observation_unavailable" || sink.SendCount() != 0 {
			t.Fatalf("ViewPR error must fail closed 503 with 0 sends, got err=%v sends=%d", err, sink.SendCount())
		}

		// 2. reconcilePendingJob calls ViewPR: fails closed 409 effect_indeterminate on ViewPR error,
		// and detects head drift when ViewPR returns H2 (0 resends).
		sink2 := waitconsumer.NewInMemoryConditionalSink(1, headH, clock)
		sink2.LoseNextReply = true
		sink2.LoseReplyApplied = false
		sink2.DelayedSendsExcluded = true
		jRec, _ := submitJob(JobRequest{Verb: JobVerbMerge, Target: "work-0142", By: "coordinator", Class: 4}, "m-rec-viewpr", base.Add(6*time.Minute))
		envRec := envErr
		envRec.MergeSink = sink2
		envRec.ViewPR = func(context.Context, string) (PR, error) { return PR{HeadSHA: headH}, nil }
		// Admit & lose reply directly so job has a pending intent event and slot is IN_DOUBT.
		spec, _, _ := loadJob(jRec.Job)
		_ = appendJobEvent(spec, jobEvent{At: base.Add(6 * time.Minute), Kind: jobEventIntent, Attempt: 1, Bead: "work-0142", PR: prURL, Head: headH, Class: 4, Level: -1})
		if _, aerr := consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: ingress, ObservedHeadSHA: headH,
			Manifest: waitconsumer.EffectManifest{
				BeadID: "work-0142", BeadIncarnation: 1, TargetID: binding.TargetID,
				Verb: JobVerbMerge, Kind: "github.pr.merge", Target: prURL,
				Repo: "example/service-api", PRNumber: 88, HeadSHA: headH, BaseRef: "main", MergeMethod: "squash",
				SlotID: binding.SlotID, ChildInstanceID: binding.ChildInstanceID, DecisionID: binding.DecisionID,
				DecisionRev: 1, ReceiptID: binding.ReceiptID, Attempt: 1, UseUntil: binding.UseUntil, IntentKey: binding.IntentKey,
			},
		}, sink2); aerr == nil || aerr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("expected IN_DOUBT setup, got %v", aerr)
		}
		// ViewPR failure during reconcilePendingJob -> 409 effect_indeterminate, 0 resends.
		viewCalls := 0
		envRec.ViewPR = func(context.Context, string) (PR, error) {
			viewCalls++
			return PR{}, errors.New("github timeout")
		}
		vRec := reconstructJob(spec, mustReadJobEvents(spec.ID), base.Add(6*time.Minute))
		_, rerr := reconcilePendingJob(ctx, envRec, spec, vRec, func(ev jobEvent) error { return appendJobEvent(spec, ev) })
		if !errors.As(rerr, &perr) || perr.Code != waitauthority.CodeEffectIndeterminate || perr.Details["reason"] != "head_observation_unavailable" || viewCalls != 1 || sink2.SendCount() != 1 {
			t.Fatalf("reconcilePendingJob ViewPR failure expected 409 effect_indeterminate with 0 resends, got err=%v calls=%d sends=%d", rerr, viewCalls, sink2.SendCount())
		}
		// ViewPR returns drifted head H2 -> permanently taints target, 0 resends.
		envRec.ViewPR = func(context.Context, string) (PR, error) {
			viewCalls++
			return PR{HeadSHA: headH2}, nil
		}
		_, rerrDrift := reconcilePendingJob(ctx, envRec, spec, vRec, func(ev jobEvent) error { return appendJobEvent(spec, ev) })
		if !errors.As(rerrDrift, &perr) || perr.Code != waitauthority.CodeEffectIndeterminate || sink2.SendCount() != 1 {
			t.Fatalf("reconcilePendingJob drifted head expected 409 effect_indeterminate with 0 resends, got err=%v sends=%d", rerrDrift, sink2.SendCount())
		}

		// 3. reconcilePendingJob handles IN_DOUBT JobVerbDispatch via DispatchSink (0 resends when applied).
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		engD, _, clockD, consumerD, ingressD := newV2AuthCTestEngine(t, base)
		admD, perrD := engD.SubmitRun(ctx, waitauthority.SubmitRunRequest{
			FenceTerm: 1, Ingress: ingressD, IdempotencyKey: "job-disp-1",
			RunKind: "verb", Verb: "DISPATCH", BeadID: "work-0142",
		})
		if perrD != nil {
			t.Fatalf("SubmitRun dispatch: %v", perrD)
		}
		ttlD := int64(3600)
		decD, perrD := engD.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
			FenceTerm: 1, Ingress: ingressD, DecisionID: "dec-4e5f6a7b8c9d", Rev: 1,
			BeadID: "work-0142", TargetRef: admD.Admission.RunID, TargetAttempt: 1,
			OwnedByTargetID: admD.Admission.RunID, UseTTLSeconds: &ttlD, Class: 3,
			OwnerActor: "coordinator", RecipientID: "worker:work-0142",
		})
		if perrD != nil {
			t.Fatalf("PublishDecision dispatch: %v", perrD)
		}
		rcptD, perrD := engD.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
			FenceTerm: 1, Ingress: ingressD, AgentName: "coordinator",
			DecisionID: decD.DecisionID, Rev: decD.Rev, OptionID: "1", StatedClass: 3, AutonomyLevel: 5,
		})
		if perrD != nil {
			t.Fatalf("CommitAgentChoice dispatch: %v", perrD)
		}
		dispSink := waitconsumer.NewInMemoryConditionalSink(1, "", clockD)
		dispSink.LoseNextReply = true
		dispSink.LoseReplyApplied = true
		clockD.Set(base.Add(5 * time.Minute))
		dispBind := &PlanAuthorityBinding{
			BeadIncarnation: 1, ChildInstanceID: "disp-child-1",
			DecisionID: decD.DecisionID, DecisionRev: 1, ReceiptID: rcptD.ReceiptID,
			TargetID: admD.Admission.RunID, Attempt: 1, SlotID: "slot-1",
			UseUntil: rcptD.UseUntil.UTC(), IntentKey: "disp-intent-1",
		}
		jDisp, _ := submitJob(JobRequest{Verb: JobVerbDispatch, Target: "work-0142", By: "coordinator", Class: 3}, "d-indoubt", base.Add(5*time.Minute))
		envDisp := JobEnv{
			Cfg: defaultConfig(), Show: func(string) (Bead, error) { return Bead{ID: "work-0142", Status: StatusInProgress}, nil },
			Now: func() time.Time { t0, _ := clockD.Now(); return t0 }, Consumer: consumerD, Ingress: ingressD,
			DispatchSink: dispSink, AuthBinding: dispBind, BoundRole: "implementer", BoundWorkspaceMode: "worktree",
		}
		specD, _, _ := loadJob(jDisp.Job)
		_ = appendJobEvent(specD, jobEvent{At: base.Add(5 * time.Minute), Kind: jobEventIntent, Attempt: 1, Bead: "work-0142", Class: 3, Level: -1})
		if _, aerr := consumerD.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: ingressD,
			Manifest: waitconsumer.EffectManifest{
				BeadID: "work-0142", BeadIncarnation: 1, TargetID: dispBind.TargetID,
				Verb: JobVerbDispatch, Kind: "worker.dispatch", Target: "work-0142",
				TargetRole: "implementer", WorkspaceMode: "worktree",
				SlotID: dispBind.SlotID, ChildInstanceID: dispBind.ChildInstanceID, DecisionID: dispBind.DecisionID,
				DecisionRev: 1, ReceiptID: dispBind.ReceiptID, Attempt: 1, UseUntil: dispBind.UseUntil, IntentKey: dispBind.IntentKey,
			},
		}, dispSink); aerr == nil || aerr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("expected dispatch IN_DOUBT setup, got %v", aerr)
		}
		vDisp := reconstructJob(specD, mustReadJobEvents(specD.ID), base.Add(5*time.Minute))
		doneDisp, derr := reconcilePendingJob(ctx, envDisp, specD, vDisp, func(ev jobEvent) error { return appendJobEvent(specD, ev) })
		if derr != nil || doneDisp.State != JobStateDone || dispSink.SendCount() != 1 || dispSink.ProbeCount() != 1 {
			t.Fatalf("dispatch reconcilePendingJob failed: v=%+v err=%v sends=%d probes=%d", doneDisp, derr, dispSink.SendCount(), dispSink.ProbeCount())
		}
	})
}

func assertDelegatedCloseDetails(t *testing.T, details map[string]any, zeroVal any) {
	t.Helper()
	want := map[string]any{
		"verb":              "CLOSE",
		"reason":            "delegated_close_disabled",
		"required_stage":    "V2-Auth",
		"required_gate":     "D1",
		"exempt_admissions": zeroVal,
		"close_admissions":  zeroVal,
		"task_state":        "open",
	}
	for k, wv := range want {
		if got := details[k]; got != wv {
			t.Fatalf("details[%q] = %#v, want %#v (all=%+v)", k, got, wv, details)
		}
	}
}

func assertDelegatedCloseEnvelopeJSON(t *testing.T, raw []byte) {
	t.Helper()
	var env struct {
		V     int `json:"v"`
		Error struct {
			Code      string         `json:"code"`
			Message   string         `json:"message"`
			Retryable bool           `json:"retryable"`
			Details   map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("expected parseable JSON error envelope, got %q: %v", string(raw), err)
	}
	if env.V != 1 || env.Error.Code != string(qmpUnsupportedAuthority) || env.Error.Retryable || env.Error.Message == "" {
		t.Fatalf("unexpected error envelope: %+v (raw=%s)", env, string(raw))
	}
	assertDelegatedCloseDetails(t, env.Error.Details, float64(0))
}

func assertJobsDirEmpty(t *testing.T, stateDir string) {
	t.Helper()
	jobsDir := filepath.Join(stateDir, "jobs")
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		t.Fatalf("readdir %s: %v", jobsDir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 files under %s, got %d", jobsDir, len(entries))
	}
}

func assertJobSubmitCloseRefusal(t *testing.T, stateDir string, asJSON bool, err error, stdout []byte) {
	t.Helper()
	var ee *exitError
	if !errors.As(err, &ee) {
		t.Fatalf("expected *exitError, got %T (%v)", err, err)
	}
	if ee.code != qmpExitUnavailable {
		t.Fatalf("exit code = %d, want %d", ee.code, qmpExitUnavailable)
	}
	if asJSON {
		if ee.err != nil {
			t.Fatalf("--json must return nil inner error so stderr stays empty, got %v", ee.err)
		}
		assertDelegatedCloseEnvelopeJSON(t, stdout)
	} else {
		if len(stdout) != 0 {
			t.Fatalf("non---json must not write to stdout, got %q", string(stdout))
		}
		var qe *qmpError
		if !errors.As(err, &qe) {
			t.Fatalf("non---json expected wrapped *qmpError, got %T (%v)", err, err)
		}
		if qe.Code != qmpUnsupportedAuthority || qe.HTTPStatus() != http.StatusServiceUnavailable || qe.ExitCode() != qmpExitUnavailable || qe.Retryable {
			t.Fatalf("unexpected qmpError code/status/exit/retryable: %+v (%d/%d/%v)", qe, qe.HTTPStatus(), qe.ExitCode(), qe.Retryable)
		}
		assertDelegatedCloseDetails(t, qe.Details, 0)
	}
	if specs, _ := listJobSpecs(); len(specs) != 0 {
		t.Fatalf("delegated CLOSE submit must create 0 job records, got %d", len(specs))
	}
	assertJobsDirEmpty(t, stateDir)
}

func TestJobSubmitCloseCLIExitCode(t *testing.T) {
	bin := buildTestQuartermasterBinary(t)

	for _, tc := range []struct {
		name   string
		args   []string
		asJSON bool
	}{
		{
			name:   "flag_verb_close_json",
			args:   []string{"job", "submit", "--verb", "CLOSE", "--why", "done", "--key", "cli-close-flag-json", "--json", "work-0142"},
			asJSON: true,
		},
		{
			name:   "positional_close_json",
			args:   []string{"job", "submit", "--why", "done", "--key", "cli-close-pos-json", "--json", "--", "CLOSE", "work-0142"},
			asJSON: true,
		},
		{
			name:   "flag_verb_close_text",
			args:   []string{"job", "submit", "--verb", "CLOSE", "--why", "done", "--key", "cli-close-flag-text", "work-0142"},
			asJSON: false,
		},
		{
			name:   "positional_close_text",
			args:   []string{"job", "submit", "--why", "done", "--key", "cli-close-pos-text", "--", "CLOSE", "work-0142"},
			asJSON: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			stateDir := t.TempDir()
			cwd := t.TempDir()
			env := cleanSubprocessEnv(home, "", "QUARTERMASTER_STATE_DIR="+stateDir)

			stdout, stderr, code := runSubprocess(t, bin, cwd, env, tc.args...)
			if code != qmpExitUnavailable {
				t.Fatalf("exit code = %d, want %d\nstdout=%q\nstderr=%q", code, qmpExitUnavailable, stdout, stderr)
			}
			if tc.asJSON {
				if stderr != "" {
					t.Fatalf("--json stderr must be empty, got %q", stderr)
				}
				assertDelegatedCloseEnvelopeJSON(t, []byte(stdout))
			} else {
				if stdout != "" {
					t.Fatalf("non---json stdout must be empty, got %q", stdout)
				}
				if !strings.Contains(stderr, string(qmpUnsupportedAuthority)) {
					t.Fatalf("non---json stderr missing %q, got %q", qmpUnsupportedAuthority, stderr)
				}
			}
			assertJobsDirEmpty(t, stateDir)
		})
	}
}
