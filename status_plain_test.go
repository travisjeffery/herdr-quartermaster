package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// Default CLI output is a human surface (docs/design/task-authority.md):
// plain times, counts and states in words, and detail only when something
// needs the operator. These pin the renderers that used to print the record.

func TestPlainWhen(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 0, 0, 0, time.Local) // a Saturday
	for _, c := range []struct {
		at   time.Time
		want string
	}{
		{time.Date(2026, 12, 19, 6, 30, 0, 0, time.Local), "today 06:30"},
		{time.Date(2026, 12, 20, 6, 30, 0, 0, time.Local), "tomorrow 06:30"},
		{time.Date(2026, 12, 18, 9, 4, 0, 0, time.Local), "yesterday 09:04"},
		{time.Date(2026, 12, 21, 7, 0, 0, 0, time.Local), "Monday 07:00"},
		{time.Date(2026, 12, 14, 7, 0, 0, 0, time.Local), "last Monday 07:00"},
		{time.Date(2026, 11, 25, 17, 14, 0, 0, time.Local), "Nov 25 17:14"},
		{time.Date(2027, 1, 11, 9, 0, 0, 0, time.Local), "Jan 11 2027 09:00"},
		{time.Time{}, "never"},
	} {
		if got := plainWhen(c.at, now); got != c.want {
			t.Errorf("plainWhen(%s) = %q, want %q", c.at, got, c.want)
		}
	}
	// A reason a record wrote with a stamp reads in words, without the
	// record changing.
	at := time.Date(2026, 12, 20, 6, 30, 0, 0, time.Local)
	if got := plainStamps("not due until "+at.Format(time.RFC3339), now); got != "not due until tomorrow 06:30" {
		t.Errorf("plainStamps = %q", got)
	}
	if got := plainInterval(5 * time.Minute); got != "5m" {
		t.Errorf("plainInterval(5m) = %q", got)
	}
	if got := plainInterval(90 * time.Minute); got != "1h30m" {
		t.Errorf("plainInterval(90m) = %q", got)
	}
}

func TestRPCStatusPlainWords(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 0, 0, 0, time.Local)
	idle := rpcStatus{Phase: "idle", PID: 4118157, ChildPID: 4118194, SessionFile: "/state/sessions/x.jsonl",
		Generation: "1f4424537eeb", Model: "claude-sub/opus", RunEnded: now.Add(-4 * time.Hour)}
	got := renderRPCStatus("t-1", idle, now)
	if got != "t-1: idle, last run finished 4h ago · claude-sub/opus\n" {
		t.Errorf("idle = %q", got)
	}
	working := rpcStatus{Phase: "working", Model: "claude-sub/opus", RunStarted: now.Add(-12 * time.Minute), Current: "tools: bash"}
	if got := renderRPCStatus("t-1", working, now); !strings.Contains(got, "working, this run started 12m ago") || !strings.Contains(got, "tools: bash") {
		t.Errorf("working = %q", got)
	}
	// Something wrong says more, not less: the error, and the commands that
	// fix it and show the record.
	down := rpcStatus{Phase: "disconnected", Error: "supervisor unreachable; saved status only"}
	got = renderRPCStatus("t-1", down, now)
	for _, want := range []string{"not answering", "supervisor unreachable", "quartermaster rpc resume t-1", "--json"} {
		if !strings.Contains(got, want) {
			t.Errorf("disconnected lacks %q:\n%s", want, got)
		}
	}
}

func TestStoreChecksCountPassesAndSpellOutFailures(t *testing.T) {
	checks := []storeCheckResult{
		{Name: "fsync", OK: true, Detail: `fsync="on"`},
		{Name: "wal_archiver", OK: false, Detail: "archiver failing since Dec 19 21:00"},
		{Name: "socket_dir", OK: true, Detail: "/run/user/1000/qm-pg (0700)"},
	}
	var b bytes.Buffer
	if failed := writeStoreChecks(&b, checks); failed != 1 {
		t.Fatalf("failed = %d", failed)
	}
	if got := b.String(); got != "  failed: wal archiver: archiver failing since Dec 19 21:00\n" {
		t.Errorf("checks = %q", got)
	}
	if got := storeChecksSummary(checks, 1); got != "1 of 3 checks failed" {
		t.Errorf("summary = %q", got)
	}
	if got := storeChecksSummary(checks[:1], 0); got != "1 check passed" {
		t.Errorf("summary = %q", got)
	}
}

func TestJobStatusPlainWords(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 0, 0, 0, time.Local)
	finished := now.Add(-3 * time.Minute)
	done := JobView{Job: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Key: "takeover-1",
		State: JobStateDone, Verb: "HOLD", Target: "t-1", Task: "t-1", TaskStatus: "in_progress",
		Summary: "held t-1; no dispatch until RESUME", FinishedAt: &finished, Terminal: true}
	if got := renderJobStatus(done, now); got != "job 0123456789ab: HOLD t-1, done 3m ago\n  held t-1; no dispatch until RESUME\n" {
		t.Errorf("done = %q", got)
	}
	parkedAt := now.Add(-5 * 24 * time.Hour)
	parked := JobView{Job: done.Job, State: JobStateParked, Verb: "MERGE", Target: "t-2", Task: "t-2",
		ParkedAt: &parkedAt, ParkReason: "t-2's circuit breaker has tripped", ParkHash: "deadbeef"}
	got := renderJobStatus(parked, now)
	for _, want := range []string{"waiting on the operator since 5d ago", "circuit breaker has tripped", "board --queue"} {
		if !strings.Contains(got, want) {
			t.Errorf("parked lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "deadbeef") {
		t.Errorf("parked carries the park hash:\n%s", got)
	}
}

func TestScheduleAndDeskDaemonPlainWords(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 0, 0, 0, time.Local)
	next := time.Date(2026, 12, 20, 6, 30, 0, 0, time.Local)
	last := time.Date(2026, 12, 18, 6, 31, 0, 0, time.Local)
	r := ScheduleSummary{Name: "daily-distill", Enabled: true, Cadence: "cron 30 6 * * * (America/New_York)",
		NextDueAt: &next, LastFiredAt: &last, LastOutcome: scheduleOutcomeSkippedActive, LastTaskID: "t-9"}
	want := "daily-distill: next tomorrow 06:30 · ran yesterday 06:31, skipped, t-9 was still open · cron 30 6 * * * (America/New_York)"
	if got := scheduleSummaryLine(r, now); got != want {
		t.Errorf("schedule = %q, want %q", got, want)
	}
	r.LastOutcome, r.LastError = scheduleOutcomeError, "create failed: store unreachable"
	if got := scheduleSummaryLine(r, now); !strings.Contains(got, "failed: create failed: store unreachable") {
		t.Errorf("failed schedule = %q", got)
	}

	st := DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, SessionID: "01a29155-ab73", StreamID: "dstream-eb39", LastSeq: 60307, ParallelCap: 15}
	if got := renderDeskDaemonStatus(st, now); got != "desk daemon running, idle\n" {
		t.Errorf("idle daemon = %q", got)
	}
	st.UncertainInputs = 2
	if got := renderDeskDaemonStatus(st, now); !strings.Contains(got, "2 messages in doubt") || !strings.Contains(got, "desk daemon inputs") {
		t.Errorf("uncertain daemon = %q", got)
	}
	down := DeskDaemonStatus{Phase: deskDaemonPhaseFailed, Error: "pi exited"}
	if got := renderDeskDaemonStatus(down, now); !strings.Contains(got, "not running (failed)") || !strings.Contains(got, "pi exited") || !strings.Contains(got, "desk daemon start") {
		t.Errorf("down daemon = %q", got)
	}
}

func TestTickerStatusShowsTheLogOnlyWithAWarning(t *testing.T) {
	rep := tickerStatusReport{Running: true, PID: 1152424, Socket: "/home/x/.config/herdr/herdr.sock",
		Log: "/state/ticker.log", Service: "quartermaster-ticker.service", Supervised: true, ages: "tick 9s ago"}
	if got := rep.render(); strings.Contains(got, "1152424") || strings.Contains(got, ".sock") || strings.Contains(got, "ticker.log") {
		t.Errorf("healthy ticker carries the record:\n%s", got)
	}
	rep.Warnings = []string{"gh PR listing failing since 5m ago"}
	got := rep.render()
	if !strings.Contains(got, "warning: gh PR listing failing") || !strings.Contains(got, "log: /state/ticker.log") {
		t.Errorf("unhealthy ticker = %q", got)
	}
}
