package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLinearKey(t *testing.T) {
	cases := []struct {
		name     string
		b        Task
		prefixes []string
		want     string
	}{
		{"title beats notes", Task{Title: "ENG-1102: root the hosts", Notes: "Linear ENG-900"}, nil, "ENG-1102"},
		{"a Linear: note when the title has none", Task{Title: "Root the hosts", Notes: "blocked by ENG-900\nLinear: OPS-3"}, nil, "OPS-3"},
		{"passing mentions in notes are not the task's issue", Task{Title: "Root the hosts", Notes: "blocked by ENG-900"}, nil, ""},
		{"prefixes skip other teams", Task{Title: "OPS-3 follow-up", Notes: "Linear ENG-900"}, []string{"ENG"}, "ENG-900"},
		{"prefixes reject everything else", Task{Title: "P0-1 outage"}, []string{"ENG"}, ""},
		{"denylist without prefixes", Task{Title: "Pin SHA-256 and UTF-8 handling", Notes: "Linear: RFC-9110 then WEB-12"}, nil, "WEB-12"},
		{"parts of longer tokens", Task{Title: "us-west US-EAST-2 RSA-OAEP-256 [a-zA-Z0-9] GLM-5.3", Notes: "tj/eng-1102-fix"}, nil, ""},
		{"none", Task{Title: "Fix the thing"}, nil, ""},
	}
	for _, c := range cases {
		if got := linearKey(c.b, c.prefixes); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestStateLineEndsWithLinearKey(t *testing.T) {
	pr := openPR()
	pr.ReviewDecision = "APPROVED"
	th := thread(task(StatusInProgress), agent("idle", 1), pr)
	th.Linear = "ENG-1102"
	if got := stateLine(th); got != "review · PR #7 approved · ENG-1102" {
		t.Errorf("got %q", got)
	}
}

func linearSection(threads []Thread) string {
	out := renderContext(Config{Repo: "/r", Tracker: trackerLinear}, threads, nil, nil, nil, TickerState{}, nil, t0)
	_, sec, ok := strings.Cut(out, "## Linear")
	if !ok {
		return ""
	}
	sec, _, _ = strings.Cut(sec, "\n## ")
	return sec
}

func TestContextLinearSection(t *testing.T) {
	open := thread(Task{ID: "backend-a1", Status: StatusInProgress}, agent("idle", 1), &PR{Number: 7, State: "OPEN", Title: "ENG-1102: root the hosts"})
	open.Linear = "ENG-1102"
	merged := thread(Task{ID: "backend-a2", Status: StatusInProgress}, agent("idle", 1), &PR{Number: 8, State: "MERGED", Title: "ENG-900: pin it", MergedAt: t0.Add(-time.Hour)})
	merged.Linear = "ENG-900"
	untitled := thread(Task{ID: "backend-a3", Status: StatusInProgress}, agent("idle", 1), &PR{Number: 9, State: "OPEN", IsDraft: true, Title: "Tune retries"})
	untitled.Linear = "ENG-11"
	sec := linearSection([]Thread{open, merged, untitled})
	for _, want := range []string{"- ENG-1102 → In Review (PR #7 open)\n", "- ENG-900 → Done (PR #8 merged)\n", "- PR #9 title lacks ENG-11\n"} {
		if !strings.Contains(sec, want) {
			t.Errorf("missing %q in:%s", want, sec)
		}
	}
	if strings.Contains(sec, "ENG-11 → In Review") {
		t.Errorf("a draft PR is not in review:%s", sec)
	}
}

func TestContextLinearSectionOmittedWithoutKeys(t *testing.T) {
	th := thread(task(StatusInProgress), agent("idle", 1), openPR())
	if out := renderContext(Config{Repo: "/r"}, []Thread{th}, nil, nil, nil, TickerState{}, nil, t0); strings.Contains(out, "## Linear") {
		t.Errorf("got a Linear section:\n%s", out)
	}
}

func TestBriefNamesLinearIssue(t *testing.T) {
	b := Task{ID: "backend-a1", Title: "ENG-1102: root the hosts"}
	if got := brief(defaultConfig(), b, "tj/x", "/w", "ENG-1102", ""); !strings.Contains(got, "Linear issue: ENG-1102. Prefix the PR title with `ENG-1102: `") {
		t.Errorf("got %q", got)
	}
	if got := brief(defaultConfig(), b, "tj/x", "/w", "", ""); strings.Contains(got, "Linear") {
		t.Errorf("brief without Linear key should omit all Linear instructions, got:\n%s", got)
	}
}

func TestTrackerConfigValidation(t *testing.T) {
	writeCfg := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	valid := []struct {
		name        string
		body        string
		wantTracker string
		wantEnabled bool
	}{
		{
			name:        "unset tracker with no linear settings defaults disabled",
			body:        "repo = \"/tmp/repo\"\n",
			wantTracker: "",
			wantEnabled: false,
		},
		{
			name:        "explicit tracker none",
			body:        "repo = \"/tmp/repo\"\ntracker = \"none\"\n",
			wantTracker: "none",
			wantEnabled: false,
		},
		{
			name:        "explicit tracker none overrides prefixes and workspace",
			body:        "repo = \"/tmp/repo\"\ntracker = \"none\"\nlinear_prefixes = [\"ENG\"]\nlinear_workspace = \"acme\"\n",
			wantTracker: "none",
			wantEnabled: false,
		},
		{
			name:        "explicit tracker linear without prefixes or workspace",
			body:        "repo = \"/tmp/repo\"\ntracker = \"linear\"\n",
			wantTracker: "linear",
			wantEnabled: true,
		},
		{
			name:        "unset tracker with linear_prefixes stays enabled for backwards compatibility",
			body:        "repo = \"/tmp/repo\"\nlinear_prefixes = [\"ENG\"]\n",
			wantTracker: "",
			wantEnabled: true,
		},
		{
			name:        "unset tracker with linear_workspace stays enabled for backwards compatibility",
			body:        "repo = \"/tmp/repo\"\nlinear_workspace = \"acme\"\n",
			wantTracker: "",
			wantEnabled: true,
		},
		{
			name:        "unset tracker with whitespace-only linear_workspace stays disabled",
			body:        "repo = \"/tmp/repo\"\nlinear_workspace = \"   \"\n",
			wantTracker: "",
			wantEnabled: false,
		},
	}

	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			writeCfg(t, tc.body)
			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.Tracker != tc.wantTracker {
				t.Errorf("Tracker = %q, want %q", cfg.Tracker, tc.wantTracker)
			}
			if got := cfg.linearEnabled(); got != tc.wantEnabled {
				t.Errorf("linearEnabled() = %v, want %v", got, tc.wantEnabled)
			}
		})
	}

	for _, bad := range []string{"jira", "shortcut", "youtrack", "Linear", "NONE", " ", " linear "} {
		t.Run("rejects invalid tracker "+bad, func(t *testing.T) {
			writeCfg(t, fmt.Sprintf("repo = \"/tmp/repo\"\ntracker = %q\n", bad))
			_, err := loadConfig()
			if err == nil {
				t.Fatalf("loadConfig accepted invalid tracker %q", bad)
			}
			if !strings.Contains(err.Error(), "tracker") {
				t.Errorf("error %q should mention tracker", err)
			}
		})
	}
}

func TestConfigLinearEnabledKeyAndURL(t *testing.T) {
	jiraTask := Task{
		ID:    "app-1",
		Title: "PROJ-123: Migrate billing webhooks",
		Notes: "Linear: ENG-42\nLinear: https://linear.app/acme/issue/ENG-42",
	}

	cases := []struct {
		name        string
		cfg         Config
		wantEnabled bool
		wantKey     string
		wantURL     string
	}{
		{
			name:        "empty config disables Linear",
			cfg:         Config{},
			wantEnabled: false,
			wantKey:     "",
			wantURL:     "",
		},
		{
			name: "tracker none disables Linear even with prefixes and workspace",
			cfg: Config{
				Tracker:         "none",
				LinearPrefixes:  []string{"PROJ", "ENG"},
				LinearWorkspace: "acme",
			},
			wantEnabled: false,
			wantKey:     "",
			wantURL:     "",
		},
		{
			name: "unset tracker with linear_prefixes preserves Linear",
			cfg: Config{
				LinearPrefixes: []string{"ENG"},
			},
			wantEnabled: true,
			wantKey:     "ENG-42",
			wantURL:     "https://linear.app/acme/issue/ENG-42",
		},
		{
			name: "unset tracker with linear_workspace preserves Linear",
			cfg: Config{
				LinearWorkspace: "acme",
			},
			wantEnabled: true,
			wantKey:     "PROJ-123",
			wantURL:     "https://linear.app/acme/issue/PROJ-123",
		},
		{
			name: "explicit tracker linear enables without prefixes or workspace",
			cfg: Config{
				Tracker: "linear",
			},
			wantEnabled: true,
			wantKey:     "PROJ-123",
			wantURL:     "",
		},
		{
			name: "explicit tracker linear respects linear_prefixes filter",
			cfg: Config{
				Tracker:         "linear",
				LinearPrefixes:  []string{"OPS"},
				LinearWorkspace: "acme",
			},
			wantEnabled: true,
			wantKey:     "",
			wantURL:     "",
		},
		{
			name: "invalid unvalidated tracker fails closed",
			cfg: Config{
				Tracker:         "jira",
				LinearPrefixes:  []string{"PROJ"},
				LinearWorkspace: "acme",
			},
			wantEnabled: false,
			wantKey:     "",
			wantURL:     "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.linearEnabled(); got != tc.wantEnabled {
				t.Errorf("linearEnabled() = %v, want %v", got, tc.wantEnabled)
			}
			key := tc.cfg.linearKey(jiraTask)
			if key != tc.wantKey {
				t.Errorf("linearKey() = %q, want %q", key, tc.wantKey)
			}
			if gotURL := tc.cfg.linearURL(key, jiraTask.Notes); gotURL != tc.wantURL {
				t.Errorf("linearURL(%q) = %q, want %q", key, gotURL, tc.wantURL)
			}
			if !tc.wantEnabled {
				// Even with an explicit key passed in, linearURL must never fabricate a link when disabled.
				if gotURL := tc.cfg.linearURL("PROJ-123", jiraTask.Notes); gotURL != "" {
					t.Errorf("disabled linearURL(PROJ-123) = %q, want empty", gotURL)
				}
			}
		})
	}
}

func TestLinearDisabledAcrossCallSites(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	b := Task{
		ID:        "app-42",
		Title:     "PROJ-123: Migrate billing service",
		Status:    StatusInProgress,
		Type:      "task",
		Notes:     "Linear: ENG-42\nLinear: https://linear.app/acme/issue/ENG-42\nPR: https://github.com/acme/app/pull/7",
		UpdatedAt: t0.Add(-time.Hour),
	}
	pr := PR{
		Number:         7,
		URL:            "https://github.com/acme/app/pull/7",
		State:          "OPEN",
		Title:          "Migrate billing service",
		ReviewDecision: "APPROVED",
	}
	st := TickerState{PRs: map[string]PR{b.ID: pr}}
	ag := Agent{Name: agentName(b.ID), Kind: "claude", Status: "idle"}

	configs := []struct {
		name string
		cfg  Config
	}{
		{
			name: "empty config",
			cfg:  Config{Repo: "/r"},
		},
		{
			name: "tracker none with workspace and prefixes",
			cfg: Config{
				Repo:            "/r",
				Tracker:         "none",
				LinearPrefixes:  []string{"PROJ", "ENG"},
				LinearWorkspace: "acme",
			},
		},
	}

	for _, tc := range configs {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg

			// 1. Ticker thread construction omits Linear key.
			th := threadForAt(cfg, st, b, map[string]Agent{ag.Name: ag}, t0)
			if th.Linear != "" {
				t.Fatalf("threadForAt Linear = %q, want empty", th.Linear)
			}
			if line := stateLine(th); strings.Contains(line, "PROJ-123") || strings.Contains(line, "ENG-42") {
				t.Errorf("stateLine leaked key: %q", line)
			}

			// 2. Worker briefs across all roles and shift handoffs omit Linear instructions.
			key := cfg.linearKey(b)
			roles := []EffectiveRole{
				{Name: roleImplementer, Brief: roleImplementer, Worktree: true},
				{Name: roleReviewer, Brief: roleReviewer, Worktree: false},
				{Name: roleInvestigator, Brief: roleInvestigator, Worktree: false},
				{Name: roleRollout, Brief: roleRollout, Worktree: false},
			}
			for _, role := range roles {
				got := briefForRole(defaultConfig(), b, role, "user/app-42", "/wt/app-42", "/r", key, "", "")
				if strings.Contains(got, "Linear") {
					t.Errorf("role %s brief contained Linear instruction when disabled:\n%s", role.Name, got)
				}
			}
			shiftText := buildShiftBrief(defaultConfig(), b, roles[0], ShiftHandoff{
				Task:    b.ID,
				Branch:  "user/app-42",
				Workdir: "/wt/app-42",
				Reason:  "context limit",
			}, "/tmp/handoff.md", key, "", "")
			if strings.Contains(shiftText, "Linear") {
				t.Errorf("shift brief contained Linear instruction when disabled:\n%s", shiftText)
			}

			// 3. Context omits Linear moves and per-thread Linear keys even if a Thread carries one.
			staleTh := th
			staleTh.Linear = "PROJ-123"
			txt, err := renderContextWith(cfg, []Thread{staleTh}, nil, nil, nil, st, nil, t0, ContextOptions{})
			if err != nil {
				t.Fatalf("renderContextWith text: %v", err)
			}
			if strings.Contains(txt, "## Linear") || strings.Contains(txt, "PROJ-123 →") || strings.Contains(txt, "PR #7 approved · PROJ-123") {
				t.Errorf("context text leaked Linear when disabled:\n%s", txt)
			}
			rawJSON, err := renderContextWith(cfg, []Thread{staleTh}, nil, nil, nil, st, nil, t0, ContextOptions{JSON: true})
			if err != nil {
				t.Fatalf("renderContextWith json: %v", err)
			}
			var doc struct {
				Linear  any `json:"linear"`
				Threads []struct {
					Task   string `json:"task"` // compat: phase B (#434)
					State  string `json:"state"`
					Linear string `json:"linear"`
				} `json:"threads"`
			}
			if err := json.Unmarshal([]byte(rawJSON), &doc); err != nil {
				t.Fatalf("unmarshal context json: %v", err)
			}
			if doc.Linear != nil {
				t.Errorf("context JSON included linear section when disabled: %s", rawJSON)
			}
			if len(doc.Threads) != 1 || doc.Threads[0].Linear != "" || strings.Contains(doc.Threads[0].State, "PROJ-123") {
				t.Errorf("context JSON thread leaked Linear: %+v", doc.Threads)
			}
			// Explicitly requesting --section linear still emits no moves.
			linearOnly, err := parseContextSections([]string{"linear"}, true)
			if err != nil {
				t.Fatal(err)
			}
			explicitJSON, err := renderContextWith(cfg, []Thread{staleTh}, nil, nil, nil, st, nil, t0, ContextOptions{Sections: linearOnly, JSON: true})
			if err != nil {
				t.Fatal(err)
			}
			var explicitDoc struct {
				Linear []string `json:"linear"`
			}
			if err := json.Unmarshal([]byte(explicitJSON), &explicitDoc); err != nil {
				t.Fatalf("unmarshal explicit linear json: %v", err)
			}
			if len(explicitDoc.Linear) != 0 {
				t.Errorf("explicit linear section produced moves when disabled: %v", explicitDoc.Linear)
			}

			// 4. Digest omits Linear key.
			d, _ := buildDigestFor(digestInputs{
				cfg:    cfg,
				open:   []Task{b},
				agents: map[string]Agent{ag.Name: ag},
				ticker: st,
			}, digestState{}, cfg, t0)
			if it := item(t, d, b.ID); it.Linear != "" {
				t.Errorf("digest item Linear = %q, want empty", it.Linear)
			}

			// 5. Board rows, detail lines, openLinear/openLinearWith, and openNative never fabricate linear.app links.
			rows := buildRows(cfg, boardData{Tasks: []Task{b}, Agents: []Agent{ag}, State: st}, sortPriority)
			var row boardRow
			for _, r := range rows {
				if r.task.ID == b.ID {
					row = r
					break
				}
			}
			if row.task.ID == "" {
				t.Fatalf("board row for %s missing", b.ID)
			}
			if row.linear != "" || len(row.moves) != 0 {
				t.Errorf("board row leaked linear=%q moves=%v", row.linear, row.moves)
			}
			detailText := strings.Join(texts(detailLines(row, &taskDetail{full: &b}, 100)), "\n")
			if strings.Contains(detailText, "\nLinear\n") || strings.Contains(detailText, "expected:") {
				t.Errorf("detail pane leaked Linear section:\n%s", detailText)
			}
			// A Jira-titled task with no Linear notes must never fabricate a linear.app URL anywhere in detail.
			jiraOnly := b
			jiraOnly.Notes = "PR: https://github.com/acme/app/pull/7"
			jiraRows := buildRows(cfg, boardData{Tasks: []Task{jiraOnly}, Agents: []Agent{ag}, State: st}, sortPriority)
			for _, r := range jiraRows {
				if r.task.ID == jiraOnly.ID {
					if dt := strings.Join(texts(detailLines(r, &taskDetail{full: &jiraOnly}, 100)), "\n"); strings.Contains(dt, "linear.app") || strings.Contains(dt, "\nLinear\n") {
						t.Errorf("detail pane fabricated Linear content for Jira task:\n%s", dt)
					}
				}
			}

			// Even if a boardRow manually carries a linear key, openLinearWith/openLinear/openNative must refuse/omit it.
			spoofRow := row
			spoofRow.linear = "ENG-42"
			opened := ""
			msg := openLinearWith(cfg, spoofRow, func(u string) string { opened = u; return "opened " + u })
			if opened != "" || msg != "Linear tracking is disabled" {
				t.Errorf("openLinearWith = (%q, opened=%q), want disabled and no URL", msg, opened)
			}
			if msg2 := openLinear(cfg, spoofRow); msg2 != "Linear tracking is disabled" {
				t.Errorf("openLinear = %q, want disabled", msg2)
			}

			var capturedLinks []string
			m := &board{
				cfg: cfg,
				env: boardEnv{
					isNative: func(string) bool { return true },
					viewNative: func(id, title string, links []string) error {
						capturedLinks = links
						return nil
					},
				},
			}
			if !m.openNative(spoofRow) || m.handoff == nil {
				t.Fatal("openNative did not set handoff")
			}
			if err := m.handoff(); err != nil {
				t.Fatal(err)
			}
			for _, u := range capturedLinks {
				if strings.Contains(u, "linear.app") {
					t.Errorf("openNative leaked Linear URL %q when disabled", u)
				}
			}
		})
	}
}

func TestLinearEnabledBackwardsCompatCallSites(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	b := Task{
		ID:        "app-99",
		Title:     "ENG-42: Tighten retry budget",
		Status:    StatusInProgress,
		Type:      "task",
		UpdatedAt: t0.Add(-time.Hour),
	}
	pr := PR{
		Number: 12,
		URL:    "https://github.com/acme/app/pull/12",
		State:  "OPEN",
		Title:  "Tighten retry budget",
	}
	st := TickerState{PRs: map[string]PR{b.ID: pr}}
	ag := Agent{Name: agentName(b.ID), Kind: "claude", Status: "idle"}

	configs := []struct {
		name    string
		cfg     Config
		wantURL string
	}{
		{
			name:    "unset tracker with linear_prefixes",
			cfg:     Config{Repo: "/r", LinearPrefixes: []string{"ENG"}},
			wantURL: "",
		},
		{
			name:    "unset tracker with linear_workspace",
			cfg:     Config{Repo: "/r", LinearWorkspace: "acme"},
			wantURL: "https://linear.app/acme/issue/ENG-42",
		},
		{
			name:    "explicit tracker linear with workspace",
			cfg:     Config{Repo: "/r", Tracker: "linear", LinearWorkspace: "acme"},
			wantURL: "https://linear.app/acme/issue/ENG-42",
		},
	}

	for _, tc := range configs {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			th := threadForAt(cfg, st, b, map[string]Agent{ag.Name: ag}, t0)
			if th.Linear != "ENG-42" {
				t.Fatalf("threadForAt Linear = %q, want ENG-42", th.Linear)
			}

			gotBrief := brief(defaultConfig(), b, "user/app-99", "/wt/app-99", cfg.linearKey(b), "")
			if !strings.Contains(gotBrief, "Linear issue: ENG-42") || !strings.Contains(gotBrief, "comment on the Linear issue too") {
				t.Errorf("enabled brief missing Linear guidance:\n%s", gotBrief)
			}

			ctxOut := renderContext(cfg, []Thread{th}, nil, nil, nil, st, nil, t0)
			if !strings.Contains(ctxOut, "## Linear") || !strings.Contains(ctxOut, "ENG-42 → In Review") {
				t.Errorf("enabled context missing Linear moves:\n%s", ctxOut)
			}

			d, _ := buildDigestFor(digestInputs{cfg: cfg, open: []Task{b}, agents: map[string]Agent{ag.Name: ag}, ticker: st}, digestState{}, cfg, t0)
			if it := item(t, d, b.ID); it.Linear != "ENG-42" {
				t.Errorf("enabled digest item Linear = %q, want ENG-42", it.Linear)
			}

			rows := buildRows(cfg, boardData{Tasks: []Task{b}, Agents: []Agent{ag}, State: st}, sortPriority)
			var row boardRow
			for _, r := range rows {
				if r.task.ID == b.ID {
					row = r
					break
				}
			}
			if row.linear != "ENG-42" {
				t.Fatalf("enabled board row linear = %q, want ENG-42", row.linear)
			}

			var opened string
			msg := openLinearWith(cfg, row, func(u string) string { opened = u; return "opened " + u })
			if tc.wantURL != "" {
				if opened != tc.wantURL {
					t.Errorf("openLinearWith opened %q (msg=%q), want %q", opened, msg, tc.wantURL)
				}
			} else if opened != "" || !strings.Contains(msg, "linear_workspace") {
				t.Errorf("openLinearWith without workspace = (%q, opened=%q), want workspace hint", msg, opened)
			}

			var capturedLinks []string
			m := &board{
				cfg: cfg,
				env: boardEnv{
					isNative: func(string) bool { return true },
					viewNative: func(id, title string, links []string) error {
						capturedLinks = links
						return nil
					},
				},
			}
			if !m.openNative(row) || m.handoff == nil {
				t.Fatal("openNative did not set handoff")
			}
			if err := m.handoff(); err != nil {
				t.Fatal(err)
			}
			hasLinearLink := false
			for _, u := range capturedLinks {
				if u == tc.wantURL && tc.wantURL != "" {
					hasLinearLink = true
				}
				if u == "" {
					t.Errorf("openNative appended empty link in %v", capturedLinks)
				}
			}
			if tc.wantURL != "" && !hasLinearLink {
				t.Errorf("openNative links = %v, want %q", capturedLinks, tc.wantURL)
			}
		})
	}
}
