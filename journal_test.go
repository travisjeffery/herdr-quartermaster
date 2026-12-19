package main

import (
	"errors"
	"io"
	"log"
	"slices"
	"testing"
	"time"
)

func TestAutoClassAndWhat(t *testing.T) {
	cases := []struct {
		note, what string
		class      int
	}{
		{"AUTO: [worker L7 C6] applied dev-east — gate ok", "applied dev-east", 6},
		{"AUTO: [coordinator L4 C3] dispatched b-2", "dispatched b-2", 3},
		{"AUTO: merged #1 — approved, green", "merged #1", -1},
	}
	for _, c := range cases {
		if got := autoClass(c.note); got != c.class {
			t.Errorf("autoClass(%q) = %d, want %d", c.note, got, c.class)
		}
		if got := autoWhat(c.note); got != c.what {
			t.Errorf("autoWhat(%q) = %q, want %q", c.note, got, c.what)
		}
	}
}

func TestAutoLines(t *testing.T) {
	steps := []autoStep{
		{"a-1", "AUTO: [worker L4 C2] pushed fix — ci green"},
		{"a-1", "AUTO: [worker L4 C4] merged #3 — approved"},
		{"a-2", "AUTO: [worker L7 C7] applied prod — gate ok, 2 update"},
		{"a-1", "AUTO: [worker L4 C3] resolved worktree"},
		{"a-3", "AUTO: legacy step — evidence"},
	}
	// Significant steps in words, with the dial-era tag stripped. The dial
	// made agents note routine work too, so its low classes fold into one
	// count per task rather than flooding a digest; a note written now has
	// no class and always shows.
	want := []string{
		"a-1: merged #3 — approved",
		"a-2: applied prod — gate ok, 2 update",
		"a-3: legacy step — evidence",
		"a-1: 2 routine step(s) noted under the old dial",
	}
	if got := autoLines(steps); !slices.Equal(got, want) {
		t.Errorf("got\n%q\nwant\n%q", got, want)
	}
}

func TestJournalAuto(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	tk := Ticker{cfg: defaultConfig(), herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	th := Thread{Task: Task{ID: "b-1", Status: StatusInProgress, Labels: []string{"autonomy:5"}, Notes: "AUTO: [worker L5 C2] retried — x"}}
	var snap Snapshot
	tk.journalAuto(th, Snapshot{}, false, &snap, now)
	if recs, _ := readJournal(time.Time{}); len(recs) != 0 || snap.Auto != 1 {
		t.Fatalf("first sight journaled %d records, count %d", len(recs), snap.Auto)
	}
	prev := snap
	th.Task.Notes += "\nAUTO: [worker L5 C2] retried — y\nAUTO: [worker L5 C2] retried — z"
	tk.journalAuto(th, prev, true, &snap, now)
	recs, err := readJournal(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 || recs[0].Kind != journalAuto || recs[0].Class != 2 || recs[2].Kind != journalBreaker {
		t.Errorf("journal: %+v", recs)
	}
	if snap.Auto != 3 {
		t.Errorf("count %d", snap.Auto)
	}
	if _, tripped := breakerFor(th.Task.ID); !tripped {
		t.Error("repeated step did not trip the circuit breaker")
	}
}

func TestAutoTagHyphenatedActorAndInboxRunnerRepeatedRun(t *testing.T) {
	note := "AUTO: [inbox-runner L5 C3] Triaged checks_failing on PR #42 — unrelated flake"
	if got := autoClass(note); got != 3 {
		t.Errorf("autoClass(%q) = %d, want 3", note, got)
	}
	if got := autoActor(note); got != "inbox-runner" {
		t.Errorf("autoActor(%q) = %q, want inbox-runner", note, got)
	}
	if got := autoWhat(note); got != "Triaged checks_failing on PR #42" {
		t.Errorf("autoWhat(%q) = %q", note, got)
	}

	// Three identical inbox-runner triage notes must NOT trip the worker's breaker.
	if repeatedRun([]string{note, note, note}) {
		t.Error("inbox-runner triage notes must not trigger repeatedRun")
	}

	// Three identical worker notes still trip even when interleaved with inbox-runner notes.
	wNote := "AUTO: [worker L5 C2] retried flaky step — attempt"
	if !repeatedRun([]string{wNote, note, wNote, note, wNote}) {
		t.Error("three repeated worker steps should still trigger repeatedRun")
	}
}

func TestFailedRunDistinctProbesVsRepeatedStepAndProbeFlag(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Now()

	// 3 distinct candidate actions/classes (class=6, deploy, rollout) must NOT trip at 3.
	distinct := []journalRecord{
		{At: now, Kind: journalCheck, Task: "b-1", Class: 6, Action: "", Pass: false},
		{At: now, Kind: journalCheck, Task: "b-1", Class: 6, Action: "deploy", Pass: false},
		{At: now, Kind: journalCheck, Task: "b-1", Class: 6, Action: "rollout", Pass: false},
	}
	if failedRun(distinct, "b-1") {
		t.Error("3 distinct classification failures should not trip failedRun")
	}

	// Interleaved rollout(7), class(6), rollout(7) is only 1 identical trailing retry -> must NOT trip.
	interleaved := []journalRecord{
		{At: now, Kind: journalCheck, Task: "b-1", Class: 7, Action: "rollout", Pass: false},
		{At: now, Kind: journalCheck, Task: "b-1", Class: 6, Action: "", Pass: false},
		{At: now, Kind: journalCheck, Task: "b-1", Class: 7, Action: "rollout", Pass: false},
	}
	if failedRun(interleaved, "b-1") {
		t.Error("interleaved distinct failures should not trip failedRun")
	}

	// 3 consecutive identical (action, class) failures DO trip.
	same := []journalRecord{
		{At: now, Kind: journalCheck, Task: "b-1", Class: 7, Action: "rollout", Pass: false},
		{At: now, Kind: journalCheck, Task: "b-1", Class: 7, Action: "rollout", Pass: false},
		{At: now, Kind: journalCheck, Task: "b-1", Class: 7, Action: "rollout", Pass: false},
	}
	if !failedRun(same, "b-1") {
		t.Error("3 consecutive identical failures must trip failedRun")
	}

	// 6 consecutive failures across mixed actions trip the total backstop.
	mixedSix := []journalRecord{
		{At: now, Kind: journalCheck, Task: "b-1", Class: 6, Action: "", Pass: false},
		{At: now, Kind: journalCheck, Task: "b-1", Class: 6, Action: "deploy", Pass: false},
		{At: now, Kind: journalCheck, Task: "b-1", Class: 7, Action: "rollout", Pass: false},
		{At: now, Kind: journalCheck, Task: "b-1", Class: 8, Action: "delete", Pass: false},
		{At: now, Kind: journalCheck, Task: "b-1", Class: 8, Action: "secret", Pass: false},
		{At: now, Kind: journalCheck, Task: "b-1", Class: 7, Action: "apply", Pass: false},
	}
	if !failedRun(mixedSix, "b-1") {
		t.Error("6 consecutive mixed failures must trip failedRun backstop")
	}

}

// The breaker is the one automated refusal left: it pauses a looping task,
// the operator still acts, and only a reset resumes it.
func TestBreakerPausesAutomatedSteps(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	b := Task{ID: "b-1", Status: StatusInProgress, Labels: []string{"autonomy:0", "supervised"}}
	for _, a := range []string{"dispatch", "merge", "close", "apply", "post"} {
		if auto, err := cfg.enforce(b, a, "coordinator"); err != nil || auto != "AUTO: [coordinator]" {
			t.Errorf("%s on a task with dial-era labels: %q, %v", a, auto, err)
		}
	}
	if err := tripBreaker(b.ID, "3 failed checks", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.enforce(b, "dispatch", "coordinator"); !errors.Is(err, errBreaker) {
		t.Errorf("automated step while paused: %v, want errBreaker", err)
	}
	if _, err := cfg.enforce(b, "dispatch", cfg.operatorName()); err != nil {
		t.Errorf("operator step while paused: %v", err)
	}
	if err := saveBreakers(map[string]autonomyBreaker{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.enforce(b, "dispatch", "coordinator"); err != nil {
		t.Errorf("after reset: %v", err)
	}
}
