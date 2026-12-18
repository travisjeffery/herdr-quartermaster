package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func backlogRequest(s *tapServer, method, path string, form url.Values, accept string) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if method == http.MethodPost {
		req.Header.Set("Origin", tapTestSameOrigin(s))
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	req.RemoteAddr = tapPhoneAddr
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)
	return rec
}

func TestBacklogTapQuestionFormAndResult(t *testing.T) {
	q, _ := parseNeedsMeQuestion(questionNotes)
	f := newFakeQuestion("idle")
	s := testQuestionTapServer(t, f, "iphone181")
	tok := questionTokenFor(t, s, q, tapChoiceFreeText)

	rec := backlogRequest(s, http.MethodGet, "/tap/"+tok, nil, backlogFormMedia)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), backlogFormMedia) {
		t.Fatalf("backlog question form = %d %q (%q)", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	var form backlogDecisionForm
	if err := json.NewDecoder(rec.Body).Decode(&form); err != nil {
		t.Fatal(err)
	}
	if form.Kind != tapKindQuestion || form.Task != "backend-ab12" || form.Revision != q.Hash || form.Choice != tapChoiceFreeText || form.ChoiceLocked || !form.FreeText || form.MaxChars != tapMaxFreeTextRunes || len(form.Options) != 2 || form.Options[1].Number != "2" {
		t.Fatalf("form = %+v", form)
	}
	if len(f.notes) != 0 || len(f.told) != 0 {
		t.Fatalf("GET form acted: notes=%q told=%q", f.notes, f.told)
	}

	rec = backlogRequest(s, http.MethodPost, "/tap/"+tok, url.Values{"choice": {"2"}}, backlogResultMedia)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Quartermaster-Tap-Outcome") != "answered" || !strings.HasPrefix(rec.Header().Get("Content-Type"), backlogResultMedia) {
		t.Fatalf("backlog question result = %d outcome=%q type=%q body=%q", rec.Code, rec.Header().Get("X-Quartermaster-Tap-Outcome"), rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if f.bead.Status != StatusInProgress || len(f.notes) != 1 || len(f.told) != 1 {
		t.Fatalf("answer did not apply once: status=%s notes=%q told=%q", f.bead.Status, f.notes, f.told)
	}
}

func TestBacklogTapPromptFormAndResult(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	s := testTapServer(t, f, "iphone181")
	tok := tapTokenFor(t, s, p, "1")

	rec := backlogRequest(s, http.MethodGet, "/tap/"+tok, nil, backlogFormMedia)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), backlogFormMedia) {
		t.Fatalf("backlog prompt form = %d %q (%q)", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	var form backlogDecisionForm
	if err := json.NewDecoder(rec.Body).Decode(&form); err != nil {
		t.Fatal(err)
	}
	if form.Kind != tapKindPrompt || form.Task != "backend-ab12" || form.Revision != p.Hash || form.Choice != "1" || !form.ChoiceLocked || form.FreeText || !strings.Contains(form.Text, "mkdir -p out2") {
		t.Fatalf("form = %+v", form)
	}
	if len(f.sent) != 0 {
		t.Fatalf("GET form sent keys: %q", f.sent)
	}
	rec = backlogRequest(s, http.MethodPost, "/tap/"+tok, nil, backlogResultMedia)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Quartermaster-Tap-Outcome") != "answered" || len(f.sent) != 1 {
		t.Fatalf("backlog prompt result = %d outcome=%q body=%q sent=%q", rec.Code, rec.Header().Get("X-Quartermaster-Tap-Outcome"), rec.Body.String(), f.sent)
	}
}

func TestBacklogPlanFormAndResult(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", tmp)
	now := time.Now().UTC().Truncate(time.Second)
	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	b := Bead{ID: "task-plan", Status: StatusNeedsMe, Title: "Apply checked change"}
	digest := writeCheckedPlanFixture(t, cfg, b, Plan{Bead: b.ID, Steps: []Step{{Op: opOpaque, Text: "echo change"}}}, []planEvent{
		{At: now.Add(-time.Minute), Kind: planNeedsMe, Class: 8, Why: "waiting"},
	}, now)
	s := newTestInboxServer(t, cfg, promptEnv{show: func(string) (Bead, error) { return b, nil }}, &tapInboxEnv{
		active: func() ([]Bead, error) { return []Bead{b}, nil },
	}, "iphone181")
	s.now = func() time.Time { return now }

	rec := backlogRequest(s, http.MethodGet, "/desk/plan/"+digest, nil, backlogFormMedia)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), backlogFormMedia) {
		t.Fatalf("backlog plan form = %d %q (%q)", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	var form backlogDecisionForm
	if err := json.NewDecoder(rec.Body).Decode(&form); err != nil {
		t.Fatal(err)
	}
	if form.Kind != "plan" || form.Task != b.ID || form.Target != digest || form.Token == "" || !strings.Contains(form.Text, "echo change") {
		t.Fatalf("plan form = %+v", form)
	}
	if ev, _ := readPlanEvents(digest); func() bool { _, ok := liveApproval(ev, now); return ok }() {
		t.Fatal("GET backlog plan form approved the plan")
	}
	rec = backlogRequest(s, http.MethodPost, "/desk/plan/"+digest, url.Values{"token": {form.Token}}, backlogResultMedia)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Quartermaster-Tap-Outcome") != "approved" {
		t.Fatalf("backlog plan result = %d outcome=%q body=%q", rec.Code, rec.Header().Get("X-Quartermaster-Tap-Outcome"), rec.Body.String())
	}
	ev, _ := readPlanEvents(digest)
	if _, ok := liveApproval(ev, now); !ok {
		t.Fatal("backlog plan POST did not approve")
	}
}

func TestBacklogDistillFormAndResult(t *testing.T) {
	_, cfgDir := setupDistillTestDirs(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	prop := DistillProposal{
		ID: distillProposalID(distillKindMemory, "lesson:backlog"), Kind: distillKindMemory, Status: distillStatusPending,
		Class: 3, Signal: "lesson", NormalizedKey: "lesson:backlog", Summary: "Remember a backlog lesson", Occurrences: 1,
		FirstSeen: now.Add(-time.Hour), LastSeen: now.Add(-time.Hour),
		Action: DistillAction{MemoryKey: "lesson-backlog", MemoryValue: "a backlog lesson"},
	}
	if err := saveDistillStore(DistillStore{Version: 1, Proposals: []DistillProposal{prop}}); err != nil {
		t.Fatal(err)
	}
	var remembered []string
	dEnv := distillEnv{
		cfg: cfg, now: func() time.Time { return now },
		configPath: func() string { return cfgDir + "/config.toml" },
		remember:   func(key, value string) error { remembered = append(remembered, key); return nil },
		journal:    appendJournal,
	}
	s := newTestInboxServer(t, cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active: func() ([]Bead, error) { return nil, nil }, agents: func() ([]Agent, error) { return nil, nil },
		loadState: func() TickerState { return TickerState{} }, loadSnooze: func() SnoozeState { return SnoozeState{} }, distill: &dEnv,
	}, "iphone181")
	s.now = func() time.Time { return now }
	path := "/desk/distill/" + prop.ID + "/approve"
	rec := backlogRequest(s, http.MethodGet, path, nil, backlogFormMedia)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), backlogFormMedia) {
		t.Fatalf("backlog distill form = %d %q (%q)", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	var form backlogDecisionForm
	if err := json.NewDecoder(rec.Body).Decode(&form); err != nil {
		t.Fatal(err)
	}
	if form.Kind != "proposal" || form.Target != prop.ID || form.Token == "" || !strings.Contains(form.Text, "backlog lesson") {
		t.Fatalf("distill form = %+v", form)
	}
	rec = backlogRequest(s, http.MethodPost, path, url.Values{"token": {form.Token}}, backlogResultMedia)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Quartermaster-Tap-Outcome") != "approved" || len(remembered) != 1 {
		t.Fatalf("backlog distill result = %d outcome=%q body=%q remembered=%v", rec.Code, rec.Header().Get("X-Quartermaster-Tap-Outcome"), rec.Body.String(), remembered)
	}
}

func TestBacklogCatchupClearPersistsWebCursor(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	prev := digestState{At: now.Add(-time.Hour), Beads: map[string]Section{"t-work": SecInProgress}, PRs: map[string]DigestPR{}, Auto: map[string]int{}}
	if err := saveCatchupWebState(prev); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	work := Bead{ID: "t-work", Title: "Migrate", Status: StatusInProgress, Notes: "AUTO: [worker L6 C2] pushed branch", UpdatedAt: now.Add(-time.Minute)}
	s := newTestInboxServer(t, cfg, promptEnv{}, &tapInboxEnv{
		active: func() ([]Bead, error) { return []Bead{work}, nil }, agents: func() ([]Agent, error) { return []Agent{{Name: "t-work", Status: "working"}}, nil },
		loadState: func() TickerState { return TickerState{} }, loadSnooze: func() SnoozeState { return SnoozeState{} },
	}, "iphone181")
	s.now = func() time.Time { return now }

	rec := backlogRequest(s, http.MethodPost, "/desk/catchup/clear", url.Values{}, backlogResultMedia)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Quartermaster-Tap-Outcome") != "caught_up" {
		t.Fatalf("catchup clear = %d outcome=%q body=%q", rec.Code, rec.Header().Get("X-Quartermaster-Tap-Outcome"), rec.Body.String())
	}
	got, err := loadCatchupWebState()
	if err != nil {
		t.Fatal(err)
	}
	if !got.At.Equal(now) || got.Auto["t-work"] != 1 {
		t.Fatalf("saved web cursor = %+v", got)
	}
	rec = backlogRequest(s, http.MethodGet, "/desk.json", nil, "application/json")
	var snap inboxSnapshot
	if err := json.NewDecoder(rec.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if snap.Catchup == nil || len(snap.Catchup.Decided) != 0 || len(snap.Catchup.Changes) != 0 || !snap.Catchup.Since.Equal(now) {
		t.Fatalf("catchup after clear = %+v", snap.Catchup)
	}
}

func TestCatchupFromThreadsAtUsesCursorAndGroups(t *testing.T) {
	prevAt := t0.Add(-2 * time.Hour)
	notes := "QUESTION: Roll out now? Recommendation: 1\nOPTIONS:\n1. Ship\n2. Wait\nCLASS: 8 — prod"
	waiting := Thread{Bead: Bead{ID: "t-decide", Title: "Roll out", Status: StatusNeedsMe, Notes: notes, Priority: 1, UpdatedAt: t0.Add(-time.Hour)}}.derive()
	working := Thread{Bead: Bead{ID: "t-work", Title: "Migrate", Status: StatusInProgress, Notes: "AUTO: [worker L6 C2] pushed branch", Priority: 1, UpdatedAt: t0.Add(-time.Minute)}, Agent: &Agent{Name: "t-work", Status: "working"}}.derive()
	closed := []Bead{{ID: "t-done", Title: "Shipped work", Status: StatusClosed, ClosedAt: t0.Add(-30 * time.Minute), CloseReason: "merged"}}
	prev := digestState{At: prevAt, Beads: map[string]Section{"t-work": SecInProgress}, PRs: map[string]DigestPR{}, Auto: map[string]int{"t-work": 0}}

	c, next := catchupFromThreadsAt(Config{}, []Thread{waiting, working}, closed, SnoozeState{}, prev, t0)
	if !c.Since.Equal(prevAt) || c.ClearPath != "/desk/catchup/clear" {
		t.Fatalf("catchup cursor = since %v clear %q", c.Since, c.ClearPath)
	}
	joined := strings.Join(append(c.Changes, c.Decided...), "\n")
	for _, want := range []string{"needs you: t-decide", "closed: t-done", "pushed branch"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("catchup changes/decided missing %q:\n%s", want, joined)
		}
	}
	if next.Beads["t-decide"] != SecNeedsYou || next.Auto["t-work"] != 1 || !next.At.Equal(t0) {
		t.Fatalf("next cursor = %+v", next)
	}
	if len(c.RunningGroups) != 1 || c.RunningGroups[0].Next != "worker" || c.RunningGroups[0].Count != 1 || len(c.RunningGroups[0].Tasks) != 1 {
		t.Fatalf("running groups = %+v", c.RunningGroups)
	}
}

func TestCatchupWebStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	want := digestState{At: t0, Beads: map[string]Section{"t-a": SecNeedsYou}, PRs: map[string]DigestPR{}, Auto: map[string]int{"t-a": 2}}
	if err := saveCatchupWebState(want); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "catchup-web-state.json")); err != nil {
		t.Fatal(err)
	}
	got, err := loadCatchupWebState()
	if err != nil {
		t.Fatal(err)
	}
	if !got.At.Equal(want.At) || got.Beads["t-a"] != SecNeedsYou || got.Auto["t-a"] != 2 {
		t.Fatalf("web state = %+v, want %+v", got, want)
	}
}

func TestEnrichCatchupBacklogAddsActionablePaths(t *testing.T) {
	c := buildCatchup(catchupFixtureDigest(), t0.Add(-2*time.Hour))
	snap := inboxSnapshot{
		Catchup: &c,
		Questions: []inboxQuestion{{
			Bead: "t-decide", Title: "Roll out retry policy", Question: "Roll to all regions or one first?",
			Options: []inboxQuestionOption{
				{Number: 1, Label: "All regions at once", Path: "/tap/one"},
				{Number: 2, Label: "One region first", Path: "/tap/two", Recommended: true},
			},
			FreeText: &inboxFreeTextLink{Path: "/tap/free", MaxChars: tapMaxFreeTextRunes},
			Details:  "checks are green",
		}},
		Plans: []inboxPlan{{Bead: "t-plan", Digest: "abc123", ShortDigest: "abc123", Title: "Apply prod change", ApprovePath: "/desk/plan/abc123", Class: 8, Why: "waiting for approval"}},
		Proposals: []inboxDistillProposal{{
			ID: "dp-1", Summary: "Remember the safe check", Signal: "seen twice", Class: 3,
			ApprovePath: "/desk/distill/dp-1/approve", DismissPath: "/desk/distill/dp-1/dismiss",
			SourceBeads: []string{"t-work"},
		}},
	}
	enrichCatchupBacklog(&snap, "lin-test", true)
	byTask := map[string]CatchupAction{}
	for _, a := range snap.Catchup.Actions {
		byTask[a.Task] = a
	}
	decide := byTask["t-decide"]
	if decide.Path != "/tap/free" || decide.FreeTextPath != "/tap/free" || decide.FreeTextMax != tapMaxFreeTextRunes || len(decide.Choices) != 2 || decide.Choices[1].Path != "/tap/two" || !decide.Choices[1].Recommended || decide.Details != "checks are green" {
		t.Fatalf("decide action = %+v", decide)
	}
	// The task is the task, the hash a prompt or question hash, and what
	// else identifies the decision is its subject.
	if plan := byTask["t-plan"]; plan.Kind != "plan" || plan.Path != "/desk/plan/abc123" || plan.Subject != "abc123" || plan.Hash != "" {
		t.Fatalf("plan action = %+v", plan)
	}
	var prop CatchupAction
	for _, a := range snap.Catchup.Actions {
		if a.Kind == "proposal" {
			prop = a
		}
	}
	if prop.Task != "" || prop.Subject != "dp-1" || prop.Hash != "" || len(prop.Choices) != 2 || prop.Choices[0].Path != "/desk/distill/dp-1/approve" || prop.Choices[1].Path != "/desk/distill/dp-1/dismiss" {
		t.Fatalf("proposal action = %+v", prop)
	}
	// Every item has an ID, and no two share one.
	ids := map[string]string{}
	for _, a := range snap.Catchup.Actions {
		if !regexp.MustCompile(`^dec-[0-9a-f]{12}$`).MatchString(a.ID) {
			t.Fatalf("%s action for %q has ID %q", a.Kind, a.Task, a.ID)
		}
		if other, dup := ids[a.ID]; dup {
			t.Fatalf("%s and %s share ID %s", other, a.Kind, a.ID)
		}
		ids[a.ID] = a.Kind
	}
	if decide.ID != legacyDecisionID("lin-test", "question", "t-decide", decide.Hash) || decide.Subject != decide.Hash || decide.Hash == "" {
		t.Fatalf("a question's ID is not the one /v1/decisions and the board derive: %+v", decide)
	}
	if !strings.Contains(snap.Catchup.Headline, "4 need you") {
		t.Fatalf("headline = %q, want queue count including plan and proposal", snap.Catchup.Headline)
	}
}

// A distill proposal is a suggestion nothing waits on. By default it is not
// in the decision queue or its count; [distill] decisions puts it back.
func TestEnrichCatchupBacklogLeavesProposalsOutByDefault(t *testing.T) {
	build := func(proposalsAreDecisions bool) inboxSnapshot {
		c := buildCatchup(catchupFixtureDigest(), t0.Add(-2*time.Hour))
		snap := inboxSnapshot{
			Catchup: &c,
			Plans:   []inboxPlan{{Bead: "t-plan", Digest: "abc123", ShortDigest: "abc123", Title: "Apply prod change", ApprovePath: "/desk/plan/abc123", Class: 8}},
			Proposals: []inboxDistillProposal{
				{ID: "dp-1", Summary: "Remember the safe check", Class: 3, ApprovePath: "/desk/distill/dp-1/approve", DismissPath: "/desk/distill/dp-1/dismiss"},
				{ID: "dp-2", Summary: "Allow a read-only command", Class: 9, ApprovePath: "/desk/distill/dp-2/approve", DismissPath: "/desk/distill/dp-2/dismiss"},
			},
		}
		enrichCatchupBacklog(&snap, "lin-test", proposalsAreDecisions)
		return snap
	}
	kinds := func(snap inboxSnapshot) map[string]int {
		out := map[string]int{}
		for _, a := range snap.Catchup.Actions {
			out[a.Kind]++
		}
		return out
	}
	off, on := build(false), build(true)
	if got := kinds(off); got["proposal"] != 0 || got["plan"] != 1 {
		t.Fatalf("default queue kinds = %v, want the plan and no proposal", got)
	}
	if got := kinds(on); got["proposal"] != 2 || got["plan"] != 1 {
		t.Fatalf("queue kinds with [distill] decisions = %v, want both proposals", got)
	}
	if len(on.Catchup.Actions) != len(off.Catchup.Actions)+2 {
		t.Fatalf("queue lengths %d and %d differ by more than the proposals", len(on.Catchup.Actions), len(off.Catchup.Actions))
	}
	// The count the operator sees follows the queue.
	if want := fmt.Sprintf("%d need you", len(off.Catchup.Actions)); !strings.Contains(off.Catchup.Headline, want) {
		t.Fatalf("default headline = %q, want %q", off.Catchup.Headline, want)
	}
	if want := fmt.Sprintf("%d need you", len(on.Catchup.Actions)); !strings.Contains(on.Catchup.Headline, want) {
		t.Fatalf("headline with [distill] decisions = %q, want %q", on.Catchup.Headline, want)
	}
	// The proposals themselves are still in the snapshot, for their review
	// pages and for anything that lists them.
	if len(off.Proposals) != 2 {
		t.Fatalf("proposals in the default snapshot = %d, want 2", len(off.Proposals))
	}
	counts := inboxCounts{Questions: 1, Plans: 1, Proposals: 2}
	if counts.decisions(false) != 2 || counts.decisions(true) != 4 || counts.Total() != 4 {
		t.Fatalf("decision counts = %d by default, %d with proposals, total %d", counts.decisions(false), counts.decisions(true), counts.Total())
	}
}

func TestEnrichCatchupBacklogAddsReadyPRsAndResultsWithoutDisplacingDecisions(t *testing.T) {
	snap := inboxSnapshot{
		Catchup: &Catchup{Actions: []CatchupAction{{Task: "t-decide", Kind: "decide", Class: 3, Question: "Ship?"}}},
		ReadyToMerge: []inboxReadyPR{
			{Bead: "t-ready", PRNumber: 42, PRTitle: "Add inbox", PRURL: "https://github.com/o/r/pull/42", ShortSHA: "abc1234", ChecksSummary: "checks green", ReviewState: "approved", MergeClass: 4},
			{Bead: "t-decide", PRNumber: 7},
		},
		HandoffResults: []inboxHandoffResult{{ID: "dlg-1", State: "completed", Bead: "t-dlg", Title: "Port the tests", Summary: "All green"}},
	}
	enrichCatchupBacklog(&snap, "lin-test", true)
	byKind := map[string]CatchupAction{}
	for _, a := range snap.Catchup.Actions {
		if _, dup := byKind[a.Kind]; dup {
			t.Fatalf("duplicate %s action: %+v", a.Kind, snap.Catchup.Actions)
		}
		byKind[a.Kind] = a
	}
	if d := byKind["decide"]; d.Task != "t-decide" || d.Question != "Ship?" {
		t.Errorf("decision displaced by its ready PR: %+v", d)
	}
	m := byKind["merge"]
	if m.Task != "t-ready" || m.PRNumber != 42 || m.PRURL == "" || m.Class != 4 || m.Evidence != "head abc1234 · checks green · approved" {
		t.Errorf("merge action = %+v", m)
	}
	r := byKind["result"]
	if r.Task != "t-dlg" || r.ResultID != "dlg-1" || r.Details != "All green" || r.Title != "Port the tests" {
		t.Errorf("result action = %+v", r)
	}
	if kinds := []string{snap.Catchup.Actions[0].Kind, snap.Catchup.Actions[1].Kind, snap.Catchup.Actions[2].Kind}; !slices.Equal(kinds, []string{"decide", "merge", "result"}) {
		t.Errorf("order = %v, want decisions before merges before results", kinds)
	}
}
