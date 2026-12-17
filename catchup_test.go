package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func catchupFixtureDigest() Digest {
	notes := "QUESTION: Roll to all regions or one first? Recommendation: 2 — limit blast radius\nOPTIONS:\n1. All regions at once\n2. One region first\nCLASS: 7 — production rollout"
	decide := DigestItem{
		Section: SecNeedsYou,
		State:   ThreadState{Kind: ThreadWaiting, Waiting: WaitUser},
		Bead:    Bead{ID: "t-decide", Title: "Roll out retry policy", Status: StatusNeedsMe, Notes: notes, Priority: 1, UpdatedAt: t0.Add(-time.Hour)},
		PR:      &DigestPR{Number: 7, URL: pr + "7", State: "OPEN", Checks: "SUCCESS"},
	}
	run := DigestItem{
		Section: SecNeedsYou,
		State:   ThreadState{Kind: ThreadWaiting, Waiting: WaitCommand, Command: "kubectl rollout restart deploy/api"},
		Bead:    Bead{ID: "t-run", Title: "Restart api", Status: StatusNeedsMe, Notes: "RUN: kubectl rollout restart deploy/api", Priority: 2, UpdatedAt: t0.Add(-30 * time.Minute)},
	}
	parked := DigestItem{
		Section: SecNeedsYou,
		State:   ThreadState{Kind: ThreadWaiting, Waiting: WaitUser},
		Bead:    Bead{ID: "t-parked", Title: "Old question", Status: StatusNeedsMe, Notes: "QUESTION: Later?", Priority: 3, UpdatedAt: t0.Add(-72 * time.Hour)},
		Parked:  true,
	}
	working := DigestItem{
		Section: SecInProgress,
		State:   ThreadState{Kind: ThreadWorking, Agent: "working"},
		Bead:    Bead{ID: "t-work", Title: "Migrate parser callers", Status: StatusInProgress, Priority: 1, UpdatedAt: t0.Add(-10 * time.Minute)},
		Agent:   "working",
	}
	review := DigestItem{
		Section: SecWaiting,
		State:   ThreadState{Kind: ThreadDelivering, Gate: GateReview, Agent: "idle"},
		Bead:    Bead{ID: "t-review", Title: "Add export flag", Status: StatusInProgress, Priority: 2, UpdatedAt: t0.Add(-20 * time.Minute)},
		PR:      &DigestPR{Number: 9, URL: pr + "9", State: "OPEN", Checks: "SUCCESS", ReviewDecision: "REVIEW_REQUIRED"},
	}
	return Digest{
		At:    t0,
		Total: 5,
		Sections: map[Section][]DigestItem{
			SecNeedsYou:   {parked, run, decide},
			SecInProgress: {working},
			SecWaiting:    {review},
		},
		Changes: []string{"t-work: PR #8 checks went green"},
		Auto:    []autoStep{{Bead: "t-work", Note: "AUTO: [worker L6 C2] pushed branch — tests pass"}},
	}
}

func TestBuildCatchup(t *testing.T) {
	c := buildCatchup(catchupFixtureDigest(), t0.Add(-2*time.Hour))

	if len(c.Actions) != 2 {
		t.Fatalf("actions = %+v, want 2 active actions (parked excluded)", c.Actions)
	}
	// Structured decisions sort ahead of RUN commands.
	first := c.Actions[0]
	if first.Task != "t-decide" || first.Kind != "decide" {
		t.Errorf("first action = %+v, want t-decide decide", first)
	}
	if !strings.Contains(first.Question, "Roll to all regions") {
		t.Errorf("question = %q, want the question text", first.Question)
	}
	if len(first.Options) != 2 || first.Options[1] != "One region first" {
		t.Errorf("options = %v, want both labels", first.Options)
	}
	if first.Recommendation != 2 || first.RecommendationLabel != "One region first" {
		t.Errorf("recommendation = %d %q, want 2 One region first", first.Recommendation, first.RecommendationLabel)
	}
	if first.Class != 7 {
		t.Errorf("class = %d, want 7", first.Class)
	}
	if !strings.Contains(first.Evidence, "#7") {
		t.Errorf("evidence = %q, want the PR pointer", first.Evidence)
	}
	if first.Answer == "" {
		t.Error("structured action has no answer hint")
	}
	second := c.Actions[1]
	if second.Kind != "run" || !strings.Contains(second.Command, "kubectl rollout restart") {
		t.Errorf("second action = %+v, want the RUN command", second)
	}
	if c.ParkedCount != 1 {
		t.Errorf("parked count = %d, want 1", c.ParkedCount)
	}
	if len(c.Decided) != 1 || !strings.Contains(c.Decided[0], "pushed branch") {
		t.Errorf("decided = %v, want the AUTO step listed once", c.Decided)
	}
	for _, ch := range c.Changes {
		if strings.Contains(ch, "pushed branch") {
			t.Errorf("change %q duplicates a decided step", ch)
		}
	}
	if len(c.Running) != 2 {
		t.Fatalf("running = %+v, want 2 lines", c.Running)
	}
	byTask := map[string]CatchupLine{}
	for _, l := range c.Running {
		byTask[l.Task] = l
	}
	if got := byTask["t-work"]; got.Next != "worker" || got.State != "working" {
		t.Errorf("t-work line = %+v, want working/next worker", got)
	}
	if got := byTask["t-review"]; got.Next != "reviewer" {
		t.Errorf("t-review line = %+v, want next reviewer", got)
	}
	if !strings.Contains(c.Headline, "2 need you") {
		t.Errorf("headline = %q, want the need-you count first", c.Headline)
	}
}

func TestRenderCatchupDecidableAndJSON(t *testing.T) {
	c := buildCatchup(catchupFixtureDigest(), t0.Add(-2*time.Hour))
	out := renderCatchup(c)
	for _, want := range []string{
		"Needs you (2)",
		"t-decide",
		"pick: 2",
		"One region first",
		"Changed since",
		"Decided without you (1)",
		"Running (2)",
		"next: worker",
		"1 parked",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q:\n%s", want, out)
		}
	}
	raw, err := catchupJSON(c)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Catchup
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Actions) != 2 || decoded.Actions[0].Task != "t-decide" {
		t.Errorf("json actions = %+v, want t-decide first", decoded.Actions)
	}
}

func TestCatchupBoardLine(t *testing.T) {
	notes := "QUESTION: Roll to all regions or one first? Recommendation: 2 — limit blast radius\nOPTIONS:\n1. All regions at once\n2. One region first\nCLASS: 7 — production rollout"
	rows := []boardRow{
		{header: "needs you"},
		{group: GroupNeedsYou, bead: Bead{ID: "t-decide", Title: "Roll out", Status: StatusNeedsMe, Notes: notes, Priority: 1}},
		{group: GroupWorking, bead: Bead{ID: "t-work", Title: "Migrate", Status: StatusInProgress}},
		{group: GroupReview, bead: Bead{ID: "t-review", Title: "Flag", Status: StatusInProgress}},
	}
	line := catchupBoardLine(rows, SnoozeState{}, t0)
	for _, want := range []string{"catch-up: 1 need you", "t-decide", "pick 2", "2 running", "1 worker", "1 reviewer"} {
		if !strings.Contains(line, want) {
			t.Errorf("board line %q missing %q", line, want)
		}
	}
	if got := catchupBoardLine(nil, SnoozeState{}, t0); got != "" {
		t.Errorf("empty board line = %q, want empty", got)
	}
}

func TestBuildCatchupFirstRunEstablishesBaseline(t *testing.T) {
	c := buildCatchup(catchupFixtureDigest(), time.Time{})
	if len(c.Changes) != 0 || len(c.Decided) != 0 {
		t.Errorf("first run changes=%v decided=%v, want both empty (baseline, not history dump)", c.Changes, c.Decided)
	}
	if len(c.Actions) != 2 {
		t.Errorf("first run actions = %d, want 2 (current calls still show)", len(c.Actions))
	}
	// An unstructured wait with no note still renders a non-blank ask.
	d := catchupFixtureDigest()
	blank := DigestItem{
		Section: SecNeedsYou,
		State:   ThreadState{Kind: ThreadWaiting, Waiting: WaitUser},
		Bead:    Bead{ID: "t-blank", Title: "Plan step", Status: StatusNeedsMe},
	}
	d.Sections[SecNeedsYou] = append(d.Sections[SecNeedsYou], blank)
	c = buildCatchup(d, t0.Add(-time.Hour))
	found := false
	for _, a := range c.Actions {
		if a.Task == "t-blank" {
			found = true
			if strings.TrimSpace(a.Question) == "" {
				t.Error("unstructured wait rendered a blank ask")
			}
		}
	}
	if !found {
		t.Error("unstructured wait missing from actions")
	}
}

func TestCatchupFromThreads(t *testing.T) {
	notes := "QUESTION: Roll to all regions or one first? Recommendation: 2 — limit blast radius\nOPTIONS:\n1. All regions at once\n2. One region first\nCLASS: 7 — production rollout"
	taskWait := Bead{ID: "t-decide", Title: "Roll out", Status: StatusNeedsMe, Notes: notes, Priority: 1, UpdatedAt: t0.Add(-time.Hour)}
	waiting := Thread{Bead: taskWait}.derive()
	working := Thread{Bead: Bead{ID: "t-work", Title: "Migrate", Status: StatusInProgress}, Agent: &Agent{Name: "t-work", Status: "working"}}.derive()
	c := catchupFromThreads(Config{}, []Thread{waiting, working}, SnoozeState{}, t0)
	if len(c.Actions) != 1 || c.Actions[0].Task != "t-decide" || c.Actions[0].Recommendation != 2 {
		t.Fatalf("actions = %+v, want t-decide with pick 2", c.Actions)
	}
	if len(c.Running) != 1 || c.Running[0].Next != "worker" {
		t.Fatalf("running = %+v, want one worker-owned line", c.Running)
	}
}

func TestCatchupWebSectionAndRefresh(t *testing.T) {
	c := buildCatchup(catchupFixtureDigest(), t0.Add(-2*time.Hour))
	snap := inboxSnapshot{Catchup: &c}
	var out strings.Builder
	if err := tapInboxBodyTmpl.ExecuteTemplate(&out, "body_catchup", snap); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="catchup"`, `id="catchup-headline"`, "2 need you", "pick: 2", "t-decide", "worker · 1", "Decided without you (1)", "Changes (1)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("web catch-up section missing %q:\n%s", want, out.String())
		}
	}
	js := string(tapInboxInlineJS())
	for _, want := range []string{"renderCatchupSection", "body.catchup", "catchup-actions", "qmBacklogDecision", "catchup-clear"} {
		if !strings.Contains(js, want) {
			t.Errorf("inline desk JS missing %q", want)
		}
	}
}

func TestRenderCatchupQuiet(t *testing.T) {
	c := buildCatchup(Digest{At: t0, Sections: map[Section][]DigestItem{}}, time.Time{})
	out := renderCatchup(c)
	if !strings.Contains(out, "Nothing needs you") {
		t.Errorf("quiet render = %q, want an explicit nothing-waits line", out)
	}
}
