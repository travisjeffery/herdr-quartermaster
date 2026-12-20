package main

import (
	"testing"
)

// captureDecisionAnswers records every outcome an answer path reports for
// the rest of the test.
func captureDecisionAnswers(t *testing.T) *[]decisionOutcome {
	t.Helper()
	var got []decisionOutcome
	prev := decisionAnsweredObserver
	decisionAnsweredObserver = func(o decisionOutcome) { got = append(got, o) }
	t.Cleanup(func() { decisionAnsweredObserver = prev })
	return &got
}

func wantDecisionAnswer(t *testing.T, got []decisionOutcome, want decisionOutcome) {
	t.Helper()
	match := func(got, want string) bool { return want == "" || got == want }
	for _, o := range got {
		if match(o.Kind, want.Kind) && match(o.Task, want.Task) && match(o.Subject, want.Subject) &&
			match(o.Answer, want.Answer) && match(o.By, want.By) && match(o.Via, want.Via) &&
			match(o.Question, want.Question) && match(o.Reason, want.Reason) {
			return
		}
	}
	t.Fatalf("no recorded outcome %+v among %+v", want, got)
}
