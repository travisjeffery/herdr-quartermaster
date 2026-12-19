package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestInstallsSelf(t *testing.T) {
	cfg := defaultConfig()
	cfg.Repo = "~/src/work/backend"
	cfg.Repos = map[string]string{"herdr-quartermaster": "~/src/herdr-quartermaster/", "infra": "~/src/work/infra"}
	cases := []struct {
		labels []string
		want   bool
	}{
		{[]string{"repo:herdr-quartermaster"}, true},
		{[]string{"repo:infra"}, false},
		{nil, false},
		{[]string{"repo:unknown"}, false},
	}
	for _, c := range cases {
		if got := cfg.installsSelf(Task{Labels: c.labels}); got != c.want {
			t.Errorf("%v: got %v, want %v", c.labels, got, c.want)
		}
	}
	cfg.Repo = "/home/x/herdr-quartermaster"
	if !cfg.installsSelf(Task{}) {
		t.Error("default repo herdr-quartermaster does not install")
	}
}

func TestAutoNotes(t *testing.T) {
	notes := "PR: https://x/pull/1\nAUTO: chose option 2 — recommended\nauto: agent resumed after needs_me\n  AUTO: merged #1 — approved, green\n"
	want := []string{"AUTO: chose option 2 — recommended", "AUTO: merged #1 — approved, green"}
	if got := autoNotes(notes); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAutoChanges(t *testing.T) {
	b := Task{ID: "a-1", Notes: "AUTO: one\nAUTO: two\nAUTO: three"}
	if got := autoChanges(digestState{}, []Task{b}); got != nil {
		t.Errorf("first digest: %q", got)
	}
	prev := digestState{At: time.Now(), Auto: map[string]int{"a-1": 1}}
	want := []autoStep{{"a-1", "AUTO: two"}, {"a-1", "AUTO: three"}}
	if got := autoChanges(prev, []Task{b}); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := autoChanges(digestState{At: time.Now(), Auto: map[string]int{"a-1": 3}}, []Task{b}); got != nil {
		t.Errorf("nothing new: %q", got)
	}
}

func TestReportAuto(t *testing.T) {
	since := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)
	active := []Task{
		{ID: "a-1", Title: "Roll out", Status: StatusInProgress, UpdatedAt: since.Add(time.Hour), Notes: "AUTO: applied stack x — 2 update, gate ok"},
		{ID: "a-2", Title: "Old", Status: StatusInProgress, UpdatedAt: since.Add(-time.Hour), Notes: "AUTO: earlier"},
		{ID: "a-3", Title: "Supervised", Status: StatusInProgress, UpdatedAt: since.Add(time.Hour)},
	}
	r := buildReport(since, nil, active, nil, TickerState{}, "tj/")
	if len(r.Auto) != 1 || r.Auto[0].Task.ID != "a-1" {
		t.Fatalf("auto: %+v", r.Auto)
	}
	out := renderReport(r, since.Add(2*time.Hour))
	if !strings.Contains(out, "## Done without you (1)") || !strings.Contains(out, "- a-1: applied stack x — 2 update, gate ok") {
		t.Errorf("report:\n%s", out)
	}
	if out := renderReport(buildReport(since, nil, active[2:], nil, TickerState{}, "tj/"), since); strings.Contains(out, "Done without you") {
		t.Error("empty section rendered")
	}
}

func ptr[T any](v T) *T { return &v }
