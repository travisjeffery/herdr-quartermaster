package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSessionUsageTotalsAssistantMessages(t *testing.T) {
	file := filepath.Join(t.TempDir(), "s.jsonl")
	lines := []string{
		`{"type":"session","id":"x"}`,
		`{"type":"message","message":{"role":"user","content":"hi","usage":{"input":999}}}`,
		`{"type":"message","message":{"role":"assistant","usage":{"input":100,"output":7,"cacheRead":900,"cacheWrite":50,"cost":{"total":0.25}}}}`,
		`not json "usage"`,
		`{"type":"message","message":{"role":"assistant","usage":{"input":10,"output":3,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.5}}}}`,
	}
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls, ctx, out, cost := sessionUsage(file)
	if calls != 2 || ctx != 1060 || out != 10 || cost != 0.75 {
		t.Fatalf("sessionUsage = %d calls, %d context, %d output, $%v; want 2, 1060, 10, $0.75", calls, ctx, out, cost)
	}
	if calls, _, _, _ := sessionUsage(filepath.Join(t.TempDir(), "missing")); calls != 0 {
		t.Fatalf("missing session: %d calls", calls)
	}
}

func TestTaskCoordinatorRunsAppendRotateAndSummarize(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	run := func(task string, resumed bool, waitS, startS, turnS int, calls int, ctx int64, outcome string, back bool) taskCoordinatorRun {
		start := base.Add(time.Duration(startS) * time.Second)
		return taskCoordinatorRun{Task: task, DelegationID: "dlg-" + task, Resumed: resumed, WaitingSince: start.Add(-time.Duration(waitS) * time.Second),
			StartedAt: start, EndedAt: start.Add(time.Duration(turnS) * time.Second), WaitMS: int64(waitS) * 1000, TurnMS: int64(turnS) * 1000,
			Calls: calls, ContextTokens: ctx, OutputTokens: ctx / 100, CostUSD: 0.5, Outcome: outcome, HandedBack: back}
	}
	old := run("old", false, 1, -7200, 10, 1, 1, "done", false)
	runs := []taskCoordinatorRun{
		run("a", false, 0, 0, 600, 30, 1_500_000, "parked", false),
		run("b", false, 120, 60, 300, 20, 900_000, "done", false),
		run("a", true, 5, 900, 60, 4, 150_000, "parked", false),
		run("c", false, 10, 600, 30, 3, 90_000, "running", true),
	}
	for _, r := range append([]taskCoordinatorRun{old}, runs...) {
		if err := appendTaskCoordinatorRun(r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := readTaskCoordinatorRuns(base.Add(-time.Hour))
	if err != nil || len(got) != 4 {
		t.Fatalf("read = %d runs, %v; want the 4 in range", len(got), err)
	}
	s := summarizeTaskCoordinatorRuns(got, base.Add(-time.Hour))
	if s.Runs != 4 || s.Delivered != 3 || s.Resumed != 1 || s.Tasks != 3 || s.HandedBack != 1 || s.Outcomes["parked"] != 2 {
		t.Fatalf("summary counts = %+v", s)
	}
	// a runs 0-600s, b 60-360s, c 600-630s, resumed a 900-960s: at most 2
	// at once, since c starts as a ends.
	if s.Peak != 2 {
		t.Fatalf("peak = %d, want 2", s.Peak)
	}
	if s.Wait.Max != 120 || s.Turn.P50 != 300 || s.TotalCalls != 57 || s.TotalContextTokens != 2_640_000 {
		t.Fatalf("summary figures = %+v", s)
	}
	var out bytes.Buffer
	renderTaskCoordinatorSummary(s, &out)
	for _, want := range []string{"4 runs (3 delivered, 1 resumed) on 3 tasks, at most 2 at once", "handed back to the main session: 1", "Wait before start: p50", "max 2m0s", "2.64M in all"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("render lacks %q:\n%s", want, out.String())
		}
	}

	// A full file moves aside and is still read.
	path := coordinatorExecTaskRunsPath()
	if err := os.WriteFile(path, append(bytes.Repeat([]byte("x"), taskCoordinatorRunsMax+1), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendTaskCoordinatorRun(runs[0]); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path); err != nil || st.Size() > 4096 {
		t.Fatalf("runs.jsonl after rotation: %v, %v", st, err)
	}
	if got, _ := readTaskCoordinatorRuns(base.Add(-time.Hour)); len(got) != 1 {
		t.Fatalf("after rotation read %d runs, want 1", len(got))
	}
}

func TestCoordinatorMetricsCmd(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	if err := coordinatorMetricsCmd(nil, now, &out); err != nil || !strings.Contains(out.String(), "No task coordinator closed since") {
		t.Fatalf("empty: %q, %v", out.String(), err)
	}
	if err := appendTaskCoordinatorRun(taskCoordinatorRun{Task: "a", StartedAt: now.Add(-time.Hour), EndedAt: now.Add(-50 * time.Minute), Calls: 3}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := coordinatorMetricsCmd([]string{"--since", "2h", "--json"}, now, &out); err != nil || !strings.Contains(out.String(), `"runs": 1`) {
		t.Fatalf("json: %s, %v", out.String(), err)
	}
	if err := coordinatorMetricsCmd([]string{"extra"}, now, &out); err == nil {
		t.Fatal("stray argument accepted")
	}
}
