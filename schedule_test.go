package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeScheduleHarness struct {
	t          *testing.T
	now        time.Time
	nonClosed  []Bead
	nextID     int
	created    []BeadCreateOpts
	dispatched []struct {
		id   string
		opts DispatchOpts
	}
	events      []Event
	journal     []journalRecord
	autoState   autonomyState
	autoStopped bool
	autoErr     error
	jrnRecords  []journalRecord
	nonClosedN  int
	createErr   error
	dispatchErr error
	dispatchMsg string
}

func newFakeScheduleHarness(t *testing.T, now time.Time) *fakeScheduleHarness {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	return &fakeScheduleHarness{
		t:           t,
		now:         now,
		dispatchMsg: "dispatched worker",
	}
}

func (f *fakeScheduleHarness) env() ScheduleEnv {
	return ScheduleEnv{
		nonClosed: func() ([]Bead, error) {
			f.nonClosedN++
			return slices.Clone(f.nonClosed), nil
		},
		create: func(opts BeadCreateOpts) (Bead, error) {
			if f.createErr != nil {
				return Bead{}, f.createErr
			}
			f.created = append(f.created, opts)
			f.nextID++
			b := Bead{
				ID:          fmt.Sprintf("sched-%d", f.nextID),
				Title:       opts.Title,
				Description: opts.Description,
				Status:      StatusOpen,
				Priority:    opts.Priority,
				Type:        opts.Type,
				Labels:      slices.Clone(opts.Labels),
				CreatedAt:   f.now,
				UpdatedAt:   f.now,
			}
			f.nonClosed = append(f.nonClosed, b)
			return b, nil
		},
		dispatch: func(id string, opts DispatchOpts) (string, error) {
			f.dispatched = append(f.dispatched, struct {
				id   string
				opts DispatchOpts
			}{id: id, opts: opts})
			if f.dispatchErr != nil {
				return "", f.dispatchErr
			}
			for i := range f.nonClosed {
				if f.nonClosed[i].ID == id {
					f.nonClosed[i].Status = StatusInProgress
				}
			}
			return f.dispatchMsg, nil
		},
		event: func(e Event) error {
			f.events = append(f.events, e)
			return nil
		},
		journal: func(r journalRecord) error {
			f.journal = append(f.journal, r)
			return nil
		},
		autonomy: func() (autonomyState, bool, error) {
			return f.autoState, f.autoStopped, f.autoErr
		},
		readJrn: func(since time.Time) ([]journalRecord, error) {
			var out []journalRecord
			for _, r := range f.jrnRecords {
				if !r.At.Before(since) {
					out = append(out, r)
				}
			}
			return out, nil
		},
		now: func() time.Time { return f.now },
	}
}

func baseScheduleConfig(t *testing.T) Config {
	t.Helper()
	cfg := defaultConfig()
	cfg.Repo = t.TempDir()
	cfg.Repos = map[string]string{
		"app":  t.TempDir(),
		"docs": t.TempDir(),
	}
	cfg.Autonomy.Level = 5
	cfg.Autonomy.Max = 7
	return cfg
}

func TestScheduleConfigValidation(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	repoDir := t.TempDir()
	appDir := t.TempDir()

	writeCfg := func(t *testing.T, body string) (Config, error) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return loadConfig()
	}

	t.Run("valid cron and every schedules", func(t *testing.T) {
		tomlCfg := fmt.Sprintf(`
repo = %q

[repos]
app = %q

[autonomy]
level = 5
max = 6

[schedules.nightly-sweep]
cron = "0 2 * * *"
timezone = "America/New_York"
repo = "app"
title = "Nightly flaky-test sweep"
description = "Run the flaky-test sweep and open a summary PR."
description_file = "~/prompts/nightly-sweep.md"
role = "investigator"
agent = "pi"
priority = 1
labels = ["ops", "quality"]
autonomy = 4
lock = "ci-sweep"
auto_dispatch = true

[schedules.weekly-hygiene]
enabled = false
every = "168h"
title = "Weekly repository hygiene check"
`, repoDir, appDir)
		cfg, err := writeCfg(t, tomlCfg)
		if err != nil {
			t.Fatalf("loadConfig failed: %v", err)
		}
		nightly, ok := cfg.Schedules["nightly-sweep"]
		if !ok {
			t.Fatalf("missing nightly-sweep schedule")
		}
		if !nightly.enabled() {
			t.Errorf("nightly.enabled() = false, want true by default")
		}
		if nightly.effectivePriority() != 1 {
			t.Errorf("nightly priority = %d, want 1", nightly.effectivePriority())
		}
		wantDescFile := filepath.Join(home, "prompts", "nightly-sweep.md")
		if nightly.DescriptionFile != wantDescFile {
			t.Errorf("DescriptionFile = %q, want %q", nightly.DescriptionFile, wantDescFile)
		}
		weekly, ok := cfg.Schedules["weekly-hygiene"]
		if !ok {
			t.Fatalf("missing weekly-hygiene schedule")
		}
		if weekly.enabled() {
			t.Errorf("weekly.enabled() = true, want false")
		}
		if weekly.effectivePriority() != 2 {
			t.Errorf("weekly default priority = %d, want 2", weekly.effectivePriority())
		}
	})

	cases := []struct {
		name    string
		snippet string
		wantErr string
	}{
		{
			name: "invalid schedule name",
			snippet: `
[schedules."Bad Name"]
cron = "0 2 * * *"
title = "Test"
`,
			wantErr: "invalid schedule name",
		},
		{
			name: "neither cron nor every",
			snippet: `
[schedules.missing-cadence]
title = "Missing cadence"
`,
			wantErr: "set exactly one of cron or every",
		},
		{
			name: "both cron and every",
			snippet: `
[schedules.both-cadence]
cron = "0 2 * * *"
every = "24h"
title = "Both cadences"
`,
			wantErr: "set exactly one of cron or every",
		},
		{
			name: "invalid cron",
			snippet: `
[schedules.bad-cron]
cron = "0 2 * *"
title = "Bad cron"
`,
			wantErr: "expected 5 fields",
		},
		{
			name: "impossible cron date",
			snippet: `
[schedules.feb31]
cron = "0 0 31 2 *"
title = "Impossible date"
`,
			wantErr: "impossible calendar date",
		},
		{
			name: "every too small",
			snippet: `
[schedules.too-fast]
every = "30s"
title = "Too fast"
`,
			wantErr: "at least 1m0s",
		},
		{
			name: "every negative",
			snippet: `
[schedules.neg-every]
every = "-1h"
title = "Negative interval"
`,
			wantErr: "at least 1m0s",
		},
		{
			name: "invalid timezone",
			snippet: `
[schedules.bad-tz]
cron = "0 2 * * *"
timezone = "Not/A_Real_Zone"
title = "Bad timezone"
`,
			wantErr: "invalid timezone",
		},
		{
			name: "unknown repo",
			snippet: `
[schedules.bad-repo]
cron = "0 2 * * *"
repo = "missing"
title = "Bad repo"
`,
			wantErr: "unknown repo",
		},
		{
			name: "missing title",
			snippet: `
[schedules.no-title]
cron = "0 2 * * *"
`,
			wantErr: "title is required",
		},
		{
			name: "multiline title",
			snippet: `
[schedules.multi-title]
cron = "0 2 * * *"
title = "Line one\nLine two"
`,
			wantErr: "single line",
		},
		{
			name: "whitespace description_file",
			snippet: `
[schedules.blank-desc-file]
cron = "0 2 * * *"
title = "Blank file"
description_file = "   "
`,
			wantErr: "description_file",
		},
		{
			name: "unknown role",
			snippet: `
[schedules.bad-role]
cron = "0 2 * * *"
title = "Bad role"
role = "nonexistent"
`,
			wantErr: "unknown role",
		},
		{
			name: "unknown agent",
			snippet: `
[schedules.bad-agent]
cron = "0 2 * * *"
title = "Bad agent"
agent = "bogus"
`,
			wantErr: "unknown agent",
		},
		{
			name: "priority out of range",
			snippet: `
[schedules.bad-prio]
cron = "0 2 * * *"
title = "Bad priority"
priority = 5
`,
			wantErr: "priority 5 must be 0-4",
		},
		{
			name: "autonomy L8 disallowed",
			snippet: `
[schedules.bad-l8]
cron = "0 2 * * *"
title = "Unattended L8"
autonomy = 8
`,
			wantErr: "unattended L8/L9",
		},
		{
			name: "autonomy L9 disallowed",
			snippet: `
[schedules.bad-l9]
cron = "0 2 * * *"
title = "Unattended L9"
autonomy = 9
`,
			wantErr: "unattended L8/L9",
		},
		{
			name: "autonomy exceeds max",
			snippet: `
[autonomy]
level = 4
max = 4

[schedules.over-max]
cron = "0 2 * * *"
title = "Over max"
autonomy = 5
`,
			wantErr: "exceeds [autonomy] max",
		},
		{
			name: "invalid lock name",
			snippet: `
[schedules.bad-lock]
cron = "0 2 * * *"
title = "Bad lock"
lock = "bad lock"
`,
			wantErr: "invalid resource lock name",
		},
		{
			name: "forbidden schedule label in labels",
			snippet: `
[schedules.spoof-sched]
cron = "0 2 * * *"
title = "Spoof schedule"
labels = ["schedule:other"]
`,
			wantErr: "managed automatically",
		},
		{
			name: "forbidden autonomy label in labels",
			snippet: `
[schedules.spoof-auto]
cron = "0 2 * * *"
title = "Spoof autonomy"
labels = ["autonomy:7"]
`,
			wantErr: "use the autonomy field instead",
		},
		{
			name: "forbidden autonomous label in labels",
			snippet: `
[schedules.spoof-autonomous]
cron = "0 2 * * *"
title = "Spoof autonomous"
labels = ["autonomous"]
`,
			wantErr: "use the autonomy field instead",
		},
		{
			name: "label with comma",
			snippet: `
[schedules.bad-comma]
cron = "0 2 * * *"
title = "Comma label"
labels = ["a,b"]
`,
			wantErr: "invalid label",
		},
		{
			name: "conflicting repo label",
			snippet: `
[repos]
app = "/tmp/app"
other = "/tmp/other"

[schedules.conflict-repo]
cron = "0 2 * * *"
title = "Conflict repo"
repo = "app"
labels = ["repo:other"]
`,
			wantErr: "conflicts with repo",
		},
		{
			name: "conflicting role label",
			snippet: `
[schedules.conflict-role]
cron = "0 2 * * *"
title = "Conflict role"
role = "investigator"
labels = ["role:reviewer"]
`,
			wantErr: "conflicts with role",
		},
		{
			name: "duplicate conflicting repo labels without repo field",
			snippet: `
[repos]
app = "/tmp/app"
other = "/tmp/other"

[schedules.dup-repo-labels]
cron = "0 2 * * *"
title = "Duplicate repo labels"
labels = ["repo:app", "repo:other"]
`,
			wantErr: "conflicts with repo",
		},
		{
			name: "duplicate conflicting role labels without role field",
			snippet: `
[schedules.dup-role-labels]
cron = "0 2 * * *"
title = "Duplicate role labels"
labels = ["role:investigator", "role:reviewer"]
`,
			wantErr: "conflicts with role",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf("repo = %q\n%s", repoDir, tc.snippet)
			_, err := writeCfg(t, body)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestCronParsingAndEvaluation(t *testing.T) {
	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation NY: %v", err)
	}
	tokyoLoc, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("LoadLocation Tokyo: %v", err)
	}
	kolkataLoc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("LoadLocation Kolkata: %v", err)
	}
	havanaLoc, err := time.LoadLocation("America/Havana")
	if err != nil {
		t.Fatalf("LoadLocation Havana: %v", err)
	}
	santiagoLoc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatalf("LoadLocation Santiago: %v", err)
	}
	asuncionLoc, err := time.LoadLocation("America/Asuncion")
	if err != nil {
		t.Fatalf("LoadLocation Asuncion: %v", err)
	}

	cases := []struct {
		name  string
		expr  string
		loc   *time.Location
		after time.Time
		want  time.Time
	}{
		{
			name:  "every minute advances strictly past after",
			expr:  "* * * * *",
			loc:   time.UTC,
			after: time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC),
			want:  time.Date(2026, 6, 15, 10, 1, 0, 0, time.UTC),
		},
		{
			name:  "every 15 minutes",
			expr:  "*/15 * * * *",
			loc:   time.UTC,
			after: time.Date(2026, 6, 15, 10, 14, 59, 0, time.UTC),
			want:  time.Date(2026, 6, 15, 10, 15, 0, 0, time.UTC),
		},
		{
			name:  "step with range a-b/N",
			expr:  "10-20/3 9 * * *",
			loc:   time.UTC,
			after: time.Date(2026, 6, 15, 9, 13, 0, 0, time.UTC),
			want:  time.Date(2026, 6, 15, 9, 16, 0, 0, time.UTC),
		},
		{
			name:  "step from single start a/N",
			expr:  "5/15 * * * *",
			loc:   time.UTC,
			after: time.Date(2026, 6, 15, 10, 20, 0, 0, time.UTC),
			want:  time.Date(2026, 6, 15, 10, 35, 0, 0, time.UTC),
		},
		{
			name:  "comma list and weekday names",
			expr:  "0,30 8,18 * * MON,WED,FRI",
			loc:   time.UTC,
			after: time.Date(2026, 6, 15, 18, 30, 0, 0, time.UTC), // Monday 18:30
			want:  time.Date(2026, 6, 17, 8, 0, 0, 0, time.UTC),   // Wednesday 08:00
		},
		{
			name:  "sunday as 7",
			expr:  "0 6 * * 7",
			loc:   time.UTC,
			after: time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC), // Monday
			want:  time.Date(2026, 6, 21, 6, 0, 0, 0, time.UTC), // Sunday
		},
		{
			name:  "dow range 5-7 includes Fri Sat Sun",
			expr:  "0 12 * * 5-7",
			loc:   time.UTC,
			after: time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC), // Saturday 12:00
			want:  time.Date(2026, 6, 21, 12, 0, 0, 0, time.UTC), // Sunday 12:00
		},
		{
			name:  "dom and dow both restricted uses OR semantics (hits Monday first)",
			expr:  "0 9 15 * 1",
			loc:   time.UTC,
			after: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC), // Wed July 1
			want:  time.Date(2026, 7, 6, 9, 0, 0, 0, time.UTC), // Mon July 6
		},
		{
			name:  "dom and dow both restricted uses OR semantics (hits 15th even when Wednesday)",
			expr:  "0 9 15 * 1",
			loc:   time.UTC,
			after: time.Date(2026, 7, 13, 9, 0, 0, 0, time.UTC), // Mon July 13 09:00
			want:  time.Date(2026, 7, 15, 9, 0, 0, 0, time.UTC), // Wed July 15 09:00
		},
		{
			name:  "month names and rollover",
			expr:  "0 0 1 JAN,JUL *",
			loc:   time.UTC,
			after: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
			want:  time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:  "31st skips 30-day April",
			expr:  "0 9 31 * *",
			loc:   time.UTC,
			after: time.Date(2026, 3, 31, 9, 0, 0, 0, time.UTC),
			want:  time.Date(2026, 5, 31, 9, 0, 0, 0, time.UTC),
		},
		{
			name:  "leap day Feb 29",
			expr:  "0 0 29 2 *",
			loc:   time.UTC,
			after: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
			want:  time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC),
		},
		{
			name:  "leap day skips non-leap century year 2100",
			expr:  "0 0 29 2 *",
			loc:   time.UTC,
			after: time.Date(2096, 3, 1, 0, 0, 0, 0, time.UTC),
			want:  time.Date(2104, 2, 29, 0, 0, 0, 0, time.UTC),
		},
		{
			name:  "IANA timezone Tokyo",
			expr:  "0 9 * * *",
			loc:   tokyoLoc,
			after: time.Date(2026, 6, 15, 0, 30, 0, 0, time.UTC), // 09:30 JST
			want:  time.Date(2026, 6, 16, 9, 0, 0, 0, tokyoLoc),
		},
		{
			name:  "half-hour offset timezone Kolkata",
			expr:  "45 14 * * *",
			loc:   kolkataLoc,
			after: time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC), // 14:30 IST
			want:  time.Date(2026, 6, 15, 14, 45, 0, 0, kolkataLoc),
		},
		{
			name:  "DST spring-forward skips nonexistent 02:30 in America/New_York",
			expr:  "30 2 * * *",
			loc:   nyLoc,
			after: time.Date(2026, 3, 8, 1, 30, 0, 0, nyLoc), // 2026-03-08 springs 01:59 EST -> 03:00 EDT
			want:  time.Date(2026, 3, 9, 2, 30, 0, 0, nyLoc),
		},
		{
			name:  "DST fall-back steps monotonically across repeated 01:xx hour",
			expr:  "*/30 * * * *",
			loc:   nyLoc,
			after: time.Date(2026, 11, 1, 1, 30, 0, 0, nyLoc),             // 01:30 EDT (-0400) -> 05:30 UTC
			want:  time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC).In(nyLoc), // 01:00 EST (-0500)
		},
		{
			name:  "DST midnight spring-forward America/Havana does not skip 01:15 from 23:30 prior day",
			expr:  "15 1 * * 0",
			loc:   havanaLoc,
			after: time.Date(2026, 3, 7, 23, 30, 0, 0, havanaLoc),
			want:  time.Date(2026, 3, 8, 1, 15, 0, 0, havanaLoc),
		},
		{
			name:  "DST midnight spring-forward America/Havana does not skip 01:00 from 23:30 prior day",
			expr:  "0 1 * * 0",
			loc:   havanaLoc,
			after: time.Date(2026, 3, 7, 23, 30, 0, 0, havanaLoc),
			want:  time.Date(2026, 3, 8, 1, 0, 0, 0, havanaLoc),
		},
		{
			name:  "DST midnight spring-forward America/Havana from earlier prior day",
			expr:  "15 1 * * 0",
			loc:   havanaLoc,
			after: time.Date(2026, 3, 7, 10, 30, 0, 0, havanaLoc),
			want:  time.Date(2026, 3, 8, 1, 15, 0, 0, havanaLoc),
		},
		{
			name:  "DST midnight spring-forward America/Santiago does not skip 01:15",
			expr:  "15 1 * * 0",
			loc:   santiagoLoc,
			after: time.Date(2026, 9, 5, 23, 30, 0, 0, santiagoLoc),
			want:  time.Date(2026, 9, 6, 1, 15, 0, 0, santiagoLoc),
		},
		{
			name:  "DST midnight spring-forward on 1st of month (America/Asuncion 2023-10-01) does not skip 01:15",
			expr:  "15 1 * 10 *",
			loc:   asuncionLoc,
			after: time.Date(2023, 9, 30, 23, 30, 0, 0, asuncionLoc),
			want:  time.Date(2023, 10, 1, 1, 15, 0, 0, asuncionLoc),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := nextCronAfter(tc.expr, tc.loc, tc.after)
			if err != nil {
				t.Fatalf("nextCronAfter(%q) error: %v", tc.expr, err)
			}
			if !got.Equal(tc.want) {
				t.Fatalf("nextCronAfter(%q, %v, %s) = %s, want %s",
					tc.expr, tc.loc, tc.after.Format(time.RFC3339),
					got.Format(time.RFC3339), tc.want.Format(time.RFC3339))
			}
		})
	}

	invalid := []string{
		"",
		"* * * *",
		"* * * * * *",
		"*/0 * * * *",
		"*/-2 * * * *",
		"60 * * * *",
		"* 24 * * *",
		"* * 0 * *",
		"* * 32 * *",
		"* * * 0 *",
		"* * * 13 *",
		"* * * * 8",
		"10-5 * * * *",
		"1,,2 * * * *",
		",1 * * * *",
		"1, * * * *",
		"1-2-3 * * * *",
		"1/2/3 * * * *",
		"0 0 30 2 *",
		"0 0 31 4 *",
		"+5 * * * *",
		"@daily",
	}
	for _, expr := range invalid {
		if _, err := parseCron(expr); err == nil {
			t.Errorf("parseCron(%q) succeeded, want error", expr)
		}
	}
}

func TestEveryIntervalEvaluation(t *testing.T) {
	t0 := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	h := newFakeScheduleHarness(t, t0)
	cfg := baseScheduleConfig(t)
	cfg.Schedules = map[string]ScheduleConfig{
		"hygiene": {
			Every: "6h",
			Title: "Repository hygiene check",
		},
	}

	// First evaluation: never fired -> due immediately.
	res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
	if err != nil {
		t.Fatalf("first pass error: %v", err)
	}
	if len(res) != 1 || res[0].Outcome != scheduleOutcomeCreated || res[0].BeadID != "sched-1" {
		t.Fatalf("first pass results = %+v, want 1 created sched-1", res)
	}

	// Close the created bead so dedup does not interfere with interval check.
	h.nonClosed = nil
	prevCalls := h.nonClosedN
	info1, err := os.Stat(scheduleStatePath())
	if err != nil {
		t.Fatalf("stat schedules.json: %v", err)
	}

	// 5h59m59s later: NOT due, zero bd calls, zero disk writes.
	h.now = t0.Add(6*time.Hour - time.Second)
	res, err = evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
	if err != nil {
		t.Fatalf("mid-interval pass error: %v", err)
	}
	if len(res) != 0 {
		t.Fatalf("expected no due schedules before 6h, got %+v", res)
	}
	if h.nonClosedN != prevCalls {
		t.Errorf("nonClosed called %d times on no-op pass, want 0 new calls", h.nonClosedN-prevCalls)
	}
	info2, _ := os.Stat(scheduleStatePath())
	if !info2.ModTime().Equal(info1.ModTime()) {
		t.Errorf("schedules.json mtime changed on no-op pass")
	}

	// Exactly 6h later: due again!
	h.now = t0.Add(6 * time.Hour)
	res, err = evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
	if err != nil {
		t.Fatalf("6h pass error: %v", err)
	}
	if len(res) != 1 || res[0].Outcome != scheduleOutcomeCreated || res[0].BeadID != "sched-2" {
		t.Fatalf("6h pass results = %+v, want 1 created sched-2", res)
	}

	// Changing a cron schedule's expression later in the day must NOT
	// retroactively fire a past slot from before the edit.
	cfg.Schedules["nightly"] = ScheduleConfig{
		Cron:     "0 2 * * *",
		Timezone: "UTC",
		Title:    "Nightly sweep",
	}
	st, err := loadScheduleState()
	if err != nil {
		t.Fatalf("loadScheduleState: %v", err)
	}
	st.Schedules["nightly"] = ScheduleStateEntry{
		Spec:        cfg.Schedules["nightly"].specKey(),
		LastFiredAt: time.Date(2026, 6, 15, 2, 0, 0, 0, time.UTC),
		LastBeadID:  "old-1",
		LastOutcome: scheduleOutcomeCreated,
		NextDueAt:   time.Date(2026, 6, 16, 2, 0, 0, 0, time.UTC),
	}
	if err := saveScheduleState(st); err != nil {
		t.Fatalf("saveScheduleState: %v", err)
	}
	// User changes cron from 02:00 to 03:00 at 14:00 UTC.
	edited := cfg.Schedules["nightly"]
	edited.Cron = "0 3 * * *"
	cfg.Schedules["nightly"] = edited
	dueAt, isDue, err := scheduleDueAt(edited, st.Schedules["nightly"], true, time.Time{}, time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("scheduleDueAt after cron edit: %v", err)
	}
	wantTomorrow := time.Date(2026, 6, 16, 3, 0, 0, 0, time.UTC)
	if isDue || !dueAt.Equal(wantTomorrow) {
		t.Fatalf("after cron edit at 14:00: isDue=%v dueAt=%s, want false & %s", isDue, dueAt.Format(time.RFC3339), wantTomorrow.Format(time.RFC3339))
	}
}

func TestScheduleActiveBeadDeduplication(t *testing.T) {
	statuses := []string{StatusOpen, StatusInProgress, StatusNeedsMe, StatusBlocked}
	for _, status := range statuses {
		t.Run("active_"+status, func(t *testing.T) {
			t0 := time.Date(2026, 6, 15, 2, 0, 10, 0, time.UTC)
			h := newFakeScheduleHarness(t, t0)
			h.nonClosed = []Bead{
				{ID: "existing-1", Title: "Prior run", Status: status, Labels: []string{"schedule:nightly"}},
			}
			cfg := baseScheduleConfig(t)
			cfg.Schedules = map[string]ScheduleConfig{
				"nightly": {
					Cron:         "0 2 * * *",
					Timezone:     "UTC",
					Title:        "Nightly sweep",
					AutoDispatch: true,
				},
			}

			res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
			if err != nil {
				t.Fatalf("evaluateSchedulePass: %v", err)
			}
			if len(res) != 1 || res[0].Outcome != scheduleOutcomeSkippedActive || res[0].ActiveBead != "existing-1" {
				t.Fatalf("results = %+v, want skipped_active for existing-1", res)
			}
			if len(h.created) != 0 || len(h.dispatched) != 0 || len(h.events) != 0 {
				t.Fatalf("expected zero mutations on active dedup: created=%d dispatched=%d events=%d",
					len(h.created), len(h.dispatched), len(h.events))
			}

			// Verify durable schedules.json recorded skipped_active and advanced next_due_at.
			st, err := loadScheduleState()
			if err != nil {
				t.Fatalf("loadScheduleState: %v", err)
			}
			entry := st.Schedules["nightly"]
			if entry.LastOutcome != scheduleOutcomeSkippedActive || entry.LastBeadID != "existing-1" {
				t.Fatalf("state entry = %+v, want skipped_active / existing-1", entry)
			}
			wantNext := time.Date(2026, 6, 16, 2, 0, 0, 0, time.UTC)
			if !entry.NextDueAt.Equal(wantNext) {
				t.Fatalf("NextDueAt = %s, want %s", entry.NextDueAt.Format(time.RFC3339), wantNext.Format(time.RFC3339))
			}

			// Even --force must still respect active-bead deduplication!
			res, err = evaluateSchedulePass(cfg, h.env(), nil, false, "nightly", false, true, "human", time.Time{})
			if err != nil {
				t.Fatalf("forced run: %v", err)
			}
			if len(res) != 1 || res[0].Outcome != scheduleOutcomeSkippedActive || len(h.created) != 0 {
				t.Fatalf("forced run should still skip active bead, got %+v (created=%d)", res, len(h.created))
			}

			// Once the prior bead closes, the schedule can spawn a fresh bead.
			h.nonClosed = []Bead{
				{ID: "existing-1", Title: "Prior run", Status: StatusClosed, Labels: []string{"schedule:nightly"}},
			}
			res, err = evaluateSchedulePass(cfg, h.env(), nil, false, "nightly", false, true, "ticker", time.Time{})
			if err != nil {
				t.Fatalf("post-close run: %v", err)
			}
			if len(res) != 1 || res[0].Outcome != scheduleOutcomeDispatched || res[0].BeadID != "sched-1" {
				t.Fatalf("post-close run = %+v, want dispatched sched-1", res)
			}
		})
	}
}

func TestScheduleAutoDispatchAndAutonomyGating(t *testing.T) {
	t0 := time.Date(2026, 6, 15, 2, 0, 5, 0, time.UTC)

	t.Run("auto_dispatch false creates open bead and emits schedule_created", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		descPath := filepath.Join(t.TempDir(), "mission.md")
		if err := os.WriteFile(descPath, []byte("## Acceptance\n- Sweep passes\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := baseScheduleConfig(t)
		cfg.Schedules = map[string]ScheduleConfig{
			"nightly": {
				Cron:            "0 2 * * *",
				Timezone:        "UTC",
				Repo:            "app",
				Title:           "Nightly flaky-test sweep",
				Description:     "Run nightly flake detection.",
				DescriptionFile: descPath,
				Role:            "investigator",
				Agent:           "pi",
				Priority:        intPtr(1),
				Labels:          []string{"quality", "nightly-tag"},
				Autonomy:        intPtr(3),
				Lock:            "flake-sweep",
				AutoDispatch:    false,
			},
		}

		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeCreated || res[0].BeadID != "sched-1" {
			t.Fatalf("results = %+v", res)
		}
		if len(h.dispatched) != 0 {
			t.Fatalf("expected no dispatch when auto_dispatch=false, got %+v", h.dispatched)
		}
		if len(h.created) != 1 {
			t.Fatalf("created count = %d, want 1", len(h.created))
		}
		c := h.created[0]
		if c.Priority != 1 {
			t.Errorf("priority = %d, want 1", c.Priority)
		}
		if !strings.Contains(c.Description, "Run nightly flake detection.") || !strings.Contains(c.Description, "Sweep passes") {
			t.Errorf("description = %q, want both inline and file content", c.Description)
		}
		for _, wantLabel := range []string{"schedule:nightly", "repo:app", "role:investigator", "lock:flake-sweep", "autonomy:3", "quality", "nightly-tag"} {
			if !slices.Contains(c.Labels, wantLabel) {
				t.Errorf("created labels %v missing %q", c.Labels, wantLabel)
			}
		}
		if len(h.events) != 1 || h.events[0].Kind != EventScheduleCreated || h.events[0].Bead != "sched-1" {
			t.Fatalf("events = %+v, want 1 schedule_created for sched-1", h.events)
		}
	})

	t.Run("auto_dispatch true dispatches at L3+", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 3
		cfg.Schedules = map[string]ScheduleConfig{
			"nightly": {
				Cron:         "0 2 * * *",
				Timezone:     "UTC",
				Title:        "Nightly sweep",
				Role:         "investigator",
				Agent:        "codex",
				AutoDispatch: true,
			},
		}

		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeDispatched || res[0].BeadID != "sched-1" {
			t.Fatalf("results = %+v, want dispatched sched-1", res)
		}
		if len(h.dispatched) != 1 || h.dispatched[0].id != "sched-1" || h.dispatched[0].opts.Kind != "codex" || h.dispatched[0].opts.Role != "investigator" || h.dispatched[0].opts.By != "ticker" {
			t.Fatalf("dispatched = %+v", h.dispatched)
		}
		if len(h.events) != 0 {
			t.Fatalf("expected no inbox event when auto_dispatch succeeds, got %+v", h.events)
		}
	})

	t.Run("auto_dispatch denied at global L2 creates open bead and emits schedule_due", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 2
		cfg.Schedules = map[string]ScheduleConfig{
			"nightly": {
				Cron:         "0 2 * * *",
				Timezone:     "UTC",
				Title:        "Nightly sweep",
				AutoDispatch: true,
			},
		}

		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeAutonomyDenied || res[0].BeadID != "sched-1" {
			t.Fatalf("results = %+v, want autonomy_denied sched-1", res)
		}
		if len(h.dispatched) != 0 {
			t.Fatalf("dispatch must not run when denied: %+v", h.dispatched)
		}
		if len(h.events) != 1 || h.events[0].Kind != EventScheduleDue || h.events[0].Bead != "sched-1" {
			t.Fatalf("events = %+v, want 1 schedule_due for sched-1", h.events)
		}
	})

	t.Run("schedule.autonomy cap below Class 3 blocks auto_dispatch even when global is L5", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 5
		cfg.Schedules = map[string]ScheduleConfig{
			"cautious": {
				Cron:         "0 2 * * *",
				Timezone:     "UTC",
				Title:        "Cautious check",
				Autonomy:     intPtr(2),
				AutoDispatch: true,
			},
		}

		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeAutonomyDenied {
			t.Fatalf("results = %+v, want autonomy_denied", res)
		}
		if len(h.dispatched) != 0 {
			t.Fatalf("expected no dispatch when schedule.autonomy=2")
		}
		if !slices.Contains(h.created[0].Labels, "autonomy:2") {
			t.Fatalf("labels = %v, want autonomy:2", h.created[0].Labels)
		}
		if len(h.events) != 1 || h.events[0].Kind != EventScheduleDue {
			t.Fatalf("events = %+v, want schedule_due", h.events)
		}
	})

	t.Run("schedule.autonomy never silently raises above global dial", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 2
		cfg.Autonomy.Max = 7
		cfg.Schedules = map[string]ScheduleConfig{
			"cannot-raise": {
				Cron:         "0 2 * * *",
				Timezone:     "UTC",
				Title:        "Cannot silently raise",
				Autonomy:     intPtr(5),
				AutoDispatch: true,
			},
		}

		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeAutonomyDenied {
			t.Fatalf("results = %+v, want autonomy_denied", res)
		}
		if len(h.dispatched) != 0 {
			t.Fatalf("dispatch must not bypass global L2 via schedule.autonomy=5")
		}
		if slices.Contains(h.created[0].Labels, "autonomy:5") {
			t.Fatalf("bead must NOT be labeled autonomy:5 when global dial is L2: %v", h.created[0].Labels)
		}
		if !slices.Contains(h.created[0].Labels, "autonomy:2") {
			t.Fatalf("bead should be clamped to autonomy:2, got %v", h.created[0].Labels)
		}
	})

	t.Run("standing schedule reverts to pre-lease standing global level under default-config L8 lease", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		l8 := 8
		h.autoState = autonomyState{
			Level: &l8,
			Leases: map[string]autonomyLease{
				"": {Level: 8, Until: t0.Add(4 * time.Hour), Prev: nil},
			},
		}
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 4
		cfg.Autonomy.Max = 7
		cfg.Schedules = map[string]ScheduleConfig{
			"no-lease": {
				Cron:         "0 2 * * *",
				Timezone:     "UTC",
				Title:        "Must not escalate to L7 under global L8 lease",
				AutoDispatch: false,
			},
		}

		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeCreated {
			t.Fatalf("results = %+v", res)
		}
		if slices.Contains(h.created[0].Labels, "autonomy:7") || slices.Contains(h.created[0].Labels, "autonomy:8") {
			t.Fatalf("bead must NOT escalate to autonomy:7 or autonomy:8 under global L8 lease: %v", h.created[0].Labels)
		}
		if !slices.Contains(h.created[0].Labels, "autonomy:4") {
			t.Fatalf("expected bead to be pinned to pre-lease standing level autonomy:4, got %v", h.created[0].Labels)
		}
	})

	t.Run("standing schedule under supervised L2 + global L8 lease (active or expired) denies auto_dispatch and pins L2", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			until time.Time
		}{
			{"active_lease", t0.Add(4 * time.Hour)},
			{"expired_lease_before_expireLeases", t0.Add(-10 * time.Minute)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newFakeScheduleHarness(t, t0)
				l8 := 8
				prev2 := 2
				h.autoState = autonomyState{
					Level: &l8,
					Leases: map[string]autonomyLease{
						"": {Level: 8, Until: tc.until, Prev: &prev2},
					},
				}
				cfg := baseScheduleConfig(t)
				cfg.Autonomy.Level = 4
				cfg.Autonomy.Max = 7
				cfg.Schedules = map[string]ScheduleConfig{
					"supervised-unset": {
						Cron:         "0 2 * * *",
						Timezone:     "UTC",
						Title:        "Unset autonomy must revert to Prev L2",
						AutoDispatch: true,
					},
					"supervised-capped": {
						Cron:         "0 2 * * *",
						Timezone:     "UTC",
						Title:        "Schedule autonomy=5 must clamp to Prev L2",
						Autonomy:     intPtr(5),
						AutoDispatch: true,
					},
				}

				res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
				if err != nil {
					t.Fatalf("evaluateSchedulePass: %v", err)
				}
				if len(res) != 2 {
					t.Fatalf("results len = %d, want 2: %+v", len(res), res)
				}
				for _, r := range res {
					if r.Outcome != scheduleOutcomeAutonomyDenied {
						t.Errorf("schedule %s outcome = %s, want autonomy_denied", r.Name, r.Outcome)
					}
				}
				if len(h.dispatched) != 0 {
					t.Fatalf("expected 0 dispatches under Prev=L2, got %+v", h.dispatched)
				}
				if len(h.events) != 2 || h.events[0].Kind != EventScheduleDue || h.events[1].Kind != EventScheduleDue {
					t.Fatalf("events = %+v, want 2 schedule_due events", h.events)
				}
				for _, c := range h.created {
					if !slices.Contains(c.Labels, "autonomy:2") {
						t.Errorf("bead %q labels = %v, want autonomy:2 (never L7/L5/L4)", c.Title, c.Labels)
					}
				}
			})
		}
	})

	t.Run("autonomy-off stop file denies auto_dispatch", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		h.autoStopped = true
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 5
		cfg.Schedules = map[string]ScheduleConfig{
			"nightly": {
				Cron:         "0 2 * * *",
				Timezone:     "UTC",
				Title:        "Nightly sweep",
				AutoDispatch: true,
			},
		}

		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeAutonomyDenied || len(h.dispatched) != 0 {
			t.Fatalf("results = %+v, dispatched=%d, want autonomy_denied", res, len(h.dispatched))
		}
		if len(h.events) != 1 || h.events[0].Kind != EventScheduleDue {
			t.Fatalf("events = %+v, want schedule_due", h.events)
		}
	})

	t.Run("dispatch budget exhausted denies auto_dispatch", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 5
		cfg.Autonomy.Budget.Dispatches = 1
		h.jrnRecords = []journalRecord{
			{At: t0.Add(-5 * time.Minute), Kind: journalCheck, Bead: "other-1", Class: 3, Action: "dispatch", Pass: true},
		}
		cfg.Schedules = map[string]ScheduleConfig{
			"nightly": {
				Cron:         "0 2 * * *",
				Timezone:     "UTC",
				Title:        "Nightly sweep",
				AutoDispatch: true,
			},
		}

		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeAutonomyDenied || len(h.dispatched) != 0 {
			t.Fatalf("results = %+v, want autonomy_denied when dispatch budget exhausted", res)
		}
	})

	t.Run("operator --by human overrides Class 3 auto_dispatch gate", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 2
		cfg.Schedules = map[string]ScheduleConfig{
			"nightly": {
				Cron:         "0 2 * * *",
				Timezone:     "UTC",
				Title:        "Nightly sweep",
				Autonomy:     intPtr(2),
				AutoDispatch: true,
			},
		}

		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "nightly", false, true, "human", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeDispatched || len(h.dispatched) != 1 {
			t.Fatalf("results = %+v, dispatched=%d, want dispatched", res, len(h.dispatched))
		}
		if h.dispatched[0].opts.By != "human" {
			t.Errorf("dispatched By = %q, want human", h.dispatched[0].opts.By)
		}
	})

	t.Run("dispatch failure leaves open bead, emits schedule_due, records error", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		h.dispatchErr = fmt.Errorf("%w: lock:ci held by task-9", errResourceLocked)
		cfg := baseScheduleConfig(t)
		cfg.Schedules = map[string]ScheduleConfig{
			"nightly": {
				Cron:         "0 2 * * *",
				Timezone:     "UTC",
				Title:        "Nightly sweep",
				Lock:         "ci",
				AutoDispatch: true,
			},
		}

		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeError || res[0].BeadID != "sched-1" {
			t.Fatalf("results = %+v, want error with BeadID sched-1", res)
		}
		if len(h.events) != 1 || h.events[0].Kind != EventScheduleDue {
			t.Fatalf("events = %+v, want schedule_due on dispatch failure", h.events)
		}
		st, _ := loadScheduleState()
		if st.Schedules["nightly"].LastOutcome != scheduleOutcomeError || st.Schedules["nightly"].LastBeadID != "sched-1" {
			t.Fatalf("state = %+v", st.Schedules["nightly"])
		}
	})

	t.Run("missing description_file fails closed without creating bead", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		cfg := baseScheduleConfig(t)
		cfg.Schedules = map[string]ScheduleConfig{
			"broken-desc": {
				Cron:            "0 2 * * *",
				Timezone:        "UTC",
				Title:           "Broken description file",
				DescriptionFile: filepath.Join(t.TempDir(), "does-not-exist.md"),
			},
		}

		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeError || len(h.created) != 0 {
			t.Fatalf("results = %+v, created=%d, want error with 0 created", res, len(h.created))
		}
	})
}

func TestScheduleInboxReconciliation(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Date(2026, 6, 15, 2, 0, 5, 0, time.UTC)

	if err := writeEvent(Event{
		Bead:    "sched-open",
		Kind:    EventScheduleCreated,
		Summary: "schedule nightly created sched-open",
		At:      now,
	}); err != nil {
		t.Fatalf("writeEvent schedule_created: %v", err)
	}
	if err := writeEvent(Event{
		Bead:    "sched-due",
		Kind:    EventScheduleDue,
		Summary: "schedule nightly created sched-due (auto_dispatch denied)",
		At:      now.Add(time.Second),
	}); err != nil {
		t.Fatalf("writeEvent schedule_due: %v", err)
	}

	// While both beads remain open, reconcileInbox must preserve both events.
	openShow := func(id string) (Bead, error) {
		return Bead{ID: id, Status: StatusOpen}, nil
	}
	if err := reconcileInbox(nil, openShow); err != nil {
		t.Fatalf("reconcileInbox open: %v", err)
	}
	items, err := readInbox()
	if err != nil || len(items) != 2 {
		t.Fatalf("items while open = %d (err=%v), want 2", len(items), err)
	}

	// Once sched-open is dispatched (in_progress) and sched-due is closed,
	// both events are archived cleanly.
	threads := []Thread{
		{Bead: Bead{ID: "sched-open", Status: StatusInProgress}, Agent: &Agent{Name: "sched-open", Status: "working"}},
	}
	closedShow := func(id string) (Bead, error) {
		if id == "sched-due" {
			return Bead{ID: id, Status: StatusClosed}, nil
		}
		return Bead{}, errBeadNotFound
	}
	if err := reconcileInbox(threads, closedShow); err != nil {
		t.Fatalf("reconcileInbox resolved: %v", err)
	}
	items, err = readInbox()
	if err != nil || len(items) != 0 {
		t.Fatalf("items after dispatch/close = %d (err=%v), want 0", len(items), err)
	}
}

func TestScheduleDurableStateAndZeroChurnTicker(t *testing.T) {
	t.Run("zero schedules performs zero work and zero disk writes", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
		cfg := baseScheduleConfig(t)
		tk := Ticker{
			cfg:          cfg,
			log:          log.New(&bytes.Buffer{}, "", 0),
			scheduleGate: &scheduleTickerGate{},
		}
		tk.checkSchedules(nil, time.Date(2026, 6, 15, 2, 0, 10, 0, time.UTC))
		if _, err := os.Stat(scheduleStatePath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("schedules.json created with no schedules: %v", err)
		}
		if _, err := os.Stat(scheduleLockPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("schedules.lock created with no schedules: %v", err)
		}
	})

	t.Run("not-due cron ticks perform zero subprocesses and zero disk writes, then fire across boundary", func(t *testing.T) {
		t0 := time.Date(2026, 6, 15, 1, 59, 10, 0, time.UTC)
		h := newFakeScheduleHarness(t, t0)
		cfg := baseScheduleConfig(t)
		cfg.Schedules = map[string]ScheduleConfig{
			"nightly": {
				Cron:     "0 2 * * *",
				Timezone: "UTC",
				Title:    "Nightly sweep",
			},
		}
		env := h.env()
		tk := Ticker{
			cfg:          cfg,
			log:          log.New(&bytes.Buffer{}, "", 0),
			scheduleEnv:  &env,
			scheduleGate: &scheduleTickerGate{},
		}

		// Tick 1 at 01:59:10 -> not due; zero disk writes, zero subprocesses.
		tk.checkSchedules([]Bead{}, t0)
		if _, err := os.Stat(scheduleStatePath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("schedules.json must not be created when nothing is due")
		}
		if _, err := os.Stat(scheduleLockPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("schedules.lock must not be created when nothing is due")
		}
		if h.nonClosedN != 0 || len(h.created) != 0 {
			t.Fatalf("expected 0 calls on no-op tick: nonClosed=%d created=%d", h.nonClosedN, len(h.created))
		}

		// Tick 2 at 01:59:40 (30s later) -> throttled (< 1m).
		h.now = t0.Add(30 * time.Second)
		tk.checkSchedules([]Bead{}, h.now)
		if len(h.created) != 0 {
			t.Fatalf("expected throttled tick to do nothing")
		}

		// Tick 3 at 02:01:05 (even though 02:00 minute was crossed between ticks!)
		// The in-memory anchor (01:59:10) catches 02:00:00 and fires once!
		h.now = time.Date(2026, 6, 15, 2, 1, 5, 0, time.UTC)
		tk.checkSchedules([]Bead{}, h.now)
		if len(h.created) != 1 {
			t.Fatalf("expected 1 created bead after crossing 02:00 boundary, got %d", len(h.created))
		}
		// Ticker reuses allBeads passed into checkSchedules -> zero extra nonClosed() spawns!
		if h.nonClosedN != 0 {
			t.Fatalf("ticker should reuse allBeads instead of calling nonClosed(), got %d calls", h.nonClosedN)
		}

		// Subsequent tick at 02:02:10 -> zero churn, schedules.json mtime unchanged.
		info1, err := os.Stat(scheduleStatePath())
		if err != nil {
			t.Fatalf("stat schedules.json: %v", err)
		}
		h.now = time.Date(2026, 6, 15, 2, 2, 10, 0, time.UTC)
		tk.checkSchedules(h.nonClosed, h.now)
		info2, err := os.Stat(scheduleStatePath())
		if err != nil {
			t.Fatalf("stat schedules.json after no-op: %v", err)
		}
		if !info2.ModTime().Equal(info1.ModTime()) || len(h.created) != 1 {
			t.Fatalf("subsequent tick churned schedules.json or double-fired (created=%d)", len(h.created))
		}
	})

	t.Run("corrupt schedules.json fails closed and preserves ticker anchor across transient error", func(t *testing.T) {
		t0 := time.Date(2026, 6, 15, 1, 59, 10, 0, time.UTC)
		h := newFakeScheduleHarness(t, t0)
		cfg := baseScheduleConfig(t)
		cfg.Schedules = map[string]ScheduleConfig{
			"nightly": {
				Cron:     "0 2 * * *",
				Timezone: "UTC",
				Title:    "Nightly sweep",
			},
		}
		env := h.env()
		tk := Ticker{
			cfg:          cfg,
			log:          log.New(&bytes.Buffer{}, "", 0),
			scheduleEnv:  &env,
			scheduleGate: &scheduleTickerGate{},
		}

		// Tick 1 at 01:59:10 succeeds (nothing due) -> sets lastSuccess = 01:59:10.
		tk.checkSchedules([]Bead{}, t0)
		if len(h.created) != 0 {
			t.Fatalf("tick 1 unexpected create")
		}

		// Corrupt schedules.json during the 02:00:10 tick (transient error).
		if err := os.WriteFile(scheduleStatePath(), []byte("{not valid json"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.now = time.Date(2026, 6, 15, 2, 0, 10, 0, time.UTC)
		tk.checkSchedules([]Bead{}, h.now)
		if len(h.created) != 0 {
			t.Fatalf("corrupt schedules.json must fail closed without creating beads")
		}

		// Direct evaluateSchedulePass also returns an error while corrupt.
		if _, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{}); err == nil {
			t.Fatalf("expected error on corrupt schedules.json, got nil")
		}

		// Transient error clears before the next minute tick (02:01:15):
		// preserved lastSuccess anchor (01:59:10) still catches 02:00:00 and fires!
		if err := os.Remove(scheduleStatePath()); err != nil {
			t.Fatal(err)
		}
		h.now = time.Date(2026, 6, 15, 2, 1, 15, 0, time.UTC)
		tk.checkSchedules([]Bead{}, h.now)
		if len(h.created) != 1 {
			t.Fatalf("expected preserved anchor to catch missed 02:00 boundary after transient error cleared, got created=%d", len(h.created))
		}
	})
}

func TestScheduleCLI(t *testing.T) {
	t0 := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	h := newFakeScheduleHarness(t, t0)
	cfg := baseScheduleConfig(t)
	cfg.Autonomy.Level = 5
	cfg.Schedules = map[string]ScheduleConfig{
		"due-now": {
			Every: "6h",
			Title: "Due interval mission",
			Repo:  "app",
		},
		"later-cron": {
			Cron:         "0 2 * * *",
			Timezone:     "UTC",
			Title:        "Nightly mission",
			AutoDispatch: true,
		},
		"paused-one": {
			Enabled: boolPtr(false),
			Every:   "24h",
			Title:   "Paused mission",
		},
	}

	// 1. help
	var out bytes.Buffer
	if err := scheduleCmd(cfg, h.env(), []string{"help"}, &out); err != nil {
		t.Fatalf("schedule help: %v", err)
	}
	if !strings.Contains(out.String(), "quartermaster schedule list") {
		t.Fatalf("help output = %q", out.String())
	}

	// 2. list --json (structural assertions)
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"list", "--json"}, &out); err != nil {
		t.Fatalf("schedule list --json: %v", err)
	}
	var summaries []ScheduleSummary
	if err := json.Unmarshal(out.Bytes(), &summaries); err != nil {
		t.Fatalf("unmarshal list --json: %v\noutput: %s", err, out.String())
	}
	if len(summaries) != 3 {
		t.Fatalf("summaries len = %d, want 3", len(summaries))
	}
	if summaries[0].Name != "due-now" || !summaries[0].Due || !summaries[0].Enabled {
		t.Errorf("summaries[0] = %+v, want due-now enabled & due", summaries[0])
	}
	if summaries[1].Name != "later-cron" || summaries[1].Due || summaries[1].NextDueAt == nil {
		t.Errorf("summaries[1] = %+v, want later-cron not due with next_due_at", summaries[1])
	}
	if summaries[2].Name != "paused-one" || summaries[2].Enabled || summaries[2].NextDueAt != nil {
		t.Errorf("summaries[2] = %+v, want paused-one disabled with nil next_due_at", summaries[2])
	}

	// 3. list tabular
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"list"}, &out); err != nil {
		t.Fatalf("schedule list: %v", err)
	}
	for _, want := range []string{"NAME", "due-now", "later-cron", "paused-one", "paused"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("tabular list missing %q:\n%s", want, out.String())
		}
	}

	// 4. check --dry-run --json mutates nothing
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"check", "--dry-run", "--json"}, &out); err != nil {
		t.Fatalf("schedule check --dry-run --json: %v", err)
	}
	var dryRes []ScheduleRunResult
	if err := json.Unmarshal(out.Bytes(), &dryRes); err != nil {
		t.Fatalf("unmarshal check --dry-run --json: %v", err)
	}
	if len(dryRes) != 1 || dryRes[0].Name != "due-now" || !dryRes[0].DryRun || dryRes[0].Outcome != scheduleOutcomeCreated {
		t.Fatalf("dryRes = %+v, want 1 dry_run created due-now", dryRes)
	}
	if len(h.created) != 0 || len(h.events) != 0 {
		t.Fatalf("dry-run mutated state: created=%d events=%d", len(h.created), len(h.events))
	}
	if _, err := os.Stat(scheduleStatePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run wrote schedules.json")
	}

	// 5. check (live) fires due-now and leaves later-cron alone
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"check", "--json"}, &out); err != nil {
		t.Fatalf("schedule check --json: %v", err)
	}
	var checkRes []ScheduleRunResult
	if err := json.Unmarshal(out.Bytes(), &checkRes); err != nil {
		t.Fatalf("unmarshal check --json: %v", err)
	}
	if len(checkRes) != 1 || checkRes[0].Name != "due-now" || checkRes[0].Outcome != scheduleOutcomeCreated || checkRes[0].BeadID != "sched-1" {
		t.Fatalf("checkRes = %+v, want created sched-1", checkRes)
	}

	// 6. second check reports no schedules due
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"check"}, &out); err != nil {
		t.Fatalf("second schedule check: %v", err)
	}
	if !strings.Contains(out.String(), "no schedules due") {
		t.Fatalf("second check output = %q, want 'no schedules due'", out.String())
	}

	// 7. run later-cron without --force reports not_due and does not fire
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"run", "later-cron", "--json"}, &out); err != nil {
		t.Fatalf("schedule run later-cron: %v", err)
	}
	var notDueRes ScheduleRunResult
	if err := json.Unmarshal(out.Bytes(), &notDueRes); err != nil {
		t.Fatalf("unmarshal notDueRes: %v", err)
	}
	if notDueRes.Outcome != scheduleOutcomeNotDue || len(h.dispatched) != 0 {
		t.Fatalf("notDueRes = %+v, dispatched=%d", notDueRes, len(h.dispatched))
	}

	// 8. run later-cron --force --dry-run previews dispatch without mutating
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"run", "later-cron", "--force", "--dry-run", "--json"}, &out); err != nil {
		t.Fatalf("schedule run --force --dry-run: %v", err)
	}
	var forceDry ScheduleRunResult
	if err := json.Unmarshal(out.Bytes(), &forceDry); err != nil {
		t.Fatalf("unmarshal forceDry: %v", err)
	}
	if !forceDry.DryRun || forceDry.Outcome != scheduleOutcomeDispatched || len(h.dispatched) != 0 {
		t.Fatalf("forceDry = %+v, dispatched=%d", forceDry, len(h.dispatched))
	}

	// 9. run later-cron --force --by human dispatches
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"run", "later-cron", "--force", "--by", "human", "--json"}, &out); err != nil {
		t.Fatalf("schedule run --force --by human: %v", err)
	}
	var forceRun ScheduleRunResult
	if err := json.Unmarshal(out.Bytes(), &forceRun); err != nil {
		t.Fatalf("unmarshal forceRun: %v", err)
	}
	if forceRun.Outcome != scheduleOutcomeDispatched || forceRun.BeadID != "sched-2" {
		t.Fatalf("forceRun = %+v, want dispatched sched-2", forceRun)
	}

	// 10. run later-cron --force again hits active-bead dedup
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"run", "later-cron", "--force", "--json"}, &out); err != nil {
		t.Fatalf("second forced run: %v", err)
	}
	var dedupRun ScheduleRunResult
	if err := json.Unmarshal(out.Bytes(), &dedupRun); err != nil {
		t.Fatalf("unmarshal dedupRun: %v", err)
	}
	if dedupRun.Outcome != scheduleOutcomeSkippedActive || dedupRun.ActiveBead != "sched-2" {
		t.Fatalf("dedupRun = %+v, want skipped_active sched-2", dedupRun)
	}

	// 11. list --json now reflects active beads and last outcomes
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"list", "--json"}, &out); err != nil {
		t.Fatalf("list after runs: %v", err)
	}
	summaries = nil
	if err := json.Unmarshal(out.Bytes(), &summaries); err != nil {
		t.Fatalf("unmarshal post-run list: %v", err)
	}
	if summaries[0].ActiveBead != "sched-1" || summaries[0].LastOutcome != scheduleOutcomeCreated {
		t.Errorf("post-run summaries[0] = %+v", summaries[0])
	}
	if summaries[1].ActiveBead != "sched-2" || summaries[1].ActiveStatus != StatusInProgress || summaries[1].LastOutcome != scheduleOutcomeSkippedActive {
		t.Errorf("post-run summaries[1] = %+v", summaries[1])
	}

	// 12. disabled schedule fails without --force and runs with --force
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"run", "paused-one"}, &out); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("run disabled without --force = %v, want disabled error", err)
	}
	out.Reset()
	if err := scheduleCmd(cfg, h.env(), []string{"run", "paused-one", "--force"}, &out); err != nil {
		t.Fatalf("run disabled with --force: %v", err)
	}
	if !strings.Contains(out.String(), "CREATED") || !strings.Contains(out.String(), "sched-3") {
		t.Fatalf("run paused-one --force output = %q", out.String())
	}

	// 13. error paths: unknown schedule, unknown subcommand, extra positional args
	if err := scheduleCmd(cfg, h.env(), []string{"run", "nope"}, &out); err == nil {
		t.Errorf("expected error for unknown schedule")
	}
	if err := scheduleCmd(cfg, h.env(), []string{"bogus"}, &out); err == nil {
		t.Errorf("expected error for unknown subcommand")
	}
	if err := scheduleCmd(cfg, h.env(), []string{"list", "extra"}, &out); err == nil {
		t.Errorf("expected error for extra arg on list")
	}
	if err := scheduleCmd(cfg, h.env(), []string{"run"}, &out); err == nil {
		t.Errorf("expected error for missing name on run")
	}
}

func TestScheduleRoleClassGating(t *testing.T) {
	t0 := time.Date(2026, 6, 15, 2, 0, 5, 0, time.UTC)

	t.Run("role:rollout targeting prod requires Class 7 and is denied at L5", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 5
		cfg.Autonomy.Prod = []string{"*prod*"}
		cfg.Schedules = map[string]ScheduleConfig{
			"prod-check": {
				Cron:         "0 2 * * *",
				Timezone:     "UTC",
				Title:        "Prod rollout check",
				Role:         "rollout",
				Labels:       []string{"rollout-target:prod-us"},
				AutoDispatch: true,
			},
		}
		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeAutonomyDenied || len(h.dispatched) != 0 {
			t.Fatalf("results = %+v, dispatched=%d, want autonomy_denied", res, len(h.dispatched))
		}
		if len(h.events) != 1 || h.events[0].Kind != EventScheduleDue {
			t.Fatalf("events = %+v, want schedule_due", h.events)
		}
	})

	t.Run("role:autoresearch without default_spend_usd denies auto_dispatch even for --by human in dry-run", func(t *testing.T) {
		h := newFakeScheduleHarness(t, t0)
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 7
		cfg.Schedules = map[string]ScheduleConfig{
			"nightly-opt": {
				Cron:         "0 2 * * *",
				Timezone:     "UTC",
				Title:        "Nightly optimization",
				Role:         "autoresearch",
				AutoDispatch: true,
			},
		}
		res, err := evaluateSchedulePass(cfg, h.env(), nil, false, "", false, false, "ticker", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeAutonomyDenied || len(h.dispatched) != 0 {
			t.Fatalf("results = %+v, dispatched=%d, want autonomy_denied", res, len(h.dispatched))
		}
		// Dry-run with --by human must also report autonomy_denied to match live dispatch.
		h.nonClosed = nil
		dryRes, err := evaluateSchedulePass(cfg, h.env(), nil, false, "nightly-opt", true, true, "human", time.Time{})
		if err != nil {
			t.Fatalf("dry-run --by human: %v", err)
		}
		if len(dryRes) != 1 || dryRes[0].Outcome != scheduleOutcomeAutonomyDenied || !dryRes[0].DryRun {
			t.Fatalf("dry-run --by human = %+v, want dry_run autonomy_denied", dryRes)
		}
	})
}

func TestScheduleTickerOnceIntegration(t *testing.T) {
	tk, st, _ := inboxTickerFixture(t)
	now := time.Date(2026, 6, 15, 1, 59, 15, 0, time.UTC)
	tk.now = func() time.Time { return now }
	tk.scheduleGate = &scheduleTickerGate{}
	tk.cfg.Schedules = map[string]ScheduleConfig{
		"nightly": {
			Cron:     "0 2 * * *",
			Timezone: "UTC",
			Title:    "Nightly flaky-test sweep",
		},
	}

	var created []BeadCreateOpts
	var nonClosedCalls int
	env := ScheduleEnv{
		nonClosed: func() ([]Bead, error) {
			nonClosedCalls++
			return nil, nil
		},
		create: func(opts BeadCreateOpts) (Bead, error) {
			created = append(created, opts)
			return Bead{
				ID:     "sched-tick-1",
				Title:  opts.Title,
				Status: StatusOpen,
				Labels: slices.Clone(opts.Labels),
			}, nil
		},
		event: writeEvent,
		autonomy: func() (autonomyState, bool, error) {
			return autonomyState{}, false, nil
		},
		readJrn: func(time.Time) ([]journalRecord, error) { return nil, nil },
	}
	tk.scheduleEnv = &env

	// Tick 1 (01:59:15): not due -> zero disk writes, zero inbox events.
	if err := tk.once(st); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if len(created) != 0 || nonClosedCalls != 0 {
		t.Fatalf("tick 1 unexpected work: created=%d nonClosed=%d", len(created), nonClosedCalls)
	}
	if _, err := os.Stat(scheduleStatePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tick 1 should not write schedules.json")
	}

	// Tick 2 (02:00:20): crosses 02:00 -> creates bead and writes schedule_created to inbox.
	now = time.Date(2026, 6, 15, 2, 0, 20, 0, time.UTC)
	if err := tk.once(st); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if len(created) != 1 || nonClosedCalls != 0 {
		t.Fatalf("tick 2: created=%d (want 1) nonClosed=%d (want 0)", len(created), nonClosedCalls)
	}
	items, err := readInbox()
	if err != nil || len(items) != 1 || items[0].Kind != EventScheduleCreated || items[0].Bead != "sched-tick-1" {
		t.Fatalf("inbox after tick 2 = %+v (err=%v), want 1 schedule_created for sched-tick-1", items, err)
	}

	// Tick 3 (02:00:35): bead is open, throttled -> schedule_created stays in inbox and no duplicate bead.
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"sched-tick-1","title":"Nightly flaky-test sweep","status":"open","labels":["schedule:nightly"]}]`)
	now = time.Date(2026, 6, 15, 2, 0, 35, 0, time.UTC)
	if err := tk.once(st); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	if len(created) != 1 {
		t.Fatalf("tick 3 double-created bead: %d", len(created))
	}
	items, err = readInbox()
	if err != nil || len(items) != 1 || items[0].Kind != EventScheduleCreated {
		t.Fatalf("inbox after tick 3 = %+v (err=%v), want schedule_created preserved while open", items, err)
	}
}

func TestBeadScheduleLabelParsing(t *testing.T) {
	cases := []struct {
		name    string
		labels  []string
		want    string
		wantErr bool
	}{
		{"none", []string{"role:reviewer"}, "", false},
		{"single", []string{"schedule:pr-review", "role:reviewer"}, "pr-review", false},
		{"duplicate identical", []string{"schedule:pr-review", "schedule:pr-review"}, "pr-review", false},
		{"empty schedule label", []string{"schedule:"}, "", true},
		{"whitespace schedule label", []string{"schedule: pr-review"}, "", true},
		{"multiple distinct schedules", []string{"schedule:pr-review", "schedule:other"}, "", true},
	}
	for _, tc := range cases {
		got, err := beadSchedule(Bead{ID: "b-1", Labels: tc.labels})
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("%s: beadSchedule(%v) = (%q, %v), want (%q, err=%v)", tc.name, tc.labels, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestScheduleAllowActionsCreationAndAutoDispatch(t *testing.T) {
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	t.Run("created schedule bead matches allow_actions and appears in summary JSON", func(t *testing.T) {
		f := newFakeScheduleHarness(t, now)
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 5
		cfg.Schedules = map[string]ScheduleConfig{
			"pr-review": {
				Every:        "30m",
				Title:        "Periodic PR review",
				Role:         "reviewer",
				Autonomy:     ptr(5),
				AllowActions: []string{"approve"},
			},
		}

		res, err := evaluateSchedulePass(cfg, f.env(), nil, false, "", false, false, "coordinator", time.Time{})
		if err != nil {
			t.Fatalf("evaluateSchedulePass: %v", err)
		}
		if len(res) != 1 || res[0].Outcome != scheduleOutcomeCreated {
			t.Fatalf("res = %+v", res)
		}
		if len(f.nonClosed) != 1 {
			t.Fatalf("created beads = %d, want 1", len(f.nonClosed))
		}
		created := f.nonClosed[0]
		if schedName, ok := cfg.scheduleAllowsAction(created, "approve", actionClasses["approve"], autonomyState{}, false, nil); !ok || schedName != "pr-review" {
			t.Fatalf("scheduleAllowsAction(created, approve) = (%q, %v), want (pr-review, true); labels=%v", schedName, ok, created.Labels)
		}
		if _, ok := cfg.scheduleAllowsAction(created, "delete", actionClasses["delete"], autonomyState{}, false, nil); ok {
			t.Fatal("scheduleAllowsAction unexpectedly allowed delete")
		}

		var buf bytes.Buffer
		if err := scheduleCmd(cfg, f.env(), []string{"list", "--json"}, &buf); err != nil {
			t.Fatalf("schedule list --json: %v", err)
		}
		var rows []ScheduleSummary
		if err := json.Unmarshal(buf.Bytes(), &rows); err != nil {
			t.Fatalf("unmarshal schedule list: %v", err)
		}
		if len(rows) != 1 || !slices.Equal(rows[0].AllowActions, []string{"approve"}) {
			t.Fatalf("rows = %+v, want allow_actions=[approve]", rows)
		}
	})

	t.Run("allow_actions dispatch permits auto_dispatch at L2 while respecting autonomy off and rollout elevation", func(t *testing.T) {
		f := newFakeScheduleHarness(t, now)
		cfg := baseScheduleConfig(t)
		cfg.Autonomy.Level = 2
		cfg.Autonomy.Prod = []string{"*prod*"}
		cfg.Schedules = map[string]ScheduleConfig{
			"dispatch-ok": {
				Every:        "1h",
				Title:        "Allowed auto-dispatch",
				Role:         "investigator",
				AutoDispatch: true,
				AllowActions: []string{"dispatch"},
			},
			"approve-only": {
				Every:        "1h",
				Title:        "Approve-only cannot auto-dispatch at L2",
				Role:         "reviewer",
				AutoDispatch: true,
				AllowActions: []string{"approve"},
			},
			"rollout-prod": {
				Every:        "1h",
				Title:        "Prod rollout cannot bypass class 7 via dispatch allow_actions",
				Role:         "rollout",
				Labels:       []string{"rollout-target:org/app/prod"},
				AutoDispatch: true,
				AllowActions: []string{"dispatch"},
			},
		}

		res, err := evaluateSchedulePass(cfg, f.env(), nil, false, "dispatch-ok", true, false, "coordinator", time.Time{})
		if err != nil || len(res) != 1 || res[0].Outcome != scheduleOutcomeDispatched {
			t.Fatalf("dispatch-ok dry-run: res=%+v err=%v, want dispatched", res, err)
		}

		res, err = evaluateSchedulePass(cfg, f.env(), nil, false, "approve-only", true, false, "coordinator", time.Time{})
		if err != nil || len(res) != 1 || res[0].Outcome != scheduleOutcomeAutonomyDenied {
			t.Fatalf("approve-only dry-run: res=%+v err=%v, want autonomy_denied", res, err)
		}

		res, err = evaluateSchedulePass(cfg, f.env(), nil, false, "rollout-prod", true, false, "coordinator", time.Time{})
		if err != nil || len(res) != 1 || res[0].Outcome != scheduleOutcomeAutonomyDenied {
			t.Fatalf("rollout-prod dry-run: res=%+v err=%v, want autonomy_denied", res, err)
		}

		// Global autonomy-off must deny even allow_actions = ["dispatch"].
		f.autoStopped = true
		res, err = evaluateSchedulePass(cfg, f.env(), nil, false, "dispatch-ok", true, false, "coordinator", time.Time{})
		if err != nil || len(res) != 1 || res[0].Outcome != scheduleOutcomeAutonomyDenied || !strings.Contains(res[0].Reason, "autonomy is off") {
			t.Fatalf("dispatch-ok while stopped: res=%+v err=%v, want autonomy_denied with autonomy is off", res, err)
		}
	})
}
