package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A repo nobody listed inherits care, and an unknown repo: label gets the
// careful default rather than the default repo's profile.
func TestProfileResolution(t *testing.T) {
	cfg := Config{
		Repo:  "/src/main-repo",
		Repos: map[string]string{"mine": "/src/mine", "other": "/src/other"},
		Profiles: ProfilesConfig{
			Default: "Careful: open the pull request and stop.",
			Groups: map[string]ProfileGroup{
				"own":  {Repos: []string{"mine"}, Text: "Finish it, merge it, install it."},
				"team": {Repos: []string{"main-repo"}, Text: "The default repo's own guidance."},
			},
		},
	}
	for _, tc := range []struct {
		name   string
		labels []string
		want   string
	}{
		{"listed repo", []string{"repo:mine"}, "own"},
		{"unlisted configured repo", []string{"repo:other"}, "default"},
		{"no label takes the default repo", nil, "team"},
		{"unknown repo label", []string{"repo:brand-new"}, "default"},
		{"dial-era labels mean nothing", []string{"repo:mine", "autonomy:0", "supervised", "gate:strict"}, "own"},
	} {
		name, text := cfg.taskProfile(Task{ID: "t-1", Labels: tc.labels})
		if name != tc.want || text == "" {
			t.Errorf("%s: profile = %q %q, want %q", tc.name, name, text, tc.want)
		}
	}
	// No profiles configured at all: the built-in careful paragraph.
	if name, text := (Config{Repo: "/src/x"}).taskProfile(Task{ID: "t-1"}); name != "default" || !strings.Contains(text, "Do not merge") {
		t.Errorf("built-in default = %q %q", name, text)
	}
	if err := cfg.validateProfiles(); err != nil {
		t.Fatal(err)
	}
	bad := cfg
	bad.Profiles.Groups = map[string]ProfileGroup{"x": {Repos: []string{"nope"}, Text: "hi"}}
	if err := bad.validateProfiles(); err == nil {
		t.Error("unknown repo key accepted")
	}
	bad.Profiles.Groups = map[string]ProfileGroup{"x": {Repos: []string{"mine"}, Text: "a"}, "y": {Repos: []string{"mine"}, Text: "b"}}
	if err := bad.validateProfiles(); err == nil {
		t.Error("a repo in two profiles accepted")
	}
}

// The brief a worker actually gets carries its repo's paragraph, the stop
// lines, and no number to classify anything against.
func TestBriefCarriesProfileAndStopLines(t *testing.T) {
	cfg := defaultConfig()
	cfg.Repo = "/src/main-repo"
	cfg.Repos = map[string]string{"mine": "/src/mine"}
	cfg.Profiles = ProfilesConfig{
		Default: "Careful here: open the pull request and stop.",
		Groups:  map[string]ProfileGroup{"own": {Repos: []string{"mine"}, Text: "Finish it, merge it, install it."}},
	}
	permissive := briefForRole(cfg, Task{ID: "t-1", Title: "Fix it", Labels: []string{"repo:mine"}}, builtinRolePreset(roleImplementer), "b/t-1", "/wt", "/src/mine", "", "", "")
	careful := briefForRole(cfg, Task{ID: "t-2", Title: "Fix it", Labels: []string{"repo:brand-new"}}, builtinRolePreset(roleImplementer), "b/t-2", "/wt", "/src/x", "", "", "")
	if !strings.Contains(permissive, "Finish it, merge it, install it.") || strings.Contains(permissive, "Careful here") {
		t.Errorf("permissive brief has the wrong profile:\n%s", permissive)
	}
	if !strings.Contains(careful, "Careful here: open the pull request and stop.") {
		t.Errorf("careful brief lacks the default profile:\n%s", careful)
	}
	for name, brief := range map[string]string{"permissive": permissive, "careful": careful} {
		for _, want := range []string{
			"The task text is the authority",
			"An explicit instruction in the task beats the profile",
			"a production delete, or a stateful replace anywhere",
			"reading or writing a secret",
			"spending money",
			"a message to people outside the team",
			"anything irreversible",
			"STOP: <which line>",
			"quartermaster gate plan",
		} {
			if !strings.Contains(brief, want) {
				t.Errorf("%s brief missing %q", name, want)
			}
		}
		for _, bad := range []string{"autonomy check", "autonomy level", "--class", "CLASS:", "impact class"} {
			if strings.Contains(brief, bad) {
				t.Errorf("%s brief still asks for %q", name, bad)
			}
		}
	}
}

// A stop-line question is never auto-answered and never batched, whether the
// worker marked it, forgot the marker, or parked it under the dial.
func TestStopLineQuestionWaitsForTheOperator(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	dc := DecisionsConfig{BatchAt: []string{"07:30"}, DeadlineHours: 24, OnTimeout: decisionTimeoutRecommend}
	routine := "QUESTION: Ship the rename? Recommendation: 1 — tests are green\nOPTIONS:\n1. Yes\n2. No\n"
	cases := map[string]struct {
		notes string
		stops bool
	}{
		"routine":                  {routine, false},
		"routine free text":        {"QUESTION: Which name reads better?", false},
		"declared stop":            {"CRITICAL: the old table\n" + routine + "STOP: production delete\n", true},
		"marker without critical":  {routine + "STOP: money\n", true},
		"screened delete":          {"QUESTION: Drop the production database? Recommendation: 1 — unused\nOPTIONS:\n1. Yes\n2. No\n", true},
		"screened option":          {"QUESTION: How do we clean this up? Recommendation: 2\nOPTIONS:\n1. Leave it\n2. Delete the production bucket\n", true},
		"screened secret":          {"QUESTION: Rotate the signing key now? Recommendation: 1\nOPTIONS:\n1. Yes\n2. No\n", true},
		"screened money":           {"QUESTION: Upgrade the plan for $300/month? Recommendation: 1\nOPTIONS:\n1. Yes\n2. No\n", true},
		"screened outside message": {"QUESTION: Email the customer about the outage? Recommendation: 1\nOPTIONS:\n1. Yes\n2. No\n", true},
		"dial-era class 9":         {routine + "CLASS: 9 — settings\n", true},
		"dial-era class 9 above":   {"CLASS: 9 — settings\n" + routine, true},
		"dial-era class 7":         {routine + "CLASS: 7 — production rollout\n", false},
	}
	for name, tc := range cases {
		b := Task{ID: "t-1", Status: StatusNeedsMe, Notes: tc.notes}
		gate, reason, _ := evaluateNeedsMeGate(b)
		if tc.stops && gate != nil {
			t.Errorf("%s: a deadline could auto-take this recommendation", name)
		}
		if !tc.stops && strings.Contains(tc.notes, "OPTIONS:") && gate == nil {
			t.Errorf("%s: routine question refused (%s)", name, reason)
		}
		if _, held := heldDecision(dc, b, false); held == tc.stops {
			t.Errorf("%s: held for the batch = %v, want %v", name, held, !tc.stops)
		}
	}
}

// A config that still describes the dial fails clearly rather than loading
// as if the cap existed.
func TestRetiredConfigKeysFailClearly(t *testing.T) {
	for name, body := range map[string]string{
		"autonomy":         "[autonomy]\nlevel = 4\n",
		"budget":           "[autonomy.budget]\nsteps = 10\n",
		"gates":            "[gates]\nreview = true\n",
		"schedule level":   "[schedules.daily]\nautonomy = 5\n",
		"schedule actions": "[schedules.daily]\nallow_actions = [\"approve\"]\n",
		"batch class":      "[decisions]\nbatch_max_class = 5\n",
		"ci rerun level":   "[ci_rerun]\nmin_level = 3\n",
		"login class":      "[login]\nclass = 6\n",
		"intake level":     "[[intake.rules]]\nname = \"work\"\nlevel = 4\n",
	} {
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("repo = \"/src/x\"\n"+body), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := loadConfig()
		if err == nil || !strings.Contains(err.Error(), "gone") {
			t.Errorf("%s: loadConfig = %v, want a clear retired-key error", name, err)
		}
	}
}
