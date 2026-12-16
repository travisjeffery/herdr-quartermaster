package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func TestMigration0010ActivityEvents(t *testing.T) {
	t.Parallel()

	t.Run("upgrade_0009_to_0010", func(t *testing.T) {
		t.Parallel()
		pg := startEphemeralPG(t, pgClusterOpts{})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		db, err := Open(ctx, pg.baseConfig(pg.osUser))
		if err != nil {
			t.Fatalf("open admin db: %v", err)
		}
		t.Cleanup(db.Close)
		if err := db.BootstrapRoles(ctx); err != nil {
			t.Fatalf("BootstrapRoles: %v", err)
		}
		migs, err := LoadMigrations()
		if err != nil {
			t.Fatalf("LoadMigrations: %v", err)
		}
		if len(migs) < 10 || migs[9].Name != "0010_activity_events" {
			t.Fatalf("expected migration 0010_activity_events, got len=%d", len(migs))
		}
		if _, err := db.migrateWith(ctx, migs[:9]); err != nil {
			t.Fatalf("migrate 0001..0009: %v", err)
		}
		var reg *string
		if err := db.Pool().QueryRow(ctx, `SELECT to_regclass('qm_core.activity_events')::text`).Scan(&reg); err != nil || reg != nil {
			t.Fatalf("activity_events before 0010 = (%v, %v), want absent", reg, err)
		}
		res, err := db.Migrate(ctx)
		if err != nil || !slices.Contains(res.Applied, 10) {
			t.Fatalf("Migrate to latest = (%+v, %v), want 10 applied", res, err)
		}
		if res, err := db.Migrate(ctx); err != nil || len(res.Applied) != 0 {
			t.Fatalf("idempotent Migrate = (%+v, %v)", res, err)
		}
		var owner string
		if err := db.Pool().QueryRow(ctx, `SELECT tableowner FROM pg_catalog.pg_tables WHERE schemaname = 'qm_core' AND tablename = 'activity_events'`).Scan(&owner); err != nil || owner != "qm_owner" {
			t.Fatalf("activity_events owner = (%q, %v), want qm_owner", owner, err)
		}
	})

	t.Run("store_roles_notify_prune", func(t *testing.T) {
		t.Parallel()
		pg := startEphemeralPG(t, pgClusterOpts{})
		admin := pg.migrateAndSeedIdentity(t)
		app := pg.openRole(t, RoleApp)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		listenConn, err := app.DialDedicated(ctx)
		if err != nil {
			t.Fatalf("DialDedicated: %v", err)
		}
		defer func() { _ = listenConn.Close(context.Background()) }()
		if _, err := listenConn.Exec(ctx, `LISTEN `+ChannelActivity); err != nil {
			t.Fatalf("LISTEN: %v", err)
		}

		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		as := NewActivityStore(app, OperationalOptions{Now: func() time.Time { return now }})
		long := strings.Repeat("x", 500)
		first, err := as.Append(ctx, store.ActivityEvent{
			At: now.Add(-10 * 24 * time.Hour), SessionID: "s-old", Harness: "claude", Kind: store.ActivityToolStart, Tool: "Bash", Summary: "old",
		})
		if err != nil || first.ID == 0 {
			t.Fatalf("Append old = (%+v, %v)", first, err)
		}
		n, err := listenConn.WaitForNotification(ctx)
		if err != nil || n.Channel != ChannelActivity || !strings.HasSuffix(n.Payload, ":tool_start") {
			t.Fatalf("notification = (%+v, %v), want qm_activity id:tool_start", n, err)
		}
		for i, ev := range []store.ActivityEvent{
			{SessionID: "s1", Harness: "claude", Kind: store.ActivitySessionStart, Task: "task-1", Pane: "w1:p1", Cwd: "/work"},
			{SessionID: "s1", Harness: "claude", Kind: store.ActivityToolStart, Tool: "Edit", Summary: long, Task: "task-1"},
			{SessionID: "s2", Harness: "codex", Kind: store.ActivityStop},
			{SessionID: "s1", Harness: "claude", Kind: store.ActivityToolEnd, Tool: "Edit", Task: "task-1"},
		} {
			ev.At = now.Add(time.Duration(i) * time.Second)
			if _, err := as.Append(ctx, ev); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
		}
		if _, err := as.Append(ctx, store.ActivityEvent{SessionID: "s1", Harness: "bogus", Kind: store.ActivityStop}); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("bad harness err = %v, want ErrInvalidInput", err)
		}

		all, err := as.List(ctx, store.ActivityFilter{})
		if err != nil || len(all) != 5 {
			t.Fatalf("List all = (%d, %v), want 5", len(all), err)
		}
		if got := all[2].Summary; len([]rune(got)) != store.ActivityMaxSummaryRunes || !strings.HasSuffix(got, "…") {
			t.Fatalf("summary not clipped: %d runes", len([]rune(got)))
		}
		task, err := as.List(ctx, store.ActivityFilter{Task: "task-1", Limit: 2})
		if err != nil || len(task) != 2 || task[0].Kind != store.ActivityToolStart || task[1].Kind != store.ActivityToolEnd {
			t.Fatalf("List task limit = (%+v, %v)", task, err)
		}
		recent, err := as.List(ctx, store.ActivityFilter{Since: now.Add(-time.Hour)})
		if err != nil || len(recent) != 4 {
			t.Fatalf("List since = (%d, %v), want 4", len(recent), err)
		}
		tail, err := as.Tail(ctx, now.Add(-time.Hour), 1)
		if err != nil || len(tail) != 2 || tail[0].SessionID != "s2" || tail[1].Kind != store.ActivityToolEnd {
			t.Fatalf("Tail = (%+v, %v), want newest of s2 and s1", tail, err)
		}

		pruned, err := as.Prune(ctx, now.Add(-7*24*time.Hour))
		if err != nil || pruned != 1 {
			t.Fatalf("Prune = (%d, %v), want 1", pruned, err)
		}

		// qm_app may not rewrite history; qm_worker may record but not prune.
		if _, err := app.Pool().Exec(ctx, `UPDATE qm_core.activity_events SET summary = 'x'`); !isPGCode(err, "42501") {
			t.Fatalf("qm_app UPDATE err = %v, want 42501", err)
		}
		worker := pg.openRole(t, RoleWorker)
		ws := NewActivityStore(worker, OperationalOptions{})
		if _, err := ws.Append(ctx, store.ActivityEvent{SessionID: "w", Harness: "pi", Kind: store.ActivityPrompt}); err != nil {
			t.Fatalf("qm_worker Append: %v", err)
		}
		if _, err := ws.Prune(ctx, now); err == nil {
			t.Fatal("qm_worker Prune succeeded, want permission denied")
		}
		ro := pg.openRole(t, RoleReadOnly)
		if _, err := ro.Pool().Exec(ctx, `SELECT 1 FROM qm_core.activity_events`); err == nil {
			t.Fatal("qm_readonly read qm_core.activity_events, want denied")
		}
		_ = admin
	})
}
