package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSanitizeSourceErrorRedactsCredentials(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		forbidden []string
		wantParts []string
	}{
		{
			name: "bearer header and github pat",
			raw:  "gh api failed: Authorization: Bearer ghp_SuperSecretToken1234567890 (HTTP 401)",
			forbidden: []string{
				"ghp_SuperSecretToken1234567890",
			},
			wantParts: []string{"gh api failed", "[REDACTED]", "HTTP 401"},
		},
		{
			name: "linear api key and env assignment",
			raw:  "linear api error: LINEAR_API_KEY=lin_api_AbCdEfGhIjKlMnOpQrStUvWxYz rate limited",
			forbidden: []string{
				"lin_api_AbCdEfGhIjKlMnOpQrStUvWxYz",
			},
			wantParts: []string{"linear api error", "[REDACTED]", "rate limited"},
		},
		{
			name: "url basic auth and query token",
			raw:  "GET https://alice:hunter2secret@api.example.com/v1/health?access_token=tok_secret_99&ok=1 failed: 503",
			forbidden: []string{
				"alice:hunter2secret",
				"hunter2secret",
				"tok_secret_99",
			},
			wantParts: []string{"https://[REDACTED]@api.example.com/v1/health", "access_token=[REDACTED]", "ok=1", "503"},
		},
		{
			name: "jwt and x-api-key header and cli flag",
			raw:  "x-api-key: my-super-secret\n--token cli_secret_val\neyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c",
			forbidden: []string{
				"my-super-secret",
				"cli_secret_val",
				"SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c",
				"eyJhbGciOiJIUzI1NiJ9",
			},
			wantParts: []string{"[REDACTED]"},
		},
		{
			name: "json body credentials and quoted bearer and equals cli flag",
			raw:  `{"access_token": "tok_json_secret_1", "api_key": "key_json_secret_2"} Bearer "quoted_bearer_3" --token=flag_eq_4`,
			forbidden: []string{
				"tok_json_secret_1",
				"key_json_secret_2",
				"quoted_bearer_3",
				"flag_eq_4",
			},
			wantParts: []string{"[REDACTED]"},
		},
		{
			name: "ordinary operational error preserved",
			raw:  "gh pr list: exit status 1: HTTP 503 Service Unavailable",
			wantParts: []string{
				"gh pr list: exit status 1: HTTP 503 Service Unavailable",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeSourceError(tc.raw)
			for _, secret := range tc.forbidden {
				if strings.Contains(got, secret) {
					t.Errorf("sanitized error leaked secret %q: %q", secret, got)
				}
			}
			for _, want := range tc.wantParts {
				if !strings.Contains(got, want) {
					t.Errorf("sanitized error %q missing %q", got, want)
				}
			}
		})
	}
}

func TestSourceHealthPersistenceAndRedaction(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t1 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)
	t3 := t2.Add(5 * time.Minute)

	// 1. Initial healthy record persists atomically with mode 0600.
	if err := recordSourceOK(SourceGitHub, t1); err != nil {
		t.Fatalf("recordSourceOK: %v", err)
	}
	fi, err := os.Stat(sourceHealthPath())
	if err != nil {
		t.Fatalf("stat source-health.json: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("source-health.json mode = %o, want 0600", perm)
	}

	// 2. Error with synthetic bearer token persists redacted text and freezes bookmark.
	secretErr := errors.New("Authorization: Bearer ghp_LeakCheck9876543210 failed with HTTP 502")
	if err := recordSourceError(SourceGitHub, secretErr, t2, true); err != nil {
		t.Fatalf("recordSourceError: %v", err)
	}
	rawBytes, err := os.ReadFile(sourceHealthPath())
	if err != nil {
		t.Fatalf("read source-health.json: %v", err)
	}
	if strings.Contains(string(rawBytes), "ghp_LeakCheck9876543210") {
		t.Fatalf("source-health.json persisted raw secret token:\n%s", string(rawBytes))
	}

	store, err := loadSourceHealth()
	if err != nil {
		t.Fatalf("loadSourceHealth: %v", err)
	}
	gh, ok := store.Sources[SourceGitHub]
	if !ok {
		t.Fatalf("missing github source in store: %+v", store)
	}
	if gh.State != SourceStateDegraded || !gh.BookmarkFrozen || gh.ConsecutiveFailures != 1 {
		t.Fatalf("unexpected github degraded state: %+v", gh)
	}
	if gh.LastOKAt == nil || !gh.LastOKAt.Equal(t1) {
		t.Errorf("LastOKAt = %v, want preserved %v", gh.LastOKAt, t1)
	}
	if gh.LastErrorAt == nil || !gh.LastErrorAt.Equal(t2) {
		t.Errorf("LastErrorAt = %v, want %v", gh.LastErrorAt, t2)
	}
	if !strings.Contains(gh.LastError, "[REDACTED]") || !strings.Contains(gh.LastError, "HTTP 502") {
		t.Errorf("LastError = %q, want redacted token and HTTP 502", gh.LastError)
	}

	// 3. Subsequent verified success clears degradation cleanly.
	if err := recordSourceOK(SourceGitHub, t3); err != nil {
		t.Fatalf("recordSourceOK recovery: %v", err)
	}
	store, err = loadSourceHealth()
	if err != nil {
		t.Fatalf("loadSourceHealth after recovery: %v", err)
	}
	gh = store.Sources[SourceGitHub]
	if gh.State != SourceStateHealthy || gh.BookmarkFrozen || gh.ConsecutiveFailures != 0 || gh.LastError != "" || gh.LastErrorAt != nil {
		t.Fatalf("recovery did not clear degradation cleanly: %+v", gh)
	}
	if gh.LastOKAt == nil || !gh.LastOKAt.Equal(t3) {
		t.Errorf("LastOKAt after recovery = %v, want %v", gh.LastOKAt, t3)
	}
}

func TestGitHubPollFailureFreezesWatermarkAndClearsOnRecovery(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	ghRepo := initTestGitRepo(t, "git@github.com:acme/app.git")

	binDir := t.TempDir()
	modeFile := filepath.Join(t.TempDir(), "gh-mode")
	if err := os.WriteFile(modeFile, []byte("fail"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFakeBin := func(name, script string) {
		t.Helper()
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFakeBin("tasks-stub", `echo "[]"`)
	writeFakeBin("herdr", `echo '{"result":{"agents":[]}}'`)
	writeFakeBin("gh", `mode=$(cat "`+modeFile+`")
if [ "$mode" = "fail" ]; then
  echo "Authorization: Bearer ghp_FakeGitHubToken12345 HTTP 503 Service Unavailable" >&2
  exit 1
fi
echo "[]"
`)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	cfg := defaultConfig()
	cfg.Repo = ghRepo
	cfg.Forge = forgeGitHub
	cfg.GHSeconds = 60

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	prevWatermark := now.Add(-5 * time.Minute)
	if err := recordSourceOK(SourceGitHub, prevWatermark); err != nil {
		t.Fatal(err)
	}

	tk := Ticker{
		cfg:   cfg,
		herdr: newHerdr(),
		tasks: Tasks{},
		gh:    GH{repo: cfg.Repo},
		log:   log.New(io.Discard, "", 0),
		now:   func() time.Time { return now },
	}
	st := TickerState{
		Threads: map[string]Snapshot{},
		PRs:     map[string]PR{},
		LastGH:  prevWatermark,
	}

	// Failed GitHub poll must freeze st.LastGH and record degraded health.
	_, _, _, _, _, _, ghRefreshed, err := tk.gatherAll(&st, now)
	if err != nil {
		t.Fatalf("gatherAll on gh error: %v", err)
	}
	if ghRefreshed {
		t.Error("ghRefreshed = true on failed gh poll, want false")
	}
	if !st.LastGH.Equal(prevWatermark) {
		t.Fatalf("st.LastGH advanced on gh error: got %v, want frozen %v", st.LastGH, prevWatermark)
	}
	if !st.LastGHAttempt.Equal(now) {
		t.Errorf("st.LastGHAttempt = %v, want %v", st.LastGHAttempt, now)
	}

	store, err := loadSourceHealth()
	if err != nil {
		t.Fatalf("loadSourceHealth: %v", err)
	}
	gh := store.Sources[SourceGitHub]
	if gh.State != SourceStateDegraded || !gh.BookmarkFrozen || gh.ConsecutiveFailures != 1 {
		t.Fatalf("github source health after error = %+v", gh)
	}
	if strings.Contains(gh.LastError, "ghp_FakeGitHubToken12345") {
		t.Fatalf("github source health leaked bearer token: %q", gh.LastError)
	}
	if !strings.Contains(gh.LastError, "503") {
		t.Errorf("github source health error missing 503 context: %q", gh.LastError)
	}

	// Context renders degraded_sources in both text and JSON while degraded.
	ctxText := renderContext(cfg, nil, nil, nil, nil, st, nil, now)
	if !strings.Contains(ctxText, "## Degraded sources") || !strings.Contains(ctxText, "github") || !strings.Contains(ctxText, "bookmark frozen") {
		t.Fatalf("context text missing degraded github section:\n%s", ctxText)
	}
	if strings.Contains(ctxText, "ghp_FakeGitHubToken12345") {
		t.Fatalf("context text leaked bearer token:\n%s", ctxText)
	}

	// Subsequent verified successful poll advances st.LastGH and clears degradation.
	if err := os.WriteFile(modeFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	recoverAt := now.Add(2 * time.Minute)
	tk.now = func() time.Time { return recoverAt }
	_, _, _, _, _, _, ghRefreshed, err = tk.gatherAll(&st, recoverAt)
	if err != nil {
		t.Fatalf("gatherAll on recovery: %v", err)
	}
	if !ghRefreshed {
		t.Error("ghRefreshed = false on recovery, want true")
	}
	if !st.LastGH.Equal(recoverAt) {
		t.Fatalf("st.LastGH after recovery = %v, want %v", st.LastGH, recoverAt)
	}
	ctxRecovered := renderContext(cfg, nil, nil, nil, nil, st, nil, recoverAt)
	if strings.Contains(ctxRecovered, "## Degraded sources") {
		t.Fatalf("context still rendered degraded sources after recovery:\n%s", ctxRecovered)
	}
}

func TestLinearPollFailureFreezesWatermarkAndClearsOnRecovery(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Tracker = trackerLinear
	cfg.LinearPrefixes = []string{"ENG"}

	t0 := time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC)
	prevWatermark := t0.Add(-10 * time.Minute)
	if err := recordSourceOK(SourceLinear, prevWatermark); err != nil {
		t.Fatal(err)
	}

	watermark := prevWatermark
	var lastAttempt time.Time

	// 1. Failed Linear poll freezes watermark and records sanitized degraded state.
	_, err := pollLinearWithBookmark(cfg, []string{"ENG-42"}, &watermark, &lastAttempt, t0, func(keys []string) (map[string]linearIssue, error) {
		return nil, errors.New("linear api failed: LINEAR_API_KEY=lin_api_TopSecret999 HTTP 429 rate limited")
	})
	if err == nil {
		t.Fatal("expected error from failing Linear poll")
	}
	if !watermark.Equal(prevWatermark) {
		t.Fatalf("Linear watermark advanced on error: got %v, want frozen %v", watermark, prevWatermark)
	}
	if !lastAttempt.Equal(t0) {
		t.Errorf("lastAttempt = %v, want %v", lastAttempt, t0)
	}

	store, err := loadSourceHealth()
	if err != nil {
		t.Fatalf("loadSourceHealth: %v", err)
	}
	lin := store.Sources[SourceLinear]
	if lin.State != SourceStateDegraded || !lin.BookmarkFrozen || lin.ConsecutiveFailures != 1 {
		t.Fatalf("linear source health after error = %+v", lin)
	}
	if strings.Contains(lin.LastError, "lin_api_TopSecret999") {
		t.Fatalf("linear source health leaked API key: %q", lin.LastError)
	}
	if !strings.Contains(lin.LastError, "429") {
		t.Errorf("linear error missing HTTP 429: %q", lin.LastError)
	}

	// Verify context JSON exposes degraded_sources for linear.
	rawJSON, err := renderContextWith(cfg, nil, nil, nil, nil, TickerState{}, nil, t0, ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("renderContextWith JSON: %v", err)
	}
	var parsed struct {
		DegradedSources []contextDegradedSource `json:"degraded_sources"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		t.Fatalf("unmarshal context JSON: %v", err)
	}
	if len(parsed.DegradedSources) != 1 || parsed.DegradedSources[0].Source != SourceLinear ||
		parsed.DegradedSources[0].State != SourceStateDegraded || !parsed.DegradedSources[0].BookmarkFrozen {
		t.Fatalf("unexpected degraded_sources JSON: %+v", parsed.DegradedSources)
	}
	if strings.Contains(rawJSON, "lin_api_TopSecret999") {
		t.Fatalf("context JSON leaked Linear API key:\n%s", rawJSON)
	}

	// 2. Subsequent verified success advances watermark and clears degradation.
	t1 := t0.Add(5 * time.Minute)
	issues, err := pollLinearWithBookmark(cfg, []string{"ENG-42"}, &watermark, &lastAttempt, t1, func(keys []string) (map[string]linearIssue, error) {
		return map[string]linearIssue{"ENG-42": {Key: "ENG-42", State: "started"}}, nil
	})
	if err != nil {
		t.Fatalf("recovery Linear poll failed: %v", err)
	}
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue on recovery, got %+v", issues)
	}
	if !watermark.Equal(t1) {
		t.Fatalf("Linear watermark did not advance on recovery: got %v, want %v", watermark, t1)
	}
	rawJSONAfter, err := renderContextWith(cfg, nil, nil, nil, nil, TickerState{}, nil, t1, ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("renderContextWith JSON after recovery: %v", err)
	}
	var after map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawJSONAfter), &after); err != nil {
		t.Fatal(err)
	}
	if _, exists := after["degraded_sources"]; exists {
		t.Fatalf("degraded_sources still present after Linear recovery:\n%s", rawJSONAfter)
	}
}

func TestVerifyWithEnvFreezesLinearMarkOnLinearError(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Forge = forgeNone
	cfg.Tracker = trackerLinear
	cfg.LinearPrefixes = []string{"ENG"}

	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	prevLinearAt := now.Add(-2 * time.Hour)
	existingTask := Task{
		ID:        "b-lin-1",
		Title:     "ENG-77 Stale task",
		Status:    StatusOpen,
		Type:      "task",
		CreatedAt: now.Add(-10 * 24 * time.Hour),
		UpdatedAt: now.Add(-5 * 24 * time.Hour),
	}
	newTask := Task{
		ID:        "b-lin-2",
		Title:     "ENG-78 Newly stale task",
		Status:    StatusOpen,
		Type:      "task",
		CreatedAt: now.Add(-10 * 24 * time.Hour),
		UpdatedAt: now.Add(-5 * 24 * time.Hour),
	}
	priorEv := evidence{Class: evLinear, Strong: true, Detail: "Linear ENG-77 is Done"}
	priorLine := "b-lin-1: flag (Linear ENG-77 is Done)"
	priorSig := "ENG-77=completed@2026-12-01T00:00:00Z"

	st := TickerState{
		Threads:    map[string]Snapshot{},
		PRs:        map[string]PR{},
		LastLinear: prevLinearAt,
		Verified: map[string]VerifyMark{
			existingTask.ID: {
				Updated:  existingTask.UpdatedAt,
				Linear:   priorSig,
				Evidence: map[string]evidence{evLinear: priorEv},
				Line:     priorLine,
				Acted:    priorLine,
				At:       prevLinearAt,
				FullAt:   prevLinearAt,
			},
		},
	}
	if err := saveVerifyState(st); err != nil {
		t.Fatal(err)
	}

	var events []Event
	failLinear := true
	env := verifyEnv{
		tasks:  func() ([]Task, error) { return []Task{existingTask, newTask}, nil },
		closed: func() ([]Task, error) { return nil, nil },
		show: func(id string) (Task, error) {
			if id == newTask.ID {
				return newTask, nil
			}
			return existingTask, nil
		},
		agents: func() ([]Agent, error) { return nil, nil },
		linear: func(keys []string) (map[string]linearIssue, error) {
			if failLinear {
				return nil, errors.New("linear api: Authorization: Bearer lin_oauth_SecretToken timeout")
			}
			return map[string]linearIssue{
				"ENG-77": {Key: "ENG-77", State: "completed", Name: "Done", Updated: "2026-12-01T00:00:00Z"},
				"ENG-78": {Key: "ENG-78", State: "completed", Name: "Done", Updated: "2026-12-06T12:00:00Z"},
			}, nil
		},
		head:  func(repo string) (string, error) { return "deadbeef", nil },
		slug:  func(repo string) string { return "" },
		event: func(e Event) error { events = append(events, e); return nil },
		note:  func(id, text string) error { return nil },
	}
	tk := Ticker{cfg: cfg, log: log.New(io.Discard, "", 0), now: func() time.Time { return now }}
	tk.verifyWithEnv(&st, env, now)

	// 1. Outage pass: st.LastLinear frozen, existing task's Linear mark/evidence/Line/Acted
	// preserved, and newly seen task's Linear mark cleared so recovery re-verifies it.
	if !st.LastLinear.Equal(prevLinearAt) {
		t.Fatalf("st.LastLinear advanced on error: got %v, want frozen %v", st.LastLinear, prevLinearAt)
	}
	loadVerifyStateInto(&st)
	m1 := st.Verified[existingTask.ID]
	if m1.Linear != priorSig {
		t.Fatalf("existing VerifyMark.Linear = %q, want preserved %q", m1.Linear, priorSig)
	}
	if m1.Evidence[evLinear] != priorEv {
		t.Fatalf("existing VerifyMark.Evidence[evLinear] = %+v, want preserved %+v", m1.Evidence[evLinear], priorEv)
	}
	if m1.Line != priorLine || m1.Acted != priorLine {
		t.Fatalf("existing VerifyMark Line/Acted = %q/%q, want preserved %q", m1.Line, m1.Acted, priorLine)
	}
	if m2 := st.Verified[newTask.ID]; m2.Linear != "" {
		t.Fatalf("newly seen task VerifyMark.Linear = %q, want empty during Linear outage", m2.Linear)
	}
	store, err := loadSourceHealth()
	if err != nil {
		t.Fatal(err)
	}
	lin := store.Sources[SourceLinear]
	if lin.State != SourceStateDegraded || !lin.BookmarkFrozen {
		t.Fatalf("expected degraded linear source health, got %+v", lin)
	}
	if strings.Contains(lin.LastError, "lin_oauth_SecretToken") {
		t.Fatalf("leaked linear oauth token: %q", lin.LastError)
	}

	// 2. Recovery pass: st.LastLinear advances, SourceLinear clears, existing task keeps
	// its evLinear evidence without emitting a duplicate flag, and newly seen task gets verified.
	failLinear = false
	recoverAt := now.Add(time.Hour)
	tk.now = func() time.Time { return recoverAt }
	tk.verifyWithEnv(&st, env, recoverAt)

	if !st.LastLinear.Equal(recoverAt) {
		t.Fatalf("st.LastLinear after recovery = %v, want %v", st.LastLinear, recoverAt)
	}
	loadVerifyStateInto(&st)
	m1 = st.Verified[existingTask.ID]
	if m1.Evidence[evLinear] != priorEv || m1.Acted != priorLine {
		t.Fatalf("existing task lost evLinear or Acted after recovery: %+v", m1)
	}
	m2 := st.Verified[newTask.ID]
	if m2.Linear != "ENG-78=completed@2026-12-06T12:00:00Z" || m2.Evidence[evLinear].Class != evLinear {
		t.Fatalf("newly seen task was not verified on Linear recovery: %+v", m2)
	}
	for _, ev := range events {
		if ev.Task == existingTask.ID {
			t.Fatalf("existing task emitted duplicate likely_stale event on Linear recovery: %+v", ev)
		}
	}
	flaggedNew := false
	for _, ev := range events {
		if ev.Task == newTask.ID {
			flaggedNew = true
		}
	}
	if !flaggedNew {
		t.Fatalf("newly seen task did not emit likely_stale event on Linear recovery; events=%+v", events)
	}
	store, err = loadSourceHealth()
	if err != nil {
		t.Fatal(err)
	}
	if store.Sources[SourceLinear].State != SourceStateHealthy || store.Sources[SourceLinear].BookmarkFrozen {
		t.Fatalf("expected healthy linear after recovery, got %+v", store.Sources[SourceLinear])
	}
}

func TestWatchPollFailureFreezesLastCheckedAndClearsOnRecovery(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()

	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	failProbe := false
	env := WatchEnv{
		Now:  func() time.Time { return now },
		Logf: func(string, ...any) {},
		Show: func(id string) (Task, error) {
			return Task{ID: id, Status: StatusInProgress}, nil
		},
		RunGH: func(ctx context.Context, args ...string) ([]byte, error) {
			if failProbe {
				return nil, errors.New("gh api failed: Authorization: Bearer ghp_WatchSecret999 HTTP 500")
			}
			return []byte(`{"tag_name":"v1.0.0","draft":false}`), nil
		},
	}

	var out bytes.Buffer
	if err := watchCmd(cfg, env, []string{
		"add", "task-w1",
		"--kind", "gh-release",
		"--repo", "acme/app",
		"--after", "v1.0.0",
		"--every", "1m",
	}, &out); err != nil {
		t.Fatalf("watch add: %v", err)
	}

	// 1. Initial successful poll sets LastChecked bookmark and marks watch healthy.
	outcomes, err := runWatchesPass(cfg, env, nil, nil, "task-w1", true)
	if err != nil || len(outcomes) != 1 || outcomes[0].Action != "pending" {
		t.Fatalf("initial watch pass = %+v, err=%v", outcomes, err)
	}
	if outcomes[0].Watch.LastChecked == nil || !outcomes[0].Watch.LastChecked.Equal(now) {
		t.Fatalf("initial LastChecked = %v, want %v", outcomes[0].Watch.LastChecked, now)
	}
	verifiedCheckedAt := now

	// 2. Subsequent failed poll MUST freeze LastChecked (unchanged) and mark watch degraded.
	failProbe = true
	errAt := now.Add(2 * time.Minute)
	now = errAt
	outcomes, err = runWatchesPass(cfg, env, nil, nil, "task-w1", false)
	if err != nil || len(outcomes) != 1 || outcomes[0].Action != "error" {
		t.Fatalf("error watch pass = %+v, err=%v", outcomes, err)
	}
	if outcomes[0].Watch.LastChecked == nil || !outcomes[0].Watch.LastChecked.Equal(verifiedCheckedAt) {
		t.Fatalf("watch LastChecked advanced on error: got %v, want frozen %v", outcomes[0].Watch.LastChecked, verifiedCheckedAt)
	}
	if strings.Contains(outcomes[0].Watch.LastError, "ghp_WatchSecret999") {
		t.Fatalf("watch LastError leaked bearer token: %q", outcomes[0].Watch.LastError)
	}

	store, err := loadSourceHealth()
	if err != nil {
		t.Fatalf("loadSourceHealth: %v", err)
	}
	wh := store.Sources[SourceWatch]
	if wh.State != SourceStateDegraded || !wh.BookmarkFrozen || wh.ConsecutiveFailures != 1 {
		t.Fatalf("watch source health after error = %+v", wh)
	}
	if strings.Contains(wh.LastError, "ghp_WatchSecret999") {
		t.Fatalf("watch source health leaked bearer token: %q", wh.LastError)
	}

	// 3. Recovery advances LastChecked and clears watch degradation cleanly.
	failProbe = false
	recoverAt := errAt.Add(3 * time.Minute)
	now = recoverAt
	outcomes, err = runWatchesPass(cfg, env, nil, nil, "task-w1", false)
	if err != nil || len(outcomes) != 1 || outcomes[0].Action != "pending" {
		t.Fatalf("recovery watch pass = %+v, err=%v", outcomes, err)
	}
	if outcomes[0].Watch.LastChecked == nil || !outcomes[0].Watch.LastChecked.Equal(recoverAt) {
		t.Fatalf("watch LastChecked after recovery = %v, want %v", outcomes[0].Watch.LastChecked, recoverAt)
	}
	store, err = loadSourceHealth()
	if err != nil {
		t.Fatalf("loadSourceHealth after recovery: %v", err)
	}
	wh = store.Sources[SourceWatch]
	if wh.State != SourceStateHealthy || wh.BookmarkFrozen || wh.ConsecutiveFailures != 0 || wh.LastError != "" {
		t.Fatalf("watch source health did not clear on recovery: %+v", wh)
	}
}

func TestQuotaStaleAndCorruptFreezeSnapshotAndClearOnFreshRead(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))

	obsDir := filepath.Join(home, ".local", "state", "herdr", "plugins", "herdr-agent-quota")
	if err := os.MkdirAll(obsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	obsPath := filepath.Join(obsDir, "agy-statusline.observation.json")

	// 1. Fresh observation writes quota.json and marks quota healthy.
	t1 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	writeObs := func(at time.Time) {
		t.Helper()
		payload := map[string]any{
			"snapshot": map[string]any{
				"fetched_at_unix": at.Unix(),
				"windows": []map[string]any{
					{"used_percent": 20.0, "resets_at": at.Add(5 * time.Hour).Unix()},
				},
			},
		}
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(obsPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeObs(t1)
	if err := writeQuotaSnapshot(t1.Add(time.Minute)); err != nil {
		t.Fatalf("fresh writeQuotaSnapshot: %v", err)
	}
	snap1Bytes, err := os.ReadFile(piQuotaSnapshotPath())
	if err != nil {
		t.Fatalf("read quota.json: %v", err)
	}
	var snap1 quotaSnapshot
	if err := json.Unmarshal(snap1Bytes, &snap1); err != nil {
		t.Fatal(err)
	}
	if !snap1.GeneratedAt.Equal(t1.Add(time.Minute)) {
		t.Fatalf("initial GeneratedAt = %v, want %v", snap1.GeneratedAt, t1.Add(time.Minute))
	}

	// 2. When observation ages past quotaMaxAge (6h), quota is marked stale and
	// quota.json GeneratedAt bookmark stays frozen (unchanged).
	staleAt := t1.Add(quotaMaxAge + 30*time.Minute)
	if err := writeQuotaSnapshot(staleAt); err != nil {
		t.Fatalf("stale writeQuotaSnapshot: %v", err)
	}
	snap2Bytes, err := os.ReadFile(piQuotaSnapshotPath())
	if err != nil {
		t.Fatal(err)
	}
	var snap2 quotaSnapshot
	if err := json.Unmarshal(snap2Bytes, &snap2); err != nil {
		t.Fatal(err)
	}
	if !snap2.GeneratedAt.Equal(snap1.GeneratedAt) {
		t.Fatalf("quota.json GeneratedAt advanced while stale: got %v, want frozen %v", snap2.GeneratedAt, snap1.GeneratedAt)
	}

	store, err := loadSourceHealth()
	if err != nil {
		t.Fatal(err)
	}
	qh := store.Sources[SourceQuota]
	if qh.State != SourceStateStale || !qh.BookmarkFrozen {
		t.Fatalf("quota source health when stale = %+v", qh)
	}
	if qh.LastOKAt == nil || !qh.LastOKAt.Equal(t1) {
		t.Errorf("quota LastOKAt = %v, want %v", qh.LastOKAt, t1)
	}

	// Context surfaces stale quota in both text and JSON.
	cfg := defaultConfig()
	cfg.Forge = forgeNone
	ctxText := renderContext(cfg, nil, nil, nil, nil, TickerState{}, nil, staleAt)
	if !strings.Contains(ctxText, "## Degraded sources") || !strings.Contains(ctxText, "quota") || !strings.Contains(ctxText, "stale") {
		t.Fatalf("context text missing stale quota warning:\n%s", ctxText)
	}

	// 3. Corrupt observation file freezes snapshot and marks quota degraded,
	// without making writeQuotaSnapshot return a fatal error (so local Pi launches
	// and router sync keep working); writeQuotaSnapshotChecked surfaces it for ticker logs.
	if err := os.WriteFile(obsPath, []byte(`{corrupt json`), 0o600); err != nil {
		t.Fatal(err)
	}
	corruptAt := staleAt.Add(5 * time.Minute)
	if err := writeQuotaSnapshot(corruptAt); err != nil {
		t.Fatalf("writeQuotaSnapshot must not fail fatally on external corrupt observation: %v", err)
	}
	if err := writeQuotaSnapshotChecked(corruptAt); err == nil {
		t.Fatal("expected writeQuotaSnapshotChecked to return error on corrupt quota observation JSON")
	}
	snap3Bytes, err := os.ReadFile(piQuotaSnapshotPath())
	if err != nil {
		t.Fatal(err)
	}
	var snap3 quotaSnapshot
	if err := json.Unmarshal(snap3Bytes, &snap3); err != nil {
		t.Fatal(err)
	}
	if !snap3.GeneratedAt.Equal(snap1.GeneratedAt) {
		t.Fatalf("quota.json GeneratedAt advanced on corrupt read: got %v, want frozen %v", snap3.GeneratedAt, snap1.GeneratedAt)
	}
	store, err = loadSourceHealth()
	if err != nil {
		t.Fatal(err)
	}
	if store.Sources[SourceQuota].State != SourceStateDegraded || !store.Sources[SourceQuota].BookmarkFrozen {
		t.Fatalf("expected degraded quota on corrupt observation, got %+v", store.Sources[SourceQuota])
	}

	// 4. Missing observation files after prev.LastOKAt > quotaMaxAge also freeze
	// quota.json instead of overwriting it with all-null GeneratedAt=now.
	if err := os.Remove(obsPath); err != nil {
		t.Fatal(err)
	}
	missingAt := corruptAt.Add(5 * time.Minute)
	if err := writeQuotaSnapshot(missingAt); err != nil {
		t.Fatalf("writeQuotaSnapshot when observation disappeared: %v", err)
	}
	snapMissingBytes, err := os.ReadFile(piQuotaSnapshotPath())
	if err != nil {
		t.Fatal(err)
	}
	var snapMissing quotaSnapshot
	if err := json.Unmarshal(snapMissingBytes, &snapMissing); err != nil {
		t.Fatal(err)
	}
	if !snapMissing.GeneratedAt.Equal(snap1.GeneratedAt) || snapMissing.Antigravity == nil {
		t.Fatalf("quota.json was overwritten when observation disappeared while stale: %+v", snapMissing)
	}
	store, err = loadSourceHealth()
	if err != nil {
		t.Fatal(err)
	}
	if store.Sources[SourceQuota].State != SourceStateStale || !store.Sources[SourceQuota].BookmarkFrozen {
		t.Fatalf("expected stale quota when observations disappeared, got %+v", store.Sources[SourceQuota])
	}

	// 5. Fresh observation updates quota.json and clears degradation cleanly.
	recoverAt := missingAt.Add(5 * time.Minute)
	writeObs(recoverAt)
	if err := writeQuotaSnapshot(recoverAt); err != nil {
		t.Fatalf("recovery writeQuotaSnapshot: %v", err)
	}
	store, err = loadSourceHealth()
	if err != nil {
		t.Fatal(err)
	}
	qh = store.Sources[SourceQuota]
	if qh.State != SourceStateHealthy || qh.BookmarkFrozen || qh.ConsecutiveFailures != 0 || qh.LastError != "" {
		t.Fatalf("quota source health did not clear on fresh read: %+v", qh)
	}
	ctxRecovered := renderContext(cfg, nil, nil, nil, nil, TickerState{}, nil, recoverAt)
	if strings.Contains(ctxRecovered, "## Degraded sources") {
		t.Fatalf("context still showed degraded sources after quota recovery:\n%s", ctxRecovered)
	}
}

func TestWatchDegradationPersistsWhileAnotherWatchFails(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()

	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
	failA := true
	env := WatchEnv{
		Now:  func() time.Time { return now },
		Logf: func(string, ...any) {},
		Show: func(id string) (Task, error) {
			return Task{ID: id, Status: StatusInProgress}, nil
		},
		RunGH: func(ctx context.Context, args ...string) ([]byte, error) {
			if strings.Contains(strings.Join(args, " "), "acme/broken") && failA {
				return nil, errors.New("gh api 502 bad gateway")
			}
			return []byte(`{"tag_name":"v1.0.0","draft":false}`), nil
		},
	}

	var out bytes.Buffer
	if err := watchCmd(cfg, env, []string{"add", "task-a", "--kind", "gh-release", "--repo", "acme/broken", "--after", "v1.0.0", "--every", "1m"}, &out); err != nil {
		t.Fatal(err)
	}
	if err := watchCmd(cfg, env, []string{"add", "task-b", "--kind", "gh-release", "--repo", "acme/healthy", "--after", "v1.0.0", "--every", "1m"}, &out); err != nil {
		t.Fatal(err)
	}

	// Pass 1: task-a fails, task-b succeeds -> watch source must be degraded.
	if _, err := runWatchesPass(cfg, env, nil, nil, "", true); err != nil {
		t.Fatal(err)
	}
	store, err := loadSourceHealth()
	if err != nil {
		t.Fatal(err)
	}
	if store.Sources[SourceWatch].State != SourceStateDegraded {
		t.Fatalf("expected degraded watch after task-a error, got %+v", store.Sources[SourceWatch])
	}

	// Pass 2 (+1m): task-a is in 2m backoff, only task-b runs and succeeds ->
	// watch source MUST remain degraded while task-a is still failing.
	now = now.Add(time.Minute)
	if _, err := runWatchesPass(cfg, env, nil, nil, "", false); err != nil {
		t.Fatal(err)
	}
	store, err = loadSourceHealth()
	if err != nil {
		t.Fatal(err)
	}
	if store.Sources[SourceWatch].State != SourceStateDegraded {
		t.Fatalf("watch degradation cleared prematurely while task-a still in error backoff: %+v", store.Sources[SourceWatch])
	}

	// Pass 3 (+2m): task-a recovers -> watch source clears cleanly.
	failA = false
	now = now.Add(2 * time.Minute)
	if _, err := runWatchesPass(cfg, env, nil, nil, "", false); err != nil {
		t.Fatal(err)
	}
	store, err = loadSourceHealth()
	if err != nil {
		t.Fatal(err)
	}
	if store.Sources[SourceWatch].State != SourceStateHealthy || store.Sources[SourceWatch].BookmarkFrozen {
		t.Fatalf("expected healthy watch after task-a recovered, got %+v", store.Sources[SourceWatch])
	}
}

func TestContextDegradedSourcesCorruptStoreAndStaleGitHub(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Forge = forgeGitHub
	cfg.GHSeconds = 60
	now := time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC)

	// 1. Stale GitHub watermark (> 3x gh_seconds) surfaces as stale in context.
	st := TickerState{LastGH: now.Add(-10 * time.Minute)}
	got := degradedSourcesForContext(cfg, st, now)
	if len(got) != 1 || got[0].Source != SourceGitHub || got[0].State != SourceStateStale || !got[0].BookmarkFrozen {
		t.Fatalf("expected stale github from old LastGH, got %+v", got)
	}

	// 2. Corrupt source-health.json fails loud instead of appearing healthy.
	if err := os.WriteFile(sourceHealthPath(), []byte(`{corrupt`), 0o600); err != nil {
		t.Fatal(err)
	}
	got = degradedSourcesForContext(cfg, TickerState{}, now)
	if len(got) != 1 || got[0].Source != "source-health" || got[0].State != SourceStateDegraded || !got[0].BookmarkFrozen {
		t.Fatalf("expected fail-loud source-health degraded entry on corrupt store, got %+v", got)
	}
}

func TestQuotaStaleInitialSnapshotPinsWatermark(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))

	obsDir := filepath.Join(home, ".local", "state", "herdr", "plugins", "herdr-agent-quota")
	if err := os.MkdirAll(obsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldAt := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	now := oldAt.Add(8 * time.Hour)
	payload := `{"snapshot":{"fetched_at_unix":` + jsonNumber(oldAt.Unix()) + `,"windows":[{"used_percent":10,"resets_at":` + jsonNumber(now.Add(time.Hour).Unix()) + `}]}}`
	if err := os.WriteFile(filepath.Join(obsDir, "agy-statusline.observation.json"), []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeQuotaSnapshot(now); err != nil {
		t.Fatalf("writeQuotaSnapshot: %v", err)
	}
	b, err := os.ReadFile(piQuotaSnapshotPath())
	if err != nil {
		t.Fatalf("expected initial quota.json on disk: %v", err)
	}
	var snap quotaSnapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		t.Fatal(err)
	}
	if !snap.GeneratedAt.Equal(oldAt) {
		t.Fatalf("initial stale quota.json GeneratedAt = %v, want pinned stale timestamp %v", snap.GeneratedAt, oldAt)
	}
	if snap.Antigravity == nil || snap.Antigravity.Fresh {
		t.Fatalf("expected unfresh antigravity snapshot, got %+v", snap.Antigravity)
	}
}

func jsonNumber(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestPiLaunchSucceedsWithCorruptQuotaObservation(t *testing.T) {
	dir := fakeTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))

	obsDir := filepath.Join(home, ".local", "state", "herdr", "plugins", "herdr-agent-quota")
	if err := os.MkdirAll(obsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obsDir, "agy-statusline.observation.json"), []byte(`{truncated`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := defaultConfig()
	args, err := cfg.piLaunch(localHost, cfg.agentArgs("pi"), "worker", "task-q1")
	if err != nil {
		t.Fatalf("piLaunch aborted on corrupt external quota observation: %v", err)
	}
	if len(args) == 0 {
		t.Fatal("piLaunch returned empty args")
	}
	if _, err := os.Stat(piQuotaSnapshotPath()); err != nil {
		t.Fatalf("expected quota.json to be materialized on first launch: %v", err)
	}
	store, err := loadSourceHealth()
	if err != nil {
		t.Fatal(err)
	}
	if store.Sources[SourceQuota].State != SourceStateDegraded || !store.Sources[SourceQuota].BookmarkFrozen {
		t.Fatalf("expected degraded quota recorded in source-health, got %+v", store.Sources[SourceQuota])
	}
}

func TestWatchDegradationClearsOnRetireWithLocalWatchAndAfterStoreError(t *testing.T) {
	t.Run("retiring failing watch while healthy local watch stays active clears watch degradation", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
		closedFailing := false
		env := WatchEnv{
			Now:  func() time.Time { return now },
			Logf: func(string, ...any) {},
			Show: func(id string) (Task, error) {
				if id == "task-fail" && closedFailing {
					return Task{ID: id, Status: StatusClosed}, nil
				}
				return Task{ID: id, Status: StatusInProgress}, nil
			},
			RunGH: func(ctx context.Context, args ...string) ([]byte, error) {
				return nil, errors.New("gh api 503 unavailable")
			},
		}

		var out bytes.Buffer
		if err := watchCmd(cfg, env, []string{"add", "task-fail", "--kind", "gh-release", "--repo", "acme/broken", "--after", "v1.0.0", "--every", "1m"}, &out); err != nil {
			t.Fatal(err)
		}
		if _, _, err := addLocalWatch(cfg, env, Watch{
			Task:   "task-local",
			Kind:   WatchKindSignal,
			Params: WatchParams{Signal: &SignalWatchParams{Task: "task-local", Name: "deploy"}},
		}, func(w Watch) bool { return w.Params.Signal != nil && w.Params.Signal.Name == "deploy" }, nil); err != nil {
			t.Fatal(err)
		}

		// Pass 1: task-fail errors -> SourceWatch becomes degraded.
		if _, err := runWatchesPass(cfg, env, nil, nil, "", true); err != nil {
			t.Fatal(err)
		}
		store, err := loadSourceHealth()
		if err != nil {
			t.Fatal(err)
		}
		if store.Sources[SourceWatch].State != SourceStateDegraded {
			t.Fatalf("expected degraded watch after task-fail error, got %+v", store.Sources[SourceWatch])
		}

		// Pass 2: task-fail task closes and retires while task-local (signal watch,
		// ConsecutiveErrors==0) remains active and runs as a healthy no-op ->
		// SourceWatch MUST clear instead of staying stuck degraded.
		closedFailing = true
		now = now.Add(time.Minute)
		if _, err := runWatchesPass(cfg, env, nil, nil, "", false); err != nil {
			t.Fatal(err)
		}
		store, err = loadSourceHealth()
		if err != nil {
			t.Fatal(err)
		}
		if h, ok := store.Sources[SourceWatch]; ok && h.State != SourceStateHealthy {
			t.Fatalf("watch remained stuck degraded after failing watch retired with active local watch: %+v", h)
		}
	})

	t.Run("transient store error clears once watches store recovers with zero active watches", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		cfg := defaultConfig()
		now := time.Date(2026, 12, 6, 18, 10, 0, 0, time.UTC)
		env := WatchEnv{
			Now:  func() time.Time { return now },
			Logf: func(string, ...any) {},
		}
		if err := os.MkdirAll(watchesDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(watchesPath(), []byte(`{corrupt`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := runWatchesPass(cfg, env, nil, nil, "", false); err == nil {
			t.Fatal("expected error reading corrupt watches.json")
		}
		store, err := loadSourceHealth()
		if err != nil {
			t.Fatal(err)
		}
		if store.Sources[SourceWatch].State != SourceStateDegraded {
			t.Fatalf("expected degraded watch after store read error, got %+v", store.Sources[SourceWatch])
		}

		// Store recovers with zero active watches -> next pass clears SourceWatch.
		if err := os.WriteFile(watchesPath(), []byte(`{"version":1,"watches":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
		if _, err := runWatchesPass(cfg, env, nil, nil, "", false); err != nil {
			t.Fatalf("recovered runWatchesPass failed: %v", err)
		}
		store, err = loadSourceHealth()
		if err != nil {
			t.Fatal(err)
		}
		if h, ok := store.Sources[SourceWatch]; ok && h.State != SourceStateHealthy {
			t.Fatalf("watch remained stuck degraded after store recovered with zero active watches: %+v", h)
		}
	})
}

func TestPartialProviderQuotaStalenessSurfacesInDegradedSources(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	if err := recordSourceOK(SourceQuota, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	freshPct := 85.0
	snap := quotaSnapshot{
		GeneratedAt: now.Add(-time.Minute),
		Antigravity: &quotaSnapshotProvider{HeadroomPct: &freshPct, Fresh: true, At: now.Add(-time.Minute)},
		Claude:      &quotaSnapshotProvider{Fresh: false, At: now.Add(-(quotaMaxAge + time.Hour))},
	}
	b, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(piQuotaSnapshotPath(), b); err != nil {
		t.Fatal(err)
	}
	degraded := degradedSourcesForContext(defaultConfig(), TickerState{}, now)
	if len(degraded) != 1 || degraded[0].Source != SourceQuota || degraded[0].State != SourceStateStale {
		t.Fatalf("expected partial-provider stale quota in degradedSourcesForContext, got %+v", degraded)
	}
	if !strings.Contains(degraded[0].LastError, "claude") {
		t.Fatalf("expected claude named in LastError, got %q", degraded[0].LastError)
	}
}
