package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// selfMergePR is the operator's own green PR in an exempt repository on a base
// where GitHub requires no approving review, with no approval of any kind.
func selfMergePR() PR {
	p := greenPR()
	p.URL = "https://github.com/acme/app/pull/55"
	p.ReviewDecision = ""
	p.Reviews, p.Gate.Reviews = nil, nil
	p.Policy = &MergePolicy{Allowed: true, SelfMerge: true}
	return p
}

func TestSelfMergeReadiness(t *testing.T) {
	approvalBlocker := "missing or stale current-head approval"
	for _, tc := range []struct {
		name    string
		edit    func(*PR)
		ready   bool
		blocker string // a blocker that must be reported when not ready
	}{
		{"exempt, no review required, owned, green", func(*PR) {}, true, ""},
		{"repo not listed", func(p *PR) { p.Policy.SelfMerge = false }, false, approvalBlocker},
		{"no policy", func(p *PR) { p.Policy = nil }, false, approvalBlocker},
		{"review required", func(p *PR) { p.ReviewDecision = "REVIEW_REQUIRED" }, false, ""},
		{"changes requested decision", func(p *PR) { p.ReviewDecision = "CHANGES_REQUESTED" }, false, ""},
		{"changes requested review", func(p *PR) {
			r := approvalOf(sha, time.Now().Add(-time.Minute))
			r.State = "CHANGES_REQUESTED"
			p.Gate.Reviews = []Review{r}
		}, false, "changes requested by reviewer"},
		{"open thread", func(p *PR) { p.Gate.OpenThreads = 1 }, false, "1 open thread"},
		{"incomplete threads", func(p *PR) { p.Gate.MoreThreads = true }, false, "over 100 threads"},
		{"incomplete reviews", func(p *PR) { p.Gate.MoreReviews = true }, false, "incomplete review history"},
		{"review problem", func(p *PR) { p.Gate.ReviewProblem = "reviewer unavailable" }, false, "reviewer unavailable"},
		{"not owned", func(p *PR) { p.Gate.Author = "someone" }, false, approvalBlocker},
		{"unknown viewer", func(p *PR) { p.Gate.Viewer = "" }, false, approvalBlocker},
		{"task not allowed", func(p *PR) { p.Policy.Allowed = false }, false, "task merge authorization unavailable"},
		{"stale details", func(p *PR) { p.DetailsFresh = false }, false, "current PR details unavailable"},
		{"gate for another head", func(p *PR) { p.Gate.Head = "old" }, false, "review evidence is not for the current head"},
		{"pending checks", func(p *PR) {
			p.Checks = append(p.Checks, Check{Name: "e2e", Status: "IN_PROGRESS"})
		}, false, ""},
		{"failing required check", func(p *PR) { p.MergeState = "BLOCKED" }, false, ""},
		{"conflicts", func(p *PR) { p.MergeState = "DIRTY" }, false, ""},
		{"draft", func(p *PR) { p.IsDraft = true }, false, ""},
		{"failing non-required check", func(p *PR) {
			p.MergeState = "UNSTABLE"
			p.Checks = append(p.Checks, Check{Name: "lint", Status: "COMPLETED", Conclusion: "FAILURE"})
		}, false, "self_merge_repos needs passing checks"},
		{"no checks at all", func(p *PR) { p.Checks = nil }, false, "self_merge_repos needs passing checks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := selfMergePR()
			tc.edit(&p)
			c := summarizeChecks(p.Checks)
			if got := readyToMerge(&p, c); got != tc.ready {
				t.Fatalf("readyToMerge = %v, want %v (blockers %v)", got, tc.ready, mergeBlockers(&p))
			}
			if tc.blocker != "" && !strings.Contains(strings.Join(mergeBlockers(&p), "; "), tc.blocker) {
				t.Fatalf("blockers %v lack %q", mergeBlockers(&p), tc.blocker)
			}
		})
	}
}

func TestSelfMergeApprovalLabel(t *testing.T) {
	p := selfMergePR()
	if got := approval(&p); got != "approval not required (self_merge_repos)" {
		t.Fatalf("approval = %q", got)
	}
	p.Checks = nil
	if got := approval(&p); got != "approval required by policy" {
		t.Fatalf("check-less approval = %q", got)
	}
	p = selfMergePR()
	p.Policy.SelfMerge = false
	if got := approval(&p); got != "approval required by policy" {
		t.Fatalf("unlisted approval = %q", got)
	}
}

func TestSelfMergeRepoMatching(t *testing.T) {
	cfg := Config{Merge: MergeConfig{SelfMergeRepos: []string{"Acme/App"}}}
	for url, want := range map[string]bool{
		"https://github.com/acme/app/pull/55":                      true,
		"https://github.com/ACME/APP/pull/1":                       true,
		"https://github.com/acme/app2/pull/55":                     false,
		"https://github.com/other/app/pull/55":                     false,
		"https://github.com/acme/app/pull/55/files":                false,
		"https://evil.example/?https://github.com/acme/app/pull/1": false,
		"": false,
	} {
		if got := cfg.selfMergeRepo(url); got != want {
			t.Errorf("selfMergeRepo(%q) = %v, want %v", url, got, want)
		}
	}
	if (Config{}).selfMergeRepo("https://github.com/acme/app/pull/55") {
		t.Fatal("empty config exempted a repo")
	}
	b := bead(StatusInProgress)
	p := *readyPR()
	p.URL = "https://github.com/acme/app/pull/7"
	if !mergeTaskPolicy(cfg, b, p, true).SelfMerge || !mergeTaskPolicy(cfg, b, p, false).SelfMerge {
		t.Fatal("listed repo not marked SelfMerge")
	}
	p.URL = "https://github.com/acme/other/pull/7"
	if mergeTaskPolicy(cfg, b, p, true).SelfMerge {
		t.Fatal("unlisted repo marked SelfMerge")
	}
}

func TestSelfMergeConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		toml string
		ok   bool
	}{
		{"", true},
		{"[merge]\nself_merge_repos = []\n", true},
		{"[merge]\nself_merge_repos = [\"travisjeffery/herdr-quartermaster\", \"o/r.go\"]\n", true},
		{"[merge]\nself_merge_repos = [\"herdr-quartermaster\"]\n", false},
		{"[merge]\nself_merge_repos = [\"\"]\n", false},
		{"[merge]\nself_merge_repos = [\"a/b/c\"]\n", false},
		{"[merge]\nself_merge_repos = [\"https://github.com/a/b\"]\n", false},
		{"[merge]\nself_merge_repos = [\" a/b\"]\n", false},
	} {
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("repo = \""+dir+"\"\n"+tc.toml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := loadConfig()
		if tc.ok && err != nil {
			t.Errorf("%q: %v", tc.toml, err)
		}
		if !tc.ok && (err == nil || !strings.Contains(err.Error(), "self_merge_repos")) {
			t.Errorf("%q: err = %v, want self_merge_repos error", tc.toml, err)
		}
	}
}

func TestMergeRunnerSelfMerge(t *testing.T) {
	for _, tc := range []struct {
		name string
		self bool
		edit func(*PR)
		pass bool
	}{
		{"exempt", true, func(*PR) {}, true},
		{"not listed", false, func(*PR) {}, false},
		{"review required", true, func(p *PR) { p.ReviewDecision = "REVIEW_REQUIRED" }, false},
		{"someone else's PR", true, func(p *PR) { p.Gate.Author = "other" }, false},
		{"open thread", true, func(p *PR) { p.Gate.OpenThreads = 1 }, false},
		{"pending checks", true, func(p *PR) { p.Checks = append(p.Checks, Check{Name: "e2e", Status: "QUEUED"}) }, false},
		{"failing non-required check", true, func(p *PR) {
			p.MergeState = "UNSTABLE"
			p.Checks = append(p.Checks, Check{Name: "lint", Status: "COMPLETED", Conclusion: "FAILURE"})
		}, false},
		{"no checks", true, func(p *PR) { p.Checks = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := selfMergePR()
			tc.edit(&p)
			g := &fakeGH{pr: p}
			m := mergeRunner{gh: g.run, policy: func(PR) MergePolicy {
				return MergePolicy{Allowed: true, SelfMerge: tc.self}
			}}
			err := m.pre(context.Background(), mergeStep("github.pr.merge"))
			if (err == nil) != tc.pass {
				t.Fatalf("pre = %v, want pass %v", err, tc.pass)
			}
			// Native --auto stays refused where no approving review is required.
			if tc.pass {
				a := mergeRunner{auto: true, gh: g.run, policy: m.policy}
				if err := a.pre(context.Background(), mergeStep("github.pr.automerge")); err == nil {
					t.Fatal("auto-merge armed on a base requiring no review")
				}
			}
		})
	}
}

func TestExecutorSelfMergeRepos(t *testing.T) {
	for _, tc := range []struct {
		name  string
		repos []string
		pass  bool
	}{
		{"listed", []string{"acme/app"}, true},
		{"unlisted", []string{"acme/other"}, false},
		{"empty", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExecFixture(t)
			f.x.cfg.Merge.SelfMergeRepos = tc.repos
			p := selfMergePR()
			p.Policy = nil
			g := &fakeGH{pr: p}
			f.bead.Notes = "PR: https://github.com/acme/app/pull/55"
			f.x.runners["github.pr.merge"] = mergeRunner{gh: g.run}
			f.check(mergePlan("b-1"))
			kind := f.runPlan()
			if (kind == planDone) != tc.pass || (len(g.calls) == 1) != tc.pass {
				t.Fatalf("kind %s, mutations %v", kind, g.calls)
			}
		})
	}
}

func TestWorkflowPRReadySelfMerge(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name  string
		repos []string
		edit  func(*PR, *MergeGate)
		ready bool
	}{
		{"listed", []string{"acme/app"}, func(*PR, *MergeGate) {}, true},
		{"unlisted", nil, func(*PR, *MergeGate) {}, false},
		{"not owned", []string{"acme/app"}, func(_ *PR, g *MergeGate) { g.Author = "other" }, false},
		{"review required", []string{"acme/app"}, func(p *PR, _ *MergeGate) { p.ReviewDecision = "REVIEW_REQUIRED" }, false},
		{"open thread", []string{"acme/app"}, func(_ *PR, g *MergeGate) { g.OpenThreads = 1 }, false},
		{"no checks", []string{"acme/app"}, func(p *PR, _ *MergeGate) { p.Checks = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, gate := readyPRFixture(now)
			pr.ReviewDecision, gate.Reviews = "", nil
			tc.edit(&pr, &gate)
			env := workflowEnv{
				cfg:    Config{Merge: MergeConfig{SelfMergeRepos: tc.repos}},
				viewPR: func(context.Context, string) (PR, error) { return pr, nil },
				viewPRGate: func(context.Context, PR, time.Time) (MergeGate, bool, error) {
					return gate, true, nil
				},
			}
			step := WorkflowStep{Name: "w", WaitKind: wfWaitPRReady, PRURL: pr.URL}
			done, failed, why, _, _ := evaluateWaitStep(context.Background(), env, step, wfStepState{}, now)
			if done != tc.ready || failed != "" {
				t.Fatalf("done=%v failed=%q why=%q, want ready %v", done, failed, why, tc.ready)
			}
		})
	}
}
