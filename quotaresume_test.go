package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var quotaNow = time.Date(2026, 12, 20, 10, 0, 0, 0, time.Local)

func quotaEnvFixture() quotaEnv {
	return quotaEnv{router: piRouterConfig{
		WorkerModels:      []string{"antigravity/gemini-4-neon:xhigh", "openai-codex/gpt-6.3-astra", "meta/muse-wonder-full-1.0", "acp/claude-sub/opus"},
		CoordinatorModels: []string{"antigravity/gemini-4-neon:xhigh", "acp/claude-sub/fable", "acp/claude-sub/opus"},
		RoutineModels:     []string{"antigravity/gemini-4-hydrogen:medium", "openai-codex/gpt-6.3-astra:low", "antigravity/gemini-4-neon:xhigh", "meta/muse-wonder-full-1.0", "acp/claude-sub/opus"},
		ThresholdPct:      3, RecoverPct: 5,
		Budget: piRouterBudget{Enabled: true, FrontierRoles: []string{"coordinator", "desk", "reviewer", "investigator", "rollout"}, ReservePct: 40},
	}, quota: map[string]*quotaSnapshotProvider{}}
}

func deathFixture(errText string, at time.Time) *modelDeath {
	return &modelDeath{
		Turn:     PiTurn{ID: "dead1", At: at, StopReason: "error", Error: errText, Provider: "acp", Model: "claude-sub/opus"},
		Kind:     classifyModelError(errText),
		Selected: "quartermaster/worker-auto",
	}
}

const spendErr = "Internal error: You've hit your individual spend limit · run /usage-credits to raise it, or wait for it to reset. Your weekly limit resets Dec 23, 12am (America/Toronto)"

func quotaThread() Thread {
	return Thread{
		Task:  Task{ID: "t-1", Title: "Work", Status: StatusInProgress},
		Agent: &Agent{Name: "t-1", Kind: "pi", Status: "idle", Cwd: "/tmp/wt", Session: AgentSession{Agent: "pi", Kind: "path", Value: "/tmp/s.jsonl"}},
		Turn:  &PiTurn{ID: "dead1", At: quotaNow.Add(-time.Hour), StopReason: "error", Error: spendErr},
	}
}

func planFixture(th Thread, prev *QuotaResumeSnapshot, d *modelDeath, env quotaEnv, role string, g quotaGuard, capacity bool, now time.Time) quotaPlan {
	return planQuotaResume(QuotaResumeConfig{MaxResumes: 8, MaxPerTick: 3}, th, prev, sessionScan{death: d, lastTurn: &d.Turn}, env, role, g, capacity, now)
}

func TestClassifyAndParseModelReset(t *testing.T) {
	for errText, want := range map[string]string{
		spendErr:                              modelErrorQuota,
		"429 Too Many Requests":               modelErrorRateLimit,
		"529 overloaded_error":                modelErrorUnavailable,
		"401 unauthorized: token has expired": modelErrorAuth,
		"context window exceeded":             "",
		"ACP stalled for 5m with no output":   "",
		"":                                    "",
		"No user message found to send to Claude (Team subscription, opt-in).": "",
	} {
		if got := classifyModelError(errText); got != want {
			t.Errorf("classify %q = %q, want %q", errText, got, want)
		}
	}
	at := quotaNow
	for errText, want := range map[string]time.Time{
		spendErr: time.Date(2026, 12, 23, 0, 0, 0, 0, time.Local),
		"your 5-hour limit resets 1:40pm (America/Toronto)": time.Date(2026, 12, 20, 13, 40, 0, 0, time.Local),
		"limit resets 9:40am":                               time.Date(2026, 12, 21, 9, 40, 0, 0, time.Local), // already gone today
		"quota resets in 153h38m":                           at.Add(153*time.Hour + 38*time.Minute),
		"429 retry-after: 120":                              at.Add(2 * time.Minute),
	} {
		got := parseModelResetAt(errText, at, at)
		if !got.Equal(want) {
			t.Errorf("reset %q = %v, want %v", errText, got, want)
		}
	}
	if got := parseModelResetAt("429 too many requests", at, at); !got.IsZero() {
		t.Errorf("unnamed reset = %v, want zero", got)
	}
}

// A faithful session record: the model wrote a file, the tool finished, and
// the next request — the one that would have seen the result — died on the
// spend limit. Pi's quick retry then died on the bridge artifact. This is
// exactly the shape four of five real deaths had on disk.
func sessionFixture(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func midTurnLines() []string {
	return []string{
		`{"type":"session","id":"t-1"}`,
		`{"type":"model_change","id":"m1","provider":"quartermaster","modelId":"worker-auto"}`,
		`{"type":"message","id":"u1","timestamp":"2026-12-20T08:00:00Z","message":{"role":"user","content":[{"type":"text","text":"build it"}]}}`,
		`{"type":"message","id":"a1","timestamp":"2026-12-20T08:01:00Z","message":{"role":"assistant","provider":"acp","model":"claude-sub/opus","stopReason":"toolUse","content":[{"type":"text","text":"Writing the parser now."},{"type":"toolCall","id":"c1","name":"write","arguments":{"path":"/tmp/wt/parser.go","content":"package main"}}]}}`,
		`{"type":"message","id":"r1","timestamp":"2026-12-20T08:01:01Z","message":{"role":"toolResult","toolCallId":"c1","toolName":"write","isError":false,"content":[{"type":"text","text":"wrote parser.go"}]}}`,
		`{"type":"message","id":"e1","timestamp":"2026-12-20T08:01:02Z","message":{"role":"assistant","provider":"acp","model":"claude-sub/opus","stopReason":"error","errorMessage":"Internal error: You've hit your individual spend limit. Your weekly limit resets Dec 23, 12am (America/Toronto)","content":[]}}`,
		`{"type":"custom","id":"v1","customType":"pi.virtual-model-state","data":{"state":{"model":"acp/claude-sub/opus","why":"retry:all-providers-cooled-down","cooldowns":{"claude":{"until":"2026-12-23T05:00:00Z","kind":"quota"}}}}}`,
		`{"type":"message","id":"e2","timestamp":"2026-12-20T08:01:04Z","message":{"role":"assistant","provider":"acp","model":"claude-sub/opus","stopReason":"error","errorMessage":"No user message found to send to Claude (Team subscription, opt-in).","content":[]}}`,
	}
}

func TestMidTurnDeathAccountsForTheFile(t *testing.T) {
	scan := scanPiSessionForDeath(sessionFixture(t, midTurnLines()...))
	d := scan.death
	if d == nil {
		t.Fatal("the retry artifact masked the spend limit")
	}
	if d.Turn.ID != "e2" || d.Kind != modelErrorQuota || d.ToolsInRun != 1 || len(d.LastBatch) != 1 || len(d.Unknown) != 0 {
		t.Fatalf("death = %+v", d)
	}
	old := worktreeAccountFn
	worktreeAccountFn = func(string) string { return "HEAD abc1234 base\n1 uncommitted path(s):\n?? parser.go" }
	defer func() { worktreeAccountFn = old }()
	prompt := quotaResumePrompt(d, roleImplementer, "/tmp/wt", 1, "")
	for _, want := range []string{"parser.go", "never saw its results", "must not replay", "verify the effects", "Writing the parser now", "?? parser.go", "same session", "approves nothing"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("recovery prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "package main") {
		t.Error("recovery prompt carried file contents")
	}
	// The resuming model is told the file exists and to verify it, which is
	// the guarantee we can test without spending real quota: the history it
	// inherits already holds the write and its result.
}

func TestCleanDeathAndUnknownOutcomes(t *testing.T) {
	clean := []string{
		`{"type":"model_change","id":"m1","provider":"quartermaster","modelId":"worker-auto"}`,
		`{"type":"message","id":"u1","timestamp":"2026-12-20T08:00:00Z","message":{"role":"user","content":[{"type":"text","text":"go"}]}}`,
		`{"type":"message","id":"e1","timestamp":"2026-12-20T08:00:01Z","message":{"role":"assistant","provider":"acp","model":"claude-sub/opus","stopReason":"error","errorMessage":"You've hit your spend limit, resets Dec 23, 12am","content":[]}}`,
	}
	d := scanPiSessionForDeath(sessionFixture(t, clean...)).death
	if d == nil || !d.clean() {
		t.Fatalf("clean death = %+v", d)
	}
	if p := quotaResumePrompt(d, roleImplementer, "", 1, ""); !strings.Contains(p, "before any tool ran") {
		t.Errorf("clean prompt = %s", p)
	}
	// A push with no result parks for a person; a write with no result is
	// verifiable in the tree, so it resumes with orders to check.
	for _, tc := range []struct {
		call     string
		wantPark bool
	}{
		{`{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"git push origin tj/x"}}`, true},
		{`{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"gh pr merge 12"}}`, true},
		{`{"type":"toolCall","id":"c1","name":"mcp__mail__send","arguments":{"to":"x"}}`, true},
		{`{"type":"toolCall","id":"c1","name":"write","arguments":{"path":"/tmp/wt/a.go"}}`, false},
		{`{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"go test ./..."}}`, false},
	} {
		lines := midTurnLines()
		lines[3] = `{"type":"message","id":"a1","timestamp":"2026-12-20T08:01:00Z","message":{"role":"assistant","provider":"acp","model":"claude-sub/opus","stopReason":"toolUse","content":[` + tc.call + `]}}`
		lines = append(lines[:4], lines[5:]...) // no tool result
		d := scanPiSessionForDeath(sessionFixture(t, lines...)).death
		plan := planFixture(quotaThread(), nil, d, quotaEnvFixture(), roleImplementer, quotaGuard{}, true, quotaNow)
		if tc.wantPark && (plan.Prompt != "" || plan.Next.Uncertain == "" || plan.Event == nil || plan.Milestone == nil) {
			t.Errorf("%s: plan = %+v, want parked for the operator", tc.call, plan)
		}
		if !tc.wantPark && (plan.Prompt == "" || !strings.Contains(plan.Prompt, "no recorded result")) {
			t.Errorf("%s: prompt = %q, want a verify-first resume", tc.call, plan.Prompt)
		}
	}
}

func TestFallThroughAndSeats(t *testing.T) {
	env := quotaEnvFixture()
	d := deathFixture(spendErr, quotaNow.Add(-time.Hour))
	// Implementer isn't a frontier seat, so routine work falls anywhere in
	// its chain — including the cheap first seat.
	plan := planFixture(quotaThread(), nil, d, env, roleImplementer, quotaGuard{}, true, quotaNow)
	if plan.Prompt == "" || plan.Next.WaitingPool != "antigravity" || plan.Event != nil {
		t.Fatalf("routine fallthrough = %+v", plan)
	}
	// A reviewer keeps the frontier chain: hydrogen isn't in it, and the
	// round stays open with nothing approved.
	if chain, _ := quotaChainFor(env, "quartermaster/worker-auto", roleReviewer, ""); strings.Contains(strings.Join(chain, " "), "hydrogen") {
		t.Fatalf("reviewer chain = %v", chain)
	}
	plan = planFixture(quotaThread(), nil, d, env, roleReviewer, quotaGuard{}, true, quotaNow)
	if !strings.Contains(plan.Prompt, "round is still open") || !strings.Contains(plan.Prompt, "Nothing was approved") {
		t.Errorf("reviewer prompt = %s", plan.Prompt)
	}
	// A reviewer pinned to a physical model of its own waits for it.
	pinned := deathFixture(spendErr, quotaNow.Add(-time.Hour))
	pinned.Selected = "acp/claude-sub/opus"
	plan = planFixture(quotaThread(), nil, pinned, env, roleReviewer, quotaGuard{}, true, quotaNow)
	if plan.Prompt != "" || !plan.Next.Pinned || !strings.Contains(quotaWaitLine(plan.Next, quotaNow), "waiting for Claude · resumes Dec 23 00:00 (pinned)") {
		t.Fatalf("pinned reviewer = %+v line %q", plan.Next, quotaWaitLine(plan.Next, quotaNow))
	}
	// A router pin is a pin too, until somebody clears it — then the same
	// parked worker falls through on the next pass.
	env.router.Pin = "acp/claude-sub/opus"
	plan = planFixture(quotaThread(), nil, d, env, roleImplementer, quotaGuard{}, true, quotaNow)
	if plan.Prompt != "" {
		t.Fatal("router pin fell through")
	}
	env.router.Pin = ""
	plan2 := planFixture(quotaThread(), plan.Next, d, env, roleImplementer, quotaGuard{}, true, quotaNow.Add(time.Minute))
	if plan2.Prompt == "" {
		t.Fatal("clearing the pin didn't revive the parked worker")
	}
}

func TestExhaustedChainParksThenResumesOnTheClock(t *testing.T) {
	env := quotaEnvFixture()
	reset := time.Date(2026, 12, 23, 0, 0, 0, 0, time.Local)
	zero := 0.0
	for name, until := range map[string]time.Time{"antigravity": reset.Add(2 * time.Hour), "openai": reset.Add(time.Hour)} {
		u := until
		env.quota[name] = &quotaSnapshotProvider{Fresh: true, HeadroomPct: &zero, At: quotaNow, TightResetsAt: &u}
	}
	d := deathFixture(spendErr, quotaNow.Add(-time.Hour))
	d.Cooldowns = map[string]piRouterCooldownMeta{"meta": {Until: reset.Add(3 * time.Hour), Kind: "quota"}}
	plan := planFixture(quotaThread(), nil, d, env, roleReviewer, quotaGuard{}, true, quotaNow)
	if plan.Prompt != "" || plan.Next.WaitingPool != "claude" || !plan.Next.ResetAt.Equal(reset) || plan.Milestone == nil || plan.Event == nil {
		t.Fatalf("park = %+v", plan.Next)
	}
	if !plan.Next.ResumeAt.After(reset) || plan.Next.ResumeAt.After(reset.Add(11*time.Minute)) {
		t.Fatalf("jitter = %v, want just after %v", plan.Next.ResumeAt, reset)
	}
	if line := quotaWaitLine(plan.Next, quotaNow); line != "waiting for Claude · resumes Dec 23 00:00" {
		t.Errorf("line = %q", line)
	}
	// No nudge at the raw reset (jitter holds), none the day before, and
	// the same parked state resumes once the controlled clock crosses it.
	for _, at := range []time.Time{quotaNow.Add(24 * time.Hour), reset} {
		if p := planFixture(quotaThread(), plan.Next, d, env, roleReviewer, quotaGuard{}, true, at); p.Prompt != "" {
			t.Errorf("nudged early at %v", at)
		}
	}
	// The readings are stale by then in real life; here the clock alone
	// carries the worker past its jittered resume.
	p := planFixture(quotaThread(), plan.Next, d, env, roleReviewer, quotaGuard{}, true, plan.Next.ResumeAt.Add(time.Second))
	if p.Prompt == "" {
		t.Fatalf("no resume after %v: %+v", plan.Next.ResumeAt, p.Next)
	}
	// Jitter differs per task, and capacity holds a ready worker one pass.
	d2 := deathFixture(spendErr, quotaNow.Add(-time.Hour))
	d2.Cooldowns = d.Cooldowns
	th2 := quotaThread()
	th2.Task.ID = "t-other"
	if other := planFixture(th2, nil, d2, env, roleReviewer, quotaGuard{}, true, quotaNow); other.Next.ResumeAt.Equal(plan.Next.ResumeAt) {
		t.Error("two tasks got the same jitter")
	}
	ready := planFixture(quotaThread(), nil, deathFixture(spendErr, quotaNow), quotaEnvFixture(), roleImplementer, quotaGuard{}, false, quotaNow)
	if ready.Prompt != "" || !ready.Next.Capacity {
		t.Errorf("capacity = %+v", ready.Next)
	}
}

func TestErrorKindsGetDifferentResponses(t *testing.T) {
	env := quotaEnvFixture()
	env.router.Pin = "acp/claude-sub/opus"
	for errText, maxWait := range map[string]time.Duration{
		"429 too many requests":   10 * time.Minute,
		"503 service unavailable": 10 * time.Minute,
		spendErr:                  4 * 24 * time.Hour,
	} {
		d := deathFixture(errText, quotaNow)
		plan := planFixture(quotaThread(), nil, d, env, roleImplementer, quotaGuard{}, true, quotaNow)
		if plan.Next.ResumeAt.Sub(quotaNow) > maxWait {
			t.Errorf("%q parked until %v", errText, plan.Next.ResumeAt)
		}
		if errText != spendErr && plan.Milestone != nil {
			t.Errorf("%q notified for a short wait", errText)
		}
	}
	// Auth with nowhere to go surfaces at once and says needs you; auth
	// with a fallback carries on and still tells the operator once.
	d := deathFixture("401 unauthorized: token has expired", quotaNow)
	plan := planFixture(quotaThread(), nil, d, env, roleImplementer, quotaGuard{}, true, quotaNow)
	if plan.Milestone == nil || !strings.HasPrefix(quotaWaitLine(plan.Next, quotaNow), "needs you: Claude sign-in") {
		t.Fatalf("auth park = %+v %q", plan, quotaWaitLine(plan.Next, quotaNow))
	}
	env.router.Pin = ""
	plan = planFixture(quotaThread(), nil, d, env, roleImplementer, quotaGuard{}, true, quotaNow)
	if plan.Prompt == "" || plan.Milestone == nil || plan.Milestone.Reason != desktopReasonModelAuth {
		t.Fatalf("auth fallthrough = %+v", plan)
	}
}

func TestEligibilityExclusions(t *testing.T) {
	env := quotaEnvFixture()
	d := deathFixture(spendErr, quotaNow.Add(-time.Hour))
	cases := map[string]func(*Thread, *quotaGuard){
		"needs_me":         func(th *Thread, g *quotaGuard) { th.Task.Status = StatusNeedsMe },
		"blocked":          func(th *Thread, g *quotaGuard) { th.Task.Status = StatusBlocked },
		"open":             func(th *Thread, g *quotaGuard) { th.Task.Status = StatusOpen },
		"closed":           func(th *Thread, g *quotaGuard) { th.Task.Status = StatusClosed },
		"dependency":       func(th *Thread, g *quotaGuard) { g.Blockers = []string{"t-up"} },
		"deferred":         func(th *Thread, g *quotaGuard) { u := quotaNow.Add(time.Hour); th.Task.DeferUntil = &u },
		"held":             func(th *Thread, g *quotaGuard) { g.Held = true },
		"headless":         func(th *Thread, g *quotaGuard) { g.Headless = true },
		"relaunching":      func(th *Thread, g *quotaGuard) { g.Relaunching = true },
		"breaker":          func(th *Thread, g *quotaGuard) { g.Breaker = true },
		"no agent":         func(th *Thread, g *quotaGuard) { th.Agent = nil },
		"working":          func(th *Thread, g *quotaGuard) { th.Agent.Status = "working" },
		"approval prompt":  func(th *Thread, g *quotaGuard) { th.Agent.Status = "blocked" },
		"live ask":         func(th *Thread, g *quotaGuard) { g.LiveAsk = true },
		"not pi":           func(th *Thread, g *quotaGuard) { th.Agent.Kind, th.Agent.Session.Agent = "claude", "claude" },
		"agent unobserved": func(th *Thread, g *quotaGuard) { th.AgentUnknown = true },
	}
	for name, mutate := range cases {
		th, g := quotaThread(), quotaGuard{}
		mutate(&th, &g)
		if plan := planFixture(th, nil, d, env, roleImplementer, g, true, quotaNow); plan.Prompt != "" || plan.Next != nil {
			t.Errorf("%s was resurrected: %+v", name, plan)
		}
		// And a worker parked first, then changed, stays parked.
		parked := &QuotaResumeSnapshot{TurnID: "dead1", Kind: modelErrorQuota, ResumeAt: quotaNow.Add(-time.Minute)}
		if plan := planFixture(th, parked, d, env, roleImplementer, g, true, quotaNow); plan.Prompt != "" {
			t.Errorf("%s resumed from a park", name)
		}
	}
	// A healthy turn and a non-model error aren't deaths at all.
	for _, line := range []string{
		`{"type":"message","id":"e1","timestamp":"2026-12-20T08:00:01Z","message":{"role":"assistant","provider":"acp","model":"claude-sub/opus","stopReason":"stop","content":[{"type":"text","text":"done"}]}}`,
		`{"type":"message","id":"e1","timestamp":"2026-12-20T08:00:01Z","message":{"role":"assistant","provider":"acp","model":"claude-sub/opus","stopReason":"error","errorMessage":"context window exceeded","content":[]}}`,
	} {
		if scan := scanPiSessionForDeath(sessionFixture(t, line)); scan.death != nil {
			t.Errorf("death from %s", line)
		}
	}
}

func TestTakeoverConfirmationAndEpisodeCap(t *testing.T) {
	env := quotaEnvFixture()
	d := deathFixture(spendErr, quotaNow.Add(-time.Hour))
	plan := planFixture(quotaThread(), nil, d, env, roleImplementer, quotaGuard{}, true, quotaNow)
	// Still idle on the same turn moments later: wait, don't double-nudge.
	if p := planFixture(quotaThread(), plan.Next, d, env, roleImplementer, quotaGuard{}, true, quotaNow.Add(time.Minute)); p.Prompt != "" {
		t.Error("double nudge")
	}
	// Still there long after: the prompt was lost, so try again.
	if p := planFixture(quotaThread(), plan.Next, d, env, roleImplementer, quotaGuard{}, true, quotaNow.Add(11*time.Minute)); p.Prompt == "" || p.Next.Attempts != 2 {
		t.Errorf("lost prompt = %+v", p.Next)
	}
	// Working again: the note names the model the router actually chose.
	th := quotaThread()
	th.Agent.Status = "working"
	p := planQuotaResume(QuotaResumeConfig{MaxResumes: 8}, th, plan.Next, sessionScan{routerModel: "antigravity/gemini-4-hydrogen"}, env, roleImplementer, quotaGuard{}, true, quotaNow.Add(time.Minute))
	if p.Next != nil || !strings.Contains(p.Note, "antigravity/gemini-4-hydrogen took over") || !strings.Contains(p.Note, "hit its spend limit") {
		t.Errorf("takeover = %+v", p)
	}
	// A pane worker still shows its old dead turn while it works; that
	// isn't a new death.
	p = planQuotaResume(QuotaResumeConfig{MaxResumes: 8}, th, plan.Next, sessionScan{death: d, lastTurn: &d.Turn, routerModel: "antigravity/gemini-4-hydrogen"}, env, roleImplementer, quotaGuard{}, true, quotaNow.Add(time.Minute))
	if p.Next != nil || !strings.Contains(p.Note, "took over") {
		t.Errorf("pane takeover = %+v", p)
	}
	// The cap ends the episode with one clear escalation.
	prev := &QuotaResumeSnapshot{TurnID: "old", Attempts: 8, Since: quotaNow.Add(-24 * time.Hour)}
	p = planFixture(quotaThread(), prev, d, env, roleImplementer, quotaGuard{}, true, quotaNow)
	if p.Prompt != "" || !p.Next.Escalated || p.Event == nil {
		t.Errorf("cap = %+v", p)
	}
	if p2 := planFixture(quotaThread(), p.Next, d, env, roleImplementer, quotaGuard{}, true, quotaNow.Add(time.Hour)); p2.Event != nil {
		t.Error("escalation repeated")
	}
}

func TestQuotaStateRoundTripsAndClearsInbox(t *testing.T) {
	snap := Snapshot{QuotaResume: &QuotaResumeSnapshot{TurnID: "dead1", Kind: modelErrorQuota, WaitingPool: "claude", ResumeAt: quotaNow, Attempts: 2}}
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var got Snapshot
	if json.Unmarshal(b, &got) != nil || got.QuotaResume.TurnID != "dead1" || got.QuotaResume.Attempts != 2 {
		t.Fatalf("round trip = %s", b)
	}
	ev := quotaEvent(quotaThread(), "dead1", "waiting", quotaNow)
	item := InboxItem{Event: *ev}
	th := quotaThread()
	if inboxObsolete(item, map[string]Thread{"t-1": th}) {
		t.Error("waiting item cleared early")
	}
	th.Agent.Status = "working"
	if !inboxObsolete(item, map[string]Thread{"t-1": th}) {
		t.Error("item survived the resume")
	}
	th = quotaThread()
	th.Task.Status = StatusNeedsMe
	if !inboxObsolete(item, map[string]Thread{"t-1": th}) {
		t.Error("item survived leaving in_progress")
	}
}

func TestBusyTaskCoordinatorIsntStalled(t *testing.T) {
	ds := []Delegation{{ID: "dlg-1", State: DelegationRunning, UpdatedAt: quotaNow.Add(-time.Hour)}}
	if got := findStalledDelegations(ds, nil, map[string]bool{"dlg-1": true}, quotaNow); len(got) != 0 {
		t.Errorf("busy lane stalled: %+v", got)
	}
	if got := findStalledDelegations(ds, nil, nil, quotaNow); len(got) != 1 {
		t.Errorf("idle delegation not stalled: %+v", got)
	}
}

func TestVerifiedCheckpointBoundsTheGap(t *testing.T) {
	lines := midTurnLines()
	// Tests pass, then a file is written, then the model dies.
	ckpt := []string{
		`{"type":"message","id":"a0","timestamp":"2026-12-20T08:00:30Z","message":{"role":"assistant","provider":"acp","model":"claude-sub/opus","stopReason":"toolUse","content":[{"type":"toolCall","id":"c0","name":"bash","arguments":{"command":"go test ./... 2>&1 | tail -5"}}]}}`,
		`{"type":"message","id":"r0","timestamp":"2026-12-20T08:00:40Z","message":{"role":"toolResult","toolCallId":"c0","toolName":"bash","isError":false,"content":[{"type":"text","text":"ok  example.com/pkg  3.2s"}]}}`,
	}
	lines = append(lines[:3], append(ckpt, lines[3:]...)...)
	d := scanPiSessionForDeath(sessionFixture(t, lines...)).death
	if d.Checkpoint == nil || d.Checkpoint.What != "tests passed" || d.ToolsSince != 1 {
		t.Fatalf("checkpoint = %+v since %d", d.Checkpoint, d.ToolsSince)
	}
	p := quotaResumePrompt(d, roleImplementer, "", 1, "")
	for _, want := range []string{"Last verified checkpoint: tests passed", "ok example.com/pkg", "only the 1 tool call(s) after it"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	// A failing test run is not a checkpoint, and no checkpoint says so.
	lines[4] = strings.Replace(lines[4], `"isError":false`, `"isError":true`, 1)
	d = scanPiSessionForDeath(sessionFixture(t, lines...)).death
	if d.Checkpoint != nil {
		t.Fatalf("failed tests checkpointed: %+v", d.Checkpoint)
	}
	if p := quotaResumePrompt(d, roleImplementer, "", 1, ""); !strings.Contains(p, "No verified checkpoint") {
		t.Errorf("prompt = %s", p)
	}
}

func TestQuotaResumeStaleReadingVisibility(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 35, 0, 0, time.UTC)
	staleAt := now.Add(-(quotaMaxAge + time.Hour))
	env := quotaEnv{
		router: defaultConfig().routerConfig(),
		quota: map[string]*quotaSnapshotProvider{
			"antigravity": {Fresh: false, At: staleAt},
		},
	}
	d := &modelDeath{
		Kind:     modelErrorQuota,
		Selected: "quartermaster/worker-auto",
		Turn:     PiTurn{ID: "turn-1", At: now.Add(-time.Minute), Provider: "antigravity", Model: "gemini-4-neon", Error: "quota exceeded"},
	}
	v := evaluateChain(env, "t-stale", d, roleImplementer, 0, now)
	if len(v.StalePools) == 0 || v.StalePools[0] != "antigravity" {
		t.Fatalf("expected StalePools to include antigravity, got %+v", v.StalePools)
	}
	th := quotaThread()
	plan := planFixture(th, nil, d, env, roleImplementer, quotaGuard{}, true, now)
	if !strings.Contains(plan.JournalText, "stale quota: antigravity") {
		t.Fatalf("expected stale quota note in JournalText, got %q", plan.JournalText)
	}

	// Frozen quota.json entries that still carry fresh: true from before the
	// freeze must still be treated as stale when now.Sub(q.At) > maxAge.
	frozenPct := 92.0
	frozenEnv := quotaEnv{
		router: defaultConfig().routerConfig(),
		quota: map[string]*quotaSnapshotProvider{
			"antigravity": {HeadroomPct: &frozenPct, Fresh: true, At: staleAt},
		},
	}
	fv := evaluateChain(frozenEnv, "t-frozen", d, roleImplementer, 0, now)
	if len(fv.StalePools) == 0 || fv.StalePools[0] != "antigravity" {
		t.Fatalf("expected frozen fresh:true entry past maxAge to populate StalePools, got %+v", fv.StalePools)
	}
}
