package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// The notes below are shaped like the store's: markers, hashes, dial tags,
// and long prose. What a person should get back is a sentence per step, with
// the evidence one step down and the bookkeeping folded away.
func TestPlainHistoryReadsAsSentences(t *testing.T) {
	notes := strings.Join([]string{
		"AUTO: [coordinator L5 C2] claimed the task and cut a worktree at /data/worktrees/widgets/fix-1",
		"AUTO: [worker L5 C2] pushed tj/fix-1 at b7ff7616e429",
		"AUTO: [worker L5 C5] opened the change and asked for review",
		"PR: https://github.com/example/widgets/pull/483",
		"REVIEW REQUEST: round 1 head=b7ff7616e429 reviewer=widgets-0m1mg role=security-review pr=https://github.com/example/widgets/pull/483",
		"REVIEW VERDICT: cannot merge round=1 head=b7ff7616e429 — Cannot merge: the stored revision is not guarded, and ordinary question prose can enable the gate.",
		"1. [blocker] commitLocked doesn't check the revision. Evidence: store.go:112.",
		"2. [should-fix] the gate reads prose. Evidence: gate.go:44.",
		"QUESTION: Delete the production table now, or keep it a week?",
		"OPTIONS:",
		"1. Delete it now",
		"2. Keep it a week, then delete",
		"Recommendation: 2",
		"NEEDS_ME ANSWERED: 2 Keep it a week, then delete to QUESTION: Delete the production table now, or keep it a week? [abc123def456] by human via desk",
		"MILESTONE: checks are green on the exact head",
		"VERIFY: pass round 1/2 ✓ the revision is guarded (go test ./... ok 12.3s); ✓ prose can't open the gate; ✓ the desk shows the same state",
		"MERGED: #483 (auto-merge)",
		"DONE: The revision is guarded and the gate only reads markers. Follow-up is filed separately.",
	}, "\n")
	got := foldRoutine(plainHistoryText(notes))
	var texts []string
	for _, e := range got {
		texts = append(texts, e.Text)
	}
	want := []string{
		"2 routine steps",
		"Opened the change and asked for review",
		"Pull request #483 in widgets",
		"Requested review round 1 of #483 (security review)",
		"Review round 1: cannot merge — the stored revision is not guarded, and ordinary question prose can enable the gate.",
		"Asked: Delete the production table now, or keep it a week?",
		"Answered: option 2, Keep it a week, then delete",
		"Checks are green on the exact head",
		"Verification passed — 3 criteria checked",
		"Merged: #483 (auto-merge)",
		"Done: The revision is guarded and the gate only reads markers.",
	}
	if strings.Join(texts, "\n") != strings.Join(want, "\n") {
		t.Errorf("history:\n%s\nwant:\n%s", strings.Join(texts, "\n"), strings.Join(want, "\n"))
	}
	byText := map[string]plainNote{}
	for _, e := range got {
		byText[e.Text] = e
	}
	if d := byText["2 routine steps"].Detail; !strings.Contains(d, "cut a worktree") {
		t.Errorf("folded steps lost their text: %q", d)
	}
	if d := byText[want[4]].Detail; !strings.Contains(d, "commitLocked") {
		t.Errorf("verdict findings should hang under the verdict: %q", d)
	}
	if d := byText[want[5]].Detail; !strings.Contains(d, "1. Delete it now") || !strings.Contains(d, "Recommendation: 2") {
		t.Errorf("question options: %q", d)
	}
	if d := byText[want[8]].Detail; !strings.Contains(d, "go test") {
		t.Errorf("verification evidence: %q", d)
	}
	if l := byText[want[2]].Link; l != "https://github.com/example/widgets/pull/483" {
		t.Errorf("pull request link = %q", l)
	}
	for _, e := range got {
		for _, noise := range []string{"b7ff7616e429", "abc123def456", "QUESTION:", "NEEDS_ME", "L5 C", "/data/worktrees", "head=", "via desk"} {
			if strings.Contains(e.Text, noise) {
				t.Errorf("headline %q still carries %q", e.Text, noise)
			}
		}
	}
}

// Only an unanswered question needs the operator. A task with three settled
// decisions shouldn't claim three times over that it's waiting.
func TestPlainHistoryOnlyOpenQuestionsNeedYou(t *testing.T) {
	notes := strings.Join([]string{
		"STOP: production delete",
		"QUESTION: Delete the production table now?",
		"OPTIONS:",
		"1. Yes",
		"2. No",
		"NEEDS_ME ANSWERED: 2 No to QUESTION: Delete the production table now? [abc123def456] by human via desk",
		"STOP: publish to the public registry",
		"QUESTION: Ship to all regions?",
		"OPTIONS:",
		"1. Ship it",
		"2. Hold",
	}, "\n")
	got := plainHistoryText(notes)
	if len(got) != 3 {
		t.Fatalf("entries = %+v", got)
	}
	if got[0].Text != "Asked — production delete: Delete the production table now?" {
		t.Errorf("settled question = %q", got[0].Text)
	}
	if got[2].Text != "Needs you: publish to the public registry — Ship to all regions?" {
		t.Errorf("open question = %q", got[2].Text)
	}
	closed := plainHistoryText("QUESTION: Ship it?\nCLOSED [coordinator]: no longer needed")
	if strings.Contains(closed[0].Text, "Needs you") {
		t.Errorf("closed question = %q", closed[0].Text)
	}
	// The command the operator has to run stays exact, hashes and all.
	cmd := plainHistoryText("RUN: gh auth refresh -h github.com --scopes repo # abc1234")
	if cmd[0].Text != "Needs you to run: gh auth refresh -h github.com --scopes repo # abc1234" {
		t.Errorf("command was rewritten: %q", cmd[0].Text)
	}
}

func TestPlainHistoryBookkeepingFolds(t *testing.T) {
	notes := strings.Join([]string{
		"CLASS: L5 C4 — legacy dial line",
		"AUTO: [worker L7 C3] refreshed the lease",
		"AUTO: [coordinator L5 C5/C3] dispatched a worker",
		"HANDOFF: shift #2 (pi) | worktree /data/worktrees/widgets/fix-1 | head b7ff7616e429 | reason: quota ran out | next: finish the review fixes",
		"NOTE [human] via desk: please keep the old name",
		"BLOCKED: waiting on a vendor reply",
	}, "\n")
	got := plainHistoryText(notes)
	var texts []string
	for _, e := range got {
		texts = append(texts, e.Text)
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{"Refreshed the lease", "Dispatched a worker", "Handed off to a fresh worker (shift 2)",
		"You noted: please keep the old name", "Blocked: waiting on a vendor reply"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "legacy dial") || strings.Contains(joined, "/data/worktrees") || strings.Contains(joined, "b7ff7616") {
		t.Errorf("bookkeeping leaked into headlines:\n%s", joined)
	}
	if !got[0].Routine || got[1].Routine {
		t.Errorf("routine flags = %v, %v for %+v", got[0].Routine, got[1].Routine, got[:2])
	}
	if d := got[2].Detail; !strings.Contains(d, "quota ran out") || !strings.Contains(d, "review fixes") {
		t.Errorf("handoff detail = %q", d)
	}
	// A class of 8 or 9 stood for a stop line, so it still says so.
	stop := plainHistoryText("CLASS: 9 — irreversible production change\nQUESTION: Do it?\nOPTIONS:\n1. Yes\n2. No")
	if len(stop) != 1 || !strings.Contains(stop[0].Text, "irreversible") {
		t.Errorf("legacy stop line = %+v", stop)
	}
}

// A headline that's cut mid-sentence keeps the whole note underneath, so
// opening the detail never shows a fragment with its middle missing.
func TestPlainHistoryLongProseKeepsItsDetail(t *testing.T) {
	long := "The deployer " + strings.Repeat("kept retrying the same failing apply because the gate read a stale revision, ", 8) + "and then it stopped."
	got := plainHistoryText(long)
	if len(got) != 1 || got[0].Detail != long || len(got[0].Text) >= len(long) {
		t.Fatalf("long prose = %+v", got)
	}
}

func TestLabelWords(t *testing.T) {
	labels := []string{"repo:widgets", "role:reviewer", "review:required", "auto-dispatched",
		"intake:personal", "autonomy:full", "host:laptop", "rolling-out", "taxes"}
	if got := strings.Join(labelWords(labels), ", "); got != "review, review required, on laptop, rolling out, taxes, started automatically" {
		t.Errorf("detail labels = %q", got)
	}
	// Rows carry only what's exceptional. Spelling every label out on every
	// row is the soup again, in words.
	if got := strings.Join(rowLabelWords(labels), ", "); got != "review, on laptop, rolling out" {
		t.Errorf("row labels = %q", got)
	}
	if got := labelWords([]string{"auto-dispatched", "intake:personal"}); len(got) != 1 {
		t.Errorf("intake bookkeeping should collapse to one phrase: %v", got)
	}
	if shortTaskID("herdr-quartermaster-5hd2j") != "5hd2j" || shortTaskID("plain") != "plain" {
		t.Errorf("short ids = %q %q", shortTaskID("herdr-quartermaster-5hd2j"), shortTaskID("plain"))
	}
	if statusWords("needs_me") != "needs you" || statusWords("in_progress") != "in progress" {
		t.Error("status words")
	}
}

func TestHumanTime(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 30, 0, 0, time.Local) // Saturday
	cases := map[time.Time]string{
		now.Add(-20 * time.Second):                        "just now",
		now.Add(-12 * time.Minute):                        "12m ago",
		now.Add(-2 * time.Hour):                           "2h ago",
		time.Date(2026, 12, 18, 14, 59, 0, 0, time.Local): "yesterday 14:59",
		time.Date(2026, 12, 15, 14, 30, 0, 0, time.Local): "Tue 14:30",
		time.Date(2026, 11, 30, 9, 5, 0, 0, time.Local):   "Nov 30",
		time.Date(2025, 12, 19, 9, 5, 0, 0, time.Local):   "Dec 19 2025",
	}
	for at, want := range cases {
		if got := humanTime(at, now); got != want {
			t.Errorf("humanTime(%v) = %q, want %q", at, got, want)
		}
	}
	if humanTime(time.Time{}, now) != "" {
		t.Error("a zero time says nothing")
	}
}

// `task show` is read by workers through a pipe and by the operator at a
// terminal. The pipe keeps the full record; the terminal gets plain words.
func TestTaskViewSplitsOnWhoIsReading(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if got := chooseTaskView(w, false, false); got != viewFull {
		t.Errorf("a pipe got %v, want the full record", got)
	}
	if got := chooseTaskView(w, false, true); got != viewPlain {
		t.Errorf("--plain got %v", got)
	}
	if got := chooseTaskView(w, true, false); got != viewFull {
		t.Errorf("--full got %v", got)
	}
	var buf strings.Builder
	if got := chooseTaskView(&buf, false, false); got != viewFull {
		t.Errorf("a buffer got %v", got)
	}
}

func TestFormatTaskPlain(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 30, 0, 0, time.Local)
	b := Task{ID: "widgets-5hd2j", Title: "Guard the stored revision", Status: StatusNeedsMe,
		Priority: 1, Labels: []string{"repo:widgets", "review:required"},
		CreatedAt: now.Add(-3 * time.Hour), UpdatedAt: now.Add(-2 * time.Hour),
		Description: "The commit path doesn't check the revision it read.",
		Notes:       "AUTO: [worker L5 C2] refreshed the lease\nQUESTION: Ship it?\nOPTIONS:\n1. Ship it\n2. Hold"}
	out := formatTaskPlain(b, nil, nil, now, "quartermaster show widgets-5hd2j --full")
	for _, want := range []string{"Guard the stored revision", "widgets-5hd2j · needs you · P1 · review required",
		"Opened 3h ago · updated 2h ago", "Needs you: Ship it?", "1. Ship it",
		"1 routine step and the detail behind each step: quartermaster show widgets-5hd2j --full"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, noise := range []string{"needs_me", "QUESTION:", "repo:widgets", "refreshed the lease"} {
		if strings.Contains(out, noise) {
			t.Errorf("%q leaked into:\n%s", noise, out)
		}
	}
}

func TestPlainHistoryReviewFindings(t *testing.T) {
	// A pull request link is the matched URL, not the first token.
	pr := plainHistoryText("PR: draft https://github.com/example/widgets/pull/12 for review")
	if pr[0].Link != "https://github.com/example/widgets/pull/12" || !strings.Contains(pr[0].Detail, "draft") {
		t.Errorf("pr link = %+v", pr[0])
	}
	// A closed task isn't waiting on anybody, however it was closed.
	for _, notes := range []string{
		"QUESTION: Ship it?\nClosed: no longer needed",
		"RUN: make deploy\nClosed: dropped",
	} {
		for _, e := range plainHistoryText(notes) {
			if strings.HasPrefix(e.Text, "Needs you") {
				t.Errorf("closed by note still needs you: %q", e.Text)
			}
		}
	}
	for _, e := range plainHistoryTextClosed("QUESTION: Ship it?", true) {
		if strings.HasPrefix(e.Text, "Needs you") {
			t.Errorf("closed task still needs you: %q", e.Text)
		}
	}
	// A scoped command report leaves its sibling question waiting.
	scoped := plainHistoryText(strings.Join([]string{
		"QUESTION: Ship it?", "OPTIONS:", "1. Yes", "2. No",
		"RUN: make check",
		"RAN: make check → done [pending question; notes 5]",
	}, "\n"))
	found := false
	for _, e := range scoped {
		if strings.HasPrefix(e.Text, "Needs you: Ship it?") {
			found = true
		}
		if strings.Contains(e.Text, "Needs you to run") {
			t.Errorf("reported command still pending: %q", e.Text)
		}
	}
	if !found {
		t.Errorf("sibling question lost: %+v", scoped)
	}
	// A label containing "to" survives, because the answer resolves
	// against the question's own options.
	answered := plainHistoryText(strings.Join([]string{
		"QUESTION: What next?", "OPTIONS:", "1. Deploy to staging", "2. Deploy to production",
		"NEEDS_ME ANSWERED: 1 Deploy to staging to What next? [abc123def456] by human via desk",
	}, "\n"))
	if answered[1].Text != "Answered: option 1, Deploy to staging" {
		t.Errorf("answer label = %q", answered[1].Text)
	}
	// A stored note that starts with a list marker is its own step.
	now := time.Now()
	separate := plainHistory([]noteSource{
		{Body: "AUTO: [worker L5 C2] refreshed the lease", At: now},
		{Body: "- the vendor replied at last", At: now.Add(time.Hour)},
	})
	if len(separate) != 2 || separate[1].Routine {
		t.Errorf("list-shaped note swallowed: %+v", separate)
	}
	// Desk snippets redact before they render.
	snips := buildRecentNoteSnippets("AUTO: [worker L5 C9] fetched https://user:hunter2secret@example.com/x and it worked", 3)
	for _, s := range snips {
		if strings.Contains(s, "hunter2secret") {
			t.Errorf("credential survived into a snippet: %q", s)
		}
	}
}
