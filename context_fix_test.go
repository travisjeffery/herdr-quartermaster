package main

import (
	"maps"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestContextStaleNeedsAgeAndNoPR(t *testing.T) {
	now := t0
	fresh := Task{ID: "b-fresh", Status: StatusInProgress, UpdatedAt: now.Add(-2 * time.Hour)}
	old := Task{ID: "b-old", Status: StatusInProgress, UpdatedAt: now.Add(-10 * 24 * time.Hour)}
	oldPR := Task{ID: "b-oldpr", Status: StatusInProgress, UpdatedAt: now.Add(-10 * 24 * time.Hour)}
	threads := []Thread{{Task: fresh}, {Task: old}, {Task: oldPR}}
	st := TickerState{PRs: map[string]PR{"b-oldpr": {Number: 9, State: "MERGED"}}}
	out := renderContext(Config{Repo: "/r"}, threads, nil, nil, nil, st, map[string]bool{}, now)
	if !strings.Contains(out, "- stale claims (1): b-old ") {
		t.Fatalf("only the old task without a PR is stale:\n%s", out)
	}
	if !strings.Contains(out, "- claimed, no agent (2): b-fresh, b-oldpr") {
		t.Fatalf("fresh and PR-carrying claims are not stale:\n%s", out)
	}
}

func TestLinearTitleCheckWaitsForTitle(t *testing.T) {
	th := Thread{Task: Task{ID: "b1", Status: StatusInProgress}, Linear: "ENG-1", PR: &PR{Number: 3, State: "OPEN"}}
	for _, m := range linearMoves([]Thread{th}) {
		if strings.Contains(m, "title lacks") {
			t.Fatalf("flagged a PR whose title is not fetched yet: %v", m)
		}
	}
}

func TestCoordinatorGuideAppendsConfiguredRules(t *testing.T) {
	base := coordinatorGuide(Config{Repo: "/r"})
	got := coordinatorGuide(Config{Repo: "/r", CoordinatorRules: []string{"Rule one.", "  ", "Rule two."}})
	if want := base + "- Rule one.\n- Rule two.\n"; got != want {
		t.Errorf("guide tail:\n%s", got[len(got)-200:])
	}
}

func TestContextShowsDial(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{Repo: "/r", Autonomy: AutonomyConfig{Level: 4, Max: 7}}
	if err := saveAutonomy(autonomyState{Leases: map[string]autonomyLease{"b-1": {Level: 8, Until: t0.Add(time.Hour)}}}); err != nil {
		t.Fatal(err)
	}
	out := renderContext(cfg, nil, nil, nil, nil, TickerState{}, nil, t0)
	for _, want := range []string{
		"## Autonomy",
		"level: 4 (global, from [autonomy] level), max 7",
		"lease: b-1 at 8 until",
		"(expires in 1h)",
		"reporting: one line per update listing the AUTO: steps since the last",
		"budget (rolling 1h): dispatches unlimited · steps unlimited · applies unlimited",
		"verifier: 15m/run (max 2 rounds)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("context missing %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "## Autonomy") > strings.Index(out, "## Inbox") {
		t.Error("the dial is not at the top")
	}
}

func TestReportingMode(t *testing.T) {
	for g, want := range map[int]string{0: "each AUTO: step", 3: "each AUTO: step", 4: "one line per update", 6: "one line per update", 7: "between digests", 9: "between digests"} {
		if got := reportingMode(g); !strings.Contains(got, want) {
			t.Errorf("level %d: %q", g, got)
		}
	}
}

func TestCoordinatorGuidePointsAtCheck(t *testing.T) {
	g := coordinatorGuide(Config{Repo: "/r"})
	for _, want := range []string{
		"quartermaster autonomy check <task> --action A [--target T]",
		"3 operator's machine/task state (`next`/`schedule:*` dispatch, resume, stale release, verified close)",
		"4 main (approved, green PR merge) & spend ≤ $500 (one charge, or per month for a recurring cost)",
		"5 internal messages, configured `[autonomy] dev` targets (when `prod` is set and doesn't match) passing `gate plan`, unselected dispatch (no `next`/`schedule:*`)",
		"6 other non-prod infra passing `gate plan`",
		"7 prod additive/in-place & spend > $500 (one charge, or per month for a recurring cost) or unestimated (`--action spend --amount <USD>[/month]`)",
		"AUTO: [coordinator L<n> C<c>]",
		"never lower than the worker's `CLASS:`",
		"taste or voice, other people",
		"it never widens a task or authorizes an action, at any level",
		"classifier denials (countdown to auto-deny) and standing permissions",
		"are class 9",
		"--action merge` passes; else tell the operator",
	} {
		if !strings.Contains(g, want) {
			t.Errorf("guide missing %q", want)
		}
	}
	for _, gone := range []string{
		"6 other non-prod infra and\n  dispatching a task the operator didn't select",
		"outside messages, money or approving a PR",
		"wait for TJ's go-ahead",
		"only on TJ's go-ahead",
		"autonomy grant|revoke",
		"never answer it for TJ",
	} {
		if strings.Contains(g, gone) {
			t.Errorf("guide still says %q", gone)
		}
	}
}

func TestCoordinatorGuideAppConventionsAndStatusBlock(t *testing.T) {
	g := coordinatorGuide(Config{Repo: "/r"})

	for _, verb := range []string{"MERGE", "DISPATCH", "CLOSE", "HOLD", "RESUME", "STATUS", "STOP", "ANSWER"} {
		if !strings.Contains(g, "| `"+verb+"` |") {
			t.Errorf("guide verb table missing %s", verb)
		}
	}
	for _, want := range []string{
		"Explicit target",
		"Bare verbs resolve narrowly",
		"Bare-verb echo at class ≥ 4",
		"`STATUS` with no target",
		"quartermaster context --compact",
		"[req:<id>] <VERB> <target> — <one-line why>",
		"[a-z0-9-]{1,64}",
		"answered: <task> option <n>",
		"block   := \"```qm-status\" NL field+ \"```\"",
		"field   := key \"=\" value NL",
		"value   := [^ \\t\\r\\n]+",
		"`done` · `blocked` · `needs_tj`",
	} {
		if !strings.Contains(g, want) {
			t.Errorf("guide missing %q", want)
		}
	}
	for _, key := range []string{"req", "state", "task", "task_status", "pr", "pr_state", "checks", "head", "class", "job"} {
		if !strings.Contains(g, "| `"+key+"` |") {
			t.Errorf("guide status-block table missing key %q", key)
		}
	}

	// Match the exact regex from docs/design/coordinator-api.md.
	re := regexp.MustCompile("(?s)```qm-status\n(.*?)```")
	matches := re.FindAllStringSubmatch(g, -1)
	if len(matches) != 1 {
		t.Fatalf("expected exactly 1 fenced qm-status example block, found %d", len(matches))
	}
	fields := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(matches[0][1], "\n"), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok || k == "" || v == "" {
			t.Fatalf("malformed status-block line %q", line)
		}
		if strings.ContainsAny(k+v, " \t\r\n") {
			t.Fatalf("status-block line %q violates single-token grammar", line)
		}
		fields[k] = v
	}
	want := map[string]string{
		"req":         "app-20261123-0017",
		"state":       "done",
		"task":        "b-123",
		"bead":        "b-123",
		"task_status": "in_progress",
		"bead_status": "in_progress",
		"class":       "2",
	}
	if !maps.Equal(fields, want) {
		t.Fatalf("parsed status block = %v, want %v", fields, want)
	}
	if !strings.Contains(g, "[req:"+want["req"]+"] Answered with option 2; "+want["bead"]) {
		t.Errorf("worked example first line does not echo [req:%s] and task %s", want["req"], want["bead"])
	}
}

func TestPromptSizeBudgetsAndProtocolGuards(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", "/state")
	directCfg := Config{Repo: "/r", BranchPrefix: "alice/", Operator: "alice", CoordinatorName: "quartermaster", CoordinatorAgent: "pi"}
	delegatedCfg := directCfg
	delegatedCfg.CoordinatorMode = coordinatorModeDelegated

	b := Task{ID: "task-42", Title: "Improve retry handling", Status: StatusInProgress}
	bRoll := Task{ID: "roll-42", Title: "Roll out retry handling", Status: StatusInProgress, Labels: []string{"role:rollout", "rollout-target:dev"}}

	directGuide := coordinatorGuide(directCfg)
	delegatedGuide := coordinatorGuide(delegatedCfg)
	l2Section := layer2Guide(delegatedCfg)
	desk := deskGuide(delegatedCfg)
	impGH := briefWithForge(b, "alice/task-42-retry", "/wt/task-42", "", "", true)
	impNoGH := briefWithForge(b, "alice/task-42-retry", "/wt/task-42", "", "", false)
	rev := briefForRole(b, builtinRolePreset(roleReviewer), "", "/state/roles/task-42", "/r", "", "", "")
	inv := briefForRole(b, builtinRolePreset(roleInvestigator), "", "/state/roles/task-42", "/r", "", "", "")
	roll := briefForRole(bRoll, builtinRolePreset(roleRollout), "", "/state/roles/roll-42", "/r", "", "", "")
	ar := briefForRole(b, builtinRolePreset(roleAutoresearch), "alice/task-42-opt", "/wt/task-42", "", "", "", "")

	noLinearDial := strings.ReplaceAll(dialBrief(b.ID), " When the task has an issue in Linear, comment there for a decision, an apply or a merge.", "")
	// Size budgets guard against re-bloating generated prompts.
	budgets := []struct {
		name     string
		text     string
		maxBytes int
	}{
		{"coordinatorGuide(direct)", directGuide, 12800},
		{"coordinatorGuide(delegated)", delegatedGuide, 11350},
		{"layer2Guide", l2Section, 2000},
		{"coordinatorAppGuide", coordinatorAppGuide, 3400},
		{"deskGuide", desk, 2900},
		{"brief(github=true) body", strings.TrimSuffix(impGH, noLinearDial), 3500},
		{"brief(github=false) body", strings.TrimSuffix(impNoGH, forgeAgnosticDialBrief(noLinearDial, b.ID)), 3200},
		{"reviewerBrief", rev, 5000},
		{"investigatorBrief", inv, 4200},
		{"rolloutBrief(target=dev)", roll, 5000},
		{"autoresearchBrief", ar, 4800},
		{"deskFirstPrompt", deskFirstPrompt, 160},
		{"layer2FirstPrompt", layer2FirstPrompt, 160},
		{"layer2Notice", layer2Notice, 280},
	}
	for _, tc := range budgets {
		t.Logf("%-28s %6d / %6d bytes (%d words)", tc.name, len(tc.text), tc.maxBytes, len(strings.Fields(tc.text)))
		if len(tc.text) > tc.maxBytes {
			t.Errorf("%s grew to %d bytes, exceeding budget %d", tc.name, len(tc.text), tc.maxBytes)
		}
	}

	// Legacy predecessor aliases and superseded historical prose stay out of all generated prompts.
	allPrompts := map[string]string{
		"coordinatorGuide(direct)":    directGuide,
		"coordinatorGuide(delegated)": delegatedGuide,
		"layer2Guide":                 l2Section,
		"coordinatorAppGuide":         coordinatorAppGuide,
		"deskGuide":                   desk,
		"brief(github=true)":          impGH,
		"brief(github=false)":         impNoGH,
		"reviewerBrief":               rev,
		"investigatorBrief":           inv,
		"rolloutBrief":                roll,
		"autoresearchBrief":           ar,
		"deskFirstPrompt":             deskFirstPrompt,
		"layer2FirstPrompt":           layer2FirstPrompt,
		"layer2Notice":                layer2Notice,
	}
	for name, text := range allPrompts {
		lower := strings.ToLower(text)
		for _, legacy := range []string{"flatcircle", "kelpie", "shepherd", "tasks.md"} {
			if strings.Contains(lower, legacy) {
				t.Errorf("%s contains legacy/superseded token %q", name, legacy)
			}
		}
		assertNoUncalibratedProseBoosters(t, name, text)
	}
	if strings.Contains(rev, "default 2") {
		t.Errorf("reviewerBrief still contains superseded '(default 2)' round-cap prose")
	}

	// Machine-parsed protocol tokens and hard safety/authority invariants must remain intact.
	protocolChecks := []struct {
		name   string
		text   string
		tokens []string
	}{
		{
			"coordinatorGuide(direct)",
			directGuide,
			[]string{
				"Autonomy dial (0–9)", "gate plan", "answer <task> <choice> --expect <hash>",
				"CRITICAL:", "RUN:", "AUTO:", "QUESTION:", "OPTIONS:", "CLASS:", "VERIFY:",
				"NEEDS_ME ANSWERED:", "read-only verifier", "quartermaster close", "## Acceptance",
				"SHA-256", "lock:bench-cpu", "calibrated effort levels",
				"diagnosis→fix", "read-only isolation", "security_paths", "automated review gate",
			},
		},
		{
			"coordinatorGuide(delegated)",
			delegatedGuide,
			[]string{
				"Autonomy dial (0–9)", "gate plan", "answer <task> <choice> --expect <hash>",
				"CRITICAL:", "RUN:", "AUTO:", "QUESTION:", "OPTIONS:", "CLASS:", "VERIFY:",
				"NEEDS_ME ANSWERED:", "[quartermaster.delegation]", "[quartermaster.dialog-answer]",
				"QUARTERMASTER_LAYER=exec", "Never write under the desk directory", "never `quartermaster inbox done` its item",
				"read-only verifier", "quartermaster close", "## Acceptance", "SHA-256", "calibrated effort levels",
				"diagnosis→fix", "read-only isolation", "security_paths", "automated review gate",
			},
		},
		{
			"deskGuide",
			desk,
			[]string{
				"quartermaster answer <task> <choice> --expect <hash>", "RUN:",
				"never answer one on your own", "never read or edit its files", "never run `quartermaster inbox done`",
				"automated, not the user, approves nothing",
			},
		},
		{
			"brief(github=true)",
			impGH,
			[]string{
				"quartermaster autonomy check task-42", "gate plan", "CRITICAL:", "RUN:", "RAN:",
				"AUTO:", "QUESTION:", "OPTIONS:", "CLASS:", "NEEDS_ME ANSWERED:",
				"read-only verifier", "quartermaster close task-42 --by worker", "## Acceptance",
				"[quartermaster autonomy: level N, set by <operator>]",
			},
		},
		{
			"reviewerBrief",
			rev,
			[]string{
				"Autonomy (0–9)", "CRITICAL:", "RUN:", "RAN:", "AUTO:", "QUESTION:", "OPTIONS:",
				"CLASS:", "NEEDS_ME ANSWERED:", "read-only verifier", "quartermaster close task-42 --by worker",
				"quartermaster review verdict", "quartermaster autonomy check task-42 --action approve",
			},
		},
		{
			"investigatorBrief",
			inv,
			[]string{
				"Autonomy (0–9)", "Make no mutations", "CRITICAL:", "RUN:", "RAN:", "AUTO:",
				"QUESTION:", "OPTIONS:", "CLASS:", "NEEDS_ME ANSWERED:", "read-only verifier",
				"quartermaster close task-42 --by worker",
			},
		},
		{
			"rolloutBrief",
			roll,
			[]string{
				"Autonomy (0–9)", "quartermaster gate plan", "QUARTERMASTER_EXPECT", "rolling-out",
				"CRITICAL:", "RUN:", "RAN:", "AUTO:", "QUESTION:", "OPTIONS:", "CLASS:",
				"NEEDS_ME ANSWERED:", "read-only verifier", "quartermaster close roll-42 --by worker",
			},
		},
		{
			"autoresearchBrief",
			ar,
			[]string{
				"Autonomy (0–9)", "QUARTERMASTER_AUTORESEARCH_MANIFEST", "lock:bench-cpu",
				"autoresearch:running", "/autoresearch finalize", "quartermaster autoresearch check-clean",
				"CRITICAL:", "RUN:", "RAN:", "AUTO:", "QUESTION:", "OPTIONS:", "CLASS:",
				"NEEDS_ME ANSWERED:", "quartermaster close task-42 --by worker",
				"[quartermaster autonomy: level N, set by <operator>]",
			},
		},
	}
	for _, tc := range protocolChecks {
		for _, tok := range tc.tokens {
			if !strings.Contains(tc.text, tok) {
				t.Errorf("%s missing required protocol/safety token %q", tc.name, tok)
			}
		}
	}
}

var (
	shoutedProseBoosterRE = regexp.MustCompile(`\b(IMPORTANT|MUST|ALWAYS|NEVER|ONLY|ZERO|STRICTLY|MANDATORY|ATTENTION|CAUTION|REMEMBER|DO NOT)\b`)
	softProseBoosterRE    = regexp.MustCompile(`(?i)\b(be extra careful|be very careful|double-check everything|think very carefully|take a deep breath|ultra[- ]careful|super careful)\b`)
)

// assertNoUncalibratedProseBoosters guards generated prompts against shouting or
// uncalibrated prose boosters while allowing machine-parsed protocol markers
// (CRITICAL:, RUN:, RAN:, AUTO:, QUESTION:, OPTIONS:, CLASS:, VERIFY:,
// NEEDS_ME ANSWERED:) and CLI/env constants.
func assertNoUncalibratedProseBoosters(t *testing.T, name, text string) {
	t.Helper()
	if m := shoutedProseBoosterRE.FindString(text); m != "" {
		t.Errorf("%s contains shouted prose booster %q; tune per-role effort instead of inflating prompt emphasis", name, m)
	}
	if m := softProseBoosterRE.FindString(text); m != "" {
		t.Errorf("%s contains uncalibrated prose booster %q; tune per-role effort instead of adding filler emphasis", name, m)
	}
}
