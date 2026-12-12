package main

import (
	"strings"
	"testing"
	"time"
)

func TestSidebarTitleConciseWithPRAndRepo(t *testing.T) {
	b := bead(StatusInProgress)
	b.Title = "Fix the login redirect loop on expired sessions"
	pr := openPR()
	pr.URL = "https://github.com/example/web/pull/128"
	pr.Number = 128
	got := sidebarTitle(thread(b, agent("working", 1), pr))
	if !strings.HasPrefix(got, "Fix the login redirect") || !strings.HasSuffix(got, "· web#128") {
		t.Errorf("sidebarTitle = %q, want concise title with web#128", got)
	}
	if len(got) > sidebarTitleMax+24 {
		t.Errorf("sidebarTitle too long: %q (%d bytes)", got, len(got))
	}
	if strings.Contains(got, "\n") {
		t.Errorf("sidebarTitle contains a newline: %q", got)
	}
}

func TestSidebarTitleLongRepoKeepsPRNumber(t *testing.T) {
	b := bead(StatusInProgress)
	b.Title = "Fix the login redirect loop on expired sessions everywhere"
	pr := openPR()
	pr.URL = "https://github.com/example/a-very-long-repository-name/pull/128"
	pr.Number = 128
	got := sidebarTitle(thread(b, agent("working", 1), pr))
	if !strings.HasSuffix(got, "· a-very-long-repository-name#128") {
		t.Errorf("sidebarTitle = %q, want the PR suffix to survive truncation", got)
	}
	if len([]rune(got)) > sidebarTitleMax+24+1 { // +1 for the ellipsis rune
		t.Errorf("sidebarTitle too long: %q", got)
	}
}

func TestSidebarTitleRepoLabelAndBarePR(t *testing.T) {
	b := bead(StatusInProgress)
	b.Labels = []string{"repo:api"}
	if got := sidebarTitle(thread(b, agent("idle", 1), nil)); got != "Fix the thing · api" {
		t.Errorf("repo-label title = %q, want %q", got, "Fix the thing · api")
	}
	b.Labels = nil
	if got := sidebarTitle(thread(b, agent("idle", 1), openPR())); got != "Fix the thing · PR #7" {
		t.Errorf("bare-PR title = %q, want %q", got, "Fix the thing · PR #7")
	}
	merged := Thread{Bead: b, Agent: agent("done", 1), Merged: []PR{{Number: 9, State: "MERGED", URL: "https://github.com/example/api/pull/9", MergedAt: time.Now()}}}
	if got := sidebarTitle(merged); got != "Fix the thing · api#9" {
		t.Errorf("merged title = %q, want %q", got, "Fix the thing · api#9")
	}
}

func TestSidebarStatePlainEnglish(t *testing.T) {
	pr := openPR()
	pr.ReviewDecision = "APPROVED"
	if got := sidebarState(thread(bead(StatusInProgress), agent("idle", 1), pr)); got != "in review · approved" {
		t.Errorf("approved state = %q, want %q", got, "in review · approved")
	}
	if got := sidebarState(thread(bead(StatusInProgress), agent("working", 1), nil)); got != "working" {
		t.Errorf("working state = %q, want %q", got, "working")
	}
	if got := sidebarState(thread(bead(StatusInProgress), agent("working", 1), openPR("build", "lint"))); got != "checks failing" {
		t.Errorf("failing state = %q, want the plain phrase without check names", got)
	}
}

// TestSidebarStateNeverLeaksMachinery feeds the card builder a thread
// carrying every kind of raw machinery text that used to reach the
// sidebar — policy reasons, merge blockers, gate detail, turn errors,
// check names — and requires none of it in either token.
func TestSidebarStateNeverLeaksMachinery(t *testing.T) {
	pr := openPR("Very Long Internal Check Name (report-only)")
	pr.URL = "https://github.com/example/web/pull/7"
	pr.Policy = &MergePolicy{Allowed: false, Reason: "task merge authorization unavailable per policy dump"}
	pr.Gate = &MergeGate{Head: "deadbeef", OpenThreads: 3}
	th := thread(bead(StatusInProgress), agent("working", 1), pr)
	th.Level = "L7"
	th.Linear = "ENG-9999"
	th.Checks.IgnoredFailing = []string{"advisory verifier scan output"}
	th.Turn = &PiTurn{StopReason: "error", Error: "verifier said no: raw policy text"}
	title, state := sidebarTitle(th), sidebarState(th)
	for _, leak := range []string{
		"policy", "authorization", "blocked:", "current PR details",
		"verifier", "report-only", "advisory", "open threads",
		"L7", "ENG-9999", "deadbeef", "raw",
	} {
		if strings.Contains(title, leak) || strings.Contains(state, leak) {
			t.Errorf("card leaked %q: title=%q state=%q", leak, title, state)
		}
	}
	if state != "checks failing" {
		t.Errorf("state = %q, want the single plain phrase %q", state, "checks failing")
	}
	if title != "Fix the thing · web#7" {
		t.Errorf("title = %q, want %q", title, "Fix the thing · web#7")
	}
}

func TestSidebarStateNeedsYouRunCommand(t *testing.T) {
	b := bead(StatusNeedsMe)
	b.Notes = "QUESTION: pick one\nRUN: secret-internal-command --with-flags"
	got := sidebarState(thread(b, agent("idle", 1), nil))
	if got != "needs you · run command" {
		t.Errorf("state = %q, want %q", got, "needs you · run command")
	}
	if strings.Contains(got, "secret-internal-command") {
		t.Errorf("state leaked the command text: %q", got)
	}
}
