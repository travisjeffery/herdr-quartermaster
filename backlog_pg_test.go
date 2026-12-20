package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// TestBacklogExpiryAndReopenOnPostgres expires a task through the real
// store and reopens it: the expiry is a "Closed: expired: ..." note after the
// task's own notes, and reopening brings it back open with every note.
func TestBacklogExpiryAndReopenOnPostgres(t *testing.T) {
	env := newStorePGTestEnv(t)
	ctx := context.Background()
	id := env.create(t, "An idea nobody picked up")
	other := env.create(t, "An idea someone holds")
	for _, n := range []string{"first thought", "second thought"} {
		if err := (Tasks{}).Note(id, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := (Tasks{}).SetLabel(other, "hold", true); err != nil {
		t.Fatal(err)
	}
	env.sql(t, fmt.Sprintf("UPDATE qm_core.tasks SET updated_at = now() - interval '70 days', created_at = now() - interval '71 days' WHERE id IN ('%s', '%s')", id, other))

	cfg := env.cfg
	live := liveBacklogEnv(cfg, newHerdr())
	start := time.Now()
	clock := start
	live.now = func() time.Time { return clock }
	live.agents = func() (map[string]Agent, bool, error) { return map[string]Agent{}, true, nil }
	live.prs = func() map[string]PR { return nil }
	var events []Event
	live.event = func(e Event) error { events = append(events, e); return nil }
	live.journal = func(journalRecord) error { return nil }
	pass := func() BacklogReport {
		t.Helper()
		tasks, err := live.nonClosed()
		if err != nil {
			t.Fatal(err)
		}
		rep, err := runBacklogPass(cfg, live, tasks, map[string]Agent{}, true, backlogOpts{})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}

	if rep := pass(); !rep.Warning || rep.Expired != 0 || rep.OnNotice != 1 || len(events) != 1 {
		t.Fatalf("first pass = %+v, events %d; want a warning pass with one task on notice", rep, len(events))
	}
	clock = start.Add(7 * 24 * time.Hour)
	rep := pass()
	if rep.Expired != 1 {
		t.Fatalf("pass after notice = %+v; want one expiry", rep)
	}

	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok {
		t.Fatalf("openRuntimePG = %v, %v", ok, err)
	}
	got, err := rt.tasks.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusClosed || !strings.HasPrefix(got.CloseReason, backlogExpiredPrefix) || !strings.Contains(got.CloseReason, "quartermaster task reopen "+id) {
		t.Fatalf("expired task = status %s, reason %q", got.Status, got.CloseReason)
	}
	if !strings.Contains(got.Notes, "first thought\nsecond thought\nClosed: expired: untouched for") {
		t.Fatalf("notes after expiry:\n%s", got.Notes)
	}
	if held, err := rt.tasks.Get(ctx, other); err != nil || held.Status != StatusOpen {
		t.Fatalf("held task = %+v (err %v); the hold label keeps it open", held.Status, err)
	}

	// Reopening, as `quartermaster task reopen` does, restores it with its
	// history, and the fresh touch keeps it off notice.
	if err := rt.tasks.Reopen(ctx, id, "alice", "still matters"); err != nil {
		t.Fatal(err)
	}
	got, err = rt.tasks.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusOpen || got.CloseReason != "" || !got.ClosedAt.IsZero() {
		t.Fatalf("reopened task = status %s, reason %q, closed %s", got.Status, got.CloseReason, got.ClosedAt)
	}
	for _, want := range []string{"first thought", "second thought", "Closed: expired:", "Reopened: still matters"} {
		if !strings.Contains(got.Notes, want) {
			t.Fatalf("reopened notes missing %q:\n%s", want, got.Notes)
		}
	}
	clock = clock.Add(time.Hour)
	if rep := pass(); rep.Expired != 0 || rep.OnNotice != 0 {
		t.Fatalf("pass after reopen = %+v; a reopened task is freshly touched", rep)
	}

	// The guarded close refuses a task touched since it was read.
	read, err := rt.tasks.Get(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.tasks.AddNote(ctx, other, "alice", "still thinking about it"); err != nil {
		t.Fatal(err)
	}
	err = rt.tasks.CloseIfUntouched(ctx, other, read.Status, read.UpdatedAt, backlogActor, backlogExpiredPrefix+"test")
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("guarded close of a touched task = %v, want ErrConflict", err)
	}
	if now, err := rt.tasks.Get(ctx, other); err != nil || now.Status != StatusOpen || strings.Contains(now.Notes, "Closed:") {
		t.Fatalf("touched task = %s (err %v), notes:\n%s", now.Status, err, now.Notes)
	}
	fresh, err := rt.tasks.Get(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	// A snooze committed after the read (without bumping tasks.updated_at)
	// must also make CloseIfUntouched fail with ErrConflict.
	if err := rt.ops.SaveSnoozeState(ctx, store.SnoozeState{
		Version: 1,
		Tasks: map[string]store.SnoozeEntry{
			other: {Until: time.Now().Add(24 * time.Hour), CreatedAt: time.Now(), TaskUpdated: fresh.UpdatedAt},
		},
	}); err != nil {
		t.Fatal(err)
	}
	err = rt.tasks.CloseIfUntouched(ctx, other, fresh.Status, fresh.UpdatedAt, backlogActor, backlogExpiredPrefix+"test")
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("guarded close of a snoozed task = %v, want ErrConflict", err)
	}
	if err := rt.ops.SaveSnoozeState(ctx, store.SnoozeState{Version: 1, Tasks: map[string]store.SnoozeEntry{}}); err != nil {
		t.Fatal(err)
	}
	if err := rt.tasks.CloseIfUntouched(ctx, other, fresh.Status, fresh.UpdatedAt, backlogActor, backlogExpiredPrefix+"test"); err != nil {
		t.Fatalf("guarded close as read = %v", err)
	}
}
