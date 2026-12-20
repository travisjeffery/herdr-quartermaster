package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The digest's length decision, as tests. The volumes here are the real
// ones the decision came from, scaled only where a fixture of eight hundred
// tasks would say nothing a fixture of sixty doesn't: an hour that closed
// sixteen tasks behind forty-eight automatic steps, a clean slate that
// closed everything at once, a fleet with a hundred and fifty tasks in
// progress, and an hour where nothing happened at all.

func digestLines(s string) int { return strings.Count(strings.TrimRight(s, "\n"), "\n") + 1 }

func closedFixture(n int, reason string) []digestChange {
	var out []digestChange
	for i := range n {
		id := fmt.Sprintf("app-c%03d", i)
		title := fmt.Sprintf("Finished work number %d", i)
		out = append(out, digestChange{Kind: "closed", Task: id, Title: title,
			Line: fmt.Sprintf("closed: %s %s — %s", id, title, reason), Text: id + " " + title, Detail: reason})
	}
	return out
}

func autoFixture(task, title, note string) digestChange {
	return autoChangeItems([]autoStep{{Task: task, Note: note}}, map[string]string{task: title})[0]
}

func itemFixture(sec Section, n int, stale bool) []DigestItem {
	var out []DigestItem
	for i := range n {
		out = append(out, DigestItem{Section: sec, Stale: stale,
			State: ThreadState{Kind: ThreadWorking},
			Task: Task{ID: fmt.Sprintf("app-%d-%03d", sec, i), Title: fmt.Sprintf("Task %d", i),
				Status: StatusInProgress, Priority: 2, UpdatedAt: t0.Add(-time.Hour)}})
	}
	return out
}

// A loud hour: many closes, each with a landing note and the stops around
// it, plus the exceptions that actually want reading.
func loudDigest() Digest {
	d := Digest{At: t0, Since: t0.Add(-time.Hour), Total: 18, Sections: map[Section][]DigestItem{
		SecInProgress: itemFixture(SecInProgress, 8, false),
		SecBacklog:    itemFixture(SecBacklog, 8, false),
	}}
	d.ChangeItems = append(d.ChangeItems,
		digestChange{Kind: "checks_failing", Task: "app-red", Title: "Raise the client timeout", Detail: "acme/app#12",
			Line: "checks failing: acme/app#12 (app-red)", Text: "acme/app#12 (app-red)"},
		digestChange{Kind: "merged", Task: "app-c000", Title: "Finished work number 0", Detail: "acme/app#11",
			Line: "merged: acme/app#11 (app-c000)", Text: "acme/app#11 (app-c000)"},
		digestChange{Kind: "retired", Line: `retired: quartermaster-exec's question [bbbbbbbb] "ship it?", without an answer, by ticker: the session ended; asked 3×`,
			Text:   `quartermaster-exec's question [bbbbbbbb] "ship it?", without an answer, by ticker: the session ended; asked 3×`,
			Detail: "Retired a question without an answer: ship it? — the session ended"},
	)
	d.ChangeItems = append(d.ChangeItems, closedFixture(16, "merged and verified live; evidence is in the last note")...)
	for i := range 16 {
		id := fmt.Sprintf("app-c%03d", i)
		// A landing note of the length real ones run to, and the machinery
		// around it.
		d.ChangeItems = append(d.ChangeItems,
			autoFixture(id, "Finished", "AUTO: [coordinator] Landed at the operator's request. "+strings.Repeat("I reviewed the diff, fixed a defect, and verified it live. ", 20)),
			autoFixture(id, "Finished", "AUTO: [coordinator] pi-rpc stop-graceful attempt; timeout/disconnection is not proof of refusal or exit, inspect status"),
			autoFixture(id, "Finished", "AUTO: [coordinator] pi-rpc stop-graceful"),
		)
	}
	d.ChangeItems = append(d.ChangeItems,
		autoFixture("app-open", "Try a fresh reviewer per round", "AUTO: [coordinator] The apparatus merged, and this task stays open on purpose until a week of rounds exists — "+strings.Repeat("evidence and caveats. ", 30)),
		autoFixture("app-open", "Try a fresh reviewer per round", "AUTO: [ticker] requested skeptical review round 2 at abc1234 (role reviewer)"),
	)
	return d
}

func TestLoudDigestFoldsRoutineWorkAndKeepsExceptions(t *testing.T) {
	d := loudDigest()
	out := renderDigest(d)
	if n := digestLines(out); n > 45 {
		t.Errorf("loud digest is %d lines:\n%s", n, out)
	}
	if len(out) > 4000 {
		t.Errorf("loud digest is %d bytes:\n%s", len(out), out)
	}
	for _, want := range []string{
		"Checks failing: acme/app#12 — Raise the client timeout (app-red)",
		"Merged acme/app#11 — Finished work number 0 (app-c000)",
		"Retired a question without an answer: ship it? — the session ended",
		"Closed 16 tasks:",
		"  - Finished work number 0 (app-c000)",
		"  - and 8 more",
		// The one step no outcome covers, shortened to what was done.
		"Try a fresh reviewer per round (app-open): The apparatus merged, and this task stays open on purpose",
		"49 more steps without you need no reading: 16 behind the closes above, 33 bookkeeping",
		"`quartermaster report --since 2h`",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("loud digest lacks %q:\n%s", want, out)
		}
	}
	for _, gone := range []string{"pi-rpc stop-graceful", "I reviewed the diff", "evidence and caveats", "[bbbbbbbb]", "## Backlog", "_None._"} {
		if strings.Contains(out, gone) {
			t.Errorf("loud digest still carries %q:\n%s", gone, out)
		}
	}
	// Exceptions come before the routine work behind them.
	if strings.Index(out, "Checks failing") > strings.Index(out, "Closed 16 tasks") {
		t.Errorf("a red PR should not sit under the closes:\n%s", out)
	}

	// The notification folds the same way, tighter: no event line whole,
	// and the failure is in it rather than behind a landing note.
	_, body := d.summary(3)
	if n := digestLines(body); n > 10 {
		t.Errorf("desktop notification is %d lines:\n%s", n, body)
	}
	if !strings.Contains(body, "Checks failing") || !strings.Contains(body, "Closed 16 tasks: Finished work number 0;") ||
		!strings.Contains(body, "and 13 more") || strings.Contains(body, "I reviewed the diff") {
		t.Errorf("desktop notification:\n%s", body)
	}

	// Nothing folded is lost: --json carries every event line whole.
	raw, err := renderDigestJSON(d)
	if err != nil {
		t.Fatal(err)
	}
	var doc digestJSON
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Changes) != len(d.ChangeItems) || !strings.Contains(strings.Join(doc.Changes, "\n"), "I reviewed the diff") ||
		len(doc.Backlog) != 8 {
		t.Errorf("JSON lost detail: %d changes for %d events, %d backlog", len(doc.Changes), len(d.ChangeItems), len(doc.Backlog))
	}
}

// The extreme case is a clean slate, and it should read like one line of
// news rather than eight hundred.
func TestCleanSlateDigestStaysShort(t *testing.T) {
	d := Digest{At: t0, Since: t0.Add(-time.Hour), Sections: map[Section][]DigestItem{}}
	d.ChangeItems = closedFixture(851, "clean slate at the operator's request; an administrative close, not a claim the work is done")
	out := renderDigest(d)
	if n := digestLines(out); n > 25 {
		t.Errorf("clean slate digest is %d lines:\n%s", n, out)
	}
	if !strings.Contains(out, "Closed 851 tasks:") || !strings.Contains(out, "and 843 more") {
		t.Errorf("clean slate digest:\n%s", out)
	}
	if len(d.Changes()) != 851 {
		t.Errorf("the record kept %d of 851 closes", len(d.Changes()))
	}
}

// A large healthy fleet is a count in the headline. Its stale work is not.
func TestLargeSectionsShowExceptionsAndCountTheRest(t *testing.T) {
	running := itemFixture(SecInProgress, 155, false)
	for i := range 3 {
		running[i].Stale = true
		running[i].Task.Title = fmt.Sprintf("Stuck task %d", i)
	}
	d := Digest{At: t0, Since: t0.Add(-time.Hour), Total: 800, Sections: map[Section][]DigestItem{
		SecInProgress: running,
		SecBlocked:    itemFixture(SecBlocked, 126, false),
		SecMerged:     itemFixture(SecMerged, 16, false),
		SecBacklog:    itemFixture(SecBacklog, 484, false),
	}}
	out := renderDigest(d)
	if n := digestLines(out); n > 25 {
		t.Errorf("large-fleet digest is %d lines:\n%s", n, out)
	}
	for _, want := range []string{
		"126 blocked · 155 in progress · 16 merged · 484 backlog · 3 stale (800 open)",
		"## In progress (155)",
		"Stuck task 0",
		"and 152 more in progress, none of them stale",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("large-fleet digest lacks %q:\n%s", want, out)
		}
	}
	for _, gone := range []string{"## Blocked", "## Merged", "## Backlog"} {
		if strings.Contains(out, gone) {
			t.Errorf("a section with nothing stale in it kept a heading (%q):\n%s", gone, out)
		}
	}

	// Small lists still show whole: eight running tasks is a snapshot
	// worth having, and capping it would only send the operator elsewhere.
	small := Digest{At: t0, Since: t0.Add(-time.Hour), Total: 8, Sections: map[Section][]DigestItem{
		SecInProgress: itemFixture(SecInProgress, 8, false),
	}}
	if out := renderDigest(small); !strings.Contains(out, "Task 7") || strings.Contains(out, "more in progress") {
		t.Errorf("small section didn't show whole:\n%s", out)
	}
}

func TestQuietDigestIsShortAndNotSent(t *testing.T) {
	d := Digest{At: t0, Since: t0.Add(-time.Hour), Sections: map[Section][]DigestItem{}}
	out := renderDigest(d)
	if n := digestLines(out); n > 6 {
		t.Errorf("quiet digest is %d lines:\n%s", n, out)
	}
	if !strings.Contains(out, "Nothing needs you, and nothing changed since the last digest.") {
		t.Errorf("quiet digest doesn't say it's quiet:\n%s", out)
	}
	if d.worthNotifying() {
		t.Error("a digest with nothing to report should not be sent")
	}

	// Quartermaster's own bookkeeping is not news either. The file records
	// it; a notification waits for something to happen.
	d.ChangeItems = []digestChange{
		autoFixture("app-a", "Some work", "AUTO: [coordinator] dispatched pi — quartermaster dispatch"),
		autoFixture("app-a", "Some work", "AUTO: [ticker] requested skeptical review round 1 at abc1234 (role reviewer)"),
		autoFixture("app-b", "Other work", "AUTO: [worker L4 C2] ran the tests"),
	}
	if d.worthNotifying() {
		t.Error("bookkeeping alone should not interrupt the operator")
	}
	if out := renderDigest(d); !strings.Contains(out, "3 more steps without you need no reading") {
		t.Errorf("the file should still record the bookkeeping:\n%s", out)
	}

	// A decision an agent took for the operator is news, and so is a step
	// nobody recognizes: an unknown note shows up rather than disappearing.
	for _, note := range []string{
		"AUTO: [coordinator] PROMPT ANSWERED: 1 Yes to Allow git push? [abc] by coordinator",
		"AUTO: [worker] applied the preview stack — 3 resources changed",
		"AUTO: [worker] something entirely new",
		// Words the bookkeeping shares, in notes that aren't bookkeeping.
		"AUTO: [worker] shifted the traffic to the new region — error rate held",
		"AUTO: [worker] resumed the rollout after the operator's hold",
		"AUTO: [worker] pi-rpc is losing receipts under load, so I paused the fleet",
	} {
		d.ChangeItems = []digestChange{autoFixture("app-a", "Some work", note)}
		if !d.worthNotifying() {
			t.Errorf("%q should be worth a notification", note)
		}
		if out := renderDigest(d); strings.Contains(out, "need no reading") {
			t.Errorf("%q was folded away:\n%s", note, out)
		}
	}
}

// Questions are the one list with no cap, because a capped question is a
// question nobody answers.
func TestNeedsYouIsNeverCapped(t *testing.T) {
	var needs []DigestItem
	for i := range 30 {
		needs = append(needs, DigestItem{Section: SecNeedsYou,
			State: ThreadState{Kind: ThreadWaiting, Waiting: WaitUser},
			Task: Task{ID: fmt.Sprintf("app-q%02d", i), Title: fmt.Sprintf("Question %d", i), Status: StatusNeedsMe,
				Priority: 1, UpdatedAt: t0.Add(-time.Hour), Notes: fmt.Sprintf("QUESTION: choice %d?", i)}})
	}
	d := Digest{At: t0, Since: t0.Add(-time.Hour), Total: 30, Sections: map[Section][]DigestItem{SecNeedsYou: needs}}
	out := renderDigest(d)
	for i := range 30 {
		if !strings.Contains(out, fmt.Sprintf("QUESTION: choice %d?", i)) {
			t.Fatalf("question %d was capped away:\n%s", i, out)
		}
	}
	// The notification does cap them, and says how many it left in the file.
	if _, body := d.summary(3); !strings.Contains(body, "…and 27 more") {
		t.Errorf("notification:\n%s", body)
	}
}

// A red PR is a change, not only a state a folded section might not show.
func TestDigestReportsPRFailures(t *testing.T) {
	in := fixtureInputs(t)
	in.prs[pr+"2"] = DigestPR{Number: 2, URL: pr + "2", State: "OPEN", Checks: "FAILURE", Mergeable: "CONFLICTING", ReviewDecision: "CHANGES_REQUESTED"}
	in.prs[pr+"3"] = DigestPR{Number: 3, URL: pr + "3", State: "CLOSED"}
	prev := digestState{At: t0.Add(-time.Hour), Tasks: map[string]Section{}, PRs: map[string]DigestPR{
		pr + "2": {Number: 2, URL: pr + "2", State: "OPEN", Checks: "PENDING", Mergeable: "MERGEABLE", ReviewDecision: "REVIEW_REQUIRED"},
		pr + "3": {Number: 3, URL: pr + "3", State: "OPEN", Checks: "SUCCESS"},
	}}
	for _, b := range in.open {
		prev.Tasks[b.ID] = SecInProgress
	}
	d, next := buildDigest(in, prev, nil, t0)
	joined := strings.Join(d.Changes(), "\n")
	for _, want := range []string{"checks failing: acme/app#2", "conflicts: acme/app#2", "changes requested: acme/app#2", "PR closed without merging: acme/app#3"} {
		if !strings.Contains(joined, want) {
			t.Errorf("changes lack %q:\n%s", want, joined)
		}
	}
	// A PR that stays red is not news twice.
	again, _ := buildDigest(in, next, nil, t0.Add(time.Hour))
	if s := strings.Join(again.Changes(), "\n"); strings.Contains(s, "checks failing") || strings.Contains(s, "conflicts:") {
		t.Errorf("an unchanged red PR reported again:\n%s", s)
	}
}

// Folding must not touch delivery identity: each event keeps its own
// candidate, so a count that moves can't re-send the events inside it.
func TestFoldedChangesKeepTheirOwnOutboxCandidates(t *testing.T) {
	d := loudDigest()
	cands := applyDigestChangeOutbox(&d, OutboxLedger{Channels: map[string]OutboxSurfaceState{}}, t0)
	if len(cands) != len(d.ChangeItems) {
		t.Fatalf("%d candidates for %d events", len(cands), len(d.ChangeItems))
	}
	seen := map[string]bool{}
	for _, c := range cands {
		if seen[c.ItemID] {
			t.Fatalf("two events share a candidate: %s", c.Status)
		}
		seen[c.ItemID] = true
	}
	if n := len(digestRenderAnnounced(d)); n != len(d.ChangeItems) {
		t.Errorf("the file reported %d of %d events; a folded count still reports what's in it", n, len(d.ChangeItems))
	}
}
