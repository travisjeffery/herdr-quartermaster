package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseClaudeStatusline(t *testing.T) {
	at := time.Unix(1790346889, 0)
	r := parseClaudeStatusline(fixture(t, "claude-statusline.observation.json"), at)
	left, ok := headroom(r, at)
	if !ok || left != 66 {
		t.Fatalf("want 66%% left in the tightest (weekly) window, got %v %v", left, ok)
	}
}

func TestParseAgyStatusline(t *testing.T) {
	fallbackAt := time.Unix(1795470000, 0)
	r := parseAgyStatusline(fixture(t, "agy-statusline.observation.json"), fallbackAt)
	if r == nil || !r.At.Equal(time.Unix(1795474884, 0)) {
		t.Fatalf("want fetched_at_unix timestamp, got %+v", r)
	}
	left, resets, ok := headroomDetail(r, r.At)
	if !ok || left < 94.07 || left > 94.09 {
		t.Fatalf("want ~94.08%% left in the tightest (five_hour) window, got %v %v", left, ok)
	}
	if !resets.Equal(time.Unix(1795485226, 0)) {
		t.Fatalf("want five_hour resets_at, got %v", resets)
	}
	// Falls back to remaining_percent and file modtime when used_percent and fetched_at_unix are absent.
	remOnly := []byte(`{"snapshot":{"windows":[{"kind":"five_hour","remaining_percent":12.5,"resets_at":1795485226}]}}`)
	r2 := parseAgyStatusline(remOnly, fallbackAt)
	if r2 == nil || !r2.At.Equal(fallbackAt) {
		t.Fatalf("fallback modtime: %+v", r2)
	}
	if left, ok := headroom(r2, fallbackAt); !ok || left != 12.5 {
		t.Fatalf("remaining_percent fallback: got %v %v, want 12.5", left, ok)
	}
	if parseAgyStatusline([]byte(`{not json`), fallbackAt) != nil {
		t.Fatal("malformed observation should return nil")
	}
	if r3 := parseAgyStatusline([]byte(`{"snapshot":{"windows":[]}}`), fallbackAt); r3 == nil || len(r3.Windows) != 0 {
		t.Fatalf("empty windows: %+v", r3)
	}
}

func TestParseCodexRolloutTakesTheLatestLimits(t *testing.T) {
	r := parseCodexRollout(fixture(t, "codex-rollout.jsonl"))
	if r == nil || !r.At.Equal(time.Date(2026, 9, 25, 12, 2, 0, 0, time.UTC)) {
		t.Fatalf("want the 12:02 reading, skipping the null one after it: %+v", r)
	}
	if left, ok := headroom(r, r.At); !ok || left != 86 {
		t.Fatalf("got %v %v", left, ok)
	}
	if parseCodexRollout([]byte(`{"type":"session_meta"}`)) != nil {
		t.Fatal("a rollout without limits is no reading")
	}
}

func TestHeadroomCountsAResetWindowAsFull(t *testing.T) {
	now := time.Unix(1790350000, 0)
	r := &quotaReading{At: now.Add(-time.Hour), Windows: []quotaWindow{
		{Used: 95, ResetsAt: now.Add(-time.Minute)},
		{Used: 30, ResetsAt: now.Add(24 * time.Hour)},
	}}
	if left, ok := headroom(r, now); !ok || left != 70 {
		t.Fatalf("got %v %v", left, ok)
	}
}

func TestPickAgent(t *testing.T) {
	now := time.Unix(1790350000, 0)
	reading := func(used float64, age time.Duration) *quotaReading {
		return &quotaReading{At: now.Add(-age), Windows: []quotaWindow{{Used: used, ResetsAt: now.Add(time.Hour)}}}
	}
	cases := []struct {
		name          string
		claude, codex *quotaReading
		want          string
	}{
		{"codex has more left", reading(80, time.Minute), reading(10, time.Minute), "codex"},
		{"claude has more left", reading(10, time.Minute), reading(80, time.Minute), "claude"},
		{"a tie stays on claude", reading(50, time.Minute), reading(50, time.Minute), "claude"},
		{"no codex reading", reading(99, time.Minute), nil, "claude"},
		{"no claude reading", nil, reading(0, time.Minute), "claude"},
		{"stale codex reading", reading(99, time.Minute), reading(0, 7*time.Hour), "claude"},
		{"stale claude reading", reading(99, 7*time.Hour), reading(0, time.Minute), "claude"},
		{"reading with no windows", reading(99, time.Minute), &quotaReading{At: now}, "claude"},
	}
	for _, c := range cases {
		if got := pickAgent(c.claude, c.codex, now); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestParseOmarchyUsage(t *testing.T) {
	fallback := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	live := []byte(`{
		"limitsFetchedAt": 1797899400012,
		"limitsStale": false,
		"limits": [
			{"label": "Session (5-hour)", "title": "Session", "percent": 0.08, "resetsAt": "2026-12-22T00:46:56+00:00"},
			{"label": "Weekly (7-day)", "title": "Weekly", "percent": 0.091, "resetsAt": "2026-12-27T01:19:30+00:00"}
		]
	}`)
	r := parseOmarchyUsage(live, fallback)
	if r == nil || !r.At.Equal(time.UnixMilli(1797899400012)) {
		t.Fatalf("unexpected reading: %+v", r)
	}
	left, ok := headroom(r, r.At)
	if !ok || left < 90.89 || left > 90.91 {
		t.Fatalf("want ~90.9%% left, got %v %v", left, ok)
	}
	stale := []byte(`{"limitsFetchedAt": 1797899400012, "limitsStale": true, "limits": [{"label": "Weekly (7-day)", "percent": 0.08, "resetsAt": "2026-12-27T01:19:30+00:00"}]}`)
	if parseOmarchyUsage(stale, fallback) != nil {
		t.Fatal("limitsStale=true should not be treated as a live reading")
	}
}

func TestParseAgyUsageJSONAndCodexRateLimitsRPC(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 37, 0, 0, time.UTC)
	agyOut := []byte(`{
		"command": {"name": "usage", "data": {"groups": [
			{"name": "Gemini Models", "buckets": [
				{"id": "gemini-weekly", "window": "weekly", "remaining_fraction": 0.91, "reset_time": "2026-12-27T01:19:30Z"},
				{"id": "gemini-5h", "window": "5h", "remaining_fraction": 0.92, "reset_time": "2026-12-22T00:46:56Z"}
			]},
			{"name": "Claude and GPT models", "buckets": [
				{"id": "3p-weekly", "window": "weekly", "remaining_fraction": 1}
			]}
		]}}
	}`)
	ar := parseAgyUsageJSON(agyOut, now)
	if ar == nil || len(ar.Windows) != 2 {
		t.Fatalf("parseAgyUsageJSON = %+v", ar)
	}
	if left, ok := headroom(ar, now); !ok || left != 91 {
		t.Fatalf("agy headroom = %v %v, want 91", left, ok)
	}

	codexLine := []byte(`{"id":2,"result":{"rateLimits":{"primary":{"usedPercent":8,"windowDurationMins":10080,"resetsAt":1798322366},"secondary":null}}}`)
	cr := parseCodexRateLimitsRPC(codexLine, now)
	if cr == nil || len(cr.Windows) != 1 || cr.Windows[0].Kind != "weekly" {
		t.Fatalf("parseCodexRateLimitsRPC = %+v", cr)
	}
	if left, ok := headroom(cr, now); !ok || left != 92 {
		t.Fatalf("codex headroom = %v %v, want 92", left, ok)
	}
}

func TestStaleQuotaSnapshotSourcePast6hThreshold(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	now := time.Date(2026, 12, 22, 0, 35, 0, 0, time.UTC)
	staleAt := now.Add(-(quotaMaxAge + time.Hour))
	snap := quotaSnapshot{GeneratedAt: staleAt}
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(piQuotaSnapshotPath(), b); err != nil {
		t.Fatal(err)
	}
	degraded := degradedSourcesForContext(defaultConfig(), TickerState{}, now)
	if len(degraded) != 1 || degraded[0].Source != SourceQuota || degraded[0].State != SourceStateStale || !degraded[0].BookmarkFrozen {
		t.Fatalf("expected stale quota degraded source, got %+v", degraded)
	}
}
