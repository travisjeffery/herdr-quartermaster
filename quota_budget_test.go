package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Each source names its windows, so each has a length to pace against.
func TestQuotaWindowsCarryKindAndLength(t *testing.T) {
	cl := parseClaudeStatusline(fixture(t, "claude-statusline.observation.json"), time.Unix(1790346889, 0))
	if len(cl.Windows) != 2 || cl.Windows[0].Kind != "five_hour" || cl.Windows[0].Length != 5*time.Hour ||
		cl.Windows[1].Kind != "seven_day" || cl.Windows[1].Length != 7*24*time.Hour {
		t.Errorf("claude windows = %+v", cl.Windows)
	}
	agy := parseAgyStatusline(fixture(t, "agy-statusline.observation.json"), time.Unix(1795470000, 0))
	if len(agy.Windows) != 2 || agy.Windows[0].Length != 5*time.Hour || agy.Windows[1].Kind != "weekly" || agy.Windows[1].Length != 7*24*time.Hour {
		t.Errorf("agy windows = %+v", agy.Windows)
	}
	cx := parseCodexRollout(fixture(t, "codex-rollout.jsonl"))
	if len(cx.Windows) != 1 || cx.Windows[0].Kind != "weekly" || cx.Windows[0].Length != 7*24*time.Hour {
		t.Errorf("codex windows = %+v", cx.Windows)
	}
}

// A window with no reset time is an empty reading. Counted, it read as a
// window that had already reset: 100% headroom nobody measured. It is
// dropped, and a reading left with no windows is unread.
func TestEmptyQuotaReadingIsUnreadNotAFreshWindow(t *testing.T) {
	now := time.Unix(1790350000, 0)
	for name, r := range map[string]*quotaReading{
		"claude window without fields": parseClaudeStatusline([]byte(`{"payload":{"rate_limits":{"five_hour":{},"seven_day":{"used_percentage":0}}}}`), now),
		"codex window without reset":   parseCodexRollout([]byte(`{"timestamp":"2026-09-25T12:01:00Z","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":0,"window_minutes":10080}}}}`)),
		"agy window without reset":     parseAgyStatusline([]byte(`{"snapshot":{"windows":[{"kind":"weekly","used_percent":0}]}}`), now),
		// A reset time without usage is no measurement either: reading it as
		// 0% used would be full headroom nobody measured.
		"claude window without usage": parseClaudeStatusline([]byte(`{"payload":{"rate_limits":{"five_hour":{"resets_at":1790360000},"seven_day":{"used_percentage":null,"resets_at":1790900000}}}}`), now),
		"codex window without usage":  parseCodexRollout([]byte(`{"timestamp":"2026-09-25T12:01:00Z","payload":{"type":"token_count","rate_limits":{"primary":{"window_minutes":300,"resets_at":1790360000},"secondary":{"used_percent":null,"window_minutes":10080,"resets_at":1790900000}}}}`)),
		"agy window without usage":    parseAgyStatusline([]byte(`{"snapshot":{"windows":[{"kind":"weekly","resets_at":1790900000}]}}`), now),
	} {
		if r == nil || len(r.Windows) != 0 {
			t.Errorf("%s: windows = %+v, want none", name, r)
			continue
		}
		if _, ok := headroom(r, now); ok {
			t.Errorf("%s: an empty reading has headroom", name)
		}
		if p := snapshotProvider(r, now); p != nil {
			t.Errorf("%s: snapshot = %+v, want no reading", name, p)
		}
		if b := buildQuotaBudget("claude", snapshotProvider(r, now), quotaMaxAge, now, time.UTC); b.Status != quotaBudgetUnread || b.counted() {
			t.Errorf("%s: budget = %+v, want unread", name, b)
		}
	}
	// A measured 0% with a reset is a real, fresh window and stays.
	for name, r := range map[string]*quotaReading{
		"claude": parseClaudeStatusline([]byte(`{"payload":{"rate_limits":{"five_hour":{"used_percentage":0,"resets_at":1790360000}}}}`), now),
		"codex":  parseCodexRollout([]byte(`{"timestamp":"2026-09-25T12:01:00Z","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":0,"window_minutes":300,"resets_at":1790360000}}}}`)),
	} {
		if r == nil || len(r.Windows) != 1 || r.Windows[0].Used != 0 {
			t.Errorf("%s measured 0%%: windows = %+v, want one at 0%% used", name, r)
		}
	}
}

// Missing and stale readings are unread: no headroom, no pace, no warning,
// and nothing in the budget counts them.
func TestUnreadQuotaIsNotHeadroom(t *testing.T) {
	now := time.Date(2026, 12, 19, 17, 0, 0, 0, time.UTC)
	resets := time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC)
	stale := &quotaReading{At: now.Add(-7 * time.Hour), Windows: []quotaWindow{{Kind: "seven_day", Length: 7 * 24 * time.Hour, Used: 10, ResetsAt: resets}}}
	snap := &quotaSnapshot{GeneratedAt: now, Antigravity: snapshotProvider(stale, now)}
	if snap.Antigravity == nil || snap.Antigravity.Fresh || snap.Antigravity.HeadroomPct != nil || len(snap.Antigravity.Windows) != 0 || snap.Antigravity.ExhaustsAt != nil {
		t.Fatalf("stale snapshot = %+v, want present, unfresh, no headroom and no pace", snap.Antigravity)
	}
	bs := quotaBudgets(snap, quotaMaxAge, now, time.UTC)
	for _, b := range bs {
		if b.Status != quotaBudgetUnread || b.counted() || b.HeadroomPct != nil || b.warning(now, time.UTC) != "" {
			t.Errorf("%s = %+v, want unread with no headroom", b.Name, b)
		}
	}
	if bs[0].UnreadReason != quotaUnreadStale || bs[1].UnreadReason != quotaUnreadNoReading {
		t.Errorf("unread reasons = %q, %q", bs[0].UnreadReason, bs[1].UnreadReason)
	}
	if !strings.Contains(bs[0].Summary, "unread (stale: last reading 7h ago); not counted as headroom") {
		t.Errorf("stale summary = %q", bs[0].Summary)
	}
	// A snapshot fresh when written but stale by now is unread by now.
	fresh := &quotaReading{At: now.Add(-time.Hour), Windows: stale.Windows}
	p := snapshotProvider(fresh, now)
	if b := buildQuotaBudget("claude", p, quotaMaxAge, now.Add(6*time.Hour), time.UTC); b.Status != quotaBudgetUnread {
		t.Errorf("aged reading = %+v, want unread", b)
	}
}

// The pace is the average burn since the window opened: ahead of the
// elapsed share of the window, it runs dry before the reset.
func TestWindowPaceProjectsExhaustion(t *testing.T) {
	week := 7 * 24 * time.Hour
	resets := time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC) // a Wednesday
	start := resets.Add(-week)
	at := start.Add(84 * time.Hour) // half the week gone
	cases := []struct {
		name  string
		used  float64
		known bool
		dry   time.Time
	}{
		{"ahead of pace runs dry before the reset", 80, true, start.Add(105 * time.Hour)},
		{"on pace lasts the window", 40, true, time.Time{}},
		{"nothing used never runs dry", 0, true, time.Time{}},
		{"spent is out now", 100, true, at},
	}
	for _, c := range cases {
		p := windowPace(quotaWindow{Kind: "seven_day", Length: week, Used: c.used, ResetsAt: resets}, at)
		if p.Known != c.known || !p.ExhaustsAt.Equal(c.dry) {
			t.Errorf("%s: pace = %+v, want known %v dry %v", c.name, p, c.known, c.dry)
		}
	}
	// Too early in the window to say anything.
	if p := windowPace(quotaWindow{Kind: "seven_day", Length: week, Used: 5, ResetsAt: resets}, start.Add(2*time.Hour)); p.Known || !p.ExhaustsAt.IsZero() {
		t.Errorf("early pace = %+v, want unknown", p)
	}
	// No known length: no pace.
	if p := windowPace(quotaWindow{Used: 90, ResetsAt: resets}, at); p.Known || !p.ExhaustsAt.IsZero() {
		t.Errorf("lengthless pace = %+v", p)
	}
}

// The snapshot carries the projection, the human surfaces say it in plain
// words, and --json carries the numbers.
func TestQuotaBudgetSaysWhenItRunsOut(t *testing.T) {
	resets := time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC) // Wednesday
	at := resets.Add(-7*24*time.Hour + 84*time.Hour)        // Saturday 17:00
	now := at.Add(time.Hour)
	r := &quotaReading{At: at, Windows: []quotaWindow{
		{Kind: "five_hour", Length: 5 * time.Hour, Used: 10, ResetsAt: at.Add(4 * time.Hour)},
		{Kind: "seven_day", Length: 7 * 24 * time.Hour, Used: 80, ResetsAt: resets},
	}}
	p := snapshotProvider(r, now)
	want := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC) // start + 105h
	if p.ExhaustsAt == nil || !p.ExhaustsAt.Equal(want) || p.ExhaustsWindow != "weekly" || p.ExhaustedUntil == nil || !p.ExhaustedUntil.Equal(resets) {
		t.Fatalf("snapshot projection = %+v", p)
	}
	if len(p.Windows) != 2 || p.Windows[1].BurnPctPerHour == nil || *p.Windows[1].BurnPctPerHour != 0.952 || *p.Windows[1].ElapsedPct != 50 {
		t.Errorf("windows = %+v", p.Windows)
	}
	b := buildQuotaBudget("claude", p, quotaMaxAge, now, time.UTC)
	if b.Status != quotaBudgetRunsDry || b.ExhaustsAt == nil || !b.ExhaustsAt.Equal(want) || b.DrySeconds != int64(resets.Sub(want)/time.Second) || b.Window != "weekly" {
		t.Fatalf("budget = %+v", b)
	}
	if got := b.warning(now, time.UTC); got != "claude quota runs out tomorrow 14:00 at this pace (weekly window resets Wednesday 05:00)" {
		t.Errorf("warning = %q", got)
	}
	if !strings.Contains(b.Summary, "claude: 20% left, read 1h ago; at this pace it runs out tomorrow 14:00, 2d15h before its weekly window resets Wednesday 05:00") {
		t.Errorf("summary = %q", b.Summary)
	}
	// On pace: no warning.
	r.Windows[1].Used = 40
	if b := buildQuotaBudget("claude", snapshotProvider(r, now), quotaMaxAge, now, time.UTC); b.Status != quotaBudgetOnPace || b.warning(now, time.UTC) != "" || !strings.Contains(b.Summary, "on pace for its weekly window") {
		t.Errorf("on pace = %+v", b)
	}
}

// The warning fires once per provider window, while there is still time,
// and only for windows long enough to matter.
func TestAlertQuotaBudgetFiresOnce(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	resets := time.Now().Add(72 * time.Hour).Truncate(time.Second)
	start := resets.Add(-7 * 24 * time.Hour)
	at := start.Add(96 * time.Hour)
	now := at.Add(time.Minute)
	r := &quotaReading{At: at, Windows: []quotaWindow{{Kind: "seven_day", Length: 7 * 24 * time.Hour, Used: 90, ResetsAt: resets}}}
	snap := &quotaSnapshot{GeneratedAt: now, Claude: snapshotProvider(r, now)}
	var sent []string
	send := func(title, body string) desktopResult {
		sent = append(sent, title+": "+body)
		return desktopResult{"submitted", "test"}
	}
	fired, err := alertQuotaBudget(DesktopConfig{}, snap, now, send)
	if err != nil || len(fired) != 1 || len(sent) != 1 || !strings.Contains(sent[0], "claude quota runs out") {
		t.Fatalf("first alert: fired %v sent %v err %v", fired, sent, err)
	}
	if fired, _ := alertQuotaBudget(DesktopConfig{}, snap, now.Add(time.Minute), send); len(fired) != 0 || len(sent) != 1 {
		t.Errorf("second pass fired again: %v", fired)
	}
	recs, err := readJournal(now.Add(-time.Hour))
	if err != nil || !slices.ContainsFunc(recs, func(r journalRecord) bool { return r.Kind == journalQuotaBudget }) {
		t.Errorf("journal = %+v, %v", recs, err)
	}
	// [desktop] quota = false still journals, without a notification.
	off := false
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if fired, _ := alertQuotaBudget(DesktopConfig{Quota: &off}, snap, now, send); len(fired) != 1 || len(sent) != 1 {
		t.Errorf("quota alerts off: fired %v sent %v", fired, sent)
	}
	// A five-hour window that runs dry comes back the same day: no alert.
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	short := &quotaReading{At: now, Windows: []quotaWindow{{Kind: "five_hour", Length: 5 * time.Hour, Used: 90, ResetsAt: now.Add(3 * time.Hour)}}}
	if fired, _ := alertQuotaBudget(DesktopConfig{}, &quotaSnapshot{Claude: snapshotProvider(short, now)}, now, send); len(fired) != 0 {
		t.Errorf("five-hour window alerted: %v", fired)
	}
	if _, err := os.Stat(filepath.Join(stateDir(), "pi", "quota-alerts.json")); err == nil {
		t.Error("no alert should leave no alert state")
	}
}

// The board strip says it too, and calls the router over budget.
func TestBoardHealthWarnsOverBudget(t *testing.T) {
	now := time.Now()
	resets := now.Add(72 * time.Hour)
	at := resets.Add(-7*24*time.Hour + 96*time.Hour)
	r := &quotaReading{At: at, Windows: []quotaWindow{{Kind: "weekly", Length: 7 * 24 * time.Hour, Used: 60, ResetsAt: resets}}}
	h := buildRouterHealth(boardHealthInputs{routerApplies: true, quota: &quotaSnapshot{GeneratedAt: now, Antigravity: snapshotProvider(r, now)}, router: defaultConfig().routerConfig()}, now)
	if !h.OverBudget || h.Low || h.Stale || len(h.Warnings) != 1 || !strings.Contains(h.Warnings[0], "antigravity quota runs out") {
		t.Errorf("router health = %+v", h)
	}
}

// Seats and the pin, as router.json carries them.
func TestRouterBudgetConfig(t *testing.T) {
	rc := defaultConfig().routerConfig()
	if !rc.Budget.Enabled || rc.Budget.ReservePct != 40 || !slices.Equal(rc.Budget.FrontierRoles, piFrontierRoles) {
		t.Errorf("default budget = %+v", rc.Budget)
	}
	if want := append(slices.Clone(piRoutineModels), rc.WorkerModels...); !slices.Equal(rc.RoutineModels, dedupePiModels(want)) {
		t.Errorf("default routine chain = %v", rc.RoutineModels)
	}
	for role, want := range map[string]string{roleImplementer: "routine", roleReviewer: "frontier", piSeatDesk: "frontier", piSeatCoordinator: "frontier", "triage": "routine"} {
		if got := rc.seat(role); got != want {
			t.Errorf("seat(%s) = %s, want %s", role, got, want)
		}
	}

	// A hand-set worker chain holds routine work too: today's pins keep working.
	cfg := defaultConfig()
	cfg.Agents = map[string]AgentConfig{"pi": {RouterWorkerModels: []string{"acp/claude-sub/opus"}}}
	if got := cfg.routerConfig().RoutineModels; !slices.Equal(got, []string{"acp/claude-sub/opus"}) {
		t.Errorf("hand-set worker chain: routine = %v", got)
	}
	// Explicit routine seats, then the worker chain.
	cfg.Agents = map[string]AgentConfig{"pi": {RouterWorkerModels: []string{"anthropic/claude-opus-5-5"}, RouterRoutineModels: []string{"anthropic/claude-haiku-5-5"}}}
	if got := cfg.routerConfig().RoutineModels; !slices.Equal(got, []string{"anthropic/claude-haiku-5-5", "anthropic/claude-opus-5-5"}) {
		t.Errorf("explicit routine = %v", got)
	}
	// A pin is the whole chain the model check looks at, for every role.
	cfg.Agents = map[string]AgentConfig{"pi": {RouterPin: "acp/claude-sub/opus"}}
	if rc := cfg.routerConfig(); rc.Pin != "acp/claude-sub/opus" || !slices.Equal(rc.modelsFor("worker"), []string{"acp/claude-sub/opus"}) || !slices.Equal(rc.modelsFor("coordinator"), []string{"acp/claude-sub/opus"}) {
		t.Errorf("pin = %+v", rc)
	}
	// Budget off: every seat is frontier.
	off := false
	cfg.Agents = map[string]AgentConfig{"pi": {RouterBudget: &RouterBudgetConfig{Enabled: &off}}}
	if got := cfg.routerConfig().seat(roleImplementer); got != "frontier" {
		t.Errorf("budget off: implementer seat %s", got)
	}

	bad := func(name string, pc AgentConfig, want string) {
		t.Helper()
		c := defaultConfig()
		c.Agents = map[string]AgentConfig{"pi": pc}
		if err := c.validatePiRouter(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", name, err, want)
		}
	}
	reserve := 140.0
	bad("unknown frontier role", AgentConfig{RouterBudget: &RouterBudgetConfig{FrontierRoles: []string{"reviewr"}}}, `unknown role "reviewr"`)
	bad("reserve out of range", AgentConfig{RouterBudget: &RouterBudgetConfig{Reserve: &reserve}}, "reserve 140")
	bad("pin not a model", AgentConfig{RouterPin: "opus"}, "router_pin")
	bad("empty routine chain", AgentConfig{RouterRoutineModels: []string{}}, "router_routine_models")
	other := defaultConfig()
	other.Agents = map[string]AgentConfig{"claude": {RouterPin: "anthropic/claude-opus-5-5"}}
	if err := other.validatePiRouter(); err == nil {
		t.Error("router_pin on a non-pi agent should fail")
	}
	good := defaultConfig()
	good.Roles = map[string]RoleConfig{"triage": {}}
	good.Agents = map[string]AgentConfig{"pi": {RouterBudget: &RouterBudgetConfig{FrontierRoles: []string{"triage", "desk"}}}}
	if err := good.validatePiRouter(); err != nil {
		t.Errorf("custom frontier role: %v", err)
	}
}

// `router pin` and `router unpin` edit config.toml in place and sync
// router.json; a pin shows in status.
func TestRouterPinUnpin(t *testing.T) {
	cfgDir, stDir, home := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", stDir)
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	cfgPath := filepath.Join(cfgDir, "config.toml")
	initial := "repo = \"/tmp/test-repo\"\n\n[agents.pi]\n# keep me\nrouter_threshold = 20\n"
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var out bytes.Buffer
	if err := routerPin("not-a-model", now, &out); err == nil {
		t.Fatal("pinned an invalid model")
	}
	if err := routerPin("acp/claude-sub/opus", now, &out); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(got), "# keep me") || !strings.Contains(string(got), `router_pin = "acp/claude-sub/opus"`) {
		t.Errorf("pinned config.toml:\n%s", got)
	}
	router, _ := os.ReadFile(piRouterConfigPath())
	if !strings.Contains(string(router), `"pin": "acp/claude-sub/opus"`) {
		t.Errorf("router.json after pin:\n%s", router)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := routerStatus(cfg, now, &out); err != nil || !strings.Contains(out.String(), "pin:         acp/claude-sub/opus") {
		t.Errorf("status with a pin (%v):\n%s", err, out.String())
	}
	if err := routerPin("", now, &out); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(cfgPath); string(got) != initial {
		t.Errorf("unpin left:\n%q\nwant:\n%q", got, initial)
	}
	// Unpinning with no pin is a no-op.
	if err := routerPin("", now, &out); err != nil {
		t.Errorf("unpin twice: %v", err)
	}
}
