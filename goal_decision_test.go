package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGoalDecisionReviewBinding(t *testing.T) {
	id := "sample"
	at := time.Unix(321, 0)
	notes := func(rev string) string {
		return formatQuestionCardNote(QuestionCard{Question: "Which cover?", Options: []CardOption{{Number: 1, Label: "Orchard"}, {Number: 2, Label: "Alpine"}}, PasskeyRevision: rev})
	}
	b := Bead{ID: id, Status: StatusNeedsMe, Notes: notes(strings.Repeat("1", 32))}
	q, ok := parseTappableNeedsMeQuestion(b.Notes)
	if !ok {
		t.Fatal("bad fixture")
	}
	live := inboxQuestion{Bead: id, Kind: "options", Tappable: true, ReviewRevision: q.Hash, FreeText: &inboxFreeTextLink{Path: "/tap/fixture-only"}}
	snap := inboxSnapshot{Questions: []inboxQuestion{live}}
	tasks := map[string]Bead{id: b}
	history := map[string][]goalMark{}
	notice := DeskEventItem{File: "old-notice", DeskEvent: DeskEvent{Kind: DeskDecisionNeeded, At: at, Bead: id, ExpectHash: "obsolete", Clears: &InboxCondition{Kind: "needs_me", Bead: id, Key: asked(b)}}}
	goalDecisionMarks(tasks, snap, []DeskEventItem{notice}, &inboxCardReader{}, history)
	marks := history[id]
	if len(marks) != 1 || marks[0].ID == notice.File || marks[0].Review == nil || marks[0].Review.Revision != q.Hash {
		t.Fatal("old notice acquired a different issuance")
	}
	notice.File = "current-notice"
	notice.ExpectHash = q.Hash
	history = map[string][]goalMark{}
	goalDecisionMarks(tasks, snap, []DeskEventItem{notice}, &inboxCardReader{}, history)
	if m := history[id][0]; m.ID != notice.File || m.Review == nil || m.Review.Kind != "marked-question" || m.Review.Revision != q.Hash {
		t.Fatal("current marked notice lost binding")
	}
	for _, rev := range []string{"", strings.Repeat("2", 32)} {
		b.Notes = notes(rev)
		if goalQuestionReview(b, live) != nil {
			t.Fatal("ordinary or reissued card acquired a review binding")
		}
	}
	b.Notes = notes(strings.Repeat("1", 32))
	for _, mutate := range []func(*inboxQuestion){func(q *inboxQuestion) { q.Parked = true }, func(q *inboxQuestion) { q.Tappable = false }, func(q *inboxQuestion) { q.FreeText = nil }, func(q *inboxQuestion) { q.ReviewRevision = "" }, func(q *inboxQuestion) { q.Bead = layer2Target }} {
		copy := live
		mutate(&copy)
		if goalQuestionReview(b, copy) != nil {
			t.Fatal("unexpected generic answer binding")
		}
	}
	live.Kind = "run"
	if ref := goalQuestionReview(b, live); ref == nil || ref.Kind != "run" || ref.Revision != "" {
		t.Fatal("RUN not read only")
	}
}

func TestGoalDecisionReadModels(t *testing.T) {
	q, ok := parseTappableNeedsMeQuestion(formatQuestionCardNote(QuestionCard{Question: "Choose cover", Details: "Full fixture detail", Recommendation: &CardRecommendation{Option: 2, Rationale: "Readable"}, Options: []CardOption{{Number: 1, Label: "Orchard"}, {Number: 2, Label: "Alpine"}}, PasskeyRevision: strings.Repeat("2", 32)}))
	if !ok {
		t.Fatal("bad fixture")
	}
	rec := httptest.NewRecorder()
	writeGoalForm(rec, "sample", q)
	var view struct {
		Task, Revision, Text string
		Options              []struct {
			Number int
			Label  string
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Task != "sample" || view.Revision != q.Hash || !strings.Contains(view.Text, "Recommendation: 2") || !strings.Contains(view.Text, "Full fixture detail") || strings.Contains(view.Text, tapPasskeyRevisionLine) || len(view.Options) != 2 || view.Options[1].Label != "Alpine" {
		t.Fatal("incomplete human-facing form projection")
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Vary") != "Accept" {
		t.Fatal("form media must not be cached")
	}
	b := cachedInboxBase{activity: goalSources{beads: []Bead{{ID: "sample", Status: StatusOpen}}}}
	b.activity.once.Do(func() {
		b.activity.history = map[string][]goalMark{"sample": {{Kind: "decision", ID: "opaque-event-file", Label: "Decision", Context: "Review", Review: &goalDecisionReview{Kind: "marked-question", Revision: q.Hash}}}}
	})
	rec = httptest.NewRecorder()
	b.writeGoalRow(rec, goalRequestFromScope("all"), "sample")
	if !bytes.Contains(rec.Body.Bytes(), []byte(q.Hash)) || bytes.Contains(rec.Body.Bytes(), []byte("opaque-event-file")) || bytes.Contains(rec.Body.Bytes(), []byte("/tap/")) {
		t.Fatal("row projection had missing or excess identity material")
	}
}
