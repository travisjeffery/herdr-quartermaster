package main

import (
	"strings"
	"testing"
	"time"
)

func TestGoalSearchParsedPromptPrivacy(t *testing.T) {
	// No top rule: the parser's bounded look-back includes a previous turn
	// and the command. Both also reach the fallback Activity summary.
	parsed, ok := parsePrompt(`User: transcript-canary
$ echo command-canary
Do you want to proceed?

❯ 1. Continue with sample
  2. Skip sample
Esc to cancel`)
	if !ok {
		t.Fatal("fixture was not recognized as a prompt")
	}
	bead := Bead{ID: "sample-review", Title: "Check sample layout", Status: StatusBlocked}
	s := &tapServer{secret: []byte(strings.Repeat("x", 32))}
	prompt, ok := s.buildPromptItem(Thread{Bead: bead}, parsed, time.Unix(1700000000, 0))
	if !ok || len(prompt.Options) != 2 {
		t.Fatal("fixture prompt did not produce choices")
	}
	for _, tc := range []struct {
		name    string
		notices []DeskEventItem
	}{
		{name: "summary"},
		{name: "notice", notices: []DeskEventItem{{File: "sample-notice", DeskEvent: DeskEvent{
			Kind: DeskDecisionNeeded, Bead: bead.ID, Question: promptQuestionText(parsed), ExpectHash: parsed.Hash,
			Clears: &InboxCondition{Kind: "prompt", Bead: bead.ID, Key: parsed.Hash},
		}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &cachedInboxBase{snap: inboxSnapshot{Prompts: []inboxPrompt{prompt}}, activity: goalSources{beads: []Bead{bead}}}
			b.activity.once.Do(func() {
				b.activity.history = map[string][]goalMark{}
				goalDecisionMarks(map[string]Bead{bead.ID: bead}, b.snap, tc.notices, nil, b.activity.history)
			})
			marks := b.activity.history[bead.ID]
			if len(marks) != 1 {
				t.Fatal("expected one decision marker")
			}
			if len(tc.notices) > 0 && marks[0].ID != tc.notices[0].File {
				t.Fatal("expected the persisted notice, not the prompt summary")
			}
			for _, term := range []string{"transcript-canary", "command-canary"} {
				if !strings.Contains(marks[0].Context, term) {
					t.Fatal("fixture did not exercise pane-derived marker context")
				}
				if p := b.findPage(findRequest(term)); p.Total != 0 || p.Hidden != 0 {
					t.Errorf("matched pane text %q", term)
				}
			}
			for _, term := range []string{"Decision", "Continue with sample", bead.ID} {
				body := searchHTML(t, b, findRequest(term))
				if strings.Contains(body, "transcript-canary") || strings.Contains(body, "command-canary") {
					t.Errorf("pane text leaked via %q", term)
				}
				if term != "Decision" && !strings.Contains(body, prompt.Options[0].Path) {
					t.Error("missing original prompt choice")
				}
			}
			if !strings.Contains(strings.Join(b.snap.Prompts[0].Lines, " "), "command-canary") {
				t.Fatal("search changed the original Attention card")
			}
		})
	}
}

func sampleSearchPlan(owner, digest, why string) inboxPlan {
	return inboxPlan{Bead: owner, Digest: digest, ShortDigest: short(digest), Why: why, ApprovePath: "/desk/plan/" + digest}
}

func TestGoalSearchPlanDestinations(t *testing.T) {
	first := sampleSearchPlan("sample-print", strings.Repeat("a", 64), "Inspect margins")
	second := sampleSearchPlan(first.Bead, strings.Repeat("b", 64), "Check pagination")
	// Same display prefix, different digest. Neither a lookup by the prefix
	// nor a match on the marker label can pick just one of these cards.
	twin := sampleSearchPlan(first.Bead, first.ShortDigest+strings.Repeat("c", 52), "Check contrast")
	other := sampleSearchPlan("sample-cover", strings.Repeat("d", 64), "Check illustration")
	plans := []inboxPlan{first, second, twin, other}
	b := &cachedInboxBase{snap: inboxSnapshot{Plans: plans}, activity: goalSources{beads: []Bead{
		{ID: first.Bead, Status: StatusOpen}, {ID: other.Bead, Status: StatusOpen},
	}}}
	b.activity.once.Do(func() {
		b.activity.history = map[string][]goalMark{}
		goalPlanMarks(map[string]Bead{first.Bead: b.activity.beads[0], other.Bead: b.activity.beads[1]}, plans, b.activity.history)
	})
	for _, tc := range []struct {
		query string
		want  []inboxPlan
	}{
		{"Plan decision", plans}, {"Checked plan", plans},
		{second.ShortDigest, []inboxPlan{second}}, {"Pending checked plan " + second.ShortDigest, []inboxPlan{second}},
		{first.ShortDigest, []inboxPlan{first, twin}}, {"contrast", []inboxPlan{twin}},
		{second.Digest, nil},
	} {
		r := findRequest(tc.query)
		r.Find.Attention = true
		body := searchHTML(t, b, r)
		if got := strings.Count(body, `href="/desk/plan/`); got != len(tc.want) {
			t.Errorf("%q: got %d paths, want %d", tc.query, got, len(tc.want))
		}
		for _, p := range tc.want {
			if strings.Count(body, `href="`+p.ApprovePath+`"`) != 1 {
				t.Errorf("%q: expected original confirmation path exactly once", tc.query)
			}
		}
		for _, hit := range b.findPage(r).Results {
			for _, card := range hit.Cards {
				if card.Kind != "plan" || plans[card.Index].Bead != hit.ID {
					t.Errorf("%q: plan moved to another task", tc.query)
				}
			}
		}
	}
}
