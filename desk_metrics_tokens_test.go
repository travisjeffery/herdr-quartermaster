package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type tokenFixtureObj = map[string]any

func tokenFixtureLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func writeTokenFixture(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
}

func piFixtureHeader(id string, at time.Time) tokenFixtureObj {
	return tokenFixtureObj{"type": "session", "version": 3, "id": id, "timestamp": at.Format(time.RFC3339Nano), "cwd": "/srv/" + deskMetricsSecret}
}

// piFixtureAssistant is an assistant message whose request went out at
// req and took dur, appended at end.
func piFixtureAssistant(end, req time.Time, dur time.Duration, model string, u tokenUsage, toolCalls ...tokenFixtureObj) tokenFixtureObj {
	content := []any{tokenFixtureObj{"type": "thinking", "thinking": deskMetricsSecret}, tokenFixtureObj{"type": "text", "text": deskMetricsSecret}}
	for _, c := range toolCalls {
		content = append(content, c)
	}
	return tokenFixtureObj{"type": "message", "id": "m", "parentId": nil, "timestamp": end.Format(time.RFC3339Nano), "message": tokenFixtureObj{
		"role": "assistant", "content": content, "api": "responses", "provider": "p", "model": model, "stopReason": "toolUse",
		"usage": tokenFixtureObj{"input": u.Input, "output": u.Output, "cacheRead": u.CacheRead, "cacheWrite": u.CacheWrite,
			"totalTokens": u.Input + u.Output + u.CacheRead + u.CacheWrite, "cost": tokenFixtureObj{"total": 0.25}},
		"timestamp": req.UnixMilli(), "durationMs": dur.Milliseconds(),
	}}
}

func piFixtureToolResult(end time.Time, dur time.Duration, id, name string) tokenFixtureObj {
	return tokenFixtureObj{"type": "message", "id": "r", "timestamp": end.Format(time.RFC3339Nano), "message": tokenFixtureObj{
		"role": "toolResult", "toolCallId": id, "toolName": name, "isError": false,
		"content":   []any{tokenFixtureObj{"type": "text", "text": deskMetricsSecret}},
		"timestamp": end.UnixMilli(), "durationMs": dur.Milliseconds(),
	}}
}

// deskSessionFixture is a desk pi session around p, a prompt's start: a
// model call 0.1s-20.1s calling a Layer 2 ask, the ask 20.1s-60s, a model
// call 60.1s-90s, and a compaction at 200s; and a model call two hours
// before p.
func deskSessionFixture(t *testing.T, p time.Time) []string {
	at := func(ms int) time.Time { return p.Add(time.Duration(ms) * time.Millisecond) }
	ask := tokenFixtureObj{"type": "toolCall", "id": "tc1", "name": "bash",
		"arguments": tokenFixtureObj{"command": `quartermaster desk ask "` + deskMetricsSecret + `" --json`, "timeout": 600}}
	return []string{
		tokenFixtureLine(t, piFixtureHeader("desk-session-1", at(-8*3600*1000))),
		tokenFixtureLine(t, piFixtureAssistant(at(-7195000), at(-7200000), 5*time.Second, "gpt-x", tokenUsage{Input: 7, CacheRead: 7, Output: 7})),
		tokenFixtureLine(t, tokenFixtureObj{"type": "message", "id": "u", "timestamp": at(0).Format(time.RFC3339Nano),
			"message": tokenFixtureObj{"role": "user", "content": deskMetricsSecret, "timestamp": at(0).UnixMilli()}}),
		tokenFixtureLine(t, piFixtureAssistant(at(20100), at(100), 20*time.Second, "gpt-x", tokenUsage{Input: 1000, CacheRead: 9000, Output: 200}, ask)),
		tokenFixtureLine(t, piFixtureToolResult(at(60000), 39900*time.Millisecond, "tc1", "bash")),
		tokenFixtureLine(t, piFixtureAssistant(at(90000), at(60100), 29900*time.Millisecond, "gpt-x", tokenUsage{Input: 500, CacheRead: 10000, Output: 100})),
		tokenFixtureLine(t, tokenFixtureObj{"type": "custom", "customType": "quartermaster.input", "id": "c", "timestamp": at(0).Format(time.RFC3339Nano),
			"data": tokenFixtureObj{"text": deskMetricsSecret}}),
		tokenFixtureLine(t, tokenFixtureObj{"type": "compaction", "id": "k", "timestamp": at(200000).Format(time.RFC3339Nano), "summary": deskMetricsSecret,
			"firstKeptEntryId": "m", "tokensBefore": 20000, "usage": tokenFixtureObj{"input": 20000, "output": 500, "cacheRead": 0, "cacheWrite": 0}}),
	}
}

// claudeFixtureAssistant is a Claude Code transcript line: one content
// block of message id, carrying the message's usage.
func claudeFixtureAssistant(at time.Time, cwd, id, model string, sidechain bool, in, read, write, out int64, block string) tokenFixtureObj {
	return tokenFixtureObj{"parentUuid": nil, "isSidechain": sidechain, "cwd": cwd, "sessionId": "s", "type": "assistant", "uuid": "u",
		"timestamp": at.Format(time.RFC3339Nano), "requestId": "req_" + id,
		"message": tokenFixtureObj{"id": id, "type": "message", "role": "assistant", "model": model,
			"content": []any{tokenFixtureObj{"type": block, "text": deskMetricsSecret}},
			"usage": tokenFixtureObj{"input_tokens": in, "cache_creation_input_tokens": write, "cache_read_input_tokens": read, "output_tokens": out,
				"service_tier": "standard"}}}
}

func claudeFixtureUser(at time.Time, cwd string) tokenFixtureObj {
	return tokenFixtureObj{"parentUuid": nil, "isSidechain": false, "cwd": cwd, "sessionId": "s", "type": "user", "uuid": "u",
		"timestamp": at.Format(time.RFC3339Nano), "message": tokenFixtureObj{"role": "user", "content": deskMetricsSecret}}
}

func TestDeskMetricsBackfillsBusyTimeFromDeskSessions(t *testing.T) {
	p := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "desk.jsonl")
	writeTokenFixture(t, path, deskSessionFixture(t, p)...)
	since, now := p.Add(-time.Hour), p.Add(2*time.Hour)
	r, err := readPiSessionUsage(path, since.Add(-deskMetricsLookback), true)
	if err != nil {
		t.Fatal(err)
	}
	// Two model calls and the ask in the prompt, and the call two hours
	// before it.
	if r.ID != "desk-session-1" || len(r.Spans) != 4 || len(r.Calls) != 4 {
		t.Fatalf("read = id %q, %d spans, %d calls", r.ID, len(r.Spans), len(r.Calls))
	}
	ask := r.Spans[2]
	if ask.Model || ask.Tool != "bash" || ask.Layer2 != "ask" || !ask.Span.Start.Equal(p.Add(20100*time.Millisecond)) || !ask.Span.End.Equal(p.Add(time.Minute)) {
		t.Errorf("ask span = %+v", ask)
	}

	// The prompt runs 0-91s, an hour before the event log starts.
	in := DeskInputRecord{InputID: "web-p-1", ClientID: "web-c1", Text: deskMetricsSecret, State: DeskInputCompleted,
		AdmittedAt: p, SentAt: p, AcceptedAt: p, CompletedAt: p.Add(91 * time.Second)}
	eventsFrom := p.Add(time.Hour)
	sessions := tokenSessionRecords{
		Sessions:  []tokenSession{{Role: tokenRoleDesk, Harness: tokenHarnessPi, Session: r.ID, Label: "desk", Calls: r.Calls}},
		DeskSpans: r.Spans,
	}
	doc := computeDeskMetrics(deskMetricsRecords{Inputs: []DeskInputRecord{in}, EventsFrom: eventsFrom, Sessions: &sessions}, since, now)

	deskMetricsNear(t, "busy", doc.Busy.Seconds, 91)
	deskMetricsNear(t, "before events", doc.Busy.BeforeEventsSeconds, 91)
	want := map[string]float64{"model_session": 20 + 29.9, "layer2_ask": 39.9, "no_record": 0.1 + 0.1 + 1}
	var sum float64
	for _, c := range doc.Busy.Categories {
		deskMetricsNear(t, c.Name, c.Seconds, want[c.Name])
		sum += c.Seconds
	}
	if len(doc.Busy.Categories) != len(want) {
		t.Errorf("categories = %+v", doc.Busy.Categories)
	}
	deskMetricsNear(t, "categories' sum", sum, 91)
	deskMetricsNear(t, "unattributed", doc.Busy.UnattributedSeconds, 1.2)
	if doc.Busy.UnattributedShare >= 0.10 {
		t.Errorf("unattributed share = %.3f, want under 10%%", doc.Busy.UnattributedShare)
	}
	if !doc.Busy.EventsFrom.Equal(eventsFrom) {
		t.Errorf("events from = %v, want %v", doc.Busy.EventsFrom, eventsFrom)
	}
	// The session's calls count toward the prompt, which delegated.
	pm := doc.Prompts
	deskMetricsNear(t, "model calls", pm.ModelCalls.Total, 2)
	deskMetricsNear(t, "tool calls", pm.ToolCalls.Total, 1)
	if pm.Delegated.Prompts != 1 {
		t.Errorf("delegated = %d, want 1", pm.Delegated.Prompts)
	}
	// Tokens: the two calls and the compaction, not the call before --since.
	if doc.Tokens == nil || doc.Tokens.Roles[0].Role != tokenRoleDesk {
		t.Fatalf("tokens = %+v", doc.Tokens)
	}
	if got, want := doc.Tokens.Roles[0].Totals, (tokenTotals{Calls: 2, SideCalls: 1, Input: 21500, CacheRead: 19000, Output: 800}); got != want {
		t.Errorf("desk totals = %+v, want %+v", got, want)
	}
	out := renderDeskMetrics(doc, 0)
	for _, s := range []string{"model calls (session record, not split) 49.9s", "Unattributed: 1.3% (no event or session record 1.2s (1.3%))",
		"1m31s of it predates the event log", "it comes from the desk's session records"} {
		if !strings.Contains(out, s) {
			t.Errorf("report lacks %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, deskMetricsSecret) {
		t.Errorf("report copies text:\n%s", out)
	}

	// Without the session records the same prompt has no record at all.
	doc = computeDeskMetrics(deskMetricsRecords{Inputs: []DeskInputRecord{in}, EventsFrom: eventsFrom}, since, now)
	if len(doc.Busy.Categories) != 1 || doc.Busy.Categories[0].Name != deskCatNoRecord || doc.Busy.UnattributedShare != 1 || doc.Tokens != nil {
		t.Errorf("without sessions: categories %+v, unattributed %v, tokens %+v", doc.Busy.Categories, doc.Busy.UnattributedShare, doc.Tokens)
	}
	if out := renderDeskMetrics(doc, 0); !strings.Contains(out, "metrics_sessions is off") {
		t.Errorf("report without sessions:\n%s", out)
	}
}

func TestDeskMetricsTokensByRoleAndSession(t *testing.T) {
	cmdRegistryConfig(t)
	claude := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("HERDR_CONFIG_PATH", filepath.Join(t.TempDir(), "none.toml"))
	root := filepath.Join(t.TempDir(), "worktrees")
	var cfg Config
	cfg.Worktrees.Directory = root
	p := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	at := func(s int) time.Time { return p.Add(time.Duration(s) * time.Second) }
	line := func(v any) string { return tokenFixtureLine(t, v) }

	// pi: the desk, the pi-rpc coordinator, and a worker.
	writeTokenFixture(t, filepath.Join(deskDaemonSessionsDir(), "2026-12-16T09-00-00-000Z_desk.jsonl"), deskSessionFixture(t, p)...)
	writeTokenFixture(t, filepath.Join(coordinatorExecDir(), "sessions", "coord.jsonl"),
		line(piFixtureHeader("coord-pi-1", at(-700))),
		line(piFixtureAssistant(at(-600), at(-601), time.Second, "gpt-y", tokenUsage{Input: 100, CacheRead: 50000, CacheWrite: 2000, Output: 300})))
	worker := []string{line(piFixtureHeader("worker-pi-1", at(-1000)))}
	for i := 1; i <= 3; i++ {
		worker = append(worker, line(piFixtureAssistant(at(-900+i), at(-901+i), time.Second, "opus-x", tokenUsage{Input: 1000, CacheRead: int64(i*100000 - 1000), Output: 10})))
	}
	writeTokenFixture(t, filepath.Join(rpcRoot(), "t-abc1", "sessions", "worker.jsonl"), worker...)
	// A worker session last written before the window is not read.
	stale := filepath.Join(rpcRoot(), "t-stale", "sessions", "stale.jsonl")
	writeTokenFixture(t, stale, line(piFixtureHeader("stale-1", at(-20))),
		line(piFixtureAssistant(at(-10), at(-11), time.Second, "opus-x", tokenUsage{Input: 1})))
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	// Claude Code: the coordinator, with a message in two blocks, a
	// synthetic message and a sidechain call.
	coord := coordinatorHome()
	writeTokenFixture(t, filepath.Join(claude, "projects", claudeProjectSlug(coord), "cc-coord-1.jsonl"),
		line(claudeFixtureUser(at(-500), coord)),
		line(claudeFixtureAssistant(at(-499), coord, "msg_1", "claude-x", false, 2, 10000, 5000, 40, "thinking")),
		line(claudeFixtureAssistant(at(-498), coord, "msg_1", "claude-x", false, 2, 10000, 5000, 40, "tool_use")),
		line(claudeFixtureAssistant(at(-497), coord, "msg_s", "<synthetic>", false, 0, 0, 0, 0, "text")),
		line(claudeFixtureAssistant(at(-496), coord, "msg_2", "claude-y", true, 10, 1000, 0, 5, "text")),
		line(claudeFixtureAssistant(at(-400), coord, "msg_3", "claude-x", false, 3, 15000, 100, 60, "text")))
	// Two workers: one a worker record names, with a subagent; one only
	// its worktree names.
	work1, work2 := filepath.Join(root, "repo", "tj-t-xyz-thing"), filepath.Join(root, "repo", "tj-t-old-thing")
	w1 := filepath.Join(claude, "projects", claudeProjectSlug(work1))
	writeTokenFixture(t, filepath.Join(w1, "cc-work-1.jsonl"),
		line(claudeFixtureUser(at(-301), work1)),
		line(claudeFixtureAssistant(at(-300), work1, "msg_w1", "claude-x", false, 1, 20000, 1000, 50, "text")))
	writeTokenFixture(t, filepath.Join(w1, "cc-work-1", "subagents", "agent-a1.jsonl"),
		line(claudeFixtureAssistant(at(-290), work1, "msg_a1", "claude-z", true, 5, 3000, 0, 7, "text")))
	writeTokenFixture(t, filepath.Join(claude, "projects", claudeProjectSlug(work2), "cc-work-2.jsonl"),
		line(claudeFixtureAssistant(at(-200), work2, "msg_w2", "claude-x", false, 1, 500, 0, 2, "text")))
	rec, err := json.Marshal(workerSession{Task: "t-xyz", Name: "t-xyz", Harness: "claude", Kind: "claude", Cwd: work1, Mode: "headless", SessionID: "cc-work-1", Started: p, Updated: p})
	if err != nil {
		t.Fatal(err)
	}
	writeTokenFixture(t, workerFile("t-xyz", ".json"), string(rec))
	// No role's: another project, and a transcript in a worktree-named
	// project that worked elsewhere.
	writeTokenFixture(t, filepath.Join(claude, "projects", "-home-someone-src-other", "cc-other.jsonl"),
		line(claudeFixtureAssistant(at(-100), "/home/someone/src/other", "msg_o", "claude-x", false, 1, 1, 1, 1, "text")))
	writeTokenFixture(t, filepath.Join(claude, "projects", claudeProjectSlug(root)+"-elsewhere", "cc-else.jsonl"),
		line(claudeFixtureAssistant(at(-100), "/elsewhere", "msg_e", "claude-x", false, 1, 1, 1, 1, "text")))

	since, now := p.Add(-time.Hour), time.Now()
	recs := readTokenSessions(cfg, since.Add(-deskMetricsLookback))
	tm := computeTokenMetrics(recs, since, now)
	if tm.Unreadable != 0 || len(tm.Roles) != 3 {
		t.Fatalf("tokens = %+v", tm)
	}
	roles := map[string]tokenRoleMetrics{}
	for _, r := range tm.Roles {
		roles[r.Role] = r
	}
	type sessionWant struct {
		harness, session, label, model string
		totals                         tokenTotals
	}
	for role, want := range map[string]struct {
		totals   tokenTotals
		context  [3]float64 // p50, p90, max
		sessions []sessionWant
	}{
		tokenRoleDesk: {
			tokenTotals{Calls: 2, SideCalls: 1, Input: 21500, CacheRead: 19000, Output: 800}, [3]float64{10500, 10500, 10500},
			[]sessionWant{{"pi", "desk-session-1", "desk", "gpt-x", tokenTotals{Calls: 2, SideCalls: 1, Input: 21500, CacheRead: 19000, Output: 800}}},
		},
		tokenRoleCoordinator: {
			tokenTotals{Calls: 3, SideCalls: 1, Input: 115, CacheRead: 76000, CacheWrite: 7100, Output: 405}, [3]float64{15103, 52100, 52100},
			[]sessionWant{
				{"pi", "coord-pi-1", "layer2", "gpt-y", tokenTotals{Calls: 1, Input: 100, CacheRead: 50000, CacheWrite: 2000, Output: 300}},
				{"claude", "cc-coord-1", "layer2", "claude-x", tokenTotals{Calls: 2, SideCalls: 1, Input: 15, CacheRead: 26000, CacheWrite: 5100, Output: 105}},
			},
		},
		tokenRoleWorker: {
			tokenTotals{Calls: 5, SideCalls: 1, Input: 3007, CacheRead: 620500, CacheWrite: 1000, Output: 89}, [3]float64{100000, 300000, 300000},
			[]sessionWant{
				{"pi", "worker-pi-1", "t-abc1", "opus-x", tokenTotals{Calls: 3, Input: 3000, CacheRead: 597000, Output: 30}},
				{"claude", "cc-work-1", "t-xyz", "claude-x", tokenTotals{Calls: 1, SideCalls: 1, Input: 6, CacheRead: 23000, CacheWrite: 1000, Output: 57}},
				{"claude", "cc-work-2", "tj-t-old-thing", "claude-x", tokenTotals{Calls: 1, Input: 1, CacheRead: 500, Output: 2}},
			},
		},
	} {
		r := roles[role]
		if r.Totals != want.totals {
			t.Errorf("%s totals = %+v, want %+v", role, r.Totals, want.totals)
		}
		c := r.ContextPerCall
		if c.P50 != want.context[0] || c.P90 != want.context[1] || c.Max != want.context[2] {
			t.Errorf("%s context per call = %+v, want p50/p90/max %v", role, c, want.context)
		}
		if len(r.Sessions) != len(want.sessions) {
			t.Errorf("%s sessions = %+v", role, r.Sessions)
			continue
		}
		for i, w := range want.sessions {
			s := r.Sessions[i]
			if s.Harness != w.harness || s.Session != w.session || s.Label != w.label || s.Model != w.model || s.Totals != w.totals {
				t.Errorf("%s session %d = %+v, want %+v", role, i, s, w)
			}
		}
	}

	var b strings.Builder
	renderTokenMetrics(&b, tm, "then", 1)
	text := b.String()
	for _, s := range []string{
		"  desk: 1 session, 2 calls (+1 side): input 21.5k, cache read 19.0k, cache write 0, output 800; context p50 10.5k, p90 10.5k, max 10.5k.",
		"  coordinator: 2 sessions, 3 calls (+1 side)",
		"    layer2 pi coord-pi gpt-y: 1 call: input 100, cache read 50.0k, cache write 2.0k, output 300; context p50 52.1k",
		"    t-abc1 pi worker-p opus-x: 3 calls: input 3.0k, cache read 597k, cache write 0, output 30; context p50 200k, p90 300k, max 300k.",
		"    ... 2 more (--sessions 0 lists them all).",
	} {
		if !strings.Contains(text, s) {
			t.Errorf("text lacks %q:\n%s", s, text)
		}
	}
	b.Reset()
	renderTokenMetrics(&b, tm, "then", 0)
	if text := b.String(); !strings.Contains(text, "    tj-t-old-thing claude cc-work- claude-x: 1 call") || strings.Contains(text, "more (--sessions") {
		t.Errorf("text with every session:\n%s", text)
	}

	// The command reports the same, and copies no text.
	c, ok := lookupSubcommand(cmdParentDesk, []string{"metrics"})
	if !ok {
		t.Fatal("desk metrics is not registered")
	}
	for _, args := range [][]string{{"--since", "2h", "--json"}, {"--since", "2h", "--sessions", "0"}} {
		var out bytes.Buffer
		if err := c.Run(commandEnv{Cfg: cfg, Stdout: &out}, args); err != nil {
			t.Fatalf("desk metrics %q: %v", args, err)
		}
		if strings.Contains(out.String(), deskMetricsSecret) {
			t.Fatalf("desk metrics %q copied text:\n%s", args, out.String())
		}
		if args[len(args)-1] != "--json" {
			if !strings.Contains(out.String(), "  worker: 3 sessions, 5 calls (+1 side)") {
				t.Errorf("text report:\n%s", out.String())
			}
			continue
		}
		var doc deskMetricsDoc
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Tokens == nil || len(doc.Tokens.Roles) != 3 || doc.Tokens.Roles[2].Totals != roles[tokenRoleWorker].Totals {
			t.Errorf("json tokens = %+v", doc.Tokens)
		}
	}
}

func TestReadPiSessionUsageSkipsAForksInheritedCalls(t *testing.T) {
	p := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return p.Add(time.Duration(s) * time.Second) }
	header := piFixtureHeader("fork-1", at(0))
	header["parentSession"] = "/srv/source.jsonl"
	path := filepath.Join(t.TempDir(), "fork.jsonl")
	writeTokenFixture(t, path,
		tokenFixtureLine(t, header),
		// Copied from the source, stamps and usage included.
		tokenFixtureLine(t, piFixtureAssistant(at(-60), at(-61), time.Second, "opus-x", tokenUsage{Input: 9, CacheRead: 900})),
		tokenFixtureLine(t, piFixtureToolResult(at(-50), 10*time.Second, "tc0", "bash")),
		// The fork's own call.
		tokenFixtureLine(t, piFixtureAssistant(at(30), at(29), time.Second, "opus-x", tokenUsage{Input: 1, CacheRead: 100, Output: 2})))
	r, err := readPiSessionUsage(path, p.Add(-time.Hour), true)
	if err != nil {
		t.Fatal(err)
	}
	if r.ID != "fork-1" || len(r.Calls) != 1 || r.Calls[0].Usage != (tokenUsage{Input: 1, CacheRead: 100, Output: 2}) || len(r.Spans) != 1 {
		t.Fatalf("fork read = %+v", r)
	}
}

func TestFmtTokenCount(t *testing.T) {
	for n, want := range map[float64]string{
		0: "0", 999: "999", 999.6: "1.0k", 1000: "1.0k", 21500: "21.5k", 99949: "99.9k", 99950: "100k",
		597000: "597k", 999499: "999k", 999500: "1.0M", 999999: "1.0M", 12.34e6: "12.3M", 99.95e6: "100M",
		568e6: "568M", 999.5e6: "1.00B", 1.2e9: "1.20B",
	} {
		if got := fmtTokenCount(n); got != want {
			t.Errorf("fmtTokenCount(%v) = %q, want %q", n, got, want)
		}
	}
}
