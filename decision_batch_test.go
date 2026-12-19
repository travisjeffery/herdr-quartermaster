package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	_ "time/tzdata" // the daylight-saving test needs a real zone on any machine
)

const (
	batchQuestion = "QUESTION: Retry the flaky job? Recommendation: 1 — it is a known flake.\nOPTIONS:\n1. Retry it\n2. Investigate first\nCLASS: 3 — rerun CI"
	batchFreeText = "QUESTION: Which region should go first?\nCLASS: 2 — config"
	batchCritical = "CRITICAL: this touches billing\nQUESTION: Retry the flaky job?\nOPTIONS:\n1. Retry it\n2. Investigate first\nCLASS: 3 — rerun CI"
	batchRun      = "RUN: ./scripts/rotate-keys.sh\nThe keys expire tonight.\nCLASS: 3 — rotate"
	batchNoClass  = "QUESTION: Retry the flaky job?\nOPTIONS:\n1. Retry it\n2. Investigate first"
	batchClass8   = "QUESTION: Ship to production?\nOPTIONS:\n1. Ship\n2. Hold\nCLASS: 8 — production"
	batchPasskey  = "QUESTION: Ship it?\nTap passkey revision: 0123456789abcdef0123456789abcdef\nOPTIONS:\n1. Ship\n2. Hold\nCLASS: 3 — rerun CI"
)

func batchConfig(at ...string) Config {
	cfg := defaultConfig()
	cfg.Decisions.BatchAt = at
	return cfg
}

func needsMeTask(id, notes string) Task {
	return Task{ID: id, Title: "Task " + id, Status: StatusNeedsMe, Notes: notes}
}

func idleThread(b Task) Thread {
	a := &Agent{Name: b.ID, Kind: "claude", Status: "idle", PaneID: "w1:p1", Seq: 1}
	return Thread{Task: b, Agent: a}
}

func setupBatchEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	st := filepath.Join(dir, "state")
	cfgDir := filepath.Join(dir, "config")
	for _, d := range []string{st, cfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("QUARTERMASTER_STATE_DIR", st)
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	return cfgDir
}

func TestDecisionBatchConfigValidation(t *testing.T) {
	seven, zero, neg, eight, nine := 7, 0, -1, 8, 9
	for _, tc := range []struct {
		cfg DecisionsConfig
		ok  bool
	}{
		{DecisionsConfig{}, true},
		{DecisionsConfig{BatchAt: []string{"07:30"}}, true},
		{DecisionsConfig{BatchAt: []string{"00:00", "12:00", "23:59"}, BatchMaxClass: &seven}, true},
		{DecisionsConfig{BatchAt: []string{"07:30"}, BatchMaxClass: &zero}, true},
		// Not 24-hour HH:MM.
		{DecisionsConfig{BatchAt: []string{"7:30"}}, false},
		{DecisionsConfig{BatchAt: []string{"24:00"}}, false},
		{DecisionsConfig{BatchAt: []string{"07:60"}}, false},
		{DecisionsConfig{BatchAt: []string{"0730"}}, false},
		{DecisionsConfig{BatchAt: []string{"07:30 "}}, false},
		{DecisionsConfig{BatchAt: []string{"7:30pm"}}, false},
		{DecisionsConfig{BatchAt: []string{""}}, false},
		// A duplicate time.
		{DecisionsConfig{BatchAt: []string{"07:30", "17:00", "07:30"}}, false},
		// batch_max_class outside 0..7.
		{DecisionsConfig{BatchAt: []string{"07:30"}, BatchMaxClass: &neg}, false},
		{DecisionsConfig{BatchAt: []string{"07:30"}, BatchMaxClass: &eight}, false},
		{DecisionsConfig{BatchAt: []string{"07:30"}, BatchMaxClass: &nine}, false},
	} {
		if err := tc.cfg.validate(); (err == nil) != tc.ok {
			t.Errorf("%+v: err %v, want ok=%v", tc.cfg, err, tc.ok)
		}
	}
	d := defaultConfig().Decisions
	if d.batchEnabled() || d.batchMaxClass() != 7 {
		t.Fatalf("batches are on by default or the default limit moved: %+v", d)
	}
	// Off, the ticker hook does nothing at all.
	if err := decisionBatchTickHook(Ticker{cfg: defaultConfig()}, tickPass{Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestDecisionBatchConfigLoadsFromTOML(t *testing.T) {
	cfgDir := setupBatchEnv(t)
	write := func(body string) {
		t.Helper()
		body = "repo = " + strconv.Quote(t.TempDir()) + "\n" + body
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("[decisions]\nbatch_at = [\"07:30\", \"16:00\"]\nbatch_max_class = 5\n")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Decisions; len(got.BatchAt) != 2 || got.BatchAt[1] != "16:00" || got.batchMaxClass() != 5 {
		t.Fatalf("[decisions] = %+v", got)
	}
	for _, bad := range []string{
		"[decisions]\nbatch_at = [\"7:30\"]\n",
		"[decisions]\nbatch_at = [\"07:30\", \"07:30\"]\n",
		"[decisions]\nbatch_at = [\"07:30\"]\nbatch_max_class = 8\n",
		"[decisions]\nbatch_at = [\"07:30\"]\nbatch_max_class = -1\n",
	} {
		write(bad)
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "[decisions] batch_") {
			t.Errorf("%q loaded: %v", bad, err)
		}
	}
}

func TestDecisionBatchHeldIsOnlyARoutineClassedQuestion(t *testing.T) {
	dc := batchConfig("07:30").Decisions
	three := 3
	low := dc
	low.BatchMaxClass = &three
	for _, tc := range []struct {
		name     string
		dc       DecisionsConfig
		b        Task
		approval bool
		held     bool
	}{
		{"structured, class 3", dc, needsMeTask("t-1", batchQuestion), false, true},
		{"free text, class 2", dc, needsMeTask("t-1", batchFreeText), false, true},
		{"batches off", DecisionsConfig{}, needsMeTask("t-1", batchQuestion), false, false},
		{"not needs_me", dc, Task{ID: "t-1", Status: StatusInProgress, Notes: batchQuestion}, false, false},
		{"CRITICAL", dc, needsMeTask("t-1", batchCritical), false, false},
		{"RUN:", dc, needsMeTask("t-1", batchRun), false, false},
		{"approval prompt", dc, needsMeTask("t-1", batchQuestion), true, false},
		{"no CLASS line", dc, needsMeTask("t-1", batchNoClass), false, false},
		{"class 8", dc, needsMeTask("t-1", batchClass8), false, false},
		{"class above batch_max_class", low, needsMeTask("t-1", strings.Replace(batchQuestion, "CLASS: 3", "CLASS: 4", 1)), false, false},
		{"class at batch_max_class", low, needsMeTask("t-1", batchQuestion), false, true},
		{"passkey", dc, needsMeTask("t-1", batchPasskey), false, false},
		{"no question at all", dc, needsMeTask("t-1", ""), false, false},
	} {
		if _, held := heldDecision(tc.dc, tc.b, tc.approval); held != tc.held {
			t.Errorf("%s: held = %v, want %v", tc.name, held, tc.held)
		}
	}
	if q, _ := parseNeedsMeQuestion(batchPasskey); !q.requiresPasskey() {
		t.Fatal("the passkey fixture does not require a passkey")
	}
}

func TestDecisionBatchOffLeavesThreadsAsTheyAre(t *testing.T) {
	threads := []Thread{idleThread(needsMeTask("t-1", batchQuestion)), idleThread(needsMeTask("t-2", batchCritical))}
	got := decisionBatchPushable(defaultConfig(), threads)
	if len(got) != 2 || &got[0] != &threads[0] {
		t.Fatal("with batch_at empty the alert threads must be passed through untouched")
	}
	got = decisionBatchPushable(batchConfig("07:30"), threads)
	if len(got) != 1 || got[0].Task.ID != "t-2" {
		t.Fatalf("pushable = %+v", got)
	}
}

// batchSinks is a webhook server recording what each path received.
type batchSinks struct {
	mu  sync.Mutex
	got map[string][]NotifyEnvelope
	srv *httptest.Server
}

func newBatchSinks(t *testing.T) *batchSinks {
	t.Helper()
	s := &batchSinks{got: map[string][]NotifyEnvelope{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev NotifyEnvelope
		_ = json.NewDecoder(r.Body).Decode(&ev)
		s.mu.Lock()
		s.got[r.URL.Path] = append(s.got[r.URL.Path], ev)
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *batchSinks) events(path string) []NotifyEnvelope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]NotifyEnvelope(nil), s.got[path]...)
}

// configure adds two webhooks: /all (every event) and /merged (pr_merged
// only, so it never hears a decision).
func (s *batchSinks) configure(cfg *Config) {
	cfg.Notify = NotifyConfig{Webhooks: []NotifyWebhookConfig{
		{Name: "all", URL: s.srv.URL + "/all", CooldownSeconds: intPtr(0)},
		{Name: "merged", URL: s.srv.URL + "/merged", Events: []string{"pr_merged"}, CooldownSeconds: intPtr(0)},
	}}
}

// pushPass runs what a ticker pass runs for alerts: the hold filter, then
// the desktop and notify reconciles.
func pushPass(t *testing.T, cfg Config, threads []Thread, now time.Time, desktop *[]string) {
	t.Helper()
	push := decisionBatchPushable(cfg, threads)
	if err := reconcileDesktopWith(push, nil, cfg.Desktop, now, func(title, body string) desktopResult {
		*desktop = append(*desktop, title+" | "+body)
		return desktopResult{State: "submitted"}
	}); err != nil {
		t.Fatal(err)
	}
	env := liveNotifyEnv(cfg, nil)
	env.now = func() time.Time { return now }
	if err := reconcileNotifyWith(context.Background(), cfg, env, push, nil, now, nil); err != nil {
		t.Fatal(err)
	}
}

func TestDecisionBatchHeldQuestionRaisesNoAlertAndUrgentOnesPush(t *testing.T) {
	setupBatchEnv(t)
	sinks := newBatchSinks(t)
	cfg := batchConfig("07:30")
	sinks.configure(&cfg)
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	var desktop []string

	held := idleThread(needsMeTask("t-held", batchQuestion))
	pushPass(t, cfg, []Thread{held}, now, &desktop)
	if len(desktop) != 0 || len(sinks.events("/all")) != 0 {
		t.Fatalf("a held question alerted: desktop %q, sink %+v", desktop, sinks.events("/all"))
	}
	j, err := loadDesktop()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := j.Items["t-held"]; ok {
		t.Fatal("a held question has a desktop receipt")
	}
	st, err := loadNotifyStatus()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Episodes["t-held"]; ok {
		t.Fatal("a held question has a notify episode")
	}
	if feed, _, _ := loadNotifyFeedFile(); len(feed.Events) != 0 {
		t.Fatalf("a held question reached the event feed: %+v", feed.Events)
	}

	// Each of these pushes at once, on the same pass, next to a held one.
	prompted := idleThread(needsMeTask("t-prompt", batchQuestion))
	prompted.Agent.Status = "blocked"
	prompted.Prompt = &ApprovalPrompt{Lines: []string{"Bash command", "rm -rf build"}, Options: []PromptOption{{Number: 1, Label: "Yes"}}}
	urgent := []Thread{
		idleThread(needsMeTask("t-critical", batchCritical)),
		idleThread(needsMeTask("t-run", batchRun)),
		prompted,
		idleThread(needsMeTask("t-class8", batchClass8)),
		idleThread(needsMeTask("t-noclass", batchNoClass)),
	}
	low := cfg
	three := 3
	low.Decisions.BatchMaxClass = &three
	for i, th := range urgent {
		desktop = nil
		at := now.Add(time.Duration(i+1) * time.Hour) // past the desktop cooldown
		pushPass(t, cfg, []Thread{held, th}, at, &desktop)
		if len(desktop) != 1 || !strings.Contains(desktop[0], th.Task.ID) && !strings.Contains(desktop[0], "worker attention") && !strings.Contains(desktop[0], "needs_me") {
			t.Errorf("%s: desktop = %q", th.Task.ID, desktop)
		}
		evs := sinks.events("/all")
		last := evs[len(evs)-1]
		if len(evs) != i+1 || len(last.Items) != 1 || last.Items[0].Task != th.Task.ID {
			t.Errorf("%s: sink got %+v", th.Task.ID, evs)
		}
	}
	// A class above a lowered batch_max_class pushes too.
	desktop = nil
	four := idleThread(needsMeTask("t-class4", strings.Replace(batchQuestion, "CLASS: 3", "CLASS: 4", 1)))
	pushPass(t, low, []Thread{held, four}, now.Add(10*time.Hour), &desktop)
	if len(desktop) != 1 {
		t.Fatalf("class 4 over batch_max_class 3: desktop %q", desktop)
	}
	if evs := sinks.events("/all"); evs[len(evs)-1].Items[0].Task != "t-class4" {
		t.Fatalf("class 4 over batch_max_class 3: sink %+v", evs)
	}
	for _, ev := range sinks.events("/all") {
		for _, it := range ev.Items {
			if it.Task == "t-held" {
				t.Fatalf("the held question was pushed: %+v", ev)
			}
		}
	}
	if len(sinks.events("/merged")) != 0 {
		t.Fatal("a pr_merged-only sink heard a decision")
	}
}

func TestDecisionBatchReclassifiedUpwardPushesOnTheNextPass(t *testing.T) {
	setupBatchEnv(t)
	sinks := newBatchSinks(t)
	cfg := batchConfig("07:30")
	sinks.configure(&cfg)
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	var desktop []string

	b := needsMeTask("t-1", batchQuestion)
	pushPass(t, cfg, []Thread{idleThread(b)}, now, &desktop)
	if len(desktop) != 0 || len(sinks.events("/all")) != 0 {
		t.Fatal("held question alerted")
	}
	b.Notes = strings.Replace(batchQuestion, "CLASS: 3 — rerun CI", "CLASS: 8 — production", 1)
	pushPass(t, cfg, []Thread{idleThread(b)}, now.Add(time.Minute), &desktop)
	if len(desktop) != 1 || len(sinks.events("/all")) != 1 {
		t.Fatalf("reclassified upward: desktop %q, sink %+v", desktop, sinks.events("/all"))
	}

	// A held question that gains a CRITICAL: line pushes too.
	c := needsMeTask("t-2", batchQuestion)
	pushPass(t, cfg, []Thread{idleThread(b), idleThread(c)}, now.Add(time.Hour), &desktop)
	if len(sinks.events("/all")) != 1 {
		t.Fatal("held question alerted")
	}
	c.Notes = batchCritical
	pushPass(t, cfg, []Thread{idleThread(b), idleThread(c)}, now.Add(2*time.Hour), &desktop)
	if evs := sinks.events("/all"); len(evs) != 2 || evs[1].Items[0].Task != "t-2" {
		t.Fatalf("CRITICAL added: sink %+v", evs)
	}
}

// batchRunner drives runDecisionBatch with a fake desktop and the batch sinks.
type batchRunner struct {
	t       *testing.T
	cfg     Config
	desktop []string
}

func (r *batchRunner) pass(threads []Thread, all []Task, now time.Time) bool {
	r.t.Helper()
	env := decisionBatchEnv{
		cfg:     r.cfg,
		notify:  liveNotifyEnv(r.cfg, nil),
		snoozes: func() SnoozeState { return SnoozeState{} },
		desktop: func(title, body string) desktopResult {
			r.desktop = append(r.desktop, title+" | "+body)
			return desktopResult{State: "submitted"}
		},
	}
	env.notify.now = func() time.Time { return now }
	sent, err := runDecisionBatch(env, threads, all, now)
	if err != nil {
		r.t.Fatal(err)
	}
	return sent
}

func TestDecisionBatchSendsOncePerSinkAndNeverTwice(t *testing.T) {
	setupBatchEnv(t)
	sinks := newBatchSinks(t)
	cfg := batchConfig("07:30")
	sinks.configure(&cfg)
	loc := time.FixedZone("operator", -5*3600)
	day := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, loc) }
	r := &batchRunner{t: t, cfg: cfg}

	held := needsMeTask("t-held", batchQuestion)
	urgent := needsMeTask("t-urgent", batchCritical)
	threads := []Thread{idleThread(held), idleThread(urgent)}

	// First sight is a baseline: the 07:30 already past today is not a
	// missed batch.
	if r.pass(threads, nil, day(19, 6, 0)) {
		t.Fatal("first sight sent a batch")
	}
	v := loadDecisionBatchView(cfg.Decisions, day(19, 6, 0))
	if at, ok := v.heldUntil(held, false); !ok || !at.Equal(day(19, 7, 30)) {
		t.Fatalf("held until %v %v, want 07:30 today", at, ok)
	}
	if r.pass(threads, nil, day(19, 7, 29)) {
		t.Fatal("sent before the batch time")
	}
	// A step decided without the operator since the last batch.
	held.Notes = "AUTO: [worker L6 C2] pushed branch\n" + batchQuestion
	threads[0] = idleThread(held)
	if !r.pass(threads, nil, day(19, 7, 30)) {
		t.Fatal("no batch at 07:30")
	}
	all, merged := sinks.events("/all"), sinks.events("/merged")
	if len(all) != 1 || len(merged) != 0 || len(r.desktop) != 1 {
		t.Fatalf("one batch per sink: all %+v, merged %+v, desktop %q", all, merged, r.desktop)
	}
	ev := all[0]
	if ev.Event != decisionBatchEvent || !strings.Contains(ev.Body, "2 decisions waiting on you, highest class 3 (1 new in this batch)") ||
		!strings.Contains(ev.Body, "1 step decided without you since the last batch") || len(ev.Items) != 1 || ev.Items[0].Task != "t-held" {
		t.Fatalf("batch envelope = %+v", ev)
	}
	if !strings.Contains(r.desktop[0], "decision batch 07:30") || !strings.Contains(r.desktop[0], "2 decisions waiting") {
		t.Fatalf("desktop batch = %q", r.desktop[0])
	}
	feed, _, err := loadNotifyFeedFile()
	if err != nil || len(feed.Events) != 1 || feed.Events[0].Event != decisionBatchEvent {
		t.Fatalf("feed = %+v, %v", feed.Events, err)
	}

	// The same time is not sent again: on the next pass, or after a restart
	// (a fresh runner reads the same state).
	if r.pass(threads, nil, day(19, 7, 31)) {
		t.Fatal("07:30 sent twice")
	}
	restarted := &batchRunner{t: t, cfg: cfg}
	if restarted.pass(threads, nil, day(19, 9, 0)) {
		t.Fatal("07:30 sent again after a restart")
	}
	// Delivered, it is not held any more on the pull surfaces, and it is
	// still not pushed one by one.
	v = loadDecisionBatchView(cfg.Decisions, day(19, 9, 0))
	if _, ok := v.heldUntil(held, false); ok {
		t.Fatal("a delivered question still shows held until")
	}
	if got := decisionBatchPushable(cfg, threads); len(got) != 1 || got[0].Task.ID != "t-urgent" {
		t.Fatalf("a delivered question would be pushed: %+v", got)
	}

	// Asked after the batch, a question waits for the next one.
	later := needsMeTask("t-later", batchFreeText)
	threads = append(threads, idleThread(later))
	if at, ok := v.heldUntil(later, false); !ok || !at.Equal(day(20, 7, 30)) {
		t.Fatalf("asked after the batch: held until %v %v, want 07:30 tomorrow", at, ok)
	}

	// The ticker is down over the next 07:30: it is delivered once on the
	// first pass after it.
	v = loadDecisionBatchView(cfg.Decisions, day(20, 9, 0))
	if at, ok := v.heldUntil(later, false); !ok || !at.Equal(day(20, 7, 30)) {
		t.Fatalf("missed batch: held until %v %v, want the missed 07:30", at, ok)
	}
	if !r.pass(threads, nil, day(20, 9, 0)) {
		t.Fatal("missed 07:30 not delivered")
	}
	if r.pass(threads, nil, day(20, 9, 1)) {
		t.Fatal("missed 07:30 delivered twice")
	}
	all = sinks.events("/all")
	if len(all) != 2 || !strings.Contains(all[1].Body, "3 decisions waiting on you, highest class 3 (1 new in this batch)") || len(all[1].Items) != 1 || all[1].Items[0].Task != "t-later" {
		t.Fatalf("second batch = %+v", all)
	}

	// Down for three days: one batch, not three.
	if !r.pass(threads, nil, day(24, 12, 0)) || r.pass(threads, nil, day(24, 12, 5)) {
		t.Fatal("several missed times are one batch")
	}
	if n := len(sinks.events("/all")); n != 3 {
		t.Fatalf("batches after a long outage = %d, want 3", n)
	}
}

func TestDecisionBatchEmptyStillSaysSo(t *testing.T) {
	setupBatchEnv(t)
	sinks := newBatchSinks(t)
	cfg := batchConfig("07:30", "16:00")
	sinks.configure(&cfg)
	r := &batchRunner{t: t, cfg: cfg}
	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	r.pass(nil, nil, now)
	if !r.pass(nil, nil, now.Add(8*time.Hour)) {
		t.Fatal("no batch at 16:00")
	}
	evs := sinks.events("/all")
	if len(evs) != 1 || evs[0].Body != "Nothing is waiting on you; 0 steps decided without you since the last batch." || evs[0].Title != "Quartermaster: decision batch 16:00" {
		t.Fatalf("empty batch = %+v", evs)
	}
	if len(r.desktop) != 1 || !strings.Contains(r.desktop[0], "Nothing is waiting on you") {
		t.Fatalf("empty desktop batch = %q", r.desktop)
	}
}

func TestDecisionBatchDaylightSavingDeliversEachSlotOncePerDay(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("a time that does not exist", func(t *testing.T) {
		setupBatchEnv(t)
		r := &batchRunner{t: t, cfg: batchConfig("02:30")}
		r.cfg.Desktop.Enabled = boolPtr(true)
		// 2026-03-08: 02:00 EST jumps to 03:00 EDT, so 02:30 never happens.
		r.pass(nil, nil, time.Date(2026, 3, 7, 12, 0, 0, 0, loc))
		sent := 0
		for _, at := range []time.Time{
			time.Date(2026, 3, 8, 1, 59, 0, 0, loc),
			time.Date(2026, 3, 8, 3, 15, 0, 0, loc),
			time.Date(2026, 3, 8, 3, 30, 0, 0, loc),
			time.Date(2026, 3, 8, 3, 45, 0, 0, loc),
			time.Date(2026, 3, 8, 23, 0, 0, 0, loc),
		} {
			if r.pass(nil, nil, at) {
				sent++
			}
		}
		if sent != 1 {
			t.Fatalf("batches on the spring-forward day = %d, want 1", sent)
		}
	})
	t.Run("a time that happens twice", func(t *testing.T) {
		setupBatchEnv(t)
		r := &batchRunner{t: t, cfg: batchConfig("01:30")}
		// 2026-11-01: 02:00 EDT falls back to 01:00 EST, so 01:30 happens twice.
		r.pass(nil, nil, time.Date(2026, 10, 31, 12, 0, 0, 0, loc))
		firstEDT := time.Date(2026, 11, 1, 5, 31, 0, 0, time.UTC).In(loc)  // 01:31 EDT
		secondEST := time.Date(2026, 11, 1, 6, 31, 0, 0, time.UTC).In(loc) // 01:31 EST
		sent := 0
		for _, at := range []time.Time{firstEDT, firstEDT.Add(10 * time.Minute), secondEST, secondEST.Add(time.Hour)} {
			if r.pass(nil, nil, at) {
				sent++
			}
		}
		if sent != 1 {
			t.Fatalf("batches on the fall-back day = %d, want 1", sent)
		}
		if !r.pass(nil, nil, time.Date(2026, 11, 2, 1, 30, 0, 0, loc)) {
			t.Fatal("the next day's 01:30 was not sent")
		}
	})
}

func TestDecisionBatchPullSurfacesShowHeldUntil(t *testing.T) {
	setupBatchEnv(t)
	cfg := batchConfig("07:30")
	now := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	held := needsMeTask("t-held", batchQuestion)
	crit := needsMeTask("t-crit", batchCritical)
	threads := []Thread{idleThread(held), idleThread(crit)}
	want := time.Date(2026, 12, 19, 7, 30, 0, 0, time.UTC)

	// Catch-up, as the desk and the CLI build it.
	c := catchupFromThreads(cfg, threads, SnoozeState{}, now)
	attachDecisionBatchHoldsFromThreads(cfg.Decisions, &c, threads, now)
	byTask := map[string]CatchupAction{}
	for _, a := range c.Actions {
		byTask[a.Task] = a
	}
	if a := byTask["t-held"]; a.HeldUntil == nil || !a.HeldUntil.Equal(want) {
		t.Fatalf("catch-up held action = %+v", a)
	}
	if a := byTask["t-crit"]; a.HeldUntil != nil {
		t.Fatalf("a CRITICAL question shows held: %+v", a)
	}
	raw, err := catchupJSON(c)
	if err != nil || !strings.Contains(string(raw), `"held_until": "2026-12-19T07:30:00Z"`) {
		t.Fatalf("catch-up JSON lacks held_until: %s %v", raw, err)
	}
	if text := renderCatchup(c); !strings.Contains(text, "held until 07:30 (decision batch)") {
		t.Fatalf("catch-up text lacks held until:\n%s", text)
	}
	in := digestInputs{open: []Task{held, crit}, agents: map[string]Agent{}}
	c2 := catchupFromThreads(cfg, threads, SnoozeState{}, now)
	attachDecisionBatchHoldsFromDigest(cfg, &c2, in, now)
	if n := strings.Count(renderCatchup(c2), "held until"); n != 1 {
		t.Fatalf("CLI catch-up held lines = %d", n)
	}
	off := catchupFromThreads(defaultConfig(), threads, SnoozeState{}, now)
	attachDecisionBatchHoldsFromThreads(defaultConfig().Decisions, &off, threads, now)
	if raw, _ := catchupJSON(off); strings.Contains(string(raw), "held_until") {
		t.Fatal("held_until with batches off")
	}

	// The board's decision queue.
	rows := []boardRow{{task: held, agent: idleThread(held).Agent, group: GroupNeedsYou}, {task: crit, agent: idleThread(crit).Agent, group: GroupNeedsYou}}
	items, _ := buildQueueItems(rows, SnoozeState{}, now, false)
	markQueueHeld(cfg.Decisions, items, now)
	for _, it := range items {
		tag := queueTagSuffix(it, 120)
		if it.row.task.ID == "t-held" && !strings.Contains(tag, "held until 07:30") {
			t.Fatalf("board queue tag = %q", tag)
		}
		if it.row.task.ID == "t-crit" && strings.Contains(tag, "held") {
			t.Fatalf("CRITICAL board queue tag = %q", tag)
		}
	}

	// inbox --questions.
	qs, err := inboxQuestions(inboxQuestionsEnv{
		cfg:     cfg,
		active:  func() ([]Task, error) { return []Task{held, crit}, nil },
		agents:  func(string) ([]Agent, error) { return nil, nil },
		state:   func() TickerState { return TickerState{} },
		snoozes: func() SnoozeState { return SnoozeState{} },
		now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := writeInboxQuestions(&buf, qs, true); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(buf.String(), `"held_until": "2026-12-19T07:30:00Z"`); n != 1 {
		t.Fatalf("inbox --questions JSON held_until count = %d:\n%s", n, buf.String())
	}
	buf.Reset()
	if err := writeInboxQuestions(&buf, qs, false); err != nil || !strings.Contains(buf.String(), "held until") {
		t.Fatalf("inbox --questions text lacks held until: %q %v", buf.String(), err)
	}

	// quartermaster context.
	out, err := renderContextWith(cfg, threads, nil, nil, nil, TickerState{}, nil, now, ContextOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "held until 07:30 (decision batch)") != 1 {
		t.Fatalf("context lacks held until:\n%s", out)
	}
	js, err := renderContextWith(cfg, threads, nil, nil, nil, TickerState{}, nil, now, ContextOptions{JSON: true})
	if err != nil || strings.Count(js, `"held_until"`) != 1 {
		t.Fatalf("context JSON held_until: %v\n%s", err, js)
	}
}

func TestDecisionBatchDeskSnapshotShowsHeldUntil(t *testing.T) {
	setupBatchEnv(t)
	now := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	cfg := batchConfig("07:30")
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	held := needsMeTask("t-held", batchQuestion)
	s := newTestInboxServer(t, cfg, promptEnv{}, &tapInboxEnv{
		active:    func() ([]Task, error) { return []Task{held}, nil },
		agents:    func() ([]Agent, error) { return []Agent{{Name: "t-held", Status: "idle"}}, nil },
		loadState: func() TickerState { return TickerState{} }, loadSnooze: func() SnoozeState { return SnoozeState{} },
	}, "iphone181")
	s.now = func() time.Time { return now }
	rec := backlogRequest(s, http.MethodGet, "/desk.json", url.Values(nil), "application/json")
	var snap inboxSnapshot
	if err := json.NewDecoder(rec.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if snap.Catchup == nil {
		t.Fatal("no catch-up in the desk snapshot")
	}
	for _, a := range snap.Catchup.Actions {
		if a.Task == "t-held" {
			if a.HeldUntil == nil || !a.HeldUntil.Equal(time.Date(2026, 12, 19, 7, 30, 0, 0, time.UTC)) {
				t.Fatalf("desk action = %+v", a)
			}
			return
		}
	}
	t.Fatalf("held question missing from the desk: %+v", snap.Catchup.Actions)
}

func TestDecisionBatchTickerHoldsThenBatches(t *testing.T) {
	dir := fakeTools(t)
	t.Setenv("PATH", dir)
	setupBatchEnv(t)
	write := func(name, script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sinks := newBatchSinks(t)
	tasks := []Task{{ID: "task-batch-1", Title: "Retry CI", Status: StatusNeedsMe, Notes: batchQuestion}}
	data, _ := json.Marshal(tasks)
	t.Setenv("FIXTURE_TASKS", string(data))
	write("tasks-stub", "printf '%s\\n' \"$FIXTURE_TASKS\"\n")
	write("herdr", "printf '{\"result\":{\"agents\":[]}}\\n'\n")

	cfg := batchConfig("07:30")
	cfg.Desktop.Enabled = boolPtr(false)
	sinks.configure(&cfg)
	var logs bytes.Buffer
	ticker := newTicker(cfg, log.New(&logs, "", 0))
	now := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	ticker.now = func() time.Time { return now }
	st := loadState()
	st.LastGH = now
	if err := ticker.once(&st); err != nil {
		t.Fatalf("ticker.once: %v (logs: %s)", err, logs.String())
	}
	if evs := sinks.events("/all"); len(evs) != 0 {
		t.Fatalf("a held question reached a sink: %+v (logs: %s)", evs, logs.String())
	}
	now = time.Date(2026, 12, 19, 7, 30, 0, 0, time.UTC)
	st.LastGH = now
	if err := ticker.once(&st); err != nil {
		t.Fatalf("ticker.once: %v (logs: %s)", err, logs.String())
	}
	evs := sinks.events("/all")
	if len(evs) != 1 || evs[0].Event != decisionBatchEvent || len(evs[0].Items) != 1 || evs[0].Items[0].Task != "task-batch-1" {
		t.Fatalf("ticker batch = %+v (logs: %s)", evs, logs.String())
	}
	now = now.Add(time.Minute)
	st.LastGH = now
	if err := ticker.once(&st); err != nil {
		t.Fatal(err)
	}
	if n := len(sinks.events("/all")); n != 1 {
		t.Fatalf("events after the batch = %d, want 1 (logs: %s)", n, logs.String())
	}
}

func TestDecisionBatchUnreadableStateHoldsNothing(t *testing.T) {
	setupBatchEnv(t)
	t.Cleanup(func() { decisionBatchBroken.Store(false) })
	cfg := batchConfig("07:30")
	threads := []Thread{idleThread(needsMeTask("t-held", batchQuestion))}
	if err := os.MkdirAll(decisionBatchDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(decisionBatchStatePath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := decisionBatchEnv{cfg: cfg, notify: liveNotifyEnv(cfg, nil)}
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	if _, err := runDecisionBatch(env, threads, nil, now); err == nil {
		t.Fatal("an unreadable batch state passed")
	}
	if got := decisionBatchPushable(cfg, threads); len(got) != 1 {
		t.Fatal("a question was held while no batch could go out")
	}
	if err := os.Remove(decisionBatchStatePath()); err != nil {
		t.Fatal(err)
	}
	if _, err := runDecisionBatch(env, threads, nil, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := decisionBatchPushable(cfg, threads); len(got) != 0 {
		t.Fatal("holding did not resume once the state was readable")
	}
}

// On the PostgreSQL store the feed is read back through a projection of the
// event log: the batch event survives it, as GET /events and
// `quartermaster notify events` read it, without becoming an event a sink
// can subscribe to.
func TestDecisionBatchEventInTheFeedOnPostgresStore(t *testing.T) {
	pg := newStorePGTestEnv(t)
	sinks := newBatchSinks(t)
	cfg := pg.cfg
	sinks.configure(&cfg)

	// With batch_at empty, the subscribable events and notify status are
	// as they were before decision batches.
	wantAll := []string{"pr_merged", "pr_green", "pr_ready", "needs_me", "blocked", "worker_blocked", "inbox_runner"}
	if !slices.Equal(notifyAllEvents, wantAll) || len(notifyKnownEvents) != len(wantAll) || notifyKnownEvents[decisionBatchEvent] {
		t.Fatalf("subscribable events changed: all %v, known %v", notifyAllEvents, notifyKnownEvents)
	}
	if err := validateNotifySinkCommon("webhooks", "batch", []string{decisionBatchEvent}, nil, nil, map[string]bool{}); err == nil || !strings.Contains(err.Error(), "unknown event") {
		t.Fatalf("a sink subscribed to %s: %v", decisionBatchEvent, err)
	}
	var status bytes.Buffer
	if err := notifyCmd(cfg, liveNotifyEnv(cfg, nil), []string{"status", "--json"}, &status); err != nil {
		t.Fatal(err)
	}
	var rep NotifyStatusReport
	if err := json.Unmarshal(status.Bytes(), &rep); err != nil {
		t.Fatalf("%v\n%s", err, status.String())
	}
	if len(rep.Sinks) != 2 || !slices.Equal(rep.Sinks[0].Events, wantAll) || !slices.Equal(rep.Sinks[1].Events, []string{"pr_merged"}) {
		t.Fatalf("notify status sinks = %+v", rep.Sinks)
	}
	status.Reset()
	if err := notifyCmd(cfg, liveNotifyEnv(cfg, nil), []string{"status"}, &status); err != nil || strings.Contains(status.String(), decisionBatchEvent) {
		t.Fatalf("notify status mentions %s (%v):\n%s", decisionBatchEvent, err, status.String())
	}

	cfg.Decisions.BatchAt = []string{"07:30"}
	r := &batchRunner{t: t, cfg: cfg}
	threads := []Thread{idleThread(needsMeTask("t-held", batchQuestion))}
	now := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	if r.pass(threads, nil, now) {
		t.Fatal("first sight sent a batch")
	}
	if !r.pass(threads, nil, now.Add(90*time.Minute)) {
		t.Fatal("no batch at 07:30")
	}
	if n := len(sinks.events("/all")); n != 1 {
		t.Fatalf("batches delivered to the all sink = %d, want 1", n)
	}

	for _, args := range [][]string{{"events", "--json"}, {"events", "--event", decisionBatchEvent, "--json"}} {
		var out bytes.Buffer
		if err := notifyCmd(cfg, liveNotifyEnv(cfg, nil), args, &out); err != nil {
			t.Fatalf("notify %v: %v", args, err)
		}
		var resp NotifyEventsResponse
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		if len(resp.Events) != 1 || resp.Events[0].Event != decisionBatchEvent || len(resp.Events[0].Items) != 1 || resp.Events[0].Items[0].Task != "t-held" {
			t.Fatalf("notify %v: feed = %+v", args, resp.Events)
		}
	}
}
