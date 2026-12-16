package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func taskUpdatesFixture(now time.Time) (*cachedInboxBase, notifyFeedFile) {
	at := now.Add(-time.Minute)
	b := &cachedInboxBase{}
	b.activity.beads = []Bead{{ID: "demo-check", Status: StatusInProgress}, {ID: "demo-choice", Status: StatusNeedsMe}, {ID: "demo-finish", Status: StatusClosed, ClosedAt: at}, {ID: "demo-noise", Status: StatusInProgress, UpdatedAt: now}, {ID: "demo-old", Status: StatusClosed, ClosedAt: now.Add(-25 * time.Hour)}, {ID: "../private", Status: StatusNeedsMe}}
	b.snap.Fleet = []inboxFleetThread{{Bead: "demo-check", Milestones: []inboxRowMilestone{{Phase: "verified", At: at.Format(time.RFC3339Nano), Summary: "not for display"}, {Phase: "heartbeat", At: now.Format(time.RFC3339Nano)}}}}
	f := notifyFeedFile{}
	for _, it := range [][2]string{{"demo-finish", "needs_me"}, {"demo-check", "pr_green"}, {"demo-choice", "needs_me"}, {"hidden-task", "blocked"}, {"../private", "needs_me"}, {"demo-noise", "inbox_runner"}, {"demo-noise", "token"}, {"demo-noise", "wake"}, {"demo-choice", "needs_me"}} {
		f.LatestSeq++
		f.Events = append(f.Events, NotifyFeedEvent{Seq: f.LatestSeq, NotifyEnvelope: NotifyEnvelope{At: at.Format(time.RFC3339Nano), Event: it[1], Title: "private title", Body: "private prompt", Items: []NotifyItem{{Bead: it[0], Reason: it[1], Summary: "private summary"}}}})
	}
	return b, f
}

func TestTaskUpdatesProjectVisibleFactsOnly(t *testing.T) {
	now := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
	b, f := taskUpdatesFixture(now)
	f.Events = append(f.Events, f.Events[1]) // redelivery of the same durable record
	v := projectTaskUpdates(b, f, now)
	if len(v.Updates) != 4 {
		t.Fatalf("unexpected projection: %+v", v)
	}
	ids := map[string]bool{}
	urgent := 0
	for _, u := range v.Updates {
		if ids[u.ID] {
			t.Fatal("duplicate", u.ID)
		}
		ids[u.ID] = true
		if u.Urgent {
			urgent++
			if u.Task != "demo-choice" {
				t.Fatalf("superseded episode: %+v", u)
			}
		}
	}
	if urgent != 1 {
		t.Fatal(urgent)
	}
	data, _ := json.Marshal(v)
	for _, bad := range []string{"../", "hidden-task", "demo-old", "demo-noise", "private", "not for display", "heartbeat", "inbox_runner"} {
		if bytes.Contains(data, []byte(bad)) {
			t.Fatalf("projection disclosed %q", bad)
		}
	}
	again, _ := json.Marshal(projectTaskUpdates(b, f, now))
	if !bytes.Equal(data, again) {
		t.Fatal("unstable replay")
	}
	for i := range 60 {
		id := fmt.Sprintf("sample-%d", i)
		b.activity.beads = append(b.activity.beads, Bead{ID: id, Status: StatusClosed, ClosedAt: now})
	}
	bounded := projectTaskUpdates(b, f, now)
	if !bounded.Limited || len(bounded.Updates) != taskUpdateLaneLimit+1 {
		t.Fatalf("not bounded: %+v", bounded)
	}
}

func TestTaskUpdatesPrivateDelivery(t *testing.T) {
	cfg, _, _ := setupNotifyTestEnv(t)
	cfg.Notify.PrivateDesktop = true
	if cfg.validateNotify() == nil {
		t.Fatal("private mode with detailed desktop alerts must fail closed")
	}
	cfg.Desktop.Enabled = boolPtr(false)
	if err := cfg.validateNotify(); err != nil {
		t.Fatal(err)
	}
	saved := defaultPlatform
	defer func() { defaultPlatform = saved }()
	calls := 0
	deny := false
	defaultPlatform = platformEnv{goos: "linux", lookPath: func(string) (string, error) { return "/fixture/notify-send", nil }, runNotify: func(_ context.Context, _ string, args ...string) desktopResult {
		calls++
		if !slices.Equal(args, []string{"--app-name", toolName, "--", "Quartermaster Desk", "Attention requested. Open your authenticated Desk to review."}) {
			t.Fatalf("non-generic OS submission %q", args)
		}
		if deny {
			return desktopResult{"unknown", "notifier-nonzero-exit"}
		}
		return desktopResult{"submitted", "notifier-exit-0"}
	}}
	now := time.Now().UTC()
	tick := func(c Config, threads []Thread, ms []desktopMilestone) {
		t.Helper()
		if err := reconcileNotifyWith(context.Background(), c, notifyEnv{}, threads, ms, now, nil); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	// No enabled sink; existing episodes must not replay when later enabled.
	off := cfg
	off.Notify.Enabled = boolPtr(false)
	old := Thread{Bead: Bead{ID: "demo-old", Status: StatusBlocked}}
	tick(off, []Thread{old}, nil)
	if privateDesktopStatus(off.Notify) != "off" || calls != 0 {
		t.Fatal("disabled sink sent")
	}
	if err := runNotifyTest(context.Background(), off, notifyEnv{}, privateDesktopSinkName, &bytes.Buffer{}, true); err == nil || calls != 0 {
		t.Fatal("paused diagnostic dispatched")
	}
	ms := []desktopMilestone{{Key: "sample-merge", Reason: "pr_merged", Bead: "demo-check", Summary: "private milestone"}}
	tick(cfg, []Thread{old}, ms)
	if calls != 0 || privateDesktopStatus(cfg.Notify) != "configured" {
		t.Fatal("routine or replayed toast")
	}
	threads := []Thread{old, {Bead: Bead{ID: "demo-choice", Title: "private title", Notes: "QUESTION: private prompt", Status: StatusNeedsMe}}, {Bead: Bead{ID: "demo-blocked", Status: StatusBlocked}}}
	tick(cfg, threads, ms)
	tick(cfg, threads, ms)
	if calls != 1 || privateDesktopStatus(cfg.Notify) != "submitted" {
		t.Fatal("missing or duplicate attention batch", calls)
	}
	deny = true
	threads = append(threads, Thread{Bead: Bead{ID: "demo-other", Status: StatusBlocked}})
	tick(cfg, threads, nil)
	tick(cfg, threads, nil)
	if calls != 2 || privateDesktopStatus(cfg.Notify) != "unconfirmed" {
		t.Fatal("denied/unknown outcome replayed or reported as displayed", calls)
	}
}

func TestTaskUpdatesPostgresFeed(t *testing.T) {
	env := newAuthorityWitnessTestEnv(t)
	id := env.create(t, "Synthetic task")
	now := time.Now().UTC()
	if err := appendNotifyFeedEvents([]NotifyEnvelope{{Event: "pr_green", At: now.Format(time.RFC3339Nano), Title: "private title", Items: []NotifyItem{{Bead: id, Reason: "pr_green", Summary: "private prompt"}, {Bead: "invisible", Reason: "blocked"}}}}); err != nil {
		t.Fatal(err)
	}
	base := &cachedInboxBase{activity: goalSources{beads: []Bead{{ID: id, Status: StatusInProgress}}, cards: newInboxCardReader(context.Background())}}
	f, err := taskUpdatesFeed(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Events) != 1 || len(f.Events[0].Items) != 1 || f.Events[0].Items[0].Bead != id || f.Events[0].Items[0].Summary != "" || f.Events[0].Title != "" {
		t.Fatalf("unexpected PG headers: %+v", f)
	}
	got := projectTaskUpdates(base, f, now)
	if len(got.Updates) != 1 || got.Updates[0].Change != "Checks passed" {
		t.Fatalf("projection: %+v", got)
	}
}

func TestTaskUpdatesWireAndFixture(t *testing.T) {
	setupNotifyTestEnv(t)
	now := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
	b, f := taskUpdatesFixture(now)
	if err := saveNotifyFeed(f); err != nil {
		t.Fatal(err)
	}
	s := &tapServer{now: func() time.Time { return now }, secret: []byte("synthetic-preview-key")}
	get := func(device string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.writeTaskUpdates(w, httptest.NewRequest(http.MethodGet, "/desk.json?view=task-updates", nil), tapIdentity{Device: device}, b)
		return w
	}
	w := get("fixture-a")
	var a, other taskUpdatesView
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(get("fixture-b").Body.Bytes(), &other)
	if a.Scope == other.Scope || a.Desktop != "off" || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "fixture-a") {
		t.Fatal("unsafe wire response")
	}
	if dir := os.Getenv("TASK_UPDATES_PREVIEW_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "updates.json"), w.Body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
